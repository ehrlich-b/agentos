package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const planWSMax = 64 << 20
const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

var errPlanWSAuthClose = errors.New("Responses WebSocket closed for authentication")

type planSocket struct {
	mu                    sync.Mutex
	conn                  net.Conn
	reader                *bufio.Reader
	token, id, responseID string
	prefix                []json.RawMessage
	sent, received        int64
}

func (r *runState) closePlanChain(lane int, task string, attempt int) {
	if r.client == nil || r.client.plan == nil {
		return
	}
	ctx := r.planChainContext(context.Background(), lane, task, attempt)
	r.closePlanContext(ctx)
}

func (r *runState) closePlanContext(ctx context.Context) {
	_, client := r.modelBackend(ctx)
	if client == nil || client.plan == nil {
		return
	}
	key, _ := ctx.Value(planCacheContextKey{}).(string)
	c := client.plan
	c.mu.Lock()
	s := c.chains[key]
	delete(c.chains, key)
	c.mu.Unlock()
	if s != nil {
		s.mu.Lock()
		s.close()
		s.mu.Unlock()
	}
}
func (s *planSocket) close() {
	if s.conn != nil {
		_ = s.conn.Close()
	}
	s.conn = nil
	s.reader = nil
	s.responseID = ""
	s.prefix = nil
	s.token = ""
}
func headerToken(v, t string) bool {
	for _, x := range strings.Split(v, ",") {
		if strings.EqualFold(strings.TrimSpace(x), t) {
			return true
		}
	}
	return false
}
func (s *planSocket) dial(ctx context.Context, endpoint, token string, dial func(context.Context, string, string) (net.Conn, error), tlsConfig *tls.Config, headers ...http.Header) (int, error) {
	u, e := url.Parse(strings.TrimRight(endpoint, "/") + "/responses")
	if e != nil || u.User != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return 0, errors.New("invalid Responses endpoint")
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	conn, e := dial(ctx, "tcp", net.JoinHostPort(host, port))
	if e != nil {
		return 0, errors.New("Responses endpoint unavailable")
	}
	rawConn := conn
	stop := context.AfterFunc(ctx, func() { _ = rawConn.Close() })
	defer stop()
	fail := func(code int, err error) (int, error) { _ = conn.Close(); return code, err }
	if u.Scheme == "https" {
		if tlsConfig == nil {
			tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		} else {
			tlsConfig = tlsConfig.Clone()
		}
		if tlsConfig.ServerName == "" {
			tlsConfig.ServerName = host
		}
		// The WebSocket upgrade is HTTP/1.1 even when the HTTP transport enables HTTP/2.
		tlsConfig.NextProtos = []string{"http/1.1"}
		tc := tls.Client(conn, tlsConfig)
		if e = tc.HandshakeContext(ctx); e != nil {
			return fail(0, errors.New("Responses TLS handshake failed"))
		}
		conn = tc
	}
	var nonce [16]byte
	if _, e = rand.Read(nonce[:]); e != nil {
		return fail(0, e)
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])
	req := &http.Request{Method: "GET", URL: u, Host: u.Host, Header: http.Header{}}
	if len(headers) > 0 {
		addModelHeaders(req, headers[0])
	}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-Websocket-Version", "13")
	req.Header.Set("Sec-Websocket-Key", key)
	req.Header.Set("Authorization", "Bearer "+token)
	if e = req.Write(conn); e != nil {
		return fail(0, errors.New("Responses handshake failed"))
	}
	br := bufio.NewReader(conn)
	resp, e := http.ReadResponse(br, req)
	if e != nil {
		return fail(0, errors.New("Responses handshake failed"))
	}
	if resp.StatusCode != 101 {
		// Read enough to redact a token crossing the 300-byte diagnostic boundary.
		limit := 65536
		if len(token) > limit-300 {
			limit = 300 + len(token)
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, int64(limit)))
		_ = conn.Close()
		_ = resp.Body.Close()
		raw := string(data)
		lower := strings.ToLower(raw)
		credit := strings.Contains(lower, "insufficient_quota") || strings.Contains(lower, "credit") || strings.Contains(lower, "billing") || strings.Contains(lower, "subscription_sharing_usage_")
		raw = strings.ReplaceAll(raw, token, "[redacted]")

		headers := http.Header{}
		for k, values := range resp.Header {
			name := strings.ToLower(k)
			if (strings.Contains(name, "ratelimit") || strings.Contains(name, "rate-limit")) || name == "retry-after" || name == "x-request-id" || name == "cf-ray" || strings.HasPrefix(name, "openai-") {
				for _, v := range values {
					headers.Add(k, strings.ReplaceAll(v, token, "[redacted]"))
				}
			}
		}
		return fail(resp.StatusCode, &planHandshakeError{failure: modelHTTPError(resp.StatusCode, resp.Header, data), planHTTPError: &planHTTPError{resp.StatusCode, "WebSocket handshake rejected"}, headers: headers, body: raw, retryAfter: planRetryAfter(resp.Header.Get("Retry-After"), time.Now()), credit: credit})
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") || !headerToken(resp.Header.Get("Connection"), "upgrade") || resp.Header.Get("Sec-Websocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) {
		return fail(0, errors.New("invalid Responses WebSocket handshake"))
	}
	s.conn = conn
	s.reader = br
	s.token = token
	s.id = conn.LocalAddr().String()
	return 101, nil
}
func (s *planSocket) writeFrame(op byte, p []byte) error {
	if len(p) > planWSMax {
		return errors.New("WebSocket message too large")
	}
	var h [14]byte
	h[0] = 0x80 | op
	n := 2
	switch {
	case len(p) < 126:
		h[1] = 0x80 | byte(len(p))
	case len(p) <= 65535:
		h[1] = 0x80 | 126
		binary.BigEndian.PutUint16(h[2:4], uint16(len(p)))
		n = 4
	default:
		h[1] = 0x80 | 127
		binary.BigEndian.PutUint64(h[2:10], uint64(len(p)))
		n = 10
	}
	if _, e := rand.Read(h[n : n+4]); e != nil {
		return e
	}
	mask := h[n : n+4]
	n += 4
	frame := make([]byte, n+len(p))
	copy(frame, h[:n])
	for i, b := range p {
		frame[n+i] = b ^ mask[i%4]
	}
	for len(frame) > 0 {
		k, e := s.conn.Write(frame)
		s.sent += int64(k)
		if e != nil {
			return e
		}
		if k == 0 {
			return io.ErrUnexpectedEOF
		}
		frame = frame[k:]
	}
	return nil
}

type planWSProgressReader struct {
	r      io.Reader
	onRead func()
}

func (r planWSProgressReader) Read(p []byte) (int, error) {
	n, e := r.r.Read(p)
	if n > 0 && r.onRead != nil {
		r.onRead()
	}
	return n, e
}
func (s *planSocket) readMessage(onRead func(), limit int64) ([]byte, error) {
	var msg []byte
	fragmented := false
	for {
		var h [2]byte
		if _, e := io.ReadFull(s.reader, h[:]); e != nil {
			return nil, e
		}
		s.received += 2
		fin := h[0]&128 != 0
		op := h[0] & 15
		if h[0]&0x70 != 0 || h[1]&128 != 0 {
			return nil, errors.New("invalid WebSocket frame")
		}
		size := uint64(h[1] & 127)
		if size == 126 {
			var b [2]byte
			if _, e := io.ReadFull(s.reader, b[:]); e != nil {
				return nil, e
			}
			s.received += 2
			size = uint64(binary.BigEndian.Uint16(b[:]))
			if size < 126 {
				return nil, errors.New("invalid WebSocket length")
			}
		} else if size == 127 {
			var b [8]byte
			if _, e := io.ReadFull(s.reader, b[:]); e != nil {
				return nil, e
			}
			s.received += 8
			size = binary.BigEndian.Uint64(b[:])
			if size < 65536 {
				return nil, errors.New("invalid WebSocket length")
			}
		}
		if size > planWSMax || size+uint64(len(msg)) > planWSMax || (op >= 8 && (!fin || size > 125)) {
			return nil, errors.New("invalid WebSocket size")
		}
		if op == 1 || op == 0 {
			remaining := limit - int64(len(msg))
			if remaining < 0 || size > uint64(remaining) {
				return nil, errModelResponseTooLarge
			}
		}
		p := make([]byte, int(size))
		n, e := io.ReadFull(planWSProgressReader{r: s.reader, onRead: onRead}, p)
		s.received += int64(n)
		if e != nil {
			return nil, e
		}
		switch op {
		case 8:
			_ = s.writeFrame(8, p[:min(len(p), 2)])
			if planWSAuthClose(p) {
				return nil, errPlanWSAuthClose
			}
			return nil, io.EOF
		case 9:
			if e = s.writeFrame(10, p); e != nil {
				return nil, e
			}
			continue
		case 10:
			continue
		case 1:
			if fragmented {
				return nil, errors.New("unexpected text frame")
			}
			fragmented = !fin
			msg = p
		case 0:
			if !fragmented {
				return nil, errors.New("unexpected continuation")
			}
			msg = append(msg, p...)
			if fin {
				fragmented = false
			}
		default:
			return nil, errors.New("unsupported WebSocket frame")
		}
		if fin {
			if !utf8.Valid(msg) {
				return nil, errors.New("invalid WebSocket text")
			}
			return msg, nil
		}
	}
}

func planWSAuthClose(p []byte) bool {
	if len(p) < 2 {
		return false
	}
	if binary.BigEndian.Uint16(p[:2]) == 4401 {
		return true
	}
	words := strings.FieldsFunc(strings.ToLower(string(p[2:])), func(r rune) bool {
		return r < 'a' || r > 'z'
	})
	for _, word := range words {
		switch word {
		case "auth", "authentication", "authorization", "unauthenticated", "unauthorized", "credentials":
			return true
		}
	}
	reason := " " + strings.Join(words, " ") + " "
	for _, phrase := range []string{"access token", "token expired", "expired token", "invalid token", "token invalid", "invalid api key"} {
		if strings.Contains(reason, " "+phrase+" ") {
			return true
		}
	}
	return false
}

const planWSSSEPrefix = "data: "
const planWSSSESuffix = "\n\n"

type planWSReader struct {
	s         *planSocket
	onRead    func()
	buf       net.Buffers
	remaining int64
	terminal  bool
	authClose bool
}

func (r *planWSReader) Read(p []byte) (int, error) {
	if len(r.buf) == 0 {
		if r.terminal {
			return 0, io.EOF
		}
		// Account for the synthetic SSE framing before reading a message payload.
		const framingBytes = int64(len(planWSSSEPrefix) + len(planWSSSESuffix))
		msg, e := r.s.readMessage(r.onRead, r.remaining-framingBytes)
		if e != nil {
			r.authClose = errors.Is(e, errPlanWSAuthClose)
			return 0, e
		}
		var ev struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(msg, &ev) != nil {
			return 0, errors.New("invalid WebSocket event")
		}
		r.terminal = ev.Type == "response.completed" || ev.Type == "response.incomplete" || ev.Type == "response.failed" || ev.Type == "error"
		r.remaining -= int64(len(msg)) + framingBytes
		r.buf = net.Buffers{[]byte(planWSSSEPrefix), msg, []byte(planWSSSESuffix)}
	}
	n, _ := r.buf.Read(p)
	return n, nil
}
func planPrefixEqual(a, b []json.RawMessage) bool {
	if len(a) > len(b) {
		return false
	}
	for i := range a {
		var x, y any
		if json.Unmarshal(a[i], &x) != nil || json.Unmarshal(b[i], &y) != nil {
			return false
		}
		xx, _ := json.Marshal(x)
		yy, _ := json.Marshal(y)
		if !bytes.Equal(xx, yy) {
			return false
		}
	}
	return true
}
func (c *planResponseClient) requestWebSocket(ctx context.Context, model, effort, instructions string, input []json.RawMessage, tools []any, onToken, onRead func()) (out planResponse, dropped bool, err error) {
	key, _ := ctx.Value(planCacheContextKey{}).(string)
	c.mu.Lock()
	if c.limited {
		c.mu.Unlock()
		return out, false, errPlanLimit
	}
	if c.chains == nil {
		c.chains = map[string]*planSocket{}
	}
	s := c.chains[key]
	if s == nil {
		s = &planSocket{}
		if key != "" {
			c.chains[key] = s
		}
	}
	c.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == "" {
		defer s.close()
	}
	refreshed, fallback := false, false
	handshakes := 0
	var refreshFrom string
	retries, retryLimit := 0, 4
	if c.backendRetries > 0 {
		retryLimit = c.backendRetries - 1
	}
	backing := false
	exhausted := false
	defer func() {
		if backing {
			c.recovery.finish(false, exhausted)
		}
	}()
	var prior planResponse
	hadPrior := false
	for {
		if c.isLimited() {
			return out, dropped, errPlanLimit
		}
		reused := s.conn != nil
		if !reused {
			// An upgraded connection keeps its handshake credentials until it closes.
			token, e := c.auth.accessToken(ctx, refreshFrom != "", refreshFrom)
			if e != nil {
				return out, dropped, &planAuthError{e}
			}
			refreshFrom = ""
			dial := c.dialContext
			var tlsConfig *tls.Config
			if c.modelHTTP != nil {
				if tr, ok := c.modelHTTP.Transport.(*http.Transport); ok {
					if dial == nil {
						dial = tr.DialContext
					}
					tlsConfig = tr.TLSClientConfig
				}
			}
			waited, err := paceHTTPAttempt(ctx)
			if err != nil {
				return out, dropped, err
			}
			var upgradeObserver httpAttemptObserver
			if ctx.Value(httpPacerKey{}) != nil {
				upgradeObserver = httpObserver(ctx, waited)
			}
			handshakes++
			id, started := newRunID(), time.Now()
			if upgradeObserver != nil {
				if err := upgradeObserver(true, id, handshakes, started, 0, "nonbillable", 0, 0, nil); err != nil {
					return out, dropped, err
				}
			}
			status, e := s.dial(ctx, c.endpoint, token, dial, tlsConfig, c.headers)
			if upgradeObserver != nil {
				outcome := "ok"
				if e != nil {
					outcome = "handshake_error"
				}
				var failure *httpErrorFields
				if handshake, ok := e.(*planHandshakeError); ok {
					failure = handshake.failure
				}
				if err := upgradeObserver(false, id, handshakes, started, status, outcome, 0, 0, failure); err != nil {
					s.close()
					return out, dropped, err
				}
			}
			if e != nil {
				var handshake *planHandshakeError
				if errors.As(e, &handshake) {
					handshake.body = c.auth.redactHandshakeBody(handshake.body)
					for k, vs := range handshake.headers {
						for i, v := range vs {
							handshake.headers[k][i] = c.auth.redact(v).(string)
						}
					}
					c.recovery.reject(ctx, handshake)
					if !handshake.credit && (status == 403 || status == 429 || status >= 500 && status <= 599) {
						if !backing {
							c.recovery.begin(ctx)
							backing = true
						}
						if retries == retryLimit {
							exhausted = true
							c.recovery.fallback()
							result, dropped, err := c.request(ctx, model, effort, instructions, input, tools, onToken, onRead)
							result.httpFallback = true
							return result, dropped, err
						}
						delay := planHandshakeDelay(retries, handshake.retryAfter)
						if c.wsDelay != nil {
							delay = c.wsDelay(retries, handshake.retryAfter)
						}
						retries++
						if err := c.waitHandshake(ctx, delay); err != nil {
							return out, dropped, err
						}
						continue
					}
				}
				if status == 401 && !refreshed {
					refreshFrom = token
					refreshed = true
					continue
				}
				out.httpStatus = status
				return out, dropped, e
			}
			if backing {
				c.recovery.finish(true, false)
				backing = false
			} else {
				c.recovery.connected()
			}
		}
		activeConn := s.conn
		stop := context.AfterFunc(ctx, func() { _ = activeConn.Close() })
		c.mu.Lock()
		omit, omitCache := c.omitInclude, c.omitCacheKey
		c.mu.Unlock()
		body, e := planBody(model, effort, instructions, input, tools, !omit)
		if e != nil {
			stop()
			return out, dropped, e
		}
		if spec := wireSettingsFrom(ctx); spec != nil {
			applyWireExtras(body, spec)
		}
		delete(body, "stream")
		body["type"] = "response.create"
		if key != "" && !omitCache {
			body["prompt_cache_key"] = key
		}
		previous := s.responseID != "" && planPrefixEqual(s.prefix, input) && !fallback
		if previous {
			body["previous_response_id"] = s.responseID
			body["input"] = input[len(s.prefix):]
		}
		raw, e := json.Marshal(body)
		if e != nil {
			stop()
			return out, dropped, e
		}
		observer := httpObserver(ctx, 0)
		id, started := newRunID(), time.Now()
		if observer != nil {
			if e = observer(true, id, 1, started, 0, "", 0, 0, nil); e != nil {
				stop()
				s.close()
				return out, dropped, e
			}
		}
		beforeSent, beforeReceived := s.sent, s.received
		e = s.writeFrame(1, raw)
		var result planResponse
		budget := resolveModelResponseBudget(modelResponseBudget(ctx))
		reader := planWSReader{s: s, onRead: onRead, remaining: budget}
		if e == nil {
			result, e = parsePlanSSEWithBudget(&reader, onToken, budget)
			if reader.authClose {
				// The SSE parser reports WebSocket read errors as incomplete streams.
				result.diagnostics[len(result.diagnostics)-1].TerminalEvent = "websocket_auth_close"
				e = &planAuthError{errPlanWSAuthClose}
			}
		} else {
			e = errIncompleteSSE
		}
		stop()
		result.httpStatus = 200
		result.previousUsed = previous
		result.connectionReused = reused
		result.connectionID = s.id
		result.connectionIDs = []string{s.id}
		result.bytesSent = s.sent - beforeSent
		result.bytesReceived = s.received - beforeReceived
		if observer != nil {
			outcome := "ok"
			if e != nil {
				outcome = "stream"
			}
			if errors.Is(e, errModelResponseTooLarge) {
				outcome = modelResponseTooLarge
			}
			if oe := observer(false, id, 1, started, 200, outcome, result.bytesSent, result.bytesReceived, nil); oe != nil {
				s.close()
				return result, dropped, oe
			}
		}
		for i := range result.diagnostics {
			d := &result.diagnostics[i]
			d.ErrorMessage = truncatePlanMessage(c.auth.redact(d.ErrorMessage).(string))
			d.ErrorCode = c.auth.redact(d.ErrorCode).(string)
			d.IncompleteReason = c.auth.redact(d.IncompleteReason).(string)
		}
		planDebugEvents(result.eventTypes, result.diagnostics)
		var se *planStreamError
		retry := false
		if reader.authClose && !refreshed {
			refreshFrom = s.token
			refreshed = true
			s.close()
			retry = true
		} else if previous && errors.As(e, &se) && se.code == "previous_response_not_found" && !fallback {
			fallback = true
			s.responseID = ""
			s.prefix = nil
			retry = true
		} else if errors.As(e, &se) && len(result.diagnostics) > 0 {
			d := result.diagnostics[len(result.diagnostics)-1]
			message := strings.ToLower(d.ErrorMessage)
			if !omit && (d.ErrorParam == "include" || strings.Contains(message, "include")) {
				c.mu.Lock()
				c.omitInclude = true
				c.mu.Unlock()
				dropped = true
				retry = true
			} else if !omitCache && (d.ErrorParam == "prompt_cache_key" || strings.Contains(message, "prompt_cache_key")) {
				c.mu.Lock()
				c.omitCacheKey = true
				c.mu.Unlock()
				result.cacheKeyDropped = true
				retry = true
			}
		}
		if hadPrior {
			result.previousUsed = result.previousUsed || prior.previousUsed
			result.connectionReused = prior.connectionReused && result.connectionReused
			result.bytesSent += prior.bytesSent
			result.bytesReceived += prior.bytesReceived
			result.connectionIDs = append(prior.connectionIDs, result.connectionIDs...)
			result.diagnostics = append(prior.diagnostics, result.diagnostics...)
			result.cacheKeyDropped = result.cacheKeyDropped || prior.cacheKeyDropped
		}
		if retry {
			prior = result
			hadPrior = true
			continue
		}
		if errors.Is(e, errPlanLimit) {
			c.mu.Lock()
			c.limited = true
			c.mu.Unlock()
		}
		if e != nil {
			s.close()
			return result, dropped, e
		}
		s.responseID = result.responseID
		if result.completion.Finish != "stop" || c.auth.redact(result.responseID).(string) != result.responseID {
			s.responseID = ""
		}
		s.prefix = append([]json.RawMessage(nil), input...)
		hasMessage := false
		calls := map[string]bool{}
		for _, raw := range result.history {
			var item struct {
				Type   string `json:"type"`
				CallID string `json:"call_id"`
			}
			_ = json.Unmarshal(raw, &item)
			if item.Type == "message" {
				hasMessage = true
			}
			if item.Type == "function_call" {
				calls[c.auth.redact(item.CallID).(string)] = true
			}
			var v any
			if json.Unmarshal(raw, &v) == nil {
				clean, _ := json.Marshal(c.auth.redact(v))
				s.prefix = append(s.prefix, clean)
			}
		}
		if !hasMessage && result.completion.Message.Content != "" {
			s.prefix = append(s.prefix, planMessage("assistant", c.auth.redact(result.completion.Message.Content).(string)))
		}
		for _, call := range result.completion.Message.ToolCalls {
			id := c.auth.redact(call.ID).(string)
			if !calls[id] {
				v, _ := json.Marshal(map[string]any{"type": "function_call", "call_id": id, "name": c.auth.redact(call.Function.Name), "arguments": c.auth.redact(call.Function.Arguments)})
				s.prefix = append(s.prefix, v)
			}
		}
		return result, dropped, nil
	}
}
