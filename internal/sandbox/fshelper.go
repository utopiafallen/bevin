package sandbox

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/fshelp"
)

// The file helper client (shared across platforms — the design log's FILE
// HELPER section). One lazy per-handle connection to the in-container
// bevin-fs helper: the backend's ReadFile/WriteFileAtomic go through it
// instead of spawning a guest process per op. The platform supplies the
// dial (windows: an HCS process whose stdio pipes carry the protocol;
// linux: a unix socket the helper listens on in the bind-mounted data
// dir); this file owns the lifecycle — the lazy start, the version
// handshake (a new bevin binary replaces a stale helper), and the single
// transparent retry when the helper dies mid-op.

// fsConn is one live helper transport (one direction of a frame stream).
type fsConn interface {
	// exchange sends one request and waits for its response. Serialized
	// on the connection; the ctx deadline is enforced (a timeout closes
	// the transport, which breaks the blocking I/O).
	exchange(ctx context.Context, req fshelp.Frame) (fshelp.Frame, error)
	close()
}

// fsOpTimeout is the deadline for one file op over the helper (both
// platforms — a healthy op is milliseconds; 60 s is the wedge detector).
const fsOpTimeout = 60 * time.Second

// fsDial starts (or reuses) the helper for the handle and returns a live
// transport. replace=true means the previous helper failed its version
// handshake — the dial must replace it (stop + re-copy + start), not
// reuse what is running.
type fsDial func(ctx context.Context, handle string, replace bool) (fsConn, error)

type fsState struct {
	dial  fsDial
	mu    sync.Mutex
	conns map[string]fsConn
	stale map[string]bool // the running helper failed its version handshake — the next dial replaces it
}

func newFsState(dial fsDial) *fsState {
	return &fsState{dial: dial, conns: map[string]fsConn{}, stale: map[string]bool{}}
}

// get returns a live transport (dialing when there is none). The second
// result reports whether THIS call started the helper (the phase log).
func (s *fsState) get(ctx context.Context, handle string) (fsConn, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.conns[handle]; ok {
		return c, false, nil
	}
	replace := s.stale[handle]
	c, err := s.dial(ctx, handle, replace)
	if err != nil {
		return nil, true, err
	}
	if replace {
		// The replacement starts with the current binary: the handshake
		// below verifies (and clears the stale mark on success).
		s.stale[handle] = false
	}
	ping := fshelp.Frame{Tag: fshelp.OpPing, Data: []byte{byte(fshelp.Version), 0, 0, 0}}
	resp, err := c.exchange(ctx, ping)
	if err != nil {
		c.close()
		return nil, true, err
	}
	if resp.Tag != fshelp.StOK {
		c.close()
		s.stale[handle] = true
		return nil, true, fmt.Errorf("the file helper handshake failed: %s", resp.Msg)
	}
	s.conns[handle] = c
	return c, true, nil
}

// drop closes and forgets the handle's transport (a failed op, Stop or
// Remove). Idempotent.
func (s *fsState) drop(handle string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.conns[handle]; ok {
		c.close()
		delete(s.conns, handle)
	}
}

// attempt dials when needed and runs one request on the live transport.
// A transport-level failure (dead pipe, closed stream, bad handshake) is
// returned as-is; do() decides the retry.
func (s *fsState) attempt(ctx context.Context, handle string, req fshelp.Frame) (fshelp.Frame, bool, time.Duration, time.Duration, error) {
	t0 := time.Now()
	c, started, err := s.get(ctx, handle)
	startDur := time.Since(t0)
	if err != nil {
		return fshelp.Frame{}, started, startDur, 0, err
	}
	t1 := time.Now()
	resp, err := c.exchange(ctx, req)
	opDur := time.Since(t1)
	if err != nil {
		s.drop(handle)
	}
	return resp, started, startDur, opDur, err
}

// do runs one operation with a single transparent retry: when the first
// attempt fails at transport level (the helper died — a crash, a bevin
// restart's orphan going quiet, or a stale version being replaced), the
// transport is dropped and the op re-run once on a fresh helper.
func (s *fsState) do(ctx context.Context, handle string, req fshelp.Frame) (fshelp.Frame, bool, time.Duration, time.Duration, error) {
	resp, started, startDur, opDur, err := s.attempt(ctx, handle, req)
	if err == nil {
		return resp, started, startDur, opDur, nil
	}
	resp, started, startDur, opDur, err = s.attempt(ctx, handle, req)
	if err != nil {
		return resp, false, startDur, opDur, fmt.Errorf("the in-container file helper is unreachable: %w", err)
	}
	return resp, started, startDur, opDur, nil
}

// read runs a file read (the sentinels map the helper's status codes).
func (s *fsState) read(ctx context.Context, handle, path string) ([]byte, bool, time.Duration, time.Duration, error) {
	resp, started, startDur, opDur, err := s.do(ctx, handle, fshelp.Frame{Tag: fshelp.OpRead, Path: path})
	if err != nil {
		return nil, started, startDur, opDur, err
	}
	switch resp.Tag {
	case fshelp.StOK:
		return resp.Data, started, startDur, opDur, nil
	case fshelp.StNotFound:
		return nil, started, startDur, opDur, fmt.Errorf("%w: %s", ErrFileNotFound, path)
	case fshelp.StIsDir:
		return nil, started, startDur, opDur, fmt.Errorf("%w: %s", ErrIsDir, path)
	default:
		return nil, started, startDur, opDur, fmt.Errorf("the file helper rejected the read of %s: %s", path, resp.Msg)
	}
}

// write runs a file write (raw content over the trusted channel).
func (s *fsState) write(ctx context.Context, handle, path string, data []byte) (bool, time.Duration, time.Duration, error) {
	resp, started, startDur, opDur, err := s.do(ctx, handle, fshelp.Frame{Tag: fshelp.OpWrite, Path: path, Data: data})
	if err != nil {
		return started, startDur, opDur, err
	}
	if resp.Tag == fshelp.StOK {
		return started, startDur, opDur, nil
	}
	return started, startDur, opDur, fmt.Errorf("the file helper rejected the write of %s: %s", path, resp.Msg)
}
