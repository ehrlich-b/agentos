package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"
)

type refillWaiter struct {
	ready    chan struct{}
	tokens   int64
	class    requestClass
	admitted bool
	at       time.Time
}
type refillEvent struct {
	size                 int
	tokens               int64
	batch                []*refillWaiter
	priority, background int
}
type refillGate struct {
	mu                    sync.Mutex
	target, low, inFlight int
	open                  bool
	queue                 []*refillWaiter
	clock                 admissionClock
	onRefill              func(int, int64)
	onClasses             func(*refillEvent)
	qos                   bool
	rate                  float64
	buckets               map[int]*tokenBucket
}

func newRefillGate(target, low int, clock admissionClock, onRefill func(int, int64)) *refillGate {
	return &refillGate{target: target, low: low, open: true, clock: clock, onRefill: onRefill}
}

// Background requests wait for the low mark once the gate closes. Priority
// requests can use free slots while it is closed when QoS is enabled.
func (g *refillGate) pumpLocked() *refillEvent {
	var e *refillEvent
	for g.inFlight < g.target && len(g.queue) > 0 {
		index := 0
		if g.qos {
			index = -1
			for i, w := range g.queue {
				if w.class == priorityClass {
					index = i
					break
				}
			}
			if index < 0 && g.open {
				index = 0
			}
		} else if !g.open {
			break
		}
		if index < 0 {
			break
		}
		w := g.queue[index]
		g.queue = append(g.queue[:index], g.queue[index+1:]...)
		if e == nil {
			e = &refillEvent{}
		}
		e.size++
		e.tokens += w.tokens
		e.batch = append(e.batch, w)
		if w.class == priorityClass {
			e.priority++
		} else {
			e.background++
		}
		g.inFlight++
		w.admitted, w.at = true, g.clock.Now()
		if g.inFlight == g.target {
			g.open = false
		}
	}
	return e
}
func (g *refillGate) log(e *refillEvent) {
	if e != nil {
		if g.onClasses != nil {
			g.onClasses(e)
		}
		if g.onRefill != nil {
			g.onRefill(e.size, e.tokens)
		}
		for _, w := range e.batch {
			close(w.ready)
		}
	}
}
func (g *refillGate) release() {
	g.mu.Lock()
	g.inFlight--
	if !g.open && g.inFlight <= g.low {
		g.open = true
	}
	e := g.pumpLocked()
	g.mu.Unlock()
	g.log(e)
}
func (g *refillGate) Acquire(ctx context.Context, tokens int64) (func(), time.Duration, error) {
	return g.acquire(ctx, tokens, priorityClass)
}

func (g *refillGate) acquire(ctx context.Context, tokens int64, class requestClass) (func(), time.Duration, error) {
	start := g.clock.Now()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	w := &refillWaiter{ready: make(chan struct{}), tokens: tokens, class: class}
	g.mu.Lock()
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return nil, g.clock.Now().Sub(start), err
	}
	g.queue = append(g.queue, w)
	e := g.pumpLocked()
	g.mu.Unlock()
	g.log(e)
	select {
	case <-w.ready:
		var once sync.Once
		return func() { once.Do(g.release) }, w.at.Sub(start), nil
	case <-ctx.Done():
		g.mu.Lock()
		admitted := w.admitted
		if !admitted {
			for i, q := range g.queue {
				if q == w {
					g.queue = append(g.queue[:i], g.queue[i+1:]...)
					break
				}
			}
		}
		g.mu.Unlock()
		if admitted {
			g.release()
		}
		return nil, g.clock.Now().Sub(start), ctx.Err()
	}
}
func (r *runState) initRefill() {
	if r.opts.admitTarget == 0 {
		return
	}
	if r.opts.lanes <= r.opts.admitTarget {
		fmt.Fprintf(os.Stderr, "warning: lanes (%d) must exceed --admit-target (%d) for refill to help\n", r.opts.lanes, r.opts.admitTarget)
	}
	if r.opts.maxInflight > 0 && r.opts.maxInflight < r.opts.admitTarget {
		fmt.Fprintf(os.Stderr, "warning: --max-inflight (%d) is below --admit-target (%d), limiting refill occupancy\n", r.opts.maxInflight, r.opts.admitTarget)
	}
	r.refill = newRefillGate(r.opts.admitTarget, r.opts.admitLow, realAdmissionClock{}, nil)
	r.refill.qos = r.opts.priorityLanes > 0 || r.opts.priorityTokS > 0
	r.refill.rate = r.opts.priorityTokS
	r.refill.onClasses = func(e *refillEvent) {
		_ = r.log(map[string]any{"event": "refill", "size": e.size, "estimated_uncached_tokens": e.tokens, "priority_count": e.priority, "background_count": e.background})
	}
}

// Negative balances preserve debt after a response exceeds the allowance.
type tokenBucket struct {
	tokens float64
	at     time.Time
}

func (g *refillGate) bucketLocked(lane int) *tokenBucket {
	if g.buckets == nil {
		g.buckets = make(map[int]*tokenBucket)
	}
	now := g.clock.Now()
	b := g.buckets[lane]
	if b == nil {
		b = &tokenBucket{tokens: 300 * g.rate, at: now}
		g.buckets[lane] = b
	} else {
		b.tokens = min(300*g.rate, b.tokens+now.Sub(b.at).Seconds()*g.rate)
		b.at = now
	}
	return b
}
func (g *refillGate) classify(lane int, priority bool) (requestClass, bool) {
	if !priority {
		return backgroundClass, false
	}
	if g.rate == 0 {
		return priorityClass, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.bucketLocked(lane).tokens <= 0 {
		return backgroundClass, true
	}
	return priorityClass, false
}
func (g *refillGate) charge(lane int, tokens int64) {
	if g.rate == 0 || tokens <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.bucketLocked(lane).tokens -= float64(tokens)
}
