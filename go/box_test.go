package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Exercise the real HTTP/1.1 transport over net.Pipe where socket binds are forbidden.
func vllmPipe(t *testing.T, handler http.Handler) *http.Client {
	t.Helper()
	l := &pipeListener{ch: make(chan net.Conn), done: make(chan struct{})}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	server := &http.Server{Handler: handler, Protocols: protocols}
	go server.Serve(l)
	t.Cleanup(func() { server.Close() })
	c := newModelClient("http://vllm/v1", "", 2).client
	tr := c.Transport.(*http.Transport)
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		a, b := net.Pipe()
		select {
		case l.ch <- b:
			return a, nil
		case <-ctx.Done():
			a.Close()
			b.Close()
			return nil, ctx.Err()
		}
	}
	t.Cleanup(tr.CloseIdleConnections)
	return c
}

func TestBoxVLLMHTTP1AdmissionAndPricing(t *testing.T) {
	image, _, tasks := integrationFixtures(t, 4)
	var mu sync.Mutex
	active, maximum, calls := 0, 0, 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model  string         `json:"model"`
			Effort string         `json:"reasoning_effort"`
			Kwargs map[string]any `json:"chat_template_kwargs"`
			TopP   float64        `json:"top_p"`
		}
		if r.ProtoMajor != 1 || r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "deepseek-flash" || req.Effort != "low" || req.Kwargs["reasoning_effort"] != "low" || req.TopP != 1 {
			t.Errorf("bad vLLM request %s %+v", r.Proto, req)
		}
		mu.Lock()
		active++
		calls++
		if active > maximum {
			maximum = active
		}
		mu.Unlock()
		time.Sleep(350 * time.Millisecond)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"prompt_tokens_details\":{\"cached_tokens\":80},\"completion_tokens\":10}}\n\ndata: [DONE]\n\n")
		mu.Lock()
		active--
		mu.Unlock()
	})
	out := filepath.Join(t.TempDir(), "out")
	opts := runOptions{tasks: tasks, image: image, out: out, lanes: 4, maxInflight: 2, attempts: 1, maxTokens: 16, maxTurns: 1, budget: 10, boxRate: 36, model: "deepseek-flash", effort: "low", leanURL: "http://node", baseURL: "http://vllm/v1", modelHTTP: vllmPipe(t, handler), nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
	if err := runCommand(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotCalls, gotMaximum := calls, maximum
	mu.Unlock()
	if gotCalls != 4 || gotMaximum != 2 {
		t.Fatalf("calls=%d maximum=%d", gotCalls, gotMaximum)
	}
	var status struct {
		Box        float64 `json:"box_usd"`
		Equivalent float64 `json:"deepseek_equivalent_usd"`
		Hit        float64 `json:"cache_hit_percent"`
	}
	data, err := os.ReadFile(filepath.Join(out, "status.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &status); err != nil {
		t.Fatal(err)
	}
	expected := 4 * (80*.003 + 20*.15 + 10*.60) / 1e6
	if status.Box <= 0 || status.Hit != 80 || status.Equivalent < expected-1e-12 || status.Equivalent > expected+1e-12 {
		t.Fatalf("status=%+v expected=%g", status, expected)
	}
	report, err := readReport(out)
	if err != nil || report.BoxUSD == nil || report.DeepSeekEquivalentUSD == nil || *report.DeepSeekEquivalentUSD != status.Equivalent {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	var text strings.Builder
	if err = reportCommand([]string{out}, &text); err != nil || !strings.Contains(text.String(), "vs DeepSeek-equivalent") {
		t.Fatalf("report %s %v", text.String(), err)
	}
}

func TestBoxBudgetStopsNewRequests(t *testing.T) {
	// Only the simulated response delay should use the run's wall-time budget.
	synctest.Test(t, func(t *testing.T) {
		image, _, tasks := integrationFixtures(t, 1)
		calls := 0
		var mu sync.Mutex
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			mu.Unlock()
			time.Sleep(100 * time.Millisecond)
			fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"pwd\"}"}}]},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens":2}}

data: [DONE]

`)
		})
		out := filepath.Join(t.TempDir(), "out")
		opts := runOptions{tasks: tasks, image: image, out: out, lanes: 1, maxInflight: 1, attempts: 1, maxTokens: 16, maxTurns: 3, budget: .0005, boxRate: 36, model: "deepseek-flash", leanURL: "http://node", baseURL: "http://vllm/v1", modelHTTP: vllmPipe(t, handler), nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
		if err := runCommand(context.Background(), opts); err != nil {
			t.Fatal(err)
		}
		report, err := readReport(out)
		mu.Lock()
		gotCalls := calls
		mu.Unlock()
		if err != nil || gotCalls != 1 || report.StopReason != "budget" || report.BoxUSD == nil || *report.BoxUSD <= opts.budget {
			t.Fatalf("calls=%d report=%+v err=%v", gotCalls, report, err)
		}
	})
}

func TestVLLMReasoningStream(t *testing.T) {
	stream := `data: {"choices":[{"delta":{"reasoning":"thinking"}}]}

data: [DONE]

`
	c, err := parseSSE(strings.NewReader(stream))
	if err != nil || c.Message.Reasoning != "thinking" || !c.Streamed {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestVLLMUsageWithoutDetailsIsUncached(t *testing.T) {
	s := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n"
	c, err := parseSSE(strings.NewReader(s))
	if err != nil || c.Usage.PromptCacheMiss != 12 {
		t.Fatalf("%+v %v", c.Usage, err)
	}
}

func TestBoxBudgetStopsRetry(t *testing.T) {
	calls := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		http.Error(w, "retry", http.StatusServiceUnavailable)
	})
	c := newModelClient("http://vllm/v1", "")
	c.client = &http.Client{Transport: testTransport{handler}}
	_, err := c.request(context.Background(), map[string]any{}, func() bool { return false })
	if !errors.Is(err, errBoxBudget) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestVLLMConnectionReuseWithLatency(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Approximate a 150 ms round trip before the first response byte.
		time.Sleep(150 * time.Millisecond)
		mu.Lock()
		calls++
		mu.Unlock()
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	client := newModelClient("http://vllm/v1", "", 3)
	client.client = vllmPipe(t, handler)
	tr := client.client.Transport.(*http.Transport)
	if tr.MaxConnsPerHost != 2 || tr.MaxIdleConnsPerHost != 2 || tr.ResponseHeaderTimeout != 0 || client.client.Timeout != 0 {
		t.Fatalf("transport: %+v", tr)
	}
	first, err := client.request(context.Background(), map[string]any{"messages": []string{"first"}})
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.request(context.Background(), map[string]any{"messages": []string{"second"}})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := calls
	mu.Unlock()
	if got != 2 || first.ConnectionReused || !second.ConnectionReused || client.connectionCount() != 1 {
		t.Fatalf("calls=%d first reused=%t second reused=%t connections=%d", got, first.ConnectionReused, second.ConnectionReused, client.connectionCount())
	}
	sized := newModelClient("http://vllm/v1", "", 3).client.Transport.(*http.Transport)
	if sized.MaxConnsPerHost != 3 || sized.MaxIdleConnsPerHost != 3 || sized.MaxIdleConns != 3 {
		t.Fatal("pool was not sized to max-inflight")
	}
}

func TestModelTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name        string
		first, idle time.Duration
		stream      bool
		want        string
	}{
		{"first token", 50 * time.Millisecond, time.Second, false, "first-token timeout"},
		{"stream idle", time.Second, 50 * time.Millisecond, true, "stream-idle timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.stream {
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			})
			c := newModelClient("http://vllm/v1", "", 1)
			c.client = vllmPipe(t, handler)
			c.firstTokenTimeout, c.streamIdleTimeout = tc.first, tc.idle
			got, err := c.request(context.Background(), map[string]any{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("completion=%+v error=%v", got, err)
			}
			if tc.stream && !got.Streamed {
				t.Fatal("lost partial stream on timeout")
			}
		})
	}
}
