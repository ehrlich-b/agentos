package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type capRow struct {
	ID, Outcome string
	Turns       int
}

var oldRows = []capRow{{"pa-98bd12c2b343", "turn_limit", 100},
	{"pa-aa1aff79f786", "stuck", 76},
	{"pa-aa8f47de58ef", "turn_limit", 100},
	{"pa-da7ca5f7691a", "turn_limit", 100},
	{"tc-skel-tc-cstar-choi-converse-completelyPositive_iff_choi_posSemidef", "turn_limit", 100},
	{"tc-skel-tc-cstar-choi-converse-exists_minimal_kraus", "turn_limit", 100},
	{"tc-skel-tc-cstar-choi-converse-nPositive_iff_choi_posSemidef", "turn_limit", 100},
	{"tc-skel-tc-cstar-cp-radon-nikodym-compression_order_iff", "turn_limit", 100},
	{"tc-skel-tc-cstar-cp-radon-nikodym-cp_radonNikodym", "stuck", 29},
	{"tc-skel-tc-cstar-cp-radon-nikodym-identity_domination_scalar", "turn_limit", 100},
	{"tc-skel-tc-jordan-spectral-idempotent_primitive_refinement", "turn_limit", 100},
	{"tc-skel-tc-jordan-spectral-primitive_spectral_resolution", "turn_limit", 100},
	{"tc-skel-tc-jordan-spectral-spectral_resolution", "output_limit", 6},
	{"tc-skel-tc-vna-gleason-regularity-continuousOn_sphere", "stuck", 58},
	{"tc-skel-tc-vna-gleason-theorem-exists_unique_positive", "output_limit", 30},
	{"tc-skel-tc-vna-gleason-theorem-real_continuous_quadratic", "output_limit", 50},
	{"tc-skel-tc-vna-two-projections-generated-corner_commutative", "stuck", 78},
	{"tc-skel-tc-vna-two-projections-generated-corner_generated_by_compression", "interrupted", 53},
	{"tc-skel-tc-vna-two-projections-halmos-exists_linearIsometryEquiv_withLp_of_generalPosition", "stuck", 84}}
var newRows = []capRow{{"pa-98bd12c2b343", "stuck", 38},
	{"pa-aa1aff79f786", "stuck", 24},
	{"pa-aa8f47de58ef", "turn_limit", 100},
	{"pa-da7ca5f7691a", "turn_limit", 100},
	{"tc-skel-tc-cstar-choi-converse-completelyPositive_iff_choi_posSemidef", "output_limit", 26},
	{"tc-skel-tc-cstar-choi-converse-exists_minimal_kraus", "turn_limit", 100},
	{"tc-skel-tc-cstar-choi-converse-nPositive_iff_choi_posSemidef", "output_limit", 95},
	{"tc-skel-tc-cstar-cp-radon-nikodym-compression_order_iff", "turn_limit", 100},
	{"tc-skel-tc-cstar-cp-radon-nikodym-cp_radonNikodym", "output_limit", 15},
	{"tc-skel-tc-cstar-cp-radon-nikodym-identity_domination_scalar", "turn_limit", 100},
	{"tc-skel-tc-jordan-spectral-idempotent_primitive_refinement", "output_limit", 19},
	{"tc-skel-tc-jordan-spectral-primitive_spectral_resolution", "output_limit", 41},
	{"tc-skel-tc-jordan-spectral-spectral_resolution", "turn_limit", 100},
	{"tc-skel-tc-vna-gleason-regularity-continuousOn_sphere", "stuck", 77},
	{"tc-skel-tc-vna-gleason-theorem-exists_unique_positive", "stuck", 64},
	{"tc-skel-tc-vna-gleason-theorem-real_continuous_quadratic", "stuck", 94},
	{"tc-skel-tc-vna-two-projections-generated-corner_commutative", "output_limit", 27},
	{"tc-skel-tc-vna-two-projections-generated-corner_generated_by_compression", "output_limit", 7},
	{"tc-skel-tc-vna-two-projections-halmos-exists_linearIsometryEquiv_withLp_of_generalPosition", "stuck", 90}}

type comparisonTest struct {
	Comparison struct {
		Matched      int      `json:"matched"`
		PriorCaps    int      `json:"prior_cap_count"`
		RepeatIDs    []string `json:"repeat_ids"`
		RepeatCount  int      `json:"repeat_count"`
		RepeatTurns  int      `json:"repeat_turns"`
		CurrentTurns int      `json:"current_turns"`
		Share        *float64 `json:"share_pct"`
		NewWins      int      `json:"new_wins"`
		PreviousOnly []string `json:"previous_only"`
		CurrentOnly  []string `json:"current_only"`
		Gaps         []string `json:"gaps"`
	} `json:"comparison"`
}

func journal(t *testing.T, rows []capRow, extra string) string {
	t.Helper()
	d := t.TempDir()
	var b strings.Builder
	fmt.Fprintln(&b, `{"event":"run_start","run":"test","flags":{"check_mode":"lean"}}`)
	for _, r := range rows {
		fmt.Fprintf(&b, `{"event":"task_end","task":%q,"outcome":%q,"turns":%d}`+"\n", r.ID, r.Outcome, r.Turns)
	}
	fmt.Fprintf(&b, `{"event":"run_end","task_count":%d,"stop_reason":"done"}`+"\n", len(rows))
	b.WriteString(extra)
	if err := os.WriteFile(filepath.Join(d, "journal.jsonl"), []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	return d
}
func TestReportRepeatCaps(t *testing.T) {
	old := journal(t, oldRows, "")
	reversed := append([]capRow(nil), newRows...)
	for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
		reversed[i], reversed[j] = reversed[j], reversed[i]
	}
	current := journal(t, reversed, "")
	check := func(t *testing.T, dir string, repeats, turns, wins int, share float64) {
		t.Helper()
		var b bytes.Buffer
		if err := reportCommand([]string{"--json", "--compare", old, dir}, &b); err != nil {
			t.Fatal(err)
		}
		var v comparisonTest
		if err := json.Unmarshal(b.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		c := v.Comparison
		if c.Matched != 19 || c.PriorCaps != 10 || c.RepeatCount != repeats || c.RepeatTurns != turns || c.CurrentTurns != 1217 || c.Share == nil || *c.Share != share || c.NewWins != wins || len(c.PreviousOnly) != 0 || len(c.CurrentOnly) != 0 {
			t.Fatalf("comparison: %+v", c)
		}
		expected := []string{oldRows[2].ID, oldRows[3].ID, oldRows[5].ID, oldRows[7].ID, oldRows[9].ID}
		if wins == 1 {
			expected = expected[1:]
		}
		if strings.Join(c.RepeatIDs, ",") != strings.Join(expected, ",") {
			t.Fatalf("repeat IDs: %v", c.RepeatIDs)
		}
		b.Reset()
		if err := reportCommand([]string{"--compare", old, dir}, &b); err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{fmt.Sprintf("%.1f%%", share), fmt.Sprint(turns), "1217", "Matched 19", "prior caps 10", fmt.Sprintf("repeat count %d", repeats), fmt.Sprintf("new wins %d", wins), "previous only []", "current only []", strings.Join(expected, " ")} {
			if !strings.Contains(b.String(), s) {
				t.Fatalf("missing %q: %s", s, b.String())
			}
		}
	}
	t.Run("baseline", func(t *testing.T) { check(t, current, 5, 500, 0, 41.1) })
	t.Run("resume", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(`{"event":"run_resume"}` + "\n")
		for _, r := range reversed {
			if r.ID == oldRows[2].ID {
				fmt.Fprintf(&b, `{"event":"attempt_start","task":%q,"attempt":1}`+"\n", r.ID)
				fmt.Fprintf(&b, `{"event":"attempt_end","task":%q,"attempt":1,"outcome":"accepted","exit_reason":"turn_limit"}`+"\n", r.ID)
				r.Outcome = "accepted"
			}
			fmt.Fprintf(&b, `{"event":"task_end","task":%q,"outcome":%q,"turns":%d}`+"\n", r.ID, r.Outcome, r.Turns)
		}
		b.WriteString(`{"event":"run_end","task_count":19,"stop_reason":"done"}` + "\n")
		check(t, journal(t, reversed, b.String()), 4, 400, 1, 32.9)
	})
	for _, tc := range []struct{ name, from, to, reason string }{
		{"mismatch", `"task":"` + newRows[0].ID + `"`, `"task":"extra-id"`, "mismatched task sets"},
		{"duplicate", `"task":"` + newRows[0].ID + `"`, `"task":"` + newRows[1].ID + `"`, "duplicate IDs"},
		{"missing_turns", `"turns":38`, `"turns":null`, "missing turns"},
		{"bad_count", `"task_count":19`, `"task_count":20`, "bad final task_count"},
		{"missing_end", `"event":"run_end"`, `"event":"other"`, "missing run_end since resume"},
		{"pending", `"event":"run_end"`, `"event":"attempt_start","task":"pending","attempt":1}
{"event":"run_end"`, "pending attempts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := journal(t, newRows, "")
			path := filepath.Join(d, "journal.jsonl")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			changed := strings.Replace(string(data), tc.from, tc.to, 1)
			if changed == string(data) {
				t.Fatal("fixture replacement failed")
			}
			if err = os.WriteFile(path, []byte(changed), 0600); err != nil {
				t.Fatal(err)
			}
			var b bytes.Buffer
			if err = reportCommand([]string{"--json", "--compare", old, d}, &b); err != nil {
				t.Fatal(err)
			}
			var v comparisonTest
			if err = json.Unmarshal(b.Bytes(), &v); err != nil {
				t.Fatal(err)
			}
			if v.Comparison.Share != nil || !strings.Contains(strings.Join(v.Comparison.Gaps, ","), tc.reason) {
				t.Fatalf("gap: %+v", v.Comparison)
			}
			if tc.name == "mismatch" && (strings.Join(v.Comparison.PreviousOnly, ",") != newRows[0].ID || strings.Join(v.Comparison.CurrentOnly, ",") != "extra-id") {
				t.Fatalf("unmatched: %+v", v.Comparison)
			}
			b.Reset()
			if err = reportCommand([]string{"--compare", old, d}, &b); err != nil || !strings.Contains(b.String(), "n/a") || !strings.Contains(b.String(), tc.reason) || (tc.name == "mismatch" && (!strings.Contains(b.String(), newRows[0].ID) || !strings.Contains(b.String(), "extra-id"))) {
				t.Fatalf("text: %s %v", b.String(), err)
			}
		})
	}
	t.Run("zero", func(t *testing.T) {
		rows := append([]capRow(nil), newRows...)
		for i := range rows {
			rows[i].Turns = 0
		}
		d := journal(t, rows, "")
		var b bytes.Buffer
		if err := reportCommand([]string{"--json", "--compare", old, d}, &b); err != nil {
			t.Fatal(err)
		}
		var v comparisonTest
		if err := json.Unmarshal(b.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		if v.Comparison.Share != nil || !strings.Contains(strings.Join(v.Comparison.Gaps, ","), "zero denominator") {
			t.Fatal(b.String())
		}
		b.Reset()
		if err := reportCommand([]string{"--compare", old, d}, &b); err != nil || !strings.Contains(b.String(), "n/a") || !strings.Contains(b.String(), "zero denominator") {
			t.Fatal(b.String(), err)
		}
	})

	t.Run("ordinary", func(t *testing.T) {
		var b bytes.Buffer
		if err := reportCommand([]string{"--json", old}, &b); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(b.String(), `"comparison"`) {
			t.Fatal(b.String())
		}
	})
}
