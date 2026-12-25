package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const attemptTestKey = "fake-test-key-7b2e"

func requestWithAttemptJournal(t *testing.T, url string, retry bool) ([]map[string]any, []byte, int, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	journal, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	client := newModelClient(url, attemptTestKey)
	r := &runState{journal: journal, client: client, secret: attemptTestKey, httpPacer: &httpPacer{limit: 1, window: time.Second}}
	ctx := r.observeHTTP(t.Context(), 1, "fixture", 1, 1, 0)
	_, requestErr := client.request(ctx, map[string]any{"model": "fixture"}, func() bool { return retry })
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(attemptTestKey)) {
		t.Fatal("journal leaked test key")
	}
	var ends []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		var event map[string]any
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		if event["event"] == "http_attempt" && event["phase"] == "end" {
			ends = append(ends, event)
		}
	}
	return ends, raw, len(r.httpPacer.starts), requestErr
}

func assertAttemptFields(t *testing.T, event map[string]any, status int, want map[string]any) {
	t.Helper()
	if event["status"] != float64(status) {
		t.Fatalf("status = %v, want %d", event["status"], status)
	}
	got := map[string]any{}
	for _, name := range []string{"error_body_bytes", "error_code", "error_type", "error_param", "retry_after"} {
		if value, ok := event[name]; ok {
			got[name] = value
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("error fields = %v, want %v", got, want)
	}
}

func TestModelHTTPAttemptErrorJournal(t *testing.T) {
	const throttled = `{"error":{"message":"Concurrent requests limit exceeded for model 'subq-savant-1.4'","type":"rate_limit_error","code":"rate_limit_exceeded"}}`
	const echo = `{"error":{"message":"invalid value: confidential-project-orchid","param":"confidential project orchid","code":"` + attemptTestKey + `"}}`
	for _, tc := range []struct {
		name, body, retryAfter string
		status                 int
		want                   map[string]any
	}{
		{"retry", throttled, "1", 429, map[string]any{"error_body_bytes": float64(len(throttled)), "error_code": "rate_limit_exceeded", "error_type": "rate_limit_error", "retry_after": "1"}},
		{"echo", echo, "", 400, map[string]any{"error_body_bytes": float64(len(echo))}},
		{"non-json", strings.Repeat("x", 2000), "", 502, map[string]any{"error_body_bytes": float64(2000)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Header.Get("Authorization") != "Bearer "+attemptTestKey {
					t.Error("missing fixture authorization")
				}
				if calls.Add(1) == 1 {
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.body)
					return
				}
				w.Header().Set("Retry-After", "9")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer server.Close()
			retry := tc.status == 429
			ends, raw, _, err := requestWithAttemptJournal(t, server.URL, retry)
			wantCalls := 1
			if retry {
				wantCalls++
			}
			if len(ends) != wantCalls || calls.Load() != int32(wantCalls) || (err == nil) != retry {
				t.Fatalf("wire calls=%d, end events=%d, err=%v", calls.Load(), len(ends), err)
			}
			assertAttemptFields(t, ends[0], tc.status, tc.want)
			if retry {
				assertAttemptFields(t, ends[1], 200, map[string]any{})
			}
			for _, text := range []string{"Concurrent requests limit exceeded", "confidential-project-orchid", "confidential project orchid"} {
				if bytes.Contains(raw, []byte(text)) {
					t.Fatalf("journal leaked response text %q", text)
				}
			}
		})
	}
}

func TestModelHTTPAttemptDoesNotFollowRedirect(t *testing.T) {
	var requests, redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirected.Add(1)
		w.WriteHeader(400)
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "1")
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()

	ends, _, paced, err := requestWithAttemptJournal(t, origin.URL, false)
	if err == nil || requests.Load() != 1 || redirected.Load() != 0 || len(ends) != 1 || paced != 1 {
		t.Fatalf("origin=%d target=%d end events=%d pacer=%d err=%v", requests.Load(), redirected.Load(), len(ends), paced, err)
	}
	assertAttemptFields(t, ends[0], 302, map[string]any{})
}

func TestModelHTTPErrorFieldBounds(t *testing.T) {
	id := strings.Repeat("a", 57) + "Z9_.:-b"
	header := http.Header{"Retry-After": {strings.Repeat("1", 33)}}
	for _, tc := range []struct {
		body string
		want map[string]any
	}{
		{fmt.Sprintf(`{"error":{"code":%q,"type":"é","param":"arg_1"}}`, id), map[string]any{"error_code": id, "error_param": "arg_1"}},
		{fmt.Sprintf(`{"error":{"code":%q,"type":7,"param":null}}`, id+"x"), map[string]any{}},
		{`{"Error":{"code":"wrong_case"}}`, map[string]any{}},
		{`{"error":["wrong_shape"]}`, map[string]any{}},
	} {
		got := map[string]any{}
		modelHTTPError(400, header, []byte(tc.body)).journal(got, func(value any) any { return value })
		tc.want["error_body_bytes"] = len(tc.body)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("body %s: got %v, want %v", tc.body, got, tc.want)
		}
	}
}

func TestModelHTTPFailedRequestJournalOmitsResponseText(t *testing.T) {
	const body = `{"error":{"message":"invalid value: confidential-project-orchid","param":"confidential project orchid"}}`
	o := readRunFixture(t, 1)
	o.keyFile = "none"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, body)
	}))
	defer server.Close()
	o.baseURL = server.URL
	if err := runCommand(t.Context(), o); err == nil || !strings.Contains(err.Error(), "run failed for 1 task(s)") {
		t.Fatalf("expected the fixture task to fail, got %v", err)
	}
	journal, err := os.ReadFile(filepath.Join(o.out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"confidential-project-orchid", "confidential project orchid"} {
		if bytes.Contains(journal, []byte(forbidden)) {
			t.Fatalf("run journal leaked response text %q", forbidden)
		}
	}
	if !bytes.Contains(journal, []byte(`"error":"model HTTP status 400"`)) {
		t.Fatal("run journal is missing the failed request summary")
	}
}

func TestModelHTTPAttemptStalledErrorBody(t *testing.T) {
	prefixSent := make(chan struct{})
	requestDone := make(chan struct{})
	guardFired := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "4000")
		w.WriteHeader(http.StatusBadGateway)
		if _, err := io.WriteString(w, strings.Repeat("x", 600)); err != nil {
			t.Errorf("write error prefix: %v", err)
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush error prefix: %v", err)
			return
		}
		close(prefixSent)

		// Keep the handler open even when the transport cancels the HTTP request.
		guard := time.NewTimer(6 * time.Second)
		defer guard.Stop()
		select {
		case <-requestDone:
		case <-guard.C:
			close(guardFired)
		}
	}))
	defer server.Close()

	ends, _, _, err := requestWithAttemptJournal(t, server.URL, false)
	close(requestDone)
	server.Close() // Wait for the handler's release decision before checking it.
	select {
	case <-prefixSent:
	default:
		t.Fatal("server did not send the error prefix")
	}
	select {
	case <-guardFired:
		t.Fatal("server had to release the stalled error body before the request returned")
	default:
	}
	if err != errBoxBudget || len(ends) != 1 {
		t.Fatalf("end events=%d, err=%v", len(ends), err)
	}
	assertAttemptFields(t, ends[0], http.StatusBadGateway, map[string]any{"error_body_bytes": float64(600)})
	if ends[0]["error_body_truncated"] != true {
		t.Fatalf("error_body_truncated = %v, want true", ends[0]["error_body_truncated"])
	}
}
