package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func searchRule(turn int) fakeRule {
	return fakeRule{Turn: turn, Tool: "bash", Arguments: json.RawMessage(`{"command":"cat Proof.lean"}`)}
}
func transcriptText(t *testing.T, out string) string {
	t.Helper()
	f, err := os.Open(filepath.Join(out, "transcripts/golden/1.jsonl.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	b, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
func captureUntilFinish(t *testing.T, out string, rules []fakeRule) {
	t.Helper()
	image, key, tasks := integrationFixtures(t, 1)
	row := `{"id":"golden","path":"Proof.lean","file":"import Mathlib\n\ntheorem foo : True := by\n  sorry\n","decl":"foo"}`
	if err := os.WriteFile(tasks, []byte(row+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	api := newFakeAPI(rules, fakeChaos{})
	o := runOptions{provider: "deepseek", tasks: tasks, image: image, out: out, model: "mock-local", effort: "max", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{api}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, attempts: 1, maxTokens: 65536, maxTurns: 6, budget: 1, allowPeak: true, searchNudge: 5}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if api.snapshot().Requests != 5 {
		t.Fatalf("finish requests=%d", api.snapshot().Requests)
	}
}
func TestRunSearchNudgeReset(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reset fakeRule
	}{
		{"edit", fakeRule{Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"exact False.elim"}`)}},
		{"direct", fakeRule{Tool: "lean_check"}},
		{"shell", fakeRule{Tool: "bash", Arguments: json.RawMessage(`{"command":"lean_check"}`)}},
		{"mixed", fakeRule{ToolCalls: []fakeScriptTool{{Name: "bash", Arguments: json.RawMessage(`{"command":"cat Proof.lean"}`)}, {Name: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"exact False.elim"}`)}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rules []fakeRule
			for i := 1; i <= 4; i++ {
				rules = append(rules, searchRule(i))
			}
			tc.reset.Turn = 5
			rules = append(rules, tc.reset)
			for i := 6; i <= 10; i++ {
				rules = append(rules, searchRule(i))
			}
			rules = append(rules, fakeRule{Turn: 11, Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)})
			req := captureProofRequests(t, func(o *runOptions) { o.maxTurns = 11; o.searchNudge = 5 }, rules)
			if strings.Contains(string(req[9]), testSearchReminder) {
				t.Fatal("reminder before five searches after reset")
			}
			if !strings.Contains(string(req[10]), testSearchReminder) {
				t.Fatal("missing reminder after five searches after reset")
			}
		})
	}
	t.Run("failed_shell", func(t *testing.T) {
		var rules []fakeRule
		for i := 1; i <= 5; i++ {
			rules = append(rules, fakeRule{Turn: i, Tool: "bash", Arguments: json.RawMessage(`{"command":"false"}`)})
		}
		rules = append(rules, fakeRule{Turn: 6, Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)})
		req := captureProofRequests(t, func(o *runOptions) { o.maxTurns = 6; o.searchNudge = 5 }, rules)
		if !strings.Contains(string(req[5]), testSearchReminder) {
			t.Fatal("completed shell failures should count")
		}
	})
	t.Run("rejected_search", func(t *testing.T) {
		var rules []fakeRule
		for i := 1; i <= 4; i++ {
			rules = append(rules, searchRule(i))
		}
		rules = append(rules, fakeRule{Turn: 5, Tool: "lean_search", Arguments: json.RawMessage(`{}`)}, searchRule(6), fakeRule{Turn: 7, Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)})
		req := captureProofRequests(t, func(o *runOptions) { o.maxTurns = 7; o.searchNudge = 5 }, rules)
		if strings.Contains(string(req[5]), testSearchReminder) || !strings.Contains(string(req[6]), testSearchReminder) {
			t.Fatal("rejected search changed count")
		}
	})
}
func TestRunSearchNudgeStops(t *testing.T) {
	t.Run("journal", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "out")
		var rules []fakeRule
		for i := 1; i <= 6; i++ {
			rules = append(rules, searchRule(i))
		}
		rules = append(rules, fakeRule{Turn: 7, Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)})
		captureProofRequests(t, func(o *runOptions) { o.out = out; o.maxTurns = 7; o.searchNudge = 5 }, rules)
		b, e := os.ReadFile(filepath.Join(out, "journal.jsonl"))
		if e != nil {
			t.Fatal(e)
		}
		n := 0
		for _, line := range bytes.Split(b, []byte("\n")) {
			var v map[string]any
			if json.Unmarshal(line, &v) == nil && v["event"] == "search_nudge" {
				n++
				if v["turn"] != float64(5) || v["search_turns"] != float64(5) || v["task"] != "golden" || v["attempt"] != float64(1) || v["lane"] == nil {
					t.Fatalf("bad event: %v", v)
				}
			}
		}
		if n != 1 {
			t.Fatalf("events=%d", n)
		}
	})
	for _, tc := range []struct {
		name  string
		rules []fakeRule
		turns int
	}{
		{"last", []fakeRule{searchRule(1), searchRule(2), searchRule(3), searchRule(4), searchRule(5)}, 5},
		{"finish", []fakeRule{searchRule(1), searchRule(2), searchRule(3), searchRule(4), {Turn: 5, ToolCalls: []fakeScriptTool{{Name: "bash", Arguments: json.RawMessage(`{"command":"cat Proof.lean"}`)}, {Name: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}}}}, 5},
		{"accepted", []fakeRule{{Turn: 1, ToolCalls: []fakeScriptTool{{Name: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)}, {Name: "lean_check"}}}, searchRule(2), searchRule(3), searchRule(4), searchRule(5), searchRule(6), {Turn: 7, Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}}, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out")
			if tc.name == "finish" {
				captureUntilFinish(t, out, tc.rules)
			} else {
				captureProofRequests(t, func(o *runOptions) { o.out = out; o.maxTurns = tc.turns; o.searchNudge = 5 }, tc.rules)
			}
			if strings.Contains(transcriptText(t, out), testSearchReminder) {
				t.Fatal("unexpected reminder in transcript")
			}
			b, e := os.ReadFile(filepath.Join(out, "journal.jsonl"))
			if e != nil {
				t.Fatal(e)
			}
			if bytes.Contains(b, []byte(`"event":"search_nudge"`)) {
				t.Fatal("unexpected event")
			}
			if tc.name == "accepted" && !bytes.Contains(b, []byte(`"lean_outcome":"accepted"`)) {
				t.Fatal("proof was not accepted")
			}
		})
	}
	t.Run("cli_resume", func(t *testing.T) {
		if err := parseRun([]string{"--no-sandbox", "--search-nudge=-1"}); err == nil || !strings.Contains(err.Error(), "search-nudge") {
			t.Fatalf("negative CLI: %v", err)
		}
		out := filepath.Join(t.TempDir(), "out")
		secret := filepath.Join(t.TempDir(), "secret")
		if err := os.WriteFile(secret, []byte(strings.Repeat("s", 32)), 0600); err != nil {
			t.Fatal(err)
		}
		captureProofRequests(t, func(o *runOptions) {
			o.nodeSecretFile = secret
			o.out = out
			o.maxTurns = 1
			o.searchNudge = 5
			o.firstTokenTimeout = time.Minute
			o.followupTokenTimeout = time.Minute
			o.streamIdleTimeout = time.Minute
			o.stallTimeout = time.Minute
			o.leanTimeout = time.Minute
			o.reviewMaxTurns = 8
			o.reviewMaxTokens = 16384
			o.rejectionWarn = 1
			o.rejectionStop = 2
		}, []fakeRule{{Turn: 1, Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}})
		flags, err := resumeFlags(out)
		if err != nil || flags["search_nudge"] != float64(5) {
			t.Fatalf("flags %v: %v", flags, err)
		}
		if err := parseRun([]string{"--resume", out, "--no-sandbox", "--search-nudge=0"}); err == nil || !strings.Contains(err.Error(), "do not match") {
			t.Fatalf("changed resume setting: %v", err)
		}
		if err := parseRun([]string{"--resume", out, "--no-sandbox"}); err != nil {
			t.Fatal(err)
		}
	})
}
