package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFakeVLLMStreamAndCache(t *testing.T) {
	api := newFakeAPI(nil, fakeChaos{})
	api.vllm = true
	body := `{"stream":true,"messages":[{"role":"system","content":"` + strings.Repeat("prefix", 200) + `"},{"role":"user","content":"hello"}]}`
	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"reasoning":`) || !strings.Contains(w.Body.String(), `"prompt_tokens_details":`) || strings.Contains(w.Body.String(), `"prompt_cache_hit_tokens"`) {
			t.Fatalf("unexpected response %d: %s", w.Code, w.Body.String())
		}
		got, err := parseSSE(w.Body)
		if err != nil {
			t.Fatal(err)
		}
		if got.Message.Reasoning == "" || len(got.Message.ToolCalls) == 0 || (i == 1 && got.Usage.PromptCacheHit == 0) {
			t.Fatalf("unexpected completion: %+v", got)
		}
	}
}

func TestFakeVLLMReviewAndDisconnect(t *testing.T) {
	api := newFakeAPI(nil, fakeChaos{Cut: 1})
	api.vllm = true
	body, _ := json.Marshal(fakeRequest{Stream: true, Messages: []Message{{Role: "system", Content: reviewerPrompt}, {Role: "user", Content: "candidate"}}})
	w := httptest.NewRecorder()
	api.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(body))))
	if _, err := parseSSE(w.Body); err == nil {
		t.Fatal("truncated reviewer stream accepted")
	}
	api.chaos.Cut = 0
	w = httptest.NewRecorder()
	api.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(body))))
	result, err := parseSSE(w.Body)
	if err != nil || result.Message.Content != "VERDICT: likely-ok" {
		t.Fatalf("review: %+v %v", result, err)
	}
}
