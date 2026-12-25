package main

import (
	"os"
	"strings"
	"testing"
)

func TestProofRegionDeclarationNames(t *testing.T) {
	const decl = "TauCetiRoadmap.NoncompactQuantumSymmetry.SystemOfImprimitivity.exists_induced"
	const namespace = "namespace TauCetiRoadmap.NoncompactQuantumSymmetry\n\n"
	const proof = " : True := by\n  trivial\n\n"
	const plain = "theorem exists_induced" + proof
	const dotted = "theorem SystemOfImprimitivity.exists_induced" + proof
	const multiple = "lemma NoncompactQuantumSymmetry.SystemOfImprimitivity.exists_induced" + proof
	const full = "theorem " + decl + proof
	const wrongPrefix = "theorem Other.exists_induced" + proof
	for _, tc := range []struct {
		name, before, body, want string
	}{
		{name: "plain", body: plain, want: plain},
		{name: "dotted", body: dotted, want: dotted},
		{name: "multiple qualifiers", body: multiple, want: multiple},
		{name: "fully qualified", body: full, want: full},
		{name: "wrong prefix", body: wrongPrefix},
		{name: "wrong name", body: "theorem SystemOfImprimitivity.exists_induced_extra" + proof},
		{name: "ignore different declaration", before: wrongPrefix, body: dotted, want: dotted},
		{name: "two matches", body: plain + dotted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := namespace + tc.before
			text := prefix + tc.body + "end TauCetiRoadmap.NoncompactQuantumSymmetry\n"
			start, end, err := proofRegion(text, decl)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("expected declaration lookup to fail for %q", tc.body)
				}
				return
			}
			if err != nil || start != len(prefix) || end != start+len(tc.want) {
				t.Fatalf("proofRegion = [%d:%d], %v; want [%d:%d]", start, end, err, len(prefix), len(prefix)+len(tc.want))
			}
		})
	}
}

func TestProofRegionBoundaries(t *testing.T) {
	const statement = "theorem foo :\ntheorem_name = f theorem\n"
	const assigned = "theorem foo : True := by\n  trivial\n\n| continuation\n"
	for _, tc := range []struct {
		name, region, next string
	}{
		{name: "declaration", region: statement, next: "theorem bar : True := by trivial"},
		{name: "attribute", region: statement, next: "@[simp]"},
		{name: "block comment", region: statement, next: "/- next declaration -/"},
		{name: "line comment", region: statement, next: "-- next declaration"},
		{name: "directive", region: statement, next: "#check Nat"},
		{name: "non-command after assignment", region: assigned, next: "extra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, end, err := proofRegion(tc.region+tc.next+"\n", "foo")
			if err != nil || start != 0 || end != len(tc.region) {
				t.Fatalf("proofRegion = [%d:%d], %v; want [0:%d]", start, end, err, len(tc.region))
			}
		})
	}
}

func TestProofValidationColumnZero(t *testing.T) {
	const decl = "nl1130_07a0e438_52d0_58ee_9a14_579f19e0a9f9_3e7fa6d69d"
	const proof = `by
  constructor
  · rintro ⟨x, hx⟩
    nlinarith [sq_nonneg (x + 2)]
  · intro hk
    refine ⟨Real.sqrt (4 - k) - 2, ?_⟩
    have hs := Real.sq_sqrt (show 0 ≤ 4 - k by linarith)
    nlinarith`
	data, err := os.ReadFile("testdata/numinamath-07a0e438.lean")
	if err != nil {
		t.Fatal(err)
	}
	skeleton := string(data)
	solved := strings.Replace(skeleton, ":= sorry", ":= "+proof, 1)
	const declaration = "theorem " + decl
	_, body, found := strings.Cut(solved, declaration)
	if !found || solved == skeleton {
		t.Fatal("fixture must contain the declaration and its sorry")
	}
	wantRegion := declaration + body
	changed := strings.Replace(solved, "\n(∃ x : ℝ, x ^ 2 + 4 * x", "\n(∃ x : ℝ, x ^ 2 + 5 * x", 1)
	for _, tc := range []struct {
		name, edited, wantError string
	}{
		{name: "proof replacement", edited: solved},
		{name: "changed signature", edited: changed, wantError: "declaration signature changed"},
		{name: "appended theorem excluded", edited: solved + "theorem extra : True := by trivial\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, region, hasSorry, err := validateProofForCheck(skeleton, tc.edited, decl, false)
			if tc.wantError != "" {
				if err == nil || err.Error() != tc.wantError {
					t.Fatalf("validateProofForCheck error = %v; want %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if text != solved || region != wantRegion || hasSorry {
				t.Fatalf("validateProofForCheck returned text %q, region %q, hasSorry %t", text, region, hasSorry)
			}
		})
	}
}

func TestProofValidationStatementLayouts(t *testing.T) {
	for _, tc := range []struct {
		name, signature string
	}{
		{name: "indented continuation", signature: "theorem foo :\n  True := "},
		{name: "one line", signature: "theorem foo : True := "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const prefix = "import Mathlib\n\n"
			const suffix = "theorem bar : True := by trivial\n"
			region := tc.signature + "by\n  trivial\n\n"
			skeleton := prefix + tc.signature + "sorry\n\n" + suffix
			text, gotRegion, hasSorry, err := validateProofForCheck(skeleton, prefix+region+suffix, "foo", false)
			if err != nil || text != prefix+region || gotRegion != region || hasSorry {
				t.Fatalf("validateProofForCheck returned text %q, region %q, hasSorry %t, error %v", text, gotRegion, hasSorry, err)
			}
		})
	}
}

func TestProofValidation(t *testing.T) {
	base := "import Mathlib\n\ntheorem foo : True := by\n  sorry\n\ntheorem bar : True := by\n  trivial\n"
	for _, tc := range []struct {
		edited string
		ok     bool
	}{
		{"import Mathlib\n\ntheorem foo : True := by\n  trivial\n\ntheorem bar : True := by\n  trivial\n", true},
		{"import Mathlib\n\ntheorem foo : True := by\n  #eval 1\n", false},
		{"import Mathlib\n\ntheorem foo : True := by\n  theorem bar : True := by trivial\n", false},
		{"import Mathlib\n\ntheorem foo : False := by\n  trivial\n", false},
	} {
		_, _, err := validateProof(base, tc.edited, "foo")
		if (err == nil) != tc.ok {
			t.Errorf("%q: %v", tc.edited, err)
		}
	}
}
func TestParseLeanMessages(t *testing.T) {
	m := parseLeanMessages("Check.lean:3:5: warning (foo): hello\n  continued\nCheck.lean:4:1: error: bad\n")
	if len(m) != 2 || m[0].Line != 3 || m[0].Text != "hello\n  continued" || m[1].Severity != "error" {
		t.Fatal(m)
	}
}
