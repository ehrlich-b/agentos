package main

import (
	"strings"
	"sync"
	"time"
)

// healthTracker treats an isolated failure as degraded. If no request has
// succeeded for outageAfter, a continuing failure streak is down.
type healthTracker struct {
	mu          sync.Mutex
	since       time.Time
	reason      string
	failing     bool
	outage      bool
	outageAfter time.Duration
}
type healthStatus struct {
	State  string    `json:"state"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

func newHealthTracker(now time.Time, outageAfter time.Duration) *healthTracker {
	return &healthTracker{since: now, reason: "awaiting first request", failing: true, outageAfter: outageAfter}
}
func (h *healthTracker) observe(now time.Time, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if reason == "" {
		if h.failing {
			h.since = now
		}
		h.failing = false
		h.outage = false
		h.reason = "requests succeeding"
		return
	}
	outage := reason == "network error" || reason == "timeout" || strings.HasPrefix(reason, "HTTP 5")
	if !h.failing || h.reason == "awaiting first request" || h.outage != outage {
		h.since = now
	}
	h.failing = true
	h.outage = outage
	h.reason = reason
}
func (h *healthTracker) status(now time.Time) healthStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	state := "healthy"
	since := h.since
	if h.failing {
		state = "degraded"
		if h.outage && now.Sub(h.since) >= h.outageAfter {
			state = "down"
			since = h.since.Add(h.outageAfter)
		}
	}
	return healthStatus{State: state, Reason: h.reason, Since: since}
}
