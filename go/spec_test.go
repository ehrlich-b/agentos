package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func specTestOptions(t *testing.T, count int) runOptions {
	t.Helper()
	fixture := readRunFixture(t, count)
	s := RunSpec{
		Version: 1, Name: "fixture", World: worldSpec{Image: fixture.image, Access: "read_only"},
		Tasks:    tasksSpec{File: fixture.tasks, Profile: "prompt", Attempts: 1},
		Profiles: map[string]profileSpec{"prompt": {MaxTokens: 1024}},
		Pool:     poolSpec{Affinity: "attempt", Lanes: 8},
		Backends: []backendSpec{testSpecBackend("fake", "metered", 4)},
	}
	o := s.options()
	o.out = fixture.out
	o.specRun = &specRun{spec: s}
	return o
}

func testSpecBackend(name, billing string, count int) backendSpec {
	b := backendSpec{Name: name, Provider: "openai-compat", Model: "mock", BaseURL: "http://" + name, Auth: authSpec{Type: "none"}, Billing: billing, MaxSessions: count, MaxInflight: count}
	if billing != "flat" {
		budget := 1.0
		b.Budget = &budget
	}
	return b
}

func specReadAPI() *fakeAPI {
	return newFakeAPI([]fakeRule{{Tool: "submit", Arguments: json.RawMessage(`{"answer":{"summary":"ok"}}`)}}, fakeChaos{})
}

func TestRunSpecMetaWire(t *testing.T) {
	fixture := specTestOptions(t, 1)
	spec := fixture.specRun.spec
	backend := &spec.Backends[0]
	backend.Provider, backend.Model, backend.Effort = "meta", "", "high"
	backend.BaseURL += "/v1"
	backend.Auth = authSpec{Type: "key_file", Path: filepath.Join(t.TempDir(), "fixture.key")}
	if err := os.WriteFile(backend.Auth.Path, []byte("fixture-meta-key"), 0600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "spec.json")
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadRunSpec(file, nil)
	if err != nil {
		t.Fatalf("load Meta run spec: %v", err)
	}
	if _, err := loadRunSpec(file, []string{"backends.fake.provider=unknown"}); err == nil || !strings.Contains(err.Error(), "invalid provider") {
		t.Fatalf("unknown provider validation: %v", err)
	}

	o := loaded.options()
	o.out, o.specRun = fixture.out, &specRun{spec: loaded}
	api := specReadAPI()
	var calls atomic.Int32
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, err := io.ReadAll(r.Body)
		var body map[string]any
		if err != nil || json.Unmarshal(raw, &body) != nil {
			t.Error("could not decode Meta model request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.String() != "http://fake/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer fixture-meta-key" || body["model"] != "muse-ember-1.1" {
			t.Errorf("unexpected Meta request endpoint, auth or model: %s, %v", r.URL, body["model"])
		}
		assertMetaEffort(t, body, "high")
		r.Body = io.NopCloser(bytes.NewReader(raw))
		serveBackendFake(api, w, r)
	})}}
	if err := runCommand(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	rows, err := readAnswers(o.out, false)
	if err != nil || len(rows) != 1 || rows["read-1"].Verdict != "schema_valid" || calls.Load() != 1 {
		t.Fatalf("accepted answers = %+v, model calls = %d, err = %v", rows, calls.Load(), err)
	}
	t.Log("Meta accepted one row with muse-ember-1.1, fixture auth and reasoning_effort=high; unknown provider rejected")
}

func TestRunSpecMetaPacing(t *testing.T) {
	const window = 1100 * time.Millisecond
	for _, tc := range []struct {
		name                 string
		rows, runWide, limit int
	}{
		{"default", 140, 0, 140},
		{"tighter run-wide cap", 2, 1, 1},
		{"looser run-wide cap", 140, 141, 140},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fixture := specTestOptions(t, tc.rows)
				spec := &fixture.specRun.spec
				spec.Pool = poolSpec{Affinity: "attempt", Lanes: 2, Failover: 2}
				spec.Backends = []backendSpec{testSpecBackend("one", "metered", 1), testSpecBackend("two", "metered", 1)}
				for i := range spec.Backends {
					b := &spec.Backends[i]
					b.Provider, b.Model = "meta", ""
				}
				o := spec.options()
				o.out, o.specRun = fixture.out, fixture.specRun
				o.maxRPM, o.pacerWindow = tc.runWide, window
				api := specReadAPI()
				var calls atomic.Int32
				o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Host != "one" && r.URL.Host != "two" {
						t.Errorf("unexpected model endpoint %s", r.URL)
					}
					if calls.Add(1) == 1 {
						w.WriteHeader(http.StatusTooManyRequests)
						fmt.Fprint(w, `{"error":{"code":"rate_limit_exceeded"}}`)
						return
					}
					serveBackendFake(api, w, r)
				})}}
				if err := runCommand(t.Context(), o); err != nil {
					t.Fatal(err)
				}

				var starts []time.Time
				lanes := map[int]bool{}
				waited := 0
				for _, e := range readPacerJournal(t, o.out) {
					if e.Event == "http_attempt_start" {
						starts = append(starts, e.Start)
						lanes[e.Lane] = true
						if e.Wait > 0 {
							waited++
						}
					}
				}
				if len(starts) != tc.rows+1 || int(calls.Load()) != len(starts) || len(lanes) != 2 || waited == 0 {
					t.Fatalf("HTTP starts=%d, wire calls=%d, lanes=%d, waits=%d", len(starts), calls.Load(), len(lanes), waited)
				}
				checkPacedStarts(t, starts, tc.limit, window)
				report, err := readReport(o.out)
				if err != nil || report.Accepted != tc.rows || report.BillingTotals["metered"] <= 0 {
					t.Fatalf("metered run report=%+v, err=%v", report, err)
				}
				t.Logf("%d wire attempts including one retry across %d lanes, capped at %d per %s", len(starts), len(lanes), tc.limit, window)
			})
		})
	}
}

func TestRunSpecForksReuseCachedPrefix(t *testing.T) {
	o := specTestOptions(t, 1)
	spec := o.specRun.spec
	spec.World.Access = "overlay"
	spec.Tasks.Attempts = 3
	file := filepath.Join(t.TempDir(), "spec.json")
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRunSpec(file, []string{"tasks.fork_after_turn=-1"}); err == nil {
		t.Fatal("negative fork turn was accepted")
	}
	spec, err = loadRunSpec(file, []string{"tasks.fork_after_turn=1"})
	if err != nil {
		t.Fatal(err)
	}
	out := o.out
	o = spec.options()
	o.out, o.specRun = out, &specRun{spec: spec}

	bash := func(command string) json.RawMessage {
		raw, _ := json.Marshal(map[string]string{"command": command})
		return raw
	}
	sharedOutput := strings.Repeat("checkpoint-", 100)
	api := newFakeAPI([]fakeRule{
		{Turn: 1, Tool: "bash", Arguments: bash("mkdir scratch && cd scratch && printf shared > note && printf '%s' " + sharedOutput)},
		{Turn: 2, Tool: "bash", Arguments: bash("cat note && printf changed > note")},
		{Turn: 3, Text: "No submission from this branch."},
	}, fakeChaos{})
	var requests []fakeRequest
	var hits []int64
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var request fakeRequest
		if err != nil || json.Unmarshal(body, &request) != nil {
			t.Error("could not decode model request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests = append(requests, request)
		r.Body = io.NopCloser(bytes.NewReader(body))
		before := api.snapshot().HitTokens
		serveBackendFake(api, w, r)
		hits = append(hits, api.snapshot().HitTokens-before)
	})}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	wantTurns := []int{1, 2, 3, 2, 3, 2, 3}
	if len(requests) != len(wantTurns) {
		t.Fatalf("got %d model requests, want %d", len(requests), len(wantTurns))
	}
	prefix, _ := json.Marshal(requests[1].Messages)
	for i, request := range requests {
		_, turn, lastTool := fakeTask(request.Messages)
		if turn != wantTurns[i] {
			t.Fatalf("request %d reached turn %d, want %d", i, turn, wantTurns[i])
		}
		if turn == 2 {
			got, _ := json.Marshal(request.Messages)
			if !bytes.Equal(got, prefix) || lastTool != sharedOutput {
				t.Fatalf("request %d lost the checkpoint conversation", i)
			}
		}
		if turn == 3 && lastTool != "shared" {
			t.Fatalf("request %d inherited altered state or lost its working directory: %q", i, lastTool)
		}
	}
	if hits[0] != 0 || hits[3] < hits[1]+256 || hits[5] != hits[3] {
		t.Fatalf("later branches did not reuse the expanded prefix: per-request cache hits %v", hits)
	}
	t.Logf("fake API turns %v, cached tokens per request %v", wantTurns, hits)
}

func TestPromptRunSpecCWD(t *testing.T) {
	fixture := specTestOptions(t, 1)
	if err := buildImage(fixture.image, []string{"workspace=testdata/fixture-project/world"}); err != nil {
		t.Fatal(err)
	}
	const start = "/work/workspace/start"
	for _, tc := range []struct {
		name, cwd, file, want string
		legacy                bool
	}{
		{name: "default", file: "workspace/start/welcome.txt", want: "/work\nNorthstar workspace\n"},
		{name: "configured", cwd: start, file: "welcome.txt", want: start + "\nNorthstar workspace\n"},
		{name: "flag-based", cwd: start, file: "welcome.txt", want: start + "\nNorthstar workspace\n", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI([]fakeRule{
				{Turn: 1, Tool: "bash", Arguments: json.RawMessage(fmt.Sprintf(`{"command":%q}`, "pwd && cat "+tc.file))},
				{Turn: 2, Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"ok"}}`)},
			}, fakeChaos{})
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, err := io.ReadAll(r.Body)
				var req fakeRequest
				if err != nil || json.Unmarshal(raw, &req) != nil {
					t.Error("invalid model request")
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				if _, turn, got := fakeTask(req.Messages); turn == 2 && got != tc.want {
					t.Errorf("Bash returned %q, want %q", got, tc.want)
				}
				r.Body = io.NopCloser(bytes.NewReader(raw))
				serveBackendFake(api, w, r)
			}))
			defer model.Close()

			dir := t.TempDir()
			spec := fixture.specRun.spec
			spec.World.CWD = tc.cwd
			backend := testSpecBackend("fake", "flat", 1)
			backend.BaseURL = model.URL
			spec.Backends = []backendSpec{backend}
			raw, err := json.Marshal(spec)
			if err != nil {
				t.Fatal(err)
			}
			specFile, out := filepath.Join(dir, "spec.json"), filepath.Join(dir, "out")
			if err := os.WriteFile(specFile, raw, 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{specFile}
			if tc.legacy {
				args = []string{"--spec", specFile, "--tasks", fixture.tasks, "--key-file", "none", "--base-url", model.URL, "--budget-usd", "1"}
			}
			if err := parseRun(append(args, "--no-sandbox", "--out", out)); err != nil {
				t.Fatal(err)
			}
			answers, err := readAnswers(out, false)
			if err != nil || answers["read-1"].Verdict != "schema_valid" {
				t.Fatalf("read answers = %+v, %v", answers, err)
			}
		})
	}
}

func TestLegacyFormalizeDryRun(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "image.tar.gz")
	if err := buildImage(image, nil); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(dir, "node.secret")
	if err := os.WriteFile(secret, bytes.Repeat([]byte("x"), 32), 0600); err != nil {
		t.Fatal(err)
	}
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("dry run sent %s to %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		probes.Add(1)
	}))
	defer server.Close()
	out := filepath.Join(dir, "out")
	tasks, err := filepath.Abs("testdata/formalize-proofwiki.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"--dry-run", "--tasks", tasks, "--image", image, "--out", out,
		"--base-url", server.URL, "--key-file", "none", "--lean-url", server.URL, "--node-secret-file", secret,
		"--budget-usd", "1", "--fidelity-model", "fixture-judge"}
	if err := parseRun(args); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) || probes.Load() != 2 {
		t.Fatalf("dry-run output stat: %v, endpoint probes: %d", err, probes.Load())
	}
	if err := parseRun(append(args, "--check-mode", "review")); err == nil || !strings.Contains(err.Error(), "formalize tasks require Lean checking") {
		t.Fatalf("dry run with review: %v", err)
	}
	if err := parseRun(args[:len(args)-2]); err != nil {
		t.Fatalf("dry run with default fidelity model: %v", err)
	}

	for _, model := range []string{"fixture-judge", ""} {
		name := model
		if name == "" {
			name = "default-fidelity-model"
		}
		t.Run(name, func(t *testing.T) {
			specFile, err := os.Create(filepath.Join(t.TempDir(), "spec.json"))
			if err != nil {
				t.Fatal(err)
			}
			printArgs := append([]string{"--print-spec"}, args[1:len(args)-2]...)
			if model != "" {
				printArgs = append(printArgs, "--fidelity-model", model)
			}
			stdout := os.Stdout
			os.Stdout = specFile
			printErr := parseRun(printArgs)
			os.Stdout = stdout
			if err := specFile.Close(); err != nil {
				t.Fatal(err)
			}
			if printErr != nil {
				t.Fatal(printErr)
			}
			emitted, err := loadRunSpec(specFile.Name(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := emitted.options().fidelityModel; got != model {
				t.Fatalf("fidelity model = %q, want %q", got, model)
			}
			before := probes.Load()
			if err := parseRun([]string{specFile.Name(), "--dry-run", "--out", out}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) || probes.Load()-before != 2 {
				t.Fatalf("replayed dry-run output stat: %v, endpoint probes: %d", err, probes.Load()-before)
			}
		})
	}
}

func TestSpecPromptTasksWithCorpusPrefixes(t *testing.T) {
	api := specReadAPI()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveBackendFake(api, w, r)
	}))
	defer server.Close()

	for _, tc := range []struct {
		id, defaultProfile, fields string
	}{
		{"np1123-analysis", "prompt", `,"tier":2`},
		{"stx1123-analysis", "lean_proof", `,"profile":"prompt","statement":{"text":"metadata"},"dag_depth":"unknown"`},
		{"read-analysis", "lean_proof", `,"kind":"read","tier":2`},
	} {
		t.Run(tc.id, func(t *testing.T) {
			o := specTestOptions(t, 2)
			rows := fmt.Sprintf("{\"id\":\"plain\",\"profile\":\"prompt\",\"prompt\":\"Analyse the baseline chunk\"}\n"+
				"{\"id\":%q,\"prompt\":\"Analyse the second chunk\"%s}\n", tc.id, tc.fields)
			if err := os.WriteFile(o.tasks, []byte(rows), 0600); err != nil {
				t.Fatal(err)
			}
			spec := o.specRun.spec
			spec.Tasks.Profile = tc.defaultProfile
			if tc.defaultProfile == "lean_proof" {
				spec.World.Access = "overlay"
			}
			spec.Backends[0].BaseURL = server.URL
			raw, err := json.Marshal(spec)
			if err != nil {
				t.Fatal(err)
			}
			specFile := filepath.Join(t.TempDir(), "spec.json")
			if err := os.WriteFile(specFile, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if err := parseRun([]string{specFile, "--out", o.out, "--no-sandbox"}); err != nil {
				t.Fatal(err)
			}
			answers, err := readAnswers(o.out, false)
			if err != nil || len(answers) != 2 || answers["plain"].ID != "plain" || answers[tc.id].ID != tc.id {
				t.Fatalf("answers = %+v, err = %v", answers, err)
			}
		})
	}
}

func TestLegacyPromptTasksWithCorpusPrefixes(t *testing.T) {
	api := newFakeAPI([]fakeRule{{Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"ok"}}`)}}, fakeChaos{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			serveBackendFake(api, w, r)
		}
	}))
	defer server.Close()

	for _, id := range []string{"np1123-analysis", "stx1123-analysis"} {
		t.Run(id, func(t *testing.T) {
			o := readRunFixture(t, 2)
			rows := fmt.Sprintf(`{"id":"plain","profile":"prompt","prompt":"Read the first row","schema":%s}`+"\n"+
				`{"id":%q,"profile":"prompt","prompt":"Read the second row","schema":%s}`+"\n",
				summarySchema, id, summarySchema)
			if err := os.WriteFile(o.tasks, []byte(rows), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"--tasks", o.tasks, "--image", o.image, "--out", o.out,
				"--base-url", server.URL, "--key-file", "none", "--budget-usd", "1", "--no-sandbox"}
			if err := parseRun(append([]string{"--dry-run"}, args...)); err != nil {
				t.Errorf("dry run: %v", err)
			}
			if _, err := os.Stat(o.out); !os.IsNotExist(err) {
				t.Fatalf("dry run output stat: %v", err)
			}
			if err := parseRun(args); err != nil {
				t.Fatal(err)
			}
			answers, err := readAnswers(o.out, false)
			if err != nil || len(answers) != 2 || answers["plain"].ID != "plain" || answers[id].ID != id {
				t.Fatalf("answers = %+v, err = %v", answers, err)
			}
		})
	}
}

func TestRunSpecLoaderPreflightAndVerifier(t *testing.T) {
	o := specTestOptions(t, 3)
	spec := o.specRun.spec
	root := filepath.Dir(o.tasks)
	file := filepath.Join(root, "spec.json")
	spec.Tasks.File, spec.World.Image = filepath.Base(o.tasks), filepath.Base(o.image)
	zero, one := 0.0, 1.0
	spec.Verifiers = []verifierSpec{
		{Name: "schema", Type: "schema", SchemaSource: "task", When: "inline", OnReject: "feedback"},
		{Name: "skip", Type: "review", Backend: "fake", Sample: &zero, When: "inline", OnReject: "fail"},
		{Name: "audit", Type: "review", Backend: "fake", Sample: &one, When: "inline", Authority: "provisional", OnReject: "flag"},
	}
	spec.Output = &outputSpec{Exports: []exportSpec{{"answers-jsonl", "exports/answers.jsonl"}}}
	spec.Prompt = &promptSpec{PreambleFile: "preamble.md", InlineMax: 1, InlineOverflow: "reject"}
	if err := os.WriteFile(filepath.Join(root, "preamble.md"), []byte("Shared reference"), 0600); err != nil {
		t.Fatal(err)
	}
	worldFile := filepath.Join(root, "extra")
	if err := os.MkdirAll(worldFile, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worldFile, "x"), []byte("abcdef"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := buildImage(o.image, []string{"src=" + worldFile}); err != nil {
		t.Fatal(err)
	}
	rows := []byte(fmt.Sprintf(`{"id":"a","prompt":"Analyse chunk","schema":%s,"inline":["src/x"]}`+"\n", summarySchema))
	if err := os.WriteFile(o.tasks, rows, 0600); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(spec)
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	for _, override := range []string{"world.no_sandbox=true", "backends.x.weight=2", "verifiers.audit.when=deferred", "backends.fake.unknown=true", "policy.canary.tasks_per_backend=0"} {
		if _, err := loadRunSpec(file, []string{override}); err == nil {
			t.Errorf("accepted %s", override)
		}
	}
	loaded, err := loadRunSpec(file, []string{"backends.fake.max_sessions=2"})
	if err != nil || loaded.Backends[0].MaxSessions != 2 || loaded.Tasks.File != o.tasks {
		t.Fatalf("load: %+v %v", loaded, err)
	}
	opts := loaded.options()
	opts.out = o.out
	opts.specRun = &specRun{spec: loaded}
	var reviews, workers atomic.Int32
	api := newFakeAPI([]fakeRule{
		{TaskID: "a", Turn: 1, Tool: "submit", Arguments: json.RawMessage(`{"answer":{"summary":"too long"}}`)},
		{Tool: "submit", Arguments: json.RawMessage(`{"answer":{"summary":"ok"}}`)},
	}, fakeChaos{})
	audit := newFakeAPI([]fakeRule{{Text: "VERDICT: likely-error"}}, fakeChaos{})
	opts.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if strings.Contains(string(raw), "Review the submitted answer") {
			reviews.Add(1)
			serveBackendFake(audit, w, r)
			return
		}
		workers.Add(1)
		if !strings.Contains(string(raw), "Shared reference") || !strings.Contains(string(raw), "Omitted bytes 1 through 6") {
			t.Error("request missing preamble or omission range")
		}
		serveBackendFake(api, w, r)
	})}}
	if err := runCommand(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "task a") || workers.Load() != 0 {
		t.Fatalf("preflight error=%v workers=%d", err, workers.Load())
	}
	opts.specRun.spec.Prompt.InlineOverflow = "truncate_tail"
	if err := runCommand(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	answers, err := readAnswersFile(opts.out, "exports/answers.jsonl", false)
	answer := answers["a"]
	if err != nil || answer.Verdict != "schema_valid" || len(answer.Verifiers) != 3 || answer.Verifiers[1].Status != "skipped" || answer.Verifiers[2].Status != "flagged" || reviews.Load() != 1 || workers.Load() != 2 {
		t.Fatalf("answer=%+v reviewers=%d workers=%d: %v", answer, reviews.Load(), workers.Load(), err)
	}
	report, err := readReport(opts.out)
	if err != nil || report.Accepted != 1 || report.Backends["fake"].Verdicts["schema_valid"] != 1 || report.Reconciliation.RequestsOK != 3 || report.BillingTotals["metered"] <= 0 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}

func TestConcurrentHardReservations(t *testing.T) {
	journal, err := os.Create(filepath.Join(t.TempDir(), "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	spec := RunSpec{Policy: &policySpec{Budgets: map[string]float64{"metered": 1, "plan": 1}}}
	r := &runState{opts: runOptions{specRun: &specRun{spec: spec}}, journal: journal, budgetChanged: make(chan struct{}), basisSpent: map[string]float64{}, basisReserved: map[string]float64{}}
	newBackend := func(name, basis string) *runBackend {
		conf := testSpecBackend(name, basis, 2)
		return &runBackend{name: name, spec: &conf, budget: conf.Budget}
	}
	a, b, p := newBackend("a", "metered"), newBackend("b", "metered"), newBackend("p", "plan")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	first := billingRequest{run: r, backend: a, estimate: .7}
	if err := first.start(ctx, map[string]any{"event": "http_attempt_start", "id": "a"}); err != nil {
		t.Fatal(err)
	}
	tried, result := make(chan struct{}), make(chan error, 1)
	other := billingRequest{run: r, backend: b, estimate: .6}
	go func() {
		close(tried)
		result <- other.start(ctx, map[string]any{"event": "http_attempt_start", "id": "b"})
	}()
	<-tried
	plan := billingRequest{run: r, backend: p, estimate: .9}
	if err := plan.start(ctx, map[string]any{"event": "http_attempt_start", "id": "p"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		t.Fatalf("overbooked metered basis: %v", err)
	default:
	}
	if err := first.settle(.3, Usage{}, true); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := other.finish(Usage{}); err != nil {
		t.Fatal(err)
	}
	if err := plan.finish(Usage{}); err != nil {
		t.Fatal(err)
	}
	if math.Abs(r.basisSpent["metered"]-.9) > 1e-8 || r.basisSpent["plan"] != .9 || r.basisReserved["metered"] > 1e-8 {
		t.Fatalf("spent=%v reserved=%v", r.basisSpent, r.basisReserved)
	}
}

func TestReservationCrashBoundaries(t *testing.T) {
	o := specTestOptions(t, 1)
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { serveBackendFake(specReadAPI(), w, r) })}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(o.out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	events := bytes.SplitAfter(raw, []byte("\n"))
	var reserved, actual float64
	for _, line := range events {
		var record reservationRecord
		_ = json.Unmarshal(line, &record)
		if record.Reservation != nil {
			reserved = *record.Reservation
		}
		if record.Event == "billing_settlement" {
			actual = record.Cost
		}
	}
	if !(reserved > actual && actual > 0) {
		t.Fatalf("reserve %v actual %v", reserved, actual)
	}
	if err := o.specRun.prepare(o); err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{"attempt_start": 0, "http_attempt_start": reserved, "http_attempt": reserved, "billing_settlement": actual, "request": actual, "attempt_end": actual}
	var prefix []byte
	for _, line := range events {
		var record reservationRecord
		_ = json.Unmarshal(line, &record)
		prefix = append(prefix, line...)
		charge, ok := want[record.Event]
		if !ok {
			continue
		}
		delete(want, record.Event)
		t.Run(record.Event, func(t *testing.T) {
			copy := o
			copy.out = t.TempDir()
			if err := os.WriteFile(filepath.Join(copy.out, "journal.jsonl"), append(slices.Clone(prefix), []byte(`{"partial":`)...), 0600); err != nil {
				t.Fatal(err)
			}
			resume, err := readResume(copy)
			if err != nil || math.Abs(resume.spent-charge) > 1e-10 || math.Abs(resume.backendSpent["fake"]-charge) > 1e-10 {
				t.Fatalf("resume=%+v want %v err=%v", resume, charge, err)
			}
		})
	}
	if len(want) > 0 {
		t.Fatalf("missing boundaries: %v", want)
	}
}

func TestSpecTailDrainPrefersFastBackend(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pending int
		want    string
	}{
		{"bulk", 45, "slow"},
		{"tail", 44, "fast"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slow, fast := testSpecBackend("slow", "flat", 1), testSpecBackend("fast", "flat", 1)
			slow.Priority, fast.Priority = 1, 2
			spec := RunSpec{Pool: poolSpec{TailDrain: 45}}
			r := &runState{
				opts:         runOptions{specRun: &specRun{spec: spec}},
				pendingTasks: tc.pending,
				backends: []*runBackend{
					{name: slow.Name, spec: &slow, attemptTimes: []time.Duration{600 * time.Millisecond, 700 * time.Millisecond, 800 * time.Millisecond}},
					{name: fast.Name, spec: &fast, attemptTimes: []time.Duration{60 * time.Millisecond, 70 * time.Millisecond, 900 * time.Millisecond}},
				},
			}
			got, reason := r.acquireBackend(context.Background(), nil)
			if got == nil || got.name != tc.want {
				t.Fatalf("backend = %v (%s), want %s", got, reason, tc.want)
			}
		})
	}
}

func TestSpecFakeAPISlowBackendSoak(t *testing.T) {
	synctest.Test(t, testSpecFakeAPISlowBackendSoak)
}

func testSpecFakeAPISlowBackendSoak(t *testing.T) {
	o := specTestOptions(t, 180)
	spec := &o.specRun.spec
	arli, fastA, fastB := testSpecBackend("arli", "flat", 4), testSpecBackend("fast-a", "flat", 6), testSpecBackend("fast-b", "flat", 6)
	arli.MaxSessions, arli.Priority, fastA.Priority, fastB.Priority = 5, 1, 2, 2
	fastA.Admit = &admitSpec{Mode: "refill", Target: 5, Low: 2}
	fastB.Admit = &admitSpec{Mode: "pulse", Interval: "3ms", TokenBudget: 64000}
	spec.Backends = []backendSpec{arli, fastA, fastB}
	spec.Pool = poolSpec{Affinity: "attempt", Lanes: 17}
	spec.Policy = &policySpec{Canary: &canarySpec{TasksPerBackend: 4, MinAcceptRate: 1}, Yield: &yieldSpec{Scope: "per_backend", Window: 8, MinAcceptRate: .75}}
	apis := map[string]*fakeAPI{}
	for _, b := range spec.Backends {
		apis[b.Name] = newFakeAPI([]fakeRule{
			{Turn: 1, Tool: "bash", Arguments: json.RawMessage(`{"command":"ls"}`)},
			{Tool: "submit", Arguments: json.RawMessage(`{"answer":{"summary":"ok"}}`)},
		}, fakeChaos{})
	}
	type seen struct {
		host string
		turn int
	}
	var mu sync.Mutex
	active, peaks := map[string]int{}, map[string]int{}
	tasks := map[string][]seen{}
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var req fakeRequest
		_ = json.Unmarshal(raw, &req)
		task, turn, _ := fakeTask(req.Messages)
		host := r.URL.Host
		mu.Lock()
		active[host]++
		peaks[host] = max(peaks[host], active[host])
		tasks[task.ID] = append(tasks[task.ID], seen{host, turn})
		mu.Unlock()
		defer func() { mu.Lock(); active[host]--; mu.Unlock() }()
		delay := 30 * time.Millisecond
		if host == "arli" {
			// One millisecond per simulated second of Arli first-token wait.
			delay = 300 * time.Millisecond
			if task.ID == "read-1" && turn == 1 {
				delay = 600 * time.Millisecond
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(delay):
		}
		serveBackendFake(apis[host], w, r)
	})}}
	// Keep scheduler admission, backend delays, and request deadlines on one clock.
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if err := runCommand(ctx, o); err != nil {
		t.Fatal(err)
	}

	report, err := readReport(o.out)
	if err != nil || report.Accepted != 180 || peaks["arli"] != 4 || peaks["fast-a"] > 5 || peaks["fast-b"] > 6 || report.Reconciliation.RequestsOK != 360 {
		t.Fatalf("occupancy=%v report=%+v err=%v", peaks, report, err)
	}
	for name, stats := range report.Backends {
		if stats.AcceptRate != 1 || stats.Accepted < 4 || stats.Verdicts["schema_valid"] != stats.Accepted {
			t.Fatalf("backend %s: %+v", name, stats)
		}
	}
	for id, visits := range tasks {
		if len(visits) != 2 || visits[0].host != visits[1].host || visits[0].turn != 1 || visits[1].turn != 2 {
			t.Fatalf("task %s: %v", id, visits)
		}
	}
}

func TestTauCetiFlagParityGolden(t *testing.T) {
	if os.Getenv("AGENTOS_PARITY_PRINT") == "1" {
		args := []string{"--print-spec", "--spec", "testdata/tauceti-run-spec.json", "--tasks", "tasks.jsonl", "--image", "image.tar.gz", "--out", "tauceti-prove", "--lanes", "2", "--attempts", "2", "--budget-usd", "1", "--lean-url", "http://127.0.0.1:18471", "--node-secret-file", filepath.Join(os.Getenv("HOME"), ".config/agentos/node.secret"), "--canary", "4"}
		if err := parseRun(args); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestTauCetiFlagParityGolden$")
	cmd.Env = append(os.Environ(), "AGENTOS_PARITY_PRINT=1")
	printed, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile("testdata/tauceti-run-spec.json")
	if err != nil {
		t.Fatal(err)
	}
	var want, got RunSpec
	if err := strictJSON(golden, &want); err != nil {
		t.Fatal(err)
	}
	if err := strictJSON(printed, &got); err != nil {
		t.Fatalf("%v: %s", err, printed)
	}
	if got.Legacy == nil || got.Legacy.Mode != "run" || len(got.Legacy.Flags) != 0 {
		t.Fatalf("compiled spec lacks legacy task routing:\n%s", printed)
	}
	// Compare the native design separately from the input format of the flag run.
	got.Legacy = nil
	canonicalWant, _ := json.Marshal(want)
	canonicalGot, _ := json.Marshal(got)
	if !bytes.Equal(canonicalWant, canonicalGot) {
		t.Fatalf("compiled spec differs from design:\n%s", printed)
	}
	image, key, tasks := integrationFixtures(t, 4)
	secret := filepath.Join(t.TempDir(), "node.secret")
	if err := os.WriteFile(secret, bytes.Repeat([]byte("x"), 32), 0600); err != nil {
		t.Fatal(err)
	}
	// The compiled flags above cover the two-attempt configuration. Compare a
	// single attempt per task so legacy scheduling cannot add speculative requests
	// to a task's wire transcript while its first attempt is still running.
	legacy := runOptions{tasks: tasks, image: image, keyFile: key, out: filepath.Join(t.TempDir(), "legacy"), model: "deepseek-flash", provider: "deepseek", effort: "low", baseURL: "http://fake", leanURL: "http://node", nodeSecretFile: secret, lanes: 2, attempts: 1, maxTokens: 16384, maxTurns: 60, canary: 4, budget: 1, checkMode: "lean"}
	legacy.worldCWD, legacy.project = got.World.CWD, *got.Project
	want.World.Image, want.Tasks.File = image, tasks
	want.Tasks.Attempts = legacy.attempts
	want.Verifiers[0].URL, want.Verifiers[0].SecretFile = "http://node", secret
	want.Backends[0].BaseURL, want.Backends[0].Auth.Path = "http://fake", key
	// The legacy scheduler can start a second attempt while the first is active.
	// Serialize both runs for a deterministic comparison of conversation bytes.
	legacy.lanes, want.Pool.Lanes = 1, 1
	spec := want.options()
	spec.out = filepath.Join(t.TempDir(), "spec")
	spec.specRun = &specRun{spec: want}
	record := func(o *runOptions) map[string][][]byte {
		apis := map[string]*fakeAPI{}
		wire := map[string][][]byte{}
		var mu sync.Mutex
		o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var req fakeRequest
			_ = json.Unmarshal(raw, &req)
			task, _, _ := fakeTask(req.Messages)
			mu.Lock()
			wire[task.ID] = append(wire[task.ID], raw)
			api := apis[task.ID]
			if api == nil {
				api = newFakeAPI(nil, fakeChaos{})
				apis[task.ID] = api
			}
			mu.Unlock()
			serveBackendFake(api, w, r)
		})}}
		o.nodeHTTP = &http.Client{Transport: testTransport{fakeLean()}}
		// Keep the legacy worker stagger independent of host scheduling.
		// Otherwise a speculative sibling can add requests to the wire log.
		synctest.Test(t, func(t *testing.T) {
			if err := runCommand(context.Background(), *o); err != nil {
				t.Fatal(err)
			}
		})
		return wire
	}
	a, b := record(&legacy), record(&spec)
	if len(a) != 4 || len(b) != 4 {
		t.Fatalf("wire counts %d %d", len(a), len(b))
	}
	for id, requests := range a {
		if !slices.EqualFunc(requests, b[id], bytes.Equal) {
			for i := range requests {
				if i >= len(b[id]) {
					break
				}
				if !bytes.Equal(requests[i], b[id][i]) {
					t.Fatalf("%s turn %d wire parity:\n%s\n%s", id, i+1, requests[i], b[id][i])
				}
			}
			t.Fatalf("%s: legacy=%d spec=%d", id, len(requests), len(b[id]))
		}
		for _, name := range []string{"decl.lean", "file.lean", "check.json", "meta.json"} {
			legacyFile, errA := os.ReadFile(filepath.Join(legacy.out, "packets", id, name))
			specFile, errB := os.ReadFile(filepath.Join(spec.out, "packets", id, name))
			if errA != nil || errB != nil || !bytes.Equal(legacyFile, specFile) {
				t.Fatalf("%s/%s: legacy=%s spec=%s %v %v", id, name, legacyFile, specFile, errA, errB)
			}
		}
	}
}

func TestSpecKilledAndResumedCanaryBarrier(t *testing.T) {
	if os.Getenv("AGENTOS_SPEC_KILL_HELPER") == "1" {
		file, out := os.Getenv("AGENTOS_SPEC_KILL_FILE"), os.Getenv("AGENTOS_SPEC_KILL_OUT")
		spec, err := loadRunSpec(file, nil)
		if err != nil {
			panic(err)
		}
		o := spec.options()
		o.out, o.specRun = out, &specRun{spec: spec}
		api := specReadAPI()
		o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(raw))
			if bytes.Contains(raw, []byte("read-2")) {
				if err := os.WriteFile(filepath.Join(out, "inflight"), nil, 0600); err != nil {
					panic(err)
				}
				select {}
			}
			serveBackendFake(api, w, r)
		})}}
		if err := runCommand(context.Background(), o); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(3)
	}
	o := specTestOptions(t, 3)
	o.specRun.spec.Policy = &policySpec{Canary: &canarySpec{TasksPerBackend: 1, MinAcceptRate: 1}}
	o.specRun.spec.Pool.Lanes = 1
	file := filepath.Join(t.TempDir(), "spec.json")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := printRunSpec(f, o.specRun.spec); err != nil {
		t.Fatal(err)
	}
	f.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSpecKilledAndResumedCanaryBarrier$")
	cmd.Env = append(os.Environ(), "AGENTOS_SPEC_KILL_HELPER=1", "AGENTOS_SPEC_KILL_FILE="+file, "AGENTOS_SPEC_KILL_OUT="+o.out)
	var childOutput bytes.Buffer
	cmd.Stdout, cmd.Stderr = &childOutput, &childOutput
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	deadline := time.Now().Add(8 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(o.out, "inflight")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			cmd.Wait()
			t.Fatalf("child did not pass canary: %s", childOutput.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	loaded, err := loadRunSpec(filepath.Join(o.out, "resolved-spec.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	out := o.out
	o = loaded.options()
	o.out, o.resume = out, out
	o.specRun = &specRun{spec: loaded}
	api := specReadAPI()
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if bytes.Contains(raw, []byte("read-1")) {
			t.Error("completed canary repeated")
		}
		serveBackendFake(api, w, r)
	})}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	report, err := readReport(o.out)
	if err != nil || report.Accepted != 3 || report.Reconciliation.HTTPUnknownCrash != 1 || report.Reconciliation.AttemptsInterrupted != 1 || report.Backends["fake"].Restarts["resume_interrupted"] != 1 {
		t.Fatalf("resume report=%+v err=%v", report, err)
	}
}

func TestSpecCanaryReceiptAndYieldStop(t *testing.T) {
	o := specTestOptions(t, 6)
	o.specRun.spec.Pool.Lanes = 1
	o.lanes = 1
	o.specRun.spec.Policy = &policySpec{Canary: &canarySpec{TasksPerBackend: 2, MinAcceptRate: 1}}
	o.specRun.canaryOnly = true
	var calls atomic.Int32
	good, bad := specReadAPI(), newFakeAPI([]fakeRule{{Text: "unable"}}, fakeChaos{})
	var reject atomic.Bool
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		api := good
		if reject.Load() {
			api = bad
		}
		serveBackendFake(api, w, r)
	})}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("canary-only sent %d requests", calls.Load())
	}
	receipt := filepath.Join(o.out, "canary-pass.json")
	reused := o
	reused.out = filepath.Join(t.TempDir(), "bulk")
	reused.specRun = &specRun{spec: o.specRun.spec, canaryReceipt: receipt}
	if err := runCommand(context.Background(), reused); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 8 {
		t.Fatalf("bulk sent %d requests", calls.Load()-2)
	}
	if _, err := os.Stat(filepath.Join(reused.out, "canary-pass.json")); !os.IsNotExist(err) {
		t.Fatal("bulk reran a passing canary")
	}
	mismatch := reused
	mismatch.out = filepath.Join(t.TempDir(), "changed")
	mismatch.specRun = &specRun{spec: o.specRun.spec, canaryReceipt: receipt}
	mismatch.specRun.spec.Name = "changed"
	reject.Store(true)
	if err := runCommand(context.Background(), mismatch); err == nil || !strings.Contains(err.Error(), "canary failed") || calls.Load() != 10 {
		t.Fatalf("changed canary: calls %d error %v", calls.Load(), err)
	}
	stop := reused
	stop.out = filepath.Join(t.TempDir(), "yield")
	stop.specRun = &specRun{spec: o.specRun.spec}
	stop.specRun.spec.Policy = &policySpec{Yield: &yieldSpec{Scope: "total", Window: 1, MinAcceptRate: 1}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := runCommand(ctx, stop); err == nil || !strings.Contains(err.Error(), "yield guard") || calls.Load() != 11 {
		t.Fatalf("yield: calls %d error %v", calls.Load(), err)
	}
}

func TestSpecColdFailoverAndDuplicate(t *testing.T) {
	o := specTestOptions(t, 3)
	spec := &o.specRun.spec
	a, b := testSpecBackend("a", "flat", 1), testSpecBackend("b", "flat", 1)
	a.Priority, b.Priority = 1, 2
	spec.Backends = []backendSpec{a, b}
	one := 1
	spec.Pool = poolSpec{Affinity: "attempt", Lanes: 1, Failover: 1, ColdRestarts: &one}
	spec.Policy = &policySpec{Duplicate: &duplicateSpec{Rate: 1}}
	good := specReadAPI()
	var failures atomic.Int32
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host == "a" && failures.Add(1) == 1 {
			http.Error(w, "outage", http.StatusServiceUnavailable)
			return
		}
		serveBackendFake(good, w, r)
	})}}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := runCommand(ctx, o); err != nil {
		t.Fatal(err)
	}
	r, err := readReport(o.out)
	if err != nil || r.Accepted != 3 || r.Backends["b"].Restarts["backend_unavailable"] != 1 || r.Backends["a"].Duplicates["accepted"] != 3 {
		t.Fatalf("report=%+v err=%v", r, err)
	}
	answers, err := readAnswers(o.out, false)
	if err != nil || len(answers) != 3 {
		t.Fatalf("answers=%+v err=%v", answers, err)
	}
	if _, err := os.Stat(filepath.Join(o.out, "duplicates", "read-1.json")); err != nil {
		t.Fatal(err)
	}
}

func TestSpecTailDrainBackendPlacement(t *testing.T) {
	const tailDrain = 45
	fastSpec := testSpecBackend("fast", "flat", 1)
	slowSpec := testSpecBackend("slow", "flat", 1)
	fastSpec.Priority, slowSpec.Priority = 2, 1

	// Attempt durations include journal latency. Supply fixed samples to test
	// the scheduler's three-times cutoff independently of the test host.
	for _, tc := range []struct {
		name        string
		pending     int
		slowAttempt time.Duration
		want        string
	}{
		{"outside tail", tailDrain, 600 * time.Millisecond, "slow"},
		{"slower in tail", tailDrain - 1, 600 * time.Millisecond, "fast"},
		{"at cutoff in tail", tailDrain - 1, 300 * time.Millisecond, "slow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := RunSpec{Pool: poolSpec{TailDrain: tailDrain}}
			r := &runState{
				opts:         runOptions{specRun: &specRun{spec: spec}},
				pendingTasks: tc.pending,
				backends: []*runBackend{
					{name: fastSpec.Name, spec: &fastSpec, attemptTimes: []time.Duration{100 * time.Millisecond}},
					{name: slowSpec.Name, spec: &slowSpec, attemptTimes: []time.Duration{tc.slowAttempt}},
				},
			}
			got, reason := r.acquireBackend(context.Background(), nil)
			if got == nil || got.name != tc.want {
				t.Fatalf("acquireBackend = %v (%s), want %s", got, reason, tc.want)
			}
		})
	}
}
