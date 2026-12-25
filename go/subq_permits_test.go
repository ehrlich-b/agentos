package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const subqFixtureKey = "fixture-subq-key"
const subqOtherFixtureKey = "fixture-subq-other-key"

func TestSubQSharedHTTPPermits(t *testing.T) {
	f := newSubQPermitFixture(t)
	left := f.child("left", subqFixtureKey, 6, 10, "")
	right := f.child("right", subqFixtureKey, 6, 10, "")
	left.start()
	right.start()

	f.until("all twelve callers gated", func() bool {
		total, _ := f.counts()
		return total+left.events("http_permit_wait")+right.events("http_permit_wait") >= 12
	})
	total, high := f.counts()
	t.Logf("all callers reached admission: left=%d right=%d queued=%d high-water=%d before release",
		f.requests("left"), f.requests("right"), left.events("http_permit_wait")+right.events("http_permit_wait"), high)
	if total != 10 || high != 10 {
		t.Fatalf("shared concurrency violated: admitted %d with high-water %d while responses were held, want 10", total, high)
	}

	for range 12 {
		entry := f.next()
		close(entry.release)
	}
	left.wait(true)
	right.wait(true)
	f.noIdentityTelemetry(left, right)
	total, high = f.counts()
	if total != 12 || high != 10 || f.requests("left") != 6 || f.requests("right") != 6 ||
		left.events("http_attempt_start") != 6 || right.events("http_attempt_start") != 6 {
		t.Fatalf("expected six completed HTTP tries from each child at high-water 10, total=%d high-water=%d", total, high)
	}
	t.Logf("released twelve responses; left and right each completed six tries at high-water %d", high)
}

func TestSubQSharedPermitRecovery(t *testing.T) {
	t.Run("cancel_waiter", func(t *testing.T) {
		f := newSubQPermitFixture(t)
		holder := f.child("holder", subqFixtureKey, 1, 1, "")
		waiter := f.child("waiter", subqFixtureKey, 1, 1, "")
		holder.start()
		held := f.nextChild("holder")
		waiter.start()
		f.queued(waiter)
		waiter.signal(syscall.SIGTERM)
		waiter.wait(false)
		f.noHTTP(waiter)
		if !strings.Contains(waiter.journal(), `"error":"context canceled"`) {
			t.Fatal("waiter did not observe cancellation in the HTTP permit queue")
		}
		close(held.release)
		holder.wait(true)
		t.Log("holder released only after canceled waiter exited with zero server entries and zero transport starts")
	})
	// The same leading case is the behavioral discriminator on the old client.
	// Later cases require shared admission to construct their preconditions.
	if t.Failed() {
		return
	}
	t.Run("killed_holder", func(t *testing.T) {
		f := newSubQPermitFixture(t)
		holder := f.child("holder", subqFixtureKey, 1, 1, "")
		waiter := f.child("waiter", subqFixtureKey, 1, 1, "")
		holder.start()
		f.nextChild("holder")
		before := f.slotIdentities()
		waiter.start()
		f.queued(waiter)
		holder.signal(syscall.SIGKILL)
		holder.wait(false)
		close(f.nextChild("waiter").release)
		waiter.wait(true)
		after := f.slotIdentities()
		if len(before) != 1 || len(after) != 1 || !os.SameFile(before[0], after[0]) {
			t.Fatal("slot inode changed during holder crash recovery")
		}
		t.Log("SIGKILL returned the permit to the waiter on the original slot inode")
	})
	t.Run("queue_timers", func(t *testing.T) {
		f := newSubQPermitFixture(t)
		holder := f.child("holder", subqFixtureKey, 1, 1, "")
		holder.start()
		held := f.nextChild("holder")
		deadline := f.child("deadline", subqFixtureKey, 1, 1, "",
			"--attempt-timeout=700ms", "--first-token-timeout=150ms", "--stall-timeout=200ms")
		deadline.start()
		f.queued(deadline)
		deadline.wait(true)
		f.noHTTP(deadline)
		if deadline.outcomes("attempt_timeout") != 1 || deadline.events("watchdog") != 0 {
			t.Fatalf("outer deadline did not expire while queued:\n%s", deadline.journal())
		}
		t.Log("outer attempt deadline expired in the queue with no watchdog expiry or HTTP start")

		patient := f.child("patient", subqFixtureKey, 1, 1, "",
			"--first-token-timeout=300ms", "--stall-timeout=300ms")
		patient.start()
		f.queued(patient)
		timer := time.NewTimer(450 * time.Millisecond)
		select {
		case <-patient.done:
			timer.Stop()
			t.Fatalf("queued client exited before release: %s", patient.output())
		case <-timer.C:
		}
		f.noHTTP(patient)
		close(held.release)
		close(f.nextChild("patient").release)
		patient.wait(true)
		holder.wait(true)
		t.Log("the same queue outlasted first-token and inactivity timers, then completed on release")
	})
	t.Run("credential_and_quota", func(t *testing.T) {
		f := newSubQPermitFixture(t)
		holder := f.child("holder", subqFixtureKey, 1, 1, "fixture-org")
		independent := f.child("independent", subqOtherFixtureKey, 1, 1, "")
		grouped := f.child("grouped", subqOtherFixtureKey, 1, 1, "fixture-org")
		holder.start()
		held := f.nextChild("holder")
		independent.start()
		close(f.nextChild("independent").release)
		independent.wait(true)
		t.Log("different credential completed while holder kept its response open")
		grouped.start()
		f.queued(grouped)
		close(held.release)
		close(f.nextChild("grouped").release)
		holder.wait(true)
		grouped.wait(true)
		f.noIdentityTelemetry(holder, independent, grouped)
		t.Log("different credential in common quota group waited and completed after release")
	})
	t.Run("capacity_backoff", func(t *testing.T) {
		f := newSubQPermitFixture(t)
		f.mu.Lock()
		f.capacityChild = "retry"
		f.mu.Unlock()
		retry := f.child("retry", subqFixtureKey, 1, 1, "", "--model-retry-max=15s")
		retry.start()
		f.until("completed capacity response", func() bool { return retry.capacityErrors() == 1 })
		t.Log("first try returned HTTP 429 rate_limit_exceeded with Retry-After")
		peer := f.child("peer", subqFixtureKey, 1, 1, "")
		peer.start()
		req := f.nextChild("peer")
		if f.requests("retry") != 1 || retry.events("http_attempt_start") != 1 {
			t.Fatal("retry started before peer could use the permit during backoff")
		}
		close(req.release)
		peer.wait(true)
		close(f.nextChild("retry").release)
		retry.wait(true)
		if retry.events("http_attempt_start") != 2 {
			t.Fatal("expected a fresh permit for the retried HTTP try")
		}
		t.Log("peer took the same permit during 429 backoff; retry reacquired it and completed")
	})
	t.Run("invalid_configuration", func(t *testing.T) {
		f := newSubQPermitFixture(t)
		holder := f.child("holder", subqFixtureKey, 1, 1, "fixture-org")
		holder.start()
		held := f.nextChild("holder")
		absent := filepath.Join(t.TempDir(), "must-exist")
		for _, tc := range []struct {
			name, key, group, errorText string
			cap                         int
			extra                       []string
		}{
			{"credential-cap-conflict", subqFixtureKey, "", "incompatible SubQ shared permit cap", 2, nil},
			{"quota-cap-conflict", subqOtherFixtureKey, "fixture-org", "incompatible SubQ shared permit cap", 2, nil},
			{"absent", subqFixtureKey, "", "must already exist", 1, []string{"--subq-shared-slot-dir=" + absent}},
			{"partial", subqFixtureKey, "", "require a directory, a positive cap", 1, []string{"--subq-shared-cap=0"}},
		} {
			child := f.child(tc.name, tc.key, 1, tc.cap, tc.group, tc.extra...)
			child.start()
			child.wait(false)
			f.noHTTP(child)
			if !strings.Contains(child.output(), tc.errorText) {
				t.Fatalf("%s: wrong failure: %s", tc.name, child.output())
			}
			t.Logf("%s failed before a transport start", tc.name)
		}
		// The rejected quota cap must not pin a cap for the new credential.
		valid := f.child("valid-after-conflict", subqOtherFixtureKey, 1, 1, "")
		valid.start()
		close(f.nextChild("valid-after-conflict").release)
		valid.wait(true)
		if _, err := os.Stat(absent); !os.IsNotExist(err) {
			t.Fatalf("absent permit root was created: %v", err)
		}
		close(held.release)
		holder.wait(true)
	})
}

// The test binary re-enters the real run parser in an independent process.
func TestSubQPermitChild(t *testing.T) {
	if os.Getenv("AGENTOS_TEST_SUBQ_PERMIT_CHILD") != "1" {
		return
	}
	var start [1]byte
	if _, err := io.ReadFull(os.Stdin, start[:]); err != nil {
		t.Fatal(err)
	}
	for i, arg := range os.Args {
		if arg == "--" {
			if err := parseRun(os.Args[i+1:]); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("missing child arguments")
}

type subqPermitEntry struct {
	child   string
	release chan struct{}
}

type subqPermitFixture struct {
	t                   *testing.T
	image, root         string
	server              *httptest.Server
	capacityChild       string
	mu                  sync.Mutex
	byChild             map[string]int
	total, active, high int
	entered             chan subqPermitEntry
	shutdown            chan struct{}
}

func newSubQPermitFixture(t *testing.T) *subqPermitFixture {
	t.Helper()
	image, _, _ := integrationFixtures(t, 1)
	f := &subqPermitFixture{
		t: t, image: image, root: t.TempDir(), byChild: make(map[string]int),
		entered: make(chan subqPermitEntry, 24), shutdown: make(chan struct{}),
	}
	if err := os.Chmod(f.root, 0700); err != nil {
		t.Fatal(err)
	}
	fake := newFakeAPI([]fakeRule{{Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"done"}}`)}}, fakeChaos{})
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		child := r.Header.Get("X-Fixture-Child")
		if child == "" || r.URL.Path != "/v1/chat/completions" ||
			!oneOf(r.Header.Get("Authorization"), "Bearer "+subqFixtureKey, "Bearer "+subqOtherFixtureKey) {
			t.Error("unexpected request to SubQ fixture")
		}
		f.mu.Lock()
		f.total++
		f.byChild[child]++
		capacity := child == f.capacityChild && f.byChild[child] == 1
		if !capacity {
			f.active++
			f.high = max(f.high, f.active)
		}
		f.mu.Unlock()
		if capacity {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"message":"Concurrent requests limit exceeded for model 'subq-savant-1.4'","type":"rate_limit_error","code":"rate_limit_exceeded"}}`)
			return
		}

		response := httptest.NewRecorder()
		fake.ServeHTTP(response, r)
		for key, values := range response.Header() {
			w.Header()[key] = values
		}
		// Make the transport receive headers while the response body stays open.
		w.WriteHeader(response.Code)
		w.(http.Flusher).Flush()
		entry := subqPermitEntry{child: child, release: make(chan struct{})}
		f.entered <- entry
		select {
		case <-entry.release:
		case <-f.shutdown:
		case <-r.Context().Done():
		}
		f.mu.Lock()
		f.active--
		f.mu.Unlock()
		w.Write(response.Body.Bytes())
	}))
	t.Cleanup(func() {
		close(f.shutdown)
		f.server.Close()
	})
	return f
}

func (f *subqPermitFixture) counts() (total, high int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.total, f.high
}

func (f *subqPermitFixture) requests(child string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byChild[child]
}

func (f *subqPermitFixture) until(description string, ready func() bool) {
	f.t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-deadline.C:
			f.t.Fatalf("fixture timeout waiting for %s", description)
		case <-tick.C:
		}
	}
}

func (f *subqPermitFixture) next() subqPermitEntry {
	f.t.Helper()
	select {
	case entry := <-f.entered:
		return entry
	case <-time.After(10 * time.Second):
		f.t.Fatal("fixture timeout waiting for server entry")
		return subqPermitEntry{}
	}
}

func (f *subqPermitFixture) nextChild(child string) subqPermitEntry {
	f.t.Helper()
	entry := f.next()
	if entry.child != child {
		f.t.Fatalf("server entry %s, expected %s", entry.child, child)
	}
	f.t.Logf("server entered %s", child)
	return entry
}

func (f *subqPermitFixture) queued(child *subqPermitChild) {
	f.t.Helper()
	f.until(child.name+" queue event or server entry", func() bool {
		if f.requests(child.name) != 0 {
			f.t.Fatalf("shared queue violated: %s entered the server while holder response remained open", child.name)
		}
		return child.events("http_permit_wait") > 0
	})
	f.t.Logf("%s confirmed queued; holder response remains open", child.name)
}

func (f *subqPermitFixture) noHTTP(child *subqPermitChild) {
	f.t.Helper()
	if requests, starts := f.requests(child.name), child.events("http_attempt_start"); requests != 0 || starts != 0 {
		f.t.Fatalf("%s: server entries=%d transport starts=%d, want zero", child.name, requests, starts)
	}
}

func (f *subqPermitFixture) slotIdentities() []os.FileInfo {
	f.t.Helper()
	paths, err := os.ReadDir(f.root)
	if err != nil {
		f.t.Fatal(err)
	}
	var slots []os.FileInfo
	for _, path := range paths {
		if strings.Contains(path.Name(), subqFixtureKey) {
			f.t.Fatal("credential in lock name")
		}
		info, err := path.Info()
		if err != nil {
			f.t.Fatal(err)
		}
		if info.Mode().IsRegular() && path.Name() != "config.lock" {
			slots = append(slots, info)
		}
	}
	return slots
}

func (f *subqPermitFixture) noIdentityTelemetry(children ...*subqPermitChild) {
	f.t.Helper()
	paths, err := os.ReadDir(f.root)
	if err != nil {
		f.t.Fatal(err)
	}
	raw := []string{subqFixtureKey, subqOtherFixtureKey, "fixture-org"}
	var derived []string
	for _, path := range paths {
		for _, secret := range raw {
			if strings.Contains(path.Name(), secret) {
				f.t.Fatal("credential or quota name in permit path")
			}
		}
		if id, ok := strings.CutSuffix(path.Name(), ".cap"); ok {
			derived = append(derived, id)
		}
	}
	secrets := append(raw, derived...)
	for _, child := range children {
		telemetry := child.journal() + child.output()
		for _, secret := range secrets {
			if strings.Contains(telemetry, secret) {
				f.t.Fatalf("%s exposed a permit identity in telemetry", child.name)
			}
		}
	}
}

type subqPermitChild struct {
	t                    *testing.T
	name, out, outputLog string
	cmd                  *exec.Cmd
	gate                 io.WriteCloser
	done                 chan struct{}
	err                  error
}

func (f *subqPermitFixture) child(name, credential string, lanes, cap int, group string, extra ...string) *subqPermitChild {
	f.t.Helper()
	dir := f.t.TempDir()
	key := filepath.Join(dir, name+".key")
	if err := os.WriteFile(key, []byte(credential+"\n"), 0600); err != nil {
		f.t.Fatal(err)
	}
	tasks := filepath.Join(dir, "tasks.jsonl")
	var rows strings.Builder
	for i := range lanes {
		fmt.Fprintf(&rows, `{"id":"read-%d","kind":"read","prompt":"Task %d","schema":%s}`+"\n", i, i, summarySchema)
	}
	if err := os.WriteFile(tasks, []byte(rows.String()), 0600); err != nil {
		f.t.Fatal(err)
	}
	child := &subqPermitChild{t: f.t, name: name, out: filepath.Join(dir, "out"),
		outputLog: filepath.Join(dir, "output.log"), done: make(chan struct{})}
	args := []string{"-test.run=^TestSubQPermitChild$", "--", "--no-sandbox", "--provider=subq",
		"--tasks=" + tasks, "--image=" + f.image, "--out=" + child.out, "--budget-usd=1",
		"--base-url=" + f.server.URL + "/v1", "--key-file=" + key, "--header=X-Fixture-Child=" + name,
		"--lanes=" + strconv.Itoa(lanes), "--max-inflight=" + strconv.Itoa(lanes)}
	if os.Getenv("AGENTOS_TEST_SUBQ_PERMIT_BASE") != "1" {
		args = append(args, "--subq-shared-slot-dir="+f.root, "--subq-shared-cap="+strconv.Itoa(cap))
		if group != "" {
			args = append(args, "--subq-quota-group="+group)
		}
		args = append(args, extra...)
	}
	child.cmd = exec.Command(os.Args[0], args...)
	child.cmd.Env = append(os.Environ(), "AGENTOS_TEST_SUBQ_PERMIT_CHILD=1")
	log, err := os.Create(child.outputLog)
	if err != nil {
		f.t.Fatal(err)
	}
	child.cmd.Stdout, child.cmd.Stderr = log, log
	child.gate, err = child.cmd.StdinPipe()
	if err != nil {
		log.Close()
		f.t.Fatal(err)
	}
	if err := child.cmd.Start(); err != nil {
		log.Close()
		f.t.Fatal(err)
	}
	log.Close()
	go func() {
		child.err = child.cmd.Wait()
		close(child.done)
	}()
	f.t.Cleanup(func() {
		select {
		case <-child.done:
		default:
			child.cmd.Process.Kill()
			<-child.done
		}
	})
	return child
}

func (c *subqPermitChild) start() {
	c.t.Helper()
	if _, err := io.WriteString(c.gate, "s"); err != nil {
		c.t.Fatal(err)
	}
	c.gate.Close()
}

func (c *subqPermitChild) signal(signal os.Signal) {
	c.t.Helper()
	if err := c.cmd.Process.Signal(signal); err != nil {
		c.t.Fatal(err)
	}
}

func (c *subqPermitChild) wait(success bool) {
	c.t.Helper()
	select {
	case <-c.done:
		if (c.err == nil) != success {
			c.t.Fatalf("%s: want success=%v, got %v\n%s", c.name, success, c.err, c.output())
		}
	case <-time.After(10 * time.Second):
		c.t.Fatalf("fixture timeout waiting for %s exit:\n%s", c.name, c.output())
	}
}

func (c *subqPermitChild) output() string {
	data, _ := os.ReadFile(c.outputLog)
	return string(data)
}

func (c *subqPermitChild) journal() string {
	data, _ := os.ReadFile(filepath.Join(c.out, "journal.jsonl"))
	return string(data)
}

func (c *subqPermitChild) countJournal(match func(map[string]any) bool) int {
	count := 0
	for _, line := range strings.Split(c.journal(), "\n") {
		var event map[string]any
		if json.Unmarshal([]byte(line), &event) == nil && match(event) {
			count++
		}
	}
	return count
}

func (c *subqPermitChild) events(name string) int {
	return c.countJournal(func(event map[string]any) bool { return event["event"] == name })
}

func (c *subqPermitChild) outcomes(name string) int {
	return c.countJournal(func(event map[string]any) bool {
		return event["event"] == "attempt_end" && event["outcome"] == name
	})
}

func (c *subqPermitChild) capacityErrors() int {
	return c.countJournal(func(event map[string]any) bool {
		return event["event"] == "http_attempt" && event["status"] == float64(429) && event["error_code"] == "rate_limit_exceeded"
	})
}
