package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestElabRequestCleansWork(t *testing.T) {
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), secret: "test"}
	for _, tc := range []struct {
		outcome, output string
		code            int
		err             error
	}{
		{outcome: "clean"},
		{outcome: "errors", output: "Check.lean:3:3: error: type mismatch\n", code: 1},
		{outcome: "infra_error", code: -1, err: context.DeadlineExceeded},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			req := checkRequest{Text: "theorem foo : True := by\n  -- " + tc.outcome + "\n  trivial\n", Decl: "foo"}
			n.run = func(_ context.Context, work, file string) (string, string, int, error) {
				text, err := os.ReadFile(file)
				if filepath.Dir(work) != n.work || file != filepath.Join(work, "Check.lean") || err != nil || string(text) != req.Text {
					t.Fatalf("missing elab input in %s: %q, %v", work, text, err)
				}
				return tc.output, "", tc.code, tc.err
			}
			var result elabResult
			postNodeRequest(t, n, "/elab", req, &result)
			if result.Outcome != tc.outcome {
				t.Fatalf("outcome = %q, want %q", result.Outcome, tc.outcome)
			}
			assertNoRequestDirs(t, n.work)
		})
	}
}

func TestElabVerdictsAndCache(t *testing.T) {
	text := "module\npublic import Mathlib\n/-- item source:1 -/\ntheorem foo : True := by\n  sorry\n"
	for _, tc := range []struct {
		name, output string
		code         int
		runErr       error
		want         string
		calls        int
	}{
		{"sorry", "Check.lean:4:8: warning: declaration uses 'sorry'\n", 0, nil, "sorry_only", 1},
		{"probe warning with nonzero exit", "Check.lean:11:8: warning: declaration uses `sorry`\n", 1, nil, "sorry_only", 1},
		{"promoted sorry", "Check.lean:11:8: error: declaration uses `sorry`\n", 1, nil, "sorry_only", 1},
		{"other warning with sorry", "Check.lean:4:8: warning: declaration uses `sorry`\nCheck.lean:5:1: warning: another warning\n", 0, nil, "sorry_only", 1},
		{"sorry and real error", "Check.lean:4:8: error: declaration uses `sorry`\nCheck.lean:5:1: error: type mismatch\n", 1, nil, "errors", 1},
		{"not exactly sorry", "Check.lean:4:8: error: declaration uses `sorry` unexpectedly\n", 1, nil, "errors", 1},
		{"warning without sorry", "Check.lean:4:8: warning: another warning\n", 0, nil, "errors", 1},
		{"error", "Check.lean:4:8: error: unknown identifier\n", 1, nil, "errors", 1},
		{"clean", "", 0, nil, "clean", 1},
		{"infrastructure", "", -1, errors.New("runner failed"), "infra_error", 2},
		{"crash with diagnostic", "Check.lean:4:8: warning: declaration uses `sorry`\n", -1, nil, "infra_error", 2},
		{"timeout with diagnostic", "Check.lean:4:8: warning: declaration uses `sorry`\n", -1, context.DeadlineExceeded, "infra_error", 2},
		{"nonzero without diagnostic", "Lean crashed\n", 1, nil, "infra_error", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
			n.run = func(context.Context, string, string) (string, string, int, error) {
				calls++
				return tc.output, "", tc.code, tc.runErr
			}
			for i := 0; i < 2; i++ {
				got, err := n.elab(context.Background(), checkRequest{Text: text, Decl: "foo"})
				if err != nil || got.Outcome != tc.want {
					t.Fatalf("got %+v, %v", got, err)
				}
			}
			if calls != tc.calls {
				t.Fatalf("runner called %d times, want %d", calls, tc.calls)
			}
		})
	}
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1)}
	for _, s := range []string{strings.Replace(text, "  sorry", "  run_tac sorry", 1), text + "#eval 1\n"} {
		if _, err := n.elab(context.Background(), checkRequest{Text: s, Decl: "foo"}); err == nil {
			t.Fatalf("accepted forbidden text %q", s)
		}
	}
}

func TestElabIgnoresOldCachedVerdict(t *testing.T) {
	text := "theorem foo : True := by\n  sorry\n"
	work := t.TempDir()
	cacheDir := filepath.Join(work, "cache")
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		t.Fatal(err)
	}
	oldKey := digest("elab\x00" + verdictVersion + "\x00" + text + "\x00foo")
	if err := os.WriteFile(filepath.Join(cacheDir, oldKey+".json"), []byte(`{"outcome":"errors"}`), 0600); err != nil {
		t.Fatal(err)
	}
	n := &leanNode{work: work, slots: make(chan struct{}, 1)}
	calls := 0
	n.run = func(context.Context, string, string) (string, string, int, error) {
		calls++
		return "Check.lean:2:3: warning: declaration uses `sorry`\n", "", 1, nil
	}
	got, err := n.elab(context.Background(), checkRequest{Text: text, Decl: "foo"})
	if err != nil || got.Outcome != "sorry_only" || calls != 1 {
		t.Fatalf("got %+v, error %v, calls %d", got, err, calls)
	}
}

func TestElabHTTPAuthentication(t *testing.T) {
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), secret: strings.Repeat("s", 32)}
	n.run = func(context.Context, string, string) (string, string, int, error) {
		return "Check.lean:1:1: warning: declaration uses 'sorry'\n", "", 0, nil
	}
	body := `{"text":"theorem foo : True := sorry\n","decl":"foo"}`
	for _, authorized := range []bool{false, true} {
		r := httptest.NewRequest("POST", "/elab", strings.NewReader(body))
		if authorized {
			r.Header.Set("X-AgentOS-Secret", n.secret)
		}
		w := httptest.NewRecorder()
		n.ServeHTTP(w, r)
		if !authorized && w.Code != http.StatusUnauthorized || authorized && (w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"outcome":"sorry_only"`)) {
			t.Fatalf("authorized=%t: %d %s", authorized, w.Code, w.Body.String())
		}
	}
}

func TestElabCommentAwareFilter(t *testing.T) {
	prefix := "/- Copyright (c) 2025 Tau Ceti. All rights reserved. -/\nmodule\npublic import Mathlib\n/-! Module documentation. -/\n/-- A documented theorem. -/\n"
	cases := []struct {
		name, body string
		accept     bool
	}{
		{"real header", "theorem foo : True := by\n  sorry\n", true},
		{"forbidden code", "theorem foo : True := by\n  run_tac sorry\n", false},
		{"line comment", "theorem foo : True := by\n  -- run_tac\n  sorry\n", true},
		{"block comment", "theorem foo : True := by\n  /- run_tac -/ sorry\n", true},
		{"nested comments", "theorem foo : True := by\n  /- outer /- run_tac -/ inner -/ sorry\n", true},
		{"after comment", "theorem foo : True := by\n  /- harmless -/ run_tac sorry\n", false},
		{"unterminated comment", "theorem foo : True := by\n  sorry /- unclosed\n", false},
		{"nested unterminated", "theorem foo : True := by\n  sorry /- outer /- inner -/\n", false},
		{"string comment close", "theorem foo : True := by\n  let x := \"-/ run_tac \\\" /-\"\n  sorry\n", true},
		{"code after string", "theorem foo : True := by\n  let x := \"-/\"\n  run_tac sorry\n", false},
		{"interpolation", "theorem foo : True := by\n  let x := s!\"{run_tac}\"\n  sorry\n", false},
		{"unterminated string", "theorem foo : True := by\n  let x := \"bad\n  sorry\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1)}
			n.run = func(context.Context, string, string) (string, string, int, error) {
				calls++
				return "Check.lean:8:3: warning: declaration uses 'sorry'\n", "", 0, nil
			}
			got, err := n.elab(context.Background(), checkRequest{Text: prefix + tc.body, Decl: "foo"})
			if tc.accept {
				if err != nil || got.Outcome != "sorry_only" || calls != 1 {
					t.Fatalf("got %+v, error %v, calls %d", got, err, calls)
				}
			} else if err == nil || calls != 0 {
				t.Fatalf("accepted forbidden text: %+v, error %v, calls %d", got, err, calls)
			}
		})
	}
}
