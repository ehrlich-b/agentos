package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

type specRun struct {
	spec           RunSpec
	source         string
	digests        map[string]string
	profilePrompts map[string]string
	schemas        map[string]*readSchema
	schemaText     map[string]string
	preamble       string
	world          *World
	tasks          []task
	canaryOnly     bool
	resuming       bool
	canaryReceipt  string
	commandOptions commandOptionLimits
}

func (s RunSpec) options() runOptions {
	o := runOptions{
		tasks: s.Tasks.File, image: s.World.Image, attempts: s.Tasks.Attempts, worldCWD: s.World.CWD,
		maxTurns: 60, maxTokens: 16384, maxInflight: 1, provider: "deepseek",
		firstTokenTimeout: 10 * time.Minute, followupTokenTimeout: 3 * time.Minute,
		streamIdleTimeout: 2 * time.Minute, stallTimeout: 10 * time.Minute, leanTimeout: defaultLeanTimeout,
		rejectionWarn: 2, rejectionStop: 3, reviewEffort: "low", reviewMaxTurns: 8, reviewMaxTokens: 16384,
		inlineMax: defaultInlineMax, checkMode: "review", planTransport: "websocket",
	}
	if s.Project != nil {
		o.project = *s.Project
	}
	if s.Context != nil {
		o.contextEconomy = *s.Context
	}
	totalSessions := 0
	for _, b := range s.Backends {
		totalSessions += b.MaxSessions
	}
	o.lanes = s.Pool.Lanes
	if o.lanes == 0 {
		o.lanes = totalSessions
	}
	for _, v := range s.Verifiers {
		if v.Type == "lean" {
			o.leanURL, o.nodeSecretFile, o.checkMode = v.URL, v.SecretFile, "lean"
			o.leanRetryMax = defaultLeanRetryMax
			o.leanStall = defaultLeanStall
		}
	}
	if s.Tasks.Profile == "prompt" && o.checkMode != "lean" {
		o.checkMode = "schema"
	}
	if s.Prompt != nil && s.Prompt.InlineMax > 0 {
		o.inlineMax = s.Prompt.InlineMax
	}
	if s.Tasks.MaxTurns > 0 {
		o.maxTurns = s.Tasks.MaxTurns
	}
	if s.Policy != nil {
		_ = s.Policy.Watchdogs.apply(&o)
		if r := s.Policy.Rejection; r != nil {
			o.rejectionWarn, o.rejectionStop = r.Warn, r.Stop
		}
	}
	if s.Legacy != nil {
		applyLegacySpecFlags(&o, s.Legacy.Flags)
	}
	return o
}

func (s RunSpec) buildBackends(o runOptions) ([]*runBackend, error) {
	backends := make([]*runBackend, 0, len(s.Backends))
	for _, conf := range s.Backends {
		settings := o
		_ = conf.Timeouts.apply(&settings)
		switch conf.Transport {
		case "ws", "websocket":
			settings.planTransport = "websocket"
		case "http":
			settings.planTransport = "http"
		}
		key := conf.Auth.Path
		if conf.Auth.Type == "none" {
			key = "none"
		}
		prices := conf.Price
		if conf.Billing == "flat" || conf.Billing == "rental" {
			prices = json.RawMessage(`[0,0,0]`)
		}
		provider := conf.Provider
		if provider == "openai-compat" {
			provider = "deepseek"
		}
		b, err := (backendConfig{
			Name: conf.Name, Provider: provider, BaseURL: conf.BaseURL, Model: conf.Model,
			KeyFile: key, SailTier: conf.Tier, Effort: conf.Effort, Price: prices,
			Budget: conf.Budget, MaxInflight: conf.MaxInflight, Weight: conf.Weight, Headers: conf.Headers,
		}).backend(settings, "")
		if err != nil {
			return nil, fmt.Errorf("backend %s: %w", conf.Name, err)
		}
		b.opts.provider = conf.Provider
		if conf.Provider == "openai-plan" && b.opts.baseURL != planResource && o.modelHTTP == nil {
			return nil, fmt.Errorf("backend %s: ChatGPT plan auth requires the official endpoint", conf.Name)
		}
		b.spec = &conf
		if o.sandboxBackend != nil {
			if err := o.sandboxBackend(b.name, &b.opts); err != nil {
				return nil, fmt.Errorf("sandbox backend %q: %w", b.name, err)
			}
		}
		backends = append(backends, b)
	}
	return backends, nil
}

func (s *specRun) prepare(o runOptions) error {
	var err error
	s.commandOptions, err = compileCommandOptionLimits(s.spec.CommandOptions)
	if err != nil {
		return err
	}
	s.world, err = s.spec.World.load()
	if err != nil {
		return err
	}
	if s.usesLegacyTasks() {
		s.tasks, err = readTasks(o.tasks)
	} else {
		s.tasks, err = readProfileTasks(o.tasks, s.spec.Tasks.Profile)
	}
	if err != nil {
		return err
	}
	s.profilePrompts = map[string]string{}
	s.schemas = map[string]*readSchema{}
	s.schemaText = map[string]string{}
	if s.spec.Prompt != nil && s.spec.Prompt.PreambleFile != "" {
		raw, err := os.ReadFile(s.spec.Prompt.PreambleFile)
		if err != nil {
			return err
		}
		s.preamble = string(raw)
	}
	for name, p := range s.spec.Profiles {
		s.profilePrompts[name] = p.Prompt
		if p.PromptFile != "" {
			raw, err := os.ReadFile(p.PromptFile)
			if err != nil {
				return err
			}
			s.profilePrompts[name] = string(raw)
		}
	}
	for _, v := range s.spec.Verifiers {
		if v.SchemaFile != "" {
			raw, err := os.ReadFile(v.SchemaFile)
			if err != nil {
				return err
			}
			s.schemaText[v.Name] = string(raw)
			s.schemas[v.Name], err = parseReadSchema(raw)
			if err != nil {
				return fmt.Errorf("verifier %s: %w", v.Name, err)
			}
		}
	}
	s.digests, err = s.inputDigests()
	if err != nil {
		return err
	}
	s.digests["built_in_prompts"] = digest(systemPrompt + "\n" + specPromptTemplate + "\n" + reviewerPrompt)
	taskSchemas := map[string]string{}
	for _, t := range s.tasks {
		if len(t.Schema) > 0 {
			taskSchemas[t.ID] = digest(string(t.Schema))
		}
	}
	if len(taskSchemas) > 0 {
		raw, _ := json.Marshal(taskSchemas)
		s.digests["task_schemas"] = digest(string(raw))
	}
	return nil
}

func (s *specRun) inputPaths() map[string]string {
	paths := map[string]string{"tasks": s.spec.Tasks.File, "image": s.spec.World.Image}
	if s.spec.Prompt != nil && s.spec.Prompt.PreambleFile != "" {
		paths["preamble"] = s.spec.Prompt.PreambleFile
	}
	for name, p := range s.spec.Profiles {
		if p.PromptFile != "" {
			paths["prompt:"+name] = p.PromptFile
		}
	}
	for _, v := range s.spec.Verifiers {
		if v.SchemaFile != "" {
			paths["schema:"+v.Name] = v.SchemaFile
		}
	}
	return paths
}

func (s *specRun) inputDigests() (map[string]string, error) {
	paths := s.inputPaths()
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	paths["binary"] = exe
	digests := make(map[string]string, len(paths)+1)
	for name, path := range paths {
		hash, err := fileHash(path)
		if err != nil {
			return nil, fmt.Errorf("hash %s: %w", name, err)
		}
		digests[name] = hash
	}
	raw, err := json.Marshal(s.spec)
	if err != nil {
		return nil, err
	}
	// Bind the barrier to the content of referenced inputs as well as the JSON.
	binary := digests["binary"]
	delete(digests, "binary")
	inputs, _ := json.Marshal(digests)
	digests["spec"] = digest(string(raw) + "\n" + string(inputs))
	digests["binary"] = binary
	return digests, nil
}

func (s *specRun) save(dir string) error {
	digests := maps.Clone(s.digests)
	if s.canaryOnly {
		digests["phase"] = "canary"
	}
	for _, item := range []struct {
		name string
		body any
	}{
		{"resolved-spec.json", s.spec}, {"input-digests.json", digests},
	} {
		data, err := json.MarshalIndent(item.body, "", "  ")
		if err != nil {
			return err
		}
		if err := writeAtomic(filepath.Join(dir, item.name), append(data, '\n')); err != nil {
			return err
		}
	}
	return nil
}

func (s *specRun) answerFile() string {
	if s.spec.Output != nil && len(s.spec.Output.Exports) > 0 {
		return s.spec.Output.Exports[0].Path
	}
	return "answers.jsonl"
}

func (s *specRun) usesLegacyTasks() bool {
	return s.spec.Legacy != nil && s.spec.Legacy.Mode == "run"
}

func (s *specRun) preflight(o runOptions, backends []*runBackend, dryRun bool) error {
	if dryRun && (s.usesLegacyTasks() || slices.ContainsFunc(s.tasks, task.generatesRows)) {
		if err := runTaskMode(&o, s.tasks); err != nil {
			return err
		}
	}
	if p := s.spec.Policy; p != nil && p.Canary != nil && len(s.tasks)/len(backends) < p.Canary.TasksPerBackend {
		return fmt.Errorf("canary needs %d distinct tasks per backend across %d backends, found %d tasks", p.Canary.TasksPerBackend, len(backends), len(s.tasks))
	}
	peaks := make(map[string]int)
	var problems []error
	for i := range s.tasks {
		t := &s.tasks[i]
		if t.generatesRows() && !dryRun {
			problems = append(problems, fmt.Errorf("task %s: %s tasks require legacy run flags", t.ID, t.Kind))
			continue
		}
		t.verifiers = s.verifiers(*t)
		if !t.isRead() && s.spec.World.Access != "overlay" {
			problems = append(problems, fmt.Errorf("task %s: lean_proof requires world overlay", t.ID))
			continue
		}
		for _, v := range t.verifiers {
			if v.Type == "lean" && t.isRead() || v.Type == "schema" && !t.isRead() {
				problems = append(problems, fmt.Errorf("task %s: %s verifier cannot verify profile %s", t.ID, v.Type, t.profileName()))
			}
			if v.Type == "schema" && v.SchemaFile == "" && len(t.Schema) == 0 {
				problems = append(problems, fmt.Errorf("task %s: verifier %s requires a task schema", t.ID, v.Name))
			}
		}
		if t.isRead() {
			overflow := s.spec.Prompt != nil && s.spec.Prompt.InlineOverflow == "truncate_tail"
			user, omissions, err := t.specReadMessage(s.world, o.inlineMax, overflow)
			if err != nil {
				problems = append(problems, fmt.Errorf("task %s: %w", t.ID, err))
				continue
			}
			t.specUser, t.inlineOmissions = user, omissions
		}
		for _, b := range backends {
			prompt, tools, user, _, output := s.assemble(*t, b.opts)
			body, _ := json.Marshal(map[string]any{"messages": []Message{{Role: "system", Content: prompt}, {Role: "user", Content: user}}, "tools": tools})
			// The token estimate uses the same four-byte approximation as admission.
			tokens := (len(body) + 3) / 4
			peaks[b.name] = max(peaks[b.name], tokens)
			output = b.outputBound(output)
			if tokens+output > b.contextLimit() {
				problems = append(problems, fmt.Errorf("task %s: %s prefill %d + output %d exceeds context %d", t.ID, b.name, tokens, output, b.contextLimit()))
			}
		}
		t.specUser, t.inlineOmissions = "", nil
	}
	for _, b := range backends {
		if dryRun {
			fmt.Printf("Backend %s: maximum estimated prefill %d tokens, context %d\n", b.name, peaks[b.name], b.contextLimit())
		}
		if b.spec.Provider == "openai-plan" && oneOf(b.spec.Billing, "plan", "metered") {
			fmt.Printf("Backend %s: cap is reservation-bounded (%d output tokens reserved per request)\n", b.name, b.spec.ReserveOutputTokens)
		}
	}
	return errors.Join(problems...)
}

func (b *runBackend) contextLimit() int {
	if b.spec.ContextTokens > 0 {
		return b.spec.ContextTokens
	}
	switch b.spec.Provider {
	case "openai-plan":
		return 272000
	case "openai-compat":
		return 131072
	default:
		return 1048576
	}
}
func (b *runBackend) outputBound(limit int) int {
	if b.spec != nil && b.spec.Provider == "openai-plan" && b.spec.ReserveOutputTokens > 0 {
		return b.spec.ReserveOutputTokens
	}
	return limit
}

func (s *specRun) checkEndpoints(ctx context.Context, o runOptions, backends []*runBackend) error {
	if o.nodeSecretFile != "" {
		secret, err := os.ReadFile(o.nodeSecretFile)
		if err != nil {
			return err
		}
		if len(strings.TrimSpace(string(secret))) < 32 {
			return fmt.Errorf("node secret must be at least 32 bytes")
		}
	}
	for _, b := range backends {
		if err := b.initialize(&runState{opts: o}); err != nil {
			return fmt.Errorf("backend %s: %w", b.name, err)
		}
		if b.spec.Auth.Type == "key_file" && b.client.key == "" {
			return fmt.Errorf("backend %s: missing or empty key file", b.name)
		}
		if err := probeEndpoint(ctx, b.opts.baseURL, b.client.client); err != nil {
			return fmt.Errorf("backend %s: %w", b.name, err)
		}
	}
	if o.leanURL != "" {
		return probeEndpoint(ctx, o.leanURL, o.nodeHTTP)
	}
	return nil
}

func probeEndpoint(ctx context.Context, endpoint string, client *http.Client) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if client == nil {
		client = http.DefaultClient
	}
	if endpoint == "" {
		return fmt.Errorf("missing endpoint")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint, nil)
	if err != nil {
		return err
	}
	probe := *client
	probe.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := probe.Do(req)
	if err != nil {
		return fmt.Errorf("endpoint %s: %w", endpoint, err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 500 {
		return fmt.Errorf("endpoint %s returned HTTP %d", endpoint, resp.StatusCode)
	}
	return nil
}

func specPathOptions(s *specRun) []string {
	paths := s.inputPaths()
	delete(paths, "tasks")
	delete(paths, "image")
	if !s.resuming {
		paths["spec"] = s.source
	}
	if s.canaryReceipt != "" {
		if _, err := os.Stat(s.canaryReceipt); err == nil {
			paths["canary receipt"] = s.canaryReceipt
		}
	}
	var result []string
	for _, name := range slices.Sorted(maps.Keys(paths)) {
		if paths[name] != "" {
			result = append(result, paths[name])
		}
	}
	return result
}

func specRunName(out, fallback string) string {
	name := filepath.Base(filepath.Clean(out))
	if validTaskID.MatchString(name) {
		return name
	}
	return fallback
}

func lockRunDirectory(dir string) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(dir, ".run.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, fmt.Errorf("run directory %s is already locked: %w", dir, err)
	}
	return file, nil
}
