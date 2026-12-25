package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLeanHoldRecovers(t *testing.T) {
	t.Run("expiry", func(t *testing.T) {
		dir := t.TempDir()
		j, e := os.Create(filepath.Join(dir, "journal.jsonl"))
		if e != nil {
			t.Fatal(e)
		}
		defer j.Close()
		r := &runState{journal: j, drained: make(chan struct{}), opts: runOptions{leanURL: "http://node", leanRetryMax: 300 * time.Millisecond, nodeHTTP: &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(502) })}}}}
		if _, e := r.check(t.Context(), "proof", "held"); !errors.Is(e, errLeanNodeUnavailable) {
			t.Fatal(e)
		}
		if !r.isDrained() {
			t.Fatal("run not drained")
		}
		var events []string
		for _, e := range readBusyJournal(t, dir) {
			events = append(events, str(e["event"]))
		}
		if strings.Join(events, ",") != "node_down,drain" {
			t.Fatal(events)
		}
	})
	t.Run("infra_reply", func(t *testing.T) {
		dir := t.TempDir()
		j, e := os.Create(filepath.Join(dir, "journal.jsonl"))
		if e != nil {
			t.Fatal(e)
		}
		defer j.Close()
		var healthy atomic.Bool
		var held atomic.Int32
		served := make(chan struct{}, 1)
		r := &runState{journal: j, drained: make(chan struct{}), opts: runOptions{leanURL: "http://node", leanRetryMax: 3 * time.Second, nodeHTTP: &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var c checkRequest
			json.NewDecoder(req.Body).Decode(&c)
			if c.Decl == "held" && held.Add(1) == 1 {
				w.WriteHeader(502)
				return
			}
			if c.Decl == "infra" && !healthy.Load() {
				w.Write([]byte(`{"outcome":"infra_error"}`))
				select {
				case served <- struct{}{}:
				default:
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
		type answer struct {
			v checkResult
			e error
		}
		done := make(chan answer, 2)
		for _, decl := range []string{"held", "infra"} {
			if decl == "infra" {
				waitOutageJournal(t, dir, `"event":"node_down"`)
			}
			go func(d string) { v, e := r.check(t.Context(), "proof", d); done <- answer{v, e} }(decl)
		}
		select {
		case <-served:
		case <-time.After(time.Second):
			t.Fatal("no infra reply")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
		defer cancel()
		if r.startAttempt(ctx, "next", map[string]any{"event": "attempt_start"}) {
			t.Fatal("dispatch reopened")
		}
		healthy.Store(true)
		for i := 0; i < 2; i++ {
			a := <-done
			if a.e != nil || a.v.Outcome != "accepted" {
				t.Fatalf("answer: %+v %v", a.v, a.e)
			}
		}
		if !r.startAttempt(t.Context(), "next", map[string]any{"event": "attempt_start"}) {
			t.Fatal("dispatch held")
		}
		var events []string
		for _, e := range readBusyJournal(t, dir) {
			events = append(events, str(e["event"]))
		}
		if strings.Join(events, ",") != "node_down,node_up,attempt_start" {
			t.Fatal(events)
		}
	})
	t.Run("empty_reply", func(t *testing.T) {
		for _, retry := range []time.Duration{0, 300 * time.Millisecond} {
			dir := t.TempDir()
			j, err := os.Create(filepath.Join(dir, "journal.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			r := &runState{journal: j, drained: make(chan struct{}), opts: runOptions{leanURL: "http://node", leanRetryMax: retry, nodeHTTP: &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{}`)) })}}}}
			result, err := r.check(t.Context(), "proof", "empty")
			if retry == 0 && (err != nil || result.Outcome != "") {
				t.Fatalf("disabled retry: %+v %v", result, err)
			}
			if retry > 0 && !errors.Is(err, errLeanNodeUnavailable) {
				t.Fatalf("retry: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "journal.jsonl"))
			if err != nil || strings.Contains(string(data), `"event":"node_up"`) {
				t.Fatalf("journal %s %v", data, err)
			}
		}
	})
	t.Run("empty_reply_sorry_goals_stays_held", func(t *testing.T) {
		dir := t.TempDir()
		j, err := os.Create(filepath.Join(dir, "journal.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		defer j.Close()
		r := &runState{journal: j, drained: make(chan struct{}), opts: runOptions{leanURL: "http://node", leanStall: time.Minute, nodeHTTP: &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{}`)) })}}}}
		r.holdLeanCheck(nil, errors.New("node down"))
		result, err := r.requestCheck(t.Context(), checkRequest{Text: "proof", Decl: "empty", SorryGoals: true})
		if err != nil || result.Outcome != "incomplete" {
			t.Fatalf("result: %+v, error: %v", result, err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
		defer cancel()
		if r.startAttempt(ctx, "task", map[string]any{"event": "attempt_start"}) {
			t.Fatal("empty reply reopened dispatch")
		}
		for _, event := range readBusyJournal(t, dir) {
			if str(event["event"]) == "node_up" {
				t.Fatal("empty reply logged node_up")
			}
		}
	})
	t.Run("timeout", func(t *testing.T) {
		dir := t.TempDir()
		j, e := os.Create(filepath.Join(dir, "journal.jsonl"))
		if e != nil {
			t.Fatal(e)
		}
		defer j.Close()
		r := &runState{journal: j, opts: runOptions{leanURL: "http://node", leanRetryMax: time.Second, nodeHTTP: &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(`{"outcome":"infra_error","timeout":true}`))
		})}}}}
		start := time.Now()
		v, e := r.check(t.Context(), "proof", "timeout")
		if e != nil || !v.Timeout || v.Outcome != "infra_error" || time.Since(start) > 500*time.Millisecond {
			t.Fatalf("%+v %v", v, e)
		}
		data, err := os.ReadFile(filepath.Join(dir, "journal.jsonl"))
		if err != nil || len(data) != 0 {
			t.Fatalf("unexpected journal: %s, %v", data, err)
		}
	})
	t.Run("run_drains", func(t *testing.T) {
		var second atomic.Int32
		o := outageRun(t, 2, func(task task, _ int, _ string) {
			if task.ID == "task001" {
				second.Add(1)
			}
		})
		o.leanRetryMax = time.Second
		o.nodeHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{"outcome":"infra_error"}`)) })}}
		if e := runCommand(t.Context(), o); e != nil {
			t.Fatal(e)
		}
		if second.Load() != 0 {
			t.Fatalf("task001 requests: %d", second.Load())
		}
		report, e := readReport(o.out)
		if e != nil || len(report.Tasks) < 1 || report.Tasks[0].Outcome != "infra_error" {
			t.Fatalf("report %+v %v", report, e)
		}
		for _, event := range readBusyJournal(t, o.out) {
			if event["event"] == "node_up" {
				t.Fatal("unexpected node_up")
			}
		}
	})
}
