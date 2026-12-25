package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func dynPackTestOptions(t *testing.T) dynPackOptions {
	t.Helper()
	var o dynPackOptions
	o.flags(flag.NewFlagSet("dynpack-test", flag.ContinueOnError))
	return o
}

func TestDynPackStepModel(t *testing.T) {
	for _, tc := range []struct {
		lanes int
		live  int64
		ms    float64
		ok    bool
	}{
		{3, 384000, 68.36, true},
		{8, 344000, 101.76, true},
		{9, 387000, 110.48, true},
		{9, 490000, 114.6, false},
		{10, 200000, 110, true},
	} {
		if got := dynPackStepMS(tc.lanes, tc.live); math.Abs(got-tc.ms) > 1e-9 {
			t.Errorf("step ms for B=%d, live=%d: got %g, want %g", tc.lanes, tc.live, got, tc.ms)
		}
		if got := dynPackPerLaneTPS(tc.lanes, tc.live); math.Abs(got-1000/tc.ms) > 1e-9 || (got >= 9) != tc.ok {
			t.Errorf("lane tok/s for B=%d, live=%d: got %g, want %g, meets floor %t", tc.lanes, tc.live, got, 1000/tc.ms, tc.ok)
		}
	}
}

func TestDynPackPoller(t *testing.T) {
	clock := newFakeAdmissionClock()
	config := dynPackTestOptions(t)
	config.meminfoPath = filepath.Join(t.TempDir(), "meminfo")
	if err := os.WriteFile(config.meminfoPath, []byte("MemTotal: 32768000 kB\nMemAvailable: 15728640 kB\n"), 0600); err != nil {
		t.Fatal(err)
	}

	var metricsMode atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slots":
			fmt.Fprint(w, `[
				{"id":1,"n_ctx":50000,"n_ctx_pool":100000,"is_processing":false,"n_past":2000,"n_cache":4000},
				{"id":0,"n_ctx":50000,"n_ctx_pool":100000,"is_processing":true,"n_past":3000,"n_cache":2000,"n_prompt_tokens_processed":7000,"n_decoded":1000,"next_token":[{"n_decoded":2000},{"n_decoded":3000}]}
			]`)
		case "/metrics":
			switch metricsMode.Load() {
			case 0:
				fmt.Fprintln(w, "# HELP telemetry\n\nllamacpp:kv_cache_usage_ratio{worker=\"west } one\"} 0.5\nllamacpp:requests_processing 1\nllamacpp:predicted_tokens_seconds 41.5")
			case 1:
				fmt.Fprintln(w, "llamacpp_kv_cache_usage_ratio 0.45")
			case 2:
				fmt.Fprintln(w, "# No KV usage ratio")
			case 3:
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			}
		case "/exporter":
			fmt.Fprintln(w, "node_memory_MemAvailable_bytes{host=\"fixture\"} 17179869184")
		default:
			t.Errorf("unexpected telemetry path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	config.exporterURL = server.URL + "/exporter"
	if err := config.configure(server.URL + "/v1/"); err != nil {
		t.Fatal(err)
	}
	if config.slotsURL != server.URL+"/slots" || config.metricsURL != server.URL+"/metrics" {
		t.Fatalf("derived telemetry URLs: %+v", config)
	}
	poller := dynPackPoller{config: config, clock: clock, client: server.Client()}
	packer := newDynPacker(config, clock, 6, nil)
	packer.refreshLocked(false, true, nil)
	if packer.snapshot.Healthy || config.EvaluateAdmission(packer.snapshot, true, 0, 6) {
		t.Fatal("admitted before the first successful poll")
	}
	s, err := poller.poll(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !s.Healthy || !s.lastOK.Equal(clock.Now()) || s.kvUtil != 0.5 || s.memAvailableGiB != 16 ||
		len(s.slots) != 2 || s.processingCount != 1 || s.totalLiveTokens != 14000 ||
		s.slots[0] != (dynPackSlot{id: 0, processing: true, liveTokens: 10000}) ||
		s.slots[1] != (dynPackSlot{id: 1, liveTokens: 4000}) || s.requestsRunning != 1 || s.predictedTPS != 41.5 {
		t.Fatalf("parsed telemetry: %+v", s)
	}
	packer.updateTelemetry(s, nil)
	metricsMode.Store(1)
	poller.config.exporterURL = ""
	if got, err := poller.poll(t.Context()); err != nil || got.kvUtil != 0.45 || got.memAvailableGiB != 15 {
		t.Fatalf("underscore metric and meminfo: %+v, %v", got, err)
	}
	metricsMode.Store(2)
	if got, err := poller.poll(t.Context()); err != nil || got.kvUtil != 0.14 {
		t.Fatalf("slot KV fallback: %+v, %v", got, err)
	}

	for _, tc := range []struct {
		layout string
		pool   int64
	}{
		{`"kv_unified":true,`, 10000},
		{`"kv_unified":false,`, 20000},
		{"", 10000},
	} {
		var layout dynPackSnapshot
		raw := fmt.Appendf(nil, `[{%s"id":0,"n_ctx":10000,"is_processing":false},{"id":1,"n_ctx":10000,"is_processing":false}]`, tc.layout)
		if pool, err := layout.readSlots(raw); err != nil || pool != tc.pool {
			t.Fatalf("slot layout %q: pool=%d, want %d, err=%v", tc.layout, pool, tc.pool, err)
		}
	}

	metricsMode.Store(3)
	clock.advance(3 * config.interval)
	failed, err := poller.poll(t.Context())
	if err == nil {
		t.Fatal("failed HTTP poll reported success")
	}
	packer.updateTelemetry(failed, err)
	if !config.EvaluateAdmission(packer.snapshot, packer.kvGateOpen, 0, 6) {
		t.Fatal("last successful snapshot should be usable at exactly three intervals")
	}
	clock.advance(time.Nanosecond)
	packer.updateTelemetry(failed, err)
	if packer.snapshot.Healthy || config.EvaluateAdmission(packer.snapshot, packer.kvGateOpen, 0, 6) {
		t.Fatal("stale telemetry must block new sessions")
	}
	metricsMode.Store(0)
	recovered, err := poller.poll(t.Context())
	packer.updateTelemetry(recovered, err)
	if err != nil || !config.EvaluateAdmission(packer.snapshot, packer.kvGateOpen, 0, 6) {
		t.Fatalf("fresh telemetry should reopen admissions: %v", err)
	}
}

func TestDynPackHysteresisAndMemFloor(t *testing.T) {
	clock := newFakeAdmissionClock()
	config := dynPackTestOptions(t)
	packer := newDynPacker(config, clock, 10, nil)
	s := dynPackTestSnapshot(clock, 10)
	for _, tc := range []struct {
		kv   float64
		want bool
	}{
		{0.50, true}, {0.72, false}, {0.68, true}, {0.82, false}, {0.65, false}, {0.59, true},
	} {
		s.kvUtil = tc.kv
		packer.updateTelemetry(s, nil)
		if got := config.EvaluateAdmission(packer.snapshot, packer.kvGateOpen, 1, 10); got != tc.want {
			t.Fatalf("KV utilization %.2f admitted=%t, want %t", tc.kv, got, tc.want)
		}
	}
	for _, mem := range []float64{13.9, 14.0, 14.1} {
		s.memAvailableGiB = mem
		packer.updateTelemetry(s, nil)
		if got := config.EvaluateAdmission(packer.snapshot, packer.kvGateOpen, 1, 10); got != (mem >= 14) {
			t.Fatalf("MemAvailable %.1f GiB admitted=%t", mem, got)
		}
	}

	s.processingCount = 8
	for _, live := range []int64{387000, 490000} {
		s.totalLiveTokens = live
		packer.updateTelemetry(s, nil)
		if got := config.EvaluateAdmission(packer.snapshot, packer.kvGateOpen, 7, 10); got != (live == 387000) {
			t.Fatalf("B=9, %d live tokens admitted=%t", live, got)
		}
	}
	config.minLaneTPS = 100
	if !config.EvaluateAdmission(packer.snapshot, packer.kvGateOpen, 0, 10) {
		t.Fatal("first session should be admitted when the speed floor alone would block it")
	}
}

func dynPackTestSnapshot(clock admissionClock, count int) dynPackSnapshot {
	s := dynPackSnapshot{lastOK: clock.Now(), Healthy: true, slots: make([]dynPackSlot, count), kvUtil: 0.5, memAvailableGiB: 16}
	for id := range s.slots {
		s.slots[id].id = id
	}
	return s
}

func TestDynPackElephantCapNoHOL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		clock := newFakeAdmissionClock()
		packer := newDynPacker(dynPackTestOptions(t), clock, 6, nil)
		packer.updateTelemetry(dynPackTestSnapshot(clock, 6), nil)
		enqueue := func(id, class string) {
			decoded, skip, err := decodeLegacyTask(fmt.Appendf(nil, `{"id":%q,"task_class":%q}`, id, class))
			if err != nil || skip || decoded.TaskClass != class {
				t.Fatalf("decoding task class %q for %s: got %q, skip=%t, err=%v", class, id, decoded.TaskClass, skip, err)
			}
			packer.Enqueue(dynPackJob{job: job{task: decoded, attempt: 1}, ctx: ctx})
		}

		enqueue("elephant-1", "elephant")
		enqueue("elephant-2", "elephant")
		enqueue("elephant-3", "elephant")
		enqueue("std-1", "")
		enqueue("std-2", "short")
		request := func() <-chan string {
			got := make(chan string, 1)
			go func() {
				j, _, ok := packer.AcquireSession(ctx, nil, func() bool { return true })
				if ok {
					got <- j.task.ID
				}
			}()
			synctest.Wait()
			return got
		}
		assertDispatch := func(got <-chan string, want string) {
			t.Helper()
			select {
			case id := <-got:
				if id != want {
					t.Fatalf("dispatched %s, want %s", id, want)
				}
			default:
				if want != "" {
					t.Fatalf("waiting queue failed to dispatch %s", want)
				}
			}
		}
		for _, id := range []string{"elephant-1", "elephant-2", "std-1", "std-2"} {
			assertDispatch(request(), id)
		}
		waiting := request()
		assertDispatch(waiting, "")
		packer.ReleaseSession(resumeKey{"elephant-1", 1})
		synctest.Wait()
		assertDispatch(waiting, "elephant-3")

		packer.RecordSessionTokens(resumeKey{"std-1", 1}, 65535)
		packer.ReleaseSession(resumeKey{"elephant-2", 1})
		packer.RecordSessionTokens(resumeKey{"std-1", 1}, 65536)
		packer.RecordSessionTokens(resumeKey{"std-1", 1}, 80000)
		enqueue("elephant-4", "elephant")
		waiting = request()
		assertDispatch(waiting, "")
		packer.ReleaseSession(resumeKey{"std-1", 1})
		synctest.Wait()
		assertDispatch(waiting, "elephant-4")
	})
}

func TestDynPackSlotAffinityEndToEnd(t *testing.T) {
	o := readRunFixture(t, 3)
	o.lanes = 3
	o.dynpack = dynPackTestOptions(t)
	o.dynpack.enabled = true
	o.dynpack.meminfoPath = filepath.Join(t.TempDir(), "meminfo")
	if err := os.WriteFile(o.dynpack.meminfoPath, []byte("MemAvailable: 16777216 kB\n"), 0600); err != nil {
		t.Fatal(err)
	}
	o.keyFile = "none"

	api := newFakeAPI([]fakeRule{
		{Turn: 1, Tool: "bash", Arguments: json.RawMessage(`{"command":"pwd"}`)},
		{Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"done"}}`)},
	}, fakeChaos{})
	secondStarted, thirdStarted := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	seen := map[string][]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slots":
			fmt.Fprint(w, `[{"id":0,"n_ctx":100000,"is_processing":false,"n_cache":20},{"id":1,"n_ctx":100000,"is_processing":false}]`)
		case "/metrics":
			fmt.Fprintln(w, "llamacpp:kv_cache_usage_ratio 0.4")
		case "/v1/chat/completions":
			dynPackMockCompletion(t, api, w, r, func(id string, turn int, slot *int) {
				if slot == nil {
					t.Errorf("missing id_slot on %s turn %d", id, turn)
				} else {
					mu.Lock()
					seen[id] = append(seen[id], *slot)
					mu.Unlock()
				}
				if turn != 1 {
					return
				}
				var wait <-chan struct{}
				switch id {
				case "read-1":
					wait = secondStarted
				case "read-2":
					close(secondStarted)
					wait = thirdStarted
				case "read-3":
					close(thirdStarted)
				}
				if wait != nil {
					select {
					case <-wait:
					case <-r.Context().Done():
					}
				}
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	o.baseURL, o.dynpackHTTP = server.URL+"/v1", server.Client()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := runCommand(ctx, o); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	wantSlots := map[string]int{"read-1": 1, "read-2": 0, "read-3": 1}
	for id, want := range wantSlots {
		if ids := seen[id]; len(ids) != 2 || ids[0] != want || ids[1] != want {
			t.Errorf("slots per turn for %s: got %v, want [%d %d]", id, ids, want, want)
		}
	}
	file, err := os.Open(filepath.Join(o.out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	journalCounts := map[string]int{}
	activeSlots := map[int]string{}
	sc := bufio.NewScanner(file)
	for sc.Scan() {
		var entry struct {
			Event string `json:"event"`
			Task  string `json:"task"`
			Slot  *int   `json:"id_slot"`
		}
		if err := json.Unmarshal(sc.Bytes(), &entry); err != nil {
			t.Fatal(err)
		}
		journalCounts[entry.Event]++
		switch entry.Event {
		case "dynpack_admit", "dynpack_release", "attempt_start", "request":
			want, ok := wantSlots[entry.Task]
			if entry.Slot == nil || !ok || *entry.Slot != want {
				t.Errorf("missing or incorrect journal slot: %s", sc.Bytes())
				continue
			}
			slot := *entry.Slot
			if entry.Event == "dynpack_admit" {
				if owner := activeSlots[slot]; owner != "" {
					t.Errorf("slot %d admitted %s before releasing %s", slot, entry.Task, owner)
				}
				activeSlots[slot] = entry.Task
			} else {
				if owner := activeSlots[slot]; owner != entry.Task {
					t.Errorf("slot %d belongs to %q during %s for %s", slot, owner, entry.Event, entry.Task)
				}
				if entry.Event == "dynpack_release" {
					delete(activeSlots, slot)
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(activeSlots) != 0 {
		t.Errorf("slots still leased after the run: %v", activeSlots)
	}
	for event, want := range map[string]int{"dynpack_admit": 3, "dynpack_release": 3, "dynpack_state": 2, "attempt_start": 3, "request": 6} {
		if journalCounts[event] != want {
			t.Errorf("journal %s count: got %d, want %d", event, journalCounts[event], want)
		}
	}
}

func TestDynPackUnsetDefaultsUnchanged(t *testing.T) {
	o := readRunFixture(t, 1)
	o.dynpack = dynPackTestOptions(t)
	if o.dynpack.enabled {
		t.Fatal("dynpack is enabled by default")
	}
	o.keyFile = "none"
	api := newFakeAPI([]fakeRule{{Tool: "submit_answer", Arguments: json.RawMessage(`{"answer":{"summary":"done"}}`)}}, fakeChaos{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("disabled dynpack made a request to %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		dynPackMockCompletion(t, api, w, r, func(_ string, _ int, slot *int) {
			if slot != nil {
				t.Errorf("id_slot present with dynpack disabled: %d", *slot)
			}
		})
	}))
	defer server.Close()
	o.baseURL = server.URL + "/v1"
	if err := runCommand(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	if answers, err := readAnswers(o.out, false); err != nil || len(answers) != 1 || answers["read-1"].Turns != 1 {
		t.Fatalf("disabled run should complete in one turn: %+v, %v", answers, err)
	}
}

func dynPackMockCompletion(t *testing.T, api *fakeAPI, w http.ResponseWriter, r *http.Request, observe func(string, int, *int)) {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var req struct {
		Messages []Message       `json:"messages"`
		Slot     json.RawMessage `json:"id_slot"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Error(err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var slot *int
	if req.Slot != nil && (json.Unmarshal(req.Slot, &slot) != nil || slot == nil) {
		t.Errorf("invalid integer id_slot: %s", req.Slot)
	}
	task, turn, _ := fakeTask(req.Messages)
	observe(task.ID, turn, slot)
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.Header.Set("Authorization", "Bearer fixture")
	api.ServeHTTP(w, r)
}
