//go:build linux

package sandbox

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/fsbin"
	"github.com/utopiafallen/bevin/internal/fshelp"
)

// The linux file-helper transport (the design log's FILE HELPER
// section): a LONG-LIVED helper unit in the container (bevin-fs.service
// — one per container, not one per op) listening on a unix socket in
// the bind-mounted data dir (/data/.bevin-fs.sock — the host sees the
// same socket file through the bind and dials it directly: no D-Bus
// hop, no capture file). The per-op systemd-run + machinectl dance
// (2-3 machine hops per file op) is gone with it: the write is one
// framed message, native stage+rename in the container.
//
// The helper is copied into the container's tmpfs at (re)start (the pty
// helper's property — the container rootfs is never modified, and the
// running helper is always this bevin binary's version; a stale unit —
// a bevin upgrade, or an orphan from a bevin restart — is detected by
// the version handshake and replaced).

const fsUnitName = "bevin-fs.service"

// fsSocketPath is the host-side path of the helper's socket (the
// container sees the same file at /data/.bevin-fs.sock through the
// data-dir bind).
func (b *linuxBackend) fsSocketPath(handle string) string {
	return filepath.Join(UserDataDir(b.dataDir, handle), ".bevin-fs.sock")
}

// dialFS returns a live connection to the container's file helper,
// starting (or replacing) the helper unit as needed.
func (b *linuxBackend) dialFS(ctx context.Context, handle string, replace bool) (fsConn, error) {
	m := b.machineName(handle)
	// Reuse a running unit when there is one (replace=false): the
	// client's version handshake verifies it — a mismatch marks the
	// handle stale and the retry dial comes back with replace=true.
	if !replace {
		if out, _, code, err := b.run(ctx, "", "systemd-run", "-M", m, "--wait", "--quiet",
			"sh", "-c", "systemctl is-active "+fsUnitName); err == nil && code == 0 && strings.TrimSpace(string(out)) == "active" {
			return b.dialFSSocket(ctx, handle)
		}
	}
	// (Re)start: stop the previous unit (best effort — also the stale-
	// version and bevin-restart-orphan path), materialize the CURRENT
	// helper (embedded in the server — single-binary deploy) into the
	// container's tmpfs, start the unit.
	_, _, _, _ = b.run(ctx, "", "systemd-run", "-M", m, "--wait", "--quiet",
		"sh", "-c", "systemctl stop "+fsUnitName+" 2>/dev/null; true")
	tmp, err := os.CreateTemp("", "bevin-fs-embed-*")
	if err != nil {
		return nil, fmt.Errorf("materializing the embedded file helper failed: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, werr := tmp.Write(fsbin.Bytes()); werr != nil {
		tmp.Close()
		return nil, fmt.Errorf("materializing the embedded file helper failed: %w", werr)
	}
	tmp.Close()
	if _, errb, code, err := b.run(ctx, "", "machinectl", "copy-to", m, tmpName, "/run/bevin-fs"); err != nil || code != 0 {
		return nil, fmt.Errorf("installing the file helper into the container failed: %v (%s)", err, tail(errb))
	}
	if _, errb, code, err := b.run(ctx, "", "systemd-run", "-M", m, "--wait", "--quiet", "sh", "-c", "chmod 755 /run/bevin-fs"); err != nil || code != 0 {
		return nil, fmt.Errorf("making the file helper executable failed: %v (%s)", err, tail(errb))
	}
	if _, errb, code, err := b.run(ctx, "", "systemd-run", "-M", m, "--unit", fsUnitName, "--quiet", "/run/bevin-fs", "--sock", "/data/.bevin-fs.sock"); err != nil || code != 0 {
		return nil, fmt.Errorf("starting the file helper failed: %v (%s)", err, tail(errb))
	}
	return b.dialFSSocket(ctx, handle)
}

// dialFSSocket dials the helper's socket (bounded — the listener comes
// up milliseconds after the unit start; a stale socket file from a dead
// helper is refused and the next dial cycle replaces the unit).
func (b *linuxBackend) dialFSSocket(ctx context.Context, handle string) (fsConn, error) {
	sock := b.fsSocketPath(handle)
	deadline := time.Now().Add(5 * time.Second)
	var lastErr error
	for {
		conn, err := net.DialTimeout("unix", sock, 500*time.Millisecond)
		if err == nil {
			return &fsConnUnix{UnixConn: conn.(*net.UnixConn)}, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the file helper's socket is not answering at %s: %w", sock, lastErr)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// fsConnUnix is the socket transport: one *net.UnixConn, exchanged
// frames serialized on it (a unix conn is not safe for concurrent
// request/response from several goroutines — file ops on one handle
// queue behind each other, like the pty/exec env rule).
type fsConnUnix struct {
	*net.UnixConn
	mu sync.Mutex
}

// exchange sends one frame and waits for its answer, bounded by the ctx
// deadline (the unix conn honors read/write deadlines natively).
func (c *fsConnUnix) exchange(ctx context.Context, req fshelp.Frame) (fshelp.Frame, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(d)
		defer c.SetDeadline(time.Time{})
	}
	if err := req.Encode(c); err != nil {
		return fshelp.Frame{}, err
	}
	return fshelp.Decode(c)
}

func (c *fsConnUnix) close() {
	_ = c.UnixConn.Close()
}

// fsUnitDown stops the helper unit (best effort — the container's
// teardown kills it with the machine either way).
func (b *linuxBackend) fsUnitDown(ctx context.Context, handle string) {
	ctx2, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, _, _, _ = b.run(ctx2, "", "systemd-run", "-M", b.machineName(handle), "--wait", "--quiet",
		"sh", "-c", "systemctl stop "+fsUnitName+" 2>/dev/null; true")
}
