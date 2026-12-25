package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestLeanHoldNeedsVerdict(t *testing.T) {
	t.Run("expiry", func(t *testing.T) {
		dir := t.TempDir()
		journal, err := os.Create(filepath.Join(dir, "journal.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		defer journal.Close()
		r := &runState{journal: journal, checks: map[string]*checkWait{}, opts: runOptions{leanURL: "http://node", leanRetryMax: 300 * time.Millisecond, nodeHTTP: &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { w.WriteHeader(502) })}}}}
		if _, err := r.check(t.Context(), "proof", "held"); !errors.Is(err, errLeanNodeUnavailable) {
			t.Fatalf("check: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if r.startAttempt(ctx, "next", map[string]any{"event": "attempt_start"}) {
			t.Fatal("admitted after the hold expired without node_up")
		}
	})
	t.Run("infra_reply", func(t *testing.T) {
		dir := t.TempDir()
		journal, err := os.Create(filepath.Join(dir, "journal.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		defer journal.Close()
		var healthy atomic.Bool
		var calls atomic.Int32
		served := make(chan struct{})
		r := &runState{journal: journal, checks: map[string]*checkWait{}, opts: runOptions{leanURL: "http://node", leanRetryMax: 3 * time.Second, nodeHTTP: &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var check checkRequest
			if err := json.NewDecoder(req.Body).Decode(&check); err != nil {
				t.Error(err)
				return
			}
			if check.Decl == "held" && calls.Add(1) == 1 {
				w.WriteHeader(502)
				return
			}
			if check.Decl == "infra" && !healthy.Load() {
				w.Write([]byte(`{"outcome":"infra_error","region":"Lean exited without a diagnostic"}`))
				select {
				case <-served:
				default:
					close(served)
				}
				return
			}
			for !healthy.Load() {
				select {
				case <-req.Context().Done():
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
			w.Write([]byte(`{"outcome":"accepted","accepted":true}`))
		})}}}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{}, 2)
		go func() { r.check(ctx, "proof", "held"); done <- struct{}{} }()
		waitOutageJournal(t, dir, `"event":"node_down"`)
		go func() { r.check(ctx, "proof", "infra"); done <- struct{}{} }()
		select {
		case <-served:
		case <-time.After(time.Second):
			t.Fatal("infra reply not served")
		}
		attempt, stop := context.WithTimeout(ctx, 25*time.Millisecond)
		defer stop()
		admitted := r.startAttempt(attempt, "next", map[string]any{"event": "attempt_start"})
		healthy.Store(true)
		cancel()
		<-done
		<-done
		if admitted {
			t.Fatal("infra_error reply unblocked dispatch")
		}
	})
}
