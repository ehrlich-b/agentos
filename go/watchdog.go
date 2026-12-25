package main

import (
	"context"
	"sync"
	"time"
)

type watchdogKey struct{}
type laneWatchdog struct {
	mu             sync.Mutex
	timer          *time.Timer
	cancel         context.CancelFunc
	timeout        time.Duration
	deadline       time.Time
	fired, stopped bool
	paused         int
}

func laneWatchdogDeadline(ctx context.Context) (time.Time, bool) {
	w, _ := ctx.Value(watchdogKey{}).(*laneWatchdog)
	if w == nil {
		return time.Time{}, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.deadline, !w.stopped && w.paused == 0
}

func startLaneWatchdog(parent context.Context, timeout time.Duration) (context.Context, *laneWatchdog) {
	ctx, cancel := context.WithCancel(parent)
	w := &laneWatchdog{cancel: cancel, timeout: timeout, deadline: time.Now().Add(timeout)}
	w.timer = time.AfterFunc(timeout, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if !w.stopped && w.paused == 0 && ctx.Err() == nil {
			if remaining := time.Until(w.deadline); remaining > 0 {
				w.timer.Reset(remaining)
				return
			}
			w.fired = true
			cancel()
		}
	})
	return context.WithValue(ctx, watchdogKey{}, w), w
}
func pauseLaneWatchdog(ctx context.Context) func() {
	w, _ := ctx.Value(watchdogKey{}).(*laneWatchdog)
	if w == nil {
		return func() {}
	}
	w.mu.Lock()
	w.paused++
	w.timer.Stop()
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.paused--
		if w.paused == 0 && !w.stopped && !w.fired && ctx.Err() == nil {
			w.deadline = time.Now().Add(w.timeout)
			w.timer.Reset(w.timeout)
		}
	}
}
func laneProgress(ctx context.Context) {
	w, _ := ctx.Value(watchdogKey{}).(*laneWatchdog)
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stopped && !w.fired && ctx.Err() == nil {
		w.deadline = time.Now().Add(w.timeout)
		w.timer.Reset(w.timeout)
	}
}
func (w *laneWatchdog) stop() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	w.timer.Stop()
	w.cancel()
	return w.fired
}
