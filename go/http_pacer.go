package main

import (
	"context"
	"sync"
	"time"
)

type httpPacerKey struct{}
type httpAttemptPauseKey struct{}
type pacedHTTPObserverKey struct{}

type httpPacer struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	starts  []time.Time
	runWide *httpPacer
}

// admit reserves an attempt in both windows at the same time.
func (p *httpPacer) admit() (time.Time, time.Duration) {
	if p == nil {
		return time.Now(), 0
	}
	if p.runWide != nil {
		p.runWide.mu.Lock()
		defer p.runWide.mu.Unlock()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	delay := p.delay(now)
	if p.runWide != nil {
		delay = max(delay, p.runWide.delay(now))
	}
	if delay == 0 {
		p.starts = append(p.starts, now)
		if p.runWide != nil {
			p.runWide.starts = append(p.runWide.starts, now)
		}
	}
	return now, delay
}

// delay must be called with the pacer locked.
func (p *httpPacer) delay(now time.Time) time.Duration {
	for len(p.starts) > 0 && now.Sub(p.starts[0]) >= p.window {
		p.starts = p.starts[1:]
	}
	if len(p.starts) < p.limit {
		return 0
	}
	return p.starts[0].Add(p.window).Sub(now)
}

func paceHTTPAttempt(ctx context.Context) (time.Duration, error) {
	p, _ := ctx.Value(httpPacerKey{}).(*httpPacer)
	if p == nil {
		return 0, nil
	}

	var waitingSince time.Time
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		now, delay := p.admit()
		if delay == 0 {
			if waitingSince.IsZero() {
				return 0, nil
			}
			return now.Sub(waitingSince), nil
		}

		if waitingSince.IsZero() {
			waitingSince = now
			defer pauseLaneWatchdog(ctx)()
			if pause, ok := ctx.Value(httpAttemptPauseKey{}).(func() func()); ok {
				defer pause()()
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, ctx.Err()
		case <-timer.C:
		}
	}
}

func httpObserver(ctx context.Context, waited time.Duration) httpAttemptObserver {
	if reporter, ok := ctx.Value(pacedHTTPObserverKey{}).(func(time.Duration) httpAttemptObserver); ok {
		return reporter(waited)
	}
	observer, _ := ctx.Value(httpAttemptContextKey{}).(httpAttemptObserver)
	return observer
}
