package main

// Responses protocol helpers used by the plan-backed model client.
import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"time"
)

type planResponse struct {
	completion               completion
	history                  []json.RawMessage
	httpStatus               int
	bytesSent, bytesReceived int64
	connectionID             string
	connectionIDs            []string
	connectionReused         bool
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
		flat = append(flat, map[string]any{"type": "function", "name": fn["name"], "description": fn["description"], "parameters": fn["parameters"]})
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
func parsePlanSSE(r io.Reader, onToken func()) (planResponse, error) {
	var out planResponse
	out.completion.Message.Role = "assistant"
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), 8<<20)
	var data []string
	done := false
	items := map[int]json.RawMessage{}
	maxIndex := -1
	calls := map[int]*ToolCall{}
	process := func() error {
		if len(data) == 0 {
			return nil
		}
		payload := strings.Join(data, "\n")
		data = nil
		var event struct {
			Type        string          `json:"type"`
			Delta       string          `json:"delta"`
			OutputIndex int             `json:"output_index"`
			Item        json.RawMessage `json:"item"`
			Response    struct {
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
					Code string `json:"code"`
				} `json:"error"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(payload), &event) != nil {
			return errors.New("invalid Responses SSE")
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
			u := event.Response.Usage
			out.completion.Usage.Prompt = u.Input
			out.completion.Usage.PromptCacheHit = u.InputDetails.Cached
			out.completion.Usage.PromptCacheMiss = u.Input - u.InputDetails.Cached
			out.completion.Usage.Completion = u.Output
			out.completion.Usage.Details.Reasoning = u.OutputDetails.Reasoning
			out.completion.Finish = "stop"
			if event.Type == "response.incomplete" {
				out.completion.Finish = "length"
			}
			done = true
		case "response.failed":
			if event.Response.Error.Code == "subscription_sharing_usage_limit_exceeded" || event.Response.Error.Code == "subscription_sharing_usage_unavailable" {
				return errPlanLimit
			}
			return errors.New("Responses request failed")
		}
		return nil
	}
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if e := process(); e != nil {
				return out, e
			}
		} else if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if e := scanner.Err(); e != nil {
		return out, e
	}
	if e := process(); e != nil {
		return out, e
	}
	if !done {
		return out, errIncompleteSSE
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

// planResponseClient supplies the HTTP exchange independently of run scheduling.
// Its limit latch is shared by all callers using the same instance.
type planResponseClient struct {
	auth        *planAuth
	endpoint    string
	mu          sync.Mutex
	limited     bool
	omitInclude bool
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
	limited, omit := c.limited, c.omitInclude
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
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		observer, _ := ctx.Value(httpAttemptContextKey{}).(httpAttemptObserver)
		id, started := newRunID(), time.Now()
		if observer != nil {
			if e := observer(true, id, 1, started, 0, "", 0, 0); e != nil {
				return empty, dropped, e
			}
		}
		empty.bytesSent += int64(len(raw))
		resp, err := c.auth.client.Do(req)
		if err != nil {
			if observer != nil {
				if e := observer(false, id, 1, started, 0, "network", int64(len(raw)), 0); e != nil {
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
		finish := func(outcome string) error {
			empty.bytesReceived += counter.n
			if observer != nil {
				return observer(false, id, 1, started, resp.StatusCode, outcome, int64(len(raw)), counter.n)
			}
			return nil
		}
		if resp.StatusCode == http.StatusUnauthorized && !refreshed {
			resp.Body.Close()
			if e := finish("http_401"); e != nil {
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
			if e := finish(fmt.Sprintf("http_%d", resp.StatusCode)); e != nil {
				return empty, dropped, e
			}
			var detail struct {
				Detail string `json:"detail"`
				Error  struct {
					Message string `json:"message"`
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
			message = c.auth.redact(message).(string)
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
		out, err := parsePlanSSE(counter, onToken)
		resp.Body.Close()
		if errors.Is(err, errPlanLimit) {
			c.mu.Lock()
			c.limited = true
			c.mu.Unlock()
		}
		outcome := "ok"
		if err != nil {
			outcome = "stream"
		}
		if e := finish(outcome); e != nil {
			return empty, dropped, e
		}
		out.httpStatus, out.bytesSent, out.bytesReceived = empty.httpStatus, empty.bytesSent, empty.bytesReceived
		out.connectionID, out.connectionIDs, out.connectionReused = empty.connectionID, empty.connectionIDs, empty.connectionReused
		return out, dropped, err
	}
}
