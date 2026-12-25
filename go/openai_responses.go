package main

// Responses protocol helpers used by the plan-backed model client.
import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type planResponse struct {
	completion               completion
	history                  []json.RawMessage
	httpStatus               int
	bytesSent, bytesReceived int64
	connectionID             string
	connectionIDs            []string
	connectionReused         bool
	diagnostics              []planDiagnostic
	eventTypes               []string
	cacheKeyDropped          bool
	responseID               string
	previousUsed             bool
	httpFallback             bool
}

type planDiagnostic struct {
	TerminalEvent    string   `json:"terminal_event"`
	ErrorCode        string   `json:"error_code"`
	ErrorMessage     string   `json:"error_message"`
	IncompleteReason string   `json:"incomplete_reason"`
	LastEvents       []string `json:"last_sse_events"`
	HasError         bool     `json:"-"`
	ErrorType        string   `json:"-"`
	ErrorParam       string   `json:"-"`
}

type planStreamError struct{ code, kind string }

func (e *planStreamError) Error() string { return "Responses request failed" }
func planLimitCode(code string) bool {
	return code == "subscription_sharing_usage_limit_exceeded" || code == "subscription_sharing_usage_unavailable"
}
func planServerCode(code string) bool {
	code = strings.ToLower(code)
	return strings.Contains(code, "server_error") || strings.Contains(code, "rate_limit") || strings.Contains(code, "overloaded") || strings.Contains(code, "service_unavailable") || strings.Contains(code, "temporarily_unavailable")
}
func planSafeMetadata(s string) string {
	if len(s) > 128 || s == "" {
		return ""
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-') {
			return ""
		}
	}
	return s
}
func truncatePlanMessage(s string) string {
	if utf8.RuneCountInString(s) > 300 {
		return string([]rune(s)[:300])
	}
	return s
}

var planDebugMu sync.Mutex

func planDebugEvents(events []string, diagnostics []planDiagnostic) {
	path := os.Getenv("AGENTOS_PLAN_SSE_DEBUG")
	if path == "" {
		return
	}
	// Only protocol identifiers are written; error messages can echo user content.
	errs := make([]map[string]string, 0, len(diagnostics))
	for _, d := range diagnostics {
		if d.HasError {
			errs = append(errs, map[string]string{"code": planSafeMetadata(d.ErrorCode)})
		}
	}
	if events == nil {
		events = []string{}
	}
	line, err := json.Marshal(map[string]any{"events": events, "errors": errs})
	if err != nil {
		return
	}
	planDebugMu.Lock()
	defer planDebugMu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err == nil {
		_, _ = f.Write(append(line, '\n'))
		_ = f.Close()
	}
}

var errPlanLimit = errors.New("plan usage limit")

func planBody(model, effort, instructions string, input []json.RawMessage, tools []any, include bool) (map[string]any, error) {
	flat := make([]any, 0, len(tools))
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok || tool["type"] != "function" {
			return nil, errors.New("unsupported Responses tool")
		}
		fn, ok := tool["function"].(map[string]any)
		if !ok {
			return nil, errors.New("invalid Responses tool")
		}
		flatTool := map[string]any{"type": "function", "name": fn["name"], "description": fn["description"], "parameters": fn["parameters"]}
		if strict, ok := fn["strict"].(bool); ok {
			flatTool["strict"] = strict
		}
		flat = append(flat, flatTool)
	}
	body := map[string]any{"model": model, "input": input, "instructions": instructions, "tools": flat, "tool_choice": "auto", "reasoning": map[string]any{"effort": effort}, "store": false, "stream": true}
	if include {
		body["include"] = []string{"reasoning.encrypted_content"}
	}
	return body, nil
}
func planMessage(role, content string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"type": "message", "role": role, "content": content})
	return b
}
func planToolOutput(id, output string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"type": "function_call_output", "call_id": id, "output": output})
	return b
}

const planEventHistoryLimit = 32

func parsePlanSSE(r io.Reader, onToken func()) (planResponse, error) {
	return parsePlanSSEWithBudget(r, onToken, 0)
}

func parsePlanSSEWithBudget(r io.Reader, onToken func(), budget int64) (planResponse, error) {
	var out planResponse
	out.completion.Message.Role = "assistant"
	scanner := modelSSEScanner(r, 65<<20, budget)
	var data []byte
	done := false
	items := map[int]json.RawMessage{}
	maxIndex := -1
	calls := map[int]*ToolCall{}
	process := func() error {
		if len(data) == 0 {
			return nil
		}
		payload := data[1:]
		data = nil
		var event struct {
			Type        string          `json:"type"`
			Delta       string          `json:"delta"`
			OutputIndex int             `json:"output_index"`
			Item        json.RawMessage `json:"item"`
			Response    struct {
				ID    string `json:"id"`
				Usage struct {
					Input        int64 `json:"input_tokens"`
					InputDetails struct {
						Cached int64 `json:"cached_tokens"`
					} `json:"input_tokens_details"`
					Output        int64 `json:"output_tokens"`
					OutputDetails struct {
						Reasoning int64 `json:"reasoning_tokens"`
					} `json:"output_tokens_details"`
				} `json:"usage"`
				Error struct {
					Code    string `json:"code"`
					Type    string `json:"type"`
					Param   string `json:"param"`
					Message string `json:"message"`
				} `json:"error"`
				IncompleteDetails struct {
					Reason string `json:"reason"`
				} `json:"incomplete_details"`
			} `json:"response"`
			Error struct {
				Code    string `json:"code"`
				Type    string `json:"type"`
				Param   string `json:"param"`
				Message string `json:"message"`
			} `json:"error"`
			Code    string `json:"code"`
			Param   string `json:"param"`
			Message string `json:"message"`
		}
		if json.Unmarshal(payload, &event) != nil {
			return errors.New("invalid Responses SSE")
		}
		typ := planSafeMetadata(event.Type)
		if typ != "error" && !strings.HasPrefix(typ, "response.") {
			typ = ""
		}
		if typ != "" {
			if len(out.eventTypes) == planEventHistoryLimit {
				copy(out.eventTypes, out.eventTypes[1:])
				out.eventTypes[len(out.eventTypes)-1] = typ
			} else {
				out.eventTypes = append(out.eventTypes, typ)
			}
		}
		diagnostic := func() planDiagnostic {
			code, message, errorType := event.Response.Error.Code, event.Response.Error.Message, event.Response.Error.Type
			if errorType == "" {
				errorType = event.Error.Type
			}
			if code == "" {
				code = event.Error.Code
			}
			if message == "" {
				message = event.Error.Message
			}
			if code == "" {
				code = event.Code
			}
			if message == "" {
				message = event.Message
			}
			param := event.Response.Error.Param
			if param == "" {
				param = event.Error.Param
			}
			if param == "" {
				param = event.Param
			}
			d := planEndDiagnostic(typ, out.eventTypes)
			d.ErrorCode, d.ErrorMessage = code, message
			d.IncompleteReason = event.Response.IncompleteDetails.Reason
			d.ErrorType, d.ErrorParam = errorType, param
			d.HasError = event.Type == "response.failed" || event.Type == "error"
			return d
		}
		switch event.Type {
		case "response.output_text.delta":
			if event.Delta != "" {
				if !out.completion.Streamed && onToken != nil {
					onToken()
				}
				out.completion.Streamed = true
				out.completion.Message.Content += event.Delta
			}
		case "response.output_item.added", "response.output_item.done":
			if event.OutputIndex > maxIndex {
				maxIndex = event.OutputIndex
			}
			var item struct {
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}
			if json.Unmarshal(event.Item, &item) != nil {
				return errors.New("invalid Responses output item")
			}
			if event.Type == "response.output_item.done" {
				items[event.OutputIndex] = append(json.RawMessage(nil), event.Item...)
				if event.OutputIndex > maxIndex {
					maxIndex = event.OutputIndex
				}
			}
			if item.Type == "function_call" {
				call := calls[event.OutputIndex]
				if call == nil {
					call = &ToolCall{Index: event.OutputIndex, Type: "function"}
					calls[event.OutputIndex] = call
				}
				if item.CallID != "" {
					call.ID = item.CallID
				}
				if item.Name != "" {
					call.Function.Name = item.Name
				}
				if item.Arguments != "" {
					call.Function.Arguments = item.Arguments
				}
				if !out.completion.Streamed && onToken != nil {
					onToken()
				}
				out.completion.Streamed = true
			}
		case "response.function_call_arguments.delta":
			if event.OutputIndex > maxIndex {
				maxIndex = event.OutputIndex
			}
			call := calls[event.OutputIndex]
			if call == nil {
				call = &ToolCall{Index: event.OutputIndex, Type: "function"}
				calls[event.OutputIndex] = call
			}
			call.Function.Arguments += event.Delta
			if event.Delta != "" {
				if !out.completion.Streamed && onToken != nil {
					onToken()
				}
				out.completion.Streamed = true
			}
		case "response.completed", "response.incomplete":
			out.responseID = event.Response.ID
			u := event.Response.Usage
			out.completion.Usage.Prompt = u.Input
			out.completion.Usage.PromptCacheHit = u.InputDetails.Cached
			out.completion.Usage.PromptCacheMiss = u.Input - u.InputDetails.Cached
			out.completion.Usage.Completion = u.Output
			out.completion.Usage.Details.Reasoning = u.OutputDetails.Reasoning
			out.completion.Finish = "stop"
			if event.Type == "response.incomplete" {
				out.completion.Finish = "length"
				out.diagnostics = append(out.diagnostics, diagnostic())
			}
			done = true
		case "response.failed", "error":
			d := diagnostic()
			out.diagnostics = append(out.diagnostics, d)
			if planLimitCode(d.ErrorCode) {
				return errPlanLimit
			}
			return &planStreamError{code: d.ErrorCode, kind: d.ErrorType}
		}
		return nil
	}
	for scanner.Scan() {
		line := bytes.TrimSuffix(scanner.Bytes(), []byte("\r"))
		if len(line) == 0 {
			if e := process(); e != nil {
				return out, e
			}
			if done {
				break
			}
		} else if field, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			// Keep the first separator so an empty data field still starts an event.
			data = append(append(data, '\n'), bytes.TrimPrefix(field, []byte(" "))...)
		}
	}
	if !done {
		if err := scanner.Err(); err != nil {
			if errors.Is(err, errModelResponseTooLarge) {
				out.completion.Message = Message{Role: "assistant"}
				out.diagnostics = append(out.diagnostics, planEndDiagnostic(modelResponseTooLarge, out.eventTypes))
				return out, err
			}
			out.diagnostics = append(out.diagnostics, planEndDiagnostic("stream ended without response.completed", out.eventTypes))
			return out, errIncompleteSSE
		}
		if err := process(); err != nil {
			return out, err
		}
		if !done {
			out.diagnostics = append(out.diagnostics, planEndDiagnostic("stream ended without response.completed", out.eventTypes))
			return out, errIncompleteSSE
		}
	}
	for i := 0; i <= maxIndex; i++ {
		if raw, ok := items[i]; ok {
			out.history = append(out.history, raw)
		}
		if call := calls[i]; call != nil {
			if call.ID == "" || call.Function.Name == "" {
				return out, fmt.Errorf("incomplete Responses function call")
			}
			out.completion.Message.ToolCalls = append(out.completion.Message.ToolCalls, *call)
		}
	}
	return out, nil
}

func planEndDiagnostic(event string, history []string) planDiagnostic {
	last := history[max(0, len(history)-5):]
	return planDiagnostic{TerminalEvent: event, LastEvents: append([]string{}, last...)}
}

// planResponseClient supplies the HTTP exchange independently of run scheduling.
// Its limit latch is shared by all callers using the same instance.
type planResponseClient struct {
	backendRetries int
	headers        http.Header
	auth           *planAuth
	recovery       *planRecovery
	wsSleep        func(context.Context, time.Duration) error
	wsDelay        func(int, time.Duration) time.Duration
	endpoint       string
	transport      string
	modelHTTP      *http.Client
	dialContext    func(context.Context, string, string) (net.Conn, error)
	chains         map[string]*planSocket
	mu             sync.Mutex
	limited        bool
	omitInclude    bool
	omitCacheKey   bool
}

type planAuthError struct{ err error }

func (e *planAuthError) Error() string { return e.err.Error() }

type planHTTPError struct {
	status  int
	message string
}

func (e *planHTTPError) Error() string {
	return fmt.Sprintf("Responses HTTP %d: %s", e.status, e.message)
}

func (c *planResponseClient) request(ctx context.Context, model, effort, instructions string, input []json.RawMessage, tools []any, onToken func(), onReads ...func()) (planResponse, bool, error) {
	var empty planResponse
	c.mu.Lock()
	limited, omit, omitCache := c.limited, c.omitInclude, c.omitCacheKey
	c.mu.Unlock()
	if limited {
		return empty, false, errPlanLimit
	}
	token, err := c.auth.accessToken(ctx, false, "")
	if err != nil {
		return empty, false, &planAuthError{err}
	}
	dropped := false
	refreshed := false
	secrets := []string{token}
	if cred, e := c.auth.load(); e == nil {
		secrets = append(secrets, cred.AccessToken, cred.RefreshToken, cred.IDToken)
	}
	for {
		c.mu.Lock()
		limited = c.limited
		c.mu.Unlock()
		if limited {
			return empty, dropped, errPlanLimit
		}
		body, err := planBody(model, effort, instructions, input, tools, !omit)
		if err != nil {
			return empty, dropped, err
		}
		if spec := wireSettingsFrom(ctx); spec != nil {
			applyWireExtras(body, spec)
		}
		if key, _ := ctx.Value(planCacheContextKey{}).(string); key != "" && !omitCache {
			body["prompt_cache_key"] = key
		}
		raw, err := json.Marshal(body)
		if err != nil {
			return empty, dropped, err
		}
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			empty.connectionID = info.Conn.LocalAddr().String()
			empty.connectionIDs = append(empty.connectionIDs, empty.connectionID)
			empty.connectionReused = info.Reused
		}}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), "POST", strings.TrimRight(c.endpoint, "/")+"/responses", bytes.NewReader(raw))
		if err != nil {
			return empty, dropped, errors.New("invalid Responses endpoint")
		}
		if wireSettingsFrom(ctx) != nil {
			req.GetBody = nil
		}
		addModelHeaders(req, c.headers)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		waited, err := paceHTTPAttempt(ctx)
		if err != nil {
			return empty, dropped, err
		}
		observer := httpObserver(ctx, waited)
		id, started := newRunID(), time.Now()
		if observer != nil {
			if e := observer(true, id, 1, started, 0, "", 0, 0, nil); e != nil {
				return empty, dropped, e
			}
		}
		empty.bytesSent += int64(len(raw))
		resp, err := doModelRequest(c.auth.client, req)
		if err != nil {
			planDebugEvents(nil, nil)
			if observer != nil {
				if e := observer(false, id, 1, started, 0, "network", int64(len(raw)), 0, nil); e != nil {
					return empty, dropped, e
				}
			}
			return empty, dropped, errors.New("Responses endpoint unavailable")
		}
		empty.httpStatus = resp.StatusCode
		counter := &countReader{r: resp.Body}
		if len(onReads) > 0 {
			counter.onRead = onReads[0]
		}
		finish := func(outcome string, failure *httpErrorFields) error {
			empty.bytesReceived += counter.n
			if observer != nil {
				return observer(false, id, 1, started, resp.StatusCode, outcome, int64(len(raw)), counter.n, failure)
			}
			return nil
		}
		if resp.StatusCode == http.StatusUnauthorized && !refreshed {
			planDebugEvents(nil, nil)
			empty.diagnostics = append(empty.diagnostics, planDiagnostic{TerminalEvent: "http_error", LastEvents: []string{}})
			var data []byte
			if observer != nil {
				data, _ = io.ReadAll(io.LimitReader(resp.Body, 4096))
			}
			resp.Body.Close()
			if e := finish("http_401", modelHTTPError(resp.StatusCode, resp.Header, data)); e != nil {
				return empty, dropped, e
			}
			old := token
			token, err = c.auth.accessToken(ctx, true, old)
			if err != nil {
				return empty, dropped, &planAuthError{err}
			}
			refreshed = true
			secrets = append(secrets, token)
			if cred, e := c.auth.load(); e == nil {
				secrets = append(secrets, cred.AccessToken, cred.RefreshToken, cred.IDToken)
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			data, _ := io.ReadAll(io.LimitReader(counter, 4096))
			resp.Body.Close()
			if e := finish(fmt.Sprintf("http_%d", resp.StatusCode), modelHTTPError(resp.StatusCode, resp.Header, data)); e != nil {
				return empty, dropped, e
			}
			var detail struct {
				Detail string `json:"detail"`
				Error  struct {
					Message string `json:"message"`
					Code    string `json:"code"`
					Param   string `json:"param"`
				} `json:"error"`
			}
			_ = json.Unmarshal(data, &detail)
			message := detail.Detail
			if message == "" {
				message = detail.Error.Message
			}
			for _, secret := range secrets {
				if secret != "" {
					message = strings.ReplaceAll(message, secret, "[redacted]")
				}
			}
			message = truncatePlanMessage(c.auth.redact(message).(string))
			code := c.auth.redact(detail.Error.Code).(string)
			d := planDiagnostic{TerminalEvent: "http_error", ErrorCode: code, ErrorMessage: message, LastEvents: []string{}, HasError: detail.Error.Code != "" || detail.Error.Message != ""}
			empty.diagnostics = append(empty.diagnostics, d)
			planDebugEvents(nil, []planDiagnostic{d})
			if !omitCache && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity) && (detail.Error.Param == "prompt_cache_key" || strings.Contains(strings.ToLower(message), "prompt_cache_key")) {
				omitCache = true
				empty.cacheKeyDropped = true
				c.mu.Lock()
				c.omitCacheKey = true
				c.mu.Unlock()
				continue
			}
			if !omit && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity) && (detail.Error.Param == "include" || strings.Contains(strings.ToLower(message), "include")) {
				omit = true
				dropped = true
				c.mu.Lock()
				c.omitInclude = true
				c.mu.Unlock()
				continue
			}
			return empty, dropped, &planHTTPError{resp.StatusCode, message}
		}
		out, err := parsePlanSSEWithBudget(counter, onToken, modelResponseBudget(ctx))
		resp.Body.Close()
		if err != nil && len(out.diagnostics) == 0 {
			out.diagnostics = append(out.diagnostics, planEndDiagnostic("stream ended without response.completed", out.eventTypes))
		}
		for i := range out.diagnostics {
			d := &out.diagnostics[i]
			for _, secret := range secrets {
				if secret != "" {
					d.ErrorMessage = strings.ReplaceAll(d.ErrorMessage, secret, "[redacted]")
					d.ErrorCode = strings.ReplaceAll(d.ErrorCode, secret, "[redacted]")
					d.IncompleteReason = strings.ReplaceAll(d.IncompleteReason, secret, "[redacted]")
				}
			}
			d.ErrorMessage = truncatePlanMessage(c.auth.redact(d.ErrorMessage).(string))
			d.ErrorCode = c.auth.redact(d.ErrorCode).(string)
			d.IncompleteReason = c.auth.redact(d.IncompleteReason).(string)
		}
		for i := range out.eventTypes {
			out.eventTypes[i] = planSafeMetadata(c.auth.redact(out.eventTypes[i]).(string))
		}
		planDebugEvents(out.eventTypes, out.diagnostics)
		out.cacheKeyDropped = empty.cacheKeyDropped
		out.diagnostics = append(empty.diagnostics, out.diagnostics...)
		if errors.Is(err, errPlanLimit) {
			c.mu.Lock()
			c.limited = true
			c.mu.Unlock()
		}
		outcome := "ok"
		if err != nil {
			outcome = "stream"
		}
		if errors.Is(err, errModelResponseTooLarge) {
			outcome = modelResponseTooLarge
		}
		if e := finish(outcome, nil); e != nil {
			return empty, dropped, e
		}
		out.httpStatus, out.bytesSent, out.bytesReceived = empty.httpStatus, empty.bytesSent, empty.bytesReceived
		out.connectionID, out.connectionIDs, out.connectionReused = empty.connectionID, empty.connectionIDs, empty.connectionReused
		return out, dropped, err
	}
}
