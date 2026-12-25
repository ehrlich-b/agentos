package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLeanJailPolicy(t *testing.T) {
	t.Setenv("AGENTOS_LEAN_AS_BYTES", "")
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	base, elan, work := filepath.Join(dir, "project"), filepath.Join(dir, "elan"), filepath.Join(dir, "check")
	for _, p := range []string{base, elan, work} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	env := filepath.Join(dir, "env.sh")
	if err := os.WriteFile(env, []byte("true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "Check.lean"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := newLeanJailConfig(base, env, elan, nil, "2s")
	if err != nil {
		t.Fatal(err)
	}
	args, err := cfg.args(work, filepath.Join(work, "Check.lean"))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, "\x00")
	for _, want := range []string{"--clearenv", "--cap-drop\x00ALL", "--unshare-all", "--new-session", "--die-with-parent", "--tmpfs\x00/tmp", "--ro-bind\x00" + base + "\x00" + base, "--ro-bind\x00" + elan + "\x00" + elan, "--ro-bind\x00" + env + "\x00" + env, "--bind\x00" + work + "\x00" + work, "--as=34359738368"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %q", want, args)
		}
	}
	if strings.Contains(joined, "--nproc") {
		t.Fatal("per-UID process limit must not be set")
	}
	if strings.Contains(joined, "--ro-bind\x00/\x00/") {
		t.Fatal("host root is mounted")
	}
	if strings.Index(joined, "--tmpfs\x00/tmp") > strings.Index(joined, "--ro-bind\x00"+base+"\x00"+base) {
		t.Fatal("private tmpfs must be mounted before project paths under /tmp")
	}
	if cfg.timeout != 2*time.Second {
		t.Fatalf("timeout: %v", cfg.timeout)
	}
	if _, err := cfg.args(work, filepath.Join(dir, "outside")); err == nil {
		t.Fatal("accepted file outside check directory")
	}
	if _, err := newLeanJailConfig(base, env, "/", nil, "2s"); err == nil {
		t.Fatal("accepted root as toolchain")
	}
	if _, err := newLeanJailConfig(base, env, elan, nil, "0s"); err == nil {
		t.Fatal("accepted zero timeout")
	}
	if _, err := newLeanJailConfig(base, env, elan, []string{"relative"}, "2s"); err == nil {
		t.Fatal("accepted a relative cache path")
	}
	for _, tc := range []struct {
		value, want string
		invalid     bool
	}{
		{value: "17179869184", want: "--as=17179869184"},
		{value: "0"},
		{value: "-1", invalid: true},
		{value: "invalid", invalid: true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("AGENTOS_LEAN_AS_BYTES", tc.value)
			cfg, err := newLeanJailConfig(base, env, elan, nil, "2s")
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "AGENTOS_LEAN_AS_BYTES") {
					t.Fatalf("invalid override: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			args, err := cfg.args(work, filepath.Join(work, "Check.lean"))
			if err != nil {
				t.Fatal(err)
			}
			joined := strings.Join(args, "\x00")
			if tc.want != "" && !strings.Contains(joined, tc.want) || tc.want == "" && strings.Contains(joined, "/usr/bin/prlimit") {
				t.Fatalf("unexpected limit arguments: %q", args)
			}
		})
	}
}

func TestLeanJailOutputCap(t *testing.T) {
	w := &leanOutput{limit: 4}
	if n, err := w.Write([]byte("ab")); n != 2 || err != nil {
		t.Fatalf("write: %d %v", n, err)
	}
	if n, err := (leanStderr{w}).Write([]byte("cdef")); n != 4 || err != nil {
		t.Fatalf("write stderr: %d %v", n, err)
	}
	if w.stdout.String() != "ab" || w.stderr.String() != "cd" || !w.exceeded {
		t.Fatalf("stdout: %q, stderr: %q, exceeded %v", w.stdout.String(), w.stderr.String(), w.exceeded)
	}
}

func TestLeanJailDeadlineReported(t *testing.T) {
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
	n.run = func(context.Context, string, string) (string, string, int, error) {
		return "", "", -1, fmt.Errorf("Lean check interrupted: %w", context.DeadlineExceeded)
	}
	result, err := n.check(context.Background(), checkRequest{Text: "theorem foo : True := by\n  trivial\n", Decl: "foo"})
	if err != nil || !result.Timeout || result.Outcome != "infra_error" {
		t.Fatalf("timeout result: %+v, %v", result, err)
	}
}

func requireLeanJail(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skipf("Linux user and mount namespaces required; running on %s", runtime.GOOS)
	}
	for _, name := range []string{"bwrap", "prlimit", "nice", "bash"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("Linux jail test requires %s: %v", name, err)
		}
	}
	probe := exec.Command("bwrap", "--unshare-all", "--ro-bind", "/", "/", "--", "/bin/true")
	if out, err := probe.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "Operation not permitted") || strings.Contains(string(out), "No permissions") || strings.Contains(string(out), "not allowed") {
			t.Skipf("Linux namespaces unavailable: %s (%v)", strings.TrimSpace(string(out)), err)
		}
		t.Fatalf("namespace probe: %s (%v)", out, err)
	}
}

func TestNodeVerdictWithRealLean(t *testing.T) {
	requireLeanJail(t)
	elan, err := exec.LookPath("elan")
	if err != nil {
		t.Skipf("elan unavailable: %v", err)
	}
	installed, err := exec.Command(elan, "toolchain", "list").Output()
	if err != nil {
		t.Fatal(err)
	}
	toolchains := strings.Fields(string(installed))
	if len(toolchains) == 0 || strings.HasPrefix(string(installed), "no installed toolchains") {
		t.Skip("no installed Lean toolchain")
	}
	toolchain := toolchains[0]
	version, err := exec.Command(elan, "run", toolchain, "lean", "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("installed toolchain %s: %s (%v)", toolchain, version, err)
	}
	dir := t.TempDir()
	base, work, env := filepath.Join(dir, "base"), filepath.Join(dir, "work"), filepath.Join(dir, "env.sh")
	for _, p := range []string{base, work} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for file, contents := range map[string]string{
		env:                                   "true\n",
		filepath.Join(base, "lakefile.toml"):  `name = "verdict_fixture"` + "\n",
		filepath.Join(base, "lean-toolchain"): toolchain + "\n",
		filepath.Join(base, "BASE_SHA"):       testBaseSHA + "\n",
	} {
		if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Prepare the dependency-free project before mounting it read-only.
	prepare := exec.Command(elan, "run", toolchain, "lake", "update")
	prepare.Dir = base
	if output, err := prepare.CombinedOutput(); err != nil {
		t.Fatalf("prepare Lean project: %s (%v)", output, err)
	}
	// Leave headroom for cold reads of the installed toolchain on a loaded host.
	t.Setenv("AGENTOS_LEAN_TIMEOUT", "5m")
	run, err := makeLeanRunner(base, env)
	if err != nil {
		t.Fatal(err)
	}
	checkedRun := func(ctx context.Context, work, file string) (string, string, int, error) {
		if filepath.Base(file) == "Axioms.lean" {
			source, err := os.ReadFile(file)
			if err != nil || !strings.Contains(string(source), "\nset_option pp.privateNames true in\nset_option pp.fullNames true in #print axioms foo\n") {
				t.Fatalf("missing axiom query: %v", err)
			}
		}
		return run(ctx, work, file)
	}
	n := &leanNode{work: work, run: checkedRun, secret: "test-secret", slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
	if err := n.loadProvenance(base); err != nil {
		t.Fatal(err)
	}
	t.Logf("Lean checker toolchain: %s", n.toolchain)
	// Use the core definitions needed by the proofs and the server's IO markers.
	const imports = "prelude\nimport Init.System.IO\n\n"
	for _, tc := range nodeVerdictProofs {
		t.Run(tc.name, func(t *testing.T) {
			result := nodeVerdictRequest(t, n, imports+tc.text)
			assertNodeVerdict(t, result, tc.axioms, tc.report, testBaseSHA, strings.TrimSpace(string(version)))
		})
	}
}

func TestLeanJailNamespaces(t *testing.T) {
	requireLeanJail(t)
	dir := t.TempDir()
	base, elan, work := filepath.Join(dir, "project"), filepath.Join(dir, "elan"), filepath.Join(dir, "check")
	for _, p := range []string{base, filepath.Join(elan, "bin"), work} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	env, file, hidden := filepath.Join(dir, "env.sh"), filepath.Join(work, "Check.lean"), filepath.Join(dir, "hidden")
	for _, p := range []string{env, file, hidden} {
		if err := os.WriteFile(p, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(env, []byte("true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	lake := filepath.Join(elan, "bin", "lake")
	script := fmt.Sprintf("#!/bin/bash\necho visible-root:; ls -a /\necho process-limit:$(ulimit -u)\necho address-limit-kib:$(ulimit -v)\necho jail-stderr-line >&2\n[ ! -e %s ] && echo hidden-denied\n! touch %s 2>/dev/null && echo project-readonly\ntouch %s && echo work-write\n[ -z \"$JAIL_CANARY\" ] && echo env-clean\n", quoteJailShell(hidden), quoteJailShell(filepath.Join(base, "forbidden")), quoteJailShell(filepath.Join(work, "allowed")))
	if err := os.WriteFile(lake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ELAN_HOME", elan)
	t.Setenv("AGENTOS_LEAN_TIMEOUT", "5s")
	t.Setenv("AGENTOS_LEAN_READONLY_PATHS", "")
	t.Setenv("AGENTOS_LEAN_AS_BYTES", "")
	t.Setenv("JAIL_CANARY", "private")
	run, err := makeLeanRunner(base, env)
	if err != nil {
		t.Fatal(err)
	}
	out, stderr, code, err := run(context.Background(), work, file)
	if err != nil || code != 0 {
		t.Fatalf("jail: exit %d, %v: %s", code, err, out)
	}
	if strings.TrimSpace(stderr) != "jail-stderr-line" {
		t.Fatalf("stderr: %q", stderr)
	}
	t.Logf("jail visibility and limits:\n%s", out)
	for _, want := range []string{"visible-root:", "address-limit-kib:33554432", "hidden-denied", "project-readonly", "work-write", "env-clean"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in %q", want, out)
		}
	}
	if err := os.WriteFile(lake, []byte("#!/bin/sh\nwhile :; do echo flood; done\n"), 0700); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = run(context.Background(), work, file)
	if err == nil || !strings.Contains(err.Error(), "output exceeded") {
		t.Fatalf("output cap: %v", err)
	}
	if err := os.WriteFile(lake, []byte("#!/bin/sh\nsleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTOS_LEAN_TIMEOUT", "200ms")
	run, err = makeLeanRunner(base, env)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, _, _, err = run(context.Background(), work, file)
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("timeout: %v after %v", err, time.Since(start))
	}
}
