package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Usage struct {
	deepseekCacheFields bool
	Prompt              int64 `json:"prompt_tokens"`
	PromptCacheHit      int64 `json:"prompt_cache_hit_tokens"`
	PromptCacheMiss     int64 `json:"prompt_cache_miss_tokens"`
	Completion          int64 `json:"completion_tokens"`
	PromptDetails       *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
	Details struct {
		Reasoning int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// Unmarshal preserves DeepSeek's explicit cache counters when both formats appear.
func (u *Usage) UnmarshalJSON(b []byte) error {
	_, err := u.decodeJSON(b)
	return err
}

func (u *Usage) decodeJSON(b []byte) (complete bool, err error) {
	type usageAlias Usage
	var x usageAlias
	if err := json.Unmarshal(b, &x); err != nil {
		return false, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return false, err
	}
	if _, hit := fields["prompt_cache_hit_tokens"]; hit {
		x.PromptDetails = nil
		x.deepseekCacheFields = true
	} else if _, miss := fields["prompt_cache_miss_tokens"]; miss {
		x.PromptDetails = nil
		x.deepseekCacheFields = true
	}
	*u = Usage(x)
	// Both totals must be explicit before a stream can settle below its reservation.
	for _, key := range []string{"prompt_tokens", "completion_tokens"} {
		if value := fields[key]; value == nil || bytes.Equal(value, []byte("null")) {
			return false, nil
		}
	}
	return true, nil
}

// vLLM returns cache hits in prompt_tokens_details; its streaming final usage
// is emitted by runs/ref/vllm/entrypoints/openai/chat_completion/serving.py:887.
func (u *Usage) normalize() {
	if u.PromptDetails != nil {
		u.PromptCacheHit = u.PromptDetails.CachedTokens
		if u.PromptCacheHit < 0 {
			u.PromptCacheHit = 0
		}
		if u.PromptCacheHit > u.Prompt {
			u.PromptCacheHit = u.Prompt
		}
		u.PromptCacheMiss = u.Prompt - u.PromptCacheHit
	} else if !u.deepseekCacheFields && u.PromptCacheHit == 0 && u.PromptCacheMiss == 0 && u.Prompt > 0 {
		u.PromptCacheMiss = u.Prompt
	}
}
func isDeepSeek(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "api.deepseek.com" || strings.HasSuffix(h, ".api.deepseek.com")
}

func (u Usage) Cost(peak bool) float64 {
	factor := 1.0
	if peak {
		factor = 2
	}
	return factor * (float64(u.PromptCacheHit)*0.003 + float64(u.PromptCacheMiss)*0.15 + float64(u.Completion)*0.60) / 1e6
}
func isPeak(t time.Time) bool {
	t = t.UTC()
	if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday {
		return false
	}
	h := t.Hour()
	return h >= 1 && h < 4 || h >= 6 && h < 10
}
func nextPeakChange(t time.Time) time.Time {
	current := isPeak(t)
	n := t.UTC().Truncate(time.Hour).Add(time.Hour)
	for isPeak(n) == current {
		n = n.Add(time.Hour)
	}
	return n
}

type ToolCall struct {
	Index    int    `json:"index,omitempty"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}
type Message struct {
	Role          string     `json:"role"`
	Content       string     `json:"content"`
	Reasoning     string     `json:"reasoning_content"`
	ToolCalls     []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID    string     `json:"tool_call_id,omitempty"`
	planItems     []json.RawMessage
	contextResult contextToolResult
	omitReasoning bool
}

func (m Message) MarshalJSON() ([]byte, error) {
	type wireMessage Message
	if !m.omitReasoning {
		return json.Marshal(wireMessage(m))
	}
	return json.Marshal(struct {
		wireMessage
		Reasoning *string `json:"reasoning_content,omitempty"`
	}{wireMessage: wireMessage(m)})
}

type completion struct {
	usageComplete       bool
	retryUsage          Usage
	retryCost           float64
	FlexAttempts        []flexAttempt `json:"flex_attempts,omitempty"`
	Message             Message
	Usage               Usage
	Finish              string
	Streamed            bool
	PlanIncludeDropped  bool
	PlanCacheKeyDropped bool
	PlanTransport       string
	PlanPreviousUsed    bool
	PlanDiagnostics     []planDiagnostic
	HTTPStatus          int      `json:"http_status"`
	RetryReasons        []string `json:"retry_reasons"`
	RetryCount          int      `json:"retry_count"`
	ConnectionID        string   `json:"connection_id"`
	ConnectionIDs       []string `json:"connection_ids"`
	ConnectionReused    bool     `json:"connection_reused"`
	BytesSent           int64    `json:"bytes_sent"`
	BytesReceived       int64    `json:"bytes_received"`
	FirstTokenMS        int64    `json:"first_token_ms"`
	TotalMS             int64    `json:"total_ms"`
}

func parseSSE(r io.Reader) (completion, error) { return parseSSEWithToken(r, nil) }
func parseSSEWithToken(r io.Reader, token func()) (completion, error) {
	return parseSSEWithBudget(r, token, 0)
}

func parseSSEWithBudget(r io.Reader, token func(), budget int64) (completion, error) {
	var out completion
	out.Message.Role = "assistant"
	calls := map[int]*ToolCall{}
	scanner := modelSSEScanner(r, 8<<20, budget)
	var data []byte
	done := false
	process := func() error {
		if len(data) == 0 {
			return nil
		}
		payload := data[1:]
		data = nil
		if bytes.Equal(payload, []byte("[DONE]")) {
			done = true
			return nil
		}
		var ev struct {
			Choices []struct {
				Delta struct {
					Content       string     `json:"content"`
					Reasoning     string     `json:"reasoning_content"`
					ReasoningVLLM string     `json:"reasoning"`
					ToolCalls     []ToolCall `json:"tool_calls"`
				} `json:"delta"`
				Finish string `json:"finish_reason"`
			} `json:"choices"`
			Usage json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal(payload, &ev); err != nil {
			return fmt.Errorf("invalid SSE: %w", err)
		}
		if ev.Usage != nil && !bytes.Equal(ev.Usage, []byte("null")) {
			var usage Usage
			complete, err := usage.decodeJSON(ev.Usage)
			if err != nil {
				return fmt.Errorf("invalid SSE usage: %w", err)
			}
			usage.normalize()
			out.Usage, out.usageComplete = usage, complete
		}
		for _, c := range ev.Choices {
			out.Message.Content += c.Delta.Content
			reasoning := c.Delta.Reasoning
			if reasoning == "" {
				reasoning = c.Delta.ReasoningVLLM
			}
			out.Message.Reasoning += reasoning
			if c.Delta.Content != "" || reasoning != "" || len(c.Delta.ToolCalls) > 0 {
				if !out.Streamed && token != nil {
					token()
				}
				out.Streamed = true
			}
			if c.Finish != "" {
				out.Finish = c.Finish
			}
			for _, v := range c.Delta.ToolCalls {
				p := calls[v.Index]
				if p == nil {
					p = &ToolCall{Index: v.Index}
					calls[v.Index] = p
				}
				p.ID += v.ID
				p.Type += v.Type
				p.Function.Name += v.Function.Name
				p.Function.Arguments += v.Function.Arguments
			}
		}
		return nil
	}
	for scanner.Scan() {
		line := bytes.TrimSuffix(scanner.Bytes(), []byte("\r"))
		if len(line) == 0 {
			if err := process(); err != nil {
				return out, err
			}
			if done {
				break
			}
			continue
		}
		if field, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			// Keep the first separator so an empty data field still starts an event.
			data = append(append(data, '\n'), bytes.TrimPrefix(field, []byte(" "))...)
		}
	}
	if !done {
		if err := scanner.Err(); err != nil {
			if errors.Is(err, errModelResponseTooLarge) {
				out.Message = Message{Role: "assistant"}
			}
			return out, err
		}
		if err := process(); err != nil {
			return out, err
		}
		if !done {
			return out, errIncompleteSSE
		}
	}
	indices := make([]int, 0, len(calls))
	for i := range calls {
		indices = append(indices, i)
	}
	sort.Ints(indices)
	for _, i := range indices {
		out.Message.ToolCalls = append(out.Message.ToolCalls, *calls[i])
	}
	return out, nil
}

type modelClient struct {
	backendRetries                                             int
	headers                                                    http.Header
	client                                                     *http.Client
	health                                                     *healthTracker
	base, key                                                  string
	mu                                                         sync.Mutex
	connections                                                map[net.Conn]bool
	metrics                                                    *metricsRegistry
	firstTokenTimeout, followupTokenTimeout, streamIdleTimeout time.Duration
	provider, sailTier                                         string
	longStart                                                  bool
	modelRetryMax                                              time.Duration // zero uses the default retry policy
	plan                                                       *planResponseClient
	flexTiming                                                 *flexTimings
	subqPermits                                                *subqPermits
}

func newModelClient(base, key string, limits ...int) *modelClient {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	limit := 1
	if len(limits) > 0 && limits[0] > 0 {
		limit = limits[0]
	}
	tr.MaxConnsPerHost = limit
	tr.MaxIdleConnsPerHost = limit
	tr.MaxIdleConns = limit
	// Request-level timers distinguish long prefill from an idle stream.
	tr.ResponseHeaderTimeout = 0
	if strings.HasPrefix(base, "http://") && isDeepSeek(base) {
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetUnencryptedHTTP2(true)
		tr.MaxConnsPerHost = 1
	}
	return &modelClient{client: &http.Client{Transport: tr}, base: strings.TrimRight(base, "/"), key: key, connections: map[net.Conn]bool{}, firstTokenTimeout: 10 * time.Minute, streamIdleTimeout: 2 * time.Minute}
}
func (c *modelClient) connectionCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.connections)
}

type countReader struct {
	r      io.Reader
	n      int64
	onRead func()
}

func (r *countReader) Read(p []byte) (int, error) {
	n, e := r.r.Read(p)
	r.n += int64(n)
	if n > 0 && r.onRead != nil {
		r.onRead()
	}
	return n, e
}

// uploadReader counts body bytes read by the HTTP transport, including partial uploads.
type uploadReader struct {
	r io.Reader
	n atomic.Int64
}

func (r *uploadReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n.Add(int64(n))
	return n, err
}

type chatRoundTripper func(*http.Request) (*http.Response, error)

func (f chatRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Keep the client's redirect policy and header handling. A new hop reaches the
// transport only after the client has decided to follow and closed the prior body.
func doChatRequest(client *http.Client, req *http.Request, onRedirect func(*http.Request, int64) error) (*http.Response, int, int64, error) {
	local := *client
	transport := local.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	var redirectBody *countReader
	var redirectStatus int
	local.Transport = chatRoundTripper(func(next *http.Request) (*http.Response, error) {
		if next.Response != nil {
			next = next.WithContext(next.Context())
			var received int64
			if redirectBody != nil {
				received = redirectBody.n
			}
			redirectStatus = 0
			if err := onRedirect(next, received); err != nil {
				if next.Body != nil {
					next.Body.Close()
				}
				return nil, err
			}
		}
		// Keep the accounting on the caller's goroutine even for timed attempts.
		resp, err := doHTTP(next, transport.RoundTrip)
		redirectBody = nil
		if err == nil && resp != nil && resp.Body != nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
			redirectStatus = resp.StatusCode
			redirectBody = &countReader{r: resp.Body}
			resp.Body = struct {
				io.Reader
				io.Closer
			}{redirectBody, resp.Body}
		}
		return resp, err
	})
	resp, err := local.Do(req)
	// A rejected or malformed redirect can leave the last response closed or
	// unavailable to the caller. Its status and bytes still describe that hop.
	if err != nil && redirectStatus != 0 {
		return nil, redirectStatus, redirectBody.n, err
	}
	return resp, 0, 0, err
}

var errBoxBudget = errors.New("box budget gate")
var errModelRetryExhausted = errors.New("model transport retry window exhausted")
var errIncompleteSSE = errors.New("incomplete SSE stream")
var errFirstTokenTimeout = errors.New("first-token timeout")

func outageDelay(attempt int) time.Duration {
	if attempt > 6 {
		attempt = 6
	}
	max := time.Duration(1<<uint(attempt-1)) * time.Second
	if max > 30*time.Second {
		max = 30 * time.Second
	}
	return max/2 + time.Duration(rand.Int63n(int64(max/2)+1))
}

type httpAttemptObserver func(start bool, id string, try int, started time.Time, status int, outcome string, sent, received int64, failure *httpErrorFields) error
type httpAttemptContextKey struct{}

func retryAfter(value string, now time.Time) time.Duration {
	return min(parseRetryAfter(value, now), 10*time.Minute)
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	const maxDuration = time.Duration(1<<63 - 1)
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	var d time.Duration
	if n, err := strconv.ParseInt(value, 10, 64); err == nil || (errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(value, "-")) {
		if n <= 0 {
			return 0
		}
		if err != nil || n > int64(maxDuration/time.Second) {
			return maxDuration
		}
		d = time.Duration(n) * time.Second
	} else if t, err := http.ParseTime(value); err == nil {
		d = t.Sub(now)
	}
	if d < 0 {
		return 0
	}
	return d
}
func (c *modelClient) request(ctx context.Context, body any, canRetry ...func() bool) (out completion, err error) {
	if c.provider == "sail" && c.sailTier == "flex" {
		return c.flexRequest(ctx, body, canRetry...)
	}
	if c.plan != nil {
		return c.planRequest(ctx, body, canRetry...)
	}
	started := time.Now()
	out.FirstTokenMS = -1
	defer func() { out.TotalMS = time.Since(started).Milliseconds() }()
	defer func() {
		if err != nil && !errors.Is(err, errModelResponseTooLarge) && c.key != "" && strings.Contains(err.Error(), c.key) {
			err = fmt.Errorf("%s", strings.ReplaceAll(err.Error(), c.key, "[redacted]"))
		}
	}()
	raw, err := json.Marshal(body)
	if err != nil {
		return out, err
	}
	c.metrics.observe("agentos_request_body_bytes", float64(len(raw)))
	var last error
	var outageStart time.Time
	var requestedDelay time.Duration
	var doubleBillPending bool
	bill, _ := ctx.Value(plainBillingKey{}).(*plainBilling)
	var budgetStopped <-chan struct{}
	if bill != nil {
		budgetStopped = bill.run.plainBudget.intake.Done()
		defer bill.releasePending()
	}
	firstTokenTimeout, followup := c.firstTokenWindow(ctx)
	followupTimeoutRetried := false
	admissionContext := func(ctx context.Context) (context.Context, func()) {
		paceCtx, stopPacing := ctx, func() {}
		if (c.provider == "meta" || c.subqPermits != nil) && !outageStart.IsZero() {
			paceCtx, stopPacing = context.WithDeadline(ctx, outageStart.Add(c.modelRetryMax))
		}
		endWait := func() {}
		if bill != nil {
			paceCtx, endWait = bill.run.plainBudget.waitContext(paceCtx)
		}
		return paceCtx, func() {
			endWait()
			stopPacing()
		}
	}
	admissionError := func(ctx context.Context, err error) error {
		if bill != nil && bill.run.plainBudget.intake.Err() != nil {
			return errRunBudget
		}
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%w: %v", errModelRetryExhausted, last)
		}
		return err
	}
	// Hold the current item for transport failures until this window expires.
	// Other error classes retain the default request retry policy.
	retryOutage := func(e error, reason string) (bool, error) {
		if c.backendRetries > 0 {
			last = e
			out.RetryReasons = append(out.RetryReasons, reason)
			return true, nil
		}
		if c.modelRetryMax <= 0 {
			return false, nil
		}
		last = e
		if outageStart.IsZero() {
			outageStart = time.Now()
		}
		if time.Since(outageStart) >= c.modelRetryMax {
			return false, fmt.Errorf("%w: %v", errModelRetryExhausted, e)
		}
		out.RetryReasons = append(out.RetryReasons, reason)
		return true, nil
	}
	recordRetry := func(attempt int) {
		if attempt == 0 {
			return
		}
		out.RetryCount++
		if doubleBillPending {
			out.RetryReasons = append(out.RetryReasons, "may_double_bill")
			doubleBillPending = false
		}
	}
	for attempt := 0; ; attempt++ {
		if c.backendRetries > 0 && attempt >= c.backendRetries {
			return out, fmt.Errorf("%w: %v", errBackendUnavailable, last)
		}
		if attempt > 0 {
			if bill != nil {
				out.Usage, out.Streamed, out.usageComplete = Usage{}, false, false
			}
			if err := chargeModelRetry(ctx, &out); err != nil {
				return out, err
			}
			down := c.health != nil && c.health.status(time.Now()).State == "down"
			var delay time.Duration
			if down || attempt > 4 {
				delay = outageDelay(attempt)
			} else {
				delay = time.Duration(1<<uint(attempt-1)) * time.Second
			}
			if requestedDelay > delay {
				delay = requestedDelay
			}
			requestedDelay = 0
			if !outageStart.IsZero() && delay > time.Until(outageStart.Add(c.modelRetryMax)) {
				delay = time.Until(outageStart.Add(c.modelRetryMax))
			}
			release := func() {}
			if down {
				release = pauseLaneWatchdog(ctx)
			}
			metricLaneState(ctx, "backoff")
			backoffStart := time.Now()
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				c.metrics.add("agentos_backoff_seconds_total", time.Since(backoffStart).Seconds())
				timer.Stop()
				release()
				return out, ctx.Err()
			case <-budgetStopped:
				timer.Stop()
				release()
				return out, errRunBudget
			case <-timer.C:
				metricLaneState(ctx, "waiting_model")
				c.metrics.add("agentos_backoff_seconds_total", time.Since(backoffStart).Seconds())
				release()
			}
		}
		if !outageStart.IsZero() && time.Since(outageStart) >= c.modelRetryMax {
			return out, fmt.Errorf("%w: %v", errModelRetryExhausted, last)
		}
		if attempt > 0 && len(canRetry) > 0 && !canRetry[0]() {
			return out, errBoxBudget
		}
	waitForAdmission:
		paceCtx, endAdmission := admissionContext(ctx)
		releasePermit := func() {}
		var waited time.Duration
		var err error
		if c.subqPermits == nil {
			waited, err = paceHTTPAttempt(paceCtx)
		} else if bill == nil {
			releasePermit, waited, err = c.subqPermits.acquire(paceCtx, nil)
		} else {
			for {
				// Wait for budget before taking a shared slot. If settlement
				// changes what fits, acquire releases the slot before we retry.
				if err = bill.admit(paceCtx, attempt+1, nil); err != nil {
					break
				}
				releasePermit, waited, err = c.subqPermits.acquire(paceCtx, func(pacer *httpPacer) (time.Duration, error) {
					return bill.admitPending(paceCtx, pacer)
				})
				if !errors.Is(err, errPlainReservationChanged) {
					break
				}
			}
		}
		endAdmission()
		if c.subqPermits != nil && err == nil && ctx.Err() != nil {
			releasePermit()
			err = ctx.Err()
		}
		if c.subqPermits == nil {
			recordRetry(attempt)
		}
		if err != nil {
			return out, admissionError(ctx, err)
		}
		attemptCtx, cancel := context.WithCancelCause(ctx)
		resumeFirst := func() {}
		if c.longStart {
			resumeFirst = pauseLaneWatchdog(ctx)
		}
		var resumeOnce sync.Once
		releaseFirst := func() { resumeOnce.Do(resumeFirst) }
		var timerMu sync.Mutex
		streaming := false
		var timer *time.Timer
		firstTokenRemaining := firstTokenTimeout
		var firstTokenDeadline time.Time
		startFirstTokenTimer := func() {
			if firstTokenTimeout > 0 {
				firstTokenDeadline = time.Now().Add(firstTokenRemaining)
				timer = time.AfterFunc(time.Until(firstTokenDeadline), func() { cancel(errFirstTokenTimeout) })
			}
		}
		if bill == nil {
			startFirstTokenTimer()
		}
		stopTimer := func() {
			releaseFirst()
			timerMu.Lock()
			if timer != nil {
				timer.Stop()
			}
			timerMu.Unlock()
			cancel(nil)
		}
		onRead := func() {
			laneProgress(ctx)
			timerMu.Lock()
			defer timerMu.Unlock()
			if streaming && timer != nil {
				timer.Reset(c.streamIdleTimeout)
			}
		}
		onToken := func() {
			releaseFirst()
			out.FirstTokenMS = time.Since(started).Milliseconds()
			timerMu.Lock()
			defer timerMu.Unlock()
			streaming = true
			if timer != nil {
				timer.Stop()
			}
			if c.streamIdleTimeout > 0 {
				timer = time.AfterFunc(c.streamIdleTimeout, func() { cancel(errors.New("stream-idle timeout")) })
			} else {
				timer = nil
			}
		}
		var traceMu sync.Mutex
		var connectionID string
		var connectionIDs []string
		var connectionReused bool
		trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
			c.mu.Lock()
			c.connections[i.Conn] = true
			c.mu.Unlock()
			traceMu.Lock()
			connectionID = i.Conn.LocalAddr().String()
			connectionIDs = append(connectionIDs, connectionID)
			connectionReused = i.Reused
			traceMu.Unlock()
		}}
		req, e := http.NewRequestWithContext(httptrace.WithClientTrace(attemptCtx, trace), "POST", c.base+"/chat/completions", bytes.NewReader(raw))
		if e != nil {
			releasePermit()
			stopTimer()
			return out, e
		}
		addModelHeaders(req, c.headers)
		if c.key != "" {
			req.Header.Set("Authorization", "Bearer "+c.key)
		}
		req.Header.Set("Content-Type", "application/json")
		if c.provider == "sail" {
			req.Header.Set("X-Sail-Completion-Window", c.sailTier)
		}
		var id string
		var httpStart time.Time
		var observer httpAttemptObserver
		var upload *uploadReader
		startHTTP := func(req *http.Request, waited time.Duration) error {
			id, httpStart = newRunID(), time.Now()
			observer = httpObserver(ctx, waited)
			if observer != nil {
				if err := observer(true, id, attempt+1, httpStart, 0, "", 0, 0, nil); err != nil {
					return err
				}
			}
			body := req.Body
			if body == nil {
				body = http.NoBody
			}
			// Wrap even an empty redirect body so net/http cannot replay the
			// request after a wire failure. Retries need their own pacing slot.
			upload = &uploadReader{r: body}
			req.Body = struct {
				io.Reader
				io.Closer
			}{upload, body}
			req.GetBody = nil
			return nil
		}
		if e := startHTTP(req, waited); e != nil {
			releasePermit()
			stopTimer()
			if errors.Is(e, errPlainReservationChanged) {
				// Settlement after permit acquisition can invalidate the
				// reservation. Rejoin admission for this same HTTP try.
				goto waitForAdmission
			}
			return out, e
		}
		if c.subqPermits != nil {
			recordRetry(attempt)
		}
		if bill != nil {
			// Waiting for another call to settle is outside the HTTP timeout.
			startFirstTokenTimer()
		}
		finishHTTP := func(status int, outcome string, received int64, failure *httpErrorFields) error {
			// Publish settlement before queued callers can take this slot.
			defer releasePermit()
			sent := upload.n.Load()
			upload = nil
			out.BytesSent += sent
			var err error
			if observer != nil {
				err = observer(false, id, attempt+1, httpStart, status, outcome, sent, received, failure)
			}
			if bill != nil {
				err = errors.Join(err, bill.settle(status, out))
			}
			return err
		}
		var resp *http.Response
		var redirectStatus int
		var redirectBytes int64
		var redirectErr error
		if c.subqPermits != nil {
			// The shared slot follows the transport even on cancellation.
			// A detached request could still be using it after returning.
			model := modelHTTPClient(c.client)
			resp, e = model.Do(req)
		} else if c.provider == "meta" {
			resp, redirectStatus, redirectBytes, e = doChatRequest(c.client, req, func(next *http.Request, received int64) error {
				status := next.Response.StatusCode
				out.HTTPStatus = status
				out.BytesReceived += received
				if redirectErr = finishHTTP(status, fmt.Sprintf("http_%d", status), received, nil); redirectErr != nil {
					return redirectErr
				}
				// Keep the time spent on earlier hops, including their body
				// drains, and pause the remaining window during admission.
				if timer != nil {
					firstTokenRemaining = time.Until(firstTokenDeadline)
					if !timer.Stop() || firstTokenRemaining <= 0 {
						cancel(errFirstTokenTimeout)
						return context.Cause(attemptCtx)
					}
				}
				paceCtx, endAdmission := admissionContext(next.Context())
				waited, err := paceHTTPAttempt(paceCtx)
				if err == nil {
					err = context.Cause(paceCtx)
				}
				endAdmission()
				if err != nil {
					redirectErr = admissionError(next.Context(), err)
					return redirectErr
				}
				if bill == nil {
					startFirstTokenTimer()
				}
				redirectErr = startHTTP(next, waited)
				if redirectErr == nil && bill != nil {
					startFirstTokenTimer()
				}
				return redirectErr
			})
		} else {
			resp, e = doModelRequest(c.client, req)
		}
		traceMu.Lock()
		out.ConnectionID = connectionID
		out.ConnectionIDs = append(out.ConnectionIDs, connectionIDs...)
		out.ConnectionReused = connectionReused
		traceMu.Unlock()
		if redirectErr != nil {
			stopTimer()
			return out, redirectErr
		}
		if e != nil {
			cause := context.Cause(attemptCtx)
			class := "network"
			if cause != nil {
				class = "timeout"
				if ctx.Err() != nil {
					class = "canceled"
				}
			}
			var journalErr error
			if redirectStatus != 0 {
				out.HTTPStatus = redirectStatus
				out.BytesReceived += redirectBytes
				class = fmt.Sprintf("http_%d", redirectStatus)
			}
			if upload != nil {
				journalErr = finishHTTP(redirectStatus, class, redirectBytes, nil)
			}
			stopTimer()
			if journalErr != nil {
				return out, journalErr
			}
			if cause != nil {
				if ctx.Err() == nil && followup && errors.Is(cause, errFirstTokenTimeout) {
					if followupTimeoutRetried {
						return out, cause
					}
					followupTimeoutRetried = true
					doubleBillPending = true
					out.RetryReasons = append(out.RetryReasons, "timeout")
					continue
				}
				if ctx.Err() == nil {
					doubleBillPending = true
					if retry, retryErr := retryOutage(cause, "timeout"); retry || retryErr != nil {
						if retryErr != nil {
							return out, retryErr
						}
						continue
					}
				}
				if c.health != nil && ctx.Err() == nil {
					c.health.observe(time.Now(), "timeout")
					if attempt < 3 || c.health.status(time.Now()).State == "down" {
						out.RetryReasons = append(out.RetryReasons, "timeout")
						continue
					}
				}
				return out, cause
			}
			if redirectStatus != 0 {
				return out, e
			}
			last = e
			if retry, retryErr := retryOutage(e, "network"); retry || retryErr != nil {
				if retryErr != nil {
					return out, retryErr
				}
				continue
			}
			if c.health != nil {
				c.health.observe(time.Now(), "network error")
			}
			if attempt < 3 || (c.health != nil && c.health.status(time.Now()).State == "down") {
				out.RetryReasons = append(out.RetryReasons, "network")
				continue
			}
			return out, last
		}
		out.HTTPStatus = resp.StatusCode
		reader := &countReader{r: resp.Body, onRead: onRead}
		if resp.StatusCode != http.StatusOK {
			b, diagnosticErr := io.ReadAll(io.LimitReader(reader, 600))
			var failure *httpErrorFields
			if observer != nil && resp.StatusCode >= 400 {
				// Keep the original diagnostic and retry scan, and bound the extra journal read.
				const limit = 64 << 10
				// Cancel the request to unblock the transport's body read if it stalls.
				timer := time.AfterFunc(1500*time.Millisecond, func() { cancel(context.DeadlineExceeded) })
				extra, readErr := io.ReadAll(io.LimitReader(resp.Body, int64(limit-len(b))))
				timer.Stop()
				failure = modelHTTPError(resp.StatusCode, resp.Header, append(bytes.Clone(b), extra...))
				failure.bodyTruncated = diagnosticErr != nil || readErr != nil ||
					resp.ContentLength > int64(failure.bodyBytes) ||
					(failure.bodyBytes == limit && resp.ContentLength < 0)
			}
			resp.Body.Close()
			stopTimer()
			out.BytesReceived += reader.n
			if err := finishHTTP(resp.StatusCode, fmt.Sprintf("http_%d", resp.StatusCode), reader.n, failure); err != nil {
				return out, err
			}
			last = fmt.Errorf("model HTTP status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
			overloaded := resp.StatusCode == 429 || (resp.StatusCode == 503 && (bytes.Contains(b, []byte("service_overloaded")) || bytes.Contains(b, []byte("model_capacity_unavailable"))))
			if overloaded {
				requestedDelay = retryAfter(resp.Header.Get("Retry-After"), time.Now())
			}
			if resp.StatusCode >= 500 {
				doubleBillPending = true
			}
			// The SubQ preset requires an outage window for capacity errors and bad gateways.
			capacityLimited := resp.StatusCode == http.StatusTooManyRequests &&
				(bytes.Contains(b, []byte("model_capacity_unavailable")) ||
					bytes.Contains(b, []byte("rate_limit_exceeded")) ||
					bytes.Contains(b, []byte("model_rejected_request")))
			metaRateLimited := c.provider == "meta" && resp.StatusCode == http.StatusTooManyRequests &&
				bytes.Contains(b, []byte("rate_limit_exceeded"))
			if metaRateLimited {
				requestedDelay = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			}
			if metaRateLimited || c.provider == "subq" && (capacityLimited || resp.StatusCode == http.StatusBadGateway) {
				reason := "http_502"
				if capacityLimited || metaRateLimited {
					reason = "overloaded"
				}
				if retry, retryErr := retryOutage(last, reason); retryErr != nil {
					return out, retryErr
				} else if retry {
					continue
				}
				return out, last
			}
			if overloaded && (attempt < 3 || (c.health != nil && c.health.status(time.Now()).State == "down")) {
				out.RetryReasons = append(out.RetryReasons, "overloaded")
				continue
			}
			if resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504 {
				if retry, retryErr := retryOutage(last, fmt.Sprintf("http_%d", resp.StatusCode)); retry || retryErr != nil {
					if retryErr != nil {
						return out, retryErr
					}
					continue
				}
			}
			if c.health != nil {
				c.health.observe(time.Now(), fmt.Sprintf("HTTP %d", resp.StatusCode))
			}
			if resp.StatusCode == 429 || resp.StatusCode >= 500 {
				if attempt < 3 || (resp.StatusCode >= 500 && c.health != nil && c.health.status(time.Now()).State == "down") {
					out.RetryReasons = append(out.RetryReasons, fmt.Sprintf("http_%d", resp.StatusCode))
					continue
				}
			}
			return out, last
		}
		parsed, e := parseSSEWithBudget(reader, onToken, modelResponseBudget(ctx))
		resp.Body.Close()
		cause := context.Cause(attemptCtx)
		stopTimer()
		out.BytesReceived += reader.n
		out.Message, out.Usage, out.Finish, out.Streamed = parsed.Message, parsed.Usage, parsed.Finish, parsed.Streamed
		out.usageComplete = parsed.usageComplete
		class := "ok"
		if e != nil {
			class = "stream"
		}
		if errors.Is(e, errModelResponseTooLarge) {
			class = modelResponseTooLarge
		} else if cause != nil {
			class = "timeout"
			if ctx.Err() != nil {
				class = "canceled"
			}
		}
		if err := finishHTTP(resp.StatusCode, class, reader.n, nil); err != nil {
			return out, err
		}
		if errors.Is(e, errModelResponseTooLarge) {
			return out, e
		}
		if cause != nil {
			if ctx.Err() == nil && followup && errors.Is(cause, errFirstTokenTimeout) {
				if followupTimeoutRetried {
					return out, cause
				}
				followupTimeoutRetried = true
				doubleBillPending = true
				out.RetryReasons = append(out.RetryReasons, "timeout")
				continue
			}
			if ctx.Err() == nil {
				doubleBillPending = true
				if retry, retryErr := retryOutage(cause, "timeout"); retry || retryErr != nil {
					if retryErr != nil {
						return out, retryErr
					}
					continue
				}
			}
			if c.health != nil && ctx.Err() == nil {
				c.health.observe(time.Now(), "timeout")
				if !parsed.Streamed && (attempt < 3 || c.health.status(time.Now()).State == "down") {
					out.RetryReasons = append(out.RetryReasons, "timeout")
					continue
				}
			}
			return out, cause
		}
		if e == nil {
			if c.health != nil {
				c.health.observe(time.Now(), "")
			}
			return out, nil
		}
		var netErr net.Error
		if errors.Is(e, errIncompleteSSE) || errors.Is(e, io.EOF) || errors.Is(e, io.ErrUnexpectedEOF) || errors.As(e, &netErr) {
			if retry, retryErr := retryOutage(e, "stream"); retry || retryErr != nil {
				if retryErr != nil {
					return out, retryErr
				}
				continue
			}
		}
		if c.health != nil {
			c.health.observe(time.Now(), "stream error")
		}
		if parsed.Streamed {
			return out, e
		}
		last = e
		if attempt < 3 {
			out.RetryReasons = append(out.RetryReasons, "stream")
			continue
		}
		return out, last
	}
}
