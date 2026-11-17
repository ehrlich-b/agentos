package main

import (
	"sync"
	"time"
)

type fakeAdmissionTimer struct {
	clock   *fakeAdmissionClock
	at      time.Time
	f       func()
	stopped bool
}

func (t *fakeAdmissionTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	was := !t.stopped
	t.stopped = true
	return was
}

type fakeAdmissionClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeAdmissionTimer
}

func newFakeAdmissionClock() *fakeAdmissionClock { return &fakeAdmissionClock{now: time.Unix(100, 0)} }
func (c *fakeAdmissionClock) Now() time.Time     { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeAdmissionClock) AfterFunc(d time.Duration, f func()) admissionTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeAdmissionTimer{clock: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}
func (c *fakeAdmissionClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var next *fakeAdmissionTimer
		for _, timer := range c.timers {
			if !timer.stopped && !timer.at.After(c.now) {
				timer.stopped = true
				next = timer
				break
			}
		}
		c.mu.Unlock()
		if next == nil {
			return
		}
		next.f()
	}
}
