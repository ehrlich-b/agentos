package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetricsExposition(t *testing.T) {
	m := newMetrics()
	m.define("sample_total", "help \\ and\nnewline", "counter", nil)
	m.define("latency_seconds", "latency", "histogram", []float64{1, 2})
	m.add("sample_total", 2, "test", "quote\" slash\\ line\nend")
	m.observe("latency_seconds", .5, "kind", "a")
	m.observe("latency_seconds", 1.5, "kind", "a")
	m.observe("latency_seconds", 3, "kind", "a")
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	got := w.Body.String()
	for _, want := range []string{`# HELP sample_total help \\ and\nnewline`, "# TYPE sample_total counter", `sample_total{test="quote\" slash\\ line\nend"} 2`, "# TYPE latency_seconds histogram", `latency_seconds_bucket{kind="a",le="1"} 1`, `latency_seconds_bucket{kind="a",le="2"} 2`, `latency_seconds_bucket{kind="a",le="+Inf"} 3`, `latency_seconds_sum{kind="a"} 5`, `latency_seconds_count{kind="a"} 3`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "version=0.0.4") {
		t.Errorf("content type %q", ct)
	}
}
func TestMetricsJournalAccounting(t *testing.T) {
	m := initMetrics()
	m.recordJournal(map[string]any{"event": "request", "finish_reason": "stop", "latency_ms": float64(20), "first_token_ms": float64(5), "usage": map[string]any{"prompt_cache_hit_tokens": float64(2), "prompt_cache_miss_tokens": float64(3), "completion_tokens": float64(4), "completion_tokens_details": map[string]any{"reasoning_tokens": float64(1)}}}, true)
	m.recordJournal(map[string]any{"event": "http_attempt", "outcome": "ok", "bytes_sent": float64(11), "bytes_received": float64(12)}, true)
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	got := w.Body.String()
	for _, want := range []string{`agentos_requests_total{status="ok",finish_reason="stop"} 1`, `agentos_http_attempts_total{outcome="ok"} 1`, `agentos_tokens_total{kind="visible",role="lane"} 3`, `agentos_bytes_sent_total 11`, `agentos_bytes_received_total 12`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
}
func TestMetricsRejectNonLoopback(t *testing.T) {
	if _, err := startMetrics("0.0.0.0:9464", initMetrics()); err == nil {
		t.Fatal("public bind accepted")
	}
}

func TestLaneMetricsStates(t *testing.T) {
	m := initMetrics()
	r := &runState{metrics: m, laneStates: []string{"idle", "idle"}}
	r.laneState(1, "waiting_model")
	r.laneState(2, "backoff")
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{`agentos_lanes{state="waiting_model"} 1`, `agentos_lanes{state="backoff"} 1`, `agentos_lanes{state="idle"} 0`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("missing %s", want)
		}
	}
}
