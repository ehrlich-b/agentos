package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type reviewScenario struct {
	mu               sync.Mutex
	worker, reviewer int
}

func (s *reviewScenario) next(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	instructions, _ := body["instructions"].(string)
	review := instructions == reviewerPrompt
	tools, _ := body["tools"].([]any)
	if review {
		if body["model"] != "reviewer-model" {
			t.Errorf("review model: %v", body["model"])
		}
		if len(tools) != 3 {
			t.Errorf("review tools: %v", tools)
		}
		s.reviewer++
		if s.reviewer == 2 {
			input, _ := body["input"].([]any)
			found := false
			for _, value := range input {
				item, _ := value.(map[string]any)
				output, _ := item["output"].(string)
				if item["type"] == "function_call_output" && item["call_id"] == "review1" && strings.Contains(output, "theorem foo") {
					found = true
				}
			}
			if !found {
				t.Errorf("missing review tool output: %v", input)
			}
		}
		if s.reviewer == 1 {
			return map[string]any{"type": "function_call", "call_id": "review1", "name": "cat", "arguments": `{"path":"Proof.lean"}`}
		}
		return map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": "VERDICT: likely-ok"}}}
	}
	if body["model"] != "worker-model" {
		t.Errorf("worker model: %v", body["model"])
	}
	s.worker++
	if s.worker == 1 {
		return map[string]any{"type": "function_call", "call_id": "worker1", "name": "edit_file", "arguments": `{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`}
	}
	return map[string]any{"type": "function_call", "call_id": "worker2", "name": "finish", "arguments": `{"status":"proved","summary":"proof"}`}
}
func verifyReviewOutputs(t *testing.T, out string) {
	t.Helper()
	candidates, err := candidateList(out)
	if err != nil || len(candidates) != 1 || candidates[0].priority != 0 {
		t.Fatalf("candidates: %+v %v", candidates, err)
	}
	if files, _ := filepath.Glob(filepath.Join(out, "unchecked", "task000", "*", "meta.json")); len(files) != 1 {
		t.Fatalf("unchecked: %v", files)
	}
	report, err := readReport(out)
	if err != nil || report.ReviewerTokens == 0 || report.Accepted != 0 || report.Spent <= 0 || report.Tokens <= report.ReviewerTokens {
		t.Fatalf("report: %+v %v", report, err)
	}
	var table bytes.Buffer
	node := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var q checkRequest
		_ = json.NewDecoder(req.Body).Decode(&q)
		accepted := strings.Contains(q.Text, "trivial")
		outcome := "error"
		if accepted {
			outcome = "accepted"
		}
		_ = json.NewEncoder(w).Encode(checkResult{Accepted: accepted, Outcome: outcome})
	})
	if err := checkCandidates(context.Background(), out, "http://node", "", 1, &http.Client{Transport: testTransport{node}}, &table); err != nil {
		t.Fatal(err)
	}
	report, err = readReport(out)
	if err != nil || report.Accepted != 1 {
		t.Fatalf("checked: %+v %v %s", report, err, table.String())
	}
}
func TestResponsesReviewRunAndCheckCandidates(t *testing.T) {
	for _, provider := range []string{"openai-plan", "sail"} {
		t.Run(provider, func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			out := filepath.Join(t.TempDir(), "out")
			scenario := &reviewScenario{}
			o := runOptions{provider: provider, model: "worker-model", reviewModel: "reviewer-model", tasks: tasks, image: image, out: out, keyFile: key, checkMode: "review", reviewEffort: "low", reviewMaxTokens: 256, reviewMaxTurns: 4, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 4, budget: 1, allowPeak: true, priceSet: true, priceTable: tokenPrices{1, 1, 1}}
			var workerKey, reviewerKey string
			var keyMu sync.Mutex
			if provider == "openai-plan" {
				planTestCredential(t)
				srv := fakeWSServer(t, func(_ *http.Request, f *wsFake) {
					for {
						_, data, err := f.read()
						if err != nil {
							return
						}
						var body map[string]any
						if json.Unmarshal(data, &body) != nil {
							t.Error("invalid websocket body")
							return
						}
						review := body["instructions"] == reviewerPrompt
						keyMu.Lock()
						if review {
							if reviewerKey == "" {
								reviewerKey, _ = body["prompt_cache_key"].(string)
							} else if body["prompt_cache_key"] != reviewerKey || body["previous_response_id"] == nil {
								t.Errorf("review continuation: %s", data)
							}
						} else {
							if workerKey == "" {
								workerKey, _ = body["prompt_cache_key"].(string)
							} else if body["prompt_cache_key"] != workerKey || body["previous_response_id"] == nil {
								t.Errorf("worker continuation: %s", data)
							}
						}
						keyMu.Unlock()
						item := scenario.next(t, body)
						if item["type"] == "message" {
							_ = f.write(1, true, []byte(`{"type":"response.output_text.delta","delta":"VERDICT: likely-ok"}`))
						} else {
							event, _ := json.Marshal(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item})
							_ = f.write(1, true, event)
						}
						_ = f.write(1, true, completed(fmt.Sprintf("r%d", time.Now().UnixNano())))
					}
				})
				o.baseURL, o.planTransport = srv.URL+"/v1", "websocket"
				o.modelHTTP = &http.Client{Transport: &http.Transport{DialContext: srv.dial}}
			} else {
				o.baseURL, o.sailTier = "http://fake/v1", "flex"
				var mu sync.Mutex
				responses := map[string]map[string]any{}
				var seq int
				handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					if req.Method == "POST" {
						var body map[string]any
						_ = json.NewDecoder(req.Body).Decode(&body)
						if body["background"] != true || body["store"] != true {
							t.Errorf("flex request: %v", body)
						}
						item := scenario.next(t, body)
						seq++
						id := fmt.Sprintf("r%d", seq)
						responses[id] = item
						w.WriteHeader(http.StatusAccepted)
						fmt.Fprintf(w, `{"id":%q}`, id)
						return
					}
					id := filepath.Base(req.URL.Path)
					_ = json.NewEncoder(w).Encode(map[string]any{"status": "completed", "output": []any{responses[id]}, "usage": map[string]any{"input_tokens": 100, "output_tokens": 10}})
				})
				o.modelHTTP = &http.Client{Transport: testTransport{handler}}
			}
			if err := runCommand(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			if scenario.worker != 2 || scenario.reviewer != 2 {
				t.Fatalf("requests: %+v", scenario)
			}
			if provider == "openai-plan" && (workerKey == "" || reviewerKey == "" || workerKey == reviewerKey) {
				t.Fatalf("socket keys %q %q", workerKey, reviewerKey)
			}
			data, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
			for _, part := range []string{`"event":"reviewer_request"`, `"model":"reviewer-model"`, `"verdict":"likely-ok"`} {
				if !bytes.Contains(data, []byte(part)) {
					t.Errorf("missing %s", part)
				}
			}
			if provider == "openai-plan" && (!bytes.Contains(data, []byte(`"transport":"websocket"`)) || !bytes.Contains(data, []byte(`"previous_response_id_used":true`))) {
				t.Errorf("plan journal: %s", data)
			}
			report, err := readReport(out)
			wantCost := 0.0004
			if provider == "sail" {
				wantCost = 0.00044
			}
			if err != nil || math.Abs(report.Spent-wantCost) > 1e-10 {
				t.Errorf("review costs not included: got %v want %v (%v)", report.Spent, wantCost, err)
			}
			verifyReviewOutputs(t, out)
		})
	}
}

func TestReviewFlexHungAcceptedRequestCancelsWithoutResubmission(t *testing.T) {
	var submits, cancels atomic.Int32
	c := fastFlexClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			cancels.Add(1)
			fmt.Fprint(w, `{}`)
			return
		}
		if r.Method == "POST" {
			submits.Add(1)
			w.WriteHeader(202)
			fmt.Fprint(w, `{"id":"review"}`)
			return
		}
		fmt.Fprint(w, `{"status":"queued"}`)
	}))
	c.longStart = true
	c.followupTokenTimeout = 25 * time.Millisecond
	out := t.TempDir()
	journal, _ := os.Create(filepath.Join(out, "journal"))
	defer journal.Close()
	r := &runState{opts: runOptions{provider: "sail", sailTier: "flex", out: out, model: "fake", longStart: true, reviewMaxTurns: 2, reviewMaxTokens: 100, budget: 1}, client: c, journal: journal, admission: make(chan struct{}, 1), drained: make(chan struct{})}
	synctest.Test(t, func(t *testing.T) {
		ctx := newRequestChain(context.Background())
		ctx = nextChainRequest(ctx)
		_, _, err := r.review(ctx, nil, task{taskInput: taskInput{proofTaskInput: proofTaskInput{ID: "task"}}}, "theorem foo : True := by trivial", 1, 1, 1, &Usage{}, new(float64))
		if err == nil || !strings.Contains(err.Error(), "queue timeout") || submits.Load() != 1 || cancels.Load() != 1 {
			t.Fatalf("err %v submits %d cancels %d", err, submits.Load(), cancels.Load())
		}
	})
}

func TestReviewResponseTimeoutAndRetry(t *testing.T) {
	for _, provider := range []string{"openai-plan", "sail"} {
		t.Run(provider, func(t *testing.T) {
			var calls atomic.Int32
			var c *modelClient
			if provider == "openai-plan" {
				srv := fakeWSServer(t, func(_ *http.Request, f *wsFake) {
					_, _, err := f.read()
					if err != nil {
						return
					}
					if calls.Add(1) == 1 {
						_, _, _ = f.read()
						return
					}
					_ = f.write(1, true, []byte(`{"type":"response.output_text.delta","delta":"VERDICT: likely-ok"}`))
					_ = f.write(1, true, completed("done"))
				})
				c = newModelClient(srv.URL+"/v1", "", 1)
				c.plan = &planResponseClient{auth: wsAuth(t), endpoint: srv.URL + "/v1", transport: "websocket", dialContext: srv.dial}
				c.longStart = true
				c.firstTokenTimeout = time.Second
				c.followupTokenTimeout = 30 * time.Millisecond
			} else {
				c = fastFlexClient(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.Method == "POST" {
						if calls.Add(1) == 1 {
							<-req.Context().Done()
							return
						}
						w.WriteHeader(202)
						fmt.Fprint(w, `{"id":"review"}`)
						return
					}
					fmt.Fprint(w, `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"VERDICT: likely-ok"}]}],"usage":{"input_tokens":100}}`)
				}))
				c.longStart = true
				c.followupTokenTimeout = 30 * time.Millisecond
			}
			out := t.TempDir()
			journal, err := os.Create(filepath.Join(out, "journal"))
			if err != nil {
				t.Fatal(err)
			}
			defer journal.Close()
			r := &runState{opts: runOptions{provider: provider, sailTier: "flex", out: out, model: "fake", longStart: true, reviewMaxTurns: 2, reviewMaxTokens: 100, budget: 1}, client: c, journal: journal, admission: make(chan struct{}, 1), drained: make(chan struct{})}
			ctx := newRequestChain(context.Background())
			ctx = nextChainRequest(ctx)
			result, verdict, err := r.review(ctx, nil, task{taskInput: taskInput{proofTaskInput: proofTaskInput{ID: "task"}}}, "theorem foo : True := by trivial", 1, 1, 1, &Usage{}, new(float64))
			if err != nil || verdict != "likely-ok" || !strings.Contains(result, "Model review (not Lean)") || calls.Load() != 2 {
				t.Fatalf("result %q verdict %q calls %d err %v", result, verdict, calls.Load(), err)
			}
			data, _ := os.ReadFile(journal.Name())
			if !bytes.Contains(data, []byte(`"retry_count":1`)) {
				t.Fatalf("no retry in journal: %s", data)
			}
		})
	}
}

func TestPlanReviewerLimitDrainsRun(t *testing.T) {
	srv := fakeWSServer(t, func(_ *http.Request, f *wsFake) {
		if _, _, err := f.read(); err != nil {
			return
		}
		_ = f.write(1, true, []byte(`{"type":"error","error":{"code":"subscription_sharing_usage_limit_exceeded"}}`))
	})
	c := newModelClient(srv.URL+"/v1", "", 1)
	c.plan = &planResponseClient{auth: wsAuth(t), endpoint: srv.URL + "/v1", transport: "websocket", dialContext: srv.dial}
	out := t.TempDir()
	journal, err := os.Create(filepath.Join(out, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	r := &runState{opts: runOptions{provider: "openai-plan", out: out, model: "gpt-6-luna", reviewMaxTurns: 2, reviewMaxTokens: 100, budget: 1, leanTimeout: time.Second}, client: c, journal: journal, admission: make(chan struct{}, 1), drained: make(chan struct{})}
	synctest.Test(t, func(t *testing.T) {
		_, _, err := r.review(context.Background(), nil, task{taskInput: taskInput{proofTaskInput: proofTaskInput{ID: "task"}}}, "theorem foo : True := by trivial", 1, 1, 1, &Usage{}, new(float64))
		if !errors.Is(err, errPlanLimit) || !r.isDrained() || !c.plan.isLimited() {
			t.Fatalf("err %v drained %v limited %v", err, r.isDrained(), c.plan.isLimited())
		}
	})
}
