package main

import (
	"bytes"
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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMetaPreset(t *testing.T) {
	o := runOptions{}
	f := flag.NewFlagSet("run", flag.ContinueOnError)
	providerFlags(f, &o)
	f.StringVar(&o.effort, "effort", "low", "")
	f.IntVar(&o.maxRPM, "max-rpm", 0, "")
	if err := f.Parse([]string{"--provider=meta"}); err != nil {
		t.Fatal(err)
	}
	if err := configureProvider(f, &o); err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if o.baseURL != "https://api.meta.ai/v1" || o.model != "muse-ember-1.1" ||
		o.keyFile != filepath.Join(home, ".config/agentos/meta.key") || o.prices() != (tokenPrices{.07, .002, .35}) ||
		o.effort != "max" || o.reviewEffort != "max" || o.maxRPM != 140 {
		t.Fatalf("unexpected defaults: %s %s %s %+v %q %q %d", o.baseURL, o.model, o.keyFile, o.prices(), o.effort, o.reviewEffort, o.maxRPM)
	}
	for _, effort := range []string{"minimal", "low", "medium", "high", "xhigh", "max", "", "none", "MAX", "bogus"} {
		want := slices.Contains([]string{"minimal", "low", "medium", "high", "xhigh", "max"}, effort)
		if got := validReasoningEffort("meta", effort); got != want {
			t.Errorf("effort %q: accepted=%v, want %v", effort, got, want)
		}
	}
	o.keyFile, o.model, o.baseURL, o.price, o.effort, o.maxRPM = "none", "custom", "http://localhost", "1,2,3", "minimal", 0
	explicit := map[string]bool{"key-file": true, "model": true, "base-url": true, "price": true, "effort": true, "max-rpm": true}
	if err := configureProviderDefaults(explicit, &o); err != nil {
		t.Fatal(err)
	}
	if o.keyFile != "none" || o.model != "custom" || o.baseURL != "http://localhost" || o.prices() != (tokenPrices{1, 2, 3}) ||
		o.effort != "minimal" || o.reviewEffort != "minimal" || o.maxRPM != 0 {
		t.Fatal("Meta defaults overrode explicit values")
	}
	assertMetaEffort(t, o.generationRequest(nil), "minimal")
}

func assertMetaEffort(t *testing.T, body map[string]any, effort string) {
	t.Helper()
	if body["reasoning_effort"] != effort {
		t.Errorf("reasoning_effort=%v, want %s", body["reasoning_effort"], effort)
	}
	if _, found := body["chat_template_kwargs"]; found {
		t.Error("Meta wire body contains chat_template_kwargs")
	}
}

func metaTestArgs(o runOptions, url string) []string {
	return []string{"--no-sandbox", "--provider=meta", "--key-file=none", "--budget-usd=1",
		"--tasks=" + o.tasks, "--image=" + o.image, "--out=" + o.out, "--base-url=" + url + "/v1"}
}

func TestMetaWireEffortAndReview(t *testing.T) {
	image, _, tasks := integrationFixtures(t, 1)
	o := runOptions{image: image, tasks: tasks, out: filepath.Join(t.TempDir(), "run")}
	model := newFakeAPI([]fakeRule{
		{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
		{Tool: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
	}, fakeChaos{})
	reviewer := newFakeAPI([]fakeRule{{Text: "VERDICT: likely-ok"}}, fakeChaos{})
	var workerCalls, reviewCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, err := io.ReadAll(req.Body)
		var body map[string]any
		if err != nil || json.Unmarshal(raw, &body) != nil {
			t.Errorf("invalid wire body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.URL.Path != "/v1/chat/completions" || body["model"] != "muse-ember-1.1" {
			t.Errorf("unexpected request path/model %s %v", req.URL.Path, body["model"])
		}
		assertMetaEffort(t, body, "max")
		if req.Header.Get("Authorization") != "" {
			t.Error("expected no Authorization header with --key-file=none")
		}
		req.Header.Set("Authorization", "Bearer fixture")
		req.Body = io.NopCloser(bytes.NewReader(raw))
		if bytes.Contains(raw, []byte("You are reviewing")) {
			reviewCalls.Add(1)
			reviewer.ServeHTTP(w, req)
			return
		}
		workerCalls.Add(1)
		model.ServeHTTP(w, req)
	}))
	defer server.Close()

	args := append(metaTestArgs(o, server.URL), "--check-mode=review", "--replay-reasoning=latest")
	for _, effortFlag := range []string{"--effort=none", "--effort=", "--review-effort=none"} {
		err := parseRun(append(slices.Clone(args), effortFlag))
		if err == nil || !strings.Contains(err.Error(), "invalid reasoning effort") || workerCalls.Load()+reviewCalls.Load() != 0 {
			t.Fatalf("%s should fail before any request, got %v", effortFlag, err)
		}
	}
	if err := parseRun(args); err != nil {
		t.Fatal(err)
	}
	if workerCalls.Load() != 2 || reviewCalls.Load() != 1 {
		t.Fatalf("worker and reviewer requests = %d and %d", workerCalls.Load(), reviewCalls.Load())
	}
}

func TestMetaRateLimitRetry(t *testing.T) {
	for _, tc := range []struct {
		name, provider, max, code string
		retryAfter                string
		want                      int
		success                   bool
	}{
		{"meta", "meta", "", "rate_limit_exceeded", "1", 5, true},
		{"deepseek", "deepseek", "", "rate_limit_exceeded", "1", 4, false},
		{"window", "meta", "100ms", "rate_limit_exceeded", "1", 1, false},
		{"other429", "meta", "", "other", "1", 4, false},
		{"retry_after", "meta", "10s", "rate_limit_exceeded", "2", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := readRunFixture(t, 1)
			model := newFakeAPI([]fakeRule{{Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"done"}}`)}}, fakeChaos{})
			var mu sync.Mutex
			var starts []time.Time
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				starts = append(starts, time.Now())
				n := len(starts)
				mu.Unlock()
				if n <= 4 && (tc.name != "retry_after" || n == 1) {
					w.Header().Set("Retry-After", tc.retryAfter)
					w.WriteHeader(http.StatusTooManyRequests)
					fmt.Fprintf(w, `{"error":{"message":"Rate limit exceeded","type":"rate_limit_error","code":%q}}`, tc.code)
					return
				}
				req.Header.Set("Authorization", "Bearer fixture")
				model.ServeHTTP(w, req)
			}))
			defer server.Close()
			args := append(metaTestArgs(o, server.URL), "--provider="+tc.provider)
			if tc.max != "" {
				args = append(args, "--model-retry-max="+tc.max)
			}
			err := parseRun(args)
			mu.Lock()
			defer mu.Unlock()
			if (err == nil) != tc.success || len(starts) != tc.want {
				t.Fatalf("after %d model requests: %v, want %d requests and success=%v", len(starts), err, tc.want, tc.success)
			}
			for i := 1; i < len(starts); i++ {
				if d := starts[i].Sub(starts[i-1]); tc.retryAfter == "2" && d < 2*time.Second || d < time.Second {
					t.Errorf("retry %d started after %s, Retry-After %ss", i, d, tc.retryAfter)
				}
			}
		})
	}
}

type pacerJournalEvent struct {
	Event, ID, Outcome string
	Start              time.Time
	Lane               int
	Status             int
	Wait               float64 `json:"pacer_wait_ms"`
	Sent               int64   `json:"bytes_sent"`
	Received           int64   `json:"bytes_received"`
}

func readPacerJournal(t *testing.T, out string) []pacerJournalEvent {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var journal []pacerJournalEvent
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		var entry pacerJournalEvent
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatal(err)
		}
		journal = append(journal, entry)
	}
	return journal
}

func checkPacedStarts(t *testing.T, starts []time.Time, limit int, window time.Duration) {
	t.Helper()
	slices.SortFunc(starts, time.Time.Compare)
	for i := limit; i < len(starts); i++ {
		if d := starts[i].Sub(starts[i-limit]); d < window {
			t.Errorf("%d starts in %v, want at most %d in %v", limit+1, d, limit, window)
		}
	}
}

func TestRunMaxRPM(t *testing.T) {
	o := readRunFixture(t, 3)
	const window = 600 * time.Millisecond
	o.lanes, o.maxRPM, o.pacerWindow = 3, 6, window
	o.stallTimeout, o.firstTokenTimeout = 2*time.Second, 2*time.Second
	model := newFakeAPI([]fakeRule{
		{Turn: 1, Tool: "bash", Arguments: json.RawMessage(`{"command":"pwd"}`)},
		{Turn: 2, Tool: "bash", Arguments: json.RawMessage(`{"command":"pwd"}`)},
		{Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"done"}}`)},
	}, fakeChaos{})
	var mu sync.Mutex
	var wireStarts []time.Time
	allLanes := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		wireStarts = append(wireStarts, time.Now())
		if len(wireStarts) == 3 {
			close(allLanes)
		}
		mu.Unlock()
		select {
		case <-allLanes:
		case <-req.Context().Done():
			return
		}
		req.Header.Set("Authorization", "Bearer fixture")
		model.ServeHTTP(w, req)
	}))
	defer server.Close()
	o.baseURL = server.URL
	if err := runCommand(t.Context(), o); err != nil {
		t.Fatal(err)
	}

	var starts []time.Time
	lanes := map[int]bool{}
	waited := 0
	for _, entry := range readPacerJournal(t, o.out) {
		if entry.Event == "http_attempt_start" {
			starts = append(starts, entry.Start)
			lanes[entry.Lane] = true
			if entry.Wait > 0 {
				waited++
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(starts) != 9 || len(wireStarts) != 9 || len(lanes) != 3 || waited == 0 {
		t.Fatalf("got %d journal starts, %d wire starts, %d lanes, %d waits", len(starts), len(wireStarts), len(lanes), waited)
	}
	// Network scheduling can move handler arrival relative to the client start.
	checkPacedStarts(t, starts, 6, window-10*time.Millisecond)
	checkPacedStarts(t, wireStarts, 6, window-30*time.Millisecond)
}

const metaRedirectAnswer = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"submit","type":"function","function":{"name":"submit_answer","arguments":"{\"answer\":{\"summary\":\"done\"}}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"

func TestMetaRedirectsUseMaxRPM(t *testing.T) {
	o := readRunFixture(t, 1)
	const window = 250 * time.Millisecond
	o.provider, o.maxRPM, o.pacerWindow = "meta", 1, window
	o.effort, o.keyFile = "max", "none"
	o.attemptTimeout = 5 * time.Second
	o.firstTokenTimeout = 400 * time.Millisecond
	var mu sync.Mutex
	var wireStarts []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		wireStarts = append(wireStarts, time.Now())
		mu.Unlock()
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/chat/completions":
			http.Redirect(w, req, "/next", http.StatusFound)
		case req.Method == http.MethodGet && req.URL.Path == "/next":
			http.Redirect(w, req, "/stream", http.StatusSeeOther)
		case req.Method == http.MethodGet && req.URL.Path == "/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, metaRedirectAnswer)
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	o.baseURL = server.URL
	if err := runCommand(t.Context(), o); err != nil {
		t.Fatal(err)
	}

	var starts, ends []pacerJournalEvent
	for _, entry := range readPacerJournal(t, o.out) {
		switch entry.Event {
		case "http_attempt_start":
			starts = append(starts, entry)
		case "http_attempt":
			ends = append(ends, entry)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	checkPacedStarts(t, wireStarts, 1, window-30*time.Millisecond)
	if len(wireStarts) != 3 || len(starts) != 3 || len(ends) != 3 {
		t.Fatalf("got %d wire requests, %d journal starts and %d journal ends, want 3 each", len(wireStarts), len(starts), len(ends))
	}
	ids := map[string]bool{}
	for i, status := range []int{http.StatusFound, http.StatusSeeOther, http.StatusOK} {
		start, end := starts[i], ends[i]
		if start.ID == "" || ids[start.ID] || start.ID != end.ID || end.Status != status {
			t.Errorf("hop %d start %+v and end %+v, want a paired ID and status %d", i, start, end, status)
		}
		ids[start.ID] = true
		if i > 0 && (start.Wait <= 0 || start.Start.Sub(starts[i-1].Start) < window-10*time.Millisecond) {
			t.Errorf("redirect hop %d was not paced: %+v after %+v", i, start, starts[i-1])
		}
	}
	if ends[0].Sent == 0 || ends[1].Sent != 0 || ends[2].Sent != 0 || ends[1].Received == 0 || ends[2].Received == 0 {
		t.Errorf("unexpected byte counts: %+v", ends)
	}
}

func TestMetaRedirectTransportReplayUsesMaxRPM(t *testing.T) {
	o := readRunFixture(t, 1)
	const window = 250 * time.Millisecond
	o.provider, o.maxRPM, o.pacerWindow = "meta", 2, window
	o.effort, o.keyFile = "max", "none"
	o.attemptTimeout = 5 * time.Second
	var mu sync.Mutex
	var wireStarts []time.Time
	var wireMethods []string
	var postConn string
	var gets int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		wireStarts = append(wireStarts, time.Now())
		wireMethods = append(wireMethods, req.Method)
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/chat/completions":
			if _, err := io.Copy(io.Discard, req.Body); err != nil {
				t.Error(err)
			}
			postConn = req.RemoteAddr
			http.Redirect(w, req, "/stream", http.StatusFound)
		case req.Method == http.MethodGet && req.URL.Path == "/stream":
			if req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
				t.Errorf("redirected GET has length %d and transfer encoding %v", req.ContentLength, req.TransferEncoding)
			}
			gets++
			if gets == 1 {
				if req.RemoteAddr != postConn {
					t.Error("first redirected GET did not reuse the POST connection")
				}
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				conn.Close()
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, metaRedirectAnswer)
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	o.baseURL = server.URL
	if err := runCommand(t.Context(), o); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	checkPacedStarts(t, wireStarts, 2, window-30*time.Millisecond)
	wantMethods := []string{http.MethodPost, http.MethodGet, http.MethodPost, http.MethodGet}
	if !slices.Equal(wireMethods, wantMethods) {
		t.Errorf("wire methods = %v, want %v", wireMethods, wantMethods)
	}
	mu.Unlock()
	checkMetaRedirectJournal(t, o.out, []int{http.StatusFound, 0, http.StatusFound, http.StatusOK})
}

func TestMetaRedirectBodyTimeoutRetries(t *testing.T) {
	o := readRunFixture(t, 1)
	o.provider, o.effort, o.keyFile = "meta", "max", "none"
	o.firstTokenTimeout = 250 * time.Millisecond
	o.attemptTimeout = 5 * time.Second
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/chat/completions" {
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if posts.Add(1) == 1 {
			w.Header().Set("Location", "/next")
			w.Header().Set("Content-Length", "4")
			w.WriteHeader(http.StatusFound)
			fmt.Fprint(w, "x")
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
			<-req.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, metaRedirectAnswer)
	}))
	defer server.Close()
	o.baseURL = server.URL
	if err := runCommand(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	if posts.Load() != 2 {
		t.Errorf("POST requests = %d, want 2", posts.Load())
	}
	checkMetaRedirectJournal(t, o.out, []int{http.StatusFound, http.StatusOK})
}

func TestMetaRedirectsShareFirstTokenTimeout(t *testing.T) {
	o := readRunFixture(t, 1)
	var posts, redirects atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/chat/completions":
			if posts.Add(1) != 1 {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, metaRedirectAnswer)
				return
			}
			select {
			case <-time.After(400 * time.Millisecond):
				http.Redirect(w, req, "/stream", http.StatusFound)
			case <-req.Context().Done():
			}
		case "/stream":
			redirects.Add(1)
			select {
			case <-time.After(400 * time.Millisecond):
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, metaRedirectAnswer)
			case <-req.Context().Done():
			}
		default:
			t.Errorf("unexpected request %s", req.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	args := append(metaTestArgs(o, server.URL), "--max-rpm=0", "--first-token-timeout=650ms")
	if err := parseRun(args); err != nil {
		t.Fatal(err)
	}
	if posts.Load() != 2 || redirects.Load() != 1 {
		t.Fatalf("got %d POSTs and %d redirected requests, want 2 and 1", posts.Load(), redirects.Load())
	}
	checkMetaRedirectJournal(t, o.out, []int{http.StatusFound, 0, http.StatusOK})
	for _, entry := range readPacerJournal(t, o.out) {
		if entry.Event == "http_attempt" && entry.Status == 0 && entry.Outcome != "timeout" {
			t.Errorf("redirected request outcome = %q, want timeout", entry.Outcome)
		}
	}
	t.Log("650ms first-token window canceled the redirected request, then the second POST succeeded")
}

func TestMetaRedirectStopsWithHTTPStatus(t *testing.T) {
	for _, tc := range []struct {
		name, location string
		wantHops       int
	}{
		{"loop", "/v1/chat/completions", 10},
		{"malformed location", "%", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := readRunFixture(t, 1)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", tc.location)
				w.WriteHeader(http.StatusFound)
				fmt.Fprint(w, "redirect")
			}))
			defer server.Close()

			if err := parseRun(append(metaTestArgs(o, server.URL), "--max-rpm=0")); err == nil {
				t.Fatal("expected a redirect policy or URL error")
			}
			if got := calls.Load(); got != int32(tc.wantHops) {
				t.Fatalf("got %d wire requests, want %d", got, tc.wantHops)
			}
			statuses := make([]int, tc.wantHops)
			for i := range statuses {
				statuses[i] = http.StatusFound
			}
			checkMetaRedirectJournal(t, o.out, statuses)
			t.Logf("all %d wire requests have paired journal records with status 302 and outcome http_302", tc.wantHops)
		})
	}
}

func checkMetaRedirectJournal(t *testing.T, out string, statuses []int) {
	t.Helper()
	var attempts []pacerJournalEvent
	ids := map[string]bool{}
	for _, entry := range readPacerJournal(t, out) {
		if entry.Event == "http_attempt_start" || entry.Event == "http_attempt" {
			attempts = append(attempts, entry)
		}
	}
	if len(attempts) != 2*len(statuses) {
		t.Fatalf("got %d journal records, want %d for statuses %v", len(attempts), 2*len(statuses), statuses)
	}
	for i, status := range statuses {
		start, end := attempts[2*i], attempts[2*i+1]
		if start.Event != "http_attempt_start" || end.Event != "http_attempt" || start.ID == "" || ids[start.ID] || start.ID != end.ID || end.Status != status {
			t.Errorf("attempt %d start %+v and end %+v, want a unique paired ID and status %d", i, start, end, status)
		}
		if status >= 300 && status < 400 && end.Outcome != fmt.Sprintf("http_%d", status) {
			t.Errorf("attempt %d outcome = %q, want http_%d", i, end.Outcome, status)
		}
		ids[start.ID] = true
	}
}

func TestMetaRedirectCanceledWhilePacing(t *testing.T) {
	client := newModelClient("http://model", "")
	client.provider = "meta"
	var calls int
	client.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls++
		http.Redirect(w, req, "/next", http.StatusFound)
	})}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = context.WithValue(ctx, httpPacerKey{}, &httpPacer{limit: 1, window: time.Minute})
	ctx = context.WithValue(ctx, httpAttemptPauseKey{}, func() func() {
		cancel()
		return func() {}
	})
	var starts int
	var statuses []int
	ctx = context.WithValue(ctx, httpAttemptContextKey{}, httpAttemptObserver(func(start bool, _ string, _ int, _ time.Time, status int, _ string, _, _ int64, _ *httpErrorFields) error {
		if start {
			starts++
		} else {
			statuses = append(statuses, status)
		}
		return nil
	}))
	_, err := client.request(ctx, map[string]any{})
	if !errors.Is(err, context.Canceled) || calls != 1 || starts != 1 || !slices.Equal(statuses, []int{http.StatusFound}) {
		t.Fatalf("got error %v, %d calls, %d starts and statuses %v", err, calls, starts, statuses)
	}
}

func TestPlanUpgradeMaxRPM(t *testing.T) {
	planTestCredential(t)
	o := readRunFixture(t, 2)
	const window = 350 * time.Millisecond
	o.provider, o.planTransport, o.model = "openai-plan", "websocket", "gpt-6-luna"
	o.maxRPM, o.pacerWindow, o.maxTurns = 1, window, 1
	o.firstTokenTimeout = 100 * time.Millisecond
	endpoint := &recoveryEndpoint{status: http.StatusTooManyRequests}
	endpoint.rejected.Store(1)
	transport := &http.Transport{DialContext: endpoint.dial}
	defer transport.CloseIdleConnections()
	o.modelHTTP = &http.Client{Transport: transport}
	o.planWSSleep = func(_ context.Context, _ time.Duration) error { return nil }
	err := runCommand(t.Context(), o)
	if err != nil && !strings.Contains(err.Error(), "run failed for") {
		t.Fatal(err)
	}
	events := readPacerJournal(t, o.out)
	upgrades := map[string]bool{}
	for _, e := range events {
		if e.Event == "http_attempt" && (e.Status == 101 || e.Status == 429) {
			upgrades[e.ID] = true
		}
	}
	var starts []time.Time
	waited := 0
	for _, e := range events {
		if e.Event == "http_attempt_start" && upgrades[e.ID] {
			starts = append(starts, e.Start)
			if e.Wait > 0 {
				waited++
			}
		}
	}
	if endpoint.handshakes.Load() != 3 || len(starts) != 3 || waited != 2 {
		t.Fatalf("got %d handshake requests, %d starts, %d waits, run error %v", endpoint.handshakes.Load(), len(starts), waited, err)
	}
	checkPacedStarts(t, starts, 1, window-10*time.Millisecond)
}
