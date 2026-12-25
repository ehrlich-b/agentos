package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"syscall"
	"time"
)

const defaultLeanRetryMax = 5 * time.Minute
const defaultLeanStall = 15 * time.Minute

const leanStallReason = "no verdict while Lean checks were outstanding"

var errLeanNodeUnavailable = errors.New("Lean verdict node unavailable")

type leanOutage struct {
	done    chan struct{}
	waiters int
	stalled bool
}

// Use the journal lock for both outage transitions and attempt admission so
// their journal order matches the order in which dispatch was permitted.
func (r *runState) startAttempt(ctx context.Context, task string, entry map[string]any) bool {
	for {
		r.mu.Lock()
		if r.opts.boxRate > 0 {
			r.checkFollowBudgetLocked(0)
		}
		if r.accepted[task] || ctx.Err() != nil || r.isDrained() {
			r.mu.Unlock()
			return false
		}
		outage := r.leanOutage
		if outage == nil {
			r.busy++
			tagAttempt(ctx, entry)
			_ = r.logLocked(entry)
			r.mu.Unlock()
			return true
		}
		r.mu.Unlock()
		select {
		case <-outage.done:
			if r.isDrained() {
				return false
			}
		case <-ctx.Done():
			return false
		case <-r.drained:
			return false
		}
	}
}

func (r *runState) holdLeanCheck(previous *leanOutage, err error) *leanOutage {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.leanNodeIssue == "" {
		r.leanNodeIssue = "node_down"
		_ = r.logLocked(map[string]any{"event": "node_down", "error": err.Error()})
	}
	if r.leanOutage == nil {
		r.leanOutage = &leanOutage{done: make(chan struct{})}
	}
	if previous != r.leanOutage {
		r.leanOutage.waiters++
	}
	return r.leanOutage
}

func (r *runState) releaseLeanCheck(outage *leanOutage, expired bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if outage == r.leanOutage {
		outage.waiters--
		if outage.waiters == 0 && expired {
			if r.drained == nil {
				r.drained = make(chan struct{})
			}
			r.drainLocked()
		} else if outage.waiters == 0 && !outage.stalled {
			close(outage.done)
			r.leanOutage = nil
		}
		r.drainExhaustedLeanStallLocked()
	}
}

func (r *runState) leanNodeAnswered() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.leanNodeAnsweredLocked()
}

func (r *runState) leanNodeAnsweredLocked() {
	if r.leanNodeIssue == "" {
		return
	}
	r.leanNodeIssue = ""
	_ = r.logLocked(map[string]any{"event": "node_up"})
	if r.leanOutage != nil {
		close(r.leanOutage.done)
		r.leanOutage = nil
	}
}

func (r *runState) beginLeanRequest(call *checkWait) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.leanPending == nil {
		r.leanPending = make(map[*checkWait]time.Time)
	}
	r.leanPending[call] = time.Now()
	if len(r.leanPending) == 1 {
		r.armLeanStallLocked()
	}
	if r.leanOutage != nil && r.leanOutage.stalled {
		call.stalled.Store(true)
	}
}

// A new window starts with the first outstanding request or a decoded verdict.
// Replacing the timer also invalidates callbacks already waiting for the lock.
func (r *runState) armLeanStallLocked() {
	if r.leanStallTimer != nil {
		r.leanStallTimer.Stop()
		r.leanStallTimer = nil
	}
	if len(r.leanPending) == 0 {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(r.opts.leanStall, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.leanStallTimer != timer {
			return
		}
		r.leanStallTimer = nil
		var oldest time.Time
		for call, since := range r.leanPending {
			call.stalled.Store(true)
			if oldest.IsZero() || since.Before(oldest) {
				oldest = since
			}
		}
		if r.leanOutage == nil {
			r.leanOutage = &leanOutage{done: make(chan struct{})}
		}
		r.leanOutage.stalled = true
		if r.leanNodeIssue != "node_stall" {
			r.leanNodeIssue = "node_stall"
			_ = r.logLocked(map[string]any{
				"event": "node_stall", "outstanding": len(r.leanPending),
				"oldest_wait_ms": time.Since(oldest).Milliseconds(),
			})
		}
	})
	r.leanStallTimer = timer
}

func (r *runState) finishLeanRequest(call *checkWait, err error, answered bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.leanPending, call)
	if len(r.leanPending) == 0 || (err == nil && answered) {
		r.armLeanStallLocked()
	}
	if err == nil && answered {
		r.leanNodeAnsweredLocked()
	} else if err != nil && call.stalled.Load() {
		r.drainExhaustedLeanStallLocked()
		return leanStallError(err)
	}
	return err
}

func (r *runState) drainExhaustedLeanStallLocked() {
	if outage := r.leanOutage; outage != nil && outage.stalled && len(r.leanPending) == 0 && outage.waiters == 0 {
		// No pending request or retry can reopen admission. Leave queued tasks for resume.
		r.drainLocked()
	}
}

func leanStallError(err error) error {
	return fmt.Errorf("%w: %s: %v", errLeanNodeUnavailable, leanStallReason, err)
}

type leanTransportError struct{ error }

func (e *leanTransportError) Unwrap() error { return e.error }

type leanConnection struct {
	dialing   atomic.Bool
	connected atomic.Bool
}

func (c *leanConnection) doRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	c.dialing.Store(false)
	c.connected.Store(false)
	trace := &httptrace.ClientTrace{
		ConnectStart: func(_, _ string) { c.dialing.Store(true) },
		GotConn:      func(httptrace.GotConnInfo) { c.connected.Store(true) },
	}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	resp, err := doRequest(client, req)
	if err != nil {
		dialTimeout := errors.Is(err, context.DeadlineExceeded) && c.dialing.Load() && !c.connected.Load()
		if dialTimeout || isLeanTransportFailure(err) {
			err = &leanTransportError{err}
		}
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusServiceUnavailable:
		// The Lean node's overload response uses the slot retry policy.
		body, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(nodeBusyMessage)+2)))
		if err == nil && string(body) == nodeBusyMessage+"\n" {
			return resp, nil
		}
	case http.StatusBadGateway, http.StatusGatewayTimeout:
	default:
		return resp, nil
	}
	_ = resp.Body.Close()
	return nil, &leanTransportError{fmt.Errorf("node: HTTP %d", resp.StatusCode)}
}

func isLeanTransportFailure(err error) bool {
	var op *net.OpError
	var dns *net.DNSError
	return (errors.As(err, &op) && op.Op == "dial") || errors.As(err, &dns) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// Keep transport read errors distinct from JSON errors in a fully read body.
type leanVerdictReader struct {
	io.Reader
	err error
}

func (r *leanVerdictReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

func (call *checkWait) waitError(err error) error {
	if call.stalled.Load() {
		return leanStallError(err)
	}
	if call.recovering || (call.connection.dialing.Load() && !call.connection.connected.Load()) {
		return fmt.Errorf("%w: %v", errLeanNodeUnavailable, err)
	}
	if call.busy.Load() {
		return &nodeBusyError{err}
	}
	return err
}

func (r *runState) retryLeanCheck(ctx context.Context, request checkRequest) (checkResult, error) {
	result, err := r.requestCheckOnce(ctx, request, false)
	var failed *leanTransportError
	if !errors.As(err, &failed) {
		return result, err
	}
	outage := r.holdLeanCheck(nil, err)
	parent := ctx
	expired := false
	defer func() { r.releaseLeanCheck(outage, expired && parent.Err() == nil) }()
	ctx, cancel := context.WithTimeout(ctx, r.opts.leanRetryMax)
	defer cancel()
	delay := 250 * time.Millisecond
	for {
		if planSleep(ctx, delay) != nil {
			break
		}
		result, err = r.requestCheckOnce(ctx, request, true)
		if err == nil {
			return result, nil
		}
		if errors.Is(err, errLeanNodeUnavailable) {
			expired = ctx.Err() == context.DeadlineExceeded
			return result, err
		}
		if errors.As(err, &failed) {
			outage = r.holdLeanCheck(outage, err)
		}
		// An HTTP error or a broken response during the hold cannot confirm recovery.
		delay = min(2*delay, 5*time.Second)
	}
	expired = ctx.Err() == context.DeadlineExceeded
	return checkResult{}, fmt.Errorf("%w: %v", errLeanNodeUnavailable, err)
}
