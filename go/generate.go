package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

type roadmapItem struct {
	ID           string          `json:"id"`
	File         string          `json:"file"`
	LineStart    int             `json:"line_start"`
	LineEnd      int             `json:"line_end"`
	Text         json.RawMessage `json:"text"`
	ParentLayer  json.RawMessage `json:"parent_layer"`
	Context      json.RawMessage `json:"context"`
	LeanHome     string          `json:"lean_home"`
	TargetModule string          `json:"target_module"`
	Node         *roadmapNode    `json:"-"`
	forgeHome    string
}

type roadmapSketch struct {
	Sketch   string `json:"sketch"`
	Kind     string `json:"kind"`
	EstTurns int    `json:"est_turns"`
}
type roadmapNode struct {
	ID           string          `json:"id"`
	Title        string          `json:"title"`
	Area         string          `json:"area"`
	Summary      string          `json:"summary"`
	RoadmapRefs  []string        `json:"roadmap_refs"`
	OffRoadmap   json.RawMessage `json:"off_roadmap"`
	Status       string          `json:"status"`
	DependsOn    []string        `json:"depends_on"`
	LeanHome     string          `json:"lean_home"`
	TargetModule string          `json:"target_module"`
	MathlibAPI   json.RawMessage `json:"mathlib_api"`
	APIGuess     json.RawMessage `json:"api_guess"`
	EstDecls     json.RawMessage `json:"est_decls"`
	Priority     json.RawMessage `json:"priority"`
	Problems     []roadmapSketch `json:"problems"`
}

type generator struct {
	run                        *runState
	mu                         sync.Mutex
	names, statements, modules map[string]bool
	hashes                     map[string]bool
	perItem, rejections        map[string]int
	outcomes                   map[string]string
	sketches                   map[string]map[int]string
	elabs                      int
	tasks                      *os.File
	yield                      *yieldMonitor
	cancel                     context.CancelCauseFunc
}

const generatorPrompt = `You create Lean 4 problems for the configured project. Explore its sources and dependencies using bash. Each should be provable within 100 agent turns. Formulate problems; do not prove the target or spend turns proving auxiliary theorems to prepare it. Use existing definitions and lemmas, or formulate a smaller faithful problem when needed. Write each complete file in the virtual filesystem, with module and public import declarations for existing modules, a target docstring citing its source, and exactly one target declaration, last in the file. End the declaration with := sorry: after := write only sorry and whitespace, with no by, tactics, comments, or end commands. Call lean_elab with path and decl, fix all errors and warnings, then call submit_problem with the same path and decl; after any edit, call lean_elab again before submitting. Once lean_elab returns sorry_only, submit that problem promptly instead of exploring or proving more facts. Submission requires a fresh sorry_only result, unique name and statement, and must not be solved by rfl, simp, decide, aesop, exact?, or nlinarith. Every hypothesis must be used. Follow the per-item path instructions; any namespace is fine except AgentOS or Sketch*, and root-level declarations are allowed. Never use Sketch* or AgentOS paths. Repeat for each problem, then call finish with a summary. The shell is virtual; Lean is available only through lean_elab. Broad recursive searches at project or dependency roots may hit the 4096-entry traversal limit. Use ls to choose a relevant subdirectory, find -type f with a name or path filter to locate files, and -maxdepth to explore directories.`

const nodePrompt = `For this roadmap node, process problems in array order, with zero-based sketch_index: start at 0 and advance only after that sketch is accepted or skipped. After a brief targeted search for the first sketch's relevant definitions and imports, write a candidate and call lean_elab early; use its diagnostics to guide any further searches. Avoid extended exploration before the first elaboration. Submit exactly one independent one-hole problem for each sketch, or call skip_sketch with that index and a concrete reason if it cannot be formalized. For additional helper problems omit sketch_index entirely; helpers do not advance the sketch index. Helpers and earlier accepted problems are separate unproved files: never import or use them as established lemmas. Use only modules already in the world image. For each node create a difficulty ladder: the main theorem plus 2–4 nontrivial supporting lemmas that a plausible proof of the main theorem actually uses. Explain each dependency in the corresponding docstring. Assign each submission a difficulty (easy, medium, or hard) and a zero-based ladder_position, ordered from supporting lemmas to the main theorem; ladder_position is separate from sketch_index. Use the exact per-item path and namespace instructions below. Cite the exact node id and, when available, one complete roadmap_refs entry verbatim inside each target docstring. Only finish after every sketch has been submitted or skipped.`

var generatorTools = []any{
	toolSpec("bash", "Run a virtual shell command", map[string]any{"command": map[string]any{"type": "string"}}, []string{"command"}),
	toolSpec("edit_file", "Replace exactly one occurrence", map[string]any{"path": map[string]any{"type": "string"}, "old_string": map[string]any{"type": "string"}, "new_string": map[string]any{"type": "string"}}, []string{"path", "old_string", "new_string"}),
	toolSpec("lean_elab", "Elaborate a one-hole file", map[string]any{"path": map[string]any{"type": "string"}, "decl": map[string]any{"type": "string"}}, []string{"path", "decl"}),
	toolSpec("submit_problem", "Submit a checked one-hole file", map[string]any{"path": map[string]any{"type": "string"}, "decl": map[string]any{"type": "string"}, "sketch_index": map[string]any{"type": "integer", "description": "Zero-based sketch index for node problems; omit for helpers"}, "difficulty": map[string]any{"type": "string", "enum": []string{"easy", "medium", "hard"}}, "ladder_position": map[string]any{"type": "integer", "description": "Zero-based position in the node ladder"}}, []string{"path", "decl"}),
	toolSpec("skip_sketch", "Record why a node sketch cannot be formalized", map[string]any{"sketch_index": map[string]any{"type": "integer"}, "reason": map[string]any{"type": "string"}}, []string{"sketch_index", "reason"}),
	toolSpec("give_up", "Stop work on this item when blocked", map[string]any{"reason": map[string]any{"type": "string"}}, []string{"reason"}),
	toolSpec("finish", "Finish the assigned item", map[string]any{"summary": map[string]any{"type": "string"}}, []string{"summary"}),
}
var itemIDPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
var declPattern = regexp.MustCompile(`(?m)^(?:(?:private|protected|noncomputable|public)\s+)*(?:theorem|lemma|def|abbrev|instance)\s+([A-Za-z_][A-Za-z0-9_'.]*)\b`)
var modulePattern = regexp.MustCompile(`(?m)^\s*public\s+import\s+([A-Za-z_][A-Za-z0-9_'.]*)\s*$`)
var scopeCommand = regexp.MustCompile(`(?m)^\s*(namespace|section|end)(?:\s+([A-Za-z_][A-Za-z0-9_'.]*))?\s*(?:--[^\n]*)?$`)
var singleLemmaSuggestion = regexp.MustCompile(`(?m)^[ \t]*(?:\[apply\][ \t]+)?exact[ \t]+([A-Za-z_][A-Za-z0-9_']*(?:\.[A-Za-z_][A-Za-z0-9_']*)*)(?:[ \t]+[A-Za-z_][A-Za-z0-9_']*)*[ \t]*$`)
var importToken = regexp.MustCompile(`\bimport\b`)
var errGenerateAttemptTimeout = errors.New("generate attempt deadline exceeded")

const defaultGenerateLeanTimeout = 2 * time.Minute

func (p projectSpec) readItems(file string, resuming bool) ([]roadmapItem, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 16<<20)
	var items []roadmapItem
	ids := map[string]bool{}
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var v roadmapItem
		if err = json.Unmarshal(sc.Bytes(), &v); err != nil {
			return nil, err
		}
		if resuming && v.TargetModule == "" {
			// Forge used lean_home as a module directory, including the .lean suffix.
			v.forgeHome = strings.ReplaceAll(v.LeanHome, ".", "/")
		}
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(sc.Bytes(), &fields); err != nil {
			return nil, err
		}
		if _, isNode := fields["problems"]; isNode {
			var n roadmapNode
			if err = json.Unmarshal(sc.Bytes(), &n); err != nil {
				return nil, err
			}
			n.LeanHome = p.normalizeLeanHome(n.LeanHome)
			if !p.validArea(p.allowedHome(roadmapItem{Node: &n})) || n.Problems == nil || n.Status == "" {
				return nil, fmt.Errorf("invalid roadmap node %q", v.ID)
			}
			for _, ref := range n.RoadmapRefs {
				if strings.TrimSpace(ref) == "" {
					return nil, fmt.Errorf("empty roadmap reference for node %q", v.ID)
				}
			}
			for _, sketch := range n.Problems {
				if strings.TrimSpace(sketch.Sketch) == "" {
					return nil, fmt.Errorf("empty sketch for node %q", v.ID)
				}
			}
			v.Node = &n
		} else if v.File == "" || v.LineStart < 1 {
			return nil, fmt.Errorf("invalid roadmap item %q", v.ID)
		}
		if !itemIDPattern.MatchString(v.ID) || v.ID == ".." || ids[v.ID] {
			return nil, fmt.Errorf("invalid or duplicate roadmap item %q", v.ID)
		}
		if resuming {
			v.LeanHome = p.normalizeLeanHome(v.LeanHome)
		}
		ids[v.ID] = true
		items = append(items, v)
	}
	if err = sc.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("no roadmap items")
	}
	return items, nil
}

func statementKey(region string) string {
	loc := declPattern.FindStringSubmatchIndex(region)
	if loc == nil {
		return ""
	}
	rest := region[loc[3]:]
	at := strings.Index(rest, ":=")
	if at < 0 {
		return ""
	}
	return strings.Join(strings.Fields(rest[:at]), "")
}
func (g *generator) indexWorld(w *World) {
	roots := g.run.opts.project.sourceRoots()
	for p, text := range w.files {
		if !strings.HasSuffix(p, ".lean") {
			continue
		}
		for _, root := range roots {
			prefix := strings.TrimSuffix(root, "/") + "/"
			if strings.HasPrefix(p, prefix) {
				mod := strings.TrimSuffix(strings.TrimPrefix(p, prefix), ".lean")
				g.modules[strings.ReplaceAll(mod, "/", ".")] = true
			}
		}
		locations := declPattern.FindAllStringSubmatchIndex(text, -1)
		for i, loc := range locations {
			name := text[loc[2]:loc[3]]
			g.names[name] = true
			end := len(text)
			if i+1 < len(locations) {
				end = locations[i+1][0]
			}
			if k := statementKey(text[loc[0]:end]); k != "" {
				g.statements[k] = true
			}
		}
	}
}
func (g *generator) validate(text, decl string, item roadmapItem) (string, error) {
	if !validDecl.MatchString(decl) {
		return "", fmt.Errorf("invalid declaration name")
	}
	if err := filterStatement(text); err != nil {
		return "", err
	}
	code, err := maskLean(text)
	if err != nil {
		return "", err
	}
	a, b, err := proofRegion(code, decl)
	if err != nil {
		return "", err
	}
	if b != len(text) {
		return "", fmt.Errorf("text must end after target declaration")
	}
	if len(sorryToken.FindAllStringIndex(code, -1)) != 1 {
		return "", fmt.Errorf("exactly one sorry required")
	}
	region := text[a:b]
	sep := strings.Index(region, ":=")
	if sep < 0 {
		return "", fmt.Errorf("missing proof")
	}
	if strings.TrimSpace(region[sep+2:]) != "sorry" {
		return "", fmt.Errorf("target proof must be exactly sorry: replace everything after := with `sorry` and whitespace only (no `by`, tactics, comments, or trailing `end`); rerun lean_elab before submitting")
	}
	if err := filterProof("trivial"); err != nil {
		return "", err
	}
	// The first code line is module, followed by public imports of modules
	// from the image. Comments and strings cannot manufacture header tokens.
	header := strings.Split(code[:a], "\n")
	seenModule, seenImport, headerEnded := false, false, false
	for _, line := range header {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !seenModule {
			if line != "module" {
				return "", fmt.Errorf("missing module header")
			}
			seenModule = true
			continue
		}
		if m := modulePattern.FindStringSubmatch(line); m != nil && !headerEnded {
			seenImport = true
			if !g.modules[m[1]] {
				return "", fmt.Errorf("unknown import %s", m[1])
			}
			continue
		}
		if importToken.MatchString(line) {
			return "", fmt.Errorf("imports must use public import headers")
		}
		headerEnded = true
	}
	if !seenModule {
		return "", fmt.Errorf("missing module header")
	}
	if !seenImport {
		return "", fmt.Errorf("missing public import")
	}
	if importToken.MatchString(modulePattern.ReplaceAllString(code, "")) {
		return "", fmt.Errorf("imports must use public import headers")
	}

	docStart := strings.LastIndex(text[:a], "/--")
	docEnd := strings.LastIndex(text[:a], "-/")
	if docStart < 0 || docEnd < docStart {
		return "", fmt.Errorf("missing target docstring")
	}
	doc := text[docStart:docEnd]
	refOK := false
	if item.Node != nil {
		refOK = len(item.Node.RoadmapRefs) == 0
		for _, ref := range item.Node.RoadmapRefs {
			if strings.Contains(doc, ref) {
				refOK = true
				break
			}
		}
	} else {
		refOK = strings.Contains(doc, fmt.Sprintf("%s:%d", item.File, item.LineStart))
	}
	if !strings.Contains(doc, item.ID) || !refOK {
		if item.Node != nil && len(item.Node.RoadmapRefs) == 0 {
			return "", fmt.Errorf("docstring must cite item id and roadmap reference: include exact node id %q inside the target /-- ... -/ docstring; this node has no roadmap_refs", item.ID)
		}
		refs := []string{fmt.Sprintf("%s:%d", item.File, item.LineStart)}
		if item.Node != nil {
			refs = item.Node.RoadmapRefs
		}
		return "", fmt.Errorf("docstring must cite item id and roadmap reference: include exact id %q and one complete reference from %q inside the target /-- ... -/ docstring", item.ID, refs)
	}
	key := statementKey(region)
	if key == "" {
		return "", fmt.Errorf("invalid statement")
	}
	return key, nil
}

// Older generation tasks used a module directory as lean_home. Forge treated
// dotted homes as directories even when their final component was lean.
func (p projectSpec) normalizeLeanHome(home string) string {
	if p.validArea(p.allowedHome(roadmapItem{LeanHome: home})) {
		return home
	}
	directory := strings.ReplaceAll(home, ".", "/")
	if p.validArea(directory) {
		return path.Join(directory, "Problem.lean")
	}
	return home
}

// expectedAreaFile is the project-relative file identified by the roadmap.
func expectedAreaFile(item roadmapItem) string {
	leanHome, targetModule := item.LeanHome, item.TargetModule
	if item.Node != nil {
		leanHome, targetModule = item.Node.LeanHome, item.Node.TargetModule
	}
	if targetModule != "" {
		return strings.ReplaceAll(targetModule, ".", "/") + ".lean"
	}
	return leanHome
}

// allowedHome is the parent directory of the roadmap file, when available.
func (p projectSpec) allowedHome(item roadmapItem) string {
	if file := expectedAreaFile(item); file != "" {
		if !validRelativeProjectPath(file) || !strings.HasSuffix(file, ".lean") || bannedArea(file) {
			return ""
		}
		return path.Dir(file)
	}
	// A legacy roadmap row can specify its area through a configured prefix.
	if !validRelativeProjectPath(item.File) {
		return ""
	}
	var prefix, base string
	for source, home := range p.RoadmapHomes {
		if len(source) > len(prefix) && strings.HasPrefix(item.File, source+"/") {
			prefix, base = source, home
		}
	}
	if prefix != "" {
		dir := path.Dir(strings.TrimPrefix(item.File, prefix+"/"))
		if dir != "." {
			return path.Join(base, dir)
		}
	}
	return ""
}

func bannedArea(s string) bool {
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == '.' }) {
		if part == "AgentOS" || strings.HasPrefix(part, "Sketch") {
			return true
		}
	}
	return false
}

type areaError struct {
	reason, detail string
}

func (e *areaError) Error() string { return e.reason + ": " + e.detail }

// areaInstructions reports the same normalized area that validateArea enforces.
func (project projectSpec) areaInstructions(item roadmapItem) string {
	home := project.allowedHome(item)
	if !project.validArea(home) {
		return fmt.Sprintf("expected path and namespace unavailable for roadmap home %q", home)
	}
	dir := path.Join(project.root(), home)
	file := expectedAreaFile(item)
	if file == "" {
		return fmt.Sprintf("roadmap directory %q; example file %q; sibling files and files in subdirectories are allowed; any namespace or a root-level declaration is allowed except AgentOS and Sketch* namespaces; namespace commands must be nonempty and cannot use _root_", dir, path.Join(dir, "Problem.lean"))
	}
	return fmt.Sprintf("expected file path %q; sibling files in %q and files in its subdirectories are allowed; any namespace or a root-level declaration is allowed except AgentOS and Sketch* namespaces; namespace commands must be nonempty and cannot use _root_", path.Join(project.root(), file), dir)
}

// observedNamespace is diagnostic only; validation retains its existing scope rules.
func observedNamespace(text string) string {
	code, err := maskLean(text)
	if err != nil {
		return "unavailable (could not parse file)"
	}
	type scope struct{ kind, name string }
	var stack []scope
	var seen []string
	for _, m := range scopeCommand.FindAllStringSubmatch(code, -1) {
		switch m[1] {
		case "namespace", "section":
			stack = append(stack, scope{m[1], m[2]})
			if m[1] == "namespace" {
				seen = append(seen, m[2])
			}
		case "end":
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	var names []string
	for _, scope := range stack {
		if scope.kind == "namespace" {
			names = append(names, scope.name)
		}
	}
	return fmt.Sprintf("effective %q; namespace commands %q", strings.Join(names, "."), seen)
}

func (project projectSpec) areaDiagnostic(item roadmapItem, file, decl, namespace string) string {
	return fmt.Sprintf("%s; received path %q, namespace %s, declaration %q", project.areaInstructions(item), file, namespace, decl)
}

func (project projectSpec) roadmapReferenceInstructions(fs *FS, item roadmapItem) string {
	if item.Node == nil || len(item.Node.RoadmapRefs) == 0 {
		return ""
	}
	var lines []string
	for _, ref := range item.Node.RoadmapRefs {
		name, _, _ := strings.Cut(ref, ":")
		p := resolve(project.root(), name)
		_, ok := fs.Read(p)
		if !ok && !path.IsAbs(name) {
			alternate := resolve(workDir, name)
			if _, ok = fs.Read(alternate); ok {
				p = alternate
			}
		}
		if ok {
			lines = append(lines, fmt.Sprintf("%q is available in the image at %q", ref, p))
		} else {
			lines = append(lines, fmt.Sprintf("%q is not available in the image at the referenced project path %q; cite the reference verbatim but do not search for or read it", ref, p))
		}
	}
	return "\nRoadmap reference availability: " + strings.Join(lines, "; ")
}

func (project projectSpec) validateArea(text, decl, file string, item roadmapItem) error {
	home := project.allowedHome(item)
	fail := func(reason string) error {
		return &areaError{reason: reason, detail: project.areaDiagnostic(item, file, decl, observedNamespace(text))}
	}
	if home == "" {
		return fail("roadmap area unavailable; provide lean_home")
	}
	if !project.validArea(home) {
		return fail("invalid roadmap lean_home")
	}
	if bannedArea(file) || bannedArea(decl) || bannedArea(item.ID) {
		return fail("path or namespace outside roadmap area")
	}
	if strings.HasPrefix(decl, "_root_") {
		return fail("namespace outside roadmap area")
	}
	if file != path.Clean(file) || !strings.HasPrefix(file, strings.TrimSuffix(path.Join(project.root(), home), "/")+"/") {
		return fail("path outside roadmap lean_home")
	}
	code, err := maskLean(text)
	if err != nil {
		return err
	}
	type scope struct{ kind, name string }
	var stack []scope
	for _, m := range scopeCommand.FindAllStringSubmatch(code, -1) {
		switch m[1] {
		case "namespace":
			if m[2] == "" || bannedArea(m[2]) || strings.HasPrefix(m[2], "_root_") {
				return fail("namespace outside roadmap area")
			}
			stack = append(stack, scope{m[1], m[2]})
		case "section":
			stack = append(stack, scope{m[1], m[2]})
		case "end":
			if len(stack) == 0 {
				return fail("invalid namespace scope")
			}
			stack = stack[:len(stack)-1]
		}
	}
	var names []string
	for _, scope := range stack {
		if scope.kind == "namespace" {
			names = append(names, scope.name)
		}
	}
	ns := strings.Join(names, ".")
	full := decl
	if ns != "" {
		full = ns + "." + decl
	}
	if bannedArea(full) {
		return fail("namespace outside roadmap area")
	}
	return nil
}

func unusedHypothesis(diagnostics []elabDiagnostic) bool {
	for _, d := range diagnostics {
		m := strings.ToLower(d.Message)
		if d.Severity == "warning" && (strings.Contains(m, "unused variable") || strings.Contains(m, "unusedvariables")) {
			return true
		}
	}
	return false
}

func (g *generator) callElab(ctx context.Context, text, decl string) (elabResult, error) {
	var out elabResult
	ctx, done := g.run.leanContext(ctx)
	defer done()
	data, _ := json.Marshal(checkRequest{Text: text, Decl: decl})
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(g.run.opts.leanURL, "/")+"/elab", bytes.NewReader(data))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-AgentOS-Secret", g.run.nodeSecret)
	client := g.run.opts.nodeHTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := g.run.doNodeRequest(client, req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return out, nodeHTTPError(resp)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
	return out, err
}

// elabToolError gives repair instructions for the node's file-shape errors.
func elabToolError(err error) string {
	message := err.Error()
	switch {
	case strings.Contains(message, "text must end after target declaration"):
		return "tool error: elaboration failed: " + message + "; remove all commands after the target, including trailing `end` commands; leave namespaces and sections open at EOF. End the file immediately after `:= sorry`, then retry lean_elab"
	case strings.Contains(message, "expected exactly one declaration"):
		return "tool error: elaboration failed: " + message + "; use a single unindented theorem, lemma, def, abbrev, or instance whose name matches the final component of decl; pass its actual qualified name as decl, then retry lean_elab"
	default:
		return "tool error: elaboration failed; retry lean_elab: " + message
	}
}

func (g *generator) reject(reason string) string {
	g.mu.Lock()
	g.rejections[reason]++
	g.mu.Unlock()
	return "rejected: " + reason
}
func (g *generator) submit(ctx context.Context, item roadmapItem, file, text, decl string, checked bool, sketchIndex *int, difficulty string, ladderPosition *int) string {
	project := g.run.opts.project
	if !checked {
		return g.reject("no matching sorry_only elaboration")
	}
	if item.Node != nil && ((difficulty != "easy" && difficulty != "medium" && difficulty != "hard") || ladderPosition == nil || *ladderPosition < 0) {
		return g.reject("node submissions require difficulty and nonnegative ladder_position")
	}
	if err := project.validateArea(text, decl, file, item); err != nil {
		var areaErr *areaError
		if errors.As(err, &areaErr) {
			return g.reject(areaErr.reason) + ": " + areaErr.detail
		}
		return g.reject(err.Error())
	}
	key, err := g.validate(text, decl, item)
	if err != nil {
		return g.reject(err.Error())
	}
	elab, err := g.callElab(ctx, text, decl)
	if err != nil {
		markNodeBusyFailure(ctx, err)
		return "tool error: statement elaboration failed; retry submit_problem: " + err.Error()
	}
	if elab.Outcome != "sorry_only" {
		return "tool error: statement elaboration failed; retry submit_problem"
	}
	if unusedHypothesis(elab.Diagnostics) {
		return g.reject("every hypothesis must be used")
	}
	// exact? runs first so a single named lemma can receive the more useful reason.
	code, _ := maskLean(text)
	a, _, _ := proofRegion(code, decl)
	sep := a + strings.Index(code[a:], ":=") + 2
	for _, tactic := range []string{"exact?", "simp", "aesop", "nlinarith", "rfl", "decide"} {
		probe := text[:sep] + " by " + tactic + "\n"
		result, e := g.run.check(ctx, probe, decl)
		if e != nil {
			markNodeBusyFailure(ctx, e)
			return "tool error: triviality probe failed; retry submit_problem: " + tactic + ": " + e.Error()
		}
		if result.Outcome == "infra_error" || result.Timeout {
			return "tool error: triviality probe failed; retry submit_problem: " + tactic
		}
		if result.Accepted {
			if tactic == "exact?" {
				if match := singleLemmaSuggestion.FindStringSubmatch(result.Region); match != nil {
					g.mu.Lock()
					known := g.names[match[1]] || strings.Contains(match[1], ".")
					g.mu.Unlock()
					if known {
						return g.reject("restates " + match[1])
					}
				}
			}
			return g.reject("trivial: " + tactic)
		}
	}
	hash := statementHash(text[a:])
	if hash == "" {
		return g.reject("invalid statement hash")
	}
	// Serialize duplicate checks and persistence to prevent competing lanes
	// from admitting the same declaration or statement.
	g.mu.Lock()
	defer g.mu.Unlock()
	if ctx.Err() != nil {
		return "tool error: " + ctx.Err().Error()
	}
	reject := func(reason string) string { g.rejections[reason]++; return "rejected: " + reason }
	short := decl
	if i := strings.LastIndex(short, "."); i >= 0 {
		short = short[i+1:]
	}
	if g.names[decl] || g.names[short] || g.statements[key] || g.hashes[hash] {
		return reject("duplicate declaration or statement")
	}
	if item.Node == nil && g.perItem[item.ID] >= 8 {
		return reject("item already has eight problems")
	}
	home := project.allowedHome(item)
	dir := filepath.Join(g.run.opts.out, "problems", item.ID, filepath.FromSlash(home))
	filename := decl + ".lean"
	taskPath := path.Join(home, filename)
	worldPath := path.Join(project.root(), taskPath)
	if _, exists := g.run.world.files[worldPath]; exists {
		return reject("task path already exists in image") + ": " + project.areaDiagnostic(item, file, decl, observedNamespace(text)) + fmt.Sprintf("; output path %q", worldPath)
	}
	if err = os.MkdirAll(dir, 0755); err != nil {
		return reject("write problem: " + err.Error())
	}
	dest := filepath.Join(dir, filename)
	if err = writeAtomic(dest, []byte(text)); err != nil {
		return reject("write problem: " + err.Error())
	}
	row := map[string]any{"statement_hash": hash, "id": item.ID + "-" + decl, "item_id": item.ID, "project": project.ID, "path": taskPath, "file": text, "decl": decl, "sources": []any{}, "notes": "Generated from " + item.ID, "roadmap_ref": item, "generator": "agentos-" + g.run.opts.provider, "provider": g.run.opts.provider, "model": g.run.opts.model}
	if item.Node != nil {
		row["node_id"] = item.ID
		row["sketch_index"] = sketchIndex
		row["difficulty"] = difficulty
		row["ladder_position"] = *ladderPosition
		row["source"] = item.Node.RoadmapRefs
		row["roadmap_ref"] = item.Node.RoadmapRefs
	}
	raw, _ := json.Marshal(row)
	if _, err = g.tasks.Write(append(raw, '\n')); err == nil {
		err = g.tasks.Sync()
	}
	if err != nil {
		// A failed append can leave an incomplete row. Stop before anyone
		// appends another record. Resume will repair the tail.
		g.cancel(fmt.Errorf("write tasks-gen.jsonl: %w", err))
		return reject("write task: " + err.Error())
	}
	g.rememberProblem(item.ID, decl, key, hash)
	return "accepted"
}

func (o runOptions) generationRequest(messages []Message) map[string]any {
	body := map[string]any{"model": o.model, "messages": messages, "tools": generatorTools, "tool_choice": "auto", "stream": true, "stream_options": map[string]any{"include_usage": true}, "max_tokens": o.maxTokens, "temperature": 1.0}
	o.setReasoningEffort(body, o.effort)
	return body
}

func (g *generator) lane(ctx context.Context, lane int, item roadmapItem) {
	ctx = context.WithValue(ctx, laneContextKey{}, lane)
	ctx = newRequestChain(ctx)
	r := g.run
	project := r.opts.project
	defer r.closePlanChain(lane, item.ID, 1)
	const attempt = 1
	outcome := "turn_limit"
	turns := 0
	var totalCost float64
	startItem := time.Now()
	savedSketches := g.sketches[item.ID]
	nextSketch := 0
	for savedSketches[nextSketch] != "" {
		nextSketch++
	}
	if err := r.log(map[string]any{"event": "attempt_start", "lane": lane, "task": item.ID, "attempt": attempt}); err != nil {
		g.cancel(err)
		return
	}
	if r.opts.attemptTimeout > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeoutCause(ctx, r.opts.attemptTimeout, errGenerateAttemptTimeout)
		defer stop()
	}
	attemptCtx := ctx
	ctx, watchdog := startLaneWatchdog(ctx, r.opts.stallTimeout)
	defer func() {
		if watchdog.stop() {
			outcome = "stall"
			r.log(map[string]any{"event": "watchdog", "lane": lane, "task": item.ID, "attempt": attempt, "timeout_ms": r.opts.stallTimeout.Milliseconds()})
		} else if context.Cause(attemptCtx) == errGenerateAttemptTimeout && outcome != "finished" {
			outcome = "attempt_timeout"
		}
		if item.Node != nil {
			for i := nextSketch; i < len(item.Node.Problems); i++ {
				if savedSketches[i] == "" {
					r.log(map[string]any{"event": "unprocessed_sketch", "node_id": item.ID, "sketch_index": i, "reason": outcome})
				}
			}
		}
		g.mu.Lock()
		g.outcomes[item.ID] = outcome
		g.mu.Unlock()
		event := "attempt_end"
		if !generateItemComplete(outcome) {
			event = "attempt_interrupted"
		}
		r.log(map[string]any{"event": event, "lane": lane, "task": item.ID, "attempt": attempt, "outcome": outcome, "turns": turns, "cost": totalCost, "wall_ms": time.Since(startItem).Milliseconds()})
		if err := r.log(map[string]any{"event": "task_end", "lane": lane, "task": item.ID, "outcome": outcome, "turns": turns, "cost": totalCost, "wall_ms": time.Since(startItem).Milliseconds(), "attempts_used": 1}); err != nil {
			g.cancel(err)
		}
	}()
	transcript, err := openGenerateTranscript(r, item.ID)
	if err != nil {
		outcome = "error"
		r.log(map[string]any{"event": "error", "task": item.ID, "error": "transcript: " + err.Error()})
		return
	}
	transcriptOK := func(err error) bool {
		if err == nil {
			return true
		}
		outcome = "error"
		r.log(map[string]any{"event": "error", "task": item.ID, "error": "transcript: " + err.Error()})
		return false
	}
	defer func() { transcriptOK(transcript.close()) }()
	fs := NewFS(r.world)
	if home := project.allowedHome(item); project.validArea(home) {
		// Generated items have no skeleton file to create this directory.
		if err := fs.Mkdir(path.Join(project.root(), home)); err != nil {
			r.log(map[string]any{"event": "error", "lane": lane, "task": item.ID, "error": err.Error()})
			outcome = "error"
			return
		}
	}
	sh := NewShell(fs)
	var prompt string
	if item.Node != nil {
		data, _ := json.Marshal(item.Node)
		prompt = nodePrompt + "\nRoadmap node: " + string(data)
		if nextSketch > 0 {
			prompt += fmt.Sprintf("\nSketches through index %d are already submitted or skipped. Continue at index %d, or finish if no sketches remain.", nextSketch-1, nextSketch)
		}
	} else {
		data, _ := json.Marshal(item)
		prompt = "For this item create 4–8 small one-hole problems: basic API lemmas, proof helpers, and the result or a smallest faithful special case. Cite the item id and file:line in each docstring. Roadmap item: " + string(data)
	}
	prompt += "\n" + project.areaInstructions(item) + fmt.Sprintf(". The shell starts in %q. Use paths relative to the current shell directory or absolute paths. Use a distinct filename for each problem. The base directory is created for you. Use mkdir -p before writing in a new subdirectory, and use the same file path for lean_elab and submit_problem.", sh.cwd) + project.roadmapReferenceInstructions(fs, item)
	messages := []Message{{Role: "system", Content: generatorPrompt + fmt.Sprintf("\nProject root: %q. Dependency roots: %q.", project.root(), project.DependencyRoots)}, {Role: "user", Content: prompt}}
	var promptEstimate promptTracker
	var streak rejectionStreak
	for _, message := range messages {
		if !transcriptOK(transcript.write(map[string]any{"type": "message", "turn": 0, "message": message})) {
			return
		}
	}
	checked := map[string]bool{}
	for turn := 1; turn <= r.opts.maxTurns; turn++ {
		turns = turn
		if ctx.Err() != nil {
			outcome = "canceled"
			return
		}
		peak := r.opts.peak()
		if peak && !r.opts.allowPeak {
			outcome = "peak_gate"
			return
		}
		body := r.opts.generationRequest(messages)
		estimateBody := any(body)
		if r.client.plan != nil || r.opts.provider == "sail" && r.opts.sailTier == "flex" {
			estimateBody = planEstimateBody(body)
		}
		raw, _ := json.Marshal(estimateBody)
		estimate := r.opts.prices().cost(Usage{PromptCacheMiss: int64(len(raw)), Completion: int64(r.opts.maxTokens)}, peak)
		releaseWatchdog := pauseLaneWatchdog(ctx)
		select {
		case r.admission <- struct{}{}:
		case <-ctx.Done():
			releaseWatchdog()
			outcome = "canceled"
			return
		}
		reserved := r.reserveGenerate(ctx, estimate)
		releaseWatchdog()
		if !reserved {
			<-r.admission
			if ctx.Err() != nil {
				outcome = "canceled"
				return
			}
			outcome = "budget"
			r.log(map[string]any{"event": "budget_gate", "lane": lane, "task": item.ID, "turn": turn})
			return
		}
		comp, admission, err := r.modelRequestTracked(r.observeHTTP(r.planChainContext(ctx, lane, item.ID, 1), lane, item.ID, 1, turn, 0), body, &promptEstimate)
		cost := r.opts.prices().cost(comp.Usage, peak)
		if err != nil && comp.Streamed && comp.Usage == (Usage{}) {
			cost = estimate
		}
		r.settle(estimate, comp.Usage, cost)
		<-r.admission
		totalCost += cost
		g.checkYield(false, "yield_guard")
		entry := map[string]any{"event": "request", "provider": r.opts.provider, "lane": lane, "task": item.ID, "attempt": attempt, "turn": turn, "connection_ids": comp.ConnectionIDs, "usage": comp.Usage, "cost": cost, "latency_ms": comp.TotalMS, "finish_reason": comp.Finish, "retry_count": comp.RetryCount, "retry_reasons": comp.RetryReasons}
		admission.addTo(entry)
		if r.opts.provider == "sail" {
			entry["tier"] = r.opts.sailTier
			addFlexJournal(entry, comp)
		}
		if r.client.plan != nil {
			r.addPlanJournal(entry, comp, lane, item.ID, turn)
		}
		record := map[string]any{"type": "completion", "turn": turn, "message": comp.Message, "usage": comp.Usage, "cost": cost, "finish_reason": comp.Finish}
		if err != nil {
			entry["error"] = modelJournalError(comp.HTTPStatus, err)
			record["error"] = err.Error()
		}
		if logErr := r.log(entry); logErr != nil {
			g.cancel(logErr)
			outcome = "canceled"
			return
		}
		if !transcriptOK(transcript.write(record)) {
			return
		}
		if err != nil {
			var he *planHTTPError
			if errors.As(err, &he) && (he.status == 403 || he.status == 503) {
				outcome = "error"
				g.cancel(err)
				return
			}
			if errors.Is(err, errPlanLimit) {
				outcome = "plan_limit"
				r.log(map[string]any{"event": "plan_limit", "lane": lane, "task": item.ID})
				return
			}
			if errors.Is(err, errModelRetryExhausted) {
				outcome = "model_unavailable"
				g.cancel(err)
				return
			}
			if ctx.Err() != nil {
				outcome = "canceled"
				return
			}
			outcome = "error"
			return
		}
		if comp.Finish == "length" {
			message := Message{Role: "user", Content: "Your response was truncated and discarded. Continue with a smaller step."}
			messages = append(messages, message)
			if !transcriptOK(transcript.write(map[string]any{"type": "message", "turn": turn, "message": message})) {
				return
			}
			continue
		}
		messages = append(messages, comp.Message)
		if len(comp.Message.ToolCalls) == 0 {
			outcome = "stuck"
			return
		}
		for _, call := range comp.Message.ToolCalls {
			if ctx.Err() != nil {
				outcome = "canceled"
				return
			}
			start := time.Now()
			var args struct {
				Command        string `json:"command"`
				Path           string `json:"path"`
				Decl           string `json:"decl"`
				Old            string `json:"old_string"`
				New            string `json:"new_string"`
				Summary        string `json:"summary"`
				SketchIndex    *int   `json:"sketch_index"`
				Reason         string `json:"reason"`
				Difficulty     string `json:"difficulty"`
				LadderPosition *int   `json:"ladder_position"`
			}
			result := ""
			done := false
			busyFailure := false
			var bashEntry map[string]any
			if json.Unmarshal([]byte(call.Function.Arguments), &args) != nil {
				result = "invalid tool arguments"
			} else {
				switch call.Function.Name {
				case "bash":
					result, err = sh.runForTool(ctx, args.Command)
					bashEntry = map[string]any{"command": args.Command, "commands": shellCommandWords(args.Command), "exit_status": shellExitStatus(err)}
					if err != nil && !strings.HasSuffix(result, err.Error()+"\n") {
						result += "\n" + err.Error()
					}
				case "edit_file":
					p := resolve(sh.cwd, args.Path)
					value, ok := fs.Read(p)
					if !ok {
						result = "file not found: " + project.areaDiagnostic(item, p, args.Decl, "unavailable (file not found)") + fmt.Sprintf("; supplied path %q; paths resolve relative to shell directory %q", args.Path, sh.cwd)
					} else if args.Old == "" || strings.Count(value, args.Old) != 1 {
						result = "old_string must occur exactly once and be nonempty"
					} else if err = fs.Write(p, strings.Replace(value, args.Old, args.New, 1)); err != nil {
						result = err.Error()
					} else {
						result = "updated"
					}
				case "lean_elab":
					p := resolve(sh.cwd, args.Path)
					value, ok := fs.Read(p)
					if !ok {
						result = "file not found: " + project.areaDiagnostic(item, p, args.Decl, "unavailable (file not found)") + fmt.Sprintf("; supplied path %q; paths resolve relative to shell directory %q", args.Path, sh.cwd)
						break
					}
					checkKey := digest(value + "\x00" + args.Decl)
					checked[checkKey] = false
					g.mu.Lock()
					g.elabs++
					g.mu.Unlock()
					v, e := g.callElab(ctx, value, args.Decl)
					if e != nil {
						result = elabToolError(e)
						break
					}
					checked[checkKey] = v.Outcome == "sorry_only"
					data, _ := json.Marshal(v)
					result = string(data)
				case "submit_problem":
					p := resolve(sh.cwd, args.Path)
					value, ok := fs.Read(p)
					if !ok {
						result = g.reject("file not found") + ": " + project.areaDiagnostic(item, p, args.Decl, "unavailable (file not found)") + fmt.Sprintf("; supplied path %q; paths resolve relative to shell directory %q", args.Path, sh.cwd)
						break
					}
					if item.Node == nil && args.SketchIndex != nil {
						result = g.reject("sketch_index requires a roadmap node")
						break
					}
					if item.Node != nil && args.SketchIndex != nil && (*args.SketchIndex != nextSketch || nextSketch >= len(item.Node.Problems)) {
						if nextSketch >= len(item.Node.Problems) {
							result = g.reject("sketches must be submitted in order: all sketches are already processed; omit sketch_index for a helper or call finish")
						} else {
							result = g.reject(fmt.Sprintf("sketches must be submitted in order: submit sketch_index %d next, or call skip_sketch with sketch_index %d and a nonempty reason; omit sketch_index for a helper", nextSketch, nextSketch))
						}
						break
					}
					submitCtx := context.WithValue(ctx, nodeBusyFailureKey{}, &busyFailure)
					result = g.submit(submitCtx, item, p, value, args.Decl, checked[digest(value+"\x00"+args.Decl)], args.SketchIndex, args.Difficulty, args.LadderPosition)
					if result == "accepted" && args.SketchIndex != nil {
						nextSketch++
						for savedSketches[nextSketch] != "" {
							nextSketch++
						}
					}
				case "skip_sketch":
					if item.Node == nil || args.SketchIndex == nil || *args.SketchIndex != nextSketch || nextSketch >= len(item.Node.Problems) || strings.TrimSpace(args.Reason) == "" {
						result = "requires the next sketch index and a nonempty reason"
						break
					}
					if err := r.log(map[string]any{"event": "skipped_sketch", "node_id": item.ID, "sketch_index": nextSketch, "reason": args.Reason}); err != nil {
						g.cancel(err)
						outcome = "canceled"
						return
					}
					nextSketch++
					for savedSketches[nextSketch] != "" {
						nextSketch++
					}
					result = "skipped"
				case "give_up":
					result, outcome, done = "stopped: "+args.Reason, "gave_up", true
				case "finish":
					g.mu.Lock()
					count := g.perItem[item.ID]
					g.mu.Unlock()
					if item.Node != nil && nextSketch < len(item.Node.Problems) {
						result = "every sketch must be submitted or skipped before finish"
					} else if item.Node == nil && count < 4 {
						result = "at least four accepted problems are required before finish"
					} else {
						result = "finished"
						outcome = "finished"
						done = true
					}
				default:
					result = "unknown tool"
				}
			}
			entry := map[string]any{"event": "tool", "lane": lane, "task": item.ID, "attempt": attempt, "turn": turn, "result_bytes": len(result), "tool": call.Function.Name, "args_bytes": len(call.Function.Arguments), "duration_ms": time.Since(start).Milliseconds(), "result": result}
			if call.Function.Name == "submit_problem" {
				accepted := result == "accepted"
				class := ""
				if !accepted && !busyFailure {
					class = rejectionClass(result)
					entry["submitted_path"] = truncateBytes(args.Path)
					entry["declaration"] = truncateBytes(args.Decl)
					ns := "unavailable (file not found)"
					if text, ok := fs.Read(resolve(sh.cwd, args.Path)); ok {
						ns = observedNamespace(text)
					}
					entry["namespace"] = truncateBytes(ns)
					entry["rejection_class"] = class
				}
				n := 0
				if !busyFailure {
					n = streak.record(class)
				}
				if n > 0 && r.opts.rejectionWarn > 0 && n == r.opts.rejectionWarn {
					result += fmt.Sprintf("\n%d identical %s rejections in a row: %s; correct the error and resubmit or call give_up.", n, class, project.areaInstructions(item))
				}
				if n > 0 && r.opts.rejectionStop > 0 && n >= r.opts.rejectionStop {
					outcome, done = "stuck_rejection", true
					r.log(map[string]any{"event": "stuck_rejection", "lane": lane, "task": item.ID, "class": class, "count": n, "last_message": result})
				}
				entry["result"] = result
				entry["result_bytes"] = len(result)
				if g.yield != nil && !busyFailure {
					r.mu.Lock()
					spent := r.spent
					r.mu.Unlock()
					g.yield.record(accepted, class, spent)
					g.checkYield(false, "yield_guard")
				}
			}
			message := Message{Role: "tool", ToolCallID: call.ID, Content: result}
			record := map[string]any{"type": "message", "turn": turn, "message": message}
			for k, v := range bashEntry {
				entry[k], record[k] = v, v
			}
			if err := r.log(entry); err != nil {
				g.cancel(err)
				outcome = "canceled"
				return
			}
			if !transcriptOK(transcript.write(record)) {
				return
			}
			laneProgress(ctx)
			messages = append(messages, message)
			if done {
				return
			}
		}
	}
}

func (g *generator) checkYield(force bool, event string) bool {
	if g.yield == nil {
		return false
	}
	g.run.mu.Lock()
	spent := g.run.spent
	g.run.mu.Unlock()
	s, failed, newlyStopped := g.yield.evaluate(spent, force)
	if force || newlyStopped {
		entry := s.event(event)
		entry["passed"] = !failed
		g.run.log(entry)
		fmt.Fprintf(os.Stderr, "%s: %s\n", event, s.String())
	}
	return failed
}

func (g *generator) status(total int) {
	g.mu.Lock()
	per := map[string]int{}
	for k, v := range g.perItem {
		per[k] = v
	}
	rejections := map[string]int{}
	for k, v := range g.rejections {
		rejections[k] = v
	}
	outcomes := map[string]string{}
	for k, v := range g.outcomes {
		outcomes[k] = v
	}
	elabs := g.elabs
	g.mu.Unlock()
	g.run.mu.Lock()
	spent := g.run.spent
	g.run.mu.Unlock()
	n := 0
	for _, v := range per {
		n += v
	}
	perProblem, elabsPer := 0.0, 0.0
	if n > 0 {
		perProblem = spent / float64(n)
		elabsPer = float64(elabs) / float64(n)
	}
	data, _ := json.MarshalIndent(map[string]any{"total": total, "accepted": n, "spent": spent, "problems_per_item": per, "item_outcomes": outcomes, "usd_per_problem": perProblem, "elab_calls": elabs, "elab_calls_per_problem": elabsPer, "rejections": rejections}, "", "  ")
	tmp := filepath.Join(g.run.opts.out, "status.json.tmp")
	if os.WriteFile(tmp, data, 0644) == nil {
		_ = os.Rename(tmp, filepath.Join(g.run.opts.out, "status.json"))
	}
}

func (project projectSpec) generatePreflight(ctx context.Context, world *World, items []roadmapItem) error {
	for _, root := range project.sourceRoots() {
		prefix := strings.TrimSuffix(root, "/") + "/"
		found := false
		for name := range world.files {
			if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".lean") {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("world image has no Lean source under %s", root)
		}
	}
	if _, err := NewShell(NewFS(world)).runForTool(ctx, "ls /"); err != nil {
		return fmt.Errorf("world shell pre-flight ls /: %w", err)
	}
	for _, item := range items {
		if item.Node != nil {
			if err := NewFS(world).Mkdir(path.Join(project.root(), project.allowedHome(item))); err != nil {
				return fmt.Errorf("world directory for node %s: %w", item.ID, err)
			}
		}
	}
	return nil
}

func generateCommand(ctx context.Context, o runOptions) error {
	o.command = "generate"
	if o.provider == "openai-plan" && o.effort == "" {
		o.effort = "low"
	}
	if o.sailTier == "" {
		o.sailTier = "balanced"
	}
	if err := normalizePulse(&o); err != nil {
		return err
	}
	if o.leanTimeout == 0 {
		o.leanTimeout = defaultGenerateLeanTimeout
	}
	if o.resume != "" {
		if o.out != "" {
			out, err := filepath.EvalSymlinks(o.out)
			if err != nil {
				return err
			}
			resume, err := filepath.EvalSymlinks(o.resume)
			if err != nil {
				return err
			}
			if out, err = filepath.Abs(out); err != nil {
				return err
			}
			if resume, err = filepath.Abs(resume); err != nil {
				return err
			}
			if out != resume {
				return fmt.Errorf("--out and --resume must refer to the same directory")
			}
		}
		o.out = o.resume
	}
	if o.maxInflight == 0 {
		o.maxInflight = o.lanes
	}
	if o.stallTimeout == 0 {
		o.stallTimeout = 10 * time.Minute
	}
	if o.modelRetryMax == 0 {
		o.modelRetryMax = 20 * time.Minute
	}
	if o.leanTimeout < 0 {
		return fmt.Errorf("Lean timeout must be positive")
	}
	if o.modelRetryMax < 0 || o.stallTimeout < 0 || o.attemptTimeout < 0 {
		return fmt.Errorf("invalid generate timeout")
	}
	if o.tasks == "" || o.image == "" || o.out == "" || o.lanes < 1 || o.maxInflight < 1 || o.maxTurns < 1 || o.maxTokens < 1 || o.budget <= 0 {
		return fmt.Errorf("generate requires items, image, out, positive lanes, inflight limit, turns, tokens and budget")
	}
	if !validReasoningEffort(o.provider, o.effort) {
		return fmt.Errorf("invalid reasoning effort")
	}
	for _, input := range []*string{&o.tasks, &o.image, &o.dedupeFile, &o.keyFile, &o.nodeSecretFile, &o.drainFile} {
		if *input != "" {
			absolute, err := filepath.Abs(*input)
			if err != nil {
				return err
			}
			*input = absolute
		}
	}
	project := o.project
	if project.ID == "" || len(project.AllowedHomes) == 0 {
		return fmt.Errorf("generate requires project.id and project.allowed_homes in the run spec")
	}
	items, err := project.readItems(o.tasks, o.resume != "")
	if err != nil {
		return err
	}
	hashes := map[string]bool{}
	if err := loadDedupeFile(o.dedupeFile, hashes); err != nil {
		return fmt.Errorf("load dedupe file: %w", err)
	}
	world, err := (worldSpec{Image: o.image, CWD: o.worldCWD}).load()
	if err != nil {
		return fmt.Errorf("load world image %q: %w", o.image, err)
	}
	if err := project.generatePreflight(ctx, world, items); err != nil {
		return fmt.Errorf("generate pre-flight: %w", err)
	}
	if o.provider == "" {
		endpoint, err := url.Parse(o.baseURL)
		if err != nil || endpoint.Hostname() == "" {
			return fmt.Errorf("invalid model endpoint")
		}
		o.provider = strings.ToLower(endpoint.Hostname())
		if isDeepSeek(o.baseURL) {
			o.provider = "deepseek"
		}
	}
	var key []byte
	if o.keyFile != "" {
		key, err = os.ReadFile(o.keyFile)
		if err != nil && (o.provider == "sail" || isDeepSeek(o.baseURL) || !os.IsNotExist(err)) {
			return fmt.Errorf("read API key: %w", err)
		}
	}
	keyText := strings.TrimSpace(string(key))
	if (o.provider == "sail" || isDeepSeek(o.baseURL)) && keyText == "" {
		return fmt.Errorf("empty API key")
	}
	secret := ""
	if o.nodeSecretFile != "" {
		data, e := os.ReadFile(o.nodeSecretFile)
		if e != nil {
			return fmt.Errorf("read node secret: %w", e)
		}
		secret = strings.TrimSpace(string(data))
		if len(secret) < 32 {
			return fmt.Errorf("node secret must be at least 32 bytes")
		}
	} else if o.nodeHTTP == nil {
		return fmt.Errorf("generate requires --node-secret-file")
	}
	if err = os.MkdirAll(o.out, 0755); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(o.out, ".generate.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock generate output %q: %w", o.out, err)
	}
	journalName := filepath.Join(o.out, "journal.jsonl")
	taskName := filepath.Join(o.out, "tasks-gen.jsonl")
	signature, err := generateSignature(o)
	if err != nil {
		return err
	}
	var previous *resumeState
	if o.resume != "" {
		previous, err = readResumeJournal(o, signature, "")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if previous == nil {
		for _, name := range []string{taskName, journalName} {
			info, err := os.Stat(name)
			if err == nil && (o.resume == "" || info.Size() != 0) {
				return fmt.Errorf("generate output already contains %s", filepath.Base(name))
			}
			if err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	taskFlags := os.O_APPEND | os.O_RDWR
	if previous == nil {
		taskFlags |= os.O_CREATE
	}
	tasks, err := os.OpenFile(taskName, taskFlags, 0600)
	if err != nil {
		return fmt.Errorf("open tasks-gen.jsonl: %w", err)
	}
	defer tasks.Close()
	journal, err := os.OpenFile(journalName, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer journal.Close()
	if o.ssh != "" {
		u, e := url.Parse(o.leanURL)
		if e != nil {
			return e
		}
		port := u.Port()
		if port == "" {
			return fmt.Errorf("lean URL must specify a port with --lean-ssh")
		}
		cmd := exec.CommandContext(ctx, "ssh", "-N", "-o", "ExitOnForwardFailure=yes", "-L", port+":127.0.0.1:"+port, o.ssh)
		if err = cmd.Start(); err != nil {
			return err
		}
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	}
	r := &runState{opts: o, runID: newRunID(), secret: keyText, nodeSecret: secret, world: world, client: newModelClient(o.baseURL, keyText, o.maxInflight), admission: make(chan struct{}, o.maxInflight), drained: make(chan struct{}), journal: journal, checks: map[string]*checkWait{}}
	if o.metricsAddr != "" {
		metrics := initMetrics()
		closeMetrics, err := startMetrics(o.metricsAddr, metrics)
		if err != nil {
			return err
		}
		defer closeMetrics()
		metrics.collect = metrics.process
		defer func() {
			var snapshot metricsSnapshot
			metrics.ServeHTTP(&snapshot, &http.Request{URL: &url.URL{Path: "/metrics"}})
			if err := writeAtomic(filepath.Join(o.out, "metrics-final.prom"), snapshot.Bytes()); err != nil {
				fmt.Fprintf(os.Stderr, "metrics snapshot: %v\n", err)
			}
		}()
		r.metrics = metrics
		r.client.metrics = metrics
	}
	r.initPulse()
	r.initRefill()
	r.client.modelRetryMax = o.modelRetryMax
	r.client.configure(o)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if o.modelHTTP != nil {
		r.client.client = o.modelHTTP
	}
	if err := r.client.configurePlan(o); err != nil {
		return err
	}
	if r.client.plan != nil {
		r.client.plan.recovery = newPlanRecovery(o.lanes, r.log)
	}
	if r.metrics != nil {
		instrumentConnections(r.client.client, r.metrics)
	}
	g := &generator{run: r, tasks: tasks, hashes: hashes, names: map[string]bool{}, statements: map[string]bool{}, modules: map[string]bool{}, perItem: map[string]int{}, rejections: map[string]int{}, outcomes: map[string]string{}, sketches: map[string]map[int]string{}, cancel: cancel}
	for _, item := range items {
		g.perItem[item.ID] = 0
	}
	g.indexWorld(world)
	g.yield = newYieldMonitor(o)
	header := map[string]any{"event": "run_start", "mode": "generate", "flags": generateFlags(o), "resume_signature": signature, "commit": binaryCommit, "lean_timeout": o.leanTimeout.String(), "task_count": len(items), "lanes": o.lanes, "budget_usd": o.budget, "rejection_warn": o.rejectionWarn, "rejection_stop": o.rejectionStop, "yield_guard": o.yieldGuard, "yield_warmup_submits": o.yieldWarmupSubmits, "yield_warmup_usd": o.yieldWarmupUSD, "yield_window": o.yieldWindow, "max_usd_per_problem": o.maxUSDPerProblem, "min_accept_rate": o.minAcceptRate, "canary": o.canary}
	if o.admitPulse > 0 {
		header["admit_pulse"], header["admit_pulse_tokens"] = o.admitPulse.String(), o.admitPulseTokens
	}
	if previous != nil {
		r.runID, r.spent, r.usage = previous.runID, previous.spent, previous.usage
		g.outcomes, g.sketches = previous.generateOutcomes, previous.skippedSketches
		if err := g.restoreProblems(items); err != nil {
			return fmt.Errorf("restore tasks-gen.jsonl: %w", err)
		}
		journaled := make(map[string]int)
		for _, submission := range previous.generateSubmissions {
			g.yield.record(submission.accepted, submission.class, submission.spent)
			if submission.accepted {
				journaled[submission.item]++
			}
		}
		// The accepted task row is synced before its submit event. Older
		// journals identify acceptances by item, so fill each item's deficit.
		for _, item := range items {
			for range g.perItem[item.ID] - journaled[item.ID] {
				g.yield.record(true, "", previous.spent)
			}
		}
		header["event"] = "run_resume"
		for _, v := range previous.httpInterrupted {
			v["event"], v["phase"], v["outcome"] = "http_attempt", "end", "unknown_crash"
			v["end"], v["status"], v["bytes_sent"], v["bytes_received"] = nil, nil, nil, nil
			if err := r.log(v); err != nil {
				return err
			}
		}
		for _, j := range previous.interrupted {
			if err := r.log(map[string]any{"event": "attempt_interrupted", "task": j.task.ID, "attempt": j.attempt}); err != nil {
				return err
			}
		}
	}
	if o.admitTarget > 0 {
		header["admit_target"], header["admit_low"] = o.admitTarget, o.admitLow
		header["priority_lanes"], header["priority_tok_s"], header["engine_priority"] = o.priorityLanes, o.priorityTokS, o.enginePriority
	}
	if err := r.log(header); err != nil {
		return err
	}
	var pending []roadmapItem
	canaryPending := 0
	for index, item := range items {
		if g.outcomes[item.ID] != "" {
			continue
		}
		if item.Node != nil {
			switch item.Node.Status {
			case "done", "claimed_other", "embargoed":
				if err := r.log(map[string]any{"event": "skipped_node", "node_id": item.ID, "reason": item.Node.Status}); err != nil {
					return err
				}
				g.outcomes[item.ID] = "skipped_" + item.Node.Status
				continue
			}
		}
		if index < o.canary {
			canaryPending++
		}
		pending = append(pending, item)
	}
	checkDrain := func() bool {
		if o.drainFile != "" {
			if _, err := os.Stat(o.drainFile); err == nil {
				r.drain()
			}
		}
		return r.isDrained()
	}
	checkDrain()
	drainDone := make(chan struct{})
	stopDrainWatch := make(chan struct{})
	go func() {
		defer close(drainDone)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopDrainWatch:
				return
			case <-r.drained:
				return
			case <-o.drainSignal:
				r.drain()
				return
			case <-ticker.C:
				checkDrain()
			}
		}
	}()
	done := make(chan struct{})
	statusDone := make(chan struct{})
	go func() {
		defer close(statusDone)
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				g.status(len(items))
			}
		}
	}()
	markPending := func(item roadmapItem, reason string) {
		g.mu.Lock()
		g.outcomes[item.ID] = reason
		g.mu.Unlock()
		if item.Node != nil {
			for i := range item.Node.Problems {
				if g.sketches[item.ID][i] == "" {
					r.log(map[string]any{"event": "unprocessed_sketch", "node_id": item.ID, "sketch_index": i, "reason": reason})
				}
			}
		}
	}
	// Each phase joins its workers. The canary barrier therefore precedes all
	// admissions from the second phase even with several lanes.
	runPhase := func(batch []roadmapItem) {
		jobs := make(chan roadmapItem)
		var wg sync.WaitGroup
		for i := 1; i <= o.lanes; i++ {
			wg.Add(1)
			go func(lane int) {
				defer wg.Done()
				for item := range jobs {
					if checkDrain() {
						return
					}
					if r.client.plan != nil {
						if err := r.client.plan.recovery.wait(ctx); err != nil {
							markPending(item, "error")
							continue
						}
					}
					if r.client.plan != nil && r.client.plan.isLimited() {
						markPending(item, "plan_limit")
						continue
					}
					if ctx.Err() != nil {
						markPending(item, "canceled")
						continue
					}
					if !g.yield.admitted() {
						markPending(item, "yield_guard")
						continue
					}
					g.lane(ctx, lane, item)
				}
			}(i)
		}
	dispatch:
		for _, item := range batch {
			if checkDrain() {
				break
			}
			if ctx.Err() != nil {
				markPending(item, "canceled")
				continue
			}
			if !g.yield.admitted() {
				markPending(item, "yield_guard")
				continue
			}
			select {
			case jobs <- item:
			case <-r.drained:
				break dispatch
			case <-ctx.Done():
				markPending(item, "canceled")
			case <-g.yield.stop:
				markPending(item, "yield_guard")
			}
		}
		close(jobs)
		wg.Wait()
	}
	if o.canary > 0 {
		runPhase(pending[:canaryPending])
		if ctx.Err() == nil && !r.isDrained() && (previous == nil || !previous.generateCanaryPassed) {
			g.checkYield(true, "canary")
		}
	}
	runPhase(pending[canaryPending:])
	close(stopDrainWatch)
	<-drainDone
	close(done)
	<-statusDone
	stopReason, pendingOutcome := "all_items_done", "canceled"
	if ctx.Err() != nil {
		stopReason = "canceled"
		if errors.Is(context.Cause(ctx), errModelRetryExhausted) {
			stopReason = "model_unavailable"
		}
	} else if r.isDrained() {
		stopReason, pendingOutcome = "drain", "drained"
	} else if !g.yield.admitted() {
		stopReason = "yield_guard"
	}
	for _, item := range pending {
		if g.outcomes[item.ID] == "" {
			g.outcomes[item.ID] = pendingOutcome
			if item.Node != nil {
				for index := range item.Node.Problems {
					if g.sketches[item.ID][index] == "" {
						r.log(map[string]any{"event": "unprocessed_sketch", "node_id": item.ID, "sketch_index": index, "reason": pendingOutcome})
					}
				}
			}
		}
	}
	g.status(len(items))
	end := map[string]any{"event": "run_end", "spent": r.spent, "stop_reason": stopReason}
	r.addNodeBusyCounters(end)
	if r.client.plan != nil {
		r.client.plan.recovery.addCounters(end)
	}
	if r.client.plan != nil && r.client.plan.isLimited() {
		end["stop_reason"] = "plan_limit"
		end["api_equivalent_usd"] = r.spent
	}
	if err := r.log(end); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	if r.client.plan != nil {
		if err := r.client.plan.recovery.failure(); err != nil {
			return err
		}
	}
	if !g.yield.admitted() {
		return fmt.Errorf("generation stopped by yield guard or canary; see journal.jsonl")
	}
	for id, outcome := range g.outcomes {
		if outcome == "error" {
			return fmt.Errorf("generation failed for item %s; see journal.jsonl", id)
		}
	}
	return nil
}
func parseGenerate(args []string) error {
	f := flag.NewFlagSet("generate", flag.ContinueOnError)
	var o runOptions
	o.command = "generate"
	printSpec := f.Bool("print-spec", false, "print equivalent JSON spec")
	sandbox := f.Bool("sandbox", true, "require process sandbox")
	noSandbox := f.Bool("no-sandbox", false, "explicitly run without process isolation")
	f.StringVar(&o.tasks, "items", "", "JSONL roadmap items")
	f.StringVar(&o.image, "image", "", "world image")
	f.StringVar(&o.worldSpecFile, "spec", "", "run spec supplying world and project settings")
	f.StringVar(&o.dedupeFile, "dedupe-file", "", "JSONL accepted problems to exclude")
	f.StringVar(&o.out, "out", "", "output directory")
	f.StringVar(&o.resume, "resume", "", "resume generation in this output directory")
	f.StringVar(&o.drainFile, "drain-file", "", "stop starting items when this file exists")
	f.IntVar(&o.lanes, "lanes", 1, "parallel lanes")
	pulseFlags(f, &o)
	f.StringVar(&o.metricsAddr, "metrics-addr", "", "loopback metrics HOST:PORT (default off)")
	f.IntVar(&o.maxInflight, "max-inflight", 0, "maximum concurrent model requests (default lanes)")
	f.Float64Var(&o.budget, "budget-usd", 0, "budget")
	f.StringVar(&o.model, "model", "deepseek-flash", "model")
	f.StringVar(&o.effort, "effort", "low", "reasoning effort")
	f.IntVar(&o.maxTokens, "max-tokens", 16384, "maximum output tokens")
	f.IntVar(&o.maxTurns, "max-turns", 100, "maximum turns")
	f.IntVar(&o.rejectionWarn, "rejection-warn", 3, "escalate after this many consecutive identical rejection classes")
	f.IntVar(&o.rejectionStop, "rejection-stop", 5, "stop an item after this many consecutive identical rejection classes")
	f.BoolVar(&o.yieldGuard, "yield-guard", true, "stop admitting items when yield is poor")
	f.IntVar(&o.yieldWarmupSubmits, "yield-warmup-submits", 20, "minimum submits before yield guard")
	f.Float64Var(&o.yieldWarmupUSD, "yield-warmup-usd", 0.50, "minimum spending before yield guard")
	f.IntVar(&o.yieldWindow, "yield-window", 100, "rolling number of submissions used for yield")
	f.Float64Var(&o.maxUSDPerProblem, "max-usd-per-problem", 0.05, "maximum rolling dollars per accepted problem")
	f.Float64Var(&o.minAcceptRate, "min-accept-rate", 0.15, "minimum rolling submission acceptance rate")
	f.IntVar(&o.canary, "canary", 0, "evaluate yield after the first N items before admitting the rest")
	f.DurationVar(&o.modelRetryMax, "model-retry-max", 20*time.Minute, "maximum time to retry a model transport outage per request")
	f.DurationVar(&o.leanTimeout, "lean-timeout", defaultGenerateLeanTimeout, "maximum time per Lean check, including queueing")
	f.DurationVar(&o.stallTimeout, "stall-timeout", 10*time.Minute, "maximum time without lane progress")
	f.DurationVar(&o.attemptTimeout, "attempt-timeout", 0, "maximum wall time per item (0 disables)")
	f.StringVar(&o.leanURL, "lean-url", "http://127.0.0.1:18471", "Lean node URL")
	f.StringVar(&o.nodeSecretFile, "node-secret-file", "", "node shared secret file")
	f.StringVar(&o.ssh, "lean-ssh", "", "SSH tunnel host")
	f.BoolVar(&o.allowPeak, "allow-peak", false, "allow peak requests")
	home, _ := os.UserHomeDir()
	f.StringVar(&o.keyFile, "key-file", filepath.Join(home, ".config/agentos/deepseek.key"), "key file")
	f.StringVar(&o.baseURL, "base-url", "https://api.deepseek.com", "model API URL")
	providerFlags(f, &o)
	f.DurationVar(&o.firstTokenTimeout, "first-token-timeout", 10*time.Minute, "maximum wait for first model token")
	f.DurationVar(&o.followupTokenTimeout, "first-token-timeout-followup", 3*time.Minute, "maximum wait for first token on later requests with --long-start")
	f.DurationVar(&o.streamIdleTimeout, "stream-idle-timeout", 2*time.Minute, "maximum idle time after first model token")
	if err := f.Parse(args); err != nil {
		return err
	}
	explicit := map[string]bool{}
	f.Visit(func(fl *flag.Flag) { explicit[fl.Name] = true })
	if o.resume != "" {
		resume, err := filepath.Abs(o.resume)
		if err != nil {
			return err
		}
		if _, err := os.Stat(resume); err != nil {
			return err
		}
		o.resume = resume
		if o.out == "" {
			o.out = resume
		}
		flags, err := generateResumeFlags(resume)
		if err != nil {
			return err
		}
		for name, value := range flags {
			if explicit[name] || f.Lookup(name) == nil {
				continue
			}
			if err := f.Set(name, fmt.Sprint(value)); err != nil {
				return fmt.Errorf("resume flag %s: %w", name, err)
			}
		}
	}
	provider := o.provider
	if !oneOf(provider, "deepseek", "sail", "openai-plan") && o.baseURL != "" && !isDeepSeek(o.baseURL) {
		// Legacy generation used provider as a label for custom model endpoints.
		o.provider = "deepseek"
	}
	if err := configureProvider(f, &o); err != nil {
		return err
	}
	o.provider = provider
	if o.firstTokenTimeout <= 0 || o.followupTokenTimeout <= 0 || o.streamIdleTimeout <= 0 {
		return fmt.Errorf("timeouts must be positive")
	}
	var pulseTokensExplicit bool
	f.Visit(func(v *flag.Flag) {
		if v.Name == "admit-pulse-tokens" {
			pulseTokensExplicit = true
		}
	})
	if pulseTokensExplicit && o.admitPulseTokens <= 0 {
		return fmt.Errorf("--admit-pulse-tokens must be positive")
	}
	if err := normalizePulse(&o); err != nil {
		return err
	}
	if o.rejectionWarn < 1 || o.rejectionStop < o.rejectionWarn || o.yieldWarmupSubmits < 0 || o.yieldWarmupUSD < 0 || o.yieldWindow < 1 || o.maxUSDPerProblem <= 0 || o.minAcceptRate < 0 || o.minAcceptRate > 1 || o.canary < 0 || math.IsNaN(o.yieldWarmupUSD) || math.IsInf(o.yieldWarmupUSD, 0) || math.IsNaN(o.maxUSDPerProblem) || math.IsInf(o.maxUSDPerProblem, 0) || math.IsNaN(o.minAcceptRate) || math.IsInf(o.minAcceptRate, 0) {
		return fmt.Errorf("invalid rejection, yield guard, or canary flags")
	}
	if o.modelRetryMax <= 0 || o.leanTimeout <= 0 || o.stallTimeout <= 0 || o.attemptTimeout < 0 {
		return fmt.Errorf("invalid generate timeout")
	}
	if explicit["max-inflight"] && o.maxInflight <= 0 {
		return fmt.Errorf("--max-inflight must be positive")
	}
	if o.drainFile != "" {
		absolute, err := filepath.Abs(o.drainFile)
		if err != nil {
			return err
		}
		o.drainFile = absolute
	}
	var keySpecified, providerSpecified bool
	f.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "key-file":
			keySpecified = true
		case "provider":
			providerSpecified = true
		}
	})
	if !keySpecified && !oneOf(o.provider, "sail", "openai-plan") && !isDeepSeek(o.baseURL) {
		o.keyFile = ""
	}
	if !*sandbox && !*noSandbox {
		return fmt.Errorf("use --no-sandbox to explicitly disable process isolation")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	drainSignal := make(chan os.Signal, 1)
	signal.Notify(drainSignal, syscall.SIGUSR1)
	defer signal.Stop(drainSignal)
	o.drainSignal = drainSignal
	if err := o.configureWorldProject(); err != nil {
		return err
	}
	compiled, err := compileLegacySpec(o, f)
	if err != nil {
		return err
	}
	if *printSpec {
		return printRunSpec(os.Stdout, compiled)
	}
	if !providerSpecified {
		// The default backend uses the Chat Completions API, but generation
		// labels a custom endpoint with its hostname unless a label was saved or supplied.
		o.provider = ""
	}
	return runCompiledLegacy(ctx, compiled, o, *noSandbox, args)
}
