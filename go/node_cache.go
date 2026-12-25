package main

import (
	"container/list"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const defaultNodeCacheMaxBytes int64 = 256 << 20

type verdictCache struct {
	maxBytes int64
	bytes    int64
	entries  map[string]*list.Element
	lru      list.List // oldest first
}

type verdictCacheEntry struct {
	path string
	size int64
}

func (c *verdictCache) init(dir string, maxBytes int64) error {
	c.maxBytes = maxBytes
	if maxBytes == 0 {
		return nil
	}
	c.entries = make(map[string]*list.Element)
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var existing []struct {
		verdictCacheEntry
		modified time.Time
	}
	for _, file := range files {
		if !file.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, file.Name())
		if strings.HasPrefix(file.Name(), "cache-") {
			// A stopped node can leave an unfinished atomic write.
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if filepath.Ext(path) != ".json" {
			continue
		}
		info, err := file.Info()
		if err != nil {
			return err
		}
		existing = append(existing, struct {
			verdictCacheEntry
			modified time.Time
		}{verdictCacheEntry{path, info.Size()}, info.ModTime()})
	}
	sort.SliceStable(existing, func(i, j int) bool {
		return existing[i].modified.Before(existing[j].modified)
	})
	for _, entry := range existing {
		c.remember(entry.verdictCacheEntry)
	}
	return c.trim(maxBytes)
}

func (c *verdictCache) touch(path string) {
	if e := c.entries[path]; e != nil {
		c.lru.MoveToBack(e)
		// Modification times preserve recency across restarts, including on noatime mounts.
		now := time.Now()
		_ = os.Chtimes(path, now, now)
	}
}

func (c *verdictCache) remember(entry verdictCacheEntry) {
	if e := c.entries[entry.path]; e != nil {
		c.forget(e)
	}
	c.entries[entry.path] = c.lru.PushBack(entry)
	c.bytes += entry.size
}

func (c *verdictCache) forget(e *list.Element) {
	entry := e.Value.(verdictCacheEntry)
	delete(c.entries, entry.path)
	c.lru.Remove(e)
	c.bytes -= entry.size
}

func (c *verdictCache) trim(limit int64) error {
	for c.bytes > limit {
		e := c.lru.Front()
		path := e.Value.(verdictCacheEntry).path
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		c.forget(e)
	}
	return nil
}

func (n *leanNode) storeVerdict(path string, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return
	}
	size := int64(len(data))
	if n.cache.maxBytes > 0 {
		// Make room for the temporary file as well as the final verdict.
		if size > n.cache.maxBytes || n.cache.trim(n.cache.maxBytes-size) != nil {
			return
		}
	}
	f, err := os.CreateTemp(dir, "cache-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil || os.Rename(f.Name(), path) != nil {
		return
	}
	if n.cache.maxBytes > 0 {
		n.cache.remember(verdictCacheEntry{path, size})
	}
}
