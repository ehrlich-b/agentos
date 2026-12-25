package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCandidatePacketNotSpecWin(t *testing.T) {
	out := t.TempDir()
	dir := filepath.Join(out, "packets", "cand")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"meta.json":  `{"candidate_sha":"x","source":"check-candidates","summary":""}`,
		"check.json": `{"accepted":true,"outcome":"accepted"}`,
		"decl.lean":  "declaration",
		"file.lean":  "file",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if completeProofPacket(out, "cand") {
		t.Fatal("check-candidates packet recovered as a spec win")
	}
}
