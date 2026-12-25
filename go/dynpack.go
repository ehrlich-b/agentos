package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

type dynPackOptions struct {
	enabled                           bool
	slotsURL, metricsURL, exporterURL string
	meminfoPath                       string
	interval                          time.Duration
	kvAdmit, kvHigh, kvLow            float64
	minLaneTPS, memMinGiB             float64
	maxElephants                      int
	elephantCtx                       int64
}

func (o *dynPackOptions) flags(f *flag.FlagSet) {
	f.BoolVar(&o.enabled, "dynpack", false, "enable hardware-aware session admission")
	f.StringVar(&o.slotsURL, "dynpack-slots-url", "", "llama-server slots URL (derived from base URL by default)")
	f.StringVar(&o.metricsURL, "dynpack-metrics-url", "", "llama-server metrics URL (derived from base URL by default)")
	f.StringVar(&o.exporterURL, "dynpack-exporter-url", "", "host memory exporter metrics URL")
	f.StringVar(&o.meminfoPath, "dynpack-meminfo-path", "/proc/meminfo", "host memory information file when no exporter is configured")
	f.DurationVar(&o.interval, "dynpack-poll-interval", 10*time.Second, "telemetry poll interval")
	f.Float64Var(&o.kvAdmit, "dynpack-kv-admit", 0.70, "KV utilization ceiling for admission")
	f.Float64Var(&o.kvHigh, "dynpack-kv-high", 0.80, "KV utilization that closes the admission gate")
	f.Float64Var(&o.kvLow, "dynpack-kv-low", 0.60, "KV utilization that reopens the admission gate")
	f.Float64Var(&o.minLaneTPS, "dynpack-min-lane-tps", 9, "minimum projected decode tokens per second per lane")
	f.Float64Var(&o.memMinGiB, "dynpack-mem-min-gib", 14, "minimum available host memory in GiB")
	f.IntVar(&o.maxElephants, "dynpack-max-elephants", 2, "maximum concurrently admitted elephant sessions")
	f.Int64Var(&o.elephantCtx, "dynpack-elephant-ctx", 65536, "prompt tokens that promote a session to elephant")
}

func (o *dynPackOptions) configure(baseURL string) error {
	if !(0 < o.kvLow && o.kvLow <= o.kvAdmit && o.kvAdmit <= o.kvHigh && o.kvHigh <= 1) {
		return fmt.Errorf("dynpack KV thresholds must satisfy 0 < low <= admit <= high <= 1")
	}
	if !(o.minLaneTPS > 0 && o.memMinGiB >= 0) || math.IsInf(o.minLaneTPS, 0) || math.IsInf(o.memMinGiB, 0) {
		return fmt.Errorf("dynpack requires positive lane speed and nonnegative available memory thresholds")
	}
	if o.maxElephants < 1 || o.elephantCtx <= 0 || o.interval <= 0 {
		return fmt.Errorf("dynpack requires positive elephant limits and poll interval")
	}
	if o.slotsURL == "" || o.metricsURL == "" {
		base, err := url.Parse(baseURL)
		if err != nil {
			return fmt.Errorf("invalid dynpack base URL")
		}
		base.Path = strings.TrimSuffix(strings.TrimRight(base.Path, "/"), "/v1")
		base.RawPath, base.RawQuery, base.Fragment, base.ForceQuery = "", "", "", false
		if o.slotsURL == "" {
			slots := *base
			slots.Path += "/slots"
			o.slotsURL = slots.String()
		}
		if o.metricsURL == "" {
			base.Path += "/metrics"
			o.metricsURL = base.String()
		}
	}
	for _, endpoint := range []struct{ name, address string }{
		{"slots", o.slotsURL}, {"metrics", o.metricsURL}, {"exporter", o.exporterURL},
	} {
		if endpoint.name == "exporter" && endpoint.address == "" {
			continue
		}
		u, err := url.Parse(endpoint.address)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("invalid dynpack %s URL", endpoint.name)
		}
	}
	return nil
}

func (o dynPackOptions) journalFlags(flags map[string]any) {
	flags["dynpack"] = true
	flags["dynpack_slots_url"], flags["dynpack_metrics_url"] = o.slotsURL, o.metricsURL
	flags["dynpack_exporter_url"], flags["dynpack_meminfo_path"] = o.exporterURL, o.meminfoPath
	flags["dynpack_poll_interval"] = o.interval.String()
	flags["dynpack_kv_admit"], flags["dynpack_kv_high"], flags["dynpack_kv_low"] = o.kvAdmit, o.kvHigh, o.kvLow
	flags["dynpack_min_lane_tps"], flags["dynpack_mem_min_gib"] = o.minLaneTPS, o.memMinGiB
	flags["dynpack_max_elephants"], flags["dynpack_elephant_ctx"] = o.maxElephants, o.elephantCtx
}

func dynPackStepMS(activeLanes int, totalLiveTokens int64) float64 {
	return 32.0 + 7.0*float64(activeLanes) + 0.04*(float64(totalLiveTokens)/1000.0)
}

func dynPackPerLaneTPS(activeLanes int, totalLiveTokens int64) float64 {
	return 1000.0 / dynPackStepMS(activeLanes, totalLiveTokens)
}

func (o dynPackOptions) EvaluateAdmission(s dynPackSnapshot, kvGateOpen bool, activeSessions, maxLanes int) bool {
	if !s.Healthy || s.memAvailableGiB < o.memMinGiB || !kvGateOpen || s.kvUtil >= o.kvAdmit ||
		activeSessions >= min(maxLanes, len(s.slots)) {
		return false
	}
	b := max(activeSessions, s.processingCount)
	return activeSessions == 0 || dynPackPerLaneTPS(b+1, s.totalLiveTokens) >= o.minLaneTPS
}

type slotAffinityKey struct{}

func slotAffinityFrom(ctx context.Context) (int, bool) {
	id, ok := ctx.Value(slotAffinityKey{}).(int)
	return id, ok
}

type dynPackJob struct {
	job
	ctx     context.Context
	invalid rejectionStreak
}

type dynPackQueue []dynPackJob

func (q dynPackQueue) next(activeElephants, maxElephants int) int {
	for i, j := range q {
		if j.task.TaskClass != "elephant" || activeElephants < maxElephants {
			return i
		}
	}
	return -1
}

type dynPackLease struct {
	slotID   int
	elephant bool
}

type dynPacker struct {
	mu              sync.Mutex
	changed         chan struct{}
	config          dynPackOptions
	clock           admissionClock
	maxLanes        int
	log             func(any) error
	pending         dynPackQueue
	followOpen      bool
	snapshot        dynPackSnapshot
	stateLogged     bool
	kvGateOpen      bool
	activeElephants int
	sessions        map[resumeKey]dynPackLease
	leasedSlots     map[int]resumeKey
}

func newDynPacker(config dynPackOptions, clock admissionClock, maxLanes int, log func(any) error) *dynPacker {
	return &dynPacker{config: config, clock: clock, maxLanes: maxLanes, log: log,
		changed: make(chan struct{}), kvGateOpen: true, sessions: map[resumeKey]dynPackLease{}, leasedSlots: map[int]resumeKey{}}
}

func (p *dynPacker) wakeLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *dynPacker) refreshLocked(previouslyHealthy, previouslyOpen bool, pollErr error) {
	p.snapshot.checkFreshness(p.clock.Now(), p.config.interval)
	if !p.stateLogged || previouslyHealthy != p.snapshot.Healthy || previouslyOpen != p.kvGateOpen {
		entry := map[string]any{"event": "dynpack_state", "healthy": p.snapshot.Healthy, "kv_gate_open": p.kvGateOpen,
			"kv_util": p.snapshot.kvUtil, "mem_available_gib": p.snapshot.memAvailableGiB}
		if pollErr != nil {
			entry["error"] = pollErr.Error()
		}
		p.journal(entry)
		p.stateLogged = true
	}
}

func (p *dynPacker) updateTelemetry(snapshot dynPackSnapshot, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	healthy, open := p.snapshot.Healthy, p.kvGateOpen
	if err == nil {
		p.snapshot = snapshot
		switch {
		case snapshot.kvUtil >= p.config.kvHigh:
			p.kvGateOpen = false
		case snapshot.kvUtil <= p.config.kvLow:
			p.kvGateOpen = true
		}
	}
	p.refreshLocked(healthy, open, err)
	p.wakeLocked()
}

func (p *dynPacker) Enqueue(j dynPackJob) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending = append(p.pending, j)
	p.wakeLocked()
}

func (p *dynPacker) AcquireSession(ctx context.Context, drained <-chan struct{}, canAdmit func() bool) (dynPackJob, int, bool) {
	for {
		p.mu.Lock()
		select {
		case <-drained:
			p.mu.Unlock()
			return dynPackJob{}, 0, false
		default:
		}
		p.pending = slices.DeleteFunc(p.pending, func(j dynPackJob) bool { return j.ctx.Err() != nil })
		if ctx.Err() != nil || (len(p.pending) == 0 && !p.followOpen) || !canAdmit() {
			p.mu.Unlock()
			return dynPackJob{}, 0, false
		}
		p.refreshLocked(p.snapshot.Healthy, p.kvGateOpen, nil)
		if p.config.EvaluateAdmission(p.snapshot, p.kvGateOpen, len(p.sessions), p.maxLanes) {
			if i := p.pending.next(p.activeElephants, p.config.maxElephants); i >= 0 {
				if slot, ok := p.idleSlotLocked(); ok {
					j := p.pending[i]
					p.pending = slices.Delete(p.pending, i, i+1)
					id := resumeKey{j.task.ID, j.attempt}
					elephant := j.task.TaskClass == "elephant"
					p.sessions[id] = dynPackLease{slotID: slot.id, elephant: elephant}
					p.leasedSlots[slot.id] = id
					if elephant {
						p.activeElephants++
					}
					p.journal(map[string]any{"event": "dynpack_admit", "task": id.task, "attempt": id.attempt,
						"id_slot": slot.id, "elephant": elephant, "active_sessions": len(p.sessions), "active_elephants": p.activeElephants})
					p.mu.Unlock()
					return j, slot.id, true
				}
			}
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return dynPackJob{}, 0, false
		case <-drained:
			return dynPackJob{}, 0, false
		case <-changed:
		}
	}
}

func (p *dynPacker) idleSlotLocked() (dynPackSlot, bool) {
	var best dynPackSlot
	found := false
	for _, slot := range p.snapshot.slots {
		if _, leased := p.leasedSlots[slot.id]; leased || slot.processing {
			continue
		}
		if !found || slot.liveTokens < best.liveTokens || slot.liveTokens == best.liveTokens && slot.id < best.id {
			best, found = slot, true
		}
	}
	return best, found
}

func (p *dynPacker) RecordSessionTokens(id resumeKey, promptTokens int64) {
	if promptTokens < p.config.elephantCtx {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if lease, ok := p.sessions[id]; ok && !lease.elephant {
		lease.elephant = true
		p.sessions[id] = lease
		p.activeElephants++
	}
}

func (p *dynPacker) ReleaseSession(id resumeKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if lease, ok := p.sessions[id]; ok {
		delete(p.sessions, id)
		delete(p.leasedSlots, lease.slotID)
		if lease.elephant {
			p.activeElephants--
		}
		p.journal(map[string]any{"event": "dynpack_release", "task": id.task, "attempt": id.attempt,
			"id_slot": lease.slotID, "active_sessions": len(p.sessions), "active_elephants": p.activeElephants})
		p.wakeLocked()
	}
}

func (p *dynPacker) journal(entry map[string]any) {
	if p.log != nil {
		p.log(entry)
	}
}

func (r *runState) runDynPackJobs(ctx context.Context, jobs []job, contexts map[string]context.Context, previous *resumeState, follow <-chan []runWork) {
	o := r.opts
	clock := o.dynpackClock
	if clock == nil {
		clock = realAdmissionClock{}
	}
	client := o.dynpackHTTP
	if client == nil {
		client = http.DefaultClient
	}
	r.dynPacker = newDynPacker(o.dynpack, clock, o.lanes, r.log)
	packer := r.dynPacker
	toItem := func(j job, taskCtx context.Context) (dynPackJob, bool) {
		item := dynPackJob{job: j, ctx: taskCtx}
		if j.task.isRead() && previous != nil && j.attempt <= o.attempts {
			r.mu.Lock()
			past := r.attemptResults[j.task.ID]
			stuck := len(past) > 0 && past[len(past)-1].Outcome == "stuck_rejection"
			r.mu.Unlock()
			if stuck {
				return item, false
			}
			item.invalid = previous.invalidAnswers[j.task.ID]
			item.attempt = r.nextUnfinishedAttempt(j.task.ID, item.attempt, previous)
			return item, item.attempt <= o.attempts
		}
		return item, item.attempt <= o.attempts || r.followModelRetries != nil && item.attempt == o.attempts+1
	}
	for _, j := range jobs {
		if item, ok := toItem(j, contexts[j.task.ID]); ok {
			packer.pending = append(packer.pending, item)
		}
	}
	packer.followOpen = follow != nil
	if (len(packer.pending) == 0 && !packer.followOpen) || r.isDrained() {
		return
	}
	packer.refreshLocked(false, true, nil)
	pollCtx, stopPoll := context.WithCancel(ctx)
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		poller := dynPackPoller{config: o.dynpack, clock: clock, client: client}
		poller.run(pollCtx, packer.updateTelemetry)
	}()
	defer func() { stopPoll(); <-pollDone }()

	if follow != nil {
		intakeCtx, stopIntake := context.WithCancel(ctx)
		intakeDone := make(chan struct{})
		defer func() { stopIntake(); <-intakeDone }()
		go func() {
			defer close(intakeDone)
			defer func() {
				packer.mu.Lock()
				packer.followOpen = false
				packer.wakeLocked()
				packer.mu.Unlock()
			}()
			for {
				select {
				case <-intakeCtx.Done():
					return
				case batch, ok := <-follow:
					if !ok {
						return
					}
					for _, work := range batch {
						if item, ok := toItem(work.job, work.ctx); ok {
							packer.Enqueue(item)
						}
					}
				}
			}
		}()
	}

	canAdmit := func() bool { return o.boxRate == 0 || r.reserve(0) }
	var workers sync.WaitGroup
	for lane := 1; lane <= o.lanes; lane++ {
		workers.Go(func() {
			for {
				item, slot, ok := packer.AcquireSession(ctx, r.drained, canAdmit)
				if !ok {
					return
				}
				attemptCtx := context.WithValue(item.ctx, slotAffinityKey{}, slot)
				stats := r.runAttempt(attemptCtx, lane, item.job, &item.invalid, nil)
				if r.followModelRetries != nil {
					if attempt := r.nextFollowAttempt(item.ctx, item.task, stats, previous); attempt != 0 {
						item.attempt = attempt
						packer.Enqueue(item)
					}
					continue
				}
				if !item.task.isRead() || stats.Outcome == "accepted" || stats.Outcome == "stuck_rejection" || stats.Outcome == "budget" {
					continue
				}
				item.attempt = r.nextUnfinishedAttempt(item.task.ID, item.attempt+1, previous)
				if item.attempt <= o.attempts {
					packer.Enqueue(item)
				}
			}
		})
	}
	workers.Wait()
}
