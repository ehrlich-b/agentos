package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDrainFileBeforeRun(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 2)
	dir := t.TempDir()
	marker := filepath.Join(dir, "drain")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	model := newFakeAPI(nil, fakeChaos{})
	out := filepath.Join(dir, "out")
	o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, drainFile: marker}
	if err := runCommand(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if model.snapshot().Requests != 0 {
		t.Fatal("started work after drain")
	}
	journal, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(journal, []byte(`"event":"attempt_end"`)) || !bytes.Contains(journal, []byte(`"stop_reason":"drain"`)) {
		t.Fatalf("journal: %s", journal)
	}
	var status struct {
		Draining bool   `json:"draining"`
		Updated  string `json:"updated_at"`
	}
	b, err := os.ReadFile(filepath.Join(out, "status.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &status); err != nil || !status.Draining || status.Updated == "" {
		t.Fatalf("status %s: %v", b, err)
	}
}

func TestDrainLetsInflightFinish(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 2)
	started, release := make(chan struct{}), make(chan struct{})
	base := newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}}, fakeChaos{})
	model := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { close(started); <-release; base.ServeHTTP(w, req) })
	signals := make(chan os.Signal, 1)
	out := filepath.Join(t.TempDir(), "out")
	o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, drainSignal: signals}
	done := make(chan error, 1)
	go func() { done <- runCommand(context.Background(), o) }()
	<-started
	signals <- os.Interrupt
	deadline := time.After(2 * time.Second)
	for {
		b, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
		if bytes.Contains(b, []byte(`"event":"drain"`)) {
			break
		}
		select {
		case <-deadline:
			close(release)
			t.Fatal("drain not recorded")
		case <-time.After(time.Millisecond):
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if base.snapshot().Requests != 1 {
		t.Fatalf("started %d requests", base.snapshot().Requests)
	}
	b, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if bytes.Count(b, []byte(`"event":"attempt_end"`)) != 1 || !bytes.Contains(b, []byte(`"outcome":"stuck"`)) {
		t.Fatalf("journal: %s", b)
	}
}
