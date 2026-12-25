package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type proofTaskInput struct {
	ID      string          `json:"id"`
	Project string          `json:"project"`
	Path    string          `json:"path"`
	File    string          `json:"file"`
	Decl    string          `json:"decl"`
	Sources json.RawMessage `json:"sources"`
	Notes   json.RawMessage `json:"notes"`
	Kind    string          `json:"kind,omitempty"`
}

type taskInput struct {
	proofTaskInput
	Profile  string          `json:"profile,omitempty"`
	Params   json.RawMessage `json:"params,omitempty"`
	Prompt   string          `json:"prompt,omitempty"`
	Inline   []string        `json:"inline,omitempty"`
	Schema   json.RawMessage `json:"schema,omitempty"`
	MaxTurns int             `json:"max_turns,omitempty"`
}

type task struct {
	taskInput
	feedReceipt
	TaskClass       string `json:"task_class,omitempty"`
	specUser        string
	inlineOmissions []inlineOmission
	duplicateOf     string
	verifiers       []verifierSpec
	readSchema      *readSchema
}
type job struct {
	task    task
	attempt int
}
type runOptions struct {
	contextEconomy                                                        contextOptions
	specRun                                                               *specRun
	worldSpecFile, worldCWD                                               string
	project                                                               projectSpec
	nodeSleep                                                             func(context.Context, time.Duration) error
	nodeNow                                                               func() time.Time
	planWSSleep                                                           func(context.Context, time.Duration) error
	planWSDelay                                                           func(int, time.Duration) time.Duration
	command                                                               string
	provider, sailTier, price, planTransport                              string
	priceTable                                                            tokenPrices
	sandboxBackend                                                        func(string, *runOptions) error
	backendsFile, backendsHash                                            string
	explicitFirstTokenTimeout                                             bool
	inlineMax                                                             int
	headers                                                               http.Header
	priceSet, longStart                                                   bool
	tasks, image, out, model, effort, leanURL, ssh, keyFile, baseURL      string
	resume, dedupeFile                                                    string
	tasksFollow                                                           bool
	nodeSecretFile, checkMode, reviewEffort, reviewModel, fidelityModel   string
	reviewMaxTokens, reviewMaxTurns                                       int
	lanes, attempts, maxTokens, maxTurns, maxInflight                     int
	searchNudge                                                           int
	maxInflightFile                                                       string
	budgetDrainGrace                                                      time.Duration
	budget, boxRate                                                       float64
	allowPeak, searchTool, golf                                           bool
	modelHTTP, nodeHTTP                                                   *http.Client
	firstTokenTimeout, followupTokenTimeout, streamIdleTimeout            time.Duration
	attemptTimeout                                                        time.Duration
	stallTimeout, leanTimeout                                             time.Duration
	leanStall                                                             time.Duration
	leanRetryMax                                                          time.Duration
	modelRetryMax                                                         time.Duration
	subqPermits                                                           subqPermitOptions
	maxRPM                                                                int
	pacerWindow                                                           time.Duration // zero uses one minute
	explicitModelRetryMax                                                 bool
	drainFile                                                             string
	metricsAddr                                                           string
	admitTarget, admitLow, priorityLanes                                  int
	priorityTokS                                                          float64
	enginePriority                                                        bool
	dynpack                                                               dynPackOptions
	dynpackClock                                                          admissionClock
	dynpackHTTP                                                           *http.Client
	admitPulse                                                            time.Duration
	admitPulseTokens                                                      int64
	drainSignal                                                           <-chan os.Signal
	rejectionWarn, rejectionStop, yieldWarmupSubmits, yieldWindow, canary int
	yieldWarmupUSD, maxUSDPerProblem, minAcceptRate                       float64
	yieldGuard                                                            bool
	sorryGoals                                                            *bool
}

func (o runOptions) sorryGoalsEnabled() bool {
	if o.checkMode == "review" {
		return false
	}
	if o.sorryGoals != nil {
		return *o.sorryGoals
	}
	return o.provider == "openai-plan"
}

const searchNudgeMessage = "Stop searching. Call lean_check({}) now on any unchecked edit. Otherwise take one small step with edit_file, then call lean_check({}) even with open goals. Fix errors and region warnings. Use finish with status proved only after accepted: true on this proof. If blocked, finish as stuck and explain why."

const systemPrompt = `You are a Lean 4 proof engineer in an AgentOS virtual machine. The shell starts in the configured world directory. Sources and dependencies are under /work. The shell is virtual: lake, lean, elan, Python and Perl are unavailable. Use edit_file and lean_check on the assigned file; scratch files cannot be checked. Only change the assigned proof; keep its prefix and signature byte-identical. Do not use sorry, admit, unsafe features, commands, additional declarations, imports, macros or axioms. Proof-local have statements can decompose the goal. Never consume a hypothesis solely to silence a linter; report each unused hypothesis in the finish summary so the statement can be fixed. Prefer named lemmas from the available imports over hand computation. Only declarations imported by the fixed prefix or declared earlier are available; finding source elsewhere does not import it. Earlier declarations containing sorry cannot be dependencies of an accepted proof: sorryAx is rejected. Search narrowly by subject and path; broad searches hit limits. Make small, testable steps and check early; do not spend the entire response reasoning without a tool call. Fix Lean errors and region warnings. If a promising approach depends on unavailable imports or sorryAx, seek an independent proof. When the proof is ready and lean_check accepts, call finish with status proved; if you cannot solve it, call finish with status stuck and explain the obstacle.`

var toolSpecs = []any{
	toolSpec("bash", "Run a virtual shell command", map[string]any{"command": map[string]any{"type": "string"}}, []string{"command"}),
	toolSpec("edit_file", "Replace exactly one occurrence", map[string]any{"path": map[string]any{"type": "string"}, "old_string": map[string]any{"type": "string"}, "new_string": map[string]any{"type": "string"}}, []string{"path", "old_string", "new_string"}),
	toolSpec("lean_check", "Check the target proof", map[string]any{"path": map[string]any{"type": "string"}}, nil),
	toolSpec("finish", "Finish this attempt", map[string]any{"status": map[string]any{"type": "string", "enum": []string{"proved", "stuck"}}, "summary": map[string]any{"type": "string"}}, []string{"status", "summary"}),
}

func toolSpec(name, description string, properties map[string]any, required []string, strict ...bool) any {
	if required == nil {
		required = []string{} // DeepSeek rejects "required": null
	}
	fn := map[string]any{"name": name, "description": description, "parameters": map[string]any{"type": "object", "properties": properties, "required": required}}
	if len(strict) > 0 {
		fn["strict"] = strict[0]
	}
	return map[string]any{"type": "function", "function": fn}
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

var errAttemptTimeout = errors.New("attempt timeout")

type attemptStats struct {
	ID, Round       int
	Backend         string
	started         time.Time
	finished        time.Time
	Outcome         string `json:"outcome"`
	Verdict         string `json:"verdict,omitempty"`
	Duplicate       bool   `json:"-"`
	Forked          bool   `json:"-"`
	recoverable     bool
	Turns           int     `json:"turns"`
	Usage           Usage   `json:"usage"`
	Cost            float64 `json:"cost"`
	WallMS          int64   `json:"wall_ms"`
	LeanChecks      int     `json:"lean_checks"`
	LastLeanOutcome string  `json:"last_lean_outcome"`
	lastLeanAt      time.Time
}

type acceptedProof struct {
	text, region string
	check        checkResult
}

type runState struct {
	backends        []*runBackend
	backendChanged  chan struct{}
	basisReserved   map[string]float64
	basisSpent      map[string]float64
	pendingTasks    int
	canaryPins      map[string]string
	yieldBackends   map[string]*yieldMonitor
	yieldTotal      *yieldMonitor
	nextBackend     int
	taskStops       map[string]string
	nodeBusyMu      sync.Mutex
	nodeBusyWaits   int
	nodeBusyWaitMS  int64
	leanOutage      *leanOutage
	leanNodeIssue   string
	leanPending     map[*checkWait]time.Time
	leanStallTimer  *time.Timer
	infraErrors     int
	metrics         *metricsRegistry
	stateMu         sync.Mutex
	laneStates      []string
	opts            runOptions
	runID           string
	secret          string
	nodeSecret      string
	attemptResults  map[string][]attemptStats
	client          *modelClient
	httpPacer       *httpPacer
	metaPacer       *httpPacer
	refill          *refillGate
	pulse           *pulseGate
	dynPacker       *dynPacker
	world           *World
	mu              sync.Mutex
	journal         *os.File
	answers         *os.File
	journalErr      error
	planFatal       error
	spent, reserved float64
	budgetChanged   chan struct{}
	plainBudget     *plainBudgetDrain
	followBudgetHit bool
	accepted        map[string]bool
	cancel          map[string]context.CancelFunc
	busy            int
	usage           Usage
	census          map[string]int
	candidateMu     sync.Mutex
	reviewerUsage   Usage
	checkMu         sync.Mutex
	checks          map[string]*checkWait
	checkVerdicts   clientVerdictCache
	started         time.Time
	admission       chan struct{}
	liveInflight    *inflightLimit
	drained         chan struct{}
	drainOnce       sync.Once

	followModelRetries map[string]bool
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
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drainLocked()
}

func (r *runState) drainLocked() {
	r.drainOnce.Do(func() { close(r.drained); _ = r.logLocked(map[string]any{"event": "drain"}) })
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
	done       chan struct{}
	result     checkResult
	err        error
	busy       atomic.Bool
	stalled    atomic.Bool
	connection leanConnection
	recovering bool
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
	escaped, _ := json.Marshal(secret)
	mask := strings.NewReplacer(secret, "[redacted]", string(escaped[1:len(escaped)-1]), "[redacted]")
	return redactJSONValue(normalized, mask)
}
func redactJSONValue(v any, mask *strings.Replacer) any {
	switch x := v.(type) {
	case string:
		return mask.Replace(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, value := range x {
			out[mask.Replace(k)] = redactJSONValue(value, mask)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, value := range x {
			out[i] = redactJSONValue(value, mask)
		}
		return out
	default:
		return v
	}
}
func (r *runState) log(v any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.logLocked(v)
}

func (r *runState) logLocked(v any) error {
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
	value := r.redact(entry)
	b, err := json.Marshal(value)
	if err == nil {
		b = append(b, '\n')
		var n int
		n, err = r.journal.Write(b)
		if err == nil && n != len(b) {
			err = io.ErrShortWrite
		}
		if err == nil && r.opts.command == "generate" {
			err = r.journal.Sync()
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

func (r *runState) redact(v any) any {
	v = redactValue(redactValue(v, r.secret), r.nodeSecret)
	if len(r.backends) == 0 {
		if r.client != nil && r.client.plan != nil {
			v = r.client.plan.auth.redact(v)
		}
		return v
	}
	for _, b := range r.backends {
		v = redactValue(v, b.client.key)
		if b.client.plan != nil {
			v = b.client.plan.auth.redact(v)
		}
	}
	return v
}

// observeHTTP journals one start and one terminal record per transport attempt.
func (r *runState) observeHTTP(ctx context.Context, lane int, task string, attempt, turn, reviewTurn int) context.Context {
	o, _ := r.modelBackend(ctx)
	pacer := r.httpPacer
	if o.provider == "meta" && r.metaPacer != nil {
		pacer = r.metaPacer
	}
	if pacer != nil {
		ctx = context.WithValue(ctx, httpPacerKey{}, pacer)
	}
	if o.subqPermits.dir != "" {
		ctx = context.WithValue(ctx, subqPermitWaitKey{}, func() error {
			return r.logAttempt(ctx, map[string]any{"event": "http_permit_wait", "lane": lane, "task": task, "attempt": attempt, "turn": turn})
		})
	}
	return context.WithValue(ctx, pacedHTTPObserverKey{}, func(waited time.Duration) httpAttemptObserver {
		return func(start bool, id string, try int, at time.Time, status int, outcome string, sent, received int64, failure *httpErrorFields) error {
			v := map[string]any{"provider": o.provider, "event": "http_attempt", "id": id, "lane": lane, "task": task, "attempt": attempt, "turn": turn, "try": try, "start": at.UTC().Format(time.RFC3339Nano)}
			if o.provider == "sail" {
				v["tier"] = o.sailTier
			}
			if reviewTurn > 0 {
				v["review_turn"] = reviewTurn
			}
			if start {
				v["event"], v["phase"] = "http_attempt_start", "start"
				if waited > 0 {
					v["pacer_wait_ms"] = float64(waited) / float64(time.Millisecond)
				}
			} else {
				v["phase"], v["end"], v["outcome"] = "end", time.Now().UTC().Format(time.RFC3339Nano), outcome
				v["status"], v["bytes_sent"], v["bytes_received"] = status, sent, received
				failure.journal(v, r.redact)
			}
			if bill, _ := ctx.Value(plainBillingKey{}).(*plainBilling); bill != nil {
				v["backend"] = "default"
				if start {
					return bill.admit(ctx, try, v)
				}
			}
			if bill := billingFrom(ctx); bill != nil {
				backendFrom(ctx).tag(v)
				if round, ok := ctx.Value(backendRoundKey{}).(int); ok {
					v["round"] = round
				}
				if start && outcome != "nonbillable" {
					return bill.start(ctx, v)
				}
				if !start && id == bill.active && rejectedBeforeBilling(status) {
					if err := bill.settle(0, Usage{}, true); err != nil {
						return err
					}
				}
			}
			return r.logAttempt(ctx, v)
		}
	})
}
func (r *runState) reserve(amount float64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if amount > 0 {
		r.checkFollowBudgetLocked(amount)
	}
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
	r.settleLocked(amount, u, cost)
}

func (r *runState) settleLocked(amount float64, u Usage, cost float64) {
	if r.opts.boxRate == 0 || r.opts.provider == "openai-plan" {
		r.reserved -= amount
		r.spent += cost
		r.checkFollowBudgetLocked(0)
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
	return r.requestCheck(ctx, checkRequest{Text: text, Decl: decl})
}

func (r *runState) requestCheck(ctx context.Context, request checkRequest) (checkResult, error) {
	ctx, done := r.leanContext(ctx)
	defer done()
	if r.opts.leanRetryMax > 0 {
		return r.retryLeanCheck(ctx, request)
	}
	return r.requestCheckOnce(ctx, request, false)
}

func (r *runState) requestCheckOnce(ctx context.Context, request checkRequest, recovering bool) (_ checkResult, err error) {
	key := digest(request.Text + "\x00" + request.Decl)
	if request.Kind != "" {
		key = digest(request.Kind + "\x00" + key)
	}
	if request.SorryGoals {
		key = digest("sorry-goals\x00" + key)
	}
	r.checkMu.Lock()
	if out, ok := r.checkVerdicts.get(key); ok {
		r.checkMu.Unlock()
		return reusedCheckResult(out, nil), nil
	}
	if call, ok := r.checks[key]; ok {
		r.checkMu.Unlock()
		select {
		case <-ctx.Done():
			select {
			case <-call.done:
			default:
				return checkResult{}, call.waitError(ctx.Err())
			}
		case <-call.done:
		}
		return reusedCheckResult(call.result, call.err), call.err
	}
	call := &checkWait{done: make(chan struct{}), recovering: recovering}
	if r.checks == nil {
		r.checks = make(map[string]*checkWait)
	}
	r.checks[key] = call
	r.checkMu.Unlock()
	var verdictBytes int
	defer func() {
		r.checkMu.Lock()
		if call.err == nil && cacheableVerdict(call.result) {
			r.checkVerdicts.put(key, call.result, verdictBytes)
		}
		delete(r.checks, key)
		close(call.done)
		r.checkMu.Unlock()
	}()
	raw, _ := json.Marshal(request)
	requestCtx := context.WithValue(ctx, nodeBusyObservedKey{}, &call.busy)
	req, e := http.NewRequestWithContext(requestCtx, "POST", strings.TrimRight(r.opts.leanURL, "/")+"/check", bytes.NewReader(raw))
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
	answered := false
	if r.opts.leanStall > 0 {
		r.beginLeanRequest(call)
		defer func() {
			err = r.finishLeanRequest(call, err, answered)
			call.err = err
		}()
	}
	var resp *http.Response
	if r.opts.leanRetryMax > 0 {
		resp, e = r.retryNodeBusy(req, func(attempt *http.Request) (*http.Response, error) {
			return call.connection.doRequest(client, attempt)
		})
	} else {
		resp, e = r.doNodeRequest(client, req)
	}
	if e != nil {
		call.err = e
		return call.result, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		call.err = nodeHTTPError(resp)
		return call.result, call.err
	}
	var body io.Reader = io.LimitReader(resp.Body, 1<<20)
	var verdictReader *leanVerdictReader
	if r.opts.leanRetryMax > 0 {
		verdictReader = &leanVerdictReader{Reader: body}
		body = verdictReader
	}
	var verdict *checkResult
	decoder := json.NewDecoder(body)
	call.err = decoder.Decode(&verdict)
	if call.err == nil {
		if verdict != nil {
			call.result = *verdict
			verdictBytes = int(decoder.InputOffset())
		} else {
			call.err = errors.New("node: empty Lean verdict")
		}
	}
	answered = call.err == nil && leanReplyAnswered(call.result)
	if call.err == nil && !answered && r.opts.leanRetryMax > 0 {
		call.err = &leanTransportError{errors.New("node: reply has no Lean verdict")}
	}
	if call.err == nil && answered && r.opts.leanStall == 0 {
		r.leanNodeAnswered()
	} else if call.err != nil && verdictReader != nil && isLeanTransportFailure(verdictReader.err) {
		call.err = &leanTransportError{call.err}
	}
	if request.SorryGoals {
		call.result.Accepted = false
		if call.result.Outcome != "infra_error" {
			call.result.Outcome = "incomplete"
		}
	}
	return call.result, call.err
}

func leanReplyAnswered(result checkResult) bool {
	if result.Timeout {
		return true
	}
	if result.Outcome == "infra_error" {
		return false
	}
	return result.Outcome != "" || result.Accepted || result.ErrorCount != 0
}

func reusedCheckResult(out checkResult, err error) checkResult {
	out.ClientCacheHit = err == nil && cacheableVerdict(out)
	out.CacheHit = false
	out.Slot = 0
	out.Elapsed = 0
	return out
}

func readTasks(p string) ([]task, error) { return readProfileTasks(p, "") }

func decodeLegacyTask(raw []byte) (task, bool, error) {
	var input struct {
		proofTaskInput
		Formalize json.RawMessage `json:"formalize"`
		Profile   json.RawMessage `json:"profile"`
		Prompt    json.RawMessage `json:"prompt"`
		TaskClass json.RawMessage `json:"task_class"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return task{}, false, err
	}
	var t task
	t.proofTaskInput = input.proofTaskInput
	// Legacy rows can carry arbitrary metadata. Only a string denotes a class.
	var class string
	_ = json.Unmarshal(input.TaskClass, &class)
	t.TaskClass = class
	proofWiki := strings.HasPrefix(t.ID, "np1123-")
	legacyPrefix := proofWiki || strings.HasPrefix(t.ID, "stx1123-")
	corpusCandidate := t.Kind == "" && t.File == ""
	explicitFormalize := corpusCandidate && string(input.Formalize) == "true"
	corpus := explicitFormalize || (corpusCandidate && legacyPrefix)
	var profile string
	promptRow := !explicitFormalize && t.Kind == "" && len(input.Prompt) > 0 &&
		json.Unmarshal(input.Profile, &profile) == nil && profile == "prompt"
	if promptRow && corpus {
		// A usable prompt takes precedence over a prefix-only corpus match.
		var prompt string
		promptRow = json.Unmarshal(input.Prompt, &prompt) == nil && strings.TrimSpace(prompt) != ""
	}
	if t.Kind == "read" || promptRow {
		err := json.Unmarshal(raw, &t.taskInput)
		return t, false, err
	}

	// The burn decoder reads typed receipts before selecting and converting corpus rows.
	// Ordinary trunk proofs also accept arbitrary metadata under receipt field names.
	var receipt feedReceipt
	if err := json.Unmarshal(raw, &receipt); err == nil {
		t.feedReceipt = receipt
	} else if corpus || t.generatesRows() {
		return task{}, false, err
	}
	if !corpus {
		return t, false, nil
	}
	var row corpusRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return task{}, false, err
	}
	if proofWiki && row.Corpus != "proofwiki" {
		return t, true, nil
	}
	t, err := row.task()
	if err != nil {
		return task{}, false, fmt.Errorf("task %s: %w", row.ID, err)
	}
	if !legacyPrefix {
		t.Title, t.Corpus = row.Title, row.Corpus
	}
	t.TaskClass = class
	return t, false, nil
}

func decodeProfileTask(raw []byte, defaultProfile string) (task, error) {
	var t task
	input := struct {
		*taskInput
		TaskClass json.RawMessage `json:"task_class"`
	}{taskInput: &t.taskInput}
	if err := json.Unmarshal(raw, &input); err != nil {
		return task{}, err
	}
	_ = json.Unmarshal(input.TaskClass, &t.TaskClass)
	if t.Profile == "" {
		t.Profile = defaultProfile
		switch t.Kind {
		case "read":
			t.Profile = "prompt"
		case proofKind:
			t.Profile = "lean_proof"
		}
	}
	if !validProfile(t.Profile) || t.Kind == "read" && t.Profile != "prompt" || t.Kind == proofKind && t.Profile != "lean_proof" || t.MaxTurns < 0 {
		return task{}, fmt.Errorf("task %s: invalid profile or limit", t.ID)
	}
	if len(t.Params) > 0 {
		var params map[string]json.RawMessage
		if err := json.Unmarshal(t.Params, &params); err != nil || params == nil {
			return task{}, fmt.Errorf("task %s: params must be an object", t.ID)
		}
		if t.Profile == "lean_proof" {
			for name, dst := range map[string]*string{"project": &t.Project, "path": &t.Path, "file": &t.File, "decl": &t.Decl} {
				if raw, ok := params[name]; ok {
					var value string
					if err := json.Unmarshal(raw, &value); err != nil || *dst != "" && *dst != value {
						return task{}, fmt.Errorf("task %s: invalid or conflicting params.%s", t.ID, name)
					}
					*dst = value
				}
			}
		}
	}
	if t.generatesRows() {
		if err := json.Unmarshal(raw, &t.feedReceipt); err != nil {
			return task{}, err
		}
	}
	return t, nil
}

func readProfileTasks(p, defaultProfile string) ([]task, error) {
	f, e := os.Open(p)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	tasks, err := scanTasks(sc, defaultProfile, map[string]bool{}, false, false)
	if err == nil && len(tasks) == 0 {
		return nil, fmt.Errorf("no tasks")
	}
	return tasks, err
}

func scanTasks(sc *bufio.Scanner, defaultProfile string, ids map[string]bool, skipDuplicates, rejectSkipped bool) ([]task, error) {
	sc.Buffer(make([]byte, 4096), 16<<20)
	var tasks []task
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var t task
		var skip bool
		var e error
		if defaultProfile == "" {
			t, skip, e = decodeLegacyTask(sc.Bytes())
		} else {
			t, e = decodeProfileTask(sc.Bytes(), defaultProfile)
		}
		if e != nil {
			return nil, e
		}
		if skip {
			if rejectSkipped {
				return nil, fmt.Errorf("skipped inventory task %q", t.ID)
			}
			continue
		}
		if skipDuplicates && ids[t.ID] {
			continue
		}
		if !validTaskID.MatchString(t.ID) || t.ID == "." || t.ID == ".." || ids[t.ID] {
			return nil, fmt.Errorf("invalid or duplicate task id %q", t.ID)
		}
		ids[t.ID] = true
		switch {
		case t.isRead() && oneOf(t.Kind, "", "read"):
			if err := t.validateRead(); err != nil {
				return nil, fmt.Errorf("task %s: %w", t.ID, err)
			}
		case oneOf(t.Kind, "", proofKind, decomposeKind, formalizeKind):
			if t.generatesRows() && t.isRead() {
				return nil, fmt.Errorf("task %s: %s requires a proof profile", t.ID, t.Kind)
			}
			if t.Path == "" || strings.HasPrefix(t.Path, "/") || path.Clean(t.Path) == ".." || strings.HasPrefix(path.Clean(t.Path), "../") {
				return nil, fmt.Errorf("invalid task path %q", t.Path)
			}
			a, b, err := proofRegion(t.File, t.Decl)
			if err != nil {
				return nil, fmt.Errorf("task %s: %w", t.ID, err)
			}
			switch t.Kind {
			case decomposeKind:
				if !strings.Contains(t.File, helperStart) && !strings.Contains(t.File, helperEnd) {
					t.File = t.File[:a] + helperStart + helperEnd + t.File[a:]
					b += len(helperStart) + len(helperEnd)
				}
				if _, err := parseDecomposition(t.File[:b], t.Decl); err != nil {
					return nil, fmt.Errorf("task %s: %w", t.ID, err)
				}
				if t.DagDepth != nil && (*t.DagDepth < 0 || *t.DagDepth == int(^uint(0)>>1)) {
					return nil, fmt.Errorf("task %s: invalid DAG depth", t.ID)
				}
			case formalizeKind:
				form, err := parseFormalization(t.File, t.Decl)
				if err != nil || form.proposition != formalizeHole || strings.TrimSpace(t.Statement) == "" || len(t.SourceCitation) == 0 || t.BaseSHA != formalizeBase {
					return nil, fmt.Errorf("task %s: invalid formalize skeleton, source, citation, or base", t.ID)
				}
			}
		default:
			return nil, fmt.Errorf("task %s: unknown kind %q", t.ID, t.Kind)
		}
		tasks = append(tasks, t)
	}
	return tasks, sc.Err()
}
func (r *runState) runPlainWork(lane int, work runWork, previous *resumeState) attemptStats {
	if !work.task.isRead() {
		return r.runAttempt(work.ctx, lane, work.job, nil, nil)
	}
	var invalidAnswers rejectionStreak
	if previous != nil {
		invalidAnswers = previous.invalidAnswers[work.task.ID]
	}
	r.mu.Lock()
	past := r.attemptResults[work.task.ID]
	stuck := len(past) > 0 && past[len(past)-1].Outcome == "stuck_rejection"
	r.mu.Unlock()
	if stuck {
		return attemptStats{}
	}
	lastAttempt := max(work.attempt, r.opts.attempts)
	for ; work.attempt <= lastAttempt && !r.isDrained(); work.attempt++ {
		if previous != nil && previous.finished[resumeKey{work.task.ID, work.attempt}] {
			continue
		}
		stats := r.runAttempt(work.ctx, lane, work.job, &invalidAnswers, nil)
		switch stats.Outcome {
		case "accepted", "stuck_rejection", "budget":
			return stats
		case "model_unavailable":
			if r.followModelRetries != nil {
				return stats
			}
		}
	}
	return attemptStats{}
}

// A pooled task owns one checkpoint for the lifetime of its worker.
type attemptFork struct {
	afterTurn  int
	checkpoint *attemptCheckpoint
}

type attemptCheckpoint struct {
	attempt, turn       int
	world               *WorldCheckpoint
	messages            []Message
	cwd                 string
	shellSeed           uint64
	invalid, toolStreak rejectionStreak
	lastCheck           checkResult
	savedProof          *acceptedProof
	rejectedProofs      map[string]bool
	reviewedText        string
	reviewedRegion      string
	lengthContinuations int
	searchTurns         int
	searchNudgeSent     bool
}

func (r *runState) runAttempt(ctx context.Context, lane int, j job, invalidAnswers *rejectionStreak, fork *attemptFork) (stats attemptStats) {
	o, client := r.modelBackend(ctx)
	backend := backendFrom(ctx)
	ctx = context.WithValue(ctx, laneContextKey{}, lane)
	ctx = newRequestChain(ctx)
	t := j.task
	slotID, pinned := slotAffinityFrom(ctx)
	session := resumeKey{t.ID, j.attempt}
	if pinned {
		defer r.dynPacker.ReleaseSession(session)
	}
	var checkpoint *attemptCheckpoint
	if fork != nil {
		checkpoint = fork.checkpoint
	}
	startEvent := map[string]any{"event": "attempt_start", "lane": lane, "task": t.ID, "attempt": j.attempt}
	if pinned {
		startEvent["id_slot"] = slotID
	}
	if checkpoint != nil {
		startEvent["fork_from_attempt"], startEvent["fork_after_turn"] = checkpoint.attempt, checkpoint.turn
	}
	if !r.startAttempt(ctx, t.ID, startEvent) {
		return
	}
	var attemptCtx context.Context
	if o.attemptTimeout > 0 {
		var cancel context.CancelFunc
		attemptCtx, cancel = context.WithTimeoutCause(ctx, o.attemptTimeout, errAttemptTimeout)
		defer cancel()
		ctx = context.WithValue(attemptCtx, timedAttemptKey{}, true)
	}
	chainCtx := r.planChainContext(ctx, lane, t.ID, j.attempt)
	defer r.closePlanContext(chainCtx)
	r.laneState(lane, "busy")
	defer r.laneState(lane, "idle")
	defer func() { r.mu.Lock(); r.busy--; r.mu.Unlock() }()
	ctx = withMetricLaneState(ctx, func(state string) { r.laneState(lane, state) })
	started := time.Now()
	stats = attemptStats{ID: j.attempt, Outcome: "turn_limit", started: started, Duplicate: t.duplicateOf != "", Forked: checkpoint != nil}
	if invalidAnswers == nil {
		invalidAnswers = &rejectionStreak{}
	}
	var costs map[string]float64
	if o.specRun != nil {
		costs = map[string]float64{}
		ctx = context.WithValue(ctx, attemptCostsKey{}, costs)
	}
	if backend != nil {
		stats.Backend = backend.name
		stats.Round, _ = ctx.Value(backendRoundKey{}).(int)
	}
	var toolStreak rejectionStreak
	var savedProof *acceptedProof
	var rejectedProofs map[string]bool
	var finishSummary string
	var watchdog *laneWatchdog
	if o.stallTimeout > 0 {
		ctx, watchdog = startLaneWatchdog(ctx, o.stallTimeout)
	}
	// Keep the saved revision eligible for verification when a later check stops the tool loop.
	verificationCtx := ctx
	ctx, stopAttempt := context.WithCancelCause(ctx)
	defer stopAttempt(nil)
	publishSpecProof := func(file, region, summary string, check checkResult, verified verification) string {
		stats.Verdict = verified.kind()
		if t.duplicateOf != "" {
			if err := r.writeDuplicate(t, stats, stats.Verdict, region); err != nil {
				r.logAttempt(ctx, map[string]any{"event": "error", "task": t.ID, "attempt": j.attempt, "error": err.Error()})
				return "error"
			}
			return "accepted"
		}
		if stats.Verdict == "kernel_checked" {
			return r.acceptVerified(t, j.attempt, stats.Turns, stats.Usage, stats.Cost, region, check, summary, verified.Verdicts)
		}
		return r.acceptProvisional(t, j.attempt, stats.Turns, file, region, summary, verified)
	}
	defer func() {
		var verified verification
		var candidate string
		if o.specRun != nil && savedProof != nil && stats.Verdict == "" && stats.Outcome != "verifier_rejected" && !rejectedProofs[savedProof.region] {
			// Verify the checked revision against the run spec, including any additional gates.
			_, end, _ := proofRegion(t.File, t.Decl)
			candidate = savedProof.text + t.File[end:]
			target := path.Join(o.project.root(), t.Path)
			snapshot := NewFS(r.world)
			err := snapshot.Mkdir(path.Dir(target))
			if err == nil {
				err = snapshot.Write(target, candidate)
			}
			if err == nil {
				checked := func() (bool, string) { return true, "" }
				verified = r.verifySubmission(verificationCtx, snapshot, t, candidate, checked, lane, j.attempt, stats.Turns, &stats.Usage, &stats.Cost)
			} else {
				r.logAttempt(ctx, map[string]any{"event": "error", "task": t.ID, "attempt": j.attempt, "error": "restore checked proof: " + err.Error()})
			}
		}
		if watchdog != nil && watchdog.stop() && stats.Outcome != "infra_error" {
			stats.Outcome = "stall"
			r.logAttempt(ctx, map[string]any{"event": "watchdog", "lane": lane, "task": t.ID, "attempt": j.attempt, "timeout_ms": o.stallTimeout.Milliseconds()})
		}
		if stats.Outcome != "infra_error" && attemptCtx != nil && errors.Is(context.Cause(attemptCtx), errAttemptTimeout) {
			stats.Outcome = "attempt_timeout"
		}
		if errors.Is(context.Cause(ctx), errRunBudget) {
			stats.Outcome = "budget"
		}
		var exitReason string
		if o.specRun == nil && savedProof != nil && !t.generatesRows() {
			// Publish the verified revision even if the attempt ran out of room to finish.
			if stats.Outcome != "accepted" {
				exitReason = stats.Outcome
			}
			stats.Outcome = r.accept(t, j.attempt, stats.Turns, stats.Usage, stats.Cost, savedProof.region, savedProof.check, finishSummary)
			if stats.Outcome == "accepted" {
				stats.Verdict = "kernel_checked"
			}
		} else if verified.Reject == "" && verified.kind() == "kernel_checked" {
			exitReason = stats.Outcome
			stats.Outcome = publishSpecProof(candidate, savedProof.region, "", savedProof.check, verified)
		} else if verified.Reject == "fail" {
			exitReason, stats.Outcome = stats.Outcome, "verifier_rejected"
		}
		stats.recoverable = r.plainBudget != nil && stats.Outcome == "budget"
		stats.finished = time.Now()
		stats.WallMS = stats.finished.Sub(started).Milliseconds()
		r.mu.Lock()
		r.attemptResults[t.ID] = append(r.attemptResults[t.ID], stats)
		if stats.Outcome == "infra_error" {
			r.infraErrors++
		}
		r.mu.Unlock()
		outcome := stats.Outcome
		if o.specRun != nil && failoverOutcome(outcome) {
			outcome = "backend_failover"
		}
		entry := map[string]any{"event": "attempt_end", "lane": lane, "task": t.ID, "attempt": j.attempt, "attempts_used": 1, "outcome": outcome, "failure_class": stats.Outcome, "turns": stats.Turns, "usage": stats.Usage, "cost": stats.Cost, "wall_ms": stats.WallMS, "lean_checks": stats.LeanChecks, "last_lean_outcome": stats.LastLeanOutcome, "verdict": stats.Verdict}
		if stats.Forked {
			entry["forked"] = true
		}
		if exitReason != "" {
			entry["exit_reason"] = exitReason
		}
		if stats.recoverable {
			entry["recoverable"] = true
		}
		r.logAttempt(ctx, entry)
	}()
	if o.boxRate > 0 && !r.reserve(0) {
		stats.Outcome = "budget"
		return
	}
	transcriptDir := filepath.Join(o.out, "transcripts", t.ID)
	transcriptOK := func(err error) bool {
		if err != nil {
			stats.Outcome = "error"
			r.logAttempt(ctx, map[string]any{"event": "error", "task": t.ID, "attempt": j.attempt, "error": "transcript: " + err.Error()})
			return false
		}
		return true
	}
	transcript, e := openRunTranscript(filepath.Join(transcriptDir, fmt.Sprintf("%d.jsonl.gz", j.attempt)))
	if !transcriptOK(e) {
		return
	}
	defer func() { transcriptOK(transcript.file.Close()) }()
	writeTranscript := func(v any) bool {
		record, ok := v.(map[string]any)
		if ok {
			record["run"] = r.runID
		}
		return transcriptOK(transcript.write(r.redact(v)))
	}
	var f *FS
	if checkpoint != nil {
		f = checkpoint.world.Fork()
	} else {
		f = NewFS(r.world)
		if o.specRun != nil {
			f.readOnly = o.specRun.spec.World.Access == "read_only"
		}
	}
	target := path.Join(o.project.root(), t.Path)
	if checkpoint == nil && !t.isRead() {
		if e := f.Mkdir(path.Dir(target)); e != nil {
			stats.Outcome = "error"
			r.logAttempt(ctx, map[string]any{"event": "error", "lane": lane, "task": t.ID, "error": e.Error()})
			return
		}
		if e := f.Write(target, t.File); e != nil {
			stats.Outcome = "error"
			r.logAttempt(ctx, map[string]any{"event": "error", "lane": lane, "task": t.ID, "error": e.Error()})
			return
		}
	}
	sh := NewShell(f)
	sh.leanTimeout = o.leanTimeout
	if o.specRun != nil && o.specRun.spec.Sudo != nil {
		sh.sudo = &sudoSession{
			spec: o.specRun.spec.Sudo, out: o.out, task: t.ID, attempt: j.attempt,
			redact: func(text string) string { return r.redact(text).(string) },
		}
		if backend != nil && backend.spec != nil && backend.spec.Billing == "rental" {
			now := time.Now()
			sh.sudo.budgetDeadline = now.Add(r.rentalRemaining(backend, now))
		}
	}
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		sh.mu.Lock()
		defer sh.mu.Unlock()
		for k, v := range sh.census {
			r.census[k] += v
		}
	}()
	prompt, tools := systemPrompt, toolSpecs
	maxTurns, maxTokens := o.maxTurns, o.maxTokens
	var user string
	if o.specRun != nil {
		sh.commandOptions = o.specRun.commandOptions
		if t.isRead() && checkpoint == nil {
			overflow := o.specRun.spec.Prompt != nil && o.specRun.spec.Prompt.InlineOverflow == "truncate_tail"
			t.specUser, t.inlineOmissions, e = t.specReadMessage(r.world, o.inlineMax, overflow)
			if e != nil {
				stats.Outcome = "error"
				r.logAttempt(ctx, map[string]any{"event": "error", "task": t.ID, "error": e.Error()})
				return
			}
		}
		prompt, tools, user, maxTurns, maxTokens = o.specRun.assemble(t, o)
		if len(t.inlineOmissions) > 0 {
			r.logAttempt(ctx, map[string]any{"event": "inline_truncated", "task": t.ID, "attempt": j.attempt, "omissions": t.inlineOmissions})
		}
	} else if t.isRead() {
		prompt, tools = readSystemPrompt, readTools
		user, e = t.readMessage(r.world, o.inlineMax)
		if e != nil {
			stats.Outcome = "error"
			r.logAttempt(ctx, map[string]any{"event": "error", "lane": lane, "task": t.ID, "error": e.Error()})
			return
		}
		if t.MaxTurns > 0 {
			maxTurns = t.MaxTurns
		}
	} else if t.generatesRows() {
		prompt, user = t.rowPrompt()
	} else {
		if o.golf {
			prompt += " After a successful check, make a short proof-golf pass; check any edited proof again before finish."
		}
		if o.checkMode == "review" {
			prompt = strings.Replace(prompt, "Fix Lean errors and region warnings.", "Treat review comments as suggestions, not Lean results.", 1)
			prompt = strings.Replace(prompt, "When the proof is ready and lean_check accepts, call finish with status proved; if you cannot solve it, call finish with status stuck and explain the obstacle.", "Use lean_check for model review, then call finish with status proved when ready; Lean will check the proof later. If you cannot solve it, call finish with status stuck and explain the obstacle.", 1)
		}
		if o.searchTool {
			prompt += " For lemma search, place exact? or apply? at a goal in the assigned proof and call lean_search. It returns Lean suggestions in the file's current context; continue editing and use lean_check for acceptance."
			tools = append(append([]any(nil), toolSpecs...), toolSpec("lean_search", "Run exact? or apply? in the assigned proof and return Lean diagnostics; does not accept the proof", map[string]any{"path": map[string]any{"type": "string"}}, nil))
		}
		user = t.proofUserMessage(o.contextEconomy.FrontLoadContext)
	}

	sorryGoals := !t.isRead() && !t.generatesRows() && o.sorryGoalsEnabled()
	if sorryGoals {
		prompt += "\nlean_check shows goals while sorry remains in the assigned proof. Checks with sorry are always incomplete."
	}
	messages := []Message{{Role: "system", Content: prompt}, {Role: "user", Content: user}}
	var promptEstimate promptTracker
	firstTurn, lengthContinuations := 1, 0
	var searchTurns int
	var searchNudgeSent bool
	var privateInvalid rejectionStreak
	var last checkResult
	var reviewedText, reviewedRegion string
	if checkpoint != nil {
		// Messages already in the prefix are immutable. Clipping forces an
		// append to allocate separate storage for the fork's continuation.
		messages = slices.Clip(checkpoint.messages)
		firstTurn, lengthContinuations = checkpoint.turn+1, checkpoint.lengthContinuations
		sh.cwd, sh.randomSeed = checkpoint.cwd, checkpoint.shellSeed
		privateInvalid, toolStreak = checkpoint.invalid, checkpoint.toolStreak
		invalidAnswers = &privateInvalid
		last, reviewedText, reviewedRegion = checkpoint.lastCheck, checkpoint.reviewedText, checkpoint.reviewedRegion
		savedProof, rejectedProofs = checkpoint.savedProof, maps.Clone(checkpoint.rejectedProofs)
		searchTurns, searchNudgeSent = checkpoint.searchTurns, checkpoint.searchNudgeSent
		if !writeTranscript(map[string]any{"type": "checkpoint", "turn": checkpoint.turn, "from_attempt": checkpoint.attempt, "messages": messages}) {
			return
		}
	} else {
		for _, message := range messages {
			if !writeTranscript(map[string]any{"type": "message", "turn": 0, "message": message}) {
				return
			}
		}
	}
	var turns int
	var totalUsage Usage
	var totalCost float64
	var checkMu sync.Mutex
	var shellCheckMu sync.Mutex
	var shellLeanChecked bool
	var reviewStop string
	checkProof := func(ctx context.Context, dir, requested string) (string, string, string) {
		checkMu.Lock()
		defer checkMu.Unlock()
		stats.LeanChecks++
		last = checkResult{}
		reviewedText, reviewedRegion = "", ""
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
		var text, region string
		var hasSorry bool
		var err error
		req := checkRequest{Decl: t.Decl}
		if t.generatesRows() {
			text, region, err = t.validateEdit(v)
			req.Kind = t.Kind
		} else {
			text, region, hasSorry, err = validateProofForCheck(t.File, v, t.Decl, sorryGoals)
		}
		if err != nil {
			if strings.Contains(err.Error(), "forbidden") {
				outcome = "filtered"
			}
			return err.Error(), outcome, class
		}
		if o.checkMode == "review" {
			a, b, _ := proofRegion(t.File, t.Decl)
			file := t.File[:a] + region + t.File[b:]
			result, verdict, reviewErr := r.review(ctx, f, t, file, lane, j.attempt, turns, &totalUsage, &totalCost)
			if reviewErr != nil {
				reviewStop = backendReviewOutcome(reviewErr)
				if errors.Is(reviewErr, context.DeadlineExceeded) {
					return "Model review timed out; retry lean_check: " + reviewErr.Error(), "timeout", "timeout"
				}
				return "Model review (not Lean): " + reviewErr.Error(), "review_error", "error"
			}
			reviewedText, reviewedRegion = text, region
			return result, verdict, "ok"
		}
		req.Text, req.SorryGoals = text, hasSorry
		last, err = r.requestCheck(ctx, req)
		if err != nil {
			r.logAttempt(ctx, map[string]any{"event": "error", "task": t.ID, "attempt": j.attempt, "error": "Lean check: " + err.Error()})
			if errors.Is(err, errLeanNodeUnavailable) {
				stats.Outcome = "infra_error"
				stopAttempt(errLeanNodeUnavailable)
				return "", "infra_error", "infra_error"
			}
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
		if t.Kind == formalizeKind && (outcome == "already_in_mathlib" || outcome == "trivial") {
			r.log(map[string]any{"event": "formalize_guard", "task": t.ID, "outcome": outcome, "lemma": last.Lemma, "statement": region})
		}
		if outcome == "" {
			if last.Accepted {
				outcome = "accepted"
			} else {
				outcome = "error"
			}
		}
		if last.Accepted && !hasSorry {
			savedProof = &acceptedProof{text: text, region: region, check: last}
		}
		data, _ := json.Marshal(last)
		return string(data), outcome, "ok"
	}
	if !t.isRead() {
		sh.leanCheck = func(ctx context.Context, dir, requested string) (string, bool) {
			shellCheckMu.Lock()
			defer shellCheckMu.Unlock()
			shellLeanChecked = true
			result, outcome, class := checkProof(ctx, dir, requested)
			r.logAttempt(ctx, map[string]any{"event": "shell_lean_check", "outcome": outcome})
			stats.LastLeanOutcome = outcome
			stats.lastLeanAt = time.Now()
			return result, class == "ok"
		}
	}
	badFinish := 0
	for turn := firstTurn; turn <= maxTurns; turn++ {
		turns = turn
		stats.Turns = turn - firstTurn + 1
		if ctx.Err() != nil {
			stats.Outcome = "error"
			r.mu.Lock()
			if r.accepted[t.ID] {
				stats.Outcome = "canceled_sibling_won"
			}
			r.mu.Unlock()
			return
		}
		peak := o.peak()
		if peak && !o.allowPeak {
			stats.Outcome = "peak"
			r.logAttempt(ctx, map[string]any{"event": "peak_gate", "state": "hold", "lane": lane, "task": t.ID, "attempt": j.attempt, "turn": turn})
			return
		}
		if fork != nil && fork.checkpoint == nil && turn-1 == fork.afterTurn {
			fork.checkpoint = &attemptCheckpoint{
				attempt: j.attempt, turn: turn - 1, world: f.Checkpoint(), messages: slices.Clone(messages),
				cwd: sh.cwd, shellSeed: sh.randomSeed, invalid: *invalidAnswers, toolStreak: toolStreak,
				lastCheck: last, reviewedText: reviewedText, reviewedRegion: reviewedRegion, lengthContinuations: lengthContinuations,
				savedProof: savedProof, rejectedProofs: maps.Clone(rejectedProofs), searchTurns: searchTurns, searchNudgeSent: searchNudgeSent,
			}
			privateInvalid = *invalidAnswers
			invalidAnswers = &privateInvalid
			stats.Forked = true
			r.logAttempt(ctx, map[string]any{"event": "attempt_checkpoint", "task": t.ID, "attempt": j.attempt, "turn": turn - 1})
		}
		body := o.proofRequest(messages, tools, maxTokens)
		r.laneState(lane, "waiting_model")
		var comp completion
		var admission admissionResult
		var cost float64
		start := time.Now()
		if o.specRun != nil {
			requestCtx := r.planChainContext(ctx, lane, t.ID, j.attempt)
			comp, admission, cost, e = r.specModelRequest(requestCtx, body, &promptEstimate, o.prices(), peak, lane, t.ID, j.attempt, turn, 0)
			r.laneState(lane, "busy")
		} else {
			r.laneState(lane, "waiting_model")
			var budgetStopped <-chan struct{}
			if r.plainBudget != nil {
				budgetStopped = r.plainBudget.intake.Done()
			}
			limited := r.admission != nil || r.liveInflight != nil
			if limited {
				resume := func() {}
				if o.provider == "sail" && o.sailTier == "flex" {
					resume = pauseLaneWatchdog(ctx)
				}
				admitErr := r.acquireModelSlot(ctx, budgetStopped)
				resume()
				if admitErr != nil {
					stats.Outcome = "error"
					if errors.Is(admitErr, errRunBudget) {
						stats.Outcome = "budget"
					}
					return
				}
			}
			estimateBody := any(body)
			if client.plan != nil || o.provider == "sail" && o.sailTier == "flex" {
				estimateBody = planEstimateBody(body)
			}
			raw, _ := json.Marshal(estimateBody)
			estimate := o.prices().cost(Usage{PromptCacheMiss: int64(len(raw)), Completion: int64(maxTokens)}, peak)
			if r.plainBudget != nil {
				bill := &plainBilling{run: r, task: t.ID, lane: lane, attempt: j.attempt, turn: turn,
					prices: o.prices(), peak: peak, estimate: estimate}
				requestCtx := context.WithValue(ctx, plainBillingKey{}, bill)
				comp, admission, e = r.modelRequestTracked(r.observeHTTP(requestCtx, lane, t.ID, j.attempt, turn, 0), body, &promptEstimate)
				comp.Usage, cost = bill.usage, bill.cost
			} else if budgetErr := r.reserveModel(ctx, estimate); budgetErr != nil {
				if limited {
					r.releaseModelSlot()
				}
				stats.Outcome = "error"
				if errors.Is(budgetErr, errBackendBudget) || errors.Is(budgetErr, errRunBudget) {
					stats.Outcome = "budget"
					detail := "budget gate"
					if backend != nil {
						stats.Outcome, detail = "backend_budget", budgetErr.Error()
					}
					r.logAttempt(ctx, map[string]any{"event": "budget_gate", "lane": lane, "task": t.ID, "attempt": j.attempt, "turn": turn, "error": detail})
				}
				return
			} else {
				start = time.Now()
				requestCtx := r.retryChargeContext(ctx, o.prices(), peak, estimate)
				requestCtx = r.planChainContext(requestCtx, lane, t.ID, j.attempt)
				comp, admission, e = r.modelRequestTracked(r.observeHTTP(requestCtx, lane, t.ID, j.attempt, turn, 0), body, &promptEstimate, func() bool { return o.boxRate == 0 || r.reserve(0) })
			}
			if limited {
				r.releaseModelSlot()
			}
			r.laneState(lane, "busy")
			if r.plainBudget == nil {
				cost = r.finishModelRequest(ctx, &comp, e, o.prices(), peak, estimate)
			}
		}
		totalUsage.Prompt += comp.Usage.Prompt
		totalUsage.Details.Reasoning += comp.Usage.Details.Reasoning
		totalUsage.PromptCacheHit += comp.Usage.PromptCacheHit
		totalUsage.PromptCacheMiss += comp.Usage.PromptCacheMiss
		totalUsage.Completion += comp.Usage.Completion
		totalCost += cost
		stats.Usage = totalUsage
		stats.Cost = totalCost
		entry := map[string]any{"event": "request", "provider": o.provider, "lane": lane, "task": t.ID, "attempt": j.attempt, "turn": turn, "usage": comp.Usage, "cost": cost, "latency_ms": comp.TotalMS, "first_token_ms": comp.FirstTokenMS, "http_status": comp.HTTPStatus, "retry_count": comp.RetryCount, "retry_reasons": comp.RetryReasons, "connection_id": comp.ConnectionID, "connection_ids": comp.ConnectionIDs, "connection_reused": comp.ConnectionReused, "bytes_sent": comp.BytesSent, "bytes_received": comp.BytesReceived, "finish_reason": comp.Finish, "tool_calls": len(comp.Message.ToolCalls)}
		if r.plainBudget != nil {
			entry["metered_attempts"] = true
		}
		if pinned {
			entry["id_slot"] = slotID
			r.dynPacker.RecordSessionTokens(session, comp.Usage.Prompt)
		}
		admission.addTo(entry)
		if o.provider == "sail" {
			entry["tier"] = o.sailTier
			addFlexJournal(entry, comp)
		}
		if client.plan != nil {
			r.addPlanJournal(entry, comp, lane, t.ID, turn)
		}
		denom := comp.Usage.PromptCacheHit + comp.Usage.PromptCacheMiss
		if denom > 0 {
			entry["cache_hit_share"] = float64(comp.Usage.PromptCacheHit) / float64(denom)
		}
		if e != nil {
			stats.Outcome = "error"
			var he *planHTTPError
			if backend == nil && errors.As(e, &he) && (he.status == 403 || he.status == 503) {
				r.mu.Lock()
				if r.planFatal == nil {
					r.planFatal = e
				}
				r.mu.Unlock()
				r.drain()
			}
			if backend != nil && ctx.Err() == nil && transientModelFailure(comp, e) {
				stats.Outcome = "backend_unavailable"
			} else if backend == nil && o.specRun == nil && ctx.Err() == nil && !r.isDrained() &&
				!errors.Is(e, context.Canceled) && !errors.Is(e, errBoxBudget) &&
				!errors.Is(e, errRunBudget) && !errors.Is(e, errBackendBudget) && transientModelFailure(comp, e) {
				stats.Outcome = "model_unavailable"
			}
			if backend == nil && errors.Is(e, errPlanLimit) {
				stats.Outcome = "plan_limit"
				r.drain()
				r.logAttempt(ctx, map[string]any{"event": "plan_limit", "lane": lane, "task": t.ID})
			}
			if errors.Is(e, errBoxBudget) || r.plainBudget != nil && errors.Is(e, errRunBudget) {
				stats.Outcome = "budget"
			}
			if backend != nil && (errors.Is(e, errBackendBudget) || errors.Is(e, errRunBudget)) {
				stats.Outcome = "backend_budget"
				r.logAttempt(ctx, map[string]any{"event": "budget_gate", "lane": lane, "task": t.ID, "attempt": j.attempt, "turn": turn, "error": e.Error()})
			}
			if ctx.Err() != nil {
				r.mu.Lock()
				if r.accepted[t.ID] {
					stats.Outcome = "canceled_sibling_won"
				}
				r.mu.Unlock()
			}
			entry["error"] = modelJournalError(comp.HTTPStatus, e)
			r.logAttempt(ctx, entry)
			writeTranscript(map[string]any{"type": "completion", "turn": turn, "message": comp.Message, "usage": comp.Usage, "cost": cost, "error": e.Error()})
			return
		}
		r.logAttempt(ctx, entry)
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
			if t.isRead() {
				continuation[1].Content = "Your last response reached the output limit and was discarded. Continue from the earlier messages and keep your next tool call or answer short."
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
		searchOnly, resetSearch := true, false
		for _, call := range comp.Message.ToolCalls {
			if call.Function.Name != "bash" && call.Function.Name != "lean_search" {
				searchOnly = false
			}
			if call.Function.Name == "edit_file" {
				resetSearch = true
			}
			if ctx.Err() != nil {
				return
			}
			if o.boxRate > 0 && !r.reserve(0) {
				stats.Outcome = "budget"
				r.logAttempt(ctx, map[string]any{"event": "budget_gate", "lane": lane, "task": t.ID, "attempt": j.attempt, "turn": turn, "error": "budget gate"})
				return
			}
			r.laneState(lane, "waiting_tool")
			start = time.Now()
			result := ""
			done := false
			class := "ok"
			leanOutcome := ""
			var commands []string
			var contextResult contextToolResult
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
			if o.specRun != nil && !allowedProfileTool(tools, call.Function.Name) {
				result, class = "unknown tool", "not_found"
			} else if t.isRead() && oneOf(call.Function.Name, "submit_answer", "submit") {
				schema := t.readSchema
				if o.specRun != nil {
					schema = nil
				}

				answer, fingerprint, err := submitReadAnswer(schema, call.Function.Arguments)
				var verified verification
				if err == nil && o.specRun != nil {
					verified = r.verifySubmission(ctx, f, t, string(answer), nil, lane, j.attempt, turn, &totalUsage, &totalCost)
					if verified.Reject == "fail" {
						stats.Outcome, done = "verifier_rejected", true
						result = verified.Feedback
					} else if verified.Reject == "feedback" {
						err = errors.New(verified.Feedback)
						value, _ := decodeReadJSON(answer)
						raw, _ := json.Marshal(canonicalReadValue(value))
						fingerprint = digest(string(raw))
					}
					stats.Usage, stats.Cost = totalUsage, totalCost
				}
				if done {
					class = "verifier_rejected"
				} else if err != nil {
					result, class = err.Error(), "invalid_answer"
					n := invalidAnswers.record(fingerprint)
					entry := map[string]any{"event": "answer_invalid", "task": t.ID, "attempt": j.attempt, "turn": turn, "fingerprint": fingerprint, "count": n}
					if stats.Forked {
						entry["forked"] = true
					}
					r.logAttempt(ctx, entry)
					warn, stop := 2, 3
					if o.specRun != nil {
						warn, stop = o.rejectionWarn, o.rejectionStop
					}
					if n == warn {
						result += "\nRepeated identical submission: revise the answer."
					}
					if n >= stop {
						stats.Outcome, done = "stuck_rejection", true
						r.logAttempt(ctx, map[string]any{"event": "stuck_rejection", "lane": lane, "task": t.ID, "attempt": j.attempt, "class": class, "count": n, "last_message": truncateBytes(result)})
					}
				} else {
					row := readAnswer{ID: t.ID, Provider: o.provider, Model: o.model, Answer: answer, Turns: turn, Usage: totalUsage, USD: totalCost, APIEquivalentUSD: totalCost}
					row.Backend = stats.Backend
					row.Verdict, row.Verifiers = "schema_valid", verified.Verdicts
					if o.specRun != nil {
						row.Verdict = verified.kind()
					}
					stats.Verdict = row.Verdict
					if o.provider == "openai-plan" {
						row.USD = 0
					}
					if backend != nil && backend.spec != nil {
						row.USD, row.APIEquivalentUSD = costs["metered"], costs["plan"]
					}
					if o.boxRate > 0 && o.provider != "openai-plan" {
						row.USD, row.APIEquivalentUSD = 0, totalUsage.Cost(false)
					}
					if t.duplicateOf != "" {
						err = r.writeDuplicate(t, stats, row.Verdict, string(answer))
						stats.Outcome = "accepted"
						if err != nil {
							stats.Outcome = "error"
						}
					} else {
						stats.Outcome, err = r.acceptRead(row)
					}
					result, done = stats.Outcome, true
					if err != nil {
						class = "error"
						r.logAttempt(ctx, map[string]any{"event": "error", "lane": lane, "task": t.ID, "attempt": j.attempt, "error": "write answer: " + err.Error()})
					}
				}
			} else if t.isRead() && call.Function.Name != "bash" {
				result, class = "unknown tool", "not_found"
			} else if e = json.Unmarshal([]byte(call.Function.Arguments), &a); e != nil {
				result = "invalid tool arguments"
				class = "error"
			} else {
				switch call.Function.Name {
				case "bash":
					commands = shellCommandWords(a.Command)
					dir := sh.cwd
					shellLeanChecked = false
					result, e = sh.runForTool(ctx, a.Command)
					if o.contextEconomy.CompactToolOutput {
						contextResult = shellContextResult(dir, a.Command, e == nil, shellLeanChecked)
						if contextResult.path != "" {
							if _, ok := f.Read(contextResult.path); !ok {
								contextResult = contextToolResult{}
							}
						}
					}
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
					if e != nil && !strings.HasSuffix(result, e.Error()+"\n") {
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
						contextResult.path = p
					}
				case "lean_check":
					result, leanOutcome, class = checkProof(ctx, sh.cwd, a.Path)
					contextResult.lean = true
				case "lean_search":
					if !o.searchTool || t.generatesRows() {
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
				case "finish", "submit":
					if a.Status == "stuck" {
						result = "stopped"
						stats.Outcome = "stuck"
						if t.Kind == formalizeKind && (last.Outcome == "already_in_mathlib" || last.Outcome == "trivial") {
							stats.Outcome = last.Outcome
						}
						done = true
					} else if a.Status != "proved" {
						result = "status must be proved or stuck"
					} else if o.specRun != nil {
						v, _ := f.Read(target)
						text, region, ve := validateProof(t.File, v, t.Decl)
						if ve != nil {
							result, class = ve.Error(), "refused"
							break
						}
						check := func() (bool, string) {
							if savedProof != nil && text == savedProof.text && region == savedProof.region {
								last = savedProof.check
								return true, ""
							}
							message, _, class := checkProof(ctx, sh.cwd, "")
							if class == "timeout" && errors.Is(context.Cause(ctx), errAttemptTimeout) {
								stats.Outcome = "infra_error"
							}
							return last.Accepted, message
						}
						verified := r.verifySubmission(ctx, f, t, v, check, lane, j.attempt, turn, &totalUsage, &totalCost)
						stats.Usage, stats.Cost = totalUsage, totalCost
						if stats.Outcome == "infra_error" {
							break
						}
						if ctx.Err() != nil {
							return
						}
						if verified.Reject != "" {
							if rejectedProofs == nil {
								rejectedProofs = map[string]bool{}
							}
							rejectedProofs[region] = true
						}
						switch verified.Reject {
						case "feedback":
							result, class = verified.Feedback, "verifier_rejected"
						case "fail":
							result, class = verified.Feedback, "verifier_rejected"
							stats.Outcome, done = "verifier_rejected", true
						default:
							stats.Outcome = publishSpecProof(v, region, a.Summary, last, verified)
							result, done = stats.Outcome, true
						}
					} else if o.checkMode == "review" {
						v, _ := f.Read(target)
						text, region, ve := validateProof(t.File, v, t.Decl)
						if ve != nil {
							result, class = ve.Error(), "refused"
							break
						}
						start, end, _ := proofRegion(t.File, t.Decl)
						v = t.File[:start] + region + t.File[end:]
						verdict := stats.LastLeanOutcome
						if text != reviewedText || region != reviewedRegion {
							_, verdict, ve = r.review(ctx, f, t, v, lane, j.attempt, turns, &totalUsage, &totalCost)
							if ve != nil {
								reviewStop = backendReviewOutcome(ve)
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
						text, region, ve := t.validateEdit(v)
						if ve != nil || savedProof == nil || text != savedProof.text || region != savedProof.region {
							result = "proof must pass lean_check after the last edit"
							// A model that keeps claiming success without a passing check burns turns; stop on the second claim.
							badFinish++
							if badFinish >= 2 {
								stats.Outcome = "unverified_finish"
								result = "stopped: the current proof must pass lean_check"
								done = true
							}
						} else {
							done = true
							if t.generatesRows() {
								var fidelity fidelityVerdict
								if t.Kind == formalizeKind {
									fidelity, ve = r.judgeFidelity(ctx, t, region, lane, j.attempt, turns, &totalUsage, &totalCost)
									stats.Usage, stats.Cost = totalUsage, totalCost
									if ve != nil {
										r.logAttempt(ctx, map[string]any{"event": "error", "task": t.ID, "attempt": j.attempt, "error": "fidelity check: " + ve.Error()})
										result, stats.Outcome = "fidelity check failed", "error"
										if errors.Is(ve, errBackendBudget) || errors.Is(ve, errRunBudget) {
											stats.Outcome = "budget"
											if backend != nil {
												stats.Outcome = "backend_budget"
											}
										}
										break
									}
									if fidelity.Verdict != "match" {
										result, stats.Outcome = "fidelity "+fidelity.Verdict, "fidelity_"+fidelity.Verdict
										break
									}
								}
								stats.Outcome = r.publishRows(t, text, savedProof.check, fidelity)
								if stats.Outcome == "accepted" {
									stats.Verdict = "feed_exported"
								}
								result = stats.Outcome
							} else {
								result, stats.Outcome = "accepted", "accepted"
								finishSummary = a.Summary
							}
						}
					}
				default:
					result = "unknown tool"
				}
			}
			if call.Function.Name == "lean_check" && contextResult.lean || call.Function.Name == "bash" && shellLeanChecked {
				resetSearch = true
			}
			if reviewStop != "" {
				stats.Outcome, done = reviewStop, true
				stats.Usage, stats.Cost = totalUsage, totalCost
			}
			if call.Function.Name == "lean_check" {
				stats.LastLeanOutcome = leanOutcome
				stats.Usage, stats.Cost = totalUsage, totalCost
				stats.lastLeanAt = time.Now()
			}
			if class == "ok" && (result == "file not found" || result == "unknown tool") {
				class = "not_found"
			}
			if result == "invalid tool arguments" || (call.Function.Name == "lean_search" && (class == "refused" || class == "not_found")) {
				searchOnly = false
			}
			// Break only deterministic interface failures, not Lean proof diagnostics that
			// may change as the proof evolves.
			if (call.Function.Name == "edit_file" || call.Function.Name == "lean_check" || call.Function.Name == "lean_search") && (class == "not_found" || class == "refused" || (call.Function.Name == "edit_file" && class == "error")) {
				key := call.Function.Name + ":" + result
				n := toolStreak.record(key)
				if o.rejectionWarn > 0 && n == o.rejectionWarn {
					result += "\nRepeated identical tool error: correct the arguments or finish with status stuck."
				}
				if o.rejectionStop > 0 && n >= o.rejectionStop {
					stats.Outcome, done = "stuck_rejection", true
					r.logAttempt(ctx, map[string]any{"event": "stuck_rejection", "lane": lane, "task": t.ID, "attempt": j.attempt, "class": call.Function.Name + ":" + class, "count": n, "last_message": truncateBytes(result)})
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
			r.logAttempt(ctx, entry)
			r.laneState(lane, "busy")
			laneProgress(ctx)
			if stats.Outcome == "infra_error" {
				return
			}
			toolMessage := Message{Role: "tool", ToolCallID: call.ID, Content: result, contextResult: contextResult}
			if !writeTranscript(map[string]any{"type": "message", "turn": turn, "message": toolMessage}) {
				return
			}
			messages = append(messages, toolMessage)
			if done {
				return
			}
		}
		if resetSearch {
			searchTurns = 0
		} else if searchOnly {
			searchTurns++
		}
		if o.searchNudge > 0 && !searchNudgeSent && searchTurns >= o.searchNudge && savedProof == nil && turn < maxTurns && !t.isRead() && !t.generatesRows() && o.checkMode != "review" && allowedProfileTool(tools, "edit_file") && allowedProfileTool(tools, "lean_check") && allowedProfileTool(tools, "finish") {
			message := Message{Role: "user", Content: searchNudgeMessage}
			if !writeTranscript(map[string]any{"type": "message", "turn": turn, "message": message}) {
				return
			}
			messages = append(messages, message)
			searchNudgeSent = true
			r.logAttempt(ctx, map[string]any{"event": "search_nudge", "lane": lane, "task": t.ID, "attempt": j.attempt, "turn": turn, "search_turns": searchTurns})
		}
	}
	return
}
func (r *runState) accept(t task, attempt, turn int, u Usage, cost float64, region string, check checkResult, summary string) string {
	return r.acceptVerified(t, attempt, turn, u, cost, region, check, summary, nil)
}

func (r *runState) acceptVerified(t task, attempt, turn int, u Usage, cost float64, region string, check checkResult, summary string, verdicts []stageVerdict) string {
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
	meta, _ := json.MarshalIndent(map[string]any{"attempt": attempt, "turns": turn, "usage": u, "cost": cost, "summary": summary, "verdict": "kernel_checked"}, "", "  ")
	checkJSON, _ := json.MarshalIndent(check, "", "  ")
	if len(verdicts) > 0 {
		data, _ := json.MarshalIndent(verdicts, "", "  ")
		if e = writeAtomic(filepath.Join(dir, "verifiers.json"), append(data, '\n')); e != nil {
			packetErr = e
			return "error"
		}
	}
	for _, output := range []struct {
		name string
		data []byte
	}{
		{"decl.lean", []byte(region)}, {"file.lean", []byte(t.File[:a] + region + t.File[b:])}, {"check.json", append(checkJSON, '\n')}, {"meta.json", append(meta, '\n')},
	} {
		if r.opts.specRun == nil {
			e = writeAtomicMode(filepath.Join(dir, output.name), output.data, 0644)
		} else {
			e = writeAtomic(filepath.Join(dir, output.name), output.data)
		}
		if e != nil {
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
	infraErrors := r.infraErrors
	leanNodeIssue := r.leanNodeIssue
	failed := 0
	for task, attempts := range r.attemptResults {
		if !r.accepted[task] && len(attempts) > 0 && !oneOf(attempts[len(attempts)-1].Outcome, "accepted", "infra_error") {
			failed++
		}
	}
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
	value := map[string]any{"health": r.client.health.status(time.Now()), "busy": busy, "accepted": accepted, "failed": failed, "infra_error": infraErrors, "total": total, "spent": spent, "cache_hit_percent": hit, "connections": r.connectionCount(), "census": top, "draining": r.isDrained(), "updated_at": timestamp()}
	if leanNodeIssue != "" {
		value["lean_node_issue"] = leanNodeIssue
	}
	if leanNodeIssue == "node_stall" {
		value["lean_node_reason"] = leanStallReason
	}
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
		fmt.Fprintf(os.Stderr, "lanes %d accepted %d/%d infra_error %d $%.4f cache %.1f%% connections %d census %s\n", busy, accepted, total, infraErrors, spent, hit, r.connectionCount(), strings.Join(top, ","))
	}
}
func runCommand(ctx context.Context, o runOptions) error {
	if o.maxRPM < 0 {
		return fmt.Errorf("--max-rpm must be nonnegative")
	}
	if err := o.contextEconomy.validate(); err != nil {
		return err
	}
	if o.provider == "" {
		o.provider = "deepseek"
	}
	if err := o.subqPermits.validate(o.provider, o.backendsFile != "" || o.specRun != nil); err != nil {
		return err
	}
	if o.tasksFollow && (o.specRun != nil || o.canary > 0) {
		return fmt.Errorf("--tasks-follow requires a plain run without --canary")
	}
	if o.maxInflightFile != "" && o.specRun != nil {
		return fmt.Errorf("--max-inflight-file requires a flag-based run")
	}
	if o.dynpack.enabled {
		if o.backendsFile != "" || o.specRun != nil || o.provider == "openai-plan" {
			return fmt.Errorf("--dynpack requires a single llama-server backend configured with --base-url")
		}
		if err := o.dynpack.configure(o.baseURL); err != nil {
			return err
		}
	}
	// Older journals can contain an empty effort in their resume signature;
	// the plan client already treats that value as low.
	if o.provider == "openai-plan" && o.effort == "" && o.resume == "" {
		o.effort = "low"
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
	if o.followupTokenTimeout == 0 {
		o.followupTokenTimeout = 3 * time.Minute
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
	if o.searchNudge < 0 {
		return fmt.Errorf("--search-nudge must be nonnegative")
	}
	if o.tasks == "" || o.image == "" || o.out == "" || o.lanes < 1 || o.attempts < 1 || o.maxTurns < 1 || o.maxTokens < 1 || o.budget < 0 || (o.specRun == nil && o.budget == 0 && o.backendsFile == "" && (o.prices() != (tokenPrices{}) || o.boxRate > 0)) {
		return fmt.Errorf("run requires tasks, image, out, positive lanes, attempts, turns and tokens, and a positive budget for paid inference")
	}
	if o.backendsFile == "" && !validReasoningEffort(o.provider, o.effort) {
		return fmt.Errorf("invalid reasoning effort")
	}
	var tasks []task
	var e error
	var follow *taskFileFollower
	if o.specRun != nil {
		if err := o.specRun.prepare(o); err != nil {
			return err
		}
		tasks = o.specRun.tasks
	} else {
		if o.tasksFollow {
			follow = newTaskFileFollower(o.tasks)
			tasks, e = follow.read()
		} else {
			tasks, e = readTasks(o.tasks)
		}
		if e != nil {
			return e
		}
		if err := runTaskMode(&o, tasks); err != nil {
			return err
		}
	}
	if err := o.validateBudgetDrain(tasks); err != nil {
		return err
	}
	if o.inlineMax == 0 {
		o.inlineMax = defaultInlineMax
	}
	if o.inlineMax < 0 || o.canary < 0 {
		return fmt.Errorf("inline byte limit and canary must be nonnegative")
	}
	if o.canary > 0 && o.canary < len(tasks) {
		tasks = tasks[:o.canary]
	}
	hasReads := false
	for _, t := range tasks {
		hasReads = hasReads || t.isRead()
	}
	if o.reviewMaxTurns == 0 {
		o.reviewMaxTurns = 8
	}
	if o.reviewMaxTokens == 0 {
		o.reviewMaxTokens = 16384
	}
	validReviewEffort := oneOf(o.reviewEffort, "", "low", "high", "max")
	if o.provider == "meta" {
		if o.reviewEffort == "" {
			o.reviewEffort = o.effort
		}
		validReviewEffort = validReasoningEffort(o.provider, o.reviewEffort)
	}
	if o.reviewMaxTurns < 1 || o.reviewMaxTokens < 1 || !validReviewEffort {
		return fmt.Errorf("invalid reviewer options")
	}
	if o.maxInflight == 0 {
		o.maxInflight = o.lanes
	}
	if o.maxInflight < 1 || math.IsNaN(o.boxRate) || math.IsInf(o.boxRate, 0) || o.boxRate < 0 || math.IsNaN(o.budget) || math.IsInf(o.budget, 0) {
		return fmt.Errorf("invalid inflight limit or budget rate")
	}
	if o.firstTokenTimeout < 0 || o.followupTokenTimeout < 0 || o.attemptTimeout < 0 || o.streamIdleTimeout < 0 || o.stallTimeout < 0 || o.leanTimeout < 0 {
		return fmt.Errorf("timeouts must be positive")
	}
	if o.leanRetryMax < 0 {
		return fmt.Errorf("--lean-retry-max must be nonnegative")
	}
	if o.leanStall < 0 {
		return fmt.Errorf("--lean-stall must be nonnegative")
	}
	var backends []*runBackend
	if o.specRun != nil {
		backends, e = o.specRun.spec.buildBackends(o)
		if e != nil {
			return e
		}
		if err := o.specRun.preflight(o, backends, false); err != nil {
			return err
		}
		tasks = o.specRun.tasks
	} else if o.backendsFile != "" {
		if o.boxRate > 0 {
			return fmt.Errorf("--box-usd-per-hour applies to single-backend runs")
		}
		backendDefaults := o
		if o.maxInflightFile != "" {
			backendDefaults.maxInflight = o.lanes
		}
		backends, o.backendsHash, e = loadBackends(backendDefaults)
		if e != nil {
			return e
		}
	}
	var nodeSecret string
	if o.nodeSecretFile == "" {
		if o.nodeHTTP == nil && o.checkMode == "lean" {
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
	var w *World
	if o.specRun != nil {
		w = o.specRun.world
	} else {
		w, e = (worldSpec{Image: o.image, CWD: o.worldCWD}).load()
		if e != nil {
			return e
		}
	}
	var key string
	if len(backends) == 0 {
		key, e = readModelKey(o)
		if e != nil {
			return e
		}
	}
	permits, err := openSubQPermits(ctx, o.subqPermits, o.baseURL, key)
	if err != nil {
		return err
	}
	if permits != nil {
		defer permits.root.Close()
	}
	if e = os.MkdirAll(o.out, 0755); e != nil {
		return e
	}
	lock, err := lockRunDirectory(o.out)
	if err != nil {
		return err
	}
	defer lock.Close()
	journalPath := filepath.Join(o.out, "journal.jsonl")
	if o.resume == "" {
		if info, err := os.Stat(journalPath); err == nil && info.Size() > 0 {
			return fmt.Errorf("run directory already contains a journal; use agentos resume %s", o.out)
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
		if o.specRun != nil {
			if err := o.specRun.save(o.out); err != nil {
				return err
			}
		}
	}
	if o.specRun == nil && o.checkMode == "review" && o.resume == "" {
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
	journal, e := os.OpenFile(journalPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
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
		f, err := os.Open(journalPath)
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
	r := &runState{metrics: metrics, started: runStart, drained: make(chan struct{}), runID: newRunID(), secret: key, nodeSecret: nodeSecret, attemptResults: map[string][]attemptStats{}, opts: o, world: w, journal: journal, accepted: map[string]bool{}, cancel: map[string]context.CancelFunc{}, census: map[string]int{}, checks: map[string]*checkWait{}}
	poolLimit := o.maxInflight
	if o.maxInflightFile != "" {
		r.liveInflight = &inflightLimit{limit: min(o.maxInflight, o.lanes), changed: make(chan struct{})}
		poolLimit = o.lanes
	} else {
		r.admission = make(chan struct{}, o.maxInflight)
	}
	r.client = newModelClient(o.baseURL, key, poolLimit)
	r.client.subqPermits = permits
	window := o.pacerWindow
	if window == 0 {
		window = time.Minute
	}
	if o.maxRPM > 0 {
		r.httpPacer = &httpPacer{limit: o.maxRPM, window: window}
	}
	for _, b := range backends {
		if b.spec != nil && b.opts.provider == "meta" {
			if o.maxRPM == 0 || b.opts.maxRPM < o.maxRPM {
				r.metaPacer = &httpPacer{limit: b.opts.maxRPM, window: window, runWide: r.httpPacer}
			}
			break // All Meta spec backends share the same provider cap.
		}
	}
	if previous != nil {
		r.runID, r.started, r.spent, r.usage, r.reviewerUsage = previous.runID, previous.started, previous.spent, previous.usage, previous.reviewerUsage
		r.attemptResults, r.accepted = previous.results, previous.accepted
		r.infraErrors, r.leanNodeIssue = previous.infraErrors, previous.leanNodeIssue
		for _, t := range tasks {
			if t.generatesRows() {
				ok, err := validateFeed(feedPath(o.out, t.ID), t)
				if err != nil {
					return err
				}
				if previous.accepted[t.ID] && !ok {
					return fmt.Errorf("missing generated feed for accepted task %s", t.ID)
				}
				if ok {
					r.accepted[t.ID] = true
				}
			} else if !t.isRead() && o.checkMode == "lean" && r.accepted[t.ID] && !completeProofPacket(o.out, t.ID, t) {
				delete(r.accepted, t.ID)
				previous.packetRetry[t.ID] = true
				if err := r.log(map[string]any{"event": "packet_conflict", "task": t.ID, "reason": "proof packet incomplete or does not match task"}); err != nil {
					return err
				}
			} else if o.specRun == nil && !t.isRead() && o.checkMode == "lean" && !r.accepted[t.ID] && completeProofPacket(o.out, t.ID, t) {
				if err := r.log(map[string]any{"event": "packet_recovered", "task": t.ID}); err != nil {
					return err
				}
				r.accepted[t.ID] = true
			} else if o.specRun != nil && !t.isRead() && !r.accepted[t.ID] {
				if completeProofPacket(o.out, t.ID, t) {
					r.accepted[t.ID] = true
				} else if _, err := os.Stat(filepath.Join(o.out, "packets", t.ID)); err == nil {
					r.log(map[string]any{"event": "error", "task": t.ID, "error": "proof packet incomplete or does not match task"})
				}
			}
		}
	}
	if hasReads {
		answerName := "answers.jsonl"
		if o.specRun != nil {
			answerName = o.specRun.answerFile()
		}
		if err := os.MkdirAll(filepath.Join(o.out, filepath.Dir(answerName)), 0700); err != nil {
			return err
		}
		if previous != nil {
			rows, err := readAnswersFile(o.out, answerName, true)
			if err != nil {
				return err
			}
			for _, t := range tasks {
				if t.isRead() {
					if rows[t.ID].ID != "" {
						r.accepted[t.ID] = true
					} else {
						delete(r.accepted, t.ID)
					}
				}
			}
		}
		if err := r.openAnswers(answerName); err != nil {
			return err
		}
	}
	defer func() {
		if r.answers != nil {
			r.answers.Close()
		}
	}()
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
	metrics.set("agentos_run_info", 1, "run", r.runID, "binary", binaryCommit, "check_mode", o.checkMode)
	if len(backends) > 0 {
		r.backends = backends
		r.backendChanged = make(chan struct{})
		r.taskStops = make(map[string]string)
		for _, b := range backends {
			if err := b.initialize(r); err != nil {
				return fmt.Errorf("backend %q: %w", b.name, err)
			}
			if o.metricsAddr != "" && o.modelHTTP == nil {
				instrumentConnections(b.client.client, metrics)
			}
		}
		r.client = backends[0].client
	} else {
		if o.provider == "sail" && o.sailTier == "flex" && o.maxInflight > 200 {
			fmt.Fprintf(os.Stderr, "warning: --max-inflight (%d) exceeds 200 for Sail Flex\n", o.maxInflight)
		}
		r.client.configure(o)
		r.client.modelRetryMax = o.modelRetryMax
		// Keep the implicit default out of the recorded run flags.
		if oneOf(o.provider, "subq", "meta") && o.modelRetryMax == 0 && !o.explicitModelRetryMax {
			r.client.modelRetryMax = 2 * time.Minute
		}
		if o.modelHTTP != nil {
			r.client.client = o.modelHTTP
		}
		if err := r.client.configurePlan(o); err != nil {
			return err
		}
		if r.client.plan != nil {
			r.client.plan.recovery = newPlanRecovery(o.lanes, r.log)
		}
		if o.metricsAddr != "" {
			instrumentConnections(r.client.client, metrics)
		}
	}
	if o.specRun != nil {
		r.initSpecScheduler(previous)
	}
	if previous != nil {
		for _, v := range previous.httpInterrupted {
			v["event"], v["phase"], v["outcome"] = "http_attempt", "end", "unknown_crash"
			v["end"], v["status"], v["bytes_sent"], v["bytes_received"] = nil, nil, nil, nil
			r.log(v)
		}
		for _, b := range r.backends {
			b.spent = previous.backendSpent[b.name]
		}
		for _, j := range previous.interrupted {
			entry := map[string]any{"event": "attempt_interrupted", "task": j.task.ID, "attempt": j.attempt}
			if interruption, ok := previous.activeBackendAttempts[j.task.ID]; ok {
				entry["backend"], entry["round"] = interruption.Backend, interruption.Round
			}
			r.log(entry)
		}
	}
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
		active, limit := r.inflightStats()
		metrics.set("agentos_inflight_requests", float64(active))
		metrics.set("agentos_inflight_cap", float64(limit))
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
	flags := map[string]any{"provider": o.provider, "plan_transport": o.planTransport, "sail_tier": o.sailTier, "price": o.price, "long_start": o.longStart, "check_mode": o.checkMode, "review_effort": o.reviewEffort, "review_model": o.reviewModel, "review_max_tokens": o.reviewMaxTokens, "review_max_turns": o.reviewMaxTurns, "tasks": o.tasks, "image": o.image, "out": o.out, "lanes": o.lanes, "max_inflight": o.maxInflight, "first_token_timeout": o.firstTokenTimeout.String(), "first_token_timeout_followup": o.followupTokenTimeout.String(), "attempt_timeout": o.attemptTimeout.String(), "stream_idle_timeout": o.streamIdleTimeout.String(), "stall_timeout": o.stallTimeout.String(), "lean_timeout": o.leanTimeout.String(), "box_usd_per_hour": o.boxRate, "attempts": o.attempts, "budget_usd": o.budget, "model": o.model, "effort": o.effort, "max_tokens": o.maxTokens, "max_turns": o.maxTurns, "lean_url": o.leanURL, "node_secret_file": o.nodeSecretFile, "lean_ssh": o.ssh, "allow_peak": o.allowPeak, "search_tool": o.searchTool, "golf": o.golf, "key_file": o.keyFile, "base_url": o.baseURL}
	if o.searchNudge > 0 {
		flags["search_nudge"] = o.searchNudge
	}
	if o.maxRPM > 0 || o.provider == "meta" {
		flags["max_rpm"] = o.maxRPM
	}
	if o.modelRetryMax > 0 || (oneOf(o.provider, "subq", "meta") && o.explicitModelRetryMax) {
		flags["model_retry_max"] = o.modelRetryMax.String()
	}
	if o.subqPermits.dir != "" {
		flags["subq_shared_slot_dir"] = o.subqPermits.dir
		flags["subq_shared_cap"] = o.subqPermits.cap
		if o.subqPermits.quotaGroup != "" {
			flags["subq_quota_group_required"] = true
		}
	}
	flags["lean_retry_max"] = o.leanRetryMax.String()
	flags["lean_stall"] = o.leanStall.String()
	if o.tasksFollow {
		flags["tasks_follow"] = true
	}
	if o.maxInflightFile != "" {
		flags["max_inflight_file"] = o.maxInflightFile
	}
	if hasReads || o.tasksFollow {
		flags["inline_max_bytes"] = o.inlineMax
	}
	if o.backendsFile != "" {
		flags["backends"] = o.backendsFile
	}
	if o.worldSpecFile != "" {
		flags["spec"] = o.worldSpecFile
	}
	if len(o.headers) > 0 {
		flags["header_names"] = slices.Sorted(maps.Keys(o.headers))
	}
	if o.budgetDrainGrace > 0 {
		flags["budget_drain_grace"] = o.budgetDrainGrace.String()
	}
	if o.canary > 0 {
		flags["canary"] = o.canary
	}
	if o.fidelityModel != "" {
		flags["fidelity_model"] = o.fidelityModel
	}
	if o.contextEconomy.enabled() {
		cfg := o.contextEconomy
		flags["replay_reasoning"] = cfg.ReplayReasoning
		flags["compact_tool_output"] = cfg.CompactToolOutput
		flags["front_load_context"] = cfg.FrontLoadContext
	}
	if o.admitPulse > 0 {
		flags["admit_pulse"], flags["admit_pulse_tokens"] = o.admitPulse.String(), o.admitPulseTokens
	}
	if o.dynpack.enabled {
		o.dynpack.journalFlags(flags)
	}
	if o.admitTarget > 0 {
		flags["admit_target"], flags["admit_low"] = o.admitTarget, o.admitLow
		flags["priority_lanes"], flags["priority_tok_s"], flags["engine_priority"] = o.priorityLanes, o.priorityTokS, o.enginePriority
	}
	if o.rejectionWarn > 0 && o.rejectionStop > 0 {
		flags["rejection_warn"], flags["rejection_stop"] = o.rejectionWarn, o.rejectionStop
	}
	flags["sorry_goals"] = o.sorryGoalsEnabled()
	if previous == nil {
		signature, err := resumeSignature(o)
		if err != nil {
			return err
		}
		start := map[string]any{"event": "run_start", "commit": binaryCommit, "flags": flags, "task_count": len(tasks), "lanes": o.lanes, "budget_usd": o.budget, "resume_signature": signature}
		if len(r.backends) > 0 {
			var settings []map[string]any
			for _, b := range r.backends {
				setting := map[string]any{"name": b.name, "provider": b.opts.provider, "model": b.opts.model, "budget_usd": b.budget, "max_inflight": b.opts.maxInflight, "weight": b.weight}
				if b.spec != nil {
					setting["billing"], setting["max_sessions"], setting["priority"] = b.spec.Billing, b.spec.MaxSessions, b.spec.Priority
				}
				settings = append(settings, setting)
			}
			start["backends"] = settings
		}
		if o.specRun != nil {
			start["input_digests"] = o.specRun.digests
			start["answer_export"] = o.specRun.answerFile()
			r.mu.Lock()
			err := r.syncJournal(start)
			r.mu.Unlock()
			if err != nil {
				return err
			}
		} else {
			r.log(start)
		}
	} else {
		r.log(map[string]any{"event": "run_resume"})
	}
	stopInflightWatch := r.watchInflightFile(ctx)
	defer stopInflightWatch()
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
	workCtx := ctx
	if o.budgetDrainGrace > 0 {
		intake, stopIntake := context.WithCancelCause(context.Background())
		work, cancelWork := context.WithCancelCause(ctx)
		workCtx = context.WithValue(work, timedAttemptKey{}, true)
		d := &plainBudgetDrain{intake: intake, stopIntake: stopIntake, cancelWork: cancelWork}
		r.plainBudget = d
		defer func() {
			if d.deadline != nil {
				d.deadline.Stop()
			}
			stopIntake(nil)
			cancelWork(nil)
		}()
	}
	contexts := map[string]context.Context{}
	for _, t := range tasks {
		taskCtx, cancel := context.WithCancel(workCtx)
		contexts[t.ID] = taskCtx
		r.cancel[t.ID] = cancel
		defer cancel()
	}
	if follow != nil && len(r.backends) == 0 {
		r.followModelRetries = make(map[string]bool)
		if previous != nil {
			for id := range previous.followModelRetries {
				r.followModelRetries[id] = true
			}
			// An interruption can land between attempt_end and task_requeued.
			for _, t := range tasks {
				for _, stats := range previous.results[t.ID] {
					if r.requeueFollowModelOutage(contexts[t.ID], t.ID, stats) {
						break
					}
				}
			}
		}
	}
	jobs := r.jobsForTasks(tasks, previous)
	var followed []task
	var followErr error
	var followWork <-chan []runWork
	var stopFollow func()
	total := new(atomic.Int64)
	total.Store(int64(len(tasks)))
	changedTotal := make(chan struct{}, 1)
	if follow != nil {
		r.mu.Lock()
		r.checkFollowBudgetLocked(0)
		r.mu.Unlock()
		batches := make(chan []runWork)
		followWork = batches
		intakeCtx, stopIntake := context.WithCancel(ctx)
		followDone := make(chan struct{})
		stopFollow = func() { stopIntake(); <-followDone }
		taskParent, cancelTasks := context.WithCancel(workCtx)
		defer cancelTasks()
		go func() {
			defer close(followDone)
			defer close(batches)
			followErr = r.followTaskFile(intakeCtx, follow, func(rows []task) error {
				options := o
				if err := runTaskMode(&options, rows); err != nil {
					return err
				}
				if err := options.validateBudgetDrain(rows); err != nil {
					return err
				}
				if !hasReads && slices.ContainsFunc(rows, task.isRead) {
					if err := r.openAnswers("answers.jsonl"); err != nil {
						return err
					}
					hasReads = true
				}
				contexts := make(map[string]context.Context, len(rows))
				r.mu.Lock()
				for _, t := range rows {
					taskCtx, cancel := context.WithCancel(taskParent)
					contexts[t.ID], r.cancel[t.ID] = taskCtx, cancel
				}
				jobs := r.jobsForTasks(rows, previous)
				r.mu.Unlock()
				batch := make([]runWork, 0, len(jobs))
				for _, j := range jobs {
					batch = append(batch, runWork{j, contexts[j.task.ID]})
				}
				followed = append(followed, rows...)
				total.Add(int64(len(rows)))
				select {
				case changedTotal <- struct{}{}:
				default:
				}
				select {
				case batches <- batch:
				case <-intakeCtx.Done():
				case <-r.drained:
				}
				return nil
			})
		}()
	}
	var barrierErr error
	if o.specRun != nil {
		stopStatus := r.startSpecStatus(ctx, len(tasks))
		var canary, bulk []job
		canary, bulk, barrierErr = r.splitCanary(jobs, tasks)
		if barrierErr != nil {
			stopStatus()
			return barrierErr
		}
		if r.canaryPins != nil {
			r.runSpecJobs(ctx, canary, contexts, previous, true)
			if ctx.Err() == nil {
				barrierErr = r.evaluateCanary()
			} else {
				barrierErr = ctx.Err()
			}
		}
		if o.specRun.canaryOnly || barrierErr != nil {
			if r.canaryPins != nil {
				tasks = slices.DeleteFunc(slices.Clone(tasks), func(t task) bool { return r.canaryPins[t.ID] == "" })
			}
		} else {
			r.runSpecJobs(ctx, bulk, contexts, previous, false)
			if d := o.specRun.spec.Policy; d != nil && d.Duplicate != nil && d.Duplicate.Rate > 0 {
				r.runDuplicates(ctx, tasks, previous)
			}
		}
		stopStatus()
	} else if o.dynpack.enabled {
		stopStatus := r.startRunStatus(ctx, total, changedTotal)
		r.runDynPackJobs(ctx, jobs, contexts, previous, followWork)
		stopStatus()
	} else {
		work := make(chan runWork)
		var completed chan runWork
		if r.followModelRetries != nil {
			completed = make(chan runWork)
		}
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
					if len(r.backends) == 0 && r.client.plan != nil {
						if err := r.client.plan.recovery.wait(ctx); err != nil {
							if errors.Is(err, errPlanHandshakeExhausted) {
								r.mu.Lock()
								if r.planFatal == nil {
									r.planFatal = err
								}
								r.mu.Unlock()
							}
							return
						}
					}
					if r.isDrained() {
						return
					}
					if len(r.backends) > 0 {
						r.runPooledTask(j.ctx, lane, j.job, previous)
						continue
					}
					stats := r.runPlainWork(lane, j, previous)
					if completed != nil {
						var retry runWork
						if attempt := r.nextFollowAttempt(j.ctx, j.task, stats, previous); attempt != 0 {
							j.attempt = attempt
							retry = j
						}
						select {
						case completed <- retry:
						case <-done:
							return
						}
					}
				}
			}(i)
		}
		go func() {
			defer close(done)
			defer close(work)
			var handshakeFailed <-chan struct{}
			if len(r.backends) == 0 && r.client.plan != nil {
				handshakeFailed = r.client.plan.recovery.failedSignal
			}
			initial := jobs
			var pending []runWork
			inFlight := 0
			for len(initial) > 0 || len(pending) > 0 || followWork != nil || inFlight > 0 {
				if r.isDrained() {
					return
				}
				var send chan<- runWork
				var next runWork
				switch {
				case len(initial) > 0:
					j := initial[0]
					send, next = work, runWork{j, contexts[j.task.ID]}
				case len(pending) > 0:
					send, next = work, pending[0]
				}
				if send != nil && o.boxRate > 0 && !r.reserve(0) {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-r.drained:
					return
				case <-handshakeFailed:
					return
				case batch, ok := <-followWork:
					if !ok {
						followWork = nil
					}
					pending = append(pending, batch...)
				case retry := <-completed:
					inFlight--
					if retry.ctx != nil {
						pending = append(pending, retry)
					}
				case send <- next:
					if completed != nil {
						inFlight++
					}
					if len(initial) > 0 {
						initial = initial[1:]
					} else {
						pending[0] = runWork{}
						pending = pending[1:]
					}
				}
			}
		}()
		stopStatus := r.startRunStatus(ctx, total, changedTotal)
		wg.Wait()
		<-done
		stopStatus()
	}
	stopInflightWatch()
	if stopFollow != nil {
		stopFollow()
		tasks = append(tasks, followed...)
		if followErr != nil {
			r.log(map[string]any{"event": "error", "error": followErr.Error()})
		}
	}
	r.status(len(tasks), true)
	stop := "all_tasks_done"
	var failedTasks []string
	r.mu.Lock()
	r.checkFollowBudgetLocked(0)
	budgetStopped := r.followBudgetHit || r.plainBudget != nil && errors.Is(context.Cause(r.plainBudget.intake), errRunBudget)
	r.mu.Unlock()
	unfinished := []string{}
	for _, t := range tasks {
		attempts := r.attemptResults[t.ID]
		sum := attemptStats{Outcome: "error"}
		if len(attempts) == 0 && r.isDrained() {
			if budgetStopped {
				sum.Outcome = "budget"
			} else if r.client.plan != nil && r.client.plan.isLimited() {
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
		finishedAttempts := 0
		for _, a := range attempts {
			if !a.recoverable {
				finishedAttempts++
			}
			if first.IsZero() || a.started.Before(first) {
				first = a.started
			}
			if a.finished.After(last) {
				last = a.finished
			}
			sum.Outcome = a.Outcome
			if a.Verdict != "" {
				sum.Verdict = a.Verdict
			}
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
		if stop := r.taskStops[t.ID]; stop != "" {
			sum.Outcome = stop
		}
		if sum.Outcome == "backend_budget" {
			sum.Outcome = "budget"
		}
		if r.accepted[t.ID] {
			sum.Outcome = "accepted"
			if t.generatesRows() {
				sum.Verdict = "feed_exported"
			}
		} else if sum.Outcome == "accepted" {
			// A packet conflict invalidates the historical win, even if no retry finishes.
			sum.Outcome = "error"
			sum.Verdict = ""
		}
		if !r.accepted[t.ID] && budgetStopped && finishedAttempts < o.attempts {
			unfinished = append(unfinished, t.ID)
		}
		failed := sum.Outcome == "error" || sum.Outcome == "backend_unavailable" ||
			(sum.Outcome == "model_unavailable" && !o.tasksFollow)
		if failed {
			failedTasks = append(failedTasks, t.ID)
		}
		if sum.Outcome == "yield_guard" && stop == "all_tasks_done" {
			stop = "yield_guard"
		}
		if sum.Outcome == "budget" {
			stop = "budget"
		} else if sum.Outcome == "peak" && stop != "budget" {
			stop = "peak_gate"
		} else if failed && stop == "all_tasks_done" {
			stop = "error"
		}
		r.log(map[string]any{"event": "task_end", "task": t.ID, "outcome": sum.Outcome, "failure_class": sum.Outcome, "attempts_used": len(attempts), "turns": sum.Turns, "usage": usage, "cost": sum.Cost, "wall_ms": sum.WallMS, "lean_checks": sum.LeanChecks, "last_lean_outcome": sum.LastLeanOutcome, "verdict": sum.Verdict})
	}
	if budgetStopped {
		stop = "budget"
	} else if followErr != nil {
		stop = "error"
	} else if barrierErr != nil {
		stop = "canary_failed"
	} else if len(r.backends) == 0 && r.client.plan != nil && r.client.plan.isLimited() {
		stop = "plan_limit"
	} else if len(r.backends) == 0 && r.client.plan != nil && r.client.plan.recovery.failure() != nil {
		stop = "handshake_exhausted"
	} else if ctx.Err() != nil {
		stop = "signal"
	} else if r.yieldTotal != nil && !r.yieldTotal.admitted() {
		stop = "yield_guard"
	} else if r.isDrained() {
		stop = "drain"
	}
	end := map[string]any{"event": "run_end", "stop_reason": stop, "task_count": len(tasks), "infra_error": r.infraErrors, "spent": r.spent, "wall_ms": time.Since(r.started).Milliseconds()}
	if budgetStopped {
		end["unfinished_ids"] = unfinished
	}
	r.addNodeBusyCounters(end)
	if o.specRun != nil {
		rentals := map[string]float64{}
		for _, b := range r.backends {
			if b.spec.Billing == "rental" {
				rentals[b.name] = time.Since(r.started).Hours() * b.spec.USDPerHour
			}
		}
		end["rentals_usd"] = rentals
	}
	if len(r.backends) == 0 && r.client.plan != nil {
		end["api_equivalent_usd"] = r.spent
		r.client.plan.recovery.addCounters(end)
		if err := r.client.plan.recovery.failure(); err != nil && r.planFatal == nil {
			r.planFatal = err
		}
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
	if o.canary > 0 {
		r.log(reportCanary(os.Stderr, tasks, r.accepted, r.attemptResults, num(end["spent"])))
	}
	if err := r.log(end); err != nil {
		return err
	}
	if report, err := readReport(o.out); err == nil {
		printReconciliation(os.Stdout, report.Reconciliation)
		printBackendReports(os.Stdout, report.Backends)
	} else {
		return fmt.Errorf("reconciliation: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if followErr != nil {
		return followErr
	}
	if barrierErr != nil {
		return barrierErr
	}
	if r.planFatal != nil {
		return r.planFatal
	}
	if stop == "yield_guard" {
		return fmt.Errorf("run stopped by yield guard")
	}
	if len(failedTasks) > 0 {
		return fmt.Errorf("run failed for %d task(s): %s; see journal.jsonl for details", len(failedTasks), strings.Join(failedTasks, ", "))
	}
	return nil
}
func parseRun(args []string) error {
	if specInvocation(args) {
		return parseSpecCommand("run", args)
	}
	return parseLegacyRun(args)
}

func parseLegacyRun(args []string) error {
	f := flag.NewFlagSet("run", flag.ContinueOnError)
	var o runOptions
	o.command = "run"
	o.contextEconomy.flags(f)
	o.dynpack.flags(f)
	printSpec := f.Bool("print-spec", false, "print equivalent JSON spec")
	dryRun := f.Bool("dry-run", false, "check the compiled spec without inference")
	sandbox := f.Bool("sandbox", true, "require process sandbox")
	noSandbox := f.Bool("no-sandbox", false, "explicitly run without process isolation")
	f.StringVar(&o.tasks, "tasks", "", "JSONL tasks")
	f.BoolVar(&o.tasksFollow, "tasks-follow", false, "poll for appended JSONL rows until <tasks>.done, drain, or budget stop")
	f.StringVar(&o.image, "image", "", "world image")
	f.StringVar(&o.worldSpecFile, "spec", "", "run spec supplying world and project settings")
	f.StringVar(&o.out, "out", "", "output directory")
	f.StringVar(&o.resume, "resume", "", "resume the run in this output directory")
	f.StringVar(&o.drainFile, "drain-file", "", "stop starting attempts when this file exists")
	f.StringVar(&o.metricsAddr, "metrics-addr", "", "loopback metrics HOST:PORT (default off)")
	f.IntVar(&o.lanes, "lanes", 1, "parallel lanes")
	pulseFlags(f, &o)
	f.IntVar(&o.maxRPM, "max-rpm", 0, "maximum model HTTP attempts per rolling minute (0 disables, Meta defaults to 140)")
	f.StringVar(&o.subqPermits.dir, "subq-shared-slot-dir", "", "pre-existing private directory for shared SubQ HTTP permits")
	f.IntVar(&o.subqPermits.cap, "subq-shared-cap", 0, "maximum concurrent SubQ HTTP tries per shared credential or quota group")
	f.StringVar(&o.subqPermits.quotaGroup, "subq-quota-group", "", "also share the SubQ cap across credentials in this quota group")
	f.IntVar(&o.maxInflight, "max-inflight", 0, "maximum concurrent model requests (default lanes)")
	f.StringVar(&o.maxInflightFile, "max-inflight-file", "", "read live model concurrency limit from PATH every 15s")
	f.DurationVar(&o.firstTokenTimeout, "first-token-timeout", 10*time.Minute, "maximum wait for first model token")
	f.DurationVar(&o.followupTokenTimeout, "first-token-timeout-followup", 3*time.Minute, "maximum wait for first token on later requests with --long-start")
	f.DurationVar(&o.attemptTimeout, "attempt-timeout", 0, "wall-clock limit per attempt (0 disables)")
	f.DurationVar(&o.streamIdleTimeout, "stream-idle-timeout", 2*time.Minute, "maximum idle time after first model token")
	f.DurationVar(&o.stallTimeout, "stall-timeout", 10*time.Minute, "maximum time without lane progress")
	f.DurationVar(&o.leanTimeout, "lean-timeout", defaultLeanTimeout, "maximum time per Lean or review check, including queueing")
	f.DurationVar(&o.leanStall, "lean-stall", defaultLeanStall, "pause new attempts after this long without a verdict while Lean checks are outstanding (0 disables)")
	f.DurationVar(&o.leanRetryMax, "lean-retry-max", defaultLeanRetryMax, "maximum time to hold a check during a Lean node outage (0 disables)")
	f.DurationVar(&o.modelRetryMax, "model-retry-max", 0, "maximum time to retry a model transport outage per request (SubQ and Meta default to 2m if omitted, 0 uses the provider's base retry policy)")
	f.Float64Var(&o.boxRate, "box-usd-per-hour", 0, "box hourly rate; use wall time for budget")
	f.IntVar(&o.attempts, "attempts", 1, "attempts per task")
	f.Float64Var(&o.budget, "budget-usd", 0, "budget")
	f.DurationVar(&o.budgetDrainGrace, "budget-drain-grace", 0, "close intake on budget exhaustion and allow active Lean proof work this long to finish")
	f.StringVar(&o.checkMode, "check-mode", "", "lean or review for proofs, schema for read tasks (default inferred)")
	f.IntVar(&o.inlineMax, "inline-max-bytes", defaultInlineMax, "maximum total bytes of inline image text")
	f.IntVar(&o.canary, "canary", 0, "run only the first N tasks and report results (0 disables)")
	f.StringVar(&o.reviewEffort, "review-effort", "low", "reviewer reasoning effort")
	f.StringVar(&o.reviewModel, "review-model", "", "reviewer model (default: worker model)")
	f.StringVar(&o.fidelityModel, "fidelity-model", "", "formalize fidelity model (default: "+defaultFidelityModel+")")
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
	sorryGoals := f.Bool("sorry-goals", false, "show Lean goals while sorry remains (default on for openai-plan)")
	f.IntVar(&o.searchNudge, "search-nudge", 0, "remind proof workers after N search-only turns (0 disables)")
	f.BoolVar(&o.searchTool, "search-tool", false, "enable node-side Lean lemma search")
	f.BoolVar(&o.golf, "golf", false, "require a short proof-golf pass after a successful Lean check")
	f.BoolVar(&o.allowPeak, "allow-peak", false, "allow peak requests")
	home, _ := os.UserHomeDir()
	f.StringVar(&o.keyFile, "key-file", filepath.Join(home, ".config/agentos/deepseek.key"), "key file, or none to omit Authorization for API-key providers")
	f.StringVar(&o.baseURL, "base-url", "https://api.deepseek.com", "model API URL")
	f.StringVar(&o.backendsFile, "backends", "", "JSON file with named backend configurations")
	providerFlags(f, &o)
	f.Var(modelHeaderFlag{&o.headers}, "header", "extra model request header K=V (repeatable)")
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
		if flags["subq_quota_group_required"] == true && o.subqPermits.quotaGroup == "" {
			return fmt.Errorf("resuming this run requires --subq-quota-group")
		}
		for name, value := range flags {
			name = strings.ReplaceAll(name, "_", "-")
			if name == "out" || (name == "plan-transport" && value == "") || explicit[name] || f.Lookup(name) == nil {
				continue
			}
			if err := f.Set(name, fmt.Sprint(value)); err != nil {
				return fmt.Errorf("resume flag %s: %w", name, err)
			}
		}
	}
	if o.backendsFile == "" {
		if err := configureProvider(f, &o); err != nil {
			return err
		}
	} else {
		for _, name := range []string{"base-url", "effort", "header", "key-file", "model", "price", "provider", "sail-tier"} {
			if explicit[name] {
				return fmt.Errorf("--%s is configured per backend with --backends", name)
			}
		}
	}
	f.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "first-token-timeout":
			o.explicitFirstTokenTimeout = true
		case "model-retry-max":
			o.explicitModelRetryMax = true
		}
	})
	if o.resume != "" && o.out == "" {
		o.out = o.resume
	}
	if o.provider == "meta" && (!validReasoningEffort(o.provider, o.effort) || !validReasoningEffort(o.provider, o.reviewEffort)) {
		return fmt.Errorf("invalid reasoning effort")
	}
	if o.maxRPM < 0 {
		return fmt.Errorf("--max-rpm must be nonnegative")
	}
	if (explicit["subq-shared-slot-dir"] && o.subqPermits.dir == "") ||
		(explicit["subq-shared-cap"] && o.subqPermits.cap <= 0) ||
		(explicit["subq-quota-group"] && strings.TrimSpace(o.subqPermits.quotaGroup) == "") {
		return fmt.Errorf("shared SubQ permit options require a directory, a positive cap and a nonempty quota group if supplied")
	}
	if err := o.subqPermits.validate(o.provider, o.backendsFile != ""); err != nil {
		return err
	}
	if o.subqPermits.dir != "" {
		if *printSpec || *dryRun {
			return fmt.Errorf("shared SubQ permits apply to plain runs without --print-spec or --dry-run")
		}
		dir, err := privateSubQPermitDir(o.subqPermits.dir)
		if err != nil {
			return err
		}
		o.subqPermits.dir = dir
	}
	if err := o.configureWorldProject(); err != nil {
		return err
	}
	keySpecified, boxSpecified, inflightSpecified := false, false, false
	f.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "key-file":
			keySpecified = true
		case "sorry-goals":
			o.sorryGoals = sorryGoals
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
	if o.firstTokenTimeout <= 0 || o.followupTokenTimeout <= 0 || o.attemptTimeout < 0 || o.streamIdleTimeout <= 0 || o.stallTimeout <= 0 || o.leanTimeout <= 0 {
		return fmt.Errorf("timeouts must be positive")
	}
	if o.modelRetryMax < 0 {
		return fmt.Errorf("--model-retry-max must be nonnegative")
	}
	if o.leanRetryMax < 0 {
		return fmt.Errorf("--lean-retry-max must be nonnegative")
	}
	if o.leanStall < 0 {
		return fmt.Errorf("--lean-stall must be nonnegative")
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
	if o.inlineMax < 1 || o.canary < 0 {
		return fmt.Errorf("--inline-max-bytes must be positive and --canary must be nonnegative")
	}
	if err := o.contextEconomy.validate(); err != nil {
		return err
	}
	if o.tasksFollow && (*printSpec || *dryRun || o.canary > 0) {
		return fmt.Errorf("--tasks-follow cannot be combined with --print-spec, --dry-run, or --canary")
	}
	if explicit["max-inflight-file"] && (o.maxInflightFile == "" || *printSpec || *dryRun) {
		return fmt.Errorf("--max-inflight-file requires a path and a live run")
	}
	if o.budgetDrainGrace < 0 || o.budgetDrainGrace > 0 && (*printSpec || *dryRun) {
		return fmt.Errorf("--budget-drain-grace must be nonnegative and requires running a plain Lean proof")
	}
	compiled, err := compileLegacySpec(o, f)
	if err != nil {
		return err
	}
	if *printSpec {
		return printRunSpec(os.Stdout, compiled)
	}
	if *dryRun {
		if err := compiled.validate(); err != nil {
			return err
		}
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		if err := compiled.resolvePaths(cwd); err != nil {
			return err
		}
		options := compiled.options()
		options.specRun = &specRun{spec: compiled}
		return dryRunSpec(ctx, options)
	}
	return runCompiledLegacy(ctx, compiled, o, *noSandbox, args)
}

func runCompiledLegacy(ctx context.Context, compiled RunSpec, o runOptions, noSandbox bool, args []string) error {
	// Keep compatibility-only scheduler and request settings supplied by the
	// legacy parser, while routing the compiled world, tasks and run limits.
	o.tasks, o.image, o.attempts = compiled.Tasks.File, compiled.World.Image, compiled.Tasks.Attempts
	o.worldCWD = compiled.World.CWD
	if compiled.Project != nil {
		o.project = *compiled.Project
	}
	if !noSandbox {
		return sandboxRun(ctx, o, args)
	}
	if err := sandboxClients(&o); err != nil {
		return err
	}
	if o.command == "generate" {
		return generateCommand(ctx, o)
	}
	return runCommand(ctx, o)
}
