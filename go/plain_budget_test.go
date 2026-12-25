package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const fixtureGrace = 2 * time.Second

func plainBudgetFixture(t *testing.T, lanes int) runOptions {
	t.Helper()
	image, key, tasks := integrationFixtures(t, 0)
	o := runOptions{
		tasks: tasks, image: image, out: filepath.Join(t.TempDir(), "out"), keyFile: key,
		provider: "deepseek", baseURL: "http://model", leanURL: "http://node",
		nodeHTTP:  &http.Client{Transport: testTransport{fakeLean()}},
		checkMode: "lean", lanes: lanes, attempts: 1, maxTokens: 10, maxTurns: 3,
		reviewMaxTurns: 8, reviewMaxTokens: 16384,
		budget: 1, priceSet: true, priceTable: tokenPrices{uncached: 50},
	}
	o.budgetDrainGrace = fixtureGrace
	return o
}

func appendBudgetProof(t *testing.T, o runOptions, id string, requestBytes int) {
	t.Helper()
	row := taskInput{proofTaskInput: proofTaskInput{
		ID: id, Path: "Proof.lean", File: "theorem foo : True := by\n  sorry\n", Decl: "foo",
	}}
	body, err := json.Marshal(o.proofRequest([]Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: (task{taskInput: row}).proofUserMessage(false)},
	}, toolSpecs, o.maxTokens))
	if err != nil || len(body) > requestBytes {
		t.Fatalf("fixture prompt size %d, target %d: %v", len(body), requestBytes, err)
	}
	row.File += strings.Repeat(" ", requestBytes-len(body))
	f, err := os.OpenFile(o.tasks, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	writeErr := json.NewEncoder(f).Encode(row)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if writeErr != nil {
		t.Fatal(writeErr)
	}
}

func budgetModelRequest(req *http.Request) (string, int) {
	var body struct{ Messages []Message }
	if json.NewDecoder(req.Body).Decode(&body) != nil || len(body.Messages) < 2 {
		return "", 0
	}
	var row task
	_ = json.Unmarshal([]byte(strings.TrimPrefix(body.Messages[1].Content, proofTaskPrefix)), &row)
	return row.ID, len(body.Messages)
}

func budgetFinish(w io.Writer, prompt int64) {
	fakeEvent(w, map[string]any{"usage": map[string]int64{"prompt_tokens": prompt, "completion_tokens": 0}})
	fakeEvent(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"content": "stuck"}, "finish_reason": "stop"}}})
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

func budgetCheckProof(w http.ResponseWriter) {
	calls := []map[string]any{
		{"index": 0, "id": "edit", "type": "function", "function": map[string]string{
			"name": "edit_file", "arguments": `{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}`,
		}},
		{"index": 1, "id": "check", "type": "function", "function": map[string]string{
			"name": "lean_check", "arguments": "{}",
		}},
	}
	fakeEvent(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": calls}, "finish_reason": "tool_calls"}}})
	fakeEvent(w, map[string]any{"usage": map[string]int64{"prompt_tokens": 2000, "completion_tokens": 0}})
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

type budgetEvent struct {
	Event, Task, ID, Outcome string
	StopReason               string `json:"stop_reason"`
	Attempts                 int    `json:"attempts_used"`
	Reservation, Cost, Spent float64
	Deadline                 time.Time
	Confirmed                bool
	Unfinished               []string `json:"unfinished_ids"`
}

func budgetJournal(t *testing.T, o runOptions) []budgetEvent {
	t.Helper()
	f, err := os.Open(filepath.Join(o.out, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var events []budgetEvent
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var e budgetEvent
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		events = append(events, e)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return events
}

func logBudgetJournal(t *testing.T, events []budgetEvent) {
	t.Helper()
	for _, e := range events {
		if slices.Contains([]string{"attempt_start", "http_attempt_start", "http_attempt", "billing_settlement", "budget_gate", "attempt_end", "task_end", "run_end", "drain"}, e.Event) {
			t.Logf("%s task=%s outcome=%s attempts=%d reserve=%.2f cost=%.2f confirmed=%t stop=%s spent=%.2f unfinished=%v",
				e.Event, e.Task, e.Outcome, e.Attempts, e.Reservation, e.Cost, e.Confirmed, e.StopReason, e.Spent, e.Unfinished)
		}
	}
}

func TestPlainBudgetDrainGrace(t *testing.T) {
	t.Run("local", func(t *testing.T) { exercisePlainBudgetDrainGrace(t, false) })
	t.Run("shared_subq", func(t *testing.T) { exercisePlainBudgetDrainGrace(t, true) })
}

func exercisePlainBudgetDrainGrace(t *testing.T, shared bool) {
	t.Helper()
	o := plainBudgetFixture(t, 2)
	o.tasksFollow = true
	o.firstTokenTimeout = tasksFollowInterval / 2
	var peer *subqPermits
	if shared {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		o.provider, o.effort = "subq", "low"
		o.subqPermits = subqPermitOptions{dir: dir, cap: 2}
		key, err := readModelKey(o)
		if err != nil {
			t.Fatal(err)
		}
		peer, err = openSubQPermits(t.Context(), o.subqPermits, o.baseURL, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { peer.root.Close() })
	}
	appendBudgetProof(t, o, "first", 16000)
	synctest.Test(t, func(t *testing.T) {
		started, release, second := make(chan struct{}), make(chan struct{}), make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		o.modelHTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			id, _ := budgetModelRequest(req)
			if id == "first" {
				// Start streaming so the first call can remain open past the
				// first-token timeout while the second waits for admission.
				reader, writer := io.Pipe()
				go func() {
					defer writer.Close()
					fakeEvent(writer, map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"content": "working"}}}})
					close(started)
					select {
					case <-release:
						budgetFinish(writer, 2000)
					case <-req.Context().Done():
					}
				}()
				return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
			}
			return (testTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if id != "second" {
					t.Errorf("unexpected model request %q", id)
					return
				}
				close(second)
				budgetFinish(w, 0)
			})}).RoundTrip(req)
		})}
		done := make(chan error, 1)
		go func() { done <- runCommand(ctx, o) }()
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("run ended before the first call: %v", err)
		}
		appendBudgetProof(t, o, "second", 10000)
		if err := os.WriteFile(o.tasks+".done", nil, 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * tasksFollowInterval)
		synctest.Wait()
		select {
		case <-second:
			t.Error("second request reached the endpoint before the first settled")
		default:
		}
		if peer != nil {
			peerCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			releasePeer, _, err := peer.acquire(peerCtx, nil)
			cancel()
			if err != nil {
				t.Errorf("peer could not acquire the free SubQ slot while local billing waited: %v", err)
			} else {
				releasePeer()
				t.Log("peer acquired the second SubQ slot before the first request settled")
			}
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		events := budgetJournal(t, o)
		logBudgetJournal(t, events)
		select {
		case <-second:
		default:
			t.Fatal("behavior: second request never reached the endpoint after first settled")
		}
		firstStarted, firstSettled, secondStarted := -1, -1, -1
		for i, e := range events {
			switch {
			case e.Event == "http_attempt_start" && e.Task == "first" && math.Abs(e.Reservation-.80) < 1e-9:
				firstStarted = i
			case e.Event == "billing_settlement" && e.Task == "first" && math.Abs(e.Cost-.10) < 1e-9:
				firstSettled = i
			case e.Event == "http_attempt_start" && e.Task == "second" && math.Abs(e.Reservation-.50) < 1e-9:
				secondStarted = i
			}
		}
		if firstStarted < 0 || firstSettled <= firstStarted || secondStarted <= firstSettled {
			t.Fatal("expected $0.80 reservation, $0.10 settlement, then $0.50 reservation")
		}
		t.Log("second request reached the endpoint only after settlement")
	})
}

func TestSharedSubQBudgetRechecksQueuedReservations(t *testing.T) {
	o := plainBudgetFixture(t, 3)
	o.provider, o.effort = "subq", "low"
	o.tasksFollow = true
	o.priceTable = tokenPrices{uncached: 25}
	o.subqPermits = subqPermitOptions{dir: t.TempDir(), cap: 2}
	if err := os.Chmod(o.subqPermits.dir, 0700); err != nil {
		t.Fatal(err)
	}
	key, err := readModelKey(o)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := openSubQPermits(t.Context(), o.subqPermits, o.baseURL, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.root.Close() })
	const estimateBytes = 12000 // $0.30 at the fixture's token price.
	appendBudgetProof(t, o, "first", estimateBytes)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		releasePeer, _, err := peer.acquire(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer releasePeer()
		started, release := make(chan struct{}), make(chan struct{})
		queuedStarted := make(chan struct{}, 2)
		releaseQueued := make(chan struct{})
		var queuedCalls atomic.Int32
		o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			task, _ := budgetModelRequest(req)
			if task == "first" {
				close(started)
				select {
				case <-release:
				case <-req.Context().Done():
				}
				budgetFinish(w, 24000) // Settle above the $0.30 estimate.
				return
			}
			queuedCalls.Add(1)
			queuedStarted <- struct{}{}
			select {
			case <-releaseQueued:
			case <-req.Context().Done():
			}
			budgetFinish(w, 12000)
		})}}
		done := make(chan error, 1)
		go func() { done <- runCommand(ctx, o) }()
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("run ended before the first call: %v", err)
		}
		appendBudgetProof(t, o, "queued-a", estimateBytes)
		appendBudgetProof(t, o, "queued-b", estimateBytes)
		if err := os.WriteFile(o.tasks+".done", nil, 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * tasksFollowInterval)
		synctest.Wait()
		var waiting []string
		for _, e := range budgetJournal(t, o) {
			if e.Event == "http_permit_wait" {
				waiting = append(waiting, e.Task)
			}
		}
		slices.Sort(waiting)
		if !slices.Equal(waiting, []string{"queued-a", "queued-b"}) || queuedCalls.Load() != 0 {
			t.Fatalf("queued for the shared slot: %v, wire calls: %d", waiting, queuedCalls.Load())
		}
		close(release)
		select {
		case <-queuedStarted:
		case err := <-done:
			t.Fatalf("run ended before an affordable queued call: %v", err)
		}
		// Make a second slot available while the admitted queued call is
		// still on the wire, so its unsettled reservation must count.
		releasePeer()
		time.Sleep(2 * subqPermitPoll)
		synctest.Wait()
		close(releaseQueued)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		events := budgetJournal(t, o)
		logBudgetJournal(t, events)
		last := events[len(events)-1]
		if queuedCalls.Load() != 1 || math.Abs(last.Spent-.90) > 1e-9 || last.StopReason != "budget" {
			t.Fatalf("after first settled at $0.60, queued wire calls=%d, spent=$%.2f, stop=%q; want 1, $0.90, budget",
				queuedCalls.Load(), last.Spent, last.StopReason)
		}
		if len(last.Unfinished) != 1 || !slices.Contains(waiting, last.Unfinished[0]) {
			t.Fatalf("expected one queued task left unfinished, got %v", last.Unfinished)
		}
	})
}

func TestSharedSubQBudgetRechecksAtHTTPStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		work, cancelWork := context.WithCancelCause(ctx)
		defer cancelWork(nil)
		intake, stopIntake := context.WithCancelCause(work)
		defer stopIntake(nil)
		o := runOptions{provider: "subq", baseURL: "http://model", budget: 1, budgetDrainGrace: fixtureGrace,
			subqPermits: subqPermitOptions{dir: t.TempDir(), cap: 3}}
		if err := os.Chmod(o.subqPermits.dir, 0700); err != nil {
			t.Fatal(err)
		}
		const key = "fixture-key"
		permits, err := openSubQPermits(ctx, o.subqPermits, o.baseURL, key)
		if err != nil {
			t.Fatal(err)
		}
		defer permits.root.Close()
		journal, err := os.CreateTemp(t.TempDir(), "journal")
		if err != nil {
			t.Fatal(err)
		}
		defer journal.Close()
		r := &runState{opts: o, client: newModelClient(o.baseURL, key, 3), journal: journal,
			drained: make(chan struct{}), plainBudget: &plainBudgetDrain{
				intake: intake, stopIntake: stopIntake, cancelWork: cancelWork,
			}}
		r.client.provider = o.provider
		r.client.subqPermits = permits

		firstWire, finishFirst := make(chan struct{}), make(chan struct{})
		waiting, beforeStart := make(chan struct{}, 2), make(chan struct{}, 2)
		resumeStarts, finishQueued := make(chan struct{}), make(chan struct{})
		var queuedCalls atomic.Int32
		r.client.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var body map[string]string
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Errorf("decode fixture request: %v", err)
			}
			if body["task"] == "first" {
				close(firstWire)
				select {
				case <-finishFirst:
				case <-req.Context().Done():
				}
				budgetFinish(w, 24000)
				return
			}
			queuedCalls.Add(1)
			select {
			case <-finishQueued:
			case <-req.Context().Done():
			}
			budgetFinish(w, 12000)
		})}}
		launch := func(task string) <-chan error {
			bill := &plainBilling{run: r, task: task, lane: 1, attempt: 1, turn: 1,
				estimate: .30, prices: tokenPrices{uncached: 25}}
			reqCtx := r.observeHTTP(context.WithValue(work, plainBillingKey{}, bill), 1, task, 1, 1, 0)
			if task != "first" {
				reqCtx = context.WithValue(reqCtx, subqPermitWaitKey{}, func() error {
					waiting <- struct{}{}
					return nil
				})
				observe := reqCtx.Value(pacedHTTPObserverKey{}).(func(time.Duration) httpAttemptObserver)
				reqCtx = context.WithValue(reqCtx, pacedHTTPObserverKey{}, func(waited time.Duration) httpAttemptObserver {
					observer := observe(waited)
					return func(start bool, id string, try int, at time.Time, status int, outcome string, sent, received int64, failure *httpErrorFields) error {
						if start {
							beforeStart <- struct{}{}
							select {
							case <-resumeStarts:
							case <-work.Done():
							}
						}
						return observer(start, id, try, at, status, outcome, sent, received, failure)
					}
				})
			}
			done := make(chan error, 1)
			go func() {
				_, _, err := r.modelRequestTracked(reqCtx, map[string]string{"task": task}, nil)
				done <- err
			}()
			return done
		}
		await := func(ch <-chan struct{}, what string) {
			t.Helper()
			select {
			case <-ch:
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			}
		}
		releaseLeft, _, err := permits.acquire(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer releaseLeft()
		releaseRight, _, err := permits.acquire(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer releaseRight()

		first := launch("first")
		await(firstWire, "first transport call")
		left, right := launch("left"), launch("right")
		await(waiting, "first permit waiter")
		await(waiting, "second permit waiter")
		releaseLeft()
		releaseRight()
		await(beforeStart, "first pre-dispatch observer")
		await(beforeStart, "second pre-dispatch observer")
		close(finishFirst)
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		if math.Abs(r.spent-.60) > 1e-9 || math.Abs(r.reserved-.60) > 1e-9 || queuedCalls.Load() != 0 {
			t.Fatalf("before queued HTTP starts: spent=$%.2f reserved=$%.2f queued wire calls=%d", r.spent, r.reserved, queuedCalls.Load())
		}
		t.Log("first settled at $0.60 after both waiters acquired permits and before either reached transport")
		close(resumeStarts)
		synctest.Wait()
		close(finishQueued)
		leftErr, rightErr := <-left, <-right
		t.Logf("queued wire calls=%d, spent=$%.2f", queuedCalls.Load(), r.spent)
		if queuedCalls.Load() != 1 || math.Abs(r.spent-.90) > 1e-9 || math.Abs(r.reserved) > 1e-9 {
			t.Fatalf("want one queued wire call, $0.90 spent and no remaining reservations, got $%.2f reserved", r.reserved)
		}
		if !(leftErr == nil && errors.Is(rightErr, errRunBudget) || rightErr == nil && errors.Is(leftErr, errRunBudget)) {
			t.Fatalf("want one successful call and one budget stop, got %v and %v", leftErr, rightErr)
		}
	})
}

func TestPlainBudgetDrainAdmissions(t *testing.T) {
	t.Run("queued", func(t *testing.T) {
		o := plainBudgetFixture(t, 1)
		appendBudgetProof(t, o, "first", 22000)
		appendBudgetProof(t, o, "queued", 22000)
		o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Error("individually unaffordable request reached the endpoint")
			budgetFinish(w, 0)
		})}}
		if err := runCommand(t.Context(), o); err != nil {
			t.Fatal(err)
		}
		events := budgetJournal(t, o)
		logBudgetJournal(t, events)
		for _, e := range events {
			if e.Event == "attempt_start" && e.Task == "queued" {
				t.Fatal("behavior: queued row started after the first settled-cap gate")
			}
		}
		assertBudgetStop(t, events, []string{"first", "queued"}, map[string]bool{"queued": true})
		t.Log("queued row stayed at zero attempts after the first gate")
	})
	for _, mode := range []string{"partial", "missing", "completion_only", "null_completion", "partial_after_zero", "zero", "retry", "verify_during_grace"} {
		t.Run(mode, func(t *testing.T) { exerciseBudgetEdges(t, mode) })
	}
	t.Run("manual", func(t *testing.T) { exerciseBudgetManualDrain(t) })
}

func assertBudgetStop(t *testing.T, events []budgetEvent, unfinished []string, neverStarted map[string]bool) budgetEvent {
	t.Helper()
	var gate budgetEvent
	started, ended, settled := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, e := range events {
		switch e.Event {
		case "budget_gate":
			if gate.Event != "" {
				t.Fatal("multiple run-wide budget transitions")
			}
			gate = e
		case "http_attempt_start", "attempt_start":
			if gate.Event != "" {
				t.Errorf("%s for %s after gate", e.Event, e.Task)
			}
			if e.Event == "http_attempt_start" {
				started[e.ID] = true
			}
		case "http_attempt":
			ended[e.ID] = true
		case "billing_settlement":
			if !ended[e.ID] || settled[e.ID] {
				t.Errorf("bad settlement order for %s", e.ID)
			}
			settled[e.ID] = true
		case "task_end":
			if neverStarted[e.Task] && e.Attempts != 0 {
				t.Errorf("%s used %d attempts, want zero", e.Task, e.Attempts)
			}
			delete(neverStarted, e.Task)
		}
	}
	last := events[len(events)-1]
	if gate.Event == "" || last.StopReason != "budget" || !slices.Equal(last.Unfinished, unfinished) || len(neverStarted) != 0 {
		t.Errorf("budget transition or recovery mismatch: gate=%+v run_end=%+v unreported=%v", gate, last, neverStarted)
	}
	if !reflect.DeepEqual(started, ended) || !reflect.DeepEqual(started, settled) {
		t.Errorf("HTTP lifecycles do not match: starts=%d ends=%d settlements=%d", len(started), len(ended), len(settled))
	}
	return gate
}

type budgetStream struct {
	io.Reader
	ctx      context.Context
	fallback <-chan time.Time
	stopped  chan<- time.Time
}

func (b budgetStream) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != io.EOF || n > 0 {
		return n, err
	}
	select {
	case <-b.ctx.Done():
		b.stopped <- time.Now()
		return 0, b.ctx.Err()
	case <-b.fallback:
		b.stopped <- time.Now()
		return 0, io.EOF
	}
}

func (b budgetStream) Close() error { return nil }

func exerciseBudgetEdges(t *testing.T, mode string) {
	t.Helper()
	o := plainBudgetFixture(t, 2)
	o.tasksFollow = true
	appendBudgetProof(t, o, "first", 16000)
	synctest.Test(t, func(t *testing.T) {
		firstStarted, releaseFirst := make(chan struct{}), make(chan struct{})
		leanStarted, releaseLean := make(chan struct{}), make(chan struct{})
		stopped := make(chan time.Time, 1)
		var calls atomic.Int32
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		model := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			id, messages := budgetModelRequest(req)
			calls.Add(1)
			if id == "second" && mode != "retry" && mode != "verify_during_grace" {
				var stream strings.Builder
				fakeEvent(&stream, map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"content": "working"}}}})
				switch mode {
				case "missing":
				case "completion_only":
					fakeEvent(&stream, map[string]any{"usage": map[string]int64{"completion_tokens": 0}})
				case "partial_after_zero":
					fakeEvent(&stream, map[string]any{"usage": map[string]int64{"prompt_tokens": 0, "completion_tokens": 0}})
					fakeEvent(&stream, map[string]any{"usage": map[string]int64{"prompt_tokens": 12000}})
				case "null_completion":
					fakeEvent(&stream, map[string]any{"usage": map[string]any{"prompt_tokens": 12000, "completion_tokens": nil}})
				default:
					usage := int64(4000)
					if mode == "zero" {
						usage = 0
					}
					fakeEvent(&stream, map[string]any{"usage": map[string]int64{"prompt_tokens": usage, "completion_tokens": 0}})
				}
				body := budgetStream{Reader: strings.NewReader(stream.String()), ctx: req.Context(),
					fallback: time.After(15 * time.Second), stopped: stopped}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: body}, nil
			}
			return (testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch {
				case id == "first" && messages == 2:
					close(firstStarted)
					select {
					case <-releaseFirst:
						budgetCheckProof(w)
					case <-req.Context().Done():
					}
				case id == "second" && mode == "retry" && calls.Load() == 2:
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(http.StatusTooManyRequests)
				case id == "second" && mode == "verify_during_grace" && calls.Load() == 2:
					w.WriteHeader(http.StatusBadGateway)
				default:
					// Any extra call would finish beyond grace.
					select {
					case <-req.Context().Done():
					case <-time.After(3 * fixtureGrace):
						budgetFinish(w, 0)
					}
				}
			})}).RoundTrip(req)
		})
		o.modelHTTP = &http.Client{Transport: model}
		o.nodeHTTP = &http.Client{Transport: contextAwareNode{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var check checkRequest
			if err := json.NewDecoder(req.Body).Decode(&check); err != nil {
				t.Error(err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			close(leanStarted)
			select {
			case <-req.Context().Done():
			case <-releaseLean:
				_ = json.NewEncoder(w).Encode(checkResult{
					Accepted: true, Prefix: strings.Repeat("x", 18000),
					SHA: digest(check.Text + "\x00" + check.Decl), Decl: check.Decl,
				})
			}
		})}}
		done := make(chan error, 1)
		go func() { done <- runCommand(ctx, o) }()
		select {
		case <-firstStarted:
		case err := <-done:
			t.Fatalf("run ended before the first call: %v", err)
		}
		appendBudgetProof(t, o, "second", 10000)
		appendBudgetProof(t, o, "queued-a", 22000)
		appendBudgetProof(t, o, "queued-b", 22000)
		if err := os.WriteFile(o.tasks+".done", nil, 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(tasksFollowInterval)
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Errorf("calls while $0.80 is reserved = %d, want 1", got)
		}
		close(releaseFirst)
		select {
		case <-leanStarted:
		case err := <-done:
			t.Fatalf("run ended before the local check: %v", err)
		}
		synctest.Wait()
		if got := calls.Load(); got != 2 {
			t.Errorf("behavior: settlement released capacity for %d calls, want 2", got)
		}
		time.Sleep(500 * time.Millisecond)
		gateAt := time.Now()
		gateOwner := "first"
		if mode == "verify_during_grace" {
			// The 502 has unknown usage, so the retry's estimate exceeds
			// the settled cap when its one-second backoff ends.
			gateAt = gateAt.Add(500 * time.Millisecond)
			gateOwner = "second"
			time.Sleep(time.Second)
			synctest.Wait()
			var gated bool
			for _, e := range budgetJournal(t, o) {
				gated = gated || e.Event == "budget_gate" && e.Task == gateOwner
			}
			if !gated {
				t.Error("retry did not close intake before the held Lean check returned")
			}
		}
		close(releaseLean)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		events := budgetJournal(t, o)
		logBudgetJournal(t, events)
		gate := assertBudgetStop(t, events, []string{"second", "queued-a", "queued-b"}, map[string]bool{"queued-a": true, "queued-b": true})
		if gate.Task != gateOwner || !gate.Deadline.Equal(gateAt.Add(fixtureGrace)) {
			t.Errorf("unexpected budget owner or fake deadline: %+v, want deadline %s", gate, gateAt.Add(fixtureGrace))
		}
		if got := calls.Load(); got != 2 {
			t.Errorf("server saw %d calls, want exactly two", got)
		}
		if mode == "verify_during_grace" {
			if !time.Now().Equal(gateAt.Add(500 * time.Millisecond)) {
				t.Error("held Lean check did not finish within grace")
			}
			t.Log("Lean check completed after intake closed and before the fake deadline")
		} else if mode != "retry" {
			// The stream reports its stop from the reader's goroutine, which can
			// still be runnable when the run returns; if it is never canceled its
			// fallback reports a later time and the comparison fails.
			at := <-stopped
			if !at.Equal(gate.Deadline) {
				t.Errorf("call canceled at %s, want %s", at, gate.Deadline)
			}
			t.Logf("remaining call canceled at fake deadline %s", at)
		} else if !time.Now().Equal(gateAt) {
			t.Errorf("retry did not wake at the budget stop: got %s want %s", time.Now(), gateAt)
		}
		wantCost := map[string]float64{"partial": .20, "missing": .50, "completion_only": .50,
			"null_completion": .60, "partial_after_zero": .60, "verify_during_grace": .50}[mode]
		wantConfirmed := mode == "partial" || mode == "zero" || mode == "retry"
		var secondSettled bool
		for _, e := range events {
			if e.Event == "billing_settlement" && e.Task == "second" {
				secondSettled = true
				if e.Confirmed != wantConfirmed || math.Abs(e.Cost-wantCost) > 1e-9 {
					t.Errorf("bad %s usage settlement: %+v", mode, e)
				}
			}
		}
		if !secondSettled || math.Abs(events[len(events)-1].Spent-(.10+wantCost)) > 1e-9 {
			t.Error("settled spend does not match the issued calls")
		}
		proof, err := os.ReadFile(filepath.Join(o.out, "packets", "first", "file.lean"))
		if err != nil || !strings.Contains(string(proof), "by\n  trivial") {
			t.Errorf("saved verified revision was lost: %v", err)
		}
		previous, err := readResume(o)
		if err != nil {
			t.Fatal(err)
		}
		if !previous.accepted["first"] || previous.finished[resumeKey{"second", 1}] ||
			math.Abs(previous.spent-(.10+wantCost)) > 1e-9 {
			t.Error("resume must recover the unfinished attempt and carry settled spend exactly once")
		}
		if mode == "partial" && gate.Event != "" {
			o.resume, o.budget = o.out, 10
			o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				id, _ := budgetModelRequest(req)
				if id == "first" {
					t.Error("recovery reran the saved proof")
				}
				calls.Add(1)
				budgetFinish(w, 0)
			})}}
			if err := runCommand(ctx, o); err != nil {
				t.Fatalf("resume: %v", err)
			}
			if calls.Load() != 5 {
				t.Error("recovery did not dispatch each of the three unfinished rows")
			}
			t.Log("resume dispatched all three unfinished rows and skipped the saved proof")
		}
	})
}

func exerciseBudgetManualDrain(t *testing.T) {
	t.Helper()
	o := plainBudgetFixture(t, 1)
	appendBudgetProof(t, o, "first", 16000)
	appendBudgetProof(t, o, "queued", 10000)
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		signals := make(chan os.Signal, 1)
		o.drainSignal = signals
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var calls atomic.Int32
		o.modelHTTP = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if calls.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
				budgetFinish(w, 2000)
			case <-req.Context().Done():
				t.Error("manual drain canceled in-flight work")
			}
		})}}
		done := make(chan error, 1)
		go func() { done <- runCommand(ctx, o) }()
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("run ended before the first call: %v", err)
		}
		signals <- os.Interrupt
		time.Sleep(2 * fixtureGrace)
		select {
		case err := <-done:
			t.Fatalf("manual drain ended before the call was released: %v", err)
		default:
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		events := budgetJournal(t, o)
		logBudgetJournal(t, events)
		if calls.Load() != 1 || events[len(events)-1].StopReason != "drain" {
			t.Fatal("manual drain must let the issued call finish and leave the queued row unstarted")
		}
	})
}
