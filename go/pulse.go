package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"sync"
	"time"
)

type pulseGate struct {
	mu        sync.Mutex
	interval  time.Duration
	threshold int64
	clock     admissionClock
	origin    time.Time
	timer     admissionTimer
	timerID   uint64
	queue     []*pulseWaiter
	tokens    int64
	onPulse   func(int, int64, string)
}
type pulseWaiter struct {
	ready    chan struct{}
	released time.Time
	launched bool
}

func newPulseGate(interval time.Duration, threshold int64, clock admissionClock, onPulse func(int, int64, string)) *pulseGate {
	return &pulseGate{interval: interval, threshold: threshold, clock: clock, origin: clock.Now(), onPulse: onPulse}
}
func (g *pulseGate) stopTimerLocked() {
	g.timerID++
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
}

// Ticks are anchored to gate creation; idle gates do not retain a timer.
func (g *pulseGate) scheduleLocked() {
	if g.timer != nil || len(g.queue) == 0 {
		return
	}
	elapsed := g.clock.Now().Sub(g.origin)
	delay := g.interval - elapsed%g.interval
	g.timerID++
	id := g.timerID
	g.timer = g.clock.AfterFunc(delay, func() {
		g.mu.Lock()
		if id != g.timerID {
			g.mu.Unlock()
			return
		}
		g.timer = nil
		event := g.launchLocked("tick")
		g.mu.Unlock()
		g.logPulse(event)
	})
}

type pulseEvent struct {
	size    int
	tokens  int64
	trigger string
	batch   []*pulseWaiter
}

func (g *pulseGate) logPulse(e *pulseEvent) {
	if e != nil {
		if g.onPulse != nil {
			g.onPulse(e.size, e.tokens, e.trigger)
		}
		for _, w := range e.batch {
			close(w.ready)
		}
	}
}
func (g *pulseGate) launchLocked(reason string) *pulseEvent {
	if len(g.queue) == 0 {
		return nil
	}
	g.stopTimerLocked()
	batch, tokens := g.queue, g.tokens
	g.queue, g.tokens = nil, 0
	now := g.clock.Now()
	for _, w := range batch {
		w.launched, w.released = true, now
	}
	return &pulseEvent{len(batch), tokens, reason, batch}
}

// Release is idempotent and does not gate other requests.
func (g *pulseGate) Acquire(ctx context.Context, tokens int64) (func(), time.Duration, error) {
	start := g.clock.Now()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	w := &pulseWaiter{ready: make(chan struct{})}
	g.mu.Lock()
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return nil, g.clock.Now().Sub(start), err
	}
	g.queue = append(g.queue, w)
	g.tokens += tokens
	var event *pulseEvent
	if g.tokens >= g.threshold {
		event = g.launchLocked("tokens")
	} else {
		g.scheduleLocked()
	}
	g.mu.Unlock()
	g.logPulse(event)
	select {
	case <-w.ready:
		var once sync.Once
		return func() { once.Do(func() {}) }, w.released.Sub(start), nil
	case <-ctx.Done():
		g.mu.Lock()
		if !w.launched {
			for i, q := range g.queue {
				if q == w {
					g.queue = append(g.queue[:i], g.queue[i+1:]...)
					g.tokens -= tokens
					break
				}
			}
			if len(g.queue) == 0 {
				g.stopTimerLocked()
			}
		}
		g.mu.Unlock()
		return nil, g.clock.Now().Sub(start), ctx.Err()
	}
}

// Each conversation, including each review, tracks its own message history.
type promptTracker struct{ previous int }

func (p *promptTracker) estimate(messages []Message, tools any) int64 {
	start := p.previous
	if start > len(messages) {
		start = 0
	}
	b, _ := json.Marshal(messages[start:])
	if start == 0 && tools != nil {
		t, _ := json.Marshal(tools)
		b = append(b, t...)
	}
	return int64((len(b) + 3) / 4)
}
func pulseFlags(f *flag.FlagSet, o *runOptions) {
	f.DurationVar(&o.admitPulse, "admit-pulse", 0, "batch model admissions on this interval (0 disables)")
	f.IntVar(&o.priorityLanes, "priority-lanes", 0, "number of priority lanes (0 means all)")
	f.Float64Var(&o.priorityTokS, "priority-tok-s", 0, "priority output tokens per second per lane (0 disables fair use)")
	f.BoolVar(&o.enginePriority, "engine-priority", false, "send vLLM priority in request bodies")
	f.IntVar(&o.admitTarget, "admit-target", 0, "maximum model requests in flight (0 disables refill)")
	f.IntVar(&o.admitLow, "admit-low", -1, "reopen refill at this in-flight count (default target - 1)")
	f.Int64Var(&o.admitPulseTokens, "admit-pulse-tokens", 32768, "queued estimated prompt tokens that trigger admission")
}
func normalizePulse(o *runOptions) error {
	if o.priorityLanes < 0 || (o.lanes > 0 && o.priorityLanes > o.lanes) || o.priorityTokS < 0 || math.IsNaN(o.priorityTokS) || math.IsInf(o.priorityTokS, 0) || math.IsInf(o.priorityTokS*300, 0) {
		return fmt.Errorf("invalid priority lanes or token rate")
	}
	if (o.priorityLanes > 0 || o.priorityTokS > 0) && o.admitTarget == 0 {
		return fmt.Errorf("priority lanes and fair use require --admit-target")
	}
	if o.admitPulse < 0 || o.admitPulseTokens < 0 {
		return fmt.Errorf("invalid pulse options: interval must be nonnegative and token threshold positive")
	}
	if o.admitPulse > 0 && o.admitPulseTokens == 0 {
		o.admitPulseTokens = 32768
	}
	if o.admitTarget < 0 || o.admitLow < -1 || (o.admitTarget > 0 && o.admitLow >= o.admitTarget) {
		return fmt.Errorf("--admit-target must be nonnegative and --admit-low must be below target")
	}
	if o.admitLow == -1 {
		if o.admitTarget > 0 {
			o.admitLow = o.admitTarget - 1
		} else {
			o.admitLow = 0
		}
	}
	if o.admitPulse > 0 && o.admitTarget > 0 {
		return fmt.Errorf("--admit-pulse and --admit-target cannot be used together")
	}
	return nil
}
func (r *runState) initPulse() {
	if r.opts.admitPulse == 0 {
		return
	}
	r.pulse = newPulseGate(r.opts.admitPulse, r.opts.admitPulseTokens, realAdmissionClock{}, func(size int, tokens int64, trigger string) {
		_ = r.log(map[string]any{"event": "pulse", "size": size, "estimated_uncached_tokens": tokens, "trigger": trigger})
	})
}
