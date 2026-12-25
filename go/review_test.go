package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestReviewAndCheckCandidates(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "run")
	lane := newFakeAPI([]fakeRule{{Turn: 7, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved","summary":"unused hypothesis h"}`)}}, fakeChaos{})
	reviewer := newFakeAPI([]fakeRule{
		{Turn: 1, Tool: "grep", Arguments: json.RawMessage(`{"path":"Proof.lean","pattern":"theorem"}`)},
		{Turn: 2, LastToolContains: "theorem foo", Text: "VERDICT: likely-ok"},
	}, fakeChaos{})
	snapshot, err := os.ReadFile("testdata/prover-review-prompt.txt")
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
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
			if req.Messages[0].Content+"\n" != string(snapshot) {
				t.Error("review-lane prompt differs from snapshot")
			}
			lane.ServeHTTP(w, r)
		}
	})
	node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var q checkRequest
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
			return
		}
		if r.Header.Get("X-AgentOS-Secret") != "test secret" {
			t.Error("missing secret")
		}
		result := checkResult{Outcome: "error", ErrorCount: 1}
		if strings.Contains(q.Text, "trivial") {
			result = checkResult{Outcome: "accepted", Accepted: true}
		}
		json.NewEncoder(w).Encode(result)
	})
	nodeClient := &http.Client{Transport: testTransport{node}}
	o := runOptions{tasks: tasks, image: image, out: out, model: "mock", baseURL: "http://model", keyFile: key, modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: nodeClient, leanURL: "http://node", checkMode: "review", reviewMaxTurns: 4, reviewMaxTokens: 256, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 0 {
		t.Fatal("review mode contacted node")
	}
	candidates, err := candidateList(out)
	if err != nil || len(candidates) != 2 {
		t.Fatalf("candidates %d: %v", len(candidates), err)
	}
	if candidates[0].priority != 0 || !strings.Contains(candidates[0].file, "trivial") {
		t.Fatalf("final candidate not prioritized: %+v", candidates[0])
	}
	if reviewer.snapshot().Requests != 4 {
		t.Fatalf("reviewer requests: %d", reviewer.snapshot().Requests)
	}
	if _, err = os.Stat(filepath.Join(out, "packets", "task000", "check.json")); !os.IsNotExist(err) {
		t.Fatal("unchecked proof has accepted packet")
	}
	if m, _ := filepath.Glob(filepath.Join(out, "unchecked", "task000", "*", "meta.json")); len(m) != 1 {
		t.Fatalf("unchecked packets: %v", m)
	}
	before, err := readReport(out)
	if err != nil || before.Accepted != 0 || before.ReviewerTokens == 0 || before.Sessions != 1 {
		t.Fatalf("report before checks: %+v %v", before, err)
	}
	var table bytes.Buffer
	if err = checkCandidates(context.Background(), out, "http://node", "test secret", 1, nodeClient, &table); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 || !strings.Contains(table.String(), "likely-ok                     1              1") {
		t.Fatalf("checks %d table %s", requests.Load(), table.String())
	}
	meta, err := os.ReadFile(filepath.Join(out, "packets", "task000", "meta.json"))
	if err != nil || !strings.Contains(string(meta), `"summary": "unused hypothesis h"`) {
		t.Fatalf("packet summary: %s %v", meta, err)
	}
	after, err := readReport(out)
	if err != nil || after.Accepted != 1 || after.TokensPerAccept == nil || after.AcceptedPerSession == nil {
		t.Fatalf("report after checks: %+v %v", after, err)
	}
	c := after.Reconciliation
	if int64(c.Requests) != lane.snapshot().Requests+reviewer.snapshot().Requests ||
		c.RequestsOK != c.Requests || c.HTTPStarted != c.Requests || c.HTTPOk != c.Requests ||
		c.HTTPPending != 0 || c.AttemptsStarted != 1 || c.AttemptsFinished != 1 {
		t.Fatalf("review report reconciliation: %+v", c)
	}
	table.Reset()
	if err = checkCandidates(context.Background(), out, "http://node", "test secret", 1, nodeClient, &table); err != nil || requests.Load() != 2 {
		t.Fatalf("resume contacted node: %d %v", requests.Load(), err)
	}
}

func TestCandidateDedupPriorityAndRetry(t *testing.T) {
	dir := t.TempDir()
	journal, err := os.Create(filepath.Join(dir, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	r := &runState{opts: runOptions{out: dir}, journal: journal}
	skeleton := "theorem foo : True := by\n  sorry\n"
	base := task{taskInput: taskInput{proofTaskInput: proofTaskInput{ID: "a", Path: "a.lean", File: skeleton, Decl: "foo"}}}
	first := strings.Replace(skeleton, "sorry", "trivial", 1)
	second := strings.Replace(skeleton, "sorry", "exact True.intro", 1)
	if err = r.saveCandidate(base, first, candidateOccurrence{Verdict: "likely-ok"}); err != nil {
		t.Fatal(err)
	}
	if err = r.saveCandidate(base, second, candidateOccurrence{Verdict: "likely-error", Final: true}); err != nil {
		t.Fatal(err)
	}
	other := base
	other.ID = "b"
	if err = r.saveCandidate(other, second, candidateOccurrence{Verdict: "likely-ok"}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []string
	fail := true
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q checkRequest
		json.NewDecoder(r.Body).Decode(&q)
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, q.Text)
		if fail {
			fail = false
			http.Error(w, "unavailable", http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(checkResult{Accepted: true, Outcome: "accepted"})
	})
	client := &http.Client{Transport: testTransport{handler}}
	var out bytes.Buffer
	if err = checkCandidates(context.Background(), dir, "http://node", "", 1, client, &out); err == nil || !strings.Contains(out.String(), "Pending") {
		t.Fatalf("expected pending: %v %s", err, out.String())
	}
	if len(seen) != 2 || !strings.Contains(seen[0], "True.intro") {
		t.Fatalf("priority/dedupe: %v", seen)
	}
	if err = checkCandidates(context.Background(), dir, "http://node", "", 1, client, &out); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 {
		t.Fatalf("retry got %d calls", len(seen))
	}
	for _, id := range []string{"a", "b"} {
		if _, err = os.Stat(filepath.Join(dir, "packets", id, "check.json")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReviewValidationAndReadOnlyTools(t *testing.T) {
	w := &World{files: map[string]string{"/work/tauceti/source.lean": "theorem x : True := by trivial\n"}, dirs: map[string][]string{}}
	w.index()
	f := NewFS(w)
	for _, tc := range []struct{ name, args, want string }{
		{"cat", `{"path":"/work/tauceti/source.lean"}`, "theorem x"},
		{"ls", `{"path":"/work/tauceti"}`, "source.lean"},
		{"grep", `{"path":"/work/tauceti","pattern":"theorem"}`, "source.lean"},
		{"cat", `{"path":"/etc/passwd"}`, "path must be under /work"},
		{"bash", `{"path":"/work/tauceti/source.lean"}`, "unknown tool"},
	} {
		c := ToolCall{}
		c.Function.Name = tc.name
		c.Function.Arguments = tc.args
		if got := reviewRead(context.Background(), f, c); !strings.Contains(got, tc.want) {
			t.Fatalf("%s: %q", tc.name, got)
		}
	}
	if reviewVerdict.MatchString("VERDICT: likely-ok\nAdditional concerns") {
		t.Fatal("verdict must end the response")
	}
	if _, _, err := validateProof("theorem foo : True := by\n  sorry\n", "theorem foo : True := by\n  sorry\n", "foo"); err == nil {
		t.Fatal("unfiltered skeleton accepted")
	}
}

func TestReviewRejectsInvalidBeforeModel(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "run")
	model := newFakeAPI([]fakeRule{{Turn: 1, Tool: "lean_check", Arguments: json.RawMessage(`{}`)}, {Turn: 2, LastToolContains: "forbidden", Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck","summary":"invalid"}`)}}, fakeChaos{})
	var reviewers atomic.Int32
	router := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var req fakeRequest
		json.Unmarshal(data, &req)
		if strings.Contains(req.Messages[0].Content, "You are reviewing") {
			reviewers.Add(1)
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		model.ServeHTTP(w, r)
	})
	o := runOptions{tasks: tasks, image: image, out: out, model: "mock", baseURL: "http://model", keyFile: key, modelHTTP: &http.Client{Transport: testTransport{router}}, checkMode: "review", lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 2, budget: 1, allowPeak: true}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if reviewers.Load() != 0 {
		t.Fatal("invalid proof sent to reviewer")
	}
	matches, _ := filepath.Glob(filepath.Join(out, "candidates", "*", "*.lean"))
	if len(matches) != 0 {
		t.Fatalf("saved invalid candidate: %v", matches)
	}
}
