package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"sync/atomic"
	"time"
)

type nodeBusyError struct{ err error }

func (e *nodeBusyError) Error() string {
	return fmt.Sprintf("node busy while waiting for a slot: %v", e.err)
}
func (e *nodeBusyError) Unwrap() error { return e.err }

type nodeBusyFailureKey struct{}
type nodeBusyObservedKey struct{}

func markNodeBusyFailure(ctx context.Context, err error) {
	var busy *nodeBusyError
	if errors.As(err, &busy) {
		if failed, ok := ctx.Value(nodeBusyFailureKey{}).(*bool); ok {
			*failed = true
		}
	}
}

func (r *runState) doNodeRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	return r.retryNodeBusy(req, func(attempt *http.Request) (*http.Response, error) {
		return doRequest(client, attempt)
	})
}

// retryNodeBusy retries overload responses under the caller's Lean deadline.
func (r *runState) retryNodeBusy(req *http.Request, send func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	ctx := req.Context()
	sleep := r.opts.nodeSleep
	if sleep == nil {
		sleep = planSleep
	}
	now := r.opts.nodeNow
	if now == nil {
		now = time.Now
	}
	tries, waited := 0, time.Duration(0)
	busy := false
	defer func() {
		if busy {
			ms := waited.Milliseconds()
			r.nodeBusyMu.Lock()
			r.nodeBusyWaits++
			r.nodeBusyWaitMS += ms
			r.nodeBusyMu.Unlock()
			if r.journal != nil {
				_ = r.log(map[string]any{"event": "node_busy_wait", "endpoint": req.URL.Path, "wait_ms": ms, "tries": tries})
			}
		}
	}()
	backoff := time.Second
	for {
		if err := ctx.Err(); err != nil {
			if busy {
				return nil, &nodeBusyError{err}
			}
			return nil, err
		}
		attempt := req.Clone(ctx)
		if tries > 0 && req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			attempt.Body = body
		}
		tries++
		resp, err := send(attempt)
		if err != nil {
			if busy && ctx.Err() != nil {
				return nil, &nodeBusyError{ctx.Err()}
			}
			return nil, err
		}
		if resp.StatusCode != http.StatusServiceUnavailable {
			return resp, nil
		}
		busy = true
		if observed, ok := ctx.Value(nodeBusyObservedKey{}).(*atomic.Bool); ok {
			observed.Store(true)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		// Add up to 50% jitter, with an absolute 20-second cap.
		low, high := backoff, backoff+backoff/2
		if high > 20*time.Second {
			high = 20 * time.Second
		}
		if low == high {
			low /= 2
		}
		delay := low + time.Duration(rand.Int64N(int64(high-low)+1))
		start := now()
		err = sleep(ctx, delay)
		waited += now().Sub(start)
		if err != nil {
			return nil, &nodeBusyError{err}
		}
		if backoff < 20*time.Second {
			backoff *= 2
			if backoff > 20*time.Second {
				backoff = 20 * time.Second
			}
		}
	}
}

func (r *runState) addNodeBusyCounters(end map[string]any) {
	r.nodeBusyMu.Lock()
	defer r.nodeBusyMu.Unlock()
	end["node_busy_waits"] = r.nodeBusyWaits
	end["node_busy_wait_ms"] = r.nodeBusyWaitMS
}
