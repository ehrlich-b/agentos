package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestResumeJournaledWinNeedsPacket(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	row, _ := json.Marshal(taskInput{proofTaskInput: proofTaskInput{ID: "one", Path: "Proof.lean", File: "import Mathlib\n\ntheorem foo : True := by\n  sorry\n", Decl: "foo"}})
	if err := os.WriteFile(tasks, append(row, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]string{"path": "Proof.lean", "old_string": "sorry", "new_string": "exact True.intro"})
	api := newFakeAPI([]fakeRule{{Turn: 1, ToolCalls: []fakeScriptTool{{Name: "edit_file", Arguments: args}, {Name: "lean_check"}}}, {Tool: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)}}, fakeChaos{})
	lean := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
	lean.run = func(_ context.Context, _, file string) (string, string, int, error) {
		if filepath.Base(file) == "Axioms.lean" {
			return fakeAxiomOutput(t, file, "'foo' does not depend on any axioms"), "", 0, nil
		}
		return "", "", 0, nil
	}
	node := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req checkRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		result, err := lean.check(r.Context(), req)
		if err != nil {
			t.Error(err)
			return
		}
		_ = json.NewEncoder(w).Encode(result)
	})
	out := filepath.Join(t.TempDir(), "out")
	o := runOptions{tasks: tasks, image: image, out: out, model: "mock", leanURL: "http://node", keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{api}}, nodeHTTP: &http.Client{Transport: testTransport{node}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 2, budget: 1}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"decl.lean", "file.lean"} {
		if err := os.Remove(filepath.Join(out, "packets", "one", name)); err != nil {
			t.Fatal(err)
		}
	}
	before := api.snapshot().Requests
	o.resume = out
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if api.snapshot().Requests == before {
		t.Fatal("resume kept a win with no proof files")
	}
}
