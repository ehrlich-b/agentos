package main

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestGenerateRetryableModelFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		retry   bool
	}{
		{"502", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "unavailable", 502) }, true},
		{"503", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "unavailable", 503) }, true},
		{"504", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "unavailable", 504) }, true},
		{"partial stream", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"))
		}, true},
		{"invalid output", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\ndata: invalid\n\n"))
		}, false},
		{"refusal", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "refused", 400) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newModelClient("http://model", "")
			client.client = &http.Client{Transport: testTransport{tc.handler}}
			client.modelRetryMax = 10 * time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := client.request(ctx, map[string]any{})
			if err == nil || tc.retry != errors.Is(err, errModelRetryExhausted) {
				t.Fatalf("retryable=%v: %v", tc.retry, err)
			}
		})
	}
}

func TestGenerateRetryTimeoutAccountsForAttempt(t *testing.T) {
	client := newModelClient("http://model", "")
	client.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })}}
	client.firstTokenTimeout = 5 * time.Millisecond
	client.modelRetryMax = 10 * time.Millisecond
	starts, ends := 0, 0
	ctx := context.WithValue(context.Background(), httpAttemptContextKey{}, httpAttemptObserver(func(start bool, _ string, _ int, _ time.Time, _ int, _ string, _, _ int64, _ *httpErrorFields) error {
		if start {
			starts++
		} else {
			ends++
		}
		return nil
	}))
	_, err := client.request(ctx, map[string]any{})
	if !errors.Is(err, errModelRetryExhausted) || starts != 1 || ends != 1 {
		t.Fatalf("err=%v starts=%d ends=%d", err, starts, ends)
	}
}

func TestSSE(t *testing.T) {
	s := `data: {"choices":[{"delta":{"reasoning_content":"think","tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"bash","arguments":"{\"c\":"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_cache_hit_tokens":100,"prompt_cache_miss_tokens":20,"completion_tokens":5,"completion_tokens_details":{"reasoning_tokens":2}}}

data: [DONE]

`
	got, err := parseSSE(strings.NewReader(s))
	if err != nil || len(got.Message.ToolCalls) != 1 || got.Message.ToolCalls[0].Function.Arguments != "{\"c\":1}" || got.Message.Reasoning != "think" || got.Usage.Details.Reasoning != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	if math.Abs(got.Usage.Cost(false)-0.0000063) > 1e-12 {
		t.Fatal(got.Usage.Cost(false))
	}
}

// The last read can return bytes without EOF, as it would on an open connection.
type terminalTestBody struct {
	chunks       []string
	end          error
	eofWithData  bool
	readsPastEnd int
	closes       int
}

func (b *terminalTestBody) Read(p []byte) (int, error) {
	if len(b.chunks) == 0 {
		b.readsPastEnd++
		return 0, b.end
	}
	n := copy(p, b.chunks[0])
	if n < len(b.chunks[0]) {
		b.chunks[0] = b.chunks[0][n:]
		return n, nil
	}
	b.chunks = b.chunks[1:]
	if len(b.chunks) == 0 && b.eofWithData {
		return n, io.EOF
	}
	return n, nil
}

func (b *terminalTestBody) Close() error {
	b.closes++
	return nil
}

func TestHTTPTerminalEndsTurn(t *testing.T) {
	const arg = `{"city":"Montréal"}`
	const chatFirst = `data: {"choices":[{"delta":{"content":"answer","tool_calls":[{"index":1,"id":"second","type":"function","function":{"name":"lookup","arguments":"{}"}},{"index":0,"id":"first","type":"function","function":{"name":"lookup","arguments":"{\"city\":\"Montréal\"}"}}]}}]}` + "\n\n"
	const chatFinish = "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n"
	const chatUsage = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7}}\n\n"
	const chatDone = "data: [DONE]"
	const responsesFirst = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"answer\"}\n\n" +
		`data: {"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","call_id":"second","name":"lookup","arguments":"{}"}}` + "\n\n" +
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"first","name":"lookup"}}` + "\n\n" +
		`data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"city\":\"Montréal\"}"}` + "\n\n"
	const responsesComplete = `data: {"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":11,"output_tokens":7}}}`
	const responsesIncomplete = `data: {"type":"response.incomplete","response":{"id":"resp_1","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":11,"output_tokens":7}}}`
	pastTerminal := errors.New("read after terminal event")

	for _, tc := range []struct {
		name        string
		responses   bool
		chunks      []string
		eofWithData bool
		finish      string
		cutoff      bool
	}{
		{"chat", false, []string{chatFirst + chatFinish, chatUsage, chatDone + "\n\n"}, false, "tool_calls", false},
		{"responses", true, []string{responsesFirst, responsesComplete + "\n\n"}, false, "stop", false},
		{"chat-eof", false, []string{chatFirst + chatFinish + chatUsage, chatDone}, true, "tool_calls", false},
		{"responses-eof", true, []string{responsesFirst, responsesComplete}, true, "stop", false},
		{"responses-incomplete", true, []string{responsesFirst, responsesIncomplete + "\n\n"}, false, "length", false},
		{"chat-cutoff", false, []string{chatFirst + chatFinish + chatUsage}, false, "tool_calls", true},
		{"responses-cutoff", true, []string{responsesFirst}, false, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := tc.chunks[0]
			split := strings.Index(first, "é") + 1 // Split inside the UTF-8 encoding.
			chunks := append([]string{first[:split], first[split:]}, tc.chunks[1:]...)
			end, wantExtraReads := pastTerminal, 0
			if tc.cutoff {
				end, wantExtraReads = io.EOF, 1
			}
			check := func(t *testing.T, b *terminalTestBody, got completion, err error) {
				t.Helper()
				if b.readsPastEnd != wantExtraReads {
					t.Errorf("reads past final chunk = %d, want %d (error: %v)", b.readsPastEnd, wantExtraReads, err)
				}
				if tc.cutoff {
					if !errors.Is(err, errIncompleteSSE) {
						t.Errorf("cutoff error = %v, want %v", err, errIncompleteSSE)
					}
				} else if err != nil {
					t.Errorf("terminal error = %v", err)
				}
				if got.Message.Role != "assistant" || got.Message.Content != "answer" || !got.Streamed || got.Finish != tc.finish {
					t.Errorf("unexpected result: message=%+v streamed=%t finish=%q", got.Message, got.Streamed, got.Finish)
				}
				prompt, output := int64(11), int64(7)
				if tc.responses && tc.cutoff {
					prompt, output = 0, 0
				}
				if got.Usage.Prompt != prompt || got.Usage.PromptCacheMiss != prompt || got.Usage.Completion != output {
					t.Errorf("usage = %+v, want %d prompt and %d completion tokens", got.Usage, prompt, output)
				}
				if tc.cutoff {
					return
				}
				calls := got.Message.ToolCalls
				if len(calls) != 2 || calls[0].ID != "first" || calls[0].Function.Arguments != arg ||
					calls[1].ID != "second" || calls[1].Function.Arguments != "{}" {
					t.Errorf("ordered tool calls = %+v", calls)
				}
			}
			checkResponses := func(t *testing.T, got planResponse, err error) {
				t.Helper()
				if err == nil && got.responseID != "resp_1" {
					t.Errorf("response ID = %q", got.responseID)
				}
				if tc.finish == "length" && (len(got.diagnostics) != 1 ||
					got.diagnostics[0].TerminalEvent != "response.incomplete" ||
					got.diagnostics[0].IncompleteReason != "max_output_tokens") {
					t.Errorf("incomplete diagnostics = %+v", got.diagnostics)
				}
			}
			t.Run("parser", func(t *testing.T) {
				b := &terminalTestBody{chunks: append([]string(nil), chunks...), end: end, eofWithData: tc.eofWithData}
				if tc.responses {
					got, err := parsePlanSSE(b, nil)
					check(t, b, got.completion, err)
					checkResponses(t, got, err)
				} else {
					got, err := parseSSE(b)
					check(t, b, got, err)
				}
				if b.closes != 0 {
					t.Errorf("parser closed body %d times", b.closes)
				}
			})
			t.Run("http", func(t *testing.T) {
				b := &terminalTestBody{chunks: append([]string(nil), chunks...), end: end, eofWithData: tc.eofWithData}
				requests := 0
				httpClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					requests++
					r.Body.Close()
					return &http.Response{StatusCode: http.StatusOK, Body: b}, nil
				})}
				ctx := context.Background()
				if tc.responses {
					auth := &planAuth{issuer: "https://issuer.test", dir: t.TempDir(), client: httpClient, output: io.Discard}
					if err := auth.save(planCredential{Issuer: auth.issuer, ClientID: "oaiapp_test", AccessToken: "fixture", RefreshToken: "fixture-refresh", Scopes: planScope, Expiry: time.Now().Add(time.Hour)}); err != nil {
						t.Fatal(err)
					}
					client := &planResponseClient{auth: auth, endpoint: "https://model.test/v1"}
					got, _, err := client.request(ctx, "model", "low", "", nil, nil, nil)
					check(t, b, got.completion, err)
					checkResponses(t, got, err)
				} else {
					client := newModelClient("https://model.test/v1", "")
					client.client = httpClient
					got, err := client.request(ctx, map[string]any{"stream": true})
					check(t, b, got, err)
				}
				if requests != 1 || b.closes != 1 {
					t.Errorf("requests = %d, closes = %d, want one each", requests, b.closes)
				}
			})
		})
	}
}

func TestPeak(t *testing.T) {
	for _, v := range []struct {
		s    string
		peak bool
	}{{"2026-11-13T01:00:00Z", true}, {"2026-11-13T04:00:00Z", false}, {"2026-11-14T06:00:00Z", false}, {"2026-11-13T10:00:00Z", false}} {
		tm, _ := time.Parse(time.RFC3339, v.s)
		if isPeak(tm) != v.peak || !nextPeakChange(tm).After(tm) || isPeak(nextPeakChange(tm)) == v.peak {
			t.Fatal(v)
		}
	}
}

func TestRequestRetryTelemetry(t *testing.T) {
	api := newFakeAPI(nil, fakeChaos{})
	count := 0
	client := newModelClient("http://model", "fake")
	client.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count++
		if count == 1 {
			http.Error(w, "try again", 500)
			return
		}
		api.ServeHTTP(w, r)
	})}}
	body := map[string]any{"model": "mock", "stream": true, "messages": []Message{{Role: "user", Content: "Task: {}"}}}
	got, e := client.request(context.Background(), body)
	if e != nil || got.HTTPStatus != 200 || len(got.RetryReasons) != 2 || got.RetryReasons[0] != "http_500" || got.RetryReasons[1] != "may_double_bill" || got.BytesSent == 0 || got.BytesReceived == 0 || got.FirstTokenMS < 0 || got.TotalMS < got.FirstTokenMS || got.Usage.Prompt == 0 {
		t.Fatalf("%+v %v", got, e)
	}
}
