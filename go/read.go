package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

const defaultInlineMax = 400000
const readSystemPrompt = "You are a reading and analysis agent in an AgentOS virtual world. The image is mounted under /work. Use bash to inspect the image when needed. Follow the user's task and call submit_answer with a JSON value that matches the supplied schema. If the tool returns validation errors, correct the answer and submit it again."
const readTaskMarker = "\n\nAgentOS task metadata: "

var readTools = []any{
	toolSpecs[0],
	toolSpec("submit_answer", "Submit the answer as a JSON value matching the task schema", map[string]any{"answer": map[string]any{"description": "The JSON answer"}}, []string{"answer"}, false),
}

func (t task) isRead() bool { return t.Kind == "read" || t.Profile == "prompt" }

func (t *task) validateRead() error {
	if strings.TrimSpace(t.Prompt) == "" {
		return fmt.Errorf("read task requires a prompt")
	}
	if t.MaxTurns < 0 {
		return fmt.Errorf("max_turns must be positive when set")
	}
	for _, name := range t.Inline {
		cleaned := path.Clean(name)
		if name == "" || path.IsAbs(name) || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.ContainsAny(name, "\x00\r\n") {
			return fmt.Errorf("invalid inline image path %q", name)
		}
	}
	if t.Profile == "prompt" && len(t.Schema) == 0 {
		return nil
	}
	schema, err := parseReadSchema(t.Schema)
	if err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	t.readSchema = schema
	return nil
}

func (t task) readMessage(w *World, limit int) (string, error) {
	var b strings.Builder
	b.WriteString(t.Prompt)
	truncated := false
	for _, name := range t.Inline {
		text, ok := w.files[path.Join("/work", name)]
		if !ok {
			return "", fmt.Errorf("inline file %q is absent from the world image", name)
		}
		if truncated {
			continue
		}
		if limit == 0 && len(text) > 0 {
			truncated = true
			continue
		}
		fmt.Fprintf(&b, "\n\n=== FILE %s ===\n", name)
		if len(text) > limit {
			n := limit
			for n > 0 && !utf8.RuneStart(text[n]) {
				n--
			}
			b.WriteString(text[:n])
			truncated = true
			continue
		}
		b.WriteString(text)
		limit -= len(text)
	}
	if truncated {
		b.WriteString("\n\n[Inline files truncated at the configured byte limit. Use bash to read the remaining text.]")
	}
	metadata, err := json.Marshal(struct {
		ID     string          `json:"id"`
		Kind   string          `json:"kind"`
		Schema json.RawMessage `json:"schema"`
	}{t.ID, "read", t.Schema})
	if err != nil {
		return "", err
	}
	b.WriteString(readTaskMarker)
	b.Write(metadata)
	return b.String(), nil
}

func runTaskMode(o *runOptions, tasks []task) error {
	hasProof := false
	for _, t := range tasks {
		hasProof = hasProof || !t.isRead()
	}
	if o.checkMode == "" {
		o.checkMode = "schema"
		if hasProof || o.tasksFollow && (o.nodeSecretFile != "" || o.nodeHTTP != nil) {
			o.checkMode = "lean"
		}
	}
	switch o.checkMode {
	case "schema":
		if hasProof {
			return fmt.Errorf("--check-mode schema requires all tasks to be kind read")
		}
	case "lean", "review":
	default:
		return fmt.Errorf("invalid --check-mode")
	}
	if o.checkMode != "lean" {
		for _, t := range tasks {
			if t.generatesRows() {
				return fmt.Errorf("%s tasks require Lean checking", t.Kind)
			}
		}
	}
	if o.checkMode != "lean" && (o.searchTool || o.ssh != "") {
		return fmt.Errorf("%s mode cannot use --search-tool or --lean-ssh", o.checkMode)
	}
	return nil
}

type readAnswer struct {
	ID               string          `json:"id"`
	Backend          string          `json:"backend,omitempty"`
	Provider         string          `json:"provider"`
	Model            string          `json:"model"`
	Answer           json.RawMessage `json:"answer"`
	Turns            int             `json:"turns"`
	Usage            Usage           `json:"usage"`
	USD              float64         `json:"usd"`
	APIEquivalentUSD float64         `json:"api_equivalent_usd"`
	Verdict          string          `json:"verdict,omitempty"`
	Verifiers        []stageVerdict  `json:"verifiers,omitempty"`
}

func readAnswers(dir string, repair bool) (map[string]readAnswer, error) {
	return readAnswersFile(dir, "answers.jsonl", repair)
}

func readAnswersFile(dir, name string, repair bool) (map[string]readAnswer, error) {
	rows := map[string]readAnswer{}
	mode := os.O_RDONLY
	if repair {
		mode = os.O_RDWR
	}
	f, err := os.OpenFile(filepath.Join(dir, name), mode, 0)
	if errors.Is(err, os.ErrNotExist) {
		return rows, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	reader := bufio.NewReader(f)
	var offset int64
	for {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			if repair && len(line) > 0 {
				return rows, f.Truncate(offset)
			}
			return rows, nil
		}
		if err != nil {
			return nil, err
		}
		var row readAnswer
		if err := json.Unmarshal(line, &row); err != nil || row.ID == "" || row.Answer == nil || rows[row.ID].ID != "" {
			return nil, fmt.Errorf("invalid or duplicate answer in answers.jsonl at byte %d", offset)
		}
		rows[row.ID] = row
		offset += int64(len(line))
	}
}

func (r *runState) openAnswers(name string) error {
	mode := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if r.opts.resume == "" {
		mode |= os.O_EXCL
	}
	f, err := os.OpenFile(filepath.Join(r.opts.out, name), mode, 0600)
	if err != nil {
		return fmt.Errorf("open answers: %w", err)
	}
	r.answers = f
	return nil
}

func (r *runState) acceptRead(row readAnswer) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.accepted[row.ID] {
		return "canceled_sibling_won", nil
	}
	record, err := json.Marshal(row)
	if err != nil {
		return "error", err
	}
	offset, err := r.answers.Seek(0, io.SeekEnd)
	if err != nil {
		return "error", err
	}
	if _, err = r.answers.Write(append(record, '\n')); err == nil {
		err = r.answers.Sync()
	}
	if err != nil {
		return "error", errors.Join(err, r.answers.Truncate(offset))
	}
	r.accepted[row.ID] = true
	return "accepted", nil
}

func reportCanary(w io.Writer, tasks []task, accepted map[string]bool, results map[string][]attemptStats, spent float64) map[string]any {
	turns := make([]int, len(tasks))
	yield := newYieldMonitor(runOptions{})
	for i, t := range tasks {
		acceptedTask := accepted[t.ID]
		outcome := "not_started"
		for _, attempt := range results[t.ID] {
			outcome = attempt.Outcome
			turns[i] += attempt.Turns
		}
		yield.record(acceptedTask, outcome, 0)
	}
	snapshot := yield.snapshot(spent)
	sort.Ints(turns)
	n := len(turns)
	median := (float64(turns[n/2]) + float64(turns[(n-1)/2])) / 2
	perTask, rate := spent/float64(n), snapshot.AcceptRate
	fmt.Fprintf(w, "Canary %d tasks: $%.6f/task, %d/%d accepted (%.1f%%), median turns %.1f\n", n, perTask, snapshot.Accepted, n, rate*100, median)
	return map[string]any{"event": "canary", "tasks": n, "accepted": snapshot.Accepted, "usd_per_task": perTask, "accept_rate": rate, "median_turns": median}
}
