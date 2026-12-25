package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestReportFeedVerdict(t *testing.T) {
	t.Run("formalize", func(t *testing.T) {
		dir := t.TempDir()
		row := oneRow(t, "formalize-proofwiki")
		node := scriptLean(t, map[string][]string{"Candidate": nil, "Statement": {row.Decl}, "Triviality": {"sorryAx"}, "Mathlib": {"sorryAx"}})
		rows := exerciseRows(t, dir, []task{row}, node, "match")
		if len(rows) != 1 || rows[0].ID != row.ID+".proof" {
			t.Fatalf("children: %+v", rows)
		}
		out := filepath.Join(dir, "out")
		r, err := readReport(out)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]int{"feed_exported": 1}
		if r.Accepted != 1 || len(r.Tasks) != 1 || r.Tasks[0].Verdict != "feed_exported" || !reflect.DeepEqual(r.Verdicts, want) || !reflect.DeepEqual(r.Backends["default"].Verdicts, want) {
			t.Fatalf("report: accepted=%d tasks=%+v verdicts=%v backend=%v", r.Accepted, r.Tasks, r.Verdicts, r.Backends["default"].Verdicts)
		}
		data, err := os.ReadFile(filepath.Join(out, "journal.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, line := range bytes.Split(data, []byte("\n")) {
			var v map[string]any
			if json.Unmarshal(line, &v) != nil {
				continue
			}
			event := str(v["event"])
			if event == "feed_export" {
				seen[event] = true
			}
			if event == "attempt_end" || event == "task_end" {
				if str(v["outcome"]) != "accepted" || str(v["verdict"]) != "feed_exported" {
					t.Errorf("%s: %v", event, v)
				}
				seen[event] = true
			}
		}
		for _, event := range []string{"feed_export", "attempt_end", "task_end"} {
			if !seen[event] {
				t.Errorf("missing %s", event)
			}
		}
	})
	t.Run("legacy_resume", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "journal.jsonl")
		var data bytes.Buffer
		emit := func(v map[string]any) { b, _ := json.Marshal(v); data.Write(b); data.WriteByte('\n') }
		ids := []string{"export", "recovered", "blank", "stray", "budget", "turn_limit", "stuck"}
		emit(map[string]any{"event": "run_start", "run": "test", "mode": "run", "task_count": len(ids), "flags": map[string]any{"check_mode": "lean"}})
		for _, id := range ids {
			emit(map[string]any{"event": "attempt_start", "task": id, "attempt": 1, "backend": "default"})
			if id == "export" || id == "recovered" || id == "stray" {
				emit(map[string]any{"event": "feed_export", "task": id, "kind": "decompose", "rows": 2})
			}
			if id == "recovered" {
				emit(map[string]any{"event": "attempt_interrupted", "task": id, "attempt": 1})
				continue
			}
			outcome := "accepted"
			verdict := ""
			if id == "stray" {
				outcome = "stuck"
			}
			if id == "budget" || id == "turn_limit" || id == "stuck" {
				verdict = "kernel_checked"
			}
			emit(map[string]any{"event": "attempt_end", "task": id, "attempt": 1, "backend": "default", "outcome": outcome, "verdict": verdict, "exit_reason": id})
		}
		summaries := func() {
			for _, id := range ids {
				outcome := "accepted"
				if id == "stray" {
					outcome = "stuck"
				}
				emit(map[string]any{"event": "task_end", "task": id, "outcome": outcome})
			}
			emit(map[string]any{"event": "run_end"})
		}
		summaries()
		emit(map[string]any{"event": "run_resume"})
		summaries()
		if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		check := func(r runReport) {
			t.Helper()
			want := map[string]int{"feed_exported": 2, "unknown": 1, "kernel_checked": 3}
			if r.Accepted != 6 || r.Failures["stuck"] != 1 || !reflect.DeepEqual(r.Verdicts, want) || !reflect.DeepEqual(r.Backends["default"].Verdicts, want) {
				t.Errorf("totals: %+v backend=%+v", r, r.Backends["default"])
			}
			labels := map[string]string{"export": "feed_exported", "recovered": "feed_exported", "blank": "unknown", "stray": "", "budget": "kernel_checked", "turn_limit": "kernel_checked", "stuck": "kernel_checked"}
			for _, task := range r.Tasks {
				if task.Verdict != labels[task.Task] {
					t.Errorf("%s verdict %q", task.Task, task.Verdict)
				}
				delete(labels, task.Task)
			}
			if len(labels) != 0 {
				t.Errorf("missing tasks: %v", labels)
			}
		}
		r, err := readReport(dir)
		if err != nil {
			t.Fatal(err)
		}
		check(r)
		var out bytes.Buffer
		if err := reportCommand([]string{dir, "--json"}, &out); err != nil {
			t.Fatal(err)
		}
		var decoded runReport
		if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		check(decoded)
		out.Reset()
		if err := reportCommand([]string{dir}, &out); err != nil {
			t.Fatal(err)
		}
		textLabels := map[string]string{"export": "feed_exported", "recovered": "feed_exported", "blank": "unknown", "stray": "", "budget": "kernel_checked", "turn_limit": "kernel_checked", "stuck": "kernel_checked"}
		backendSeen := false
		for _, line := range strings.Split(out.String(), "\n") {
			fields := strings.Fields(line)
			if len(fields) > 0 {
				if verdict, ok := textLabels[fields[0]]; ok {
					if verdict == "" && len(fields) != 6 || verdict != "" && (len(fields) != 7 || fields[6] != verdict) {
						t.Errorf("task text for %s: %q, want verdict %q", fields[0], line, verdict)
					}
					delete(textLabels, fields[0])
				}
			}
			if strings.HasPrefix(line, "Backend default ") {
				backendSeen = true
				if !strings.Contains(line, "verdicts map[feed_exported:2 kernel_checked:3 unknown:1]") {
					t.Errorf("backend verdicts: %s", line)
				}
			}
		}
		if len(textLabels) != 0 || !backendSeen {
			t.Errorf("missing task or backend lines: %v, backend=%v; %s", textLabels, backendSeen, out.String())
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, data.Bytes()) {
			t.Fatal("journal changed", err)
		}
	})
}

func TestReportRecoveredFeedVerdict(t *testing.T) {
	for _, tc := range []struct {
		name          string
		journalExport bool
	}{
		{"before_export_event", false},
		{"after_export_event", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			row := oneRow(t, "decompose")
			image, key, _ := integrationFixtures(t, 1)
			edit, err := json.Marshal(map[string]string{"path": row.Path, "old_string": row.File, "new_string": decomposeEdit(row)})
			if err != nil {
				t.Fatal(err)
			}
			model := newFakeAPI([]fakeRule{{ToolCalls: []fakeScriptTool{
				{Name: "edit_file", Arguments: edit}, {Name: "lean_check"},
				{Name: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
			}}}, fakeChaos{})
			node := &leanNode{work: filepath.Join(dir, "node"), slots: make(chan struct{}, 1), secret: newRunID(), run: scriptLean(t, map[string][]string{
				"Candidate": nil, "Dependencies": {"left_sum_bound", "right_sum_bound", "left_sum_bound, right_sum_bound"},
			})}
			nodeRequests := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Header.Set("X-AgentOS-Secret", node.secret)
				node.ServeHTTP(w, r)
			})
			o := runOptions{tasks: "testdata/decompose.jsonl", image: image, out: filepath.Join(dir, "out"),
				model: "fake", keyFile: key, baseURL: "http://model", leanURL: "http://node", checkMode: "lean",
				lanes: 1, attempts: 1, maxTokens: 2048, maxTurns: 3, budget: 1,
				modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{nodeRequests}}}
			if err := runCommand(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(o.out, "journal.jsonl")
			journal, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			before, event, found := bytes.Cut(journal, []byte(`"event":"feed_export"`))
			if !found {
				t.Fatalf("missing feed export in journal: %s", journal)
			}
			end := bytes.LastIndexByte(before, '\n') + 1
			if tc.journalExport {
				next := bytes.IndexByte(event, '\n')
				if next < 0 {
					t.Fatal("unterminated feed export event")
				}
				end = len(journal) - len(event) + next + 1
			}
			if err := os.WriteFile(path, journal[:end], 0600); err != nil {
				t.Fatal(err)
			}
			requests := model.snapshot().Requests
			o.resume = o.out
			if err := runCommand(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			if model.snapshot().Requests != requests {
				t.Fatal("resume dispatched the recovered feed task again")
			}
			var out bytes.Buffer
			if err := reportCommand([]string{o.out, "--json"}, &out); err != nil {
				t.Fatal(err)
			}
			var r runReport
			if err := json.Unmarshal(out.Bytes(), &r); err != nil {
				t.Fatal(err)
			}
			want := map[string]int{"feed_exported": 1}
			b := r.Backends["default"]
			if r.Accepted != 1 || len(r.Tasks) != 1 || r.Tasks[0].Task != row.ID || r.Tasks[0].Outcome != "accepted" || r.Tasks[0].Verdict != "feed_exported" ||
				b.Accepted != 1 || !reflect.DeepEqual(r.Verdicts, want) || !reflect.DeepEqual(b.Verdicts, want) {
				t.Fatalf("report: accepted=%d tasks=%+v verdicts=%v backend_accepted=%d backend_verdicts=%v", r.Accepted, r.Tasks, r.Verdicts, b.Accepted, b.Verdicts)
			}
			if r.Reconciliation.AttemptsInterrupted != 1 || r.Reconciliation.AttemptsFinished != 0 {
				t.Fatalf("reconciliation: %+v", r.Reconciliation)
			}
		})
	}
}
