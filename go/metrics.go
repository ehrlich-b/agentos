package main

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type metricSeries struct {
	labels string
	value  float64
	counts []uint64
	sum    float64
	count  uint64
}
type metricFamily struct {
	help, kind string
	buckets    []float64
	series     map[string]*metricSeries
}
type metricsRegistry struct {
	mu       sync.Mutex
	families map[string]*metricFamily
	collect  func()
}

var secondsBuckets = []float64{.001, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}
var sizeBuckets = []float64{128, 512, 1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216}

func newMetrics() *metricsRegistry { return &metricsRegistry{families: map[string]*metricFamily{}} }
func (m *metricsRegistry) define(name, help, kind string, buckets []float64) {
	m.families[name] = &metricFamily{help: help, kind: kind, buckets: buckets, series: map[string]*metricSeries{}}
}
func metricLabels(labels ...string) string {
	if len(labels) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i+1 < len(labels); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		v := strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`).Replace(labels[i+1])
		fmt.Fprintf(&b, "%s=\"%s\"", labels[i], v)
	}
	b.WriteByte('}')
	return b.String()
}
func (m *metricsRegistry) update(name string, value float64, set bool, labels ...string) {
	if m == nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.families[name]
	if f == nil {
		return
	}
	key := metricLabels(labels...)
	s := f.series[key]
	if s == nil {
		s = &metricSeries{labels: key, counts: make([]uint64, len(f.buckets))}
		f.series[key] = s
	}
	if f.kind == "histogram" {
		s.count++
		s.sum += value
		for i, b := range f.buckets {
			if value <= b {
				s.counts[i]++
			}
		}
	} else if set {
		s.value = value
	} else {
		s.value += value
	}
}
func (m *metricsRegistry) add(n string, v float64, l ...string)     { m.update(n, v, false, l...) }
func (m *metricsRegistry) set(n string, v float64, l ...string)     { m.update(n, v, true, l...) }
func (m *metricsRegistry) observe(n string, v float64, l ...string) { m.update(n, v, false, l...) }
func metricFloat(v float64) string                                  { return strconv.FormatFloat(v, 'g', -1, 64) }
func bucketLabels(labels, bound string) string {
	if labels == "" {
		return `{le="` + bound + `"}`
	}
	return strings.TrimSuffix(labels, "}") + `,le="` + bound + `"}`
}
func (m *metricsRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/metrics" {
		http.NotFound(w, r)
		return
	}
	if m.collect != nil {
		m.collect()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	names := make([]string, 0, len(m.families))
	for n := range m.families {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		f := m.families[n]
		if len(f.series) == 0 {
			continue
		}
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", n, strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(f.help), n, f.kind)
		keys := make([]string, 0, len(f.series))
		for k := range f.series {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s := f.series[k]
			if f.kind != "histogram" {
				fmt.Fprintf(w, "%s%s %s\n", n, s.labels, metricFloat(s.value))
				continue
			}
			for i, b := range f.buckets {
				fmt.Fprintf(w, "%s_bucket%s %d\n", n, bucketLabels(s.labels, metricFloat(b)), s.counts[i])
			}
			fmt.Fprintf(w, "%s_bucket%s %d\n%s_sum%s %s\n%s_count%s %d\n", n, bucketLabels(s.labels, "+Inf"), s.count, n, s.labels, metricFloat(s.sum), n, s.labels, s.count)
		}
	}
}
func startMetrics(addr string, m *metricsRegistry) (func(), error) {
	if addr == "" {
		return func() {}, nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("metrics address: %w", err)
	}
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("metrics address must be loopback")
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("metrics listen: %w", err)
	}
	s := &http.Server{Handler: m, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = s.Serve(l) }()
	return func() { _ = s.Close() }, nil
}
func initMetrics() *metricsRegistry {
	m := newMetrics()
	defs := []struct {
		name, help, kind string
		buckets          []float64
	}{
		{"pulses_total", "Admission pulses.", "counter", nil}, {"pulse_size", "Requests released per pulse.", "histogram", []float64{1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 1024}}, {"pulse_estimated_tokens", "Estimated uncached prompt tokens per pulse.", "histogram", []float64{1024, 4096, 8192, 16384, 32768, 65536, 131072, 262144, 524288}}, {"gate_wait_seconds", "Time requests wait for admission.", "histogram", secondsBuckets},
		{"refills_total", "Refill admission bursts.", "counter", nil}, {"refill_size", "Requests admitted per refill.", "histogram", []float64{1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 1024}}, {"refill_estimated_tokens", "Estimated uncached prompt tokens per refill.", "histogram", []float64{1024, 4096, 8192, 16384, 32768, 65536, 131072, 262144, 524288}},
		{"requests_total", "Completed model requests.", "counter", nil}, {"http_attempts_total", "Terminal HTTP transport attempts.", "counter", nil}, {"retries_total", "Model request retries.", "counter", nil}, {"inflight_requests", "Model requests currently admitted.", "gauge", nil}, {"inflight_cap", "Maximum admitted model requests.", "gauge", nil},
		{"first_token_seconds", "Time to first model token.", "histogram", secondsBuckets}, {"request_seconds", "Model request duration.", "histogram", secondsBuckets}, {"request_body_bytes", "Serialized model request body size.", "histogram", sizeBuckets}, {"bytes_sent_total", "HTTP request body bytes sent.", "counter", nil}, {"bytes_received_total", "HTTP response body bytes received.", "counter", nil}, {"connections_open", "Open model connections.", "gauge", nil}, {"connections_new_total", "New model connections.", "counter", nil},
		{"tokens_total", "Model tokens by kind and role.", "counter", nil}, {"lanes", "Lanes by state.", "gauge", nil}, {"attempts_total", "Finished lane attempts.", "counter", nil}, {"attempt_turns", "Turns per finished attempt.", "histogram", []float64{1, 2, 4, 8, 16, 32, 64, 128}}, {"tool_calls_total", "Tool calls.", "counter", nil}, {"tool_seconds", "Tool call duration.", "histogram", secondsBuckets}, {"review_total", "Review verdicts.", "counter", nil}, {"lean_checks_total", "Lean checks.", "counter", nil},
		{"cost_usd_total", "Cost in US dollars.", "counter", nil}, {"budget_remaining_usd", "Remaining run budget in US dollars.", "gauge", nil}, {"health", "Model health one-hot.", "gauge", nil}, {"watchdog_aborts_total", "Watchdog aborts.", "counter", nil}, {"backoff_seconds_total", "Time spent in retry backoff.", "counter", nil},
		{"process_cpu_seconds_total", "Process CPU time in seconds.", "counter", nil}, {"process_resident_bytes", "Process resident memory in bytes.", "gauge", nil}, {"go_goroutines", "Current number of goroutines.", "gauge", nil}, {"go_heap_bytes", "Allocated Go heap bytes.", "gauge", nil}, {"run_info", "Run metadata.", "gauge", nil},
		{"checks_total", "Node checks by endpoint and outcome.", "counter", nil}, {"check_seconds", "Node check duration.", "histogram", secondsBuckets}, {"slots_busy", "Busy Lean slots.", "gauge", nil}, {"cache_hits_total", "Node cache hits.", "counter", nil}, {"infra_errors_total", "Node infrastructure errors.", "counter", nil}}
	for _, d := range defs {
		m.define("agentos_"+d.name, d.help, d.kind, d.buckets)
	}
	return m
}
func (m *metricsRegistry) process() {
	var u syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &u) == nil {
		m.set("agentos_process_cpu_seconds_total", float64(u.Utime.Sec)+float64(u.Utime.Usec)/1e6+float64(u.Stime.Sec)+float64(u.Stime.Usec)/1e6)
	}
	if rss, ok := residentBytes(); ok {
		m.set("agentos_process_resident_bytes", float64(rss))
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	m.set("agentos_go_heap_bytes", float64(mem.HeapAlloc))
	m.set("agentos_go_goroutines", float64(runtime.NumGoroutine()))
}

// recordJournal is called only after a journal write succeeds. It also accepts
// decoded historical records so a resumed process preserves cumulative totals.
func (m *metricsRegistry) recordJournal(e map[string]any, api bool) {
	if m == nil {
		return
	}
	str := func(k string) string { v, _ := e[k].(string); return v }
	num := func(k string) float64 { v, _ := e[k].(float64); return v }
	bounded := func(v string, allowed ...string) string {
		for _, x := range allowed {
			if v == x {
				return v
			}
		}
		return "other"
	}
	switch str("event") {
	case "pulse":
		m.add("agentos_pulses_total", 1, "trigger", bounded(str("trigger"), "tick", "tokens"))
		m.observe("agentos_pulse_size", num("size"))
		m.observe("agentos_pulse_estimated_tokens", num("estimated_uncached_tokens"))
	case "refill":
		m.add("agentos_refills_total", 1)
		m.observe("agentos_refill_size", num("size"))
		m.observe("agentos_refill_estimated_tokens", num("estimated_uncached_tokens"))
	case "http_attempt":
		outcome := bounded(str("outcome"), "ok", "network", "timeout", "canceled", "stream", "unknown_crash")
		if code, err := strconv.Atoi(strings.TrimPrefix(str("outcome"), "http_")); strings.HasPrefix(str("outcome"), "http_") && err == nil && code >= 100 && code <= 599 {
			outcome = str("outcome")
		}
		m.add("agentos_http_attempts_total", 1, "outcome", outcome)
		m.add("agentos_bytes_sent_total", num("bytes_sent"))
		m.add("agentos_bytes_received_total", num("bytes_received"))
	case "request", "reviewer_request":
		role := "lane"
		if str("event") == "reviewer_request" {
			role = "reviewer"
		}
		status := "ok"
		if _, ok := e["error"]; ok {
			status = "error"
		}
		finish := bounded(str("finish_reason"), "stop", "length", "tool_calls", "content_filter")
		m.add("agentos_requests_total", 1, "status", status, "finish_reason", finish)
		m.observe("agentos_request_seconds", num("latency_ms")/1000)
		if wait, ok := e["gate_wait_ms"].(float64); ok {
			m.observe("agentos_gate_wait_seconds", wait/1000)
		}
		if v, ok := e["first_token_ms"].(float64); ok && v >= 0 {
			m.observe("agentos_first_token_seconds", v/1000)
		}
		if reasons, ok := e["retry_reasons"].([]any); ok {
			for _, r := range reasons {
				reason, _ := r.(string)
				m.add("agentos_retries_total", 1, "reason", bounded(reason, "network", "timeout", "stream", "http_429", "http_500", "http_502", "http_503", "http_504"))
			}
		}
		if u, ok := e["usage"].(map[string]any); ok {
			get := func(k string) float64 { n, _ := u[k].(float64); return n }
			reasoning := float64(0)
			if d, ok := u["completion_tokens_details"].(map[string]any); ok {
				reasoning, _ = d["reasoning_tokens"].(float64)
			}
			visible := math.Max(0, get("completion_tokens")-reasoning)
			for k, v := range map[string]float64{"prompt_cached": get("prompt_cache_hit_tokens"), "prompt_uncached": get("prompt_cache_miss_tokens"), "reasoning": reasoning, "visible": visible} {
				m.add("agentos_tokens_total", v, "kind", k, "role", role)
			}
			equivalent := (get("prompt_cache_hit_tokens")*.003 + get("prompt_cache_miss_tokens")*.15 + get("completion_tokens")*.60) / 1e6
			if !api {
				equivalent = num("cost")
			}
			m.add("agentos_cost_usd_total", equivalent, "kind", "deepseek_equiv")
		}
		if api {
			m.add("agentos_cost_usd_total", num("cost"), "kind", "api")
		}
	case "attempt_end":
		outcome := bounded(str("outcome"), "accepted", "proved", "stuck", "error", "budget", "stall", "turn_limit", "output_limit", "canceled_sibling_won", "reviewed")
		class := bounded(str("failure_class"), "accepted", "proved", "stuck", "error", "budget", "stall", "turn_limit", "output_limit", "canceled_sibling_won", "reviewed")
		m.add("agentos_attempts_total", 1, "outcome", outcome, "failure_class", class)
		m.observe("agentos_attempt_turns", num("turns"))
	case "tool":
		tool := bounded(str("tool"), "bash", "edit_file", "lean_check", "lean_search", "finish", "cat", "ls", "grep")
		m.add("agentos_tool_calls_total", 1, "tool", tool)
		m.observe("agentos_tool_seconds", num("duration_ms")/1000, "tool", tool)
		if tool == "lean_check" {
			m.add("agentos_lean_checks_total", 1, "outcome", bounded(str("lean_outcome"), "accepted", "incomplete", "error", "infra_error", "timeout", "filtered", "invalid_edit", "review_error", "likely-ok", "likely-error"))
		}
	case "shell_lean_check":
		m.add("agentos_lean_checks_total", 1, "outcome", bounded(str("outcome"), "accepted", "incomplete", "error", "infra_error", "timeout", "filtered", "invalid_edit", "review_error", "likely-ok", "likely-error"))
	case "review_verdict":
		m.add("agentos_review_total", 1, "verdict", bounded(str("verdict"), "likely-ok", "likely-error", "unknown"))
	case "watchdog":
		m.add("agentos_watchdog_aborts_total", 1)
	}
}

type metricsConn struct {
	net.Conn
	once    sync.Once
	metrics *metricsRegistry
}

func (c *metricsConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { c.metrics.add("agentos_connections_open", -1) })
	return err
}
func instrumentConnections(c *http.Client, m *metricsRegistry) {
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		return
	}
	tr = tr.Clone()
	dial := tr.DialContext
	if dial == nil {
		d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		dial = d.DialContext
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		m.add("agentos_connections_new_total", 1)
		m.add("agentos_connections_open", 1)
		return &metricsConn{Conn: conn, metrics: m}, nil
	}
	c.Transport = tr
	m.set("agentos_connections_open", 0)
	m.add("agentos_connections_new_total", 0)
}

type metricsSnapshot struct {
	bytes.Buffer
	header http.Header
}

func (w *metricsSnapshot) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *metricsSnapshot) WriteHeader(int) {}
