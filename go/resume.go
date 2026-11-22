package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

type resumeKey struct {
	task    string
	attempt int
}
type yieldResumePoint struct {
	Backend, Outcome string
	BackendSpent     float64 `json:"backend_spent"`
	TotalSpent       float64 `json:"total_spent"`
}
type resumeState struct {
	basisSpent            map[string]float64
	attemptTimes          map[string][]time.Duration
	yieldPoints           []yieldResumePoint
	backendSpent          map[string]float64
	activeBackendAttempts map[string]attemptStats
	invalidAnswers        map[string]rejectionStreak
	runID                 string
	started               time.Time
	spent                 float64
	usage, reviewerUsage  Usage
	finished              map[resumeKey]bool
	accepted              map[string]bool
	results               map[string][]attemptStats
	interrupted           []job
	httpInterrupted       []map[string]any
}

func resumeFlags(dir string) (map[string]any, error) {
	f, err := os.Open(filepath.Join(dir, "journal.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("resume journal: %w", err)
	}
	defer f.Close()
	var entry struct {
		Event string         `json:"event"`
		Flags map[string]any `json:"flags"`
	}
	if err := json.NewDecoder(bufio.NewReader(f)).Decode(&entry); err != nil {
		return nil, fmt.Errorf("resume run_start: %w", err)
	}
	if entry.Event != "run_start" || entry.Flags == nil {
		return nil, fmt.Errorf("resume journal has no run_start flags")
	}
	return entry.Flags, nil
}

func fileHash(name string) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func resumeSignature(o runOptions) (string, error) {
	if o.specRun != nil {
		return o.specRun.digests["spec"], nil
	}
	tasks, err := fileHash(o.tasks)
	if err != nil {
		return "", err
	}
	image, err := fileHash(o.image)
	if err != nil {
		return "", err
	}
	// Lanes, admission and timeout settings may be adjusted when restarting.
	fields := []any{tasks, image, o.checkMode, o.attempts, o.maxTurns, o.maxTokens, o.model, o.effort, o.baseURL, o.leanURL, o.reviewEffort, o.reviewMaxTurns, o.reviewMaxTokens, o.searchTool, o.boxRate}
	if o.inlineMax != 0 && o.inlineMax != defaultInlineMax || o.canary > 0 || len(o.headers) > 0 {
		fields = append(fields, map[string]any{"inline_max_bytes": o.inlineMax, "canary": o.canary, "headers": o.headers})
	}
	if o.backendsHash != "" {
		fields = append(fields, o.backendsHash)
	}
	if o.reviewModel != "" {
		fields = append(fields, o.reviewModel)
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	return digest(string(b)), nil
}
func addUsage(dst *Usage, u Usage) {
	dst.Prompt += u.Prompt
	dst.PromptCacheHit += u.PromptCacheHit
	dst.PromptCacheMiss += u.PromptCacheMiss
	dst.Completion += u.Completion
	dst.Details.Reasoning += u.Details.Reasoning
}
func readResume(o runOptions) (*resumeState, error) {
	signature, err := resumeSignature(o)
	if err != nil {
		return nil, err
	}
	name := filepath.Join(o.out, "journal.jsonl")
	f, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("resume journal: %w", err)
	}
	defer f.Close()
	s := &resumeState{finished: map[resumeKey]bool{}, accepted: map[string]bool{}, results: map[string][]attemptStats{}, backendSpent: map[string]float64{}, activeBackendAttempts: map[string]attemptStats{}, invalidAnswers: map[string]rejectionStreak{}}
	s.basisSpent = map[string]float64{}
	s.attemptTimes = map[string][]time.Duration{}
	charges := map[string]reservationRecord{}
	active := map[resumeKey]bool{}
	httpActive := map[string]map[string]any{}
	httpSeen := map[string]bool{}
	reader := bufio.NewReader(f)
	var offset int64
	for {
		line, e := reader.ReadBytes('\n')
		if e == io.EOF && len(line) != 0 { // An interrupted write may leave a partial final record.
			if err := f.Truncate(offset); err != nil {
				return nil, err
			}
			break
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
		offset += int64(len(line))
		var v struct {
			Event, Run, TS, Task, Outcome, Signature, Backend, Fingerprint string
			FailureClass                                                   string `json:"failure_class"`
			Round, Count                                                   int
			Attempt                                                        int
			Usage                                                          Usage
			Cost                                                           float64
			Turns                                                          int
			WallMS                                                         int64  `json:"wall_ms"`
			LeanChecks                                                     int    `json:"lean_checks"`
			LastLeanOutcome                                                string `json:"last_lean_outcome"`
			ResumeSignature                                                string `json:"resume_signature"`
		}
		if err := json.Unmarshal(line, &v); err != nil {
			return nil, fmt.Errorf("invalid resume journal at byte %d: %w", offset-int64(len(line)), err)
		}
		key := resumeKey{v.Task, v.Attempt}
		if v.Event == "http_attempt" || v.Event == "http_attempt_start" {
			var record map[string]any
			if err := json.Unmarshal(line, &record); err != nil {
				return nil, err
			}
			id := str(record["id"])
			if id == "" {
				return nil, fmt.Errorf("http attempt missing id")
			}
			switch str(record["phase"]) {
			case "start":
				if v.Event != "http_attempt_start" {
					return nil, fmt.Errorf("invalid http attempt start event")
				}
				if httpSeen[id] {
					return nil, fmt.Errorf("duplicate http attempt start %s", id)
				}
				httpSeen[id] = true
				httpActive[id] = record
			case "end":
				if v.Event != "http_attempt" {
					return nil, fmt.Errorf("invalid http attempt end event")
				}
				if _, ok := httpActive[id]; !ok {
					return nil, fmt.Errorf("http attempt end without start %s", id)
				}
				delete(httpActive, id)
			default:
				return nil, fmt.Errorf("invalid http attempt phase")
			}
		}
		if o.specRun != nil {
			var record reservationRecord
			if err := json.Unmarshal(line, &record); err != nil {
				return nil, err
			}
			charge, err := applyReservationRecord(charges, record)
			if err != nil {
				return nil, err
			}
			if charge != nil {
				s.basisSpent[charge.Billing] += charge.Cost
				s.backendSpent[charge.Backend] += charge.Cost
				s.spent += charge.Cost
			}
		}
		switch v.Event {
		case "run_start":
			if s.runID != "" || v.ResumeSignature == "" || v.ResumeSignature != signature {
				return nil, fmt.Errorf("resume journal options or input files do not match")
			}
			s.runID = v.Run
			s.started, err = time.Parse(time.RFC3339Nano, v.TS)
			if err != nil {
				return nil, err
			}
		case "request", "reviewer_request":
			if o.specRun == nil {
				s.spent += v.Cost
				s.backendSpent[v.Backend] += v.Cost
			}
			addUsage(&s.usage, v.Usage)
			if v.Event == "reviewer_request" {
				addUsage(&s.reviewerUsage, v.Usage)
			}
		case "yield_sample":
			var point yieldResumePoint
			if err := json.Unmarshal(line, &point); err != nil {
				return nil, err
			}
			s.yieldPoints = append(s.yieldPoints, point)
		case "answer_invalid":
			s.invalidAnswers[v.Task] = rejectionStreak{class: v.Fingerprint, count: v.Count}
		case "attempt_start":
			active[key] = true
			if v.Backend != "" {
				s.activeBackendAttempts[v.Task] = attemptStats{ID: v.Attempt, Round: v.Round, Backend: v.Backend, Outcome: "resume_interrupted"}
			}
		case "attempt_interrupted":
			delete(active, key)
			// Keep the last interruption until an attempt supersedes it. A
			// second crash can occur before the new attempt is written.
		case "attempt_end":
			if v.Outcome == "backend_failover" {
				v.Outcome = v.FailureClass
			}
			var verdict struct{ Verdict string }
			if err := json.Unmarshal(line, &verdict); err != nil {
				return nil, err
			}
			delete(active, key)
			delete(s.activeBackendAttempts, v.Task)
			s.finished[key] = true
			stat := attemptStats{ID: v.Attempt, Round: v.Round, Backend: v.Backend, Outcome: v.Outcome, Verdict: verdict.Verdict, Turns: v.Turns, Usage: v.Usage, Cost: v.Cost, WallMS: v.WallMS, LeanChecks: v.LeanChecks, LastLeanOutcome: v.LastLeanOutcome}
			stat.finished, _ = time.Parse(time.RFC3339Nano, v.TS)
			stat.started = stat.finished.Add(-time.Duration(v.WallMS) * time.Millisecond)
			s.results[v.Task] = append(s.results[v.Task], stat)
			if o.specRun != nil && !failoverOutcome(v.Outcome) {
				s.attemptTimes[v.Backend] = append(s.attemptTimes[v.Backend], time.Duration(v.WallMS)*time.Millisecond)
			}
			if v.Outcome == "accepted" && !isDuplicateID(v.Task) {
				s.accepted[v.Task] = true
			}
		}
	}
	if s.runID == "" {
		return nil, fmt.Errorf("resume journal has no compatible run_start")
	}
	for _, charge := range charges {
		s.basisSpent[charge.Billing] += *charge.Reservation
		s.backendSpent[charge.Backend] += *charge.Reservation
		s.spent += *charge.Reservation
	}
	for _, record := range httpActive {
		s.httpInterrupted = append(s.httpInterrupted, record)
	}
	for k := range active {
		s.interrupted = append(s.interrupted, job{task: task{ID: k.task}, attempt: k.attempt})
	}
	return s, nil
}
