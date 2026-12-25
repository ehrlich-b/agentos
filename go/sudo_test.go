package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type sudoTestResult struct {
	stdout, stderr string
	err            error
}

func sudoTestShell(t *testing.T) (*Shell, string) {
	t.Helper()
	out := t.TempDir()
	if err := os.WriteFile(filepath.Join(out, "journal.jsonl"), []byte(`{"event":"run_start","run":"sudo-test","task_count":1}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sh := shellFixture(map[string]string{"base": "unchanged\n"}, "computer")
	return sh, out
}

func sudoTestSpec() *sudoSpec {
	return &sudoSpec{Approver: "Casey Example", Timeout: "8s", Policy: shellPolicySpec{
		Version: 1, Rules: []shellRule{
			{ID: "no-base", Commands: []string{"touch"}, When: "argument_prefix", Prefixes: []string{"base"}, Message: "base is reserved"},
		},
	}}
}

func startSudoTest(t *testing.T, ctx context.Context, sh *Shell, command string) <-chan sudoTestResult {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	results := make(chan sudoTestResult, 1)
	go func() {
		stdout, stderr, err := sh.Run(ctx, command)
		results <- sudoTestResult{stdout, stderr, err}
	}()
	return results
}

func pendingSudoTest(t *testing.T, out string, stopped <-chan sudoTestResult) sudoReport {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		reports, err := readSudoReports(out)
		if err != nil {
			t.Fatal(err)
		}
		for _, req := range reports {
			if req.Answer == "pending" {
				return req
			}
		}
		select {
		case got := <-stopped:
			t.Fatalf("sudo returned before a request appeared: %+v", got)
		case <-time.After(5 * time.Millisecond):
		}
	}
	t.Fatal("sudo request did not appear")
	return sudoReport{}
}

func finishSudoTest(t *testing.T, results <-chan sudoTestResult) sudoTestResult {
	t.Helper()
	select {
	case got := <-results:
		return got
	case <-time.After(10 * time.Second):
		t.Fatal("sudo did not return")
		return sudoTestResult{}
	}
}

func reportSudoTest(t *testing.T, out string) []sudoReport {
	t.Helper()
	var output bytes.Buffer
	if err := reportCommand([]string{out, "--json"}, &output); err != nil {
		t.Fatal(err)
	}
	var report runReport
	if err := json.Unmarshal(output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	return report.SudoRequests
}

func TestSudoApproval(t *testing.T) {
	sh, out := sudoTestShell(t)
	sh.sudo = &sudoSession{spec: sudoTestSpec(), out: out, task: "approval", attempt: 2}
	sh.cwd = "/work/computer"
	const command = `bash  -c 'printf "run\n" >> counter; printf "hello world\n"; printf "diagnostic\n" >&2; exit 7'`
	results := startSudoTest(t, t.Context(), sh, "  sudo --  "+command)
	pending := pendingSudoTest(t, out, results)
	if pending.Command != command || pending.Task != "approval" || pending.Attempt != 2 ||
		pending.Computer != "agentos" || pending.CWD != "/work/computer" || pending.Approver != "Casey Example" {
		t.Fatalf("incorrect pending request: %+v", pending)
	}
	if listed := reportSudoTest(t, out); len(listed) != 1 || listed[0].ID != pending.ID || listed[0].Answer != "pending" {
		t.Fatalf("pending report: %+v", listed)
	}
	select {
	case got := <-results:
		t.Fatalf("command returned before approval: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	if delta := sh.fs.Delta(); len(delta) != 0 {
		t.Fatalf("command ran before approval: %v", delta)
	}
	if err := sudoAnswerCommand("approve", []string{out, pending.ID, "--by", "Someone Else"}, io.Discard); err == nil {
		t.Fatal("accepted a different approver name")
	}
	answer := []string{out, pending.ID, "--by", "Casey Example"}
	if err := sudoAnswerCommand("approve", answer, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := finishSudoTest(t, results)
	if got.stdout != "hello world\n" || got.stderr != "diagnostic\n" || shellExitStatus(got.err) != 7 {
		t.Fatalf("incorrect command result: %+v", got)
	}
	if err := sudoAnswerCommand("deny", answer, io.Discard); err == nil || !strings.Contains(err.Error(), "already answered") {
		t.Fatalf("second answer: %v", err)
	}
	if counter, ok := sh.fs.Read("/work/computer/counter"); !ok || counter != "run\n" {
		t.Fatalf("command did not run exactly once: %q, exists=%t", counter, ok)
	}
	listed := reportSudoTest(t, out)
	if len(listed) != 1 || listed[0].Answer != "approved" || listed[0].By != "Casey Example" || listed[0].WaitMS < 45 {
		t.Fatalf("approval report: %+v", listed)
	}
	t.Logf("pending effect absent, approval ran once, stdout=%q stderr=%q exit=%d wait_ms=%d; second answer refused",
		got.stdout, got.stderr, shellExitStatus(got.err), listed[0].WaitMS)

	deniedByPolicy := startSudoTest(t, t.Context(), sh, `sudo bash -c 'touch base-denied'`)
	pending = pendingSudoTest(t, out, deniedByPolicy)
	if err := sudoAnswerCommand("approve", []string{out, pending.ID, "--by", "Casey Example"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	got = finishSudoTest(t, deniedByPolicy)
	if got.stdout != "" || !strings.Contains(got.stderr, "policy [no-base]") || shellExitStatus(got.err) != 2 ||
		sh.fs.Exists("/work/computer/base-denied") {
		t.Fatalf("sudo policy did not apply to the approved command: %+v", got)
	}
	if _, stderr, err := sh.Run(t.Context(), "touch base-ordinary"); err != nil || stderr != "" {
		t.Fatalf("ordinary command used sudo policy: stderr=%q error=%v", stderr, err)
	}

	t.Run("run spec and bash tool", testSudoRunSpec)
}

func testSudoRunSpec(t *testing.T) {
	fixture := specTestOptions(t, 1)
	spec := fixture.specRun.spec
	spec.Sudo = sudoTestSpec()
	spec.World.Access = "overlay"
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	specFile := filepath.Join(t.TempDir(), "run.json")
	if err := os.WriteFile(specFile, raw, 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadRunSpec(specFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"sudo.approver=", "sudo.timeout=0s", "sudo.policy.version=9", "sudo.policy.rules=null"} {
		if _, err := loadRunSpec(specFile, []string{invalid}); err == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
	o := loaded.options()
	o.out, o.specRun = fixture.out, &specRun{spec: loaded}
	rules := []fakeRule{
		{Turn: 1, Tool: "bash", Arguments: json.RawMessage(`{"command":"sudo bash -c 'echo ok >> counter; exit 7'"}`)},
		{Turn: 2, Tool: "bash", Arguments: json.RawMessage(`{"command":"cat counter"}`)},
		{LastToolContains: "ok", Tool: "submit", Arguments: json.RawMessage(`{"answer":{"summary":"ok"}}`)},
	}
	api := newFakeAPI(rules, fakeChaos{})
	o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveBackendFake(api, w, r)
	})}}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	stopped := make(chan sudoTestResult, 1)
	go func() { stopped <- sudoTestResult{err: runCommand(ctx, o)} }()
	pending := pendingSudoTest(t, o.out, stopped)
	if err := sudoAnswerCommand("approve", []string{o.out, pending.ID, "--by", "Casey Example"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := finishSudoTest(t, stopped); got.err != nil {
		t.Fatal(got.err)
	}
	report, err := readReport(o.out)
	if err != nil || report.Accepted != 1 || len(report.SudoRequests) != 1 || report.SudoRequests[0].Task != "read-1" {
		t.Fatalf("run result: %+v, %v", report, err)
	}
	journal, err := os.ReadFile(filepath.Join(o.out, "journal.jsonl"))
	if err != nil || !strings.Contains(string(journal), `"exit_status":7`) {
		t.Fatalf("run did not record the command's exit status: %v", err)
	}
}

func TestSudoRequestRedactsBackendKey(t *testing.T) {
	const key = "fixture-sudo-api-key"
	for _, tc := range []struct {
		action, answer, result string
	}{
		{"deny", "denied", "request was denied"},
		{"approve", "approved", key},
	} {
		t.Run(tc.action, func(t *testing.T) {
			o := specTestOptions(t, 1)
			spec := &o.specRun.spec
			spec.Sudo = sudoTestSpec()
			spec.World.Access = "overlay"
			keyFile := filepath.Join(t.TempDir(), "key")
			if err := os.WriteFile(keyFile, []byte(key+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			spec.Backends[0].Auth = authSpec{Type: "key_file", Path: keyFile}
			bash := func(command string) json.RawMessage {
				raw, _ := json.Marshal(map[string]string{"command": command})
				return raw
			}
			api := newFakeAPI([]fakeRule{
				{Turn: 1, Tool: "bash", Arguments: bash("mkdir " + key + " && cd " + key)},
				{Turn: 2, Tool: "bash", Arguments: bash("sudo printf '%s' " + key)},
				{Turn: 3, LastToolContains: tc.result, Tool: "submit", Arguments: json.RawMessage(`{"answer":{"summary":"ok"}}`)},
			}, fakeChaos{})
			o.modelHTTP = &http.Client{Transport: testTransport{api}}
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			stopped := make(chan sudoTestResult, 1)
			go func() { stopped <- sudoTestResult{err: runCommand(ctx, o)} }()
			pending := pendingSudoTest(t, o.out, stopped)
			checkRedaction := func(label string, raw []byte) {
				t.Helper()
				if bytes.Contains(raw, []byte(key)) || !bytes.Contains(raw, []byte("[redacted]")) {
					t.Errorf("%s did not mask the backend key", label)
				}
			}
			checkReport := func(answer string) {
				t.Helper()
				var output bytes.Buffer
				if err := reportCommand([]string{o.out, "--json"}, &output); err != nil {
					t.Fatal(err)
				}
				checkRedaction(answer+" JSON report", output.Bytes())
				var report runReport
				if err := json.Unmarshal(output.Bytes(), &report); err != nil {
					t.Fatal(err)
				}
				if len(report.SudoRequests) != 1 || report.SudoRequests[0].Answer != answer {
					t.Errorf("expected one %s request", answer)
				}
				output.Reset()
				if err := reportCommand([]string{o.out}, &output); err != nil {
					t.Fatal(err)
				}
				checkRedaction(answer+" text report", output.Bytes())
			}
			request, err := os.ReadFile(filepath.Join(o.out, sudoRequestsDir, pending.ID+".json"))
			if err != nil {
				t.Fatal(err)
			}
			checkRedaction("pending request file", request)
			if pending.Command != "printf '%s' [redacted]" || !strings.HasSuffix(pending.CWD, "/[redacted]") {
				t.Error("pending request did not mask both the command and working directory")
			}
			checkReport("pending")
			if err := sudoAnswerCommand(tc.action, []string{o.out, pending.ID, "--by", spec.Sudo.Approver}, io.Discard); err != nil {
				t.Fatal(err)
			}
			if got := finishSudoTest(t, stopped); got.err != nil {
				t.Fatal(got.err)
			}
			checkReport(tc.answer)
			report, err := readReport(o.out)
			if err != nil || report.Accepted != 1 {
				t.Fatalf("expected the model to receive the %s command result: %v", tc.answer, err)
			}
			file, err := os.Open(filepath.Join(o.out, "transcripts", "read-1", "1.jsonl.gz"))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			transcript, err := gzip.NewReader(file)
			if err != nil {
				t.Fatal(err)
			}
			defer transcript.Close()
			raw, err := io.ReadAll(transcript)
			if err != nil {
				t.Fatal(err)
			}
			checkRedaction("transcript", raw)
		})
	}
}

func TestSudoDenyTimeout(t *testing.T) {
	sh, out := sudoTestShell(t)
	sh.sudo = &sudoSession{spec: sudoTestSpec(), out: out, task: "deny-timeout", attempt: 1}
	if _, stderr, err := sh.Run(t.Context(), "touch prior"); err != nil {
		t.Fatalf("setup: %v %s", err, stderr)
	}
	before, clock := sh.fs.Delta(), sh.fs.clock
	for _, tc := range []struct {
		answer, message, by string
		budget              bool
	}{
		{"denied", "request was denied", "Casey Example", false},
		{"timed_out", "request timed out", "", false},
		{"timed_out", "request timed out", "", true},
	} {
		t.Run(fmt.Sprintf("%s/budget=%t", tc.answer, tc.budget), func(t *testing.T) {
			if tc.budget {
				sh.sudo.spec.Timeout = "4s"
				sh.sudo.budgetDeadline = time.Now().Add(150 * time.Millisecond)
			} else if tc.answer == "timed_out" {
				sh.sudo.spec.Timeout = "150ms"
			}
			results := startSudoTest(t, t.Context(), sh, "sudo rm prior")
			if tc.answer == "denied" {
				pending := pendingSudoTest(t, out, results)
				if err := sudoAnswerCommand("deny", []string{out, pending.ID, "--by", tc.by}, io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			got := finishSudoTest(t, results)
			if got.stdout != "" || !strings.Contains(got.stderr, tc.message) || shellExitStatus(got.err) != 1 {
				t.Fatalf("incorrect result for %s: %+v", tc.answer, got)
			}
			if after := sh.fs.Delta(); !reflect.DeepEqual(before, after) || clock != sh.fs.clock {
				t.Fatalf("world changed: before=%v after=%v", before, after)
			}
		})
	}
	all := reportSudoTest(t, out)
	if len(all) != 3 || all[0].Answer != "denied" || all[0].By != "Casey Example" ||
		all[1].Answer != "timed_out" || all[2].Answer != "timed_out" || all[1].By != "" ||
		all[1].WaitMS < 140 || all[2].WaitMS > 150 {
		t.Fatalf("incorrect denial/timeout reports: %+v", all)
	}
	for _, req := range all[1:] {
		if err := sudoAnswerCommand("approve", []string{out, req.ID, "--by", "Casey Example"}, io.Discard); err == nil {
			t.Fatalf("expired request %s accepted a late approval", req.ID)
		}
	}
	var human bytes.Buffer
	if err := reportCommand([]string{out}, &human); err != nil ||
		!strings.Contains(human.String(), `by "Casey Example"`) || strings.Count(human.String(), "timed_out") != 2 {
		t.Fatalf("human report: %v\n%s", err, human.String())
	}
	t.Logf("denial and both timeout limits exited 1 without world changes; report:\n%s", human.String())
}

func TestSudoExpiryUnderContention(t *testing.T) {
	const command = `sudo bash -c 'echo run >> counter'`
	checkTimeout := func(t *testing.T, sh *Shell, got sudoTestResult) {
		t.Helper()
		if got.stdout != "" || !strings.Contains(got.stderr, "sudo-timeout") || shellExitStatus(got.err) != 1 {
			t.Fatalf("expected timeout refusal: %+v", got)
		}
		if sh.fs.Exists("/work/computer/counter") {
			t.Fatal("expired command executed")
		}
	}
	checkReport := func(t *testing.T, out, want, by string) sudoReport {
		t.Helper()
		reports := reportSudoTest(t, out)
		if len(reports) != 1 || reports[0].Answer != want || reports[0].By != by {
			t.Fatalf("expected report %q by %q: %+v", want, by, reports)
		}
		return reports[0]
	}
	t.Run("held past deadline", func(t *testing.T) {
		sh, out := sudoTestShell(t)
		sh.sudo = &sudoSession{spec: sudoTestSpec(), out: out}
		sh.sudo.spec.Timeout = "1s"
		results := startSudoTest(t, t.Context(), sh, command)
		pending := pendingSudoTest(t, out, results)
		file := filepath.Join(out, sudoRequestsDir, pending.ID+".json")
		// An independent open file description contends with the waiter's flock.
		lock, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			lock.Close()
			t.Fatal(err)
		}
		released := make(chan struct{})
		release := sync.OnceFunc(func() {
			close(released)
			lock.Close()
		})
		timer := time.AfterFunc(time.Until(pending.Deadline.Add(time.Second)), release)
		defer timer.Stop()
		defer release()
		if answer, err := readSudoAnswer(file); err != nil || answer.Answer != "" || !time.Now().Before(pending.Deadline) {
			t.Fatalf("expected unanswered request locked before its deadline: %+v, %v", answer, err)
		}
		got := finishSudoTest(t, results)
		checkTimeout(t, sh, got)
		select {
		case <-released:
			t.Fatal("waiter reported timeout only after the answer lock was released")
		default:
		}
		release()
		args := []string{out, pending.ID, "--by", pending.Approver}
		if err := sudoAnswerCommand("approve", args, io.Discard); err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected late approval to be refused: %v", err)
		}
		checkReport(t, out, "timed_out", "")
	})
	t.Run("paused approval writer", func(t *testing.T) {
		_, out := sudoTestShell(t)
		folder := filepath.Join(out, sudoRequestsDir)
		if err := os.Mkdir(folder, 0700); err != nil {
			t.Fatal(err)
		}
		id := strings.Repeat("a", 32)
		file := filepath.Join(folder, id+".json")
		started := time.Now()
		req := sudoRequest{
			ID: id, Approver: sudoTestSpec().Approver,
			Requested: started.UTC(), Deadline: started.Add(time.Second).UTC(),
		}
		lock, err := os.Create(file + ".wait")
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		if err := writeSudoJSON(file, req); err != nil {
			t.Fatal(err)
		}

		checked := make(chan struct{})
		published := make(chan error, 1)
		writer := make(chan error, 1)
		resume := make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release()
		go func() {
			_, err := submitSudoDecision(file, req, "approved", req.Approver, func(name string, decision sudoAnswer) error {
				close(checked)
				<-resume
				err := publishSudoRecord(name, decision)
				published <- err
				return err
			})
			writer <- err
		}()
		select {
		case <-checked:
		case err := <-writer:
			t.Fatalf("approval writer failed before reaching publication: %v", err)
		case <-time.After(time.Until(req.Deadline)):
			t.Fatal("approval writer did not reach publication before the deadline")
		}
		<-time.After(time.Until(req.Deadline))
		release()
		select {
		case err := <-published:
			if err != nil {
				t.Fatalf("resumed writer failed to publish its decision: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("resumed writer did not publish its decision")
		}
		// Run the waiter only after the delayed writer has published. There
		// must still be no answer, even though no timeout has been recorded.
		if answer, err := readSudoAnswer(file); err != nil || answer.Answer != "" {
			t.Fatalf("late writer published a terminal answer: %+v, %v", answer, err)
		}
		checkReport(t, out, "pending", "")
		answer, err := waitForSudoDecision(t.Context(), file, req.Deadline)
		if err != nil || answer.Answer != "timed_out" || !answer.At.Equal(req.Deadline) {
			t.Fatalf("expected timeout instead of the late approval: %+v, %v", answer, err)
		}
		select {
		case err := <-writer:
			if err == nil || !strings.Contains(err.Error(), "timed out") {
				t.Fatalf("expected approval writer to receive timeout, got %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("resumed approval writer did not finish")
		}
		checkReport(t, out, "timed_out", "")
	})
	t.Run("uncontended expiry", func(t *testing.T) {
		sh, out := sudoTestShell(t)
		sh.sudo = &sudoSession{spec: sudoTestSpec(), out: out}
		sh.sudo.spec.Timeout = "150ms"
		checkTimeout(t, sh, finishSudoTest(t, startSudoTest(t, t.Context(), sh, command)))
		report := checkReport(t, out, "timed_out", "")
		answer, err := readSudoAnswer(filepath.Join(out, sudoRequestsDir, report.ID+".json"))
		if err != nil || answer.Answer != "timed_out" || !answer.At.Equal(report.Deadline) {
			t.Fatalf("expected timeout recorded at the deadline: %+v, %v", answer, err)
		}
	})
	for _, tc := range []struct{ action, status string }{{"approve", "approved"}, {"deny", "denied"}} {
		t.Run("committed "+tc.status, func(t *testing.T) {
			sh, out := sudoTestShell(t)
			sh.sudo = &sudoSession{spec: sudoTestSpec(), out: out}
			results := startSudoTest(t, t.Context(), sh, command)
			pending := pendingSudoTest(t, out, results)
			args := []string{out, pending.ID, "--by", pending.Approver}
			if err := sudoAnswerCommand(tc.action, args, io.Discard); err != nil {
				t.Fatal(err)
			}
			got := finishSudoTest(t, results)
			counter, exists := sh.fs.Read("/work/computer/counter")
			if tc.status == "approved" {
				if got.err != nil || !exists || counter != "run\n" {
					t.Fatalf("expected one approved execution: %+v, counter=%q", got, counter)
				}
			} else if exists || shellExitStatus(got.err) != 1 || !strings.Contains(got.stderr, "sudo-denied") {
				t.Fatalf("expected denial with no execution: %+v, counter=%q", got, counter)
			}
			if err := sudoAnswerCommand(tc.action, args, io.Discard); err == nil || !strings.Contains(err.Error(), "already answered") {
				t.Fatalf("expected committed answer to be preserved: %v", err)
			}
			checkReport(t, out, tc.status, pending.Approver)
		})
	}
	t.Run("parent cancellation", func(t *testing.T) {
		sh, out := sudoTestShell(t)
		sh.sudo = &sudoSession{spec: sudoTestSpec(), out: out}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		results := startSudoTest(t, ctx, sh, command)
		pending := pendingSudoTest(t, out, results)
		cancel()
		checkTimeout(t, sh, finishSudoTest(t, results))
		checkReport(t, out, "timed_out", "")
		answer, err := readSudoAnswer(filepath.Join(out, sudoRequestsDir, pending.ID+".json"))
		if err != nil || answer.Answer != "timed_out" || !answer.At.Before(pending.Deadline) {
			t.Fatalf("expected timeout recorded before the deadline: %+v, %v", answer, err)
		}
	})
}

func TestSudoNoApprover(t *testing.T) {
	sh, out := sudoTestShell(t)
	before := sh.fs.Delta()
	stdout, stderr, err := sh.Run(t.Context(), "sudo touch created")
	var refusal *shellRefusal
	if stdout != "" || !errors.As(err, &refusal) || shellExitStatus(err) != 1 || !strings.Contains(stderr, "sudo-approver") {
		t.Fatalf("expected typed no-approver refusal: stdout=%q stderr=%q error=%v", stdout, stderr, err)
	}
	sh.sudo = &sudoSession{spec: sudoTestSpec(), out: out, task: "invalid", attempt: 1}
	sh.sudo.spec.Timeout = "60ms"
	for _, command := range []string{
		"sudo -u bob id", "sudo -i id", "sudo -s id", "sudo -E id", "sudo --user=bob id",
		"sudo", "sudo --", "sudo touch ignored > redirected", "sudo id | cat", "sudo sudo id",
		`sudo touch "$(touch substituted)"`, "printf '%s\n' item | xargs sudo touch",
	} {
		stdout, stderr, err := sh.Run(t.Context(), command)
		var refusal *shellRefusal
		if stdout != "" || !errors.As(err, &refusal) || shellExitStatus(err) != 2 || !strings.Contains(stderr, "sudo-form") {
			t.Errorf("%q: expected typed unsupported form: stdout=%q stderr=%q error=%v", command, stdout, stderr, err)
		}
	}
	if !reflect.DeepEqual(before, sh.fs.Delta()) {
		t.Fatalf("world changed: %v", sh.fs.Delta())
	}
	if _, err := os.Stat(filepath.Join(out, sudoRequestsDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refusal created request storage: %v", err)
	}
	t.Log("no approver and unsupported forms returned typed refusals with no request or world change")
}
