package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPlanResponsesToolRoundTrip(t *testing.T) {
	input := []json.RawMessage{planMessage("user", "find a file")}
	body, err := planBody("gpt-6-luna", "low", "system prompt", input, []any{toolSpec("cat", "read", nil, nil)}, true)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(body)
	wire := string(b)
	for _, s := range []string{`"role":"system"`, `"temperature"`, `"max_output_tokens"`, `"previous_response_id"`, `"background"`, `"metadata"`, `"top_p"`, `"function":`} {
		if strings.Contains(wire, s) {
			t.Fatalf("forbidden field in %s", wire)
		}
	}
	s := `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"r1","encrypted_content":"opaque"}}

data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"call1","name":"cat","arguments":""}}

data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"path\":\"a\"}"}

data: {"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","call_id":"call1","name":"cat","arguments":"{\"path\":\"a\"}"}}

data: {"type":"response.completed","response":{"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":12,"output_tokens_details":{"reasoning_tokens":5}}}}

`
	first, err := parsePlanSSE(strings.NewReader(s), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.completion.Message.ToolCalls) != 1 || first.completion.Message.ToolCalls[0].Function.Arguments != `{"path":"a"}` || first.completion.Usage.PromptCacheMiss != 60 || first.completion.Usage.Details.Reasoning != 5 {
		t.Fatalf("unexpected response: %+v", first.completion)
	}
	input = append(input, first.history...)
	input = append(input, planToolOutput("call1", "contents"))
	body, err = planBody("gpt-6-luna", "low", "system prompt", input, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(body)
	wire = string(b)
	for _, s := range []string{`"encrypted_content":"opaque"`, `"type":"function_call"`, `"type":"function_call_output"`, `"call_id":"call1"`, `"output":"contents"`} {
		if !strings.Contains(wire, s) {
			t.Fatalf("missing %s in %s", s, wire)
		}
	}
	second, err := parsePlanSSE(strings.NewReader("data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n"), nil)
	if err != nil || second.completion.Message.Content != "done" {
		t.Fatalf("second turn: %+v %v", second, err)
	}
}
func TestPlanResponsesFailures(t *testing.T) {
	for _, code := range []string{"subscription_sharing_usage_limit_exceeded", "subscription_sharing_usage_unavailable"} {
		_, err := parsePlanSSE(strings.NewReader(`data: {"type":"response.failed","response":{"error":{"code":"`+code+`"}}}`+"\n\n"), nil)
		if !errors.Is(err, errPlanLimit) {
			t.Fatalf("limit %s: %v", code, err)
		}
	}
	if _, err := parsePlanSSE(strings.NewReader("data: {\"type\":\"response.output_text.delta\",\"delta\":\"unfinished\"}\n\n"), nil); !errors.Is(err, errIncompleteSSE) {
		t.Fatalf("incomplete stream accepted: %v", err)
	}
}

func TestPlanResponsesHTTPRetryAndLimit(t *testing.T) {
	fake := newAuthFake(t)
	base := fake.client.Transport
	var requests atomic.Int32
	fake.client.Transport = planRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/responses" {
			return base.RoundTrip(r)
		}
		w := httptest.NewRecorder()
		n := requests.Add(1)
		switch n {
		case 1:
			if r.Header.Get("Authorization") != "Bearer stale" {
				t.Error("wrong first token")
			}
			w.WriteHeader(401)
		case 2:
			if r.Header.Get("Authorization") != "Bearer rotated-access" {
				t.Error("wrong refreshed token")
			}
			http.Error(w, `{"error":{"param":"include","message":"unsupported include"}}`, 400)
		case 3:
			b, _ := io.ReadAll(r.Body)
			if bytes.Contains(b, []byte(`"include"`)) {
				t.Error("include not dropped")
			}
			fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{}}\n\n")
		default:
			fmt.Fprint(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"subscription_sharing_usage_unavailable\"}}}\n\n")
		}
		return w.Result(), nil
	})
	auth := &planAuth{issuer: fake.issuer, dir: t.TempDir(), client: fake.client, output: io.Discard}
	if e := auth.save(planCredential{Issuer: auth.issuer, ClientID: "oaiapp_test", AccessToken: "stale", RefreshToken: "refresh", Scopes: planScope, Expiry: time.Now().Add(time.Hour)}); e != nil {
		t.Fatal(e)
	}
	client := &planResponseClient{auth: auth, endpoint: "https://api.test/v1"}
	_, dropped, err := client.request(context.Background(), "gpt-6-luna", "low", "instructions", nil, nil, nil)
	if err != nil || !dropped || fake.refreshes.Load() != 1 {
		t.Fatalf("retry: dropped %t err %v", dropped, err)
	}
	_, _, err = client.request(context.Background(), "gpt-6-luna", "low", "instructions", nil, nil, nil)
	if !errors.Is(err, errPlanLimit) {
		t.Fatalf("limit: %v", err)
	}
	_, _, err = client.request(context.Background(), "gpt-6-luna", "low", "instructions", nil, nil, nil)
	if !errors.Is(err, errPlanLimit) || requests.Load() != 4 {
		t.Fatalf("limit latch: %v requests=%d", err, requests.Load())
	}
}

func TestPlanResponsesRedactsCredentialErrors(t *testing.T) {
	clientHTTP := &http.Client{Transport: planRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.WriteHeader(403)
		fmt.Fprint(w, `{"detail":"access-secret refresh-secret identity-secret"}`)
		return w.Result(), nil
	})}
	a := &planAuth{issuer: "https://issuer.test", dir: t.TempDir(), client: clientHTTP, output: io.Discard}
	if err := a.save(planCredential{Issuer: a.issuer, ClientID: "oaiapp_test", AccessToken: "access-secret", RefreshToken: "refresh-secret", IDToken: "identity-secret", Scopes: planScope, Expiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	c := &planResponseClient{auth: a, endpoint: "https://api.test/v1"}
	_, _, err := c.request(context.Background(), "gpt-6-luna", "low", "instructions", nil, nil, nil)
	if err == nil || strings.Contains(err.Error(), "-secret") {
		t.Fatalf("credential leaked in error: %v", err)
	}
}
func TestModelResponseBudget(t *testing.T) {
	const limit = 1024
	for _, protocol := range []struct {
		name, payload, terminal string
	}{
		{"chat", `{"choices":[{"delta":{"content":"ok"}}]}`, "data: [DONE]\r\n\r\n"},
		{"responses", `{"type":"response.output_text.delta","delta":"ok"}`, "data: {\"type\":\"response.completed\"}\r\n\r\n"},
	} {
		t.Run(protocol.name, func(t *testing.T) {
			for _, size := range []int{limit, limit + 1} {
				t.Run(fmt.Sprint(size), func(t *testing.T) {
					prefix, delimiter := "data: "+protocol.payload, "\r\n\r\n"
					stream := prefix + strings.Repeat(" ", size-len(prefix)-len(delimiter)-len(protocol.terminal)) + delimiter + protocol.terminal
					if len(stream) != size {
						t.Fatalf("fixture size = %d, want %d", len(stream), size)
					}
					content, sizeError, err := parseBudgetFixture(protocol.name, stream, limit)
					if size == limit {
						if err != nil || content != "ok" {
							t.Fatalf("at %d bytes: content=%q error=%v", size, content, err)
						}
					} else if !sizeError {
						t.Fatalf("at %d bytes: want terminal size error, got %v", size, err)
					}
				})
			}
		})
		t.Run(protocol.name+"/defaultHTTP", func(t *testing.T) {
			testDefaultBudgetHTTP(t, protocol.name, "data: "+protocol.payload+"\r\n\r\n"+protocol.terminal)
		})
	}
	for _, protocol := range []string{"chat", "responses"} {
		t.Run(protocol+"/arguments", func(t *testing.T) {
			stream, want := budgetToolStream(protocol)
			if _, err := parseBudgetCompletion(protocol, stream, limit); !errors.Is(err, errModelResponseTooLarge) {
				t.Fatalf("cumulative arguments: want terminal size error, got %v", err)
			}
			out, err := parseBudgetCompletion(protocol, stream, int64(len(stream)))
			if err != nil || len(out.Message.ToolCalls) != len(want) {
				t.Fatalf("larger budget: %d tool calls, error %v", len(out.Message.ToolCalls), err)
			}
			for i, call := range out.Message.ToolCalls {
				if call.ID != fmt.Sprint(i) || call.Function.Name != "edit_file" || call.Function.Arguments != want[i] {
					t.Fatalf("tool call %d assembled incorrectly: %+v", i, call)
				}
			}
		})
		t.Run(protocol+"/multiline", func(t *testing.T) {
			first, terminal := `data: {"choices":[{"delta":{`, "data: [DONE]\n\n"
			if protocol == "responses" {
				first, terminal = `data: {"type":"response.output_text.delta",`, "data: {\"type\":\"response.completed\"}\n\n"
			}
			last := `data: "content":"ok"}}]}` + "\n\n"
			if protocol == "responses" {
				last = `data: "delta":"ok"}` + "\n\n"
			}
			stream := first + "\n" + strings.Repeat("data: "+strings.Repeat(" ", 31)+"\n", 30) + last + terminal
			if _, err := parseBudgetCompletion(protocol, stream, limit); !errors.Is(err, errModelResponseTooLarge) {
				t.Fatalf("multiline event: want terminal size error, got %v", err)
			}
			out, err := parseBudgetCompletion(protocol, stream, int64(len(stream)))
			if err != nil || out.Message.Content != "ok" {
				t.Fatalf("multiline event with larger budget: content=%q error=%v", out.Message.Content, err)
			}
		})
		t.Run(protocol+"/HTTP", func(t *testing.T) {
			testBudgetHTTP(t, protocol, limit)
		})
	}
	t.Run("responses/diagnostics", func(t *testing.T) {
		testBudgetDiagnostics(t, limit)
	})
	t.Run("responses/websocket", func(t *testing.T) {
		var requests atomic.Int32
		srv := fakeWSServer(t, func(_ *http.Request, socket *wsFake) {
			if _, _, err := socket.read(); err != nil {
				return
			}
			requests.Add(1)
			event := []byte(`{"type":"response.output_text.delta","delta":"` + strings.Repeat("x", 90) + `"}`)
			for range 10 {
				if err := socket.write(1, true, event); err != nil {
					return
				}
			}
			_ = socket.write(1, true, completed("done"))
		})
		defer srv.Close()
		client := newModelClient(srv.URL+"/v1", "", 1)
		client.plan = &planResponseClient{auth: wsAuth(t), endpoint: client.base, transport: "websocket", dialContext: srv.dial}
		ctx := context.WithValue(wsContext("budget"), modelResponseBudgetKey{}, int64(limit))
		body := map[string]any{"model": "fixture", "messages": []Message{{Role: "user", Content: "hi"}}}
		out, err := client.request(ctx, body)
		if !errors.Is(err, errModelResponseTooLarge) || requests.Load() != 1 || out.RetryCount != 0 ||
			len(out.PlanDiagnostics) != 1 || out.PlanDiagnostics[0].TerminalEvent != modelResponseTooLarge {
			t.Fatalf("WebSocket size error: requests=%d retries=%d diagnostics=%v err=%v", requests.Load(), out.RetryCount, out.PlanDiagnostics, err)
		}
	})
	t.Run("responses/websocket-frame", func(t *testing.T) {
		const first = `{"type":"response.output_text.delta","delta":"ok"}`
		const terminal = `{"type":"response.completed"}`
		const limit = len(first) + len(terminal) + 2*len("data: \n\n")
		for _, extra := range []int{0, 1} {
			t.Run(fmt.Sprint(limit+extra), func(t *testing.T) {
				wire := append([]byte{0x81, byte(len(first))}, first...)
				wire = append(wire, 0x01, 1, terminal[0])
				wire = append(wire, 0x80, byte(len(terminal)-1+extra))
				if extra == 0 {
					wire = append(wire, terminal[1:]...)
				}
				// The oversized continuation has only a header. Its declared
				// size must be rejected before the reader asks for its body.
				socket := &planSocket{reader: bufio.NewReader(bytes.NewReader(wire))}
				reader := &planWSReader{s: socket, remaining: int64(limit)}
				out, err := parsePlanSSEWithBudget(reader, nil, int64(limit))
				if extra == 0 {
					if err != nil || out.completion.Message.Content != "ok" {
						t.Fatalf("at %d bytes: content=%q error=%v", limit, out.completion.Message.Content, err)
					}
				} else if !errors.Is(err, errModelResponseTooLarge) {
					t.Fatalf("at %d bytes: want terminal size error, got %v", limit+extra, err)
				}
			})
		}
	})
}

func TestPlanWebSocketDefaultResponseBudget(t *testing.T) {
	planTestCredential(t)
	const (
		limit       = 128 << 20
		blockSize   = 1 << 20
		blocks      = limit/blockSize - 1
		framing     = len("data: \n\n")
		largeHeader = 10 // Two base header bytes and an eight-byte payload length.
		delta       = `{"type":"response.output_text.delta","delta":"ok"}`
	)
	pad := func(event string, size int) []byte {
		return []byte(event + strings.Repeat(" ", size-len(event)))
	}
	// Reuse one frame with JSON whitespace to reach the boundary without retaining the response.
	filler := pad(`{"type":"response.in_progress"}`, blockSize-framing)
	for _, size := range []int{limit, limit + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			terminal := pad(string(completed("done")), size-blocks*blockSize-len(delta)-2*framing)
			var requests, httpRequests atomic.Int32
			srv := fakeWSServer(t, func(_ *http.Request, socket *wsFake) {
				if _, _, err := socket.read(); err != nil {
					return
				}
				requests.Add(1)
				if err := socket.write(1, true, []byte(delta)); err != nil {
					return
				}
				for range blocks {
					if err := socket.write(1, true, filler); err != nil {
						return
					}
				}
				_ = socket.write(1, true, terminal)
			})
			client := newModelClient(srv.URL+"/v1", "")
			httpClient := &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				httpRequests.Add(1)
				return nil, errors.New("unexpected HTTP request")
			})}
			if err := client.configurePlan(runOptions{provider: "openai-plan", baseURL: client.base, modelHTTP: httpClient}); err != nil {
				t.Fatal(err)
			}
			client.plan.dialContext = srv.dial
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			body := map[string]any{"model": "fixture", "messages": []Message{{Role: "user", Content: "hi"}}}
			out, err := client.request(ctx, body)
			if out.PlanTransport != "websocket" || requests.Load() != 1 || httpRequests.Load() != 0 || out.RetryCount != 0 {
				t.Fatalf("transport=%s WebSocket requests=%d HTTP requests=%d retries=%d error=%v", out.PlanTransport, requests.Load(), httpRequests.Load(), out.RetryCount, err)
			}
			wantWireBytes := int64(2 + len(delta) + blocks*(largeHeader+len(filler)) + largeHeader)
			if size == limit {
				if err != nil || out.Message.Content != "ok" || out.Finish != "stop" {
					t.Fatalf("at %d bytes: content=%q finish=%q error=%v", size, out.Message.Content, out.Finish, err)
				}
				wantWireBytes += int64(len(terminal))
			} else if !errors.Is(err, errModelResponseTooLarge) || out.Message.Content != "" ||
				len(out.PlanDiagnostics) != 1 || out.PlanDiagnostics[0].TerminalEvent != modelResponseTooLarge {
				t.Fatalf("at %d bytes: want terminal size error and no partial content, got content=%q diagnostics=%v error=%v", size, out.Message.Content, out.PlanDiagnostics, err)
			}
			if out.BytesReceived != wantWireBytes {
				t.Errorf("at %d bytes: received %d WebSocket bytes, want %d", size, out.BytesReceived, wantWireBytes)
			}
		})
	}
}

func testDefaultBudgetHTTP(t *testing.T, protocol, events string) {
	t.Helper()
	const limit = 128 << 20
	// Reuse one comment to reach the wire boundary without building a large response in memory.
	const commentSize = 32 << 10
	comment := ":" + strings.Repeat(" ", commentSize-2) + "\n"
	for _, size := range []int{limit, limit + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			requests := 0
			client := newModelClient("http://model.fixture/v1", "")
			client.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				r.Body.Close()
				padding := size - len(events)
				chunks := make([]io.Reader, 0, padding/commentSize+2)
				for padding >= commentSize {
					chunks = append(chunks, strings.NewReader(comment))
					padding -= commentSize
				}
				if padding > 0 {
					chunks = append(chunks, strings.NewReader(comment[:padding-1]+"\n"))
				}
				chunks = append(chunks, strings.NewReader(events))
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(io.MultiReader(chunks...))}, nil
			})}
			if protocol == "responses" {
				auth := wsAuth(t)
				auth.client = client.client
				client.plan = &planResponseClient{auth: auth, endpoint: client.base, transport: "http"}
			}
			body := map[string]any{"model": "fixture", "messages": []Message{{Role: "user", Content: "hi"}}}
			out, err := client.request(context.Background(), body)
			if requests != 1 || out.RetryCount != 0 || out.BytesReceived != int64(size) {
				t.Errorf("requests=%d retries=%d received=%d, want 1 request, 0 retries and %d bytes", requests, out.RetryCount, out.BytesReceived, size)
			}
			if size == limit {
				if err != nil || out.Message.Content != "ok" {
					t.Fatalf("at %d bytes: content=%q error=%v", size, out.Message.Content, err)
				}
			} else if !errors.Is(err, errModelResponseTooLarge) {
				t.Fatalf("at %d bytes: want terminal size error, got %v", size, err)
			}
		})
	}
}

func parseBudgetFixture(protocol, stream string, budget int64) (string, bool, error) {
	out, err := parseBudgetCompletion(protocol, stream, budget)
	return out.Message.Content, errors.Is(err, errModelResponseTooLarge), err
}

func parseBudgetCompletion(protocol, stream string, budget int64) (completion, error) {
	reader := strings.NewReader(stream)
	if protocol == "chat" {
		return parseSSEWithBudget(reader, nil, budget)
	}
	out, err := parsePlanSSEWithBudget(reader, nil, budget)
	return out.completion, err
}

func budgetToolStream(protocol string) (string, []string) {
	var stream strings.Builder
	var arguments []string
	for i := range 3 {
		prefix := `{"path":"Proof.lean","old_string":"sorry","new_string":"trivial -- `
		suffix := strings.Repeat("界", 24) + fmt.Sprint(i) + `"}`
		arguments = append(arguments, prefix+suffix)
		if protocol == "chat" {
			fmt.Fprintf(&stream, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":%d,\"id\":%q,\"type\":\"function\",\"function\":{\"name\":\"edit_file\",\"arguments\":%q}}]}}]}\n\n", i, fmt.Sprint(i), prefix)
			fmt.Fprintf(&stream, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":%d,\"function\":{\"arguments\":%q}}]}}]}\n\n", i, suffix)
		} else {
			fmt.Fprintf(&stream, "data: {\"type\":\"response.output_item.added\",\"output_index\":%d,\"item\":{\"type\":\"function_call\",\"call_id\":%q,\"name\":\"edit_file\"}}\n\n", i, fmt.Sprint(i))
			for _, delta := range []string{prefix, suffix} {
				fmt.Fprintf(&stream, "data: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":%d,\"delta\":%q}\n\n", i, delta)
			}
		}
	}
	if protocol == "chat" {
		stream.WriteString("data: [DONE]\n\n")
	} else {
		stream.WriteString("data: {\"type\":\"response.completed\"}\n\n")
	}
	return stream.String(), arguments
}

func testBudgetHTTP(t *testing.T, protocol string, limit int64) {
	t.Helper()
	tools, _ := budgetToolStream(protocol)
	for _, fixture := range []struct{ name, body string }{
		{"beforeFirstToken", strings.Repeat(": keepalive\n\n", int(limit)/13+1) + tools},
		{"afterToolArguments", tools},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			out := filepath.Join(t.TempDir(), "out")
			var requests atomic.Int32
			o := runOptions{
				tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model.fixture",
				model: "fixture", lanes: 1, attempts: 1, maxTokens: 100, maxTurns: 2, budget: 1,
				modelHTTP: planTestHTTP(func(_ *http.Request, w *httptest.ResponseRecorder) {
					requests.Add(1)
					fmt.Fprint(w, fixture.body)
				}),
				nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}},
			}
			if protocol == "responses" {
				planTestCredential(t)
				o.provider, o.planTransport = "openai-plan", "http"
			}
			ctx := context.WithValue(context.Background(), modelResponseBudgetKey{}, limit)
			if err := runCommand(ctx, o); err == nil {
				t.Fatal("run succeeded after the model response exceeded the size limit")
			}
			journal, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			var sizeErrors int
			for _, line := range bytes.Split(bytes.TrimSpace(journal), []byte("\n")) {
				var entry struct {
					Event      string           `json:"event"`
					Error      string           `json:"error"`
					RetryCount int              `json:"retry_count"`
					Failures   []planDiagnostic `json:"responses_failures"`
				}
				if err := json.Unmarshal(line, &entry); err != nil {
					t.Fatal(err)
				}
				if entry.Event == "tool" {
					t.Fatalf("tool dispatched after the size limit: %s", line)
				}
				if entry.Event == "request" && entry.Error == errModelResponseTooLarge.Error() {
					sizeErrors++
					if entry.RetryCount != 0 {
						t.Fatalf("unexpected retries: %s", line)
					}
					if protocol == "responses" && (len(entry.Failures) != 1 || entry.Failures[0].TerminalEvent != modelResponseTooLarge || len(entry.Failures[0].LastEvents) > 5) {
						t.Fatalf("unexpected size diagnostic: %s", line)
					}
				}
			}
			if requests.Load() != 1 || sizeErrors != 1 {
				t.Fatalf("requests=%d size errors=%d, want one of each", requests.Load(), sizeErrors)
			}
		})
	}
}

func testBudgetDiagnostics(t *testing.T, limit int64) {
	t.Helper()
	debug := filepath.Join(t.TempDir(), "sse.jsonl")
	t.Setenv("AGENTOS_PLAN_SSE_DEBUG", debug)
	var flood strings.Builder
	var events []string
	for i := range 36 {
		event := fmt.Sprintf("response.%c", 'A'+i%26)
		fmt.Fprintf(&flood, "data:{\"type\":%q}\n\n", event)
		events = append(events, event)
	}
	if flood.Len() > int(limit) || len(events) <= planEventHistoryLimit {
		t.Fatal("diagnostic fixture must fill the event history before crossing the byte limit")
	}
	terminal := "data:{\"type\":\"response.completed\"}\n\n"
	flood.WriteString(strings.Repeat(": keepalive\n\n", 5) + terminal)
	body := flood.String()
	auth := wsAuth(t)
	auth.client = planTestHTTP(func(_ *http.Request, w *httptest.ResponseRecorder) { fmt.Fprint(w, body) })
	client := &planResponseClient{auth: auth, endpoint: "http://model.fixture"}
	ctx := context.WithValue(context.Background(), modelResponseBudgetKey{}, limit)
	out, _, err := client.request(ctx, "fixture", "low", "", nil, nil, nil)
	recent := events[len(events)-planEventHistoryLimit:]
	if !errors.Is(err, errModelResponseTooLarge) || !slices.Equal(out.eventTypes, recent) ||
		len(out.diagnostics) != 1 || !slices.Equal(out.diagnostics[0].LastEvents, recent[len(recent)-5:]) {
		t.Fatalf("oversized response diagnostics: events=%v diagnostics=%v err=%v", out.eventTypes, out.diagnostics, err)
	}
	body = "data:{\"type\":\"response.created\"}\n\n" + terminal
	if _, _, err := client.request(ctx, "fixture", "low", "", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(debug)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("want two debug entries, got %q", data)
	}
	for i, want := range [][]string{recent, {"response.created", "response.completed"}} {
		var entry struct {
			Events []string            `json:"events"`
			Errors []map[string]string `json:"errors"`
		}
		if err := json.Unmarshal(lines[i], &entry); err != nil || !slices.Equal(entry.Events, want) || entry.Errors == nil || len(entry.Errors) != 0 {
			t.Fatalf("debug entry %d = %s, decode error %v", i, lines[i], err)
		}
	}
}
