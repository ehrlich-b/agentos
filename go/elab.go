package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type elabDiagnostic struct {
	Severity string `json:"severity"`
	Line     int    `json:"line"`
	Col      int    `json:"col"`
	Message  string `json:"message"`
}
type elabResult struct {
	Outcome       string           `json:"outcome"`
	Diagnostics   []elabDiagnostic `json:"diagnostics"`
	ElaborationMS int64            `json:"elaboration_ms"`
}

// Statements allow declarations, header imports and sorry. Other escape tokens
// remain forbidden in code, including the target proof.
var forbiddenStatement = regexp.MustCompile(`(?i)\b(admit|native_decide|run_cmd|run_tac|run_elab|run_meta|initialize|unsafe|implemented_by|extern|set_option|macro|elab|syntax|notation|axiom)\b|#(?:eval|exit|print|check|reduce)\b|\b(?:IO|System)\.`)
var sorryToken = regexp.MustCompile(`\bsorry\b`)

// Version the elaboration cache independently so changes do not affect /check.
const elabVerdictVersion = "v2"

func isSorryDiagnostic(m leanMessage) bool {
	return (m.Severity == "warning" || m.Severity == "error") &&
		(m.Text == "declaration uses 'sorry'" || m.Text == "declaration uses `sorry`")
}

// maskLean preserves offsets and newlines, replacing comments and strings with
// spaces so tokens on opposite sides of a comment cannot be joined.
func maskLean(text string) (string, error) {
	if !utf8.ValidString(text) {
		return "", fmt.Errorf("forbidden invalid UTF-8")
	}
	for _, r := range text {
		if unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t') {
			return "", fmt.Errorf("forbidden invisible control character")
		}
	}
	out := []byte(text)
	blank := func(i int) {
		if out[i] != '\n' && out[i] != '\r' {
			out[i] = ' '
		}
	}
	for i := 0; i < len(text); {
		switch {
		case strings.HasPrefix(text[i:], "--"):
			for i < len(text) && text[i] != '\n' {
				blank(i)
				i++
			}
		case strings.HasPrefix(text[i:], "/-"):
			depth := 1
			blank(i)
			blank(i + 1)
			i += 2
			for i < len(text) && depth > 0 {
				switch {
				case strings.HasPrefix(text[i:], "/-"):
					depth++
					blank(i)
					blank(i + 1)
					i += 2
				case strings.HasPrefix(text[i:], "-/"):
					depth--
					blank(i)
					blank(i + 1)
					i += 2
				default:
					blank(i)
					i++
				}
			}
			if depth != 0 {
				return "", fmt.Errorf("forbidden unterminated block comment")
			}
		case strings.HasPrefix(text[i:], "-/"):
			return "", fmt.Errorf("forbidden unmatched block comment")
		case text[i] == '"':
			// Interpolated strings contain Lean expressions, so masking them would
			// hide executable code. Refuse them instead of guessing their grammar.
			if i > 0 && text[i-1] == '!' {
				return "", fmt.Errorf("forbidden interpolated string")
			}
			blank(i)
			i++
			closed := false
			for i < len(text) {
				c := text[i]
				blank(i)
				i++
				if c == '\\' && i < len(text) {
					blank(i)
					i++
					continue
				}
				if c == '"' {
					closed = true
					break
				}
			}
			if !closed {
				return "", fmt.Errorf("forbidden unterminated string")
			}
		default:
			i++
		}
	}
	return string(out), nil
}

func filterStatement(text string) error {
	code, err := maskLean(text)
	if err != nil {
		return err
	}
	if m := forbiddenStatement.FindString(code); m != "" {
		return fmt.Errorf("forbidden statement text: %s", m)
	}
	return nil
}

func (n *leanNode) elab(ctx context.Context, req checkRequest) (elabResult, error) {
	result := elabResult{Outcome: "infra_error", Diagnostics: []elabDiagnostic{}}
	if !validDecl.MatchString(req.Decl) {
		return result, fmt.Errorf("invalid declaration name")
	}
	masked, err := maskLean(req.Text)
	if err != nil {
		return result, err
	}
	a, b, err := proofRegion(masked, req.Decl)
	if err != nil {
		return result, err
	}
	if b != len(req.Text) {
		return result, fmt.Errorf("text must end after target declaration")
	}
	if !strings.Contains(masked[a:b], ":=") {
		return result, fmt.Errorf("missing proof")
	}
	if err := filterStatement(req.Text); err != nil {
		return result, err
	}
	proof := masked[a:b]
	proof = proof[strings.Index(proof, ":=")+2:]
	if err := filterProof(sorryToken.ReplaceAllString(proof, "trivial")); err != nil {
		return result, err
	}
	key := digest("elab\x00" + elabVerdictVersion + "\x00" + req.Text + "\x00" + req.Decl)
	cache := filepath.Join(n.work, "cache", key+".json")
	for {
		n.mu.Lock()
		if data, e := os.ReadFile(cache); e == nil {
			var cached elabResult
			if json.Unmarshal(data, &cached) == nil && (cached.Outcome == "sorry_only" || cached.Outcome == "errors" || cached.Outcome == "clean") {
				n.mu.Unlock()
				return cached, nil
			}
		}
		if ch, ok := n.inflight[key]; ok {
			n.mu.Unlock()
			select {
			case <-ctx.Done():
				return result, nil
			case <-ch:
				continue
			}
		}
		if n.inflight == nil {
			n.inflight = make(map[string]chan struct{})
		}
		ch := make(chan struct{})
		n.inflight[key] = ch
		n.mu.Unlock()
		defer func() { n.mu.Lock(); delete(n.inflight, key); close(ch); n.mu.Unlock() }()
		break
	}
	select {
	case n.slots <- struct{}{}:
		defer func() { <-n.slots }()
	case <-ctx.Done():
		return result, nil
	}
	work := filepath.Join(n.work, key)
	if os.MkdirAll(work, 0700) != nil {
		return result, nil
	}
	file := filepath.Join(work, "Check.lean")
	if os.WriteFile(file, []byte(req.Text), 0600) != nil {
		return result, nil
	}
	start := time.Now()
	output, _, code, runErr := n.run(ctx, work, file)
	result.ElaborationMS = time.Since(start).Milliseconds()
	messages := parseLeanMessages(output)
	hasError, hasSorry := false, false
	for _, m := range messages {
		result.Diagnostics = append(result.Diagnostics, elabDiagnostic{m.Severity, m.Line, m.Column, trimDiagnostic(m.Text)})
		if isSorryDiagnostic(m) {
			hasSorry = true
		} else if m.Severity == "error" {
			hasError = true
		}
	}
	if runErr != nil || code < 0 || (code != 0 && len(messages) == 0) {
		return result, nil
	}
	switch {
	case hasError:
		result.Outcome = "errors"
	case hasSorry:
		result.Outcome = "sorry_only"
	case len(messages) == 0:
		result.Outcome = "clean"
	default:
		// Diagnostics without a sorry are neither clean nor a usable hole.
		result.Outcome = "errors"
	}
	if os.MkdirAll(filepath.Dir(cache), 0700) == nil {
		data, _ := json.Marshal(result)
		if f, e := os.CreateTemp(filepath.Dir(cache), "cache-*"); e == nil {
			name := f.Name()
			_, e = f.Write(data)
			if closeErr := f.Close(); e == nil {
				e = closeErr
			}
			if e == nil {
				_ = os.Rename(name, cache)
			}
			_ = os.Remove(name)
		}
	}
	return result, nil
}
