package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
