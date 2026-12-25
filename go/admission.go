package main

import (
	"context"
	"fmt"
	"time"
)

type admissionTimer interface{ Stop() bool }
type admissionClock interface {
	Now() time.Time
	AfterFunc(time.Duration, func()) admissionTimer
}
type realAdmissionClock struct{}

func (realAdmissionClock) Now() time.Time { return time.Now() }
func (realAdmissionClock) AfterFunc(d time.Duration, f func()) admissionTimer {
	return time.AfterFunc(d, f)
}

type requestClass string

const (
	priorityClass   requestClass = "priority"
	backgroundClass requestClass = "background"
)

type laneContextKey struct{}
type admissionResult struct {
	class           requestClass
	demoted         bool
	wait            time.Duration
	enabled         bool
	estimatedTokens int64
}

func (w admissionResult) addTo(entry map[string]any) {
	entry["class"] = w.class
	entry["fair_use_demoted"] = w.demoted
	if w.enabled {
		entry["gate_wait_ms"] = float64(w.wait) / float64(time.Millisecond)
		entry["estimated_uncached_prompt_tokens"] = w.estimatedTokens
	}
}
func (r *runState) modelRequest(ctx context.Context, body any, canRetry ...func() bool) (completion, admissionResult, error) {
	return r.modelRequestTracked(ctx, body, nil, canRetry...)
}
func (r *runState) modelRequestTracked(ctx context.Context, body any, tracker *promptTracker, canRetry ...func() bool) (completion, admissionResult, error) {
	ctx = nextChainRequest(ctx)
	_, client := r.modelBackend(ctx)
	refill, pulse := r.refill, r.pulse
	backend := backendFrom(ctx)
	lane, _ := ctx.Value(laneContextKey{}).(int)
	priority := r.opts.priorityLanes == 0 || lane <= r.opts.priorityLanes
	if backend != nil && backend.spec != nil {
		number, _ := ctx.Value(requestNumberKey{}).(uint64)
		priority = number > 1
		refill, pulse = backend.refill, backend.pulse
		resume := pauseLaneWatchdog(ctx)
		release, err := backend.slots.acquire(ctx, priority)
		resume()
		if err != nil {
			return completion{FirstTokenMS: -1}, admissionResult{}, err
		}
		defer release()
	}
	class, demoted := priorityClass, false
	if !priority {
		class = backgroundClass
	}
	if refill != nil && (backend == nil || backend.spec == nil) {
		class, demoted = refill.classify(lane, priority)
	}
	result := admissionResult{class: class, demoted: demoted}
	slotID, pinned := slotAffinityFrom(ctx)
	if r.opts.enginePriority || pinned {
		requestBody, ok := body.(map[string]any)
		if !ok {
			if !r.opts.enginePriority {
				return completion{FirstTokenMS: -1}, result, fmt.Errorf("slot affinity requires a request object")
			}
			return completion{FirstTokenMS: -1}, result, fmt.Errorf("engine priority requires a request object")
		}
		copyBody := make(map[string]any, len(requestBody)+2)
		for k, v := range requestBody {
			copyBody[k] = v
		}
		if r.opts.enginePriority {
			if class == priorityClass {
				copyBody["priority"] = 0
			} else {
				copyBody["priority"] = 1
			}
		}
		if pinned {
			copyBody["id_slot"] = slotID
		}
		body = copyBody
	}
	if pulse != nil || refill != nil {
		requestBody, _ := body.(map[string]any)
		messages, _ := requestBody["messages"].([]Message)
		if tracker == nil {
			tracker = &promptTracker{}
		}
		estimated := tracker.estimate(messages, requestBody["tools"])
		resumeWatchdog := pauseLaneWatchdog(ctx)
		var release func()
		var wait time.Duration
		var err error
		waitCtx, endWait := ctx, func() {}
		if r.plainBudget != nil {
			waitCtx, endWait = r.plainBudget.waitContext(ctx)
		}
		if refill != nil {
			release, wait, err = refill.acquire(waitCtx, estimated, class)
		} else {
			release, wait, err = pulse.Acquire(waitCtx, estimated)
		}
		if err != nil && r.plainBudget != nil && r.plainBudget.intake.Err() != nil {
			err = errRunBudget
		}
		endWait()
		resumeWatchdog()
		result.enabled, result.wait, result.estimatedTokens = true, wait, estimated
		if err != nil {
			return completion{FirstTokenMS: -1}, result, err
		}
		defer release()
		tracker.previous = len(messages)
		c, err := client.request(ctx, body, canRetry...)
		if refill != nil && priority {
			usage := c.Usage
			if bill, _ := ctx.Value(plainBillingKey{}).(*plainBilling); bill != nil {
				usage = bill.usage
			}
			refill.charge(lane, usage.Completion)
		}
		return c, result, err
	}
	c, err := client.request(ctx, body, canRetry...)
	return c, result, err
}
