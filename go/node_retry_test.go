package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func busyGenerateRules() []fakeRule {
	file := "/work/tauceti/TauCeti/Algebra/problem.lean"
	source := "module\npublic import TauCeti.Base\nnamespace TauCeti.Algebra\n/-- item0 Roadmap.lean:1 -/\ntheorem first : Nat → Nat := sorry\n"
	var rules []fakeRule
	add := func(tool string, args any) {
		raw, _ := json.Marshal(args)
		rules = append(rules, fakeRule{Turn: len(rules) + 1, Tool: tool, Arguments: raw})
	}
	add("bash", map[string]any{"command": "cat > " + file + " <<'EOF'\n" + source + "EOF"})
	add("lean_elab", map[string]any{"path": file, "decl": "first"})
	add("submit_problem", map[string]any{"path": file, "decl": "first"})
	add("give_up", map[string]any{"reason": "done"})
	return rules
}

func readBusyJournal(t *testing.T, out string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var events []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	return events
}

func TestGenerateNodeBusyRecovery(t *testing.T) {
	o, out := wasteFixture(t, 1, busyGenerateRules())
	o.leanURL = "http://node"
	now := time.Now()
	o.nodeNow = func() time.Time { return now }
	var delays []time.Duration
	o.nodeSleep = func(_ context.Context, d time.Duration) error {
		delays = append(delays, d)
		now = now.Add(d)
		return nil
	}
	elabs, checks := 0, 0
	o.nodeHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body checkRequest
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Decl != "first" || !strings.Contains(body.Text, "theorem first") {
			t.Errorf("request body on %s: %+v, %v", req.URL.Path, body, err)
		}
		if req.URL.Path == "/elab" {
			elabs++
			if elabs <= 2 || elabs == 4 {
				http.Error(w, "node busy", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(elabResult{Outcome: "sorry_only"})
			return
		}
		checks++
		if checks == 1 {
			http.Error(w, "node busy", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(checkResult{Outcome: "error", ErrorCount: 1})
	})}}
	if err := runTauCetiGeneration(t, o); err != nil {
		t.Fatal(err)
	}
	if len(delays) != 4 || delays[0] < time.Second || delays[0] > 1500*time.Millisecond || delays[1] < 2*time.Second || delays[1] > 3*time.Second {
		t.Fatalf("backoff delays %v", delays)
	}
	var total time.Duration
	for _, d := range delays {
		total += d
	}
	var waits int
	var ms float64
	var end map[string]any
	for _, e := range readBusyJournal(t, out) {
		switch e["event"] {
		case "node_busy_wait":
			waits++
			ms += e["wait_ms"].(float64)
			if e["tries"].(float64) < 2 {
				t.Fatalf("bad tries: %v", e)
			}
		case "tool":
			if strings.Contains(e["result"].(string), "tool error") {
				t.Fatalf("model-visible error: %v", e)
			}
		case "run_end":
			end = e
		}
	}
	if waits != 3 || end["node_busy_waits"] != float64(3) || end["node_busy_wait_ms"] != ms || total.Milliseconds()-int64(ms) > 2 {
		t.Fatalf("waits=%d ms=%v total=%v end=%v", waits, ms, total, end)
	}
}

func TestGenerateNodeBusyDeadlineDoesNotCountAsRejection(t *testing.T) {
	for _, endpoint := range []string{"/elab", "/check"} {
		t.Run(endpoint, func(t *testing.T) {
			o, out := wasteFixture(t, 1, busyGenerateRules())
			o.leanURL = "http://node"
			o.yieldGuard, o.yieldWarmupSubmits, o.rejectionStop = true, 1, 1
			o.nodeSleep = func(context.Context, time.Duration) error { return context.DeadlineExceeded }
			elabs := 0
			o.nodeHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/elab" {
					elabs++
				}
				if req.URL.Path == endpoint && (endpoint == "/check" || elabs > 1) {
					http.Error(w, "node busy", http.StatusServiceUnavailable)
					return
				}
				_ = json.NewEncoder(w).Encode(elabResult{Outcome: "sorry_only"})
			})}}
			if err := runTauCetiGeneration(t, o); err != nil {
				t.Fatal(err)
			}
			var tool, end map[string]any
			for _, e := range readBusyJournal(t, out) {
				if e["event"] == "yield_guard" || e["event"] == "stuck_rejection" {
					t.Fatalf("busy counted as rejection: %v", e)
				}
				if e["event"] == "tool" && e["tool"] == "submit_problem" {
					tool = e
				}
				if e["event"] == "run_end" {
					end = e
				}
			}
			if tool == nil || !strings.Contains(tool["result"].(string), "node busy while waiting for a slot: context deadline exceeded") || tool["rejection_class"] != nil || end["node_busy_waits"] != float64(1) {
				t.Fatalf("tool=%v end=%v", tool, end)
			}
		})
	}
}

func TestNodeBusyBackoffCapAndDeadline(t *testing.T) {
	var delays []time.Duration
	r := &runState{opts: runOptions{nodeSleep: func(_ context.Context, d time.Duration) error {
		delays = append(delays, d)
		if len(delays) == 8 {
			return context.DeadlineExceeded
		}
		return nil
	}}}
	client := &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		http.Error(w, "node busy", http.StatusServiceUnavailable)
	})}}
	req, _ := http.NewRequestWithContext(context.Background(), "POST", "http://node/elab", strings.NewReader("body"))
	_, err := r.doNodeRequest(client, req)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "node busy") {
		t.Fatalf("error: %v", err)
	}
	for i, d := range delays {
		if d > 20*time.Second || (i >= 5 && d < 10*time.Second) {
			t.Fatalf("delays: %v", delays)
		}
	}
}

func TestRunNodeBusyRecovery(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "out")
	model := newFakeAPI([]fakeRule{
		{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
		{Turn: 2, Tool: "lean_check"},
		{Turn: 3, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
	}, fakeChaos{})
	calls := 0
	node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls++
		if calls == 1 {
			http.Error(w, "node busy", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(checkResult{Accepted: true, Outcome: "accepted"})
	})
	now := time.Now()
	o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", leanURL: "http://node", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 5, budget: 1, allowPeak: true}
	o.leanRetryMax = defaultLeanRetryMax
	o.nodeNow = func() time.Time { return now }
	o.nodeSleep = func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("node calls: %d", calls)
	}
	if _, err := os.Stat(filepath.Join(out, "packets/task000/meta.json")); err != nil {
		t.Fatal(err)
	}
	var end map[string]any
	for _, e := range readBusyJournal(t, out) {
		if e["event"] == "run_end" {
			end = e
		}
		if oneOf(str(e["event"]), "error", "node_down", "node_up") {
			t.Fatalf("run error: %v", e)
		}
	}
	if end["node_busy_waits"] != float64(1) || end["node_busy_wait_ms"].(float64) < 1000 {
		t.Fatalf("run counters: %v", end)
	}
}

func TestLeanSearchNodeBusyRecovery(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "out")
	model := newFakeAPI([]fakeRule{
		{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"exact?"}`)},
		{Turn: 2, Tool: "lean_search", Arguments: json.RawMessage(`{}`)},
		{Turn: 3, Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)},
	}, fakeChaos{})
	const suggestion = "Try this: exact True.intro"
	modelSawSuggestion := false
	modelHandler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
			return
		}
		modelSawSuggestion = modelSawSuggestion || strings.Contains(string(body), suggestion)
		req.Body = io.NopCloser(strings.NewReader(string(body)))
		model.ServeHTTP(w, req)
	})
	calls := 0
	node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls++
		var body checkRequest
		if err := json.NewDecoder(req.Body).Decode(&body); req.URL.Path != "/search" || err != nil || !strings.Contains(body.Text, "exact?") {
			t.Errorf("search request %d to %s: %+v, %v", calls, req.URL.Path, body, err)
		}
		if calls <= 2 {
			http.Error(w, "node busy", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(searchResult{Output: suggestion})
	})
	now := time.Now()
	start := now
	o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", leanURL: "http://node", modelHTTP: &http.Client{Transport: testTransport{modelHandler}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 5, budget: 1, allowPeak: true, searchTool: true}
	o.nodeNow = func() time.Time { return now }
	o.nodeSleep = func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Fatalf("search requests = %d, want 3", calls)
	}
	waitMS := float64(now.Sub(start).Milliseconds())
	waits := 0
	var tool, end map[string]any
	for _, e := range readBusyJournal(t, out) {
		switch e["event"] {
		case "node_busy_wait":
			waits++
			if e["endpoint"] != "/search" || e["tries"] != float64(3) || e["wait_ms"] != waitMS || waitMS < 3000 {
				t.Fatalf("search wait event: %v", e)
			}
		case "tool":
			if e["tool"] == "lean_search" {
				tool = e
			}
		case "run_end":
			end = e
		}
	}
	if waits != 1 || !modelSawSuggestion || tool["result_class"] != "ok" || end["node_busy_waits"] != float64(1) || end["node_busy_wait_ms"] != waitMS {
		t.Fatalf("search waits = %d, model saw suggestion = %t, tool = %v, run end = %v", waits, modelSawSuggestion, tool, end)
	}
}

func TestSharedCheckWaitRecognizesNodeBusy(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	calls := 0
	node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls++
		if calls == 1 {
			http.Error(w, "node busy", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(checkResult{Accepted: true, Outcome: "accepted"})
	})
	r := &runState{opts: runOptions{leanURL: "http://node", nodeHTTP: &http.Client{Transport: testTransport{node}}, nodeSleep: func(context.Context, time.Duration) error {
		close(started)
		<-release
		return nil
	}}, checks: map[string]*checkWait{}}
	firstDone := make(chan error, 1)
	go func() { _, err := r.check(context.Background(), "text", "foo"); firstDone <- err }()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := r.check(ctx, "text", "foo")
	var busy *nodeBusyError
	if !errors.As(err, &busy) || !errors.Is(err, context.Canceled) {
		t.Errorf("shared wait error: %v", err)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}

type triggeredDeadline struct {
	context.Context
	done chan struct{}
}

func (c *triggeredDeadline) Done() <-chan struct{} { return c.done }
func (c *triggeredDeadline) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestNodeBusyHonorsLeanContextDeadline(t *testing.T) {
	parent := &triggeredDeadline{Context: context.Background(), done: make(chan struct{})}
	node := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "node busy", http.StatusServiceUnavailable)
	})
	r := &runState{opts: runOptions{leanURL: "http://node", leanTimeout: time.Minute, nodeHTTP: &http.Client{Transport: testTransport{node}}, nodeSleep: func(ctx context.Context, _ time.Duration) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("missing Lean deadline")
		}
		close(parent.done)
		<-ctx.Done()
		return ctx.Err()
	}}}
	_, err := (&generator{run: r}).callElab(parent, "text", "foo")
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "node busy") {
		t.Fatalf("error: %v", err)
	}
}
