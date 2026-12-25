package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestElabToolErrorExplainsFileShapeRepairs(t *testing.T) {
	for _, tc := range []struct {
		err  string
		want []string
	}{
		{"node: HTTP 400: text must end after target declaration", []string{"text must end after target declaration", "trailing `end`", "open at EOF", "retry lean_elab"}},
		{"node: HTTP 400: expected exactly one declaration Foo.Bar", []string{"expected exactly one declaration Foo.Bar", "unindented theorem", "final component of decl", "retry lean_elab"}},
		{"node: HTTP 500: unavailable", []string{"tool error: elaboration failed; retry lean_elab: node: HTTP 500: unavailable"}},
	} {
		got := elabToolError(errors.New(tc.err))
		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Errorf("elabToolError(%q) = %q; missing %q", tc.err, got, want)
			}
		}
	}
}

func TestGeneratePromptPrioritizesSubmittingOneHoleProblems(t *testing.T) {
	o, _ := wasteFixture(t, 1, nil)
	item := `{"id":"N-fixture","status":"open","lean_home":"TauCeti/Algebra/Fixture.lean","roadmap_refs":["roadmap:1"],"problems":[{"sketch":"result"}]}`
	if err := os.WriteFile(o.tasks, []byte(item+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	model := newFakeAPI([]fakeRule{{Tool: "give_up", Arguments: json.RawMessage(`{"reason":"blocked"}`)}}, fakeChaos{})
	var messages []Message
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var req fakeRequest
		if err := json.Unmarshal(data, &req); err != nil {
			t.Error(err)
			return
		}
		messages = req.Messages
		r.Body = io.NopCloser(bytes.NewReader(data))
		model.ServeHTTP(w, r)
	})}}
	if err := runTauCetiGeneration(t, o); err != nil {
		t.Fatal(err)
	}
	if len(messages) < 2 || messages[0].Role != "system" {
		t.Fatalf("missing system prompt: %+v", messages)
	}
	for _, want := range []string{"do not prove the target or spend turns proving auxiliary theorems", "Once lean_elab returns sorry_only, submit that problem promptly", "after any edit, call lean_elab again before submitting", "4096-entry traversal limit", "Use ls to choose a relevant subdirectory", "find -type f with a name or path filter"} {
		if !strings.Contains(messages[0].Content, want) {
			t.Errorf("system prompt missing %q", want)
		}
	}
}

func TestNodePromptStartsWithAnEarlyElaboration(t *testing.T) {
	for _, want := range []string{
		"brief targeted search for the first sketch's relevant definitions and imports",
		"write a candidate and call lean_elab early",
		"use its diagnostics to guide any further searches",
	} {
		if !strings.Contains(nodePrompt, want) {
			t.Errorf("node prompt missing %q", want)
		}
	}
}

func TestRejectionStreak(t *testing.T) {
	var s rejectionStreak
	for i := 1; i <= 5; i++ {
		if got := s.record("path"); got != i {
			t.Fatalf("count %d: %d", i, got)
		}
	}
	if s.record("namespace") != 1 || s.record("") != 0 || s.record("namespace") != 1 {
		t.Fatal("streak did not reset")
	}
	for _, tc := range []struct{ message, class string }{{"path outside roadmap lean_home", "path"}, {"namespace outside roadmap lean_home", "namespace"}, {"file not found", "file-not-found"}, {"target proof must be exactly sorry", "not-sorry"}, {"missing target docstring", "docstring"}, {"sketches must be submitted in order", "order"}, {"duplicate declaration", "duplicate"}, {"no matching sorry_only elaboration", "elaboration"}} {
		if got := rejectionClass(tc.message); got != tc.class {
			t.Errorf("%q classified %q", tc.message, got)
		}
	}
}
func TestYieldMonitor(t *testing.T) {
	o := runOptions{yieldGuard: true, yieldWarmupSubmits: 20, yieldWarmupUSD: 0.5, yieldWindow: 20, maxUSDPerProblem: 0.05, minAcceptRate: 0.15}
	m := newYieldMonitor(o)
	for i := 0; i < 20; i++ {
		m.record(i%4 == 0, "path", float64(i+1)*0.025)
	}
	s, fail, newly := m.evaluate(0.5, false)
	if !fail || !newly || s.Accepted != 5 || s.USDPerProblem < 0.0999 || s.USDPerProblem > 0.1001 || s.AcceptRate != 0.25 {
		t.Fatalf("snapshot %+v fail %v new %v", s, fail, newly)
	}
	if _, fail, newly = m.evaluate(0.6, false); !fail || newly {
		t.Fatal("guard must stop only once")
	}
	m = newYieldMonitor(o)
	for i := 0; i < 19; i++ {
		m.record(false, "path", 0.4)
	}
	if _, fail, _ = m.evaluate(0.6, false); fail {
		t.Fatal("submit warmup ignored")
	}
	m.record(false, "path", 0.49)
	if _, fail, _ = m.evaluate(0.49, false); fail {
		t.Fatal("cost warmup ignored")
	}
	m = newYieldMonitor(o)
	m.record(false, "path", 0.01)
	s, fail, _ = m.evaluate(0.01, true)
	if !fail || !s.NoProblems || s.event("canary")["usd_per_problem"] != nil {
		t.Fatal("zero-yield canary must fail without non-JSON infinity")
	}
}
func wasteFixture(t *testing.T, itemCount int, rules []fakeRule) (runOptions, string) {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "TauCeti"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "TauCeti", "Base.lean"), []byte("module\n"), 0600); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(dir, "image.tar.gz")
	if err := buildImage(image, []string{"tauceti=" + src, "mathlib=" + src}); err != nil {
		t.Fatal(err)
	}
	var input strings.Builder
	for i := 0; i < itemCount; i++ {
		fmt.Fprintf(&input, `{"id":"item%d","file":"Roadmap.lean","line_start":1,"lean_home":"TauCeti/Algebra/Fixture.lean"}`+"\n", i)
	}
	items := filepath.Join(dir, "items")
	if err := os.WriteFile(items, []byte(input.String()), 0600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	key := filepath.Join(dir, "key")
	if err := os.WriteFile(key, []byte("test-key"), 0600); err != nil {
		t.Fatal(err)
	}
	model := newFakeAPI(rules, fakeChaos{})
	o := runOptions{tasks: items, image: image, out: out, keyFile: key, model: "mock", baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true, rejectionWarn: 3, rejectionStop: 5, yieldWindow: 100, maxUSDPerProblem: 0.05, minAcceptRate: 0.15}
	return o, out
}
func TestGenerateRejectionBreakerAndJournal(t *testing.T) {
	long := strings.Repeat("x", 350)
	var rules []fakeRule
	for i := 1; i <= 6; i++ {
		raw, _ := json.Marshal(map[string]any{"path": long, "decl": "missing"})
		rules = append(rules, fakeRule{Turn: i, Tool: "submit_problem", Arguments: raw})
	}
	o, out := wasteFixture(t, 1, rules)
	if err := runTauCetiGeneration(t, o); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var submits int
	var stopped bool
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var e map[string]any
		if err = json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if e["event"] == "tool" && e["tool"] == "submit_problem" {
			submits++
			if len(e["submitted_path"].(string)) != 300 || e["declaration"] != "missing" || e["namespace"] != "unavailable (file not found)" {
				t.Fatalf("bad diagnostics %v", e)
			}
			if submits == 3 && (!strings.Contains(e["result"].(string), "3 identical") || !strings.Contains(e["result"].(string), "give_up")) {
				t.Fatalf("no escalation %v", e)
			}
		}
		if e["event"] == "stuck_rejection" {
			stopped = e["class"] == "file-not-found" && e["count"] == float64(5) && strings.Contains(e["last_message"].(string), "file not found")
		}
	}
	if submits != 5 || !stopped || !strings.Contains(string(data), `"outcome":"stuck_rejection"`) {
		t.Fatalf("submits=%d stopped=%v journal=%s", submits, stopped, data)
	}
}
func TestGenerateCanaryBlocksContinuation(t *testing.T) {
	raw := json.RawMessage(`{"path":"missing","decl":"foo"}`)
	rules := []fakeRule{{Turn: 1, Tool: "submit_problem", Arguments: raw}, {Turn: 2, Tool: "give_up", Arguments: json.RawMessage(`{"reason":"blocked"}`)}}
	o, out := wasteFixture(t, 4, rules)
	o.canary = 1
	o.lanes = 3
	if err := runTauCetiGeneration(t, o); err == nil {
		t.Fatal("expected failing canary")
	}
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"event":"canary"`) || !strings.Contains(string(data), `"passed":false`) || !strings.Contains(string(data), `"rejection_class":"file-not-found"`) || !strings.Contains(string(data), `"outcome":"gave_up"`) || strings.Contains(string(data), `"task":"item1","tool"`) || strings.Contains(string(data), `"task":"item2","tool"`) || strings.Contains(string(data), `"task":"item3","tool"`) {
		t.Fatalf("canary continuation: %s", data)
	}
	status, _ := os.ReadFile(filepath.Join(out, "status.json"))
	if !strings.Contains(string(status), `"item3": "yield_guard"`) {
		t.Fatalf("missing pending outcome %s", status)
	}
}
func TestGenerateYieldGuardStopsAdmission(t *testing.T) {
	raw := json.RawMessage(`{"path":"missing","decl":"foo"}`)
	o, out := wasteFixture(t, 3, []fakeRule{{Turn: 1, Tool: "submit_problem", Arguments: raw}, {Turn: 2, Tool: "give_up", Arguments: json.RawMessage(`{"reason":"blocked"}`)}})
	o.yieldGuard = true
	o.yieldWarmupSubmits = 1
	if err := runTauCetiGeneration(t, o); err == nil {
		t.Fatal("expected yield guard error")
	}
	data, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if !strings.Contains(string(data), `"event":"yield_guard"`) || !strings.Contains(string(data), `"task":"item0"`) || strings.Contains(string(data), `"task":"item1","tool"`) {
		t.Fatalf("guard journal %s", data)
	}
}

func TestRunToolErrorBreaker(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "out")
	model := newFakeAPI([]fakeRule{{Tool: "edit_file", Arguments: json.RawMessage(`{"path":"missing.lean","old_string":"x","new_string":"y"}`)}}, fakeChaos{})
	o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, model: "mock", leanURL: "http://node", baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true, rejectionWarn: 3, rejectionStop: 5}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"event":"stuck_rejection"`) || !strings.Contains(string(data), `"class":"edit_file:not_found"`) || !strings.Contains(string(data), `"count":5`) || !strings.Contains(string(data), `"outcome":"stuck_rejection"`) {
		t.Fatalf("journal %s", data)
	}
}

func TestYieldWindowAndPassingCanary(t *testing.T) {
	o := runOptions{yieldWindow: 2, maxUSDPerProblem: 0.05, minAcceptRate: 0.15}
	m := newYieldMonitor(o)
	m.record(false, "path", 0.04)
	m.record(true, "", 0.05)
	m.record(true, "", 0.06)
	s, fail, _ := m.evaluate(0.06, true)
	if fail || s.Submits != 2 || s.Accepted != 2 || s.WindowCost < 0.0199 || s.WindowCost > 0.0201 {
		t.Fatalf("rolling canary: %+v fail=%v", s, fail)
	}
	if !m.admitted() {
		t.Fatal("passing canary stopped admission")
	}
}

func TestTruncateBytesValidUTF8(t *testing.T) {
	s := strings.Repeat("é", 151)
	got := truncateBytes(s)
	if len(got) > 300 || got != strings.Repeat("é", 150) {
		t.Fatalf("invalid truncation %q", got)
	}
	s = strings.Repeat("x", 299) + "é"
	got = truncateBytes(s)
	if len(got) != 299 {
		t.Fatalf("split UTF-8 character: %q", got)
	}
}

func TestGeneratePathRejectionBreaker(t *testing.T) {
	file := "/work/tauceti/TauCeti/Other/bad.lean"
	var rules []fakeRule
	add := func(tool string, args any) {
		raw, _ := json.Marshal(args)
		rules = append(rules, fakeRule{Turn: len(rules) + 1, Tool: tool, Arguments: raw})
	}
	add("bash", map[string]any{"command": "mkdir -p /work/tauceti/TauCeti/Other\ncat > " + file + " <<'EOF'\nmodule\nnamespace TauCeti.Other\ntheorem bad : True := sorry\nEOF"})
	add("lean_elab", map[string]any{"path": file, "decl": "bad"})
	for i := 0; i < 5; i++ {
		add("submit_problem", map[string]any{"path": file, "decl": "bad"})
	}
	o, out := wasteFixture(t, 1, rules)
	node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(elabResult{Outcome: "sorry_only"})
	})
	o.nodeHTTP = &http.Client{Transport: testTransport{node}}
	if err := runTauCetiGeneration(t, o); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if !strings.Contains(string(data), `"class":"path","count":5`) || !strings.Contains(string(data), "3 identical path rejections") || !strings.Contains(string(data), "/work/tauceti/TauCeti/Algebra/Fixture.lean") || !strings.Contains(string(data), `"namespace":"effective`) {
		t.Fatalf("path rejection journal %s", data)
	}
}

func TestGeneratePassingCanaryContinues(t *testing.T) {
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
	o, out := wasteFixture(t, 2, rules)
	o.canary = 1
	o.lanes = 2
	node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elab" {
			_ = json.NewEncoder(w).Encode(elabResult{Outcome: "sorry_only"})
			return
		}
		_ = json.NewEncoder(w).Encode(checkResult{Outcome: "error", ErrorCount: 1})
	})
	o.nodeHTTP = &http.Client{Transport: testTransport{node}}
	if err := runTauCetiGeneration(t, o); err != nil {
		data, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
		t.Fatalf("%v: %s", err, data)
	}
	data, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	str := string(data)
	canary := strings.Index(str, `"event":"canary"`)
	next := strings.Index(str, `"task":"item1","tool"`)
	if canary < 0 || next < canary || !strings.Contains(str, `"passed":true`) {
		t.Fatalf("canary ordering %s", data)
	}
	o.resume = out
	if err := runTauCetiGeneration(t, o); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil || strings.Count(string(data), `"event":"canary"`) != 1 || strings.Count(string(data), `"event":"attempt_start"`) != 2 {
		t.Fatalf("resume repeated completed attempts or the canary: %v\n%s", err, data)
	}
}
