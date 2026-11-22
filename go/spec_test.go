package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func specTestOptions(t *testing.T, count int) runOptions {
	t.Helper()
	fixture := readRunFixture(t, count)
	s := RunSpec{
		Version: 1, Name: "fixture", World: worldSpec{fixture.image, "read_only"},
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

func TestSpecFakeAPISlowBackendSoak(t *testing.T) {
	o := specTestOptions(t, 180)
	spec := &o.specRun.spec
	arli, fastA, fastB := testSpecBackend("arli", "flat", 4), testSpecBackend("fast-a", "flat", 6), testSpecBackend("fast-b", "flat", 6)
	arli.MaxSessions, arli.Priority, fastA.Priority, fastB.Priority = 5, 1, 2, 2
	arli.Timeouts = &timeoutsSpec{FirstToken: "2s"}
	fastA.Admit = &admitSpec{Mode: "refill", Target: 5, Low: 2}
	fastB.Admit = &admitSpec{Mode: "pulse", Interval: "3ms", TokenBudget: 64000}
	spec.Backends = []backendSpec{arli, fastA, fastB}
	spec.Pool = poolSpec{Affinity: "attempt", Lanes: 17, TailDrain: 45}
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
	for i := 160; i <= 180; i++ {
		if tasks[fmt.Sprintf("read-%d", i)][0].host == "arli" {
			t.Fatalf("slow backend received tail task %d", i)
		}
	}
}

func TestTauCetiFlagParityGolden(t *testing.T) {
	if os.Getenv("AGENTOS_PARITY_PRINT") == "1" {
		args := []string{"--print-spec", "--tasks", "tasks.jsonl", "--image", "image.tar.gz", "--out", "tauceti-prove", "--lanes", "2", "--attempts", "2", "--budget-usd", "1", "--lean-url", "http://127.0.0.1:18471", "--node-secret-file", filepath.Join(os.Getenv("HOME"), ".config/agentos/node.secret"), "--canary", "4"}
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
	legacy := runOptions{tasks: tasks, image: image, keyFile: key, out: filepath.Join(t.TempDir(), "legacy"), model: "deepseek-flash", provider: "deepseek", effort: "low", baseURL: "http://fake", leanURL: "http://node", nodeSecretFile: secret, lanes: 2, attempts: 2, maxTokens: 16384, maxTurns: 60, canary: 4, budget: 1, checkMode: "lean"}
	want.World.Image, want.Tasks.File = image, tasks
	want.Verifiers[0].URL, want.Verifiers[0].SecretFile = "http://node", secret
	want.Backends[0].BaseURL, want.Backends[0].Auth.Path = "http://fake", key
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
		if err := runCommand(context.Background(), *o); err != nil {
			t.Fatal(err)
		}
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
