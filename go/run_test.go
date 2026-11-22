package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunExitOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, wantOutcome string
		model             http.Handler
		blockPacket       bool
		wantError         bool
	}{
		{"model error", "error", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "bad request", http.StatusBadRequest) }), false, true},
		{"packet write error", "error", newFakeAPI(nil, fakeChaos{}), true, true},
		{"stuck", "stuck", newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck","summary":"unsolved"}`)}}, fakeChaos{}), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			out := filepath.Join(t.TempDir(), "out")
			if tc.blockPacket {
				if err := os.MkdirAll(out, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(out, "packets"), []byte("block"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			o := runOptions{tasks: tasks, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{tc.model}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true}
			err := runCommand(context.Background(), o)
			if (err != nil) != tc.wantError {
				t.Fatalf("run error: %v", err)
			}
			journal, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(journal, []byte(`"outcome":"`+tc.wantOutcome+`"`)) {
				t.Fatalf("missing outcome in %s", journal)
			}
			if tc.blockPacket && !bytes.Contains(journal, []byte("write accepted packet:")) {
				t.Fatalf("missing packet error in %s", journal)
			}
		})
	}
}

func TestLeanConnectionFailureAppearsInJournal(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{"unavailable", "node unavailable", "Lean check: node: HTTP 500: node unavailable", http.StatusInternalServerError},
		{"unauthorized", "", "Lean check: node: HTTP 401 Unauthorized", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			out := filepath.Join(t.TempDir(), "out")
			model := newFakeAPI(nil, fakeChaos{})
			node := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			o := runOptions{tasks: tasks, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true}
			_ = runCommand(context.Background(), o)
			journal, err := os.Open(filepath.Join(out, "journal.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			defer journal.Close()
			scanner := bufio.NewScanner(journal)
			found := false
			for scanner.Scan() {
				var event struct {
					Event string `json:"event"`
					Error string `json:"error"`
				}
				if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
					t.Fatal(err)
				}
				if event.Event == "error" && event.Error == tc.want {
					found = true
				}
			}
			if err := scanner.Err(); err != nil {
				t.Fatal(err)
			}
			if !found {
				t.Fatalf("missing error event with error %q", tc.want)
			}
		})
	}
}

func TestRunMockEndToEnd(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	if e := os.Mkdir(source, 0755); e != nil {
		t.Fatal(e)
	}
	image := filepath.Join(dir, "image.tar.gz")
	if e := buildImage(image, []string{"tauceti=" + source}); e != nil {
		t.Fatal(e)
	}
	key := filepath.Join(dir, "key")
	if e := os.WriteFile(key, []byte("fake-test-key"), 0600); e != nil {
		t.Fatal(e)
	}
	tasks := filepath.Join(dir, "tasks.jsonl")
	taskData := task{ID: "one", Path: "Proof.lean", File: "import Mathlib\n\ntheorem foo : True := by\n  sorry\n", Decl: "foo"}
	b, _ := json.Marshal(taskData)
	if e := os.WriteFile(tasks, append(b, '\n'), 0600); e != nil {
		t.Fatal(e)
	}
	model := newFakeAPI([]fakeRule{{Turn: 7, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved","summary":"unused hypothesis h"}`)}}, fakeChaos{})
	var checks atomic.Int32
	node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checks.Add(1)
		var req checkRequest
		if e := json.NewDecoder(r.Body).Decode(&req); e != nil {
			t.Error(e)
			return
		}
		res := checkResult{Accepted: strings.Contains(req.Text, "trivial")}
		if !res.Accepted {
			res.Region = "type mismatch"
		}
		json.NewEncoder(w).Encode(res)
	})
	out := filepath.Join(dir, "out")
	o := runOptions{tasks: tasks, image: image, out: out, model: "mock", effort: "low", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true}
	if e := runCommand(context.Background(), o); e != nil {
		t.Fatal(e)
	}
	meta, e := os.ReadFile(filepath.Join(out, "packets/one/meta.json"))
	if e != nil || !strings.Contains(string(meta), `"summary": "unused hypothesis h"`) {
		t.Fatalf("packet summary: %s %v", meta, e)
	}
	packet, e := os.ReadFile(filepath.Join(out, "packets/one/file.lean"))
	if e != nil || !strings.Contains(string(packet), "trivial") || checks.Load() != 2 || model.snapshot().Requests != 7 {
		t.Fatal(string(packet), checks.Load(), model.snapshot().Requests, e)
	}
	journal, e := os.Open(filepath.Join(out, "journal.jsonl"))
	if e != nil {
		t.Fatal(e)
	}
	defer journal.Close()
	seen := map[string]int{}
	runID := ""
	sc := bufio.NewScanner(journal)
	for sc.Scan() {
		var v map[string]any
		if e = json.Unmarshal(sc.Bytes(), &v); e != nil {
			t.Fatal(e)
		}
		if bytes.Contains(sc.Bytes(), []byte("fake-test-key")) {
			t.Fatal("key logged")
		}
		stamp, ok := v["ts"].(string)
		if !ok {
			t.Fatal(v)
		}
		if _, e = time.Parse("2006-01-02T15:04:05.000Z", stamp); e != nil {
			t.Fatal(stamp, e)
		}
		id, _ := v["run"].(string)
		if id == "" || runID != "" && runID != id {
			t.Fatal(v)
		}
		runID = id
		event, _ := v["event"].(string)
		seen[event]++
		if event == "request" {
			for _, field := range []string{"usage", "first_token_ms", "latency_ms", "http_status", "retry_count", "retry_reasons", "connection_reused", "connection_id", "bytes_sent", "bytes_received", "finish_reason", "tool_calls"} {
				if _, ok := v[field]; !ok {
					t.Fatalf("request missing %s", field)
				}
			}
		}
		if event == "tool" {
			for _, field := range []string{"tool", "args_bytes", "result_bytes", "duration_ms", "result_class"} {
				if _, ok := v[field]; !ok {
					t.Fatalf("tool missing %s", field)
				}
			}
		}
	}
	if sc.Err() != nil {
		t.Fatal(sc.Err())
	}
	for _, event := range []string{"run_start", "request", "tool", "attempt_end", "task_end", "run_end"} {
		if seen[event] == 0 {
			t.Fatalf("missing %s: %v", event, seen)
		}
	}
	transcript, e := os.Open(filepath.Join(out, "transcripts/one/1.jsonl.gz"))
	if e != nil {
		t.Fatal(e)
	}
	gz, e := gzip.NewReader(transcript)
	if e != nil {
		t.Fatal(e)
	}
	defer transcript.Close()
	defer gz.Close()
	scanner := bufio.NewScanner(gz)
	scanner.Buffer(make([]byte, 4096), 16<<20)
	var messages, completions, results int
	for scanner.Scan() {
		var v struct {
			Type    string  `json:"type"`
			Message Message `json:"message"`
			Usage   *Usage  `json:"usage"`
		}
		if e := json.Unmarshal(scanner.Bytes(), &v); e != nil {
			t.Fatal(e)
		}
		if v.Type == "completion" {
			completions++
			if v.Usage == nil || len(v.Message.ToolCalls) == 0 {
				t.Fatalf("incomplete completion: %+v", v)
			}
		}
		if v.Type == "message" {
			messages++
			if v.Message.Role == "tool" {
				results++
				if v.Message.ToolCallID == "" {
					t.Fatal("missing tool call id")
				}
			}
		}
	}
	if scanner.Err() != nil || completions != 7 || messages != 9 || results != 7 {
		t.Fatalf("transcript messages=%d completions=%d results=%d: %v", messages, completions, results, scanner.Err())
	}
	report, e := readReport(out)
	if e != nil || report.Accepted != 1 || report.Total != 1 || report.Tools["lean_check"] != 2 || report.StopReason != "all_tasks_done" || len(report.Tasks) != 1 || report.Tasks[0].Attempts != 1 || report.Tasks[0].Turns != 7 || report.Tasks[0].LastLeanOutcome != "accepted" {
		t.Fatalf("report: %+v %v", report, e)
	}
	var textOutput bytes.Buffer
	if e = reportCommand([]string{out}, &textOutput); e != nil || !strings.Contains(textOutput.String(), "Attempts  Turns  Cost  Last Lean outcome") || !strings.Contains(textOutput.String(), "accepted  1  7") {
		t.Fatalf("report: %s %v", textOutput.String(), e)
	}
	var output bytes.Buffer
	if e = reportCommand([]string{out, "--json"}, &output); e != nil || !json.Valid(output.Bytes()) {
		t.Fatal(output.String(), e)
	}
}

// testTransport sends HTTP requests through httptest recorders without opening sockets.
type testTransport struct{ handler http.Handler }

func (t testTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, req)
	return recorder.Result(), nil
}

func TestShellLeanCheckUsesTaskValidationAndNode(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	if err := os.Mkdir(source, 0755); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(dir, "image.tar.gz")
	if err := buildImage(image, []string{"tauceti=" + source}); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "key")
	if err := os.WriteFile(key, []byte("test-key"), 0600); err != nil {
		t.Fatal(err)
	}
	taskFile := filepath.Join(dir, "tasks")
	taskJSON, _ := json.Marshal(task{ID: "shell", Path: "Proof.lean", File: "theorem foo : True := by\n  sorry\n", Decl: "foo"})
	if err := os.WriteFile(taskFile, append(taskJSON, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	model := newFakeAPI([]fakeRule{
		{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"exact False.elim"}`)},
		{Turn: 2, Tool: "bash", Arguments: json.RawMessage(`{"command":"lean_check Proof.lean"}`)},
		{Turn: 3, Tool: "lean_check", Arguments: json.RawMessage(`{}`)},
		{Turn: 4, Tool: "bash", Arguments: json.RawMessage(`{"command":"lean_check /tmp/other"}`)},
		{Turn: 5, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"exact False.elim","new_string":"trivial"}`)},
		{Turn: 6, Tool: "bash", Arguments: json.RawMessage(`{"command":"lean_check"}`)},
	}, fakeChaos{})
	var checks atomic.Int32
	node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checks.Add(1)
		var req checkRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		result := checkResult{Accepted: strings.Contains(req.Text, "trivial"), Outcome: "error", ErrorCount: 1}
		if result.Accepted {
			result.Outcome = "accepted"
		}
		_ = json.NewEncoder(w).Encode(result)
	})
	out := filepath.Join(dir, "out")
	options := runOptions{tasks: taskFile, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true}
	if err := runCommand(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	if checks.Load() != 2 {
		t.Fatalf("expected shared cache and no check for invalid path, got %d node checks", checks.Load())
	}
	report, err := readReport(out)
	if err != nil || report.Accepted != 1 || report.Tasks[0].LastLeanOutcome != "accepted" {
		t.Fatalf("report: %+v %v", report, err)
	}
	file, err := os.Open(filepath.Join(out, "transcripts/shell/1.jsonl.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	sc := bufio.NewScanner(gz)
	var results []string
	for sc.Scan() {
		var v struct {
			Message Message `json:"message"`
		}
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		if v.Message.Role == "tool" {
			results = append(results, v.Message.Content)
		}
	}
	if sc.Err() != nil || len(results) != 7 {
		t.Fatalf("results %q: %v", results, sc.Err())
	}
	var shellResult, toolResult checkResult
	if err := json.Unmarshal([]byte(results[1]), &shellResult); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(results[2]), &toolResult); err != nil {
		t.Fatal(err)
	}
	if shellResult.Outcome != toolResult.Outcome || shellResult.Accepted != toolResult.Accepted || !toolResult.ClientCacheHit || !strings.Contains(results[3], "can only check the assigned file") || !strings.Contains(results[5], `"accepted":true`) {
		t.Fatalf("results %q", results)
	}
}

func TestClientDoesNotCacheInfrastructureFailure(t *testing.T) {
	calls := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			_ = json.NewEncoder(w).Encode(checkResult{Outcome: "infra_error", Region: "failed to start"})
			return
		}
		_ = json.NewEncoder(w).Encode(checkResult{Outcome: "accepted", Accepted: true})
	})
	r := &runState{opts: runOptions{leanURL: "http://node", nodeHTTP: &http.Client{Transport: testTransport{handler}}}, checks: map[string]*checkWait{}}
	first, err := r.check(context.Background(), "text", "foo")
	if err != nil || first.Outcome != "infra_error" {
		t.Fatalf("first: %+v %v", first, err)
	}
	second, err := r.check(context.Background(), "text", "foo")
	if err != nil || !second.Accepted || second.CacheHit || second.ClientCacheHit || calls != 2 {
		t.Fatalf("retry: %+v, calls %d, %v", second, calls, err)
	}
	third, err := r.check(context.Background(), "text", "foo")
	if err != nil || !third.ClientCacheHit || calls != 2 {
		t.Fatalf("cached success: %+v, calls %d, %v", third, calls, err)
	}
}

func TestProverPromptSnapshot(t *testing.T) {
	snapshot, err := os.ReadFile("testdata/prover-prompt.txt")
	if err != nil {
		t.Fatal(err)
	}
	if systemPrompt+"\n" != string(snapshot) {
		t.Fatal("prover prompt differs from snapshot")
	}
}

func TestNodeClientsIncludeHTTPStatus(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{"unavailable", "node unavailable\n", "node: HTTP 500: node unavailable", http.StatusInternalServerError},
		{"unauthorized", "missing secret\n", "node: HTTP 401 Unauthorized: missing secret", http.StatusUnauthorized},
	} {
		for _, endpoint := range []string{"check", "elab", "search"} {
			t.Run(tc.name+"/"+endpoint, func(t *testing.T) {
				node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Path != "/"+endpoint {
						t.Errorf("path = %q", req.URL.Path)
					}
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				})
				r := &runState{opts: runOptions{leanURL: "http://node", nodeHTTP: &http.Client{Transport: testTransport{node}}}, checks: map[string]*checkWait{}}
				var err error
				switch endpoint {
				case "check":
					_, err = r.check(context.Background(), "text", "foo")
				case "elab":
					_, err = (&generator{run: r}).callElab(context.Background(), "text", "foo")
				case "search":
					_, err = r.search(context.Background(), "text", "foo")
				}
				if err == nil || err.Error() != tc.want {
					t.Fatalf("error = %v, want %q", err, tc.want)
				}
			})
		}
	}
}
