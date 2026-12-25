package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func generateTestInputs(t *testing.T, rows string) (string, string) {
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
	items := filepath.Join(dir, "items.jsonl")
	if err := os.WriteFile(items, []byte(rows), 0600); err != nil {
		t.Fatal(err)
	}
	return items, image
}

func TestGenerateControls(t *testing.T) {
	var rows strings.Builder
	for i := range 3 {
		fmt.Fprintf(&rows, "{\"id\":\"item%d\",\"file\":\"Roadmap.lean\",\"line_start\":1}\n", i)
	}
	items, image := generateTestInputs(t, rows.String())
	options := func(t *testing.T) runOptions {
		spec := tauCetiSpec(t)
		return runOptions{project: *spec.Project, worldCWD: spec.World.CWD, tasks: items, image: image, out: t.TempDir(), model: "fixture", baseURL: "http://model", nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 3, maxTokens: 1024, maxTurns: 1, budget: 1}
	}
	model := newFakeAPI([]fakeRule{{Tool: "bash", Arguments: json.RawMessage(`{"command":"pwd"}`)}}, fakeChaos{})
	model.vllm = true
	t.Run("inflight", func(t *testing.T) {
		o := options(t)
		o.maxInflight = 1
		synctest.Test(t, func(t *testing.T) {
			var requests atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					close(started)
				}
				<-release
				model.ServeHTTP(w, r)
			})}}
			done := make(chan error, 1)
			go func() { done <- generateCommand(context.Background(), o) }()
			<-started
			synctest.Wait()
			inflight := requests.Load()
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if inflight != 1 || requests.Load() != 3 {
				t.Fatalf("requests before release=%d, total=%d", inflight, requests.Load())
			}
		})
	})
	for _, outcome := range []string{"stall", "attempt_timeout"} {
		t.Run(outcome, func(t *testing.T) {
			o := options(t)
			o.maxTurns = 10
			o.stallTimeout = time.Second
			modelHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			})
			if outcome == "attempt_timeout" {
				o.attemptTimeout = 250 * time.Millisecond
				modelHandler = func(w http.ResponseWriter, r *http.Request) {
					time.Sleep(100 * time.Millisecond)
					model.ServeHTTP(w, r)
				}
			}
			o.modelHTTP = &http.Client{Transport: testTransport{modelHandler}}
			synctest.Test(t, func(t *testing.T) {
				if err := generateCommand(context.Background(), o); err != nil {
					t.Fatal(err)
				}
			})
			report, err := readReport(o.out)
			if err != nil || report.Failures[outcome] != 3 {
				t.Fatalf("failures=%v err=%v", report.Failures, err)
			}
			if outcome == "attempt_timeout" && report.Reconciliation.Requests <= 3 {
				t.Fatalf("attempts never made progress before timeout: %+v", report.Reconciliation)
			}
		})
	}
	t.Run("drain", func(t *testing.T) {
		o := options(t)
		o.lanes = 1
		o.drainFile = filepath.Join(o.out, "drain")
		var requests atomic.Int32
		o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) == 1 {
				if err := os.WriteFile(o.drainFile, nil, 0600); err != nil {
					t.Error(err)
				}
			}
			model.ServeHTTP(w, r)
		})}}
		if err := generateCommand(context.Background(), o); err != nil {
			t.Fatal(err)
		}
		report, err := readReport(o.out)
		if err != nil || report.StopReason != "drain" || report.Failures["turn_limit"] != 1 || requests.Load() != 1 {
			t.Fatalf("stop=%s failures=%v requests=%d err=%v", report.StopReason, report.Failures, requests.Load(), err)
		}
		// Resume with the same marker in place. Even the pending items must wait.
		o.resume = o.out
		if err := generateCommand(context.Background(), o); err != nil || requests.Load() != 1 {
			t.Fatalf("preexisting drain marker: requests=%d err=%v", requests.Load(), err)
		}
		o.drainFile = ""
		if err := generateCommand(context.Background(), o); err != nil || requests.Load() != 3 {
			t.Fatalf("resume without drain: requests=%d err=%v", requests.Load(), err)
		}
	})
}

const tauCetiSpecFile = "testdata/tauceti-run-spec.json"

func tauCetiSpec(t *testing.T) RunSpec {
	t.Helper()
	s, err := loadRunSpec(tauCetiSpecFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func runTauCetiGeneration(t *testing.T, o runOptions) error {
	t.Helper()
	s := tauCetiSpec(t)
	o.project, o.worldCWD = *s.Project, s.World.CWD
	return generateCommand(context.Background(), o)
}

func TestGenerateSecondProjectRunSpec(t *testing.T) {
	fixture := "testdata/fixture-project"
	dir := t.TempDir()
	image := filepath.Join(dir, "image.tar.gz")
	if err := buildImage(image, []string{"workspace=" + filepath.Join(fixture, "world")}); err != nil {
		t.Fatal(err)
	}
	const decl = "northstarFixture"
	const output = "Northstar/Algebra/" + decl + ".lean"
	const candidate = "../library/Northstar/Algebra/problem.lean"
	const problem = "module\npublic import Northstar.Base\n/-- northstar-algebra notes/Algebra/Guide.md:1 -/\ntheorem " + decl + " (n : Nat) : northstarStep n > n := sorry\n"
	rules := []fakeRule{
		{Turn: 1, Tool: "bash", Arguments: json.RawMessage(fmt.Sprintf(`{"command":%q}`, "cat welcome.txt && cat > "+candidate+" <<'EOF'\n"+problem+"EOF"))},
		{Turn: 2, Tool: "lean_elab", Arguments: json.RawMessage(`{"path":"` + candidate + `","decl":"` + decl + `"}`)},
		{Turn: 3, Tool: "submit_problem", Arguments: json.RawMessage(`{"path":"` + candidate + `","decl":"` + decl + `"}`)},
		{Turn: 4, Tool: "finish", Arguments: json.RawMessage(`{"summary":"done"}`)},
	}
	api := newFakeAPI(rules, fakeChaos{})
	api.vllm = true
	model := httptest.NewServer(api)
	defer model.Close()
	var elabs, checks atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req checkRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Decl != decl || !strings.Contains(req.Text, "public import Northstar.Base\n") {
			t.Errorf("unexpected node request: %+v, %v", req, err)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/elab":
			elabs.Add(1)
			_ = json.NewEncoder(w).Encode(elabResult{Outcome: "sorry_only"})
		case "/check":
			checks.Add(1)
			_ = json.NewEncoder(w).Encode(checkResult{Outcome: "error", ErrorCount: 1})
		default:
			http.NotFound(w, r)
		}
	}))
	defer node.Close()
	secret := filepath.Join(dir, "node.secret")
	if err := os.WriteFile(secret, bytes.Repeat([]byte("x"), 32), 0600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	args := []string{"--spec", filepath.Join(fixture, "run-spec.json"), "--image", image,
		"--items", filepath.Join(fixture, "roadmap.jsonl"), "--out", out, "--no-sandbox",
		"--base-url", model.URL, "--lean-url", node.URL, "--node-secret-file", secret,
		"--budget-usd", "1", "--max-turns", "4", "--allow-peak"}
	if err := parseGenerate(args); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(out, "tasks-gen.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var generated task
	if err := json.Unmarshal(raw, &generated); err != nil || generated.Project != "northstar@fixture-v1" || generated.Path != output || generated.File != problem {
		t.Fatalf("generated task: %s, %v", raw, err)
	}
	if elabs.Load() != 2 || checks.Load() != 6 {
		t.Fatalf("node calls: %d elaborations, %d proof checks", elabs.Load(), checks.Load())
	}
	if got, err := os.ReadFile(filepath.Join(out, "problems", "northstar-algebra", output)); err != nil || string(got) != problem {
		t.Fatalf("generated file: %q, %v", got, err)
	}
}

func TestGenerateModelOutage(t *testing.T) {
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
	if err := os.WriteFile(items, []byte("{\"id\":\"first\",\"file\":\"Roadmap.lean\",\"line_start\":1}\n{\"id\":\"second\",\"file\":\"Roadmap.lean\",\"line_start\":1}\n{\"id\":\"third\",\"file\":\"Roadmap.lean\",\"line_start\":1}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	api := newFakeAPI(nil, fakeChaos{})
	api.vllm = true
	client := vllmPipe(t, api)
	tr := client.Transport.(*http.Transport)
	dial := tr.DialContext
	var attempts atomic.Int32
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if attempts.Add(1) <= 4 {
			return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
		}
		return dial(ctx, network, address)
	}
	o := runOptions{tasks: items, image: image, out: filepath.Join(dir, "recovered"), model: "mock", baseURL: "http://vllm/v1", modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, maxTokens: 1024, maxTurns: 1, budget: 1, modelRetryMax: 30 * time.Second}
	if err := runTauCetiGeneration(t, o); err != nil {
		t.Fatal(err)
	}
	status, err := os.ReadFile(filepath.Join(o.out, "status.json"))
	if err != nil {
		t.Fatal(err)
	}
	if attempts.Load() < 5 || strings.Contains(string(status), `"error"`) || !strings.Contains(string(status), `"first": "turn_limit"`) || !strings.Contains(string(status), `"third": "turn_limit"`) {
		t.Fatalf("attempts=%d status=%s", attempts.Load(), status)
	}

	// Exhaustion stops dispatch rather than consuming all remaining items.
	tr.CloseIdleConnections()
	tr.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, syscall.ECONNREFUSED }
	o.out = filepath.Join(dir, "exhausted")
	o.modelRetryMax = 20 * time.Millisecond
	if err := runTauCetiGeneration(t, o); !errors.Is(err, errModelRetryExhausted) {
		t.Fatalf("expected outage error, got %v", err)
	}
	status, err = os.ReadFile(filepath.Join(o.out, "status.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(status), `"first": "model_unavailable"`) || !strings.Contains(string(status), `"second": "canceled"`) || strings.Contains(string(status), `"error"`) {
		t.Fatalf("status=%s", status)
	}

	tr.CloseIdleConnections()
	var dials atomic.Int32
	bothWaiting := make(chan struct{})
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		if dials.Add(1) == 2 {
			close(bothWaiting)
		}
		select {
		case <-bothWaiting:
			return nil, syscall.ECONNREFUSED
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	o.out = filepath.Join(dir, "concurrent")
	o.lanes = 2
	o.modelRetryMax = 100 * time.Millisecond
	if err := runTauCetiGeneration(t, o); !errors.Is(err, errModelRetryExhausted) {
		t.Fatalf("concurrent outage: %v", err)
	}
	status, err = os.ReadFile(filepath.Join(o.out, "status.json"))
	if err != nil {
		t.Fatal(err)
	}
	if dials.Load() < 2 || !strings.Contains(string(status), `"third": "canceled"`) || strings.Contains(string(status), `"error"`) {
		t.Fatalf("dials=%d status=%s", dials.Load(), status)
	}
}

func TestGeneratePreflightRejectsBadWorld(t *testing.T) {
	dir := t.TempDir()
	items := filepath.Join(dir, "items")
	if err := os.WriteFile(items, []byte(`{"id":"i","file":"r","line_start":1}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "src")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.tar.gz")
	if err := buildImage(empty, []string{"tauceti=" + src}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "Base.lean"), []byte("module\n"), 0600); err != nil {
		t.Fatal(err)
	}
	valid := filepath.Join(dir, "valid.tar.gz")
	if err := buildImage(valid, []string{"tauceti=" + src}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(valid)
	if err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(dir, "truncated.tar.gz")
	if err := os.WriteFile(broken, data[:len(data)-4], 0600); err != nil {
		t.Fatal(err)
	}
	api := newFakeAPI(nil, fakeChaos{})
	for _, tc := range []struct{ image, want string }{{filepath.Join(dir, "missing"), "load world image"}, {broken, "load world image"}, {empty, "no Lean source under /work/tauceti"}, {valid, "no Lean source under /work/mathlib"}} {
		o := runOptions{tasks: items, image: tc.image, out: filepath.Join(dir, "out"), lanes: 1, maxTurns: 1, maxTokens: 1, budget: 1, modelHTTP: &http.Client{Transport: testTransport{api}}}
		o.project = *tauCetiSpec(t).Project
		if err := generateCommand(context.Background(), o); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("image %s: %v", tc.image, err)
		}
		if _, err := os.Stat(o.out); !os.IsNotExist(err) {
			t.Fatalf("pre-flight created output: %v", err)
		}
	}
	if got := api.snapshot().Requests; got != 0 {
		t.Fatalf("model requests: %d", got)
	}
}

func TestGenerateFakeLane(t *testing.T) {
	o, _ := testGenerateFakeLane(t)
	o.project, o.worldCWD = *tauCetiSpec(t).Project, tauCetiSpec(t).World.CWD
	o.out = filepath.Join(filepath.Dir(o.out), "budget")
	o.budget = 0.00000001
	if err := generateCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	journal, err := os.ReadFile(filepath.Join(o.out, "journal.jsonl"))
	if err != nil || !strings.Contains(string(journal), `"event":"budget_gate"`) {
		t.Fatalf("budget journal: %s %v", journal, err)
	}
}

func testGenerateFakeLane(t *testing.T) (runOptions, int64) {
	t.Helper()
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
	key := filepath.Join(dir, "key")
	if err := os.WriteFile(key, []byte("test-key"), 0600); err != nil {
		t.Fatal(err)
	}
	items := filepath.Join(dir, "items.jsonl")
	if err := os.WriteFile(items, []byte(`{"id":"item1","file":"Roadmap.lean","line_start":5,"line_end":6,"lean_home":"TauCeti/Algebra/Fixture.lean","text":"goal","parent_layer":"a","context":"b"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mk := func(name, typ string) string {
		return "module\npublic import TauCeti.Base\nnamespace TauCeti.Algebra\n/-- item1 Roadmap.lean:5 -/\ntheorem " + name + " : " + typ + " := sorry\n"
	}
	first := mk("alpha", "Bad")
	second := mk("beta", "False")
	dup := mk("gamma", "False")
	trivial := mk("delta", "True")
	var rules []fakeRule
	add := func(tool string, args any) {
		raw, _ := json.Marshal(args)
		rules = append(rules, fakeRule{Turn: len(rules) + 1, Tool: tool, Arguments: raw})
	}
	write := func(file, text string) {
		add("bash", map[string]string{"command": "cat > /work/tauceti/TauCeti/Algebra/" + file + " <<'EOF'\n" + text + "EOF"})
	}
	call := func(tool, file, decl string) {
		add(tool, map[string]string{"path": "/work/tauceti/TauCeti/Algebra/" + file, "decl": decl})
	}
	write("a.lean", first)
	call("submit_problem", "a.lean", "alpha")
	call("lean_elab", "a.lean", "alpha")
	add("edit_file", map[string]string{"path": "/work/tauceti/TauCeti/Algebra/a.lean", "old_string": "Bad", "new_string": "Nat → Nat"})
	call("lean_elab", "a.lean", "alpha")
	call("submit_problem", "a.lean", "alpha")
	write("b.lean", second)
	call("lean_elab", "b.lean", "beta")
	call("submit_problem", "b.lean", "beta")
	write("c.lean", dup)
	call("lean_elab", "c.lean", "gamma")
	call("submit_problem", "c.lean", "gamma")
	write("d.lean", trivial)
	call("lean_elab", "d.lean", "delta")
	call("submit_problem", "d.lean", "delta")
	add("finish", map[string]string{"summary": "done"})
	model := newFakeAPI(rules, fakeChaos{})
	model.vllm = true
	node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req checkRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path == "/elab" {
			v := elabResult{Outcome: "sorry_only", Diagnostics: []elabDiagnostic{}}
			if strings.Contains(req.Text, "Bad") {
				v.Outcome = "errors"
			}
			_ = json.NewEncoder(w).Encode(v)
			return
		}
		_ = json.NewEncoder(w).Encode(checkResult{Accepted: strings.Contains(req.Text, ": True"), Outcome: "error", ErrorCount: 1})
	})
	out := filepath.Join(dir, "out")
	o := runOptions{tasks: items, image: image, out: out, model: "mock", leanURL: "http://node", baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, maxTokens: 1024, maxTurns: 30, budget: 1}
	if err := runTauCetiGeneration(t, o); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "tasks-gen.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(strings.Split(strings.TrimSpace(string(data)), "\n")) != 2 {
		t.Fatalf("tasks: %s", data)
	}
	status, err := os.ReadFile(filepath.Join(out, "status.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"accepted": 2`, `"no matching sorry_only elaboration": 1`, `"duplicate declaration or statement": 1`, `"trivial: exact?": 1`} {
		if !strings.Contains(string(status), want) {
			t.Fatalf("missing %s: %s", want, status)
		}
	}
	return o, model.snapshot().Requests
}

func TestGenerateRoadmapNode(t *testing.T) {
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
	key := filepath.Join(dir, "key")
	if err := os.WriteFile(key, []byte("test-key"), 0600); err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile("testdata/generate-node.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var node map[string]any
	if err := json.Unmarshal(fixture, &node); err != nil {
		t.Fatal(err)
	}
	items := filepath.Join(dir, "items.jsonl")
	input := string(fixture)
	for _, status := range []string{"done", "claimed_other", "embargoed"} {
		node["id"] = "N-" + status
		node["status"] = status
		data, _ := json.Marshal(node)
		input += string(data) + "\n"
	}
	if err := os.WriteFile(items, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	var rules []fakeRule
	add := func(tool string, args any) {
		raw, _ := json.Marshal(args)
		rules = append(rules, fakeRule{Turn: len(rules) + 1, Tool: tool, Arguments: raw})
	}
	mk := func(name, typ string) string {
		return "module\npublic import TauCeti.Base\nnamespace TauCeti.Algebra.Generated\n/-- N-fixture TauCetiRoadmap/Algebra/README.md:L1-L2 -/\ntheorem " + name + " : " + typ + " := sorry\n"
	}
	write := func(file, text string) {
		add("bash", map[string]any{"command": "cat > /work/tauceti/TauCeti/Algebra/Generated/" + file + " <<'EOF'\n" + text + "EOF"})
	}
	elab := func(file, decl string) {
		add("lean_elab", map[string]any{"path": "/work/tauceti/TauCeti/Algebra/Generated/" + file, "decl": decl})
	}
	submit := func(file, decl string, index any) {
		args := map[string]any{"path": "/work/tauceti/TauCeti/Algebra/Generated/" + file, "decl": decl, "difficulty": "medium", "ladder_position": 1}
		if index != nil {
			args["sketch_index"] = index
		}
		add("submit_problem", args)
	}
	add("bash", map[string]any{"command": "cd TauCeti/Algebra/Generated && cat > first.lean <<'EOF'\n" + mk("nodeFirst", "Nat → Nat") + "EOF"})
	add("lean_elab", map[string]any{"path": "first.lean", "decl": "nodeFirst"})
	add("submit_problem", map[string]any{"path": "/work/tauceti/TauCeti/Algebra/Generated/first.lean", "decl": "nodeFirst", "sketch_index": 2}) // Reject out of order.
	add("finish", map[string]any{"summary": "premature"})
	add("submit_problem", map[string]any{"path": "first.lean", "decl": "nodeFirst", "sketch_index": 0, "difficulty": "hard", "ladder_position": 2})
	write("helper.lean", mk("nodeHelper", "Nat → Bool"))
	elab("helper.lean", "nodeHelper")
	submit("helper.lean", "nodeHelper", nil)
	add("skip_sketch", map[string]any{"sketch_index": 1, "reason": "required definition is missing"})
	badImport := "public import TauCeti.Algebra.Generated.nodeFirst\n"
	write("last.lean", strings.Replace(mk("nodeLast", "Bool → Nat"), "public import TauCeti.Base\n", "public import TauCeti.Base\n"+badImport, 1))
	elab("last.lean", "nodeLast")
	submit("last.lean", "nodeLast", 2) // An earlier unproved submission is not an allowed import.
	add("edit_file", map[string]any{"path": "/work/tauceti/TauCeti/Algebra/Generated/last.lean", "old_string": badImport, "new_string": ""})
	elab("last.lean", "nodeLast")
	submit("last.lean", "nodeLast", 2)
	add("finish", map[string]any{"summary": "done"})
	model := newFakeAPI(rules, fakeChaos{})
	server := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elab" {
			_ = json.NewEncoder(w).Encode(elabResult{Outcome: "sorry_only"})
			return
		}
		_ = json.NewEncoder(w).Encode(checkResult{Outcome: "error", ErrorCount: 1})
	})
	out := filepath.Join(dir, "out")
	o := runOptions{tasks: items, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{server}}, lanes: 1, maxTokens: 1024, maxTurns: 30, budget: 1, allowPeak: true}
	if err := runTauCetiGeneration(t, o); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "tasks-gen.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 {
		t.Fatalf("tasks: %s", data)
	}
	for i, want := range []any{float64(0), nil, float64(2)} {
		var row map[string]any
		if err := json.Unmarshal([]byte(lines[i]), &row); err != nil {
			t.Fatal(err)
		}
		if row["node_id"] != "N-fixture" || row["sketch_index"] != want || row["difficulty"] == nil || row["ladder_position"] == nil || row["source"] == nil {
			t.Fatalf("row %d: %v", i, row)
		}
		p, ok := row["path"].(string)
		if !ok || !strings.HasPrefix(p, "TauCeti/Algebra/Generated/") {
			t.Fatalf("path %v", row["path"])
		}
		content, err := os.ReadFile(filepath.Join(out, "problems", "N-fixture", filepath.FromSlash(p)))
		if err != nil || string(content) != row["file"] {
			t.Fatalf("file %s: %v", p, err)
		}
	}
	journal, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"event":"skipped_sketch"`, `"reason":"required definition is missing"`, `"sketch_index":1`, `sketches must be submitted in order: submit sketch_index 0 next, or call skip_sketch with sketch_index 0`, `unknown import TauCeti.Algebra.Generated.nodeFirst`, `every sketch must be submitted or skipped before finish`, `"reason":"done"`, `"reason":"claimed_other"`, `"reason":"embargoed"`, `"outcome":"finished"`} {
		if !strings.Contains(string(journal), want) {
			t.Fatalf("missing %s in journal: %s", want, journal)
		}
	}
	if strings.Contains(string(journal), `"event":"unprocessed_sketch"`) {
		t.Fatalf("unexpected unprocessed sketch: %s", journal)
	}
	// A budget stop must report all unfinished sketches instead of silently dropping them.
	o.out = filepath.Join(dir, "budget")
	o.budget = 0.00000001
	if err := runTauCetiGeneration(t, o); err != nil {
		t.Fatal(err)
	}
	journal, err = os.ReadFile(filepath.Join(o.out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(journal), `"event":"unprocessed_sketch"`) != 3 || !strings.Contains(string(journal), `"reason":"budget"`) {
		t.Fatalf("budget journal: %s", journal)
	}
}

func TestGenerateActionableValidationErrors(t *testing.T) {
	g := &generator{modules: map[string]bool{"TauCeti.Base": true}}
	good := "module\npublic import TauCeti.Base\n/-- node-1 ref-one -/\ntheorem foo : True := sorry\n"
	for _, tc := range []struct {
		name, text string
		item       roadmapItem
		want       []string
	}{
		{"proof", strings.Replace(good, ":= sorry", ":= by sorry", 1), roadmapItem{ID: "node-1", Node: &roadmapNode{RoadmapRefs: []string{"ref-one"}}}, []string{"replace everything after :=", "`sorry`", "rerun lean_elab"}},
		{"node references", strings.Replace(good, "node-1 ref-one", "wrong", 1), roadmapItem{ID: "node-1", Node: &roadmapNode{RoadmapRefs: []string{"ref-one", "ref-two"}}}, []string{`"node-1"`, `"ref-one"`, `"ref-two"`, "/-- ... -/"}},
		{"node without refs", strings.Replace(good, "node-1 ref-one", "wrong", 1), roadmapItem{ID: "node-1", Node: &roadmapNode{}}, []string{`"node-1"`, "no roadmap_refs"}},
		{"legacy reference", strings.Replace(good, "node-1 ref-one", "wrong", 1), roadmapItem{ID: "legacy", File: "Roadmap.lean", LineStart: 7}, []string{`"legacy"`, `"Roadmap.lean:7"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := g.validate(tc.text, "foo", tc.item)
			if err == nil {
				t.Fatal("expected rejection")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("missing %q in %q", want, err)
				}
			}
		})
	}
}

func TestGenerateHeaderWithComments(t *testing.T) {
	g := &generator{modules: map[string]bool{"TauCeti.Base": true}}
	item := roadmapItem{ID: "item1", File: "Roadmap.lean", LineStart: 5}
	good := "/- copyright; run_tac and import in comments are harmless -/\nmodule\npublic import TauCeti.Base\n/-! sorry and import are documentation. -/\n/-- item1 Roadmap.lean:5 -/\ntheorem foo : True := sorry\n"
	cases := []struct {
		name, text string
		accept     bool
	}{
		{"comments", good, true},
		{"unknown module", strings.Replace(good, "TauCeti.Base", "TauCeti.Missing", 1), false},
		{"missing module", strings.Replace(good, "module\n", "", 1), false},
		{"import before module", strings.Replace(good, "module\npublic import TauCeti.Base", "public import TauCeti.Base\nmodule", 1), false},
		{"private import", strings.Replace(good, "public import", "import", 1), false},
		{"late import", strings.Replace(good, "/-! sorry", "namespace Test\npublic import TauCeti.Base\n/-! sorry", 1), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := g.validate(tc.text, "foo", item)
			if (err == nil) != tc.accept {
				t.Fatalf("error = %v, accept = %t", err, tc.accept)
			}
		})
	}
}

func TestGenerateSubmissionQuality(t *testing.T) {
	item := roadmapItem{ID: "n", Node: &roadmapNode{LeanHome: "TauCeti/Algebra/Fixture.lean", RoadmapRefs: []string{"ref"}}}
	good := "module\npublic import TauCeti.Base\nnamespace TauCeti.Algebra\n/-- n ref -/\ntheorem foo : P := sorry\n"
	file := "/work/tauceti/TauCeti/Algebra/foo.lean"
	cases := []struct{ name, text, file, tactic, diagnostic, region, want string }{
		{name: "simp", tactic: "simp", want: "trivial: simp"},
		{name: "aesop", tactic: "aesop", want: "trivial: aesop"},
		{name: "exact", tactic: "exact?", want: "trivial: exact?"},
		{name: "existing lemma", tactic: "exact?", region: "4:2: information: Try this:\n  [apply] exact Set.mem_centralizer_iff h\n", want: "restates Set.mem_centralizer_iff"},
		{name: "nlinarith", tactic: "nlinarith", want: "trivial: nlinarith"},
		{name: "unused", diagnostic: "unused variable `h`", want: "every hypothesis must be used"},
		{name: "bad path", file: "/work/tauceti/TauCeti/AgentOS/foo.lean", want: "path or namespace outside roadmap area"},
		{name: "wrong area", file: "/work/tauceti/TauCeti/Analysis/foo.lean", want: "path outside roadmap lean_home"},
		{name: "bad namespace", text: strings.Replace(good, "TauCeti.Algebra\n", "Sketch05\n", 1), want: "namespace outside roadmap area"},
		{name: "closed namespace", text: strings.Replace(good, "/-- n ref -/", "end TauCeti.Algebra\n/-- n ref -/", 1), want: "accepted"},
		{name: "accepted", want: "accepted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text := tc.text
			if text == "" {
				text = good
			}
			p := tc.file
			if p == "" {
				p = file
			}
			node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req checkRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if r.URL.Path == "/elab" {
					result := elabResult{Outcome: "sorry_only"}
					if tc.diagnostic != "" {
						result.Diagnostics = []elabDiagnostic{{Severity: "warning", Message: tc.diagnostic}}
					}
					_ = json.NewEncoder(w).Encode(result)
					return
				}
				accepted := tc.tactic != "" && strings.HasSuffix(req.Text, "by "+tc.tactic+"\n")
				_ = json.NewEncoder(w).Encode(checkResult{Accepted: accepted, Outcome: "error", Region: tc.region})
			})
			out := t.TempDir()
			tasks, err := os.Create(filepath.Join(out, "tasks"))
			if err != nil {
				t.Fatal(err)
			}
			defer tasks.Close()
			run := &runState{opts: runOptions{project: *tauCetiSpec(t).Project, out: out, leanURL: "http://node", nodeHTTP: &http.Client{Transport: testTransport{node}}}, checks: map[string]*checkWait{}, world: &World{files: map[string]string{}}}
			g := &generator{run: run, modules: map[string]bool{"TauCeti.Base": true}, names: map[string]bool{}, statements: map[string]bool{}, perItem: map[string]int{}, rejections: map[string]int{}, tasks: tasks}
			position := 0
			got := g.submit(context.Background(), item, p, text, "foo", true, nil, "medium", &position)
			if tc.want != "accepted" {
				tc.want = "rejected: " + tc.want
			}
			if got != tc.want && !(strings.HasPrefix(tc.want, "rejected: ") && strings.HasPrefix(got, tc.want+":")) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRoadmapAreaInference(t *testing.T) {
	project := tauCetiSpec(t).Project
	text := "namespace TauCeti.Algebra\ntheorem foo : True := sorry\n"
	for _, tc := range []struct {
		item roadmapItem
		want string
	}{
		{roadmapItem{File: "TauCetiRoadmap/Algebra/README.md"}, ""},
		{roadmapItem{File: "Roadmap.lean"}, "roadmap area unavailable"},
		{roadmapItem{File: "TauCetiRoadmap/Algebra/README.md", LeanHome: "TauCeti/Analysis/Fixture.lean"}, "path outside roadmap lean_home"},
	} {
		err := project.validateArea(text, "foo", "/work/tauceti/TauCeti/Algebra/foo.lean", tc.item)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Fatalf("item %+v: %v", tc.item, err)
		}
	}
}

func TestStatementHashAndDedupeFile(t *testing.T) {
	first := "theorem alpha {α : Type} (x y : α) (h : x = y) : P α x y h := sorry"
	renamed := "theorem beta {β:Type} (a b:β) (w:a=b): P β a b w := sorry"
	different := "theorem beta {β:Type} (a b:β) (w:a=b): P β b a w := sorry"
	if statementHash(first) == "" || statementHash(first) != statementHash(renamed) {
		t.Fatal("renamed binders should match")
	}
	if statementHash("theorem a (x : Nat) (h : ∀ x, P x) : Q := sorry") == statementHash("theorem b (y : Nat) (h : ∀ y, P y) : Q := sorry") {
		t.Fatal("nested binder spelling should remain distinct")
	}
	if statementHash(first) == statementHash(different) {
		t.Fatal("different statement matched")
	}
	file := filepath.Join(t.TempDir(), "ACCEPTED.jsonl")
	row, _ := json.Marshal(map[string]string{"file": first, "decl": "alpha"})
	if err := os.WriteFile(file, append(row, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	hashes := map[string]bool{}
	if err := loadDedupeFile(file, hashes); err != nil {
		t.Fatal(err)
	}
	if !hashes[statementHash(renamed)] {
		t.Fatal("accepted file failed to index")
	}
	if err := os.WriteFile(file, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadDedupeFile(file, hashes); err == nil {
		t.Fatal("invalid row should fail")
	}
}

func TestGenerateRejectsNormalizedDuplicates(t *testing.T) {
	node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elab" {
			_ = json.NewEncoder(w).Encode(elabResult{Outcome: "sorry_only"})
			return
		}
		_ = json.NewEncoder(w).Encode(checkResult{Outcome: "error"})
	})
	out := t.TempDir()
	tasks, err := os.Create(filepath.Join(out, "tasks"))
	if err != nil {
		t.Fatal(err)
	}
	defer tasks.Close()
	run := &runState{opts: runOptions{project: *tauCetiSpec(t).Project, out: out, leanURL: "http://node", nodeHTTP: &http.Client{Transport: testTransport{node}}}, checks: map[string]*checkWait{}, world: &World{files: map[string]string{}}}
	g := &generator{run: run, modules: map[string]bool{"TauCeti.Base": true}, names: map[string]bool{}, statements: map[string]bool{}, perItem: map[string]int{}, rejections: map[string]int{}, tasks: tasks}
	item := roadmapItem{ID: "n", Node: &roadmapNode{LeanHome: "TauCeti/Algebra/Fixture.lean", RoadmapRefs: []string{"ref"}}}
	mk := func(name, signature string) string {
		return "module\npublic import TauCeti.Base\nnamespace TauCeti.Algebra\n/-- n ref -/\ntheorem " + name + signature + " := sorry\n"
	}
	pos := 0
	submit := func(name, signature string) string {
		return g.submit(context.Background(), item, "/work/tauceti/TauCeti/Algebra/"+name+".lean", mk(name, signature), name, true, nil, "medium", &pos)
	}
	if got := submit("first", " (x : Nat) : P x"); got != "accepted" {
		t.Fatal(got)
	}
	if got := submit("second", " (y:Nat): P y"); got != "rejected: duplicate declaration or statement" {
		t.Fatal(got)
	}
	g.hashes = map[string]bool{statementHash("theorem old (z : Nat) : Q z := sorry"): true}
	if got := submit("third", " (w : Nat) : Q w"); got != "rejected: duplicate declaration or statement" {
		t.Fatal(got)
	}
}

func TestTargetModulePrecedence(t *testing.T) {
	project := tauCetiSpec(t).Project
	input := filepath.Join(t.TempDir(), "nodes.jsonl")
	if err := os.WriteFile(input, []byte(`{"id":"n","status":"open","target_module":"TauCeti.Algebra.New","problems":[]}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	items, err := project.readItems(input, false)
	if err != nil || len(items) != 1 {
		t.Fatalf("read target-module-only node: %v", err)
	}
	item := items[0]
	item.Node.LeanHome = "TauCeti/Old/Fixture.lean"
	if got := project.allowedHome(item); got != "TauCeti/Algebra" {
		t.Fatal(got)
	}
	if got := project.areaInstructions(item); !strings.Contains(got, "/work/tauceti/TauCeti/Algebra/New.lean") || !strings.Contains(got, "sibling files") {
		t.Fatal(got)
	}
	text := "namespace TauCeti.Algebra.New\ntheorem foo : P := sorry\n"
	if err := project.validateArea(text, "foo", "/work/tauceti/TauCeti/Algebra/New.lean", item); err != nil {
		t.Fatal(err)
	}
	if err := project.validateArea(text, "foo", "/work/tauceti/TauCeti/Old/foo.lean", item); err == nil {
		t.Fatal("accepted old home")
	}
}

func TestRoadmapFileAreaAndNamespaces(t *testing.T) {
	project := tauCetiSpec(t).Project
	item := roadmapItem{Node: &roadmapNode{LeanHome: "TauCeti/Algebra/Jordan/Annihilator.lean"}}
	const dir = "/work/tauceti/TauCeti/Algebra/Jordan/"
	if got := project.allowedHome(item); got != "TauCeti/Algebra/Jordan" {
		t.Fatalf("allowed directory = %q", got)
	}
	for _, tc := range []struct {
		name, file, text, decl string
		accept                 bool
	}{
		{"roadmap file", dir + "Annihilator.lean", "namespace TauCeti\ntheorem foo : P := sorry\n", "foo", true},
		{"sibling and root declaration", dir + "Sibling.lean", "theorem dotProduct_ofMatrix_symm_star_mul : P := sorry\n", "dotProduct_ofMatrix_symm_star_mul", true},
		{"subdirectory", dir + "Sub/Foo.lean", "theorem foo : P := sorry\n", "foo", true},
		{"outside", "/work/tauceti/TauCeti/Algebra/Outside.lean", "theorem foo : P := sorry\n", "foo", false},
		{"traversal", dir + "../Outside.lean", "theorem foo : P := sorry\n", "foo", false},
		{"Sketch namespace", dir + "Sibling.lean", "namespace Sketch05\ntheorem foo : P := sorry\n", "foo", false},
		{"AgentOS namespace", dir + "Sibling.lean", "namespace AgentOS\ntheorem foo : P := sorry\n", "foo", false},
		{"empty namespace", dir + "Sibling.lean", "namespace\ntheorem foo : P := sorry\n", "foo", false},
		{"root namespace", dir + "Sibling.lean", "namespace _root_\ntheorem foo : P := sorry\n", "foo", false},
		{"root qualified declaration", dir + "Sibling.lean", "theorem _root_.foo : P := sorry\n", "_root_.foo", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := project.validateArea(tc.text, tc.decl, tc.file, item)
			if (err == nil) != tc.accept {
				t.Fatalf("error = %v, accept = %t", err, tc.accept)
			}
		})
	}
	gen4 := roadmapItem{LeanHome: "TauCeti/Algebra/Jordan/FormallyReal.lean"}
	if err := project.validateArea("namespace TauCeti\ntheorem isFormallyReal_iff_pair_and_sumSq : P := sorry\n", "isFormallyReal_iff_pair_and_sumSq", dir+"FormallyReal.lean", gen4); err != nil {
		t.Fatalf("gen4 item rejected: %v", err)
	}
}

func TestGenerateProbeReportsNodeHTTPError(t *testing.T) {
	item := roadmapItem{ID: "n", Node: &roadmapNode{LeanHome: "TauCeti/Algebra/Fixture.lean", RoadmapRefs: []string{"ref"}}}
	text := "module\npublic import TauCeti.Base\nnamespace TauCeti.Algebra\n/-- n ref -/\ntheorem foo : P := sorry\n"
	node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/elab" {
			_ = json.NewEncoder(w).Encode(elabResult{Outcome: "sorry_only"})
			return
		}
		http.Error(w, "missing secret", http.StatusUnauthorized)
	})
	r := &runState{opts: runOptions{project: *tauCetiSpec(t).Project, leanURL: "http://node", nodeHTTP: &http.Client{Transport: testTransport{node}}}, checks: map[string]*checkWait{}}
	g := &generator{run: r, modules: map[string]bool{"TauCeti.Base": true}}
	position := 0
	got := g.submit(context.Background(), item, "/work/tauceti/TauCeti/Algebra/foo.lean", text, "foo", true, nil, "medium", &position)
	want := "tool error: triviality probe failed; retry submit_problem: exact?: node: HTTP 401 Unauthorized: missing secret"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestGenerateAnnihilatorPathAndFeedback(t *testing.T) {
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
	item := `{"id":"N-EJA-annihilator","status":"open","lean_home":"TauCeti/Algebra/Jordan/Annihilator.lean","roadmap_refs":["TauCetiRoadmap/RepresentationTheory/LieHighestWeight/README.md:L2410-L2414"],"problems":[{"sketch":"Annihilator","kind":"lemma"}]}`
	if err := os.WriteFile(items, []byte(item+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const home = "/work/tauceti/TauCeti/Algebra/Jordan"
	const ns = "TauCeti"
	const ref = "TauCetiRoadmap/RepresentationTheory/LieHighestWeight/README.md:L2410-L2414"
	wrong := "/work/tauceti/TauCeti/Algebra/Outside.lean"
	correct := home + "/Annihilator.lean"
	makeText := func(namespace string) string {
		return "module\npublic import TauCeti.Base\nnamespace " + namespace + "\n/-- N-EJA-annihilator " + ref + " -/\ntheorem annihilatorTest : Nat → Nat := sorry\n"
	}
	var rules []fakeRule
	add := func(tool string, args any) {
		b, _ := json.Marshal(args)
		rules = append(rules, fakeRule{Turn: len(rules) + 1, Tool: tool, Arguments: b})
	}
	for _, tool := range []string{"edit_file", "lean_elab", "submit_problem"} {
		add(tool, map[string]any{"path": "missing.lean", "decl": "annihilatorTest"})
	}
	add("bash", map[string]any{"command": "cat > " + wrong + " <<'EOF'\n" + makeText(ns) + "EOF"})
	add("lean_elab", map[string]any{"path": wrong, "decl": "annihilatorTest"})
	add("submit_problem", map[string]any{"path": wrong, "decl": "annihilatorTest", "sketch_index": 0, "difficulty": "medium", "ladder_position": 0})
	add("bash", map[string]any{"command": "cat > " + correct + " <<'EOF'\n" + makeText("Sketch05") + "EOF"})
	add("lean_elab", map[string]any{"path": correct, "decl": "annihilatorTest"})
	add("submit_problem", map[string]any{"path": correct, "decl": "annihilatorTest", "sketch_index": 0, "difficulty": "medium", "ladder_position": 0})
	add("edit_file", map[string]any{"path": correct, "old_string": "namespace Sketch05\n", "new_string": "namespace " + ns + "\n"})
	add("lean_elab", map[string]any{"path": correct, "decl": "annihilatorTest"})
	add("submit_problem", map[string]any{"path": correct, "decl": "annihilatorTest", "sketch_index": 0, "difficulty": "medium", "ladder_position": 0})
	add("finish", map[string]any{"summary": "done"})
	model := newFakeAPI(rules, fakeChaos{})
	var prompt string
	modelHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]json.RawMessage
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if err := json.Unmarshal(data, &req); err != nil {
			t.Error(err)
			return
		}
		if prompt == "" {
			prompt = string(req["messages"])
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		model.ServeHTTP(w, r)
	})
	node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elab" {
			_ = json.NewEncoder(w).Encode(elabResult{Outcome: "sorry_only"})
			return
		}
		_ = json.NewEncoder(w).Encode(checkResult{Outcome: "error", ErrorCount: 1})
	})
	key := filepath.Join(dir, "key")
	if err := os.WriteFile(key, []byte("test-key"), 0600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	o := runOptions{tasks: items, image: image, out: out, keyFile: key, model: "mock", leanURL: "http://node", baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{modelHandler}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, maxTokens: 1024, maxTurns: 20, budget: 1, allowPeak: true}
	if err := runTauCetiGeneration(t, o); err != nil {
		journal, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
		t.Fatalf("%v: %s", err, journal)
	}
	for _, want := range []string{correct, home, "sibling files", "any namespace", "not available in the image", "mkdir -p", "relative", ref} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q: %s", want, prompt)
		}
	}
	journal, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var results []string
	for _, line := range strings.Split(strings.TrimSpace(string(journal)), "\n") {
		var entry struct{ Event, Tool, Result string }
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Event == "tool" && (strings.Contains(entry.Result, "file not found") || strings.Contains(entry.Result, "outside roadmap")) {
			results = append(results, entry.Result)
		}
	}
	if len(results) != 5 {
		t.Fatalf("expected three missing-file and two area errors, got %q", results)
	}
	for i, result := range results {
		for _, want := range []string{correct, home, "sibling files", "any namespace", "received path", "namespace", "annihilatorTest"} {
			if !strings.Contains(result, want) {
				t.Errorf("result %d missing %q: %s", i, want, result)
			}
		}
	}
	if !strings.Contains(results[0], `/work/tauceti/missing.lean`) || !strings.Contains(results[3], wrong) || !strings.Contains(results[4], `Sketch05`) {
		t.Fatalf("missing received values: %q", results)
	}
	data, err := os.ReadFile(filepath.Join(out, "tasks-gen.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"node_id":"N-EJA-annihilator"`) {
		t.Fatalf("not accepted: %s\njournal: %s", data, journal)
	}
}

func TestRoadmapReferenceAvailability(t *testing.T) {
	project := tauCetiSpec(t).Project
	world := &World{files: map[string]string{"/work/tauceti/TauCetiRoadmap/A/README.md": "contents"}, dirs: map[string][]string{}}
	world.index()
	item := roadmapItem{Node: &roadmapNode{RoadmapRefs: []string{"TauCetiRoadmap/A/README.md:L1-L2", "TauCetiRoadmap/B/README.md:L3"}}}
	got := project.roadmapReferenceInstructions(NewFS(world), item)
	for _, want := range []string{`"TauCetiRoadmap/A/README.md:L1-L2" is available`, `"TauCetiRoadmap/B/README.md:L3" is not available in the image`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q: %s", want, got)
		}
	}
}
