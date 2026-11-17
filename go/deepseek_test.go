package main

import (
	"context"
	"errors"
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
	ctx := context.WithValue(context.Background(), httpAttemptContextKey{}, httpAttemptObserver(func(start bool, _ string, _ int, _ time.Time, _ int, _ string, _, _ int64) error {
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
