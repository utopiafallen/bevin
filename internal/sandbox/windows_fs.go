//go:build windows

package sandbox

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	hcsshim "github.com/Microsoft/hcsshim"

	"github.com/utopiafallen/bevin/internal/fsbin"
	"github.com/utopiafallen/bevin/internal/fshelp"
)

// The windows file-helper transport (the design log's FILE HELPER
// section): a LONG-LIVED helper process in the container (created like
// the keepalive — one per container, not one per op) whose stdio pipes
// carry the fshelp protocol. The per-op PowerShell spawn is gone with it:
// the interpreter cold start (~530 ms per op, the measured bottleneck of
// the old path) is paid once at helper start, and the content goes over
// the pipe as RAW bytes (no base64 — the channel is trusted; no console
// encoding to defeat).
//
// The pipe's lifetime is the rule: the host keeps the write end open for
// the helper's whole life, so the helper never waits for an EOF — the
// HCS stdin pipe does not reliably deliver end-of-stream after a host
// close (the root cause of the old >60 s wedge, the WriteFileAtomic
// note), and the framed protocol does not need it. When the bevin
// process dies, its pipe handles close, the helper's stdin read returns
// EOF, and the helper exits: a bevin restart orphans nothing.

// fsHelperDir is where the helper binary lives ON THE HOST: a hidden
// subdir of the user's data dir, which is the ONLY host↔container
// bridge on windows (a mapped directory, → C:\data in the container —
// windows.go's MappedDirectories). Process isolation shares the
// KERNEL, not the file namespace: the container's C:\ is its own union
// filesystem (base image + scratch), so the host's C:\Windows\Temp is
// INVISIBLE in the container — the first deploy shipped the helper
// there and CreateProcess died with 0x2 (the design log's FILE HELPER
// section). A few-MB one-time cost against the user's disk cap (swept
// per dial, removed on Remove).
func (b *windowsBackend) fsHelperDir(handle string) string {
	return filepath.Join(UserDataDir(b.dataDir, handle), ".bevin-fs")
}

// fsHelperContainerDir is the helper's directory INSIDE the container
// (the same tree fsHelperDir points at, seen through the mapping).
func fsHelperContainerDir() string {
	return dataMount + `\.bevin-fs`
}

// fsHelperExe returns a fresh unique helper file name in the dir (one per
// start — see dialFS for why a fixed name would race a dying helper).
func (b *windowsBackend) fsHelperExe(dir string) (string, error) {
	suffix, err := randomHex(8)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "bevin-fs-"+suffix+".exe"), nil
}

// dialFS starts the container's file helper and returns its stdio
// transport. (The dial always starts a fresh process — there is nothing
// to reuse on this platform; replace is a no-op hint.)
func (b *windowsBackend) dialFS(ctx context.Context, handle string, _ bool) (fsConn, error) {
	dir := b.fsHelperDir(handle)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("preparing the file helper's directory failed: %w", err)
	}
	exe, err := b.fsHelperExe(dir)
	if err != nil {
		return nil, err
	}
	// The helper comes from the SERVER'S EMBED (the design log's FILE
	// HELPER section — single-binary deploy): the same static bevin-fs
	// that cmd/bevin-fs builds, carried inside this bevin binary and
	// written to the MAPPED data dir here at helper start — visible in
	// the container at C:\data\.bevin-fs (the host's C: is not).
	data := fsbin.Bytes()
	// Sweep stale helper exes from earlier dials (a bevin restart
	// re-dials against the still-running container; the file is unique
	// per dial so the sweep only ever targets dead helpers).
	// Best-effort: a still-dying helper locks its own file and the
	// remove fails harmlessly — the next dial sweeps again.
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			n := e.Name()
			if n != filepath.Base(exe) && strings.HasPrefix(n, "bevin-fs-") && strings.HasSuffix(n, ".exe") {
				_ = os.Remove(filepath.Join(dir, n))
			}
		}
	}
	// A FRESH unique name per start (never overwriting the file a still-
	// dying previous helper may hold open — Windows locks a running exe,
	// and the bounded teardown wait can lose that race): the running
	// helper is ALWAYS the version of this bevin binary (the pty
	// helper's tmpfs property), and Remove clears the directory.
	if err := os.WriteFile(exe, data, 0o755); err != nil {
		return nil, fmt.Errorf("installing the file helper failed: %w", err)
	}
	c, err := hcsshim.OpenContainer(b.containerID(handle))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotRunning, err)
	}
	defer c.Close()
	cdir := fsHelperContainerDir()
	pc := &hcsshim.ProcessConfig{
		// The CONTAINER-side path (the mapping root is the user's data
		// dir; the file name is the same on both sides).
		CommandLine:      `"` + cdir + `\` + filepath.Base(exe) + `"`,
		WorkingDirectory: cdir,
		CreateStdInPipe:  true,
		CreateStdOutPipe: true,
		CreateStdErrPipe: true,
	}
	p, err := createProcessBounded(ctx, c, pc, "fs-helper")
	if err != nil {
		return nil, fmt.Errorf("starting the file helper failed: %w", err)
	}
	stdin, stdout, stderr, err := p.Stdio()
	if err != nil {
		_ = p.Kill()
		_ = p.Close()
		return nil, fmt.Errorf("attaching to the file helper failed: %w", err)
	}
	// The helper's stderr is diagnostics only (the protocol errors come
	// back in-band) — drain it so the pipe never fills and blocks the
	// helper.
	stderrDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, stderr)
		close(stderrDone)
	}()
	return &fsConnWindows{p: p, stdin: stdin, stdout: stdout, stderrDone: stderrDone}, nil
}

// fsConnWindows is the stdio transport to one helper process. The
// process handle is HELD for the transport's lifetime (the keepalive
// rule: dropping it orphans hcsshim's exit callback → the "failed wait"
// ERROR lines); close() kills it and lets the exit notification be
// consumed BEFORE the handle closes.
type fsConnWindows struct {
	p          hcsshim.Process
	stdin      io.WriteCloser
	stdout     io.ReadCloser
	stderrDone chan struct{}
	mu         sync.Mutex // serializes exchanges (one frame at a time)
	closeOnce  sync.Once
}

// exchange sends one frame and waits for its answer. The ctx deadline is
// enforced by a watchdog that tears the transport down (closing the pipes
// breaks the blocking I/O); the caller (fsState.do) then retries the op
// on a fresh helper.
func (c *fsConnWindows) exchange(ctx context.Context, req fshelp.Frame) (fshelp.Frame, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			c.closeOnce.Do(c.teardown)
		case <-done:
		}
	}()
	if err := req.Encode(c.stdin); err != nil {
		c.closeOnce.Do(c.teardown)
		return fshelp.Frame{}, err
	}
	resp, err := fshelp.Decode(c.stdout)
	if err != nil {
		c.closeOnce.Do(c.teardown)
		return fshelp.Frame{}, err
	}
	return resp, nil
}

// teardown kills the helper and closes everything in notification-safe
// order: kill → bounded wait (the exit notification is consumed while
// the handle is still registered) → pipes → process handle.
func (c *fsConnWindows) teardown() {
	_ = c.p.Kill()
	_ = c.p.WaitTimeout(3 * time.Second)
	_ = c.stdin.Close()
	_ = c.stdout.Close()
	select {
	case <-c.stderrDone:
	case <-time.After(2 * time.Second):
	}
	_ = c.p.Close()
}

func (c *fsConnWindows) close() {
	c.closeOnce.Do(c.teardown)
}
