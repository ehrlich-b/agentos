package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fastFlexClient(handler http.Handler) *modelClient {
	c := newModelClient("http://fake/v1", "secret", 40)
	c.configure(runOptions{provider: "sail", sailTier: "flex"})
	c.client = &http.Client{Transport: testTransport{handler}}
	c.flexTiming = &flexTimings{first: 500 * time.Millisecond, subsequent: 100 * time.Millisecond, fast: time.Millisecond, slow: 2 * time.Millisecond, fastWindow: 20 * time.Millisecond}
	return c
}
func flexBody() map[string]any {
	return map[string]any{"model": "sail", "messages": []Message{{Role: "system", Content: "rules"}, {Role: "user", Content: "hello"}}, "tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "bash", "description": "shell", "parameters": map[string]any{"type": "object"}}}}, "reasoning_effort": "high"}
}
func TestFlexLifecycleToolRoundTrip(t *testing.T) {
	var submits, polls int
	c := fastFlexClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("X-Sail-Completion-Window") != "flex" {
			t.Error("missing headers")
		}
		if r.Method == "POST" {
			submits++
			data, _ := io.ReadAll(r.Body)
			var b map[string]any
			if json.Unmarshal(data, &b) != nil {
				t.Fatal("invalid body")
			}
			if b["background"] != true || b["store"] != true || b["stream"] != nil || b["instructions"] != "rules" || !strings.Contains(string(data), `"completion_window":"flex"`) || !strings.Contains(string(data), `"effort":"high"`) || !strings.Contains(string(data), `"name":"bash"`) {
				t.Errorf("bad body %s", data)
			}
			if submits == 2 && (!strings.Contains(string(data), `"type":"function_call_output"`) || !strings.Contains(string(data), `"call_id":"c1"`) || !strings.Contains(string(data), `"output":"result"`)) {
				t.Errorf("missing history: %s", data)
			}
			w.WriteHeader(202)
			fmt.Fprintf(w, `{"id":"r%d"}`, submits)
			return
		}
		polls++
		switch polls {
		case 1:
			fmt.Fprint(w, `{"status":"queued"}`)
		case 2:
			fmt.Fprint(w, `{"status":"in_progress"}`)
		case 3:
			fmt.Fprint(w, `{"status":"completed","output":[{"type":"function_call","call_id":"c1","name":"bash","arguments":"{}"}],"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":7}}}`)
		default:
			fmt.Fprint(w, `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}`)
		}
	}))
	body := flexBody()
	one, err := c.request(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	if len(one.Message.ToolCalls) != 1 || one.Message.ToolCalls[0].ID != "c1" || one.Usage.PromptCacheMiss != 60 || one.Usage.PromptCacheHit != 40 || one.Usage.Details.Reasoning != 7 || one.FlexAttempts[0].Polls != 3 || one.FlexAttempts[0].QueueToProgressMS == nil || one.FlexAttempts[0].SubmitToCompletedMS == nil {
		t.Fatalf("bad result %+v", one)
	}
	body["messages"] = append(body["messages"].([]Message), one.Message, Message{Role: "tool", ToolCallID: "c1", Content: "result"})
	two, err := c.request(context.Background(), body)
	if err != nil || two.Message.Content != "done" {
		t.Fatalf("result %+v %v", two, err)
	}
	if (runOptions{provider: "sail", sailTier: "flex"}).prices().cost(one.Usage, false) != (60*.05+40*.004+20*.15)/1e6 {
		t.Fatal("wrong Flex price")
	}
}
func TestFlexLongFirstTurnAndTimeoutRetry(t *testing.T) {
	t.Run("long first turn", func(t *testing.T) {
		var polls int
		c := fastFlexClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" {
				w.WriteHeader(202)
				fmt.Fprint(w, `{"id":"r1"}`)
				return
			}
			polls++
			if polls < 45 {
				fmt.Fprint(w, `{"status":"queued"}`)
			} else {
				fmt.Fprint(w, `{"status":"completed"}`)
			}
		}))
		c.longStart = true
		c.flexTiming.subsequent = 15 * time.Millisecond
		c.flexTiming.first = 500 * time.Millisecond
		c.flexTiming.slow = time.Millisecond
		ctx, wd := startLaneWatchdog(context.Background(), 10*time.Millisecond)
		defer wd.stop()
		result, err := c.request(ctx, flexBody())
		if err != nil || result.RetryCount != 0 || result.FlexAttempts[0].Polls < 45 {
			t.Fatalf("%+v %v", result, err)
		}
	})
	t.Run("cancel accepted response without resubmission", func(t *testing.T) {
		var submits, cancels atomic.Int32
		c := fastFlexClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/cancel") {
				cancels.Add(1)
				fmt.Fprint(w, `{}`)
				return
			}
			if r.Method == "POST" {
				n := submits.Add(1)
				w.WriteHeader(202)
				fmt.Fprintf(w, `{"id":"r%d"}`, n)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/r1") {
				fmt.Fprint(w, `{"status":"queued"}`)
			} else {
				fmt.Fprint(w, `{"status":"completed"}`)
			}
		}))
		c.flexTiming.subsequent = 30 * time.Millisecond
		result, err := c.request(context.Background(), flexBody())
		if err == nil || !strings.Contains(err.Error(), "queue timeout") || submits.Load() != 1 || cancels.Load() != 1 || result.RetryCount != 0 || len(result.FlexAttempts) != 1 || result.FlexAttempts[0].Cancels != 1 {
			t.Fatalf("%+v submits %d cancels %d err %v", result, submits.Load(), cancels.Load(), err)
		}
	})
}
func TestFlexSubmitRetryAfter(t *testing.T) {
	var submits int
	var first time.Time
	c := fastFlexClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			submits++
			if submits == 1 {
				first = time.Now()
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(503)
				return
			}
			if time.Since(first) < 950*time.Millisecond {
				t.Error("ignored submit Retry-After")
			}
			w.WriteHeader(202)
			fmt.Fprint(w, `{"id":"r1"}`)
			return
		}
		fmt.Fprint(w, `{"status":"completed"}`)
	}))
	c.flexTiming.subsequent = 3 * time.Second
	result, err := c.request(context.Background(), flexBody())
	if err != nil || submits != 2 || result.RetryCount != 0 {
		t.Fatalf("%+v submits=%d err=%v", result, submits, err)
	}
}

func TestFlexDefaultDeadlines(t *testing.T) {
	if defaultFlexTimings.first != 70*time.Minute || defaultFlexTimings.subsequent != 10*time.Minute || defaultFlexTimings.fast != 2*time.Second || defaultFlexTimings.slow != 10*time.Second || defaultFlexTimings.fastWindow != 30*time.Second {
		t.Fatal(defaultFlexTimings)
	}
}

func TestFlexPollRetryAfter(t *testing.T) {
	var polls int
	var first time.Time
	c := fastFlexClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			w.WriteHeader(202)
			fmt.Fprint(w, `{"id":"r1"}`)
			return
		}
		polls++
		if polls == 1 {
			first = time.Now()
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(429)
			return
		}
		if time.Since(first) < 950*time.Millisecond {
			t.Error("ignored Retry-After")
		}
		fmt.Fprint(w, `{"status":"completed"}`)
	}))
	c.flexTiming.subsequent = 3 * time.Second
	result, err := c.request(context.Background(), flexBody())
	if err != nil || result.FlexAttempts[0].Polls != 2 {
		t.Fatalf("%+v %v", result, err)
	}
}

func TestFlexRun200LanesHTTP2Admission(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 200)
	var mu sync.Mutex
	active, maxActive, completed, seq, peakGoroutines := 0, 0, 0, 0, 0
	var connections atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/warm" {
			fmt.Fprint(w, "ok")
			return
		}
		if r.ProtoMajor != 2 {
			t.Errorf("expected HTTP/2, got %s", r.Proto)
		}
		mu.Lock()
		if n := runtime.NumGoroutine(); n > peakGoroutines {
			peakGoroutines = n
		}
		if r.Method == "POST" {
			seq++
			id := seq
			active++
			if active > maxActive {
				maxActive = active
			}
			mu.Unlock()
			w.WriteHeader(202)
			fmt.Fprintf(w, `{"id":"r%d"}`, id)
			return
		}
		active--
		completed++
		mu.Unlock()
		fmt.Fprint(w, `{"status":"completed","output":[{"type":"function_call","call_id":"c1","name":"give_up","arguments":"{\"reason\":\"done\"}"}]}`)
	})
	listener := &pipeListener{ch: make(chan net.Conn), done: make(chan struct{})}
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Handler: handler, Protocols: protocols, ConnState: func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}}
	go server.Serve(listener)
	defer server.Close()
	modelClient := newModelClient("http://pipe/v1", "secret", 40)
	modelClient.configure(runOptions{provider: "sail", sailTier: "flex"})
	transport := modelClient.client.Transport.(*http.Transport)
	transport.Protocols = new(http.Protocols)
	transport.Protocols.SetUnencryptedHTTP2(true)
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		select {
		case listener.ch <- server:
			return client, nil
		case <-ctx.Done():
			client.Close()
			server.Close()
			return nil, ctx.Err()
		}
	}
	defer transport.CloseIdleConnections()
	client := modelClient.client
	resp, err := client.Get("http://pipe/warm")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	baseline := runtime.NumGoroutine()
	out := filepath.Join(t.TempDir(), "out")
	o := runOptions{provider: "sail", sailTier: "flex", model: "fake", baseURL: "http://pipe/v1", keyFile: key, tasks: tasks, image: image, out: out, lanes: 200, maxInflight: 40, attempts: 1, maxTokens: 16, maxTurns: 1, budget: 10, modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if seq != 200 || completed != 200 || active != 0 || maxActive > 40 || maxActive < 2 || connections.Load() > 4 || peakGoroutines > baseline+1200 {
		t.Fatalf("submitted=%d completed=%d active=%d max=%d connections=%d goroutines=%d baseline=%d", seq, completed, active, maxActive, connections.Load(), peakGoroutines, baseline)
	}
	journal, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil || !strings.Contains(string(journal), `"tier":"flex"`) || !strings.Contains(string(journal), `"poll_count":1`) || !strings.Contains(string(journal), `"submit_to_completed_ms"`) || strings.Count(string(journal), `"event":"http_attempt_start"`) != 400 || strings.Count(string(journal), `"event":"http_attempt"`) != 400 {
		t.Fatalf("missing journal telemetry: %v", err)
	}
}

func TestFlexPollTransientFailuresStayOnSameResponse(t *testing.T) {
	for _, scenario := range []string{"goaway", "503", "transport_timeout"} {
		t.Run(scenario, func(t *testing.T) {
			var submits, polls int
			var first time.Time
			var statuses []int
			c := fastFlexClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					submits++
					w.WriteHeader(http.StatusAccepted)
					fmt.Fprint(w, `{"id":"resp_123"}`)
					return
				}
				if r.URL.Path != "/v1/responses/resp_123" || r.Body != nil && r.Body != http.NoBody {
					t.Errorf("poll path/body: %s %v", r.URL.Path, r.Body)
				}
				polls++
				if scenario == "503" && polls <= 3 {
					if polls == 1 {
						first = time.Now()
					}
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				fmt.Fprint(w, `{"id":"resp_123","status":"completed"}`)
			}))
			base := c.client.Transport
			if scenario != "503" {
				failed := false
				c.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method == "GET" && !failed {
						failed = true
						if r.Body != nil && r.Body != http.NoBody {
							t.Error("GET has a body")
						}
						if scenario == "goaway" {
							return nil, fmt.Errorf("http2: Transport received Server's graceful shutdown GOAWAY")
						}
						return nil, context.DeadlineExceeded
					}
					return base.RoundTrip(r)
				})
			}
			ctx := context.WithValue(context.Background(), httpAttemptContextKey{}, httpAttemptObserver(func(start bool, _ string, _ int, _ time.Time, status int, _ string, _, _ int64, _ *httpErrorFields) error {
				if !start {
					statuses = append(statuses, status)
				}
				return nil
			}))
			result, err := c.request(ctx, flexBody())
			if err != nil || submits != 1 || result.RetryCount != 0 || result.HTTPStatus != 200 {
				t.Fatalf("result=%+v submits=%d err=%v", result, submits, err)
			}
			if scenario == "503" && (polls != 4 || time.Since(first) < 2*time.Millisecond) {
				t.Fatalf("polls=%d elapsed=%s", polls, time.Since(first))
			}
			if scenario != "503" && (result.FlexAttempts[0].Polls != 2 || len(statuses) != 3 || statuses[1] != 0) {
				t.Fatalf("poll telemetry %+v statuses=%v", result, statuses)
			}
		})
	}
}

func TestFlexSubmitTransportErrorRetriesOnce(t *testing.T) {
	var submits int
	c := fastFlexClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprint(w, `{"id":"resp_123"}`)
			return
		}
		fmt.Fprint(w, `{"id":"resp_123","status":"completed"}`)
	}))
	base := c.client.Transport
	c.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == "POST" {
			submits++
			if submits == 1 {
				return nil, fmt.Errorf("connection reset after submit")
			}
		}
		return base.RoundTrip(r)
	})
	result, err := c.request(context.Background(), flexBody())
	if err != nil || submits != 2 || result.RetryCount != 1 || !strings.Contains(strings.Join(result.RetryReasons, ","), "may_double_bill") {
		t.Fatalf("result=%+v submits=%d err=%v", result, submits, err)
	}
}

func TestFlexChainDeadlineIncludesReviewer(t *testing.T) {
	var submits int
	c := fastFlexClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			fmt.Fprint(w, `{}`)
			return
		}
		if r.Method == "POST" {
			submits++
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprintf(w, `{"id":"r%d"}`, submits)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/r1") {
			time.Sleep(45 * time.Millisecond)
			fmt.Fprint(w, `{"status":"completed"}`)
			return
		}
		fmt.Fprint(w, `{"status":"queued"}`)
	}))
	c.longStart = true
	c.followupTokenTimeout = 25 * time.Millisecond
	c.flexTiming.first = 400 * time.Millisecond
	r := &runState{client: c}
	ctx := newRequestChain(context.Background())
	if _, _, err := r.modelRequest(ctx, flexBody()); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	// Reviewer turn 1 must still be a follow-up in the enclosing attempt.
	result, _, err := r.modelRequest(ctx, flexBody())
	if err == nil || !strings.Contains(err.Error(), "queue timeout") || submits != 2 || result.RetryCount != 0 || time.Since(started) > 250*time.Millisecond {
		t.Fatalf("result=%+v submits=%d elapsed=%s err=%v", result, submits, time.Since(started), err)
	}
}

func TestFlexAttemptDeadlineInterruptsUncooperativePoll(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "out")
	release := make(chan struct{})
	defer close(release)
	enteredPoll := make(chan struct{})
	var cancels atomic.Int32
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == "POST" {
			if strings.HasSuffix(req.URL.Path, "/cancel") {
				cancels.Add(1)
				if req.Body != nil && req.Body != http.NoBody {
					t.Error("cancel has a body")
				}
			}
			return (testTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(202); fmt.Fprint(w, `{"id":"resp_123"}`) })}).RoundTrip(req)
		}
		close(enteredPoll)
		<-release
		return nil, context.Canceled
	})
	o := runOptions{provider: "sail", sailTier: "flex", tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: transport}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, attempts: 1, maxTokens: 16, maxTurns: 1, budget: 1, attemptTimeout: 2500 * time.Millisecond}
	start := time.Now()
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatal("attempt blocked on Flex poll")
	}
	select {
	case <-enteredPoll:
	default:
		t.Fatal("poll never started")
	}
	if cancels.Load() != 1 {
		t.Fatal("remote cancellation was not attempted")
	}
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil || !strings.Contains(string(data), `"outcome":"attempt_timeout"`) {
		t.Fatalf("journal: %s; %v", data, err)
	}
}

func TestFlexPollTimeoutReportsActualStatusAndDoesNotResubmit(t *testing.T) {
	for _, scenario := range []string{"503", "transport"} {
		t.Run(scenario, func(t *testing.T) {
			var submits, polls int
			c := fastFlexClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/cancel") {
					fmt.Fprint(w, `{}`)
					return
				}
				if r.Method == "POST" {
					submits++
					w.WriteHeader(202)
					fmt.Fprint(w, `{"id":"r1"}`)
					return
				}
				polls++
				if polls >= 3 {
					w.Header().Set("Retry-After", "1")
				}
				w.WriteHeader(503)
			}))
			c.flexTiming.subsequent = 80 * time.Millisecond
			if scenario == "transport" {
				base := c.client.Transport
				c.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method == "GET" {
						return nil, fmt.Errorf("connection reset")
					}
					return base.RoundTrip(r)
				})
			}
			result, err := c.request(context.Background(), flexBody())
			expected := 503
			if scenario == "transport" {
				expected = 0
			}
			if err == nil || !strings.Contains(err.Error(), "queue timeout") || submits != 1 || result.HTTPStatus != expected || result.FlexAttempts[0].Polls < 2 {
				t.Fatalf("result=%+v submits=%d err=%v", result, submits, err)
			}
		})
	}
}
