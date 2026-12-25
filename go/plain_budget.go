package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
)

func (o runOptions) validateBudgetDrain(tasks []task) error {
	if o.budgetDrainGrace < 0 {
		return fmt.Errorf("--budget-drain-grace must be nonnegative")
	}
	if o.budgetDrainGrace == 0 {
		return nil
	}
	p := o.prices()
	if o.specRun != nil || o.backendsFile != "" || o.boxRate != 0 ||
		o.provider == "openai-plan" || o.provider == "sail" && o.sailTier == "flex" ||
		o.budget <= 0 || p == (tokenPrices{}) || o.checkMode != "lean" {
		return fmt.Errorf("--budget-drain-grace requires a plain single-backend token-priced Lean proof run with a positive budget")
	}
	for _, t := range tasks {
		if t.isRead() || t.generatesRows() {
			return fmt.Errorf("--budget-drain-grace does not support task %s of kind %s", t.ID, t.Kind)
		}
	}
	return nil
}

type plainBudgetDrain struct {
	stopIntake context.CancelCauseFunc
	cancelWork context.CancelCauseFunc
	intake     context.Context
	deadline   *time.Timer
}

// waitContext ends an admission wait at the budget stop while leaving an
// already-issued HTTP call, and its subsequent Lean checks, on the work context.
func (d *plainBudgetDrain) waitContext(ctx context.Context) (context.Context, func()) {
	wait, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(d.intake, func() { cancel(context.Cause(d.intake)) })
	return wait, func() { stop(); cancel(nil) }
}

func (r *runState) stopForPlainBudgetLocked(entry map[string]any, estimate float64) {
	d := r.plainBudget
	d.stopIntake(errRunBudget)
	r.drainOnce.Do(func() { close(r.drained) })
	deadline := time.Now().Add(r.opts.budgetDrainGrace)
	d.deadline = time.AfterFunc(time.Until(deadline), func() { d.cancelWork(errRunBudget) })
	_ = r.syncJournal(map[string]any{
		"event": "budget_gate", "error": "budget gate", "lane": entry["lane"],
		"task": entry["task"], "attempt": entry["attempt"], "turn": entry["turn"], "try": entry["try"],
		"spent": r.spent, "reserved": r.reserved, "estimate": estimate, "budget": r.opts.budget,
		"deadline": deadline.UTC().Format(time.RFC3339Nano),
	})
}

type plainBillingKey struct{}

var errPlainReservationChanged = errors.New("pending HTTP reservation no longer fits the run budget")

// A turn can make several transport tries. A reservation may precede the
// transport start record while waiting for a shared permit.
type plainBilling struct {
	run      *runState
	task     string
	lane     int
	attempt  int
	turn     int
	prices   tokenPrices
	peak     bool
	estimate float64
	cost     float64
	usage    Usage
	pending  bool
	active   map[string]any
}

// admit reserves the estimate. A non-nil entry also journals the transport
// start, revalidating any pending reservation under the same lock.
func (b *plainBilling) admit(ctx context.Context, try int, entry map[string]any) error {
	r := b.run
	resume := pauseLaneWatchdog(ctx)
	defer resume()
	for {
		r.mu.Lock()
		if r.plainBudget.intake.Err() != nil {
			r.mu.Unlock()
			return errRunBudget
		}
		if err := ctx.Err(); err != nil {
			r.mu.Unlock()
			return err
		}
		if r.spent+b.estimate > r.opts.budget {
			r.stopForPlainBudgetLocked(map[string]any{
				"task": b.task, "lane": b.lane, "attempt": b.attempt, "turn": b.turn, "try": try,
			}, b.estimate)
			r.mu.Unlock()
			return errRunBudget
		}
		if err := b.checkPendingLocked(); err != nil {
			r.mu.Unlock()
			return err
		}
		if b.pending || r.spent+r.reserved+b.estimate <= r.opts.budget {
			if entry != nil {
				entry["reservation"], entry["billing"], entry["backend"] = b.estimate, "metered", "default"
				if err := r.syncJournal(entry); err != nil {
					r.mu.Unlock()
					return err
				}
				b.active = map[string]any{"id": entry["id"], "task": entry["task"], "lane": entry["lane"],
					"attempt": entry["attempt"], "turn": entry["turn"], "try": entry["try"]}
			}
			if !b.pending {
				r.reserved += b.estimate
			}
			b.pending = entry == nil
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
		case <-r.plainBudget.intake.Done():
			return errRunBudget
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// admitPending checks the aggregate again when the shared permits are available.
// An earlier settlement may have consumed part of the pending reservations.
func (b *plainBilling) admitPending(ctx context.Context, pacer *httpPacer) (time.Duration, error) {
	r := b.run
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.plainBudget.intake.Err() != nil {
		return 0, errRunBudget
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := b.checkPendingLocked(); err != nil {
		return 0, err
	}
	_, delay := pacer.admit()
	return delay, nil
}

func (b *plainBilling) checkPendingLocked() error {
	r := b.run
	if !b.pending || r.spent+r.reserved <= r.opts.budget {
		return nil
	}
	// Give another waiter a chance to use the available budget. The
	// caller releases its shared permits before reserving again.
	b.pending = false
	b.releaseLocked(Usage{}, 0)
	return errPlainReservationChanged
}

func (b *plainBilling) releasePending() {
	if !b.pending {
		return
	}
	r := b.run
	r.mu.Lock()
	defer r.mu.Unlock()
	b.pending = false
	b.releaseLocked(Usage{}, 0)
}

func (b *plainBilling) releaseLocked(usage Usage, cost float64) {
	r := b.run
	r.settleLocked(b.estimate, usage, cost)
	// Rounding from removing differently sized reservations can leave a
	// negative remainder. Keep an empty pool at zero.
	r.reserved = math.Max(0, r.reserved)
}

func (b *plainBilling) settle(status int, c completion) error {
	entry := b.active
	b.active = nil
	usage := c.Usage
	valid := usage.Prompt >= 0 && usage.PromptCacheHit >= 0 &&
		usage.PromptCacheMiss >= 0 && usage.Completion >= 0 && usage.Details.Reasoning >= 0
	confirmed := c.usageComplete && valid
	cost := b.estimate
	if !confirmed && rejectedBeforeBilling(status) {
		cost, confirmed = 0, true
	} else if valid {
		priced := usage
		priced.PromptCacheMiss = max(priced.PromptCacheMiss, priced.Prompt-priced.PromptCacheHit)
		priced.Completion = max(priced.Completion, priced.Details.Reasoning)
		observed := b.prices.cost(priced, b.peak)
		if confirmed {
			cost = observed
		} else {
			cost = max(cost, observed)
		}
	}
	r := b.run
	r.mu.Lock()
	defer r.mu.Unlock()
	entry["event"], entry["cost"], entry["usage"], entry["confirmed"] = "billing_settlement", cost, usage, confirmed
	entry["billing"], entry["backend"] = "metered", "default"
	err := r.syncJournal(entry)
	b.releaseLocked(usage, cost)
	b.cost += cost
	addUsage(&b.usage, usage)
	return err
}
