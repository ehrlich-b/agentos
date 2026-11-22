package main

import (
	"bufio"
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
	type usageAlias Usage
	var x usageAlias
	if err := json.Unmarshal(b, &x); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return err
	}
	if _, hit := fields["prompt_cache_hit_tokens"]; hit {
		x.PromptDetails = nil
		x.deepseekCacheFields = true
	} else if _, miss := fields["prompt_cache_miss_tokens"]; miss {
		x.PromptDetails = nil
		x.deepseekCacheFields = true
	}
	*u = Usage(x)
	return nil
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
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	Reasoning  string     `json:"reasoning_content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	planItems  []json.RawMessage
}
type completion struct {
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
	var out completion
	out.Message.Role = "assistant"
	calls := map[int]*ToolCall{}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), 8<<20)
	var data []string
	done := false
	process := func() error {
		if len(data) == 0 {
			return nil
		}
		payload := strings.Join(data, "\n")
		data = nil
		if payload == "[DONE]" {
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
			Usage *Usage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return fmt.Errorf("invalid SSE: %w", err)
		}
		if ev.Usage != nil {
			out.Usage = *ev.Usage
			out.Usage.normalize()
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
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if err := process(); err != nil {
				return out, err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := scanner.Err(); err != nil {
		return out, err
	}
	if err := process(); err != nil {
		return out, err
	}
	if !done {
		return out, errIncompleteSSE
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
	modelRetryMax                                              time.Duration // generate only; zero keeps run behavior
	plan                                                       *planResponseClient
	flexTiming                                                 *flexTimings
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

var errBoxBudget = errors.New("box budget gate")
var errModelRetryExhausted = errors.New("model transport retry window exhausted")
var errIncompleteSSE = errors.New("incomplete SSE stream")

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

type httpAttemptObserver func(start bool, id string, try int, started time.Time, status int, outcome string, sent, received int64) error
type httpAttemptContextKey struct{}

func retryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	var d time.Duration
	if n, err := strconv.ParseInt(value, 10, 64); err == nil || (errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(value, "-")) {
		if n <= 0 {
			return 0
		}
		if n >= 600 {
			return 10 * time.Minute
		}
		d = time.Duration(n) * time.Second
	} else if t, err := http.ParseTime(value); err == nil {
		d = t.Sub(now)
	}
	if d < 0 {
		return 0
	}
	if d > 10*time.Minute {
		return 10 * time.Minute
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
		if err != nil && c.key != "" && strings.Contains(err.Error(), c.key) {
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
	firstTokenTimeout, followup := c.firstTokenWindow(ctx)
	followupTimeoutRetried := false
	// Generation holds the current item for transport failures until this window
	// expires. Other error classes retain the existing request retry policy.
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
	for attempt := 0; ; attempt++ {
		if c.backendRetries > 0 && attempt >= c.backendRetries {
			return out, fmt.Errorf("%w: %v", errBackendUnavailable, last)
		}
		if attempt > 0 {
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
		if attempt > 0 {
			out.RetryCount++
			if doubleBillPending {
				out.RetryReasons = append(out.RetryReasons, "may_double_bill")
				doubleBillPending = false
			}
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
		if firstTokenTimeout > 0 {
			timer = time.AfterFunc(firstTokenTimeout, func() { cancel(errors.New("first-token timeout")) })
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
		id, httpStart := newRunID(), time.Now()
		observer, _ := ctx.Value(httpAttemptContextKey{}).(httpAttemptObserver)
		if observer != nil {
			if e := observer(true, id, attempt+1, httpStart, 0, "", 0, 0); e != nil {
				stopTimer()
				return out, e
			}
		}
		upload := &uploadReader{r: req.Body}
		req.Body = struct {
			io.Reader
			io.Closer
		}{upload, req.Body}
		req.GetBody = nil
		finishHTTP := func(status int, outcome string, received int64) error {
			sent := upload.n.Load()
			out.BytesSent += sent
			if observer != nil {
				return observer(false, id, attempt+1, httpStart, status, outcome, sent, received)
			}
			return nil
		}
		resp, e := doRequest(c.client, req)
		traceMu.Lock()
		out.ConnectionID = connectionID
		out.ConnectionIDs = append(out.ConnectionIDs, connectionIDs...)
		out.ConnectionReused = connectionReused
		traceMu.Unlock()
		if e != nil {
			cause := context.Cause(attemptCtx)
			class := "network"
			if cause != nil {
				class = "timeout"
				if ctx.Err() != nil {
					class = "canceled"
				}
			}
			journalErr := finishHTTP(0, class, 0)
			stopTimer()
			if journalErr != nil {
				return out, journalErr
			}
			if cause != nil {
				if ctx.Err() == nil && followup && cause.Error() == "first-token timeout" {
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
			b, _ := io.ReadAll(io.LimitReader(reader, 600))
			resp.Body.Close()
			stopTimer()
			out.BytesReceived += reader.n
			if err := finishHTTP(resp.StatusCode, fmt.Sprintf("http_%d", resp.StatusCode), reader.n); err != nil {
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
		parsed, e := parseSSEWithToken(reader, onToken)
		resp.Body.Close()
		cause := context.Cause(attemptCtx)
		stopTimer()
		out.BytesReceived += reader.n
		out.Message, out.Usage, out.Finish, out.Streamed = parsed.Message, parsed.Usage, parsed.Finish, parsed.Streamed
		class := "ok"
		if e != nil {
			class = "stream"
		}
		if cause != nil {
			class = "timeout"
			if ctx.Err() != nil {
				class = "canceled"
			}
		}
		if err := finishHTTP(resp.StatusCode, class, reader.n); err != nil {
			return out, err
		}
		if cause != nil {
			if ctx.Err() == nil && followup && cause.Error() == "first-token timeout" {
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
