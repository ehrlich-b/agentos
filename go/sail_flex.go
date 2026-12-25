package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Timings are injectable per client so lifecycle tests need not wait minutes.
type flexTimings struct{ first, subsequent, fast, slow, fastWindow time.Duration }

var defaultFlexTimings = flexTimings{70 * time.Minute, 10 * time.Minute, 2 * time.Second, 10 * time.Second, 30 * time.Second}

type flexAttempt struct {
	QueueToProgressMS   *int64 `json:"queue_to_in_progress_ms,omitempty"`
	SubmitToCompletedMS *int64 `json:"submit_to_completed_ms,omitempty"`
	Polls               int    `json:"poll_count"`
	Cancels             int    `json:"cancel_count"`
}

func addFlexJournal(entry map[string]any, c completion) {
	if len(c.FlexAttempts) > 0 {
		entry["flex_attempts"] = c.FlexAttempts
	}
}

type flexResponse struct {
	ID     string            `json:"id"`
	Status string            `json:"status"`
	Output []json.RawMessage `json:"output"`
	Usage  struct {
		Input        int64 `json:"input_tokens"`
		InputDetails struct {
			Cached int64 `json:"cached_tokens"`
		} `json:"input_tokens_details"`
		Output        int64 `json:"output_tokens"`
		OutputDetails struct {
			Reasoning int64 `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	} `json:"usage"`
}

func (f flexResponse) completion() (completion, error) {
	var c completion
	c.Message.Role = "assistant"
	c.Finish = "stop"
	c.Usage.Prompt = f.Usage.Input
	c.Usage.PromptCacheHit = f.Usage.InputDetails.Cached
	c.Usage.PromptCacheMiss = f.Usage.Input - f.Usage.InputDetails.Cached
	c.Usage.Completion = f.Usage.Output
	c.Usage.Details.Reasoning = f.Usage.OutputDetails.Reasoning
	if c.Usage.PromptCacheHit < 0 || c.Usage.PromptCacheMiss < 0 {
		return c, errors.New("invalid Flex usage")
	}
	for _, raw := range f.Output {
		var item struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return c, errors.New("invalid Flex output item")
		}
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				if part.Type == "output_text" {
					c.Message.Content += part.Text
				}
			}
		case "function_call":
			if item.CallID == "" || item.Name == "" {
				return c, errors.New("invalid Flex function call")
			}
			call := ToolCall{ID: item.CallID, Type: "function"}
			call.Function.Name = item.Name
			call.Function.Arguments = item.Arguments
			c.Message.ToolCalls = append(c.Message.ToolCalls, call)
		}
		c.Message.planItems = append(c.Message.planItems, raw)
	}
	if len(c.Message.ToolCalls) > 0 {
		c.Finish = "tool_calls"
	}
	return c, nil
}

type flexJournalError struct{ error }

func (e flexJournalError) Unwrap() error { return e.error }

// flexHTTP returns the whole response and closes the body before any queue wait.
func (c *modelClient) flexHTTP(ctx context.Context, method, url string, raw []byte, out *completion, try int) (int, http.Header, []byte, error) {
	var body io.Reader
	if len(raw) > 0 {
		body = bytes.NewReader(raw)
	}
	// Bound even a transport or response body that ignores context cancellation.
	ctx = context.WithValue(ctx, timedAttemptKey{}, true)
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return 0, nil, nil, err
	}
	addModelHeaders(req, c.headers)
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Sail-Completion-Window", "flex")
	var traceMu sync.Mutex
	var connectionID string
	var connectionReused bool
	var connectionIDs []string
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		c.mu.Lock()
		c.connections[info.Conn] = true
		c.mu.Unlock()
		traceMu.Lock()
		defer traceMu.Unlock()
		connectionID = info.Conn.LocalAddr().String()
		connectionReused = info.Reused
		for _, id := range connectionIDs {
			if id == connectionID {
				return
			}
		}
		connectionIDs = append(connectionIDs, connectionID)
	}}
	req = req.WithContext(httptrace.WithClientTrace(ctx, trace))
	waited, err := paceHTTPAttempt(ctx)
	if err != nil {
		return 0, nil, nil, err
	}
	observer := httpObserver(ctx, waited)
	id, at := newRunID(), time.Now()
	if observer != nil {
		billable := ""
		if method != http.MethodPost || strings.HasSuffix(url, "/cancel") {
			billable = "nonbillable"
		}
		if err := observer(true, id, try, at, 0, billable, 0, 0, nil); err != nil {
			return 0, nil, nil, flexJournalError{err}
		}
	}
	upload := &uploadReader{r: req.Body}
	if req.Body != nil {
		req.Body = struct {
			io.Reader
			io.Closer
		}{upload, req.Body}
		// Submit is not idempotent. Never let the transport replay it.
		req.GetBody = nil
	}
	finish := func(status int, outcome string, received int64, failure *httpErrorFields) error {
		sent := upload.n.Load()
		out.BytesSent += sent
		out.BytesReceived += received
		if observer != nil {
			return observer(false, id, try, at, status, outcome, sent, received, failure)
		}
		return nil
	}
	out.HTTPStatus = 0
	resp, err := doModelRequest(c.client, req)
	traceMu.Lock()
	if connectionID != "" {
		out.ConnectionID, out.ConnectionReused = connectionID, connectionReused
		for _, id := range connectionIDs {
			found := false
			for _, existing := range out.ConnectionIDs {
				if existing == id {
					found = true
					break
				}
			}
			if !found {
				out.ConnectionIDs = append(out.ConnectionIDs, id)
			}
		}
	}
	traceMu.Unlock()
	if err != nil {
		if journalErr := finish(0, "network", 0, nil); journalErr != nil {
			return 0, nil, nil, flexJournalError{journalErr}
		}
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
	out.HTTPStatus = resp.StatusCode
	outcome := "ok"
	if err != nil || len(data) > 8<<20 {
		outcome = "read_error"
	} else if resp.StatusCode >= 300 {
		outcome = fmt.Sprintf("http_%d", resp.StatusCode)
	}
	if journalErr := finish(resp.StatusCode, outcome, int64(len(data)), modelHTTPError(resp.StatusCode, resp.Header, data)); journalErr != nil {
		return resp.StatusCode, resp.Header, nil, flexJournalError{journalErr}
	}
	if err != nil {
		return resp.StatusCode, resp.Header, nil, err
	}
	if len(data) > 8<<20 {
		return resp.StatusCode, resp.Header, nil, errors.New("Flex response too large")
	}
	return resp.StatusCode, resp.Header, data, nil
}
func flexRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if n, err := strconv.ParseInt(value, 10, 64); err == nil && n >= 0 {
		if n > 86400 {
			n = 86400
		}
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil && time.Until(t) > 0 {
		return time.Until(t)
	}
	return 0
}
func flexWait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func flexDelay(base time.Duration) time.Duration {
	return time.Duration(float64(base) * (0.9 + rand.Float64()*0.2))
}
func flexIDValid(id string) bool { return planSafeMetadata(id) != "" }
func (c *modelClient) flexRequest(ctx context.Context, body any, canRetry ...func() bool) (out completion, err error) {
	started := time.Now()
	out.FirstTokenMS = -1
	defer func() {
		out.TotalMS = time.Since(started).Milliseconds()
		if err != nil && c.key != "" && strings.Contains(err.Error(), c.key) {
			err = errors.New(strings.ReplaceAll(err.Error(), c.key, "[redacted]"))
		}
	}()
	b, ok := body.(map[string]any)
	if !ok {
		return out, errors.New("invalid Flex request")
	}
	messages, _ := b["messages"].([]Message)
	instructions, input := planHistory(messages)
	tools, _ := b["tools"].([]any)
	model, _ := b["model"].(string)
	effort, _ := b["reasoning_effort"].(string)
	if effort == "" {
		effort = "low"
	}
	wire, e := planBody(model, effort, instructions, input, tools, false)
	if e != nil {
		return out, e
	}
	if extra := wireSettingsFrom(ctx); extra != nil {
		applyWireExtras(wire, extra)
		if limit, ok := b["max_tokens"].(int); ok && limit > 0 {
			wire["max_output_tokens"] = limit
		}
	}
	delete(wire, "stream")
	wire["background"] = true
	wire["store"] = true
	wire["metadata"] = map[string]string{"completion_window": "flex"}
	raw, e := json.Marshal(wire)
	if e != nil {
		return out, e
	}
	timing := defaultFlexTimings
	if c.flexTiming != nil {
		timing = *c.flexTiming
	}
	requestNumber, _ := ctx.Value(requestNumberKey{}).(uint64)
	limit := timing.subsequent
	if c.longStart {
		if requestNumber <= 1 {
			limit = timing.first
		} else {
			limit = c.followupTokenTimeout
		}
	}
	// Flex has its own deadline; pausing prevents a lane watchdog from shortening it.
	resume := pauseLaneWatchdog(ctx)
	defer resume()
	maxAttempts := 2
	if c.backendRetries > 0 {
		maxAttempts = c.backendRetries
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			if len(canRetry) > 0 && !canRetry[0]() {
				return out, errBoxBudget
			}
			out.RetryCount++
			out.RetryReasons = append(out.RetryReasons, "submit_retry", "may_double_bill")
			if c.backendRetries > 0 {
				if err := flexWait(ctx, outageDelay(attempt)); err != nil {
					return out, err
				}
			}
		}
		attemptCtx, cancel := context.WithTimeout(ctx, limit)
		stats := flexAttempt{}
		submitted := time.Now()
		id := ""
		timedOut := false
		submitNetworkError := false
		// Submission overloads have not been accepted and may be retried inside the deadline.
		for failures := 0; ; failures++ {
			status, h, data, e := c.flexHTTP(attemptCtx, "POST", c.base+"/responses", raw, &out, attempt+1)
			if e != nil {
				err = e
				var journalErr flexJournalError
				submitNetworkError = !errors.As(e, &journalErr) && attemptCtx.Err() == nil
				break
			}
			if status == 429 || status == 503 || c.backendRetries > 0 && status >= 500 {
				if c.backendRetries > 0 && failures+1 >= c.backendRetries {
					err = fmt.Errorf("%w: Flex submit HTTP status %d", errBackendUnavailable, status)
					break
				}
				d := flexRetryAfter(h.Get("Retry-After"))
				if d == 0 {
					d = flexDelay(timing.fast)
				}
				if err = flexWait(attemptCtx, d); err != nil {
					break
				}
				continue
			}
			if status != http.StatusAccepted {
				err = fmt.Errorf("Flex submit HTTP status %d", status)
				break
			}
			var response flexResponse
			if json.Unmarshal(data, &response) != nil || !flexIDValid(response.ID) {
				err = errors.New("invalid Flex submission response")
				break
			}
			id = response.ID
			if c.backendRetries > 0 {
				// An accepted background response can accrue charges before usage arrives.
				out.Streamed = true
			}
			break
		}
		for id != "" && err == nil {
			delay := timing.fast
			if time.Since(submitted) >= timing.fastWindow {
				delay = timing.slow
			}
			if err = flexWait(attemptCtx, flexDelay(delay)); err != nil {
				break
			}
			for failures := 0; ; failures++ {
				stats.Polls++
				status, h, data, e := c.flexHTTP(attemptCtx, "GET", c.base+"/responses/"+id, nil, &out, attempt+1)
				var journalErr flexJournalError
				if errors.As(e, &journalErr) {
					err = e
					break
				}
				if e != nil || status == 429 || status >= 500 {
					if c.backendRetries > 0 && failures+1 >= c.backendRetries {
						err = fmt.Errorf("%w: Flex poll failed (HTTP %d): %v", errBackendUnavailable, status, e)
						break
					}
					if time.Since(submitted) >= timing.fastWindow {
						delay = timing.slow
					}
					d := flexRetryAfter(h.Get("Retry-After"))
					if d == 0 {
						d = flexDelay(delay)
					}
					if err = flexWait(attemptCtx, d); err != nil {
						break
					}
					continue
				}
				if status != http.StatusOK {
					err = fmt.Errorf("Flex poll HTTP status %d", status)
					break
				}
				var response flexResponse
				if json.Unmarshal(data, &response) != nil {
					err = errors.New("invalid Flex poll response")
					break
				}
				if response.ID != "" && response.ID != id {
					err = errors.New("Flex response ID mismatch")
					break
				}
				switch response.Status {
				case "queued":
				case "in_progress":
					if stats.QueueToProgressMS == nil {
						ms := time.Since(submitted).Milliseconds()
						stats.QueueToProgressMS = &ms
					}
				case "completed":
					ms := time.Since(submitted).Milliseconds()
					stats.SubmitToCompletedMS = &ms
					var parsed completion
					parsed, err = response.completion()
					out.Message = parsed.Message
					if c.key != "" {
						out.Message.Content = strings.ReplaceAll(out.Message.Content, c.key, "[redacted]")
						for i := range out.Message.ToolCalls {
							call := &out.Message.ToolCalls[i]
							call.ID = strings.ReplaceAll(call.ID, c.key, "[redacted]")
							call.Function.Name = strings.ReplaceAll(call.Function.Name, c.key, "[redacted]")
							call.Function.Arguments = strings.ReplaceAll(call.Function.Arguments, c.key, "[redacted]")
						}
						for i, item := range out.Message.planItems {
							var v any
							if json.Unmarshal(item, &v) == nil {
								out.Message.planItems[i], _ = json.Marshal(redactValue(v, c.key))
							}
						}
					}
					out.Usage = parsed.Usage
					out.Finish = parsed.Finish
					id = ""
				case "failed", "cancelled", "incomplete":
					parsed, parseErr := response.completion()
					out.Usage = parsed.Usage
					if parseErr != nil {
						err = parseErr
					} else {
						err = fmt.Errorf("Flex response %s", response.Status)
					}
					id = ""
				default:
					err = errors.New("invalid Flex response status")
				}
				break
			}
		}
		timedOut = err != nil && errors.Is(attemptCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		cancel()
		if id != "" && err != nil {
			stats.Cancels++
			cancelParent, cancelLimit := ctx, 5*time.Second
			if ctx.Err() != nil {
				// Give the remote cancellation a short best-effort grace without
				// letting an uncooperative transport hold up the lane.
				cancelParent, cancelLimit = context.WithoutCancel(ctx), 100*time.Millisecond
			}
			cancelCtx, stop := context.WithTimeout(cancelParent, cancelLimit)
			status := out.HTTPStatus
			_, _, _, _ = c.flexHTTP(cancelCtx, "POST", c.base+"/responses/"+id+"/cancel", nil, &out, attempt+1)
			out.HTTPStatus = status
			stop()
		}
		out.FlexAttempts = append(out.FlexAttempts, stats)
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if timedOut {
			err = errors.New("Flex queue timeout")
		}
		// Once accepted, resubmission could double-bill, even on queue timeout.
		if id == "" && (timedOut || submitNetworkError) && attempt+1 < maxAttempts {
			err = nil
			continue
		}
		return out, err
	}
	return out, err
}
