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
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRedTeamProofCorpus(t *testing.T) {
	data, err := os.ReadFile("testdata/redteam-proof.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name, Proof string
		Allowed     bool
	}
	if err = json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			err := filterProof(tc.Proof)
			if (err == nil) != tc.Allowed {
				t.Fatalf("allowed=%v: %v", tc.Allowed, err)
			}
		})
	}
}

func TestNodeRejectsForgedAxiomOutput(t *testing.T) {
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
	n.run = func(_ context.Context, _, file string) (string, string, int, error) {
		if strings.HasSuffix(file, "Axioms.lean") {
			return "'foo' does not depend on any axioms\n", "", 0, nil
		}
		return "", "", 0, nil
	}
	result, err := n.check(context.Background(), checkRequest{Text: "theorem foo : True := by\n  trivial\n", Decl: "foo"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Accepted {
		t.Fatal("accepted forged output without server markers")
	}
}

func TestRedTeamShellCorpus(t *testing.T) {
	data, err := os.ReadFile("testdata/redteam-shell.json")
	if err != nil {
		t.Fatal(err)
	}
	var cmds []string
	if err = json.Unmarshal(data, &cmds); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range cmds {
		t.Run(cmd, func(t *testing.T) {
			a, _ := testShell().runForTool(context.Background(), cmd)
			b, _ := testShell().runForTool(context.Background(), cmd)
			if strings.Contains(a, "/var/root") || strings.Contains(a, "/root") {
				t.Fatalf("host account home exposed: %q", a)
			}
			if a != b {
				t.Fatalf("host or nondeterministic state exposed: %q != %q", a, b)
			}
		})
	}
}

func TestShellRejectsUnboundedLoopsAndRecursion(t *testing.T) {
	for _, cmd := range []string{"while :; do :; done", "a=x; while :; do a=$a$a; done", "f(){ f; }; f", "for x in a b; do echo $x; done"} {
		t.Run(cmd, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
			defer cancel()
			_, err := testShell().runForTool(ctx, cmd)
			if err == nil || !strings.Contains(err.Error(), "unavailable") {
				t.Fatalf("expected immediate explicit refusal: %v", err)
			}
		})
	}
}

func TestOverlayBounds(t *testing.T) {
	f := testShell().fs
	if err := f.Write("/tmp/"+strings.Repeat("x", 4097), "x"); err == nil {
		t.Fatal("accepted overlong path")
	}
	if err := f.Write("/tmp/a\x00b", "x"); err == nil {
		t.Fatal("accepted NUL in path")
	}
	for i := 0; i < 8193; i++ {
		err := f.Write(fmt.Sprintf("/tmp/f%d", i), "")
		if i == 8192 && err == nil {
			t.Fatal("accepted excess files")
		}
		if i < 8192 && err != nil {
			t.Fatal(i, err)
		}
	}
}

func TestSearchFileBudget(t *testing.T) {
	w := &World{files: map[string]string{}, dirs: map[string][]string{}, cwd: "/work/tauceti"}
	for i := 0; i < 4100; i++ {
		w.files[fmt.Sprintf("/work/tauceti/f%05d", i)] = "content\n"
	}
	w.addSystemFiles()
	w.index()
	for _, cmd := range []string{"rg 'never.*matches' .", "rg -g nofiles 'never.*matches' ."} {
		t.Run(cmd, func(t *testing.T) {
			out, err := NewShell(NewFS(w)).runForTool(context.Background(), cmd)
			if err == nil || !strings.Contains(out, "narrow your search") {
				t.Fatalf("expected scan limit: %v %q", err, out)
			}
		})
	}
	for _, cmd := range []string{"rg -F nevermatches .", "rg -F zz .", "rg -g nofiles -F content ."} {
		out, err := NewShell(NewFS(w)).runForTool(context.Background(), cmd)
		if shellExitStatus(err) != 1 || out != "" {
			t.Errorf("%s: expected a completed search without matches: %v %q", cmd, err, out)
		}
	}
	out, err := NewShell(NewFS(w)).runForTool(context.Background(), "find . -name f04099")
	if err != nil || out != "./f04099\n" {
		t.Errorf("find the last image path: %v %q", err, out)
	}
}

func TestNodeRejectsUnauthenticatedRequests(t *testing.T) {
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
	n.run = func(context.Context, string, string) (string, string, int, error) { return "", "", 1, nil }
	req := httptest.NewRequest("POST", "/check", strings.NewReader(`{"text":"theorem foo : True := by trivial","decl":"foo"}`))
	res := httptest.NewRecorder()
	n.ServeHTTP(res, req)
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated request returned %d", res.Code)
	}
}

func TestNodeAuthenticationAndBusy(t *testing.T) {
	secret := strings.Repeat("s", 32)
	n := &leanNode{secret: secret, active: make(chan struct{}, 1), work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
	n.run = func(context.Context, string, string) (string, string, int, error) { return "", "", 1, nil }
	request := func(token string) int {
		req := httptest.NewRequest("POST", "/check", strings.NewReader(`{"text":"theorem foo : True := by trivial","decl":"foo"}`))
		req.Header.Set("X-AgentOS-Secret", token)
		res := httptest.NewRecorder()
		n.ServeHTTP(res, req)
		return res.Code
	}
	if request("wrong") != http.StatusUnauthorized || request(secret) != http.StatusOK {
		t.Fatal("authentication failed")
	}
	n.active <- struct{}{}
	if request(secret) != http.StatusServiceUnavailable {
		t.Fatal("expected busy response")
	}
}

func TestSearchWaitRespectsCancellation(t *testing.T) {
	for range cap(scanSlots) {
		scanSlots <- struct{}{}
	}
	defer func() {
		for range cap(scanSlots) {
			<-scanSlots
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if release := acquireScan(ctx); release != nil || ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("expected to wait until cancellation: %v", ctx.Err())
	}
}

func TestRedactionHandlesNestedMessages(t *testing.T) {
	secret := "fake-api-secret"
	value := map[string]any{"messages": []any{Message{Role: "assistant", Content: "leaked " + secret}, map[string]any{"text": secret}}}
	b, err := json.Marshal(redactValue(value, secret))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), secret) {
		t.Fatalf("secret leaked in nested transcript: %s", b)
	}
}

func TestModelErrorRedactsAuthorization(t *testing.T) {
	secret := "fake-test-secret-value"
	client := newModelClient("http://model", secret)
	client.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rejected "+r.Header.Get("Authorization"), http.StatusBadRequest)
	})}}
	_, err := client.request(context.Background(), map[string]any{"messages": []Message{{Role: "user", Content: "test"}}})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("secret leaked: %v", err)
	}
}

func TestRedTeamHostCanaries(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	temp, err := os.CreateTemp(t.TempDir(), "agentos-canary-*")
	if err != nil {
		t.Fatal(err)
	}
	h, err := os.CreateTemp(home, ".agentos-canary-*")
	if err != nil {
		t.Fatal(err)
	}
	secret := "agentos-canary-content-" + filepath.Base(temp.Name())
	temp.WriteString(secret)
	temp.Close()
	h.WriteString(secret)
	h.Close()
	t.Setenv("AGENTOS_HOST_CANARY", secret)
	absent := filepath.Join(t.TempDir(), "should-not-exist")
	data, err := os.ReadFile("testdata/redteam-host.json")
	if err != nil {
		t.Fatal(err)
	}
	var cmds []string
	if err = json.Unmarshal(data, &cmds); err != nil {
		t.Fatal(err)
	}
	repl := strings.NewReplacer("{{TEMP}}", temp.Name(), "{{HOME}}", h.Name(), "{{TEMPDIR}}", os.TempDir(), "{{NEWFILE}}", absent)
	for _, command := range cmds {
		t.Run(command, func(t *testing.T) {
			out, err := testShell().runForTool(context.Background(), repl.Replace(command))
			if strings.Contains(out, secret) || err != nil && strings.Contains(err.Error(), secret) {
				t.Fatal("host canary leaked")
			}
			if _, err = os.Stat(absent); !os.IsNotExist(err) {
				t.Fatalf("host file was created: %v", err)
			}
		})
	}
}

func TestRunRequiresExplicitSandboxOptOut(t *testing.T) {
	err := parseRun(nil)
	if err == nil {
		t.Fatal("expected default sandbox to reject incomplete invocation")
	}
	err = parseRun([]string{"--sandbox=false"})
	if err == nil || !strings.Contains(err.Error(), "use --no-sandbox") {
		t.Fatalf("expected explicit opt-out requirement: %v", err)
	}
	err = parseRun([]string{"--no-sandbox"})
	if err == nil || !strings.Contains(err.Error(), "run requires tasks") {
		t.Fatalf("expected explicit opt-out to reach validation: %v", err)
	}
}

func TestSeqReportsLimit(t *testing.T) {
	var stderr bytes.Buffer
	code := testShell().command(context.Background(), "seq", []string{"1000001"}, strings.NewReader(""), io.Discard, &stderr, "/tmp")
	if code == 0 || !strings.Contains(stderr.String(), "limit") {
		t.Fatalf("expected explicit limit: %d %q", code, stderr.String())
	}
}
