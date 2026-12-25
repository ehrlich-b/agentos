//go:build linux

package main

import (
	"path/filepath"
	"testing"
)

func TestBenchSimulacrumFragment(t *testing.T) {
	var probe benchProbe
	if err := readBenchJSON(filepath.Join("testdata", "shell-gnu", "probe.json"), &probe); err != nil {
		t.Fatal(err)
	}
	if len(probe.Cases) != 94 || len(probe.Files) == 0 || probe.Cases[0].Command != "ls" {
		t.Fatalf("unexpected probe: %d cases, %d files", len(probe.Cases), len(probe.Files))
	}
	cases, err := readBenchCases(filepath.Join("testdata", "bench-simulacrum", "transcripts.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 320 || cases[0].Command == "" || cases[0].Source == "" || cases[0].Line != 5 || cases[0].Call != 1 {
		t.Fatalf("unexpected transcript manifest: %d cases, first %+v", len(cases), cases[0])
	}

	reference := benchResult{Status: 0, Stdout: summarizeBenchOutput("expected\n"), Stderr: summarizeBenchOutput("")}
	rows := []struct {
		name string
		got  benchResult
		want string
	}{
		{"exact", reference, "exact"},
		{"visible error", benchResult{Status: 2, Stdout: summarizeBenchOutput(""), Stderr: summarizeBenchOutput("unsupported\n")}, "honest-refusal"},
		{"silent wrong", benchResult{Status: 0, Stdout: summarizeBenchOutput("wrong\n"), Stderr: summarizeBenchOutput("")}, "silent-wrong"},
	}
	var score benchScore
	for _, row := range rows {
		if got := score.add(row.got, reference); got != row.want {
			t.Errorf("%s: got %q, want %q", row.name, got, row.want)
		}
	}
	if score != (benchScore{Exact: 1, HonestRefusal: 1, SilentWrong: 1}) {
		t.Errorf("unexpected totals: %+v", score)
	}
}
