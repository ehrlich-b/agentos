package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"
)

type sudoSpec struct {
	Approver string          `json:"approver"`
	Timeout  string          `json:"timeout,omitempty"`
	Policy   shellPolicySpec `json:"policy"`
}

func (s sudoSpec) waitLimit() (time.Duration, error) {
	if s.Timeout == "" {
		return 30 * time.Second, nil
	}
	return time.ParseDuration(s.Timeout)
}

func (s sudoSpec) validate() error {
	if strings.TrimSpace(s.Approver) == "" || s.Approver != strings.TrimSpace(s.Approver) {
		return fmt.Errorf("sudo.approver requires a name without leading or trailing whitespace")
	}
	if wait, err := s.waitLimit(); err != nil || wait <= 0 {
		return fmt.Errorf("sudo.timeout must be a positive duration")
	}
	if err := s.Policy.validate(); err != nil {
		return fmt.Errorf("sudo.policy: %w", err)
	}
	return nil
}

type sudoSession struct {
	spec           *sudoSpec
	out, task      string
	attempt        int
	redact         func(string) string
	budgetDeadline time.Time
}

const sudoRequestsDir = "sudo-requests"

var sudoRequestID = regexp.MustCompile(`^[0-9a-f]{32}$`)

type sudoRequest struct {
	ID        string    `json:"id"`
	Task      string    `json:"task"`
	Attempt   int       `json:"attempt"`
	Computer  string    `json:"computer"`
	CWD       string    `json:"cwd"`
	Command   string    `json:"command"`
	Approver  string    `json:"approver"`
	Requested time.Time `json:"requested_at"`
	Deadline  time.Time `json:"deadline"`
}

type sudoAnswer struct {
	Answer string    `json:"answer"`
	By     string    `json:"by,omitempty"`
	At     time.Time `json:"answered_at"`
}

type sudoReport struct {
	sudoRequest
	Answer string `json:"answer"`
	By     string `json:"by,omitempty"`
	WaitMS int64  `json:"wait_ms"`
}

func publishSudoRecord(file string, answer sudoAnswer) error {
	raw, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	return writeAtomicUsing(file, append(raw, '\n'), 0600, os.Link)
}

func sudoExpiredError(file string) error {
	return fmt.Errorf("sudo request %s timed out", strings.TrimSuffix(filepath.Base(file), ".json"))
}

func writeSudoJSON(file string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeAtomic(file, append(raw, '\n'))
}

func readSudoAnswer(file string) (sudoAnswer, error) {
	return readSudoRecord(file + ".answer")
}

func readSudoRecord(file string) (sudoAnswer, error) {
	var answer sudoAnswer
	raw, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return answer, nil
	}
	if err != nil {
		return answer, err
	}
	err = strictJSON(raw, &answer)
	return answer, err
}

func readSudoRequest(file string) (sudoRequest, error) {
	var req sudoRequest
	raw, err := os.ReadFile(file)
	if err != nil {
		return req, err
	}
	err = strictJSON(raw, &req)
	return req, err
}

func sudoAnswerCommand(action string, args []string, out io.Writer) error {
	f := flag.NewFlagSet(action, flag.ContinueOnError)
	by := f.String("by", "", "name of the run's approver")
	if len(args) < 2 || !sudoRequestID.MatchString(args[1]) {
		return fmt.Errorf("%s requires RUN_DIR REQUEST_ID --by NAME", action)
	}
	if err := f.Parse(args[2:]); err != nil {
		return err
	}
	if f.NArg() != 0 || strings.TrimSpace(*by) == "" {
		return fmt.Errorf("%s requires RUN_DIR REQUEST_ID --by NAME", action)
	}
	file := filepath.Join(args[0], sudoRequestsDir, args[1]+".json")
	req, err := readSudoRequest(file)
	if err != nil {
		return fmt.Errorf("read sudo request: %w", err)
	}
	if *by != req.Approver {
		return fmt.Errorf("sudo request %s names %q as approver", req.ID, req.Approver)
	}
	status := "approved"
	if action == "deny" {
		status = "denied"
	}
	answer, err := submitSudoDecision(file, req, status, *by, publishSudoRecord)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%s sudo request %s\n", answer.Answer, req.ID)
	return nil
}

func submitSudoDecision(file string, req sudoRequest, status, by string, publish func(string, sudoAnswer) error) (sudoAnswer, error) {
	lock, err := os.Open(file)
	if err != nil {
		return sudoAnswer{}, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return sudoAnswer{}, err
	}

	answer, err := readSudoAnswer(file)
	if err != nil {
		return sudoAnswer{}, err
	}
	if answer.Answer != "" {
		return sudoAnswer{}, sudoAnswerConflict(file, answer)
	}
	now := time.Now()
	if !now.Before(req.Deadline) {
		return sudoAnswer{}, sudoExpiredError(file)
	}
	// This is a proposal only. A writer paused across the deadline can
	// publish it, but only the waiter can commit a decision.
	err = publish(file+".decision", sudoAnswer{Answer: status, By: by})
	submitted := err == nil
	if !submitted && !errors.Is(err, os.ErrExist) {
		return sudoAnswer{}, err
	}
	answer, err = awaitSudoSettlement(file, req.Deadline)
	if err != nil {
		return sudoAnswer{}, err
	}
	if answer.Answer == "timed_out" || !submitted {
		return sudoAnswer{}, sudoAnswerConflict(file, answer)
	}
	return answer, nil
}

func sudoAnswerConflict(file string, answer sudoAnswer) error {
	if answer.Answer == "timed_out" {
		return sudoExpiredError(file)
	}
	id := strings.TrimSuffix(filepath.Base(file), ".json")
	return fmt.Errorf("sudo request %s already answered (%s)", id, answer.Answer)
}

// A submitted decision may already have been accepted by the waiter. Wait for
// its recorded result even across the deadline, unless the waiter has exited.
func awaitSudoSettlement(file string, deadline time.Time) (sudoAnswer, error) {
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for {
		answer, err := readSudoSettlement(file, deadline)
		if err != nil || answer.Answer != "" {
			return answer, err
		}
		<-poll.C
	}
}

// Only infer a timeout after the waiter exits. A live waiter may have made
// a decision before the deadline and still be persisting the answer.
func readSudoSettlement(file string, deadline time.Time) (sudoAnswer, error) {
	answer, err := readSudoAnswer(file)
	if err != nil || answer.Answer != "" || time.Now().Before(deadline) {
		return answer, err
	}
	active, err := sudoWaiterActive(file)
	if err != nil || active {
		return sudoAnswer{}, err
	}
	// The waiter may have written its answer before exiting.
	answer, err = readSudoAnswer(file)
	if err != nil || answer.Answer != "" {
		return answer, err
	}
	return sudoAnswer{Answer: "timed_out", At: deadline}, nil
}

func sudoWaiterActive(file string) (bool, error) {
	lock, err := os.Open(file + ".wait")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer lock.Close()
	err = syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}

func readSudoReports(out string) ([]sudoReport, error) {
	dir := filepath.Join(out, sudoRequestsDir)
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var reports []sudoReport
	for _, entry := range files {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !sudoRequestID.MatchString(id) {
			continue
		}
		file := filepath.Join(dir, entry.Name())
		req, err := readSudoRequest(file)
		if err != nil {
			return nil, err
		}
		answer, err := readSudoSettlement(file, req.Deadline)
		if err != nil {
			return nil, err
		}
		if answer.Answer == "" {
			answer = sudoAnswer{Answer: "pending", At: now}
		}
		reports = append(reports, sudoReport{
			sudoRequest: req, Answer: answer.Answer, By: answer.By,
			WaitMS: max(0, answer.At.Sub(req.Requested).Milliseconds()),
		})
	}
	slices.SortStableFunc(reports, func(a, b sudoReport) int { return a.Requested.Compare(b.Requested) })
	return reports, nil
}

func (s *Shell) runSudo(ctx context.Context, inputText string, stmt *syntax.Stmt, call *syntax.CallExpr, dir string, in io.Reader, out, errout io.Writer) error {
	refuse := func(message string) *shellRefusal {
		return policyRefusal("sudo-form", 2, "sudo: unsupported "+message)
	}
	if stmt.Negated || len(stmt.Redirs) != 0 || len(call.Assigns) != 0 {
		return refuse("invocation (use a standalone sudo COMMAND)")
	}
	if !utf8.ValidString(inputText) || strings.ContainsRune(inputText, 0) {
		return refuse("command text (expected UTF-8 without NUL bytes)")
	}
	args := call.Args[1:]
	for _, arg := range args {
		if analyzeShellWord(arg).taint != 0 {
			return refuse("argument expansion")
		}
	}
	if len(args) > 0 {
		first := analyzeShellWord(args[0]).literal
		switch {
		case first == "--":
			args = args[1:]
		case strings.HasPrefix(first, "-"):
			return refuse(fmt.Sprintf("option %q", first))
		}
	}
	if len(args) == 0 {
		return refuse("invocation (expected a command)")
	}
	start, end := args[0].Pos().Offset(), args[len(args)-1].End().Offset()
	command := inputText[start:end]
	tree, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil || len(tree.Stmts) != 1 {
		return refuse("command (expected a simple command)")
	}
	target, ok := tree.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(target.Assigns) != 0 || len(target.Args) != len(args) {
		return refuse("command (expected a simple command)")
	}
	if pathName := analyzeShellWord(target.Args[0]).literal; oneOf(pathName, "sudo", "/bin/sudo", "/usr/bin/sudo") {
		return refuse("nested sudo")
	}
	if s.sudo == nil {
		return policyRefusal("sudo-approver", 1, "sudo: unsupported without a run-spec approver")
	}
	answer, err := s.sudo.wait(ctx, dir, command)
	if err != nil {
		return fmt.Errorf("sudo: %w", err)
	}
	switch answer.Answer {
	case "approved":
	case "denied":
		return policyRefusal("sudo-denied", 1, "sudo: request was denied")
	case "timed_out":
		return policyRefusal("sudo-timeout", 1, "sudo: request timed out")
	default:
		return fmt.Errorf("sudo: invalid recorded answer %q", answer.Answer)
	}
	if ctx.Err() != nil || !s.sudo.budgetDeadline.IsZero() && !time.Now().Before(s.sudo.budgetDeadline) {
		return policyRefusal("sudo-timeout", 1, "sudo: request timed out")
	}
	if !s.sudo.budgetDeadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, s.sudo.budgetDeadline)
		defer cancel()
	}
	ctx = context.WithValue(ctx, sudoRulesKey{}, s.sudo.spec.Policy.Rules)
	return s.run(ctx, command, dir, in, out, errout, false)
}

func (s *sudoSession) wait(ctx context.Context, dir, command string) (sudoAnswer, error) {
	started := time.Now()
	limit, _ := s.spec.waitLimit()
	deadline := started.Add(limit)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if d, ok := laneWatchdogDeadline(ctx); ok && d.Before(deadline) {
		deadline = d
	}
	if d := s.budgetDeadline; !d.IsZero() && d.Before(deadline) {
		deadline = d
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	folder := filepath.Join(s.out, sudoRequestsDir)
	if err := os.MkdirAll(folder, 0700); err != nil {
		return sudoAnswer{}, err
	}
	var random [16]byte
	rand.Read(random[:])
	id := fmt.Sprintf("%x", random)
	file := filepath.Join(folder, id+".json")
	req := sudoRequest{
		ID: id, Task: s.task, Attempt: s.attempt, Computer: virtualHostname,
		CWD: dir, Command: command, Approver: s.spec.Approver,
		Requested: started.UTC(), Deadline: deadline.UTC(),
	}
	// Mask model-controlled text in the record. Execution uses the in-memory command.
	if s.redact != nil {
		req.Command = s.redact(req.Command)
		req.CWD = s.redact(req.CWD)
	}
	// The waiter owns settlement. Its separate lock lets approvers detect
	// an abandoned request and never contends with the decision writer.
	lock, err := os.OpenFile(file+".wait", os.O_CREATE|os.O_EXCL|os.O_RDONLY, 0600)
	if err != nil {
		return sudoAnswer{}, err
	}
	defer os.Remove(lock.Name())
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return sudoAnswer{}, err
	}
	if err := writeSudoJSON(file, req); err != nil {
		return sudoAnswer{}, err
	}
	return waitForSudoDecision(ctx, file, deadline)
}

func waitForSudoDecision(ctx context.Context, file string, deadline time.Time) (sudoAnswer, error) {
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for {
		answer, err := readSudoAnswer(file)
		if err != nil || answer.Answer != "" {
			return answer, err
		}
		decision, err := readSudoRecord(file + ".decision")
		if err != nil {
			return sudoAnswer{}, err
		}
		cancelled := ctx.Err() != nil
		now := time.Now()
		switch {
		case cancelled || !now.Before(deadline):
			answer = sudoAnswer{Answer: "timed_out", At: deadline.UTC()}
			if now.Before(deadline) {
				answer.At = now.UTC()
			}
		case decision.Answer != "":
			// The decision was visible before this clock sample. Only this
			// waiter settles the request, so a pause before persisting the
			// answer cannot change which outcome was decided here.
			answer = decision
			answer.At = now.UTC()
		default:
			select {
			case <-poll.C:
			case <-ctx.Done():
			}
			continue
		}
		err = publishSudoRecord(file+".answer", answer)
		if errors.Is(err, os.ErrExist) {
			return readSudoAnswer(file)
		}
		return answer, err
	}
}
