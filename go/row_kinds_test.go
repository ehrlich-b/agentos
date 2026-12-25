package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const canaryHelpers = `lemma left_sum_bound (a b : ℕ) : a ≤ a + b := sorry
lemma right_sum_bound (a b : ℕ) : b ≤ a + b := by sorry
`

const canaryType = "∀ n : ℕ, ((Finset.Icc 1 n).sum fun i => i) = n * (n + 1) / 2"

func oneRow(t *testing.T, name string) task {
	t.Helper()
	tasks, err := readTasks("testdata/" + name + ".jsonl")
	if err != nil || len(tasks) != 1 {
		t.Fatalf("read %s: %v (%d rows)", name, err, len(tasks))
	}
	return tasks[0]
}

func decomposeEdit(t task) string {
	text := strings.Replace(t.File, helperEnd, canaryHelpers+helperEnd, 1)
	return strings.Replace(text, "∧ b ≤ a + b := sorry", "∧ b ≤ a + b := by\n  exact ⟨left_sum_bound a b, right_sum_bound a b⟩", 1)
}

func formalizeEdit(t task, proposition string) string {
	return strings.Replace(t.File, " : _ := sorry", " : "+proposition+" := sorry", 1)
}

func TestDecomposeHelperSorry(t *testing.T) {
	row := oneRow(t, "decompose")
	good := decomposeEdit(row)
	for _, tc := range []struct{ name, old, replacement string }{
		{"target", "exact ⟨left_sum_bound a b, right_sum_bound a b⟩", "sorry"},
		{"helper type", "lemma left_sum_bound (a b : ℕ) : a ≤ a + b", "lemma left_sum_bound (a b : ℕ) : (by sorry : Prop)"},
		{"helper body", "a ≤ a + b := sorry", "a ≤ a + b := by\n  trivial"},
		{"extra command", helperEnd, "axiom arbitrary : False\n" + helperEnd},
		{"prefix", "import Mathlib.Data.Nat.Basic", "import Mathlib"},
		{"signature", "theorem sum_bound (a b : ℕ)", "theorem sum_bound (b a : ℕ)"},
		{"too few", canaryHelpers, strings.SplitAfter(canaryHelpers, "\n")[0]},
		{"too many", canaryHelpers, canaryHelpers + "lemma h3 : True := sorry\nlemma h4 : True := sorry\nlemma h5 : True := sorry\nlemma h6 : True := sorry\nlemma h7 : True := sorry\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edit := strings.Replace(good, tc.old, tc.replacement, 1)
			if _, _, err := row.validateEdit(edit); err == nil {
				t.Fatal("accepted invalid edit")
			}
		})
	}
	checked, _, err := row.validateEdit(good)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := row.exportRows(checked)
	if err != nil || len(rows) != 2 {
		t.Fatalf("export: %v %v", rows, err)
	}
	for _, child := range rows {
		if child.Kind != proofKind || child.Parent != row.ID || *child.DagDepth != *row.DagDepth+1 ||
			child.BaseSHA != row.BaseSHA || child.SourceLicense != row.SourceLicense ||
			string(child.SourceCitation) != string(row.SourceCitation) || string(child.KimFence) != string(row.KimFence) ||
			strings.Contains(child.File, "theorem sum_bound") {
			t.Fatalf("incorrect helper row: %+v", child)
		}
	}
}

func TestFormalizeCorpusAndEdits(t *testing.T) {
	for _, name := range []string{"formalize-proofwiki", "formalize-stacks"} {
		row := oneRow(t, name)
		if row.Kind != formalizeKind || row.BaseSHA != formalizeBase || !strings.Contains(row.File, row.Statement) ||
			!strings.Contains(row.File, string(row.SourceCitation)) {
			t.Fatalf("lost source metadata: %+v", row)
		}
		checked, prop, err := row.validateEdit(formalizeEdit(row, canaryType))
		if err != nil || prop != canaryType {
			t.Fatalf("validate proposition: %q %v", prop, err)
		}
		for _, edit := range []string{
			row.File, formalizeEdit(row, "(by sorry : Prop)"), formalizeEdit(row, "sorryAx Prop false"),
			strings.Replace(checked, "sorry", "by trivial", 1), strings.Replace(checked, strings.SplitN(row.Statement, "\n", 2)[0], "new source", 1),
			strings.Replace(checked, "import Mathlib", "import TauCeti", 1),
			checked + "axiom injected : False\n",
		} {
			if _, _, err := row.validateEdit(edit); err == nil {
				t.Fatalf("accepted invalid edit %q", edit)
			}
		}
		rows, err := row.exportRows(checked)
		if err != nil || len(rows) != 1 || rows[0].ID != row.ID+".proof" || *rows[0].DagDepth != 0 ||
			rows[0].Kind != proofKind || string(rows[0].SourceCitation) != string(row.SourceCitation) {
			t.Fatalf("export: %+v %v", rows, err)
		}
	}

	raw, err := os.ReadFile("testdata/formalize-proofwiki.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	mixed := filepath.Join(t.TempDir(), "mixed.jsonl")
	if err := os.WriteFile(mixed, []byte("{\"id\":\"np1123-other\",\"corpus\":\"other\"}\n"+string(raw)), 0600); err != nil {
		t.Fatal(err)
	}
	rows, err := readTasks(mixed)
	if err != nil || len(rows) != 1 || rows[0].ID != "np1123-proofwiki-0" {
		t.Fatalf("corpus selection: %+v %v", rows, err)
	}
}

func TestReadTasksFormalizeCorpusSample(t *testing.T) {
	name := os.Getenv("AGENTOS_CORPUS_SAMPLE")
	if name == "" {
		name = "testdata/axtp-sample-1125.jsonl"
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
	rows, err := readTasks(name)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	if len(rows) != len(lines) {
		t.Fatalf("loaded %d of %d rows from %s", len(rows), len(lines), name)
	}
	for i, row := range rows {
		var source corpusRow
		if err := json.Unmarshal(lines[i], &source); err != nil {
			t.Fatalf("decode source row %d: %v", i+1, err)
		}
		if row.ID != source.ID || row.Kind != formalizeKind || row.Path == "" ||
			row.Statement != source.Statement || !bytes.Equal(row.SourceCitation, source.Citation) {
			t.Fatalf("source row %s lost task fields: %+v", source.ID, row)
		}
		switch {
		case strings.HasPrefix(source.ID, "np1123-"), strings.HasPrefix(source.ID, "stx1123-"):
			if row.Title != "" || row.Corpus != "" {
				t.Fatalf("legacy row %s gained title or corpus metadata: %+v", source.ID, row)
			}
		default:
			if row.Title != source.Title || row.Corpus != source.Corpus {
				t.Fatalf("source row %s lost title or corpus metadata: %+v", source.ID, row)
			}
		}
		t.Logf("%s -> %s (%s, citation retained)", row.ID, row.Path, row.Kind)
	}
	t.Logf("loaded all %d rows from %s", len(rows), name)
}

func TestReadTasksFormalizeOptInWithPrompt(t *testing.T) {
	const citation = `{"source":"Test","url":"https://example.com","license":"CC0"}`
	const first = `{"id":"np1123-legacy","corpus":"proofwiki","statement":"True","citation":` + citation + "}"
	const second = `{"id":"opted-in","corpus":"sample","statement":"True","citation":` + citation +
		`,"formalize":true,"profile":"prompt","prompt":"Summarize the world."`

	for _, tc := range []struct{ name, fields string }{
		{"prompt-metadata", ""},
		{"object-max-turns", `,"max_turns":{"hint":23}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tasks.jsonl")
			if err := os.WriteFile(path, []byte(first+"\n"+second+tc.fields+"}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			rows, err := readTasks(path)
			if err != nil || len(rows) != 2 {
				t.Fatalf("load batch: %v (%d rows)", err, len(rows))
			}
			for i, id := range []string{"np1123-legacy", "opted-in"} {
				row := rows[i]
				if row.ID != id || row.Kind != formalizeKind || row.isRead() {
					t.Fatalf("row %d: got %q kind %q profile %q, want formalization for %q", i, row.ID, row.Kind, row.Profile, id)
				}
				proofs, err := row.exportRows(formalizeEdit(row, "True"))
				if err != nil || len(proofs) != 1 || proofs[0].ID != id+".proof" ||
					proofs[0].Kind != proofKind || string(proofs[0].SourceCitation) != citation {
					t.Fatalf("export %s: %+v (%v)", id, proofs, err)
				}
			}
		})
	}
}

func TestReadTasksFormalizeSelection(t *testing.T) {
	const file = "theorem foo : True := sorry\n"
	const corpusFields = `"statement":"True","citation":{"source":"Test","url":"https://example.com","license":"CC0"}`
	const mixed = `{"id":"np1123-other","corpus":"other","formalize":true}
{"id":"np1123-legacy","corpus":"proofwiki",` + corpusFields + `}
{"id":"stx1123-legacy","corpus":"stacks-full","formalize":false,` + corpusFields + `}
{"id":"with-file","path":"Proof.lean","file":"theorem foo : True := sorry\n","decl":"foo","formalize":true}
{"id":"new-corpus-row","corpus":"new-corpus","formalize":true,` + corpusFields + `}
`
	name := filepath.Join(t.TempDir(), "tasks.jsonl")
	if err := os.WriteFile(name, []byte(mixed), 0600); err != nil {
		t.Fatal(err)
	}
	rows, err := readTasks(name)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 || rows[0].ID != "np1123-legacy" || rows[0].Kind != formalizeKind ||
		rows[1].ID != "stx1123-legacy" || rows[1].Kind != formalizeKind {
		t.Fatalf("legacy corpus selection: %+v", rows)
	}
	if row := rows[2]; row.ID != "with-file" || row.Kind != "" || row.Path != "Proof.lean" || row.File != file || row.Decl != "foo" {
		t.Fatalf("plain proof row changed: %+v", row)
	}
	if row := rows[3]; row.ID != "new-corpus-row" || row.Kind != formalizeKind || row.Path == "" {
		t.Fatalf("new corpus row was not converted: %+v", row)
	}
	for _, tc := range []struct{ name, fields, want string }{
		{"missing flag", "", `invalid task path ""`},
		{"false flag", `,"formalize":false`, `invalid task path ""`},
		{"string flag", `,"formalize":"true"`, `invalid task path ""`},
		{"explicit kind", `,"kind":"proof","formalize":true`, `invalid task path ""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"id":"other-corpus",` + corpusFields + tc.fields + `}`
			if err := os.WriteFile(name, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := readTasks(name); err == nil || err.Error() != tc.want {
				t.Fatalf("load error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestReadTasksFormalizeNumericID(t *testing.T) {
	const id = "2611.09695v1"
	const input = `{"id":"` + id + `","corpus":"arxiv","formalize":true,"statement":"A cited statement.","citation":{"source":"arXiv","url":"https://arxiv.org/abs/` + id + `","license":"CC0"}}`
	file := filepath.Join(t.TempDir(), "tasks.jsonl")
	if err := os.WriteFile(file, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	rows, err := readTasks(file)
	if err != nil || len(rows) != 1 {
		t.Fatalf("read corpus: %v (%d rows)", err, len(rows))
	}
	row := rows[0]
	if row.ID != id || row.Kind != formalizeKind || row.Path != "Formalize/"+row.Decl+".lean" {
		t.Fatalf("unexpected task: %+v", row)
	}
	checked, _, err := row.validateEdit(formalizeEdit(row, canaryType))
	if err != nil {
		t.Fatal(err)
	}
	node := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), secret: "fixture-secret",
		run: scriptLean(t, map[string][]string{"Candidate": nil, "Statement": {row.Decl}, "Triviality": {"sorryAx"}, "Mathlib": {"sorryAx"}})}
	body, err := json.Marshal(checkRequest{Decl: row.Decl, Text: checked, Kind: row.Kind})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/check", bytes.NewReader(body))
	request.Header.Set("X-AgentOS-Secret", node.secret)
	response := httptest.NewRecorder()
	node.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("check status %d: %s", response.Code, response.Body)
	}
	var result checkResult
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || !result.Accepted {
		t.Fatalf("check result: %+v, %v", result, err)
	}
	feed, err := row.exportRows(checked)
	if err != nil || len(feed) != 1 || feed[0].ID != id+".proof" || feed[0].Decl != row.Decl {
		t.Fatalf("export: %+v %v", feed, err)
	}
}

var testRowMarker = regexp.MustCompile(`"(agentos-row-[a-f0-9]+)-begin"`)
var testAxiomDecl = regexp.MustCompile(`(?m)^set_option pp.fullNames true in #print axioms ([^\s]+)$`)

func scriptLean(t *testing.T, answers map[string][]string) leanRunner {
	t.Helper()
	return func(ctx context.Context, _, file string) (string, string, int, error) {
		t.Helper()
		text, err := os.ReadFile(file)
		if err != nil {
			return "", "", -1, err
		}
		name := strings.TrimSuffix(filepath.Base(file), ".lean")
		values, ok := answers[name]
		if !ok {
			t.Errorf("unexpected Lean invocation: %s", name)
			return "", "", -1, fmt.Errorf("unexpected invocation")
		}
		if name == "Candidate" {
			if len(values) == 0 {
				return "", "", 0, nil
			}
			return strings.Join(values, "\n"), "", 1, nil
		}
		decls := testAxiomDecl.FindAllStringSubmatch(string(text), -1)
		marker := testRowMarker.FindStringSubmatch(string(text))[1]
		if len(decls) != len(values) {
			t.Errorf("%s: declarations %v, want %v", name, decls, values)
			return "", "", -1, fmt.Errorf("mismatched axiom declarations")
		}
		var out strings.Builder
		fmt.Fprintln(&out, marker+"-begin")
		for i, v := range values {
			if v == "" {
				fmt.Fprintf(&out, "'%s' does not depend on any axioms\n", decls[i][1])
			} else {
				fmt.Fprintf(&out, "'%s' depends on axioms: [%s]\n", decls[i][1], v)
			}
		}
		fmt.Fprintln(&out, marker+"-end")
		if name == "Mathlib" {
			fmt.Fprintf(&out, "%s lemma: Nat.add_comm\n", marker)
		}
		return out.String(), "", 0, nil
	}
}

func TestRowNodeGuards(t *testing.T) {
	dec := oneRow(t, "decompose")
	form := oneRow(t, "formalize-proofwiki")
	proof := decomposeEdit(dec)
	proposition := formalizeEdit(form, canaryType)
	for _, tc := range []struct {
		name, want, lemma string
		req               checkRequest
		responses         map[string][]string
	}{
		{"helpers", "accepted", "", checkRequest{Text: proof, Decl: dec.Decl, Kind: dec.Kind}, map[string][]string{
			"Candidate": nil, "Dependencies": {"left_sum_bound", "right_sum_bound", "left_sum_bound, right_sum_bound, _root_.Classical.choice"},
		}},
		{"unused helper", "error", "", checkRequest{Text: proof, Decl: dec.Decl, Kind: dec.Kind}, map[string][]string{
			"Candidate": nil, "Dependencies": {"left_sum_bound", "right_sum_bound", "left_sum_bound"},
		}},
		{"failed helper elaboration", "error", "", checkRequest{Text: proof, Decl: dec.Decl, Kind: dec.Kind}, map[string][]string{
			"Candidate": {"Candidate.lean:5:6: error: unknown identifier"},
		}},
		{"unexpected synthetic sorry", "axioms", "", checkRequest{Text: proof, Decl: dec.Decl, Kind: dec.Kind}, map[string][]string{
			"Candidate": nil, "Dependencies": {"left_sum_bound", "right_sum_bound", "left_sum_bound, sorryAx"},
		}},
		{"dependent helper type", "axioms", "", checkRequest{Text: proof, Decl: dec.Decl, Kind: dec.Kind}, map[string][]string{
			"Candidate": nil, "Dependencies": {"left_sum_bound", "right_sum_bound, left_sum_bound", "left_sum_bound, right_sum_bound"},
		}},
		{"trivial", "trivial", "", checkRequest{Text: proposition, Decl: form.Decl, Kind: form.Kind}, map[string][]string{
			"Candidate": nil, "Statement": {form.Decl}, "Triviality": {""},
		}},
		{"existing", "already_in_mathlib", "Nat.add_comm", checkRequest{Text: proposition, Decl: form.Decl, Kind: form.Kind}, map[string][]string{
			"Candidate": nil, "Statement": {form.Decl}, "Triviality": {"sorryAx"}, "Mathlib": {""},
		}},
		{"partial search result", "accepted", "", checkRequest{Text: proposition, Decl: form.Decl, Kind: form.Kind}, map[string][]string{
			"Candidate": nil, "Statement": {form.Decl}, "Triviality": {"sorryAx"}, "Mathlib": {"sorryAx"},
		}},
		{"axiom in type", "axioms", "", checkRequest{Text: proposition, Decl: form.Decl, Kind: form.Kind}, map[string][]string{
			"Candidate": nil, "Statement": {form.Decl + ", sorryAx"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), run: scriptLean(t, tc.responses)}
			got, err := node.check(context.Background(), tc.req)
			if err != nil || got.Outcome != tc.want || got.Lemma != tc.lemma || got.Accepted != (tc.want == "accepted") {
				t.Fatalf("check: %+v %v", got, err)
			}
		})
	}
}

func TestFormalizeFidelityGate(t *testing.T) {
	row := oneRow(t, "formalize-proofwiki")
	node := scriptLean(t, map[string][]string{"Candidate": nil, "Statement": {row.Decl}, "Triviality": {"sorryAx"}, "Mathlib": {"sorryAx"}})
	for _, verdict := range []string{"match", "mismatch", "unsure", "malformed"} {
		t.Run(verdict, func(t *testing.T) {
			rows := exerciseRows(t, t.TempDir(), []task{row}, node, verdict)
			if (len(rows) != 0) != (verdict == "match") {
				t.Fatalf("feed with verdict %s: %v", verdict, rows)
			}
			if verdict == "match" {
				var citation bytes.Buffer
				if err := json.Compact(&citation, row.SourceCitation); err != nil {
					t.Fatal(err)
				}
				if len(rows) != 1 || rows[0].ID != row.ID+".proof" || rows[0].Tier != row.Tier ||
					!bytes.Equal(rows[0].SourceCitation, citation.Bytes()) {
					t.Fatalf("exported proof lost its receipt: %+v", rows)
				}
			}
		})
	}
}

func exerciseRows(t *testing.T, dir string, tasks []task, runner leanRunner, verdict string) []task {
	t.Helper()
	node := &leanNode{work: filepath.Join(dir, "node"), slots: make(chan struct{}, 1), run: runner, secret: newRunID()}
	out := filepath.Join(dir, "out")
	image := filepath.Join(dir, "image.tar.gz")
	source := filepath.Join(dir, "source")
	if err := os.Mkdir(source, 0755); err != nil {
		t.Fatal(err)
	}
	if err := buildImage(image, []string{"tauceti=" + source}); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, "tasks.jsonl")
	data, err := encodeFeed(tasks)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
	var rules []fakeRule
	formalize := false
	for _, row := range tasks {
		newFile := decomposeEdit(row)
		if row.Kind == formalizeKind {
			formalize = true
			newFile = formalizeEdit(row, canaryType)
		}
		edit, _ := json.Marshal(map[string]string{"path": row.Path, "old_string": row.File, "new_string": newFile})
		rules = append(rules, fakeRule{TaskID: row.ID, Turn: 1, Tool: "edit_file", Arguments: edit},
			fakeRule{TaskID: row.ID, Turn: 2, Tool: "lean_check", Arguments: json.RawMessage(`{}`)},
			fakeRule{TaskID: row.ID, Turn: 3, Tool: "finish", Arguments: json.RawMessage(`{"status":"proved","summary":"Checked"}`)})
	}
	fidelity := `{"back_translation":"For each natural number n, the sum of the natural numbers from one through n equals n times (n + 1) divided by two.","verdict":"` + verdict + `"}`
	if verdict == "malformed" {
		fidelity = "match"
	}
	rules = append(rules, fakeRule{Text: fidelity})
	fakeModel := newFakeAPI(rules, fakeChaos{})
	judgeCalls := 0
	model := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		var raw json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Error(err)
		}
		_ = json.Unmarshal(raw, &body)
		if body.Model == defaultFidelityModel {
			judgeCalls++
			if !strings.Contains(string(raw), "Closed Form for Triangular Numbers") {
				t.Error("fidelity model did not receive the citation")
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		fakeModel.ServeHTTP(w, r)
	})
	nodeRequests := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-AgentOS-Secret", node.secret)
		node.ServeHTTP(w, r)
	})
	opts := runOptions{tasks: name, image: image, out: out, lanes: 1, attempts: 1, maxTokens: 2048, maxTurns: 3,
		model: "mock-worker", baseURL: "http://model", leanURL: "http://node", budget: 10,
		modelHTTP: &http.Client{Transport: testTransport{model}}, nodeHTTP: &http.Client{Transport: testTransport{nodeRequests}}}
	opts.keyFile = filepath.Join(dir, "fake-model.key")
	if err := os.WriteFile(opts.keyFile, []byte("fake-model-key"), 0600); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("AGENTOS_CANARY_LEAN") != "" {
		server := httptest.NewServer(node)
		defer server.Close()
		opts.leanURL, opts.nodeHTTP = server.URL, server.Client()
		opts.nodeSecretFile = filepath.Join(dir, "node.secret")
		if err := os.WriteFile(opts.nodeSecretFile, []byte(node.secret), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := runCommand(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if formalize && judgeCalls != 1 {
		journal, _ := os.ReadFile(filepath.Join(out, "journal.jsonl"))
		t.Fatalf("fidelity calls: %d\n%s", judgeCalls, journal)
	}
	var all []task
	for _, row := range tasks {
		name := feedPath(out, row.ID)
		if _, err := os.Stat(name); os.IsNotExist(err) {
			continue
		}
		got, err := readTasks(name)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, got...)
	}
	if _, err := os.Stat(filepath.Join(out, "packets")); !os.IsNotExist(err) {
		t.Fatal("row generation produced a solved packet")
	}
	return all
}

func TestRowKindsCanary(t *testing.T) {
	realLean := canaryLeanRunner(t)
	dec := oneRow(t, "decompose")
	form := oneRow(t, "formalize-proofwiki")
	form.File = strings.Replace(form.File, "import Mathlib\n",
		"import Mathlib.Order.Interval.Finset.Nat\nimport Mathlib.Algebra.BigOperators.Group.Finset.Basic\n", 1)
	rows := exerciseRows(t, t.TempDir(), []task{dec, form}, realLean, "match")
	if len(rows) != 3 {
		t.Fatalf("wanted three exported rows, got %d", len(rows))
	}
	for _, row := range rows {
		encoded, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("EXPORTED %s", encoded)
	}
	n := &leanNode{work: t.TempDir(), slots: make(chan struct{}, 1), run: realLean}
	guardRow := oneRow(t, "formalize-proofwiki")
	guardRow.File = strings.Replace(guardRow.File, "import Mathlib\n", "import Mathlib.Data.Nat.Basic\n", 1)
	for _, tc := range []struct{ proposition, outcome, lemma string }{
		{"True", "trivial", ""},
		{"∀ a b : ℕ, a + b = b + a", "already_in_mathlib", "Nat.add_comm"},
	} {
		res, err := n.check(context.Background(), checkRequest{Text: formalizeEdit(guardRow, tc.proposition), Decl: guardRow.Decl, Kind: formalizeKind})
		if err != nil || res.Accepted || res.Outcome != tc.outcome || res.Lemma != tc.lemma {
			t.Fatalf("real guard for %s: %+v %v", tc.proposition, res, err)
		}
		t.Logf("GUARD %s %s %s", tc.proposition, res.Outcome, res.Lemma)
	}
}
