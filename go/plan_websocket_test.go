package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type wsFake struct {
	c net.Conn
	r *bufio.Reader
}

func (f *wsFake) read() (byte, []byte, error) {
	var h [2]byte
	if _, e := io.ReadFull(f.r, h[:]); e != nil {
		return 0, nil, e
	}
	if h[1]&128 == 0 {
		return 0, nil, errors.New("client frame is not masked")
	}
	n := uint64(h[1] & 127)
	if n == 126 {
		var b [2]byte
		if _, e := io.ReadFull(f.r, b[:]); e != nil {
			return 0, nil, e
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
	} else if n == 127 {
		var b [8]byte
		if _, e := io.ReadFull(f.r, b[:]); e != nil {
			return 0, nil, e
		}
		n = binary.BigEndian.Uint64(b[:])
	}
	if n > planWSMax {
		return 0, nil, errors.New("too large")
	}
	var mask [4]byte
	if _, e := io.ReadFull(f.r, mask[:]); e != nil {
		return 0, nil, e
	}
	p := make([]byte, int(n))
	if _, e := io.ReadFull(f.r, p); e != nil {
		return 0, nil, e
	}
	for i := range p {
		p[i] ^= mask[i%4]
	}
	return h[0] & 15, p, nil
}
func (f *wsFake) write(op byte, fin bool, p []byte) error {
	h := []byte{op, 0}
	if fin {
		h[0] |= 128
	}
	if len(p) < 126 {
		h[1] = byte(len(p))
	} else if len(p) <= 65535 {
		h[1] = 126
		h = append(h, byte(len(p)>>8), byte(len(p)))
	} else {
		h[1] = 127
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(len(p)))
		h = append(h, b[:]...)
	}
	if _, e := f.c.Write(h); e != nil {
		return e
	}
	_, e := f.c.Write(p)
	return e
}

type fakeWSServerState struct {
	URL    string
	handle func(*http.Request, *wsFake)
	reject func(*http.Request) bool
}

func fakeWSServer(t *testing.T, handle func(*http.Request, *wsFake)) *fakeWSServerState {
	t.Helper()
	return &fakeWSServerState{URL: "http://fake.test", handle: handle}
}
func (s *fakeWSServerState) Close() {}
func (s *fakeWSServerState) dial(ctx context.Context, network, address string) (net.Conn, error) {
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		br := bufio.NewReader(server)
		r, e := http.ReadRequest(br)
		if e != nil {
			return
		}
		if r.URL.Path != "/v1/responses" || r.Header.Get("Sec-Websocket-Version") != "13" || !headerToken(r.Header.Get("Connection"), "upgrade") {
			return
		}
		if s.reject != nil && s.reject(r) {
			fmt.Fprint(server, "HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\n\r\n")
			return
		}
		sum := sha1.Sum([]byte(r.Header.Get("Sec-Websocket-Key") + wsGUID))
		fmt.Fprintf(server, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(sum[:]))
		s.handle(r, &wsFake{server, br})
	}()
	return client, nil
}
func wsAuth(t *testing.T) *planAuth {
	t.Helper()
	a := &planAuth{issuer: planIssuer, dir: t.TempDir(), client: http.DefaultClient}
	if e := a.save(planCredential{Issuer: planIssuer, ClientID: "oaiapp_test", AccessToken: "access", RefreshToken: "refresh", Scopes: planScope, Expiry: time.Now().Add(time.Hour)}); e != nil {
		t.Fatal(e)
	}
	return a
}
func wsContext(key string) context.Context {
	return context.WithValue(context.Background(), planCacheContextKey{}, key)
}
func wsRequest(c *planResponseClient, ctx context.Context, in []json.RawMessage) (planResponse, error) {
	r, _, e := c.requestWebSocket(ctx, "model", "low", "system", in, nil, nil, nil)
	return r, e
}
func completed(id string) []byte {
	return []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":98}}}}`, id))
}
func TestPlanWebSocketContinuationAndFallback(t *testing.T) {
	errCh := make(chan error, 1)
	var connections atomic.Int32
	srv := fakeWSServer(t, func(r *http.Request, f *wsFake) {
		connections.Add(1)
		if r.Header.Get("Authorization") != "Bearer access" {
			errCh <- errors.New("wrong authorization")
			return
		}
		for i := 0; i < 3; i++ {
			op, p, e := f.read()
			if e != nil {
				errCh <- e
				return
			}
			var b map[string]any
			if op != 1 || json.Unmarshal(p, &b) != nil {
				errCh <- errors.New("bad message")
				return
			}
			inputs := b["input"].([]any)
			if b["type"] != "response.create" || b["stream"] != nil || b["store"] != false || b["prompt_cache_key"] != "chain" {
				errCh <- fmt.Errorf("invalid body: %s", p)
				return
			}
			if i == 0 && len(inputs) != 1 || i == 1 && (b["previous_response_id"] != "r1" || len(inputs) != 1) || i == 2 && (b["previous_response_id"] != nil || len(inputs) != 2) {
				errCh <- fmt.Errorf("bad continuation: %s", p)
				return
			}
			if i == 0 {
				_ = f.write(9, true, []byte("ping"))
				op, p, e = f.read()
				if e != nil || op != 10 || string(p) != "ping" {
					errCh <- errors.New("missing pong")
					return
				}
				msg := completed("r1")
				_ = f.write(1, false, msg[:20])
				_ = f.write(0, true, msg[20:])
			} else if i == 1 {
				_ = f.write(1, true, []byte(`{"type":"error","error":{"code":"previous_response_not_found"}}`))
			} else {
				_ = f.write(1, true, completed("r2"))
			}
		}
		errCh <- nil
	})
	defer srv.Close()
	c := &planResponseClient{auth: wsAuth(t), endpoint: srv.URL + "/v1", dialContext: srv.dial}
	ctx := wsContext("chain")
	one := []json.RawMessage{planMessage("user", "one")}
	r, e := wsRequest(c, ctx, one)
	if e != nil || r.connectionReused || r.completion.Usage.PromptCacheHit != 98 {
		t.Fatalf("first: %+v %v", r, e)
	}
	two := append(one, planMessage("user", "two"))
	r, e = wsRequest(c, ctx, two)
	if e != nil || !r.connectionReused || !r.previousUsed {
		t.Fatalf("fallback: %+v %v", r, e)
	}
	if e = <-errCh; e != nil {
		t.Fatal(e)
	}
	if connections.Load() != 1 {
		t.Fatal("connection not reused")
	}
	c.chains["chain"].close()
}
func TestPlanWebSocketLargeMessageAndIsolation(t *testing.T) {
	var connections atomic.Int32
	srv := fakeWSServer(t, func(r *http.Request, f *wsFake) {
		connections.Add(1)
		if _, _, e := f.read(); e != nil {
			return
		}
		data := []byte(`{"type":"response.output_text.delta","delta":"` + strings.Repeat("a", 9<<20) + `"}`)
		_ = f.write(1, true, data)
		_ = f.write(1, true, completed("id"))
	})
	defer srv.Close()
	c := &planResponseClient{auth: wsAuth(t), endpoint: srv.URL + "/v1", dialContext: srv.dial}
	for _, key := range []string{"a", "b"} {
		r, e := wsRequest(c, wsContext(key), []json.RawMessage{planMessage("user", "hi")})
		if e != nil || len(r.completion.Message.Content) != 9<<20 {
			t.Fatalf("large message: %d %v", len(r.completion.Message.Content), e)
		}
		c.chains[key].close()
	}
	if connections.Load() != 2 {
		t.Fatal("chains shared a socket")
	}
}
func TestPlanWebSocketCutStreamRetry(t *testing.T) {
	var n atomic.Int32
	errCh := make(chan error, 2)
	srv := fakeWSServer(t, func(r *http.Request, f *wsFake) {
		turn := n.Add(1)
		_, p, e := f.read()
		if e != nil {
			errCh <- e
			return
		}
		var b map[string]any
		_ = json.Unmarshal(p, &b)
		if b["previous_response_id"] != nil {
			errCh <- errors.New("retry used previous response")
			return
		}
		if turn == 1 {
			_ = f.write(1, true, []byte(`{"type":"response.output_text.delta","delta":"partial"}`))
		} else {
			_ = f.write(1, true, completed("ok"))
		}
		errCh <- nil
	})
	defer srv.Close()
	client := newModelClient(srv.URL+"/v1", "", 1)
	client.plan = &planResponseClient{auth: wsAuth(t), endpoint: srv.URL + "/v1", transport: "websocket", dialContext: srv.dial}
	body := map[string]any{"model": "model", "messages": []Message{{Role: "user", Content: "hi"}}}
	r, e := client.planRequest(wsContext("chain"), body)
	if e != nil || r.RetryCount != 1 || !strings.Contains(strings.Join(r.RetryReasons, ","), "may_double_bill") || n.Load() != 2 {
		t.Fatalf("retry: %+v %v connections=%d", r, e, n.Load())
	}
	for i := 0; i < 2; i++ {
		if e := <-errCh; e != nil {
			t.Fatal(e)
		}
	}
	client.plan.chains["chain"].close()
}
func TestPlanWebSocketLimitLatch(t *testing.T) {
	var n atomic.Int32
	srv := fakeWSServer(t, func(r *http.Request, f *wsFake) {
		n.Add(1)
		_, _, _ = f.read()
		_ = f.write(1, true, []byte(`{"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}}`))
	})
	defer srv.Close()
	c := &planResponseClient{auth: wsAuth(t), endpoint: srv.URL + "/v1", dialContext: srv.dial}
	_, e := wsRequest(c, wsContext("a"), nil)
	if !errors.Is(e, errPlanLimit) {
		t.Fatal(e)
	}
	_, e = wsRequest(c, wsContext("b"), nil)
	if !errors.Is(e, errPlanLimit) || n.Load() != 1 {
		t.Fatalf("latch: %v %d", e, n.Load())
	}
}

func refreshingWSAuth(t *testing.T) (*planAuth, planCredential, *authFake) {
	t.Helper()
	fake := newAuthFake(t)
	a := &planAuth{issuer: fake.issuer, dir: t.TempDir(), client: fake.client}
	cred := planCredential{Issuer: a.issuer, ClientID: "oaiapp_test", AccessToken: "access", RefreshToken: "refresh", Scopes: planScope, Expiry: time.Now().Add(time.Hour)}
	if e := a.save(cred); e != nil {
		t.Fatal(e)
	}
	return a, cred, fake
}

func expectWSInput(t *testing.T, f *wsFake, previous string, want ...string) bool {
	t.Helper()
	op, raw, err := f.read()
	var body struct {
		Previous string `json:"previous_response_id"`
		Input    []struct {
			Content string `json:"content"`
		} `json:"input"`
	}
	if err != nil || op != 1 || json.Unmarshal(raw, &body) != nil {
		t.Error("invalid WebSocket request")
		return false
	}
	if body.Previous != previous || len(body.Input) != len(want) {
		t.Error("unexpected previous response ID or input count")
		return false
	}
	for i, text := range want {
		if body.Input[i].Content != text {
			t.Error("unexpected input content")
			return false
		}
	}
	return true
}

func TestPlanWebSocketRefreshKeepsChain(t *testing.T) {
	a, cred, fake := refreshingWSAuth(t)
	var connections atomic.Int32
	srv := fakeWSServer(t, func(r *http.Request, f *wsFake) {
		if connections.Add(1) == 1 {
			if r.Header.Get("Authorization") != "Bearer "+cred.AccessToken {
				t.Error("first dial did not use the original credential")
			}
			if !expectWSInput(t, f, "", "a") {
				return
			}
			_ = f.write(1, true, completed("first"))
			if expectWSInput(t, f, "first", "b") {
				_ = f.write(1, true, completed("second"))
			}
			return
		}
		if r.Header.Get("Authorization") != "Bearer rotated-access" {
			t.Error("new chain did not dial with the refreshed credential")
		}
		if expectWSInput(t, f, "", "a") {
			_ = f.write(1, true, completed("other"))
		}
	})
	c := &planResponseClient{auth: a, endpoint: srv.URL + "/v1", dialContext: srv.dial}
	ctx, cancel := context.WithTimeout(wsContext("chain"), 10*time.Second)
	defer cancel()
	in := []json.RawMessage{planMessage("user", "a")}
	if _, e := wsRequest(c, ctx, in); e != nil {
		t.Fatal(e)
	}
	defer c.chains["chain"].close()
	cred.Expiry = time.Now().Add(2 * time.Second)
	if e := a.save(cred); e != nil {
		t.Fatal(e)
	}
	time.Sleep(time.Until(cred.Expiry))
	other, stopOther := context.WithTimeout(wsContext("other"), 5*time.Second)
	defer stopOther()
	if _, e := wsRequest(c, other, in); e != nil {
		t.Fatal(e)
	}
	defer c.chains["other"].close()
	r, e := wsRequest(c, ctx, append(in, planMessage("user", "b")))
	if e != nil || !r.connectionReused || !r.previousUsed || connections.Load() != 2 || fake.refreshes.Load() != 1 {
		t.Fatalf("continuation: reused=%t previous=%t connections=%d refreshes=%d error=%v", r.connectionReused, r.previousUsed, connections.Load(), fake.refreshes.Load(), e)
	}
}

func TestPlanWebSocketHandshake401RefreshesOnce(t *testing.T) {
	for _, rejectFresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("reject_fresh_%t", rejectFresh), func(t *testing.T) {
			a, cred, fake := refreshingWSAuth(t)
			srv := fakeWSServer(t, func(_ *http.Request, f *wsFake) {
				if expectWSInput(t, f, "", "a") {
					_ = f.write(1, true, completed("first"))
				}
			})
			var dials atomic.Int32
			srv.reject = func(r *http.Request) bool {
				if dials.Add(1) == 1 {
					if r.Header.Get("Authorization") != "Bearer "+cred.AccessToken {
						t.Error("first dial did not use the original credential")
					}
					return true
				}
				if r.Header.Get("Authorization") != "Bearer rotated-access" {
					t.Error("retry did not use the refreshed credential")
				}
				return rejectFresh
			}
			c := &planResponseClient{auth: a, endpoint: srv.URL + "/v1", dialContext: srv.dial, recovery: newPlanRecovery(1, nil)}
			ctx, cancel := context.WithTimeout(wsContext("chain"), 5*time.Second)
			defer cancel()
			r, e := wsRequest(c, ctx, []json.RawMessage{planMessage("user", "a")})
			defer c.chains["chain"].close()
			if rejectFresh && (r.httpStatus != 401 || e == nil) || !rejectFresh && (r.responseID != "first" || e != nil) || dials.Load() != 2 || fake.refreshes.Load() != 1 {
				t.Fatalf("401 recovery: status=%d dials=%d refreshes=%d error=%v", r.httpStatus, dials.Load(), fake.refreshes.Load(), e)
			}
		})
	}
}

func TestPlanWebSocketAuthCloseReplaysOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reason  string
		rotated bool
		fail    bool
	}{
		{name: "refresh", reason: "authentication failed"},
		{name: "already_rotated", reason: "expired access token", rotated: true},
		{name: "second_auth_close", reason: "unauthorized", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, cred, fake := refreshingWSAuth(t)
			var connections atomic.Int32
			closeAuth := func(f *wsFake) {
				// Policy-violation close with a reason that names authentication.
				p := binary.BigEndian.AppendUint16(nil, 1008)
				_ = f.write(8, true, append(p, tc.reason...))
				op, ack, e := f.read()
				if e != nil || op != 8 || len(ack) != 2 {
					t.Error("expected close acknowledgement containing the status code")
				}
			}
			srv := fakeWSServer(t, func(r *http.Request, f *wsFake) {
				if connections.Add(1) == 1 {
					if r.Header.Get("Authorization") != "Bearer "+cred.AccessToken {
						t.Error("first dial did not use the original credential")
					}
					if !expectWSInput(t, f, "", "a") {
						return
					}
					_ = f.write(1, true, completed("first"))
					if expectWSInput(t, f, "first", "b") {
						closeAuth(f)
					}
					return
				}
				if r.Header.Get("Authorization") != "Bearer rotated-access" {
					t.Error("reconnect did not use the refreshed credential")
				}
				if expectWSInput(t, f, "", "a", "b") {
					if tc.fail {
						closeAuth(f)
					} else {
						_ = f.write(1, true, completed("second"))
					}
				}
			})
			client := newModelClient(srv.URL+"/v1", "", 1)
			client.plan = &planResponseClient{auth: a, endpoint: srv.URL + "/v1", transport: "websocket", dialContext: srv.dial}
			ctx, cancel := context.WithTimeout(wsContext("chain"), 5*time.Second)
			defer cancel()
			messages := []Message{{Role: "user", Content: "a"}}
			body := map[string]any{"model": "model", "messages": messages}
			if _, e := client.planRequest(ctx, body); e != nil {
				t.Fatal(e)
			}
			defer client.plan.chains["chain"].close()
			if tc.rotated {
				if _, e := a.accessToken(ctx, true, cred.AccessToken); e != nil {
					t.Fatal(e)
				}
			}
			body["messages"] = append(messages, Message{Role: "user", Content: "b"})
			r, e := client.planRequest(ctx, body)
			var authErr *planAuthError
			if tc.fail && !errors.As(e, &authErr) || !tc.fail && e != nil {
				t.Fatalf("auth close recovery error: %v", e)
			}
			if r.ConnectionReused || !r.PlanPreviousUsed || len(r.ConnectionIDs) != 2 || r.RetryCount != 0 || connections.Load() != 2 || fake.refreshes.Load() != 1 {
				t.Fatalf("auth close recovery: reused=%t previous=%t attempts=%d retries=%d connections=%d refreshes=%d", r.ConnectionReused, r.PlanPreviousUsed, len(r.ConnectionIDs), r.RetryCount, connections.Load(), fake.refreshes.Load())
			}
			wantCloses := 1
			if tc.fail {
				wantCloses++
			}
			if len(r.PlanDiagnostics) != wantCloses {
				t.Fatalf("auth close diagnostics: got %d, want %d", len(r.PlanDiagnostics), wantCloses)
			}
			for _, d := range r.PlanDiagnostics {
				if d.TerminalEvent != "websocket_auth_close" || d.ErrorMessage != "" {
					t.Error("auth close diagnostic should contain only the fixed event label")
				}
			}
		})
	}
}

func TestPlanWebSocketSuccessfulContinuation(t *testing.T) {
	requests := make(chan string, 2)
	srv := fakeWSServer(t, func(r *http.Request, f *wsFake) {
		for i := 0; i < 2; i++ {
			_, p, e := f.read()
			if e != nil {
				return
			}
			requests <- string(p)
			_ = f.write(1, true, completed("id"))
		}
	})
	c := &planResponseClient{auth: wsAuth(t), endpoint: srv.URL + "/v1", dialContext: srv.dial}
	ctx := wsContext("chain")
	in := []json.RawMessage{planMessage("user", "one")}
	_, e := wsRequest(c, ctx, in)
	if e != nil {
		t.Fatal(e)
	}
	in = append(in, planMessage("user", "two"))
	r, e := wsRequest(c, ctx, in)
	if e != nil || !r.previousUsed || !r.connectionReused {
		t.Fatalf("continuation: %+v %v", r, e)
	}
	<-requests
	var b map[string]any
	_ = json.Unmarshal([]byte(<-requests), &b)
	if b["previous_response_id"] != "id" || len(b["input"].([]any)) != 1 {
		t.Fatal(b)
	}
	c.chains["chain"].close()
}

func TestPlanWebSocketBadHandshake(t *testing.T) {
	a := wsAuth(t)
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			_, _ = http.ReadRequest(bufio.NewReader(server))
			_, _ = io.WriteString(server, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: wrong\r\n\r\n")
		}()
		return client, nil
	}
	c := &planResponseClient{auth: a, endpoint: "http://fake.test/v1", dialContext: dial}
	_, e := wsRequest(c, wsContext("chain"), nil)
	if e == nil || !strings.Contains(e.Error(), "handshake") {
		t.Fatalf("accepted invalid handshake: %v", e)
	}
}

func TestPlanWebSocketOptionalFieldsFallback(t *testing.T) {
	results := make(chan error, 1)
	srv := fakeWSServer(t, func(r *http.Request, f *wsFake) {
		for i := 0; i < 3; i++ {
			_, p, e := f.read()
			if e != nil {
				results <- e
				return
			}
			var b map[string]any
			_ = json.Unmarshal(p, &b)
			if (b["include"] != nil) != (i == 0) || (b["prompt_cache_key"] != nil) != (i < 2) {
				results <- fmt.Errorf("unexpected optional fields: %s", p)
				return
			}
			switch i {
			case 0:
				_ = f.write(1, true, []byte(`{"type":"error","error":{"code":"invalid_request_error","param":"include","message":"unsupported"}}`))
			case 1:
				_ = f.write(1, true, []byte(`{"type":"error","error":{"code":"invalid_request_error","param":"prompt_cache_key","message":"unsupported"}}`))
			default:
				_ = f.write(1, true, completed("ok"))
			}
		}
		results <- nil
	})
	c := &planResponseClient{auth: wsAuth(t), endpoint: srv.URL + "/v1", dialContext: srv.dial}
	r, dropped, e := c.requestWebSocket(wsContext("chain"), "model", "low", "system", nil, nil, nil, nil)
	if e != nil || !dropped || !r.cacheKeyDropped || len(r.diagnostics) != 2 {
		t.Fatalf("fallback: %+v %v %v", r, dropped, e)
	}
	if e = <-results; e != nil {
		t.Fatal(e)
	}
	c.chains["chain"].close()
}
