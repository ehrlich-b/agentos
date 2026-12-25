package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const stallFixtureVerdict = "verdict from the fixture node"

func runLeanStallFixture(t *testing.T, tasks int, node http.HandlerFunc, observe func(task, int, string) bool, flags ...string) string {
	t.Helper()
	image, key, taskFile := integrationFixtures(t, tasks)
	out := t.TempDir()
	secret := filepath.Join(t.TempDir(), "node-secret")
	if err := os.WriteFile(secret, []byte(strings.Repeat("a", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	fake := newFakeAPI([]fakeRule{
		{TaskID: "task001", Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)},
		{TaskID: "task002", Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)},
		{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
		{Turn: 2, Tool: "lean_check"},
		{Turn: 3, LastToolContains: stallFixtureVerdict, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
		{Turn: 3, Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)},
	}, fakeChaos{})
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, err := io.ReadAll(req.Body)
		var message fakeRequest
		if err != nil || json.Unmarshal(raw, &message) != nil {
			t.Error("invalid fixture model request")
			http.Error(w, "invalid fixture model request", http.StatusBadRequest)
			return
		}
		task, turn, last := fakeTask(message.Messages)
		if observe(task, turn, last) {
			req.Body = io.NopCloser(bytes.NewReader(raw))
			fake.ServeHTTP(w, req)
		} else {
			http.Error(w, "unexpected model request", http.StatusBadRequest)
		}
	}))
	defer model.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var proof checkRequest
		if req.URL.Path != "/check" || json.NewDecoder(req.Body).Decode(&proof) != nil ||
			proof.Decl != "foo" || !strings.Contains(proof.Text, "trivial") {
			t.Error("invalid fixture Lean request")
			http.Error(w, "invalid fixture Lean request", http.StatusBadRequest)
			return
		}
		node.ServeHTTP(w, req)
	}))
	defer server.Close()
	args := []string{"--no-sandbox", "--tasks", taskFile, "--image", image, "--out", out,
		"--base-url", model.URL, "--key-file", key, "--lean-url", server.URL, "--node-secret-file", secret,
		"--budget-usd", "1", "--max-turns", "3", "--lean-stall", "1s", "--lean-timeout", "8s"}
	if err := parseRun(append(args, flags...)); err != nil {
		t.Fatal(err)
	}
	return out
}

func replyLeanStallFixture(t *testing.T, w http.ResponseWriter, req *http.Request, delay time.Duration) {
	t.Helper()
	select {
	case <-time.After(delay):
		if err := json.NewEncoder(w).Encode(checkResult{Accepted: true, Outcome: "accepted", Region: stallFixtureVerdict}); err != nil {
			t.Error(err)
		}
	case <-req.Context().Done():
		t.Error("check canceled before the fixture could deliver its verdict")
	}
}

func TestLeanNodeStallRecovers(t *testing.T) {
	checkStarted := make(chan struct{})
	var checks atomic.Int32
	var verdicts atomic.Int32
	out := runLeanStallFixture(t, 3, func(w http.ResponseWriter, req *http.Request) {
		if checks.Add(1) == 1 {
			close(checkStarted)
		}
		replyLeanStallFixture(t, w, req, 3*time.Second)
	}, func(task task, turn int, last string) bool {
		if task.ID == "task001" {
			select {
			case <-checkStarted:
				time.Sleep(1500 * time.Millisecond)
			case <-time.After(5 * time.Second):
				t.Error("fixture Lean request never started")
			}
		}
		if task.ID == "task000" && turn == 3 {
			if !strings.Contains(last, stallFixtureVerdict) || !strings.Contains(last, `"outcome":"accepted"`) {
				t.Errorf("model received %q", last)
			}
			verdicts.Add(1)
		}
		return true
	}, "--lanes", "2")
	stall, idle, up, next := -1, -1, -1, -1
	for i, event := range readBusyJournal(t, out) {
		switch event["event"] {
		case "node_stall":
			if stall != -1 || event["outstanding"] != float64(1) || num(event["oldest_wait_ms"]) < 1000 {
				t.Fatalf("unexpected node_stall: %v", event)
			}
			stall = i
		case "node_up":
			if up != -1 || stall == -1 {
				t.Fatalf("unexpected node_up: %v", event)
			}
			up = i
		case "attempt_start":
			if stall >= 0 && up < 0 {
				t.Fatalf("attempt started during hold: %v", event)
			}
			if event["task"] == "task002" {
				next = i
			}
		case "attempt_end":
			if event["task"] == "task001" {
				idle = i
			}
			if event["task"] == "task000" && event["outcome"] != "accepted" {
				t.Fatalf("verdict outcome lost: %v", event)
			}
		}
	}
	if !(stall >= 0 && stall < idle && idle < up && up < next) || checks.Load() != 1 || verdicts.Load() != 1 {
		t.Fatalf("stall=%d idle=%d up=%d next=%d checks=%d model verdicts=%d", stall, idle, up, next, checks.Load(), verdicts.Load())
	}
	t.Logf("stall=%d idle=%d up=%d next=%d with one real verdict returned to the model", stall, idle, up, next)
}

func TestLeanNodeStallUnserved(t *testing.T) {
	for _, limit := range []string{"--attempt-timeout", "--lean-timeout"} {
		t.Run(strings.TrimPrefix(limit, "--"), func(t *testing.T) {
			var checks atomic.Int32
			out := runLeanStallFixture(t, 2, func(_ http.ResponseWriter, req *http.Request) {
				checks.Add(1)
				<-req.Context().Done()
			}, func(task task, turn int, last string) bool {
				if task.ID != "task000" || turn > 2 {
					t.Errorf("unexpected model request for %s turn %d: %q", task.ID, turn, last)
					return false
				}
				return true
			}, limit, "2200ms")
			var stalls, ends int
			for _, event := range readBusyJournal(t, out) {
				switch event["event"] {
				case "node_stall":
					stalls++
				case "node_up":
					t.Fatalf("recovery without a verdict: %v", event)
				case "attempt_end":
					ends++
					if stalls != 1 || event["task"] != "task000" || event["outcome"] != "infra_error" {
						t.Fatalf("unexpected attempt end: %v", event)
					}
				}
			}
			raw, err := os.ReadFile(filepath.Join(out, "status.json"))
			var status map[string]any
			if err != nil || json.Unmarshal(raw, &status) != nil || status["infra_error"] != float64(1) ||
				status["failed"] != float64(0) || status["lean_node_issue"] != "node_stall" ||
				!strings.Contains(str(status["lean_node_reason"]), "no verdict") || stalls != 1 || ends != 1 || checks.Load() != 1 {
				t.Fatalf("status %s, err=%v, stalls=%d ends=%d checks=%d", raw, err, stalls, ends, checks.Load())
			}
			t.Logf("one unserved attempt ended as infra_error, queued task stayed queued, status reason=%q", status["lean_node_reason"])
		})
	}
}

func TestLeanNodeStallSlowVerdict(t *testing.T) {
	for _, tc := range []struct {
		name, window string
		delay        time.Duration
	}{
		{"within_window", "1s", 300 * time.Millisecond},
		{"disabled", "0", 1100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var verdicts atomic.Int32
			out := runLeanStallFixture(t, 1, func(w http.ResponseWriter, req *http.Request) {
				replyLeanStallFixture(t, w, req, tc.delay)
			}, func(_ task, turn int, last string) bool {
				if turn == 3 && strings.Contains(last, stallFixtureVerdict) {
					verdicts.Add(1)
				}
				return true
			}, "--lean-stall", tc.window)
			for _, event := range readBusyJournal(t, out) {
				if oneOf(str(event["event"]), "node_stall", "node_up") {
					t.Fatalf("unexpected transition: %v", event)
				}
			}
			if verdicts.Load() != 1 || !completeProofPacket(out, "task000") {
				t.Fatal("slow verdict did not reach the model or proof packet")
			}
			t.Log("slow verdict reached the model and proof packet without a stall")
		})
	}
}
