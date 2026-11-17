package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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

func TestResumeCLIReusesOptions(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "out")
	api := newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}}, fakeChaos{})
	o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{api}}, checkMode: "review", lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, firstTokenTimeout: time.Minute, streamIdleTimeout: time.Minute, stallTimeout: time.Minute}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := parseRun([]string{"--resume", out, "--no-sandbox"}); err != nil {
		t.Fatal(err)
	}
	if got := api.snapshot().Requests; got != 1 {
		t.Fatalf("resumed finished task: %d requests", got)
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
	ctx := context.WithValue(context.Background(), httpAttemptContextKey{}, httpAttemptObserver(func(start bool, id string, try int, at time.Time, status int, outcome string, sent, received int64) error {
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
