package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"unicode"
)

// statementHash conservatively normalizes named declaration binders, leaving
// free identifiers, qualified names and nested binders unchanged.
func statementHash(region string) string {
	loc := declPattern.FindStringSubmatchIndex(region)
	if loc == nil {
		return ""
	}
	rest := region[loc[3]:]
	end := strings.Index(rest, ":=")
	if end < 0 {
		return ""
	}
	var tokens []string
	rs := []rune(rest[:end])
	for i := 0; i < len(rs); {
		if unicode.IsSpace(rs[i]) {
			i++
			continue
		}
		start := i
		if unicode.IsLetter(rs[i]) || rs[i] == '_' {
			i++
			for i < len(rs) && (unicode.IsLetter(rs[i]) || unicode.IsDigit(rs[i]) || rs[i] == '_' || rs[i] == '\'' || unicode.IsMark(rs[i])) {
				i++
			}
		} else if unicode.IsDigit(rs[i]) {
			i++
			for i < len(rs) && (unicode.IsDigit(rs[i]) || unicode.IsLetter(rs[i])) {
				i++
			}
		} else if rs[i] == '"' {
			i++
			for i < len(rs) {
				if rs[i] == '\\' && i+1 < len(rs) {
					i += 2
					continue
				}
				if rs[i] == '"' {
					i++
					break
				}
				i++
			}
		} else {
			i++
		}
		tokens = append(tokens, string(rs[start:i]))
	}
	names := map[string]string{}
	next := 0
	bodyStart := 0
	for i := 0; i < len(tokens); {
		open := tokens[i]
		close := ""
		switch open {
		case "(":
			close = ")"
		case "{":
			close = "}"
		case "[":
			close = "]"
		case "⦃":
			close = "⦄"
		}
		if close == "" {
			break
		}
		j := i + 1
		for j < len(tokens) && isBinderName(tokens[j]) {
			j++
		}
		if j >= len(tokens) || tokens[j] != ":" {
			break
		}
		pending := map[string]string{}
		for k := i + 1; k < j; k++ {
			if tokens[k] != "_" {
				pending[tokens[k]] = fmt.Sprintf("$%d", next)
				tokens[k] = pending[tokens[k]]
				next++
			}
		}
		depth := 1
		shadowRisk := false
		k := j + 1
		for ; k < len(tokens) && depth > 0; k++ {
			if tokens[k] == open {
				depth++
			}
			if tokens[k] == close {
				depth--
			}
			if tokens[k] == "∀" || tokens[k] == "∃" || tokens[k] == "fun" || tokens[k] == "let" {
				shadowRisk = true
			}
			if replacement, ok := names[tokens[k]]; !shadowRisk && ok && (k == 0 || tokens[k-1] != ".") && (k+1 >= len(tokens) || tokens[k+1] != ".") {
				tokens[k] = replacement
			}
		}
		if depth != 0 {
			return ""
		}
		for name, replacement := range pending {
			names[name] = replacement
		}
		i = k
		bodyStart = k
	}
	for i := bodyStart; i < len(tokens); i++ {
		t := tokens[i]
		if t == "∀" || t == "∃" || t == "fun" || t == "let" {
			break
		}
		if replacement, ok := names[t]; ok && (i == 0 || tokens[i-1] != ".") && (i+1 >= len(tokens) || tokens[i+1] != ".") {
			tokens[i] = replacement
		}
	}
	return digest(strings.Join(tokens, "\x00"))
}
func isBinderName(s string) bool {
	r := []rune(s)
	return len(r) > 0 && (unicode.IsLetter(r[0]) || r[0] == '_')
}

func loadDedupeFile(file string, hashes map[string]bool) error {
	if file == "" {
		return nil
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 16<<20)
	line := 0
	for sc.Scan() {
		line++
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var row struct {
			File      string `json:"file"`
			Decl      string `json:"decl"`
			Statement string `json:"statement"`
		}
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			return fmt.Errorf("dedupe file line %d: %w", line, err)
		}
		region := row.Statement
		if row.File != "" && row.Decl != "" {
			a, b, e := proofRegion(row.File, row.Decl)
			if e != nil {
				return fmt.Errorf("dedupe file line %d: %w", line, e)
			}
			region = row.File[a:b]
		}
		h := statementHash(region)
		if h == "" {
			return fmt.Errorf("dedupe file line %d: expected file and decl or a full declaration in statement", line)
		}
		hashes[h] = true
	}
	return sc.Err()
}
