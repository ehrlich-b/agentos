package main

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

type chainRequestsKey struct{}
type requestNumberKey struct{}
type timedAttemptKey struct{}

func newRequestChain(ctx context.Context) context.Context {
	return context.WithValue(ctx, chainRequestsKey{}, new(atomic.Uint64))
}
func nextChainRequest(ctx context.Context) context.Context {
	if n, ok := ctx.Value(chainRequestsKey{}).(*atomic.Uint64); ok {
		return context.WithValue(ctx, requestNumberKey{}, n.Add(1))
	}
	return ctx
}
func (c *modelClient) firstTokenWindow(ctx context.Context) (time.Duration, bool) {
	n, _ := ctx.Value(requestNumberKey{}).(uint64)
	followup := c.longStart && n > 1
	if followup && c.followupTokenTimeout > 0 {
		return c.followupTokenTimeout, true
	}
	return c.firstTokenTimeout, followup
}

func doRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	return doHTTP(req, client.Do)
}

// A misbehaving transport may ignore request cancellation. Isolate only its I/O,
// so an expired attempt can finish without leaving a worker mutating run state.
func doHTTP(req *http.Request, send func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	ctx := req.Context()
	if ctx.Value(timedAttemptKey{}) == nil {
		return send(req)
	}
	type result struct {
		response *http.Response
		err      error
	}
	ch := make(chan result)
	go func() {
		response, err := send(req)
		select {
		case ch <- result{response, err}:
		case <-ctx.Done():
			if response != nil && response.Body != nil {
				_ = response.Body.Close()
			}
		}
	}()
	select {
	case v := <-ch:
		if v.response != nil && v.response.Body != nil {
			v.response.Body = &cancelReader{ctx: ctx, body: v.response.Body}
		}
		return v.response, v.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type cancelReader struct {
	ctx  context.Context
	body io.ReadCloser
}

func (r *cancelReader) Read(p []byte) (int, error) {
	type result struct {
		b   []byte
		n   int
		err error
	}
	ch := make(chan result)
	go func() {
		b := make([]byte, len(p))
		n, err := r.body.Read(b)
		select {
		case ch <- result{b, n, err}:
		case <-r.ctx.Done():
		}
	}()
	select {
	case v := <-ch:
		return copy(p, v.b[:v.n]), v.err
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	}
}
func (r *cancelReader) Close() error {
	ch := make(chan error, 1)
	go func() { ch <- r.body.Close() }()
	select {
	case err := <-ch:
		return err
	case <-r.ctx.Done():
		return nil
	}
}
