package main

import "testing"

func TestAxiomQueryName(t *testing.T) {
	for _, tc := range []struct{ decl, want string }{
		{"_private.A.B.Suggested.0.A.B.x", "A.B.x"},
		{"A.B.x", "A.B.x"},
		{"A.3.x", "A.3.x"},
		{"_private.0.x", "x"},
		{"_private.A.B.x", "_private.A.B.x"},
		{"_private.A.01.B.2.x", "B.2.x"},
		{"_private.«A.0.B».7.«x.y»", "«x.y»"},
	} {
		if got := axiomQueryName(tc.decl); got != tc.want {
			t.Errorf("axiomQueryName(%q) = %q, want %q", tc.decl, got, tc.want)
		}
	}
}

func TestPrivateAxiomsClean(t *testing.T) {
	const decl = "_private.A.B.Suggested.0.A.B.x"
	const clean = "'A.B.x' does not depend on any axioms"
	const remangled = "'_private._stdin.0.A.B.x' depends on axioms: [propext]"
	const sorry = "'_private._stdin.12.A.B.x' depends on axioms: [propext, sorryAx]"
	for _, tc := range []struct {
		report string
		want   bool
	}{
		{clean, true},
		{remangled, true},
		{sorry, false},
		{clean + "\n" + sorry, false},
		{"'_private.Other.0.A.B.x' does not depend on any axioms", false},
		{"'Other.A.B.x' does not depend on any axioms", false},
	} {
		if got := axiomsClean(tc.report, decl); got != tc.want {
			t.Errorf("axiomsClean(%q, %q) = %t, want %t", tc.report, decl, got, tc.want)
		}
	}
}

func TestPrivateAxiomReport(t *testing.T) {
	const decl = "_private.A.B.Suggested.0.A.B.x"
	const bare = "'A.B.x' does not depend on any axioms\n"
	const remangled = "'_private._stdin.12.A.B.x' depends on axioms: [propext]\n"
	for _, report := range []string{bare, remangled} {
		if axioms, got := axiomReport(report, decl); axioms == nil || got != report {
			t.Errorf("axiomReport(%q, %q) = %v, %q", report, decl, axioms, got)
		}
	}
	for _, report := range []string{
		bare + remangled,
		"'_private._stdin.12.A.B.x' depends on axioms: [sorryAx]\n",
		"'_private.Other.0.A.B.x' does not depend on any axioms\n",
	} {
		if axioms, got := axiomReport(report, decl); axioms != nil || got != "" {
			t.Errorf("axiomReport(%q, %q) accepted %v, %q", report, decl, axioms, got)
		}
	}
}
