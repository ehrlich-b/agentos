package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestResumePacketReconcile(t *testing.T) {
	for _, tc := range []struct {
		name                                               string
		orphan, missing, changed, conflict, failed, pooled bool
	}{
		{name: "conflict", conflict: true}, {name: "pooled_conflict", conflict: true, pooled: true}, {name: "conflict_failed_retry", conflict: true, failed: true}, {name: "pooled_conflict_failed_retry", conflict: true, failed: true, pooled: true}, {name: "orphan", orphan: true}, {name: "orphan_missing", orphan: true, missing: true}, {name: "orphan_changed_signature", orphan: true, changed: true}, {name: "clean"},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			if tc.pooled {
				o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					serveBackendFake(api, w, req)
				})}}
				o.backendsFile = filepath.Join(t.TempDir(), "backends.json")
				if err := os.WriteFile(o.backendsFile, []byte(twoBackends), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := runCommand(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			journal := filepath.Join(out, "journal.jsonl")
			packet := filepath.Join(out, "packets", "one")
			if tc.orphan {
				data, err := os.ReadFile(journal)
				if err != nil {
					t.Fatal(err)
				}
				var prefix bytes.Buffer
				found := false
				for _, line := range bytes.Split(data, []byte("\n")) {
					if bytes.Contains(line, []byte(`"event":"attempt_end"`)) {
						found = true
						break
					}
					if len(line) > 0 {
						prefix.Write(line)
						prefix.WriteByte('\n')
					}
				}
				if !found {
					t.Fatal("no attempt end")
				}
				if err := os.WriteFile(journal, prefix.Bytes(), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.missing || tc.conflict {
				if err := os.Remove(filepath.Join(packet, "decl.lean")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.changed {
				for _, name := range []string{"decl.lean", "file.lean"} {
					p := filepath.Join(packet, name)
					data, err := os.ReadFile(p)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(p, bytes.Replace(data, []byte("foo : True"), []byte("foo : False"), 1), 0600); err != nil {
						t.Fatal(err)
					}
				}
				p := filepath.Join(packet, "check.json")
				data, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				var check checkResult
				if err := json.Unmarshal(data, &check); err != nil {
					t.Fatal(err)
				}
				file, err := os.ReadFile(filepath.Join(packet, "file.lean"))
				if err != nil {
					t.Fatal(err)
				}
				check.SHA = digest(string(file) + "\x00foo")
				data, _ = json.Marshal(check)
				if err := os.WriteFile(p, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.failed {
				api = newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}}, fakeChaos{})
				if tc.pooled {
					o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
						serveBackendFake(api, w, req)
					})}}
				} else {
					o.modelHTTP = &http.Client{Transport: testTransport{api}}
				}
			}
			before := api.snapshot().Requests
			o.resume = out
			if err := runCommand(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			requests := api.snapshot().Requests - before
			wantAttempt := tc.conflict || tc.missing || tc.changed
			if wantAttempt != (requests > 0) {
				t.Fatalf("requests=%d want attempt=%v", requests, wantAttempt)
			}
			data, err := os.ReadFile(journal)
			if err != nil {
				t.Fatal(err)
			}
			count := func(event string) int { return bytes.Count(data, []byte(`"event":"`+event+`"`)) }
			if got := count("packet_conflict"); got != btoi(tc.conflict) {
				t.Fatalf("conflicts=%d journal=%s", got, data)
			}
			if got := count("packet_recovered"); got != btoi(tc.orphan && !wantAttempt) {
				t.Fatalf("recoveries=%d journal=%s", got, data)
			}
			if tc.conflict {
				found := false
				for _, line := range bytes.Split(data, []byte("\n")) {
					var event struct{ Event, Task, Reason string }
					if json.Unmarshal(line, &event) == nil && event.Event == "packet_conflict" {
						found = event.Task == "one" && event.Reason != ""
					}
				}
				if !found {
					t.Fatal("conflict missing task or reason")
				}
			}
			if tc.orphan && !wantAttempt {
				accepted := 0
				for _, line := range bytes.Split(data, []byte("\n")) {
					var event struct{ Event, Task, Outcome string }
					if json.Unmarshal(line, &event) == nil && event.Event == "task_end" && event.Task == "one" && event.Outcome == "accepted" {
						accepted++
					}
				}
				if accepted != 1 {
					t.Fatalf("accepted task count = %d", accepted)
				}
			}

			if tc.failed {
				report, err := readReport(out)
				if err != nil {
					t.Fatal(err)
				}
				if report.Accepted != 0 || report.Backends["default"].Accepted != 0 || report.Verdicts["kernel_checked"] != 0 || report.Backends["default"].Verdicts["kernel_checked"] != 0 {
					t.Fatalf("conflicted win counted after failed retry: %+v", report)
				}
				afterRetry := api.snapshot().Requests
				for i := 0; i < 2; i++ {
					if err := runCommand(context.Background(), o); err != nil {
						t.Fatal(err)
					}
					if got := api.snapshot().Requests; got != afterRetry {
						t.Fatalf("resume %d made additional requests: before=%d after=%d", i+1, afterRetry, got)
					}
				}
				return
			}
			task := task{taskInput: taskInput{proofTaskInput: proofTaskInput{ID: "one", Path: "Proof.lean", File: "import Mathlib\n\ntheorem foo : True := by\n  sorry\n", Decl: "foo"}}}
			if !completeProofPacket(out, "one", task) {
				t.Fatal("packet invalid after resume")
			}
			if tc.orphan && !wantAttempt {
				checkReport := func() {
					t.Helper()
					report, err := readReport(out)
					if err != nil {
						t.Fatal(err)
					}
					if report.Accepted != 1 || len(report.Tasks) != 1 || report.Tasks[0].Verdict != "kernel_checked" || report.Backends["default"].Accepted != 1 || report.Verdicts["kernel_checked"] != 1 || report.Backends["default"].Verdicts["kernel_checked"] != 1 {
						t.Fatalf("recovered win missing from report: %+v", report)
					}
				}
				checkReport()
				if err := runCommand(context.Background(), o); err != nil {
					t.Fatal(err)
				}
				again, err := os.ReadFile(journal)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Count(again, []byte(`"event":"packet_recovered"`)) != 1 || api.snapshot().Requests != before {
					t.Fatal("orphan was recovered twice or requested")
				}
				checkReport()
			}
		})
	}
}
func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestPacketRetryJournalState(t *testing.T) {
	const start = `{"event":"run_start","run":"run","ts":"2026-01-01T00:00:00Z","resume_signature":"sig"}` + "\n"
	const conflict = `{"event":"packet_conflict","task":"one"}` + "\n"
	const attemptStart = `{"event":"attempt_start","task":"one","attempt":2}` + "\n"
	const failed = `{"event":"attempt_end","task":"one","attempt":2,"outcome":"stuck"}` + "\n"
	for _, tc := range []struct {
		name, events                          string
		wantRetry, wantFinished, wantAccepted bool
	}{
		{"pending", conflict, true, false, false},
		{"interrupted", conflict + attemptStart, true, false, false},
		{"recoverable", conflict + attemptStart + `{"event":"attempt_end","task":"one","attempt":2,"outcome":"budget","recoverable":true}` + "\n", true, false, false},
		{"failover", conflict + attemptStart + `{"event":"attempt_end","task":"one","attempt":2,"outcome":"backend_unavailable"}` + "\n", true, false, false},
		{"failed", conflict + attemptStart + failed, true, true, false},
		{"recovered", conflict + attemptStart + failed + `{"event":"packet_recovered","task":"one"}` + "\n", false, false, true},
		{"new_conflict", conflict + attemptStart + failed + `{"event":"packet_recovered","task":"one"}` + "\n" + conflict, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte(start+tc.events), 0600); err != nil {
				t.Fatal(err)
			}
			state, err := readResumeJournal(runOptions{out: dir, golf: true}, "sig", "sig")
			if err != nil {
				t.Fatal(err)
			}
			if state.packetRetry["one"] != tc.wantRetry || state.packetRetryFinished["one"] != tc.wantFinished || state.accepted["one"] != tc.wantAccepted {
				t.Fatalf("retry=%v finished=%v accepted=%v", state.packetRetry["one"], state.packetRetryFinished["one"], state.accepted["one"])
			}
		})
	}
}
