package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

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
	c.plan = &planResponseClient{auth: a, endpoint: o.baseURL}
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
	for attempt := 0; ; attempt++ {
		if c.plan.isLimited() {
			return out, errPlanLimit
		}
		if attempt > 0 {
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
		if c.firstTokenTimeout > 0 {
			timer = time.AfterFunc(c.firstTokenTimeout, func() { cancel(errors.New("first-token timeout")) })
		}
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
		response, dropped, e := c.plan.request(requestCtx, model, effort, instructions, input, tools, onToken, onRead)
		cause := context.Cause(requestCtx)
		release()
		mu.Lock()
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		cancel(nil)
		out.PlanIncludeDropped = out.PlanIncludeDropped || dropped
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
		if e == nil {
			return out, nil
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
		var he *planHTTPError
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
