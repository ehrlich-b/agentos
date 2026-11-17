package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

type checkRequest struct {
	Text string `json:"text"`
	Decl string `json:"decl"`
}
type checkResult struct {
	Accepted       bool    `json:"accepted"`
	Prefix         string  `json:"prefix"`
	Region         string  `json:"region"`
	Elapsed        float64 `json:"elapsed"`
	CacheHit       bool    `json:"cache_hit"`
	ClientCacheHit bool    `json:"client_cache_hit,omitempty"`
	SHA            string  `json:"sha"`
	Decl           string  `json:"decl"`
	Slot           int     `json:"slot"`
	QueueWaitMS    int64   `json:"queue_wait_ms"`
	ElaborationMS  int64   `json:"elaboration_ms"`
	AxiomCheckMS   int64   `json:"axiom_check_ms"`
	Outcome        string  `json:"outcome"`
	ErrorCount     int     `json:"error_count"`
	Timeout        bool    `json:"timeout"`
	infraStderr    string
}
type leanRunner func(ctx context.Context, work, file string) (output, stderr string, code int, err error)
type leanNode struct {
	work      string
	run       leanRunner
	slots     chan struct{}
	mu        sync.Mutex
	inflight  map[string]chan struct{}
	logPath   string
	usedSlots map[int]bool
	secret    string
	active    chan struct{}
	metrics   *metricsRegistry
}

var validDecl = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_']*(?:\.[A-Za-z_][A-Za-z0-9_']*)*$`)

func (n *leanNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || (r.URL.Path != "/check" && r.URL.Path != "/search" && r.URL.Path != "/elab") {
		http.NotFound(w, r)
		return
	}
	if n.secret == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-AgentOS-Secret")), []byte(n.secret)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if n.active != nil {
		select {
		case n.active <- struct{}{}:
			defer func() { <-n.active }()
		default:
			http.Error(w, "node busy", http.StatusServiceUnavailable)
			return
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
	var req checkRequest
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, "invalid JSON", 400)
		return
	}
	if r.URL.Path == "/search" {
		start := time.Now()
		result, err := n.search(r.Context(), req)
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		n.metrics.add("agentos_checks_total", 1, "endpoint", "search", "outcome", outcome)
		n.metrics.observe("agentos_check_seconds", time.Since(start).Seconds(), "endpoint", "search")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
		return
	}
	if r.URL.Path == "/elab" {
		result, err := n.elab(r.Context(), req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
		return
	}
	result, e := n.check(r.Context(), req)
	if e != nil {
		http.Error(w, e.Error(), 400)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

const verdictVersion = "v6"

func cacheableVerdict(res checkResult) bool {
	return res.Outcome == "accepted" && res.Accepted || res.Outcome == "error" && res.ErrorCount > 0
}

func infraResult(res checkResult, stderr, output string, err error, timeout bool) checkResult {
	res.Outcome = "infra_error"
	res.infraStderr = strings.TrimSuffix(strings.SplitN(stderr, "\n", 2)[0], "\r")
	res.Timeout = timeout || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
	message := strings.TrimSpace(stderr)
	if message == "" && err != nil {
		message = err.Error()
	}
	if message == "" {
		message = strings.TrimSpace(output)
	}
	if message == "" {
		message = "Lean exited without a diagnostic"
	}
	res.Region = trimDiagnostic(strings.SplitN(message, "\n", 2)[0])
	return res
}

func (n *leanNode) check(ctx context.Context, req checkRequest) (result checkResult, err error) {
	started := time.Now()
	sha := digest(req.Text + "\x00" + req.Decl)
	defer func() {
		result.SHA, result.Decl = sha, req.Decl
		if err != nil {
			result.Outcome = "error"
			if strings.Contains(err.Error(), "forbidden") {
				result.Outcome = "filtered"
			}
			if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
				result.Outcome = "timeout"
				result.Timeout = true
			}
		}
		n.metrics.add("agentos_checks_total", 1, "endpoint", "check", "outcome", result.Outcome)
		n.metrics.observe("agentos_check_seconds", time.Since(started).Seconds(), "endpoint", "check")
		if result.CacheHit {
			n.metrics.add("agentos_cache_hits_total", 1)
		}
		if result.Outcome == "infra_error" {
			n.metrics.add("agentos_infra_errors_total", 1)
		}
		if n.logPath != "" {
			entry := map[string]any{"ts": timestamp(), "sha": sha, "decl": req.Decl, "slot": result.Slot, "queue_wait_ms": result.QueueWaitMS, "elaboration_ms": result.ElaborationMS, "axiom_check_ms": result.AxiomCheckMS, "outcome": result.Outcome, "error_count": result.ErrorCount, "timeout": result.Timeout, "cache_hit": result.CacheHit, "wall_ms": time.Since(started).Milliseconds()}
			if result.Outcome == "infra_error" && result.infraStderr != "" {
				entry["stderr"] = result.infraStderr
			}
			data, _ := json.Marshal(entry)
			n.mu.Lock()
			if f, e := os.OpenFile(n.logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); e == nil {
				_, _ = f.Write(append(data, '\n'))
				_ = f.Close()
			}
			n.mu.Unlock()
		}
	}()
	var zero checkResult
	if !validDecl.MatchString(req.Decl) {
		return zero, fmt.Errorf("invalid declaration name")
	}
	a, b, e := proofRegion(req.Text, req.Decl)
	if e != nil {
		return zero, e
	}
	if b != len(req.Text) {
		return zero, fmt.Errorf("text must end after target declaration")
	}
	sig := strings.Index(req.Text[a:b], ":=")
	if sig < 0 {
		return zero, fmt.Errorf("missing proof")
	}
	if e = filterProof(req.Text[a+sig+2 : b]); e != nil {
		return zero, e
	}
	key := digest(verdictVersion + "\x00" + req.Text + "\x00" + req.Decl)
	cache := filepath.Join(n.work, "cache", key+".json")
	for {
		n.mu.Lock()
		if data, e := os.ReadFile(cache); e == nil {
			var res checkResult
			if json.Unmarshal(data, &res) == nil && cacheableVerdict(res) {
				res.CacheHit = true
				res.Slot = 0
				res.QueueWaitMS = time.Since(started).Milliseconds()
				res.ElaborationMS = 0
				res.AxiomCheckMS = 0
				res.Elapsed = 0
				n.mu.Unlock()
				return res, nil
			}
		}
		if ch, ok := n.inflight[key]; ok {
			n.mu.Unlock()
			select {
			case <-ctx.Done():
				return infraResult(zero, "", "", ctx.Err(), false), nil
			case <-ch:
				continue
			}
		}
		ch := make(chan struct{})
		n.inflight[key] = ch
		n.mu.Unlock()
		defer func() { n.mu.Lock(); delete(n.inflight, key); close(ch); n.mu.Unlock() }()
		break
	}
	queueStart := time.Now()
	select {
	case n.slots <- struct{}{}:
		n.mu.Lock()
		if n.usedSlots == nil {
			n.usedSlots = map[int]bool{}
		}
		slot := 1
		for n.usedSlots[slot] {
			slot++
		}
		n.usedSlots[slot] = true
		n.mu.Unlock()
		defer func() { n.mu.Lock(); delete(n.usedSlots, slot); n.mu.Unlock(); <-n.slots }()
		zero.Slot = slot
		zero.QueueWaitMS = time.Since(queueStart).Milliseconds()
	case <-ctx.Done():
		return infraResult(zero, "", "", ctx.Err(), false), nil
	}
	start := time.Now()
	work := filepath.Join(n.work, key)
	if e = os.MkdirAll(work, 0700); e != nil {
		return infraResult(zero, "", "", e, false), nil
	}
	check := filepath.Join(work, "Check.lean")
	if e = os.WriteFile(check, []byte(req.Text), 0600); e != nil {
		return infraResult(zero, "", "", e, false), nil
	}
	elabStart := time.Now()
	output, stderr, code, e := n.run(ctx, work, check)
	zero.ElaborationMS = time.Since(elabStart).Milliseconds()
	messages := parseLeanMessages(output)
	hasErrors := false
	for _, m := range messages {
		hasErrors = hasErrors || m.Severity == "error"
	}
	if e != nil || code < 0 || code != 0 && (code != 1 || !hasErrors) {
		return infraResult(zero, stderr, output, e, code == 124 || code == 137), nil
	}
	prefixLines := strings.Count(req.Text[:a], "\n")
	accepted := code == 0
	errors, warnings := 0, 0
	outcome := "error"
	var pre, region strings.Builder
	for _, m := range messages {
		if m.Severity == "error" {
			errors++
			accepted = false
		}
		msg := fmt.Sprintf("%d:%d: %s: %s\n", m.Line, m.Column, m.Severity, m.Text)
		if m.Line <= prefixLines {
			pre.WriteString(msg)
		} else {
			region.WriteString(msg)
			if m.Severity == "warning" {
				warnings++
				accepted = false
			}
		}
	}
	if code != 0 && len(messages) == 0 {
		region.WriteString(strings.TrimSpace(output) + "\n")
	}
	if accepted {
		axiomFile := filepath.Join(work, "Axioms.lean")
		var nonce [16]byte
		if _, e = rand.Read(nonce[:]); e != nil {
			return infraResult(zero, "", "", e, false), nil
		}
		marker := "agentos-axioms-" + hex.EncodeToString(nonce[:])
		text := req.Text + "\n#eval IO.println \"" + marker + "-begin\"\n#print axioms " + req.Decl + "\n#eval IO.println \"" + marker + "-end\"\n"
		if e = os.WriteFile(axiomFile, []byte(text), 0600); e != nil {
			return infraResult(zero, "", "", e, false), nil
		}
		axiomStart := time.Now()
		ao, axiomStderr, ac, runErr := n.run(ctx, work, axiomFile)
		zero.AxiomCheckMS = time.Since(axiomStart).Milliseconds()
		if runErr != nil || ac != 0 {
			return infraResult(zero, axiomStderr, ao, runErr, ac == 124 || ac == 137), nil
		}
		startMarker, endMarker := marker+"-begin\n", marker+"-end"
		startIndex := strings.Index(ao, startMarker)
		endIndex := -1
		if startIndex >= 0 {
			endIndex = strings.Index(ao[startIndex+len(startMarker):], endMarker)
		}
		marked := ""
		if endIndex >= 0 {
			marked = ao[startIndex+len(startMarker) : startIndex+len(startMarker)+endIndex]
		}
		if endIndex < 0 {
			return infraResult(zero, axiomStderr, ao, fmt.Errorf("axiom verification output missing markers"), false), nil
		}
		if !axiomsClean(marked, req.Decl) {
			accepted = false
			outcome = "axioms"
			region.WriteString("axiom verification failed: " + strings.TrimSpace(ao) + "\n")
		}
		for _, m := range parseLeanMessages(ao) {
			if m.Severity == "error" {
				accepted = false
			}
		}
	}
	if accepted && strings.Contains(req.Text[a:b], "exact?") && strings.Contains(output, "Try this:") {
		// Lean may print an unlabelled suggestion instead of a diagnostic.
		// Preserve only a simple exact application; complex terms stay opaque.
		if suggestion := singleLemmaSuggestion.FindString(output); suggestion != "" {
			region.WriteString("Try this:\n" + suggestion + "\n")
		}
	}
	if accepted {
		outcome = "accepted"
	} else if errors > 0 {
		outcome = "error"
	} else if warnings > 0 {
		outcome = fmt.Sprintf("warnings_in_region:%d", warnings)
	}
	res := zero
	res.Accepted = accepted
	res.Prefix = trimDiagnostic(pre.String())
	res.Region = trimDiagnostic(region.String())
	res.Elapsed = time.Since(start).Seconds()
	res.Outcome = outcome
	res.ErrorCount = errors
	if cacheableVerdict(res) {
		if e = os.MkdirAll(filepath.Dir(cache), 0700); e == nil {
			data, _ := json.Marshal(res)
			tmp, e := os.CreateTemp(filepath.Dir(cache), "cache-*")
			if e == nil {
				name := tmp.Name()
				_, e = tmp.Write(data)
				if e == nil {
					e = tmp.Close()
				} else {
					tmp.Close()
				}
				if e == nil {
					_ = os.Rename(name, cache)
				}
				_ = os.Remove(name)
			}
		}
	}
	return res, nil
}
func trimDiagnostic(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 6144 {
		s = s[:6144] + "\n[diagnostics truncated]"
	}
	return s
}

func axiomsClean(out, decl string) bool {
	// Lean prints one result for the server-appended command. Select the last
	// result for the requested declaration so earlier proof output cannot stand
	// in for that command's result.
	// Lean prints the resolved full name, so a short decl may arrive with its namespace in front.
	pattern := regexp.MustCompile(`(?s)'(?:[^'\s]*\.)?` + regexp.QuoteMeta(decl) + `' (does not depend on any axioms|depends on axioms:\s*\[([^]]*)\])`)
	matches := pattern.FindAllStringSubmatch(out, -1)
	if len(matches) == 0 {
		return false
	}
	m := matches[len(matches)-1]
	if m[1] == "does not depend on any axioms" {
		return true
	}
	for _, v := range strings.Split(m[2], ",") {
		v = strings.TrimSpace(v)
		if v != "propext" && v != "Classical.choice" && v != "Quot.sound" {
			return false
		}
	}
	return true
}
func serveNode(base, env, listen, work, logPath, secretFile string, slots int, metricsAddrs ...string) error {
	if slots < 1 {
		return fmt.Errorf("slots must be positive")
	}
	secretData, e := os.ReadFile(secretFile)
	if e != nil {
		return fmt.Errorf("read node secret: %w", e)
	}
	secret := strings.TrimSpace(string(secretData))
	if len(secret) < 32 {
		return fmt.Errorf("node secret must be at least 32 bytes")
	}
	host, _, e := net.SplitHostPort(listen)
	if e != nil {
		return e
	}
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("node must listen on loopback")
	}
	base, e = filepath.Abs(base)
	if e != nil {
		return e
	}
	env, e = filepath.Abs(env)
	if e != nil {
		return e
	}
	work, e = filepath.Abs(work)
	if e != nil {
		return e
	}
	run, e := makeLeanRunner(base, env)
	if e != nil {
		return e
	}
	if e := os.MkdirAll(work, 0700); e != nil {
		return e
	}
	if logPath == "" {
		logPath = filepath.Join(work, "node.jsonl")
	}
	f, e := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_ = f.Close()
	m := initMetrics()
	node := &leanNode{work: work, run: run, slots: make(chan struct{}, slots), active: make(chan struct{}, slots*2), secret: secret, inflight: map[string]chan struct{}{}, logPath: logPath, metrics: m}
	m.collect = func() { m.process(); m.set("agentos_slots_busy", float64(len(node.slots))) }
	addr := ""
	if len(metricsAddrs) > 0 {
		addr = metricsAddrs[0]
	}
	closeMetrics, err := startMetrics(addr, m)
	if err != nil {
		return err
	}
	defer closeMetrics()
	return http.ListenAndServe(listen, node)
}
