package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGenerateKilledAndResumed(t *testing.T) {
	if os.Getenv("AGENTOS_GENERATE_CLI_HELPER") == "1" {
		os.Args = append([]string{"agentos"}, os.Args[3:]...)
		main()
		os.Exit(0)
	}
	fixture, err := os.ReadFile("testdata/generate-node.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var node roadmapNode
	if err := json.Unmarshal(fixture, &node); err != nil {
		t.Fatal(err)
	}
	node.ID, node.Problems = "N-complete", []roadmapSketch{}
	completed, _ := json.Marshal(node)
	node.ID, node.Status = "N-skipped", "done"
	skipped, _ := json.Marshal(node)
	items, image := generateTestInputs(t, string(completed)+"\n"+string(skipped)+"\n"+string(fixture))
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	key, secret := filepath.Join(dir, "key"), filepath.Join(dir, "node-secret")
	const keyText = "fixture-api-key"
	const secretText = `fixture-node-secret-with-\-escaped-character`
	for name, value := range map[string]string{key: keyText, secret: secretText} {
		if err := os.WriteFile(name, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-AgentOS-Secret") != secretText {
			t.Error("invalid node credential")
		}
		if r.URL.Path == "/elab" {
			json.NewEncoder(w).Encode(elabResult{Outcome: "sorry_only"})
			return
		}
		json.NewEncoder(w).Encode(checkResult{Outcome: "error", ErrorCount: 1})
	}))
	defer server.Close()

	rule := func(turn int, tool string, args any) fakeRule {
		raw, _ := json.Marshal(args)
		return fakeRule{Turn: turn, Tool: tool, Arguments: raw}
	}
	const base = "/work/tauceti/TauCeti/Algebra/Generated/"
	write := func(turn int, name, signature string, echoSecrets bool) fakeRule {
		text := "module\npublic import TauCeti.Base\nnamespace TauCeti.Algebra.Generated\n/-- N-fixture TauCetiRoadmap/Algebra/README.md:L1-L2 -/\ntheorem " + name + " " + signature + " := sorry\n"
		command := "cat > " + base + name + ".lean <<'EOF'\n" + text + "EOF\n"
		if echoSecrets {
			command += "echo '" + keyText + "' '" + secretText + "'"
		}
		return rule(turn, "bash", map[string]string{"command": command})
	}
	elab := func(turn int, name string) fakeRule {
		return rule(turn, "lean_elab", map[string]string{"path": base + name + ".lean", "decl": name})
	}
	submit := func(turn int, name string, index int) fakeRule {
		return rule(turn, "submit_problem", map[string]any{"path": base + name + ".lean", "decl": name, "sketch_index": index, "difficulty": "medium", "ladder_position": index})
	}
	finish := rule(0, "finish", map[string]string{"summary": "done"})
	first := newFakeAPI([]fakeRule{
		write(1, "firstAccepted", "(a : Nat) : a = a", true), elab(2, "firstAccepted"), submit(3, "firstAccepted", 0),
		rule(4, "skip_sketch", map[string]any{"sketch_index": 1, "reason": "missing definition"}),
	}, fakeChaos{})
	second := newFakeAPI([]fakeRule{
		write(1, "renamedDuplicate", "(b : Nat) : b = b", false), elab(2, "renamedDuplicate"), submit(3, "renamedDuplicate", 2),
		write(4, "secondAccepted", "(a : Bool) : a = a", false), elab(5, "secondAccepted"), submit(6, "secondAccepted", 2), finish,
	}, fakeChaos{})
	complete := newFakeAPI([]fakeRule{finish}, fakeChaos{})
	blocked := make(chan struct{})
	var resumed atomic.Bool
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+keyText {
			t.Error("invalid model credential")
		}
		data, err := io.ReadAll(r.Body)
		var req fakeRequest
		if err != nil || json.Unmarshal(data, &req) != nil || len(req.Messages) < 2 {
			t.Error("invalid fake model request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		prompt := req.Messages[1].Content
		switch {
		case strings.Contains(prompt, "N-complete"):
			if resumed.Load() {
				t.Error("completed item was dispatched again")
			}
			complete.ServeHTTP(w, r)
		case strings.Contains(prompt, "N-skipped"):
			t.Error("skipped item was dispatched")
			w.WriteHeader(http.StatusBadRequest)
		case resumed.Load():
			if !strings.Contains(prompt, "Continue at index 2") {
				t.Error("resume did not describe the accepted and skipped sketches")
			}
			second.ServeHTTP(w, r)
		default:
			_, turn, _ := fakeTask(req.Messages)
			if turn == 5 {
				close(blocked)
				<-r.Context().Done()
				return
			}
			first.ServeHTTP(w, r)
		}
	}))
	defer model.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cli := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestGenerateKilledAndResumed$", "--"}, args...)...)
		cmd.Env = append(os.Environ(), "AGENTOS_GENERATE_CLI_HELPER=1")
		return cmd
	}
	cmd := cli("generate", "--spec", tauCetiSpecFile, "--no-sandbox", "--items", items, "--image", image, "--out", out, "--base-url", model.URL, "--lean-url", server.URL, "--key-file", key, "--node-secret-file", secret, "--provider", "fixture-provider", "--model", "fixture-model", "--budget-usd", "1")
	var childOutput bytes.Buffer
	cmd.Stdout, cmd.Stderr = &childOutput, &childOutput
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	select {
	case <-blocked:
	case <-ctx.Done():
		_ = cmd.Wait()
		t.Fatalf("generate did not reach the interrupt point: %s", &childOutput)
	}
	if output, err := cli("generate", "--spec", tauCetiSpecFile, "--no-sandbox", "--resume", out).CombinedOutput(); err == nil || !bytes.Contains(output, []byte("lock generate output")) {
		t.Fatalf("concurrent resume did not reject the active writer: %v\n%s", err, output)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	resumed.Store(true)
	tasks := filepath.Join(out, "tasks-gen.jsonl")
	journalPath := filepath.Join(out, "journal.jsonl")
	gzipPath := filepath.Join(out, "transcripts", "N-fixture", "1.jsonl.gz")
	before, err := os.ReadFile(tasks)
	if err != nil || bytes.Count(before, []byte("\n")) != 1 {
		t.Fatalf("missing committed row before resume: %s %v", before, err)
	}
	appendTail := func(name string, tail []byte) {
		t.Helper()
		f, err := os.OpenFile(name, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(tail); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	appendTail(tasks, []byte(`{"statement_hash":"torn`))
	appendTail(journalPath, []byte(`{"event":"torn`))
	appendTail(gzipPath, []byte{0x1f, 0x8b, 8})
	if output, err := cli("report", "--json", out).CombinedOutput(); err != nil {
		t.Fatalf("report before resume: %v\n%s", err, output)
	} else {
		var report runReport
		if err := json.Unmarshal(output, &report); err != nil || report.Accepted != 1 || report.Reconciliation.HTTPPending != 1 {
			t.Fatalf("report must count only complete rows before resume: %v\n%s", err, output)
		}
	}
	if output, err := cli("generate", "--spec", tauCetiSpecFile, "--no-sandbox", "--resume", out, "--model", "wrong-model").CombinedOutput(); err == nil || !bytes.Contains(output, []byte("options or input files do not match")) {
		t.Fatalf("resume accepted mismatched model: %v\n%s", err, output)
	}
	if output, err := cli("generate", "--spec", tauCetiSpecFile, "--no-sandbox", "--resume", out).CombinedOutput(); err != nil {
		t.Fatalf("resume: %v\n%s", err, output)
	}
	after, err := os.ReadFile(tasks)
	if err != nil || !bytes.HasPrefix(after, before) || bytes.Count(after, []byte("\n")) != 2 ||
		bytes.Count(after, []byte(`"model":"fixture-model"`)) != 2 || bytes.Count(after, []byte(`"provider":"fixture-provider"`)) != 2 ||
		bytes.Count(after, []byte(`"generator":"agentos-fixture-provider"`)) != 2 || !bytes.Contains(after, []byte("secondAccepted")) || bytes.Contains(after, []byte("renamedDuplicate")) {
		t.Fatalf("incorrect persisted rows: %s %v", after, err)
	}
	journal, err := os.ReadFile(journalPath)
	if err != nil || bytes.Count(journal, []byte(`"event":"skipped_node"`)) != 1 || bytes.Count(journal, []byte(`"event":"skipped_sketch"`)) != 1 ||
		!bytes.Contains(journal, []byte("duplicate declaration or statement")) || !bytes.Contains(journal, []byte(`"commands":["cat","echo"]`)) {
		t.Fatalf("unexpected resumed journal: %s %v", journal, err)
	}
	f, err := os.Open(gzipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	transcript, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer transcript.Close()
	raw, err := io.ReadAll(transcript)
	if err != nil || !bytes.Contains(raw, []byte(`"commands":["cat","echo"]`)) || !bytes.Contains(raw, []byte("secondAccepted")) ||
		!bytes.Contains(raw, []byte("[redacted]")) || bytes.Contains(raw, []byte("fixture-api-key")) || bytes.Contains(raw, []byte("fixture-node-secret")) ||
		bytes.Contains(journal, []byte("fixture-api-key")) || bytes.Contains(journal, []byte("fixture-node-secret")) {
		t.Fatalf("transcript or journal failed to preserve redacted shell history: %v", err)
	}
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		if !json.Valid(line) {
			t.Fatalf("transcript contains invalid JSON")
		}
	}
	jsonReport, err := cli("report", "--json", out).CombinedOutput()
	if err != nil {
		t.Fatalf("report: %v\n%s", err, jsonReport)
	}
	var report runReport
	if err := json.Unmarshal(jsonReport, &report); err != nil {
		t.Fatal(err)
	}
	c := report.Reconciliation
	if report.Mode != "generate" || report.Accepted != 2 || report.Spent <= 0 || report.CostPerAcceptedProblem == nil || *report.CostPerAcceptedProblem != report.Spent/2 ||
		len(report.Failures) != 0 || c.HTTPUnknownCrash != 1 || c.HTTPPending != 0 || c.AttemptsInterrupted != 1 || c.AttemptsFinished != 2 || c.AttemptsPending != 0 {
		t.Fatalf("unexpected generate report: %s", jsonReport)
	}
	if output, err := cli("generate", "--spec", tauCetiSpecFile, "--no-sandbox", "--resume", out).CombinedOutput(); err != nil {
		t.Fatalf("resume finished run: %v\n%s", err, output)
	}
	if output, err := cli("report", "--json", out).CombinedOutput(); err != nil || !bytes.Equal(output, jsonReport) {
		t.Fatalf("resume changed a finished report: %v\n%s", err, output)
	}
	t.Logf("CLI report mode=%s, accepted=%d, cost per accepted problem=$%.9f, failure classes=%v, interrupted HTTP requests=%d", report.Mode, report.Accepted, *report.CostPerAcceptedProblem, report.Failures, c.HTTPUnknownCrash)
}

func TestGenerateLegacyResume(t *testing.T) {
	const legacyItem = `"file":"Roadmap.lean","line_start":1,`
	for _, tc := range []struct{ name, fields, home string }{
		{"legacy directory", legacyItem + `"lean_home":"TauCeti/Algebra"`, "TauCeti/Algebra"},
		{"Forge file", legacyItem + `"lean_home":"TauCeti/Algebra/Fixture.lean"`, "TauCeti/Algebra/Fixture/lean"},
		{"Forge target module", legacyItem + `"lean_home":"TauCeti/Analysis/Other.lean","target_module":"TauCeti.Algebra.Fixture"`, "TauCeti/Algebra/Fixture"},
		{"Forge dotted node", `"status":"open","lean_home":"TauCeti.Algebra.Fixture.lean","problems":[{"sketch":"Fixture theorem"}]`, "TauCeti/Algebra/Fixture/lean"},
		{"Forge mixed node", `"status":"open","lean_home":"TauCeti.Algebra/Fixture.lean","problems":[{"sketch":"Fixture theorem"}]`, "TauCeti/Algebra/Fixture/lean"},
		{"file with dotted directory", `"status":"open","lean_home":"TauCeti/Algebra.Fixture/Problems.lean","problems":[{"sketch":"Fixture theorem"}]`, "TauCeti/Algebra.Fixture"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testGenerateLegacyResume(t, tc.fields, tc.home)
		})
	}
}

func testGenerateLegacyResume(t *testing.T, fields, home string) {
	t.Helper()
	item := `{"id":"old-item",` + fields + `}`
	items, image := generateTestInputs(t, item+"\n")
	out := t.TempDir()
	journal := `{"event":"run_start","run":"old-generate","ts":"2026-01-01T00:00:00Z","mode":"generate","task_count":1}
{"event":"request","task":"old-item","cost":0.25}
{"event":"task_end","task":"old-item","outcome":"finished"}
`
	if err := os.WriteFile(filepath.Join(out, "journal.jsonl"), []byte(journal), 0600); err != nil {
		t.Fatal(err)
	}
	text := "module\npublic import TauCeti.Base\n/-- old-item Roadmap.lean:1 -/\ntheorem oldLemma : Nat = Nat := sorry\n"
	problem := home + "/oldLemma.lean"
	row, _ := json.Marshal(map[string]any{"id": "old-item-oldLemma", "roadmap_ref": json.RawMessage(item), "decl": "oldLemma", "path": problem, "file": text, "statement_hash": statementHash(text)})
	row = append(row, '\n')
	path := filepath.Join(out, "tasks-gen.jsonl")
	if err := os.WriteFile(path, row, 0600); err != nil {
		t.Fatal(err)
	}
	o := runOptions{tasks: items, image: image, resume: out, model: "original-model", baseURL: "http://model", nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, maxTokens: 1024, maxTurns: 10, budget: 1}
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		t.Error("legacy completed item was dispatched")
		w.WriteHeader(http.StatusBadRequest)
	})}}
	if err := runTauCetiGeneration(t, o); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, row) {
		t.Fatalf("legacy row changed: %s %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(out, "problems", "old-item", filepath.FromSlash(problem))); err != nil || string(got) != text {
		t.Fatalf("missing materialized problem: %s %v", got, err)
	}
	report, err := readReport(out)
	if err != nil || report.Mode != "generate" || report.Accepted != 1 || report.Spent != 0.25 || len(report.Failures) != 0 {
		t.Fatalf("legacy report: %+v %v", report, err)
	}
	flags, err := generateResumeFlags(out)
	if err != nil || flags["model"] != o.model {
		t.Fatalf("legacy resume did not capture options: %v %v", flags, err)
	}
	if flags["lean-timeout"] != "2m0s" {
		t.Errorf("default generation Lean timeout = %v, want 2m0s", flags["lean-timeout"])
	}
}

func TestPlainRunOwnsJournal(t *testing.T) {
	for _, name := range []string{"completed", "active_fresh", "active_resume"} {
		t.Run(name, func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			secret := filepath.Join(t.TempDir(), "node-secret")
			if err := os.WriteFile(secret, []byte(strings.Repeat("a", 32)), 0600); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(t.TempDir(), "out")
			api := newFakeAPI([]fakeRule{
				{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
				{Turn: 2, Tool: "lean_check"},
				{Turn: 3, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
			}, fakeChaos{})
			var requests atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			releaseOwner := sync.OnceFunc(func() { close(release) })
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && requests.Add(1) == 1 && name != "completed" {
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				api.ServeHTTP(w, r)
			}))
			defer model.Close()
			node := httptest.NewServer(fakeLean())
			defer node.Close()
			fresh := func(dir string) error {
				return parseRun([]string{"--no-sandbox", "--check-mode", "lean", "--out", dir,
					"--image", image, "--tasks", tasks, "--key-file", key, "--base-url", model.URL,
					"--lean-url", node.URL, "--node-secret-file", secret, "--budget-usd", "1",
					"--max-turns", "3", "--attempt-timeout", "15s"})
			}
			resume := func() error { return parseSpecCommand("resume", []string{out, "--no-sandbox"}) }
			readJournal := func(dir string) []byte {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(dir, "journal.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			assertCompleted := func(dir string) {
				t.Helper()
				journal := readJournal(dir)
				if bytes.Count(journal, []byte(`"event":"run_start"`)) != 1 ||
					!bytes.Contains(journal, []byte(`"event":"run_end"`)) ||
					!bytes.Contains(journal, []byte(`"outcome":"accepted"`)) {
					t.Fatalf("expected one completed, accepted run in %s: %s", dir, journal)
				}
			}

			var ownerErr error
			var ownerDone chan struct{}
			if name == "completed" {
				if err := fresh(out); err != nil {
					t.Fatal(err)
				}
				assertCompleted(out)
			} else {
				ownerDone = make(chan struct{})
				go func() {
					defer close(ownerDone)
					ownerErr = fresh(out)
				}()
				defer func() { releaseOwner(); <-ownerDone }()
				select {
				case <-started:
				case <-ownerDone:
					t.Fatalf("owner exited before inference: %v", ownerErr)
				case <-time.After(5 * time.Second):
					t.Fatal("owner did not reach inference")
				}
			}

			before, calls := readJournal(out), requests.Load()
			want := "already locked"
			if name == "completed" {
				want = "use agentos resume"
			}
			var err error
			if name == "active_resume" {
				err = resume()
			} else {
				err = fresh(out)
			}
			after := readJournal(out)
			starts := bytes.Count(after, []byte(`"event":"run_start"`))
			if extra := requests.Load() - calls; err == nil || !strings.Contains(err.Error(), want) ||
				starts != 1 || !bytes.Equal(before, after) || extra != 0 {
				t.Fatalf("competing run must refuse with %q, preserve journal bytes and make no inference calls: err=%v, run_start=%d, unchanged=%t, extra inference calls=%d",
					want, err, starts, bytes.Equal(before, after), extra)
			}

			if ownerDone != nil {
				// An empty directory is usable while another directory has an active writer.
				independent := t.TempDir()
				if err := fresh(independent); err != nil {
					t.Fatal(err)
				}
				assertCompleted(independent)
				releaseOwner()
				<-ownerDone
				if ownerErr != nil {
					t.Fatal(ownerErr)
				}
				assertCompleted(out)
				calls := requests.Load()
				if err := resume(); err != nil {
					t.Fatal(err)
				}
				assertCompleted(out)
				if got := requests.Load() - calls; got != 0 || !bytes.Contains(readJournal(out), []byte(`"event":"run_resume"`)) {
					t.Fatalf("resume should reuse the completed attempt, got %d new inference calls", got)
				}
			}
		})
	}
}

func TestResumeCompletedAndInterrupted(t *testing.T) {
	for _, mode := range []string{"lean", "review"} {
		t.Run(mode, func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 2)
			out := filepath.Join(t.TempDir(), "out")
			api := newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}}, fakeChaos{})
			o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{api}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, checkMode: mode, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1}
			if err := runCommand(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			name := filepath.Join(out, "journal.jsonl")
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			// Simulate a kill immediately after task 1's request has been journaled.
			var prefix bytes.Buffer
			found := false
			for _, line := range bytes.Split(data, []byte("\n")) {
				if len(line) == 0 {
					continue
				}
				prefix.Write(line)
				prefix.WriteByte('\n')
				if bytes.Contains(line, []byte(`"event":"request"`)) && bytes.Contains(line, []byte(`"task":"task001"`)) {
					found = true
					break
				}
			}
			if !found {
				t.Fatal("missing interrupted request")
			}
			if err := os.WriteFile(name, append(prefix.Bytes(), []byte(`{"partial":`)...), 0600); err != nil {
				t.Fatal(err)
			}
			before := api.snapshot().Requests
			o.resume = out
			if err := runCommand(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			if got := api.snapshot().Requests - before; got != 1 {
				t.Fatalf("got %d new requests; expected only interrupted attempt", got)
			}
			data, err = os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Count(data, []byte(`"event":"attempt_start"`)) != 3 || bytes.Count(data, []byte(`"event":"attempt_end"`)) != 2 || bytes.Count(data, []byte(`"event":"attempt_interrupted"`)) != 1 {
				t.Fatalf("bad journal: %s", data)
			}
			o.reviewMaxTurns, o.reviewMaxTokens = 8, 16384
			state, err := readResume(o)
			if err != nil {
				t.Fatal(err)
			}
			if state.spent <= 0 || state.usage.Completion == 0 || len(state.interrupted) != 0 || len(state.results) != 2 {
				t.Fatalf("bad replay: %+v", state)
			}
			report, err := readReport(out)
			if err != nil {
				t.Fatal(err)
			}
			if len(report.Tasks) != 2 || report.Sessions != 2 {
				t.Fatalf("bad report: %+v", report)
			}
			o.maxTurns++
			if err := runCommand(context.Background(), o); err == nil || !strings.Contains(err.Error(), "do not match") {
				t.Fatalf("changed options accepted: %v", err)
			}
		})
	}
}

func TestRunTranscriptAfterInterruption(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	const secret = "transcript-secret"
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(name, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	member := func(rows string) []byte {
		t.Helper()
		var data bytes.Buffer
		gz := gzip.NewWriter(&data)
		if _, err := io.WriteString(gz, rows); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		return data.Bytes()
	}
	decode := func(data []byte) []byte {
		t.Helper()
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		defer gz.Close()
		rows, err := io.ReadAll(gz)
		if err != nil {
			t.Fatalf("resumed transcript must read through physical EOF: %v", err)
		}
		return rows
	}
	write(key, []byte(secret))
	out := t.TempDir()
	o := runOptions{tasks: tasks, image: image, out: out, keyFile: key,
		baseURL: "http://model", checkMode: "review", lanes: 1, attempts: 1,
		maxTokens: 1024, maxTurns: 10, budget: 1}
	run := func(marker string, wantRequests int64) {
		t.Helper()
		args, err := json.Marshal(map[string]string{"status": "stuck", "summary": marker + " " + secret})
		if err != nil {
			t.Fatal(err)
		}
		api := newFakeAPI([]fakeRule{{Tool: "finish", Arguments: args}}, fakeChaos{})
		o.modelHTTP = &http.Client{Transport: testTransport{api}}
		err = runCommand(context.Background(), o)
		if wantRequests == 0 {
			if err == nil || !strings.Contains(err.Error(), "run failed for 1 task(s): task000") {
				t.Fatalf("expected a failed run, got %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		if got := api.snapshot().Requests; got != wantRequests {
			t.Fatalf("got %d model requests, want %d", got, wantRequests)
		}
	}
	run("initial", 1)
	journal := filepath.Join(out, "journal.jsonl")
	var interrupted []byte
	for _, line := range bytes.SplitAfter(read(journal), []byte("\n")) {
		interrupted = append(interrupted, line...)
		if bytes.Contains(line, []byte(`"event":"request"`)) {
			break
		}
	}
	if !bytes.Contains(interrupted, []byte(`"event":"request"`)) {
		t.Fatal("missing interrupted request")
	}
	o.resume = out
	name := filepath.Join(out, "transcripts", "task000", "1.jsonl.gz")
	archive := name + ".damaged"
	const aRows = "{\"row\":\"A1\"}\n{\"row\":\"A2\"}\n"
	a := member(aRows)
	b := member("{\"row\":\"B\"}\n")
	b = b[:len(b)-8]
	write(name, bytes.Join([][]byte{a, b}, nil))
	if err := os.Chmod(name, 0640); err != nil {
		t.Fatal(err)
	}
	resume := func(marker string, requests int64) {
		t.Helper()
		write(journal, interrupted)
		run(marker, requests)
	}
	checkResume := func(prefix []byte, marker string) []byte {
		t.Helper()
		data := read(name)
		raw := decode(data)
		if !bytes.HasPrefix(data, prefix) || !bytes.HasPrefix(raw, []byte(aRows)) {
			t.Fatal("repair changed the verified prefix")
		}
		if bytes.Contains(raw, []byte(`"row":"B"`)) || bytes.Contains(raw, []byte(secret)) {
			t.Fatal("readable transcript contains damaged rows or unredacted credentials")
		}
		reader := bytes.NewReader(data[len(prefix):])
		for _, want := range []struct{ kind, role string }{
			{"message", "system"}, {"message", "user"}, {"completion", "assistant"}, {"message", "tool"},
		} {
			gz, err := gzip.NewReader(reader)
			if err != nil {
				t.Fatal(err)
			}
			gz.Multistream(false)
			row, err := io.ReadAll(gz)
			gz.Close()
			if err != nil {
				t.Fatal(err)
			}
			var event struct {
				Type    string
				Message Message
			}
			if err := json.Unmarshal(row, &event); err != nil || event.Type != want.kind || event.Message.Role != want.role {
				t.Fatalf("unexpected %s/%s row: %s (%v)", want.kind, want.role, row, err)
			}
			if want.kind == "completion" && !bytes.Contains(row, []byte(marker+" [redacted]")) {
				t.Fatalf("missing redacted resumed completion %q", marker)
			}
		}
		if reader.Len() != 0 || bytes.Count(raw, []byte(marker+" [redacted]")) != 1 {
			t.Fatal("extra resumed records")
		}
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0640 {
			t.Fatalf("transcript access mode changed to %v", info.Mode())
		}
		return data
	}
	resume("record-C", 1)
	first := checkResume(a, "record-C")
	entries, err := os.ReadDir(archive)
	if err != nil || len(entries) != 1 {
		t.Fatalf("want one archived tail, got %v (%v)", entries, err)
	}
	firstArchive := filepath.Join(archive, entries[0].Name())
	if !bytes.Equal(read(firstArchive), b) {
		t.Fatal("archived tail differs from the damaged bytes")
	}
	damagedAgain := []byte{0x1f, 0x8b, 8}
	write(name, bytes.Join([][]byte{first, damagedAgain}, nil))
	resume("record-D", 1)
	checkResume(first, "record-D")
	entries, err = os.ReadDir(archive)
	if err != nil || len(entries) != 2 || !bytes.Equal(read(firstArchive), b) {
		t.Fatalf("subsequent interruption did not preserve both tails: %v (%v)", entries, err)
	}
	for _, entry := range entries {
		path := filepath.Join(archive, entry.Name())
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatalf("archived tail access mode is %v", info.Mode())
		}
		if path != firstArchive && !bytes.Equal(read(path), damagedAgain) {
			t.Fatal("second archived tail differs from the damaged bytes")
		}
	}

	assertRefused := func(source []byte, wantError string) {
		t.Helper()
		write(name, source)
		resume("refused", 0)
		if !bytes.Equal(read(name), source) {
			t.Fatal("failed repair changed the source")
		}
		if !bytes.Contains(read(journal), []byte(wantError)) {
			t.Fatalf("repair did not surface %q", wantError)
		}
	}
	corrupt := member("{\"row\":\"corrupt\"}\n")
	corrupt[len(corrupt)-8] ^= 1
	assertRefused(bytes.Join([][]byte{a, corrupt, a}, nil), "gzip: invalid checksum")
	assertRefused(bytes.Join([][]byte{a, []byte("bad")}, nil), "gzip: invalid header")
	// A truncated extra field can consume the later member before gzip reports EOF.
	extra := []byte{0x1f, 0x8b, 8, 4, 0, 0, 0, 0, 0, 0, 0xff, 0xff}
	assertRefused(bytes.Join([][]byte{a, extra, a}, nil), "contains a later gzip member")

	// An archive path occupied by a regular file forces preservation to fail.
	blockedOut := t.TempDir()
	o.out, o.resume = blockedOut, blockedOut
	journal = filepath.Join(blockedOut, "journal.jsonl")
	name = filepath.Join(blockedOut, "transcripts", "task000", "1.jsonl.gz")
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	write(name+".damaged", []byte("existing output"))
	assertRefused(bytes.Join([][]byte{a, b}, nil), "preserve damaged transcript tail")
}

func TestResumeCLIReusesOptions(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		golf, legacy, omitGolf bool
	}{
		{name: "default"},
		{name: "opt_in", golf: true},
		{name: "legacy_default", legacy: true},
		{name: "legacy_opt_in", golf: true, legacy: true},
		{name: "before_golf_flag", golf: true, legacy: true, omitGolf: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			out := filepath.Join(t.TempDir(), "out")
			api := newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}}, fakeChaos{})
			o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{api}}, checkMode: "review", lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, firstTokenTimeout: time.Minute, streamIdleTimeout: time.Minute, stallTimeout: time.Minute, reviewMaxTurns: 8, reviewMaxTokens: 16384, golf: tc.golf}
			if err := runCommand(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			if tc.legacy {
				name := filepath.Join(out, "journal.jsonl")
				data, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				_, legacySignature, err := resumeSignatures(o)
				if err != nil {
					t.Fatal(err)
				}
				firstLine, rest, _ := bytes.Cut(data, []byte("\n"))
				var start map[string]any
				if err := json.Unmarshal(firstLine, &start); err != nil {
					t.Fatal(err)
				}
				start["resume_signature"] = legacySignature
				if tc.omitGolf {
					delete(start["flags"].(map[string]any), "golf")
				}
				firstLine, err = json.Marshal(start)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(name, append(append(firstLine, '\n'), rest...), 0600); err != nil {
					t.Fatal(err)
				}
			}
			override := fmt.Sprintf("--golf=%t", !tc.golf)
			if err := parseRun([]string{"--resume", out, "--no-sandbox", override}); err == nil || !strings.Contains(err.Error(), "do not match") {
				t.Fatalf("changed golf setting accepted: %v", err)
			}
			if err := parseRun([]string{"--resume", out, "--no-sandbox"}); err != nil {
				t.Fatal(err)
			}
			if got := api.snapshot().Requests; got != 1 {
				t.Fatalf("resumed finished task: %d requests", got)
			}
		})
	}
}

func TestResumeForkRejectionStreak(t *testing.T) {
	o := specTestOptions(t, 1)
	spec := o.specRun.spec
	spec.Tasks.Attempts, spec.Tasks.ForkAfterTurn = 3, 1
	spec.Policy = &policySpec{Rejection: &rejectionSpec{Warn: 1, Stop: 2}}
	o.attempts, o.rejectionWarn, o.rejectionStop = 3, 1, 2
	o.specRun.spec = spec
	invalid := fakeRule{Tool: "submit", Arguments: json.RawMessage(`{}`)}
	api := newFakeAPI([]fakeRule{
		{Turn: 1, Tool: "bash", Arguments: json.RawMessage(`{"command":"pwd"}`)},
		invalid,
	}, fakeChaos{})
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		serveBackendFake(api, w, req)
	})}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	state, err := readResume(o)
	if err != nil {
		t.Fatal(err)
	}
	attempts := state.results["read-1"]
	if len(attempts) != 3 {
		t.Fatalf("expected all three branches to run: %+v", attempts)
	}
	for _, attempt := range attempts {
		if attempt.Outcome != "stuck_rejection" || !attempt.Forked {
			t.Fatalf("expected a private rejection limit: %+v", attempt)
		}
	}
	if len(state.invalidAnswers) != 0 {
		t.Fatalf("fork rejections restored as task-wide: %+v", state.invalidAnswers)
	}

	raw, err := os.ReadFile(filepath.Join(o.out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, boundary := range []string{"answer_invalid", "attempt_end"} {
		t.Run(boundary, func(t *testing.T) {
			var prefix []byte
			for _, line := range bytes.SplitAfter(raw, []byte("\n")) {
				prefix = append(prefix, line...)
				if bytes.Contains(line, []byte(`"event":"`+boundary+`"`)) {
					if !bytes.Contains(line, []byte(`"forked":true`)) {
						t.Fatalf("event missing private scope: %s", line)
					}
					break
				}
			}
			if len(prefix) == len(raw) {
				t.Fatalf("missing interruption boundary %q", boundary)
			}
			replay := o
			replay.out = t.TempDir()
			replay.resume = replay.out
			if err := os.WriteFile(filepath.Join(replay.out, "journal.jsonl"), prefix, 0600); err != nil {
				t.Fatal(err)
			}
			repeated := invalid
			repeated.Turn = 1
			api := newFakeAPI([]fakeRule{repeated, {Tool: "submit", Arguments: json.RawMessage(`{"answer":{"summary":"ok"}}`)}}, fakeChaos{})
			replay.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				serveBackendFake(api, w, req)
			})}}
			if err := runCommand(context.Background(), replay); err != nil {
				t.Fatal(err)
			}
			answers, err := readAnswers(replay.out, false)
			if err != nil || len(answers) != 1 || api.snapshot().Requests != 2 {
				t.Fatalf("resumed task should recreate its checkpoint and accept: answers=%v err=%v requests=%d", answers, err, api.snapshot().Requests)
			}
			state, err := readResume(replay)
			if err != nil {
				t.Fatal(err)
			}
			if got := state.invalidAnswers["read-1"].count; got != 1 {
				t.Fatalf("task-wide replay restored %d rejections, want 1", got)
			}
		})
	}
}

// The child blocks inside a fake HTTP handler after the start record is written.
func TestHTTPAttemptKilledAndResumed(t *testing.T) {
	if os.Getenv("AGENTOS_KILL_HELPER") == "1" {
		out := os.Getenv("AGENTOS_KILL_OUT")
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := os.WriteFile(filepath.Join(out, "inflight"), []byte("ready"), 0600); err != nil {
				panic(err)
			}
			select {}
		})
		o := runOptions{tasks: os.Getenv("AGENTOS_KILL_TASKS"), image: os.Getenv("AGENTOS_KILL_IMAGE"), out: out, keyFile: os.Getenv("AGENTOS_KILL_KEY"), baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{handler}}, checkMode: "review", lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1}
		_ = runCommand(context.Background(), o)
		os.Exit(3)
	}
	image, key, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "out")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHTTPAttemptKilledAndResumed$")
	cmd.Env = append(os.Environ(), "AGENTOS_KILL_HELPER=1", "AGENTOS_KILL_OUT="+out, "AGENTOS_KILL_IMAGE="+image, "AGENTOS_KILL_KEY="+key, "AGENTOS_KILL_TASKS="+tasks)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(out, "inflight")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake handler did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	api := newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}}, fakeChaos{})
	o := runOptions{tasks: tasks, image: image, out: out, resume: out, keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{api}}, checkMode: "review", lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	r, err := readReport(out)
	if err != nil {
		t.Fatal(err)
	}
	c := r.Reconciliation
	if c.HTTPStarted != 2 || c.HTTPOk != 1 || c.HTTPUnknownCrash != 1 || c.HTTPPending != 0 || c.Requests != 1 || c.RequestsOK != 1 || c.AttemptsStarted != 2 || c.AttemptsFinished != 1 || c.AttemptsInterrupted != 1 || c.AttemptsPending != 0 {
		t.Fatalf("bad reconciliation: %+v", c)
	}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	r, err = readReport(out)
	if err != nil || r.Reconciliation.HTTPUnknownCrash != 1 {
		t.Fatalf("crash counted again: %+v %v", r.Reconciliation, err)
	}
}

func TestHTTPAttemptRetryAccounting(t *testing.T) {
	api := newFakeAPI(nil, fakeChaos{})
	var calls int
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls++
		if calls == 1 {
			http.Error(w, "retry", http.StatusServiceUnavailable)
			return
		}
		api.ServeHTTP(w, req)
	})
	client := newModelClient("http://model", "test", 1)
	client.client = &http.Client{Transport: testTransport{handler}}
	type observed struct {
		start          bool
		id             string
		try, status    int
		outcome        string
		sent, received int64
	}
	var events []observed
	ctx := context.WithValue(context.Background(), httpAttemptContextKey{}, httpAttemptObserver(func(start bool, id string, try int, at time.Time, status int, outcome string, sent, received int64, _ *httpErrorFields) error {
		events = append(events, observed{start, id, try, status, outcome, sent, received})
		return nil
	}))
	body := map[string]any{"messages": []Message{{Role: "user", Content: "hello"}}, "stream": true}
	result, err := client.request(ctx, body)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 4 || !events[0].start || events[1].start || !events[2].start || events[3].start || events[0].id != events[1].id || events[2].id != events[3].id || events[0].id == events[2].id || events[1].try != 1 || events[3].try != 2 || events[1].status != 503 || events[1].outcome != "http_503" || events[3].status != 200 || events[3].outcome != "ok" || events[1].sent != 0 || events[3].sent == 0 || result.BytesSent != events[1].sent+events[3].sent || result.BytesReceived != events[1].received+events[3].received {
		t.Fatalf("incorrect retry accounting: %+v, %+v", events, result)
	}
}

func TestHTTPAttemptDoesNotStartWhenJournalFails(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "journal"))
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	r := &runState{journal: file}
	calls := 0
	client := newModelClient("http://model", "test", 1)
	client.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ })}}
	_, err = client.request(r.observeHTTP(context.Background(), 1, "task", 1, 1, 0), map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "journal:") || calls != 0 {
		t.Fatalf("request was not stopped on journal error: calls=%d error=%v", calls, err)
	}
}
