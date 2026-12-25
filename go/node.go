package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

type checkRequest struct {
	Text       string `json:"text"`
	Decl       string `json:"decl"`
	Kind       string `json:"kind,omitempty"`
	SorryGoals bool   `json:"sorry_goals,omitempty"`
}
type checkResult struct {
	Lemma          string   `json:"lemma,omitempty"`
	Accepted       bool     `json:"accepted"`
	Goals          string   `json:"goals,omitempty"`
	Prefix         string   `json:"prefix"`
	Region         string   `json:"region"`
	Elapsed        float64  `json:"elapsed"`
	CacheHit       bool     `json:"cache_hit"`
	ClientCacheHit bool     `json:"client_cache_hit,omitempty"`
	SHA            string   `json:"sha"`
	Decl           string   `json:"decl"`
	Slot           int      `json:"slot"`
	QueueWaitMS    int64    `json:"queue_wait_ms"`
	ElaborationMS  int64    `json:"elaboration_ms"`
	AxiomCheckMS   int64    `json:"axiom_check_ms"`
	Outcome        string   `json:"outcome"`
	ErrorCount     int      `json:"error_count"`
	Timeout        bool     `json:"timeout"`
	Axioms         []string `json:"axioms,omitzero"`
	Command        []string `json:"command,omitempty"`
	Exit           *int     `json:"exit,omitempty"`
	Stdout         string   `json:"stdout,omitempty"`
	LeanToolchain  string   `json:"lean_toolchain,omitempty"`
	BaseSHA        string   `json:"base_sha,omitempty"`
	infraStderr    string
	warm           bool
	warmRSSKiB     int64
	axioms         []string
}
type leanRunner func(ctx context.Context, work, file string) (stdout, stderr string, code int, err error)
type leanNode struct {
	work      string
	run       leanRunner
	warm      []warmLeanSlot
	baseSHA   string
	toolchain string
	slots     chan struct{}
	mu        sync.Mutex
	inflight  map[string]chan struct{}
	logPath   string
	usedSlots map[int]bool
	secret    string
	active    chan struct{}
	metrics   *metricsRegistry
	cache     verdictCache // guarded by mu
}

var validDecl = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_']*(?:\.[A-Za-z_][A-Za-z0-9_']*)*$`)

const nodeBusyMessage = "node busy"

func (n *leanNode) requestWork(key string) (string, error) {
	if err := os.MkdirAll(n.work, 0700); err != nil {
		return "", err
	}
	return os.MkdirTemp(n.work, key+"-")
}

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
			http.Error(w, nodeBusyMessage, http.StatusServiceUnavailable)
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

const verdictVersion = "v10"
const checkerTailLimit = 20000

//go:embed sorry_goals.lean
var sorryGoalsSource string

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
			if result.warm {
				entry["warm"] = true
				entry["warm_rss_kib"] = result.warmRSSKiB
			}
			if req.Kind != "" && req.Kind != proofKind {
				entry["kind"], entry["lemma"] = req.Kind, result.Lemma
			}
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
	if req.Kind != "" && req.Kind != proofKind {
		return n.checkRow(ctx, req)
	}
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
	proofStart := a + sig + 2
	hasSorry, e := inspectProof(req.Text[proofStart:b], req.SorryGoals)
	if e != nil {
		return zero, e
	}
	if req.SorryGoals && !hasSorry {
		return zero, fmt.Errorf("goal diagnostics require sorry in the target proof")
	}
	key := digest(strings.Join([]string{verdictVersion, n.baseSHA, n.toolchain, req.Text, req.Decl}, "\x00"))
	if hasSorry {
		key = digest("sorry-goals\x00" + key)
	}
	cache := filepath.Join(n.work, "cache", key+".json")
	for {
		n.mu.Lock()
		if data, e := os.ReadFile(cache); e == nil && !hasSorry {
			var res checkResult
			if json.Unmarshal(data, &res) == nil && cacheableVerdict(res) {
				n.cache.touch(cache)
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
	slot := n.takeSlot(ctx)
	if slot == 0 {
		return infraResult(zero, "", "", ctx.Err(), false), nil
	}
	defer n.releaseSlot(slot)
	zero.Slot = slot
	zero.QueueWaitMS = time.Since(queueStart).Milliseconds()
	start := time.Now()
	work, e := n.requestWork(key)
	if e != nil {
		return infraResult(zero, "", "", e, false), nil
	}
	defer os.RemoveAll(work)
	run := n.run
	worker := n.warmSlot(slot)
	var header string
	var eligible bool
	if worker != nil && !hasSorry {
		header, eligible = warmLeanHeader(req.Text[:proofStart])
	}
	if worker != nil {
		if eligible {
			worker.use(header)
			worker.rssKiB = 0
			run = worker.run
		} else {
			worker.stop()
			worker = nil
		}
	}
	res := checkLeanFiles(ctx, run, n.run, work, req, a, proofStart, hasSorry, zero, n.baseSHA, n.toolchain)
	if worker != nil {
		if res.Outcome == "infra_error" {
			worker.stop()
			res = checkLeanFiles(ctx, n.run, n.run, work, req, a, proofStart, hasSorry, zero, n.baseSHA, n.toolchain)
		} else {
			res.warm, res.warmRSSKiB = true, worker.rssKiB
			if worker.rssKiB >= worker.maxRSSKiB {
				worker.stop()
			}
		}
	}
	if res.Outcome != "infra_error" {
		res.Elapsed = time.Since(start).Seconds()
	}
	if cacheableVerdict(res) {
		n.storeVerdict(cache, res)
	}
	return res, nil
}

// Slots are shared by check, elab and search. A cold operation releases the
// slot's idle worker before starting Lean, so each slot owns at most one process.
func (n *leanNode) takeSlot(ctx context.Context) int {
	select {
	case n.slots <- struct{}{}:
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.usedSlots == nil {
			n.usedSlots = map[int]bool{}
		}
		slot := 1
		for n.usedSlots[slot] {
			slot++
		}
		n.usedSlots[slot] = true
		return slot
	case <-ctx.Done():
		return 0
	}
}

func (n *leanNode) releaseSlot(slot int) {
	n.mu.Lock()
	delete(n.usedSlots, slot)
	n.mu.Unlock()
	<-n.slots
}

func (n *leanNode) warmSlot(slot int) *warmLeanSlot {
	if n.warm == nil {
		return nil
	}
	return &n.warm[slot-1]
}

var signatureWhere = regexp.MustCompile(`\bwhere\b`)
var signatureDelimiters = map[rune]rune{
	'(': ')', '{': '}', '[': ']', '⦃': '⦄', '⟨': '⟩', '⟦': '⟧', '⟪': '⟫',
}

var unusedVariableWarning = regexp.MustCompile("^(?:unused variable `([^`]+)`|Variable name `([^`]+)` is not explicitly referenced\\.)$")

// signatureTypes finds type spans in the declaration header, using the same
// assignment boundary as proof validation. Unclear syntax stays blocking.
func signatureTypes(code string, start, end int) [][2]int {
	if end <= start || code[end:] != ":=" || code[start] == ' ' || signatureWhere.MatchString(code[start:end]) {
		return nil
	}

	var spans [][2]int
	var closing []rune
	groupStart, parameterType, resultType := -1, -1, -1
	for i, r := range code[start:end] {
		offset := start + i
		switch r {
		case '(', '{', '[', '⦃', '⟨', '⟦', '⟪':
			if len(closing) == 0 && resultType < 0 {
				groupStart = offset + utf8.RuneLen(r)
				if r == '[' {
					// An instance binder can consist solely of its type.
					parameterType = groupStart
				}
			}
			closing = append(closing, signatureDelimiters[r])
		case ')', '}', ']', '⦄', '⟩', '⟧', '⟫':
			if len(closing) == 0 || closing[len(closing)-1] != r {
				return nil
			}
			closing = closing[:len(closing)-1]
			if len(closing) == 0 && parameterType >= 0 {
				spans = append(spans, [2]int{parameterType, offset})
				parameterType = -1
			}
		case ':':
			if resultType >= 0 {
				continue
			}
			if len(closing) == 0 {
				resultType = offset + 1
			} else if len(closing) == 1 && parameterType <= groupStart && strings.ContainsRune(")}]⦄", closing[0]) {
				names := strings.Fields(code[groupStart:offset])
				// Only a colon after binder names can introduce a type.
				// In an anonymous instance type, a colon may belong to a term.
				if closing[0] == ']' && len(names) != 1 {
					continue
				}
				for _, name := range names {
					if !plainLeanSignatureName(name) {
						names = nil
						break
					}
				}
				if len(names) > 0 && code[offset+1] != ':' && code[offset+1] != '>' {
					parameterType = offset + 1
				}
			}
		case '|':
			if len(closing) == 0 {
				return nil
			}
		case '«', '»', '`':
			return nil
		case '\'':
			// An apostrophe can continue an identifier. A character literal
			// can contain header punctuation, so leave it unclassified.
			prev, _ := utf8.DecodeLastRuneInString(code[start:offset])
			if !leanSignatureIdent(prev) {
				return nil
			}
		}
	}
	if len(closing) != 0 {
		return nil
	}
	if resultType >= 0 {
		spans = append(spans, [2]int{resultType, end})
	}
	return spans
}

// Treat adjacent identifier characters conservatively, including qualified
// names and Unicode subscripts, so a substring can never qualify as a name.
func leanSignatureIdent(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) ||
		r == '_' || r == '\'' || r == '.' || r == '!' || r == '?' || r == '†'
}

func plainLeanSignatureName(name string) bool {
	first, _ := utf8.DecodeRuneInString(name)
	return (first == '_' || unicode.IsLetter(first)) && strings.IndexFunc(name, func(r rune) bool {
		return r == '.' || !leanSignatureIdent(r)
	}) < 0
}

func isSignatureLint(m leanMessage, check, text string, lineStarts []int, spans [][2]int, code string) bool {
	if m.File != "Check.lean" && m.File != check || m.Line < 1 || m.Line >= len(lineStarts) {
		return false
	}
	firstLine, _, _ := strings.Cut(m.Text, "\n")
	match := unusedVariableWarning.FindStringSubmatch(firstLine)
	if match == nil {
		return false
	}
	name := match[1] + match[2]
	if !plainLeanSignatureName(name) {
		return false
	}
	lineStart := lineStarts[m.Line-1]
	line := text[lineStart:lineStarts[m.Line]]
	offset := -1
	column := 0
	for byteOffset, r := range line {
		if r == '\n' {
			break
		}
		if column == m.Column {
			offset = lineStart + byteOffset
			break
		}
		column++
	}
	if offset < 0 {
		return false
	}
	end := offset + len(name)
	for _, span := range spans {
		if offset < span[0] || end > span[1] || !strings.HasPrefix(code[offset:span[1]], name) {
			continue
		}
		before, _ := utf8.DecodeLastRuneInString(code[:offset])
		after, _ := utf8.DecodeRuneInString(code[end:])
		return !leanSignatureIdent(before) && !leanSignatureIdent(after)
	}
	return false
}

func checkLeanFiles(ctx context.Context, run, checker leanRunner, work string, req checkRequest, a, proofStart int, hasSorry bool, zero checkResult, baseSHA, toolchain string) checkResult {
	check := filepath.Join(work, "Check.lean")
	if e := os.WriteFile(check, []byte(req.Text), 0600); e != nil {
		return infraResult(zero, "", "", e, false)
	}
	if hasSorry {
		helper := fmt.Sprintf("%s\n#eval showSorryGoals checkInputFile %d\n", sorryGoalsSource, proofStart)
		check = filepath.Join(work, "SorryGoals.lean")
		if e := os.WriteFile(check, []byte(helper), 0600); e != nil {
			return infraResult(zero, "", "", e, false)
		}
	}
	elabStart := time.Now()
	output, stderr, code, e := run(ctx, work, check)
	zero.ElaborationMS = time.Since(elabStart).Milliseconds()
	messages := append(parseLeanMessages(output), parseLeanMessages(stderr)...)
	hasErrors := false
	for _, m := range messages {
		hasErrors = hasErrors || m.Severity == "error"
	}
	if e != nil || code < 0 || code != 0 && (hasSorry || code != 1 || !hasErrors) {
		return infraResult(zero, stderr, output, e, code == 124 || code == 137)
	}
	prefixLines := strings.Count(req.Text[:a], "\n")
	signatureLint := sync.OnceValue(func() func(leanMessage) bool {
		code, err := maskLean(req.Text[:proofStart])
		if err != nil {
			return func(leanMessage) bool { return false }
		}
		spans := signatureTypes(code, a, proofStart-len(":="))
		if len(spans) == 0 {
			return func(leanMessage) bool { return false }
		}
		lineStarts := []int{a}
		for i := a; i < proofStart; i++ {
			if code[i] == '\n' {
				lineStarts = append(lineStarts, i+1)
			}
		}
		lineStarts = append(lineStarts, proofStart)
		checkFile, _ := filepath.EvalSymlinks(filepath.Join(work, "Check.lean"))
		return func(m leanMessage) bool {
			m.Line -= prefixLines
			return isSignatureLint(m, checkFile, req.Text, lineStarts, spans, code)
		}
	})
	accepted := code == 0 && !hasSorry
	errors, warnings := 0, 0
	outcome := "error"
	var pre, region, goals strings.Builder
	for _, m := range messages {
		if m.Severity == "error" {
			errors++
			accepted = false
		}
		msg := fmt.Sprintf("%d:%d: %s: %s\n", m.Line, m.Column, m.Severity, m.Text)
		if hasSorry && m.Severity == "information" && strings.HasPrefix(m.Text, "goal at sorry\n") {
			goals.WriteString(msg)
		} else if m.Line <= prefixLines || m.Severity == "warning" && signatureLint()(m) {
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
			return infraResult(zero, "", "", e, false)
		}
		marker := "agentos-axioms-" + hex.EncodeToString(nonce[:])
		text := axiomAudit(req.Text, marker, axiomQueryName(req.Decl))
		if e = os.WriteFile(axiomFile, []byte(text), 0600); e != nil {
			return infraResult(zero, "", "", e, false)
		}
		axiomFile, e = filepath.EvalSymlinks(axiomFile)
		if e != nil {
			return infraResult(zero, "", "", e, false)
		}
		axiomStart := time.Now()
		ao, axiomStderr, ac, runErr := checker(ctx, work, axiomFile)
		zero.AxiomCheckMS = time.Since(axiomStart).Milliseconds()
		if runErr != nil || ac != 0 {
			return infraResult(zero, axiomStderr, ao, runErr, ac == 124 || ac == 137)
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
			return infraResult(zero, axiomStderr, ao, fmt.Errorf("axiom verification output missing markers"), false)
		}
		zero.axioms = axiomDependencies(marked, req.Decl)
		axioms, report := axiomReport(marked, req.Decl)
		if axioms == nil {
			accepted = false
			outcome = "axioms"
			region.WriteString("axiom verification failed: " + strings.TrimSpace(ao) + "\n")
		}
		for _, m := range append(parseLeanMessages(ao), parseLeanMessages(axiomStderr)...) {
			if m.Severity == "error" {
				accepted = false
			}
		}
		if accepted {
			zero.Axioms = axioms
			zero.Command = leanCommand(axiomFile)
			zero.Exit = &ac
			zero.Stdout = report
			zero.LeanToolchain = toolchain
			zero.BaseSHA = baseSHA
		}
	}
	if suggestions := output + stderr; accepted && strings.Contains(req.Text[a:], "exact?") && strings.Contains(suggestions, "Try this:") {
		// Lean may print an unlabelled suggestion instead of a diagnostic.
		// Preserve only a simple exact application; complex terms stay opaque.
		if suggestion := singleLemmaSuggestion.FindString(suggestions); suggestion != "" {
			region.WriteString("Try this:\n" + suggestion + "\n")
		}
	}
	if hasSorry {
		outcome = "incomplete"
	} else if accepted {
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
	res.Goals = trimDiagnostic(goals.String())
	res.Outcome = outcome
	res.ErrorCount = errors
	return res
}
func trimDiagnostic(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 6144 {
		s = s[:6144] + "\n[diagnostics truncated]"
	}
	return s
}

func axiomAudit(text, marker string, decls ...string) string {
	text += "\n#eval IO.println " + strconv.Quote(marker+"-begin") + "\n"
	for _, decl := range decls {
		text += "set_option pp.privateNames true in\nset_option pp.fullNames true in #print axioms " + decl + "\n"
	}
	return text + "#eval IO.println " + strconv.Quote(marker+"-end") + "\n"
}

func canonicalAxiomName(name string) string {
	return strings.TrimPrefix(strings.TrimSpace(name), "_root_.")
}

var privateDeclName = regexp.MustCompile(`\A_private\.(?:(?:«[^»]+»|[^.«]+)\.)*?[0-9]+\.(.+)\z`)

func axiomQueryName(decl string) string {
	// The original module's private name is rebuilt under _stdin by Lean.
	if parts := privateDeclName.FindStringSubmatch(decl); parts != nil {
		return parts[1]
	}
	return decl
}

func axiomNamePattern(decl, namespacePrefix string) string {
	if name := axiomQueryName(decl); name != decl {
		return `(?:_private\._stdin\.[0-9]+\.)?` + regexp.QuoteMeta(name)
	}
	return namespacePrefix + regexp.QuoteMeta(decl)
}

func axiomsClean(out, decl string) bool {
	return cleanAxiomDependencies(axiomDependencies(out, decl))
}

func axiomDependencies(out, decl string) []string {
	// Lean prints one result for the server-appended command. Select the last
	// result for the requested declaration so earlier proof output cannot stand
	// in for that command's result.
	// Lean prints the resolved full name, so a short decl may arrive with its namespace in front.
	pattern := regexp.MustCompile(`(?s)'` + axiomNamePattern(decl, `(?:[^'\s]*\.)?`) + `' (does not depend on any axioms|depends on axioms:\s*\[([^]]*)\])`)
	matches := pattern.FindAllStringSubmatch(out, -1)
	if len(matches) == 0 {
		return nil
	}
	m := matches[len(matches)-1]
	if m[1] == "does not depend on any axioms" {
		return []string{}
	}
	names := strings.Split(m[2], ",")
	for i := range names {
		names[i] = canonicalAxiomName(names[i])
	}
	return names
}

func cleanAxiomDependencies(names []string) bool {
	if names == nil {
		return false
	}
	for _, v := range names {
		if !standardAxiom(v) {
			return false
		}
	}
	return true
}

// axiomReport uses the proof-store sweep's line format and uniqueness rule.
func axiomReport(out, decl string) ([]string, string) {
	// Lean prints the resolved name, including a namespace for short names and
	// a generated prefix for private declarations.
	prefix := `(?:[\pL\pN_']+\.)*`
	if strings.Contains(decl, ".") {
		prefix = `(?:_private\.[\pL\pN_.']+\.\d+\.)?`
	}
	pattern := regexp.MustCompile(`(?m)^'` + axiomNamePattern(decl, prefix) + `' (does not depend on any axioms|depends on axioms:\s*\[([^]]*)\])[ \t]*$`)
	matches := pattern.FindAllStringSubmatch(out, 2)
	if len(matches) != 1 || len(matches[0][0])+1 > checkerTailLimit {
		return nil, ""
	}
	m := matches[0]
	report := m[0] + "\n"
	list := []string{}
	if m[1] == "does not depend on any axioms" {
		return list, report
	}
	for _, v := range strings.Split(m[2], ",") {
		v = canonicalAxiomName(v)
		if !standardAxiom(v) {
			return nil, ""
		}
		list = append(list, v)
	}
	return list, report
}

func leanBaseRevision(base string) (string, error) {
	// Prepared projects can carry their pinned revision without a Git checkout.
	raw, err := os.ReadFile(filepath.Join(base, "BASE_SHA"))
	if os.IsNotExist(err) {
		raw, err = exec.Command("git", "-C", base, "rev-parse", "--verify", "HEAD").Output()
	}
	if err != nil {
		return "", fmt.Errorf("read Lean base revision: %w", err)
	}
	if fields := strings.Fields(string(raw)); len(fields) > 0 {
		return fields[0], nil
	}
	return "", fmt.Errorf("empty Lean base revision")
}

func (n *leanNode) loadProvenance(base string) error {
	revision, err := leanBaseRevision(base)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp(n.work, "toolchain-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	stdout, stderr, code, err := n.run(context.Background(), work, "")
	if err != nil {
		return fmt.Errorf("read Lean toolchain version: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("read Lean toolchain version: exit %d: %s", code, trimDiagnostic(stdout+stderr))
	}
	for line := range strings.SplitSeq(stdout, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "Lean (version ") {
			n.baseSHA, n.toolchain = revision, line
			return nil
		}
	}
	return fmt.Errorf("missing Lean toolchain version in stdout")
}
func serveNode(base, env, listen, work, logPath, secretFile string, slots int, cacheMaxBytes int64, metricsAddr string, warm bool, warmMaxRSSMiB int64) error {
	if warm && (warmMaxRSSMiB < 1 || warmMaxRSSMiB > (1<<63-1)/1024) {
		return fmt.Errorf("warm-max-rss-mib must be a positive RSS limit in MiB")
	}
	if slots < 1 {
		return fmt.Errorf("slots must be positive")
	}
	if cacheMaxBytes < 0 {
		return fmt.Errorf("cache-max-bytes must be nonnegative")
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
	m := initMetrics()
	node := &leanNode{work: work, run: run, slots: make(chan struct{}, slots), active: make(chan struct{}, slots*2), secret: secret, inflight: map[string]chan struct{}{}, metrics: m}
	if e := node.loadProvenance(base); e != nil {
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
	node.logPath = logPath
	if warm {
		node.warm, e = makeWarmLeanSlots(base, env, work, slots, warmMaxRSSMiB*1024)
		if e != nil {
			return e
		}
	}
	if err := node.cache.init(filepath.Join(work, "cache"), cacheMaxBytes); err != nil {
		return fmt.Errorf("initialize node cache: %w", err)
	}
	m.collect = func() { m.process(); m.set("agentos_slots_busy", float64(len(node.slots))) }
	closeMetrics, err := startMetrics(metricsAddr, m)
	if err != nil {
		return err
	}
	defer closeMetrics()
	return http.ListenAndServe(listen, node)
}
