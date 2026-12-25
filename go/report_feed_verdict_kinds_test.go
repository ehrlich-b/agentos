package main

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"
)

func TestReportFeedVerdictKinds(t *testing.T) {
	for _, kind := range []string{"formalize-proofwiki", "decompose"} {
		t.Run(kind, func(t *testing.T) {
			row := oneRow(t, kind)
			node := scriptLean(t, map[string][]string{"Candidate": nil, "Dependencies": {"left_sum_bound", "right_sum_bound", "left_sum_bound, right_sum_bound"}, "Statement": {row.Decl}, "Triviality": {"sorryAx"}, "Mathlib": {"sorryAx"}})
			dir := t.TempDir()
			exerciseRows(t, dir, []task{row}, node, "match")
			report, err := readReport(filepath.Join(dir, "out"))
			if err != nil {
				t.Fatal(err)
			}
			if report.Accepted != 1 || !reflect.DeepEqual(report.Verdicts, map[string]int{"feed_exported": 1}) || len(report.Tasks) != 1 || report.Tasks[0].Task != row.ID || report.Tasks[0].Verdict != "feed_exported" {
				t.Fatalf("report: %+v", report)
			}
		})
	}
	t.Run("proof", func(t *testing.T) {
		image, key, _ := integrationFixtures(t, 1)
		model := newFakeAPI([]fakeRule{{ToolCalls: []fakeScriptTool{
			{Name: "edit_file", Arguments: json.RawMessage(`{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`)},
			{Name: "lean_check"}, {Name: "finish", Arguments: json.RawMessage(`{"status":"proved"}`)},
		}}}, fakeChaos{})
		o := runOptions{tasks: "testdata/legacy-proof-metadata.jsonl", image: image, out: filepath.Join(t.TempDir(), "out"), model: "fake", keyFile: key, baseURL: "http://model", leanURL: "http://node", checkMode: "lean", lanes: 1, attempts: 1, maxTokens: 2048, maxTurns: 3, budget: 1, modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{fakeLean()}}}
		if err := runCommand(context.Background(), o); err != nil {
			t.Fatal(err)
		}
		report, err := readReport(o.out)
		if err != nil {
			t.Fatal(err)
		}
		if report.Accepted != 1 || !reflect.DeepEqual(report.Verdicts, map[string]int{"kernel_checked": 1}) || len(report.Tasks) != 1 || report.Tasks[0].Verdict != "kernel_checked" {
			t.Fatalf("report: %+v", report)
		}
	})
}
