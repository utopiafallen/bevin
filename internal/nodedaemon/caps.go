// caps.go — the capability handlers: status (presence), shortcuts, launch,
// app (the connector proxy), and file (the working-directory file surface).
// Each handler validates its own arguments (a bad argument is a STRUCTURED
// result back to the agent, never a crash) and honors its ctx (the
// node-side timeout).
package nodedaemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/utopiafallen/bevin/internal/nodeproto"
)

// maxProcs caps the status process list (the agent's view, not a dump).
const maxProcs = 100

// maxReadBytes caps a file read (the agent narrows with offset/limit).
const maxReadBytes = 256 * 1024

// maxWriteBytes caps a file write.
const maxWriteBytes = 8 * 1024 * 1024

// connectorInfoTimeout bounds a /bevin/info ping (presence liveness).
const connectorInfoTimeout = 5 * time.Second

// defaultCaps is what the node requests when the user passes no -caps:
// everything this platform can ACTUALLY serve (screen is absent where the
// build has no capture path — the node is the authority on its grants, so
// it should not advertise a capability it would refuse). Pure in
// screenOK so it's testable off-platform.
func defaultCaps(screenOK bool) []string {
	out := make([]string, 0, len(nodeproto.AllCaps))
	for _, c := range nodeproto.AllCaps {
		if c == nodeproto.CapScreen && !screenOK {
			continue
		}
		out = append(out, c)
	}
	return out
}

// FilterCapsForRequest resolves the pairing cap request: empty = the
// platform's full default set (the flag's documented "default: all" — all
// the platform can serve), otherwise the filtered requested set.
func FilterCapsForRequest(caps []string) []string {
	if len(caps) == 0 {
		caps = defaultCaps(screenSupported())
	}
	return nodeproto.FilterCaps(caps)
}

// capStatus answers {filter?} with the machine's picture: the (filtered,
// capped) process list, the connector liveness (a /bevin/info ping each),
// and the launch shortcuts.
func (d *Daemon) capStatus(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	var a struct {
		Filter string `json:"filter"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, fmt.Errorf("bad args: %v", err)
		}
	}
	procs := listProcs(a.Filter)
	if len(procs) > maxProcs {
		procs = procs[:maxProcs]
	}
	conns := []nodeproto.Connector{}
	for _, c := range d.connectors() {
		ec := nodeproto.Connector{Name: c.Name, Port: c.Port}
		if d.pingConnector(ctx, c, &ec) {
			ec.Up = true
		}
		conns = append(conns, ec)
	}
	sc, _ := loadShortcuts(d.dir)
	shorts := make([]nodeproto.Shortcut, 0, len(sc))
	for _, s := range sc {
		shorts = append(shorts, nodeproto.Shortcut{Name: s.Name, Command: s.Command})
	}
	host, _ := os.Hostname()
	_ = host
	return json.Marshal(map[string]any{
		"os":         runtime.GOOS,
		"hostname":   host,
		"arch":       runtime.GOARCH,
		"procs":      procs,
		"connectors": conns,
		"shortcuts":  shorts,
	})
}

// presence is the status snapshot: pushed at session start + every 60 s
// (the devices page's "what's on the machine right now") — the same data
// the status capability returns.
func (d *Daemon) presence() (*nodeproto.Presence, error) {
	procs := listProcs("")
	if len(procs) > maxProcs {
		procs = procs[:maxProcs]
	}
	conns := []nodeproto.Connector{}
	for _, c := range d.connectors() {
		ec := nodeproto.Connector{Name: c.Name, Port: c.Port}
		pctx, cancel := context.WithTimeout(context.Background(), connectorInfoTimeout)
		up := d.pingConnector(pctx, c, &ec)
		cancel()
		if up {
			ec.Up = true
		}
		conns = append(conns, ec)
	}
	sc, err := loadShortcuts(d.dir)
	if err != nil {
		return nil, err
	}
	shorts := make([]nodeproto.Shortcut, 0, len(sc))
	for _, s := range sc {
		shorts = append(shorts, nodeproto.Shortcut{Name: s.Name, Command: s.Command})
	}
	return &nodeproto.Presence{Procs: procs, Connectors: conns, Shortcuts: shorts}, nil
}

// capShortcuts is the launch-shortcut CRUD (the agent MAY add — the settled
// design; the oversight surface is the devices page + these local files).
func (d *Daemon) capShortcuts(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	var a struct {
		Op      string `json:"op"`
		Name    string `json:"name"`
		Command string `json:"command"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, fmt.Errorf("bad args: %v", err)
	}
	sc, err := loadShortcuts(d.dir)
	if err != nil {
		return nil, err
	}
	switch a.Op {
	case "list":
		out := make([]nodeproto.Shortcut, 0, len(sc))
		for _, s := range sc {
			out = append(out, nodeproto.Shortcut{Name: s.Name, Command: s.Command})
		}
		return json.Marshal(map[string]any{"shortcuts": out})
	case "add":
		if a.Name = trimShortcutName(a.Name); a.Name == "" || len(a.Name) > 32 {
			return nil, errors.New("shortcut name must be 1-32 characters")
		}
		if strings.TrimSpace(a.Command) == "" {
			return nil, errors.New("shortcut command is required")
		}
		for _, s := range sc {
			if s.Name == a.Name {
				return nil, fmt.Errorf("shortcut %q already exists (remove it first)", a.Name)
			}
		}
		sc = append(sc, Shortcut{Name: a.Name, Command: a.Command})
		if err := saveShortcuts(d.dir, sc); err != nil {
			return nil, err
		}
		list := make([]nodeproto.Shortcut, 0, len(sc))
		for _, s := range sc {
			list = append(list, nodeproto.Shortcut{Name: s.Name, Command: s.Command})
		}
		return json.Marshal(map[string]any{"shortcuts": list})
	case "remove":
		var out []Shortcut
		removed := false
		for _, s := range sc {
			if s.Name == a.Name {
				removed = true
				continue
			}
			out = append(out, s)
		}
		if !removed {
			return nil, fmt.Errorf("no shortcut named %q", a.Name)
		}
		sc = out
		if err := saveShortcuts(d.dir, sc); err != nil {
			return nil, err
		}
		list := make([]nodeproto.Shortcut, 0, len(sc))
		for _, s := range sc {
			list = append(list, nodeproto.Shortcut{Name: s.Name, Command: s.Command})
		}
		return json.Marshal(map[string]any{"shortcuts": list})
	default:
		return nil, fmt.Errorf("op must be list, add, or remove (got %q)", a.Op)
	}
}

// capLaunch runs one shortcut DETACHED (the machine keeps running after
// the call returns; the launch line goes to the audit log).
func (d *Daemon) capLaunch(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	var a struct {
		Shortcut string `json:"shortcut"`
		Args     string `json:"args"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, fmt.Errorf("bad args: %v", err)
	}
	sc, err := loadShortcuts(d.dir)
	if err != nil {
		return nil, err
	}
	var found *Shortcut
	for i := range sc {
		if sc[i].Name == a.Shortcut {
			found = &sc[i]
			break
		}
	}
	if found == nil {
		names := make([]string, 0, len(sc))
		for _, s := range sc {
			names = append(names, s.Name)
		}
		return nil, fmt.Errorf("no shortcut named %q (available: %s)", a.Shortcut, strings.Join(names, ", "))
	}
	cmdline := found.Command
	if found.Template != "" {
		cmdline = found.Template
	}
	cmdline = strings.ReplaceAll(cmdline, "{args}", a.Args)
	if strings.TrimSpace(cmdline) == "" {
		return nil, errors.New("empty command line")
	}
	pid, err := spawnDetached(ctx, cmdline)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"pid": pid, "shortcut": found.Name})
}

// capApp proxies one call to a loopback app connector (the standardized
// interface: POST /bevin/invoke). The connector's {ok, result|error}
// envelope is unwrapped into the res frame (the agent sees the result or
// the error directly).
func (d *Daemon) capApp(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	var a struct {
		Connector  string          `json:"connector"`
		Capability string          `json:"capability"`
		Args       json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, fmt.Errorf("bad args: %v", err)
	}
	if a.Capability == "" {
		return nil, errors.New("capability is required")
	}
	c := d.findConnector(a.Connector)
	if c == nil {
		names := []string{}
		for _, x := range d.connectors() {
			names = append(names, x.Name)
		}
		return nil, fmt.Errorf("no connector named %q (configured: %s)", a.Connector, strings.Join(names, ", "))
	}
	body, _ := json.Marshal(map[string]any{"capability": a.Capability, "args": a.Args})
	client := &http.Client{Timeout: 0} // the node-side timeout (ctx) bounds this
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/bevin/invoke", c.Port), strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("connector %q unreachable: %v", c.Name, err)
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, maxWriteBytes))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("connector %q error (HTTP %d): %s", c.Name, resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	var env struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal(rb, &env); err != nil {
		return nil, fmt.Errorf("connector %q returned a non-envelope body: %s", c.Name, trimForError(rb))
	}
	if !env.OK {
		return nil, fmt.Errorf("connector %q: %s", c.Name, env.Error)
	}
	if env.Result == nil {
		env.Result = json.RawMessage(`{}`)
	}
	return env.Result, nil
}

// capFile is the working-directory file surface (read/write/list). Every
// path is containment-checked against the working directories (the
// device_file tool's guard against the agent straying — not a sandbox:
// launch shortcuts and connectors run as the user with full access).
// Writes are chunk-addressed: offset 0 truncates/creates
// (the whole-file write); a positive offset writes a chunk at that byte
// position without truncating, so a large file arrives as a sequence of
// offset writes (the push path — each chunk stays under the per-write
// cap, the file is built up on the device).
func (d *Daemon) capFile(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	var a struct {
		Op      string `json:"op"`
		Path    string `json:"path"`
		Offset  int64  `json:"offset"`
		Limit   int64  `json:"limit"`
		Content string `json:"content"` // text (or base64 when b64 is true)
		B64     bool   `json:"b64"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, fmt.Errorf("bad args: %v", err)
	}
	if a.Op == "" {
		return nil, errors.New("op is required (read, write, list)")
	}
	wd, err := loadWorkingDirs(d.dir)
	if err != nil {
		return nil, err
	}
	if len(wd.Dirs) == 0 {
		return nil, errors.New("no working directories configured on this device (files.json is empty — add directories in the device's Working directories panel)")
	}
	p, err := resolveContained(wd.Dirs, a.Path)
	if err != nil {
		return nil, err
	}
	switch a.Op {
	case "read":
		if a.Offset < 0 {
			return nil, errors.New("offset must be >= 0")
		}
		limit := a.Limit
		if limit <= 0 {
			limit = maxReadBytes
		}
		if limit > maxReadBytes {
			return nil, fmt.Errorf("limit exceeds the %d byte read cap", maxReadBytes)
		}
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return nil, err
		}
		if a.Limit <= 0 && st.Size() > maxReadBytes {
			// A whole-file read (no limit given) is capped; an explicit
			// limit within the cap is a chunk read — the pull path
			// reads large files chunk by chunk starting at offset 0.
			return nil, fmt.Errorf("file is %d bytes — exceeds the %d byte read cap; narrow with offset/limit", st.Size(), maxReadBytes)
		}
		if _, err := f.Seek(a.Offset, io.SeekStart); err != nil {
			return nil, err
		}
		buf := make([]byte, limit)
		n, err := io.ReadFull(f, buf)
		if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
			return nil, err
		}
		buf = buf[:n]
		if isUTF8(buf) {
			return json.Marshal(map[string]any{"text": string(buf), "size": st.Size(), "offset": a.Offset, "truncated": a.Offset+int64(n) < st.Size()})
		}
		return json.Marshal(map[string]any{"b64": base64.StdEncoding.EncodeToString(buf), "size": st.Size(), "offset": a.Offset, "truncated": a.Offset+int64(n) < st.Size()})
	case "write":
		var data []byte
		if a.B64 {
			data, err = base64.StdEncoding.DecodeString(a.Content)
		} else {
			data = []byte(a.Content)
		}
		if err != nil {
			return nil, fmt.Errorf("bad content: %v", err)
		}
		if a.Offset < 0 {
			return nil, errors.New("offset must be >= 0")
		}
		if len(data) > maxWriteBytes {
			return nil, fmt.Errorf("content exceeds the %d byte write cap", maxWriteBytes)
		}
		if a.Offset == 0 {
			if err := os.WriteFile(p, data, 0o600); err != nil {
				return nil, err
			}
			return json.Marshal(map[string]any{"bytes": len(data), "offset": int64(0), "total": int64(len(data))})
		}
		// Chunk write: seek + write, no truncate — the caller streams
		// chunks in offset order and the file accumulates. A gap past
		// EOF zero-fills (the pusher writes sequentially, so none).
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if _, err := f.Seek(a.Offset, io.SeekStart); err != nil {
			return nil, err
		}
		if _, err := f.Write(data); err != nil {
			return nil, err
		}
		st, err := f.Stat()
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"bytes": len(data), "offset": a.Offset, "total": st.Size()})
	case "list":
		entries, err := os.ReadDir(p)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			out = append(out, map[string]any{"name": e.Name(), "dir": e.IsDir()})
		}
		return json.Marshal(map[string]any{"entries": out})
	default:
		return nil, fmt.Errorf("op must be read, write, or list (got %q)", a.Op)
	}
}

// capWorkingDirs edits files.json (the file capability's working
// directories) — the devices page's oversight surface for it. It writes
// the policy file directly, bypassing the containment check capFile
// enforces: the WS session is pairing-signed, so this is the user
// speaking, not the agent escaping the boundary. capFile re-reads
// files.json per call, so an edit takes effect immediately.
func (d *Daemon) capWorkingDirs(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	var a struct {
		Op  string `json:"op"`
		Dir string `json:"dir"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, fmt.Errorf("bad args: %v", err)
	}
	wd, err := loadWorkingDirs(d.dir)
	if err != nil {
		return nil, err
	}
	switch a.Op {
	case "list":
		if wd.Dirs == nil {
			wd.Dirs = []string{}
		}
		return json.Marshal(map[string]any{"dirs": wd.Dirs})
	case "add":
		dir := filepath.Clean(strings.TrimSpace(a.Dir))
		if dir == "" || !filepath.IsAbs(dir) {
			return nil, errors.New("dir must be a non-empty absolute path")
		}
		for _, existing := range wd.Dirs {
			if filepath.Clean(existing) == dir {
				return nil, fmt.Errorf("dir %q is already a working directory", dir)
			}
		}
		wd.Dirs = append(wd.Dirs, dir)
		if err := saveWorkingDirs(d.dir, wd); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"dirs": wd.Dirs})
	case "remove":
		dir := filepath.Clean(strings.TrimSpace(a.Dir))
		var out []string
		removed := false
		for _, existing := range wd.Dirs {
			if filepath.Clean(existing) == dir {
				removed = true
				continue
			}
			out = append(out, existing)
		}
		if !removed {
			return nil, fmt.Errorf("no such working directory %q", dir)
		}
		wd.Dirs = out
		if err := saveWorkingDirs(d.dir, wd); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"dirs": wd.Dirs})
	default:
		return nil, fmt.Errorf("op must be list, add, or remove (got %q)", a.Op)
	}
}

// capScreen captures the display at NATIVE resolution (no downscaling — the
// settled decision) and returns PNG bytes (the 64 MiB hard cap is enforced
// in the platform capture path).
func (d *Daemon) capScreen(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	png, w, h, err := captureScreen(ctx)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"mime": "image/png",
		"w":    w,
		"h":    h,
		"b64":  base64.StdEncoding.EncodeToString(png),
	})
}

// --- helpers ---------------------------------------------------------------

func (d *Daemon) connectors() []Connector {
	c, _ := loadConnectors(d.dir)
	return c
}

func (d *Daemon) findConnector(name string) *Connector {
	for i := range d.connectors() {
		if d.connectors()[i].Name == name {
			c := d.connectors()[i]
			return &c
		}
	}
	return nil
}

// pingConnector pings /bevin/info and fills the presence entry.
func (d *Daemon) pingConnector(ctx context.Context, c Connector, out *nodeproto.Connector) bool {
	client := &http.Client{Timeout: connectorInfoTimeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/bevin/info", c.Port), nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false
	}
	var info struct {
		Protocol     int      `json:"protocol"`
		Name         string   `json:"name"`
		Version      string   `json:"version"`
		App          string   `json:"app"`
		Capabilities []string `json:"capabilities"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if json.Unmarshal(b, &info) != nil {
		return false
	}
	out.App = info.App
	out.Capabilities = info.Capabilities
	return true
}

// resolveContained maps a requested path into a working directory
// (abs + clean + separator-boundary prefix check; ".." is dead once
// cleaned). Containment is decided on the REAL path: the existing
// prefix is symlink-resolved (junctions included) and re-checked, so a
// link inside a working directory pointing outside does not escape.
// This is a guard against the agent straying, not a sandbox — the
// returned path is the lexical one; only the containment decision
// uses the real path.
func resolveContained(dirs []string, p string) (string, error) {
	if strings.TrimSpace(p) == "" || strings.ContainsRune(p, 0) {
		return "", errors.New("path must be a non-empty path without NUL")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("bad path: %v", err)
	}
	abs = filepath.Clean(abs)
	real, err := realPath(abs)
	if err != nil {
		return "", fmt.Errorf("bad path: %v", err)
	}
	for _, dir := range dirs {
		root, err := filepath.Abs(dir)
		if err != nil {
			continue
		}
		root = filepath.Clean(root)
		rootReal, err := realPath(root)
		if err != nil {
			rootReal = root
		}
		if real == rootReal || strings.HasPrefix(real, rootReal+string(filepath.Separator)) {
			return abs, nil
		}
	}
	return "", fmt.Errorf("path is outside the device's working directories (dirs: %s)", strings.Join(dirs, ", "))
}

// realPath resolves the existing prefix of p through symlinks and
// re-appends the non-existent remainder, so a not-yet-created file
// under a linked directory still resolves to its real location.
func realPath(p string) (string, error) {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r, nil
	}
	var rest []string
	cur := p
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing ancestor for %q", p)
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
		if _, err := os.Stat(cur); err == nil {
			break
		}
	}
	r, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", err
	}
	for _, part := range rest {
		r = filepath.Join(r, part)
	}
	return filepath.Clean(r), nil
}

func trimForError(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

func isUTF8(b []byte) bool {
	// A rune-count comparison misclassifies binary: a valid multi-byte
	// sequence merges two bytes into one rune (count < bytes) while an
	// invalid byte becomes one U+FFFD (count == bytes), so arbitrary
	// binary can pass as text — and JSON then corrupts it. Validate
	// properly: a read is text only when the bytes are valid UTF-8.
	return utf8.Valid(b)
}

func trimShortcutName(name string) string {
	out := make([]rune, 0, len(name))
	for _, r := range name {
		if r >= 32 && r != 127 {
			out = append(out, r)
		}
	}
	return string(out)
}
