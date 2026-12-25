package main

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errPlanHandshakeExhausted = errors.New("WebSocket handshake retries exhausted across the run")

type planHandshakeError struct {
	failure *httpErrorFields
	*planHTTPError
	headers    http.Header
	body       string
	retryAfter time.Duration
	credit     bool
}

type planRecovery struct {
	mu                   sync.Mutex
	lanes, backing       int
	paused               bool
	failed               bool
	changed              chan struct{}
	failedSignal         chan struct{}
	rejections           map[string]int
	retriesOK, fallbacks int
	log                  func(any) error
}

func newPlanRecovery(lanes int, log func(any) error) *planRecovery {
	return &planRecovery{lanes: lanes, changed: make(chan struct{}), failedSignal: make(chan struct{}), rejections: map[string]int{}, log: log}
}
func (g *planRecovery) event(v map[string]any) {
	if g != nil && g.log != nil {
		_ = g.log(v)
	}
}
func (g *planRecovery) reject(ctx context.Context, e *planHandshakeError) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.rejections[strconv.Itoa(e.status)]++
	g.mu.Unlock()
	lane, _ := ctx.Value(laneContextKey{}).(int)
	g.event(map[string]any{"event": "plan_websocket_handshake_rejected", "lane": lane, "status": e.status, "headers": e.headers})
}
func (g *planRecovery) begin(ctx context.Context) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.backing++
	if !g.paused && g.lanes > 0 && g.backing*2 >= g.lanes {
		g.paused = true
		g.event(map[string]any{"event": "plan_handshake_gate", "state": "paused", "backoff_lanes": g.backing})
	}
}
func (g *planRecovery) finish(success, _ bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.backing--
	if success {
		g.retriesOK++
	}
	if success && g.paused {
		g.paused = false
		g.event(map[string]any{"event": "plan_handshake_gate", "state": "resumed"})
		close(g.changed)
		g.changed = make(chan struct{})
	} else if g.paused && g.backing == 0 && !g.failed {
		g.failed = true
		close(g.failedSignal)
		g.event(map[string]any{"event": "plan_handshake_gate", "state": "failed"})
		close(g.changed)
		g.changed = make(chan struct{})
	}
}
func (g *planRecovery) connected() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.paused && !g.failed {
		g.paused = false
		g.event(map[string]any{"event": "plan_handshake_gate", "state": "resumed"})
		close(g.changed)
		g.changed = make(chan struct{})
	}
}
func (g *planRecovery) failure() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failed {
		return errPlanHandshakeExhausted
	}
	return nil
}
func (g *planRecovery) fallback() {
	if g != nil {
		g.mu.Lock()
		g.fallbacks++
		g.mu.Unlock()
	}
}
func (g *planRecovery) wait(ctx context.Context) error {
	if g == nil {
		return nil
	}
	for {
		g.mu.Lock()
		if g.failed {
			g.mu.Unlock()
			return errPlanHandshakeExhausted
		}
		if !g.paused {
			g.mu.Unlock()
			return nil
		}
		ch := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}
func (g *planRecovery) addCounters(v map[string]any) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	counts := map[string]int{}
	for k, n := range g.rejections {
		counts[k] = n
	}
	v["handshake_rejections"] = counts
	v["handshake_retries_ok"] = g.retriesOK
	v["http_fallbacks"] = g.fallbacks
}
func planRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	var d time.Duration
	digits := strings.TrimLeft(value, "0123456789") == ""
	if digits && len(strings.TrimLeft(value, "0")) > 3 {
		return 10 * time.Minute
	}
	if n, err := strconv.ParseInt(value, 10, 64); err == nil {
		if n > 600 {
			return 10 * time.Minute
		}
		if n > 0 {
			d = time.Duration(n) * time.Second
		}
	} else if t, err := http.ParseTime(value); err == nil {
		d = t.Sub(now)
	}
	if d < 0 {
		return 0
	}
	if d > 10*time.Minute {
		return 10 * time.Minute
	}
	return d
}
func planHandshakeDelay(attempt int, retryAfter time.Duration) time.Duration {
	base := time.Duration(30<<attempt) * time.Second
	d := base + time.Duration(rand.Int64N(int64(base/5)+1))
	if retryAfter > d {
		d = retryAfter
	}
	return d
}
func planSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func (c *planResponseClient) waitHandshake(ctx context.Context, d time.Duration) error {
	if f, ok := ctx.Value(planHandshakeWaitKey{}).(func(context.Context, time.Duration) error); ok {
		return f(ctx, d)
	}
	return c.sleepHandshake(ctx, d)
}
func (c *planResponseClient) sleepHandshake(ctx context.Context, d time.Duration) error {
	if c.wsSleep != nil {
		return c.wsSleep(ctx, d)
	}
	return planSleep(ctx, d)
}

type planHandshakeWaitKey struct{}

func (e *planHandshakeError) Unwrap() error { return e.planHTTPError }
