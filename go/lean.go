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

var forbidden = regexp.MustCompile(`(?i)\b(sorry|admit|native_decide|run_cmd|run_tac|run_elab|run_meta|initialize|unsafe|implemented_by|extern|set_option|macro|elab|syntax|notation|import|axiom)\b|#(?:eval|exit|print|check|reduce)\b|\b(?:IO|System)\.`)
var declarationCommand = regexp.MustCompile(`\b(?:theorem|lemma|def|abbrev|instance|example|structure|class|inductive|open|namespace|section|end|variable|universe|attribute|mutual|opaque)\b`)

// proofRegion returns the target declaration and its byte offsets.
func proofRegion(text, decl string) (int, int, error) {
	name := decl
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	if name == "" {
		return 0, 0, fmt.Errorf("empty declaration")
	}
	pattern := regexp.MustCompile(`(?m)^(?:(?:private|protected|noncomputable)\s+)*(?:theorem|lemma|def|abbrev|instance)\s+` + regexp.QuoteMeta(name) + `(?:\s|\{|\(|\[|:|$)`)
	loc := pattern.FindAllStringIndex(text, -1)
	if len(loc) != 1 {
		return 0, 0, fmt.Errorf("expected exactly one declaration %s", decl)
	}
	start := loc[0][0]
	end := len(text)
	rest := text[start:]
	first := strings.IndexByte(rest, '\n')
	if first >= 0 {
		offset := start + first + 1
		for offset < len(text) {
			next := strings.IndexByte(text[offset:], '\n')
			lineEnd := len(text)
			if next >= 0 {
				lineEnd = offset + next
			}
			line := text[offset:lineEnd]
			if strings.TrimSpace(line) != "" && line[0] != ' ' && line[0] != '\t' && line[0] != '|' {
				end = offset
				break
			}
			if next < 0 {
				break
			}
			offset = lineEnd + 1
		}
	}
	return start, end, nil
}

func validateProof(skeleton, edited, decl string) (string, string, error) {
	a, b, err := proofRegion(skeleton, decl)
	if err != nil {
		return "", "", err
	}
	x, y, err := proofRegion(edited, decl)
	if err != nil {
		return "", "", err
	}
	if skeleton[:a] != edited[:x] {
		return "", "", fmt.Errorf("prefix changed")
	}
	original, region := skeleton[a:b], edited[x:y]
	i, j := strings.Index(original, ":="), strings.Index(region, ":=")
	if i < 0 || j < 0 || original[:i+2] != region[:j+2] {
		return "", "", fmt.Errorf("declaration signature changed")
	}
	if err := filterProof(region[j+2:]); err != nil {
		return "", "", err
	}
	return skeleton[:a] + region, region, nil
}
func filterProof(proof string) error {
	if !utf8.ValidString(proof) {
		return fmt.Errorf("forbidden invalid UTF-8")
	}
	for _, r := range proof {
		if unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t') {
			return fmt.Errorf("forbidden invisible control character")
		}
	}
	// A block comment can consume server-appended commands; reject the syntax
	// entirely rather than trying to duplicate Lean's nested comment lexer.
	if strings.Contains(proof, "/-") || strings.Contains(proof, "-/") {
		return fmt.Errorf("forbidden block comment in proof")
	}
	if m := forbidden.FindString(proof); m != "" {
		return fmt.Errorf("forbidden proof text: %s", m)
	}
	if m := declarationCommand.FindString(proof); m != "" {
		return fmt.Errorf("forbidden command in proof: %s", strings.TrimSpace(m))
	}
	return nil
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
