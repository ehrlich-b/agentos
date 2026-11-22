//go:build darwin

package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Include diagnostics even when the child exits successfully but a later
// assertion fails. TempDir cleanups run after this cleanup.
func sandboxFailureDiagnostics(t *testing.T, out string, output *[]byte) {
	t.Helper()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		t.Logf("child combined output:\n%s", *output)
		for _, name := range []string{"journal.jsonl", "status.json"} {
			data, err := os.ReadFile(filepath.Join(out, name))
			if err != nil {
				t.Logf("%s: %v", name, err)
				continue
			}
			if name == "journal.jsonl" {
				lines := bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n"))
				if len(lines) > 30 {
					lines = lines[len(lines)-30:]
				}
				data = bytes.Join(lines, []byte("\n"))
			}
			label := name
			if name == "journal.jsonl" {
				label += " (last 30 lines)"
			}
			t.Logf("%s:\n%s", label, data)
		}
	})
}

// Preserve the exact profile after a failure; t.TempDir would remove the evidence.
func sandboxProfileCapture(t *testing.T) string {
	t.Helper()
	f, err := os.CreateTemp("", "agentos-sandbox-profile-*.sb")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	path := f.Name()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("sandbox profile: %s (empty if profile generation did not complete)", path)
		} else {
			os.Remove(path)
		}
	})
	return path
}

func TestSandboxPolicyValidation(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"tasks", "image", "key", "node"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	o := runOptions{tasks: filepath.Join(dir, "tasks"), image: filepath.Join(dir, "image"), keyFile: filepath.Join(dir, "key"), nodeSecretFile: filepath.Join(dir, "node"), out: filepath.Join(dir, "out"), leanURL: "http://127.0.0.1:18471", baseURL: "https://example.invalid"}
	if _, err := prepareSandbox(o, []string{"192.0.2.9"}); err != nil {
		t.Fatal(err)
	}
	local := o
	local.baseURL = "http://127.0.0.1:8000/v1"
	local.keyFile = ""
	if plan, err := prepareSandbox(local, []string{"127.0.0.1"}); err != nil || len(plan.inputs) != 3 {
		t.Fatalf("keyless vLLM sandbox: inputs=%d err=%v", len(plan.inputs), err)
	}
	bad := o
	bad.ssh = "host"
	if _, err := prepareSandbox(bad, []string{"192.0.2.9"}); err == nil || !strings.Contains(err.Error(), "lean-ssh") {
		t.Fatalf("ssh accepted: %v", err)
	}
	bad = o
	bad.leanURL = "http://192.0.2.1:18471"
	if _, err := prepareSandbox(bad, []string{"192.0.2.9"}); err == nil {
		t.Fatal("remote node accepted")
	}
	bad = o
	bad.out = dir
	if _, err := prepareSandbox(bad, []string{"192.0.2.9"}); err == nil {
		t.Fatal("output enclosing inputs accepted")
	}
}

func TestSandboxEnforcement(t *testing.T) {
	if os.Getenv("AGENTOS_SANDBOX_PROBE") == "1" {
		if _, err := os.ReadFile(os.Getenv("PROBE_ALLOWED")); err != nil {
			t.Fatal(err)
		}
		if _, err := os.ReadFile(os.Getenv("PROBE_DENIED")); err == nil {
			t.Fatal("read outside allow list succeeded")
		}
		if err := os.MkdirAll(filepath.Dir(os.Getenv("PROBE_OUT")), 0700); err != nil {
			t.Fatalf("create nested output directory: %v", err)
		}
		if err := os.WriteFile(os.Getenv("PROBE_OUT"), []byte("ok"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(os.Getenv("PROBE_BADWRITE"), []byte("bad"), 0600); err == nil {
			t.Fatal("write outside allow list succeeded")
		}
		if err := os.WriteFile(filepath.Join(os.Getenv("TMPDIR"), "test"), []byte("ok"), 0600); err != nil {
			t.Fatalf("private temp write: %v", err)
		}
		if err := exec.Command("/usr/bin/true").Run(); err == nil {
			t.Fatal("external process execution succeeded")
		}
		c, err := net.Dial("tcp", os.Getenv("PROBE_ALLOWED_NET"))
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
		c, err = net.Dial("tcp", os.Getenv("PROBE_ALLOWED_NODE"))
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
		c, err = net.Dial("tcp", os.Getenv("PROBE_DENIED_NET"))
		if err == nil {
			c.Close()
			t.Fatal("network outside allow list succeeded")
		}
		return
	}
	probe := exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true")
	if out, err := probe.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "Operation not permitted") {
			t.Skipf("cannot nest sandbox-exec in this environment: %s", strings.TrimSpace(string(out)))
		}
		t.Fatalf("sandbox-exec probe failed: %v: %s", err, out)
	}
	allowed, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer allowed.Close()
	node, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	denied, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer denied.Close()
	dir := t.TempDir()
	outdir := filepath.Join(dir, "out")
	if err := os.Mkdir(outdir, 0700); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(dir, "good")
	bad := filepath.Join(dir, "bad")
	for _, p := range []string{good, bad} {
		if err := os.WriteFile(p, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err = canonicalExisting(exe)
	if err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(dir, "private")
	if err := os.Mkdir(temp, 0700); err != nil {
		t.Fatal(err)
	}
	_, allowedPort, err := net.SplitHostPort(allowed.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, nodePort, err := net.SplitHostPort(node.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	profile, err := sandboxProfile(exe, []string{good}, outdir, temp, allowedPort, nodePort)
	if err != nil {
		t.Fatal(err)
	}
	profilePath := sandboxProfileCapture(t)
	if err := os.WriteFile(profilePath, []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/usr/bin/sandbox-exec", "-p", profile, exe, "-test.run=^TestSandboxEnforcement$")
	cmd.Env = append(os.Environ(), "AGENTOS_SANDBOX_PROBE=1", "PROBE_ALLOWED="+good, "PROBE_DENIED="+bad, "PROBE_OUT="+filepath.Join(outdir, "packets", "task000", "file.lean"), "PROBE_BADWRITE="+filepath.Join(dir, "badwrite"), "PROBE_ALLOWED_NET="+allowed.Addr().String(), "PROBE_ALLOWED_NODE="+node.Addr().String(), "PROBE_DENIED_NET="+denied.Addr().String(), "TMPDIR="+temp)
	var output []byte
	sandboxFailureDiagnostics(t, outdir, &output)
	if output, err = cmd.CombinedOutput(); err != nil {
		t.Fatalf("sandbox enforcement: %v", err)
	}
}

func sandboxModelServer(handler http.Handler) *httptest.Server {
	server := httptest.NewUnstartedServer(handler)
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetHTTP1(true)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	return server
}

func TestSandboxRunIntegration(t *testing.T) {
	probe := exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true")
	if data, err := probe.CombinedOutput(); err != nil {
		if strings.Contains(string(data), "Operation not permitted") {
			t.Skipf("cannot nest sandbox-exec in this environment: %s", strings.TrimSpace(string(data)))
		}
		t.Fatalf("sandbox-exec probe failed: %v: %s", err, data)
	}
	model := sandboxModelServer(newFakeAPI(nil, fakeChaos{}))
	defer model.Close()
	node := httptest.NewServer(fakeLean())
	defer node.Close()
	image, key, tasks := integrationFixtures(t, 1)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("test-only-node-secret-0123456789abcdef"), 0600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	bin := filepath.Join(t.TempDir(), "agentos")
	build := exec.Command("go", "build", "-o", bin, ".")
	if data, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, data)
	}
	profilePath := sandboxProfileCapture(t)
	cmd := exec.Command(bin, "run", "--tasks", tasks, "--image", image, "--out", out, "--lanes", "1", "--attempts", "1", "--max-tokens", "1024", "--max-turns", "10", "--budget-usd", "1", "--key-file", key, "--node-secret-file", secret, "--base-url", model.URL, "--lean-url", node.URL, "--allow-peak")
	cmd.Env = append(os.Environ(), "AGENTOS_SANDBOX_DEBUG_PROFILE="+profilePath)
	var output []byte
	sandboxFailureDiagnostics(t, out, &output)
	output, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("sandboxed run: %v", runErr)
	}
	data, err := os.ReadFile(filepath.Join(out, "packets", "task000", "file.lean"))
	if err != nil || !strings.Contains(string(data), "trivial") {
		t.Fatalf("missing accepted packet: %v: %s", err, data)
	}
}

func TestGenerateSandboxIntegration(t *testing.T) {
	probe := exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true")
	if data, err := probe.CombinedOutput(); err != nil {
		if strings.Contains(string(data), "Operation not permitted") {
			t.Skipf("cannot nest sandbox-exec in this environment: %s", strings.TrimSpace(string(data)))
		}
		t.Fatalf("sandbox-exec probe failed: %v: %s", err, data)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("local sockets unavailable: %v", err)
	}
	listener.Close()
	dir := t.TempDir()
	tau := filepath.Join(dir, "tau", "TauCeti")
	mathlib := filepath.Join(dir, "mathlib", "Mathlib")
	for _, d := range []string{tau, mathlib} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for p, text := range map[string]string{filepath.Join(tau, "Base.lean"): "module\n-- tau fixture\n", filepath.Join(mathlib, "Base.lean"): "module\n-- mathlib fixture\n"} {
		if err := os.WriteFile(p, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	image := filepath.Join(dir, "image.tar.gz")
	if err := buildImage(image, []string{"tauceti=" + filepath.Dir(tau), "mathlib=" + filepath.Dir(mathlib)}); err != nil {
		t.Fatal(err)
	}
	items := filepath.Join(dir, "items.jsonl")
	item := `{"id":"N-fixture","status":"open","lean_home":"TauCeti/Algebra/Generated/Fixture.lean","roadmap_refs":["roadmap:1"],"problems":[{"sketch":"result"}]}` + "\n"
	if err := os.WriteFile(items, []byte(item), 0600); err != nil {
		t.Fatal(err)
	}
	key, secret := filepath.Join(dir, "key"), filepath.Join(dir, "secret")
	const nodeSecret = "test-only-node-secret-0123456789abcdef"
	if err := os.WriteFile(key, []byte("test-key"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte(nodeSecret), 0600); err != nil {
		t.Fatal(err)
	}
	problem := "module\npublic import TauCeti.Base\nnamespace TauCeti.Algebra.Generated\n/-- N-fixture roadmap:1 -/\ntheorem sandboxGenerated : Nat → Nat := sorry\n"
	var rules []fakeRule
	add := func(tool string, args any) {
		raw, _ := json.Marshal(args)
		rules = append(rules, fakeRule{Turn: len(rules) + 1, Tool: tool, Arguments: raw})
	}
	add("bash", map[string]any{"command": "cat TauCeti/Base.lean /work/mathlib/Mathlib/Base.lean && cd TauCeti/Algebra/Generated && cat > problem.lean <<'EOF'\n" + problem + "EOF"})
	add("lean_elab", map[string]any{"path": "problem.lean", "decl": "sandboxGenerated"})
	add("submit_problem", map[string]any{"path": "/work/tauceti/TauCeti/Algebra/Generated/problem.lean", "decl": "sandboxGenerated", "sketch_index": 0, "difficulty": "medium", "ladder_position": 0})
	add("finish", map[string]any{"summary": "done"})
	model := sandboxModelServer(newFakeAPI(rules, fakeChaos{}))
	defer model.Close()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-AgentOS-Secret") != nodeSecret {
			http.Error(w, "secret", http.StatusUnauthorized)
			return
		}
		var req checkRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !strings.Contains(req.Text, "sandboxGenerated") {
			http.Error(w, "missing generated file", http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/elab" {
			_ = json.NewEncoder(w).Encode(elabResult{Outcome: "sorry_only"})
			return
		}
		_ = json.NewEncoder(w).Encode(checkResult{Outcome: "error", ErrorCount: 1})
	}))
	defer node.Close()
	bin := filepath.Join(dir, "agentos")
	build := exec.Command("go", "build", "-o", bin, ".")
	if data, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, data)
	}
	out := filepath.Join(dir, "out")
	profilePath := sandboxProfileCapture(t)
	cmd := exec.Command(bin, "generate", "--items", items, "--image", image, "--out", out, "--lanes", "1", "--max-tokens", "1024", "--max-turns", "5", "--budget-usd", "1", "--key-file", key, "--node-secret-file", secret, "--base-url", model.URL, "--lean-url", node.URL, "--allow-peak")
	cmd.Dir = filepath.Dir(dir)
	cmd.Env = append(os.Environ(), "AGENTOS_SANDBOX_DEBUG_PROFILE="+profilePath)
	var output []byte
	sandboxFailureDiagnostics(t, out, &output)
	output, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sandboxed generate: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(out, "tasks-gen.jsonl"))
	if err != nil {
		t.Fatalf("missing submitted problem: %v: %s", err, data)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected one generated task, got %d: %s", len(lines), data)
	}
	var row struct {
		Decl        string `json:"decl"`
		File        string `json:"file"`
		NodeID      string `json:"node_id"`
		SketchIndex *int   `json:"sketch_index"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &row); err != nil || row.Decl != "sandboxGenerated" || row.File != problem || row.NodeID != "N-fixture" || row.SketchIndex == nil || *row.SketchIndex != 0 {
		t.Fatalf("unexpected generated task: %s: %v", data, err)
	}
	journal, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"tau fixture", "mathlib fixture", `"outcome":"finished"`} {
		if !strings.Contains(string(journal), want) {
			t.Fatalf("missing %q in journal: %s", want, journal)
		}
	}
	results := make(map[string]string)
	for _, line := range bytes.Split(bytes.TrimSpace(journal), []byte("\n")) {
		var entry struct {
			Event  string `json:"event"`
			Tool   string `json:"tool"`
			Result string `json:"result"`
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatalf("invalid journal entry: %v: %s", err, line)
		}
		if entry.Event == "tool" {
			results[entry.Tool] = entry.Result
		}
	}
	var elaboration elabResult
	if err := json.Unmarshal([]byte(results["lean_elab"]), &elaboration); err != nil || elaboration.Outcome != "sorry_only" {
		t.Fatalf("lean_elab result: %q: %v", results["lean_elab"], err)
	}
	if results["submit_problem"] != "accepted" {
		t.Fatalf("submit_problem result: %q", results["submit_problem"])
	}
}

func TestSandboxProfileResolvesSymlinks(t *testing.T) {
	root, err := canonicalExisting(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(root, "real")
	alias := filepath.Join(root, "alias")
	if err := os.Mkdir(real, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"exe", "tasks", "image", "key", "secret"} {
		if err := os.WriteFile(filepath.Join(real, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"out", "temp"} {
		if err := os.Mkdir(filepath.Join(real, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var inputs []string
	for _, name := range []string{"tasks", "image", "key", "secret"} {
		inputs = append(inputs, filepath.Join(alias, name))
	}
	profile, err := sandboxProfile(filepath.Join(alias, "exe"), inputs, filepath.Join(alias, "out"), filepath.Join(alias, "temp"), "443", "1234")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"exe", "tasks", "image", "key", "secret", "out", "temp"} {
		if !strings.Contains(profile, sbQuote(filepath.Join(real, name))) {
			t.Errorf("profile missing resolved %s", name)
		}
	}
	if strings.Contains(profile, alias) {
		t.Fatalf("profile contains unresolved symlink: %s", profile)
	}
	if _, err := sandboxProfile(filepath.Join(alias, "exe"), inputs, alias, filepath.Join(alias, "temp"), "443", "1234"); err == nil {
		t.Fatal("symlinked output enclosing inputs accepted")
	}
	if _, err := sandboxProfile(filepath.Join(alias, "missing"), inputs, filepath.Join(alias, "out"), filepath.Join(alias, "temp"), "443", "1234"); err == nil {
		t.Fatal("missing executable accepted")
	}
}

func TestSandboxPinnedModelClient(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("local sockets unavailable: %v", err)
	}
	l.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://example.invalid/", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer server.Close()
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	o := runOptions{baseURL: server.URL}
	if err := configureSandboxClients(&o, sandboxNetwork{Host: host, Port: port, IPs: []string{host}, Roots: cert}); err != nil {
		t.Fatal(err)
	}
	resp, err := o.modelHTTP.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %s", resp.Status)
	}
	if _, err = o.modelHTTP.Get(server.URL + "/redirect"); err == nil || !strings.Contains(err.Error(), "redirects disabled") {
		t.Fatalf("redirect accepted: %v", err)
	}
	if _, err = o.modelHTTP.Get("https://example.invalid:" + port); err == nil || !strings.Contains(err.Error(), "endpoint denied") {
		t.Fatalf("other host accepted: %v", err)
	}
}

func TestSandboxPinnedLoopbackHTTP1(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("local sockets unavailable: %v", err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.Proto)
	}))
	server.Listener.Close()
	server.Listener = l
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetHTTP1(true)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()
	host, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	roots, err := os.ReadFile("/etc/ssl/cert.pem")
	if err != nil {
		t.Fatal(err)
	}
	o := runOptions{baseURL: server.URL}
	if err := configureSandboxClients(&o, sandboxNetwork{Host: host, Port: port, IPs: []string{host}, Roots: roots}); err != nil {
		t.Fatal(err)
	}
	resp, err := o.modelHTTP.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || string(data) != "HTTP/1.1" {
		t.Fatalf("loopback response %q: %v", data, err)
	}
}

func TestSandboxProfileAndClientRules(t *testing.T) {
	t.Setenv("AGENTOS_SANDBOX_DEBUG", "")
	dir, err := canonicalExisting(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "bin")
	input := filepath.Join(dir, `with"quote`)
	out := filepath.Join(dir, "output")
	temp := filepath.Join(dir, "temp")
	for _, p := range []string{exe, input} {
		if err := os.WriteFile(p, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{out, temp} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	profile, err := sandboxProfile(exe, []string{input}, out, temp, "443", "1234")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(profile, "(debug deny)") {
		t.Error("debug logging enabled by default")
	}
	if !strings.Contains(profile, `(allow file-read-data (literal "/"))`) {
		t.Error("profile missing root directory read needed by dyld")
	}
	t.Setenv("AGENTOS_SANDBOX_DEBUG", "1")
	debugProfile, err := sandboxProfile(exe, []string{input}, out, temp, "443", "1234")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(debugProfile, "(debug deny)") {
		t.Error("debug profile missing denial logging")
	}
	for _, path := range []string{"/var", "/tmp", "/etc"} {
		if !strings.Contains(profile, "(allow file-read-metadata (literal "+sbQuote(path)+"))") {
			t.Errorf("profile missing metadata rule for %s", path)
		}
	}
	for _, expected := range []string{"(deny default)", "(literal " + sbQuote(input) + ")", "(subpath " + sbQuote(out) + ")", "(subpath " + sbQuote(temp) + ")", `(remote ip "*:443")`, `(remote ip "localhost:1234")`} {
		if !strings.Contains(profile, expected) {
			t.Errorf("profile missing %q: %s", expected, profile)
		}
	}
	if !strings.Contains(profile, `with\"quote`) {
		t.Error("profile does not escape quotes in paths")
	}
	// Each cache location present on the host must receive the mapping grant.
	for _, name := range []string{"/System/Library/dyld", "/System/Volumes/Preboot/Cryptexes/OS/System/Library/dyld", "/private/var/db/dyld"} {
		path, err := canonicalExisting(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(profile, "(allow file-read* file-map-executable (subpath "+sbQuote(path)+"))") {
			t.Errorf("profile missing dyld cache mapping for %s", name)
		}
	}
	runtime, err := sandboxRuntimePaths()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range runtime {
		want := "(allow file-read* file-map-executable (subpath " + sbQuote(path) + "))"
		if !strings.Contains(profile, want) {
			t.Errorf("profile missing runtime mapping rule %q", want)
		}
	}
	if !strings.Contains(profile, "(allow file-map-executable (literal "+sbQuote(exe)+"))") {
		t.Error("profile missing executable mapping rule")
	}
	// Check each generated network filter, rather than unrelated file paths.
	for _, line := range strings.Split(profile, "\n") {
		if !strings.Contains(line, "(remote ip ") {
			continue
		}
		var address string
		if _, err := fmt.Sscanf(line, "(allow network-outbound (remote ip %q))", &address); err != nil {
			t.Fatalf("invalid network filter %q: %v", line, err)
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil || net.ParseIP(host) != nil || (host != "*" && host != "localhost") {
			t.Errorf("unsupported network filter host in %q", line)
		}
	}
	roots, err := os.ReadFile("/etc/ssl/cert.pem")
	if err != nil {
		t.Fatal(err)
	}
	o := runOptions{baseURL: "https://model.invalid"}
	if err := configureSandboxClients(&o, sandboxNetwork{Host: "model.invalid", Port: "443", IPs: []string{"192.0.2.1"}, Roots: roots}); err != nil {
		t.Fatal(err)
	}
	tr := o.modelHTTP.Transport.(*http.Transport)
	if tr.Proxy != nil {
		t.Fatal("proxy enabled")
	}
	if _, err := tr.DialContext(context.Background(), "tcp", "other.invalid:443"); err == nil || !strings.Contains(err.Error(), "endpoint denied") {
		t.Fatalf("unexpected endpoint allowed: %v", err)
	}
}

func TestPlanSandboxProfileOnlyAddsLiteralCredentials(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "agentos")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	temp := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base, err := sandboxProfile(exe, nil, out, temp, "443", "18471")
	if err != nil {
		t.Fatal(err)
	}
	profile, err := planSandboxProfile(base, home, out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(profile, base) {
		t.Fatal("baseline profile changed")
	}
	otherProfile, err := sandboxProfile(exe, nil, out, temp, "443", "18471")
	if err != nil || otherProfile != base {
		t.Fatalf("other provider profile changed: %v", err)
	}
	canonical, err := canonicalExisting(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"openai-plan.json", "openai-plan.json.lock", "openai-plan.json.tmp"} {
		want := "(allow file-read* file-write* (literal " + sbQuote(filepath.Join(canonical, name)) + "))"
		if !strings.Contains(profile, want) {
			t.Errorf("missing %s", want)
		}
	}
	host := "(allow file-read* (literal " + sbQuote(filepath.Join(canonical, "openai-host-id")) + "))"
	if !strings.Contains(profile, host) || strings.Contains(profile, "(subpath "+sbQuote(canonical)) {
		t.Fatal("invalid credential grants")
	}
	if _, err = planSandboxProfile(base, home, home); err == nil {
		t.Fatal("credential directory exposed via output")
	}
}

func TestSandboxPlanWebSocketPinnedConnection(t *testing.T) {
	if os.Getenv("AGENTOS_SANDBOX_WS_PROBE") == "1" {
		o := runOptions{provider: "openai-plan", baseURL: os.Getenv("PROBE_WS_ENDPOINT"), lanes: 1}
		if err := sandboxClients(&o); err != nil {
			t.Fatal(err)
		}
		client := newModelClient(o.baseURL, "")
		client.client = o.modelHTTP
		if err := client.configurePlan(o); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		response, err := wsRequest(client.plan, ctx, []json.RawMessage{planMessage("user", "hello")})
		if err != nil || response.responseID != "ok" {
			t.Fatalf("sandboxed WebSocket response: %+v %v", response, err)
		}
		return
	}
	probe := exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true")
	if data, err := probe.CombinedOutput(); err != nil {
		if strings.Contains(string(data), "Operation not permitted") {
			t.Skipf("cannot nest sandbox-exec in this environment: %s", strings.TrimSpace(string(data)))
		}
		t.Fatalf("sandbox-exec probe failed: %v: %s", err, data)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("local sockets unavailable: %v", err)
	}
	cert, _, der := planTestCertificate(t)
	serverErrors := make(chan error, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.ServerName != "model.example" || r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer access" {
			serverErrors <- fmt.Errorf("unexpected TLS or handshake: %s %s", r.Host, r.URL.Path)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			serverErrors <- err
			return
		}
		defer conn.Close()
		sum := sha1.Sum([]byte(r.Header.Get("Sec-Websocket-Key") + wsGUID))
		_, err = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(sum[:]))
		if err == nil {
			err = rw.Flush()
		}
		if err != nil {
			serverErrors <- err
			return
		}
		f := &wsFake{conn, rw.Reader}
		op, body, err := f.read()
		if err == nil && (op != 1 || !bytes.Contains(body, []byte(`"response.create"`))) {
			err = fmt.Errorf("invalid WebSocket request: %s", body)
		}
		if err == nil {
			err = f.write(1, true, completed("ok"))
		}
		serverErrors <- err
	}))
	server.Listener.Close()
	server.Listener = listener
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	server.StartTLS()
	defer server.Close()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	temp := filepath.Join(dir, "temp")
	for _, path := range []string{out, temp} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	home := filepath.Join(out, "home")
	planTestCredentials(t, home)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	profile, err := sandboxProfile(exe, nil, out, temp, port, port)
	if err != nil {
		t.Fatal(err)
	}
	readFD, writeFD, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readFD.Close()
	cfg := sandboxNetwork{Host: "model.example", Port: port, IPs: []string{"127.0.0.1"}, Roots: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
	if err := json.NewEncoder(writeFD).Encode(cfg); err != nil {
		t.Fatal(err)
	}
	if err := writeFD.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/usr/bin/sandbox-exec", "-p", profile, exe, "-test.run=^TestSandboxPlanWebSocketPinnedConnection$")
	cmd.Env = []string{"HOME=" + home, "TMPDIR=" + temp, "AGENTOS_SANDBOX_NETWORK_FD=3", "AGENTOS_SANDBOX_WS_PROBE=1", "PROBE_WS_ENDPOINT=https://model.example:" + port + "/v1"}
	cmd.ExtraFiles = []*os.File{readFD}
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sandboxed WebSocket: %v: %s", err, output)
	}
	select {
	case err := <-serverErrors:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sandboxed client did not complete its exchange with the fake server")
	}
}

func TestSandboxPinsEachNamedBackend(t *testing.T) {
	roots, err := os.ReadFile("/etc/ssl/cert.pem")
	if err != nil {
		t.Fatal(err)
	}
	o := runOptions{lanes: 4}
	cfg := sandboxNetwork{Roots: roots, Backends: map[string]sandboxEndpoint{
		"local": {Host: "127.0.0.1", Port: "18431", IPs: []string{"127.0.0.1"}, KeyFile: "none"},
		"other": {Host: "127.0.0.1", Port: "18432", IPs: []string{"127.0.0.1"}, KeyFile: "/absolute/key"},
	}}
	if err := configureSandboxClients(&o, cfg); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, addr, other, key string }{
		{"local", "127.0.0.1:18431", "127.0.0.1:18432", "none"},
		{"other", "127.0.0.1:18432", "127.0.0.1:18431", "/absolute/key"},
	} {
		settings := o
		settings.baseURL = "http://" + tc.addr
		if err := o.sandboxBackend(tc.name, &settings); err != nil || settings.keyFile != tc.key {
			t.Fatalf("configure %s: key %q, error %v", tc.name, settings.keyFile, err)
		}
		tr := settings.modelHTTP.Transport.(*http.Transport)
		if _, err := tr.DialContext(context.Background(), "tcp", tc.other); err == nil || !strings.Contains(err.Error(), "endpoint denied") {
			t.Fatalf("%s dial to %s: %v", tc.name, tc.other, err)
		}
		settings.baseURL = "http://" + tc.other
		if err := o.sandboxBackend(tc.name, &settings); err == nil {
			t.Fatalf("%s accepted different backend URL", tc.name)
		}
	}
}
