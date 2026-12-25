package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func fakePost(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer test")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func TestFakeAPIValidationAndCache(t *testing.T) {
	api := newFakeAPI(nil, fakeChaos{})
	for _, body := range []string{`{`, `{"messages":[{"role":"tool","tool_call_id":"missing"}]}`, `{"messages":[{"role":"assistant","tool_calls":[{"id":"a"}]} ,{"role":"tool","tool_call_id":"a"}]}`} {
		if got := fakePost(t, api, body).Code; got != 400 {
			t.Fatalf("%s: %d", body, got)
		}
	}
	text := strings.Repeat("prefix", 300)
	request := func(s string) string {
		b, _ := json.Marshal(map[string]any{"messages": []Message{{Role: "system", Content: s}, {Role: "user", Content: "hello"}}})
		return string(b)
	}
	var outputs []Usage
	for _, s := range []string{text, text, "changed" + text} {
		w := fakePost(t, api, request(s))
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		var v struct {
			Usage Usage `json:"usage"`
		}
		if e := json.Unmarshal(w.Body.Bytes(), &v); e != nil {
			t.Fatal(e)
		}
		outputs = append(outputs, v.Usage)
	}
	if outputs[0].PromptCacheHit != 0 || outputs[1].PromptCacheHit < 400 || outputs[2].PromptCacheHit != 0 {
		t.Fatalf("bad cache usage: %+v", outputs)
	}
	r := httptest.NewRequest("POST", "/chat/completions", nil)
	w := httptest.NewRecorder()
	api.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
}
func TestFakeAPIScriptAndChaos(t *testing.T) {
	rule := fakeRule{TaskID: "abc", Turn: 2, LastToolContains: "oops", Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}
	api := newFakeAPI([]fakeRule{rule}, fakeChaos{})
	req := fakeRequest{Messages: []Message{{Role: "user", Content: `Task: {"id":"abc"}`}, {Role: "assistant", Reasoning: "x", ToolCalls: []ToolCall{{ID: "a"}}}, {Role: "tool", ToolCallID: "a", Content: "oops"}}}
	got := api.response(req)
	if len(got.ToolCalls) != 1 || got.ToolCalls[0].Function.Name != "finish" {
		t.Fatal(got)
	}
	if _, e := parseChaos("429=1.2"); e == nil {
		t.Fatal("invalid probability accepted")
	}
	c, e := parseChaos("429=1")
	if e != nil {
		t.Fatal(e)
	}
	api = newFakeAPI(nil, c)
	if w := fakePost(t, api, `{"messages":[{"role":"user"}]}`); w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatal(w)
	}
	api = newFakeAPI(nil, fakeChaos{Cut: 1})
	w := fakePost(t, api, `{"stream":true,"messages":[{"role":"user"}]}`)
	out, e := parseSSE(w.Body)
	if e == nil || !out.Streamed {
		t.Fatalf("cut not detected: %+v %v", out, e)
	}
}

// pipeListener lets HTTP/2 exercise the real transport and server without opening a socket.
type pipeListener struct {
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

func (p *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-p.ch:
		return c, nil
	case <-p.done:
		return nil, net.ErrClosed
	}
}
func (p *pipeListener) Close() error   { p.once.Do(func() { close(p.done) }); return nil }
func (p *pipeListener) Addr() net.Addr { return pipeAddr("pipe") }

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

func TestH2CModelClientRejectsHTTP1OnlyServer(t *testing.T) {
	l := &pipeListener{ch: make(chan net.Conn), done: make(chan struct{})}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	server := &http.Server{Handler: newFakeAPI(nil, fakeChaos{}), Protocols: protocols, ErrorLog: log.New(io.Discard, "", 0)}
	go server.Serve(l)
	defer server.Close()
	client := newModelClient("http://api.deepseek.com", "test")
	transport := client.client.Transport.(*http.Transport)
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		clientConn, serverConn := net.Pipe()
		select {
		case l.ch <- serverConn:
			return clientConn, nil
		case <-ctx.Done():
			clientConn.Close()
			serverConn.Close()
			return nil, ctx.Err()
		}
	}
	defer transport.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://api.deepseek.com/stats", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.client.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatalf("h2c client unexpectedly connected to HTTP/1-only server: %s", resp.Status)
	}
	if ctx.Err() != nil {
		t.Fatalf("protocol mismatch timed out instead of failing: %v", err)
	}
}

func TestFakeAPIHTTP2Multiplex(t *testing.T) {
	api := newFakeAPI(nil, fakeChaos{TokensPerSecond: 10000})
	l := &pipeListener{ch: make(chan net.Conn), done: make(chan struct{})}
	prot := new(http.Protocols)
	prot.SetHTTP1(true)
	prot.SetUnencryptedHTTP2(true)
	s := &http.Server{Handler: api, Protocols: prot, ConnState: api.connState}
	go s.Serve(l)
	defer s.Close()
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetUnencryptedHTTP2(true)
	tr.MaxConnsPerHost = 1
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		select {
		case l.ch <- server:
			return client, nil
		case <-ctx.Done():
			client.Close()
			server.Close()
			return nil, ctx.Err()
		}
	}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr}
	var wg sync.WaitGroup
	errors := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest("POST", "http://pipe/chat/completions", strings.NewReader(`{"stream":true,"messages":[{"role":"user"}]}`))
			req.Header.Set("Authorization", "Bearer fake")
			resp, e := c.Do(req)
			if e != nil {
				errors <- e
				return
			}
			defer resp.Body.Close()
			if resp.ProtoMajor != 2 {
				errors <- fmt.Errorf("protocol %s", resp.Proto)
				return
			}
			_, e = parseSSE(resp.Body)
			if e != nil {
				errors <- e
			}
		}()
	}
	wg.Wait()
	close(errors)
	for e := range errors {
		t.Error(e)
	}
	if n := api.snapshot().Connections; n > 2 || n < 1 {
		t.Fatalf("connections: %d", n)
	}
}
func integrationFixtures(t *testing.T, n int) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	image := filepath.Join(dir, "image.tar.gz")
	if e := buildImage(image, []string{"tauceti=testdata/tauceti-world"}); e != nil {
		t.Fatal(e)
	}
	key := filepath.Join(dir, "key")
	if e := os.WriteFile(key, []byte("test"), 0600); e != nil {
		t.Fatal(e)
	}
	var lines bytes.Buffer
	for i := 0; i < n; i++ {
		task := taskInput{proofTaskInput: proofTaskInput{ID: fmt.Sprintf("task%03d", i), Path: "Proof.lean", File: "import Mathlib\n" + strings.Repeat("-- padding for realistic cache behaviour\n", 100) + "theorem foo : True := by\n  sorry\n", Decl: "foo"}}
		b, _ := json.Marshal(task)
		lines.Write(b)
		lines.WriteByte('\n')
	}
	tasks := filepath.Join(dir, "tasks")
	if e := os.WriteFile(tasks, lines.Bytes(), 0600); e != nil {
		t.Fatal(e)
	}
	return image, key, tasks
}
func fakeLean() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q checkRequest
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		v := checkResult{
			Accepted: strings.Contains(q.Text, "trivial"), Outcome: "accepted",
			SHA: digest(q.Text + "\x00" + q.Decl), Decl: q.Decl,
		}
		if !v.Accepted {
			v.Outcome = "error"
			v.ErrorCount = 1
			v.Region = "type mismatch"
		}
		_ = json.NewEncoder(w).Encode(v)
	})
}
func checkIntegration(t *testing.T, out string, api *fakeAPI) {
	t.Helper()
	entries, e := os.ReadDir(filepath.Join(out, "packets"))
	if e != nil || len(entries) == 0 {
		t.Fatalf("no packets: %v", e)
	}
	journal, e := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Contains(journal, []byte("budget gate")) {
		t.Fatal("budget did not stop work")
	}
	var hits, misses int64
	for _, line := range bytes.Split(journal, []byte("\n")) {
		var entry struct {
			Turn  int   `json:"turn"`
			Usage Usage `json:"usage"`
		}
		if json.Unmarshal(line, &entry) == nil && entry.Turn >= 3 {
			hits += entry.Usage.PromptCacheHit
			misses += entry.Usage.PromptCacheMiss
		}
	}
	if hits+misses == 0 || float64(hits)/float64(hits+misses) <= 0.8 {
		t.Fatalf("cache hit share after warmup: %d/%d, stats %+v", hits, hits+misses, api.snapshot())
	}
}
func TestRun16LanesFakeAPI(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 50)
	out := filepath.Join(t.TempDir(), "out")
	api := newFakeAPI(nil, fakeChaos{Rate500: 0.01})
	o := runOptions{tasks: tasks, image: image, out: out, model: "mock", effort: "low", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{api}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 16, attempts: 1, maxTokens: 64, maxTurns: 10, budget: 0.004, allowPeak: true}
	synctest.Test(t, func(t *testing.T) {
		if err := runCommand(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	})
	checkIntegration(t, out, api)
}

// This is the real CLI/socket integration. Environments that forbid bind still run the pipe and handler integrations above.
func TestFakeAPICLIIntegration(t *testing.T) {
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Skipf("local sockets unavailable: %v", e)
	}
	addr := l.Addr().String()
	l.Close()
	const nodeSecret = "test-only-node-secret-0123456789abcdef"
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-AgentOS-Secret") != nodeSecret {
			http.Error(w, "missing test node secret", http.StatusUnauthorized)
			return
		}
		fakeLean().ServeHTTP(w, r)
	}))
	defer node.Close()
	image, key, tasks := integrationFixtures(t, 50)
	secretFile := filepath.Join(t.TempDir(), "node-secret")
	if err := os.WriteFile(secretFile, []byte(nodeSecret), 0600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	bin := filepath.Join(t.TempDir(), "agentos")
	build := exec.Command("go", "build", "-o", bin, ".")
	if b, e := build.CombinedOutput(); e != nil {
		t.Fatalf("build: %s %v", b, e)
	}
	server := exec.Command(bin, "fakeapi", "--listen", addr, "--chaos", "500=0.01")
	if e = server.Start(); e != nil {
		t.Fatal(e)
	}
	defer func() { server.Process.Kill(); server.Wait() }()
	client := &http.Client{Timeout: time.Second}
	var stats fakeStats
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, e := client.Get("http://" + addr + "/stats")
		if e == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(e)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cmd := exec.Command(bin, "run", "--tasks", tasks, "--image", image, "--out", out, "--lanes", "16", "--attempts", "1", "--max-tokens", "64", "--max-turns", "10", "--budget-usd", "0.004", "--key-file", key, "--node-secret-file", secretFile, "--base-url", "http://"+addr, "--lean-url", node.URL, "--allow-peak", "--no-sandbox")
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("run: %s %v", b, e)
	}
	resp, e := client.Get("http://" + addr + "/stats")
	if e != nil {
		t.Fatal(e)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if e = json.Unmarshal(b, &stats); e != nil {
		t.Fatal(e)
	}
	api := newFakeAPI(nil, fakeChaos{})
	api.stats = stats
	checkIntegration(t, out, api)
	statusData, e := os.ReadFile(filepath.Join(out, "status.json"))
	if e != nil {
		t.Fatal(e)
	}
	var status struct {
		Connections int `json:"connections"`
	}
	if e := json.Unmarshal(statusData, &status); e != nil {
		t.Fatal(e)
	}
	if status.Connections < 1 || status.Connections > 16 {
		t.Fatalf("model used %d connections", status.Connections)
	}
}

func TestFakeAPIMultipleToolCalls(t *testing.T) {
	api := newFakeAPI([]fakeRule{{Turn: 1, ToolCalls: []fakeScriptTool{{Name: "bash", Arguments: json.RawMessage(`{"command":"pwd"}`)}, {Name: "lean_check", Arguments: json.RawMessage(`{}`)}}}}, fakeChaos{})
	w := fakePost(t, api, `{"stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	result, e := parseSSE(w.Body)
	if e != nil || len(result.Message.ToolCalls) != 2 || result.Message.ToolCalls[1].Function.Name != "lean_check" || result.Message.ToolCalls[0].ID == result.Message.ToolCalls[1].ID {
		t.Fatalf("%+v %v", result, e)
	}
}
