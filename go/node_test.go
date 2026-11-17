package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestNodeDoubleCheckAndCache(t *testing.T) {
	runs := 0
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
	n.run = func(_ context.Context, _, file string) (string, string, int, error) {
		runs++
		if strings.HasSuffix(file, "Axioms.lean") {
			return fakeAxiomOutput(t, file, "'foo' depends on axioms: [propext, Classical.choice]"), "", 0, nil
		}
		return "", "", 0, nil
	}
	req := checkRequest{Text: "import Mathlib\ntheorem foo : True := by\n  trivial\n", Decl: "foo"}
	got, e := n.check(context.Background(), req)
	if e != nil || !got.Accepted || runs != 2 {
		t.Fatal(got, runs, e)
	}
	got, e = n.check(context.Background(), req)
	if e != nil || !got.CacheHit || runs != 2 {
		t.Fatal(got, runs, e)
	}
	if axiomsClean("'foo' does not depend on any axioms\n'foo' depends on axioms: [sorryAx]", "foo") {
		t.Fatal("sorryAx accepted")
	}
	if !axiomsClean("'TauCeti.foo' depends on axioms: [propext, Quot.sound]", "foo") {
		t.Fatal("namespaced name with standard axioms rejected")
	}
	if axiomsClean("'TauCeti.foo' depends on axioms: [propext, sorryAx]", "foo") {
		t.Fatal("namespaced sorryAx accepted")
	}
	req.Text = strings.Replace(req.Text, "trivial", "#eval 1", 1)
	if _, e = n.check(context.Background(), req); e == nil {
		t.Fatal("filter bypass")
	}
}

func TestNodeTelemetryAndVersionedCache(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "node.jsonl")
	n := &leanNode{work: dir, logPath: logPath, slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
	calls := 0
	n.run = func(_ context.Context, _, file string) (string, string, int, error) {
		calls++
		if strings.HasSuffix(file, "Axioms.lean") {
			return fakeAxiomOutput(t, file, "'foo' does not depend on any axioms"), "", 0, nil
		}
		return "", "", 0, nil
	}
	req := checkRequest{Text: "theorem foo : True := by\n  trivial\n", Decl: "foo"}
	oldKey := digest("v4\x00" + req.Text + "\x00" + req.Decl)
	if e := os.MkdirAll(filepath.Join(dir, "cache"), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(dir, "cache", oldKey+".json"), []byte(`{"accepted":false}`), 0600); e != nil {
		t.Fatal(e)
	}
	one, e := n.check(context.Background(), req)
	if e != nil || !one.Accepted || one.Outcome != "accepted" || one.Slot != 1 || calls != 2 {
		t.Fatal(one, calls, e)
	}
	two, e := n.check(context.Background(), req)
	if e != nil || !two.CacheHit || two.Slot != 0 || calls != 2 {
		t.Fatal(two, calls, e)
	}
	data, e := os.ReadFile(logPath)
	if e != nil {
		t.Fatal(e)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatal(string(data))
	}
	for _, line := range lines {
		var v map[string]any
		if json.Unmarshal([]byte(line), &v) != nil || v["sha"] == nil || v["outcome"] != "accepted" || v["ts"] == nil {
			t.Fatal(line)
		}
	}
}

func fakeAxiomOutput(t *testing.T, file, result string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	marker := regexp.MustCompile(`agentos-axioms-[0-9a-f]+`).FindString(string(data))
	if marker == "" {
		t.Fatal("missing marker")
	}
	return marker + "-begin\n" + result + "\n" + marker + "-end\n"
}

func TestNodeInfrastructureFailureRetry(t *testing.T) {
	cases := []struct {
		name, output, stderr string
		code                 int
		err                  error
		axiom, timeout       bool
	}{
		{name: "thread failure", output: "stdout line\nlibc++abi: failed to create thread\nmore\n", stderr: "libc++abi: failed to create thread\nmore\n", code: 1},
		{name: "signal after diagnostic", output: "Check.lean:1:1: error: earlier error\n", stderr: "killed\n", code: -1},
		{name: "start failure", code: -1, err: fmt.Errorf("cannot start jail")},
		{name: "deadline", code: -1, err: context.DeadlineExceeded, timeout: true},
		{name: "timeout exit", code: 124, timeout: true},
		{name: "axiom crash", stderr: "axiom crash\nmore\n", code: -1, axiom: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
			calls := 0
			failed := false
			n.run = func(_ context.Context, _, file string) (string, string, int, error) {
				calls++
				isAxiom := strings.HasSuffix(file, "Axioms.lean")
				if !failed && isAxiom == tc.axiom {
					failed = true
					return tc.output, tc.stderr, tc.code, tc.err
				}
				if isAxiom {
					return fakeAxiomOutput(t, file, "'foo' does not depend on any axioms"), "", 0, nil
				}
				return "", "", 0, nil
			}
			req := checkRequest{Text: "theorem foo : True := by\n  trivial\n", Decl: "foo"}
			one, err := n.check(context.Background(), req)
			if err != nil || one.Outcome != "infra_error" || one.CacheHit || one.Timeout != tc.timeout || one.Region == "" || strings.Contains(one.Region, "\n") {
				t.Fatalf("first check: %+v, %v", one, err)
			}
			if tc.stderr != "" && one.Region != strings.Split(tc.stderr, "\n")[0] {
				t.Fatalf("first stderr line: %+v", one)
			}
			previousCalls := calls
			two, err := n.check(context.Background(), req)
			if err != nil || !two.Accepted || two.CacheHit || calls != previousCalls+2 {
				t.Fatalf("retry: %+v, calls %d -> %d, %v", two, previousCalls, calls, err)
			}
			three, err := n.check(context.Background(), req)
			if err != nil || !three.CacheHit || calls != previousCalls+2 {
				t.Fatalf("cached success: %+v, calls %d, %v", three, calls, err)
			}
		})
	}
}

func TestNodeInfrastructureStderrTelemetry(t *testing.T) {
	for _, axiom := range []bool{false, true} {
		t.Run(fmt.Sprintf("axiom=%v", axiom), func(t *testing.T) {
			dir := t.TempDir()
			logPath := filepath.Join(dir, "node.jsonl")
			n := &leanNode{work: dir, logPath: logPath, slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
			line := "  libc++abi: " + strings.Repeat("x", 7000)
			n.run = func(_ context.Context, _, file string) (string, string, int, error) {
				if axiom && !strings.HasSuffix(file, "Axioms.lean") {
					return "", "", 0, nil
				}
				return "stdout", line + "\nsecond line\n", -1, nil
			}
			result, err := n.check(context.Background(), checkRequest{Text: "theorem foo : True := by\n  trivial\n", Decl: "foo"})
			if err != nil || result.Outcome != "infra_error" {
				t.Fatalf("check: %+v, %v", result, err)
			}
			data, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			var entry map[string]any
			if err := json.Unmarshal(data, &entry); err != nil || entry["outcome"] != "infra_error" || entry["stderr"] != line {
				t.Fatalf("telemetry: %s, %v", data, err)
			}
		})
	}
}

func TestNodeCachesLeanErrors(t *testing.T) {
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
	calls := 0
	n.run = func(context.Context, string, string) (string, string, int, error) {
		calls++
		return "Check.lean:2:3: error: type mismatch\n", "", 1, nil
	}
	req := checkRequest{Text: "theorem foo : True := by\n  trivial\n", Decl: "foo"}
	first, err := n.check(context.Background(), req)
	if err != nil || first.Outcome != "error" || first.ErrorCount != 1 || first.CacheHit {
		t.Fatalf("first: %+v, %v", first, err)
	}
	second, err := n.check(context.Background(), req)
	if err != nil || !second.CacheHit || calls != 1 {
		t.Fatalf("second: %+v, calls %d, %v", second, calls, err)
	}
}

func TestNodePreservesExactSuggestion(t *testing.T) {
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
	n.run = func(_ context.Context, _, file string) (string, string, int, error) {
		if strings.HasSuffix(file, "Axioms.lean") {
			return fakeAxiomOutput(t, file, "'foo' does not depend on any axioms"), "", 0, nil
		}
		return "Try this:\n  [apply] exact Set.mem_centralizer_iff h\n", "", 0, nil
	}
	res, err := n.check(context.Background(), checkRequest{Text: "theorem foo : True := by exact?\n", Decl: "foo"})
	if err != nil || !res.Accepted || !strings.Contains(res.Region, "[apply] exact Set.mem_centralizer_iff h") {
		t.Fatalf("result %+v: %v", res, err)
	}
}
