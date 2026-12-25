//go:build scoreboard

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

func scoreboardReport(t *testing.T, out string) runReport {
	t.Helper()
	var output bytes.Buffer
	if err := reportCommand([]string{"--json", out}, &output); err != nil {
		t.Fatal(err)
	}
	var report runReport
	if err := json.Unmarshal(output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	return report
}

func TestScoreboardDeepSeekVLLMRunResume(t *testing.T) {
	for _, provider := range []string{"deepseek", "vllm"} {
		t.Run(provider, func(t *testing.T) {
			image, key, tasks := integrationFixtures(t, 2)
			out := filepath.Join(t.TempDir(), "run")
			api := newFakeAPI([]fakeRule{{Tool: "finish", Arguments: json.RawMessage(`{"status":"stuck"}`)}}, fakeChaos{})
			opts := runOptions{
				tasks: tasks, image: image, out: out, keyFile: key, baseURL: "https://api.deepseek.com",
				model: "deepseek-flash", effort: "low", checkMode: "review", allowPeak: true,
				lanes: 1, attempts: 1, maxTurns: 1, maxTokens: 1024, budget: 1,
				modelHTTP: &http.Client{Transport: testTransport{api}},
			}
			if provider == "vllm" {
				api.vllm = true
				opts.baseURL = "http://vllm/v1"
				opts.keyFile = ""
				opts.modelHTTP = vllmPipe(t, api)
			}
			if err := runCommand(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			initial := scoreboardReport(t, out)
			if initial.Sessions != 2 || initial.Reconciliation.HTTPStarted != 2 || initial.Reconciliation.HTTPOk != 2 || api.snapshot().Requests != 2 {
				t.Fatalf("initial run reconciliation: %+v", initial.Reconciliation)
			}

			// Restore the journal prefix that would survive a crash during the second request.
			journal := filepath.Join(out, "journal.jsonl")
			data, err := os.ReadFile(journal)
			if err != nil {
				t.Fatal(err)
			}
			var prefix bytes.Buffer
			found := false
			for line := range bytes.Lines(data) {
				prefix.Write(line)
				if bytes.Contains(line, []byte(`"event":"http_attempt_start"`)) && bytes.Contains(line, []byte(`"task":"task001"`)) {
					found = true
					break
				}
			}
			if !found {
				t.Fatal("journal has no second HTTP attempt")
			}
			prefix.WriteString(`{"partial":`)
			if err := os.WriteFile(journal, prefix.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			opts.resume = out
			for range 2 {
				if err := runCommand(context.Background(), opts); err != nil {
					t.Fatal(err)
				}
				report := scoreboardReport(t, out)
				c := report.Reconciliation
				if api.snapshot().Requests != 3 || report.Sessions != 2 || len(report.Tasks) != 2 ||
					c.HTTPStarted != 3 || c.HTTPOk != 2 || c.HTTPUnknownCrash != 1 || c.HTTPPending != 0 || len(c.HTTPErrors) != 0 ||
					c.Requests != 2 || c.RequestsOK != 2 || c.RequestsFailed != 0 ||
					c.AttemptsStarted != 3 || c.AttemptsFinished != 2 || c.AttemptsInterrupted != 1 || c.AttemptsPending != 0 {
					t.Fatalf("resumed run reconciliation: %+v (%d provider requests)", c, api.snapshot().Requests)
				}
			}
		})
	}
}

func TestScoreboardGenerateReport(t *testing.T) {
	opts, requests := testGenerateFakeLane(t)
	report := scoreboardReport(t, opts.out)
	c := report.Reconciliation
	if report.Total != 1 || len(report.Tasks) != 1 || requests == 0 ||
		int64(c.Requests) != requests || c.RequestsOK != c.Requests || c.RequestsFailed != 0 ||
		c.HTTPStarted != c.Requests || c.HTTPOk != c.Requests || c.HTTPPending != 0 || c.HTTPUnknownCrash != 0 || len(c.HTTPErrors) != 0 {
		t.Fatalf("generate report does not reconcile with %d provider requests: %+v", requests, c)
	}
}
