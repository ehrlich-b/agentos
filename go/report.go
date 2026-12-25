package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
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
	BillingTotals          map[string]float64       `json:"billing_totals_usd,omitempty"`
	Verdicts               map[string]int           `json:"verdict_kinds,omitempty"`
	Backends               map[string]backendReport `json:"backends,omitempty"`
	Reconciliation         reconciliation           `json:"reconciliation"`
	Run                    string                   `json:"run"`
	Mode                   string                   `json:"mode"`
	Accepted               int                      `json:"accepted"`
	InfraErrors            int                      `json:"infra_error"`
	Total                  int                      `json:"total"`
	Spent                  float64                  `json:"spent"`
	CacheHitPercent        float64                  `json:"cache_hit_percent"`
	Connections            int                      `json:"connections"`
	Retries                map[string]int           `json:"retries_by_reason"`
	Tools                  map[string]int           `json:"tool_mix"`
	Failures               map[string]int           `json:"failure_classes"`
	LeanOutcomes           map[string]int           `json:"lean_outcomes"`
	LeanClientMS           map[string]float64       `json:"lean_client_ms"`
	LeanNodeMS             map[string]float64       `json:"lean_node_ms"`
	Census                 map[string]int           `json:"census_top_20"`
	Tasks                  []reportTask             `json:"tasks_by_wall_time"`
	SudoRequests           []sudoReport             `json:"sudo_requests,omitempty"`
	BoxUSD                 *float64                 `json:"box_usd,omitempty"`
	DeepSeekEquivalentUSD  *float64                 `json:"deepseek_equivalent_usd,omitempty"`
	StopReason             string                   `json:"stop_reason"`
	CheckMode              string                   `json:"check_mode"`
	Sessions               int                      `json:"sessions"`
	Tokens                 int64                    `json:"tokens"`
	ReviewerTokens         int64                    `json:"reviewer_tokens"`
	ReviewerEquivalentUSD  float64                  `json:"reviewer_deepseek_equivalent_usd"`
	AcceptedPerDollar      *float64                 `json:"accepted_per_dollar"`
	CostPerAcceptedProblem *float64                 `json:"cost_per_accepted_problem,omitempty"`
	AcceptedPerSession     *float64                 `json:"accepted_per_session"`
	TokensPerAccept        *float64                 `json:"tokens_per_accept"`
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
	feedExports := map[string]bool{}
	verdictFor := func(id string) string {
		if verdict := acceptedVerdicts[id]; verdict != "" {
			return verdict
		}
		if r.CheckMode == "lean" {
			if feedExports[id] {
				return "feed_exported"
			}
			return "unknown"
		}
		return "unverified"
	}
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
	generatedItems := map[string]reportTask{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 16<<20)
	sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if atEOF && r.Mode == "generate" && !bytes.ContainsRune(data, '\n') {
			return 0, nil, nil
		}
		return bufio.ScanLines(data, atEOF)
	})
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
			if r.Mode == "generate" {
				r.StopReason = ""
				break
			}
			// The resumed process writes a fresh aggregate for each task.
			r.Tasks = nil
			r.Accepted = 0
			r.Failures = map[string]int{}
		case "run_start":
			feedExports = map[string]bool{}
			acceptedVerdicts = map[string]string{}
			r = reset()
			r.Run = str(v["run"])
			r.Mode = str(v["mode"])
			if r.Mode == "" {
				r.Mode = "run"
			}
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
			if r.Mode != "generate" {
				r.Spent = num(v["spent"])
			}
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
			outcome := str(v["outcome"])
			if str(v["event"]) == "attempt_interrupted" || v["recoverable"] == true || (r.Mode == "generate" && !generateItemComplete(outcome)) {
				r.Reconciliation.AttemptsInterrupted++
				break
			}
			finishedAttempts[key] = true
			if outcome == "infra_error" {
				r.InfraErrors++
			}
			b := backendBucket(backendName(v), str(v["provider"]), str(v["model"]))
			if isDuplicateID(key.task) {
				if b.Duplicates == nil {
					b.Duplicates = map[string]int{}
				}
				b.Duplicates[outcome]++
				r.Reconciliation.AttemptsFinished++
				r.Sessions++
				break
			}
			b.turns = append(b.turns, num(v["turns"]))
			b.attemptTimes = append(b.attemptTimes, num(v["wall_ms"]))
			if outcome == "accepted" {
				acceptedBackend[key.task] = backendName(v)
				acceptedVerdicts[key.task] = str(v["verdict"])
			} else if outcome != "infra_error" {
				b.Rejections[outcome]++
			}
			r.Reconciliation.AttemptsFinished++
			r.Sessions++
			if r.Mode == "generate" {
				// The terminal attempt record survives a crash before task_end.
				generatedItems[key.task] = reportTask{Task: key.task, Outcome: outcome, Cost: num(v["cost"]), WallMS: num(v["wall_ms"]), Attempts: 1, Turns: int(num(v["turns"]))}
			}
		case "packet_conflict":
			delete(acceptedBackend, str(v["task"]))
			delete(acceptedVerdicts, str(v["task"]))
		case "packet_recovered":
			id := str(v["task"])
			acceptedBackend[id] = lastBackend[id]
			acceptedVerdicts[id] = "kernel_checked"
		case "feed_export":
			feedExports[str(v["task"])] = true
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
			if r.Mode == "generate" {
				r.Spent += num(v["cost"])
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
		case "skipped_node":
			if r.Mode == "generate" {
				id := str(v["node_id"])
				generatedItems[id] = reportTask{Task: id, Outcome: "skipped_" + str(v["reason"])}
			}
		case "task_end":
			t := reportTask{Task: str(v["task"]), Outcome: str(v["outcome"]), Cost: num(v["cost"]), WallMS: num(v["wall_ms"]), Attempts: int(num(v["attempts_used"])), Turns: int(num(v["turns"])), LastLeanOutcome: str(v["last_lean_outcome"])}
			if r.Mode == "generate" {
				generatedItems[t.Task] = t
				break
			}
			r.Tasks = append(r.Tasks, t)
			if t.Outcome == "accepted" {
				if acceptedVerdicts[t.Task] == "" && str(v["verdict"]) != "" {
					acceptedVerdicts[t.Task] = str(v["verdict"])
				}
				r.Accepted++
				// A resumed task can accept a durable feed without an attempt_end.
				if acceptedBackend[t.Task] == "" && lastBackend[t.Task] != "" &&
					(hasSpec || verdictFor(t.Task) == "feed_exported") {
					acceptedBackend[t.Task] = lastBackend[t.Task]
				}
			} else if t.Outcome != "infra_error" {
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
			if t.Outcome != "infra_error" {
				r.Failures[t.Outcome]--
			}
			t.Outcome = "accepted"
			r.Accepted++
		}
		if t.Outcome == "accepted" {
			t.Verdict = verdictFor(t.Task)
		}
		delete(answers, t.Task)
	}
	for _, answer := range answers {
		// The answer is durable before attempt_end and task_end are written.
		r.Tasks = append(r.Tasks, reportTask{Task: answer.ID, Outcome: "accepted", Turns: answer.Turns, Attempts: 1, Cost: answer.APIEquivalentUSD, Verdict: acceptedVerdicts[answer.ID]})
		r.Accepted++
	}
	if r.Mode == "generate" {
		f, err := os.Open(filepath.Join(dir, "tasks-gen.jsonl"))
		if err != nil {
			return r, err
		}
		err = visitGeneratedJSONL(f, false, func(line []byte) error {
			var row struct{ ID string }
			if err := json.Unmarshal(line, &row); err != nil {
				return err
			}
			if row.ID == "" {
				return fmt.Errorf("generated problem missing id")
			}
			r.Accepted++
			return nil
		})
		f.Close()
		if err != nil {
			return r, fmt.Errorf("read tasks-gen.jsonl: %w", err)
		}
		for _, t := range generatedItems {
			r.Tasks = append(r.Tasks, t)
			if t.Outcome != "finished" && !strings.HasPrefix(t.Outcome, "skipped_") {
				r.Failures[t.Outcome]++
			}
		}
		if r.Accepted > 0 {
			cost := r.Spent / float64(r.Accepted)
			r.CostPerAcceptedProblem = &cost
		}
	} else if r.CheckMode == "review" {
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
			kind := verdictFor(id)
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
	sort.Slice(r.Tasks, func(i, j int) bool {
		if r.Tasks[i].WallMS == r.Tasks[j].WallMS {
			return r.Tasks[i].Task < r.Tasks[j].Task
		}
		return r.Tasks[i].WallMS > r.Tasks[j].WallMS
	})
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
	r.SudoRequests, e = readSudoReports(dir)
	return r, e
}

type comparison struct {
	Matched      int      `json:"matched"`
	PriorCaps    int      `json:"prior_cap_count"`
	RepeatIDs    []string `json:"repeat_ids"`
	RepeatCount  int      `json:"repeat_count"`
	RepeatTurns  int      `json:"repeat_turns"`
	CurrentTurns int      `json:"current_turns"`
	Share        *float64 `json:"share_pct"`
	NewWins      int      `json:"new_wins"`
	PreviousOnly []string `json:"previous_only"`
	CurrentOnly  []string `json:"current_only"`
	Gaps         []string `json:"gaps"`
}
type comparisonRun struct {
	rows        map[string]reportTask
	gaps        []string
	mode, check string
	ended       bool
	count       int
	pending     map[resumeKey]bool
}

func readComparison(dir string) (comparisonRun, error) {
	r := comparisonRun{rows: map[string]reportTask{}, pending: map[resumeKey]bool{}, count: -1}
	f, err := os.Open(filepath.Join(dir, "journal.jsonl"))
	if err != nil {
		return r, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 16<<20)
	for sc.Scan() {
		var v map[string]any
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			return r, err
		}
		switch str(v["event"]) {
		case "run_start":
			r.mode = str(v["mode"])
			if r.mode == "" {
				r.mode = "run"
			}
			if flags, ok := v["flags"].(map[string]any); ok {
				r.check = str(flags["check_mode"])
			}
			if r.check == "" {
				r.check = "lean"
			}
		case "run_resume":
			r.rows = map[string]reportTask{}
			r.gaps = nil
			r.ended = false
			r.count = -1
		case "task_end":
			id := str(v["task"])
			if _, ok := r.rows[id]; ok || id == "" {
				r.gaps = append(r.gaps, "duplicate IDs: "+id)
			}
			turns, ok := v["turns"].(float64)
			if !ok || turns < 0 || math.Trunc(turns) != turns {
				r.gaps = append(r.gaps, "missing turns: "+id)
			}
			r.rows[id] = reportTask{Task: id, Outcome: str(v["outcome"]), Turns: int(turns)}
		case "run_end":
			r.ended = true
			if n, ok := v["task_count"].(float64); ok && n >= 0 && math.Trunc(n) == n {
				r.count = int(n)
			} else {
				r.count = -1
			}
		case "attempt_start":
			r.pending[resumeKey{str(v["task"]), int(num(v["attempt"]))}] = true
		case "attempt_end", "attempt_interrupted":
			delete(r.pending, resumeKey{str(v["task"]), int(num(v["attempt"]))})
		}
	}
	if err := sc.Err(); err != nil {
		return r, err
	}
	if r.mode != "run" || r.check != "lean" {
		return r, fmt.Errorf("comparison requires Lean-mode run journals")
	}
	if !r.ended {
		r.gaps = append(r.gaps, "missing run_end since resume")
	}
	if r.count != len(r.rows) {
		r.gaps = append(r.gaps, "bad final task_count")
	}
	if len(r.pending) > 0 {
		r.gaps = append(r.gaps, "pending attempts")
	}
	return r, nil
}
func compareReports(oldDir, newDir string) (comparison, error) {
	c := comparison{RepeatIDs: []string{}, PreviousOnly: []string{}, CurrentOnly: []string{}, Gaps: []string{}}
	old, err := readComparison(oldDir)
	if err != nil {
		return c, err
	}
	cur, err := readComparison(newDir)
	if err != nil {
		return c, err
	}
	for _, g := range old.gaps {
		c.Gaps = append(c.Gaps, "previous: "+g)
	}
	for _, g := range cur.gaps {
		c.Gaps = append(c.Gaps, "current: "+g)
	}
	for id, a := range old.rows {
		if a.Outcome == "turn_limit" {
			c.PriorCaps++
		}
		b, ok := cur.rows[id]
		if !ok {
			c.PreviousOnly = append(c.PreviousOnly, id)
			continue
		}
		c.Matched++
		if a.Outcome == "turn_limit" && b.Outcome == "turn_limit" {
			c.RepeatIDs = append(c.RepeatIDs, id)
			c.RepeatTurns += b.Turns
		}
		if a.Outcome != "accepted" && b.Outcome == "accepted" {
			c.NewWins++
		}
	}
	for id, b := range cur.rows {
		c.CurrentTurns += b.Turns
		if _, ok := old.rows[id]; !ok {
			c.CurrentOnly = append(c.CurrentOnly, id)
		}
	}
	sort.Strings(c.RepeatIDs)
	sort.Strings(c.PreviousOnly)
	sort.Strings(c.CurrentOnly)
	c.RepeatCount = len(c.RepeatIDs)
	if len(c.PreviousOnly)+len(c.CurrentOnly) > 0 {
		c.Gaps = append(c.Gaps, "mismatched task sets")
	}
	if c.CurrentTurns == 0 {
		c.Gaps = append(c.Gaps, "zero denominator")
	}
	if len(c.Gaps) == 0 {
		v := math.Round(1000*float64(c.RepeatTurns)/float64(c.CurrentTurns)) / 10
		c.Share = &v
	}
	return c, nil
}
func reportCommand(args []string, w io.Writer) error {
	f := flag.NewFlagSet("report", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "JSON output")
	compare := f.Bool("compare", false, "compare two runs")
	if len(args) > 0 && args[0] != "--json" && len(args) > 1 && args[1] == "--json" {
		args = []string{"--json", args[0]}
	}
	if e := f.Parse(args); e != nil {
		return e
	}
	if *compare {
		if f.NArg() != 2 {
			return fmt.Errorf("report --compare requires PREVIOUS CURRENT")
		}
		c, err := compareReports(f.Arg(0), f.Arg(1))
		if err != nil {
			return err
		}
		if *asJSON {
			enc := json.NewEncoder(w)
			enc.SetIndent("", "  ")
			return enc.Encode(struct {
				Comparison comparison `json:"comparison"`
			}{c})
		}
		share := "n/a"
		if c.Share != nil {
			share = fmt.Sprintf("%.1f%%", *c.Share)
		}
		fmt.Fprintf(w, "Matched %d; prior caps %d; repeat IDs %v; repeat count %d; repeat turns %d; current turns %d; share %s; new wins %d; previous only %v; current only %v; gaps %v\n", c.Matched, c.PriorCaps, c.RepeatIDs, c.RepeatCount, c.RepeatTurns, c.CurrentTurns, share, c.NewWins, c.PreviousOnly, c.CurrentOnly, c.Gaps)
		return nil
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
	if r.Mode == "generate" {
		fmt.Fprintf(w, "Generate %s: accepted %d problems across %d items, $%.6f, stop %s\n", r.Run, r.Accepted, r.Total, r.Spent, r.StopReason)
	} else {
		fmt.Fprintf(w, "Run %s: accepted %d/%d, infra_error %d, $%.6f, stop %s\n", r.Run, r.Accepted, r.Total, r.InfraErrors, r.Spent, r.StopReason)
	}
	fmt.Fprintf(w, "Cache hit %.1f%%; connections %d\nRetries by reason: %v\nTool mix: %v\nFailure classes: %v\nLean outcomes: %v\nLean client ms: %v; node ms: %v\nCensus top 20: %v\nTasks by wall time:\n  Task  Outcome  Attempts  Turns  Cost  Last Lean outcome  Wall time  Verdict\n", r.CacheHitPercent, r.Connections, r.Retries, r.Tools, r.Failures, r.LeanOutcomes, r.LeanClientMS, r.LeanNodeMS, r.Census)
	printReconciliation(w, r.Reconciliation)
	printBackendReports(w, r.Backends)
	if len(r.BillingTotals) > 0 {
		fmt.Fprintf(w, "Billing USD by basis %v\n", r.BillingTotals)
	}
	mode := r.CheckMode
	if r.Mode == "generate" {
		mode = r.Mode
	}
	fmt.Fprintf(w, "Mode %s; sessions %d; tokens %d (reviewer %d, DeepSeek-equivalent $%.6f)\n", mode, r.Sessions, r.Tokens, r.ReviewerTokens, r.ReviewerEquivalentUSD)
	if r.CostPerAcceptedProblem != nil {
		fmt.Fprintf(w, "Cost per accepted problem: $%.6f\n", *r.CostPerAcceptedProblem)
	}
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
	if len(r.SudoRequests) > 0 {
		fmt.Fprintln(w, "Sudo requests:")
	}
	for _, req := range r.SudoRequests {
		fmt.Fprintf(w, "  %s %s after %dms", req.ID, req.Answer, req.WaitMS)
		if req.By != "" {
			fmt.Fprintf(w, " by %q", req.By)
		} else if req.Answer == "pending" {
			fmt.Fprintf(w, " for %q", req.Approver)
		}
		fmt.Fprintf(w, " (task %s, attempt %d, computer %s, cwd %q): %q\n", req.Task, req.Attempt, req.Computer, req.CWD, req.Command)
	}
	return nil
}
