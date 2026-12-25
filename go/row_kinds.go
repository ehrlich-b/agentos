package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	decomposeKind = "decompose"
	formalizeKind = "formalize"
	proofKind     = "proof"
	formalizeHole = "_"
	helperStart   = "-- BEGIN HELPERS\n"
	helperEnd     = "-- END HELPERS\n"
	formalizeBase = "b608709b45f23ccda55703d572b0adb1fdec30fd"
)

type feedReceipt struct {
	Statement          string          `json:"statement,omitempty"`
	Title              string          `json:"title,omitempty"`
	Corpus             string          `json:"corpus,omitempty"`
	Source             string          `json:"source,omitempty"`
	SourceLicense      string          `json:"source_license,omitempty"`
	Tier               string          `json:"tier,omitempty"`
	Track              string          `json:"track,omitempty"`
	KimFence           json.RawMessage `json:"kim_fence,omitempty"`
	SourceCitation     json.RawMessage `json:"source_citation,omitempty"`
	CitationIncomplete *bool           `json:"citation_incomplete,omitempty"`
	BaseSHA            string          `json:"base_sha,omitempty"`
	Parent             string          `json:"parent,omitempty"`
	DagDepth           *int            `json:"dag_depth,omitempty"`
	Locator            string          `json:"locator,omitempty"`
}

type corpusRow struct {
	ID        string
	Corpus    string
	Title     string
	Statement string
	Citation  json.RawMessage
}

func (t task) generatesRows() bool {
	return t.Kind == decomposeKind || t.Kind == formalizeKind
}

func (t task) rowPrompt() (string, string) {
	taskJSON, _ := json.Marshal(t)
	if t.Kind == formalizeKind {
		return "You translate cited English or LaTeX statements into Lean 4 propositions. Replace the single type hole after the theorem name. Express binders with ∀ inside the type. Keep the imports, source docstring, name and := sorry body unchanged. Preserve the source hypotheses and conclusion exactly. Use edit_file and lean_check. After Lean accepts the type, call finish with status proved.",
			"Formalize the cited statement as a Lean theorem type. Task: " + string(taskJSON)
	}
	return "You are a Lean 4 proof engineer. In the assigned file, add 2 to 6 independent helper lemmas between the helper markers, each with an exact sorry body, and prove the target from them without sorry. Preserve the target statement, the rest of the file and the markers. Use edit_file and lean_check. After Lean accepts the decomposition, call finish with status proved.",
		"Add helpers and prove the target from them. Task: " + string(taskJSON)
}

var corpusDecl = regexp.MustCompile(`[^A-Za-z0-9_]`)

func (row corpusRow) task() (task, error) {
	var citation struct{ Source, URL, License string }
	if err := json.Unmarshal(row.Citation, &citation); err != nil {
		return task{}, err
	}
	if strings.TrimSpace(row.Statement) == "" || citation.Source == "" || citation.License == "" || citation.URL == "" {
		return task{}, fmt.Errorf("formalize row requires a statement and complete citation")
	}
	decl := corpusDecl.ReplaceAllString(row.ID, "_") + "_" + digest(row.ID)[:10]
	if decl[0] >= '0' && decl[0] <= '9' {
		decl = "formalize_" + decl
	}
	depth, incomplete := 0, false
	t := task{
		taskInput: taskInput{proofTaskInput: proofTaskInput{
			ID: row.ID, Kind: formalizeKind, Project: "tauceti@" + formalizeBase,
			Path: "Formalize/" + decl + ".lean", Decl: decl,
		}},
		feedReceipt: feedReceipt{Statement: row.Statement, Source: citation.Source,
			SourceLicense: citation.License, Tier: "2", Track: "formalization",
			KimFence: json.RawMessage("false"), SourceCitation: row.Citation,
			CitationIncomplete: &incomplete, BaseSHA: formalizeBase, DagDepth: &depth},
	}
	// Source text is data, including any Lean comment delimiters it quotes.
	doc := strings.NewReplacer("/-", "/ -", "-/", "- /").Replace(row.Statement + "\n\nCitation: " + string(row.Citation))
	t.File = "import Mathlib\n\n/--\n" + doc + "\n-/\ntheorem " + decl + " : " + formalizeHole + " := sorry\n"
	return t, nil
}

type rowDeclaration struct {
	name string
	file string
	head string
	body string
}

var rowHeader = regexp.MustCompile(`(?m)^(?:theorem|lemma)[ \t]+([A-Za-z_][A-Za-z0-9_']*)(?:\s|\{|\(|\[|:)`)
var blockedRowText = regexp.MustCompile(`(?i)\b(?:sorry|sorryAx|admit|axiom|prelude|partial|implemented_by|trace_state)\b|#[A-Za-z]|«|»`)
var formalizeImports = regexp.MustCompile(`^import[ \t]+Mathlib(?:\.[A-Za-z_][A-Za-z0-9_']*)*(?:[ \t]+Mathlib(?:\.[A-Za-z_][A-Za-z0-9_']*)*)*[ \t]*$`)

func rowCode(text string) error {
	code, err := maskLean(text)
	if err != nil {
		return err
	}
	if m := blockedRowText.FindString(code); m != "" {
		return fmt.Errorf("forbidden row text: %s", m)
	}
	if m := forbiddenStatement.FindString(code); m != "" {
		return fmt.Errorf("forbidden row text: %s", m)
	}
	if m := declarationCommand.FindString(code); m != "" {
		return fmt.Errorf("forbidden declaration text: %s", m)
	}
	return nil
}

// Ignore assignment tokens inside binders and parenthesized subterms.
func rowAssignment(code string) int {
	depth := 0
	for i, c := range code {
		switch c {
		case '(', '[', '{', '⦃', '⟨', '⟦', '⟪', '⌊', '⌈':
			depth++
		case ')', ']', '}', '⦄', '⟩', '⟧', '⟫', '⌋', '⌉':
			depth--
		case ':':
			if depth == 0 && strings.HasPrefix(code[i:], ":=") {
				return i
			}
		}
	}
	return -1
}

func parseRowDeclaration(text, name string) (rowDeclaration, error) {
	code, err := maskLean(text)
	if err != nil {
		return rowDeclaration{}, err
	}
	header := rowHeader.FindStringSubmatchIndex(code)
	if header == nil || header[0] != 0 || code[header[2]:header[3]] != name {
		return rowDeclaration{}, fmt.Errorf("expected theorem or lemma %s", name)
	}
	i := rowAssignment(code)
	if i < 0 {
		return rowDeclaration{}, fmt.Errorf("missing := in %s", name)
	}
	if err := rowCode(text[header[3]:i]); err != nil {
		return rowDeclaration{}, err
	}
	if !rowSorry(text[i+2:]) {
		if err := rowCode(text[i+2:]); err != nil {
			return rowDeclaration{}, err
		}
	}
	return rowDeclaration{name: name, file: text, head: text[:i], body: text[i+2:]}, nil
}

func rowSorry(body string) bool {
	body = strings.TrimSpace(body)
	return body == "sorry" || strings.HasPrefix(body, "by") && strings.TrimSpace(body[2:]) == "sorry" && (body[2] == ' ' || body[2] == '\n' || body[2] == '\t' || body[2] == '\r')
}

type decomposition struct {
	prefix, region string
	helpers        []rowDeclaration
	target         rowDeclaration
}

func parseDecomposition(text, decl string) (decomposition, error) {
	var d decomposition
	prefix, rest, ok := strings.Cut(text, helperStart)
	region, target, end := strings.Cut(rest, helperEnd)
	if !ok || !end || strings.Count(text, helperStart) != 1 || strings.Count(text, helperEnd) != 1 ||
		(prefix != "" && !strings.HasSuffix(prefix, "\n")) || (region != "" && !strings.HasSuffix(region, "\n")) {
		return d, fmt.Errorf("expected one helper region immediately above the target")
	}
	prefixCode, err := maskLean(prefix)
	if err != nil {
		return d, err
	}
	if m := blockedRowText.FindString(prefixCode); m != "" {
		return d, fmt.Errorf("forbidden context text: %s", m)
	}
	if m := forbiddenStatement.FindString(prefixCode); m != "" {
		return d, fmt.Errorf("forbidden context text: %s", m)
	}
	// A namespace may qualify the target or the helper names.
	name := decl[strings.LastIndex(decl, ".")+1:]
	d.target, err = parseRowDeclaration(target, name)
	if err != nil {
		return d, err
	}
	d.prefix, d.region = prefix, region
	code, err := maskLean(region)
	if err != nil {
		return d, err
	}
	headers := rowHeader.FindAllStringSubmatchIndex(code, -1)
	if len(headers) == 0 && strings.TrimSpace(code) == "" {
		return d, nil
	}
	if len(headers) == 0 || strings.TrimSpace(code[:headers[0][0]]) != "" {
		return d, fmt.Errorf("helper region must contain only lemma or theorem declarations")
	}
	names := map[string]bool{name: true}
	for i, header := range headers {
		helperName := code[header[2]:header[3]]
		if names[helperName] {
			return d, fmt.Errorf("duplicate declaration %s", helperName)
		}
		names[helperName] = true
		last := len(region)
		if i+1 < len(headers) {
			last = headers[i+1][0]
		}
		helper, err := parseRowDeclaration(region[header[0]:last], helperName)
		if err != nil {
			return d, err
		}
		if !rowSorry(helper.body) {
			return d, fmt.Errorf("helper %s must have a sorry body", helperName)
		}
		d.helpers = append(d.helpers, helper)
	}
	return d, nil
}

type formalization struct {
	prefix, head, proposition string
}

func parseFormalization(text, decl string) (formalization, error) {
	var f formalization
	pre, rest, ok := strings.Cut(text, "/--")
	if !ok {
		return f, fmt.Errorf("missing source docstring")
	}
	var imports int
	for _, line := range strings.Split(pre, "\n") {
		if strings.TrimSpace(line) != "" {
			if !formalizeImports.MatchString(line) {
				return f, fmt.Errorf("formalize imports must be Mathlib-only")
			}
			imports++
		}
	}
	code, err := maskLean("/--" + rest)
	if err != nil {
		return f, err
	}
	i := len(code) - len(strings.TrimLeft(code, " \r\n\t"))
	header := "theorem " + decl + " :"
	if imports == 0 || !strings.HasPrefix(code[i:], header) {
		return f, fmt.Errorf("expected Mathlib imports and theorem %s after the source docstring", decl)
	}
	declaration := text[len(pre)+i:]
	code = code[i:]
	at := strings.LastIndex(code, ":=")
	if at < len(header) || strings.TrimSpace(declaration[at+2:]) != "sorry" {
		return f, fmt.Errorf("formalize body must remain := sorry")
	}
	prop := strings.TrimSpace(declaration[len(header):at])
	if prop == "" {
		return f, fmt.Errorf("missing proposition")
	}
	if err := rowCode(prop); err != nil {
		return f, err
	}
	f.prefix, f.head, f.proposition = text[:len(pre)+i], declaration[:at], prop
	return f, nil
}

func (t task) validateEdit(edited string) (string, string, error) {
	switch t.Kind {
	case decomposeKind:
		a, b, err := proofRegion(t.File, t.Decl)
		if err != nil {
			return "", "", err
		}
		original, err := parseDecomposition(t.File[:b], t.Decl)
		if err != nil {
			return "", "", err
		}
		x, y, err := proofRegion(edited, t.Decl)
		if err != nil {
			return "", "", err
		}
		if t.File[b:] != edited[y:] {
			return "", "", fmt.Errorf("suffix changed")
		}
		candidate, err := parseDecomposition(edited[:y], t.Decl)
		if err != nil {
			return "", "", err
		}
		if original.prefix != candidate.prefix || original.target.head != candidate.target.head || a == b || x == y {
			return "", "", fmt.Errorf("only the helper region and target proof may change")
		}
		if err := requireDecomposition(candidate); err != nil {
			return "", "", err
		}
		return edited[:y], candidate.target.file, nil
	case formalizeKind:
		original, err := parseFormalization(t.File, t.Decl)
		if err != nil {
			return "", "", err
		}
		candidate, err := parseFormalization(edited, t.Decl)
		if err != nil {
			return "", "", err
		}
		left := original.prefix + "theorem " + t.Decl + " : "
		right := t.File[len(original.prefix)+len(original.head):]
		if original.proposition != formalizeHole || candidate.prefix != original.prefix ||
			!strings.HasPrefix(t.File, left+formalizeHole) || !strings.HasPrefix(edited, left) || !strings.HasSuffix(edited, " "+right) {
			return "", "", fmt.Errorf("only the formalize type may change")
		}
		if candidate.proposition == formalizeHole {
			return "", "", fmt.Errorf("fill the formalize type")
		}
		return edited, candidate.proposition, nil
	default:
		return validateProof(t.File, edited, t.Decl)
	}
}

func requireDecomposition(d decomposition) error {
	if len(d.helpers) < 2 || len(d.helpers) > 6 {
		return fmt.Errorf("decompose requires 2 to 6 helpers")
	}
	if rowSorry(d.target.body) {
		return fmt.Errorf("forbidden sorry in target proof")
	}
	return nil
}

func (t task) exportRows(text string) ([]task, error) {
	child := t
	child.Kind = proofKind
	if t.Kind == formalizeKind {
		f, err := parseFormalization(text, t.Decl)
		if err != nil {
			return nil, err
		}
		depth := 0
		child.ID = t.ID + ".proof"
		child.File, child.Parent, child.DagDepth = text, "", &depth
		child.Statement = strings.TrimSpace(f.head)
		return []task{child}, nil
	}
	d, err := parseDecomposition(text, t.Decl)
	if err != nil {
		return nil, err
	}
	depth := 1
	if t.DagDepth != nil {
		depth += *t.DagDepth
	}
	var rows []task
	for _, h := range d.helpers {
		child.ID = t.ID + ".helper." + h.name
		child.Decl = t.Decl[:strings.LastIndex(t.Decl, ".")+1] + h.name
		child.Path = filepath.ToSlash(filepath.Join(filepath.Dir(t.Path), child.ID+".lean"))
		child.File = d.prefix + h.file
		child.Statement, child.Parent, child.DagDepth = strings.TrimSpace(h.head), t.ID, &depth
		rows = append(rows, child)
	}
	return rows, nil
}

func encodeFeed(rows []task) ([]byte, error) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	for _, row := range rows {
		if err := enc.Encode(row); err != nil {
			return nil, err
		}
	}
	return out.Bytes(), nil
}

func validateFeed(name string, t task) (bool, error) {
	f, err := openFeed(name)
	if err != nil || f == nil {
		return false, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 16<<20)
	count := 0
	for sc.Scan() {
		var row task
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			return false, err
		}
		if row.Kind != proofKind || (t.Kind == decomposeKind && row.Parent != t.ID) || (t.Kind == formalizeKind && row.ID != t.ID+".proof") {
			return false, fmt.Errorf("invalid generated feed for %s", t.ID)
		}
		count++
	}
	if err := sc.Err(); err != nil {
		return false, err
	}
	if t.Kind == decomposeKind && count >= 2 && count <= 6 || t.Kind == formalizeKind && count == 1 {
		return true, nil
	}
	return false, fmt.Errorf("incomplete generated feed for %s", t.ID)
}
