package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestSubQProviderDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	o := runOptions{provider: "subq", planTransport: "websocket"}
	if err := configureProviderDefaults(nil, &o); err != nil {
		t.Fatal(err)
	}
	if o.baseURL != "https://api.subq.ai/v1" || o.model != "subq-savant-1.4" ||
		o.keyFile != filepath.Join(home, ".config", "agentos", "subq.key") ||
		o.prices() != (tokenPrices{.10, .01, .50}) {
		t.Fatalf("SubQ defaults: base=%q model=%q key=%q prices=%+v", o.baseURL, o.model, o.keyFile, o.prices())
	}

	o.baseURL, o.model, o.keyFile = "https://api.deepseek.com", "custom-model", "custom-key"
	o.price, o.effort = "1,2,3", "high"
	explicit := map[string]bool{"base-url": true, "model": true, "key-file": true, "price": true, "effort": true}
	if err := configureProviderDefaults(explicit, &o); err != nil {
		t.Fatal(err)
	}
	if o.baseURL != "https://api.deepseek.com" || o.model != "custom-model" || o.keyFile != "custom-key" ||
		o.prices() != (tokenPrices{1, 2, 3}) || o.effort != "high" || o.peak() {
		t.Fatalf("SubQ overrides: base=%q model=%q key=%q prices=%+v effort=%q peak=%t",
			o.baseURL, o.model, o.keyFile, o.prices(), o.effort, o.peak())
	}
	synctest.Test(t, func(t *testing.T) {
		// Advance from Saturday midnight UTC to Monday during peak hours.
		time.Sleep(49 * time.Hour)
		if !(runOptions{provider: "deepseek", baseURL: o.baseURL}).peak() || o.peak() {
			t.Fatal("SubQ must never charge peak rates, even with a DeepSeek URL")
		}
	})

	for _, effort := range []string{"low", "high", "max"} {
		if !validReasoningEffort("subq", effort) {
			t.Errorf("SubQ refused effort %q", effort)
		}
	}
	for _, effort := range []string{"", "medium", "xhigh"} {
		if validReasoningEffort("subq", effort) {
			t.Errorf("SubQ accepted unsupported effort %q", effort)
		}
	}
	args := []string{"--provider=subq", "--effort=medium", "--no-sandbox", "--check-mode=lean",
		"--tasks=unused", "--image=unused", "--out=unused", "--budget-usd=1"}
	if err := parseRun(args); err == nil || !strings.Contains(err.Error(), "invalid reasoning effort") {
		t.Fatalf("SubQ accepted medium or returned the wrong error: %v", err)
	}

	for _, keyFile := range []string{"", "none", filepath.Join(home, "missing")} {
		o.keyFile = keyFile
		if key, err := readModelKey(o); key != "" || err == nil {
			t.Errorf("readModelKey with %q must fail for SubQ", keyFile)
		}
	}
	emptyFile := filepath.Join(home, "empty")
	if err := os.WriteFile(emptyFile, []byte(" \n"), 0600); err != nil {
		t.Fatal(err)
	}
	o.keyFile = emptyFile
	if key, err := readModelKey(o); key != "" || err == nil {
		t.Fatal("readModelKey accepted a whitespace-only SubQ key")
	}
}

func TestEffortProviderDefaultsAndResume(t *testing.T) {
	for _, tc := range []struct {
		provider, restored, want string
	}{
		{"deepseek", "", "low"},
		{"sail", "", "low"},
		{"openai-plan", "", "max"},
		{"openai-plan", "low", "low"},
	} {
		t.Run(tc.provider+"/"+tc.restored, func(t *testing.T) {
			var o runOptions
			f := flag.NewFlagSet("test", flag.ContinueOnError)
			f.StringVar(&o.effort, "effort", "low", "reasoning effort")
			providerFlags(f, &o)
			if err := f.Parse([]string{"--provider=" + tc.provider}); err != nil {
				t.Fatal(err)
			}
			if tc.restored != "" {
				if err := f.Set("effort", tc.restored); err != nil {
					t.Fatal(err)
				}
			}
			if err := configureProvider(f, &o); err != nil {
				t.Fatal(err)
			}
			if o.effort != tc.want {
				t.Fatalf("effort = %q, want %q", o.effort, tc.want)
			}
		})
	}
}

func TestSailPresetsAndHeader(t *testing.T) {
	for _, tier := range []string{"balanced", "asap"} {
		t.Run(tier, func(t *testing.T) {
			f := flag.NewFlagSet("test", flag.ContinueOnError)
			var o runOptions
			providerFlags(f, &o)
			if err := f.Parse([]string{"--provider=sail", "--sail-tier=" + tier}); err != nil {
				t.Fatal(err)
			}
			if err := configureProvider(f, &o); err != nil {
				t.Fatal(err)
			}
			if o.baseURL != "https://api.sailresearch.com/v1" || o.model != "deepseek-ai/DeepSeek-V4.1-Flash-1017" {
				t.Fatalf("preset: %+v", o)
			}
			c := newModelClient("http://fake", "key")
			c.configure(o)
			c.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("X-Sail-Completion-Window"); got != tier {
					t.Errorf("header=%q", got)
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			})}}
			if _, err := c.request(context.Background(), map[string]any{}); err != nil {
				t.Fatal(err)
			}
		})
	}
	f := flag.NewFlagSet("test", flag.ContinueOnError)
	var o runOptions
	providerFlags(f, &o)
	_ = f.Parse([]string{"--provider=sail", "--sail-tier=flex"})
	if err := configureProvider(f, &o); err != nil {
		t.Fatalf("%v", err)
	}
}
func TestProviderPricingAndUsage(t *testing.T) {
	var u Usage
	if err := json.Unmarshal([]byte(`{"prompt_tokens":1000000,"prompt_tokens_details":{"cached_tokens":600000},"completion_tokens":1000000,"completion_tokens_details":{"reasoning_tokens":3}}`), &u); err != nil {
		t.Fatal(err)
	}
	u.normalize()
	if u.PromptCacheHit != 600000 || u.PromptCacheMiss != 400000 || u.Details.Reasoning != 3 {
		t.Fatalf("%+v", u)
	}
	if cost := (runOptions{provider: "sail", sailTier: "balanced"}).prices().cost(u, false); math.Abs(cost-.251) > 1e-12 {
		t.Fatal(cost)
	}
	if err := json.Unmarshal([]byte(`{"prompt_tokens":100,"prompt_cache_hit_tokens":20,"prompt_cache_miss_tokens":80,"prompt_tokens_details":{"cached_tokens":99}}`), &u); err != nil {
		t.Fatal(err)
	}
	u.normalize()
	if u.PromptCacheHit != 20 || u.PromptCacheMiss != 80 {
		t.Fatal(u)
	}
}
func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, v := range []struct {
		value string
		want  time.Duration
	}{{"12", 12 * time.Second}, {"1000000000000", 10 * time.Minute}, {"9999999999999999999999999999", 10 * time.Minute}, {now.Add(11 * time.Minute).Format(http.TimeFormat), 10 * time.Minute}, {now.Add(30 * time.Second).Format(http.TimeFormat), 30 * time.Second}, {"-2", 0}, {"garbage", 0}} {
		if got := retryAfter(v.value, now); got != v.want {
			t.Fatalf("%s: %s", v.value, got)
		}
	}
	calls := 0
	c := newModelClient("http://fake", "")
	c.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(429)
			return
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	})}}
	start := time.Now()
	res, err := c.request(context.Background(), map[string]any{})
	if err != nil || time.Since(start) < 1900*time.Millisecond || len(res.RetryReasons) != 1 || res.RetryReasons[0] != "overloaded" {
		t.Fatalf("%+v %v", res, err)
	}
}
func TestLongStartProtectsWatchdog(t *testing.T) {
	for _, long := range []bool{false, true} {
		t.Run(fmt.Sprint(long), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newModelClient("http://fake", "")
				c.longStart = long
				c.firstTokenTimeout = 200 * time.Millisecond
				c.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, ": keepalive\n\n")
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					select {
					case <-time.After(80 * time.Millisecond):
						fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
					case <-r.Context().Done():
					}
				})}}
				ctx, w := startLaneWatchdog(context.Background(), 25*time.Millisecond)
				result, err := c.request(ctx, map[string]any{})
				fired := w.stop()
				if long && (err != nil || fired || result.Message.Content != "ok") {
					t.Fatalf("%+v %v fired=%v", result, err, fired)
				}
				if !long && (!fired || err == nil) {
					t.Fatalf("%+v %v fired=%v", result, err, fired)
				}
			})
		})
	}
}
func TestDeepseekBodyUnchanged(t *testing.T) {
	c := newModelClient("http://fake", "")
	c.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		want := `{"messages":[{"role":"user","content":"hello","reasoning_content":""}],"model":"deepseek-flash","stream":true}`
		if string(b) != want {
			t.Errorf("body=%s", b)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	})}}
	_, err := c.request(context.Background(), map[string]any{"model": "deepseek-flash", "messages": []Message{{Role: "user", Content: "hello"}}, "stream": true})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCommentsBeforeFirstToken(t *testing.T) {
	var called int
	c, err := parseSSEWithToken(strings.NewReader(": keepalive\n\ndata: {\"choices\":[{\"delta\":{}}]}\n\ndata: [DONE]\n\n"), func() { called++ })
	if err != nil || called != 0 || c.Streamed {
		t.Fatalf("%+v %v tokens=%d", c, err, called)
	}
}
func TestOverloaded503Waits(t *testing.T) {
	calls := 0
	c := newModelClient("http://fake", "")
	c.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(503)
		fmt.Fprint(w, `{"error":{"code":"model_capacity_unavailable"}}`)
	})}}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	out, err := c.request(ctx, map[string]any{})
	if err == nil || calls != 1 || len(out.RetryReasons) == 0 || out.RetryReasons[0] != "overloaded" {
		t.Fatalf("calls=%d %+v %v", calls, out, err)
	}
}

func TestPlanTransportFlags(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		want  string
		valid bool
	}{
		{[]string{"--provider=openai-plan"}, "websocket", true},
		{[]string{"--provider=openai-plan", "--plan-transport=http"}, "http", true},
		{[]string{"--provider=openai-plan", "--plan-transport=bogus"}, "bogus", false},
	} {
		var o runOptions
		f := flag.NewFlagSet("test", flag.ContinueOnError)
		providerFlags(f, &o)
		if err := f.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		err := configureProvider(f, &o)
		if o.planTransport != tc.want || (err == nil) != tc.valid {
			t.Fatalf("%v: transport=%q err=%v", tc.args, o.planTransport, err)
		}
	}
}
