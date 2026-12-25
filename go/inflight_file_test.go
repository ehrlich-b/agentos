package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func init() {
	if os.Getenv("AGENTOS_TEST_INFLIGHT_POLL") == "1" {
		inflightFilePollInterval = 100 * time.Millisecond
	}
}

func TestInflightFileBlockedParentFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "regular-file"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	path, err := resolveInflightFilePath(filepath.Join(alias, "regular-file", "child", "limit"))
	if err != nil {
		t.Fatalf("resolve inflight path with a regular file in its parent chain: %v", err)
	}
	canonicalDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(canonicalDir, "regular-file", "child", "limit"); path != want {
		t.Fatalf("resolved path = %q, want %q", path, want)
	}

	journal, err := os.Create(filepath.Join(dir, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	r := runState{
		opts:         runOptions{lanes: 4, maxInflightFile: path},
		liveInflight: &inflightLimit{limit: 2, changed: make(chan struct{})},
		journal:      journal,
	}
	stop := r.watchInflightFile(t.Context())
	stop()
	if _, limit := r.inflightStats(); limit != 2 {
		t.Fatalf("startup cap = %d, want fallback cap 2", limit)
	}
	data, err := os.ReadFile(journal.Name())
	if err != nil {
		t.Fatal(err)
	}
	var entry struct{ Event, Path, Error string }
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatal(err)
	}
	if entry.Event != "inflight_file_error" || entry.Path != path || !strings.Contains(entry.Error, syscall.ENOTDIR.Error()) {
		t.Fatalf("unexpected startup journal entry: %+v", entry)
	}
	t.Log("The blocked path resolved, the startup cap stayed at 2, and the read error was journaled")
}
