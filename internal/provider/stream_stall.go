package provider

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// ErrStreamStalled reports that a model stream made no progress for
// streamStallAfterNs: the endpoint is presumed dead (the host behind it slept
// or the network partitioned — the connection goes dark with no FIN and no
// RST, so the stream read blocks forever and no client-side timeout exists
// to break it). It is a PROVIDER-level failure like a connection reset: the
// agent's turn-loop failover classifies it as one (isProviderDown /
// endpointDownError) and retries the call on a live provider.
//
// The sentinel deliberately does NOT wrap context.Canceled — the stall
// fires by canceling the call's own context, and a wrapping error would let
// the classifier read it as an aborted turn (no failover).
var ErrStreamStalled = errors.New("model stream stalled: no data received")

// streamStallAfterNs is how long a model stream may go without ANY progress
// (response headers, or a body read) before the call fails with
// ErrStreamStalled. The stream client (streamHTTP) has no client-level
// timeout on purpose — a healthy model can take minutes before its first
// token on a long turn — so a stream whose connection quietly died had
// nothing to bound it: the read blocks forever, the turn's job holds its
// pool slot, and the conversation never settles (it does not even re-issue
// when the provider comes back, because the dead request is still
// outstanding). Measured from the last progress, not the request's start,
// so slow-but-alive streams are unaffected: ANY byte on the wire resets
// the clock. Atomic (nanoseconds): the provider's tests run in parallel,
// and a test that narrows the window (shortenStall) must not race the
// guard watchers other tests' streams are still running.
var streamStallAfterNs atomic.Int64

func init() {
	streamStallAfterNs.Store(int64(5 * time.Minute))
}

// stallGuard watches one streaming model call and fails it after
// streamStallAfterNs without progress. The call's request is built under the
// guard's context (Ctx); Progress resets the clock (headers received, each
// body line read). On a stall the guard cancels that context — the
// transport drops the connection and the blocked read returns — and Stalled
// reports the reason so the caller names ErrStreamStalled instead of the
// bare cancellation. Stop ends the watcher on every exit path.
type stallGuard struct {
	ctx    context.Context
	cancel context.CancelFunc
	last   atomic.Int64 // unix nanos of the last progress
	did    atomic.Bool  // the watchdog fired
	done   chan struct{}
}

func newStallGuard(parent context.Context) *stallGuard {
	ctx, cancel := context.WithCancel(parent)
	g := &stallGuard{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	g.last.Store(time.Now().UnixNano())
	go func() {
		after := time.Duration(streamStallAfterNs.Load())
		tick := after / 10
		if tick < 10*time.Millisecond {
			tick = 10 * time.Millisecond
		}
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-g.done:
				return
			case <-t.C:
				if time.Now().UnixNano()-g.last.Load() > after.Nanoseconds() {
					g.did.Store(true)
					g.cancel()
					return
				}
			}
		}
	}()
	return g
}

// Ctx is the context the call's request is built with.
func (g *stallGuard) Ctx() context.Context { return g.ctx }

// Progress resets the stall clock (call it when the headers arrive and on
// every body line read).
func (g *stallGuard) Progress() { g.last.Store(time.Now().UnixNano()) }

// Stalled reports whether the watchdog fired (the caller names the error).
func (g *stallGuard) Stalled() bool { return g.did.Load() }

// Stop ends the watcher (idempotent; call it on every exit path — it also
// cancels the guard's context, harmlessly).
func (g *stallGuard) Stop() {
	select {
	case <-g.done:
	default:
		close(g.done)
	}
	g.cancel()
}
