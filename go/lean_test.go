package main

import "testing"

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
