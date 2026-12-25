package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Respect cancellation just as an HTTP transport does when its request is interrupted.
type contextAwareNode struct{ handler http.Handler }

func (n contextAwareNode) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := (testTransport{n.handler}).RoundTrip(req)
	if req.Context().Err() != nil {
		resp.Body.Close()
		return nil, req.Context().Err()
	}
	return resp, err
}

// Advance the test clock through a queue delay longer than the watchdog interval.
func TestQueuedLeanCheckOutlivesWatchdog(t *testing.T) {
	for _, tool := range []string{"lean_check", "bash"} {
		t.Run(tool, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				image, key, tasks := integrationFixtures(t, 1)
				args := json.RawMessage(`{}`)
				if tool == "bash" {
					args = json.RawMessage(`{"command":"lean_check"}`)
				}
				model := newFakeAPI([]fakeRule{
					{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
					{Turn: 2, Tool: tool, Arguments: args},
					{Turn: 3, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
				}, fakeChaos{})
				node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					select {
					case <-time.After(100 * time.Millisecond):
					case <-req.Context().Done():
						return
					}
					_ = json.NewEncoder(w).Encode(checkResult{Accepted: true, Outcome: "accepted"})
				})
				out := filepath.Join(t.TempDir(), "out")
				o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", leanURL: "http://node", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: contextAwareNode{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 5, budget: 1, stallTimeout: 30 * time.Millisecond, leanTimeout: time.Second}
				if err := runCommand(context.Background(), o); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(out, "packets/task000/meta.json")); err != nil {
					t.Fatal(err)
				}
				journal, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(journal), `"event":"watchdog"`) {
					t.Fatalf("watchdog fired: %s", journal)
				}
			})
		})
	}
}

func TestLeanTimeoutReturnsToolErrorAndCanRetry(t *testing.T) {
	for _, nodeTimeout := range []bool{false, true} {
		t.Run(map[bool]string{false: "client", true: "node"}[nodeTimeout], func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			model := newFakeAPI([]fakeRule{
				{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
				{Turn: 2, Tool: "lean_check"},
				{Turn: 3, LastToolContains: "timed out; retry lean_check", Tool: "lean_check"},
				{Turn: 4, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
			}, fakeChaos{})
			var calls atomic.Int32
			node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if calls.Add(1) == 1 {
					if nodeTimeout {
						_ = json.NewEncoder(w).Encode(checkResult{Outcome: "infra_error", Timeout: true, Region: "node deadline"})
						return
					}
					<-req.Context().Done()
					return
				}
				_ = json.NewEncoder(w).Encode(checkResult{Accepted: true, Outcome: "accepted"})
			})
			out := filepath.Join(t.TempDir(), "out")
			o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", leanURL: "http://node", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: contextAwareNode{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 5, budget: 1, stallTimeout: time.Second, leanTimeout: 40 * time.Millisecond}
			synctest.Test(t, func(t *testing.T) {
				if err := runCommand(context.Background(), o); err != nil {
					t.Fatal(err)
				}
			})
			if calls.Load() != 2 {
				t.Fatalf("calls = %d", calls.Load())
			}
			if _, err := os.Stat(filepath.Join(out, "packets/task000/meta.json")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLeanTimeoutAppliesToElabAndPreservesParentCancellation(t *testing.T) {
	node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { <-req.Context().Done() })
	r := &runState{opts: runOptions{leanURL: "http://node", nodeHTTP: &http.Client{Transport: contextAwareNode{node}}, leanTimeout: 25 * time.Millisecond}, checks: map[string]*checkWait{}}
	g := &generator{run: r}
	synctest.Test(t, func(t *testing.T) {
		_, err := g.callElab(context.Background(), "theorem x : True := by sorry", "x")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("elab error: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = r.check(ctx, "text", "x")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("check error: %v", err)
		}
		ctx, done := (&runState{}).leanContext(context.Background())
		defer done()
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) < 29*time.Minute {
			t.Fatalf("default deadline: %v", deadline)
		}
	})
}

// Opt in to the real-time regression: AGENTOS_LONG_LEAN_TEST=1 go test -run TestRealTenMinuteLeanQueue -timeout 12m
func TestRealTenMinuteLeanQueue(t *testing.T) {
	if os.Getenv("AGENTOS_LONG_LEAN_TEST") != "1" {
		t.Skip("set AGENTOS_LONG_LEAN_TEST=1 for the ten-minute queue regression")
	}
	node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-time.After(10*time.Minute + time.Second):
		case <-req.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(checkResult{Accepted: true, Outcome: "accepted"})
	})
	r := &runState{opts: runOptions{leanURL: "http://node", nodeHTTP: &http.Client{Transport: contextAwareNode{node}}}, checks: map[string]*checkWait{}}
	ctx, watchdog := startLaneWatchdog(context.Background(), 10*time.Minute)
	result, err := r.check(ctx, "theorem x : True := by trivial", "x")
	fired := watchdog.stop()
	if err != nil || fired || !result.Accepted {
		t.Fatalf("result=%+v err=%v watchdog fired=%v", result, err, fired)
	}
}

func TestReviewWaitOutlivesWatchdogAndTimesOutRetryably(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(map[bool]string{false: "queued", true: "timeout"}[timeout], func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			lane := newFakeAPI([]fakeRule{
				{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
				{Turn: 2, Tool: "lean_check"},
				{Turn: 3, LastToolContains: "Model review timed out; retry lean_check", Tool: "lean_check"},
				{Turn: 3, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
				{Turn: 4, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
			}, fakeChaos{})
			reviewer := newFakeAPI([]fakeRule{{Turn: 1, Text: "VERDICT: likely-ok"}}, fakeChaos{})
			var reviewCount atomic.Int32
			model := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				body, _ := io.ReadAll(req.Body)
				var request fakeRequest
				_ = json.Unmarshal(body, &request)
				req.Body = io.NopCloser(bytes.NewReader(body))
				if len(request.Messages) > 0 && strings.Contains(request.Messages[0].Content, "You are reviewing") {
					call := reviewCount.Add(1)
					if timeout && call == 1 {
						<-req.Context().Done()
						return
					}
					if !timeout {
						select {
						case <-time.After(100 * time.Millisecond):
						case <-req.Context().Done():
							return
						}
					}
					reviewer.ServeHTTP(w, req)
					return
				}
				lane.ServeHTTP(w, req)
			})
			out := filepath.Join(t.TempDir(), "out")
			leanTimeout := time.Second
			if timeout {
				leanTimeout = 40 * time.Millisecond
			}
			o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: contextAwareNode{model}}, checkMode: "review", reviewMaxTurns: 2, reviewMaxTokens: 256, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 5, budget: 1, stallTimeout: 30 * time.Millisecond, leanTimeout: leanTimeout}
			synctest.Test(t, func(t *testing.T) {
				if err := runCommand(context.Background(), o); err != nil {
					t.Fatal(err)
				}
				if m, _ := filepath.Glob(filepath.Join(out, "unchecked/task000/*/meta.json")); len(m) != 1 {
					t.Fatalf("missing candidate: %v", m)
				}
				if timeout && reviewCount.Load() != 2 {
					t.Fatalf("review calls = %d", reviewCount.Load())
				}
			})
		})
	}
}

func TestGenerateProbeTimeoutIsRetryable(t *testing.T) {
	item := roadmapItem{ID: "n", Node: &roadmapNode{LeanHome: "TauCeti/Algebra/Fixture.lean", RoadmapRefs: []string{"ref"}}}
	text := "module\npublic import TauCeti.Base\nnamespace TauCeti.Algebra\n/-- n ref -/\ntheorem foo : P := sorry\n"
	file := "/work/tauceti/TauCeti/Algebra/foo.lean"
	var checks atomic.Int32
	node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/elab" {
			_ = json.NewEncoder(w).Encode(elabResult{Outcome: "sorry_only"})
			return
		}
		checks.Add(1)
		select {
		case <-time.After(40 * time.Millisecond):
		case <-req.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(checkResult{Outcome: "error", ErrorCount: 1})
	})
	out := t.TempDir()
	tasks, err := os.Create(filepath.Join(out, "tasks"))
	if err != nil {
		t.Fatal(err)
	}
	defer tasks.Close()
	r := &runState{opts: runOptions{project: *tauCetiSpec(t).Project, out: out, leanURL: "http://node", nodeHTTP: &http.Client{Transport: contextAwareNode{node}}, leanTimeout: 20 * time.Millisecond}, checks: map[string]*checkWait{}, world: &World{files: map[string]string{}}}
	g := &generator{run: r, modules: map[string]bool{"TauCeti.Base": true}, names: map[string]bool{}, statements: map[string]bool{}, perItem: map[string]int{}, rejections: map[string]int{}, tasks: tasks}
	synctest.Test(t, func(t *testing.T) {
		ctx, watchdog := startLaneWatchdog(context.Background(), 15*time.Millisecond)
		defer func() {
			if watchdog.stop() {
				t.Error("watchdog fired during the Lean probes")
			}
		}()
		position := 0
		got := g.submit(ctx, item, file, text, "foo", true, nil, "medium", &position)
		if !strings.HasPrefix(got, "tool error: triviality probe failed; retry submit_problem: exact?: ") ||
			!strings.HasSuffix(got, context.DeadlineExceeded.Error()) || checks.Load() != 1 || len(g.rejections) != 0 {
			t.Fatalf("first result %q, checks %d, rejections %v", got, checks.Load(), g.rejections)
		}
		r.opts.leanTimeout = time.Second
		got = g.submit(ctx, item, file, text, "foo", true, nil, "medium", &position)
		if got != "accepted" || checks.Load() != 7 {
			t.Fatalf("result %q, checks %d", got, checks.Load())
		}
	})
}
