package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxBackendFailures = 3

var (
	errBackendBudget      = errors.New("backend budget exhausted")
	errRunBudget          = errors.New("run budget exhausted")
	errBackendUnavailable = errors.New("backend unavailable after retries")
)

type backendConfig struct {
	Name        string                     `json:"name"`
	Provider    string                     `json:"provider"`
	BaseURL     string                     `json:"base_url"`
	Model       string                     `json:"model"`
	KeyFile     string                     `json:"key_file"`
	SailTier    string                     `json:"sail_tier"`
	Effort      string                     `json:"effort"`
	Price       json.RawMessage            `json:"price"`
	Budget      *float64                   `json:"budget_usd"`
	MaxInflight int                        `json:"max_inflight"`
	Weight      *float64                   `json:"weight"`
	Headers     map[string]json.RawMessage `json:"headers"`
}

type runBackend struct {
	name         string
	spec         *backendSpec
	slots        *backendSlots
	refill       *refillGate
	pulse        *pulseGate
	attemptTimes []time.Duration
	opts         runOptions
	budget       *float64
	weight       float64
	client       *modelClient

	// Protected by runState.mu.
	active   int
	spent    float64
	reserved float64
	retryAt  time.Time
	disabled bool
}

func loadBackends(o runOptions) ([]*runBackend, string, error) {
	raw, err := os.ReadFile(o.backendsFile)
	if err != nil {
		return nil, "", fmt.Errorf("read backends: %w", err)
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var configs []backendConfig
	if !json.Valid(raw) {
		return nil, "", fmt.Errorf("--backends contains invalid JSON")
	}
	if err := d.Decode(&configs); err != nil {
		return nil, "", fmt.Errorf("decode backends: %w", err)
	}
	if len(configs) == 0 {
		return nil, "", fmt.Errorf("--backends requires a nonempty JSON array of backend configurations")
	}
	home, _ := os.UserHomeDir()
	configPath, err := filepath.Abs(o.backendsFile)
	if err != nil {
		return nil, "", err
	}
	var result []*runBackend
	names := map[string]bool{}
	for _, c := range configs {
		if strings.TrimSpace(c.Name) != c.Name || c.Name == "" || names[c.Name] {
			return nil, "", fmt.Errorf("invalid or duplicate backend name %q", c.Name)
		}
		names[c.Name] = true
		if c.KeyFile != "" && c.KeyFile != "none" && !filepath.IsAbs(c.KeyFile) {
			c.KeyFile = filepath.Join(filepath.Dir(configPath), c.KeyFile)
		}
		b, err := c.backend(o, home)
		if err != nil {
			return nil, "", fmt.Errorf("backend %q: %w", c.Name, err)
		}
		if o.sandboxBackend != nil {
			if err := o.sandboxBackend(b.name, &b.opts); err != nil {
				return nil, "", fmt.Errorf("sandbox backend %q: %w", b.name, err)
			}
		}
		result = append(result, b)
	}
	return result, digest(string(raw)), nil
}

func (c backendConfig) backend(o runOptions, home string) (*runBackend, error) {
	o.provider, o.sailTier, o.effort = c.Provider, c.SailTier, c.Effort
	o.baseURL, o.model, o.keyFile = c.BaseURL, c.Model, c.KeyFile
	o.price, o.priceSet, o.headers = "", false, nil
	explicit := map[string]bool{
		"base-url": c.BaseURL != "", "model": c.Model != "", "key-file": c.KeyFile != "",
		"effort": c.Effort != "", "first-token-timeout": o.explicitFirstTokenTimeout,
	}
	if o.provider == "" {
		o.provider = "deepseek"
	}
	if o.sailTier == "" {
		o.sailTier = "balanced"
	}
	if o.planTransport == "" {
		o.planTransport = "websocket"
	}
	if o.baseURL == "" {
		o.baseURL = "https://api.deepseek.com"
	}
	if o.model == "" {
		o.model = "deepseek-flash"
	}
	if o.keyFile == "" && isDeepSeek(o.baseURL) {
		o.keyFile = filepath.Join(home, ".config/agentos/deepseek.key")
	}
	if o.effort == "" {
		o.effort = "low"
	}
	if len(c.Price) > 0 {
		switch c.Price[0] {
		case '"':
			if err := json.Unmarshal(c.Price, &o.price); err != nil || o.price == "" {
				return nil, fmt.Errorf("price must be UNCACHED,CACHED,OUTPUT")
			}
		case '[':
			var prices []json.Number
			if err := json.Unmarshal(c.Price, &prices); err != nil || len(prices) != 3 {
				return nil, fmt.Errorf("price must have exactly three numbers")
			}
			o.price = strings.Join([]string{prices[0].String(), prices[1].String(), prices[2].String()}, ",")
		default:
			return nil, fmt.Errorf("price must be a string or three numbers")
		}
	}
	if err := configureProviderDefaults(explicit, &o); err != nil {
		return nil, err
	}
	u, err := url.Parse(o.baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("base_url must be an HTTP(S) endpoint without user info, query or fragment")
	}
	if !validReasoningEffort(o.provider, o.effort) {
		return nil, fmt.Errorf("invalid reasoning effort")
	}
	o.headers = make(http.Header)
	for name, raw := range c.Headers {
		var values []string
		if len(raw) > 0 && raw[0] == '"' {
			var value string
			if err := json.Unmarshal(raw, &value); err != nil {
				return nil, fmt.Errorf("invalid header %q", name)
			}
			values = []string{value}
		} else if err := json.Unmarshal(raw, &values); err != nil || len(values) == 0 {
			return nil, fmt.Errorf("header %q must be a string or a nonempty array of strings", name)
		}
		for _, value := range values {
			if err := validateModelHeader(name, value); err != nil {
				return nil, err
			}
			o.headers.Add(name, value)
		}
	}
	if c.Budget != nil && (*c.Budget < 0 || math.IsInf(*c.Budget, 0)) {
		return nil, fmt.Errorf("budget_usd must be nonnegative and finite")
	}
	weight := 1.0
	if c.Weight != nil {
		weight = *c.Weight
	}
	if weight <= 0 || math.IsInf(weight, 0) {
		return nil, fmt.Errorf("weight must be positive and finite")
	}
	if c.MaxInflight < 0 {
		return nil, fmt.Errorf("max_inflight must be positive when set")
	}
	if c.MaxInflight > 0 {
		o.maxInflight = c.MaxInflight
	}
	return &runBackend{name: c.Name, opts: o, budget: c.Budget, weight: weight}, nil
}

func (b *runBackend) initialize(r *runState) error {
	key, err := readModelKey(b.opts)
	if err != nil {
		return err
	}
	b.client = newModelClient(b.opts.baseURL, key, b.opts.maxInflight)
	if b.spec != nil && b.spec.Auth.Type == "key_file" && key == "" {
		return fmt.Errorf("missing or empty key file")
	}
	b.client.configure(b.opts)
	if b.opts.modelHTTP != nil {
		b.client.client = b.opts.modelHTTP
	}
	if b.spec != nil {
		client := *b.client.client
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		b.client.client = &client
		b.opts.modelHTTP = &client
	}
	b.client.metrics = r.metrics
	b.client.health = newHealthTracker(time.Now(), 5*time.Second)
	b.client.backendRetries = maxBackendFailures
	if b.spec != nil {
		b.initSpecAdmission(r)
		if r.opts.specRun != nil && r.opts.specRun.spec.Pool.Failover > 0 {
			b.client.backendRetries = r.opts.specRun.spec.Pool.Failover
		}
	}
	if err := b.client.configurePlan(b.opts); err != nil {
		return err
	}
	if b.client.plan != nil {
		b.client.plan.recovery = newPlanRecovery(b.opts.maxInflight, func(v any) error {
			if entry, ok := v.(map[string]any); ok {
				b.tag(entry)
			}
			return r.log(v)
		})
	}
	return nil
}

type backendContextKey struct{}
type backendRoundKey struct{}

func backendFrom(ctx context.Context) *runBackend {
	b, _ := ctx.Value(backendContextKey{}).(*runBackend)
	return b
}

func (r *runState) modelBackend(ctx context.Context) (runOptions, *modelClient) {
	if b := backendFrom(ctx); b != nil {
		return b.opts, b.client
	}
	return r.opts, r.client
}

func (b *runBackend) tag(v map[string]any) {
	if b != nil && b.name != "" {
		v["backend"], v["provider"] = b.name, b.opts.provider
		if b.spec != nil {
			v["billing"] = b.spec.Billing
			if b.spec.DPRank != nil {
				v["dp_rank"] = *b.spec.DPRank
			}
		}
		if _, set := v["model"]; !set {
			v["model"] = b.opts.model
		}
	}
}

func (r *runState) logAttempt(ctx context.Context, v map[string]any) error {
	tagAttempt(ctx, v)
	return r.log(v)
}

func tagAttempt(ctx context.Context, v map[string]any) {
	if round, ok := ctx.Value(backendRoundKey{}).(int); ok {
		v["round"] = round
	}
	backendFrom(ctx).tag(v)
}

func (r *runState) reserveModel(ctx context.Context, amount float64) error {
	b := backendFrom(ctx)
	if b == nil {
		if !r.reserve(amount) {
			return errRunBudget
		}
		return nil
	}
	for {
		r.mu.Lock()
		if err := ctx.Err(); err != nil {
			r.mu.Unlock()
			return err
		}
		if amount > 0 && b.budget != nil && b.spent+amount > *b.budget {
			r.mu.Unlock()
			return errBackendBudget
		}
		if amount > 0 && r.spent+amount > r.opts.budget {
			r.mu.Unlock()
			return errRunBudget
		}
		if amount == 0 || (r.spent+r.reserved+amount <= r.opts.budget && (b.budget == nil || b.spent+b.reserved+amount <= *b.budget)) {
			r.reserved += amount
			b.reserved += amount
			r.mu.Unlock()
			return nil
		}
		if r.budgetChanged == nil {
			r.budgetChanged = make(chan struct{})
		}
		changed := r.budgetChanged
		r.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (r *runState) settleModel(ctx context.Context, estimate float64, u Usage, cost float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b := backendFrom(ctx); b != nil {
		b.reserved -= estimate
		b.spent += cost
	}
	r.settleLocked(estimate, u, cost)
}

func (r *runState) acquireBackend(ctx context.Context, excluded map[string]bool) (*runBackend, string) {
	for {
		r.mu.Lock()
		if ctx.Err() != nil || r.isDrained() {
			r.mu.Unlock()
			return nil, "drained"
		}
		var best *runBackend
		var bestIndex int
		reason := "backend_unavailable"
		waiting := false
		now := time.Now()
		forced, _ := ctx.Value(placementKey{}).(string)
		var earliest time.Time
		var tail time.Duration
		duplicate, _ := ctx.Value(duplicatePlacementKey{}).(bool)
		if r.opts.specRun != nil && forced == "" && !duplicate {
			tail = r.tailThresholdLocked()
		}
		for offset := range r.backends {
			i := (r.nextBackend + offset) % len(r.backends)
			b := r.backends[i]
			if excluded[b.name] || b.disabled || forced != "" && forced != b.name {
				continue
			}
			if b.spec != nil {
				if !r.yieldAdmitted(b) && forced == "" {
					if reason != "budget" {
						reason = "yield_guard"
					}
					continue
				}
				basisCap, capped := r.basisCap(b.spec.Billing)
				if b.spec.Billing != "flat" && (b.budget != nil && b.spent >= *b.budget || capped && r.basisSpent[b.spec.Billing] >= basisCap || r.rentalRemaining(b, now) <= 0) {
					reason = "budget"
					continue
				}
				if tail > 0 && b.medianAttempt() > tail {
					continue
				}
				if now.Before(b.retryAt) {
					waiting = true
					if earliest.IsZero() || b.retryAt.Before(earliest) {
						earliest = b.retryAt
					}
					continue
				}
			} else if b.opts.prices() != (tokenPrices{}) && (b.budget != nil && b.spent >= *b.budget || r.spent >= r.opts.budget) {
				reason = "budget"
				continue
			}
			if !b.opts.allowPeak && b.opts.peak() {
				if reason != "budget" {
					reason = "peak"
				}
				continue
			}
			if b.active >= b.sessionLimit() {
				waiting = true
				continue
			}
			if best == nil || backendLessLoaded(b, best, now) {
				best, bestIndex = b, i
			}
		}
		if best != nil {
			if dequeued, _ := ctx.Value(queuedTaskKey{}).(*bool); dequeued != nil && !*dequeued {
				r.pendingTasks--
				*dequeued = true
			}
			best.active++
			r.nextBackend = (bestIndex + 1) % len(r.backends)
			r.mu.Unlock()
			return best, ""
		}
		if !waiting {
			r.mu.Unlock()
			return nil, reason
		}
		changed := r.backendChanged
		r.mu.Unlock()
		var timer *time.Timer
		var wake <-chan time.Time
		if !earliest.IsZero() {
			timer = time.NewTimer(time.Until(earliest))
			wake = timer.C
		}
		select {
		case <-wake:
		case <-changed:
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return nil, "error"
		case <-r.drained:
			if timer != nil {
				timer.Stop()
			}
			return nil, "drained"
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func backendLessLoaded(a, b *runBackend, now time.Time) bool {
	if a.spec != nil && b.spec != nil && a.spec.Priority != b.spec.Priority {
		return a.spec.Priority < b.spec.Priority
	}
	aCooling, bCooling := now.Before(a.retryAt), now.Before(b.retryAt)
	if aCooling != bCooling {
		return !aCooling
	}
	return float64(a.active)/a.weight < float64(b.active)/b.weight
}

func (r *runState) releaseBackend(b *runBackend, stats attemptStats) {
	outcome := stats.Outcome
	disabled := b.client.plan != nil && (b.client.plan.isLimited() || b.client.plan.recovery.failure() != nil)
	r.mu.Lock()
	stopAll := false
	b.active--
	b.disabled = b.disabled || disabled
	if b.spec != nil && !stats.Duplicate {
		if outcome != "backend_unavailable" && outcome != "backend_budget" && !stats.finished.IsZero() {
			b.attemptTimes = append(b.attemptTimes, stats.finished.Sub(stats.started))
			if len(b.attemptTimes) > 101 {
				b.attemptTimes = b.attemptTimes[1:]
			}
		}
		stopAll = r.recordSpecYield(b.name, outcome, b.spent, r.spent, true)
		if r.yieldBackends[b.name] != nil || r.yieldTotal != nil {
			r.logLocked(map[string]any{"event": "yield_sample", "backend": b.name, "outcome": outcome, "backend_spent": b.spent, "total_spent": r.spent})
		}
	}
	if outcome == "backend_unavailable" {
		b.retryAt = time.Now().Add(outageDelay(maxBackendFailures))
	} else if outcome == "accepted" {
		b.retryAt = time.Time{}
	}
	close(r.backendChanged)
	r.backendChanged = make(chan struct{})
	r.mu.Unlock()
	if stopAll {
		r.drain()
	}
}

func transientModelFailure(c completion, err error) bool {
	if errors.Is(err, errBackendUnavailable) || errors.Is(err, errPlanLimit) || errors.Is(err, errModelRetryExhausted) || errors.Is(err, errIncompleteSSE) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var h *planHTTPError
	if errors.As(err, &h) {
		return h.status == 429 || h.status >= 500
	}
	if c.HTTPStatus == 429 || c.HTTPStatus >= 500 {
		return true
	}
	var network net.Error
	var stream *planStreamError
	return errors.As(err, &network) || errors.As(err, &stream) && planServerCode(stream.code) ||
		strings.HasSuffix(err.Error(), " timeout") || err.Error() == "Responses endpoint unavailable"
}

func failoverOutcome(outcome string) bool {
	return outcome == "backend_budget" || outcome == "backend_unavailable"
}

func (r *runState) runPooledTask(ctx context.Context, lane int, j job, previous *resumeState) {
	r.mu.Lock()
	past := r.attemptResults[j.task.ID]
	r.mu.Unlock()
	var invalidAnswers rejectionStreak
	if previous != nil {
		invalidAnswers = previous.invalidAnswers[j.task.ID]
	}
	var fork *attemptFork
	if r.opts.specRun != nil && r.opts.attempts > 1 && r.opts.specRun.spec.Tasks.ForkAfterTurn > 0 {
		fork = &attemptFork{afterTurn: r.opts.specRun.spec.Tasks.ForkAfterTurn}
	}
	round, next := 1, 1
	coldRestarts := 0
	coldLimit := int(^uint(0) >> 1)
	if r.opts.specRun != nil && r.opts.specRun.spec.Pool.ColdRestarts != nil {
		coldLimit = *r.opts.specRun.spec.Pool.ColdRestarts
	}
	excluded := map[string]bool{}
	var from attemptStats
	// A packet conflict invalidates the accepted attempt for scheduling,
	// while its history and attempt number remain part of the journal.
	if previous != nil && previous.packetRetry[j.task.ID] {
		lastAccepted := -1
		for i, attempt := range past {
			next = max(next, attempt.ID+1)
			if attempt.Outcome == "accepted" {
				lastAccepted = i
			}
		}
		past = past[lastAccepted+1:]
	}
	for _, attempt := range past {
		next = max(next, attempt.ID+1)
		if attempt.Outcome == "accepted" || attempt.Outcome == "stuck_rejection" && !attempt.Forked {
			return
		}
		if attempt.Round < round {
			continue
		}
		round = attempt.Round
		if failoverOutcome(attempt.Outcome) {
			excluded[attempt.Backend] = true
			coldRestarts++
			from = attempt
		} else {
			round++
			clear(excluded)
			from = attemptStats{}
		}
	}
	if previous != nil {
		if interrupted, ok := previous.activeBackendAttempts[j.task.ID]; ok && interrupted.ID >= next {
			next, round = interrupted.ID+1, interrupted.Round
			from = interrupted
		}
	}
	for round <= r.opts.attempts && ctx.Err() == nil && !r.isDrained() {
		if coldRestarts > coldLimit {
			r.mu.Lock()
			r.taskStops[j.task.ID] = "cold_restart_limit"
			r.mu.Unlock()
			return
		}
		b, stop := r.acquireBackend(ctx, excluded)
		if b == nil {
			if r.opts.specRun == nil && len(excluded) > 0 && round < r.opts.attempts {
				round++
				clear(excluded)
				continue
			}
			if r.opts.specRun != nil && from.Outcome != "" && stop == "backend_unavailable" {
				stop = from.Outcome
			}
			if r.opts.specRun != nil || len(excluded) == 0 || stop == "budget" || stop == "drained" {
				r.mu.Lock()
				r.taskStops[j.task.ID] = stop
				r.mu.Unlock()
			}
			return
		}
		attemptCtx := context.WithValue(ctx, backendContextKey{}, b)
		attemptCtx = context.WithValue(attemptCtx, backendRoundKey{}, round)
		j.attempt = next
		if from.ID > 0 {
			event := "cache_cold_restart"
			if b.spec != nil {
				event = "cold_restart"
			}
			r.logAttempt(attemptCtx, map[string]any{"event": event, "task": j.task.ID, "lane": lane, "attempt": next, "from_attempt": from.ID, "from_backend": from.Backend, "reason": from.Outcome})
		}
		stats := r.runAttempt(attemptCtx, lane, j, &invalidAnswers, fork)
		r.releaseBackend(b, stats)
		next++
		if stats.Outcome == "accepted" || stats.Outcome == "stuck_rejection" && !stats.Forked {
			return
		}
		if failoverOutcome(stats.Outcome) {
			excluded[b.name] = true
			coldRestarts++
			if b.spec != nil {
				r.logAttempt(attemptCtx, map[string]any{"event": "backend_failover", "task": j.task.ID, "attempt": next - 1, "reason": stats.Outcome})
				if forced, _ := ctx.Value(placementKey{}).(string); forced != "" {
					r.mu.Lock()
					r.taskStops[j.task.ID] = stats.Outcome
					r.mu.Unlock()
					return
				}
			}
			from = stats
			continue
		}
		round++
		clear(excluded)
		from = attemptStats{}
	}
}

func backendReviewOutcome(err error) string {
	switch {
	case errors.Is(err, errBackendBudget), errors.Is(err, errRunBudget):
		return "backend_budget"
	case errors.Is(err, errBackendUnavailable):
		return "backend_unavailable"
	default:
		return ""
	}
}

type modelRetryChargeKey struct{}

func (r *runState) retryChargeContext(ctx context.Context, prices tokenPrices, peak bool, estimate float64) context.Context {
	b := backendFrom(ctx)
	if b == nil {
		return ctx
	}
	return context.WithValue(ctx, modelRetryChargeKey{}, func(out *completion) error {
		cost := prices.cost(out.Usage, peak)
		if out.Streamed && out.Usage == (Usage{}) {
			cost = estimate
		}
		out.retryCost += cost
		addUsage(&out.retryUsage, out.Usage)
		out.Usage, out.Streamed = Usage{}, false
		if cost == 0 {
			return nil
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		// Keep the original reservation for the next transport try. Charge
		// the failed try separately once it has produced billable output.
		b.spent += cost
		r.spent += cost
		r.checkFollowBudgetLocked(0)
		if b.budget != nil && b.spent+b.reserved > *b.budget {
			return errBackendBudget
		}
		if r.spent+r.reserved > r.opts.budget {
			return errRunBudget
		}
		return nil
	})
}

func chargeModelRetry(ctx context.Context, out *completion) error {
	if charge, ok := ctx.Value(modelRetryChargeKey{}).(func(*completion) error); ok {
		return charge(out)
	}
	return nil
}

func (r *runState) finishModelRequest(ctx context.Context, comp *completion, err error, prices tokenPrices, peak bool, estimate float64) float64 {
	cost := prices.cost(comp.Usage, peak)
	if err != nil && comp.Streamed && comp.Usage == (Usage{}) {
		cost = estimate
	}
	addUsage(&comp.Usage, comp.retryUsage)
	r.settleModel(ctx, estimate, comp.Usage, cost)
	return cost + comp.retryCost
}

func (r *runState) connectionCount() int {
	if len(r.backends) == 0 {
		return r.client.connectionCount()
	}
	connections := 0
	for _, b := range r.backends {
		connections += b.client.connectionCount()
	}
	return connections
}
