package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestWatchdogAbortsAndJournals(t *testing.T) {
	image, key, tasks := integrationFixtures(t, 1)
	out := filepath.Join(t.TempDir(), "out")
	synctest.Test(t, func(t *testing.T) {
		var started atomic.Bool
		model := http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
			started.Store(true)
			<-req.Context().Done()
		})
		o := runOptions{tasks: tasks, image: image, out: out, keyFile: key, baseURL: "http://model", modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}, lanes: 1, attempts: 1, maxTokens: 1024, maxTurns: 10, budget: 1, stallTimeout: 25 * time.Millisecond}
		if err := runCommand(context.Background(), o); err != nil {
			t.Fatal(err)
		}
		if !started.Load() {
			t.Fatal("model request never started")
		}
	})
	b, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"event":"watchdog"`)) || !bytes.Contains(b, []byte(`"outcome":"stall"`)) {
		t.Fatalf("journal: %s", b)
	}
}

func TestWatchdogProgressAndStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, w := startLaneWatchdog(context.Background(), time.Second)
		defer w.stop()
		time.Sleep(750 * time.Millisecond)
		laneProgress(ctx)
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if w.stop() {
			t.Fatal("watchdog fired at its original deadline after progress")
		}
		select {
		case <-ctx.Done():
		default:
			t.Fatal("watchdog stop must release context")
		}
	})
}
