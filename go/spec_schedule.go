package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type backendSlots struct {
	mu           sync.Mutex
	active, warm int
	max          int
	changed      chan struct{}
}

func (g *backendSlots) update() {
	close(g.changed)
	g.changed = make(chan struct{})
}

func (g *backendSlots) acquire(ctx context.Context, continuation bool) (func(), error) {
	g.mu.Lock()
	if continuation {
		g.warm++
	}
	for ctx.Err() == nil && (g.active >= g.max || !continuation && g.warm > 0) {
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
		g.mu.Lock()
	}
	if continuation {
		g.warm--
	}
	if err := ctx.Err(); err != nil {
		g.update()
		g.mu.Unlock()
		return nil, err
	}
	g.active++
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		g.active--
		g.update()
		g.mu.Unlock()
	}, nil
}

func (b *runBackend) initSpecAdmission(r *runState) {
	b.slots = &backendSlots{max: b.opts.maxInflight, changed: make(chan struct{})}
	if a := b.spec.Admit; a != nil {
		switch a.Mode {
		case "refill":
			b.refill = newRefillGate(a.Target, a.Low, realAdmissionClock{}, nil)
			b.refill.qos = true
			b.refill.onClasses = func(e *refillEvent) {
				entry := map[string]any{"event": "refill", "size": e.size, "estimated_uncached_tokens": e.tokens, "priority_count": e.priority, "background_count": e.background}
				b.tag(entry)
				r.log(entry)
			}
		case "pulse":
			interval, _ := time.ParseDuration(a.Interval)
			b.pulse = newPulseGate(interval, a.TokenBudget, realAdmissionClock{}, func(size int, tokens int64, trigger string) {
				entry := map[string]any{"event": "pulse", "size": size, "estimated_uncached_tokens": tokens, "trigger": trigger}
				b.tag(entry)
				r.log(entry)
			})
		}
	}
}

func (b *runBackend) sessionLimit() int {
	if b.spec != nil {
		return b.spec.MaxSessions
	}
	return b.opts.maxInflight
}

func (r *runState) tailThresholdLocked() time.Duration {
	pool := r.opts.specRun.spec.Pool
	if pool.TailDrain == 0 || r.pendingTasks >= pool.TailDrain {
		return 0
	}
	var fastest time.Duration
	for _, b := range r.backends {
		if b.disabled || len(b.attemptTimes) == 0 {
			continue
		}
		p50 := b.medianAttempt()
		if fastest == 0 || p50 < fastest {
			fastest = p50
		}
	}
	return 3 * fastest
}

func (b *runBackend) medianAttempt() time.Duration {
	if len(b.attemptTimes) == 0 {
		return 0
	}
	samples := slices.Clone(b.attemptTimes)
	slices.Sort(samples)
	n := len(samples)
	return samples[(n-1)/2] + (samples[n/2]-samples[(n-1)/2])/2
}

type placementKey struct{}
type queuedTaskKey struct{}

func (r *runState) initSpecScheduler(previous *resumeState) {
	r.budgetChanged = make(chan struct{})
	r.basisSpent = map[string]float64{}
	r.basisReserved = map[string]float64{}
	r.yieldBackends = map[string]*yieldMonitor{}
	p := r.opts.specRun.spec.Policy
	if p != nil && p.Yield != nil {
		y := p.Yield
		o := runOptions{yieldGuard: true, yieldWindow: y.Window, yieldWarmupSubmits: y.Window, minAcceptRate: y.MinAcceptRate, maxUSDPerProblem: math.Inf(1)}
		if y.MaxUSDPerAccept != nil {
			o.maxUSDPerProblem = *y.MaxUSDPerAccept
		}
		if y.Scope == "total" || y.Scope == "both" {
			r.yieldTotal = newYieldMonitor(o)
		}
		if y.Scope == "per_backend" || y.Scope == "both" {
			for _, b := range r.backends {
				r.yieldBackends[b.name] = newYieldMonitor(o)
			}
		}
	}
	if previous != nil {
		for basis, cost := range previous.basisSpent {
			r.basisSpent[basis] = cost
		}
		for _, b := range r.backends {
			for _, d := range previous.attemptTimes[b.name] {
				b.attemptTimes = append(b.attemptTimes, d)
			}
			if len(b.attemptTimes) > 101 {
				b.attemptTimes = b.attemptTimes[len(b.attemptTimes)-101:]
			}
		}
		for _, entry := range previous.yieldPoints {
			r.recordSpecYield(entry.Backend, entry.Outcome, entry.BackendSpent, entry.TotalSpent, false)
		}
	}
}

func (r *runState) recordSpecYield(name, outcome string, backendSpent, totalSpent float64, log bool) bool {
	if outcome == "infra_error" {
		return false
	}
	stopAll := false
	for _, row := range []struct {
		name    string
		monitor *yieldMonitor
		spent   float64
	}{
		{name, r.yieldBackends[name], backendSpent}, {"total", r.yieldTotal, totalSpent},
	} {
		if row.monitor == nil {
			continue
		}
		row.monitor.record(outcome == "accepted", outcome, row.spent)
		snapshot, _, stopped := row.monitor.evaluate(row.spent, false)
		if stopped && log {
			entry := snapshot.event("yield_guard")
			entry["scope"], entry["backend"] = row.name, row.name
			r.logLocked(entry)
			if row.name == "total" {
				stopAll = true
			}
		}
	}
	return stopAll
}

func (r *runState) yieldAdmitted(b *runBackend) bool {
	if r.yieldTotal != nil && !r.yieldTotal.admitted() {
		return false
	}
	return r.yieldBackends[b.name] == nil || r.yieldBackends[b.name].admitted()
}

type canaryReceipt struct {
	Binary string `json:"binary_hash"`
	Spec   string `json:"spec_hash"`
}

func (s *specRun) receipt() canaryReceipt {
	return canaryReceipt{s.digests["binary"], s.digests["spec"]}
}

func (s *specRun) passedCanary(file string) bool {
	if file == "" {
		return false
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	var receipt canaryReceipt
	return strictJSON(raw, &receipt) == nil && receipt == s.receipt()
}

func (r *runState) splitCanary(jobs []job, tasks []task) ([]job, []job, error) {
	s := r.opts.specRun
	if s.spec.Policy == nil || s.spec.Policy.Canary == nil {
		return nil, jobs, nil
	}
	local := filepath.Join(r.opts.out, "canary-pass.json")
	if s.passedCanary(local) && !s.canaryOnly || !s.canaryOnly && s.passedCanary(s.canaryReceipt) {
		return nil, jobs, nil
	}
	n := s.spec.Policy.Canary.TasksPerBackend
	if len(tasks)/len(r.backends) < n {
		return nil, nil, fmt.Errorf("canary requires %d distinct tasks for %d backends, found %d", n*len(r.backends), len(r.backends), len(tasks))
	}
	r.canaryPins = map[string]string{}
	for i, b := range r.backends {
		for _, t := range tasks[i*n : (i+1)*n] {
			r.canaryPins[t.ID] = b.name
		}
	}
	var canary, bulk []job
	for _, j := range jobs {
		if r.canaryPins[j.task.ID] != "" {
			canary = append(canary, j)
		} else {
			bulk = append(bulk, j)
		}
	}
	return canary, bulk, nil
}

func (r *runState) evaluateCanary() error {
	s := r.opts.specRun
	if r.canaryPins == nil {
		return nil
	}
	if r.isDrained() {
		return fmt.Errorf("canary interrupted by drain")
	}
	report, err := readReport(r.opts.out)
	if err != nil {
		return err
	}
	policy := s.spec.Policy.Canary
	var failures []error
	for _, b := range r.backends {
		stats := report.Backends[b.name]
		rejections := maps.Clone(stats.Rejections)
		if rejections == nil {
			rejections = map[string]int{}
		}
		var turns []float64
		accepted := 0
		for id, name := range r.canaryPins {
			if name != b.name {
				continue
			}
			n := 0
			reason := "not_started"
			for _, attempt := range r.attemptResults[id] {
				n += attempt.Turns
				reason = attempt.Outcome
			}
			turns = append(turns, float64(n))
			if r.accepted[id] {
				accepted++
			} else {
				if r.taskStops[id] != "" {
					reason = r.taskStops[id]
				}
				if rejections[reason] == 0 {
					rejections[reason]++
				}
			}
		}
		rate := float64(accepted) / float64(len(turns))
		var per *float64
		cost := stats.USD + stats.APIEquivalentUSD
		if b.spec.Billing == "rental" {
			cost = time.Since(r.started).Hours() * b.spec.USDPerHour
		}
		if accepted > 0 {
			v := cost / float64(accepted)
			per = &v
		}
		median := medianNumber(turns)
		pass := accepted > 0 && rate >= policy.MinAcceptRate && (policy.MaxUSDPerAccept == nil || *per <= *policy.MaxUSDPerAccept)
		fmt.Fprintf(os.Stderr, "Canary %s: %d/%d accepted (%.1f%%), $/accepted %s, median turns %.1f, cache %.1f%%, median TTFT %s, rejections %v\n", b.name, accepted, len(turns), rate*100, formatNumber(per, "$%.6f"), median, stats.CacheHitPercent, formatNumber(stats.MedianTTFTMS, "%.1fms"), topRejections(rejections))
		if err := r.log(map[string]any{"event": "canary", "backend": b.name, "accepted": accepted, "tasks": len(turns), "accept_rate": rate, "usd_per_accept": per, "median_turns": median, "cache_hit_percent": stats.CacheHitPercent, "median_ttft_ms": stats.MedianTTFTMS, "rejections": rejections, "passed": pass}); err != nil {
			return err
		}
		if !pass {
			failures = append(failures, fmt.Errorf("canary failed on %s", b.name))
		}
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	receipt := s.receipt()
	raw, _ := json.Marshal(receipt)
	r.mu.Lock()
	err = r.syncJournal(map[string]any{"event": "canary_barrier_passed", "binary_hash": receipt.Binary, "spec_hash": receipt.Spec})
	r.mu.Unlock()
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(r.opts.out, "canary-pass.json"), append(raw, '\n'))
}

func formatNumber(value *float64, form string) string {
	if value == nil {
		return "n/a"
	}
	return fmt.Sprintf(form, *value)
}

func medianNumber(values []float64) float64 {
	slices.Sort(values)
	n := len(values)
	if n == 0 {
		return 0
	}
	return (values[n/2] + values[(n-1)/2]) / 2
}

func (r *runState) runSpecJobs(ctx context.Context, jobs []job, contexts map[string]context.Context, previous *resumeState, canary bool) {
	work := make(chan job)
	var wg sync.WaitGroup
	r.mu.Lock()
	r.pendingTasks = len(jobs)
	r.mu.Unlock()
	for lane := 1; lane <= min(r.opts.lanes, len(jobs)); lane++ {
		wg.Add(1)
		go func(lane int) {
			defer wg.Done()
			for j := range work {
				dequeued := false
				taskCtx := context.WithValue(contexts[j.task.ID], queuedTaskKey{}, &dequeued)
				if canary {
					taskCtx = context.WithValue(taskCtx, placementKey{}, r.canaryPins[j.task.ID])
				}
				r.runPooledTask(taskCtx, lane, j, previous)
				if !dequeued {
					r.mu.Lock()
					r.pendingTasks--
					r.mu.Unlock()
				}
			}
		}(lane)
	}
feed:
	for _, j := range jobs {
		select {
		case <-ctx.Done():
			break feed
		case <-r.drained:
			break feed
		case work <- j:
		}
	}
	close(work)
	wg.Wait()
}

func (r *runState) startSpecStatus(ctx context.Context, total int) func() {
	done, exited := make(chan struct{}), make(chan struct{})
	r.status(total, false)
	go func() {
		defer close(exited)
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				r.status(total, true)
			}
		}
	}()
	return func() { close(done); <-exited }
}

const duplicateIDPrefix = "~duplicate-"

func isDuplicateID(id string) bool { return strings.HasPrefix(id, duplicateIDPrefix) }

func (r *runState) runDuplicates(ctx context.Context, tasks []task, previous *resumeState) {
	if r.isDrained() || ctx.Err() != nil {
		return
	}
	rate := r.opts.specRun.spec.Policy.Duplicate.Rate
	dir := filepath.Join(r.opts.out, "duplicates")
	if err := os.MkdirAll(dir, 0700); err != nil {
		r.log(map[string]any{"event": "error", "error": err.Error()})
		return
	}
	for _, t := range tasks {
		if ctx.Err() != nil || r.isDrained() {
			return
		}
		if !r.accepted[t.ID] || !sampled(r.opts.specRun.seed()+"\x00duplicate", t.ID, rate) {
			continue
		}
		original := t.ID
		t.duplicateOf, t.ID = original, duplicateIDPrefix+original
		if len(r.attemptResults[t.ID]) > 0 {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, original+".json")); err == nil {
			continue
		}
		j := job{task: t, attempt: 1}
		if previous != nil {
			if interrupted, ok := previous.activeBackendAttempts[t.ID]; ok {
				j.attempt = interrupted.ID + 1
			}
		}
		excluded := map[string]bool{}
		if len(r.backends) > 1 {
			for _, a := range r.attemptResults[original] {
				if a.Outcome == "accepted" {
					excluded[a.Backend] = true
				}
			}
		}
		b, reason := r.acquireBackend(context.WithValue(ctx, duplicatePlacementKey{}, true), excluded)
		if b == nil {
			r.log(map[string]any{"event": "duplicate_end", "task": original, "outcome": reason})
			continue
		}
		attemptCtx := context.WithValue(ctx, backendContextKey{}, b)
		attemptCtx = context.WithValue(attemptCtx, backendRoundKey{}, 1)
		stats := r.runAttempt(attemptCtx, 1, j, nil, nil)
		r.releaseBackend(b, stats)
		r.logAttempt(attemptCtx, map[string]any{"event": "duplicate_end", "task": original, "outcome": stats.Outcome, "verdict": stats.Verdict})
	}
}

type duplicatePlacementKey struct{}

func (r *runState) writeDuplicate(t task, stats attemptStats, verdict, candidate string) error {
	body, err := json.Marshal(map[string]any{"id": t.duplicateOf, "backend": stats.Backend, "verdict": verdict, "candidate_sha256": digest(candidate)})
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(r.opts.out, "duplicates", t.duplicateOf+".json"), append(body, '\n'))
}

func topRejections(counts map[string]int) []string {
	keys := slices.Collect(maps.Keys(counts))
	slices.SortFunc(keys, func(a, b string) int {
		if counts[a] != counts[b] {
			return counts[b] - counts[a]
		}
		return strings.Compare(a, b)
	})
	var top []string
	for _, name := range keys[:min(3, len(keys))] {
		top = append(top, fmt.Sprintf("%s=%d", name, counts[name]))
	}
	return top
}
