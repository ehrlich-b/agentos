package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPlanRunEffectiveEffort(t *testing.T) {
	for _, tc := range []struct {
		name, option, want string
	}{
		{"default", "", "max"},
		{"override", "medium", "medium"},
		{"explicit-empty", "=", "low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			planTestCredential(t)
			image, _, tasks := integrationFixtures(t, 1)
			out := filepath.Join(t.TempDir(), "out")
			o := runOptions{tasks: tasks, image: image, out: out, lanes: 1, attempts: 1, maxTokens: 100, maxTurns: 1, budget: 1, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
			f := flag.NewFlagSet("run", flag.ContinueOnError)
			f.StringVar(&o.effort, "effort", "low", "reasoning effort")
			providerFlags(f, &o)
			args := []string{"--provider=openai-plan", "--plan-transport=http"}
			if tc.option == "=" {
				args = append(args, "--effort=")
			} else if tc.option != "" {
				args = append(args, "--effort="+tc.option)
			}
			if err := f.Parse(args); err != nil {
				t.Fatal(err)
			}
			if err := configureProvider(f, &o); err != nil {
				t.Fatal(err)
			}
			calls := 0
			o.modelHTTP = planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
				calls++
				var body struct {
					Reasoning struct {
						Effort string `json:"effort"`
					} `json:"reasoning"`
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
				} else if body.Reasoning.Effort != tc.want {
					t.Errorf("request effort = %q, want %q", body.Reasoning.Effort, tc.want)
				}
				fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{}}\n\n")
			})
			if err := runCommand(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Fatalf("requests = %d", calls)
			}
			flags, err := resumeFlags(out)
			if err != nil || flags["effort"] != tc.want {
				t.Fatalf("run_start flags = %v, err = %v; want effort %q", flags, err, tc.want)
			}
			if tc.name == "explicit-empty" {
				// Journals written before effort normalization signed the empty value.
				o.checkMode, o.reviewMaxTokens, o.reviewMaxTurns = "lean", 16384, 8
				signature, err := resumeSignature(o)
				if err != nil {
					t.Fatal(err)
				}
				journalPath := filepath.Join(out, "journal.jsonl")
				data, err := os.ReadFile(journalPath)
				if err != nil {
					t.Fatal(err)
				}
				lines := strings.SplitN(string(data), "\n", 2)
				var start map[string]any
				if err := json.Unmarshal([]byte(lines[0]), &start); err != nil {
					t.Fatal(err)
				}
				start["resume_signature"] = signature
				start["flags"].(map[string]any)["effort"] = ""
				line, err := json.Marshal(start)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(journalPath, append(append(line, '\n'), []byte(lines[1])...), 0600); err != nil {
					t.Fatal(err)
				}
				o.resume = out
				if err := runCommand(context.Background(), o); err != nil {
					t.Fatalf("resume legacy empty effort: %v", err)
				}
			}
		})
	}
}

func TestEffortValidationByProvider(t *testing.T) {
	for _, provider := range []string{"openai-plan", "deepseek", "sail"} {
		for _, effort := range []string{"", "low", "medium", "high", "xhigh", "max", "invalid"} {
			t.Run(provider+"/"+effort, func(t *testing.T) {
				want := effort != "invalid" && (provider == "openai-plan" || (effort != "medium" && effort != "xhigh"))
				if got := validReasoningEffort(provider, effort); got != want {
					t.Fatalf("validReasoningEffort(%q, %q) = %v", provider, effort, got)
				}
				// Both commands must apply the provider-specific validation before reading inputs.
				o := runOptions{provider: provider, effort: effort, tasks: "missing", image: "missing", out: "missing", lanes: 1, attempts: 1, maxTurns: 1, maxTokens: 1, budget: 1}
				for name, command := range map[string]func(context.Context, runOptions) error{"run": runCommand, "generate": generateCommand} {
					err := command(context.Background(), o)
					if err == nil || strings.Contains(err.Error(), "invalid reasoning effort") == want {
						t.Errorf("%s: effort %q valid=%v: %v", name, effort, want, err)
					}
				}
			})
		}
	}
}

func planTestCredential(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	a, err := newPlanAuth()
	if err != nil {
		t.Fatal(err)
	}
	if err = a.save(planCredential{Issuer: planIssuer, ClientID: "oaiapp_test", AccessToken: "access-secret", RefreshToken: "refresh-secret", IDToken: "id-secret", Scopes: planScope, Expiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
}
func planTestHTTP(fn func(*http.Request, *httptest.ResponseRecorder)) *http.Client {
	return &http.Client{Transport: planRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		fn(r, w)
		return w.Result(), nil
	})}
}
func TestPlanSchedulerToolRoundTripAndRedaction(t *testing.T) {
	planTestCredential(t)
	image, _, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "out")
	var requests atomic.Int32
	var cacheKey string
	client := planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
		n := requests.Add(1)
		data, _ := io.ReadAll(req.Body)
		body := string(data)
		var decoded map[string]any
		if json.Unmarshal(data, &decoded) != nil {
			t.Fatal("invalid request")
		}
		key, _ := decoded["prompt_cache_key"].(string)
		if len(key) != 64 {
			t.Errorf("invalid cache key %q", key)
		}
		if n == 1 {
			cacheKey = key
		} else if key != cacheKey {
			t.Errorf("cache key changed: %q != %q", key, cacheKey)
		}
		if req.URL.Path != "/v1/responses" || req.Header.Get("Authorization") != "Bearer access-secret" {
			t.Errorf("bad request %s", req.URL)
		}
		for _, field := range []string{`"role":"system"`, `"max_output_tokens"`, `"max_tokens"`, `"temperature"`, `"top_p"`, `"previous_response_id"`, `"background"`} {
			if strings.Contains(body, field) {
				t.Errorf("forbidden %s in %s", field, body)
			}
		}
		if n == 1 {
			fmt.Fprint(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"r1\",\"encrypted_content\":\"opaque\"}}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"type\":\"function_call\",\"call_id\":\"call1\",\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"echo access-secret refresh-secret\\\"}\"}}\n\n")
		} else {
			for _, part := range []string{`"encrypted_content":"opaque"`, `"type":"function_call"`, `"type":"function_call_output"`, `"call_id":"call1"`, `[redacted]`} {
				if !strings.Contains(body, part) {
					t.Errorf("missing %s from %s", part, body)
				}
			}
			if strings.Contains(body, "access-secret") || strings.Contains(body, "refresh-secret") {
				t.Error("secret sent in history")
			}
			fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n")
		}
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":100,\"input_tokens_details\":{\"cached_tokens\":40},\"output_tokens\":20,\"output_tokens_details\":{\"reasoning_tokens\":7}}}}\n\n")
	})
	o := runOptions{provider: "openai-plan", planTransport: "http", model: "gpt-6-luna", baseURL: planResource, tasks: tasks, image: image, out: out, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 3, budget: 1, modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests=%d", requests.Load())
	}
	journal, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(journal), "access-secret") || strings.Contains(string(journal), "refresh-secret") || !strings.Contains(string(journal), `"api_equivalent_usd"`) || !strings.Contains(string(journal), `"reasoning_tokens":7`) || strings.Contains(string(journal), `"tier":`) {
		t.Fatalf("journal: %s", journal)
	}
	_ = filepath.Walk(out, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			data, _ := os.ReadFile(path)
			if strings.HasSuffix(path, ".gz") {
				f, e := os.Open(path)
				if e != nil {
					return e
				}
				gz, e := gzip.NewReader(f)
				if e != nil {
					f.Close()
					return e
				}
				data, e = io.ReadAll(gz)
				gz.Close()
				f.Close()
				if e != nil {
					return e
				}
			}
			if strings.Contains(string(data), "access-secret") || strings.Contains(string(data), "refresh-secret") {
				t.Errorf("credential in %s", path)
			}
		}
		return nil
	})
}
func TestPlanRunLimitStopsAllLanes(t *testing.T) {
	planTestCredential(t)
	image, _, tasks := integrationFixtures(t, 8)
	out := filepath.Join(t.TempDir(), "out")
	var requests atomic.Int32
	client := planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
		requests.Add(1)
		fmt.Fprint(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"subscription_sharing_usage_limit_exceeded\"}}}\n\n")
	})
	o := runOptions{provider: "openai-plan", planTransport: "http", model: "gpt-6-luna", baseURL: planResource, tasks: tasks, image: image, out: out, lanes: 3, attempts: 2, maxTokens: 100, maxTurns: 3, budget: 1, modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests=%d", requests.Load())
	}
	journal, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if !strings.Contains(string(journal), `"stop_reason":"plan_limit"`) || !strings.Contains(string(journal), `"event":"plan_limit"`) {
		t.Fatalf("journal: %s", journal)
	}
}
func TestPlanGenerateLimitStopsDispatch(t *testing.T) {
	planTestCredential(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "TauCeti"), 0755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(src, "TauCeti", "Base.lean"), []byte("module\n"), 0644)
	image := filepath.Join(dir, "image.tar.gz")
	if err := buildImage(image, []string{"tauceti=" + src, "mathlib=" + src}); err != nil {
		t.Fatal(err)
	}
	items := filepath.Join(dir, "items")
	os.WriteFile(items, []byte("{\"id\":\"a\",\"file\":\"Roadmap.lean\",\"line_start\":1}\n{\"id\":\"b\",\"file\":\"Roadmap.lean\",\"line_start\":1}\n"), 0600)
	var n atomic.Int32
	client := planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
		request := n.Add(1)
		var body struct {
			Reasoning struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Reasoning.Effort != "xhigh" {
			t.Errorf("generate reasoning = %+v, err = %v", body.Reasoning, err)
		}
		if request == 1 {
			fmt.Fprint(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"subscription_sharing_usage_unavailable\"}}}\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":30,\"output_tokens\":10}}}\n\n")
	})
	o := runOptions{provider: "openai-plan", planTransport: "http", effort: "xhigh", model: "gpt-6-luna", baseURL: planResource, tasks: items, image: image, out: filepath.Join(dir, "out"), lanes: 1, maxTokens: 100, maxTurns: 2, budget: 1, modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
	if err := runTauCetiGeneration(t, o); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 1 {
		t.Fatalf("requests=%d", n.Load())
	}
	b, _ := os.ReadFile(filepath.Join(o.out, "journal.jsonl"))
	if !strings.Contains(string(b), `"stop_reason":"plan_limit"`) {
		t.Fatalf("%s", b)
	}
	flags, err := resumeFlags(o.out)
	if err != nil || flags["effort"] != "xhigh" {
		t.Fatalf("generate flags = %v, err = %v", flags, err)
	}
	if !strings.Contains(string(b), `"event":"attempt_interrupted"`) {
		t.Fatalf("plan-limited attempt was recorded as terminal: %s", b)
	}
	// Older journals recorded the same interruption as a terminal attempt.
	journal := filepath.Join(o.out, "journal.jsonl")
	older := strings.ReplaceAll(string(b), `"event":"attempt_interrupted"`, `"event":"attempt_end"`)
	if err := os.WriteFile(journal, []byte(older), 0600); err != nil {
		t.Fatal(err)
	}
	o.resume = o.out
	if err := runTauCetiGeneration(t, o); err != nil {
		t.Fatal(err)
	}
	if got := n.Load(); got != 3 {
		t.Fatalf("requests=%d, want one interrupted request and two resumed requests", got)
	}
	b, err = os.ReadFile(journal)
	if err != nil || !strings.Contains(string(b), `"stop_reason":"all_items_done"`) {
		t.Fatalf("resumed journal: %s (%v)", b, err)
	}
	report, err := readReport(o.out)
	if err != nil {
		t.Fatal(err)
	}
	c := report.Reconciliation
	if c.AttemptsInterrupted != 1 || c.AttemptsFinished != 2 || c.AttemptsPending != 0 {
		t.Fatalf("resumed attempt counts: %+v", c)
	}
}
func TestPlanPriceAndIncompleteUsage(t *testing.T) {
	for _, tc := range []struct {
		model string
		want  float64
	}{{"gpt-6-luna", .0000164}, {"gpt-6.1-sol", .000324}} {
		o := runOptions{provider: "openai-plan", planTransport: "http", model: tc.model}
		got := o.prices().cost(Usage{PromptCacheMiss: 60, PromptCacheHit: 40, Completion: 20}, false)
		if got < tc.want-1e-12 || got > tc.want+1e-12 {
			t.Fatalf("%s: %v", tc.model, got)
		}
	}
	p, err := parsePlanSSE(strings.NewReader("data: {\"type\":\"response.incomplete\",\"response\":{\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"usage\":{\"input_tokens\":10,\"output_tokens\":3}}}\n\n"), nil)
	if err != nil || p.completion.Finish != "length" || p.completion.Usage.Completion != 3 || len(p.diagnostics) != 1 || p.diagnostics[0].IncompleteReason != "max_output_tokens" {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestPlanBudgetUsesAPIEquivalentWithBoxRate(t *testing.T) {
	r := &runState{opts: runOptions{provider: "openai-plan", planTransport: "http", budget: 1, boxRate: 3600}, started: time.Now().Add(-10 * time.Second)}
	if !r.reserve(.7) {
		t.Fatal("box time should not consume plan budget")
	}
	r.settle(.7, Usage{}, .8)
	if r.reserve(.3) {
		t.Fatal("API equivalent spending must consume budget")
	}
}
func TestPlanProviderValidation(t *testing.T) {
	if err := parseRun([]string{"--provider", "openai-plan", "--model", "unknown", "--no-sandbox"}); err == nil || !strings.Contains(err.Error(), "requires --price") {
		t.Fatalf("unknown model: %v", err)
	}
	if err := parseRun([]string{"--provider", "openai-plan", "--check-mode", "review", "--review-model", "unknown", "--no-sandbox"}); err == nil || !strings.Contains(err.Error(), "requires --price") {
		t.Fatalf("unknown review model: %v", err)
	}
}

func TestPlanGenerateToolRoundTrip(t *testing.T) {
	planTestCredential(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "TauCeti"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "TauCeti", "Base.lean"), []byte("module\n"), 0644); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(dir, "image.tar.gz")
	if err := buildImage(image, []string{"tauceti=" + src, "mathlib=" + src}); err != nil {
		t.Fatal(err)
	}
	items := filepath.Join(dir, "items")
	if err := os.WriteFile(items, []byte("{\"id\":\"a\",\"file\":\"Roadmap.lean\",\"line_start\":1}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	var cacheKey string
	client := planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
		num := n.Add(1)
		data, _ := io.ReadAll(req.Body)
		var body map[string]any
		if json.Unmarshal(data, &body) != nil {
			t.Fatal("invalid request")
		}
		key, _ := body["prompt_cache_key"].(string)
		if len(key) != 64 {
			t.Errorf("invalid key %q", key)
		}
		if num == 1 {
			cacheKey = key
		} else if key != cacheKey {
			t.Error("generate cache key changed")
		}
		if num == 1 {
			fmt.Fprint(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"pwd\\\"}\"}}\n\n")
		} else {
			if !strings.Contains(string(data), `"type":"function_call_output"`) || !strings.Contains(string(data), `"call_id":"c1"`) {
				t.Errorf("missing tool result: %s", data)
			}
			fmt.Fprint(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"call_id\":\"c2\",\"name\":\"give_up\",\"arguments\":\"{\\\"reason\\\":\\\"done\\\"}\"}}\n\n")
		}
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":30,\"output_tokens\":10}}}\n\n")
	})
	o := runOptions{provider: "openai-plan", planTransport: "http", model: "gpt-6-luna", baseURL: planResource, tasks: items, image: image, out: filepath.Join(dir, "out"), lanes: 1, maxTokens: 100, maxTurns: 3, budget: 1, modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
	if err := runTauCetiGeneration(t, o); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 2 {
		t.Fatalf("requests=%d", n.Load())
	}
}

func TestPlanLimitBlocksFollowUpFromInflightLane(t *testing.T) {
	var requests atomic.Int32
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	releaseSecond := make(chan struct{})
	client := planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
		switch requests.Add(1) {
		case 1:
			close(firstStarted)
			<-secondStarted
			fmt.Fprint(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"subscription_sharing_usage_unavailable\"}}}\n\n")
		case 2:
			close(secondStarted)
			<-releaseSecond
			fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{}}\n\n")
		default:
			t.Error("request started after the plan limit")
		}
	})
	a := &planAuth{issuer: planIssuer, dir: t.TempDir(), client: client, output: io.Discard}
	if err := a.save(planCredential{Issuer: planIssuer, ClientID: "oaiapp_test", AccessToken: "access", RefreshToken: "refresh", Scopes: planScope, Expiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	p := &planResponseClient{auth: a, endpoint: planResource}
	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() {
		_, _, err := p.request(context.Background(), "gpt-6-luna", "low", "", nil, nil, nil)
		first <- err
	}()
	<-firstStarted
	go func() {
		_, _, err := p.request(context.Background(), "gpt-6-luna", "low", "", nil, nil, nil)
		second <- err
	}()
	if err := <-first; !errors.Is(err, errPlanLimit) {
		t.Fatalf("first: %v", err)
	}
	close(releaseSecond)
	if err := <-second; err != nil {
		t.Fatalf("second: %v", err)
	}
	if _, _, err := p.request(context.Background(), "gpt-6-luna", "low", "", nil, nil, nil); !errors.Is(err, errPlanLimit) {
		t.Fatalf("follow-up: %v", err)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests=%d", requests.Load())
	}
}

func TestPlanFatalHTTPStopsRunWithRedactedDetail(t *testing.T) {
	for _, status := range []int{403, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			planTestCredential(t)
			image, _, tasks := integrationFixtures(t, 4)
			out := filepath.Join(t.TempDir(), "out")
			var n atomic.Int32
			client := planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
				n.Add(1)
				w.WriteHeader(status)
				fmt.Fprint(w, `{"detail":"unavailable access-secret refresh-secret"}`)
			})
			o := runOptions{provider: "openai-plan", planTransport: "http", model: "gpt-6-luna", baseURL: planResource, tasks: tasks, image: image, out: out, lanes: 1, attempts: 2, maxTokens: 100, maxTurns: 3, budget: 1, modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
			err := runCommand(context.Background(), o)
			if err == nil || !strings.Contains(err.Error(), "unavailable") || strings.Contains(err.Error(), "-secret") {
				t.Fatalf("error: %v", err)
			}
			if n.Load() != 1 {
				t.Fatalf("requests=%d", n.Load())
			}
		})
	}
}

func TestPlanStreamRetriesAndDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, failure string
		retry         bool
	}{
		{"server", `data: {"type":"response.failed","response":{"error":{"code":"server_error","message":"access-secret model text"}}}` + "\n\n", true},
		{"rate", `data: {"type":"error","code":"rate_limit_exceeded","message":"slow down"}` + "\n\n", true},
		{"cut", "", true},
		{"invalid", `data: {"type":"error","error":{"type":"invalid_request_error","code":"server_error","message":"bad"}}` + "\n\n", false},
		{"plan_limit", `data: {"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}}` + "\n\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			planTestCredential(t)
			debug := filepath.Join(t.TempDir(), "events.jsonl")
			t.Setenv("AGENTOS_PLAN_SSE_DEBUG", debug)
			var calls int
			var firstBody string
			httpClient := planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
				calls++
				data, _ := io.ReadAll(req.Body)
				if calls == 1 {
					firstBody = string(data)
				} else if string(data) != firstBody {
					t.Errorf("retry changed input")
				}
				if calls == 1 {
					for _, typ := range []string{"response.created", "response.in_progress", "response.a", "response.b", "response.c", "response.d"} {
						fmt.Fprintf(w, "data: {\"type\":%q}\n\n", typ)
					}
					fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"private model text\"}\n\n")
					fmt.Fprint(w, tc.failure)
				} else {
					fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"output_tokens\":9,\"output_tokens_details\":{\"reasoning_tokens\":4}}}}\n\n")
				}
			})
			c := newModelClient(planResource, "", 1)
			if err := c.configurePlan(runOptions{provider: "openai-plan", planTransport: "http", baseURL: planResource, modelHTTP: httpClient}); err != nil {
				t.Fatal(err)
			}
			r := &runState{runID: "run-1"}
			ctx := r.planChainContext(context.Background(), 1, "task", 1)
			out, err := c.planRequest(ctx, map[string]any{"model": "gpt-6-luna", "messages": []Message{{Role: "user", Content: "private prompt"}}})
			wantCalls := 1
			if tc.retry {
				wantCalls = 2
			}
			if calls != wantCalls || (err == nil) != tc.retry {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			if len(out.PlanDiagnostics) != 1 {
				t.Fatalf("diagnostics: %+v", out.PlanDiagnostics)
			}
			d := out.PlanDiagnostics[0]
			if len(d.LastEvents) != 5 || strings.Contains(d.ErrorMessage, "access-secret") {
				t.Fatalf("diagnostic: %+v", d)
			}
			if tc.retry && (out.RetryCount != 1 || !strings.Contains(strings.Join(out.RetryReasons, ","), "may_double_bill") || out.Usage.Details.Reasoning != 4) {
				t.Fatalf("retry: %+v", out)
			}
			b, e := os.ReadFile(debug)
			if e != nil {
				t.Fatal(e)
			}
			if strings.Count(string(b), "\n") != wantCalls || strings.Contains(string(b), "private") || strings.Contains(string(b), "access-secret") || strings.Contains(string(b), "model text") {
				t.Fatalf("debug: %s", b)
			}
		})
	}
}

func TestPlanCacheKeyDropAndChainIsolation(t *testing.T) {
	planTestCredential(t)
	var bodies []map[string]any
	httpClient := planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		bodies = append(bodies, body)
		if len(bodies) == 1 {
			http.Error(w, `{"error":{"param":"prompt_cache_key","message":"unsupported prompt_cache_key"}}`, 400)
			return
		}
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{}}\n\n")
	})
	c := newModelClient(planResource, "", 1)
	if err := c.configurePlan(runOptions{provider: "openai-plan", planTransport: "http", baseURL: planResource, modelHTTP: httpClient}); err != nil {
		t.Fatal(err)
	}
	r := &runState{runID: "run"}
	key := func(lane int, task string, attempt int) string {
		return r.planChainContext(context.Background(), lane, task, attempt).Value(planCacheContextKey{}).(string)
	}
	if key(1, "a", 1) != key(1, "a", 1) || key(1, "a", 1) == key(2, "a", 1) || key(1, "a", 1) == key(1, "b", 1) || key(1, "a", 1) == key(1, "a", 2) {
		t.Fatal("chain key collision")
	}
	for i := 0; i < 2; i++ {
		out, err := c.planRequest(r.planChainContext(context.Background(), 1, "a", 1), map[string]any{"model": "gpt-6-luna"})
		if err != nil || out.PlanCacheKeyDropped != (i == 0) {
			t.Fatalf("drop=%v err=%v", out.PlanCacheKeyDropped, err)
		}
	}
	if len(bodies) != 3 || bodies[0]["prompt_cache_key"] != key(1, "a", 1) || bodies[1]["prompt_cache_key"] != nil || bodies[2]["prompt_cache_key"] != nil {
		t.Fatalf("bodies: %+v", bodies)
	}
}

func TestPlanJournalStreamFailureAndCacheDrop(t *testing.T) {
	planTestCredential(t)
	image, _, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "out")
	var calls int
	client := planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
		calls++
		switch calls {
		case 1:
			http.Error(w, `{"error":{"param":"prompt_cache_key","message":"unsupported prompt_cache_key"}}`, 400)
		case 2:
			fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"private\"}\n\n")
			msg := strings.Repeat("z", 310) + " access-secret"
			b, _ := json.Marshal(map[string]any{"type": "response.failed", "response": map[string]any{"error": map[string]any{"code": "server_error", "message": msg}}})
			fmt.Fprintf(w, "data: %s\n\n", b)
		default:
			fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{}}\n\n")
		}
	})
	o := runOptions{provider: "openai-plan", planTransport: "http", model: "gpt-6-luna", baseURL: planResource, tasks: tasks, image: image, out: out, lanes: 1, attempts: 1, maxTokens: 100, maxTurns: 1, budget: 1, modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var got bool
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) != nil {
			t.Fatal("invalid journal")
		}
		if entry["event"] != "request" {
			continue
		}
		failures, ok := entry["responses_failures"].([]any)
		if !ok || len(failures) != 2 {
			t.Fatalf("failure missing: %s", line)
		}
		d := failures[1].(map[string]any)
		if d["terminal_event"] != "response.failed" || d["error_code"] != "server_error" || len([]rune(d["error_message"].(string))) != 300 || !strings.Contains(line, "may_double_bill") {
			t.Fatalf("bad diagnostic: %s", line)
		}
		got = true
	}
	if !got || calls != 3 || !strings.Contains(string(data), `"event":"plan_prompt_cache_key_dropped"`) || strings.Contains(string(data), "access-secret") {
		t.Fatalf("journal: %s", data)
	}
}

func TestPlanStreamRetryOnlyOnce(t *testing.T) {
	planTestCredential(t)
	calls := 0
	client := planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
		calls++
		fmt.Fprint(w, "data: {\"type\":\"response.created\"}\n\ndata: {\"type\":\"error\",\"code\":\"server_error\"}\n\n")
	})
	c := newModelClient(planResource, "", 1)
	if err := c.configurePlan(runOptions{provider: "openai-plan", planTransport: "http", baseURL: planResource, modelHTTP: client}); err != nil {
		t.Fatal(err)
	}
	out, err := c.planRequest((&runState{runID: "run"}).planChainContext(context.Background(), 1, "task", 1), map[string]any{"model": "gpt-6-luna"})
	if err == nil || calls != 2 || out.RetryCount != 1 || len(out.PlanDiagnostics) != 2 {
		t.Fatalf("calls=%d err=%v result=%+v", calls, err, out)
	}
}
