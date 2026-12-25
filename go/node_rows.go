package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	formalizeTrivialTimeout = 5 * time.Second
	formalizeSearchTimeout  = 10 * time.Second
)

var rowAxioms = regexp.MustCompile(`(?m)^'([^']+)' (does not depend on any axioms|depends on axioms:\s*\[([^]]*)\])`)

func markedAudit(output, marker string) string {
	_, tail, ok := strings.Cut(output, marker+"-begin\n")
	if !ok {
		return ""
	}
	audit, _, ok := strings.Cut(tail, marker+"-end")
	if !ok {
		return ""
	}
	return audit
}

func rowAxiomSets(output string, decls []string) ([]string, [][]string, bool) {
	matches := rowAxioms.FindAllStringSubmatch(output, -1)
	if len(matches) != len(decls) {
		return nil, nil, false
	}
	names := make([]string, len(matches))
	sets := make([][]string, len(matches))
	for i, match := range matches {
		name := match[1]
		if name != decls[i] && !strings.HasSuffix(name, "."+decls[i]) {
			return nil, nil, false
		}
		names[i] = name
		if match[3] != "" {
			for _, axiom := range strings.Split(match[3], ",") {
				sets[i] = append(sets[i], canonicalAxiomName(axiom))
			}
		}
	}
	return names, sets, true
}

func standardAxiom(name string) bool {
	return name == "propext" || name == "Classical.choice" || name == "Quot.sound"
}

func rowOnlyAxioms(axioms []string, extra string) bool {
	for _, axiom := range axioms {
		if !standardAxiom(axiom) && axiom != extra {
			return false
		}
	}
	return true
}

func (n *leanNode) checkRow(ctx context.Context, req checkRequest) (checkResult, error) {
	start := time.Now()
	res := checkResult{Decl: req.Decl, SHA: digest(req.Text + "\x00" + req.Decl), Outcome: "error"}
	if !validDecl.MatchString(req.Decl) {
		return res, fmt.Errorf("invalid declaration name")
	}
	var d decomposition
	var f formalization
	var err error
	switch req.Kind {
	case decomposeKind:
		d, err = parseDecomposition(req.Text, req.Decl)
		if err == nil {
			err = requireDecomposition(d)
		}
	case formalizeKind:
		f, err = parseFormalization(req.Text, req.Decl)
		if err == nil && f.proposition == formalizeHole {
			err = fmt.Errorf("fill the formalize type")
		}
	default:
		return res, fmt.Errorf("unknown row kind %q", req.Kind)
	}
	if err != nil {
		return res, err
	}

	select {
	case n.slots <- struct{}{}:
		defer func() { <-n.slots }()
	case <-ctx.Done():
		return infraResult(res, "", "", ctx.Err(), false), nil
	}
	res.QueueWaitMS = time.Since(start).Milliseconds()
	if err := os.MkdirAll(n.work, 0700); err != nil {
		return infraResult(res, "", "", err, false), nil
	}
	work, err := os.MkdirTemp(n.work, "row-")
	if err != nil {
		return infraResult(res, "", "", err, false), nil
	}
	defer os.RemoveAll(work)
	run := func(ctx context.Context, name, text string) (string, string, int, error) {
		file := filepath.Join(work, name+".lean")
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			return "", "", -1, err
		}
		return n.run(ctx, work, file)
	}
	compile := func(name, text string) (string, bool) {
		output, stderr, code, err := run(ctx, name, text)
		for _, msg := range parseLeanMessages(output) {
			if msg.Severity == "error" {
				res.ErrorCount++
			}
		}
		if err != nil || code != 0 && (code != 1 || res.ErrorCount == 0) {
			res = infraResult(res, stderr, output, err, code == 124 || code == 137)
			return output, false
		}
		if code != 0 || res.ErrorCount != 0 {
			res.Region = trimDiagnostic(output)
			return output, false
		}
		return output, true
	}
	elabStart := time.Now()
	output, ok := compile("Candidate", req.Text)
	res.ElaborationMS = time.Since(elabStart).Milliseconds()
	if !ok {
		return res, nil
	}

	auditStart := time.Now()
	marker := "agentos-row-" + newRunID()
	if req.Kind == decomposeKind {
		// Lean warns on each declaration that introduces a sorry, including
		// synthetic sorries. Only the named helper declarations may do so.
		allowedLines := map[int]bool{}
		line := strings.Count(d.prefix+helperStart, "\n") + 1
		code, _ := maskLean(d.region)
		for _, header := range rowHeader.FindAllStringIndex(code, -1) {
			allowedLines[line+strings.Count(code[:header[0]], "\n")] = true
		}
		for _, msg := range parseLeanMessages(output) {
			if isSorryDiagnostic(msg) && !allowedLines[msg.Line] {
				res.Outcome, res.Region = "axioms", "sorry outside a helper body"
				return res, nil
			}
		}
		// Replace helper bodies with distinct assumptions for this second
		// compilation. Lean now reports exactly which helpers the target
		// uses, and exposes any other transitive nonstandard axiom.
		var audit strings.Builder
		audit.WriteString(d.prefix)
		var decls []string
		for _, h := range d.helpers {
			fmt.Fprintln(&audit, "axiom "+h.head[strings.IndexAny(h.head, " \t")+1:])
			decls = append(decls, h.name)
		}
		audit.WriteString(d.target.file)
		decls = append(decls, req.Decl)
		auditOut, ok := compile("Dependencies", axiomAudit(audit.String(), marker, decls...))
		res.AxiomCheckMS = time.Since(auditStart).Milliseconds()
		if !ok {
			return res, nil
		}
		names, axioms, ok := rowAxiomSets(markedAudit(auditOut, marker), decls)
		if !ok {
			return infraResult(res, "", auditOut, fmt.Errorf("missing decomposition axiom audit"), false), nil
		}
		helpers := map[string]bool{}
		for i, name := range names[:len(names)-1] {
			if !rowOnlyAxioms(axioms[i], name) {
				res.Outcome, res.Region = "axioms", "helper statement depends on another helper or a nonstandard axiom"
				return res, nil
			}
			helpers[name] = true
		}
		for _, axiom := range axioms[len(axioms)-1] {
			if helpers[axiom] {
				delete(helpers, axiom)
			} else if !standardAxiom(axiom) {
				res.Outcome, res.Region = "axioms", "target depends on "+axiom
				return res, nil
			}
		}
		if len(helpers) != 0 {
			res.Region = "the target proof must use each helper"
			return res, nil
		}
	} else {
		typeAudit := f.prefix + "axiom " + strings.TrimPrefix(f.head, "theorem ")
		auditOut, ok := compile("Statement", axiomAudit(typeAudit, marker, req.Decl))
		res.AxiomCheckMS = time.Since(auditStart).Milliseconds()
		if !ok {
			return res, nil
		}
		names, axioms, ok := rowAxiomSets(markedAudit(auditOut, marker), []string{req.Decl})
		if !ok {
			return infraResult(res, "", auditOut, fmt.Errorf("missing formalization axiom audit"), false), nil
		}
		if !rowOnlyAxioms(axioms[0], names[0]) {
			res.Outcome, res.Region = "axioms", "statement depends on a nonstandard axiom"
			return res, nil
		}
		// Check proofs with Lean, including their axiom sets. Some versions
		// of apply? admit a goal when providing only a partial suggestion.
		guards := []struct {
			name, tactics, outcome string
			timeout                time.Duration
		}{
			{"Triviality", "  | (decide; done)\n  | (simp; done)\n  | (trivial; done)", "trivial", formalizeTrivialTimeout},
			{"Mathlib", "  | (exact?; done)\n  | (apply?; done)", "already_in_mathlib", formalizeSearchTimeout},
		}
		for _, guard := range guards {
			ready := filepath.Join(work, guard.name+".ready")
			ready, err := filepath.Abs(ready)
			if err != nil {
				return infraResult(res, "", "", err, false), nil
			}
			imports, doc, _ := strings.Cut(f.prefix, "/--")
			guardText := imports + "\nrun_cmd IO.FS.writeFile " + strconv.Quote(ready) + " \"\"\n/--" +
				doc + f.head + ":= by\n  first\n" + guard.tactics + "\n  | sorry\n"
			if guard.name == "Mathlib" {
				// Inspect the actual elaborated proof head, independent of the
				// pretty-printed spelling or shape of a tactic suggestion.
				guardText += "\nrun_cmd Lean.Elab.Command.liftTermElabM do\n" +
					"  let info ← Lean.getConstInfo `" + req.Decl + "\n" +
					"  if let some value := info.value? (allowOpaque := true) then\n" +
					"    Lean.Meta.lambdaTelescope value fun _ body => do\n" +
					"      if let .const name _ := body.consumeMData.getAppFn then\n" +
					"        Lean.logInfo m!\"" + marker + " lemma: {name}\"\n"
			}
			guardCtx, cancel := context.WithCancel(ctx)
			exhausted := make(chan bool, 1)
			go watchGuard(guardCtx, ready, guard.timeout, cancel, exhausted)
			guardOut, stderr, code, err := run(guardCtx, guard.name, axiomAudit(guardText, marker, req.Decl))
			cancel()
			timedOut := <-exhausted
			if timedOut {
				continue
			}
			if err != nil || code != 0 {
				return infraResult(res, stderr, guardOut, err, code == 124 || code == 137), nil
			}
			_, axioms, ok := rowAxiomSets(markedAudit(guardOut, marker), []string{req.Decl})
			if !ok {
				return infraResult(res, "", guardOut, fmt.Errorf("missing %s guard audit", guard.name), false), nil
			}
			if !rowOnlyAxioms(axioms[0], "") {
				continue
			}
			res.Outcome, res.Region = guard.outcome, guard.outcome
			if guard.name == "Mathlib" {
				for _, line := range strings.Split(guardOut, "\n") {
					if lemma, ok := strings.CutPrefix(line, marker+" lemma: "); ok {
						res.Lemma = strings.TrimSpace(lemma)
					}
				}
				if res.Lemma == "" {
					if match := singleLemmaSuggestion.FindStringSubmatch(guardOut); match != nil {
						res.Lemma = match[1]
					}
				}
				if res.Lemma != "" {
					res.Region = "already in Mathlib: " + res.Lemma
				} else {
					res.Region = "already in Mathlib: lemma name unavailable"
				}
			}
			return res, nil
		}
	}
	res.Accepted, res.Outcome = true, "accepted"
	res.Elapsed = time.Since(start).Seconds()
	return res, nil
}

// Start the tactic clock after Lean has loaded imports, which can dominate a
// short check on a cold node. The runner's ordinary deadline covers startup.
func watchGuard(ctx context.Context, ready string, budget time.Duration, cancel context.CancelFunc, exhausted chan<- bool) {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			exhausted <- false
			return
		case <-ticker.C:
			if _, err := os.Stat(ready); err != nil {
				continue
			}
			timer := time.NewTimer(budget)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				exhausted <- false
			case <-timer.C:
				exhausted <- true
				cancel()
			}
			return
		}
	}
}
