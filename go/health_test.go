package main

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type outageTransport struct{ calls atomic.Int32 }

func (f *outageTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if f.calls.Add(1) <= 4 {
		return nil, errors.New("connection refused")
	}
	return testTransport{newFakeAPI(nil, fakeChaos{})}.RoundTrip(r)
}
func TestHealthTransitions(t *testing.T) {
	now := time.Unix(10, 0)
	h := newHealthTracker(now, 5*time.Second)
	if s := h.status(now); s.State != "degraded" || s.Reason == "" {
		t.Fatal(s)
	}
	h.observe(now, "")
	if s := h.status(now); s.State != "healthy" {
		t.Fatal(s)
	}
	h.observe(now.Add(time.Second), "network error")
	if s := h.status(now.Add(5 * time.Second)); s.State != "degraded" {
		t.Fatal(s)
	}
	if s := h.status(now.Add(6 * time.Second)); s.State != "down" || !s.Since.Equal(now.Add(6*time.Second)) {
		t.Fatal(s)
	}
	h.observe(now.Add(7*time.Second), "")
	if s := h.status(now.Add(7 * time.Second)); s.State != "healthy" {
		t.Fatal(s)
	}
	h.observe(now.Add(8*time.Second), "HTTP 429")
	if s := h.status(now.Add(30 * time.Second)); s.State != "degraded" {
		t.Fatal(s)
	}
	for _, n := range []int{1, 2, 6, 200} {
		d := outageDelay(n)
		if d <= 0 || d > 30*time.Second {
			t.Fatalf("delay %v", d)
		}
	}
}
func TestOutageRetriesAndRecovers(t *testing.T) {
	transport := &outageTransport{}
	c := newModelClient("http://model", "test")
	c.client = &http.Client{Transport: transport}
	c.health = newHealthTracker(time.Now(), time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := c.request(ctx, map[string]any{"stream": true, "messages": []Message{{Role: "user", Content: "hello"}}})
	if err != nil || transport.calls.Load() != 5 || c.health.status(time.Now()).State != "healthy" {
		t.Fatalf("calls=%d err=%v health=%+v", transport.calls.Load(), err, c.health.status(time.Now()))
	}
}
func TestWatchdogPausedDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, w := startLaneWatchdog(context.Background(), 30*time.Millisecond)
		defer w.stop()
		resume := pauseLaneWatchdog(ctx)
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		if ctx.Err() != nil {
			t.Fatal("watchdog fired during pause")
		}
		resume()
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		if ctx.Err() != nil {
			t.Fatal("watchdog fired immediately after resume")
		}
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		if !w.stop() {
			t.Fatal("watchdog did not fire at the resumed deadline")
		}
	})
}
