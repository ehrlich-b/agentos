package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOutputLimitContinuation(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		name := "continues_without_executing_partial_tool"
		if repeated {
			name = "bounded"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			source := filepath.Join(dir, "source")
			if err := os.Mkdir(source, 0755); err != nil {
				t.Fatal(err)
			}
			image := filepath.Join(dir, "image")
			if err := buildImage(image, []string{"tauceti=" + source}); err != nil {
				t.Fatal(err)
			}
			key := filepath.Join(dir, "key")
			if err := os.WriteFile(key, []byte("test-key"), 0600); err != nil {
				t.Fatal(err)
			}
			taskFile := filepath.Join(dir, "tasks")
			row, _ := json.Marshal(taskInput{proofTaskInput: proofTaskInput{ID: "one", Path: "Proof.lean", File: "theorem foo : True := by\n  sorry\n", Decl: "foo"}})
			if err := os.WriteFile(taskFile, append(row, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			var requests, checks atomic.Int32
			model := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request fakeRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				if err := validFakeMessages(request.Messages); err != nil {
					t.Error(err)
					return
				}
				n := requests.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				send := func(delta any, finish any) {
					b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
					fmt.Fprintf(w, "data: %s\n\n", b)
				}
				if repeated || n == 1 {
					// A syntactically valid partial call must still be discarded.
					send(map[string]any{"reasoning_content": "unfinished", "tool_calls": []any{map[string]any{"index": 0, "id": "partial", "type": "function", "function": map[string]any{"name": "edit_file", "arguments": `{"path":"Proof.lean","old_string":"sorry","new_string":"False"}`}}}}, nil)
					send(map[string]any{}, "length")
				} else {
					tool, args := "edit_file", `{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`
					if n == 3 {
						tool, args = "lean_check", `{}`
					} else if n == 4 {
						tool, args = "finish", `{"status":"proved","summary":"done"}`
					}
					send(map[string]any{"reasoning_content": "proceed", "tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprint("call", n), "type": "function", "function": map[string]any{"name": tool, "arguments": args}}}}, nil)
					send(map[string]any{}, "tool_calls")
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			})
			node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				checks.Add(1)
				var req checkRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				_ = json.NewEncoder(w).Encode(checkResult{Accepted: strings.Contains(req.Text, "trivial"), Outcome: "accepted"})
			})
			out := filepath.Join(dir, "out")
			opts := runOptions{tasks: taskFile, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, allowPeak: true}
			if err := runCommand(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			report, err := readReport(out)
			if err != nil {
				t.Fatal(err)
			}
			if repeated {
				if requests.Load() != 3 || checks.Load() != 0 || report.Tasks[0].Outcome != "output_limit" {
					t.Fatalf("requests=%d checks=%d task=%+v", requests.Load(), checks.Load(), report.Tasks[0])
				}
			} else {
				if requests.Load() != 4 || checks.Load() != 1 || report.Accepted != 1 {
					t.Fatalf("requests=%d checks=%d report=%+v", requests.Load(), checks.Load(), report)
				}
			}
		})
	}
}
