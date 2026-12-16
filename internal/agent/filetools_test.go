package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/sandbox"
	"github.com/utopiafallen/bevin/internal/store"
)

// cpath returns the container-absolute form of a slash-separated path for
// the test's host platform (containerPath is platform-aware: /data/... on
// Linux, C:\data\... on Windows).
func cpath(p string) string {
	if runtime.GOOS == "windows" {
		return `C:\` + strings.ReplaceAll(strings.TrimPrefix(p, "/"), "/", `\`)
	}
	return p
}

// cpathJSON is cpath(p) escaped for a JSON string literal (the tool args
// are JSON — a raw backslash would be an invalid escape).
func cpathJSON(p string) string {
	return strings.ReplaceAll(cpath(p), `\`, `\\`)
}

// edit_file (container-scoped): the test matrix — container-absolute paths,
// edit exactness (unique match / near-miss / ambiguous / replace_all), the
// failure RESULTS (no file, container not running, disk-cap frozen, no
// backend), and the P12 metadata refresh (workspace files only).
//
// fakeContainerBackend is an in-memory sandbox.Backend (no real container):
// the file tools are tested against it exactly as they run against the
// platform backends. The exec/ensure recording serves the exec tool's tests
// (auto-ensure ordering, the timeout diagnostic, the failure results).
type fakeContainerBackend struct {
	mu         sync.Mutex
	fs         map[string][]byte
	dataDir    string
	notRunning bool

	ensureCalls int
	ensureErr   error
	execCalls   []fakeExecCall
	execResult  sandbox.Result
	execErr     error
	// execBlock, when set, holds an ExecIn in flight until the test
	// closes it (the cron command tests' skip-while-running / stop
	// runs). A context CANCEL while blocked returns a timeout error
	// (the real backends kill the process on cancel and return).
	execBlock chan struct{}

	// The pty layer (the interactive tools' test double).
	ptySessions      map[string]*fakePtySession
	ptySeq           int
	ptyStartCalls    []fakePtyStartCall
	ptyStartErr      error
	ptyInitialOutput string
	// ptyInitialWaiting makes new sessions report waiting_input (the prompt
	// flow); ptyAutoExitAfterInput exits each new session (with
	// ptyExitCode) as soon as the first input arrives (the one-answer
	// command flow).
	ptyInitialWaiting     bool
	ptyAutoExitAfterInput bool
	ptyExitCode           int
	// ptyInputEcho is the output a new session emits when its first input
	// arrives (a prompt echo / the answer's effect).
	ptyInputEcho  string
	ptyInputCalls []fakePtyInputCall
	ptyCloseCalls []string
	ptyCloseCode  int
}

// fakeExecCall is one recorded ExecIn (the exec tool's tests assert the
// auto-ensure ordering and the timeout/cwd plumbing).
type fakeExecCall struct {
	Handle  string
	Command string
	Cwd     string
	Timeout time.Duration
}

func newFakeContainerBackend() *fakeContainerBackend {
	// The mapped data dir, platform-native (refreshWorkspaceFileMeta
	// compares in slash form, so the fake's dir must match the cpath
	// shape on the test's host).
	dataDir := "/data"
	if runtime.GOOS == "windows" {
		dataDir = `C:\data`
	}
	return &fakeContainerBackend{fs: map[string][]byte{}, dataDir: dataDir, ptySessions: map[string]*fakePtySession{}}
}

func (f *fakeContainerBackend) Runtime(context.Context) sandbox.Runtime {
	return sandbox.Runtime{OK: true, Detail: "fake"}
}
func (f *fakeContainerBackend) Ensure(_ context.Context, handle string) (sandbox.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureCalls++
	if f.ensureErr != nil {
		return sandbox.Info{}, f.ensureErr
	}
	return sandbox.Info{Handle: handle, State: sandbox.StateRunning}, nil
}
func (f *fakeContainerBackend) Exec(ctx context.Context, handle, command string, timeout time.Duration) (sandbox.Result, error) {
	return f.ExecIn(ctx, handle, command, "", timeout)
}
func (f *fakeContainerBackend) ExecIn(ctx context.Context, handle, command, cwd string, timeout time.Duration) (sandbox.Result, error) {
	f.mu.Lock()
	f.execCalls = append(f.execCalls, fakeExecCall{Handle: handle, Command: command, Cwd: cwd, Timeout: timeout})
	block := f.execBlock
	f.mu.Unlock()
	// The blocking exec (a run held in flight): wait for the release,
	// or the context's cancel (the stop path — the real backends kill
	// the process on cancel and return).
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return sandbox.Result{}, fmt.Errorf("exec timed out after %s", timeout)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.execErr != nil {
		return sandbox.Result{}, f.execErr
	}
	return f.execResult, nil
}
func (f *fakeContainerBackend) ReadFile(_ context.Context, _, p string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.notRunning {
		return nil, sandbox.ErrNotRunning
	}
	data, ok := f.fs[p]
	if !ok {
		return nil, fmt.Errorf("%w: %s", sandbox.ErrFileNotFound, p)
	}
	return append([]byte(nil), data...), nil
}
func (f *fakeContainerBackend) WriteFileAtomic(_ context.Context, _, p string, content []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.notRunning {
		return sandbox.ErrNotRunning
	}
	f.fs[p] = append([]byte(nil), content...)
	return nil
}
func (f *fakeContainerBackend) ContainerDataDir() string { return f.dataDir }
func (f *fakeContainerBackend) Status(context.Context, string) (sandbox.Info, error) {
	return sandbox.Info{}, nil
}
func (f *fakeContainerBackend) Stats(context.Context, string) (sandbox.Stats, error) {
	return sandbox.Stats{Running: true}, nil
}
func (f *fakeContainerBackend) Stop(context.Context, string) (sandbox.Info, error) {
	return sandbox.Info{}, nil
}
func (f *fakeContainerBackend) Restart(context.Context, string) (sandbox.Info, error) {
	return sandbox.Info{}, nil
}
func (f *fakeContainerBackend) Remove(context.Context, string) error { return nil }

// --- The in-memory pty layer (the interactive tools' test double) ---
//
// fakePtySession is one fake session: the test scripts its output + exit,
// the tool's wait/input/close calls move it exactly as the real backends
// would.
type fakePtySession struct {
	mu       sync.Mutex
	output   string // the full output so far
	deliver  int    // the offset already delivered by PtyWait
	exited   bool
	code     int
	waiting  bool // the wait-state to report while running
	prompt   string
	emitNext string // output emitted when the next input arrives (a prompt echo)
	// exitAfterInput exits the session (with exitCode) when the next input
	// arrives — the scripted "answer the one prompt and it runs off" flow.
	exitAfterInput bool
	exitCode       int
	inputs         []string
}

func (s *fakePtySession) wait() sandbox.PtyWaitResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := sandbox.PtyWaitResult{}
	if s.exited {
		res.State = sandbox.PtyStateExited
		res.ExitCode = s.code
	} else if s.waiting {
		res.State = sandbox.PtyStateWaitingInput
	} else {
		res.State = sandbox.PtyStateRunning
	}
	res.NewOutput = s.output[s.deliver:]
	s.deliver = len(s.output)
	res.TotalBytes = int64(len(s.output))
	res.Prompt = s.prompt
	return res
}
func (s *fakePtySession) input(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exited {
		return fmt.Errorf("the session has already exited (exit code %d)", s.code)
	}
	s.inputs = append(s.inputs, text)
	if s.emitNext != "" {
		s.output += s.emitNext
		s.emitNext = ""
	}
	if s.exitAfterInput {
		s.exited = true
		s.code = s.exitCode
	}
	return nil
}

type fakePtyStartCall struct{ Command, Cwd string }
type fakePtyInputCall struct{ Session, Text string }

func (f *fakeContainerBackend) PtyStart(_ context.Context, _, command, cwd string, _, _ int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ptyStartCalls = append(f.ptyStartCalls, fakePtyStartCall{Command: command, Cwd: cwd})
	if f.ptyStartErr != nil {
		return "", f.ptyStartErr
	}
	id := fmt.Sprintf("s%d", f.ptySeq)
	f.ptySeq++
	f.ptySessions[id] = &fakePtySession{prompt: "prompt$ ", waiting: f.ptyInitialWaiting}
	if f.ptyInitialOutput != "" {
		f.ptySessions[id].output = f.ptyInitialOutput
	}
	if f.ptyInputEcho != "" {
		f.ptySessions[id].emitNext = f.ptyInputEcho
	}
	if f.ptyAutoExitAfterInput {
		f.ptySessions[id].exitAfterInput = true
		f.ptySessions[id].exitCode = f.ptyExitCode
	}
	return id, nil
}
func (f *fakeContainerBackend) PtyWait(_ context.Context, _, sessionID string, _ time.Duration) (sandbox.PtyWaitResult, error) {
	f.mu.Lock()
	s, ok := f.ptySessions[sessionID]
	f.mu.Unlock()
	if !ok {
		return sandbox.PtyWaitResult{}, fmt.Errorf("unknown pty session %q", sessionID)
	}
	return s.wait(), nil
}
func (f *fakeContainerBackend) PtyInput(_ context.Context, _, sessionID, text string) error {
	f.mu.Lock()
	s, ok := f.ptySessions[sessionID]
	f.mu.Unlock()
	if !ok {
		return fmt.Errorf("unknown pty session %q", sessionID)
	}
	f.mu.Lock()
	f.ptyInputCalls = append(f.ptyInputCalls, fakePtyInputCall{Session: sessionID, Text: text})
	f.mu.Unlock()
	return s.input(text)
}
func (f *fakeContainerBackend) PtyClose(_ context.Context, _, sessionID string) (int, error) {
	f.mu.Lock()
	s, ok := f.ptySessions[sessionID]
	f.ptyCloseCalls = append(f.ptyCloseCalls, sessionID)
	f.mu.Unlock()
	if !ok {
		return -1, fmt.Errorf("unknown pty session %q", sessionID)
	}
	s.mu.Lock()
	if !s.exited {
		s.exited = true
		s.code = f.ptyCloseCode
	}
	code := s.code
	s.mu.Unlock()
	return code, nil
}
func (f *fakeContainerBackend) PtyCloseAll(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.ptySessions {
		s.mu.Lock()
		if !s.exited {
			s.exited = true
			s.code = f.ptyCloseCode
		}
		s.mu.Unlock()
	}
	return nil
}

func (f *fakeContainerBackend) set(path, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fs[path] = []byte(content)
}

func (f *fakeContainerBackend) get(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return string(f.fs[path])
}

// wireContainerBackend installs a fresh fake backend on the test agent
// (the same wiring the server does at boot, via a live resolver).
func wireContainerBackend(t *testing.T, a *Agent) *fakeContainerBackend {
	t.Helper()
	bk := newFakeContainerBackend()
	a.SetContainerBackend(func() sandbox.Backend { return bk })
	return bk
}

func TestEditFileReplaces(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	bk.set(cpath("/data/workspaces/w1/app.go"), "func main() {\n\tprintln(\"hello\")\n}\n")

	out, err := a.execEditFile(context.Background(), "u1", []byte(
		`{"path":"` + cpathJSON("/data/workspaces/w1/app.go") + `","old_string":"println(\"hello\")","new_string":"println(\"hi\")"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "replaced the match") {
		t.Fatalf("out = %s", out)
	}
	if got := bk.get(cpath("/data/workspaces/w1/app.go")); !strings.Contains(got, `println("hi")`) {
		t.Fatalf("file = %q", got)
	}
	// Auto-ensure: edit_file ensures the container exactly once (a
	// stopped container is started; a running one is a no-op query).
	bk.mu.Lock()
	ec := bk.ensureCalls
	bk.mu.Unlock()
	if ec != 1 {
		t.Fatalf("ensureCalls = %d, want 1 (edit_file auto-ensures the container)", ec)
	}
}

func TestEditFileNearMiss(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	bk.set(cpath("/data/notes.md"), "Hello world\nsecond line\nthird line\n")

	// Casing differs: the hint says so (never a fuzzy apply).
	out, err := a.execEditFile(context.Background(), "u1", []byte(
		`{"path":"` + cpathJSON("/data/notes.md") + `","old_string":"hello world","new_string":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "no exact match") || !strings.Contains(out, "case-insensitive") {
		t.Fatalf("out = %s", out)
	}
	if bk.get(cpath("/data/notes.md")) != "Hello world\nsecond line\nthird line\n" {
		t.Fatal("a near-miss must not modify the file")
	}

	// Whitespace is significant (exact match only).
	out, err = a.execEditFile(context.Background(), "u1", []byte(
		`{"path":"` + cpathJSON("/data/notes.md") + `","old_string":" second line","new_string":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "replaced") {
		t.Fatalf("a whitespace-drifted match must not apply: %s", out)
	}

	// Token-overlap but not an exact match: the closest region of what IS
	// there (the re-anchoring signal).
	out, err = a.execEditFile(context.Background(), "u1", []byte(
		`{"path":"` + cpathJSON("/data/notes.md") + `","old_string":"third line extra","new_string":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "no exact match") || !strings.Contains(out, "third line") || strings.Contains(out, "nothing similar") {
		t.Fatalf("out = %s", out)
	}

	// Truly absent (no token overlap): the look-at-the-content advice.
	out, err = a.execEditFile(context.Background(), "u1", []byte(
		`{"path":"` + cpathJSON("/data/notes.md") + `","old_string":"zzz qqq xxx","new_string":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "no exact match") || !strings.Contains(out, "nothing similar") {
		t.Fatalf("out = %s", out)
	}
}

func TestEditFileAmbiguous(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	bk.set(cpath("/data/list.txt"), "one\ntwo\ntwo\ntwo\n")

	// Without replace_all: refused with the count + advice.
	out, err := a.execEditFile(context.Background(), "u1", []byte(
		`{"path":"` + cpathJSON("/data/list.txt") + `","old_string":"two","new_string":"3"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "3 occurrences") {
		t.Fatalf("out = %s", out)
	}
	if bk.get(cpath("/data/list.txt")) != "one\ntwo\ntwo\ntwo\n" {
		t.Fatal("an ambiguous edit must not modify the file")
	}

	// With replace_all: every occurrence.
	out, err = a.execEditFile(context.Background(), "u1", []byte(
		`{"path":"` + cpathJSON("/data/list.txt") + `","old_string":"two","new_string":"3","replace_all":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "replaced all 3 occurrences") {
		t.Fatalf("out = %s", out)
	}
	if bk.get(cpath("/data/list.txt")) != "one\n3\n3\n3\n" {
		t.Fatalf("file = %q", bk.get(cpath("/data/list.txt")))
	}

	// Empty new_string deletes the match(es).
	out, err = a.execEditFile(context.Background(), "u1", []byte(
		`{"path":"` + cpathJSON("/data/list.txt") + `","old_string":"3\n","new_string":"","replace_all":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "replaced all 3 occurrences") {
		t.Fatalf("out = %s", out)
	}
	if bk.get(cpath("/data/list.txt")) != "one\n" {
		t.Fatalf("file = %q", bk.get("/data/list.txt"))
	}
}

func TestEditFileFailureResults(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	ctx := context.Background()
	run := func(args string) string {
		out, err := a.execEditFile(ctx, "u1", []byte(args))
		if err != nil {
			t.Fatalf("execEditFile(%s): %v", args, err)
		}
		return out
	}

	// No file: create it first (edit_file only edits existing files).
	out := run(`{"path":"` + cpathJSON("/data/nope.txt") + `","old_string":"x","new_string":"y"}`)
	if !strings.Contains(out, "no file at") {
		t.Fatalf("out = %s", out)
	}

	// Arg validation: empty old_string, old == new.
	out = run(`{"path":"` + cpathJSON("/data/a.txt") + `","old_string":"  ","new_string":"y"}`)
	if !strings.Contains(out, "non-empty") {
		t.Fatalf("out = %s", out)
	}
	out = run(`{"path":"` + cpathJSON("/data/a.txt") + `","old_string":"x","new_string":"x"}`)
	if !strings.Contains(out, "identical") {
		t.Fatalf("out = %s", out)
	}

	// Container not running: a distinct, actionable result. (Auto-ensure
	// ran first and SUCCEEDED in the fake — this flag simulates the
	// container dying between Ensure and Read: the ReadFile error branch
	// is the race fallback.)
	bk.mu.Lock()
	bk.notRunning = true
	bk.mu.Unlock()
	out = run(`{"path":"` + cpathJSON("/data/a.txt") + `","old_string":"x","new_string":"y"}`)
	if !strings.Contains(out, "container isn't running") {
		t.Fatalf("out = %s", out)
	}
	bk.mu.Lock()
	bk.notRunning = false
	bk.mu.Unlock()

	// Ensure failure: the container could not be started at all.
	bk.mu.Lock()
	bk.ensureErr = errors.New("vmcompute refused")
	bk.mu.Unlock()
	out = run(`{"path":"` + cpathJSON("/data/a.txt") + `","old_string":"x","new_string":"y"}`)
	if !strings.Contains(out, "could not be started") {
		t.Fatalf("out = %s", out)
	}
	bk.mu.Lock()
	bk.ensureErr = nil
	bk.mu.Unlock()

	// Disk-cap frozen: the global disk cap pauses file writes.
	a.sched.SetFrozen(func(string) bool { return true })
	out = run(`{"path":"` + cpathJSON("/data/a.txt") + `","old_string":"x","new_string":"y"}`)
	if !strings.Contains(out, "disk cap") {
		t.Fatalf("out = %s", out)
	}
	a.sched.SetFrozen(nil)

	// Relative path: rejected with the container-absolute form.
	out = run(`{"path":"data/a.txt","old_string":"x","new_string":"y"}`)
	if !strings.Contains(out, "absolute") {
		t.Fatalf("out = %s", out)
	}
}

func TestEditFileNoBackend(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	// No SetContainerBackend (an unsupported platform): the tool answers
	// "unavailable" instead of failing the turn.
	out, err := a.execEditFile(context.Background(), "u1", []byte(
		`{"path":"` + cpathJSON("/data/a.txt") + `","old_string":"x","new_string":"y"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "unavailable") {
		t.Fatalf("out = %s", out)
	}
}

// TestEditFileWorkspaceMetadata: an edit under the mapped data dir's
// workspaces/<id>/ refreshes the P12 row (search/ingest sees it); a non-
// workspace container file (e.g. /root/.bashrc) edits fine but adds no row.
func TestEditFileWorkspaceMetadata(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateWorkspaceWithID("w1", "proj", "", ""); err != nil {
		t.Fatal(err)
	}
	bk.set(cpath("/data/workspaces/w1/notes.md"), "# notes\n\nold text\n")

	out, err := a.execEditFile(context.Background(), "u1", []byte(
		`{"path":"` + cpathJSON("/data/workspaces/w1/notes.md") + `","old_string":"old text","new_string":"new text"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "replaced the match") {
		t.Fatalf("out = %s", out)
	}
	files, err := us.ListWorkspaceFiles("w1")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("P12 rows = %d, want 1: %+v", len(files), files)
	}
	if files[0].RelativePath != "notes.md" || files[0].Source != "agent" || files[0].Size != int64(len("# notes\n\nnew text\n")) {
		t.Fatalf("P12 row = %+v", files[0])
	}
	// Re-edit: the row refreshes (no duplicate).
	out, _ = a.execEditFile(context.Background(), "u1", []byte(
		`{"path":"` + cpathJSON("/data/workspaces/w1/notes.md") + `","old_string":"new text","new_string":"newer"}`))
	if !strings.Contains(out, "replaced the match") {
		t.Fatalf("out = %s", out)
	}
	files, _ = us.ListWorkspaceFiles("w1")
	if len(files) != 1 {
		t.Fatalf("P12 rows after re-edit = %d, want 1: %+v", len(files), files)
	}

	// A non-workspace container file: edits fine, no P12 row.
	bk.set(cpath("/root/.bashrc"), "export FOO=old\n")
	out, err = a.execEditFile(context.Background(), "u1", []byte(
		`{"path":"` + cpathJSON("/root/.bashrc") + `","old_string":"FOO=old","new_string":"FOO=new"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "replaced the match") {
		t.Fatalf("out = %s", out)
	}
	files, _ = us.ListWorkspaceFiles("w1")
	if len(files) != 1 {
		t.Fatalf("non-workspace edit added P12 rows: %+v", files)
	}
}

// TestUpsertWorkspaceFileStore is the store-level half of the P12 refresh
// (the agent's refreshWorkspaceFileMeta rides on it).
func TestUpsertWorkspaceFileStore(t *testing.T) {
	dir := t.TempDir()
	us, err := store.OpenUser(dir)
	if err != nil {
		t.Fatalf("OpenUser: %v", err)
	}
	defer us.Close()
	if _, err := us.CreateWorkspace("w", "W", ""); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	ws, err := us.ListWorkspaces()
	if err != nil || len(ws) != 1 {
		t.Fatalf("ListWorkspaces: %+v, %v", ws, err)
	}
	// Insert path.
	if err := us.UpsertWorkspaceFile(ws[0].ID, "a.md", "a.md", 10, "hash1", "agent", "doc", ""); err != nil {
		t.Fatalf("Upsert insert: %v", err)
	}
	rows, _ := us.ListWorkspaceFiles(ws[0].ID)
	if len(rows) != 1 || rows[0].Size != 10 || rows[0].Hash == nil || *rows[0].Hash != "hash1" {
		t.Fatalf("insert row: %+v", rows)
	}
	// Refresh path: same relative_path → the row updates, no duplicate.
	if err := us.UpsertWorkspaceFile(ws[0].ID, "a.md", "a.md", 25, "hash2", "agent", "doc", ""); err != nil {
		t.Fatalf("Upsert refresh: %v", err)
	}
	rows, _ = us.ListWorkspaceFiles(ws[0].ID)
	if len(rows) != 1 || rows[0].Size != 25 || *rows[0].Hash != "hash2" {
		t.Fatalf("refresh row: %+v", rows)
	}
}

// TestEditFileLineEndings: CRLF and LF are matched leniently (the model
// writes LF, the file is often CRLF — and vice versa); the replacement
// is written in the matched region's line-ending style, so a file's
// style is never mixed. The byte-exact match still runs first.
func TestEditFileLineEndings(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	ctx := context.Background()
	const lePath = "/data/le.txt"
	p := cpath(lePath)
	pj := cpathJSON(lePath)
	run := func(args string) string {
		out, err := a.execEditFile(ctx, "u1", []byte(args))
		if err != nil {
			t.Fatalf("execEditFile(%s): %v", args, err)
		}
		return out
	}

	// CRLF file, LF old_string: the match applies and the file stays CRLF.
	bk.set(p, "alpha\r\nbeta\r\ngamma\r\n")
	out := run(`{"path":"` + pj + `","old_string":"beta","new_string":"BETA"}`)

	if !strings.Contains(out, "replaced the match") {
		t.Fatalf("out = %s", out)
	}
	if got := bk.get(p); got != "alpha\r\nBETA\r\ngamma\r\n" {
		t.Fatalf("file = %q", got)
	}

	// CRLF file, LF multi-line old_string: the span crosses CRLF
	// boundaries, the replacement takes the file's line ending.
	bk.set(p, "alpha\r\nbeta\r\ngamma\r\n")
	run(`{"path":"` + pj + `","old_string":"alpha\nbeta","new_string":"one two"}`)

	if got := bk.get(p); got != "one two\r\ngamma\r\n" {
		t.Fatalf("file = %q", got)
	}

	// The reverse direction: LF file, CRLF old_string.
	bk.set(p, "alpha\nbeta\ngamma\n")
	run(`{"path":"` + pj + `","old_string":"alpha\r\nbeta","new_string":"one two"}`)

	if got := bk.get(p); got != "one two\ngamma\n" {
		t.Fatalf("file = %q", got)
	}

	// A multi-line replacement (LF new_string) takes the file's line
	// ending, not the model's.
	bk.set(p, "alpha\r\nbeta\r\n")
	run(`{"path":"` + pj + `","old_string":"beta","new_string":"B1\nB2"}`)

	if got := bk.get(p); got != "alpha\r\nB1\r\nB2\r\n" {
		t.Fatalf("file = %q", got)
	}

	// The byte-exact match still runs first: with BOTH a LF and a CRLF
	// occurrence present, the byte-exact unique match wins (the tolerant
	// match would be ambiguous).
	bk.set(p, "x a\nb y\nz a\r\nb w\n")
	run(`{"path":"` + pj + `","old_string":"a\nb","new_string":"Q"}`)

	if got := bk.get(p); got != "x Q y\nz a\r\nb w\n" {
		t.Fatalf("file = %q", got)
	}

	// Ambiguity under the tolerant match: refused with the count...
	bk.set(p, "b x\r\nb x\r\nb x\r\n")
	out = run(`{"path":"` + pj + `","old_string":"b x\n","new_string":"3"}`)

	if !strings.Contains(out, "3 occurrences") {
		t.Fatalf("out = %s", out)
	}
	//... and replace_all re-lines every tolerant occurrence.
	out = run(`{"path":"` + pj + `","old_string":"b x\n","new_string":"3","replace_all":true}`)

	if !strings.Contains(out, "replaced all 3 occurrences") {
		t.Fatalf("out = %s", out)
	}
	if got := bk.get(p); got != "333" {
		t.Fatalf("file = %q", got)
	}

	// No match under either matching: the near-miss survives — and the
	// region it displays is CR-clean.
	bk.set(p, "alpha\r\nbeta\r\n")
	out = run(`{"path":"` + pj + `","old_string":"beta beta","new_string":"x"}`)

	if !strings.Contains(out, "no exact match") || !strings.Contains(out, "closest region") {
		t.Fatalf("out = %s", out)
	}
	if strings.Contains(out, "\r") {
		t.Fatalf("the region carries a CR: %q", out)
	}
	if bk.get(p) != "alpha\r\nbeta\r\n" {
		t.Fatal("a near-miss must not modify the file")
	}
}

// TestUserServerPathMapping pins the two-way mapping between the server's
// user dir and the user environment's data dir (the browser screenshot
// REPORTS the user-environment spelling — C:\data\... / /data/... — and
// send_agent_mail READS it back through the same mapping): a file under
// <dataDir>/users/<handle>/<rel> is <containerDataDir>/<rel>; the round
// trip is the identity; files outside the user dir (server-local) and
// platforms without a container backend pass through unchanged in both
// directions.
func TestUserServerPathMapping(t *testing.T) {
	a := vaultTestAgent(t, nil)
	bk := newFakeContainerBackend()
	a.SetContainerBackend(func() sandbox.Backend { return bk })
	cdd := bk.ContainerDataDir()

	userFile := filepath.Join(a.dataDir, "users", "h1", ".browser-shots", "u1", "1700000000-1.png")
	if got, want := a.userPathForServerPath("h1", userFile), cpath("/data/.browser-shots/u1/1700000000-1.png"); got != want {
		t.Errorf("userPathForServerPath = %q, want %q", got, want)
	}
	if got, want := a.serverPathForUserPath("h1", cpath("/data/.browser-shots/u1/1700000000-1.png")), userFile; got != want {
		t.Errorf("serverPathForUserPath = %q, want %q", got, want)
	}
	// Round trip: the user path maps back to the exact server file.
	if got := a.serverPathForUserPath("h1", a.userPathForServerPath("h1", userFile)); got != userFile {
		t.Errorf("round trip = %q, want %q", got, userFile)
	}
	// A workspace file (the other shape the mail attachments carry).
	wsFile := filepath.Join(a.dataDir, "users", "h1", "workspaces", "w1", "shot.png")
	if got, want := a.userPathForServerPath("h1", wsFile), cpath("/data/workspaces/w1/shot.png"); got != want {
		t.Errorf("userPathForServerPath(ws) = %q, want %q", got, want)
	}

	// Server-local files (outside the user dir) are untouched in both
	// directions.
	local := filepath.Join(t.TempDir(), "local.png")
	if got := a.userPathForServerPath("h1", local); got != local {
		t.Errorf("a file outside the user dir must come back unchanged: %q", got)
	}
	if got := a.serverPathForUserPath("h1", local); got != local {
		t.Errorf("a server-local path must come back unchanged: %q", got)
	}
	// Boundary: the data dir's SIBLING (<cdd>x\...) is a different dir,
	// not under it.
	sib := cpath("/datax/shot.png")
	if got := a.serverPathForUserPath("h1", sib); got != sib {
		t.Errorf("the sibling dir %q is not under the data dir: %q", sib, got)
	}
	// The data dir itself (no file under it) is not mapped.
	if got := a.serverPathForUserPath("h1", cdd); got != cdd {
		t.Errorf("the bare data dir must come back unchanged: %q", got)
	}

	if runtime.GOOS == "windows" {
		// Windows paths are case-insensitive: c:\data\... names the same
		// file as C:\data\... (the model may write either).
		lc := strings.ToLower(cpath("/data/workspaces/w1/shot.png"))
		if got, want := a.serverPathForUserPath("h1", lc), filepath.Join(a.dataDir, "users", "h1", "workspaces", "w1", "shot.png"); got != want {
			t.Errorf("windows mapping must be case-insensitive: %q, want %q", got, want)
		}
	}

	// No container backend: both directions are the identity (on such a
	// host only the server-side paths are reachable).
	bare := vaultTestAgent(t, nil)
	if got := bare.userPathForServerPath("h1", userFile); got != userFile {
		t.Errorf("no backend must leave the server path alone: %q", got)
	}
	if got := bare.serverPathForUserPath("h1", cpath("/data/x.png")); got != cpath("/data/x.png") {
		t.Errorf("no backend must leave the user path alone: %q", got)
	}
}

// TestRelativeUnder pins the prefix strip's edges: slash normalization,
// the strict-under rule (the dir itself is not under itself), and the
// sibling-dir boundary (C:\datax is not C:\data).
func TestRelativeUnder(t *testing.T) {
	cases := []struct {
		base, p, want string
		ok            bool
	}{
		{`C:\data`, `C:\data\a\b.png`, "a/b.png", true},
		{`C:\data`, `C:/data/a/b.png`, "a/b.png", true}, // mixed separators
		{`C:\data`, `C:\datax\b.png`, "", false},        // sibling dir
		{`C:\data`, `C:\data`, "", false},               // the dir itself
		{`C:\data`, `C:\data\`, "", false},              // trailing sep = the dir
		{`C:\data`, `C:\other\b.png`, "", false},        // elsewhere
	}
	for _, c := range cases {
		if got, ok := relativeUnder(c.base, c.p); got != c.want || ok != c.ok {
			t.Errorf("relativeUnder(%q, %q) = (%q, %v), want (%q, %v)", c.base, c.p, got, ok, c.want, c.ok)
		}
	}
	if runtime.GOOS == "windows" {
		if got, ok := relativeUnder(`C:\data`, `c:\data\a.png`); got != "a.png" || !ok {
			t.Errorf("windows fold: (%q, %v), want (a.png, true)", got, ok)
		}
	}
}
