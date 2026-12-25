package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func followProofRow(id string) string {
	input := proofTaskInput{ID: id, Path: "Proof.lean", Decl: "foo", File: "theorem foo : True := by\n  sorry\n"}
	data, _ := json.Marshal(input)
	return string(data) + "\n"
}

func followTestFiles(t *testing.T, rows string) (image, tasks, out string) {
	t.Helper()
	dir := t.TempDir()
	image, tasks, out = filepath.Join(dir, "image.tar.gz"), filepath.Join(dir, "tasks.jsonl"), filepath.Join(dir, "run")
	if err := buildImage(image, []string{"tauceti=testdata/tauceti-world"}); err != nil {
		t.Fatal(err)
	}
	followWrite(t, tasks, rows, false)
	return image, tasks, out
}

func followWrite(t *testing.T, path, rows string, appendRows bool) {
	t.Helper()
	mode := os.O_TRUNC
	if appendRows {
		mode = os.O_APPEND
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|mode, 0644)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteString(rows)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		t.Fatalf("write %s: %v, close: %v", path, writeErr, closeErr)
	}
}

func followTestModel(onStart func(string), rules ...fakeRule) http.Handler {
	api := newFakeAPI(append(rules,
		fakeRule{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
		fakeRule{Turn: 2, Tool: "lean_check"},
		fakeRule{Turn: 3, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
	), fakeChaos{})
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(raw))
		var input fakeRequest
		if err := json.Unmarshal(raw, &input); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if task, turn, _ := fakeTask(input.Messages); turn == 1 {
			onStart(task.ID)
		}
		req.Header.Set("Authorization", "Bearer test")
		api.ServeHTTP(w, req)
	})
}

func followTestOptions(image, tasks, out string, onStart func(string), rules ...fakeRule) runOptions {
	model := followTestModel(onStart, rules...)
	return runOptions{
		tasks: tasks, image: image, out: out, keyFile: "none", model: "fixture",
		baseURL: "http://model", leanURL: "http://node", modelHTTP: &http.Client{Transport: testTransport{model}},
		nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}},
		lanes:    1, attempts: 1, maxTokens: 64, maxTurns: 4, budget: 1, allowPeak: true,
	}
}

func followCheckJournal(t *testing.T, out, reason string, total int, wantAttempts map[string]int) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	var last map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatal(err)
		}
		if entry["event"] == "attempt_end" {
			got[entry["task"].(string)]++
		}
		last = entry
	}
	if !reflect.DeepEqual(got, wantAttempts) {
		t.Errorf("attempt counts = %v, want %v", got, wantAttempts)
	}
	if last["event"] != "run_end" || last["stop_reason"] != reason || last["task_count"] != float64(total) {
		t.Errorf("last event = %v, want run_end with %d tasks and reason %s", last, total, reason)
	}
}

func TestTasksFollowAppend(t *testing.T) {
	image, file, out := followTestFiles(t, followProofRow("first")+followProofRow("second"))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		started := make(chan string, 8)
		release := make(chan struct{})
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
		}()
		options := followTestOptions(image, file, out, func(id string) {
			started <- id
			if id == "third" {
				<-release
			}
		})
		options.tasksFollow = true
		done := make(chan error, 1)
		go func() { done <- runCommand(ctx, options) }()
		wantStart := func(want string) {
			t.Helper()
			select {
			case got := <-started:
				if got != want {
					t.Fatalf("attempted %s, want %s", got, want)
				}
			case err := <-done:
				t.Fatalf("run ended before attempting %s: %v", want, err)
			case <-time.After(2 * tasksFollowInterval):
				t.Fatalf("appended task did not reach fake model: %s", want)
			}
		}
		wantStart("first")
		wantStart("second")
		synctest.Wait()

		third := followProofRow("third")
		followWrite(t, file, strings.TrimSuffix(third, "\n"), true)
		time.Sleep(tasksFollowInterval)
		synctest.Wait()
		select {
		case id := <-started:
			t.Fatalf("attempted incomplete row %s", id)
		default:
		}
		followWrite(t, file, "\n"+followProofRow("second"), true)
		wantStart("third")
		synctest.Wait()
		data, err := os.ReadFile(filepath.Join(out, "status.json"))
		var status struct{ Total int }
		if err != nil || json.Unmarshal(data, &status) != nil || status.Total != 3 {
			t.Fatalf("live status = %s (%v), want total 3", data, err)
		}
		followWrite(t, file+".done", "", false)
		time.Sleep(tasksFollowInterval)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("run ended with an attempt in flight: %v", err)
		default:
		}
		close(release)
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * tasksFollowInterval):
			t.Fatal("run did not end after .done and the in-flight attempt finished")
		}
	})
	followCheckJournal(t, out, "all_tasks_done", 3, map[string]int{"first": 1, "second": 1, "third": 1})
	for _, id := range []string{"first", "second", "third"} {
		dir := filepath.Join(out, "packets", id)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil {
				t.Fatal(err)
			}
			if !info.Mode().IsRegular() || info.Mode().Perm() != 0644 || info.Size() == 0 {
				t.Errorf("%s/%s: mode %s, size %d", id, entry.Name(), info.Mode(), info.Size())
			}
			names = append(names, entry.Name())
		}
		if want := []string{"check.json", "decl.lean", "file.lean", "meta.json"}; !reflect.DeepEqual(names, want) {
			t.Errorf("%s files = %v, want %v", id, names, want)
		}
	}
}

func TestTasksFollowCLIAppendProofAfterRead(t *testing.T) {
	t.Parallel()
	readRow := `{"id":"initial-read","kind":"read","prompt":"Answer true","schema":{"type":"boolean"}}` + "\n"
	image, file, out := followTestFiles(t, readRow)
	started := make(chan struct{})
	readStarted := sync.OnceFunc(func() { close(started) })
	model := httptest.NewServer(followTestModel(func(id string) {
		if id == "initial-read" {
			readStarted()
		}
	}, fakeRule{TaskID: "initial-read", Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":true}`)}))
	defer model.Close()

	const secret = "test-only-node-secret-0123456789abcdef"
	secretFile := filepath.Join(t.TempDir(), "node-secret")
	if err := os.WriteFile(secretFile, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	var checks atomic.Int32
	check := fakeLean()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/check" {
			http.NotFound(w, req)
			return
		}
		if req.Header.Get("X-AgentOS-Secret") != secret {
			http.Error(w, "missing test node secret", http.StatusUnauthorized)
			return
		}
		checks.Add(1)
		check.ServeHTTP(w, req)
	}))
	defer node.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, wait := startTasksFollowCLI(t, ctx, "--tasks-follow", "--tasks", file, "--image", image, "--out", out,
		"--key-file", "none", "--base-url", model.URL, "--lean-url", node.URL, "--node-secret-file", secretFile,
		"--allow-peak", "--budget-usd", "1")
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("no initial read model request")
	}
	followWrite(t, file, followProofRow("appended-proof"), true)
	followWrite(t, file+".done", "", false)
	wait()

	followCheckJournal(t, out, "all_tasks_done", 2, map[string]int{"initial-read": 1, "appended-proof": 1})
	answers, err := readAnswers(out, false)
	if err != nil || string(answers["initial-read"].Answer) != "true" {
		t.Fatalf("read answers = %+v, %v", answers, err)
	}
	report, err := readReport(out)
	if err != nil || report.CheckMode != "lean" || report.Accepted != 2 {
		t.Fatalf("report = %+v, %v", report, err)
	}
	if _, err := os.Stat(filepath.Join(out, "packets", "appended-proof", "check.json")); err != nil {
		t.Fatal(err)
	}
	if got := checks.Load(); got != 1 {
		t.Fatalf("authenticated proof checks = %d, want 1", got)
	}
	t.Log("Accepted the initial read and appended proof with one authenticated node check")
}

func TestTasksFollowBudgetStopsIntake(t *testing.T) {
	image, file, out := followTestFiles(t, followProofRow("first"))
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		id, messages := budgetModelRequest(req)
		if id != "first" {
			t.Errorf("unexpected model request for %q", id)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if messages == 2 {
			budgetCheckProof(w)
			return
		}
		budgetFinish(w, 100000)
	}))
	defer model.Close()
	var checks atomic.Int32
	check := fakeLean()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		checks.Add(1)
		check.ServeHTTP(w, req)
	}))
	defer node.Close()
	secretFile := filepath.Join(t.TempDir(), "node-secret")
	if err := os.WriteFile(secretFile, []byte("test-only-node-secret-0123456789abcdef"), 0600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	_, wait := startTasksFollowCLI(t, ctx, "--tasks-follow", "--tasks", file, "--image", image, "--out", out,
		"--key-file", "none", "--base-url", model.URL, "--lean-url", node.URL, "--node-secret-file", secretFile,
		"--check-mode", "lean", "--provider", "deepseek", "--allow-peak", "--price", "1,0,0", "--budget-usd", "0.10")
	journal := filepath.Join(out, "journal.jsonl")
	waitForEvent := func(event string, timeout time.Duration) bool {
		t.Helper()
		deadline := time.NewTimer(timeout)
		defer deadline.Stop()
		poll := time.NewTicker(10 * time.Millisecond)
		defer poll.Stop()
		for {
			data, err := os.ReadFile(journal)
			if err == nil && bytes.Contains(data, []byte(`"event":"`+event+`"`)) {
				return true
			}
			select {
			case <-deadline.C:
				return false
			case <-poll.C:
			}
		}
	}
	if !waitForEvent("attempt_end", 10*time.Second) {
		t.Fatal("first attempt did not end")
	}
	followWrite(t, file, followProofRow("appended-1")+followProofRow("appended-2")+followProofRow("appended-3"), true)
	ended := waitForEvent("run_end", tasksFollowInterval+2*time.Second)
	events := budgetJournal(t, runOptions{out: out})
	logBudgetJournal(t, events)
	if !ended {
		t.Error("run did not exit on budget after the first attempt without a .done marker or drain")
	} else {
		wait()
	}
	for _, event := range events {
		if event.Event == "attempt_start" && event.Task != "first" {
			t.Errorf("unexpected attempt_start for appended task %q", event.Task)
		}
	}
	if ended {
		last := events[len(events)-1]
		if last.Event != "run_end" || last.StopReason != "budget" || last.Spent < 0.10 {
			t.Errorf("last event = %+v, want run_end with stop_reason budget and spent >= $0.10", last)
		}
	}
	if checks.Load() == 0 {
		t.Error("first attempt did not reach the fake Lean checker")
	}
}

func TestTasksFollowModelOutageRequeues(t *testing.T) {
	image, file, out := followTestFiles(t, followProofRow("first")+followProofRow("second"))
	followWrite(t, file+".done", "", false)

	// Measure the outage from the first model call so process startup cannot
	// consume the retry window.
	outageStart := sync.OnceValue(time.Now)
	recovered := followTestModel(func(string) {})
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if time.Since(outageStart()) < 1500*time.Millisecond {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":"rate_limit_exceeded"}}`)
			return
		}
		recovered.ServeHTTP(w, req)
	}))
	defer model.Close()
	node := httptest.NewServer(fakeLean())
	defer node.Close()

	key, secret := filepath.Join(t.TempDir(), "key"), filepath.Join(t.TempDir(), "node-secret")
	followWrite(t, key, "test", false)
	followWrite(t, secret, "test-only-node-secret-0123456789abcdef", false)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, wait := startTasksFollowCLI(t, ctx, "--tasks-follow", "--tasks", file, "--image", image, "--out", out,
		"--provider", "subq", "--key-file", key, "--base-url", model.URL, "--lean-url", node.URL,
		"--node-secret-file", secret,
		"--allow-peak", "--budget-usd", "1", "--check-mode", "lean", "--lanes", "1", "--attempts", "1",
		"--model-retry-max", "1s")
	var data []byte
	for {
		data, _ = os.ReadFile(filepath.Join(out, "journal.jsonl"))
		if bytes.Contains(data, []byte(`"event":"run_end"`)) && bytes.HasSuffix(data, []byte("\n")) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("run did not finish before timeout")
		case <-time.After(10 * time.Millisecond):
		}
	}

	var firstEnds, firstRequeues, firstStarts int
	var secondStarted, firstAccepted bool
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var entry struct {
			Event, Task, Outcome, Reason string
			Attempt                      int
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Task == "second" && entry.Event == "attempt_start" {
			secondStarted = true
		}
		if entry.Task == "first" {
			switch entry.Event {
			case "attempt_start":
				firstStarts++
				if firstStarts == 2 && (firstRequeues != 1 || !secondStarted || entry.Attempt != 2) {
					t.Fatalf("first row started again before reaching the queue tail: %+v", entry)
				}
			case "attempt_end":
				firstEnds++
				if firstEnds == 1 && entry.Outcome != "model_unavailable" {
					t.Fatalf("first row's first attempt ended as %q, want model_unavailable", entry.Outcome)
				}
			case "task_requeued":
				firstRequeues++
				if firstEnds != 1 || entry.Attempt != 1 || entry.Reason != "model_unavailable" {
					t.Fatalf("unexpected requeue of first row: %+v", entry)
				}
			case "task_end":
				firstAccepted = entry.Outcome == "accepted"
			}
		}
		if (entry.Event == "attempt_end" || entry.Event == "task_end") && entry.Outcome == "error" {
			t.Fatalf("unexpected error outcome: %s", line)
		}
	}
	if firstStarts != 2 || firstRequeues != 1 || !firstAccepted {
		t.Fatalf("first row: got %d starts, %d requeues, accepted=%v, want 2 starts, 1 requeue and acceptance", firstStarts, firstRequeues, firstAccepted)
	}
	wait()
	t.Log("First row ended as model_unavailable, requeued behind the second row, and proved on its second attempt")
}

func TestTasksFollowModelOutageStopsAfterRequeue(t *testing.T) {
	image, file, out := followTestFiles(t, followProofRow("first"))
	followWrite(t, file+".done", "", false)
	options := followTestOptions(image, file, out, func(string) {})
	options.tasksFollow = true
	options.lanes, options.attempts = 3, 3
	options.modelRetryMax = time.Second
	options.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})}}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*tasksFollowInterval)
		defer cancel()
		if err := runCommand(ctx, options); err != nil {
			t.Fatal(err)
		}
		options.resume = out
		if err := runCommand(ctx, options); err != nil {
			t.Fatal(err)
		}
	})
	followCheckJournal(t, out, "all_tasks_done", 1, map[string]int{"first": 2})
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var starts, ends, requeues, terminal int
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var entry struct{ Event, Outcome string }
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatal(err)
		}
		switch entry.Event {
		case "attempt_start":
			if starts != ends || starts == 1 && requeues != 1 {
				t.Fatalf("attempt started before the previous outage was requeued: %s", line)
			}
			starts++
		case "task_requeued":
			requeues++
		case "attempt_end", "task_end":
			if entry.Outcome != "model_unavailable" {
				t.Fatalf("unexpected outcome: %s", line)
			}
			if entry.Event == "attempt_end" {
				ends++
			} else {
				terminal++
			}
		}
	}
	if starts != 2 || ends != 2 || requeues != 1 || terminal != 2 {
		t.Fatalf("got %d starts, %d ends, %d requeues and %d summaries across the run and resume, want 2, 2, 1 and 2", starts, ends, requeues, terminal)
	}
}

func TestTasksFollowNonTransientFailureUsesConfiguredAttempts(t *testing.T) {
	image, file, out := followTestFiles(t, followProofRow("first"))
	followWrite(t, file+".done", "", false)
	options := followTestOptions(image, file, out, func(string) {})
	options.tasksFollow = true
	options.lanes, options.attempts = 3, 2
	model := followTestModel(func(string) {})
	var requests atomic.Int64
	options.modelHTTP.Transport = testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		model.ServeHTTP(w, req)
	})}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*tasksFollowInterval)
		defer cancel()
		if err := runCommand(ctx, options); err != nil {
			t.Fatal(err)
		}
	})
	followCheckJournal(t, out, "all_tasks_done", 1, map[string]int{"first": 2})
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(`"event":"task_requeued"`)) {
		t.Fatal("non-transient failure was requeued as a model outage")
	}
}

func TestMaxInflightFileLive(t *testing.T) {
	t.Parallel()
	testMaxInflightFileLive(t, nil)
}

func testMaxInflightFileLive(t *testing.T, configure func(*exec.Cmd, *httptest.Server)) {
	t.Helper()
	var rows strings.Builder
	for i := range 8 {
		fmt.Fprintf(&rows, `{"id":"read-%d","kind":"read","prompt":"Answer true","schema":{"type":"boolean"}}`+"\n", i)
	}
	image, tasks, out := followTestFiles(t, rows.String())
	limitFile := filepath.Join(filepath.Dir(tasks), "inflight")
	followWrite(t, limitFile, "1\n", false)

	var active atomic.Int32
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	releaseAll := sync.OnceFunc(func() { close(release) })
	respond := followTestModel(func(string) {}, fakeRule{Turn: 1, Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":true}`)})
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		active.Add(1)
		defer active.Add(-1)
		select {
		case <-release:
		default:
			started <- struct{}{}
		}
		select {
		case <-req.Context().Done():
			return
		case <-release:
			respond.ServeHTTP(w, req)
		}
	}))
	defer model.Close()
	defer releaseAll()
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	cmd := tasksFollowCLI(ctx, "--tasks-follow", "--tasks", tasks, "--image", image, "--out", out,
		"--lanes", "4", "--max-inflight", "2", "--max-inflight-file", limitFile,
		"--key-file", "none", "--base-url", model.URL, "--allow-peak", "--budget-usd", "1")
	if configure != nil {
		configure(cmd, model)
	}
	wait := startTasksFollowCommand(t, cmd)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no model request with --max-inflight-file set to 1")
	}
	select {
	case <-started:
		t.Fatal("more than one model request with --max-inflight-file set to 1")
	case <-time.After(time.Second):
	}
	if err := writeAtomic(limitFile, []byte("3\n")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatalf("active requests = %d, want 3 after changing the file", active.Load())
		}
	}
	if got := active.Load(); got != 3 {
		t.Fatalf("active requests = %d, want 3 held open", got)
	}
	select {
	case <-started:
		t.Fatal("more than three model requests with --max-inflight-file set to 3")
	case <-time.After(300 * time.Millisecond):
	}
	followWrite(t, tasks+".done", "", false)
	releaseAll()
	wait()
	answers, err := readAnswers(out, false)
	if err != nil || len(answers) != 8 {
		t.Fatalf("got %d answers, want 8: %v", len(answers), err)
	}
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var entry struct {
			Event string `json:"event"`
			Old   int    `json:"old"`
			New   int    `json:"new"`
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Event == "inflight_limit" && entry.Old == 1 && entry.New == 3 {
			t.Log("Observed three simultaneous requests and the journaled limit change from 1 to 3")
			return
		}
	}
	t.Fatal("journal missing inflight_limit change from 1 to 3")
}

func TestTasksFollowDefaultOff(t *testing.T) {
	image, file, out := followTestFiles(t, followProofRow("first")+followProofRow("second"))
	options := followTestOptions(image, file, out, func(id string) {
		if id == "first" {
			followWrite(t, file, followProofRow("third"), true)
		}
	})
	if err := runCommand(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	followCheckJournal(t, out, "all_tasks_done", 2, map[string]int{"first": 1, "second": 1})
}

func TestTasksFollowCLIHelper(t *testing.T) {
	if os.Getenv("AGENTOS_TASKS_FOLLOW_CLI_HELPER") != "1" {
		return
	}
	os.Args = append([]string{os.Args[0], "run"}, os.Args[3:]...)
	main()
	os.Exit(0)
}

func startTasksFollowCLI(t *testing.T, ctx context.Context, args ...string) (*exec.Cmd, func()) {
	t.Helper()
	cmd := tasksFollowCLI(ctx, args...)
	return cmd, startTasksFollowCommand(t, cmd)
}

func tasksFollowCLI(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestTasksFollowCLIHelper$", "--", "--no-sandbox"}, args...)...)
	cmd.Env = append(os.Environ(), "AGENTOS_TASKS_FOLLOW_CLI_HELPER=1")
	return cmd
}

func startTasksFollowCommand(t *testing.T, cmd *exec.Cmd) func() {
	t.Helper()
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return func() {
		t.Helper()
		if err := cmd.Wait(); err != nil {
			t.Fatalf("CLI run: %v\n%s", err, &output)
		}
	}
}

func TestTasksFollowCLIDrainAndResume(t *testing.T) {
	t.Parallel()
	row := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"kind":"read","prompt":"Answer true","schema":{"type":"boolean"}}`, id) + "\n"
	}
	image, file, out := followTestFiles(t, row("first")+row("second"))
	api := newFakeAPI([]fakeRule{{Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":true}`)}}, fakeChaos{})
	api.vllm = true
	started := make(chan string, 8)
	release := make(chan struct{})
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(raw))
		var input fakeRequest
		if err := json.Unmarshal(raw, &input); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		task, _, _ := fakeTask(input.Messages)
		started <- task.ID
		if task.ID == "first" {
			select {
			case <-release:
			case <-req.Context().Done():
				return
			}
		}
		api.ServeHTTP(w, req)
	}))
	defer model.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd, wait := startTasksFollowCLI(t, ctx, "--tasks-follow", "--tasks", file, "--image", image, "--out", out,
		"--key-file", "none", "--base-url", model.URL, "--allow-peak", "--budget-usd", "1")
	select {
	case id := <-started:
		if id != "first" {
			t.Fatalf("first request was for %q", id)
		}
	case <-ctx.Done():
		t.Fatal("no initial model request")
	}
	if err := cmd.Process.Signal(syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	for {
		data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
		if err == nil && bytes.Contains(data, []byte(`"event":"drain"`)) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("SIGUSR1 did not reach the run")
		case <-time.After(10 * time.Millisecond):
		}
	}
	close(release)
	wait()
	followCheckJournal(t, out, "drain", 2, map[string]int{"first": 1})

	followWrite(t, file, row("first")+row("third"), true)
	followWrite(t, file+".done", "", false)
	_, wait = startTasksFollowCLI(t, ctx, "--resume", out)
	wait()
	followCheckJournal(t, out, "all_tasks_done", 3, map[string]int{"first": 1, "second": 1, "third": 1})
	report, err := readReport(out)
	if err != nil || report.CheckMode != "schema" || report.Accepted != 3 {
		t.Fatalf("report = %+v, %v", report, err)
	}
}

func TestTasksFollowDoneTakesFinalCompleteRows(t *testing.T) {
	image, file, out := followTestFiles(t, "")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*tasksFollowInterval)
		defer cancel()
		options := followTestOptions(image, file, out, func(string) {})
		options.tasksFollow = true
		done := make(chan error, 1)
		go func() { done <- runCommand(ctx, options) }()
		synctest.Wait()
		followWrite(t, file, followProofRow("first")+"{not yet a complete row", true)
		followWrite(t, file+".done", "", false)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
	followCheckJournal(t, out, "all_tasks_done", 1, map[string]int{"first": 1})
}

func TestMaxInflightFileStartupFallback(t *testing.T) {
	run := startHeldFollowRun(t, 6, true)
	for range 3 {
		first, second := run.admit(), run.admit()
		run.requireQuiet(2, 400*time.Millisecond)
		close(first)
		close(second)
	}
	run.finish(6)
	run.awaitJournal("inflight_file_error", 0, 0)
	t.Log("The unreadable control path was journaled and the startup cap stayed at two across six rows")
}

func TestMaxInflightFileLiveUpDown(t *testing.T) {
	t.Setenv("AGENTOS_TEST_INFLIGHT_POLL", "1")
	run := startHeldFollowRun(t, 8, false)
	first := run.admit()
	run.requireQuiet(1, 400*time.Millisecond)

	if err := writeAtomic(run.limitFile, []byte("3\n")); err != nil {
		t.Fatal(err)
	}
	second, third := run.admit(), run.admit()
	run.awaitJournal("inflight_limit", 1, 3)
	run.requireQuiet(3, 250*time.Millisecond)
	t.Log("Observed three held requests and the journaled increase from 1 to 3")

	if err := writeAtomic(run.limitFile, []byte("1\n")); err != nil {
		t.Fatal(err)
	}
	run.awaitJournal("inflight_limit", 3, 1)
	close(first)
	run.awaitActive(2)
	run.requireQuiet(2, 2*time.Second)
	t.Log("After lowering to 1, two requests stayed open for 2s without another admission")

	close(second)
	close(third)
	for range 5 {
		release := run.admit()
		run.requireQuiet(1, 200*time.Millisecond)
		close(release)
	}
	run.finish(8)
}

type heldFollowRun struct {
	t         *testing.T
	ctx       context.Context
	limitFile string
	out       string
	started   chan chan struct{}
	active    atomic.Int32
	admitted  atomic.Int32
	wait      func()
}

func startHeldFollowRun(t *testing.T, count int, unreadable bool) *heldFollowRun {
	t.Helper()
	var rows strings.Builder
	for i := range count {
		fmt.Fprintf(&rows, `{"id":"held-%d","kind":"read","prompt":"Answer true","schema":{"type":"boolean"}}`+"\n", i)
	}
	image, tasks, out := followTestFiles(t, rows.String())
	limitFile := filepath.Join(filepath.Dir(tasks), "inflight")
	if unreadable {
		if err := os.Mkdir(limitFile, 0700); err != nil {
			t.Fatal(err)
		}
	} else {
		followWrite(t, limitFile, "1\n", false)
	}
	followWrite(t, tasks+".done", "", false)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	run := &heldFollowRun{t: t, ctx: ctx, limitFile: limitFile, out: out, started: make(chan chan struct{}, count)}
	respond := followTestModel(func(string) {}, fakeRule{Turn: 1, Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":true}`)})
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		release := make(chan struct{})
		run.active.Add(1)
		run.admitted.Add(1)
		select {
		case run.started <- release:
		case <-ctx.Done():
		}
		select {
		case <-release:
			run.active.Add(-1)
			respond.ServeHTTP(w, req)
		case <-req.Context().Done():
			run.active.Add(-1)
		case <-ctx.Done():
			run.active.Add(-1)
		}
	}))
	t.Cleanup(model.Close)
	t.Cleanup(cancel)
	_, run.wait = startTasksFollowCLI(t, ctx, "--tasks-follow", "--tasks", tasks, "--image", image, "--out", out,
		"--lanes", "4", "--max-inflight", "2", "--max-inflight-file", limitFile,
		"--key-file", "none", "--base-url", model.URL, "--allow-peak", "--budget-usd", "1")
	return run
}

func (r *heldFollowRun) admit() chan struct{} {
	r.t.Helper()
	select {
	case release := <-r.started:
		return release
	case <-time.After(5 * time.Second):
		r.t.Fatalf("no model request admitted with --max-inflight-file (admitted %d, held %d)", r.admitted.Load(), r.active.Load())
		return nil
	}
}

func (r *heldFollowRun) awaitActive(want int32) {
	r.t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for r.active.Load() != want {
		select {
		case <-ticker.C:
		case <-timer.C:
			r.t.Fatalf("held requests = %d, want %d", r.active.Load(), want)
		}
	}
}

func (r *heldFollowRun) requireQuiet(want int32, duration time.Duration) {
	r.t.Helper()
	if got := r.active.Load(); got != want {
		r.t.Fatalf("held requests = %d before quiet window, want %d", got, want)
	}
	select {
	case <-r.started:
		r.t.Fatalf("unexpected model admission with %d requests held", want)
	case <-time.After(duration):
	}
	if got := r.active.Load(); got != want {
		r.t.Fatalf("held requests = %d after quiet window, want %d", got, want)
	}
}

func (r *heldFollowRun) awaitJournal(event string, old, new int) {
	r.t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		data, err := os.ReadFile(filepath.Join(r.out, "journal.jsonl"))
		if err != nil && !os.IsNotExist(err) {
			r.t.Fatal(err)
		}
		for _, line := range bytes.SplitAfter(data, []byte("\n")) {
			if !bytes.HasSuffix(line, []byte("\n")) {
				continue
			}
			var entry struct {
				Event string `json:"event"`
				Old   int    `json:"old"`
				New   int    `json:"new"`
			}
			if err := json.Unmarshal(line, &entry); err != nil {
				r.t.Fatal(err)
			}
			if entry.Event == event && entry.Old == old && entry.New == new {
				return
			}
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			r.t.Fatalf("journal missing %s (%d to %d)", event, old, new)
		}
	}
}

func (r *heldFollowRun) finish(want int) {
	r.t.Helper()
	r.wait()
	answers, err := readAnswers(r.out, false)
	if err != nil || len(answers) != want || int(r.admitted.Load()) != want {
		r.t.Fatalf("got %d answers and %d admissions, want %d of each: %v", len(answers), r.admitted.Load(), want, err)
	}
	for id, answer := range answers {
		if string(answer.Answer) != "true" {
			r.t.Errorf("answer for %s = %s, want true", id, answer.Answer)
		}
	}
}
