package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
)

type reportTask struct {
	Task            string  `json:"task"`
	Outcome         string  `json:"outcome"`
	Cost            float64 `json:"cost"`
	WallMS          float64 `json:"wall_ms"`
	Attempts        int     `json:"attempts"`
	Turns           int     `json:"turns"`
	LastLeanOutcome string  `json:"last_lean_outcome"`
	Verdict         string  `json:"verdict,omitempty"`
}
type reconciliation struct {
	HTTPStarted         int            `json:"http_started"`
	HTTPOk              int            `json:"http_ok"`
	HTTPErrors          map[string]int `json:"http_error_classes"`
	HTTPUnknownCrash    int            `json:"http_unknown_crash"`
	HTTPPending         int            `json:"http_pending"`
	Requests            int            `json:"requests"`
	RequestsOK          int            `json:"requests_ok"`
	RequestsFailed      int            `json:"requests_failed"`
	AttemptsStarted     int            `json:"attempts_started"`
	AttemptsFinished    int            `json:"attempts_finished"`
	AttemptsInterrupted int            `json:"attempts_interrupted"`
	AttemptsPending     int            `json:"attempts_pending"`
}

func printReconciliation(w io.Writer, c reconciliation) {
	fmt.Fprintf(w, "Reconciliation: HTTP attempts %d = ok %d + errors %v + unknown_crash %d + pending %d\n", c.HTTPStarted, c.HTTPOk, c.HTTPErrors, c.HTTPUnknownCrash, c.HTTPPending)
	fmt.Fprintf(w, "Reconciliation: requests %d = ok %d + failed after retries %d\n", c.Requests, c.RequestsOK, c.RequestsFailed)
	fmt.Fprintf(w, "Reconciliation: attempts started %d = finished %d + interrupted %d + pending %d\n", c.AttemptsStarted, c.AttemptsFinished, c.AttemptsInterrupted, c.AttemptsPending)
}

type backendReport struct {
	Provider         string         `json:"provider"`
	Billing          string         `json:"billing,omitempty"`
	AcceptRate       float64        `json:"accept_rate"`
	USDPerAccept     *float64       `json:"usd_per_accept"`
	MedianTurns      *float64       `json:"median_turns"`
	MedianAttemptMS  *float64       `json:"median_attempt_ms"`
	Verdicts         map[string]int `json:"verdict_kinds"`
	VerifierResults  map[string]int `json:"verifier_results"`
	Restarts         map[string]int `json:"restart_reasons"`
	Rejections       map[string]int `json:"rejections"`
	Duplicates       map[string]int `json:"duplicates,omitempty"`
	Model            string         `json:"model"`
	Tasks            int            `json:"tasks"`
	Accepted         int            `json:"accepted"`
	USD              float64        `json:"usd"`
	APIEquivalentUSD float64        `json:"api_equivalent_usd"`
	USDPerTask       *float64       `json:"usd_per_task"`
	CacheHitPercent  float64        `json:"cache_hit_percent"`
	MedianTTFTMS     *float64       `json:"median_ttft_ms"`
}

type backendReportStats struct {
	backendReport
	tasks                      map[string]bool
	ttfts, attemptTimes, turns []float64
	hits, misses               float64
	cost                       float64
}

func printBackendReports(w io.Writer, backends map[string]backendReport) {
	for _, name := range slices.Sorted(maps.Keys(backends)) {
		b := backends[name]
		fmt.Fprintf(w, "Backend %s (%s %s, %s), tasks %d, accepted %d (%.1f%%), $/task %s, $/accepted %s, cache %.1f%%, median TTFT %s, median attempt %s, median turns %s, verdicts %v, restarts %v\n", name, b.Provider, b.Model, b.Billing, b.Tasks, b.Accepted, b.AcceptRate*100, formatNumber(b.USDPerTask, "$%.6f"), formatNumber(b.USDPerAccept, "$%.6f"), b.CacheHitPercent, formatNumber(b.MedianTTFTMS, "%.1fms"), formatNumber(b.MedianAttemptMS, "%.1fms"), formatNumber(b.MedianTurns, "%.1f"), b.Verdicts, b.Restarts)
	}
}

type runReport struct {
	BillingTotals         map[string]float64       `json:"billing_totals_usd,omitempty"`
	Verdicts              map[string]int           `json:"verdict_kinds,omitempty"`
	Backends              map[string]backendReport `json:"backends,omitempty"`
	Reconciliation        reconciliation           `json:"reconciliation"`
	Run                   string                   `json:"run"`
	Accepted              int                      `json:"accepted"`
	Total                 int                      `json:"total"`
	Spent                 float64                  `json:"spent"`
	CacheHitPercent       float64                  `json:"cache_hit_percent"`
	Connections           int                      `json:"connections"`
	Retries               map[string]int           `json:"retries_by_reason"`
	Tools                 map[string]int           `json:"tool_mix"`
	Failures              map[string]int           `json:"failure_classes"`
	LeanOutcomes          map[string]int           `json:"lean_outcomes"`
	LeanClientMS          map[string]float64       `json:"lean_client_ms"`
	LeanNodeMS            map[string]float64       `json:"lean_node_ms"`
	Census                map[string]int           `json:"census_top_20"`
	Tasks                 []reportTask             `json:"tasks_by_wall_time"`
	BoxUSD                *float64                 `json:"box_usd,omitempty"`
	DeepSeekEquivalentUSD *float64                 `json:"deepseek_equivalent_usd,omitempty"`
	StopReason            string                   `json:"stop_reason"`
	CheckMode             string                   `json:"check_mode"`
	Sessions              int                      `json:"sessions"`
	Tokens                int64                    `json:"tokens"`
	ReviewerTokens        int64                    `json:"reviewer_tokens"`
	ReviewerEquivalentUSD float64                  `json:"reviewer_deepseek_equivalent_usd"`
	AcceptedPerDollar     *float64                 `json:"accepted_per_dollar"`
	AcceptedPerSession    *float64                 `json:"accepted_per_session"`
	TokensPerAccept       *float64                 `json:"tokens_per_accept"`
}

func num(v any) float64 { f, _ := v.(float64); return f }
func str(v any) string  { s, _ := v.(string); return s }
func percentile(values []float64) map[string]float64 {
	sort.Float64s(values)
	out := map[string]float64{}
	if len(values) == 0 {
		return out
	}
	for _, p := range []struct {
		k string
		v float64
	}{{"p50", .5}, {"p90", .9}, {"p99", .99}} {
		i := int(float64(len(values)-1)*p.v + .5)
		out[p.k] = values[i]
	}
	return out
}
func readReport(dir string) (runReport, error) {
	f, e := os.Open(filepath.Join(dir, "journal.jsonl"))
	if e != nil {
		return runReport{}, e
	}
	defer f.Close()
	reset := func() runReport {
		return runReport{Reconciliation: reconciliation{HTTPErrors: map[string]int{}}, Retries: map[string]int{}, Tools: map[string]int{}, Failures: map[string]int{}, LeanOutcomes: map[string]int{}, Census: map[string]int{}, Tasks: []reportTask{}}
	}
	r := reset()
	var hits, misses float64
	connections := map[string]bool{}
	var clientTimes, nodeTimes []float64
	httpActive := map[string]map[string]any{}
	httpSeen := map[string]bool{}
	activeAttempts := map[resumeKey]bool{}
	charges := map[string]reservationRecord{}
	rentals := map[string]any{}
	var hasSpec bool
	answerExport := "answers.jsonl"
	acceptedVerdicts := map[string]string{}
	finishedAttempts := map[resumeKey]bool{}
	backendStats := map[string]*backendReportStats{}
	lastBackend := map[string]string{}
	acceptedBackend := map[string]string{}
	backendBucket := func(name, provider, model string) *backendReportStats {
		b := backendStats[name]
		if b == nil {
			b = &backendReportStats{backendReport: backendReport{Provider: provider, Model: model, Verdicts: map[string]int{}, VerifierResults: map[string]int{}, Restarts: map[string]int{}, Rejections: map[string]int{}}, tasks: map[string]bool{}}
			backendStats[name] = b
		}
		return b
	}
	backendName := func(v map[string]any) string {
		name := str(v["backend"])
		if name == "" {
			name = "default"
		}
		return name
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 16<<20)
	for sc.Scan() {
		var v map[string]any
		if e := json.Unmarshal(sc.Bytes(), &v); e != nil {
			return r, fmt.Errorf("invalid journal JSON: %w", e)
		}
		if hasSpec && oneOf(str(v["event"]), "http_attempt_start", "billing_settlement") {
			var record reservationRecord
			if err := json.Unmarshal(sc.Bytes(), &record); err != nil {
				return r, err
			}
			charge, err := applyReservationRecord(charges, record)
			if err != nil {
				return r, err
			}
			if charge != nil {
				backendBucket(charge.Backend, "", "").cost += charge.Cost
			}
		}
		switch str(v["event"]) {
		case "run_resume":
			// The resumed process writes a fresh aggregate for each task.
			r.Tasks = nil
			r.Accepted = 0
			r.Failures = map[string]int{}
		case "run_start":
			r = reset()
			r.Run = str(v["run"])
			r.Total = int(num(v["task_count"]))
			hasSpec = v["input_digests"] != nil
			if name := str(v["answer_export"]); name != "" && validExportPath(name) {
				answerExport = name
			}
			backendStats = map[string]*backendReportStats{}
			lastBackend, acceptedBackend = map[string]string{}, map[string]string{}
			if settings, ok := v["backends"].([]any); ok {
				for _, raw := range settings {
					if b, ok := raw.(map[string]any); ok {
						backendBucket(str(b["name"]), str(b["provider"]), str(b["model"])).Billing = str(b["billing"])
					}
				}
			}
			if flags, ok := v["flags"].(map[string]any); ok {
				r.CheckMode = str(flags["check_mode"])
				if len(backendStats) == 0 {
					provider := str(flags["provider"])
					if provider == "" {
						provider = "deepseek"
					}
					backendBucket("default", provider, str(flags["model"]))
				}
			}
			if r.CheckMode == "" {
				r.CheckMode = "lean"
			}
			hits = 0
			misses = 0
			connections = map[string]bool{}
			clientTimes = nil
			nodeTimes = nil
		case "run_end":
			r.Spent = num(v["spent"])
			r.StopReason = str(v["stop_reason"])
			if costs, ok := v["rentals_usd"].(map[string]any); ok {
				rentals = costs
			}
			if count, ok := v["task_count"].(float64); ok {
				r.Total = int(count)
			}
			if _, ok := v["box_usd"]; ok {
				box, equiv := num(v["box_usd"]), num(v["deepseek_equivalent_usd"])
				r.BoxUSD, r.DeepSeekEquivalentUSD = &box, &equiv
			}
		case "http_attempt", "http_attempt_start":
			id, phase := str(v["id"]), str(v["phase"])
			if id == "" {
				return r, fmt.Errorf("http attempt missing id")
			}
			switch phase {
			case "start":
				if str(v["event"]) != "http_attempt_start" {
					return r, fmt.Errorf("invalid http attempt start event")
				}
				if httpSeen[id] {
					return r, fmt.Errorf("duplicate http attempt %s", id)
				}
				httpSeen[id], httpActive[id] = true, v
				r.Reconciliation.HTTPStarted++
			case "end":
				if str(v["event"]) != "http_attempt" {
					return r, fmt.Errorf("invalid http attempt end event")
				}
				start, ok := httpActive[id]
				if !ok {
					return r, fmt.Errorf("http attempt end without start %s", id)
				}
				for _, key := range []string{"lane", "task", "attempt", "turn", "try", "start", "review_turn", "backend", "round"} {
					if start[key] != v[key] {
						return r, fmt.Errorf("http attempt %s has mismatched %s", id, key)
					}
				}
				delete(httpActive, id)
				switch outcome := str(v["outcome"]); outcome {
				case "ok":
					r.Reconciliation.HTTPOk++
				case "unknown_crash":
					r.Reconciliation.HTTPUnknownCrash++
				case "":
					return r, fmt.Errorf("http attempt missing outcome")
				default:
					r.Reconciliation.HTTPErrors[outcome]++
				}
			default:
				return r, fmt.Errorf("invalid http attempt phase")
			}
		case "attempt_start":
			key := resumeKey{str(v["task"]), int(num(v["attempt"]))}
			if key.task == "" || key.attempt < 1 || activeAttempts[key] || finishedAttempts[key] {
				return r, fmt.Errorf("duplicate or invalid task attempt start: %+v", key)
			}
			activeAttempts[key] = true
			name := backendName(v)
			lastBackend[key.task] = name
			if !isDuplicateID(key.task) {
				backendBucket(name, str(v["provider"]), str(v["model"])).tasks[key.task] = true
			}
			r.Reconciliation.AttemptsStarted++
		case "attempt_interrupted", "attempt_end":
			key := resumeKey{str(v["task"]), int(num(v["attempt"]))}
			if !activeAttempts[key] {
				return r, fmt.Errorf("task attempt ended without start: %+v", key)
			}
			delete(activeAttempts, key)
			if str(v["event"]) == "attempt_interrupted" {
				r.Reconciliation.AttemptsInterrupted++
				break
			}
			finishedAttempts[key] = true
			b := backendBucket(backendName(v), str(v["provider"]), str(v["model"]))
			if isDuplicateID(key.task) {
				if b.Duplicates == nil {
					b.Duplicates = map[string]int{}
				}
				b.Duplicates[str(v["outcome"])]++
				r.Reconciliation.AttemptsFinished++
				r.Sessions++
				break
			}
			b.turns = append(b.turns, num(v["turns"]))
			b.attemptTimes = append(b.attemptTimes, num(v["wall_ms"]))
			if str(v["outcome"]) == "accepted" {
				acceptedBackend[key.task] = backendName(v)
				acceptedVerdicts[key.task] = str(v["verdict"])
			} else {
				b.Rejections[str(v["outcome"])]++
			}
			r.Reconciliation.AttemptsFinished++
			r.Sessions++
		case "verifier":
			if verdict, ok := v["verdict"].(map[string]any); ok {
				b := backendBucket(backendName(v), str(v["provider"]), str(v["model"]))
				b.VerifierResults[str(verdict["name"])+":"+str(verdict["kind"])+":"+str(verdict["status"])]++
				if oneOf(str(verdict["status"]), "rejected", "flagged") {
					b.Rejections[str(verdict["name"])+":"+str(verdict["status"])]++
				}
			}
		case "cold_restart", "cache_cold_restart":
			backendBucket(backendName(v), str(v["provider"]), str(v["model"])).Restarts[str(v["reason"])]++
		case "request", "reviewer_request":
			b := backendBucket(backendName(v), str(v["provider"]), str(v["model"]))
			if id := str(v["task"]); id != "" && !isDuplicateID(id) && (!hasSpec || str(v["event"]) == "request") {
				b.tasks[id] = true
			}
			cost := num(v["cost"])
			if !hasSpec {
				b.cost += cost
				b.APIEquivalentUSD += cost
				if b.Provider != "openai-plan" {
					b.USD += cost
				}
			}
			if ttft, ok := v["first_token_ms"].(float64); ok && ttft >= 0 {
				b.ttfts = append(b.ttfts, ttft)
			}
			r.Reconciliation.Requests++
			if _, failed := v["error"]; failed {
				r.Reconciliation.RequestsFailed++
			} else {
				r.Reconciliation.RequestsOK++
			}
			if u, ok := v["usage"].(map[string]any); ok {
				tokens := int64(num(u["prompt_cache_hit_tokens"]) + num(u["prompt_cache_miss_tokens"]) + num(u["completion_tokens"]))
				r.Tokens += tokens
				if str(v["event"]) == "reviewer_request" {
					r.ReviewerTokens += tokens
					r.ReviewerEquivalentUSD += (num(u["prompt_cache_hit_tokens"])*0.003 + num(u["prompt_cache_miss_tokens"])*0.15 + num(u["completion_tokens"])*0.60) / 1e6
				}
				hit, miss := num(u["prompt_cache_hit_tokens"]), num(u["prompt_cache_miss_tokens"])
				hits += hit
				misses += miss
				b.hits += hit
				b.misses += miss
			}
			if c := str(v["connection_id"]); c != "" {
				connections[c] = true
			}
			if ids, ok := v["connection_ids"].([]any); ok {
				for _, id := range ids {
					if c := str(id); c != "" {
						connections[c] = true
					}
				}
			}
			if reasons, ok := v["retry_reasons"].([]any); ok {
				for _, reason := range reasons {
					r.Retries[str(reason)]++
				}
			}
		case "tool":
			name := str(v["tool"])
			r.Tools[name]++
			if name == "lean_check" {
				r.LeanOutcomes[str(v["lean_outcome"])]++
				clientTimes = append(clientTimes, num(v["client_wait_ms"]))
				nodeTimes = append(nodeTimes, num(v["node_time_ms"]))
			}
			if words, ok := v["commands"].([]any); ok {
				for _, word := range words {
					r.Census[str(word)]++
				}
			}
		case "task_end":
			t := reportTask{Task: str(v["task"]), Outcome: str(v["outcome"]), Cost: num(v["cost"]), WallMS: num(v["wall_ms"]), Attempts: int(num(v["attempts_used"])), Turns: int(num(v["turns"])), LastLeanOutcome: str(v["last_lean_outcome"])}
			r.Tasks = append(r.Tasks, t)
			if t.Outcome == "accepted" {
				r.Accepted++
				if hasSpec && acceptedBackend[t.Task] == "" && lastBackend[t.Task] != "" {
					acceptedBackend[t.Task] = lastBackend[t.Task]
					acceptedVerdicts[t.Task] = str(v["verdict"])
				}
			} else {
				r.Failures[t.Outcome]++
			}
		}
	}
	if e := sc.Err(); e != nil {
		return r, e
	}
	if r.Run == "" {
		return r, fmt.Errorf("journal has no run_start")
	}
	r.Reconciliation.HTTPPending = len(httpActive)
	r.Reconciliation.AttemptsPending = r.Reconciliation.AttemptsStarted - r.Reconciliation.AttemptsFinished - r.Reconciliation.AttemptsInterrupted
	if r.Reconciliation.AttemptsPending < 0 {
		return r, fmt.Errorf("attempt reconciliation is negative")
	}
	answers, err := readAnswersFile(dir, answerExport, false)
	if err != nil {
		return r, err
	}
	for id, answer := range answers {
		backend := answer.Backend
		if backend == "" {
			backend = "default"
		}
		acceptedBackend[id] = backend
		acceptedVerdicts[id] = answer.Verdict
		if acceptedVerdicts[id] == "" {
			acceptedVerdicts[id] = "schema_valid"
		}
	}
	for i := range r.Tasks {
		t := &r.Tasks[i]
		if _, accepted := answers[t.Task]; accepted && t.Outcome != "accepted" {
			r.Failures[t.Outcome]--
			t.Outcome = "accepted"
			r.Accepted++
		}
		if t.Outcome == "accepted" {
			t.Verdict = acceptedVerdicts[t.Task]
			if t.Verdict == "" && r.CheckMode == "lean" {
				t.Verdict = "kernel_checked"
			}
		}
		delete(answers, t.Task)
	}
	for _, answer := range answers {
		// The answer is durable before attempt_end and task_end are written.
		r.Tasks = append(r.Tasks, reportTask{Task: answer.ID, Outcome: "accepted", Turns: answer.Turns, Attempts: 1, Cost: answer.APIEquivalentUSD, Verdict: acceptedVerdicts[answer.ID]})
		r.Accepted++
	}
	if r.CheckMode == "review" {
		for i := range r.Tasks {
			if r.Tasks[i].Outcome == "accepted" {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, "packets", r.Tasks[i].Task, "check.json"))
			if err == nil {
				var check checkResult
				if json.Unmarshal(b, &check) == nil && check.Accepted && check.Outcome == "accepted" {
					previous := r.Tasks[i].Outcome
					if r.Failures[previous] > 0 {
						r.Failures[previous]--
					}
					r.Tasks[i].Outcome = "accepted"
					r.Tasks[i].Verdict = "kernel_checked"
					acceptedVerdicts[r.Tasks[i].Task] = "kernel_checked"
					acceptedBackend[r.Tasks[i].Task] = lastBackend[r.Tasks[i].Task]
					r.Accepted++
				}
			}
		}
	}
	r.Verdicts = map[string]int{}
	for id, name := range acceptedBackend {
		if b := backendStats[name]; b != nil {
			b.Accepted++
			kind := acceptedVerdicts[id]
			if kind == "" && r.CheckMode == "lean" {
				kind = "kernel_checked"
			}
			if kind == "" {
				kind = "unverified"
			}
			b.Verdicts[kind]++
			r.Verdicts[kind]++
		}
	}
	if hasSpec {
		r.BillingTotals = map[string]float64{}
		for _, entry := range charges {
			backendBucket(entry.Backend, "", "").cost += *entry.Reservation
		}
	}
	r.Backends = make(map[string]backendReport, len(backendStats))
	for name, b := range backendStats {
		b.Tasks = len(b.tasks)
		if hasSpec {
			switch b.Billing {
			case "metered":
				b.USD = b.cost
			case "plan":
				b.APIEquivalentUSD = b.cost
			case "rental":
				b.cost = num(rentals[name])
				b.USD = b.cost
			}
			r.BillingTotals[b.Billing] += b.cost
		}
		if b.Tasks > 0 {
			b.AcceptRate = float64(b.Accepted) / float64(b.Tasks)
			perTask := b.cost / float64(b.Tasks)
			b.USDPerTask = &perTask
		}
		if b.Accepted > 0 {
			per := b.cost / float64(b.Accepted)
			b.USDPerAccept = &per
		}
		if len(b.turns) > 0 {
			med := medianNumber(b.turns)
			b.MedianTurns = &med
		}
		if len(b.attemptTimes) > 0 {
			med := medianNumber(b.attemptTimes)
			b.MedianAttemptMS = &med
		}
		if b.hits+b.misses > 0 {
			b.CacheHitPercent = 100 * b.hits / (b.hits + b.misses)
		}
		if n := len(b.ttfts); n > 0 {
			sort.Float64s(b.ttfts)
			median := (b.ttfts[n/2] + b.ttfts[(n-1)/2]) / 2
			b.MedianTTFTMS = &median
		}
		if r.BoxUSD != nil && name == "default" {
			b.USD = *r.BoxUSD
			if r.DeepSeekEquivalentUSD != nil {
				b.APIEquivalentUSD = *r.DeepSeekEquivalentUSD
			}
			if b.Tasks > 0 {
				perTask := b.USD / float64(b.Tasks)
				b.USDPerTask = &perTask
			}
		}
		r.Backends[name] = b.backendReport
	}
	if hasSpec {
		r.Spent = r.BillingTotals["metered"] + r.BillingTotals["rental"]
	}
	if r.Spent > 0 {
		v := float64(r.Accepted) / r.Spent
		r.AcceptedPerDollar = &v
	}
	if r.Sessions > 0 {
		v := float64(r.Accepted) / float64(r.Sessions)
		r.AcceptedPerSession = &v
	}
	if r.Accepted > 0 {
		v := float64(r.Tokens) / float64(r.Accepted)
		r.TokensPerAccept = &v
	}
	if hits+misses > 0 {
		r.CacheHitPercent = 100 * hits / (hits + misses)
	}
	r.Connections = len(connections)
	r.LeanClientMS = percentile(clientTimes)
	r.LeanNodeMS = percentile(nodeTimes)
	sort.Slice(r.Tasks, func(i, j int) bool { return r.Tasks[i].WallMS > r.Tasks[j].WallMS })
	type pair struct {
		k string
		n int
	}
	var pairs []pair
	for k, n := range r.Census {
		pairs = append(pairs, pair{k, n})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].n == pairs[j].n {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].n > pairs[j].n
	})
	r.Census = map[string]int{}
	for i, p := range pairs {
		if i == 20 {
			break
		}
		r.Census[p.k] = p.n
	}
	return r, nil
}
func reportCommand(args []string, w io.Writer) error {
	f := flag.NewFlagSet("report", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "JSON output")
	if len(args) > 0 && args[0] != "--json" && len(args) > 1 && args[1] == "--json" {
		args = []string{"--json", args[0]}
	}
	if e := f.Parse(args); e != nil {
		return e
	}
	if f.NArg() != 1 {
		return fmt.Errorf("report requires RUN_DIR")
	}
	r, e := readReport(f.Arg(0))
	if e != nil {
		return e
	}
	if *asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}
	fmt.Fprintf(w, "Run %s: accepted %d/%d, $%.6f, stop %s\nCache hit %.1f%%; connections %d\nRetries by reason: %v\nTool mix: %v\nFailure classes: %v\nLean outcomes: %v\nLean client ms: %v; node ms: %v\nCensus top 20: %v\nTasks by wall time:\n  Task  Outcome  Attempts  Turns  Cost  Last Lean outcome  Wall time  Verdict\n", r.Run, r.Accepted, r.Total, r.Spent, r.StopReason, r.CacheHitPercent, r.Connections, r.Retries, r.Tools, r.Failures, r.LeanOutcomes, r.LeanClientMS, r.LeanNodeMS, r.Census)
	printReconciliation(w, r.Reconciliation)
	printBackendReports(w, r.Backends)
	if len(r.BillingTotals) > 0 {
		fmt.Fprintf(w, "Billing USD by basis %v\n", r.BillingTotals)
	}
	fmt.Fprintf(w, "Mode %s; sessions %d; tokens %d (reviewer %d, DeepSeek-equivalent $%.6f)\n", r.CheckMode, r.Sessions, r.Tokens, r.ReviewerTokens, r.ReviewerEquivalentUSD)
	metric := func(v *float64) string {
		if v == nil {
			return "n/a"
		}
		return fmt.Sprintf("%.3f", *v)
	}
	fmt.Fprintf(w, "Accepted per $: %s; accepted per session: %s; tokens per accept: %s\n", metric(r.AcceptedPerDollar), metric(r.AcceptedPerSession), metric(r.TokensPerAccept))
	if r.BoxUSD != nil {
		fmt.Fprintf(w, "Box $%.6f vs DeepSeek-equivalent $%.6f\n", *r.BoxUSD, *r.DeepSeekEquivalentUSD)
	}
	for _, t := range r.Tasks {
		fmt.Fprintf(w, "  %s  %s  %d  %d  $%.6f  %s  %.0fms  %s\n", t.Task, t.Outcome, t.Attempts, t.Turns, t.Cost, t.LastLeanOutcome, t.WallMS, t.Verdict)
	}
	return nil
}
