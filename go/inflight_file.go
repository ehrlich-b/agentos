package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var inflightFilePollInterval = 15 * time.Second

type inflightLimit struct {
	mu      sync.Mutex
	active  int
	limit   int
	changed chan struct{}
}

func (g *inflightLimit) notifyLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

func (r *runState) acquireModelSlot(ctx context.Context, budgetStopped <-chan struct{}) error {
	if g := r.liveInflight; g != nil {
		for {
			g.mu.Lock()
			select {
			case <-budgetStopped:
				g.mu.Unlock()
				return errRunBudget
			case <-ctx.Done():
				g.mu.Unlock()
				return ctx.Err()
			default:
			}
			if g.active < g.limit {
				g.active++
				g.mu.Unlock()
				return nil
			}
			changed := g.changed
			g.mu.Unlock()
			select {
			case <-budgetStopped:
				return errRunBudget
			case <-ctx.Done():
				return ctx.Err()
			case <-changed:
			}
		}
	}
	select {
	case r.admission <- struct{}{}:
		return nil
	case <-budgetStopped:
		return errRunBudget
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *runState) releaseModelSlot() {
	if g := r.liveInflight; g != nil {
		g.mu.Lock()
		g.active--
		if g.active < g.limit {
			g.notifyLocked()
		}
		g.mu.Unlock()
		return
	}
	<-r.admission
}

func (r *runState) inflightStats() (active, limit int) {
	if g := r.liveInflight; g != nil {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.active, g.limit
	}
	return len(r.admission), cap(r.admission)
}

// resolveInflightFilePath gives the sandbox a literal path even when the
// control file is not yet readable. The watcher handles those read errors.
func resolveInflightFilePath(path string) (string, error) {
	parent, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	for ancestor := parent; ; ancestor = filepath.Dir(ancestor) {
		resolved, err := filepath.EvalSymlinks(ancestor)
		if err == nil {
			suffix, err := filepath.Rel(ancestor, parent)
			if err != nil {
				return "", err
			}
			return filepath.Join(resolved, suffix, filepath.Base(path)), nil
		}
		if ancestor == filepath.Dir(ancestor) {
			return "", err
		}
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) && !errors.Is(err, os.ErrPermission) {
			return "", err
		}
	}
}

func readInflightLimit(path string, lanes int) (int, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("expected a regular file")
	}
	const maxSize = 4096
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return 0, err
	}
	if len(data) > maxSize {
		return 0, fmt.Errorf("expected one integer")
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return 0, fmt.Errorf("empty file")
	}
	limit, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("expected one integer")
	}
	return min(lanes, max(1, limit)), nil
}

func (r *runState) watchInflightFile(ctx context.Context) func() {
	path := r.opts.maxInflightFile
	if path == "" {
		return func() {}
	}
	g := r.liveInflight
	var lastError string
	read := func() {
		limit, err := readInflightLimit(path, r.opts.lanes)
		if err != nil {
			if message := err.Error(); message != lastError {
				lastError = message
				r.log(map[string]any{"event": "inflight_file_error", "path": path, "error": message})
			}
			return
		}
		lastError = ""
		g.mu.Lock()
		old := g.limit
		if limit != old {
			g.limit = limit
			if limit > old {
				g.notifyLocked()
			}
		}
		g.mu.Unlock()
		if limit != old {
			r.log(map[string]any{"event": "inflight_limit", "old": old, "new": limit})
		}
	}
	read()
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	ticker := time.NewTicker(inflightFilePollInterval)
	go func() {
		defer close(done)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				read()
			}
		}
	}()
	return func() { cancel(); <-done }
}
