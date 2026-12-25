package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func specInvocation(args []string) bool {
	return len(args) > 0 && !strings.HasPrefix(args[0], "-")
}

func printRunSpec(w io.Writer, s RunSpec) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(s)
}

func (o *runOptions) configureWorldProject() error {
	if o.worldSpecFile == "" {
		return nil
	}
	source, err := filepath.Abs(o.worldSpecFile)
	if err != nil {
		return err
	}
	s, err := loadRunSpec(source, nil)
	if err != nil {
		return err
	}
	o.worldSpecFile, o.worldCWD = source, s.World.CWD
	if o.image == "" {
		o.image = s.World.Image
	}
	if s.Project != nil {
		o.project = *s.Project
	}
	return nil
}

func parseSpecCommand(command string, args []string) error {
	if !specInvocation(args) {
		if command == "resume" {
			return fmt.Errorf("usage: agentos resume RUN [--no-sandbox]")
		}
		return fmt.Errorf("usage: agentos %s SPEC [--out DIR] [--set path=value] [--dry-run]", command)
	}
	source := args[0]
	f := flag.NewFlagSet(command, flag.ContinueOnError)
	var out, metrics, drain string
	var overrides stringList
	var noSandbox, dry, print bool
	f.StringVar(&out, "out", "", "output directory")
	f.StringVar(&metrics, "metrics-addr", "", "loopback metrics address")
	f.StringVar(&drain, "drain-file", "", "stop starting attempts if this file exists")
	f.Var(&overrides, "set", "override a spec field with path=value")
	f.BoolVar(&noSandbox, "no-sandbox", false, "explicitly run without process isolation")
	f.BoolVar(&dry, "dry-run", false, "check inputs, secrets and endpoints without inference")
	f.BoolVar(&print, "print-spec", false, "print the resolved spec")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return fmt.Errorf("%s requires exactly one positional argument", command)
	}
	if command == "resume" {
		if out != "" || len(overrides) > 0 || dry || print {
			return fmt.Errorf("resume takes the saved run configuration")
		}
		out = source
		source = filepath.Join(out, "resolved-spec.json")
		if _, err := os.Stat(source); errors.Is(err, os.ErrNotExist) {
			legacy := []string{"--resume", out}
			return parseLegacyRun(append(legacy, args[1:]...))
		}
	}
	source, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	spec, err := loadRunSpec(source, overrides)
	if err != nil {
		return err
	}
	if print {
		return printRunSpec(os.Stdout, spec)
	}
	o := spec.options()
	o.command = command
	o.metricsAddr, o.drainFile = metrics, drain
	if out == "" {
		name := spec.Name
		if command == "canary" {
			name += "-canary"
		}
		out = filepath.Join("runs", name)
	}
	o.out, err = filepath.Abs(out)
	if err != nil {
		return err
	}
	if command == "resume" {
		o.resume = o.out
	}
	o.specRun = &specRun{spec: spec, source: source, canaryOnly: command == "canary", resuming: command == "resume"}
	if command == "resume" {
		marker, err := os.ReadFile(filepath.Join(o.out, "input-digests.json"))
		if err != nil {
			return err
		}
		var saved map[string]string
		if err := strictJSON(marker, &saved); err != nil {
			return err
		}
		o.specRun.canaryOnly = saved["phase"] == "canary"
		flags, err := resumeFlags(o.out)
		if err != nil {
			return err
		}
		o.golf, _ = flags["golf"].(bool)
		if value, ok := flags["search_nudge"].(float64); ok {
			o.searchNudge = int(value)
		}
		if value, ok := flags["sorry_goals"].(bool); ok {
			o.sorryGoals = &value
		}
	}
	if command == "canary" && (spec.Policy == nil || spec.Policy.Canary == nil) {
		return fmt.Errorf("canary requires policy.canary")
	}
	if dry {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return dryRunSpec(ctx, o)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	drainSignal := make(chan os.Signal, 1)
	signal.Notify(drainSignal, syscall.SIGUSR1)
	defer signal.Stop(drainSignal)
	o.drainSignal = drainSignal

	// The sandboxed child reads the same receipt, using the path passed by its parent.
	cachePath := os.Getenv("AGENTOS_SPEC_CANARY_RECEIPT")
	if cachePath == "" && spec.Policy != nil && spec.Policy.Canary != nil {
		if dir, err := os.UserCacheDir(); err == nil {
			digests, err := o.specRun.inputDigests()
			if err != nil {
				return err
			}
			cachePath = filepath.Join(dir, "agentos", "canaries", digests["binary"]+"-"+digests["spec"]+".json")
		}
	}
	o.specRun.canaryReceipt = cachePath
	var runErr error
	if !noSandbox {
		childArgs := []string{source, "--out", o.out, "--no-sandbox"}
		if command == "resume" {
			childArgs = []string{o.out, "--no-sandbox"}
		}
		for _, override := range overrides {
			childArgs = append(childArgs, "--set", override)
		}
		if drain != "" {
			childArgs = append(childArgs, "--drain-file", drain)
		}
		if metrics != "" {
			childArgs = append(childArgs, "--metrics-addr", metrics)
		}
		runErr = sandboxRun(ctx, o, childArgs)
	} else {
		if err := sandboxClients(&o); err != nil {
			return err
		}
		runErr = runCommand(ctx, o)
	}
	if cachePath != "" && os.Getenv("AGENTOS_SANDBOX_NETWORK_FD") == "" {
		raw, err := os.ReadFile(filepath.Join(o.out, "canary-pass.json"))
		if err == nil {
			if err = os.MkdirAll(filepath.Dir(cachePath), 0700); err == nil {
				err = writeAtomic(cachePath, raw)
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "canary receipt cache: %v\n", err)
			}
		}
	}
	return runErr
}

func dryRunSpec(ctx context.Context, o runOptions) error {
	s := o.specRun
	if err := s.prepare(o); err != nil {
		return err
	}
	backends, err := s.spec.buildBackends(o)
	if err != nil {
		return err
	}
	if err := s.preflight(o, backends, true); err != nil {
		return err
	}
	return s.checkEndpoints(ctx, o, backends)
}

func legacySpecFlagAllowed(name string) bool {
	return oneOf(name, "check-mode", "review-effort", "review-model", "review-max-tokens", "review-max-turns", "fidelity-model",
		"allow-peak", "search-tool", "search-nudge", "golf", "sorry-goals", "lean-ssh", "dedupe-file", "model-retry-max", "lean-retry-max", "lean-stall",
		"yield-guard", "yield-warmup-submits", "yield-warmup-usd", "yield-window", "max-usd-per-problem", "min-accept-rate",
		"priority-lanes", "priority-tok-s", "engine-priority")
}

func applyLegacySpecFlags(o *runOptions, settings map[string]string) {
	f := flag.NewFlagSet("legacy spec", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.StringVar(&o.checkMode, "check-mode", o.checkMode, "")
	f.StringVar(&o.reviewEffort, "review-effort", o.reviewEffort, "")
	f.StringVar(&o.reviewModel, "review-model", o.reviewModel, "")
	f.StringVar(&o.fidelityModel, "fidelity-model", o.fidelityModel, "")
	f.IntVar(&o.reviewMaxTokens, "review-max-tokens", o.reviewMaxTokens, "")
	f.IntVar(&o.reviewMaxTurns, "review-max-turns", o.reviewMaxTurns, "")
	f.BoolVar(&o.allowPeak, "allow-peak", o.allowPeak, "")
	f.BoolVar(&o.searchTool, "search-tool", o.searchTool, "")
	f.IntVar(&o.searchNudge, "search-nudge", o.searchNudge, "")
	f.BoolVar(&o.golf, "golf", o.golf, "")
	sorryGoals := f.Bool("sorry-goals", false, "")
	f.StringVar(&o.ssh, "lean-ssh", o.ssh, "")
	f.StringVar(&o.dedupeFile, "dedupe-file", o.dedupeFile, "")
	f.DurationVar(&o.modelRetryMax, "model-retry-max", o.modelRetryMax, "")
	f.DurationVar(&o.leanRetryMax, "lean-retry-max", o.leanRetryMax, "")
	f.DurationVar(&o.leanStall, "lean-stall", o.leanStall, "")
	f.BoolVar(&o.yieldGuard, "yield-guard", o.yieldGuard, "")
	f.IntVar(&o.yieldWarmupSubmits, "yield-warmup-submits", o.yieldWarmupSubmits, "")
	f.Float64Var(&o.yieldWarmupUSD, "yield-warmup-usd", o.yieldWarmupUSD, "")
	f.IntVar(&o.yieldWindow, "yield-window", o.yieldWindow, "")
	f.Float64Var(&o.maxUSDPerProblem, "max-usd-per-problem", o.maxUSDPerProblem, "")
	f.Float64Var(&o.minAcceptRate, "min-accept-rate", o.minAcceptRate, "")
	f.IntVar(&o.priorityLanes, "priority-lanes", o.priorityLanes, "")
	f.Float64Var(&o.priorityTokS, "priority-tok-s", o.priorityTokS, "")
	f.BoolVar(&o.enginePriority, "engine-priority", o.enginePriority, "")
	for name, value := range settings {
		_ = f.Set(name, value)
	}
	if _, ok := settings["sorry-goals"]; ok {
		o.sorryGoals = sorryGoals
	}
}

func compileLegacySpec(o runOptions, f *flag.FlagSet) (RunSpec, error) {
	mode := o.checkMode
	if mode == "" {
		mode = "lean"
		if o.nodeSecretFile == "" && o.command != "generate" {
			var tasks []task
			var err error
			if o.tasksFollow {
				tasks, err = newTaskFileFollower(o.tasks).read()
			} else {
				tasks, err = readTasks(o.tasks)
			}
			if err == nil {
				copy := o
				if runTaskMode(&copy, tasks) == nil {
					mode = copy.checkMode
				}
			}
		}
	}
	profile, access := "lean_proof", "overlay"
	if mode == "schema" {
		profile, access = "prompt", "read_only"
	}
	s := RunSpec{
		Version: 1, Name: specRunName(o.out, "agentos-"+o.command),
		World: worldSpec{Image: o.image, Access: access, CWD: o.worldCWD}, Tasks: tasksSpec{File: o.tasks, Profile: profile, Attempts: max(o.attempts, 1)},
		Pool: poolSpec{Affinity: "attempt"}, Policy: &policySpec{},
	}
	if o.contextEconomy.enabled() {
		s.Context = &o.contextEconomy
	}
	if o.worldSpecFile != "" {
		s.Project = &o.project
	}
	if mode == "lean" {
		s.Verifiers = []verifierSpec{{Name: "lean", Type: "lean", URL: o.leanURL, SecretFile: portablePath(o.nodeSecretFile), When: "inline", Authority: "gate", OnReject: "feedback"}}
	} else if mode == "schema" {
		s.Verifiers = []verifierSpec{{Name: "schema", Type: "schema", SchemaSource: "task", When: "inline", OnReject: "feedback"}}
		s.Prompt = &promptSpec{InlineMax: o.inlineMax, InlineOverflow: "truncate_tail"}
	}
	if mode != "schema" && o.inlineMax != 0 && o.inlineMax != defaultInlineMax {
		s.Prompt = &promptSpec{InlineMax: o.inlineMax, InlineOverflow: "truncate_tail"}
	}
	if o.maxTurns != 60 {
		s.Tasks.MaxTurns = o.maxTurns
	}
	if o.maxTokens != 16384 {
		s.Profiles = map[string]profileSpec{profile: {MaxTokens: o.maxTokens}}
	}
	if o.canary > 0 {
		minRate := .25
		if o.command == "generate" {
			minRate = o.minAcceptRate
		}
		s.Policy.Canary = &canarySpec{TasksPerBackend: o.canary, MinAcceptRate: minRate}
		if o.command == "generate" {
			s.Policy.Canary.MaxUSDPerAccept = &o.maxUSDPerProblem
		}
	}
	if o.rejectionWarn != 3 || o.rejectionStop != 5 {
		s.Policy.Rejection = &rejectionSpec{o.rejectionWarn, o.rejectionStop}
	}
	billing := "metered"
	if o.prices() == (tokenPrices{}) {
		billing = "flat"
	}
	if o.provider == "openai-plan" {
		billing = "plan"
	}
	if o.boxRate > 0 && o.provider != "openai-plan" {
		billing = "rental"
	}
	auth := authSpec{"key_file", portablePath(o.keyFile)}
	if o.keyFile == "none" || o.keyFile == "" {
		auth = authSpec{Type: "none"}
	}
	if o.provider == "openai-plan" {
		auth = authSpec{Type: "chatgpt_plan"}
	}
	b := backendSpec{Name: o.provider, Provider: o.provider, Model: o.model, Auth: auth, Billing: billing, MaxSessions: o.lanes, MaxInflight: o.maxInflight, USDPerHour: o.boxRate}
	if b.MaxInflight == 0 {
		b.MaxInflight = o.lanes
	}
	if o.budget != 0 {
		b.Budget = &o.budget
	}
	if o.provider == "openai-plan" {
		b.ReserveOutputTokens = o.maxTokens
	}
	if o.sailTier != "balanced" && o.provider == "sail" {
		b.Tier = o.sailTier
	}
	if o.provider == "openai-plan" && o.planTransport == "http" {
		b.Transport = "http"
	}
	if o.effort != "low" {
		b.Effort = o.effort
	}
	if o.price != "" {
		b.Price, _ = json.Marshal(o.price)
	}
	if len(o.headers) > 0 {
		b.Headers = map[string]json.RawMessage{}
		for name, values := range o.headers {
			if len(values) == 1 {
				b.Headers[name], _ = json.Marshal(values[0])
			} else {
				b.Headers[name], _ = json.Marshal(values)
			}
		}
	}
	if o.baseURL != "https://api.deepseek.com" && o.baseURL != "https://api.sailresearch.com/v1" && o.baseURL != planResource {
		b.BaseURL = o.baseURL
	}
	if o.admitTarget > 0 {
		b.Admit = &admitSpec{Mode: "refill", Target: o.admitTarget, Low: o.admitLow}
	}
	if o.admitPulse > 0 {
		b.Admit = &admitSpec{Mode: "pulse", Interval: o.admitPulse.String(), TokenBudget: o.admitPulseTokens}
	}
	ts := timeoutsSpec{LongStart: o.longStart}
	if o.explicitFirstTokenTimeout {
		ts.FirstToken = o.firstTokenTimeout.String()
	}
	if o.followupTokenTimeout != 3*time.Minute {
		ts.Followup = o.followupTokenTimeout.String()
	}
	if o.streamIdleTimeout != 2*time.Minute {
		ts.StreamIdle = o.streamIdleTimeout.String()
	}
	if o.attemptTimeout > 0 {
		ts.Attempt = o.attemptTimeout.String()
	}
	if o.stallTimeout != 0 && o.stallTimeout != 10*time.Minute {
		ts.Stall = o.stallTimeout.String()
	}
	if o.leanTimeout != defaultLeanTimeout {
		ts.Lean = o.leanTimeout.String()
	}
	if ts != (timeoutsSpec{}) {
		b.Timeouts = &ts
	}
	s.Backends = []backendSpec{b}
	if o.backendsFile != "" {
		if o.budget > 0 {
			s.Policy.Budgets = map[string]float64{"metered": o.budget, "plan": o.budget}
		}
		s.Pool.Lanes = o.lanes
		if o.maxInflight == 0 {
			o.maxInflight = o.lanes
		}
		runtime, _, err := loadBackends(o)
		if err != nil {
			return s, err
		}
		s.Backends = nil
		for _, backend := range runtime {
			opts := backend.opts
			opts.out, opts.attempts, opts.lanes, opts.backendsFile = o.out, o.attempts, o.lanes, ""
			opts.maxInflight, opts.budget = max(1, opts.maxInflight), o.budget
			if backend.budget != nil {
				opts.budget = *backend.budget
			}
			nested, err := compileLegacySpec(opts, f)
			if err != nil {
				return s, err
			}
			b := nested.Backends[0]
			b.Name, b.Weight = backend.name, &backend.weight
			b.MaxSessions = b.MaxInflight
			s.Backends = append(s.Backends, b)
		}
	}
	legacy := legacySpec{Flags: map[string]string{}}
	if oneOf(o.command, "run", "generate") {
		legacy.Mode = o.command
	}
	f.Visit(func(fl *flag.Flag) {
		if legacySpecFlagAllowed(fl.Name) && !(fl.Name == "check-mode" && oneOf(fl.Value.String(), "lean", "schema")) {
			legacy.Flags[fl.Name] = fl.Value.String()
		}
	})
	if legacy.Mode != "" || len(legacy.Flags) > 0 {
		s.Legacy = &legacy
	}
	if s.Policy.Canary == nil && s.Policy.Rejection == nil && len(s.Policy.Budgets) == 0 {
		s.Policy = nil
	}
	return s, nil
}

func portablePath(p string) string {
	home, _ := os.UserHomeDir()
	if home != "" && strings.HasPrefix(p, home+string(filepath.Separator)) {
		return "~/" + strings.TrimPrefix(p, home+string(filepath.Separator))
	}
	return p
}
