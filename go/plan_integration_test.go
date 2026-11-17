package main

import (
	"compress/gzip"
	"context"
	"errors"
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
	client := planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
		n := requests.Add(1)
		data, _ := io.ReadAll(req.Body)
		body := string(data)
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
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":100,\"input_tokens_details\":{\"cached_tokens\":40},\"output_tokens\":20}}}\n\n")
	})
	o := runOptions{provider: "openai-plan", model: "gpt-6-luna", baseURL: planResource, tasks: tasks, image: image, out: out, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 3, budget: 1, modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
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
	if strings.Contains(string(journal), "access-secret") || strings.Contains(string(journal), "refresh-secret") || !strings.Contains(string(journal), `"api_equivalent_usd"`) {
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
	o := runOptions{provider: "openai-plan", model: "gpt-6-luna", baseURL: planResource, tasks: tasks, image: image, out: out, lanes: 3, attempts: 2, maxTokens: 100, maxTurns: 3, budget: 1, modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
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
		n.Add(1)
		fmt.Fprint(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"subscription_sharing_usage_unavailable\"}}}\n\n")
	})
	o := runOptions{provider: "openai-plan", model: "gpt-6-luna", baseURL: planResource, tasks: items, image: image, out: filepath.Join(dir, "out"), lanes: 1, maxTokens: 100, maxTurns: 2, budget: 1, modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
	if err := generateCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 1 {
		t.Fatalf("requests=%d", n.Load())
	}
	b, _ := os.ReadFile(filepath.Join(o.out, "journal.jsonl"))
	if !strings.Contains(string(b), `"stop_reason":"plan_limit"`) {
		t.Fatalf("%s", b)
	}
}
func TestPlanPriceAndIncompleteUsage(t *testing.T) {
	for _, tc := range []struct {
		model string
		want  float64
	}{{"gpt-6-luna", .0000164}, {"gpt-6.1-sol", .000324}} {
		o := runOptions{provider: "openai-plan", model: tc.model}
		got := o.prices().cost(Usage{PromptCacheMiss: 60, PromptCacheHit: 40, Completion: 20}, false)
		if got < tc.want-1e-12 || got > tc.want+1e-12 {
			t.Fatalf("%s: %v", tc.model, got)
		}
	}
	p, err := parsePlanSSE(strings.NewReader("data: {\"type\":\"response.incomplete\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":3}}}\n\n"), nil)
	if err != nil || p.completion.Finish != "length" || p.completion.Usage.Completion != 3 {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestPlanBudgetUsesAPIEquivalentWithBoxRate(t *testing.T) {
	r := &runState{opts: runOptions{provider: "openai-plan", budget: 1, boxRate: 3600}, started: time.Now().Add(-10 * time.Second)}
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
	if err := parseRun([]string{"--provider", "openai-plan", "--check-mode", "review", "--no-sandbox"}); err == nil || !strings.Contains(err.Error(), "does not support model review") {
		t.Fatalf("review: %v", err)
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
	client := planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
		num := n.Add(1)
		data, _ := io.ReadAll(req.Body)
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
	o := runOptions{provider: "openai-plan", model: "gpt-6-luna", baseURL: planResource, tasks: items, image: image, out: filepath.Join(dir, "out"), lanes: 1, maxTokens: 100, maxTurns: 3, budget: 1, modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
	if err := generateCommand(context.Background(), o); err != nil {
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
			o := runOptions{provider: "openai-plan", model: "gpt-6-luna", baseURL: planResource, tasks: tasks, image: image, out: out, lanes: 1, attempts: 2, maxTokens: 100, maxTurns: 3, budget: 1, modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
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
