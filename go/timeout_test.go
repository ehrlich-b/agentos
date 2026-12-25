package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestLongStartChainFollowupTimeoutAndRetry(t *testing.T) {
	c := newModelClient("http://model", "")
	c.longStart = true
	c.firstTokenTimeout = 500 * time.Millisecond
	c.followupTokenTimeout = 35 * time.Millisecond
	var calls atomic.Int32
	c.client = &http.Client{Transport: contextAwareNode{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if calls.Add(1) == 1 {
			select {
			case <-time.After(100 * time.Millisecond):
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
			case <-req.Context().Done():
			}
			return
		}
		<-req.Context().Done()
	})}}
	r := &runState{client: c}
	ctx := newRequestChain(context.Background())
	first, _, err := r.modelRequest(ctx, map[string]any{})
	if err != nil || first.Message.Content != "ok" {
		t.Fatalf("first: %+v %v", first, err)
	}
	started := time.Now()
	second, _, err := r.modelRequest(ctx, map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "first-token timeout") || calls.Load() != 3 || second.RetryCount != 1 || !strings.Contains(strings.Join(second.RetryReasons, ","), "may_double_bill") {
		t.Fatalf("followup calls=%d: %+v %v", calls.Load(), second, err)
	}
	if d := time.Since(started); d > 2*time.Second {
		t.Fatalf("followup took %v", d)
	}
}

func TestAttemptTimeoutDoesNotBlockOtherLanes(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 5)
	out := filepath.Join(t.TempDir(), "out")
	release := make(chan struct{})
	defer close(release)
	slowRequest := make(chan context.Context, 1)
	fake := newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}}, fakeChaos{})
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		if strings.Contains(string(b), `task000`) {
			slowRequest <- req.Context()
			<-req.Context().Done()
			<-release
			return nil, req.Context().Err()
		}
		req.Body = io.NopCloser(strings.NewReader(string(b)))
		return (testTransport{fake}).RoundTrip(req)
	})
	o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", leanURL: "http://node", modelHTTP: &http.Client{Transport: transport}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 4, attempts: 1, maxTokens: 1024, maxTurns: 5, budget: 1, attemptTimeout: 900 * time.Millisecond}
	start := time.Now()
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("run duration %v", elapsed)
	}
	select {
	case ctx := <-slowRequest:
		if ctx.Err() == nil {
			t.Fatal("slow request was not canceled")
		}
	default:
		t.Fatal("slow request did not reach the transport")
	}
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	outcomes := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		var e struct{ Event, Task, Outcome string }
		if json.Unmarshal([]byte(line), &e) == nil && e.Event == "attempt_end" {
			outcomes[e.Task] = e.Outcome
		}
	}
	if len(outcomes) != 5 || outcomes["task000"] != "attempt_timeout" {
		t.Fatalf("outcomes: %v", outcomes)
	}
	for id, outcome := range outcomes {
		if id != "task000" && outcome != "stuck" {
			t.Fatalf("outcomes: %v", outcomes)
		}
	}
}

func TestAttemptTimeoutCancelsStuckLean(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "out")
	release := make(chan struct{})
	defer close(release)
	canceled := make(chan struct{})
	node := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		close(canceled)
		<-release
		return nil, req.Context().Err()
	})
	fake := newFakeAPI([]fakeRule{{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)}, {Turn: 2, Tool: "lean_check"}}, fakeChaos{})
	o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", leanURL: "http://node", modelHTTP: &http.Client{Transport: testTransport{fake}}, nodeHTTP: &http.Client{Transport: node}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 5, budget: 1, attemptTimeout: 100 * time.Millisecond}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("Lean request was not canceled")
	}
	data, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if !strings.Contains(string(data), `"outcome":"attempt_timeout"`) {
		t.Fatal(string(data))
	}
}

type blockedBody struct{ release <-chan struct{} }

func (b blockedBody) Read([]byte) (int, error) { <-b.release; return 0, io.EOF }
func (b blockedBody) Close() error             { <-b.release; return nil }

func TestTimedAttemptInterruptsUncooperativeResponseBody(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: blockedBody{release}}, nil
	})}
	parent, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	ctx := context.WithValue(parent, timedAttemptKey{}, true)
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://example.test", nil)
	resp, err := doRequest(client, req)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = io.ReadAll(resp.Body)
	if err == nil {
		t.Fatal("expected canceled read")
	}
	_ = resp.Body.Close()
	if time.Since(start) > time.Second {
		t.Fatal("blocked body held up attempt")
	}
}

func TestFirstTokenWindowWithoutLongStart(t *testing.T) {
	c := newModelClient("http://model", "")
	c.firstTokenTimeout = 5 * time.Second
	c.followupTokenTimeout = time.Millisecond
	ctx := newRequestChain(context.Background())
	_ = nextChainRequest(ctx)
	duration, followup := c.firstTokenWindow(nextChainRequest(ctx))
	if followup || duration != 5*time.Second {
		t.Fatalf("window %v followup %v", duration, followup)
	}
}

func TestTimedOutLaneContinuesToNextTask(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 2)
	out := filepath.Join(t.TempDir(), "out")
	release := make(chan struct{})
	defer close(release)
	fake := newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}}, fakeChaos{})
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		if strings.Contains(string(b), "task000") {
			<-release
			return nil, context.Canceled
		}
		req.Body = io.NopCloser(strings.NewReader(string(b)))
		return (testTransport{fake}).RoundTrip(req)
	})
	o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", leanURL: "http://node", modelHTTP: &http.Client{Transport: transport}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 5, budget: 1, attemptTimeout: 100 * time.Millisecond}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	journal := string(data)
	if !strings.Contains(journal, `"outcome":"attempt_timeout"`) || !strings.Contains(journal, `"outcome":"stuck"`) || !strings.Contains(journal, `"task":"task001"`) {
		t.Fatal(journal)
	}
}

func TestTimedAttemptCancelsCredentialLockWait(t *testing.T) {
	dir := t.TempDir()
	f, err := os.OpenFile(filepath.Join(dir, "openai-plan.json.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	parent, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	ctx := context.WithValue(parent, timedAttemptKey{}, true)
	a := &planAuth{dir: dir}
	called := false
	err = a.lockedContext(ctx, func() error { called = true; return nil })
	if err != context.DeadlineExceeded || called {
		t.Fatalf("lock wait: %v called=%v", err, called)
	}
}
