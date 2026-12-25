package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const forbiddenWithoutSorry = `\b(?:admit|native_decide|run_cmd|run_tac|run_elab|run_meta|initialize|unsafe|implemented_by|extern|set_option|macro|elab|syntax|notation|import|axiom)\b|#(?:eval|exit|print|check|reduce)\b|\b(?:IO|System)\.`

var forbidden = regexp.MustCompile(`(?i)\bsorry\b|` + forbiddenWithoutSorry)
var forbiddenForSorryGoals = regexp.MustCompile(`(?i)` + forbiddenWithoutSorry)
var declarationCommand = regexp.MustCompile(`\b(?:theorem|lemma|def|abbrev|instance|example|structure|class|inductive|open|namespace|section|end|variable|universe|attribute|mutual|opaque)\b`)
var proofRegionCommandStart = regexp.MustCompile(`^(?:` + declarationCommand.String() + `|@\[|/-|--|#)`)

// proofRegion returns the target declaration and its byte offsets.
func proofRegion(text, decl string) (int, int, error) {
	if decl == "" || strings.HasSuffix(decl, ".") {
		return 0, 0, fmt.Errorf("empty declaration")
	}
	// The surrounding namespace can supply any leading components of decl.
	names := []string{regexp.QuoteMeta(decl)}
	for i := 0; i < len(decl); i++ {
		if decl[i] == '.' {
			names = append(names, regexp.QuoteMeta(decl[i+1:]))
		}
	}
	pattern, err := regexp.Compile(`(?m)^(?:(?:private|protected|noncomputable)\s+)*(?:theorem|lemma|def|abbrev|instance)\s+(?:` + strings.Join(names, "|") + `)(?:\s|\{|\(|\[|:|$)`)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid declaration name: %w", err)
	}
	loc := pattern.FindAllStringIndex(text, 2)
	if len(loc) != 1 {
		return 0, 0, fmt.Errorf("expected exactly one declaration %s", decl)
	}
	start := loc[0][0]
	end := len(text)
	rest := text[start:]
	first := strings.IndexByte(rest, '\n')
	if first >= 0 {
		hasAssignment := strings.Contains(rest[:first], ":=")
		offset := start + first + 1
		for offset < len(text) {
			next := strings.IndexByte(text[offset:], '\n')
			lineEnd := len(text)
			if next >= 0 {
				lineEnd = offset + next
			}
			line := text[offset:lineEnd]
			// A statement can continue at column zero until its first :=.
			if strings.TrimSpace(line) != "" && line[0] != ' ' && line[0] != '\t' && line[0] != '|' &&
				(hasAssignment || proofRegionCommandStart.MatchString(line)) {
				end = offset
				break
			}
			hasAssignment = hasAssignment || strings.Contains(line, ":=")
			if next < 0 {
				break
			}
			offset = lineEnd + 1
		}
	}
	return start, end, nil
}

func validateProof(skeleton, edited, decl string) (string, string, error) {
	text, region, _, err := validateProofForCheck(skeleton, edited, decl, false)
	return text, region, err
}

func validateProofForCheck(skeleton, edited, decl string, allowSorry bool) (string, string, bool, error) {
	a, b, err := proofRegion(skeleton, decl)
	if err != nil {
		return "", "", false, err
	}
	x, y, err := proofRegion(edited, decl)
	if err != nil {
		return "", "", false, err
	}
	if skeleton[:a] != edited[:x] {
		return "", "", false, fmt.Errorf("prefix changed")
	}
	original, region := skeleton[a:b], edited[x:y]
	i, j := strings.Index(original, ":="), strings.Index(region, ":=")
	if i < 0 || j < 0 || original[:i+2] != region[:j+2] {
		return "", "", false, fmt.Errorf("declaration signature changed")
	}
	hasSorry, err := inspectProof(region[j+2:], allowSorry)
	if err != nil {
		return "", "", false, err
	}
	return skeleton[:a] + region, region, hasSorry, nil
}

func filterProof(proof string) error {
	_, err := inspectProof(proof, false)
	return err
}

func inspectProof(proof string, allowSorry bool) (bool, error) {
	if !utf8.ValidString(proof) {
		return false, fmt.Errorf("forbidden invalid UTF-8")
	}
	for _, r := range proof {
		if unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t') {
			return false, fmt.Errorf("forbidden invisible control character")
		}
	}
	// A block comment can consume server-appended commands; reject the syntax
	// entirely rather than trying to duplicate Lean's nested comment lexer.
	if strings.Contains(proof, "/-") || strings.Contains(proof, "-/") {
		return false, fmt.Errorf("forbidden block comment in proof")
	}
	m := forbidden.FindString(proof)
	hasSorry := allowSorry && strings.EqualFold(m, "sorry")
	if hasSorry {
		m = forbiddenForSorryGoals.FindString(proof)
	}
	if m != "" {
		return false, fmt.Errorf("forbidden proof text: %s", m)
	}
	if m := declarationCommand.FindString(proof); m != "" {
		return false, fmt.Errorf("forbidden command in proof: %s", strings.TrimSpace(m))
	}
	return hasSorry, nil
}
func digest(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

type leanMessage struct {
	File           string
	Line, Column   int
	Severity, Text string
}

var leanLine = regexp.MustCompile(`^(.+?):([0-9]+):([0-9]+):\s*(error|warning|information)(?:\s*\([^)]*\))?:\s*(.*)$`)

func parseLeanMessages(s string) []leanMessage {
	var out []leanMessage
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if m := leanLine.FindStringSubmatch(line); m != nil {
			var n, c int
			fmt.Sscanf(m[2], "%d", &n)
			fmt.Sscanf(m[3], "%d", &c)
			out = append(out, leanMessage{m[1], n, c, m[4], m[5]})
		} else if len(out) > 0 && line != "" {
			out[len(out)-1].Text += "\n" + line
		}
	}
	return out
}
