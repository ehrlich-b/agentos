package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func acquireRefill(g *refillGate, ctx context.Context, tokens int64) <-chan pulseAcquired {
	c := make(chan pulseAcquired, 1)
	go func() { release, wait, err := g.Acquire(ctx, tokens); c <- pulseAcquired{release, wait, err} }()
	return c
}
func refillQueue(t *testing.T, g *refillGate, n int) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		g.mu.Lock()
		count := len(g.queue)
		g.mu.Unlock()
		if count == n {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("queue = %d, want %d", count, n)
		default:
			runtime.Gosched()
		}
	}
}
func TestRefillLowMarkBurstAndIdempotentRelease(t *testing.T) {
	clock := newFakeAdmissionClock()
	type event struct {
		size   int
		tokens int64
	}
	var mu sync.Mutex
	var events []event
	var g *refillGate
	g = newRefillGate(4, 2, clock, func(n int, tokens int64) {
		if !g.mu.TryLock() {
			t.Error("refill callback held gate lock")
		} else {
			g.mu.Unlock()
		}
		mu.Lock()
		events = append(events, event{n, tokens})
		mu.Unlock()
	})
	held := make([]pulseAcquired, 4)
	for i := range held {
		held[i] = getPulse(t, acquireRefill(g, context.Background(), 1))
	}
	a := acquireRefill(g, context.Background(), 10)
	refillQueue(t, g, 1)
	b := acquireRefill(g, context.Background(), 20)
	refillQueue(t, g, 2)
	c := acquireRefill(g, context.Background(), 30)
	refillQueue(t, g, 3)
	clock.advance(time.Second)
	held[0].release()
	held[0].release()
	refillQueue(t, g, 3)
	held[1].release()
	x, y := getPulse(t, a), getPulse(t, b)
	if x.wait != time.Second || y.wait != time.Second {
		t.Fatalf("waits: %s, %s", x.wait, y.wait)
	}
	refillQueue(t, g, 1)
	mu.Lock()
	got := events[len(events)-1]
	mu.Unlock()
	if got != (event{2, 30}) {
		t.Fatalf("refill = %+v", got)
	}
	held[2].release()
	refillQueue(t, g, 1)
	held[3].release()
	z := getPulse(t, c)
	// A partially filled reopening stays open; this request must not wait.
	q := getPulse(t, acquireRefill(g, context.Background(), 40))
	x.release()
	y.release()
	z.release()
	q.release()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inFlight != 0 || len(g.queue) != 0 {
		t.Fatalf("occupancy %d queue %d", g.inFlight, len(g.queue))
	}
}
func TestRefillCancellationAndLargeTarget(t *testing.T) {
	g := newRefillGate(2, 0, newFakeAdmissionClock(), nil)
	a := getPulse(t, acquireRefill(g, context.Background(), 1))
	b := getPulse(t, acquireRefill(g, context.Background(), 1))
	ctx, cancel := context.WithCancel(context.Background())
	c := acquireRefill(g, ctx, 1)
	refillQueue(t, g, 1)
	cancel()
	if got := getPulse(t, c); !errors.Is(got.err, context.Canceled) {
		t.Fatal(got.err)
	}
	a.release()
	b.release()
	// A target larger than the number of lanes must not wait for a fill.
	for i := 0; i < 2; i++ {
		v := getPulse(t, acquireRefill(g, context.Background(), 1))
		v.release()
	}
}
func TestRefillCancellationAfterAdmission(t *testing.T) {
	entered := make(chan struct{})
	unblock := make(chan struct{})
	g := newRefillGate(1, 0, newFakeAdmissionClock(), func(int, int64) { close(entered); <-unblock })
	g.qos = true
	ctx, cancel := context.WithCancel(context.Background())
	result := acquireRefill(g, ctx, 1)
	<-entered
	cancel()
	close(unblock)
	got := getPulse(t, result)
	if got.err == nil {
		got.release()
	} else if !errors.Is(got.err, context.Canceled) {
		t.Fatal(got.err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inFlight != 0 {
		t.Fatalf("in flight = %d", g.inFlight)
	}
}
func TestRefillModelErrorAndCancellationRelease(t *testing.T) {
	entered := make(chan struct{})
	client := newModelClient("http://model", "")
	client.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("unused") == "never" {
			t.Fatal("unexpected")
		}
		http.Error(w, "bad", 400)
	})}}
	g := newRefillGate(1, 0, newFakeAdmissionClock(), nil)
	g.qos = true
	r := &runState{refill: g, client: client}
	for i := 0; i < 2; i++ {
		if _, _, err := r.modelRequest(context.Background(), map[string]any{}); err == nil {
			t.Fatal("expected error")
		}
	}
	// Cancel a real in-flight request, then confirm its slot can be acquired.
	client.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		close(entered)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, _, err := r.modelRequest(ctx, map[string]any{}); done <- err }()
	<-entered
	queued := acquireRefill(g, context.Background(), 1)
	refillQueue(t, g, 1)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	acquired := getPulse(t, queued)
	acquired.release()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inFlight != 0 {
		t.Fatalf("in flight = %d", g.inFlight)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestRefillRunJournalAndMetrics(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "out")
	model := newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck","summary":"unsolved"}`)}}, fakeChaos{})
	o := runOptions{tasks: tasks, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true, admitTarget: 2, admitLow: 1}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	m := initMetrics()
	var refills, requests int
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		var e map[string]any
		if err := json.Unmarshal(scan.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		m.recordJournal(e, false)
		switch e["event"] {
		case "refill":
			refills++
			if e["size"] != float64(1) || e["priority_count"] != float64(1) || e["background_count"] != float64(0) {
				t.Fatal(e)
			}
		case "request":
			requests++
			if e["class"] != "priority" || e["fair_use_demoted"] != false {
				t.Fatal(e)
			}
			if _, ok := e["gate_wait_ms"]; !ok {
				t.Fatal(e)
			}
			if _, ok := e["estimated_uncached_prompt_tokens"]; !ok {
				t.Fatal(e)
			}
		}
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	if refills != requests || requests == 0 {
		t.Fatalf("refills %d requests %d", refills, requests)
	}
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, s := range []string{"agentos_refills_total ", "agentos_refill_size_count ", "agentos_refill_estimated_tokens_count ", "agentos_gate_wait_seconds_count "} {
		if !strings.Contains(w.Body.String(), s) {
			t.Errorf("missing %s", s)
		}
	}
}
func TestRefillOptions(t *testing.T) {
	o := runOptions{admitTarget: 5, admitLow: -1}
	if err := normalizePulse(&o); err != nil || o.admitLow != 4 {
		t.Fatalf("%+v %v", o, err)
	}
	for _, o := range []runOptions{{admitTarget: -1}, {admitTarget: 5, admitLow: 5}, {admitTarget: 5, admitLow: -2}, {admitTarget: 5, admitPulse: time.Second}} {
		if normalizePulse(&o) == nil {
			t.Fatalf("accepted %+v", o)
		}
	}
}

func TestRefillGenerateJournal(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "TauCeti"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "TauCeti", "Base.lean"), []byte("module\n"), 0644); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(dir, "image.tar.gz")
	if err := buildImage(image, []string{"tauceti=" + src, "mathlib=" + src}); err != nil {
		t.Fatal(err)
	}
	items := filepath.Join(dir, "items.jsonl")
	if err := os.WriteFile(items, []byte("{\"id\":\"one\",\"file\":\"Roadmap.lean\",\"line_start\":1}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	model := newFakeAPI(nil, fakeChaos{})
	model.vllm = true
	out := filepath.Join(dir, "out")
	o := runOptions{tasks: items, image: image, out: out, model: "mock", baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, maxTokens: 1024, maxTurns: 1, budget: 1, admitTarget: 1, admitLow: 0}
	if err := generateCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var refill, request bool
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if e["event"] == "refill" {
			refill = e["size"] == float64(1)
		}
		if e["event"] == "request" {
			_, wait := e["gate_wait_ms"]
			estimate, ok := e["estimated_uncached_prompt_tokens"].(float64)
			request = wait && ok && estimate > 0
		}
	}
	if !refill || !request {
		t.Fatalf("missing refill data: %s", data)
	}
}

func TestRefillTargetEqualsLanesMakesProgress(t *testing.T) {
	g := newRefillGate(2, 0, newFakeAdmissionClock(), nil)
	a := getPulse(t, acquireRefill(g, context.Background(), 1))
	b := getPulse(t, acquireRefill(g, context.Background(), 1))
	a.release()
	next := acquireRefill(g, context.Background(), 1)
	refillQueue(t, g, 1)
	b.release()
	c := getPulse(t, next)
	c.release()
}
func TestPulseCallbackOutsideLock(t *testing.T) {
	var g *pulseGate
	g = newPulseGate(time.Second, 1, newFakeAdmissionClock(), func(int, int64, string) {
		if !g.mu.TryLock() {
			t.Error("pulse callback held gate lock")
		} else {
			g.mu.Unlock()
		}
	})
	v := getPulse(t, acquirePulse(g, context.Background(), 1))
	v.release()
}
