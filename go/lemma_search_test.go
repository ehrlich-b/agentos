package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const searchFixture = "import Mathlib\ntheorem foo : True := by\n  exact?\n"

func TestSearchNodeAuthValidationAndLimits(t *testing.T) {
	var calls atomic.Int32
	n := &leanNode{work: t.TempDir(), secret: strings.Repeat("s", 32), slots: make(chan struct{}, 1), run: func(ctx context.Context, work, file string) (string, string, int, error) {
		calls.Add(1)
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > searchTimeout {
			t.Error("missing search deadline")
		}
		if limit, ok := ctx.Value(leanOutputLimitKey{}).(int); !ok || limit != searchOutputLimit {
			t.Error("missing search output limit")
		}
		b, e := os.ReadFile(file)
		if e != nil || string(b) != searchFixture {
			t.Errorf("search input %q: %v", b, e)
		}
		return "Check.lean:3:2: information: Try this: exact True.intro\n", "", 0, nil
	}}
	request := func(secret string, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/search", strings.NewReader(body))
		r.Header.Set("X-AgentOS-Secret", secret)
		n.ServeHTTP(w, r)
		return w
	}
	raw, _ := json.Marshal(checkRequest{Text: searchFixture, Decl: "foo"})
	if w := request("wrong", string(raw)); w.Code != 401 {
		t.Fatalf("unauthorized: %d", w.Code)
	}
	if w := request(n.secret, string(raw)); w.Code != 200 || !strings.Contains(w.Body.String(), "True.intro") {
		t.Fatalf("search: %d %s", w.Code, w.Body.String())
	}
	bad, _ := json.Marshal(checkRequest{Text: strings.Replace(searchFixture, "exact?", "#eval 1", 1), Decl: "foo"})
	if w := request(n.secret, string(bad)); w.Code != 400 {
		t.Fatalf("unsafe proof: %d %s", w.Code, w.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("runner calls: %d", calls.Load())
	}
	entries, e := os.ReadDir(n.work)
	if e != nil || len(entries) != 0 {
		t.Fatalf("search files left behind: %v %v", entries, e)
	}
}

func TestSearchClientFlagAndFakeAPI(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			out := filepath.Join(t.TempDir(), "out")
			model := newFakeAPI([]fakeRule{{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"exact?"}`)}, {Turn: 2, Tool: "lean_search", Arguments: json.RawMessage(`{}`)}, {Turn: 3, Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck","summary":"done"}`)}}, fakeChaos{})
			var searches atomic.Int32
			modelHandler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					t.Error(err)
					return
				}
				var request fakeRequest
				if err = json.Unmarshal(body, &request); err != nil {
					t.Error(err)
					return
				}
				if bytes.Contains(request.Tools, []byte(`"lean_search"`)) != enabled {
					t.Errorf("incorrect tool advertisement: %s", request.Tools)
				}
				if strings.Contains(request.Messages[0].Content, "For lemma search") != enabled {
					t.Errorf("incorrect search prompt: %s", request.Messages[0].Content)
				}
				req.Body = io.NopCloser(bytes.NewReader(body))
				model.ServeHTTP(w, req)
			})
			node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				searches.Add(1)
				if r.URL.Path != "/search" || r.Header.Get("X-AgentOS-Secret") != "fake-node-secret-0123456789abcdef" {
					t.Errorf("node request %s secret %q", r.URL.Path, r.Header.Get("X-AgentOS-Secret"))
				}
				var req checkRequest
				if json.NewDecoder(r.Body).Decode(&req) != nil || !strings.Contains(req.Text, "exact?") {
					t.Errorf("request: %+v", req)
				}
				json.NewEncoder(w).Encode(searchResult{Output: "Try this: exact True.intro"})
			})
			secretFile := filepath.Join(t.TempDir(), "secret")
			os.WriteFile(secretFile, []byte("fake-node-secret-0123456789abcdef"), 0600)
			opts := runOptions{tasks: tasks, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, nodeSecretFile: secretFile, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{modelHandler}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 5, budget: 1, allowPeak: true, searchTool: enabled}
			if err := runCommand(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			want := int32(0)
			if enabled {
				want = 1
			}
			if searches.Load() != want {
				t.Fatalf("searches=%d want %d", searches.Load(), want)
			}
			journal, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
			if !strings.Contains(string(journal), fmt.Sprintf(`"search_tool":%t`, enabled)) {
				t.Fatalf("flag not logged: %s", journal)
			}
		})
	}
}

func TestRealNodeSearch(t *testing.T) {
	url, secretFile := os.Getenv("AGENTOS_REAL_NODE_URL"), os.Getenv("AGENTOS_REAL_NODE_SECRET_FILE")
	if url == "" || secretFile == "" {
		t.Skip("set AGENTOS_REAL_NODE_URL and AGENTOS_REAL_NODE_SECRET_FILE to test the real node")
	}
	secret, err := os.ReadFile(secretFile)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), searchTimeout+10*time.Second)
	defer cancel()
	r := &runState{opts: runOptions{leanURL: url}, nodeSecret: strings.TrimSpace(string(secret))}
	result, err := r.search(ctx, "import Mathlib\ntheorem foo (p : Prop) (h : p) : p := by\n  exact?\n", "foo")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Output, "Try this") || !strings.Contains(result.Output, "exact h") {
		t.Fatalf("expected suggestion: %+v", result)
	}
}

func TestSearchOutputCap(t *testing.T) {
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), run: func(ctx context.Context, work, file string) (string, string, int, error) {
		return strings.Repeat("x", searchOutputLimit*2), "", 0, nil
	}}
	result, err := n.search(context.Background(), checkRequest{Text: searchFixture, Decl: "foo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Output) > searchOutputLimit {
		t.Fatalf("output length %d", len(result.Output))
	}
}

func TestSearchWaitCancellation(t *testing.T) {
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1)}
	n.slots <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := n.search(ctx, checkRequest{Text: searchFixture, Decl: "foo"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation: %v", err)
	}
}

func TestSearchUsesSuggestionsBeforeCheck(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "out")
	model := newFakeAPI([]fakeRule{
		{Turn: 1, Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"exact?"}`)},
		{Turn: 2, Tool: "lean_search", Arguments: json.RawMessage(`{}`)},
		{Turn: 3, LastToolContains: "True.intro", Tool: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"exact?","new_string":"exact True.intro"}`)},
		{Turn: 4, Tool: "lean_check", Arguments: json.RawMessage(`{}`)},
		{Turn: 5, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved","summary":"done"}`)},
	}, fakeChaos{})
	var searches, checks atomic.Int32
	node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req checkRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		switch r.URL.Path {
		case "/search":
			searches.Add(1)
			json.NewEncoder(w).Encode(searchResult{Output: "Try this: exact True.intro"})
		case "/check":
			checks.Add(1)
			json.NewEncoder(w).Encode(checkResult{Accepted: strings.Contains(req.Text, "exact True.intro"), Outcome: "accepted"})
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
	})
	opts := runOptions{tasks: tasks, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 5, budget: 1, allowPeak: true, searchTool: true}
	if err := runCommand(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	packet, err := os.ReadFile(filepath.Join(out, "packets/task000/file.lean"))
	if err != nil || !strings.Contains(string(packet), "exact True.intro") || searches.Load() != 1 || checks.Load() != 1 {
		t.Fatalf("packet %s, searches %d, checks %d: %v", packet, searches.Load(), checks.Load(), err)
	}
}

func TestSearchCancelsRunner(t *testing.T) {
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), run: func(ctx context.Context, work, file string) (string, string, int, error) {
		<-ctx.Done()
		return "", "", -1, ctx.Err()
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := n.search(ctx, checkRequest{Text: searchFixture, Decl: "foo"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline: %v", err)
	}
	if len(n.slots) != 0 {
		t.Fatal("slot was not released")
	}
	entries, err := os.ReadDir(n.work)
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary files: %v %v", entries, err)
	}
}
