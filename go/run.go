package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

type task struct {
	ID      string          `json:"id"`
	Project string          `json:"project"`
	Path    string          `json:"path"`
	File    string          `json:"file"`
	Decl    string          `json:"decl"`
	Sources json.RawMessage `json:"sources"`
	Notes   json.RawMessage `json:"notes"`
}
type job struct {
	task    task
	attempt int
}
type runOptions struct {
	command                                                               string
	provider, sailTier, price                                             string
	priceTable                                                            tokenPrices
	priceSet, longStart                                                   bool
	tasks, image, out, model, effort, leanURL, ssh, keyFile, baseURL      string
	resume, dedupeFile                                                    string
	nodeSecretFile, checkMode, reviewEffort                               string
	reviewMaxTokens, reviewMaxTurns                                       int
	lanes, attempts, maxTokens, maxTurns, maxInflight                     int
	budget, boxRate                                                       float64
	allowPeak, searchTool                                                 bool
	modelHTTP, nodeHTTP                                                   *http.Client
	firstTokenTimeout, streamIdleTimeout                                  time.Duration
	stallTimeout, leanTimeout                                             time.Duration
	modelRetryMax                                                         time.Duration
	drainFile                                                             string
	metricsAddr                                                           string
	admitTarget, admitLow, priorityLanes                                  int
	priorityTokS                                                          float64
	enginePriority                                                        bool
	admitPulse                                                            time.Duration
	admitPulseTokens                                                      int64
	drainSignal                                                           <-chan os.Signal
	rejectionWarn, rejectionStop, yieldWarmupSubmits, yieldWindow, canary int
	yieldWarmupUSD, maxUSDPerProblem, minAcceptRate                       float64
	yieldGuard                                                            bool
}

const systemPrompt = `You are a Lean 4 proof engineer in an AgentOS virtual machine. Work in /work/tauceti; sources and Mathlib are under /work. The shell is virtual: lake, lean, elan, Python and Perl are unavailable. Use edit_file and lean_check on the assigned file; scratch files cannot be checked. Only change the assigned proof; keep its prefix and signature byte-identical. Do not use sorry, admit, unsafe features, commands, additional declarations, imports, macros or axioms. Proof-local have statements can decompose the goal. Never consume a hypothesis solely to silence a linter; report each unused hypothesis in the finish summary so the statement can be fixed. Prefer named Mathlib lemmas over hand computation. After a successful check, make a short proof-golf pass; check any edited proof again before finish. Only declarations imported by the fixed prefix or declared earlier are available; finding source elsewhere does not import it. Earlier declarations containing sorry cannot be dependencies of an accepted proof: sorryAx is rejected. Search narrowly by subject and path; broad searches hit limits. Make small, testable steps and check early; do not spend the entire response reasoning without a tool call. Fix Lean errors and region warnings. If a promising approach depends on unavailable imports or sorryAx, seek an independent proof. When the proof is ready and lean_check accepts, call finish with status proved; if you cannot solve it, call finish with status stuck and explain the obstacle.`

var toolSpecs = []any{
	toolSpec("bash", "Run a virtual shell command", map[string]any{"command": map[string]any{"type": "string"}}, []string{"command"}),
	toolSpec("edit_file", "Replace exactly one occurrence", map[string]any{"path": map[string]any{"type": "string"}, "old_string": map[string]any{"type": "string"}, "new_string": map[string]any{"type": "string"}}, []string{"path", "old_string", "new_string"}),
	toolSpec("lean_check", "Check the target proof", map[string]any{"path": map[string]any{"type": "string"}}, nil),
	toolSpec("finish", "Finish this attempt", map[string]any{"status": map[string]any{"type": "string", "enum": []string{"proved", "stuck"}}, "summary": map[string]any{"type": "string"}}, []string{"status", "summary"}),
}

func toolSpec(name, description string, properties map[string]any, required []string) any {
	if required == nil {
		required = []string{} // DeepSeek rejects "required": null
	}
	return map[string]any{"type": "function", "function": map[string]any{"name": name, "description": description, "parameters": map[string]any{"type": "object", "properties": properties, "required": required}}}
}

var binaryCommit = "dev"

func timestamp() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }
func newRunID() string {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

type attemptStats struct {
	started         time.Time
	finished        time.Time
	Outcome         string  `json:"outcome"`
	Turns           int     `json:"turns"`
	Usage           Usage   `json:"usage"`
	Cost            float64 `json:"cost"`
	WallMS          int64   `json:"wall_ms"`
	LeanChecks      int     `json:"lean_checks"`
	LastLeanOutcome string  `json:"last_lean_outcome"`
	lastLeanAt      time.Time
}

type runState struct {
	metrics         *metricsRegistry
	stateMu         sync.Mutex
	laneStates      []string
	opts            runOptions
	runID           string
	secret          string
	nodeSecret      string
	attemptResults  map[string][]attemptStats
	client          *modelClient
	refill          *refillGate
	pulse           *pulseGate
	world           *World
	mu              sync.Mutex
	journal         *os.File
	journalErr      error
	planFatal       error
	spent, reserved float64
	budgetChanged   chan struct{}
	accepted        map[string]bool
	cancel          map[string]context.CancelFunc
	busy            int
	usage           Usage
	census          map[string]int
	candidateMu     sync.Mutex
	reviewerUsage   Usage
	checkMu         sync.Mutex
	checks          map[string]*checkWait
	started         time.Time
	admission       chan struct{}
	drained         chan struct{}
	drainOnce       sync.Once
}

func (r *runState) laneState(lane int, state string) {
	if r.metrics == nil {
		return
	}
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if lane < 1 || lane > len(r.laneStates) {
		return
	}
	r.laneStates[lane-1] = state
	counts := map[string]int{"idle": 0, "busy": 0, "waiting_model": 0, "waiting_tool": 0, "backoff": 0}
	for _, v := range r.laneStates {
		counts[v]++
	}
	for k, v := range counts {
		r.metrics.set("agentos_lanes", float64(v), "state", k)
	}
}

type metricLaneStateKey struct{}

func withMetricLaneState(ctx context.Context, fn func(string)) context.Context {
	return context.WithValue(ctx, metricLaneStateKey{}, fn)
}
func metricLaneState(ctx context.Context, state string) {
	if fn, ok := ctx.Value(metricLaneStateKey{}).(func(string)); ok {
		fn(state)
	}
}

func (r *runState) drain() {
	r.drainOnce.Do(func() { close(r.drained); r.log(map[string]any{"event": "drain"}) })
}

func (r *runState) isDrained() bool {
	select {
	case <-r.drained:
		return true
	default:
		return false
	}
}

type checkWait struct {
	done   chan struct{}
	result checkResult
	err    error
}

func redactValue(v any, secret string) any {
	if secret == "" {
		return v
	}
	// Normalize typed structs and slices too: model messages and tool calls are
	// not necessarily maps, but may contain the credential in any string.
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var normalized any
	if json.Unmarshal(b, &normalized) != nil {
		return nil
	}
	return redactJSONValue(normalized, secret)
}
func redactJSONValue(v any, secret string) any {
	switch x := v.(type) {
	case string:
		return strings.ReplaceAll(x, secret, "[redacted]")
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, value := range x {
			out[strings.ReplaceAll(k, secret, "[redacted]")] = redactJSONValue(value, secret)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, value := range x {
			out[i] = redactJSONValue(value, secret)
		}
		return out
	default:
		return v
	}
}
func (r *runState) log(v any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.journalErr != nil {
		return r.journalErr
	}
	entry, ok := v.(map[string]any)
	if !ok {
		r.journalErr = fmt.Errorf("invalid journal entry")
		return r.journalErr
	}
	entry["ts"] = timestamp()
	entry["run"] = r.runID
	value := redactValue(redactValue(entry, r.secret), r.nodeSecret)
	if r.client != nil && r.client.plan != nil {
		value = r.client.plan.auth.redact(value)
	}
	b, err := json.Marshal(value)
	if err == nil {
		b = append(b, '\n')
		var n int
		n, err = r.journal.Write(b)
		if err == nil && n != len(b) {
			err = io.ErrShortWrite
		}
	}
	if err != nil {
		r.journalErr = fmt.Errorf("journal: %w", err)
	} else if r.metrics != nil {
		var decoded map[string]any
		if json.Unmarshal(b, &decoded) == nil {
			r.metrics.recordJournal(decoded, isDeepSeek(r.opts.baseURL))
		}
	}
	return r.journalErr
}

// observeHTTP journals one start and one terminal record per transport attempt.
func (r *runState) observeHTTP(ctx context.Context, lane int, task string, attempt, turn, reviewTurn int) context.Context {
	return context.WithValue(ctx, httpAttemptContextKey{}, httpAttemptObserver(func(start bool, id string, try int, at time.Time, status int, outcome string, sent, received int64) error {
		v := map[string]any{"provider": r.opts.provider, "tier": r.opts.sailTier, "event": "http_attempt", "id": id, "lane": lane, "task": task, "attempt": attempt, "turn": turn, "try": try, "start": at.UTC().Format(time.RFC3339Nano)}
		if reviewTurn > 0 {
			v["review_turn"] = reviewTurn
		}
		if start {
			v["event"], v["phase"] = "http_attempt_start", "start"
		} else {
			v["phase"], v["end"], v["outcome"] = "end", time.Now().UTC().Format(time.RFC3339Nano), outcome
			v["status"], v["bytes_sent"], v["bytes_received"] = status, sent, received
		}
		return r.log(v)
	}))
}
func (r *runState) reserve(amount float64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.opts.boxRate > 0 && r.opts.provider != "openai-plan" {
		return time.Since(r.started).Seconds()*r.opts.boxRate/3600 < r.opts.budget
	}
	if r.spent+r.reserved+amount > r.opts.budget {
		return false
	}
	r.reserved += amount
	return true
}

// reserveGenerate waits when only in-flight reservations prevent admission.
// Settled spending cannot decrease, so an individually unaffordable request
// still fails immediately. Waiting lanes wake on settlement or cancellation.
func (r *runState) reserveGenerate(ctx context.Context, amount float64) bool {
	for {
		r.mu.Lock()
		if ctx.Err() != nil {
			r.mu.Unlock()
			return false
		}
		if r.opts.boxRate > 0 && r.opts.provider != "openai-plan" {
			ok := time.Since(r.started).Seconds()*r.opts.boxRate/3600 < r.opts.budget
			r.mu.Unlock()
			return ok
		}
		if r.spent+r.reserved+amount <= r.opts.budget {
			r.reserved += amount
			r.mu.Unlock()
			return true
		}
		if r.spent+amount > r.opts.budget || r.reserved <= 0 {
			r.mu.Unlock()
			return false
		}
		if r.budgetChanged == nil {
			r.budgetChanged = make(chan struct{})
		}
		changed := r.budgetChanged
		r.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return false
		}
	}
}
func (r *runState) settle(amount float64, u Usage, cost float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.opts.boxRate == 0 || r.opts.provider == "openai-plan" {
		r.reserved -= amount
		r.spent += cost
		if r.budgetChanged != nil {
			close(r.budgetChanged)
			r.budgetChanged = nil
		}
	}
	r.usage.PromptCacheHit += u.PromptCacheHit
	r.usage.PromptCacheMiss += u.PromptCacheMiss
	r.usage.Completion += u.Completion
}

const defaultLeanTimeout = 30 * time.Minute

func nodeHTTPError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	status := fmt.Sprintf("HTTP %d", resp.StatusCode)
	if resp.StatusCode == http.StatusUnauthorized {
		status += " Unauthorized"
	}
	body := strings.TrimSpace(string(b))
	if body == "" {
		return fmt.Errorf("node: %s", status)
	}
	return fmt.Errorf("node: %s: %s", status, body)
}

func (r *runState) leanContext(ctx context.Context) (context.Context, func()) {
	release := pauseLaneWatchdog(ctx)
	timeout := r.opts.leanTimeout
	if timeout <= 0 {
		timeout = defaultLeanTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	return ctx, func() { cancel(); release() }
}

func (r *runState) check(ctx context.Context, text, decl string) (checkResult, error) {
	ctx, done := r.leanContext(ctx)
	defer done()
	key := digest(text + "\x00" + decl)
	r.checkMu.Lock()
	if call, ok := r.checks[key]; ok {
		r.checkMu.Unlock()
		select {
		case <-ctx.Done():
			return checkResult{}, ctx.Err()
		case <-call.done:
			out := call.result
			out.ClientCacheHit = call.err == nil && cacheableVerdict(out)
			out.CacheHit = false
			out.Slot = 0
			out.Elapsed = 0
			return out, call.err
		}
	}
	call := &checkWait{done: make(chan struct{})}
	r.checks[key] = call
	r.checkMu.Unlock()
	defer func() {
		r.checkMu.Lock()
		if call.err != nil || !cacheableVerdict(call.result) {
			delete(r.checks, key)
		}
		close(call.done)
		r.checkMu.Unlock()
	}()
	raw, _ := json.Marshal(checkRequest{Text: text, Decl: decl})
	req, e := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(r.opts.leanURL, "/")+"/check", bytes.NewReader(raw))
	if e != nil {
		call.err = e
		return call.result, e
	}
	req.Header.Set("Content-Type", "application/json")
	if r.nodeSecret != "" {
		req.Header.Set("X-AgentOS-Secret", r.nodeSecret)
	}
	client := r.opts.nodeHTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, e := client.Do(req)
	if e != nil {
		call.err = e
		return call.result, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		call.err = nodeHTTPError(resp)
		return call.result, call.err
	}
	call.err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&call.result)
	return call.result, call.err
}
func readTasks(p string) ([]task, error) {
	f, e := os.Open(p)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 16<<20)
	var tasks []task
	ids := map[string]bool{}
	validID := regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var t task
		if e = json.Unmarshal(sc.Bytes(), &t); e != nil {
			return nil, e
		}
		if !validID.MatchString(t.ID) || t.ID == "." || t.ID == ".." || ids[t.ID] {
			return nil, fmt.Errorf("invalid or duplicate task id %q", t.ID)
		}
		ids[t.ID] = true
		if t.Path == "" || strings.HasPrefix(t.Path, "/") || path.Clean(t.Path) == ".." || strings.HasPrefix(path.Clean(t.Path), "../") {
			return nil, fmt.Errorf("invalid task path %q", t.Path)
		}
		if _, _, e = proofRegion(t.File, t.Decl); e != nil {
			return nil, fmt.Errorf("task %s: %w", t.ID, e)
		}
		tasks = append(tasks, t)
	}
	if e = sc.Err(); e != nil {
		return nil, e
	}
	if len(tasks) == 0 {
		return nil, fmt.Errorf("no tasks")
	}
	return tasks, nil
}
func (r *runState) lane(ctx context.Context, lane int, j job) {
	ctx = context.WithValue(ctx, laneContextKey{}, lane)
	t := j.task
	r.mu.Lock()
	if r.accepted[t.ID] {
		r.mu.Unlock()
		return
	}
	r.busy++
	r.mu.Unlock()
	r.laneState(lane, "busy")
	defer r.laneState(lane, "idle")
	ctx = withMetricLaneState(ctx, func(state string) { r.laneState(lane, state) })
	r.log(map[string]any{"event": "attempt_start", "lane": lane, "task": t.ID, "attempt": j.attempt})
	started := time.Now()
	stats := attemptStats{Outcome: "turn_limit", started: started}
	var toolStreak rejectionStreak
	var watchdog *laneWatchdog
	if r.opts.stallTimeout > 0 {
		ctx, watchdog = startLaneWatchdog(ctx, r.opts.stallTimeout)
	}
	defer func() {
		if watchdog != nil && watchdog.stop() {
			stats.Outcome = "stall"
			r.log(map[string]any{"event": "watchdog", "lane": lane, "task": t.ID, "attempt": j.attempt, "timeout_ms": r.opts.stallTimeout.Milliseconds()})
		}
		stats.finished = time.Now()
		stats.WallMS = stats.finished.Sub(started).Milliseconds()
		r.mu.Lock()
		r.attemptResults[t.ID] = append(r.attemptResults[t.ID], stats)
		r.mu.Unlock()
		r.log(map[string]any{"event": "attempt_end", "lane": lane, "task": t.ID, "attempt": j.attempt, "attempts_used": 1, "outcome": stats.Outcome, "failure_class": stats.Outcome, "turns": stats.Turns, "usage": stats.Usage, "cost": stats.Cost, "wall_ms": stats.WallMS, "lean_checks": stats.LeanChecks, "last_lean_outcome": stats.LastLeanOutcome})
	}()
	defer func() { r.mu.Lock(); r.busy--; r.mu.Unlock() }()
	if r.opts.boxRate > 0 && !r.reserve(0) {
		stats.Outcome = "budget"
		return
	}
	transcriptDir := filepath.Join(r.opts.out, "transcripts", t.ID)
	if e := os.MkdirAll(transcriptDir, 0755); e != nil {
		stats.Outcome = "error"
		r.log(map[string]any{"event": "error", "task": t.ID, "attempt": j.attempt, "error": "transcript: " + e.Error()})
		return
	}
	transcriptFile, e := os.OpenFile(filepath.Join(transcriptDir, fmt.Sprintf("%d.jsonl.gz", j.attempt)), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if e != nil {
		stats.Outcome = "error"
		r.log(map[string]any{"event": "error", "task": t.ID, "attempt": j.attempt, "error": "transcript: " + e.Error()})
		return
	}
	gz := gzip.NewWriter(transcriptFile)
	defer func() {
		err := gz.Close()
		if e := transcriptFile.Close(); err == nil {
			err = e
		}
		if err != nil {
			stats.Outcome = "error"
			r.log(map[string]any{"event": "error", "task": t.ID, "attempt": j.attempt, "error": "transcript: " + err.Error()})
		}
	}()
	writeTranscript := func(v any) bool {
		record, ok := v.(map[string]any)
		if ok {
			record["run"] = r.runID
		}
		value := redactValue(redactValue(v, r.secret), r.nodeSecret)
		if r.client.plan != nil {
			value = r.client.plan.auth.redact(value)
		}
		err := json.NewEncoder(gz).Encode(value)
		if err == nil {
			err = gz.Flush()
		}
		if err != nil {
			stats.Outcome = "error"
			r.log(map[string]any{"event": "error", "task": t.ID, "attempt": j.attempt, "error": "transcript: " + err.Error()})
			return false
		}
		return true
	}
	f := NewFS(r.world)
	target := path.Join("/work/tauceti", t.Path)
	if e := f.Mkdir(path.Dir(target)); e != nil {
		stats.Outcome = "error"
		r.log(map[string]any{"event": "error", "lane": lane, "task": t.ID, "error": e.Error()})
		return
	}
	if e := f.Write(target, t.File); e != nil {
		stats.Outcome = "error"
		r.log(map[string]any{"event": "error", "lane": lane, "task": t.ID, "error": e.Error()})
		return
	}
	sh := NewShell(f)
	sh.leanTimeout = r.opts.leanTimeout
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		sh.mu.Lock()
		defer sh.mu.Unlock()
		for k, v := range sh.census {
			r.census[k] += v
		}
	}()
	taskJSON, _ := json.Marshal(t)
	prompt := systemPrompt
	tools := toolSpecs
	if r.opts.checkMode == "review" {
		prompt = strings.Replace(prompt, "Fix Lean errors and region warnings.", "Treat review comments as suggestions, not Lean results.", 1)
		prompt = strings.Replace(prompt, "When the proof is ready and lean_check accepts, call finish with status proved; if you cannot solve it, call finish with status stuck and explain the obstacle.", "Use lean_check for model review, then call finish with status proved when ready; Lean will check the proof later. If you cannot solve it, call finish with status stuck and explain the obstacle.", 1)
	}
	if r.opts.searchTool {
		prompt += " For lemma search, place exact? or apply? at a goal in the assigned proof and call lean_search. It returns Lean suggestions in the file's current context; continue editing and use lean_check for acceptance."
		tools = append(append([]any(nil), toolSpecs...), toolSpec("lean_search", "Run exact? or apply? in the assigned proof and return Lean diagnostics; does not accept the proof", map[string]any{"path": map[string]any{"type": "string"}}, nil))
	}
	messages := []Message{{Role: "system", Content: prompt}, {Role: "user", Content: "Change only the proof in this declaration. Task: " + string(taskJSON)}}
	var promptEstimate promptTracker
	for _, message := range messages {
		if !writeTranscript(map[string]any{"type": "message", "turn": 0, "message": message}) {
			return
		}
	}
	var turns int
	var totalUsage Usage
	var totalCost float64
	var last checkResult
	var checkedText, checkedRegion string
	var checkMu sync.Mutex
	var shellCheckMu sync.Mutex
	checkProof := func(ctx context.Context, dir, requested string) (string, string, string) {
		checkMu.Lock()
		defer checkMu.Unlock()
		stats.LeanChecks++
		last = checkResult{}
		checkedText, checkedRegion = "", ""
		outcome, class := "invalid_edit", "refused"
		p := target
		if requested != "" {
			p = resolve(dir, requested)
		}
		if p != target {
			return "can only check the assigned file", outcome, class
		}
		v, ok := f.Read(p)
		if !ok {
			return "file not found", outcome, "not_found"
		}
		text, region, err := validateProof(t.File, v, t.Decl)
		if err != nil {
			if strings.Contains(err.Error(), "forbidden") {
				outcome = "filtered"
			}
			return err.Error(), outcome, class
		}
		if r.opts.checkMode == "review" {
			a, b, _ := proofRegion(t.File, t.Decl)
			file := t.File[:a] + region + t.File[b:]
			result, verdict, reviewErr := r.review(ctx, f, t, file, lane, j.attempt, turns, &totalUsage, &totalCost)
			if reviewErr != nil {
				if errors.Is(reviewErr, context.DeadlineExceeded) {
					return "Model review timed out; retry lean_check: " + reviewErr.Error(), "timeout", "timeout"
				}
				return "Model review (not Lean): " + reviewErr.Error(), "review_error", "error"
			}
			checkedText, checkedRegion = text, region
			return result, verdict, "ok"
		}
		last, err = r.check(ctx, text, t.Decl)
		if err != nil {
			r.log(map[string]any{"event": "error", "task": t.ID, "attempt": j.attempt, "error": "Lean check: " + err.Error()})
			outcome = "error"
			class = "error"
			if errors.Is(err, context.DeadlineExceeded) {
				return "Lean check timed out; retry lean_check: " + err.Error(), "timeout", "timeout"
			}
			return err.Error(), outcome, class
		}
		if last.Timeout {
			return "Lean check timed out; retry lean_check: " + last.Region, "timeout", "timeout"
		}
		outcome = last.Outcome
		if outcome == "" {
			if last.Accepted {
				outcome = "accepted"
			} else {
				outcome = "error"
			}
		}
		checkedText, checkedRegion = text, region
		data, _ := json.Marshal(last)
		return string(data), outcome, "ok"
	}
	sh.leanCheck = func(ctx context.Context, dir, requested string) (string, bool) {
		shellCheckMu.Lock()
		defer shellCheckMu.Unlock()
		result, outcome, class := checkProof(ctx, dir, requested)
		r.log(map[string]any{"event": "shell_lean_check", "outcome": outcome})
		stats.LastLeanOutcome = outcome
		stats.lastLeanAt = time.Now()
		return result, class == "ok"
	}
	badFinish := 0
	lengthContinuations := 0
	for turn := 1; turn <= r.opts.maxTurns; turn++ {
		turns = turn
		stats.Turns = turn
		if ctx.Err() != nil {
			stats.Outcome = "error"
			r.mu.Lock()
			if r.accepted[t.ID] {
				stats.Outcome = "canceled_sibling_won"
			}
			r.mu.Unlock()
			return
		}
		peak := r.opts.peak()
		if peak && !r.opts.allowPeak {
			stats.Outcome = "peak"
			r.log(map[string]any{"event": "peak_gate", "state": "hold", "lane": lane, "task": t.ID, "attempt": j.attempt, "turn": turn})
			return
		}
		body := map[string]any{"model": r.opts.model, "messages": messages, "tools": tools, "tool_choice": "auto", "stream": true, "stream_options": map[string]any{"include_usage": true}, "max_tokens": r.opts.maxTokens, "temperature": 1.0, "top_p": 1.0}
		if r.opts.effort != "" {
			body["reasoning_effort"] = r.opts.effort
			if !isDeepSeek(r.opts.baseURL) {
				body["chat_template_kwargs"] = map[string]any{"reasoning_effort": r.opts.effort}
			}
		}
		r.laneState(lane, "waiting_model")
		if r.admission != nil {
			select {
			case r.admission <- struct{}{}:
			case <-ctx.Done():
				stats.Outcome = "error"
				return
			}
		}
		estimateBody := any(body)
		if r.client.plan != nil {
			estimateBody = planEstimateBody(body)
		}
		raw, _ := json.Marshal(estimateBody)
		estimate := r.opts.prices().cost(Usage{PromptCacheMiss: int64(len(raw)), Completion: int64(r.opts.maxTokens)}, peak)
		if !r.reserve(estimate) {
			if r.admission != nil {
				<-r.admission
			}
			stats.Outcome = "budget"
			r.log(map[string]any{"event": "budget_gate", "lane": lane, "task": t.ID, "attempt": j.attempt, "turn": turn, "error": "budget gate"})
			return
		}
		start := time.Now()
		comp, admission, e := r.modelRequestTracked(r.observeHTTP(ctx, lane, t.ID, j.attempt, turn, 0), body, &promptEstimate, func() bool { return r.opts.boxRate == 0 || r.reserve(0) })
		if r.admission != nil {
			<-r.admission
		}
		r.laneState(lane, "busy")
		cost := r.opts.prices().cost(comp.Usage, peak)
		// A truncated stream can consume billable tokens without a usage event.
		// Reserve the full estimate rather than silently losing that spend.
		if e != nil && comp.Streamed && comp.Usage == (Usage{}) {
			cost = estimate
		}
		r.settle(estimate, comp.Usage, cost)
		totalUsage.Prompt += comp.Usage.Prompt
		totalUsage.Details.Reasoning += comp.Usage.Details.Reasoning
		totalUsage.PromptCacheHit += comp.Usage.PromptCacheHit
		totalUsage.PromptCacheMiss += comp.Usage.PromptCacheMiss
		totalUsage.Completion += comp.Usage.Completion
		totalCost += cost
		stats.Usage = totalUsage
		stats.Cost = totalCost
		entry := map[string]any{"event": "request", "provider": r.opts.provider, "tier": r.opts.sailTier, "lane": lane, "task": t.ID, "attempt": j.attempt, "turn": turn, "usage": comp.Usage, "cost": cost, "latency_ms": comp.TotalMS, "first_token_ms": comp.FirstTokenMS, "http_status": comp.HTTPStatus, "retry_count": comp.RetryCount, "retry_reasons": comp.RetryReasons, "connection_id": comp.ConnectionID, "connection_ids": comp.ConnectionIDs, "connection_reused": comp.ConnectionReused, "bytes_sent": comp.BytesSent, "bytes_received": comp.BytesReceived, "finish_reason": comp.Finish, "tool_calls": len(comp.Message.ToolCalls)}
		admission.addTo(entry)
		if r.client.plan != nil {
			entry["api_equivalent_usd"] = cost
			if comp.PlanIncludeDropped {
				r.log(map[string]any{"event": "plan_include_dropped", "lane": lane, "task": t.ID, "turn": turn})
			}
		}
		denom := comp.Usage.PromptCacheHit + comp.Usage.PromptCacheMiss
		if denom > 0 {
			entry["cache_hit_share"] = float64(comp.Usage.PromptCacheHit) / float64(denom)
		}
		if e != nil {
			stats.Outcome = "error"
			var he *planHTTPError
			if errors.As(e, &he) && (he.status == 403 || he.status == 503) {
				r.mu.Lock()
				if r.planFatal == nil {
					r.planFatal = e
				}
				r.mu.Unlock()
				r.drain()
			}
			if errors.Is(e, errPlanLimit) {
				stats.Outcome = "plan_limit"
				r.drain()
				r.log(map[string]any{"event": "plan_limit", "lane": lane, "task": t.ID})
			}
			if errors.Is(e, errBoxBudget) {
				stats.Outcome = "budget"
			}
			if ctx.Err() != nil {
				r.mu.Lock()
				if r.accepted[t.ID] {
					stats.Outcome = "canceled_sibling_won"
				}
				r.mu.Unlock()
			}
			entry["error"] = e.Error()
			r.log(entry)
			writeTranscript(map[string]any{"type": "completion", "turn": turn, "message": comp.Message, "usage": comp.Usage, "cost": cost, "error": e.Error()})
			return
		}
		r.log(entry)
		if !writeTranscript(map[string]any{"type": "completion", "turn": turn, "message": comp.Message, "usage": comp.Usage, "cost": cost, "finish_reason": comp.Finish}) {
			return
		}
		if comp.Finish == "length" {
			// A truncated tool call can be syntactically valid but incomplete. Never
			// execute it or send unmatched calls back to the model. The full response
			// remains in the transcript; retain the world and prior conversation.
			if lengthContinuations >= 2 {
				stats.Outcome = "output_limit"
				return
			}
			lengthContinuations++
			continuation := []Message{
				{Role: "assistant", Content: "My previous response was cut off.", Reasoning: "I will continue with a smaller step."},
				{Role: "user", Content: "Your last response reached the output limit and was discarded. Continue from the existing files and tool results. Take a small step and call a tool; if blocked, call finish with status stuck."},
			}
			for _, message := range continuation {
				if !writeTranscript(map[string]any{"type": "message", "turn": turn, "message": message}) {
					return
				}
				messages = append(messages, message)
			}
			continue
		}
		messages = append(messages, comp.Message)
		if len(comp.Message.ToolCalls) == 0 {
			stats.Outcome = "stuck"
			return
		}
		for _, call := range comp.Message.ToolCalls {
			if r.opts.boxRate > 0 && !r.reserve(0) {
				stats.Outcome = "budget"
				r.log(map[string]any{"event": "budget_gate", "lane": lane, "task": t.ID, "attempt": j.attempt, "turn": turn, "error": "budget gate"})
				return
			}
			r.laneState(lane, "waiting_tool")
			start = time.Now()
			result := ""
			done := false
			class := "ok"
			leanOutcome := ""
			var commands []string
			exitStatus := 0
			e = nil
			var a struct {
				Command string `json:"command"`
				Path    string `json:"path"`
				Old     string `json:"old_string"`
				New     string `json:"new_string"`
				Status  string `json:"status"`
				Summary string `json:"summary"`
			}
			if e = json.Unmarshal([]byte(call.Function.Arguments), &a); e != nil {
				result = "invalid tool arguments"
				class = "error"
			} else {
				switch call.Function.Name {
				case "bash":
					commands = shellCommandWords(a.Command)
					result, e = sh.Run(ctx, a.Command)
					exitStatus = shellExitStatus(e)
					if e != nil {
						class = "error"
						if ctx.Err() != nil || strings.Contains(e.Error(), "deadline exceeded") {
							class = "timeout"
						}
						if exitStatus == 127 {
							class = "not_found"
						}
					}
					if strings.Contains(result, "bytes omitted]") {
						class = "truncated"
					}
					if e != nil {
						result += "\n" + e.Error()
					}
				case "edit_file":
					p := resolve(sh.cwd, a.Path)
					v, ok := f.Read(p)
					if !ok {
						result = "file not found"
					} else if a.Old == "" || strings.Count(v, a.Old) != 1 {
						result = "old_string must occur exactly once and be nonempty"
						class = "error"
					} else if e = f.Write(p, strings.Replace(v, a.Old, a.New, 1)); e != nil {
						result = e.Error()
						class = "error"
					} else {
						result = "updated"
					}
				case "lean_check":
					result, leanOutcome, class = checkProof(ctx, sh.cwd, a.Path)
				case "lean_search":
					if !r.opts.searchTool {
						result, class = "unknown tool", "not_found"
						break
					}
					p := target
					if a.Path != "" {
						p = resolve(sh.cwd, a.Path)
					}
					if p != target {
						result, class = "can only search the assigned file", "refused"
						break
					}
					v, ok := f.Read(p)
					if !ok {
						result, class = "file not found", "not_found"
						break
					}
					text, _, err := validateProof(t.File, v, t.Decl)
					if err != nil {
						result, class = err.Error(), "refused"
						break
					}
					found, err := r.search(ctx, text, t.Decl)
					if err != nil {
						result, class = err.Error(), "error"
						if errors.Is(err, context.DeadlineExceeded) {
							result, class = "Lean search timed out; retry lean_search: "+err.Error(), "timeout"
						}
						break
					}
					data, _ := json.Marshal(found)
					result = string(data)
				case "finish":
					if a.Status == "stuck" {
						result = "stopped"
						stats.Outcome = "stuck"
						done = true
					} else if a.Status != "proved" {
						result = "status must be proved or stuck"
					} else if r.opts.checkMode == "review" {
						v, _ := f.Read(target)
						text, region, ve := validateProof(t.File, v, t.Decl)
						if ve != nil {
							result, class = ve.Error(), "refused"
							break
						}
						start, end, _ := proofRegion(t.File, t.Decl)
						v = t.File[:start] + region + t.File[end:]
						verdict := stats.LastLeanOutcome
						if text != checkedText || region != checkedRegion {
							_, verdict, ve = r.review(ctx, f, t, v, lane, j.attempt, turns, &totalUsage, &totalCost)
							if ve != nil {
								result, class = ve.Error(), "error"
								if errors.Is(ve, context.DeadlineExceeded) {
									result, class = "Model review timed out; retry finish: "+ve.Error(), "timeout"
								}
								break
							}
						}
						if ve = r.saveCandidate(t, v, candidateOccurrence{Lane: lane, Attempt: j.attempt, Turn: turns, Verdict: verdict, Final: true, Summary: a.Summary}); ve != nil {
							result, class = ve.Error(), "error"
							stats.Outcome = "error"
							done = true
							break
						}
						if ve = r.writeUnchecked(t, j.attempt, turns, v, region, a.Summary); ve != nil {
							result, class = ve.Error(), "error"
							stats.Outcome = "error"
							done = true
							break
						}
						stats.Usage, stats.Cost = totalUsage, totalCost
						result, stats.Outcome, done = "submitted unchecked; Lean verification pending", "unchecked", true
					} else {
						v, _ := f.Read(target)
						text, region, ve := validateProof(t.File, v, t.Decl)
						if ve != nil || !last.Accepted || text != checkedText || region != checkedRegion {
							result = "proof must pass lean_check after the last edit"
							// A model that keeps claiming success without a passing check burns turns; stop on the second claim.
							badFinish++
							if badFinish >= 2 {
								stats.Outcome = "unverified_finish"
								result = "stopped: the proof never passed lean_check"
								done = true
							}
						} else {
							result = "accepted"
							done = true
							stats.Outcome = r.accept(t, j.attempt, turns, totalUsage, totalCost, region, last, a.Summary)
						}
					}
				default:
					result = "unknown tool"
				}
			}
			if call.Function.Name == "lean_check" {
				stats.LastLeanOutcome = leanOutcome
				stats.Usage, stats.Cost = totalUsage, totalCost
				stats.lastLeanAt = time.Now()
			}
			if class == "ok" && (result == "file not found" || result == "unknown tool") {
				class = "not_found"
			}
			// Break only deterministic interface failures, not Lean proof diagnostics that
			// may change as the proof evolves.
			if (call.Function.Name == "edit_file" || call.Function.Name == "lean_check" || call.Function.Name == "lean_search") && (class == "not_found" || class == "refused" || (call.Function.Name == "edit_file" && class == "error")) {
				key := call.Function.Name + ":" + result
				n := toolStreak.record(key)
				if r.opts.rejectionWarn > 0 && n == r.opts.rejectionWarn {
					result += "\nRepeated identical tool error: correct the arguments or finish with status stuck."
				}
				if r.opts.rejectionStop > 0 && n >= r.opts.rejectionStop {
					stats.Outcome, done = "stuck_rejection", true
					r.log(map[string]any{"event": "stuck_rejection", "lane": lane, "task": t.ID, "attempt": j.attempt, "class": call.Function.Name + ":" + class, "count": n, "last_message": truncateBytes(result)})
				}
			} else if class == "ok" && (call.Function.Name == "edit_file" || call.Function.Name == "lean_check" || call.Function.Name == "lean_search") {
				toolStreak.record("")
			}
			entry := map[string]any{"event": "tool", "lane": lane, "task": t.ID, "attempt": j.attempt, "turn": turn, "tool": call.Function.Name, "args_bytes": len(call.Function.Arguments), "result_bytes": len(result), "duration_ms": time.Since(start).Milliseconds(), "result_class": class}
			if call.Function.Name == "bash" {
				entry["commands"] = commands
				entry["exit_status"] = exitStatus
			}
			if call.Function.Name == "lean_check" {
				entry["lean_outcome"] = leanOutcome
				entry["client_wait_ms"] = time.Since(start).Milliseconds()
				entry["node_time_ms"] = int64(last.Elapsed * 1000)
				entry["node_cache_hit"] = last.CacheHit
				entry["client_cache_hit"] = last.ClientCacheHit
				entry["slot"] = last.Slot
			}
			r.log(entry)
			r.laneState(lane, "busy")
			laneProgress(ctx)
			toolMessage := Message{Role: "tool", ToolCallID: call.ID, Content: result}
			if !writeTranscript(map[string]any{"type": "message", "turn": turn, "message": toolMessage}) {
				return
			}
			messages = append(messages, toolMessage)
			if done {
				return
			}
		}
	}
}
func (r *runState) accept(t task, attempt, turn int, u Usage, cost float64, region string, check checkResult, summary string) string {
	r.mu.Lock()
	var packetErr error
	defer func() {
		r.mu.Unlock()
		if packetErr != nil {
			r.log(map[string]any{"event": "error", "task": t.ID, "attempt": attempt, "error": "write accepted packet: " + packetErr.Error()})
		}
	}()
	if r.accepted[t.ID] {
		return "canceled_sibling_won"
	}
	a, b, e := proofRegion(t.File, t.Decl)
	if e != nil {
		packetErr = e
		return "error"
	}
	dir := filepath.Join(r.opts.out, "packets", t.ID)
	if e = os.MkdirAll(dir, 0755); e != nil {
		packetErr = e
		return "error"
	}
	meta, _ := json.MarshalIndent(map[string]any{"attempt": attempt, "turns": turn, "usage": u, "cost": cost, "summary": summary}, "", "  ")
	checkJSON, _ := json.MarshalIndent(check, "", "  ")
	for name, data := range map[string]string{"decl.lean": region, "file.lean": t.File[:a] + region + t.File[b:], "check.json": string(checkJSON) + "\n", "meta.json": string(meta) + "\n"} {
		if e = os.WriteFile(filepath.Join(dir, name), []byte(data), 0644); e != nil {
			packetErr = e
			return "error"
		}
	}
	r.accepted[t.ID] = true
	if cancel := r.cancel[t.ID]; cancel != nil {
		cancel()
	}
	return "accepted"
}
func (r *runState) status(total int, print bool) {
	r.mu.Lock()
	busy, accepted, spent, u, reviewer := r.busy, len(r.accepted), r.spent, r.usage, r.reviewerUsage
	if r.opts.boxRate > 0 && r.opts.provider != "openai-plan" {
		spent = time.Since(r.started).Seconds() * r.opts.boxRate / 3600
	}
	census := map[string]int{}
	for k, v := range r.census {
		census[k] = v
	}
	r.mu.Unlock()
	hit := 0.0
	if u.PromptCacheHit+u.PromptCacheMiss > 0 {
		hit = 100 * float64(u.PromptCacheHit) / float64(u.PromptCacheHit+u.PromptCacheMiss)
	}
	keys := make([]string, 0, len(census))
	for k := range census {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if census[keys[i]] == census[keys[j]] {
			return keys[i] < keys[j]
		}
		return census[keys[i]] > census[keys[j]]
	})
	if len(keys) > 5 {
		keys = keys[:5]
	}
	top := []string{}
	for _, k := range keys {
		top = append(top, fmt.Sprintf("%s:%d", k, census[k]))
	}
	value := map[string]any{"health": r.client.health.status(time.Now()), "busy": busy, "accepted": accepted, "total": total, "spent": spent, "cache_hit_percent": hit, "connections": r.client.connectionCount(), "census": top, "draining": r.isDrained(), "updated_at": timestamp()}
	if r.opts.boxRate > 0 {
		value["reviewer_usage"] = reviewer
		value["reviewer_deepseek_equivalent_usd"] = reviewer.Cost(false)
		value["box_usd"] = time.Since(r.started).Seconds() * r.opts.boxRate / 3600
		value["deepseek_equivalent_usd"] = u.Cost(false)
	}
	data, _ := json.MarshalIndent(value, "", "  ")
	temp := filepath.Join(r.opts.out, "status.json.tmp")
	if os.WriteFile(temp, data, 0644) == nil {
		_ = os.Rename(temp, filepath.Join(r.opts.out, "status.json"))
	}
	if print && r.opts.boxRate > 0 {
		fmt.Fprintf(os.Stderr, "box $%.6f vs DeepSeek-equivalent $%.6f (reviewer $%.6f; %d input, %d output tokens)\n", time.Since(r.started).Seconds()*r.opts.boxRate/3600, u.Cost(false), reviewer.Cost(false), reviewer.PromptCacheHit+reviewer.PromptCacheMiss, reviewer.Completion)
	}
	if print {
		fmt.Fprintf(os.Stderr, "lanes %d accepted %d/%d $%.4f cache %.1f%% connections %d census %s\n", busy, accepted, total, spent, hit, r.client.connectionCount(), strings.Join(top, ","))
	}
}
func runCommand(ctx context.Context, o runOptions) error {
	if o.provider == "" {
		o.provider = "deepseek"
	}
	if o.sailTier == "" {
		o.sailTier = "balanced"
	}
	if err := normalizePulse(&o); err != nil {
		return err
	}
	if o.leanTimeout == 0 {
		o.leanTimeout = defaultLeanTimeout
	}
	if o.resume != "" {
		if o.out != "" {
			a, _ := filepath.Abs(o.out)
			b, _ := filepath.Abs(o.resume)
			if filepath.Clean(a) != filepath.Clean(b) {
				return fmt.Errorf("--out and --resume must name the same directory")
			}
		}
		o.out = o.resume
	}
	if o.tasks == "" || o.image == "" || o.out == "" || o.lanes < 1 || o.attempts < 1 || o.maxTurns < 1 || o.maxTokens < 1 || o.budget <= 0 {
		return fmt.Errorf("run requires tasks, image, out, positive lanes, attempts, turns, tokens and budget")
	}
	if o.checkMode == "" {
		o.checkMode = "lean"
	}
	if o.provider == "openai-plan" && o.checkMode == "review" {
		return fmt.Errorf("openai-plan does not support model review (--check-mode review)")
	}
	if o.checkMode != "lean" && o.checkMode != "review" {
		return fmt.Errorf("invalid --check-mode")
	}
	if o.checkMode == "review" && (o.searchTool || o.ssh != "") {
		return fmt.Errorf("review mode cannot use --search-tool or --lean-ssh")
	}
	if o.reviewMaxTurns == 0 {
		o.reviewMaxTurns = 8
	}
	if o.reviewMaxTokens == 0 {
		o.reviewMaxTokens = 16384
	}
	if o.reviewMaxTurns < 1 || o.reviewMaxTokens < 1 || (o.reviewEffort != "" && o.reviewEffort != "low" && o.reviewEffort != "high" && o.reviewEffort != "max") {
		return fmt.Errorf("invalid reviewer options")
	}
	if o.maxInflight == 0 {
		o.maxInflight = o.lanes
	}
	if o.maxInflight < 1 || math.IsNaN(o.boxRate) || math.IsInf(o.boxRate, 0) || o.boxRate < 0 || math.IsNaN(o.budget) || math.IsInf(o.budget, 0) {
		return fmt.Errorf("invalid inflight limit or budget rate")
	}
	if o.firstTokenTimeout < 0 || o.streamIdleTimeout < 0 || o.stallTimeout < 0 || o.leanTimeout < 0 {
		return fmt.Errorf("timeouts must be positive")
	}
	if o.effort != "" && o.effort != "low" && o.effort != "high" && o.effort != "max" {
		return fmt.Errorf("invalid reasoning effort")
	}
	var nodeSecret string
	if o.nodeSecretFile == "" {
		if o.nodeHTTP == nil && o.checkMode != "review" {
			return fmt.Errorf("run requires --node-secret-file")
		}
	} else {
		data, err := os.ReadFile(o.nodeSecretFile)
		if err != nil {
			return fmt.Errorf("read node secret: %w", err)
		}
		nodeSecret = strings.TrimSpace(string(data))
		if len(nodeSecret) < 32 {
			return fmt.Errorf("node secret must be at least 32 bytes")
		}
	}
	tasks, e := readTasks(o.tasks)
	if e != nil {
		return e
	}
	w, e := LoadWorld(o.image)
	if e != nil {
		return e
	}
	var key []byte
	if o.keyFile != "" {
		key, e = os.ReadFile(o.keyFile)
		if e != nil && (o.provider == "sail" || isDeepSeek(o.baseURL) || !os.IsNotExist(e)) {
			return fmt.Errorf("read API key: %w", e)
		}
	}
	if (o.provider == "sail" || isDeepSeek(o.baseURL)) && strings.TrimSpace(string(key)) == "" {
		return fmt.Errorf("empty API key")
	}
	if e = os.MkdirAll(o.out, 0755); e != nil {
		return e
	}
	if o.checkMode == "review" && o.resume == "" {
		if info, err := os.Stat(filepath.Join(o.out, "journal.jsonl")); err == nil && info.Size() > 0 {
			return fmt.Errorf("review mode requires a fresh output directory")
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, name := range []string{"candidates", "candidate-checks", "packets", "unchecked"} {
			if _, err := os.Stat(filepath.Join(o.out, name)); err == nil {
				return fmt.Errorf("review mode requires a fresh output directory: %s exists", name)
			} else if !os.IsNotExist(err) {
				return err
			}
		}
	}
	var previous *resumeState
	if o.resume != "" {
		previous, e = readResume(o)
		if e != nil {
			return e
		}
	}
	journal, e := os.OpenFile(filepath.Join(o.out, "journal.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer journal.Close()
	if o.ssh != "" {
		u, e := url.Parse(o.leanURL)
		if e != nil {
			return e
		}
		port := u.Port()
		if port == "" {
			return fmt.Errorf("lean URL must specify a port with --lean-ssh")
		}
		cmd := exec.CommandContext(ctx, "ssh", "-N", "-o", "ExitOnForwardFailure=yes", "-L", port+":127.0.0.1:"+port, o.ssh)
		if e = cmd.Start(); e != nil {
			return e
		}
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	}
	runStart := time.Now()
	metrics := initMetrics()
	if o.resume != "" && o.metricsAddr != "" {
		f, err := os.Open(filepath.Join(o.out, "journal.jsonl"))
		if err != nil {
			return err
		}
		scan := bufio.NewScanner(f)
		scan.Buffer(make([]byte, 4096), 16<<20)
		for scan.Scan() {
			var entry map[string]any
			if json.Unmarshal(scan.Bytes(), &entry) == nil {
				metrics.recordJournal(entry, isDeepSeek(o.baseURL))
			}
		}
		err = scan.Err()
		f.Close()
		if err != nil {
			return err
		}
	}
	r := &runState{metrics: metrics, started: runStart, admission: make(chan struct{}, o.maxInflight), drained: make(chan struct{}), runID: newRunID(), secret: strings.TrimSpace(string(key)), nodeSecret: nodeSecret, attemptResults: map[string][]attemptStats{}, opts: o, world: w, client: newModelClient(o.baseURL, strings.TrimSpace(string(key)), o.maxInflight), journal: journal, accepted: map[string]bool{}, cancel: map[string]context.CancelFunc{}, census: map[string]int{}, checks: map[string]*checkWait{}}
	if previous != nil {
		r.runID, r.started, r.spent, r.usage, r.reviewerUsage = previous.runID, previous.started, previous.spent, previous.usage, previous.reviewerUsage
		r.attemptResults, r.accepted = previous.results, previous.accepted
		for _, v := range previous.httpInterrupted {
			v["event"], v["phase"], v["outcome"] = "http_attempt", "end", "unknown_crash"
			v["end"], v["status"], v["bytes_sent"], v["bytes_received"] = nil, nil, nil, nil
			r.log(v)
		}
		for _, j := range previous.interrupted {
			r.log(map[string]any{"event": "attempt_interrupted", "task": j.task.ID, "attempt": j.attempt})
		}
	}
	if o.metricsAddr == "" {
		r.metrics = nil
	} else {
		r.laneStates = make([]string, o.lanes)
		for i := range r.laneStates {
			r.laneStates[i] = "idle"
		}
		metrics.set("agentos_lanes", float64(o.lanes), "state", "idle")
	}
	r.client.health = newHealthTracker(time.Now(), 5*time.Second)
	r.initPulse()
	r.initRefill()
	r.client.metrics = r.metrics
	metrics.set("agentos_inflight_cap", float64(o.maxInflight))
	metrics.set("agentos_run_info", 1, "run", r.runID, "binary", binaryCommit, "check_mode", o.checkMode)
	metrics.collect = func() {
		metrics.process()
		r.mu.Lock()
		spent := r.spent
		r.mu.Unlock()
		if o.boxRate > 0 {
			boxSpent := time.Since(r.started).Seconds() * o.boxRate / 3600
			if o.provider != "openai-plan" {
				spent = boxSpent
			}
			metrics.set("agentos_cost_usd_total", boxSpent, "kind", "box")
		}
		metrics.set("agentos_budget_remaining_usd", math.Max(0, o.budget-spent))
		metrics.set("agentos_inflight_requests", float64(len(r.admission)))
		state := r.client.health.status(time.Now()).State
		for _, s := range []string{"healthy", "degraded", "down"} {
			v := 0.0
			if s == state {
				v = 1
			}
			metrics.set("agentos_health", v, "state", s)
		}
	}
	closeMetrics, err := startMetrics(o.metricsAddr, metrics)
	if err != nil {
		return err
	}
	defer closeMetrics()
	if o.metricsAddr != "" {
		defer func() {
			var snapshot metricsSnapshot
			metrics.ServeHTTP(&snapshot, &http.Request{URL: &url.URL{Path: "/metrics"}})
			if err := writeAtomic(filepath.Join(o.out, "metrics-final.prom"), snapshot.Bytes()); err != nil {
				fmt.Fprintf(os.Stderr, "metrics snapshot: %v\n", err)
			}
		}()
	}
	r.client.configure(o)
	if o.modelHTTP != nil {
		r.client.client = o.modelHTTP
	}
	if err := r.client.configurePlan(o); err != nil {
		return err
	}
	if o.metricsAddr != "" {
		instrumentConnections(r.client.client, metrics)
	}
	flags := map[string]any{"provider": o.provider, "sail_tier": o.sailTier, "price": o.price, "long_start": o.longStart, "check_mode": o.checkMode, "review_effort": o.reviewEffort, "review_max_tokens": o.reviewMaxTokens, "review_max_turns": o.reviewMaxTurns, "tasks": o.tasks, "image": o.image, "out": o.out, "lanes": o.lanes, "max_inflight": o.maxInflight, "first_token_timeout": o.firstTokenTimeout.String(), "stream_idle_timeout": o.streamIdleTimeout.String(), "stall_timeout": o.stallTimeout.String(), "lean_timeout": o.leanTimeout.String(), "box_usd_per_hour": o.boxRate, "attempts": o.attempts, "budget_usd": o.budget, "model": o.model, "effort": o.effort, "max_tokens": o.maxTokens, "max_turns": o.maxTurns, "lean_url": o.leanURL, "node_secret_file": o.nodeSecretFile, "lean_ssh": o.ssh, "allow_peak": o.allowPeak, "search_tool": o.searchTool, "key_file": o.keyFile, "base_url": o.baseURL}
	if o.admitPulse > 0 {
		flags["admit_pulse"], flags["admit_pulse_tokens"] = o.admitPulse.String(), o.admitPulseTokens
	}
	if o.admitTarget > 0 {
		flags["admit_target"], flags["admit_low"] = o.admitTarget, o.admitLow
		flags["priority_lanes"], flags["priority_tok_s"], flags["engine_priority"] = o.priorityLanes, o.priorityTokS, o.enginePriority
	}
	if o.rejectionWarn > 0 && o.rejectionStop > 0 {
		flags["rejection_warn"], flags["rejection_stop"] = o.rejectionWarn, o.rejectionStop
	}
	if previous == nil {
		signature, err := resumeSignature(o)
		if err != nil {
			return err
		}
		r.log(map[string]any{"event": "run_start", "commit": binaryCommit, "flags": flags, "task_count": len(tasks), "lanes": o.lanes, "budget_usd": o.budget, "resume_signature": signature})
	} else {
		r.log(map[string]any{"event": "run_resume"})
	}
	watchDone := make(chan struct{})
	watchStopped := make(chan struct{})
	defer func() { close(watchDone); <-watchStopped }()
	checkDrainFile := func() {
		if o.drainFile != "" {
			if _, err := os.Stat(o.drainFile); err == nil {
				r.drain()
			}
		}
	}
	checkDrainFile()
	go func() {
		defer close(watchStopped)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-watchDone:
				return
			case <-r.drained:
				return
			case <-o.drainSignal:
				r.drain()
				return
			case <-ticker.C:
				checkDrainFile()
			}
		}
	}()
	contexts := map[string]context.Context{}
	for _, t := range tasks {
		taskCtx, cancel := context.WithCancel(ctx)
		contexts[t.ID] = taskCtx
		r.cancel[t.ID] = cancel
		defer cancel()
	}
	var jobs []job
	for n := 1; n <= o.attempts; n++ {
		for _, t := range tasks {
			if previous != nil && (previous.finished[resumeKey{t.ID, n}] || previous.accepted[t.ID]) {
				continue
			}
			jobs = append(jobs, job{t, n})
		}
	}
	work := make(chan job)
	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := 1; i <= o.lanes; i++ {
		wg.Add(1)
		go func(lane int) {
			defer wg.Done()
			if lane > 1 {
				timer := time.NewTimer(time.Duration(lane-1) * 200 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-done:
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			for j := range work {
				if r.isDrained() {
					return
				}
				r.lane(contexts[j.task.ID], lane, j)
			}
		}(i)
	}
	go func() {
		defer close(done)
		defer close(work)
		for _, j := range jobs {
			if r.isDrained() {
				return
			}
			if o.boxRate > 0 && !r.reserve(0) {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-r.drained:
				return
			case work <- j:
			}
		}
	}()
	workersDone := make(chan struct{})
	go func() { wg.Wait(); close(workersDone) }()
	r.status(len(tasks), false)
	statusDone := make(chan struct{})
	go func() {
		defer close(statusDone)
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		n := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-workersDone:
				return
			case <-ticker.C:
				n++
				r.status(len(tasks), n%2 == 0)
			}
		}
	}()
	<-workersDone
	<-done
	<-statusDone
	r.status(len(tasks), true)
	stop := "all_tasks_done"
	var failedTasks []string
	for _, t := range tasks {
		attempts := r.attemptResults[t.ID]
		sum := attemptStats{Outcome: "error"}
		if len(attempts) == 0 && r.isDrained() {
			if r.client.plan != nil && r.client.plan.isLimited() {
				sum.Outcome = "plan_limit"
			} else {
				sum.Outcome = "drained"
			}
		}
		if len(attempts) == 0 && o.boxRate > 0 && !r.reserve(0) {
			sum.Outcome = "budget"
		}
		var first, last, lastLean time.Time
		var usage Usage
		for _, a := range attempts {
			if first.IsZero() || a.started.Before(first) {
				first = a.started
			}
			if a.finished.After(last) {
				last = a.finished
			}
			sum.Outcome = a.Outcome
			sum.Turns += a.Turns
			sum.Cost += a.Cost
			sum.LeanChecks += a.LeanChecks
			if a.LastLeanOutcome != "" && (lastLean.IsZero() || a.lastLeanAt.After(lastLean)) {
				sum.LastLeanOutcome = a.LastLeanOutcome
				lastLean = a.lastLeanAt
			}
			usage.Prompt += a.Usage.Prompt
			usage.PromptCacheHit += a.Usage.PromptCacheHit
			usage.PromptCacheMiss += a.Usage.PromptCacheMiss
			usage.Completion += a.Usage.Completion
			usage.Details.Reasoning += a.Usage.Details.Reasoning
		}
		if !first.IsZero() {
			sum.WallMS = last.Sub(first).Milliseconds()
		}
		if r.accepted[t.ID] {
			sum.Outcome = "accepted"
		}
		if sum.Outcome == "error" {
			failedTasks = append(failedTasks, t.ID)
		}
		if sum.Outcome == "budget" {
			stop = "budget"
		} else if sum.Outcome == "peak" && stop != "budget" {
			stop = "peak_gate"
		} else if sum.Outcome == "error" && stop == "all_tasks_done" {
			stop = "error"
		}
		r.log(map[string]any{"event": "task_end", "task": t.ID, "outcome": sum.Outcome, "failure_class": sum.Outcome, "attempts_used": len(attempts), "turns": sum.Turns, "usage": usage, "cost": sum.Cost, "wall_ms": sum.WallMS, "lean_checks": sum.LeanChecks, "last_lean_outcome": sum.LastLeanOutcome})
	}
	if r.client.plan != nil && r.client.plan.isLimited() {
		stop = "plan_limit"
	} else if ctx.Err() != nil {
		stop = "signal"
	} else if r.isDrained() {
		stop = "drain"
	}
	end := map[string]any{"event": "run_end", "stop_reason": stop, "spent": r.spent, "wall_ms": time.Since(r.started).Milliseconds()}
	if r.client.plan != nil {
		end["api_equivalent_usd"] = r.spent
	}
	if o.boxRate > 0 {
		boxSpent := time.Since(r.started).Seconds() * o.boxRate / 3600
		if o.provider != "openai-plan" {
			end["spent"] = boxSpent
		}
		end["box_usd"] = boxSpent
		end["deepseek_equivalent_usd"] = r.usage.Cost(false)
		end["reviewer_usage"] = r.reviewerUsage
		end["reviewer_deepseek_equivalent_usd"] = r.reviewerUsage.Cost(false)
	}
	if err := r.log(end); err != nil {
		return err
	}
	if report, err := readReport(o.out); err == nil {
		printReconciliation(os.Stdout, report.Reconciliation)
	} else {
		return fmt.Errorf("reconciliation: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.planFatal != nil {
		return r.planFatal
	}
	if len(failedTasks) > 0 {
		return fmt.Errorf("run failed for %d task(s): %s; see journal.jsonl for details", len(failedTasks), strings.Join(failedTasks, ", "))
	}
	return nil
}
func parseRun(args []string) error {
	f := flag.NewFlagSet("run", flag.ContinueOnError)
	var o runOptions
	sandbox := f.Bool("sandbox", true, "require process sandbox")
	noSandbox := f.Bool("no-sandbox", false, "explicitly run without process isolation")
	f.StringVar(&o.tasks, "tasks", "", "JSONL tasks")
	f.StringVar(&o.image, "image", "", "world image")
	f.StringVar(&o.out, "out", "", "output directory")
	f.StringVar(&o.resume, "resume", "", "resume the run in this output directory")
	f.StringVar(&o.drainFile, "drain-file", "", "stop starting attempts when this file exists")
	f.StringVar(&o.metricsAddr, "metrics-addr", "", "loopback metrics HOST:PORT (default off)")
	f.IntVar(&o.lanes, "lanes", 1, "parallel lanes")
	pulseFlags(f, &o)
	f.IntVar(&o.maxInflight, "max-inflight", 0, "maximum concurrent model requests (default lanes)")
	f.DurationVar(&o.firstTokenTimeout, "first-token-timeout", 10*time.Minute, "maximum wait for first model token")
	f.DurationVar(&o.streamIdleTimeout, "stream-idle-timeout", 2*time.Minute, "maximum idle time after first model token")
	f.DurationVar(&o.stallTimeout, "stall-timeout", 10*time.Minute, "maximum time without lane progress")
	f.DurationVar(&o.leanTimeout, "lean-timeout", defaultLeanTimeout, "maximum time per Lean or review check, including queueing")
	f.Float64Var(&o.boxRate, "box-usd-per-hour", 0, "box hourly rate; use wall time for budget")
	f.IntVar(&o.attempts, "attempts", 1, "attempts per task")
	f.Float64Var(&o.budget, "budget-usd", 0, "budget")
	f.StringVar(&o.checkMode, "check-mode", "lean", "proof feedback: lean or review")
	f.StringVar(&o.reviewEffort, "review-effort", "low", "reviewer reasoning effort")
	f.IntVar(&o.reviewMaxTokens, "review-max-tokens", 16384, "reviewer maximum output tokens")
	f.IntVar(&o.reviewMaxTurns, "review-max-turns", 8, "maximum reviewer turns per check")
	f.StringVar(&o.model, "model", "deepseek-flash", "model")
	f.StringVar(&o.effort, "effort", "low", "reasoning effort")
	f.IntVar(&o.maxTokens, "max-tokens", 16384, "maximum output tokens")
	f.IntVar(&o.maxTurns, "max-turns", 60, "maximum turns")
	f.IntVar(&o.rejectionWarn, "rejection-warn", 3, "warn after consecutive identical deterministic tool errors")
	f.IntVar(&o.rejectionStop, "rejection-stop", 5, "stop after consecutive identical deterministic tool errors")
	f.StringVar(&o.leanURL, "lean-url", "http://127.0.0.1:18471", "Lean node URL")
	f.StringVar(&o.nodeSecretFile, "node-secret-file", "", "file containing the node shared secret")
	f.StringVar(&o.ssh, "lean-ssh", "", "SSH tunnel host")
	f.BoolVar(&o.searchTool, "search-tool", false, "enable node-side Lean lemma search")
	f.BoolVar(&o.allowPeak, "allow-peak", false, "allow peak requests")
	home, _ := os.UserHomeDir()
	f.StringVar(&o.keyFile, "key-file", filepath.Join(home, ".config/agentos/deepseek.key"), "key file")
	f.StringVar(&o.baseURL, "base-url", "https://api.deepseek.com", "model API URL")
	providerFlags(f, &o)
	if e := f.Parse(args); e != nil {
		return e
	}
	explicit := map[string]bool{}
	f.Visit(func(fl *flag.Flag) { explicit[fl.Name] = true })
	if o.resume != "" {
		flags, err := resumeFlags(o.resume)
		if err != nil {
			return err
		}
		for name, value := range flags {
			name = strings.ReplaceAll(name, "_", "-")
			if name == "out" || explicit[name] || f.Lookup(name) == nil {
				continue
			}
			if err := f.Set(name, fmt.Sprint(value)); err != nil {
				return fmt.Errorf("resume flag %s: %w", name, err)
			}
		}
	}
	if err := configureProvider(f, &o); err != nil {
		return err
	}
	if o.provider == "openai-plan" && o.checkMode == "review" {
		return fmt.Errorf("openai-plan does not support model review (--check-mode review)")
	}
	if o.resume != "" && o.out == "" {
		o.out = o.resume
	}
	keySpecified, boxSpecified, inflightSpecified := false, false, false
	f.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "key-file":
			keySpecified = true
		}
	})
	boxSpecified, inflightSpecified = explicit["box-usd-per-hour"], explicit["max-inflight"]
	if explicit["admit-pulse-tokens"] && o.admitPulseTokens <= 0 {
		return fmt.Errorf("--admit-pulse-tokens must be positive")
	}
	if err := normalizePulse(&o); err != nil {
		return err
	}
	if o.rejectionWarn < 1 || o.rejectionStop < o.rejectionWarn {
		return fmt.Errorf("invalid rejection thresholds")
	}
	if o.reviewMaxTurns < 1 || o.reviewMaxTokens < 1 {
		return fmt.Errorf("review limits must be positive")
	}
	if o.firstTokenTimeout <= 0 || o.streamIdleTimeout <= 0 || o.stallTimeout <= 0 || o.leanTimeout <= 0 {
		return fmt.Errorf("timeouts must be positive")
	}
	if boxSpecified && o.boxRate <= 0 {
		return fmt.Errorf("--box-usd-per-hour must be positive")
	}
	if inflightSpecified && o.maxInflight <= 0 {
		return fmt.Errorf("--max-inflight must be positive")
	}
	if !keySpecified && o.provider == "deepseek" && !isDeepSeek(o.baseURL) {
		o.keyFile = ""
	}
	if !*sandbox && !*noSandbox {
		return fmt.Errorf("use --no-sandbox to explicitly disable process isolation")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	drainSignal := make(chan os.Signal, 1)
	signal.Notify(drainSignal, syscall.SIGUSR1)
	defer signal.Stop(drainSignal)
	o.drainSignal = drainSignal
	if !*noSandbox {
		return sandboxRun(ctx, o, args)
	}
	if err := sandboxClients(&o); err != nil {
		return err
	}
	return runCommand(ctx, o)
}
