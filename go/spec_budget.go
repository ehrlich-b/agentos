package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

type specBillingKey struct{}
type attemptCostsKey struct{}

type billingRequest struct {
	run      *runState
	backend  *runBackend
	prices   tokenPrices
	peak     bool
	estimate float64
	active   string
	cost     float64
	err      error
}

func (r *runState) startBilling(ctx context.Context, prices tokenPrices, peak bool, estimate float64) (context.Context, *billingRequest) {
	b := backendFrom(ctx)
	if b == nil || b.spec == nil || !oneOf(b.spec.Billing, "metered", "plan") {
		return ctx, nil
	}
	bill := &billingRequest{run: r, backend: b, prices: prices, peak: peak, estimate: estimate}
	ctx = context.WithValue(ctx, specBillingKey{}, bill)
	ctx = context.WithValue(ctx, modelRetryChargeKey{}, func(out *completion) error {
		if err := bill.finish(out.Usage); err != nil {
			return err
		}
		addUsage(&out.retryUsage, out.Usage)
		out.Usage, out.Streamed = Usage{}, false
		return nil
	})
	return ctx, bill
}

func billingFrom(ctx context.Context) *billingRequest {
	bill, _ := ctx.Value(specBillingKey{}).(*billingRequest)
	return bill
}

func (r *runState) syncJournal(entry map[string]any) error {
	if err := r.logLocked(entry); err != nil {
		return err
	}
	if err := r.journal.Sync(); err != nil {
		r.journalErr = fmt.Errorf("sync journal: %w", err)
	}
	return r.journalErr
}

func (q *billingRequest) start(ctx context.Context, entry map[string]any) error {
	if err := q.finish(Usage{}); err != nil {
		return err
	}
	r, b := q.run, q.backend
	amount := q.estimate
	for {
		r.mu.Lock()
		if err := ctx.Err(); err != nil {
			r.mu.Unlock()
			return err
		}
		basis := b.spec.Billing
		cap, capped := r.basisCap(basis)
		basisSpent, basisReserved := r.basisSpent[basis], r.basisReserved[basis]
		if b.budget != nil && b.spent+amount > *b.budget || capped && basisSpent+amount > cap {
			r.mu.Unlock()
			return errBackendBudget
		}
		if (b.budget == nil || b.spent+b.reserved+amount <= *b.budget) && (!capped || basisSpent+basisReserved+amount <= cap) {
			entry["reservation"], entry["billing"] = amount, basis
			if err := r.syncJournal(entry); err != nil {
				r.mu.Unlock()
				return err
			}
			b.reserved += amount
			r.basisReserved[basis] += amount
			q.active = str(entry["id"])
			r.mu.Unlock()
			return nil
		}
		changed := r.budgetChanged
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

func (r *runState) basisCap(basis string) (float64, bool) {
	if r.opts.specRun == nil || r.opts.specRun.spec.Policy == nil {
		return 0, false
	}
	cap, ok := r.opts.specRun.spec.Policy.Budgets[basis]
	return cap, ok
}

func (q *billingRequest) finish(usage Usage) error {
	if q.active == "" {
		return q.err
	}
	cost := q.estimate
	confirmed := usage.Prompt > 0 && usage.PromptCacheHit >= 0 && usage.PromptCacheMiss >= 0 && usage.Completion >= 0
	if confirmed {
		priced := usage
		priced.PromptCacheMiss = max(priced.PromptCacheMiss, priced.Prompt-priced.PromptCacheHit)
		priced.Completion = max(priced.Completion, priced.Details.Reasoning)
		cost = q.prices.cost(priced, q.peak)
	}
	return q.settle(cost, usage, confirmed)
}

func (q *billingRequest) settle(cost float64, usage Usage, confirmed bool) error {
	if q.active == "" {
		return q.err
	}
	r, b := q.run, q.backend
	r.mu.Lock()
	defer r.mu.Unlock()
	basis := b.spec.Billing
	entry := map[string]any{"event": "billing_settlement", "id": q.active, "billing": basis, "cost": cost, "usage": usage, "confirmed": confirmed}
	b.tag(entry)
	if err := r.syncJournal(entry); err != nil {
		q.err = err
		return err
	}
	b.reserved = math.Max(0, b.reserved-q.estimate)
	r.basisReserved[basis] = math.Max(0, r.basisReserved[basis]-q.estimate)
	b.spent += cost
	r.spent += cost
	r.basisSpent[basis] += cost
	q.cost += cost
	q.active = ""
	close(r.budgetChanged)
	r.budgetChanged = make(chan struct{})
	if cost > q.estimate && b.spec.Provider != "openai-plan" {
		b.disabled = true
		q.err = fmt.Errorf("%w: %s confirmed usage exceeded its enforceable reservation", errBackendUnavailable, b.name)
	}
	return q.err
}

func (r *runState) rentalRemaining(b *runBackend, now time.Time) time.Duration {
	if b.spec == nil || b.spec.Billing != "rental" {
		return time.Duration(math.MaxInt64)
	}
	limit := *b.budget
	if cap, ok := r.basisCap("rental"); ok {
		totalRate := 0.0
		for _, other := range r.backends {
			if other.spec != nil && other.spec.Billing == "rental" {
				totalRate += other.spec.USDPerHour
			}
		}
		if totalRate > 0 {
			limit = min(limit, cap*b.spec.USDPerHour/totalRate)
		}
	}
	seconds := limit / b.spec.USDPerHour * 3600
	if seconds >= float64(math.MaxInt64)/float64(time.Second) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(seconds*float64(time.Second)) - now.Sub(r.started)
}

func rejectedBeforeBilling(status int) bool {
	// A clear client rejection did not start inference. A timeout or server
	// failure may have done work even when no stream bytes came back.
	return status >= 400 && status < 500 && status != 408
}

func (r *runState) specModelRequest(ctx context.Context, body map[string]any, tracker *promptTracker, prices tokenPrices, peak bool, lane int, task string, attempt, turn, reviewTurn int) (completion, admissionResult, float64, error) {
	b := backendFrom(ctx)
	if b == nil || b.spec == nil {
		panic("spec model request requires a backend pin")
	}
	applyWireExtras(body, b.spec)
	_, client := r.modelBackend(ctx)
	boundedBody := any(body)
	if client.plan != nil || b.opts.provider == "sail" && b.opts.sailTier == "flex" {
		if wire, ok := planEstimateBody(body).(map[string]any); ok {
			applyWireExtras(wire, b.spec)
			// Include the bounded overhead of transport-owned options.
			wire["prompt_cache_key"] = strings.Repeat("0", 64)
			wire["previous_response_id"] = strings.Repeat("0", 128)
			boundedBody = wire
		}
	}
	raw, err := json.Marshal(boundedBody)
	if err != nil {
		return completion{}, admissionResult{}, 0, err
	}
	tokens, _ := body["max_tokens"].(int)
	if (len(raw)+3)/4+b.outputBound(tokens) > b.contextLimit() {
		return completion{}, admissionResult{}, 0, fmt.Errorf("task %s exceeds backend %s context room", task, b.name)
	}
	estimate := r.modelEstimateForPrices(prices, b, raw, tokens, peak)
	ctx, bill := r.startBilling(ctx, prices, peak, estimate)
	if b.spec.Billing == "rental" {
		remaining := r.rentalRemaining(b, time.Now())
		if remaining <= 0 {
			return completion{}, admissionResult{}, 0, errBackendBudget
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, remaining, errBackendBudget)
		defer cancel()
	}
	ctx = context.WithValue(ctx, wireSettingsKey{}, b.spec)
	comp, admission, err := r.modelRequestTracked(r.observeHTTP(ctx, lane, task, attempt, turn, reviewTurn), body, tracker)
	if errors.Is(context.Cause(ctx), errBackendBudget) {
		err = errBackendBudget
	}
	var cost float64
	if bill != nil {
		err = errors.Join(err, bill.finish(comp.Usage))
		cost = bill.cost
		if costs, _ := ctx.Value(attemptCostsKey{}).(map[string]float64); costs != nil {
			costs[b.spec.Billing] += cost
		}
	}
	addUsage(&comp.Usage, comp.retryUsage)
	r.mu.Lock()
	addUsage(&r.usage, comp.Usage)
	r.mu.Unlock()
	return comp, admission, cost, err
}

func (r *runState) modelEstimateForPrices(prices tokenPrices, b *runBackend, raw []byte, tokens int, peak bool) float64 {
	prices.uncached = max(prices.uncached, prices.cached)
	return prices.cost(Usage{PromptCacheMiss: int64(len(raw)), Completion: int64(b.outputBound(tokens))}, peak)
}

type reservationRecord struct {
	Event, ID, Backend, Billing string
	Reservation                 *float64
	Cost                        float64
}

// The start record and reservation are a single durable write. A missing
// settlement therefore retains the full reservation even after repeated crashes.
func applyReservationRecord(active map[string]reservationRecord, record reservationRecord) (*reservationRecord, error) {
	switch {
	case record.Event == "http_attempt_start" && record.Reservation != nil:
		if _, exists := active[record.ID]; exists || record.ID == "" || record.Backend == "" || *record.Reservation < 0 || !oneOf(record.Billing, "metered", "plan") {
			return nil, fmt.Errorf("invalid reservation for request %q", record.ID)
		}
		active[record.ID] = record
	case record.Event == "billing_settlement":
		start, exists := active[record.ID]
		if !exists || start.Backend != record.Backend || start.Billing != record.Billing || record.Cost < 0 {
			return nil, fmt.Errorf("invalid settlement for request %q", record.ID)
		}
		delete(active, record.ID)
		return &record, nil
	}
	return nil, nil
}

type wireSettingsKey struct{}

func wireSettingsFrom(ctx context.Context) *backendSpec {
	spec, _ := ctx.Value(wireSettingsKey{}).(*backendSpec)
	return spec
}

func applyWireExtras(body map[string]any, spec *backendSpec) {
	for name, value := range spec.ExtraBody {
		body[name] = value
	}
	if spec.DPRank != nil {
		body["data_parallel_rank"] = *spec.DPRank
	}
}
