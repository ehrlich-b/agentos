package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type pulseAcquired struct {
	release func()
	wait    time.Duration
	err     error
}

func acquirePulse(g *pulseGate, ctx context.Context, tokens int64) <-chan pulseAcquired {
	c := make(chan pulseAcquired, 1)
	go func() { release, wait, err := g.Acquire(ctx, tokens); c <- pulseAcquired{release, wait, err} }()
	return c
}
func pulseQueue(t *testing.T, g *pulseGate, n int) {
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
			t.Fatalf("queue %d, want %d", count, n)
		default:
			runtime.Gosched()
		}
	}
}
func getPulse(t *testing.T, c <-chan pulseAcquired) pulseAcquired {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("admission did not return")
		return pulseAcquired{}
	}
}
func TestPulseTickThresholdAndInFlight(t *testing.T) {
	clock := newFakeAdmissionClock()
	type event struct {
		size    int
		tokens  int64
		trigger string
	}
	var events []event
	g := newPulseGate(time.Second, 100, clock, func(n int, tokens int64, reason string) { events = append(events, event{n, tokens, reason}) })
	a := acquirePulse(g, context.Background(), 20)
	pulseQueue(t, g, 1)
	clock.advance(500 * time.Millisecond)
	b := acquirePulse(g, context.Background(), 30)
	pulseQueue(t, g, 2)
	clock.advance(500 * time.Millisecond)
	x, y := getPulse(t, a), getPulse(t, b)
	if x.err != nil || y.err != nil || x.wait != time.Second || y.wait != 500*time.Millisecond {
		t.Fatalf("tick results: %+v %+v", x, y)
	}
	// Neither first request is released. Subsequent admissions still proceed.
	c := acquirePulse(g, context.Background(), 40)
	pulseQueue(t, g, 1)
	d := acquirePulse(g, context.Background(), 60)
	u, v := getPulse(t, c), getPulse(t, d)
	if u.err != nil || v.err != nil {
		t.Fatalf("threshold: %+v %+v", u, v)
	}
	e := acquirePulse(g, context.Background(), 10)
	pulseQueue(t, g, 1)
	clock.advance(time.Second)
	z := getPulse(t, e)
	if z.err != nil {
		t.Fatal(z.err)
	}
	if len(events) != 3 || events[0] != (event{2, 50, "tick"}) || events[1] != (event{2, 100, "tokens"}) || events[2] != (event{1, 10, "tick"}) {
		t.Fatalf("events: %+v", events)
	}
	x.release()
	x.release()
	y.release()
	u.release()
	v.release()
	z.release()
}
func TestPulseCancellationRemovesTokens(t *testing.T) {
	clock := newFakeAdmissionClock()
	g := newPulseGate(time.Second, 100, clock, nil)
	ctx, cancel := context.WithCancel(context.Background())
	c := acquirePulse(g, ctx, 90)
	pulseQueue(t, g, 1)
	cancel()
	if got := getPulse(t, c); !errors.Is(got.err, context.Canceled) {
		t.Fatalf("%+v", got)
	}
	d := acquirePulse(g, context.Background(), 20)
	pulseQueue(t, g, 1)
	select {
	case <-d:
		t.Fatal("canceled tokens triggered pulse")
	default:
	}
	clock.advance(time.Second)
	getPulse(t, d).release()
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if _, _, err := g.Acquire(ctx2, 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
func TestPulseErrorAndMetrics(t *testing.T) {
	journal, err := os.CreateTemp(t.TempDir(), "journal")
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	m := initMetrics()
	r := &runState{journal: journal, metrics: m, opts: runOptions{admitPulse: time.Second, admitPulseTokens: 1}, client: newModelClient("http://model", "")}
	r.client.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "bad", 400) })}}
	r.initPulse()
	for i := 0; i < 2; i++ {
		_, gate, err := r.modelRequestTracked(context.Background(), map[string]any{"messages": []Message{{Role: "user", Content: "hello"}}}, &promptTracker{})
		if err == nil {
			t.Fatal("expected error")
		}
		e := map[string]any{"event": "request", "error": err.Error()}
		gate.addTo(e)
		if err := r.log(e); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, s := range []string{`agentos_pulses_total{trigger="tokens"} 2`, `agentos_pulse_size_count 2`, `agentos_pulse_estimated_tokens_count 2`, `agentos_gate_wait_seconds_count 2`} {
		if !strings.Contains(w.Body.String(), s) {
			t.Errorf("missing %s", s)
		}
	}
}
func TestPromptEstimateConversation(t *testing.T) {
	p := promptTracker{}
	messages := []Message{{Role: "system", Content: strings.Repeat("x", 120)}, {Role: "user", Content: "hello"}}
	first := p.estimate(messages, nil)
	p.previous = len(messages)
	messages = append(messages, Message{Role: "assistant", Content: "reply"}, Message{Role: "tool", Content: "result"})
	raw, _ := json.Marshal(messages[2:])
	if got := p.estimate(messages, nil); got != int64((len(raw)+3)/4) || got >= first {
		t.Fatalf("first %d, appended %d", first, got)
	}
	p.previous = len(messages)
	raw, _ = json.Marshal(messages[:1])
	if got := p.estimate(messages[:1], nil); got != int64((len(raw)+3)/4) {
		t.Fatalf("reset %d", got)
	}
}
func TestPulseRunJournalAndOff(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[enabled], func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			out := filepath.Join(t.TempDir(), "out")
			model := newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck","summary":"unsolved"}`)}}, fakeChaos{})
			o := runOptions{tasks: tasks, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true}
			if enabled {
				o.admitPulse = time.Second
				o.admitPulseTokens = 1
			}
			if err := runCommand(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(filepath.Join(out, "journal.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			pulses, requests := 0, 0
			scan := bufio.NewScanner(f)
			for scan.Scan() {
				var e map[string]any
				if err := json.Unmarshal(scan.Bytes(), &e); err != nil {
					t.Fatal(err)
				}
				switch e["event"] {
				case "pulse":
					pulses++
					if e["trigger"] != "tokens" || e["size"] != float64(1) {
						t.Fatal(e)
					}
				case "request":
					requests++
					_, wait := e["gate_wait_ms"]
					_, estimate := e["estimated_uncached_prompt_tokens"]
					usage, ok := e["usage"].(map[string]any)
					if wait != enabled || estimate != enabled || !ok || usage["prompt_cache_miss_tokens"] == nil {
						t.Fatal(e)
					}
				}
			}
			if err := scan.Err(); err != nil {
				t.Fatal(err)
			}
			if requests == 0 || (enabled && pulses != requests) || (!enabled && pulses != 0) {
				t.Fatalf("requests %d pulses %d", requests, pulses)
			}
		})
	}
}
func TestPulseOptions(t *testing.T) {
	o := runOptions{admitPulse: time.Second}
	if err := normalizePulse(&o); err != nil || o.admitPulseTokens != 32768 {
		t.Fatalf("%+v %v", o, err)
	}
	for _, o := range []runOptions{{admitPulse: -1}, {admitPulse: time.Second, admitPulseTokens: -1}, {admitPulse: time.Second, admitTarget: 1}} {
		if normalizePulse(&o) == nil {
			t.Fatalf("accepted %+v", o)
		}
	}
}

func TestPulseDoesNotWaitForRunningModel(t *testing.T) {
	firstStarted := make(chan struct{})
	unblock := make(chan struct{})
	var calls atomic.Int32
	client := newModelClient("http://model", "")
	client.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			close(firstStarted)
			<-unblock
		}
		http.Error(w, "bad", 400)
	})}}
	clock := newFakeAdmissionClock()
	r := &runState{pulse: newPulseGate(time.Second, 1, clock, nil), client: client}
	first := make(chan error, 1)
	go func() {
		_, _, err := r.modelRequestTracked(context.Background(), map[string]any{"messages": []Message{{Role: "user", Content: "first"}}}, &promptTracker{})
		first <- err
	}()
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first request did not start")
	}
	second := make(chan error, 1)
	go func() {
		_, _, err := r.modelRequestTracked(context.Background(), map[string]any{"messages": []Message{{Role: "user", Content: "second"}}}, &promptTracker{})
		second <- err
	}()
	select {
	case err := <-second:
		if err == nil {
			t.Fatal("expected model error")
		}
	case <-time.After(2 * time.Second):
		close(unblock)
		t.Fatal("second waited for first")
	}
	close(unblock)
	if err := <-first; err == nil {
		t.Fatal("expected model error")
	}
}

func TestPulseGenerateJournal(t *testing.T) {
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
	o := runOptions{tasks: items, image: image, out: out, model: "mock", baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, maxTokens: 1024, maxTurns: 1, budget: 1, admitPulse: time.Second, admitPulseTokens: 1}
	if err := generateCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var pulse, request bool
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if e["event"] == "pulse" {
			pulse = e["trigger"] == "tokens"
		}
		if e["event"] == "request" {
			_, wait := e["gate_wait_ms"]
			estimate, ok := e["estimated_uncached_prompt_tokens"].(float64)
			request = wait && ok && estimate > 0
		}
	}
	if !pulse || !request {
		t.Fatalf("missing pulse data: %s", data)
	}
}

func TestPulseReviewJournal(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "run")
	lane := newFakeAPI([]fakeRule{{Turn: 7, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved","summary":"done"}`)}}, fakeChaos{})
	reviewer := newFakeAPI([]fakeRule{{Turn: 1, Text: "VERDICT: likely-ok"}}, fakeChaos{})
	model := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req fakeRequest
		if err := json.Unmarshal(b, &req); err != nil {
			t.Error(err)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		if strings.Contains(req.Messages[0].Content, "You are reviewing") {
			reviewer.ServeHTTP(w, r)
		} else {
			lane.ServeHTTP(w, r)
		}
	})
	o := runOptions{tasks: tasks, image: image, out: out, model: "mock", baseURL: "http://model", keyFile: key, modelHTTP: &http.Client{Transport: testTransport{model}}, leanURL: "http://node", checkMode: "review", reviewMaxTurns: 4, reviewMaxTokens: 256, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true, admitPulse: time.Second, admitPulseTokens: 1}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if e["event"] == "reviewer_request" {
			_, wait := e["gate_wait_ms"]
			estimate, ok := e["estimated_uncached_prompt_tokens"].(float64)
			if !wait || !ok || estimate <= 0 {
				t.Fatal(e)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("missing reviewer request: %s", data)
	}
}
