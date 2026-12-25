package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type assemblyPart struct {
	task       task
	start, end int
	region     string
	check      checkResult
}
type assemblyResult struct {
	Source        string              `json:"source"`
	SHA           string              `json:"sha"`
	IDs           []string            `json:"ids"`
	BaseSHA       string              `json:"base_sha"`
	LeanToolchain string              `json:"lean_toolchain"`
	Audit         map[string][]string `json:"audit"`
}

func assembleFileCommand(args []string, w io.Writer) error {
	f := flag.NewFlagSet("assemble-file", flag.ContinueOnError)
	tasks := f.String("tasks", "", "")
	packets := f.String("packets", "", "")
	base := f.String("base", "", "")
	env := f.String("env", "", "")
	work := f.String("work", "", "")
	if e := f.Parse(args); e != nil {
		return e
	}
	if *tasks == "" || *packets == "" || *base == "" || *env == "" || *work == "" || f.NArg() != 0 {
		return fmt.Errorf("assemble-file requires five flags")
	}
	parts, e := readAssembly(*tasks, *packets)
	if e != nil {
		return e
	}
	run, e := makeLeanRunner(*base, *env)
	if e != nil {
		return e
	}
	result, e := checkAssembly(parts, *base, *work, run)
	if e != nil {
		return e
	}
	return json.NewEncoder(w).Encode(result)
}
func readAssembly(file, packets string) ([]assemblyPart, error) {
	f, e := os.Open(file)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	tasks, e := scanTasks(bufio.NewScanner(f), "", map[string]bool{}, false, true)
	if e != nil {
		return nil, e
	}
	if len(tasks) == 0 {
		return nil, fmt.Errorf("no tasks")
	}
	var parts []assemblyPart
	seen := map[string]bool{}
	for _, t := range tasks {
		if (t.Kind != "" && t.Kind != proofKind) || t.Profile != "" {
			return nil, fmt.Errorf("task %s is not plain", t.ID)
		}
		if seen[t.Decl] {
			return nil, fmt.Errorf("duplicate declaration %s", t.Decl)
		}
		seen[t.Decl] = true
		if len(parts) > 0 && (t.Project != tasks[0].Project || t.Path != tasks[0].Path || t.File != tasks[0].File) {
			return nil, fmt.Errorf("inventory mismatch %s", t.ID)
		}
		a, b, e := proofRegion(t.File, t.Decl)
		if e != nil {
			return nil, e
		}
		parts = append(parts, assemblyPart{task: t, start: a, end: b})
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].start < parts[j].start })
	for i := 1; i < len(parts); i++ {
		if parts[i].start < parts[i-1].end {
			return nil, fmt.Errorf("overlap %s", parts[i].task.Decl)
		}
	}
	entries, e := os.ReadDir(packets)
	if e != nil {
		return nil, e
	}
	ids := map[string]bool{}
	for _, p := range parts {
		ids[p.task.ID] = true
	}
	for _, v := range entries {
		if !v.IsDir() || !ids[v.Name()] {
			return nil, fmt.Errorf("unexpected packet %s", v.Name())
		}
	}
	for i := range parts {
		p := &parts[i]
		dir := filepath.Join(packets, p.task.ID)
		read := func(n string) ([]byte, error) {
			b, e := os.ReadFile(filepath.Join(dir, n))
			if e != nil {
				return nil, fmt.Errorf("missing packet %s (%s): %w", p.task.ID, p.task.Decl, e)
			}
			return b, nil
		}
		m, e := read("meta.json")
		if e != nil {
			return nil, e
		}
		var meta struct {
			Verdict string `json:"verdict"`
		}
		if json.Unmarshal(m, &meta) != nil || meta.Verdict != "kernel_checked" {
			return nil, fmt.Errorf("invalid verdict %s", p.task.Decl)
		}
		c, e := read("check.json")
		if e != nil {
			return nil, e
		}
		if json.Unmarshal(c, &p.check) != nil || !p.check.Accepted || p.check.Outcome != "accepted" || p.check.Decl != p.task.Decl || p.check.BaseSHA == "" || p.check.LeanToolchain == "" {
			return nil, fmt.Errorf("invalid check %s", p.task.Decl)
		}
		r, e := read("decl.lean")
		if e != nil {
			return nil, e
		}
		p.region = string(r)
		if p.check.SHA != digest(p.task.File[:p.start]+p.region+"\x00"+p.task.Decl) {
			return nil, fmt.Errorf("digest mismatch %s", p.task.Decl)
		}
		v, e := read("file.lean")
		if e != nil {
			return nil, e
		}
		_, region, e := validateProof(p.task.File, string(v), p.task.Decl)
		if e != nil {
			return nil, fmt.Errorf("signature or proof %s: %w", p.task.Decl, e)
		}
		if region != p.region || string(v) != p.task.File[:p.start]+p.region+p.task.File[p.end:] {
			return nil, fmt.Errorf("packet file mismatch %s", p.task.Decl)
		}
	}
	return parts, nil
}
func checkAssembly(parts []assemblyPart, base, work string, run leanRunner) (assemblyResult, error) {
	var result assemblyResult
	if e := os.MkdirAll(work, 0700); e != nil {
		return result, e
	}
	n := leanNode{work: work, run: run}
	if e := n.loadProvenance(base); e != nil {
		return result, e
	}
	project := strings.Split(parts[0].task.Project, "@")
	if len(project) != 2 || project[0] == "" || project[1] != n.baseSHA {
		return result, fmt.Errorf("project revision mismatch")
	}
	var source strings.Builder
	offset := 0
	var decls []string
	for _, p := range parts {
		if p.check.BaseSHA != n.baseSHA || p.check.LeanToolchain != n.toolchain {
			return result, fmt.Errorf("pins mismatch %s", p.task.Decl)
		}
		source.WriteString(p.task.File[offset:p.start])
		source.WriteString(p.region)
		offset = p.end
		result.IDs = append(result.IDs, p.task.ID)
		decls = append(decls, axiomQueryName(p.task.Decl))
	}
	source.WriteString(parts[0].task.File[offset:])
	result.Source = source.String()
	result.SHA = digest(result.Source)
	result.BaseSHA = n.baseSHA
	result.LeanToolchain = n.toolchain
	dir, e := os.MkdirTemp(work, "assembly-")
	if e != nil {
		return assemblyResult{}, e
	}
	defer os.RemoveAll(dir)
	var nonce [16]byte
	if _, e = rand.Read(nonce[:]); e != nil {
		return assemblyResult{}, e
	}
	marker := "agentos-axioms-" + hex.EncodeToString(nonce[:])
	file := filepath.Join(dir, "Assembly.lean")
	if e = os.WriteFile(file, []byte(axiomAudit(result.Source, marker, decls...)), 0600); e != nil {
		return assemblyResult{}, e
	}
	out, stderr, code, e := run(context.Background(), dir, file)
	if e != nil || code != 0 {
		return assemblyResult{}, fmt.Errorf("assembly compile failed: %v exit %d %s", e, code, stderr+out)
	}
	for _, m := range append(parseLeanMessages(out), parseLeanMessages(stderr)...) {
		if m.Severity == "error" || strings.Contains(strings.ToLower(m.Text), "sorry") {
			return assemblyResult{}, fmt.Errorf("assembly diagnostic: %s", m.Text)
		}
	}
	begin, end := marker+"-begin\n", marker+"-end"
	if strings.Count(out, begin) != 1 || strings.Count(out, end) != 1 {
		return assemblyResult{}, fmt.Errorf("audit markers missing or duplicated")
	}
	a := strings.Index(out, begin) + len(begin)
	b := strings.Index(out, end)
	if b < a {
		return assemblyResult{}, fmt.Errorf("audit markers out of order")
	}
	marked := out[a:b]
	result.Audit = map[string][]string{}
	for _, p := range parts {
		deps, _ := axiomReport(marked, p.task.Decl)
		if deps == nil {
			return assemblyResult{}, fmt.Errorf("audit failed for %s", p.task.Decl)
		}
		result.Audit[p.task.Decl] = deps
	}
	return result, nil
}
