package sandbox

// The data dir is a MAPPED DIRECTORY: the host path of the user's data
// dir IS the container's data mount (one directory, two views — the
// config maps UserDataDir(...) in as the container's data dir). File I/O
// on a data path therefore needs no container process at all — a host
// os call reads/writes the very file the container sees. That is what
// these do, for the paths that qualify: routing the same byte through an
// HCS guest process (CreateProcess + a PowerShell start + the exit
// notification) made a millisecond file write a sixty-second wedge when
// the container service was stressed (the design log's SANDBOX section —
// the edit_file "context deadline exceeded" incident).
//
// Paths OUTSIDE the data mount still ride the guest process (the rest of
// the container filesystem is not a host view — on windows it is layer
// storage the host does not present as a tree).

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// mapDataPath maps a container-absolute path under the container's data
// mount to the host path of the same file. The container path may be in
// either form the tools accept: the drive form (C:\data\..., any letter
// case — the container filesystem is case-insensitive) or the slash form
// (/data/... — resolved by the container against its current drive, the
// data mount's drive, so it is the same tree). ok=false: the path is
// elsewhere in the container.
func mapDataPath(containerDataDir, hostDataDir, containerPath string) (string, bool) {
	p := strings.ReplaceAll(containerPath, `\`, "/")
	pd := strings.ReplaceAll(containerDataDir, `\`, "/")
	rel := ""
	switch {
	// Drive form: <letter>:/... with the same drive+mount as the data
	// dir (case-insensitive).
	case len(p) > 2 && p[1] == ':' && p[2] == '/':
		if len(p) < len(pd) || !strings.EqualFold(p[:len(pd)], pd) {
			return "", false
		}
		rest := p[len(pd):]
		if rest != "" && rest[0] != '/' {
			return "", false // "C:/dataX/..." is not the "C:/data" mount
		}
		rel = strings.TrimPrefix(rest, "/")
	case !strings.Contains(p, ":") && strings.HasPrefix(p, "/"):
		// Slash form: the first segment is the mount's NAME (the data
		// dir's last segment — C:\data mounts the directory "data");
		// the container resolves it against the data mount's drive, so
		// it is the same tree.
		mount := pd[strings.LastIndex(pd, "/")+1:]
		if len(p) < 1+len(mount) || !strings.EqualFold(p[1:1+len(mount)], mount) {
			return "", false
		}
		rest := p[1+len(mount):]
		if rest != "" && !strings.HasPrefix(rest, "/") {
			return "", false // "/dataX/..." is not the "/data" mount
		}
		rel = strings.TrimPrefix(rest, "/")
	default:
		return "", false
	}
	if rel == "" {
		return filepath.Clean(hostDataDir), true
	}
	host := filepath.Join(filepath.Clean(hostDataDir), filepath.FromSlash(rel))
	// Containment (the tools Clean the path first, but the host must not
	// trust the container's spelling): the join may not escape the data
	// dir.
	clean := filepath.Clean(host)
	root := filepath.Clean(hostDataDir)
	if clean != root && !strings.HasPrefix(clean, root+string(os.PathSeparator)) {
		return "", false
	}
	return clean, true
}

// readFileHost reads the host-side file (a data-dir path's host form) and
// maps the OS errors to the sandbox's file errors. The CONTAINER path is
// what the messages carry — the caller never sees the host path.
func readFileHost(hostPath, containerPath string) ([]byte, error) {
	fi, err := os.Stat(hostPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrFileNotFound, containerPath)
		}
		return nil, fmt.Errorf("reading %s failed: %w", containerPath, err)
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("%w: %s", ErrIsDir, containerPath)
	}
	data, err := os.ReadFile(hostPath)
	if err != nil {
		return nil, fmt.Errorf("reading %s failed: %w", containerPath, err)
	}
	return data, nil
}

// writeFileAtomicHost atomically writes content at the host path (stage
// next to the destination + rename — a concurrent reader never observes
// a half-written file; the parent directory is created when missing).
// The staged name carries a fresh random suffix per write, like the
// guest script's.
func writeFileAtomicHost(hostPath string, content []byte) error {
	dir := filepath.Dir(hostPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating the parent directory: %w", err)
	}
	suffix, err := randomHex(8)
	if err != nil {
		return err
	}
	staged := hostPath + ".bevin-" + suffix
	if err := os.WriteFile(staged, content, 0o644); err != nil {
		return fmt.Errorf("staging the file: %w", err)
	}
	f, oerr := os.Open(staged)
	if oerr == nil {
		_ = f.Sync() // the bytes to disk before the rename makes them visible
		_ = f.Close()
	}
	if err := os.Rename(staged, hostPath); err != nil {
		_ = os.Remove(staged)
		return fmt.Errorf("moving the file into place: %w", err)
	}
	if d, derr := os.Open(dir); derr == nil {
		_ = d.Sync() // the rename's own directory entry
		_ = d.Close()
	}
	return nil
}
