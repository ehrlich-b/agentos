package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type planCacheContextKey struct{}

func (r *runState) planChainContext(ctx context.Context, lane int, task string, attempt int) context.Context {
	b, _ := json.Marshal([]any{r.runID, lane, task, attempt})
	sum := sha256.Sum256(b)
	return context.WithValue(ctx, planCacheContextKey{}, hex.EncodeToString(sum[:]))
}
func (r *runState) addPlanJournal(entry map[string]any, comp completion, lane int, task string, turn int) {
	entry["api_equivalent_usd"] = entry["cost"]
	entry["transport"] = comp.PlanTransport
	if comp.PlanTransport == "websocket" {
		entry["socket_reuse"] = map[bool]string{true: "reused", false: "new"}[comp.ConnectionReused]
	}
	entry["previous_response_id_used"] = comp.PlanPreviousUsed
	if len(comp.PlanDiagnostics) > 0 {
		diagnostics := slices.Clone(comp.PlanDiagnostics)
		for i := range diagnostics {
			if diagnostics[i].TerminalEvent == "http_error" {
				diagnostics[i].ErrorMessage = ""
				diagnostics[i].ErrorCode = ""
			}
		}
		entry["responses_failures"] = diagnostics
	}
	if comp.PlanIncludeDropped {
		_ = r.log(map[string]any{"event": "plan_include_dropped", "lane": lane, "task": task, "turn": turn})
	}
	if comp.PlanCacheKeyDropped {
		_ = r.log(map[string]any{"event": "plan_prompt_cache_key_dropped", "lane": lane, "task": task, "turn": turn})
	}
}

func (c *modelClient) configurePlan(o runOptions) error {
	if o.provider != "openai-plan" {
		return nil
	}
	a, err := newPlanAuth()
	if err != nil {
		return err
	}
	if o.modelHTTP != nil {
		a.client = o.modelHTTP
	} else {
		a.client = &http.Client{Transport: c.client.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") }}
	}
	if _, err := a.load(); err != nil {
		return errors.New("cannot read plan credentials; run agentos login openai")
	}
	transport := o.planTransport
	if transport == "" {
		transport = "websocket"
	}
	modelHTTP := c.client
	if o.modelHTTP != nil {
		modelHTTP = o.modelHTTP
	}
	c.plan = &planResponseClient{auth: a, endpoint: o.baseURL, transport: transport, modelHTTP: modelHTTP, headers: c.headers, backendRetries: c.backendRetries, wsSleep: o.planWSSleep, wsDelay: o.planWSDelay}
	return nil
}

func (c *planResponseClient) isLimited() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.limited }

func planHistory(messages []Message) (string, []json.RawMessage) {
	var instructions string
	input := []json.RawMessage{}
	for _, m := range messages {
		switch m.Role {
		case "system":
			if instructions != "" {
				instructions += "\n"
			}
			instructions += m.Content
		case "tool":
			input = append(input, planToolOutput(m.ToolCallID, m.Content))
		case "assistant":
			if len(m.planItems) > 0 {
				input = append(input, m.planItems...)
				continue
			}
			if m.Content != "" {
				input = append(input, planMessage("assistant", m.Content))
			}
			for _, call := range m.ToolCalls {
				b, _ := json.Marshal(map[string]any{"type": "function_call", "call_id": call.ID, "name": call.Function.Name, "arguments": call.Function.Arguments})
				input = append(input, b)
			}
		default:
			input = append(input, planMessage(m.Role, m.Content))
		}
	}
	return instructions, input
}

func (c *modelClient) planRequest(ctx context.Context, body any, canRetry ...func() bool) (out completion, err error) {
	started := time.Now()
	out.FirstTokenMS = -1
	defer func() { out.TotalMS = time.Since(started).Milliseconds() }()
	b, ok := body.(map[string]any)
	if !ok {
		return out, errors.New("invalid plan request")
	}
	messages, _ := b["messages"].([]Message)
	instructions, input := planHistory(messages)
	tools, _ := b["tools"].([]any)
	model, _ := b["model"].(string)
	effort, _ := b["reasoning_effort"].(string)
	if effort == "" {
		effort = "low"
	}
	var outageStart time.Time
	streamedRetryUsed := false
	forceHTTP := false
	firstTokenTimeout, followup := c.firstTokenWindow(ctx)
	followupTimeoutRetried := false
	var lastError error
	for attempt := 0; ; attempt++ {
		if c.backendRetries > 0 && attempt >= c.backendRetries {
			return out, fmt.Errorf("%w: %v", errBackendUnavailable, lastError)
		}
		if c.plan.isLimited() {
			return out, errPlanLimit
		}
		if attempt > 0 {
			if err := chargeModelRetry(ctx, &out); err != nil {
				return out, err
			}
			if len(canRetry) > 0 && !canRetry[0]() {
				return out, errBoxBudget
			}
			delay := outageDelay(attempt)
			if !outageStart.IsZero() {
				remaining := time.Until(outageStart.Add(c.modelRetryMax))
				if remaining <= 0 {
					return out, fmt.Errorf("%w: Responses endpoint unavailable", errModelRetryExhausted)
				}
				if delay > remaining {
					delay = remaining
				}
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return out, ctx.Err()
			case <-timer.C:
			}
			out.RetryCount++
			out.RetryReasons = append(out.RetryReasons, "may_double_bill")
		}
		requestCtx, cancel := context.WithCancelCause(ctx)
		resume := func() {}
		if c.longStart {
			resume = pauseLaneWatchdog(ctx)
		}
		var once sync.Once
		release := func() { once.Do(resume) }
		var mu sync.Mutex
		var timer *time.Timer
		streaming := false
		if firstTokenTimeout > 0 {
			timer = time.AfterFunc(firstTokenTimeout, func() { cancel(errors.New("first-token timeout")) })
		}
		pauseTimer := func() func() {
			mu.Lock()
			if timer != nil {
				timer.Stop()
			}
			mu.Unlock()
			return func() {
				mu.Lock()
				defer mu.Unlock()
				if requestCtx.Err() == nil && timer != nil {
					timer.Reset(firstTokenTimeout)
				}
			}
		}
		requestCtx = context.WithValue(requestCtx, httpAttemptPauseKey{}, pauseTimer)
		requestCtx = context.WithValue(requestCtx, planHandshakeWaitKey{}, func(waitCtx context.Context, delay time.Duration) error {
			resumeTimer := pauseTimer()
			resumeWatchdog := pauseLaneWatchdog(ctx)
			metricLaneState(ctx, "backoff")
			err := c.plan.sleepHandshake(waitCtx, delay)
			metricLaneState(ctx, "waiting_model")
			resumeWatchdog()
			if err == nil {
				resumeTimer()
			}
			return err
		})
		onRead := func() {
			laneProgress(ctx)
			mu.Lock()
			defer mu.Unlock()
			if streaming && timer != nil && c.streamIdleTimeout > 0 {
				timer.Reset(c.streamIdleTimeout)
			}
		}
		onToken := func() {
			release()
			mu.Lock()
			defer mu.Unlock()
			if !streaming {
				out.FirstTokenMS = time.Since(started).Milliseconds()
				streaming = true
			}
			if timer != nil {
				timer.Stop()
			}
			if c.streamIdleTimeout > 0 {
				timer = time.AfterFunc(c.streamIdleTimeout, func() { cancel(errors.New("stream-idle timeout")) })
			}
		}
		var response planResponse
		var dropped bool
		var e error
		out.PlanTransport = c.plan.transport
		if c.plan.transport == "websocket" && !forceHTTP {
			response, dropped, e = c.plan.requestWebSocket(requestCtx, model, effort, instructions, input, tools, onToken, onRead)
		} else {
			out.PlanTransport = "http"
			response, dropped, e = c.plan.request(requestCtx, model, effort, instructions, input, tools, onToken, onRead)
		}
		if response.httpFallback {
			forceHTTP = true
			out.PlanTransport = "http"
		}
		out.PlanPreviousUsed = out.PlanPreviousUsed || response.previousUsed
		cause := context.Cause(requestCtx)
		release()
		mu.Lock()
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		cancel(nil)
		out.PlanIncludeDropped = out.PlanIncludeDropped || dropped
		out.PlanCacheKeyDropped = out.PlanCacheKeyDropped || response.cacheKeyDropped
		if e != nil && len(response.diagnostics) == 0 {
			response.diagnostics = append(response.diagnostics, planDiagnostic{TerminalEvent: "request_error", ErrorMessage: truncatePlanMessage(c.plan.auth.redact(e.Error()).(string)), LastEvents: []string{}})
		}
		out.PlanDiagnostics = append(out.PlanDiagnostics, response.diagnostics...)
		out.HTTPStatus = response.httpStatus
		out.ConnectionID = response.connectionID
		out.ConnectionIDs = append(out.ConnectionIDs, response.connectionIDs...)
		out.ConnectionReused = response.connectionReused
		out.BytesSent += response.bytesSent
		out.BytesReceived += response.bytesReceived
		out.Usage = response.completion.Usage
		out.Streamed = out.Streamed || response.completion.Streamed
		out.Finish = response.completion.Finish
		out.Message = response.completion.Message
		// A model can echo any credential. Scrub before a tool can see its arguments.
		a := c.plan.auth
		out.Message.Content = a.redact(out.Message.Content).(string)
		for i := range out.Message.ToolCalls {
			call := &out.Message.ToolCalls[i]
			call.ID = a.redact(call.ID).(string)
			call.Function.Name = a.redact(call.Function.Name).(string)
			call.Function.Arguments = a.redact(call.Function.Arguments).(string)
		}
		hasMessage := false
		completedCalls := map[string]bool{}
		for _, raw := range response.history {
			var item struct {
				Type   string `json:"type"`
				CallID string `json:"call_id"`
			}
			_ = json.Unmarshal(raw, &item)
			if item.Type == "message" {
				hasMessage = true
			}
			if item.Type == "function_call" {
				completedCalls[a.redact(item.CallID).(string)] = true
			}
			var v any
			if json.Unmarshal(raw, &v) == nil {
				clean, _ := json.Marshal(a.redact(v))
				out.Message.planItems = append(out.Message.planItems, clean)
			}
		}
		if e == nil && len(out.Message.planItems) > 0 {
			if !hasMessage && out.Message.Content != "" {
				out.Message.planItems = append(out.Message.planItems, planMessage("assistant", out.Message.Content))
			}
			for _, call := range out.Message.ToolCalls {
				if !completedCalls[call.ID] {
					raw, _ := json.Marshal(map[string]any{"type": "function_call", "call_id": call.ID, "name": call.Function.Name, "arguments": call.Function.Arguments})
					out.Message.planItems = append(out.Message.planItems, raw)
				}
			}
		}
		if e == nil || errors.Is(e, errModelResponseTooLarge) {
			return out, e
		}
		lastError = e
		if ctx.Err() == nil && followup && cause != nil && cause.Error() == "first-token timeout" {
			if followupTimeoutRetried {
				return out, cause
			}
			followupTimeoutRetried = true
			out.RetryReasons = append(out.RetryReasons, "timeout")
			continue
		}
		if response.httpStatus == 200 && (len(response.eventTypes) > 0 || errors.Is(e, errIncompleteSSE)) {
			var se *planStreamError
			retryable := errors.Is(e, errIncompleteSSE) || errors.As(e, &se) && !strings.Contains(strings.ToLower(se.kind), "invalid_request") && !strings.Contains(strings.ToLower(se.code), "invalid_request") && planServerCode(se.code)
			if errors.Is(e, errPlanLimit) || ctx.Err() != nil || !retryable || streamedRetryUsed {
				return out, e
			}
			streamedRetryUsed = true
			out.RetryReasons = append(out.RetryReasons, "responses_error")
			continue
		}
		if streamedRetryUsed {
			return out, e
		}
		if cause != nil {
			e = cause
		}
		if errors.Is(e, errPlanLimit) || ctx.Err() != nil {
			return out, e
		}
		var ae *planAuthError
		if errors.As(e, &ae) {
			return out, e
		}
		var handshake *planHandshakeError
		if errors.As(e, &handshake) {
			return out, e
		}
		var he *planHTTPError
		if c.backendRetries > 0 && transientModelFailure(out, e) {
			out.RetryReasons = append(out.RetryReasons, "responses_error")
			continue
		}
		if errors.As(e, &he) && (he.status == 401 || he.status == 403 || he.status == 503 || he.status < 500 && he.status != 429) {
			return out, e
		}
		outage := response.httpStatus == 0 || errors.Is(e, errIncompleteSSE) || cause != nil || (he != nil && (he.status == 502 || he.status == 504))
		if response.completion.Streamed && !(c.modelRetryMax > 0 && outage) {
			return out, e
		}
		if c.modelRetryMax > 0 && outage {
			if outageStart.IsZero() {
				outageStart = time.Now()
			}
			if time.Since(outageStart) >= c.modelRetryMax {
				return out, fmt.Errorf("%w: %v", errModelRetryExhausted, e)
			}
		} else if attempt >= 3 {
			return out, e
		}
		out.RetryReasons = append(out.RetryReasons, "responses_error")
	}
}

func planEstimateBody(body map[string]any) any {
	messages, _ := body["messages"].([]Message)
	instructions, input := planHistory(messages)
	tools, _ := body["tools"].([]any)
	model, _ := body["model"].(string)
	effort, _ := body["reasoning_effort"].(string)
	wire, err := planBody(model, effort, instructions, input, tools, true)
	if err != nil {
		return body
	}
	return wire
}
