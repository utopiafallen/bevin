package nodedaemon

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/nodeproto"
)

// pairDaemon runs a full pairing against a fake server (httptest) and
// returns the resulting daemon (its state is saved to dir).
func pairDaemon(t *testing.T, dir string, wantPub *ed25519.PublicKey) *Daemon {
	t.Helper()
	var gotPub []byte
	var gotCode, gotName string
	var gotCaps []string
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/devices/pair" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Code   string   `json:"code"`
			Name   string   `json:"name"`
			Caps   []string `json:"caps"`
			PubKey string   `json:"pubkey"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotCode, gotName, gotCaps = req.Code, req.Name, req.Caps
		gotPub, _ = base64.StdEncoding.DecodeString(req.PubKey)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"node_id":       "node-test-1",
			"server_pubkey": base64.StdEncoding.EncodeToString(fakeServerPub(t)),
			"base_uri":      ts.URL,
		})
	}))
	t.Cleanup(ts.Close)
	d, err := StartPairing(ts.URL, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Pair(context.Background(), "the-code", "studio", []string{nodeproto.CapStatus, nodeproto.CapShortcuts, nodeproto.CapFile, nodeproto.CapWorkingDirs, "bogus"}); err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if gotCode != "the-code" || gotName != "studio" {
		t.Fatalf("pair request = (%q, %q)", gotCode, gotName)
	}
	if len(gotCaps) != 4 { // "bogus" filtered
		t.Fatalf("caps = %v, want 3 filtered", gotCaps)
	}
	// The registered public key is the daemon's real key (the handshake
	// will verify against it).
	priv, pub, err := d.st.Keypair()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotPub, pub) {
		t.Fatal("the registered public key does not match the daemon's keypair")
	}
	_ = priv
	return d
}

func fakeServerPub(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func mustStateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func dispatch(d *Daemon, cap string, args any) *nodeproto.Res {
	b, _ := json.Marshal(args)
	return d.dispatch(context.Background(), &nodeproto.Cmd{T: nodeproto.TypeCmd, ID: "t-1", Cap: cap, Args: b})
}

// TestMask: the node enforces its own granted mask (the machine is the
// authority — an ungranted cap is refused even if the server sent it).
func TestMask(t *testing.T) {
	d := pairDaemon(t, mustStateDir(t), nil)
	res := dispatch(d, nodeproto.CapScreen, map[string]any{}) // screen not in the mask
	if res.OK || !strings.Contains(res.Error, "not granted") {
		t.Fatalf("ungranted cap passed the mask: %+v", res)
	}
	res = dispatch(d, nodeproto.CapStatus, map[string]any{})
	if !res.OK {
		t.Fatalf("granted cap refused: %+v", res)
	}
	var status struct {
		OS string `json:"os"`
	}
	if err := json.Unmarshal(res.Result, &status); err != nil || status.OS == "" {
		t.Fatalf("bad status result: %s (%v)", res.Result, err)
	}
}

// TestShortcutsCRUD: add/list/remove round-trip through the node's local
// store (the agent MAY add — the design's settled rule).
func TestShortcutsCRUD(t *testing.T) {
	d := pairDaemon(t, mustStateDir(t), nil)
	res := dispatch(d, nodeproto.CapShortcuts, map[string]any{"op": "add", "name": "blender", "command": `C:\blender\blender.exe {args}`})
	if !res.OK {
		t.Fatalf("add: %+v", res)
	}
	res = dispatch(d, nodeproto.CapShortcuts, map[string]any{"op": "list"})
	if !res.OK || !strings.Contains(string(res.Result), "blender") {
		t.Fatalf("list: %s", res.Result)
	}
	// Duplicate add is refused (a structured error, not silent).
	res = dispatch(d, nodeproto.CapShortcuts, map[string]any{"op": "add", "name": "blender", "command": "x"})
	if res.OK {
		t.Fatal("duplicate shortcut accepted")
	}
	// Remove works; remove-again is a structured error.
	res = dispatch(d, nodeproto.CapShortcuts, map[string]any{"op": "remove", "name": "blender"})
	if !res.OK {
		t.Fatalf("remove: %+v", res)
	}
	res = dispatch(d, nodeproto.CapShortcuts, map[string]any{"op": "remove", "name": "blender"})
	if res.OK || !strings.Contains(res.Error, "no shortcut") {
		t.Fatalf("remove missing: %+v", res)
	}
}

// TestWorkingDirsCRUD: list/add/remove round-trip through files.json (the
// devices page's working-directories editor). Absolute paths only; duplicates and
// removes of missing dirs are structured errors.
func TestWorkingDirsCRUD(t *testing.T) {
	dir := mustStateDir(t)
	d := pairDaemon(t, dir, nil)
	res := dispatch(d, nodeproto.CapWorkingDirs, map[string]any{"op": "list"})
	if !res.OK || !strings.Contains(string(res.Result), `"dirs":[]`) {
		t.Fatalf("list empty: %s (%+v)", res.Result, res.Error)
	}
	// Relative paths are refused (they would resolve against the node's
	// working directory, not a fixed boundary).
	res = dispatch(d, nodeproto.CapWorkingDirs, map[string]any{"op": "add", "dir": "relative/path"})
	if res.OK {
		t.Fatal("relative dir accepted")
	}
	res = dispatch(d, nodeproto.CapWorkingDirs, map[string]any{"op": "add", "dir": `C:\Users\x\data`})
	if !res.OK {
		t.Fatalf("add: %+v", res)
	}
	res = dispatch(d, nodeproto.CapWorkingDirs, map[string]any{"op": "add", "dir": `C:\Users\x\data`})
	if res.OK {
		t.Fatal("duplicate dir accepted")
	}
	res = dispatch(d, nodeproto.CapWorkingDirs, map[string]any{"op": "list"})
	var listed struct {
		Dirs []string `json:"dirs"`
	}
	if !res.OK || json.Unmarshal(res.Result, &listed) != nil || len(listed.Dirs) != 1 || listed.Dirs[0] != `C:\Users\x\data` {
		t.Fatalf("list: %s", res.Result)
	}
	// The file on disk reflects the change (capFile reads it per call).
	fp, err := loadWorkingDirs(dir)
	if err != nil || len(fp.Dirs) != 1 || fp.Dirs[0] != `C:\Users\x\data` {
		t.Fatalf("files.json on disk: %+v (%v)", fp, err)
	}
	res = dispatch(d, nodeproto.CapWorkingDirs, map[string]any{"op": "remove", "dir": `C:\Users\x\data`})
	if !res.OK {
		t.Fatalf("remove: %+v", res)
	}
	res = dispatch(d, nodeproto.CapWorkingDirs, map[string]any{"op": "remove", "dir": `C:\Users\x\data`})
	if res.OK || !strings.Contains(res.Error, "no such working directory") {
		t.Fatalf("remove missing: %+v", res)
	}
}

// TestDefaultCaps: no -caps flag = everything the platform can serve
// (screen absent where the build has no capture path).
func TestDefaultCaps(t *testing.T) {
	full := defaultCaps(true)
	if len(full) != len(nodeproto.AllCaps) {
		t.Fatalf("defaultCaps(true) = %v, want all %d caps", full, len(nodeproto.AllCaps))
	}
	noScreen := defaultCaps(false)
	for _, c := range noScreen {
		if c == nodeproto.CapScreen {
			t.Fatal("screen offered where the build has no capture path")
		}
	}
	if len(noScreen) != len(nodeproto.AllCaps)-1 {
		t.Fatalf("defaultCaps(false) = %v, want all but screen", noScreen)
	}
	// An explicit request still filters (bogus dropped, order kept).
	got := FilterCapsForRequest([]string{"bogus", nodeproto.CapFile, nodeproto.CapFile})
	if len(got) != 1 || got[0] != nodeproto.CapFile {
		t.Fatalf("FilterCapsForRequest = %v", got)
	}
}

// TestFileContainment: the file surface refuses paths outside the
// working directories (the device_file tool's guard against straying).
func TestFileContainment(t *testing.T) {
	dir := mustStateDir(t)
	d := pairDaemon(t, dir, nil)
	// Configure the working directories (files.json) — one real directory.
	allowed := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "files.json"), []byte(`{"dirs":[`+jsonQuote(allowed)+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A read INSIDE the working directories works.
	p := filepath.Join(allowed, "note.txt")
	if err := os.WriteFile(p, []byte("hello device"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := dispatch(d, nodeproto.CapFile, map[string]any{"op": "read", "path": p})
	if !res.OK || !strings.Contains(string(res.Result), "hello device") {
		t.Fatalf("read inside working directories: %s (%+v)", res.Result, res.Error)
	}
	// A read OUTSIDE is refused.
	res = dispatch(d, nodeproto.CapFile, map[string]any{"op": "read", "path": "/etc/passwd"})
	if res.OK || !strings.Contains(res.Error, "outside") {
		t.Fatalf("read outside working directories: %s", res.Result)
	}
	// A path-escape (.. out of the allowed dir) is refused.
	escape := filepath.Join(allowed, "..", "sibling.txt")
	res = dispatch(d, nodeproto.CapFile, map[string]any{"op": "read", "path": escape})
	if res.OK {
		t.Fatalf("path escape accepted: %s", res.Result)
	}
	// A write INSIDE works.
	res = dispatch(d, nodeproto.CapFile, map[string]any{"op": "write", "path": filepath.Join(allowed, "out.txt"), "content": "written"})
	if !res.OK {
		t.Fatalf("write inside working directories: %+v", res)
	}
}

// TestResolveContained: the containment decision, including the
// separator-boundary trap (a sibling sharing a prefix) and a symlink
// inside a working directory pointing outside it.
func TestResolveContained(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	// Sibling sharing a lexical prefix: root + "-sibling" must not match.
	sibling := root + "-sibling"
	if err := os.MkdirAll(sibling, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveContained([]string{root}, filepath.Join(sibling, "x.txt")); err == nil {
		t.Fatal("sibling prefix accepted")
	}
	// A plain nested path is fine, and so is a not-yet-created one.
	if _, err := resolveContained([]string{root}, filepath.Join(root, "sub", "new.txt")); err != nil {
		t.Fatalf("nested new path: %v", err)
	}
	// Empty path must not silently resolve to the process cwd.
	if _, err := resolveContained([]string{root}, ""); err == nil {
		t.Fatal("empty path accepted")
	}
	// Symlink inside the working directory pointing outside it.
	link := filepath.Join(root, "escape")
	if err := os.Symlink(other, link); err != nil {
		t.Skipf("symlink creation unavailable here: %v", err)
	}
	if _, err := resolveContained([]string{root}, filepath.Join(link, "secret.txt")); err == nil {
		t.Fatal("symlink escape accepted")
	}
}

// TestEnsureStateWorkingDir: the state dir lands in files.json on
// startup, exactly once, without dropping existing entries.
func TestEnsureStateWorkingDir(t *testing.T) {
	dir := t.TempDir()
	if err := ensureStateWorkingDir(dir); err != nil {
		t.Fatal(err)
	}
	wd, err := loadWorkingDirs(dir)
	if err != nil || len(wd.Dirs) != 1 || filepath.Clean(wd.Dirs[0]) != filepath.Clean(dir) {
		t.Fatalf("after ensure: %+v (%v)", wd, err)
	}
	// Idempotent, and an existing entry survives.
	existing, _ := json.Marshal(map[string]any{"dirs": []string{filepath.Join(dir, "extra")}})
	if err := os.WriteFile(filepath.Join(dir, "files.json"), existing, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureStateWorkingDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := ensureStateWorkingDir(dir); err != nil {
		t.Fatal(err)
	}
	wd, err = loadWorkingDirs(dir)
	if err != nil || len(wd.Dirs) != 2 {
		t.Fatalf("after second ensure: %+v (%v)", wd, err)
	}
}

// TestFileWriteOffset: chunked writes build a file in offset order —
// offset 0 truncates/creates, a positive offset appends at that byte
// position without truncating. The push path streams a large file as
// offset chunks, each under the per-write cap.
func TestFileWriteOffset(t *testing.T) {
	dir := mustStateDir(t)
	d := pairDaemon(t, dir, nil)
	allowed := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "files.json"), []byte(`{"dirs":[`+jsonQuote(allowed)+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(allowed, "chunked.bin")
	// First chunk at offset 0 (creates + truncates).
	res := dispatch(d, nodeproto.CapFile, map[string]any{"op": "write", "path": p, "content": "hello"})
	if !res.OK {
		t.Fatalf("write offset 0: %+v", res)
	}
	var wr struct {
		Bytes  int   `json:"bytes"`
		Offset int64 `json:"offset"`
		Total  int64 `json:"total"`
	}
	if err := json.Unmarshal(res.Result, &wr); err != nil || wr.Bytes != 5 || wr.Offset != 0 || wr.Total != 5 {
		t.Fatalf("offset-0 result = %s (%v), want bytes=5 offset=0 total=5", res.Result, err)
	}
	// Second chunk at offset 5 (base64, as the push path sends it).
	res = dispatch(d, nodeproto.CapFile, map[string]any{"op": "write", "path": p, "offset": 5, "b64": true, "content": base64.StdEncoding.EncodeToString([]byte(" world"))})
	if !res.OK {
		t.Fatalf("write offset 5: %+v", res)
	}
	if err := json.Unmarshal(res.Result, &wr); err != nil || wr.Total != 11 {
		t.Fatalf("offset-5 result = %s (%v), want total=11", res.Result, err)
	}
	got, err := os.ReadFile(p)
	if err != nil || string(got) != "hello world" {
		t.Fatalf("chunked file = %q (%v), want %q", got, err, "hello world")
	}
	// A fresh offset-0 write truncates the accumulated file.
	res = dispatch(d, nodeproto.CapFile, map[string]any{"op": "write", "path": p, "content": "yz"})
	if !res.OK {
		t.Fatalf("re-write offset 0: %+v", res)
	}
	if got, _ := os.ReadFile(p); string(got) != "yz" {
		t.Fatalf("after offset-0 rewrite = %q, want %q", got, "yz")
	}
	// A negative offset is refused.
	res = dispatch(d, nodeproto.CapFile, map[string]any{"op": "write", "path": p, "offset": -1, "content": "x"})
	if res.OK {
		t.Fatal("negative offset accepted")
	}
}

// TestFileReadChunkedLarge: a file over the read cap is still readable in
// explicit offset/limit chunks (the pull path) — only an uncapped
// whole-file read is refused.
func TestFileReadChunkedLarge(t *testing.T) {
	dir := mustStateDir(t)
	d := pairDaemon(t, dir, nil)
	allowed := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "files.json"), []byte(`{"dirs":[`+jsonQuote(allowed)+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	want := make([]byte, maxReadBytes+10)
	for i := range want {
		want[i] = byte(i)
	}
	p := filepath.Join(allowed, "big.bin")
	if err := os.WriteFile(p, want, 0o600); err != nil {
		t.Fatal(err)
	}
	// First chunk at offset 0 with an explicit limit: allowed.
	res := dispatch(d, nodeproto.CapFile, map[string]any{"op": "read", "path": p, "offset": 0, "limit": maxReadBytes})
	if !res.OK {
		t.Fatalf("chunked read at offset 0: %+v", res)
	}
	var first struct {
		B64       string `json:"b64"`
		Size      int64  `json:"size"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal(res.Result, &first); err != nil || len(first.B64) == 0 || first.Size != int64(len(want)) || !first.Truncated {
		t.Fatalf("first chunk: b64_len=%d size=%d truncated=%v err=%v, want b64 + size %d + truncated", len(first.B64), first.Size, first.Truncated, err, len(want))
	}
	if raw, err := base64.StdEncoding.DecodeString(first.B64); err != nil || len(raw) != maxReadBytes || string(raw) != string(want[:maxReadBytes]) {
		t.Fatalf("first chunk bytes differ (%v)", err)
	}
	// Tail chunk at the cap offset: the remaining 10 bytes (ASCII, so
	// the node returns them as text — a pull must accept both forms).
	res = dispatch(d, nodeproto.CapFile, map[string]any{"op": "read", "path": p, "offset": maxReadBytes, "limit": maxReadBytes})
	if !res.OK {
		t.Fatalf("tail chunk: %+v", res)
	}
	var tail struct {
		Text      string `json:"text"`
		B64       string `json:"b64"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal(res.Result, &tail); err != nil || tail.Truncated {
		t.Fatalf("tail = %s (%v), want untruncated", res.Result, err)
	}
	var raw []byte
	if tail.B64 != "" {
		raw, _ = base64.StdEncoding.DecodeString(tail.B64)
	} else {
		raw = []byte(tail.Text)
	}
	if string(raw) != string(want[maxReadBytes:]) {
		t.Fatalf("tail bytes differ")
	}
	// An uncapped whole-file read is still refused.
	res = dispatch(d, nodeproto.CapFile, map[string]any{"op": "read", "path": p})
	if res.OK || !strings.Contains(res.Error, "read cap") {
		t.Fatalf("whole-file read of a big file: %+v", res)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestEventPortAuth: the loopback event port requires the paired token
// (constant-time) and pushes into the daemon's event channel.
func TestEventPortAuth(t *testing.T) {
	d := pairDaemon(t, mustStateDir(t), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ep, err := d.startEventPort(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ep.close()
	url := fmt.Sprintf("http://127.0.0.1:%d/event", ep.ln.Addr().(*net.TCPAddr).Port)

	// No token at all → 401.
	r, err := http.Post(url, "application/json", bytes.NewReader([]byte(`{"kind":"job"}`)))
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %d, want 401", r.StatusCode)
	}
	// Wrong token → 401.
	r401, _ := http.NewRequest("POST", url, bytes.NewReader([]byte(`{"kind":"job"}`)))
	r401.Header.Set("Authorization", "Bearer wrong")
	rw, err := http.DefaultClient.Do(r401)
	if err != nil {
		t.Fatal(err)
	}
	rw.Body.Close()
	if rw.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d, want 401", rw.StatusCode)
	}
	// Right token + a job event → it lands in the daemon's channel.
	req, _ := http.NewRequest("POST", url, bytes.NewReader([]byte(`{"kind":"job","connector":"blender","capability":"render","job":"j1","summary":"done"}`)))
	req.Header.Set("Authorization", "Bearer "+d.st.EventToken)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusAccepted {
		t.Fatalf("good push: %d, want 202", r2.StatusCode)
	}
	select {
	case e := <-d.events:
		if e.Kind != nodeproto.EventJob || e.Job != "j1" {
			t.Fatalf("event = %+v", e)
		}
	default:
		t.Fatal("the pushed event did not reach the daemon's channel")
	}
	// A bogus kind is refused (connectors can't invent event types).
	req3, _ := http.NewRequest("POST", url, bytes.NewReader([]byte(`{"kind":"warp"}`)))
	req3.Header.Set("Authorization", "Bearer "+d.st.EventToken)
	r3, _ := http.DefaultClient.Do(req3)
	r3.Body.Close()
	if r3.StatusCode != http.StatusBadRequest {
		t.Fatalf("bogus kind: %d, want 400", r3.StatusCode)
	}
}

// TestCorruptState: a corrupt state file is a loud error (a silently
// regenerated identity would orphan the pairing).
func TestCorruptState(t *testing.T) {
	dir := mustStateDir(t)
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"node_id":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(dir, false); err == nil {
		t.Fatal("New accepted a corrupt state file")
	}
}

// TestAuditLog: every dispatched command appends an audit line (the local
// action log — the oversight record).
func TestAuditLog(t *testing.T) {
	dir := mustStateDir(t)
	d := pairDaemon(t, dir, nil)
	dispatch(d, nodeproto.CapStatus, map[string]any{})
	b, err := os.ReadFile(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatalf("audit log missing: %v", err)
	}
	if !strings.Contains(string(b), `"cap":"status"`) {
		t.Fatalf("audit log missing the status entry: %s", b)
	}
}
