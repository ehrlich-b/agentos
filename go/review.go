package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const reviewerPrompt = `You are reviewing a Lean proof. You cannot run Lean. Use the read-only grep, cat and ls tools to inspect the lane's sources. List concrete likely errors (unknown identifiers, wrong lemma names or argument order, type mismatches, tactic failures, missing imports), each with a line and a fix. End with VERDICT: likely-ok or VERDICT: likely-error.`

var reviewVerdict = regexp.MustCompile(`(?m)^VERDICT: (likely-ok|likely-error)\s*\z`)
var reviewTools = []any{
	toolSpec("cat", "Read a file", map[string]any{"path": map[string]any{"type": "string"}}, []string{"path"}),
	toolSpec("ls", "List a directory", map[string]any{"path": map[string]any{"type": "string"}}, []string{"path"}),
	toolSpec("grep", "Search sources recursively", map[string]any{"path": map[string]any{"type": "string"}, "pattern": map[string]any{"type": "string"}}, []string{"path", "pattern"}),
}

type candidateOccurrence struct {
	Lane    int    `json:"lane"`
	Attempt int    `json:"attempt"`
	Turn    int    `json:"turn"`
	Verdict string `json:"review_verdict"`
	Final   bool   `json:"final_submission"`
	Summary string `json:"summary,omitempty"`
}
type candidateMeta struct {
	Task        task                  `json:"task"`
	SHA         string                `json:"sha"`
	Occurrences []candidateOccurrence `json:"occurrences"`
}

func writeAtomic(name string, data []byte) error {
	return writeAtomicMode(name, data, 0600)
}

func writeAtomicMode(name string, data []byte, mode os.FileMode) error {
	return writeAtomicUsing(name, data, mode, os.Rename)
}

func writeAtomicUsing(name string, data []byte, mode os.FileMode, publish func(string, string) error) error {
	f, err := os.CreateTemp(filepath.Dir(name), ".agentos-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return publish(tmp, name)
}
func (r *runState) saveCandidate(t task, file string, occ candidateOccurrence) error {
	r.candidateMu.Lock()
	defer r.candidateMu.Unlock()
	dir := filepath.Join(r.opts.out, "candidates", t.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	sha := digest(file)
	fp := filepath.Join(dir, sha+".lean")
	mp := filepath.Join(dir, sha+".json")
	m := candidateMeta{Task: t, SHA: sha}
	if b, err := os.ReadFile(mp); err == nil {
		if err = json.Unmarshal(b, &m); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := writeAtomic(fp, []byte(file)); err != nil {
		return err
	}
	m.Occurrences = append(m.Occurrences, occ)
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(mp, append(b, '\n'))
}

type reviewOutput struct {
	bytes.Buffer
	truncated bool
}

func (b *reviewOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := 32768 - b.Len()
	if remaining < n {
		b.truncated = true
	}
	if remaining > 0 {
		if remaining > n {
			remaining = n
		}
		_, _ = b.Buffer.Write(p[:remaining])
	}
	return n, nil
}
func reviewRead(ctx context.Context, f *FS, call ToolCall) string {
	var a struct {
		Path    string `json:"path"`
		Pattern string `json:"pattern"`
	}
	if json.Unmarshal([]byte(call.Function.Arguments), &a) != nil {
		return "invalid tool arguments"
	}
	dir := f.w.workingDirectory()
	p := resolve(dir, a.Path)
	if p != "/work" && !strings.HasPrefix(p, "/work/") {
		return "path must be under /work"
	}
	var out string
	switch call.Function.Name {
	case "cat":
		v, ok := f.Read(p)
		if !ok {
			return "file not found"
		}
		out = v
	case "ls":
		es, e := f.List(p)
		if e != nil {
			return e.Error()
		}
		var b strings.Builder
		for _, v := range es {
			b.WriteString(v.name)
			if v.isDir {
				b.WriteString("/")
			}
			b.WriteByte('\n')
		}
		out = b.String()
	case "grep":
		if a.Pattern == "" {
			return "pattern required"
		}
		var b reviewOutput
		sh := NewShell(f)
		sh.grepCommand(ctx, "rg", []string{"--", a.Pattern, p}, strings.NewReader(""), &b, &b, dir)
		out = b.String()
		if b.truncated {
			out += "\n[output truncated]"
		}
	default:
		return "unknown tool"
	}
	if len(out) > 32768 {
		out = out[:32768] + "\n[output truncated]"
	}
	return out
}
func (r *runState) review(ctx context.Context, f *FS, t task, file string, lane, attempt, turn int, total *Usage, totalCost *float64) (string, string, error) {
	o, client := r.modelBackend(ctx)
	backend := backendFrom(ctx)
	// In long-start mode the request's first-token and idle timers bound
	// model waits. An overall review deadline could otherwise expire in the
	// middle of a protected first-token window.
	var done func()
	if o.longStart || o.provider == "sail" && o.sailTier == "flex" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		resume := pauseLaneWatchdog(ctx)
		done = func() { cancel(); resume() }
	} else {
		ctx, done = r.leanContext(ctx)
	}
	defer done()
	if client.plan != nil {
		// Each review has its own history and socket, separate from the worker
		// and from other reviews in the same attempt. Keep the attempt request
		// counter in ctx so the shared follow-up window still applies.
		ctx = context.WithValue(ctx, planCacheContextKey{}, newRunID())
		defer r.closePlanContext(ctx)
	}
	occ := candidateOccurrence{Lane: lane, Attempt: attempt, Turn: turn, Verdict: "unknown"}
	if err := r.saveReviewCandidate(t, file, occ); err != nil {
		return "", "unknown", err
	}
	taskJSON, _ := json.Marshal(t)
	messages := []Message{{Role: "system", Content: reviewerPrompt}, {Role: "user", Content: "Task skeleton: " + string(taskJSON) + "\nCandidate file:\n" + file}}
	if t.isRead() {
		messages = []Message{{Role: "system", Content: "Review the submitted answer against the task and available sources. End with VERDICT: likely-ok or VERDICT: likely-error."}, {Role: "user", Content: "Task: " + t.Prompt + "\nAnswer: " + file}}
	}
	var promptEstimate promptTracker
	verdict := "unknown"
	response := ""
	model := o.reviewModel
	if model == "" {
		model = o.model
	}
	priceOpts := o
	priceOpts.model = model
	for n := 1; n <= o.reviewMaxTurns; n++ {
		body := map[string]any{"model": model, "messages": messages, "tools": reviewTools, "tool_choice": "auto", "stream": true, "stream_options": map[string]any{"include_usage": true}, "max_tokens": o.reviewMaxTokens, "temperature": 1.0, "top_p": 1.0}
		o.setReasoningEffort(body, o.reviewEffort)
		r.laneState(lane, "waiting_model")
		var comp completion
		var admission admissionResult
		var err error
		var cost float64
		peak := o.peak()
		if o.specRun != nil {
			if peak && !o.allowPeak {
				return "", verdict, fmt.Errorf("peak gate")
			}
			comp, admission, cost, err = r.specModelRequest(ctx, body, &promptEstimate, priceOpts.prices(), peak, lane, t.ID, attempt, turn, n)
			r.laneState(lane, "waiting_tool")
		} else {
			if err := r.acquireModelSlot(ctx, nil); err != nil {
				return "", verdict, err
			}
			peak = o.peak()
			if peak && !o.allowPeak {
				r.releaseModelSlot()
				return "", verdict, fmt.Errorf("peak gate")
			}
			estimateBody := any(body)
			if client.plan != nil || o.provider == "sail" && o.sailTier == "flex" {
				estimateBody = planEstimateBody(body)
			}
			raw, _ := json.Marshal(estimateBody)
			estimate := priceOpts.prices().cost(Usage{PromptCacheMiss: int64(len(raw)), Completion: int64(o.reviewMaxTokens)}, peak)
			if err := r.reserveModel(ctx, estimate); err != nil {
				r.releaseModelSlot()
				if backend == nil && errors.Is(err, errRunBudget) {
					err = fmt.Errorf("budget gate")
				}
				return "", verdict, err
			}
			requestCtx := r.retryChargeContext(ctx, priceOpts.prices(), peak, estimate)
			comp, admission, err = r.modelRequestTracked(r.observeHTTP(requestCtx, lane, t.ID, attempt, turn, n), body, &promptEstimate, func() bool { return o.boxRate == 0 || r.reserve(0) })
			r.releaseModelSlot()
			r.laneState(lane, "waiting_tool")
			cost = r.finishModelRequest(ctx, &comp, err, priceOpts.prices(), peak, estimate)
		}
		total.Prompt += comp.Usage.Prompt
		total.PromptCacheHit += comp.Usage.PromptCacheHit
		total.PromptCacheMiss += comp.Usage.PromptCacheMiss
		total.Completion += comp.Usage.Completion
		total.Details.Reasoning += comp.Usage.Details.Reasoning
		*totalCost += cost
		r.mu.Lock()
		r.reviewerUsage.Prompt += comp.Usage.Prompt
		r.reviewerUsage.PromptCacheHit += comp.Usage.PromptCacheHit
		r.reviewerUsage.PromptCacheMiss += comp.Usage.PromptCacheMiss
		r.reviewerUsage.Completion += comp.Usage.Completion
		r.reviewerUsage.Details.Reasoning += comp.Usage.Details.Reasoning
		r.mu.Unlock()
		entry := map[string]any{"event": "reviewer_request", "provider": o.provider, "tier": o.sailTier, "lane": lane, "task": t.ID, "attempt": attempt, "turn": turn, "review_turn": n, "verdict": "pending", "usage": comp.Usage, "cost": cost, "latency_ms": comp.TotalMS, "first_token_ms": comp.FirstTokenMS, "http_status": comp.HTTPStatus, "finish_reason": comp.Finish, "retry_reasons": comp.RetryReasons}
		entry["model"] = model
		entry["retry_count"] = comp.RetryCount
		admission.addTo(entry)
		if client.plan != nil {
			r.addPlanJournal(entry, comp, lane, t.ID, turn)
		}
		if o.provider == "sail" && o.sailTier == "flex" {
			addFlexJournal(entry, comp)
		}
		if err != nil {
			if backend == nil && errors.Is(err, errPlanLimit) {
				r.drain()
				r.logAttempt(ctx, map[string]any{"event": "plan_limit", "lane": lane, "task": t.ID})
			}
			var he *planHTTPError
			if backend == nil && errors.As(err, &he) && (he.status == 403 || he.status == 503) {
				r.mu.Lock()
				if r.planFatal == nil {
					r.planFatal = err
				}
				r.mu.Unlock()
				r.drain()
			}
			entry["error"] = modelJournalError(comp.HTTPStatus, err)
			r.logAttempt(ctx, entry)
			if backend != nil && ctx.Err() == nil && transientModelFailure(comp, err) && !errors.Is(err, errBackendBudget) && !errors.Is(err, errRunBudget) {
				err = fmt.Errorf("%w: %v", errBackendUnavailable, err)
			}
			return "", verdict, err
		}
		response = comp.Message.Content
		if len(comp.Message.ToolCalls) == 0 && comp.Finish != "length" {
			if m := reviewVerdict.FindStringSubmatch(strings.TrimSpace(response)); m != nil {
				verdict = m[1]
			}
			entry["verdict"] = verdict
			r.logAttempt(ctx, entry)
			break
		}
		r.logAttempt(ctx, entry)
		if comp.Finish == "length" {
			break
		}
		messages = append(messages, comp.Message)
		for _, call := range comp.Message.ToolCalls {
			start := time.Now()
			result := reviewRead(ctx, f, call)
			r.logAttempt(ctx, map[string]any{"event": "tool", "lane": lane, "task": t.ID, "attempt": attempt, "turn": turn, "review_turn": n, "tool": call.Function.Name, "duration_ms": time.Since(start).Milliseconds()})
			messages = append(messages, Message{Role: "tool", ToolCallID: call.ID, Content: result})
		}
	}
	occ.Verdict = verdict
	if err := r.saveReviewCandidate(t, file, occ); err != nil {
		return "", verdict, err
	}
	r.logAttempt(ctx, map[string]any{"event": "review_verdict", "lane": lane, "task": t.ID, "attempt": attempt, "turn": turn, "sha": digest(file), "verdict": verdict})
	if response == "" {
		response = "review ended without a verdict"
	}
	return "Model review (not Lean):\n" + response, verdict, nil
}

func (r *runState) saveReviewCandidate(t task, file string, occ candidateOccurrence) error {
	if t.isRead() {
		return nil
	}
	return r.saveCandidate(t, file, occ)
}
