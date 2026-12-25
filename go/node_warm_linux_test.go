//go:build linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func setupWarmLeanTest(t *testing.T, base string) (*leanNode, *leanNode) {
	t.Helper()
	if base == "" {
		t.Fatal("AGENTOS_TEST_LEAN_BASE must identify a built Lean project")
	}
	dir := t.TempDir()
	env := filepath.Join(dir, "env.sh")
	if err := os.WriteFile(env, []byte("true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run, err := makeLeanRunner(base, env)
	if err != nil {
		t.Fatal(err)
	}
	newNode := func() *leanNode {
		return &leanNode{work: t.TempDir(), run: run, slots: make(chan struct{}, 1), inflight: map[string]chan struct{}{}}
	}
	cold, warm := newNode(), newNode()
	warm.warm, err = makeWarmLeanSlots(base, env, warm.work, 1, 4096*1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(warm.warm[0].stop)
	return cold, warm
}

func TestWarmLeanEligibility(t *testing.T) {
	for _, tc := range []struct {
		prefix   string
		eligible bool
	}{
		{"import Mathlib.Data.Nat.Notation\ntheorem target : True :=", true},
		{"module\npublic import Mathlib\npublic section\ntheorem target : True :=", true},
		{"notation \"unit\" => True.intro\ntheorem target : True :=", false},
		{"#eval IO.println \"unexpected\"\ntheorem target : True :=", false},
		{"set_option internal.cmdlineSnapshots true\ntheorem target : True :=", false},
	} {
		if _, got := warmLeanHeader(tc.prefix); got != tc.eligible {
			t.Errorf("%q: eligible = %t, want %t", tc.prefix, got, tc.eligible)
		}
	}
}

func TestWarmLeanHeader(t *testing.T) {
	const original = "module\npublic meta import Mathlib\nimport all Init.Data.Nat.Basic\npublic section\n"
	header, eligible := warmLeanHeader(original)
	if !eligible {
		t.Fatal("original header should be warm-eligible")
	}
	for _, tc := range []struct {
		name, text string
		same       bool
	}{
		{"comments and whitespace", "-- import Ignored\nmodule\npublic /- nested /- comment -/ -/ meta import\n Mathlib\n\nimport all Init.Data.Nat.Basic -- tail\ntheorem b : True :=", true},
		{"different import", strings.Replace(original, "Mathlib", "Batteries", 1), false},
		{"module mode", strings.TrimPrefix(original, "module\n"), false},
		{"different modifier", strings.Replace(original, "public meta", "public", 1), false},
		{"all modifier", strings.Replace(original, "import all", "import", 1), false},
		{"import order", "module\nimport all Init.Data.Nat.Basic\npublic meta import Mathlib\n", false},
		{"late import", original + "import Ignored\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, eligible := warmLeanHeader(tc.text)
			if !eligible || (got == header) != tc.same {
				t.Fatalf("header = %q, eligible = %t, want same header = %t", got, eligible, tc.same)
			}
		})
	}
}

func TestWarmLeanWorker(t *testing.T) {
	base := os.Getenv("AGENTOS_TEST_LEAN_BASE")
	if base == "" {
		t.Skip("set AGENTOS_TEST_LEAN_BASE to run the jailed Lean worker")
	}
	cold, warm := setupWarmLeanTest(t, base)
	slot := &warm.warm[0]
	check := func(node *leanNode, prefix, body string) checkResult {
		t.Helper()
		result, err := node.check(context.Background(), checkRequest{
			Text: prefix + "\ntheorem probe : True := by\n  " + body + "\n", Decl: "probe",
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	got := check(warm, "import Init\ntheorem seed : True := True.intro", "exact seed")
	if !got.Accepted || !got.warm || len(got.axioms) != 0 {
		t.Fatalf("first warm check: %+v", got)
	}
	first := slot.process
	got = check(warm, "import Init\ntheorem seed : True := True.intro", "exact missing")
	if got.Accepted || !got.warm || got.ErrorCount == 0 || slot.process != first {
		t.Fatalf("editing the proof should reuse the worker and report the new error: %+v", got)
	}
	got = check(warm, "import Init\ntheorem seed : True := True.intro", "exact True.intro")
	if !got.Accepted || !got.warm || slot.process != first {
		t.Fatalf("a failed edit should not poison the prefix: %+v", got)
	}
	got = check(warm, "/- import Bogus /- nested -/ -/\n\nimport Init -- keep Init\naxiom seed : True", "exact seed")
	if got.Accepted || !got.warm || slot.process != first || !reflect.DeepEqual(got.axioms, []string{"seed"}) {
		t.Fatalf("editing declarations and comments should reuse the worker and expose the axiom: %+v", got)
	}
	got = check(warm, "import Init.Data.Nat.Basic\naxiom seed : True", "exact seed")
	if got.Accepted || !got.warm || slot.process == first || !reflect.DeepEqual(got.axioms, []string{"seed"}) {
		t.Fatalf("editing imports should restart the worker and expose the axiom: %+v", got)
	}

	slot.maxRSSKiB = 1
	got = check(warm, "import Init\naxiom seed : True", "exact True.intro")
	if !got.Accepted || !got.warm || got.warmRSSKiB <= 1 || slot.process != nil {
		t.Fatalf("a worker above its RSS limit should be recycled: %+v", got)
	}

	slot.maxRSSKiB = 4096 * 1024
	got = check(warm, "import Init\ntheorem seed : True := True.intro", "exact (id seed)")
	if !got.Accepted || !got.warm {
		t.Fatalf("restarted worker: %+v", got)
	}
	if err := slot.process.(*jailedLeanWorker).cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-slot.process.(*jailedLeanWorker).done
	body := "exact (id True.intro)"
	want := check(cold, "import Init\ntheorem seed : True := True.intro", body)
	got = check(warm, "import Init\ntheorem seed : True := True.intro", body)
	if !want.Accepted || !got.Accepted || got.warm || slot.process != nil || !reflect.DeepEqual(got.axioms, want.axioms) {
		t.Fatalf("a dead worker should fall back to the cold check: cold=%+v warm=%+v", want, got)
	}

	start := slot.start
	slot.start = func() (warmLeanProcess, error) {
		return (*jailedLeanWorker)(nil), fmt.Errorf("could not start Lean")
	}
	got = check(warm, "import Init\ntheorem seed : True := True.intro", "exact (id (id seed))")
	if !got.Accepted || got.warm || slot.process != nil {
		t.Fatalf("a startup error should fall back without retaining a worker: %+v", got)
	}
	slot.start = start

	got = check(warm, "import Init\ntheorem seed : True := True.intro", "exact ((fun x => x) seed)")
	if !got.Accepted || !got.warm {
		t.Fatalf("request after fallback should start a new worker: %+v", got)
	}
	_, err := warm.search(context.Background(), checkRequest{
		Text: "theorem searchProbe : True := by exact?\n", Decl: "searchProbe",
	})
	if err != nil || slot.process != nil {
		t.Fatalf("search should release the worker before starting a cold process: %v", err)
	}
}

type warmFixture struct {
	Name     string `json:"name"`
	Header   string `json:"header"`
	Variants []struct {
		Kind  string `json:"kind"`
		Body  string `json:"body"`
		Count int    `json:"count"`
	} `json:"variants"`
}

type warmSample struct {
	Group    string   `json:"group"`
	Case     string   `json:"case"`
	Mode     string   `json:"mode"`
	Accepted bool     `json:"accepted"`
	Errors   int      `json:"errors"`
	Axioms   []string `json:"axioms"`
	Outcome  string   `json:"outcome"`
	Timeout  bool     `json:"timeout"`
	WallMS   float64  `json:"wall_ms"`
	RSSKiB   int64    `json:"rss_kib"`
	Worker   bool     `json:"worker"`
	Reused   bool     `json:"reused_worker"`
}

func TestWarmLeanVerdictParity(t *testing.T) {
	base := os.Getenv("AGENTOS_TEST_LEAN_BASE")
	if base == "" {
		t.Skip("set AGENTOS_TEST_LEAN_BASE to compare cold and warm Lean checks")
	}
	cold, warm := setupWarmLeanTest(t, base)
	data, err := os.ReadFile("testdata/warm-lean.json")
	if err != nil {
		t.Fatal(err)
	}
	var groups []warmFixture
	if err := json.Unmarshal(data, &groups); err != nil {
		t.Fatal(err)
	}
	type fixture struct {
		name, kind string
		req        checkRequest
	}
	count := 0
	for _, group := range groups {
		var fixtures []fixture
		for _, variant := range group.Variants {
			kind, body := variant.Kind, variant.Body
			for i := 1; i <= variant.Count; i++ {
				name := fmt.Sprintf("%s-%02d", kind, i)
				statement := "True"
				if kind == "wrong-statement" {
					statement = "False"
				}
				text := fmt.Sprintf("%s\nnamespace WarmFixture\naxiom extra : True\ntheorem seed : True := True.intro\ntheorem target : %s := by\n  -- edit %d\n  %s\n", group.Header, statement, len(fixtures)+1, body)
				fixtures = append(fixtures, fixture{name, kind, checkRequest{
					Text: text, Decl: "WarmFixture.target", SorryGoals: kind == "sorry",
				}})
			}
		}
		count += len(fixtures)
		control := make(map[string]warmSample)
		reuses := 0
		for _, mode := range []struct {
			name string
			node *leanNode
		}{{"cold", cold}, {"warm", warm}} {
			for _, f := range fixtures {
				var before warmLeanProcess
				if mode.name == "warm" {
					before = warm.warm[0].process
				}
				ctx := context.Background()
				cancel := func() {}
				if f.kind == "timeout" {
					ctx, cancel = context.WithTimeout(ctx, 2*time.Second)
				}
				started := time.Now()
				doneRSS := trackLeanRSS()
				r, err := mode.node.check(ctx, f.req)
				wall := float64(time.Since(started)) / float64(time.Millisecond)
				rss := max(doneRSS(), r.warmRSSKiB)
				cancel()
				if rss <= 0 && !r.Timeout {
					t.Errorf("%s/%s %s: no Lean RSS samples", group.Name, f.name, mode.name)
				}
				if err != nil || r.CacheHit {
					t.Fatalf("%s/%s %s: err=%v cache=%t", group.Name, f.name, mode.name, err, r.CacheHit)
				}
				reused := mode.name == "warm" && before != nil && r.warm && warm.warm[0].process == before
				sample := warmSample{
					Group: group.Name, Case: f.name, Mode: mode.name, Accepted: r.Accepted,
					Errors: r.ErrorCount, Axioms: r.axioms, Outcome: r.Outcome, Timeout: r.Timeout,
					WallMS: wall, RSSKiB: rss, Worker: r.warm, Reused: reused,
				}
				line, _ := json.Marshal(sample)
				fmt.Printf("WARM_SAMPLE %s\n", line)
				checkWarmFixture(t, f.kind, r)
				if mode.name == "cold" {
					control[f.name] = sample
					continue
				}
				if reused {
					reuses++
				}
				if f.kind != "sorry" && f.kind != "timeout" && !r.warm {
					t.Errorf("%s/%s used the cold fallback: %+v", group.Name, f.name, r)
				}
				want := control[f.name]
				if r.Accepted != want.Accepted || r.ErrorCount != want.Errors || r.Outcome != want.Outcome ||
					r.Timeout != want.Timeout || !reflect.DeepEqual(r.axioms, want.Axioms) {
					t.Errorf("%s/%s parity: cold=%+v warm=%+v", group.Name, f.name, want, sample)
				}
			}
		}
		warm.warm[0].stop()
		if reuses < min(2, len(fixtures)-1) {
			t.Errorf("%s: only %d reuses of a live worker", group.Name, reuses)
		}
	}
	if count < 60 {
		t.Fatalf("need at least 60 checks, ran %d", count)
	}
}

func checkWarmFixture(t *testing.T, kind string, r checkResult) {
	t.Helper()
	switch kind {
	case "valid":
		if !r.Accepted || r.Outcome != "accepted" || !reflect.DeepEqual(r.axioms, []string{}) {
			t.Errorf("%s fixture expected acceptance: %+v", kind, r)
		}
	case "standard-axiom":
		if !r.Accepted || r.Outcome != "accepted" || !reflect.DeepEqual(r.axioms, []string{"Classical.choice"}) {
			t.Errorf("fixture expected acceptance with Classical.choice: %+v", r)
		}
	case "axioms":
		if r.Accepted || r.Outcome != "axioms" || !reflect.DeepEqual(r.axioms, []string{"extra"}) {
			t.Errorf("fixture expected non-standard axiom: %+v", r)
		}
	case "error", "wrong-statement":
		if r.Accepted || r.Outcome != "error" || r.ErrorCount == 0 {
			t.Errorf("%s fixture expected a Lean error: %+v", kind, r)
		}
	case "sorry":
		if r.Accepted || r.Outcome != "incomplete" || r.Goals == "" {
			t.Errorf("fixture expected an incomplete proof with goals: %+v", r)
		}
	case "timeout":
		if r.Accepted || !r.Timeout {
			t.Errorf("fixture expected a timeout: %+v", r)
		}
	default:
		t.Errorf("unknown case %q", kind)
	}
}

// Sample live Lean RSS in the test's process tree, including idle warm
// workers. Bubblewrap supervisors and Go itself are excluded.
func trackLeanRSS() func() int64 {
	stop, done := make(chan struct{}), make(chan int64, 1)
	pid := strconv.Itoa(os.Getpid())
	go func() {
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		var peak int64
		for {
			peak = max(peak, descendantLeanRSS(pid))
			select {
			case <-stop:
				done <- peak
				return
			case <-tick.C:
			}
		}
	}()
	return func() int64 {
		close(stop)
		return <-done
	}
}

func descendantLeanRSS(pid string) int64 {
	dir := filepath.Join("/proc", pid)
	comm, _ := os.ReadFile(filepath.Join(dir, "comm"))
	if strings.TrimSpace(string(comm)) == "lean" {
		status, _ := os.ReadFile(filepath.Join(dir, "status"))
		for _, line := range strings.Split(string(status), "\n") {
			if field, ok := strings.CutPrefix(line, "VmRSS:"); ok {
				var rss int64
				fmt.Sscan(field, &rss)
				return rss
			}
		}
	}
	var sum int64
	threads, _ := os.ReadDir(filepath.Join(dir, "task"))
	for _, thread := range threads {
		children, _ := os.ReadFile(filepath.Join(dir, "task", thread.Name(), "children"))
		for _, child := range strings.Fields(string(children)) {
			sum += descendantLeanRSS(child)
		}
	}
	return sum
}
