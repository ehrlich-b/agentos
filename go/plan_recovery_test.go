package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recoveryEndpoint struct {
	rejected, handshakes, posts atomic.Int32
	retryAfter                  string
	status                      int
	body                        string
}

func (s *recoveryEndpoint) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	c, srv := net.Pipe()
	go func() {
		defer srv.Close()
		br := bufio.NewReader(srv)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if req.Method == "POST" {
			s.posts.Add(1)
			_, _ = io.Copy(io.Discard, req.Body)
			_ = req.Body.Close()
			payload := "data: {\"type\":\"response.completed\",\"response\":{}}\n\n"
			fmt.Fprintf(srv, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(payload), payload)
			return
		}
		n := s.handshakes.Add(1)
		if n <= s.rejected.Load() {
			status := s.status
			if status == 0 {
				status = 403
			}
			body := s.body
			if body == "" {
				body = "temporary access-secret refresh-secret"
			}
			fmt.Fprintf(srv, "HTTP/1.1 %d Rejected\r\nContent-Length: %d\r\nRetry-After: %s\r\nX-RateLimit-Remaining: 0\r\nX-Request-Id: access-secret\r\nCf-Ray: ray\r\nOpenAI-Test: example\r\nUnrelated: hidden\r\nConnection: close\r\n\r\n%s", status, len(body), s.retryAfter, body)
			return
		}
		sum := sha1.Sum([]byte(req.Header.Get("Sec-Websocket-Key") + wsGUID))
		fmt.Fprintf(srv, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(sum[:]))
		f := &wsFake{srv, br}
		for {
			if _, _, err = f.read(); err != nil {
				return
			}
			if f.write(1, true, completed("ok")) != nil {
				return
			}
		}
	}()
	return c, nil
}
func TestPlanHandshakeRunRecoveryAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rejects    int32
		retryAfter string
		wantDelays []time.Duration
		fail       bool
	}{
		{"reconnect", 2, "", []time.Duration{30 * time.Second, 60 * time.Second}, false},
		{"retry-after", 2, "90", []time.Duration{90 * time.Second, 90 * time.Second}, false},
		{"exhaustion", 10, "", []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 240 * time.Second}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			planTestCredential(t)
			image, _, tasks := integrationFixtures(t, 3)
			out := filepath.Join(t.TempDir(), "out")
			endpoint := &recoveryEndpoint{retryAfter: tc.retryAfter}
			endpoint.rejected.Store(tc.rejects)
			transport := &http.Transport{DialContext: endpoint.dial}
			client := &http.Client{Transport: transport}
			defer transport.CloseIdleConnections()
			var mu sync.Mutex
			var delays []time.Duration
			o := runOptions{provider: "openai-plan", planTransport: "websocket", model: "gpt-6-luna", baseURL: "http://fake.test/v1", tasks: tasks, image: image, out: out, lanes: 1, attempts: 1, maxTokens: 100, maxTurns: 1, budget: 1, modelHTTP: client, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}},
				planWSSleep: func(ctx context.Context, d time.Duration) error {
					mu.Lock()
					delays = append(delays, d)
					mu.Unlock()
					return nil
				},
				planWSDelay: func(i int, after time.Duration) time.Duration {
					d := time.Duration(30<<i) * time.Second
					if after > d {
						return after
					}
					return d
				},
			}
			err := runCommand(context.Background(), o)
			if tc.fail {
				if !errors.Is(err, errPlanHandshakeExhausted) {
					t.Fatalf("expected exhaustion: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(delays, tc.wantDelays) {
				t.Fatalf("delays %v", delays)
			}
			data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			journal := string(data)
			if strings.Contains(journal, `"event":"drain"`) {
				t.Fatalf("handshake recovery drained: %s", journal)
			}
			if strings.Contains(journal, "access-secret") || strings.Contains(journal, "refresh-secret") || strings.Contains(journal, "Unrelated") {
				t.Fatalf("unsafe journal: %s", journal)
			}
			if !strings.Contains(journal, `"state":"paused"`) || !strings.Contains(journal, `"X-Ratelimit-Remaining"`) || !strings.Contains(journal, `"Cf-Ray"`) {
				t.Fatalf("missing diagnostics: %s", journal)
			}
			var end map[string]any
			for _, line := range strings.Split(journal, "\n") {
				var v map[string]any
				if json.Unmarshal([]byte(line), &v) == nil && v["event"] == "run_end" {
					end = v
				}
			}
			if end == nil {
				t.Fatal("missing run_end")
			}
			counts := end["handshake_rejections"].(map[string]any)
			expected := tc.rejects
			if tc.fail {
				expected = 5
			}
			if counts["403"] != float64(expected) {
				t.Fatalf("counts %v", counts)
			}
			if tc.fail {
				if end["http_fallbacks"] != float64(1) || endpoint.posts.Load() != 1 {
					t.Fatalf("fallback %v posts=%d", end, endpoint.posts.Load())
				}
			} else {
				if end["handshake_retries_ok"] != float64(1) || strings.Contains(journal, `"event":"drain"`) || !strings.Contains(journal, `"state":"resumed"`) {
					t.Fatalf("not recovered: %s", journal)
				}
				if endpoint.handshakes.Load() != tc.rejects+3 {
					t.Fatalf("queued tasks not run: handshakes=%d", endpoint.handshakes.Load())
				}
			}
		})
	}
}
func TestPlanHandshakeGateWaitsAndFailsWithoutHanging(t *testing.T) {
	g := newPlanRecovery(4, nil)
	ctx := context.Background()
	g.begin(ctx)
	if err := g.wait(ctx); err != nil {
		t.Fatal(err)
	}
	g.begin(ctx)
	done := make(chan error, 1)
	go func() { done <- g.wait(ctx) }()
	select {
	case err := <-done:
		t.Fatalf("gate opened early: %v", err)
	default:
	}
	g.connected()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	g.finish(true, false)
	g.finish(false, false)
	g.begin(ctx)
	g.begin(ctx)
	g.finish(false, true)
	g.finish(false, true)
	if err := g.wait(ctx); !errors.Is(err, errPlanHandshakeExhausted) {
		t.Fatalf("expected failure: %v", err)
	}
}
func TestPlanRetryAfterAndFatalHandshake(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		s string
		d time.Duration
	}{{"30", 30 * time.Second}, {"9999999999999999999999999999", 10 * time.Minute}, {now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second}, {"bogus", 0}} {
		if got := planRetryAfter(tc.s, now); got != tc.d {
			t.Errorf("%q: %v", tc.s, got)
		}
	}
	for _, tc := range []struct {
		status int
		body   string
	}{{402, "payment required"}, {403, `{"error":{"code":"insufficient_quota"}}`}} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			endpoint := &recoveryEndpoint{status: tc.status, body: tc.body}
			endpoint.rejected.Store(10)
			c := &planResponseClient{auth: wsAuth(t), endpoint: "http://fake.test/v1", dialContext: endpoint.dial, wsSleep: func(context.Context, time.Duration) error { t.Error("fatal rejection retried"); return nil }}
			_, err := wsRequest(c, context.Background(), nil)
			var he *planHTTPError
			if !errors.As(err, &he) || he.status != tc.status || endpoint.handshakes.Load() != 1 {
				t.Fatalf("fatal: %v", err)
			}
		})
	}
}

func TestPlanHandshakeStatusRecoveryAndCreditFatal(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		fatal  bool
	}{{429, "busy", false}, {500, "busy", false}, {503, "busy", false}, {429, `{"error":{"code":"insufficient_quota"}}`, true}} {
		t.Run(fmt.Sprint(tc.status, tc.fatal), func(t *testing.T) {
			endpoint := &recoveryEndpoint{status: tc.status, body: tc.body}
			endpoint.rejected.Store(1)
			auth := wsAuth(t)
			c := newModelClient("http://fake.test/v1", "", 1)
			c.plan = &planResponseClient{auth: auth, endpoint: "http://fake.test/v1", transport: "websocket", dialContext: endpoint.dial, wsSleep: func(context.Context, time.Duration) error { return nil }}
			_, err := c.planRequest(context.Background(), map[string]any{"model": "model", "messages": []Message{{Role: "user", Content: "hello"}}})
			if tc.fatal {
				var he *planHTTPError
				if !errors.As(err, &he) || he.status != tc.status || endpoint.handshakes.Load() != 1 {
					t.Fatalf("credit error: %v, handshakes %d", err, endpoint.handshakes.Load())
				}
			} else if err != nil || endpoint.handshakes.Load() != 2 {
				t.Fatalf("retry: %v, handshakes %d", err, endpoint.handshakes.Load())
			}
		})
	}
}
func TestPlanHandshakeBodyRedactionAtBoundary(t *testing.T) {
	a := wsAuth(t)
	body := strings.Repeat("x", 297) + "refresh" + strings.Repeat("y", 20)
	got := a.redactHandshakeBody(body)
	if strings.Contains(got, "ref") || !strings.HasSuffix(got, "[redacted]") {
		t.Fatalf("partial secret leaked: %q", got)
	}
}
func TestPlanHandshakeBackoffJitter(t *testing.T) {
	for i := 0; i < 4; i++ {
		base := time.Duration(30<<i) * time.Second
		for j := 0; j < 10; j++ {
			d := planHandshakeDelay(i, 0)
			if d < base || d > base+base/5 {
				t.Fatalf("retry %d: %v", i, d)
			}
		}
		if d := planHandshakeDelay(i, 10*time.Minute); d != 10*time.Minute {
			t.Fatalf("retry-after: %v", d)
		}
	}
}

func TestPlanHandshakeGenerateRecovery(t *testing.T) {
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
	if err := os.WriteFile(items, []byte("{\"id\":\"a\",\"file\":\"Roadmap.lean\",\"line_start\":1}\n{\"id\":\"b\",\"file\":\"Roadmap.lean\",\"line_start\":1}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	endpoint := &recoveryEndpoint{}
	endpoint.rejected.Store(1)
	tr := &http.Transport{DialContext: endpoint.dial}
	defer tr.CloseIdleConnections()
	o := runOptions{provider: "openai-plan", planTransport: "websocket", model: "gpt-6-luna", baseURL: "http://fake.test/v1", tasks: items, image: image, out: filepath.Join(dir, "out"), lanes: 1, maxTokens: 100, maxTurns: 1, budget: 1, modelHTTP: &http.Client{Transport: tr}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, planWSSleep: func(context.Context, time.Duration) error { return nil }}
	if err := generateCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if endpoint.handshakes.Load() != 3 {
		t.Fatalf("handshakes %d", endpoint.handshakes.Load())
	}
	journal, err := os.ReadFile(filepath.Join(o.out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(journal), `"handshake_rejections":{"403":1}`) || !strings.Contains(string(journal), `"handshake_retries_ok":1`) {
		t.Fatalf("journal %s", journal)
	}
}
func TestPlanHandshakeFallbackWithoutRunwidePause(t *testing.T) {
	endpoint := &recoveryEndpoint{}
	endpoint.rejected.Store(5)
	tr := &http.Transport{DialContext: endpoint.dial}
	defer tr.CloseIdleConnections()
	a := wsAuth(t)
	a.client = &http.Client{Transport: tr}
	c := newModelClient("http://fake.test/v1", "", 1)
	g := newPlanRecovery(4, nil)
	c.plan = &planResponseClient{auth: a, endpoint: "http://fake.test/v1", transport: "websocket", dialContext: endpoint.dial, recovery: g, wsSleep: func(context.Context, time.Duration) error { return nil }}
	result, err := c.planRequest(context.Background(), map[string]any{"model": "model", "messages": []Message{{Role: "user", Content: "hi"}}})
	if err != nil || result.PlanTransport != "http" || endpoint.posts.Load() != 1 || g.failure() != nil {
		t.Fatalf("fallback: %+v %v", result, err)
	}
}
