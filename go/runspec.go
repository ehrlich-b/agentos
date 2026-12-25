package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type RunSpec struct {
	Version        int                    `json:"version"`
	Name           string                 `json:"name"`
	World          worldSpec              `json:"world"`
	Project        *projectSpec           `json:"project,omitempty"`
	Tasks          tasksSpec              `json:"tasks"`
	Context        *contextOptions        `json:"context,omitempty"`
	Prompt         *promptSpec            `json:"prompt,omitempty"`
	Profiles       map[string]profileSpec `json:"profiles,omitempty"`
	Verifiers      []verifierSpec         `json:"verifiers,omitempty"`
	Backends       []backendSpec          `json:"backends"`
	Pool           poolSpec               `json:"pool"`
	Policy         *policySpec            `json:"policy,omitempty"`
	Sudo           *sudoSpec              `json:"sudo,omitempty"`
	Output         *outputSpec            `json:"output,omitempty"`
	CommandOptions map[string][]string    `json:"command_options,omitempty"`
	// Compatibility settings describe legacy invocations that predate profiles.
	Legacy *legacySpec `json:"legacy,omitempty"`
}

type worldSpec struct {
	Image  string `json:"image"`
	Access string `json:"access"`
	CWD    string `json:"cwd,omitempty"`
}
type tasksSpec struct {
	File          string `json:"file"`
	Profile       string `json:"profile"`
	Attempts      int    `json:"attempts"`
	MaxTurns      int    `json:"max_turns,omitempty"`
	ForkAfterTurn int    `json:"fork_after_turn,omitempty"`
}
type promptSpec struct {
	PreambleFile   string `json:"preamble_file,omitempty"`
	InlineMax      int    `json:"inline_max_bytes,omitempty"`
	InlineOverflow string `json:"inline_overflow,omitempty"`
}
type profileSpec struct {
	Prompt     string   `json:"prompt,omitempty"`
	PromptFile string   `json:"prompt_file,omitempty"`
	Tools      []string `json:"tools,omitempty"`
	MaxTurns   int      `json:"max_turns,omitempty"`
	MaxTokens  int      `json:"max_tokens,omitempty"`
}
type verifierSpec struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"`
	SchemaSource string   `json:"schema_source,omitempty"`
	SchemaFile   string   `json:"schema_file,omitempty"`
	URL          string   `json:"url,omitempty"`
	SecretFile   string   `json:"secret_file,omitempty"`
	Backend      string   `json:"backend,omitempty"`
	Sample       *float64 `json:"sample,omitempty"`
	When         string   `json:"when"`
	Authority    string   `json:"authority,omitempty"`
	OnReject     string   `json:"on_reject"`
}
type authSpec struct {
	Type string `json:"type"`
	Path string `json:"path,omitempty"`
}
type backendSpec struct {
	Name                string                     `json:"name"`
	Provider            string                     `json:"provider"`
	BaseURL             string                     `json:"base_url,omitempty"`
	Model               string                     `json:"model,omitempty"`
	Tier                string                     `json:"tier,omitempty"`
	Effort              string                     `json:"effort,omitempty"`
	Transport           string                     `json:"transport,omitempty"`
	Auth                authSpec                   `json:"auth"`
	Headers             map[string]json.RawMessage `json:"headers,omitempty"`
	Billing             string                     `json:"billing"`
	Price               json.RawMessage            `json:"price,omitempty"`
	Budget              *float64                   `json:"budget_usd,omitempty"`
	USDPerHour          float64                    `json:"usd_per_hour,omitempty"`
	Priority            int                        `json:"priority,omitempty"`
	Weight              *float64                   `json:"weight,omitempty"`
	MaxSessions         int                        `json:"max_sessions"`
	MaxInflight         int                        `json:"max_inflight"`
	ReserveOutputTokens int                        `json:"reserve_output_tokens,omitempty"`
	ContextTokens       int                        `json:"context_tokens,omitempty"`
	DPRank              *int                       `json:"dp_rank,omitempty"`
	Timeouts            *timeoutsSpec              `json:"timeouts,omitempty"`
	Admit               *admitSpec                 `json:"admit,omitempty"`
	ExtraBody           map[string]json.RawMessage `json:"extra_body,omitempty"`
}
type timeoutsSpec struct {
	FirstToken string `json:"first_token,omitempty"`
	Followup   string `json:"followup,omitempty"`
	StreamIdle string `json:"stream_idle,omitempty"`
	Attempt    string `json:"attempt,omitempty"`
	Stall      string `json:"stall,omitempty"`
	Lean       string `json:"lean,omitempty"`
	LongStart  bool   `json:"long_start,omitempty"`
}
type admitSpec struct {
	Mode        string `json:"mode"`
	Target      int    `json:"target,omitempty"`
	Low         int    `json:"low,omitempty"`
	Interval    string `json:"interval,omitempty"`
	TokenBudget int64  `json:"token_budget,omitempty"`
}
type poolSpec struct {
	Affinity     string `json:"affinity"`
	Failover     int    `json:"failover_after_errors,omitempty"`
	ColdRestarts *int   `json:"max_cold_restarts,omitempty"`
	TailDrain    int    `json:"tail_drain_tasks,omitempty"`
	Lanes        int    `json:"lanes,omitempty"`
}
type policySpec struct {
	Seed      string             `json:"run_seed,omitempty"`
	Canary    *canarySpec        `json:"canary,omitempty"`
	Yield     *yieldSpec         `json:"yield_guard,omitempty"`
	Rejection *rejectionSpec     `json:"rejection,omitempty"`
	Duplicate *duplicateSpec     `json:"duplicate,omitempty"`
	Budgets   map[string]float64 `json:"budgets_usd,omitempty"`
	Watchdogs *timeoutsSpec      `json:"watchdogs,omitempty"`
}
type canarySpec struct {
	TasksPerBackend int      `json:"tasks_per_backend"`
	MinAcceptRate   float64  `json:"min_accept_rate"`
	MaxUSDPerAccept *float64 `json:"max_usd_per_accept,omitempty"`
}
type yieldSpec struct {
	Scope           string   `json:"scope"`
	Window          int      `json:"window"`
	MinAcceptRate   float64  `json:"min_accept_rate"`
	MaxUSDPerAccept *float64 `json:"max_usd_per_accept,omitempty"`
}
type rejectionSpec struct {
	Warn int `json:"warn"`
	Stop int `json:"stop"`
}
type duplicateSpec struct {
	Rate float64 `json:"rate"`
}
type outputSpec struct {
	Exports []exportSpec `json:"exports"`
}
type exportSpec struct {
	Format string `json:"format"`
	Path   string `json:"path"`
}
type legacySpec struct {
	Mode  string            `json:"mode,omitempty"`
	Flags map[string]string `json:"flags,omitempty"`
}

func strictJSON(raw []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("expected one JSON value")
	}
	return nil
}

func loadRunSpec(name string, overrides []string) (RunSpec, error) {
	raw, err := os.ReadFile(name)
	if err != nil {
		return RunSpec{}, err
	}
	// Reject unknown input even if an override would replace the containing object.
	var s RunSpec
	if err := strictJSON(raw, &s); err != nil {
		return s, fmt.Errorf("run spec: %w", err)
	}
	if len(overrides) > 0 {
		var doc map[string]any
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if err := d.Decode(&doc); err != nil {
			return s, err
		}
		for _, override := range overrides {
			if err := setSpecValue(doc, override); err != nil {
				return s, err
			}
		}
		raw, err = json.Marshal(doc)
		if err != nil {
			return s, err
		}
		s = RunSpec{}
		if err := strictJSON(raw, &s); err != nil {
			return s, fmt.Errorf("run spec: %w", err)
		}
	}
	if err := s.validate(); err != nil {
		return s, err
	}
	abs, err := filepath.Abs(name)
	if err != nil {
		return s, err
	}
	return s, s.resolvePaths(filepath.Dir(abs))
}

func setSpecValue(doc map[string]any, override string) error {
	key, value, ok := strings.Cut(override, "=")
	if !ok || key == "" {
		return fmt.Errorf("--set requires path=value")
	}
	dec := json.NewDecoder(strings.NewReader(value))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil || !json.Valid([]byte(value)) {
		v = value
	}
	parts := strings.Split(key, ".")
	var current any = doc
	for i, part := range parts {
		last := i == len(parts)-1
		switch node := current.(type) {
		case map[string]any:
			if part == "" {
				return fmt.Errorf("invalid override path %q", key)
			}
			if last {
				node[part] = v
				return nil
			}
			next, exists := node[part]
			if !exists {
				next = map[string]any{}
				node[part] = next
			}
			current = next
		case []any:
			index, err := strconv.Atoi(part)
			if err != nil {
				index = -1
				for j, item := range node {
					if fields, ok := item.(map[string]any); ok && fields["name"] == part {
						index = j
						break
					}
				}
			}
			if index < 0 || index >= len(node) {
				return fmt.Errorf("invalid override path %q", key)
			}
			if last {
				node[index] = v
				return nil
			}
			current = node[index]
		default:
			return fmt.Errorf("invalid override path %q", key)
		}
	}
	return fmt.Errorf("invalid override path %q", key)
}

func betweenZeroAndOne(v float64) bool { return v >= 0 && v <= 1 }

func (s RunSpec) validate() error {
	if s.Version != 1 || !validTaskID.MatchString(s.Name) {
		return fmt.Errorf("run spec requires version 1 and a valid name")
	}
	if _, err := compileCommandOptionLimits(s.CommandOptions); err != nil {
		return err
	}
	if s.World.Image == "" || (s.World.Access != "read_only" && s.World.Access != "overlay") {
		return fmt.Errorf("world requires image and access read_only or overlay")
	}
	if s.World.CWD != "" && !validAbsoluteWorldPath(s.World.CWD) {
		return fmt.Errorf("world.cwd must be a clean absolute virtual path")
	}
	if s.Sudo != nil {
		if err := s.Sudo.validate(); err != nil {
			return err
		}
	}
	if s.Project != nil {
		if err := s.Project.validate(); err != nil {
			return err
		}
	}
	if s.Tasks.File == "" || !validProfile(s.Tasks.Profile) || s.Tasks.Attempts < 1 || s.Tasks.MaxTurns < 0 {
		return fmt.Errorf("tasks requires file, prompt or lean_proof profile, and positive attempts and limits")
	}
	if s.Tasks.ForkAfterTurn < 0 {
		return fmt.Errorf("tasks.fork_after_turn must be nonnegative")
	}
	if s.Tasks.Profile == "lean_proof" && s.World.Access != "overlay" {
		return fmt.Errorf("lean_proof requires world access overlay")
	}
	if s.Prompt != nil && (s.Prompt.InlineMax < 0 || !oneOf(s.Prompt.InlineOverflow, "", "reject", "truncate_tail")) {
		return fmt.Errorf("invalid inline limit or overflow policy")
	}
	for name, p := range s.Profiles {
		if !validProfile(name) || p.Prompt != "" && p.PromptFile != "" || p.MaxTurns < 0 || p.MaxTokens < 0 {
			return fmt.Errorf("invalid profile override %q", name)
		}
		seen := map[string]bool{}
		for _, tool := range p.Tools {
			isProofTool := oneOf(tool, "edit_file", "lean_check", "lean_search", "finish")
			if seen[tool] || !(oneOf(tool, "bash", "submit") || name == "lean_proof" && isProofTool || name == "prompt" && tool == "submit_answer") {
				return fmt.Errorf("invalid tool %q for profile %q", tool, name)
			}
			seen[tool] = true
		}
		if p.Tools != nil && !seen["submit"] && !seen["finish"] && !seen["submit_answer"] {
			return fmt.Errorf("profile %q must enable a submit tool", name)
		}
	}
	if s.Pool.Affinity != "attempt" || s.Pool.Failover < 0 || s.Pool.ColdRestarts != nil && *s.Pool.ColdRestarts < 0 || s.Pool.TailDrain < 0 || s.Pool.Lanes < 0 {
		return fmt.Errorf("pool requires attempt affinity and nonnegative limits")
	}
	seen := map[string]bool{}
	for _, b := range s.Backends {
		if !validTaskID.MatchString(b.Name) || seen[b.Name] {
			return fmt.Errorf("invalid or duplicate backend %q", b.Name)
		}
		seen[b.Name] = true
		if err := b.validate(); err != nil {
			return fmt.Errorf("backend %s: %w", b.Name, err)
		}
	}
	if len(seen) == 0 {
		return fmt.Errorf("spec requires a backend")
	}
	names := map[string]bool{}
	leanCount := 0
	for _, v := range s.Verifiers {
		if !validTaskID.MatchString(v.Name) || names[v.Name] || v.When != "inline" || !oneOf(v.Authority, "", "gate", "provisional") || !oneOf(v.OnReject, "", "feedback", "flag", "fail") || v.Sample != nil && !betweenZeroAndOne(*v.Sample) {
			return fmt.Errorf("invalid inline verifier %q", v.Name)
		}
		names[v.Name] = true
		switch v.Type {
		case "lean":
			if !validSpecURL(v.URL) || v.SecretFile == "" {
				return fmt.Errorf("lean verifier %q requires url and secret_file", v.Name)
			}
			leanCount++
		case "schema":
			if !oneOf(v.SchemaSource, "", "task", "file") || (v.SchemaSource == "file") != (v.SchemaFile != "") {
				return fmt.Errorf("invalid schema source for %q", v.Name)
			}
		case "review":
			if !seen[v.Backend] {
				return fmt.Errorf("review verifier %q requires a named backend", v.Name)
			}
		case "none":
		default:
			return fmt.Errorf("unknown verifier type %q", v.Type)
		}
	}
	if leanCount > 1 {
		return fmt.Errorf("only one Lean endpoint can be used in a run")
	}
	if p := s.Policy; p != nil {
		if c := p.Canary; c != nil && (c.TasksPerBackend < 1 || !betweenZeroAndOne(c.MinAcceptRate) || c.MaxUSDPerAccept != nil && *c.MaxUSDPerAccept < 0) {
			return fmt.Errorf("invalid canary policy")
		}
		if y := p.Yield; y != nil && (!oneOf(y.Scope, "total", "per_backend", "both") || y.Window < 1 || !betweenZeroAndOne(y.MinAcceptRate) || y.MaxUSDPerAccept != nil && *y.MaxUSDPerAccept < 0) {
			return fmt.Errorf("invalid yield guard")
		}
		if r := p.Rejection; r != nil && (r.Warn < 1 || r.Stop < r.Warn) {
			return fmt.Errorf("invalid rejection policy")
		}
		if d := p.Duplicate; d != nil && !betweenZeroAndOne(d.Rate) {
			return fmt.Errorf("invalid duplicate sampling rate")
		}
		for basis, cap := range p.Budgets {
			if !oneOf(basis, "metered", "plan", "rental") || cap < 0 {
				return fmt.Errorf("invalid budget basis %q", basis)
			}
		}
		if err := p.Watchdogs.apply(&runOptions{}); err != nil {
			return err
		}
	}
	if s.Output != nil {
		if len(s.Output.Exports) > 1 {
			return fmt.Errorf("phase 1 supports one answers-jsonl export")
		}
		for _, e := range s.Output.Exports {
			if e.Format != "answers-jsonl" || !validExportPath(e.Path) {
				return fmt.Errorf("invalid export %q", e.Path)
			}
		}
	}
	if s.Context != nil {
		if err := s.Context.validate(); err != nil {
			return err
		}
	}
	if s.Legacy != nil {
		if !oneOf(s.Legacy.Mode, "", "generate", "run") {
			return fmt.Errorf("invalid legacy mode")
		}
		for name := range s.Legacy.Flags {
			if !legacySpecFlagAllowed(name) {
				return fmt.Errorf("invalid legacy spec flag %q", name)
			}
		}
	}
	return nil
}

func validProfile(name string) bool { return oneOf(name, "prompt", "lean_proof") }
func oneOf(value string, choices ...string) bool {
	for _, c := range choices {
		if value == c {
			return true
		}
	}
	return false
}

func validSpecURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && oneOf(u.Scheme, "http", "https") && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

func validExportPath(name string) bool {
	if !filepath.IsLocal(name) || filepath.Clean(name) == "." {
		return false
	}
	root, _, _ := strings.Cut(filepath.ToSlash(filepath.Clean(name)), "/")
	return !oneOf(root, "journal.jsonl", "status.json", "resolved-spec.json", "input-digests.json", "canary-pass.json", "packets", "transcripts", "candidates", "candidate-checks", "unchecked", "duplicates", ".run.lock")
}

func (b backendSpec) validate() error {
	if !oneOf(b.Provider, "deepseek", "sail", "openai-plan", "openai-compat", "meta") || (b.BaseURL != "" && !validSpecURL(b.BaseURL)) || (b.Provider == "openai-compat" && (b.BaseURL == "" || b.Model == "")) || (b.Effort != "" && !validReasoningEffort(b.Provider, b.Effort)) {
		return fmt.Errorf("invalid provider, endpoint, model or effort")
	}
	if !oneOf(b.Transport, "", "ws", "websocket", "http") || b.Transport != "" && b.Provider != "openai-plan" || b.Tier != "" && (b.Provider != "sail" || !oneOf(b.Tier, "asap", "balanced", "flex")) {
		return fmt.Errorf("invalid tier or transport")
	}
	if !oneOf(b.Auth.Type, "none", "key_file", "chatgpt_plan") || (b.Auth.Type == "key_file") != (b.Auth.Path != "") || (b.Auth.Type == "chatgpt_plan") != (b.Provider == "openai-plan") {
		return fmt.Errorf("invalid auth reference")
	}
	if b.MaxSessions < 1 || b.MaxInflight < 1 || b.ContextTokens < 0 || b.ReserveOutputTokens < 0 || b.Priority < 0 || b.Weight != nil && *b.Weight <= 0 || b.DPRank != nil && *b.DPRank < 0 {
		return fmt.Errorf("invalid placement or request limits")
	}
	if !oneOf(b.Billing, "flat", "metered", "plan", "rental") || b.Budget != nil && *b.Budget < 0 || b.Billing != "flat" && (b.Budget == nil || *b.Budget <= 0) || b.USDPerHour < 0 || (b.Billing == "rental") != (b.USDPerHour > 0) {
		return fmt.Errorf("invalid billing policy")
	}
	if b.Provider == "openai-plan" && b.ReserveOutputTokens < 1 && oneOf(b.Billing, "plan", "metered") {
		return fmt.Errorf("uncapped plan requests require reserve_output_tokens")
	}
	if err := b.Timeouts.apply(&runOptions{}); err != nil {
		return err
	}
	if a := b.Admit; a != nil {
		switch a.Mode {
		case "none":
		case "refill":
			if a.Target < 1 || a.Target > b.MaxInflight || a.Low < 0 || a.Low >= a.Target {
				return fmt.Errorf("refill requires 0 <= low < target <= max_inflight")
			}
		case "pulse":
			d, err := time.ParseDuration(a.Interval)
			if err != nil || d <= 0 || a.TokenBudget < 1 {
				return fmt.Errorf("pulse requires a positive interval and token_budget")
			}
		default:
			return fmt.Errorf("unknown admit mode %q", a.Mode)
		}
	}
	// Keep resource bounds, credentials and conversation ownership in the runtime.
	for name := range b.Headers {
		lower := strings.ToLower(name)
		if strings.Contains(lower, "api-key") || strings.Contains(lower, "secret") || strings.Contains(lower, "token") || oneOf(lower, "authorization", "proxy-authorization", "cookie") {
			return fmt.Errorf("header %q must use an auth reference", name)
		}
	}
	for name := range b.ExtraBody {
		if oneOf(strings.ToLower(name), "model", "messages", "tools", "tool_choice", "stream", "stream_options", "max_tokens", "max_completion_tokens", "max_output_tokens", "input", "instructions", "previous_response_id", "prompt_cache_key", "store", "background", "authorization", "api_key", "reasoning_effort", "data_parallel_rank", "type", "metadata") {
			return fmt.Errorf("extra_body cannot override %q", name)
		}
	}
	return nil
}

func (t *timeoutsSpec) apply(o *runOptions) error {
	if t == nil {
		return nil
	}
	for _, setting := range []struct {
		raw string
		dst *time.Duration
	}{
		{t.FirstToken, &o.firstTokenTimeout}, {t.Followup, &o.followupTokenTimeout}, {t.StreamIdle, &o.streamIdleTimeout},
		{t.Attempt, &o.attemptTimeout}, {t.Stall, &o.stallTimeout}, {t.Lean, &o.leanTimeout},
	} {
		if setting.raw == "" {
			continue
		}
		d, err := time.ParseDuration(setting.raw)
		if err != nil || d <= 0 {
			return fmt.Errorf("invalid timeout %q", setting.raw)
		}
		*setting.dst = d
	}
	o.explicitFirstTokenTimeout = o.explicitFirstTokenTimeout || t.FirstToken != ""
	o.longStart = o.longStart || t.LongStart
	return nil
}

func (s *RunSpec) resolvePaths(base string) error {
	paths := []*string{&s.World.Image, &s.Tasks.File}
	if s.Prompt != nil {
		paths = append(paths, &s.Prompt.PreambleFile)
	}
	for name, p := range s.Profiles {
		if err := resolveSpecPath(&p.PromptFile, base); err != nil {
			return err
		}
		s.Profiles[name] = p
	}
	for i := range s.Verifiers {
		paths = append(paths, &s.Verifiers[i].SecretFile, &s.Verifiers[i].SchemaFile)
	}
	for i := range s.Backends {
		paths = append(paths, &s.Backends[i].Auth.Path)
	}
	for _, p := range paths {
		if err := resolveSpecPath(p, base); err != nil {
			return err
		}
	}
	return nil
}
func resolveSpecPath(p *string, base string) error {
	if *p == "" {
		return nil
	}
	if strings.HasPrefix(*p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		*p = filepath.Join(home, (*p)[2:])
	} else if !filepath.IsAbs(*p) {
		*p = filepath.Join(base, *p)
	}
	*p = filepath.Clean(*p)
	return nil
}
