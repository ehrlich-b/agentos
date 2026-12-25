package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

var validTaskID = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func (t task) profileName() string {
	if t.isRead() {
		return "prompt"
	}
	return "lean_proof"
}

type inlineOmission struct {
	Path  string `json:"path"`
	Start int    `json:"start_byte"`
	End   int    `json:"end_byte"`
}

func (t task) specReadMessage(w *World, limit int, truncate bool) (string, []inlineOmission, error) {
	var b strings.Builder
	b.WriteString(t.Prompt)
	var omissions []inlineOmission
	for _, file := range t.Inline {
		text, ok := w.files[path.Join("/work", file)]
		if !ok {
			return "", nil, fmt.Errorf("inline file %q is absent from the world image", file)
		}
		n := min(limit, len(text))
		if n < len(text) {
			if !truncate {
				return "", nil, fmt.Errorf("inline files exceed inline_max_bytes at %q", file)
			}
			for n > 0 && !utf8.RuneStart(text[n]) {
				n--
			}
			omissions = append(omissions, inlineOmission{file, n, len(text)})
		}
		fmt.Fprintf(&b, "\n\n=== FILE %s ===\n%s", file, text[:n])
		if n < len(text) {
			fmt.Fprintf(&b, "\n[Omitted bytes %d through %d of %s (end exclusive).]", n, len(text), file)
		}
		limit -= n
		if n < len(text) {
			limit = 0
		}
	}
	raw, err := json.Marshal(struct {
		ID     string          `json:"id"`
		Kind   string          `json:"kind"`
		Schema json.RawMessage `json:"schema,omitempty"`
		Params json.RawMessage `json:"params,omitempty"`
	}{t.sourceID(), "read", t.Schema, t.Params})
	if err != nil {
		return "", nil, err
	}
	b.WriteString(readTaskMarker)
	b.Write(raw)
	return b.String(), omissions, nil
}

func (s *specRun) verifiers(t task) []verifierSpec {
	if len(s.spec.Verifiers) > 0 {
		// In a mixed run, the schema and Lean checks target their respective
		// candidate types while shared reviewers apply to both.
		var applicable []verifierSpec
		for _, v := range s.spec.Verifiers {
			if v.Type == "schema" && !t.isRead() || v.Type == "lean" && t.isRead() {
				continue
			}
			applicable = append(applicable, v)
		}
		return applicable
	}
	if t.isRead() && len(t.Schema) != 0 {
		return []verifierSpec{{Name: "schema", Type: "schema", When: "inline", OnReject: "feedback"}}
	}
	return nil
}

const specPromptTemplate = "You are a reading and analysis agent in an AgentOS virtual world mounted under /work. Use bash to inspect the world when needed. Call submit with a JSON answer to the task. Correct your submission if verification returns feedback."

var specSubmit = toolSpec("submit", "Submit the answer as JSON", map[string]any{"answer": map[string]any{"description": "The JSON answer"}}, []string{"answer"}, false)

func toolName(tool any) string {
	return tool.(map[string]any)["function"].(map[string]any)["name"].(string)
}

func (s *specRun) assemble(t task, o runOptions) (string, []any, string, int, int) {
	profileName := t.profileName()
	profile := s.spec.Profiles[profileName]
	prompt, tools := systemPrompt, toolSpecs
	var user string
	if t.isRead() {
		prompt = specPromptTemplate
		tools = []any{toolSpecs[0], specSubmit}
		user = t.specUser
	} else if t.generatesRows() {
		t.Profile = ""
		prompt, user = t.rowPrompt()
	} else {
		proofTask := t
		proofTask.Profile, proofTask.Params = "", nil
		proofTask.ID = t.sourceID()
		user = proofTask.proofUserMessage(o.contextEconomy.FrontLoadContext)

		if o.searchTool || slices.Contains(profile.Tools, "lean_search") {
			prompt += " For lemma search, place exact? or apply? at a goal in the assigned proof and call lean_search. It returns Lean suggestions in the file's current context; continue editing and use lean_check for acceptance."
			tools = append(slices.Clone(tools), toolSpec("lean_search", "Run exact? or apply? in the assigned proof and return Lean diagnostics; does not accept the proof", map[string]any{"path": map[string]any{"type": "string"}}, nil))
		}
		if o.checkMode != "lean" {
			prompt = strings.ReplaceAll(prompt, "and lean_check accepts", "")
			prompt = strings.ReplaceAll(prompt, "Use edit_file and lean_check on the assigned file", "Use edit_file on the assigned file")
			prompt = strings.ReplaceAll(prompt, "When the proof is ready  ,", "When the proof is ready,")
			tools = slices.DeleteFunc(slices.Clone(tools), func(tool any) bool { return toolName(tool) == "lean_check" })
		}
	}
	if profile.Tools != nil {
		var selected []any
		for _, name := range profile.Tools {
			actual := name
			if name == "submit" && !t.isRead() {
				actual = "finish"
			}
			if name == "submit_answer" && t.isRead() {
				selected = append(selected, readTools[1])
				continue
			}
			for _, tool := range tools {
				if toolName(tool) == actual {
					selected = append(selected, tool)
					break
				}
			}
		}
		tools = selected
	}
	if template := s.profilePrompts[profileName]; template != "" {
		prompt = template
	}
	if !t.isRead() && !t.generatesRows() && o.checkMode == "lean" && o.golf {
		prompt += " After a successful check, make a short proof-golf pass; check any edited proof again before finish."
	}
	if s.preamble != "" {
		prompt += "\n\n" + s.preamble
	}
	for _, verifier := range t.verifiers {
		if schema := s.schemaText[verifier.Name]; schema != "" {
			prompt += "\n\nAnswer schema (" + verifier.Name + "):\n" + schema
		}
	}
	turns, tokens := o.maxTurns, o.maxTokens
	if profile.MaxTurns > 0 {
		turns = profile.MaxTurns
	}
	if profile.MaxTokens > 0 {
		tokens = profile.MaxTokens
	}
	if s.spec.Tasks.MaxTurns > 0 {
		turns = s.spec.Tasks.MaxTurns
	}
	if t.MaxTurns > 0 {
		turns = t.MaxTurns
	}
	return prompt, tools, user, turns, tokens
}

func allowedProfileTool(tools []any, name string) bool {
	for _, t := range tools {
		actual := toolName(t)
		if actual == name || oneOf(actual, "submit", "submit_answer") && oneOf(name, "submit", "submit_answer") || actual == "finish" && name == "submit" {
			return true
		}
	}
	return false
}

type stageVerdict struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Authority string `json:"authority"`
	Status    string `json:"status"`
}

type verification struct {
	Verdicts []stageVerdict `json:"verdicts,omitempty"`
	Reject   string         `json:"-"`
	Feedback string         `json:"-"`
}

func (v verification) kind() string {
	kind := "unverified"
	for _, verdict := range v.Verdicts {
		if verdict.Status != "passed" {
			continue
		}
		switch verdict.Kind {
		case "kernel_checked":
			return verdict.Kind
		case "model_reviewed":
			if kind == "unverified" {
				kind = verdict.Kind
			}
		case "schema_valid":
			kind = verdict.Kind
		}
	}
	return kind
}

func sampled(seed, task string, rate float64) bool {
	hash := sha256.Sum256([]byte(seed + "\x00" + task))
	fraction := float64(binary.BigEndian.Uint64(hash[:8])>>11) / (1 << 53)
	return fraction < rate
}

func (s *specRun) seed() string {
	if s.spec.Policy != nil && s.spec.Policy.Seed != "" {
		return s.spec.Policy.Seed
	}
	return s.spec.Name
}

func (r *runState) verifySubmission(ctx context.Context, fs *FS, t task, candidate string, lean func() (bool, string), lane, attempt, turn int, u *Usage, cost *float64) verification {
	var result verification
	for _, stage := range t.verifiers {
		if stage.OnReject == "" {
			stage.OnReject = "feedback"
		}
		authority := stage.Authority
		if authority == "" {
			authority = "gate"
		}
		v := stageVerdict{Name: stage.Name, Authority: authority, Status: "passed"}
		switch stage.Type {
		case "schema":
			v.Kind = "schema_valid"
		case "lean":
			v.Kind = "kernel_checked"
		case "review":
			v.Kind = "model_reviewed"
		case "none":
			v.Kind = "unverified"
		}
		if stage.Sample != nil && !sampled(r.opts.specRun.seed(), t.sourceID(), *stage.Sample) {
			v.Status = "skipped"
			result.Verdicts = append(result.Verdicts, v)
			continue
		}
		feedback := ""
		switch stage.Type {
		case "schema":
			schema := t.readSchema
			if configured := r.opts.specRun.schemas[stage.Name]; configured != nil {
				schema = configured
			}
			value, err := decodeReadJSON([]byte(candidate))
			if err != nil {
				feedback = err.Error()
			} else {
				var problems []string
				schema.validate(canonicalReadValue(value), "$", &problems)
				if len(problems) > 0 {
					feedback = "answer failed schema validation:\n" + strings.Join(problems, "\n")
				}
			}
		case "lean":
			if ok, message := lean(); !ok {
				if ctx.Err() != nil {
					return result
				}
				feedback = message
			}
		case "review":
			reviewCtx := newRequestChain(ctx)
			for _, b := range r.backends {
				if b.name == stage.Backend {
					reviewCtx = context.WithValue(reviewCtx, backendContextKey{}, b)
					break
				}
			}
			message, verdict, err := r.review(reviewCtx, fs, t, candidate, lane, attempt, turn, u, cost)
			if err != nil {
				feedback = err.Error()
			} else if verdict != "likely-ok" {
				feedback = message
			}
		}
		if feedback != "" {
			v.Status = "rejected"
			if stage.OnReject == "flag" {
				v.Status = "flagged"
			} else {
				result.Reject, result.Feedback = stage.OnReject, feedback
			}
		}
		result.Verdicts = append(result.Verdicts, v)
		r.logAttempt(ctx, map[string]any{"event": "verifier", "task": t.ID, "attempt": attempt, "turn": turn, "verdict": v, "on_reject": stage.OnReject})
		if result.Reject != "" {
			break
		}
	}
	return result
}

func (r *runState) acceptProvisional(t task, attempt, turn int, file, region, summary string, verified verification) string {
	if err := r.writeUnchecked(t, attempt, turn, file, region, summary); err != nil {
		r.log(map[string]any{"event": "error", "task": t.ID, "error": err.Error()})
		return "error"
	}
	data, _ := json.MarshalIndent(verified, "", "  ")
	if err := writeAtomic(path.Join(r.opts.out, "unchecked", t.ID, digest(file), "verifiers.json"), append(data, '\n')); err != nil {
		r.log(map[string]any{"event": "error", "task": t.ID, "error": err.Error()})
		return "error"
	}
	r.mu.Lock()
	r.accepted[t.ID] = true
	r.mu.Unlock()
	return "accepted"
}

func completeProofPacket(out, id string, tasks ...task) bool {
	dir := path.Join(out, "packets", id)
	meta, err := os.ReadFile(path.Join(dir, "meta.json"))
	var packetMeta struct {
		Verdict string `json:"verdict"`
	}
	if err != nil || json.Unmarshal(meta, &packetMeta) != nil || packetMeta.Verdict != "kernel_checked" {
		return false
	}
	raw, err := os.ReadFile(path.Join(dir, "check.json"))
	var check checkResult
	if err != nil || json.Unmarshal(raw, &check) != nil || !check.Accepted {
		return false
	}
	decl, err := os.ReadFile(path.Join(dir, "decl.lean"))
	if err != nil || len(decl) == 0 {
		return false
	}
	file, err := os.ReadFile(path.Join(dir, "file.lean"))
	if err != nil || len(file) == 0 {
		return false
	}
	if len(tasks) == 0 {
		return true
	}
	t := tasks[0]
	a, b, err := proofRegion(t.File, t.Decl)
	if err != nil || string(file) != t.File[:a]+string(decl)+t.File[b:] {
		return false
	}
	text, region, err := validateProof(t.File, string(file), t.Decl)
	if err != nil || region != string(decl) {
		return false
	}
	return check.SHA == digest(text+"\x00"+t.Decl)
}

func (t task) sourceID() string {
	if t.duplicateOf != "" {
		return t.duplicateOf
	}
	return t.ID
}
