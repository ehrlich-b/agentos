package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func acquireClass(g *refillGate, class requestClass) <-chan pulseAcquired {
	c := make(chan pulseAcquired, 1)
	go func() {
		release, wait, err := g.acquire(context.Background(), 1, class)
		c <- pulseAcquired{release, wait, err}
	}()
	return c
}

func TestRefillQoSPriorityBeforeBackground(t *testing.T) {
	clock := newFakeAdmissionClock()
	g := newRefillGate(3, 1, clock, nil)
	g.qos = true
	var events []refillEvent
	g.onClasses = func(e *refillEvent) { events = append(events, *e) }
	a := getPulse(t, acquireClass(g, backgroundClass))
	b := getPulse(t, acquireClass(g, backgroundClass))
	c := getPulse(t, acquireClass(g, backgroundClass))
	bg1 := acquireClass(g, backgroundClass)
	refillQueue(t, g, 1)
	bg2 := acquireClass(g, backgroundClass)
	refillQueue(t, g, 2)
	p1 := acquireClass(g, priorityClass)
	refillQueue(t, g, 3)
	p2 := acquireClass(g, priorityClass)
	refillQueue(t, g, 4)
	clock.advance(time.Second)
	a.release()
	first := getPulse(t, p1)
	if first.wait != time.Second {
		t.Fatalf("priority wait = %s", first.wait)
	}
	refillQueue(t, g, 3)
	b.release()
	second := getPulse(t, p2)
	refillQueue(t, g, 2)
	c.release()
	refillQueue(t, g, 2)
	first.release()
	bgFirst := getPulse(t, bg1)
	bgSecond := getPulse(t, bg2)
	if events[len(events)-1].priority != 0 || events[len(events)-1].background != 2 {
		t.Fatalf("class counts: %+v", events[len(events)-1])
	}
	second.release()
	bgFirst.release()
	bgSecond.release()
}

func TestRefillQoSPriorityBypassesClosedGate(t *testing.T) {
	g := newRefillGate(2, 0, newFakeAdmissionClock(), nil)
	g.qos = true
	a := getPulse(t, acquireClass(g, backgroundClass))
	b := getPulse(t, acquireClass(g, backgroundClass))
	a.release()
	p := getPulse(t, acquireClass(g, priorityClass))
	g.mu.Lock()
	closed, occupancy := !g.open, g.inFlight
	g.mu.Unlock()
	if !closed || occupancy != 2 {
		t.Fatalf("closed=%v in flight=%d", closed, occupancy)
	}
	b.release()
	p.release()
}

func TestRefillFairUseDebtAndRecovery(t *testing.T) {
	clock := newFakeAdmissionClock()
	g := newRefillGate(1, 0, clock, nil)
	g.rate = 2
	if c, d := g.classify(1, true); c != priorityClass || d {
		t.Fatal(c, d)
	}
	g.charge(1, 620)
	if c, d := g.classify(1, true); c != backgroundClass || !d {
		t.Fatal(c, d)
	}
	if c, d := g.classify(2, true); c != priorityClass || d {
		t.Fatal(c, d)
	}
	clock.advance(10 * time.Second)
	if c, d := g.classify(1, true); c != backgroundClass || !d {
		t.Fatal(c, d)
	}
	clock.advance(time.Second)
	if c, d := g.classify(1, true); c != priorityClass || d {
		t.Fatal(c, d)
	}
	if c, d := g.classify(1, false); c != backgroundClass || d {
		t.Fatal(c, d)
	}
}

func TestRefillQoSModelRequest(t *testing.T) {
	clock := newFakeAdmissionClock()
	g := newRefillGate(1, 0, clock, nil)
	g.qos = true
	g.rate = 1
	client := newModelClient("http://model", "")
	var bodies []map[string]any
	client.client = &http.Client{Transport: testTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"completion_tokens\":300}}\n\ndata: [DONE]\n\n"))
	})}}
	r := &runState{refill: g, client: client, opts: runOptions{priorityLanes: 1, enginePriority: true}}
	request := map[string]any{"messages": []Message{}}
	priorityCtx := context.WithValue(context.Background(), laneContextKey{}, 1)
	backgroundCtx := context.WithValue(context.Background(), laneContextKey{}, 2)
	for _, tc := range []struct {
		ctx     context.Context
		class   requestClass
		demoted bool
		engine  float64
	}{{priorityCtx, priorityClass, false, 0}, {priorityCtx, backgroundClass, true, 1}, {backgroundCtx, backgroundClass, false, 1}} {
		_, got, err := r.modelRequest(tc.ctx, request)
		if err != nil || got.class != tc.class || got.demoted != tc.demoted {
			t.Fatalf("result=%+v err=%v", got, err)
		}
		if bodies[len(bodies)-1]["priority"] != tc.engine {
			t.Fatal(bodies)
		}
	}
	if _, ok := request["priority"]; ok {
		t.Fatal("mutated request")
	}
	if g.buckets[2] != nil {
		t.Fatal("background lane has a fair-use bucket")
	}
	clock.advance(time.Second)
	if c, d := g.classify(1, true); c != backgroundClass || !d {
		t.Fatal("lane recovered before repaying debt from its demoted response", c, d)
	}
	clock.advance(299 * time.Second)
	if c, d := g.classify(1, true); c != backgroundClass || !d {
		t.Fatal("lane recovered with an empty fair-use bucket", c, d)
	}
	clock.advance(time.Second)
	_, got, err := r.modelRequest(priorityCtx, request)
	if err != nil || got.class != priorityClass || got.demoted {
		t.Fatalf("result=%+v err=%v", got, err)
	}
	r.opts.enginePriority = false
	_, _, err = r.modelRequest(priorityCtx, request)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := bodies[len(bodies)-1]["priority"]; ok {
		t.Fatal("priority sent by default")
	}
}

func TestRefillQoSOptionsAndDefaults(t *testing.T) {
	for _, opts := range []runOptions{
		{lanes: 2, admitTarget: 1, priorityLanes: -1},
		{lanes: 2, admitTarget: 1, priorityLanes: 3},
		{lanes: 2, priorityLanes: 1},
		{lanes: 2, priorityTokS: 1},
		{lanes: 2, admitTarget: 1, priorityTokS: -1},
	} {
		if err := normalizePulse(&opts); err == nil {
			t.Fatalf("accepted %+v", opts)
		}
	}
	for _, tc := range []struct {
		opts runOptions
		qos  bool
	}{
		{runOptions{lanes: 2, admitTarget: 1}, false},
		{runOptions{lanes: 2, admitTarget: 1, priorityLanes: 1}, true},
		{runOptions{lanes: 2, admitTarget: 1, priorityTokS: 1}, true},
	} {
		if err := normalizePulse(&tc.opts); err != nil {
			t.Fatal(err)
		}
		r := &runState{opts: tc.opts}
		r.initRefill()
		if r.refill.qos != tc.qos {
			t.Fatalf("options %+v: qos %v", tc.opts, r.refill.qos)
		}
	}
}
