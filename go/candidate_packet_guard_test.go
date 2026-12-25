package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCandidatePacketWriter(t *testing.T) {
	out := t.TempDir()
	journal, err := os.Create(filepath.Join(out, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	r := &runState{opts: runOptions{out: out}, journal: journal}
	skeleton := "theorem foo : True := by\n  sorry\n"
	proof := strings.Replace(skeleton, "sorry", "trivial", 1)
	for _, id := range []string{"protected", "new"} {
		task := task{taskInput: taskInput{proofTaskInput: proofTaskInput{ID: id, Path: id + ".lean", File: skeleton, Decl: "foo"}}}
		if err := r.saveCandidate(task, proof, candidateOccurrence{Verdict: "likely-ok"}); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(out, "packets", "protected")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"meta.json": `{"verdict":"kernel_checked"}`, "check.json": `{"accepted":true,"outcome":"accepted"}`, "decl.lean": proof, "file.lean": proof}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if !completeProofPacket(out, "protected") {
		t.Fatal("run packet not recovered")
	}
	client := &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(checkResult{Accepted: true, Outcome: "accepted"})
	})}}
	var output bytes.Buffer
	err = checkCandidates(context.Background(), out, "http://node", "", 1, client, &output)
	if err == nil || !strings.Contains(err.Error(), "protected") {
		t.Fatalf("missing protected failure: %v", err)
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != want {
			t.Errorf("%s changed: %q %v", name, got, err)
		}
	}
	for _, name := range []string{"meta.json", "check.json", "decl.lean", "file.lean"} {
		if b, err := os.ReadFile(filepath.Join(out, "packets", "new", name)); err != nil || len(b) == 0 {
			t.Errorf("new %s: %v", name, err)
		}
	}
}
