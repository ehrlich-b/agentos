package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNodeAxiomNamesCanary(t *testing.T) {
	node := &leanNode{
		work: t.TempDir(), run: canaryLeanRunner(t), slots: make(chan struct{}, 1),
		inflight: map[string]chan struct{}{}, secret: newRunID(),
	}
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	const choiceProof = "theorem target (h : Nonempty Nat) : ∃ n : Nat, n = n := by\n  exact "
	for _, tc := range []struct {
		name, text, kind, outcome, dependency string
	}{
		{"open Classical", "open Classical\n" + choiceProof + "⟨choice h, rfl⟩\n", proofKind, "accepted", ""},
		{"open scoped Classical", "open scoped Classical\n" + choiceProof + "⟨Classical.choice h, rfl⟩\n", proofKind, "accepted", ""},
		{"depends on sorry", "theorem unfinished : False := sorry\ntheorem target : False := by\n  exact unfinished\n", proofKind, "axioms", "sorryAx"},
		{"open Foo", "axiom Foo.choice : False\nopen Foo\ntheorem target : False := by\n  exact choice\n", proofKind, "axioms", "Foo.choice"},
		{"decomposition under open Classical", "open Classical\nnamespace Audit\n" +
			helperStart + "theorem witness (h : Nonempty Nat) : Nonempty Nat := sorry\n" +
			"theorem witnessEq (n : Nat) : n = n := sorry\n" + helperEnd +
			choiceProof + "⟨choice (witness h), witnessEq _⟩\n", decomposeKind, "accepted", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := checkRequest{Text: "import TauCeti.Logic.Basic\n\n" + tc.text, Decl: "target", Kind: tc.kind}
			body, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			request, err := http.NewRequest(http.MethodPost, server.URL+"/check", bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-AgentOS-Secret", node.secret)
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(response.Body)
				t.Fatalf("HTTP %d: %s", response.StatusCode, body)
			}
			var got checkResult
			if err := json.NewDecoder(response.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
			if got.Outcome != tc.outcome || got.Accepted != (tc.outcome == "accepted") || !strings.Contains(got.Region, tc.dependency) {
				t.Fatalf("accepted=%t outcome=%s region=%q, want %s (%s)", got.Accepted, got.Outcome, got.Region, tc.outcome, tc.dependency)
			}
			t.Logf("accepted=%t outcome=%s region=%q", got.Accepted, got.Outcome, got.Region)
		})
	}
}

func canaryLeanRunner(t *testing.T) leanRunner {
	t.Helper()
	lean := os.Getenv("AGENTOS_CANARY_LEAN")
	if lean == "" {
		t.Skip("set AGENTOS_CANARY_LEAN and LEAN_PATH to the pinned base's local toolchain and imports")
	}
	return func(ctx context.Context, _, file string) (string, string, int, error) {
		cmd := exec.CommandContext(ctx, lean, "-j", "1", file)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("%s: %s", filepath.Base(file), trimDiagnostic(string(output)))
		}
		if exit, ok := err.(*exec.ExitError); ok && ctx.Err() == nil {
			return string(output), "", exit.ExitCode(), nil
		}
		return string(output), "", 0, err
	}
}

func postNodeRequest(t *testing.T, n *leanNode, endpoint string, req checkRequest, result any) {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	r.Header.Set("X-AgentOS-Secret", n.secret)
	w := httptest.NewRecorder()
	n.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("%s: HTTP %d: %s", endpoint, w.Code, w.Body.String())
	}
	if err := json.NewDecoder(w.Body).Decode(result); err != nil {
		t.Fatal(err)
	}
}

func assertNoRequestDirs(t *testing.T, work string) {
	t.Helper()
	entries, err := os.ReadDir(work)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() != "cache" {
			t.Errorf("request directory remains: %s", entry.Name())
		}
	}
}

func TestCheckRequestCleansWork(t *testing.T) {
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}, secret: "test"}
	for _, tc := range []struct{ name, outcome string }{
		{"success", "accepted"},
		{"diagnostic", "error"},
		{"runner", "infra_error"},
		{"axioms", "infra_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := checkRequest{Text: "theorem foo : True := by\n  -- " + tc.name + "\n  trivial\n", Decl: "foo"}
			n.run = func(_ context.Context, work, file string) (string, string, int, error) {
				text, err := os.ReadFile(filepath.Join(work, "Check.lean"))
				if filepath.Dir(work) != n.work || err != nil || string(text) != req.Text {
					t.Fatalf("missing request input in %s: %q, %v", work, text, err)
				}
				if filepath.Base(file) == "Axioms.lean" {
					if tc.name == "axioms" {
						return "", "", -1, context.DeadlineExceeded
					}
					return fakeAxiomOutput(t, file, "'foo' does not depend on any axioms"), "", 0, nil
				}
				switch tc.name {
				case "diagnostic":
					return "Check.lean:3:3: error: type mismatch\n", "", 1, nil
				case "runner":
					return "", "", -1, context.DeadlineExceeded
				default:
					return "", "", 0, nil
				}
			}
			var result checkResult
			postNodeRequest(t, n, "/check", req, &result)
			if result.Outcome != tc.outcome {
				t.Fatalf("outcome = %q, want %q", result.Outcome, tc.outcome)
			}
			assertNoRequestDirs(t, n.work)
		})
	}
}

const testBaseSHA = "0123456789abcdef0123456789abcdef01234567"
const noAxiomsReport = "'foo' does not depend on any axioms"
const duplicateAxiomsPrefix = `#eval IO.println "'foo' does not depend on any axioms"` + "\n"

var nodeVerdictProofs = []struct {
	name, text, report string
	axioms             []string
}{
	{"constructive", "theorem foo : True := True.intro\n", noAxiomsReport, []string{}},
	{"classical", "theorem foo (h : Nonempty True) : True := Classical.choice h\n", "'foo' depends on axioms: [Classical.choice]", []string{"Classical.choice"}},
	{"duplicate_prefix", duplicateAxiomsPrefix + "theorem foo : True := True.intro\n", noAxiomsReport, []string{}},
}

func nodeVerdictRequest(t *testing.T, n *leanNode, proof string) checkResult {
	t.Helper()
	body, err := json.Marshal(checkRequest{Text: proof, Decl: "foo"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/check", bytes.NewReader(body))
	req.Header.Set("X-AgentOS-Secret", n.secret)
	w := httptest.NewRecorder()
	n.ServeHTTP(w, req)
	var result checkResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || !result.Accepted {
		t.Fatalf("/check: status %d, body %s", w.Code, w.Body.String())
	}
	return result
}

func assertNodeVerdict(t *testing.T, result checkResult, axioms []string, report, baseSHA, toolchain string) {
	t.Helper()
	if result.Axioms == nil || !slices.Equal(result.Axioms, axioms) || result.Exit == nil || *result.Exit != 0 ||
		result.BaseSHA != baseSHA || result.LeanToolchain != toolchain || result.Stdout != report+"\n" {
		stdout := result.Stdout[max(0, len(result.Stdout)-300):]
		t.Fatalf("unexpected verdict for %s: axioms=%v exit=%v base=%s toolchain=%s stdout tail=%q", report, result.Axioms, result.Exit, result.BaseSHA, result.LeanToolchain, stdout)
	}
	if len(result.Command) != 5 || !slices.Equal(result.Command[:4], []string{"lake", "env", "lean", "-DwarningAsError=false"}) ||
		!filepath.IsAbs(result.Command[4]) || filepath.Base(result.Command[4]) != "Axioms.lean" {
		t.Fatalf("unexpected checker argv: %q", result.Command)
	}

}

func TestNodeVerdictWithFakeLean(t *testing.T) {
	for _, tc := range nodeVerdictProofs {
		t.Run(tc.name, func(t *testing.T) {
			n := &leanNode{work: t.TempDir(), secret: "test-secret", baseSHA: testBaseSHA, toolchain: "Lean (version test)", slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
			var checkedFile string
			calls := 0
			n.run = func(_ context.Context, _, file string) (string, string, int, error) {
				calls++
				if filepath.Base(file) == "Axioms.lean" {
					checkedFile = file
					source, err := os.ReadFile(file)
					if err != nil || !strings.Contains(string(source), "\nset_option pp.privateNames true in\nset_option pp.fullNames true in #print axioms foo\n") {
						t.Fatalf("missing axiom query: %v", err)
					}
					prefix := "truncated\n" + strings.Repeat("z", checkerTailLimit) + "\n"
					if tc.name == "duplicate_prefix" {
						prefix += noAxiomsReport + "\n"
					}
					return prefix + fakeAxiomOutput(t, file, tc.report), "stderr only", 0, nil
				}
				return "elaboration only", "", 0, nil
			}
			for _, cached := range []bool{false, true} {
				result := nodeVerdictRequest(t, n, tc.text)
				assertNodeVerdict(t, result, tc.axioms, tc.report, testBaseSHA, n.toolchain)
				if result.CacheHit != cached || calls != 2 || result.Command[4] != checkedFile {
					t.Fatalf("cache=%v calls=%d file=%q", result.CacheHit, calls, result.Command[4])
				}
			}
			n.baseSHA = strings.Repeat("a", 40)
			result := nodeVerdictRequest(t, n, tc.text)
			if result.CacheHit || result.BaseSHA != n.baseSHA || calls != 4 {
				t.Fatalf("stale verdict after changing base: cache=%v base=%s calls=%d", result.CacheHit, result.BaseSHA, calls)
			}
			n.toolchain = "Lean (version next)"
			result = nodeVerdictRequest(t, n, tc.text)
			if result.CacheHit || result.LeanToolchain != n.toolchain || calls != 6 {
				t.Fatalf("stale verdict after changing toolchain: cache=%v toolchain=%s calls=%d", result.CacheHit, result.LeanToolchain, calls)
			}
		})
	}
}

func TestNodeVerdictCacheEvictsLRU(t *testing.T) {
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}, secret: "test"}
	n.run = func(_ context.Context, _, file string) (string, string, int, error) {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(text), "sorry") {
			return "Check.lean:2:3: warning: declaration uses 'sorry'\n", "", 0, nil
		}
		if strings.Contains(string(text), "-- oversized") {
			return "Check.lean:3:3: error: " + strings.Repeat("x", 512) + "\n", "", 1, nil
		}
		return "Check.lean:3:3: error: type mismatch\n", "", 1, nil
	}
	dir := filepath.Join(n.work, "cache")
	a := checkRequest{Text: "theorem foo : True := by\n  -- a\n  trivial\n", Decl: "foo"}
	b := checkRequest{Text: "theorem foo : True := sorry\n", Decl: "foo"}
	c := checkRequest{Text: strings.Replace(a.Text, "-- a", "-- c", 1), Decl: "foo"}
	pathA := filepath.Join(dir, digest(strings.Join([]string{verdictVersion, n.baseSHA, n.toolchain, a.Text, a.Decl}, "\x00"))+".json")
	pathB := filepath.Join(dir, digest("elab\x00"+elabVerdictVersion+"\x00"+b.Text+"\x00"+b.Decl)+".json")
	pathC := filepath.Join(dir, digest(strings.Join([]string{verdictVersion, n.baseSHA, n.toolchain, c.Text, c.Decl}, "\x00"))+".json")
	check := func(req checkRequest, cacheHit bool) {
		t.Helper()
		var res checkResult
		postNodeRequest(t, n, "/check", req, &res)
		if res.CacheHit != cacheHit || res.Outcome != "error" || res.ErrorCount != 1 {
			t.Fatalf("expected a Lean error with cache hit %t, got %+v", cacheHit, res)
		}
	}
	size := func(path string) int64 {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	assertCache := func(limit int64, want ...string) {
		t.Helper()
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var total int64
		for _, f := range files {
			total += size(filepath.Join(dir, f.Name()))
		}
		if total > limit || len(files) != len(want) {
			t.Fatalf("cache contains %d files totaling %d bytes, want %d files within %d bytes", len(files), total, len(want), limit)
		}
		for _, path := range want {
			size(path)
		}
		t.Logf("cache holds %d files using %d / %d bytes", len(files), total, limit)
	}
	initCache := func(limit int64) {
		t.Helper()
		n.cache = verdictCache{}
		if err := n.cache.init(dir, limit); err != nil {
			t.Fatal(err)
		}
	}

	// Seed valid verdicts from a node with the cap disabled.
	check(a, false)
	var elab elabResult
	postNodeRequest(t, n, "/elab", b, &elab)
	if elab.Outcome != "sorry_only" {
		t.Fatalf("elab verdict = %+v", elab)
	}
	old := time.Unix(1, 0)
	if err := os.Chtimes(pathA, old, old); err != nil {
		t.Fatal(err)
	}
	limit := 2*size(pathA) + 16
	initCache(limit)
	assertCache(limit, pathA, pathB)
	check(a, true) // The oldest file becomes the most recently used.
	check(c, false)
	assertCache(limit, pathA, pathC)

	// Persisted recency makes /check A survive a restart with a smaller cap.
	if err := os.Chtimes(pathC, old, old); err != nil {
		t.Fatal(err)
	}
	check(a, true)
	limit = size(pathA)
	initCache(limit)
	assertCache(limit, pathA)
	check(a, true)

	// Oversized verdicts still return normally and leave the existing entry intact.
	req := checkRequest{Text: strings.Replace(a.Text, "-- a", "-- oversized", 1), Decl: a.Decl}
	check(req, false)
	check(req, false)
	assertCache(limit, pathA)
}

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
	if got, _ := axiomReport(noAxiomsReport+"\n"+noAxiomsReport, "foo"); got != nil {
		t.Fatal("duplicate reports accepted")
	}
	if got, _ := axiomReport("'TauCeti.foo' depends on axioms: [Quot.sound, propext]", "foo"); !slices.Equal(got, []string{"Quot.sound", "propext"}) {
		t.Fatalf("namespaced proof axioms: %v", got)
	}
	if got, _ := axiomReport("'_private.Axioms.0.TauCeti.foo' depends on axioms: [Classical.choice]", "TauCeti.foo"); !slices.Equal(got, []string{"Classical.choice"}) {
		t.Fatalf("private proof axioms: %v", got)
	}
	if got, _ := axiomReport("'foo' depends on axioms: [propext, _root_.Classical.choice, Quot.sound]", "foo"); !slices.Equal(got, []string{"propext", "Classical.choice", "Quot.sound"}) {
		t.Fatalf("canonical axioms: %v", got)
	}
	for _, axiom := range []string{"choice", "Foo.choice", "Other.Classical.choice"} {
		if got, _ := axiomReport("'foo' depends on axioms: [Classical.choice, "+axiom+"]", "foo"); got != nil {
			t.Fatalf("nonstandard axiom %s accepted", axiom)
		}
	}
	if got, _ := axiomReport("'TauCeti.foo' depends on axioms: [propext, sorryAx]", "foo"); got != nil {
		t.Fatal("namespaced sorryAx accepted")
	}
	if got, _ := axiomReport("diagnostic: "+noAxiomsReport, "foo"); got != nil {
		t.Fatal("report embedded in diagnostics accepted")
	}
	if got, _ := axiomReport(noAxiomsReport+strings.Repeat(" ", checkerTailLimit), "foo"); got != nil {
		t.Fatal("oversized report accepted")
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
	oldKey := digest(strings.Join([]string{"v8", n.baseSHA, n.toolchain, req.Text, req.Decl}, "\x00"))
	if e := os.MkdirAll(filepath.Join(dir, "cache"), 0700); e != nil {
		t.Fatal(e)
	}
	old, e := json.Marshal(checkResult{Accepted: true, Outcome: "accepted", Stdout: noAxiomsReport + "\n" + noAxiomsReport + "\n"})
	if e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(dir, "cache", oldKey+".json"), old, 0600); e != nil {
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
		t.Error(err)
		return ""
	}
	marker := regexp.MustCompile(`agentos-axioms-[0-9a-f]+`).FindString(string(data))
	if marker == "" {
		t.Error("missing marker")
		return ""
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

func TestNodeSignatureLint(t *testing.T) {
	const header = "import Lean\n\n"
	const oneLine = "theorem foo : ∀ h : True, True:= by let k := True.intro; exact fun _ => trivial"
	const hWarning = "Check.lean:3:16: warning: unused variable `h`"
	const kWarning = "Check.lean:3:40: warning: unused variable `k`"
	const negated = "theorem foo :\n  ¬ (∀ (hf : True), False) := by intro h; exact h trivial"
	const negatedWarning = "Check.lean:4:8: warning: unused variable `hf`"
	for _, tc := range []struct {
		name, target, stdout, stderr, prefix, region, outcome string
		code, errors                                          int
		sorry, audit                                          bool
	}{
		{name: "negated", target: negated,
			stdout: "Check.lean:3:8: warning: unused variable `hf`",
			prefix: "3:8: warning: unused variable `hf`", outcome: "accepted", audit: true},
		{name: "parameter_type", target: "theorem foo (p : ∀ x : True, True) : True := p trivial",
			stderr: "/tmp/check/Check.lean:3:19: warning: unused variable `x`",
			prefix: "3:19: warning: unused variable `x`", outcome: "accepted", audit: true},
		{name: "anonymous_instance_type", target: "theorem foo [∀ x : True, Inhabited True] : True := trivial",
			stdout: "Check.lean:3:15: warning: unused variable `x`",
			prefix: "3:15: warning: unused variable `x`", outcome: "accepted", audit: true},
		{name: "named_instance_parameter", target: "theorem foo [h : Inhabited True] : True := trivial",
			stdout: "Check.lean:3:13: warning: unused variable `h`",
			region: "3:13: warning: unused variable `h`", outcome: "warnings_in_region:1"},
		{name: "exists", target: "theorem foo : ∃ w : True, True := ⟨trivial, trivial⟩",
			stdout: "Check.lean:3:16: warning: unused variable `w`",
			prefix: "3:16: warning: unused variable `w`", outcome: "accepted", audit: true},
		{name: "finsum", target: "theorem foo : (∑ᶠ i : Nat, (0 : Nat)) = 0 := by simp",
			stdout: "Check.lean:3:18: warning: unused variable `i`",
			prefix: "3:18: warning: unused variable `i`", outcome: "accepted", audit: true},
		{name: "lambda", target: "theorem foo : (λ x : Nat => 0) = (fun _ => 0) := rfl",
			stdout: "Check.lean:3:17: warning: unused variable `x`",
			prefix: "3:17: warning: unused variable `x`", outcome: "accepted", audit: true},
		{name: "set_builder", target: "theorem foo : {x : Nat | True} = Set.univ := rfl",
			stdout: "Check.lean:3:15: warning: Variable name `x` is not explicitly referenced.\n\nHint: use `_`",
			prefix: "3:15: warning: Variable name `x` is not explicitly referenced.\nHint: use `_`", outcome: "accepted", audit: true},
		{name: "declaration_parameter", target: "theorem foo (h : True) : True := trivial",
			stdout: "Check.lean:3:13: warning: unused variable `h`",
			region: "3:13: warning: unused variable `h`", outcome: "warnings_in_region:1"},
		{name: "proof_local", target: oneLine, stderr: kWarning,
			region: "3:40: warning: unused variable `k`", outcome: "warnings_in_region:1"},
		{name: "deprecation", target: oneLine, stdout: "Check.lean:3:16: warning: deprecated use of `h`",
			region: "3:16: warning: deprecated use of `h`", outcome: "warnings_in_region:1"},
		{name: "comment", target: "theorem foo : /- h -/ True := trivial",
			stdout: "Check.lean:3:17: warning: unused variable `h`",
			region: "3:17: warning: unused variable `h`", outcome: "warnings_in_region:1"},
		{name: "mismatch", target: oneLine, stdout: "Check.lean:3:16: warning: unused variable `x`",
			region: "3:16: warning: unused variable `x`", outcome: "warnings_in_region:1"},
		{name: "other_file", target: oneLine, stdout: "Other.lean:3:16: warning: unused variable `h`",
			region: "3:16: warning: unused variable `h`", outcome: "warnings_in_region:1"},
		{name: "partial_name", target: "theorem foo : ∀ hf : True, True := fun _ => trivial", stdout: hWarning,
			region: "3:16: warning: unused variable `h`", outcome: "warnings_in_region:1"},
		{name: "ambiguous_assignment", target: "def foo : Inhabited True where default := trivial",
			stdout: "Check.lean:3:31: warning: unused variable `default`",
			region: "3:31: warning: unused variable `default`", outcome: "warnings_in_region:1"},
		{name: "one_line", target: oneLine, stdout: hWarning,
			prefix: "3:16: warning: unused variable `h`", outcome: "accepted", audit: true},
		{name: "mixed", target: oneLine, stdout: hWarning, stderr: kWarning,
			prefix: "3:16: warning: unused variable `h`", region: "3:40: warning: unused variable `k`", outcome: "warnings_in_region:1"},
		{name: "error", target: negated, stdout: negatedWarning, stderr: "Check.lean:4:33: error: proof failed",
			prefix: "4:8: warning: unused variable `hf`", region: "4:33: error: proof failed", outcome: "error", code: 1, errors: 1},
		{name: "sorry", target: "theorem foo : True := sorry", sorry: true,
			stdout: "Check.lean:3:8: warning: declaration uses 'sorry'",
			region: "3:8: warning: declaration uses 'sorry'", outcome: "incomplete"},
		{name: "clean", target: "theorem foo : True := trivial", outcome: "accepted", audit: true},
		{name: "sorryAx", target: negated, stdout: negatedWarning,
			prefix: "4:8: warning: unused variable `hf`", outcome: "axioms", audit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			prelude := header
			if tc.name == "negated" {
				prelude = "import Lean\n"
			}
			req := checkRequest{Text: prelude + tc.target + "\n", Decl: "foo"}
			auditCalls := 0
			run := func(_ context.Context, _, file string) (string, string, int, error) {
				if tc.sorry {
					if filepath.Base(file) != "SorryGoals.lean" {
						t.Fatalf("expected sorry goals runner, got %s", file)
					}
				} else if filepath.Base(file) != "Check.lean" {
					t.Fatalf("expected check runner, got %s", file)
				}
				source, err := os.ReadFile(filepath.Join(work, "Check.lean"))
				if err != nil || string(source) != req.Text {
					t.Fatalf("check input changed: %q, %v", source, err)
				}
				return tc.stdout, strings.ReplaceAll(tc.stderr, "/tmp/check/Check.lean", file), tc.code, nil
			}
			audit := func(_ context.Context, _, file string) (string, string, int, error) {
				auditCalls++
				source, err := os.ReadFile(file)
				if err != nil || filepath.Base(file) != "Axioms.lean" || !strings.HasPrefix(string(source), req.Text+"\n") ||
					!strings.Contains(string(source), "set_option pp.fullNames true in #print axioms foo\n") {
					t.Fatalf("unexpected axiom input: %s %q %v", file, source, err)
				}
				report := noAxiomsReport
				if tc.name == "sorryAx" {
					report = "'foo' depends on axioms: [sorryAx]"
				}
				return fakeAxiomOutput(t, file, report), "", 0, nil
			}
			a := len(prelude)
			proofStart := a + strings.Index(tc.target, ":=") + 2
			got := checkLeanFiles(context.Background(), run, audit, work, req, a, proofStart, tc.sorry, checkResult{}, "base", "toolchain")
			wantAccepted := tc.outcome == "accepted"
			if got.Accepted != wantAccepted || got.Outcome != tc.outcome || got.ErrorCount != tc.errors {
				t.Fatalf("accepted=%t outcome=%s errors=%d, want accepted=%t outcome=%s errors=%d (prefix=%q region=%q)",
					got.Accepted, got.Outcome, got.ErrorCount, wantAccepted, tc.outcome, tc.errors, got.Prefix, got.Region)
			}
			if got.Prefix != tc.prefix || (tc.outcome != "axioms" && got.Region != tc.region) ||
				(tc.outcome == "axioms" && !strings.Contains(got.Region, "depends on axioms: [sorryAx]")) {
				t.Fatalf("prefix=%q region=%q, want prefix=%q region=%q", got.Prefix, got.Region, tc.prefix, tc.region)
			}
			if (auditCalls == 1) != tc.audit || auditCalls > 1 {
				t.Fatalf("audit calls=%d, want audit=%t", auditCalls, tc.audit)
			}
			if wantAccepted {
				assertNodeVerdict(t, got, []string{}, noAxiomsReport, "base", "toolchain")
			}
		})
	}
}
