package main

import "container/list"

const (
	defaultClientVerdictEntries = 1024
	defaultClientVerdictBytes   = 16 << 20
)

// clientVerdictCache holds completed checks in least-recently-used order.
// The byte budget counts JSON verdict payloads. runState.checkMu guards the cache.
type clientVerdictCache struct {
	maxEntries, maxBytes int // zero uses the defaults
	bytes                int
	entries              map[string]*list.Element
	recent               list.List
}

type clientVerdict struct {
	key    string
	result checkResult
	bytes  int
}

func (c *clientVerdictCache) get(key string) (checkResult, bool) {
	entry := c.entries[key]
	if entry == nil {
		return checkResult{}, false
	}
	c.recent.MoveToFront(entry)
	return entry.Value.(clientVerdict).result, true
}

// put inserts a newly completed check. The key has no completed entry yet.
func (c *clientVerdictCache) put(key string, result checkResult, size int) {
	maxEntries, maxBytes := c.maxEntries, c.maxBytes
	if maxEntries == 0 {
		maxEntries = defaultClientVerdictEntries
	}
	if maxBytes == 0 {
		maxBytes = defaultClientVerdictBytes
	}
	if size > maxBytes {
		return
	}
	for len(c.entries) >= maxEntries || c.bytes > maxBytes-size {
		oldest := c.recent.Back()
		entry := c.recent.Remove(oldest).(clientVerdict)
		delete(c.entries, entry.key)
		c.bytes -= entry.bytes
	}
	if c.entries == nil {
		c.entries = make(map[string]*list.Element)
	}
	c.entries[key] = c.recent.PushFront(clientVerdict{key: key, result: result, bytes: size})
	c.bytes += size
}
