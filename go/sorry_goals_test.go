package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunSorryGoals(t *testing.T) {
	const declaration = "theorem foo : True := by\n  "
	const earlier = "theorem earlier : True := by sorry\n"
	const later = "theorem after : True := by sorry\n"
	const goal = "⊢ True"
	const diagnostic = "unknown identifier"
	disabled := false
	for _, tc := range []struct {
		name, proof, refusal string
		flag                 *bool
		wantNode, accepted   bool
	}{
		{name: "sorry_only", proof: "sorry", wantNode: true},
		{name: "sorry_with_forbidden_token", proof: "sorry\n  admit", refusal: "forbidden proof text: admit"},
		{name: "complete", proof: "trivial", wantNode: true, accepted: true},
		{name: "opt_out", proof: "sorry", flag: &disabled, refusal: "forbidden proof text: sorry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 1)
			row, err := json.Marshal(taskInput{proofTaskInput: proofTaskInput{ID: "one", Path: "Proof.lean", File: earlier + declaration + tc.proof + "\n" + later, Decl: "foo"}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(tasks, append(row, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			planTestCredential(t)
			tools := []struct{ name, args string }{
				{"lean_check", `{}`},
				{"finish", `{"status":"proved","summary":"done"}`},
				{"finish", `{"status":"stuck","summary":"incomplete"}`},
			}
			var replies []string
			turn := 0
			model := planTestHTTP(func(req *http.Request, w *httptest.ResponseRecorder) {
				var body struct {
					Input []struct{ Type, Output string }
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil || turn >= len(tools) {
					t.Error("unexpected model request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if n := len(body.Input); n > 0 && body.Input[n-1].Type == "function_call_output" {
					replies = append(replies, body.Input[n-1].Output)
				}
				tool := tools[turn]
				turn++
				fakeEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": map[string]any{
					"type": "function_call", "call_id": fmt.Sprintf("call-%d", turn), "name": tool.name, "arguments": tool.args,
				}})
				fakeEvent(w, map[string]any{"type": "response.completed", "response": map[string]any{}})
			})
			calls := 0
			node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var req checkRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if r.URL.Path != "/check" || req.Text != earlier+declaration+tc.proof+"\n" || req.Decl != "foo" || req.SorryGoals != !tc.accepted {
					t.Errorf("unexpected node request %s %+v", r.URL.Path, req)
				}
				// Even a node that claims acceptance cannot accept a diagnostic check.
				result := checkResult{Accepted: true, Outcome: "accepted"}
				if req.SorryGoals {
					result.Goals, result.Region, result.ErrorCount = goal, diagnostic, 1
				}
				_ = json.NewEncoder(w).Encode(result)
			})
			out := filepath.Join(t.TempDir(), "out")
			opts := runOptions{tasks: tasks, image: image, out: out, model: "gpt-6-luna", provider: "openai-plan", planTransport: "http", sorryGoals: tc.flag,
				leanURL: "http://node", keyFile: key, baseURL: planResource, modelHTTP: model,
				nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 3, budget: 1}
			if err := runCommand(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			if calls > 1 || (calls == 1) != tc.wantNode || len(replies) == 0 {
				t.Fatalf("node calls = %d, tool replies = %q", calls, replies)
			}
			if tc.refusal != "" {
				if replies[0] != tc.refusal {
					t.Fatalf("tool reply %q, want %q", replies[0], tc.refusal)
				}
			} else {
				var result checkResult
				if err := json.Unmarshal([]byte(replies[0]), &result); err != nil || result.Accepted != tc.accepted {
					t.Fatalf("unexpected check result %q (%v)", replies[0], err)
				}
				if !tc.accepted && (result.Outcome != "incomplete" || result.Goals != goal || result.Region != diagnostic || result.ErrorCount != 1) {
					t.Fatalf("missing incomplete verdict, goals or errors: %+v", result)
				}
			}
			packet, err := os.ReadFile(filepath.Join(out, "packets", "one", "file.lean"))
			if tc.accepted {
				if err != nil || string(packet) != earlier+declaration+tc.proof+"\n"+later {
					t.Fatalf("accepted packet = %q (%v)", packet, err)
				}
			} else if !os.IsNotExist(err) || len(replies) != 2 || replies[1] != "proof must pass lean_check after the last edit" {
				t.Fatalf("incomplete proof got packet %q (%v) or finish replies %q", packet, err, replies)
			}
		})
	}
}

func TestNodeSorryGoals(t *testing.T) {
	const proof = "theorem foo (h : True) : True := by\n  sorry\n"
	runs := 0
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}, secret: "test"}
	n.run = func(_ context.Context, work, file string) (string, string, int, error) {
		runs++
		input, err := os.ReadFile(filepath.Join(work, "Check.lean"))
		if err != nil || string(input) != proof || filepath.Base(file) != "SorryGoals.lean" {
			t.Fatalf("diagnostic runner received %s and %q (%v)", file, input, err)
		}
		helper, err := os.ReadFile(file)
		want := fmt.Sprintf("#eval showSorryGoals checkInputFile %d", strings.Index(proof, ":=")+2)
		if err != nil || !strings.Contains(string(helper), want) {
			t.Fatalf("missing trusted helper invocation %q (%v)", want, err)
		}
		return "Check.lean:2:2: error: type mismatch\nCheck.lean:2:2: information: goal at sorry\nh : True\n⊢ True\n", "", 0, nil
	}
	var result checkResult
	request := checkRequest{Text: proof, Decl: "foo", SorryGoals: true}
	postNodeRequest(t, n, "/check", request, &result)
	if result.Accepted || result.Outcome != "incomplete" || !strings.Contains(result.Goals, "h : True\n⊢ True") || !strings.Contains(result.Region, "type mismatch") || result.ErrorCount != 1 {
		t.Fatalf("diagnostics = %+v", result)
	}
	for _, tc := range []struct {
		text, reason string
		goals        bool
	}{
		{proof, "forbidden proof text: sorry", false},
		{proof + "  admit\n", "forbidden proof text: admit", true},
		{proof + "  theorem bad : True := trivial\n", "forbidden command in proof: theorem", true},
		{strings.Replace(proof, "sorry", "trivial", 1), "goal diagnostics require sorry", true},
	} {
		body, err := json.Marshal(checkRequest{Text: tc.text, Decl: "foo", SorryGoals: tc.goals})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/check", bytes.NewReader(body))
		req.Header.Set("X-AgentOS-Secret", n.secret)
		w := httptest.NewRecorder()
		n.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.reason) {
			t.Fatalf("HTTP %d: %s, want %q", w.Code, w.Body, tc.reason)
		}
	}
	if runs != 1 {
		t.Fatalf("Lean runner called %d times, want one run without axiom verification", runs)
	}
}
