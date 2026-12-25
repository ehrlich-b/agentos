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
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
)

func outageRun(t *testing.T, tasks int, observe func(task, int, string)) runOptions {
	t.Helper()
	image, _, taskFile := integrationFixtures(t, tasks)
	fake := newFakeAPI([]fakeRule{
		{TaskID: "task001", Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)},
		{TaskID: "task002", Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)},
		{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
		{Turn: 2, Tool: "lean_check"},
		{Turn: 3, LastToolContains: `"outcome":"accepted"`, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
		{Turn: 3, Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)},
	}, fakeChaos{})
	model := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		data, err := io.ReadAll(req.Body)
		var message fakeRequest
		if err != nil || json.Unmarshal(data, &message) != nil {
			t.Error("could not decode fake model request")
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		observe(fakeTask(message.Messages))
		req.Body = io.NopCloser(bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer fake-model")
		fake.ServeHTTP(w, req)
	})
	addr := listenLeanFixture(t, "127.0.0.1:0")
	nodeURL := "http://" + addr.Addr().String()
	if err := addr.Close(); err != nil {
		t.Fatal(err)
	}
	return runOptions{
		tasks: taskFile, image: image, out: filepath.Join(t.TempDir(), "out"), keyFile: "none",
		baseURL: "http://fake-model", modelHTTP: &http.Client{Transport: testTransport{model}},
		leanURL: nodeURL, nodeHTTP: &http.Client{Transport: &http.Transport{}},
		lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 3, budget: 1, allowPeak: true,
	}
}

func listenLeanFixture(t *testing.T, addr string) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return listener
}

func waitOutageJournal(t *testing.T, out string, marker string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
		if err == nil && strings.Contains(string(data), marker) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("journal never contained %s", marker)
}

func TestLeanNodeOutagePausesAndRecovers(t *testing.T) {
	nodeDown := make(chan struct{})
	otherStarted := make(chan struct{})
	var signalOtherStarted sync.Once
	var receivedVerdict atomic.Bool
	o := outageRun(t, 3, func(task task, turn int, last string) {
		if task.ID == "task001" {
			signalOtherStarted.Do(func() { close(otherStarted) })
			select {
			case <-nodeDown:
			case <-t.Context().Done():
				return
			}
		}
		if task.ID == "task000" && turn == 1 {
			select {
			case <-otherStarted:
			case <-t.Context().Done():
				return
			}
		}
		if task.ID == "task000" && turn == 3 {
			if !strings.Contains(last, `"region":"real verdict after outage"`) || strings.Contains(last, "connection refused") {
				t.Errorf("model received %q", last)
			}
			receivedVerdict.Store(true)
		}
	})
	o.lanes, o.leanRetryMax = 2, 6*time.Second
	o.stallTimeout = 12 * time.Second
	done := make(chan error, 1)
	go func() { done <- runCommand(t.Context(), o) }()
	waitOutageJournal(t, o.out, `"event":"node_down"`)
	close(nodeDown)
	var checks atomic.Int32
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case err := <-done:
		t.Fatalf("run ended while node was down: %v", err)
	case <-timer.C:
	}
	listener := listenLeanFixture(t, strings.TrimPrefix(o.leanURL, "http://"))
	node := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		checks.Add(1)
		var check checkRequest
		if err := json.NewDecoder(req.Body).Decode(&check); err != nil || check.Decl != "foo" || !strings.Contains(check.Text, "trivial") {
			t.Errorf("unexpected retried check: %+v, %v", check, err)
		}
		_ = json.NewEncoder(w).Encode(checkResult{Accepted: true, Outcome: "accepted", Region: "real verdict after outage"})
	})}
	defer node.Close()
	go func() { _ = node.Serve(listener) }()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !receivedVerdict.Load() || checks.Load() != 1 {
		t.Fatalf("model received verdict %v, node served %d checks", receivedVerdict.Load(), checks.Load())
	}
	down, up, idle, next := -1, -1, -1, -1
	for i, event := range readBusyJournal(t, o.out) {
		switch event["event"] {
		case "node_down":
			if down != -1 || !strings.Contains(str(event["error"]), "connection refused") {
				t.Fatalf("unexpected node_down: %v", event)
			}
			down = i
		case "node_up":
			if up != -1 || down == -1 {
				t.Fatalf("unexpected node_up: %v", event)
			}
			up = i
		case "attempt_start":
			if down >= 0 && up < 0 {
				t.Fatalf("attempt started during outage: %v", event)
			}
			if event["task"] == "task002" {
				next = i
			}
		case "attempt_end":
			if event["task"] == "task001" {
				idle = i
			}
		}
	}
	if !(down >= 0 && down < idle && idle < up && up < next) {
		t.Fatalf("event offsets: node_down=%d idle lane=%d node_up=%d next attempt=%d", down, idle, up, next)
	}
	t.Logf("same check served once, model received verdict, journal offsets down=%d idle=%d up=%d next=%d", down, idle, up, next)
}

func TestLeanNodeOutageOutcome(t *testing.T) {
	for _, tc := range []struct {
		name              string
		retry, deadline   time.Duration
		want              string
		wantModelRequests int32
	}{
		{"window_expires", 2 * time.Second, 0, "infra_error", 2},
		{"attempt_deadline", 5 * time.Second, 750 * time.Millisecond, "infra_error", 2},
		{"retry_disabled", 0, 0, "stuck", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			o := outageRun(t, 1, func(_ task, turn int, last string) {
				requests.Add(1)
				if turn == 3 && (tc.retry != 0 || !strings.Contains(last, "connection refused")) {
					t.Errorf("unexpected model follow-up: %q", last)
				}
			})
			o.leanRetryMax, o.attemptTimeout = tc.retry, tc.deadline
			if err := runCommand(t.Context(), o); err != nil {
				t.Fatal(err)
			}
			if got := requests.Load(); got != tc.wantModelRequests {
				t.Fatalf("model requests = %d, want %d", got, tc.wantModelRequests)
			}
			var status map[string]any
			data, err := os.ReadFile(filepath.Join(o.out, "status.json"))
			if err != nil || json.Unmarshal(data, &status) != nil {
				t.Fatalf("status: %s, %v", data, err)
			}
			wantInfra := 0
			wantFailed := 1
			if tc.want == "infra_error" {
				wantInfra, wantFailed = 1, 0
			}
			if num(status["accepted"]) != 0 || status["failed"] != float64(wantFailed) || status["infra_error"] != float64(wantInfra) {
				t.Fatalf("incorrect status: %s", data)
			}
			report, err := readReport(o.out)
			if err != nil || len(report.Tasks) != 1 || report.Tasks[0].Outcome != tc.want || report.InfraErrors != wantInfra ||
				report.Accepted != 0 || report.Failures["infra_error"] != 0 || report.StopReason != map[bool]string{true: "drain", false: "all_tasks_done"}[tc.name == "window_expires"] {
				t.Fatalf("incorrect report: %+v, %v", report, err)
			}
			var downs, ups, ends int
			for _, event := range readBusyJournal(t, o.out) {
				switch event["event"] {
				case "node_down":
					downs++
				case "node_up":
					ups++
				case "attempt_end":
					ends++
					if event["outcome"] != tc.want {
						t.Fatalf("unexpected attempt outcome: %v", event)
					}
				}
			}
			if downs != wantInfra || ups != 0 || ends != 1 {
				t.Fatalf("unexpected journal: down=%d up=%d ends=%d", downs, ups, ends)
			}
			t.Logf("outcome=%s accepted=0 failed=%d infra_error=%d stop=%s", tc.want, wantFailed, wantInfra, report.StopReason)
		})
	}
}

func TestLeanNodeOutageHTTPResponses(t *testing.T) {
	cases := []struct {
		status int
		retry  bool
	}{
		{http.StatusBadGateway, true}, {http.StatusServiceUnavailable, true}, {http.StatusGatewayTimeout, true},
		{http.StatusUnauthorized, false}, {http.StatusInternalServerError, false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			calls := 0
			node := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				if calls == 1 {
					w.WriteHeader(tc.status)
					return
				}
				_ = json.NewEncoder(w).Encode(checkResult{Outcome: "error", Region: "Lean diagnostic"})
			})
			dir := t.TempDir()
			journal, err := os.Create(filepath.Join(dir, "journal.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			defer journal.Close()
			r := &runState{journal: journal, checks: map[string]*checkWait{}, opts: runOptions{
				leanURL: "http://node", leanRetryMax: time.Second, nodeHTTP: &http.Client{Transport: testTransport{node}},
			}}
			res, err := r.check(t.Context(), "proof", "foo")
			if tc.retry {
				if err != nil || calls != 2 || res.Outcome != "error" || res.Region != "Lean diagnostic" {
					t.Fatalf("calls=%d result=%+v err=%v", calls, res, err)
				}
			} else if err == nil || calls != 1 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestLeanNodeOutageSharedDialDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		retrying bool
	}{
		{name: "initial_dial"},
		{name: "connected_retry", retrying: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inFlight := make(chan struct{})
			ctx, cancel := context.WithCancel(t.Context())
			journal, err := os.Create(filepath.Join(t.TempDir(), "journal.jsonl"))
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			defer journal.Close()
			calls := 0
			r := &runState{journal: journal, checks: map[string]*checkWait{}, opts: runOptions{
				leanURL: "http://node", leanRetryMax: 3 * time.Second,
				nodeHTTP: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					trace := httptrace.ContextClientTrace(req.Context())
					trace.ConnectStart("tcp", "node")
					if tc.retrying {
						trace.GotConn(httptrace.GotConnInfo{})
						if calls == 1 {
							return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
						}
					}
					close(inFlight)
					<-req.Context().Done()
					return nil, req.Context().Err()
				})},
			}}
			owner := make(chan error, 1)
			go func() {
				_, err := r.check(ctx, "proof", "foo")
				owner <- err
			}()
			defer func() {
				cancel()
				<-owner
			}()
			select {
			case <-inFlight:
			case <-time.After(time.Second):
				t.Fatal("owner never started the shared request")
			}
			waiter, stop := context.WithTimeout(t.Context(), 25*time.Millisecond)
			defer stop()
			if _, err := r.check(waiter, "proof", "foo"); !errors.Is(err, errLeanNodeUnavailable) {
				t.Fatalf("shared check returned %v, want node unavailable", err)
			}
		})
	}
}

func TestLeanNodeOutageHTTPErrorKeepsDispatchPaused(t *testing.T) {
	dir := t.TempDir()
	journal, err := os.Create(filepath.Join(dir, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	var healthy atomic.Bool
	r := &runState{journal: journal, checks: map[string]*checkWait{}, opts: runOptions{
		leanURL: "http://node", leanRetryMax: 3 * time.Second,
		nodeHTTP: &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var check checkRequest
			if err := json.NewDecoder(req.Body).Decode(&check); err != nil {
				t.Error(err)
			}
			switch {
			case check.Decl == "broken":
				http.Error(w, "server error", http.StatusInternalServerError)
			case !healthy.Load():
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				_ = json.NewEncoder(w).Encode(checkResult{Outcome: "accepted", Accepted: true})
			}
		})}},
	}}
	done := make(chan error, 1)
	go func() {
		_, err := r.check(t.Context(), "proof", "held")
		done <- err
	}()
	waitOutageJournal(t, dir, `"event":"node_down"`)
	if _, err := r.check(t.Context(), "proof", "broken"); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("second check returned %v, want HTTP 500", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if r.startAttempt(ctx, "next", map[string]any{"event": "attempt_start"}) {
		t.Fatal("HTTP 500 unblocked dispatch")
	}
	healthy.Store(true)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !r.startAttempt(t.Context(), "next", map[string]any{"event": "attempt_start"}) {
		t.Fatal("verdict did not unblock dispatch")
	}
	var events []string
	for _, event := range readBusyJournal(t, dir) {
		events = append(events, str(event["event"]))
	}
	if got := strings.Join(events, ","); got != "node_down,node_up,attempt_start" {
		t.Fatalf("journal events: %s", got)
	}
}

func TestLeanNodeOutageRetriesVerdictBodyReset(t *testing.T) {
	dir := t.TempDir()
	journal, err := os.Create(filepath.Join(dir, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	calls := 0
	r := &runState{journal: journal, checks: map[string]*checkWait{}, opts: runOptions{
		leanURL: "http://node", leanRetryMax: time.Second,
		nodeHTTP: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			var body io.Reader = strings.NewReader(`{"outcome":"accepted","accepted":true}`)
			if calls < 3 {
				body = io.MultiReader(strings.NewReader(`{"outcome":`), iotest.ErrReader(syscall.ECONNRESET))
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
		})},
	}}
	result, err := r.check(t.Context(), "proof", "foo")
	if err != nil || calls != 3 || !result.Accepted {
		t.Fatalf("calls=%d result=%+v err=%v", calls, result, err)
	}
	events := readBusyJournal(t, dir)
	if len(events) != 2 || events[0]["event"] != "node_down" || events[1]["event"] != "node_up" {
		t.Fatalf("journal events: %v", events)
	}
}
