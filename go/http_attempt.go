package main

import (
	"encoding/json"
	"fmt"
	"net/http"
)

type httpErrorFields struct {
	bodyBytes         int
	bodyTruncated     bool
	code, kind, param *string
	retryAfter        *string
}

func modelHTTPError(status int, header http.Header, body []byte) *httpErrorFields {
	if status < 400 {
		return nil
	}
	fields := &httpErrorFields{bodyBytes: len(body)}
	if values := header.Values("Retry-After"); len(values) > 0 && len(values[0]) <= 32 {
		fields.retryAfter = &values[0]
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(body, &envelope) == nil {
		var detail map[string]json.RawMessage
		if json.Unmarshal(envelope["error"], &detail) == nil {
			fields.code = errorIdentifier(detail["code"])
			fields.kind = errorIdentifier(detail["type"])
			fields.param = errorIdentifier(detail["param"])
		}
	}
	return fields
}

func errorIdentifier(value json.RawMessage) *string {
	var s *string
	if json.Unmarshal(value, &s) != nil || s == nil || len(*s) > 64 {
		return nil
	}
	for _, c := range *s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '_', c == '.', c == ':', c == '-':
		default:
			return nil
		}
	}
	return s
}

func (f *httpErrorFields) journal(event map[string]any, redact func(any) any) {
	if f == nil {
		return
	}
	event["error_body_bytes"] = f.bodyBytes
	if f.bodyTruncated {
		event["error_body_truncated"] = true
	}
	for name, value := range map[string]*string{
		"error_code": f.code, "error_type": f.kind, "error_param": f.param, "retry_after": f.retryAfter,
	} {
		if value != nil && redact(*value) == *value {
			event[name] = *value
		}
	}
}

func modelHTTPClient(client *http.Client) http.Client {
	// The caller may share its client with non-model traffic.
	model := *client
	model.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return model
}

func doModelRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	model := modelHTTPClient(client)
	return doRequest(&model, req)
}

// Model HTTP errors can carry response text for transcripts and callers.
func modelJournalError(status int, err error) string {
	if status >= 300 {
		return fmt.Sprintf("model HTTP status %d", status)
	}
	return err.Error()
}
