package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// stubHookEnv is the test stand-in for cronHookEnv: every capability is a
// plain field, so a test sets exactly what its hook calls.
type stubHookEnv struct {
	nowVal                int64
	maxMemID              int64
	watermark             int64
	watermarkErr          error
	curationActive        bool
	taskCounts            map[string]int
	queueLens             map[string]int
	httpStatus            int
	httpBody              string
	httpErr               error
	diskFree              int
	fsRoot                string // file_read/file_mtime/dir_list resolve under here
	fsErr                 error
	maxSkillUpdated       int64
	skillCurationState    map[string]any
	skillCurationStateErr error
	maxDocMtime           int64
	docWorkSet            []map[string]any
	docWorkSetErr         error
	lastReviewTS          int64
	egressRows            []map[string]any
}

func (s *stubHookEnv) Now() int64 {
	if s.nowVal != 0 {
		return s.nowVal
	}
	return time.Now().Unix()
}
func (s *stubHookEnv) MaxMemoryID() (int64, error)             { return s.maxMemID, nil }
func (s *stubHookEnv) CurationWatermark(string) (int64, error) { return s.watermark, s.watermarkErr }
func (s *stubHookEnv) CurationActive(string) (bool, error)     { return s.curationActive, nil }
func (s *stubHookEnv) TaskCount(state string) (int, error)     { return s.taskCounts[state], nil }

// LastReviewTS — fixed at 0 (no review yet — due) unless the test sets
// lastReviewTS.
func (s *stubHookEnv) LastReviewTS() (int64, error) { return s.lastReviewTS, nil }

// EgressSince — the stub's rows, capped (the hook's view contract —
// the real env's oldest-first sort is the store seam's, tested in the
// store package).
func (s *stubHookEnv) EgressSince(sinceUnix, limit int64) ([]map[string]any, error) {
	out := s.egressRows
	if limit > 0 && int64(len(out)) > limit {
		out = out[len(out)-int(limit):]
	}
	return out, nil
}
func (s *stubHookEnv) MaxSkillUpdatedAt() (int64, error) { return s.maxSkillUpdated, nil }
func (s *stubHookEnv) SkillCurationState() (map[string]any, error) {
	return s.skillCurationState, s.skillCurationStateErr
}
func (s *stubHookEnv) MaxDocMtime() (int64, error) { return s.maxDocMtime, nil }
func (s *stubHookEnv) DocCurationWorkSet(graceDays, recurateDays, limit int) ([]map[string]any, error) {
	if s.docWorkSetErr != nil {
		return nil, s.docWorkSetErr
	}
	if len(s.docWorkSet) > limit {
		return s.docWorkSet[:limit], nil
	}
	return s.docWorkSet, nil
}
func (s *stubHookEnv) ModelQueueLen(model string) int { return s.queueLens[model] }
func (s *stubHookEnv) HTTPGet(url string) (int, string, error) {
	return s.httpStatus, s.httpBody, s.httpErr
}
func (s *stubHookEnv) HTTPJSON(url string) (any, error) {
	if s.httpErr != nil {
		return nil, s.httpErr
	}
	var v any
	if err := json.Unmarshal([]byte(s.httpBody), &v); err != nil {
		return nil, err
	}
	return v, nil
}
func (s *stubHookEnv) DiskFreePct() int { return s.diskFree }

func (s *stubHookEnv) FileRead(p string) (string, error) {
	if s.fsErr != nil {
		return "", s.fsErr
	}
	full, err := s.fsPath(p)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(full)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
func (s *stubHookEnv) FileMtime(p string) (int64, error) {
	full, err := s.fsPath(p)
	if err != nil {
		return 0, err
	}
	st, err := os.Stat(full)
	if err != nil {
		return 0, err
	}
	return st.ModTime().Unix(), nil
}
func (s *stubHookEnv) DirList(p, pattern string) ([]string, error) {
	full, err := s.fsPath(p)
	if err != nil {
		return nil, err
	}
	matches, err := filepath.Glob(filepath.Join(full, pattern))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m[len(full)+1:])
	}
	return out, nil
}
func (s *stubHookEnv) fsPath(p string) (string, error) {
	full := filepath.Clean(filepath.Join(s.fsRoot, p))
	root := filepath.Clean(s.fsRoot)
	if full != root && !hasPathPrefix(full, root) {
		return "", fmt.Errorf("path %q is outside the data dir", p)
	}
	return full, nil
}

func hasPathPrefix(p, root string) bool {
	return len(p) > len(root) && p[:len(root)] == root && p[len(root)] == byte(filepath.Separator)
}

// TestEvalHookFireAndContext pins the happy path: a hook that reads
// capabilities, filters, and returns fire + context — the bug-tracker
// shape from the design log. The context arrives as Go values ready for
// JSON + the action binding.
func TestEvalHookFireAndContext(t *testing.T) {
	env := &stubHookEnv{nowVal: 1000, maxMemID: 25, watermark: 10}
	src := `
def main(state):
    wm = bevin.curation_watermark("memory curation")
    end = bevin.max_memory_id()
    if end - wm < 10:
        return {"fire": False, "reason": "growth below threshold"}
    return {"fire": True,
            "context": {"mem_start": wm + 1, "mem_end": end},
            "reason": "growth " + str(end - wm) + " past watermark"}
`
	res, err := evalHook(src, env, map[string]any{"job_id": "j1"}, time.Minute)
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if !res.Fire || res.Reason != "growth 15 past watermark" {
		t.Fatalf("result: %+v", res)
	}
	if res.Context["mem_start"] != int64(11) || res.Context["mem_end"] != int64(25) {
		t.Errorf("context: %v", res.Context)
	}

	// Below threshold: skip with a reason, no context.
	env.watermark = 14
	env.maxMemID = 15
	res, err = evalHook(src, env, nil, time.Minute)
	if err != nil {
		t.Fatalf("evalHook (skip): %v", err)
	}
	if res.Fire || res.Reason != "growth below threshold" {
		t.Errorf("skip result: %+v", res)
	}
}

// TestEvalHookHTTPCapability pins the http_json capability end to end
// (the bug-tracker trigger shape): a JSON response, filtering in the
// hook, the filtered list in the context. The stub carries the response
// body (the capability's contract is what's pinned, not the transport).
func TestEvalHookHTTPCapability(t *testing.T) {
	env := &stubHookEnv{
		httpBody: `{"bugs": [
			{"id": 1, "severity": "critical", "state": "open"},
			{"id": 2, "severity": "low", "state": "open"},
			{"id": 3, "severity": "high", "state": "closed"}
		]}`,
	}
	src := `
def main(state):
    resp = bevin.http_json("https://tracker.invalid/api/bugs?since=" + str(state["last_scan_at"]))
    relevant = [b for b in resp["bugs"] if b["severity"] in ("critical", "high") and b["state"] != "closed"]
    if len(relevant) == 0:
        return {"fire": False, "reason": "no relevant new bugs"}
    return {"fire": True, "context": {"bugs": relevant}, "reason": str(len(relevant)) + " relevant bugs"}
`
	res, err := evalHook(src, env, map[string]any{"last_scan_at": 999}, time.Minute)
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if !res.Fire || res.Reason != "1 relevant bugs" {
		t.Fatalf("result: %+v", res)
	}
	bugs, ok := res.Context["bugs"].([]any)
	if !ok || len(bugs) != 1 {
		t.Fatalf("context bugs: %v", res.Context["bugs"])
	}
	b0, _ := bugs[0].(map[string]any)
	if b0["id"] != float64(1) || b0["severity"] != "critical" {
		t.Errorf("filtered bug: %v", b0)
	}
}

// TestEvalHookBounds pins the failure modes: a busy loop dies on the step
// budget (fast — not the wall-clock timeout), a slow hook dies on the
// timeout, and script errors (no main, bad return, bad context type,
// capability error) surface as hook errors.
func TestEvalHookBounds(t *testing.T) {
	env := &stubHookEnv{}

	// Busy loop: the step budget kills it well before any timeout.
	start := time.Now()
	_, err := evalHook("def main(state):\n    x = 0\n    while True:\n        x = x + 1\n", env, nil, time.Hour)
	if err == nil {
		t.Fatal("busy loop: expected an error")
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("busy loop took %v — the step budget should kill it in well under a second", time.Since(start))
	}

	// Wall-clock timeout: a hook doing sustained capability work against a
	// tiny deadline (3M loop iterations of a builtin call is well over
	// 20ms and still under the step budget).
	src := "def main(state):\n    total = 0\n    for i in range(3000000):\n        total = total + bevin.task_count(\"\")\n    return {\"fire\": False, \"reason\": str(total)}\n"
	if _, err := evalHook(src, env, nil, 20*time.Millisecond); !errors.Is(err, errHookTimeout) {
		t.Errorf("timeout: got %v, want the timeout sentinel", err)
	}

	// Script errors.
	if _, err := evalHook("x = 1\n", env, nil, time.Second); err == nil || err.Error() == "" {
		t.Errorf("no main: %v", err)
	}
	if _, err := evalHook("def main(state):\n    return 42\n", env, nil, time.Second); err == nil {
		t.Error("non-dict return: expected an error")
	}
	if _, err := evalHook("def main(state):\n    return {\"fire\": True, \"context\": [1]}\n", env, nil, time.Second); err == nil {
		t.Error("non-dict context: expected an error")
	}
	if _, err := evalHook("def main(state):\n    return {\"fire\": True, \"context\": {\"k\": bevin}}\n", env, nil, time.Second); err == nil {
		t.Error("unconvertible context: expected an error")
	}
	errEnv := &stubHookEnv{watermarkErr: errors.New("store gone")}
	if _, err := evalHook("def main(state):\n    bevin.curation_watermark(\"x\")\n    return {\"fire\": False}\n", errEnv, nil, time.Second); err == nil {
		t.Error("capability error: expected an error")
	}
}

// TestEvalHookFSAndMetrics pins the fs + metrics capabilities: reads are
// confined to the data dir (an escape attempt errors), dir_list returns
// names relative to the dir, and the metric caps flow through.
func TestEvalHookFSAndMetrics(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.log"), []byte("hello"), 0o644)
	os.WriteFile(filepath.Join(dir, "b.log"), []byte("world"), 0o644)
	env := &stubHookEnv{fsRoot: dir, diskFree: 42, queueLens: map[string]int{"m1": 3}}
	// Confinement is pinned at the Go level (this Starlark version has no
	// try/except for the hook to catch a capability error with).
	if _, err := env.FileRead("../escape"); err == nil {
		t.Fatal("fs escape: expected an error")
	}
	src := `
def main(state):
    names = bevin.dir_list("", "*.log")
    body = bevin.file_read("a.log")
    return {"fire": True,
            "context": {"logs": names, "body": body,
                        "disk": bevin.disk_free_pct(), "queue": bevin.model_queue_len("m1")},
            "reason": "ok"}
`
	res, err := evalHook(src, env, nil, time.Minute)
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	c := res.Context
	if len(c["logs"].([]any)) != 2 || c["body"] != "hello" {
		t.Errorf("fs: %v", c)
	}
	if c["disk"] != int64(42) || c["queue"] != int64(3) {
		t.Errorf("metrics: %v", c)
	}
}

// TestEvalHookStateArg pins the state dict: the job's clock state reaches
// main(state) (the "activity since last scan" anchor).
func TestEvalHookStateArg(t *testing.T) {
	env := &stubHookEnv{}
	src := `
def main(state):
    return {"fire": True, "context": {"last": state["last_scan_at"], "job": state["job_id"]}, "reason": "ok"}
`
	res, err := evalHook(src, env, map[string]any{"job_id": "j9", "last_scan_at": int64(12345)}, time.Minute)
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if res.Context["last"] != int64(12345) || res.Context["job"] != "j9" {
		t.Errorf("state: %v", res.Context)
	}
}

// TestUnusedSkillKeysExcludeHarness: harness skills are STRUCTURALLY out of
// the curation pass's data (scoping is policy in the data, not an
// instruction the model has to follow) — even with zero load records (the
// "never loaded = unused" case that used to feed the model a harness key),
// no "harness:<name>" key may appear.
func TestUnusedSkillKeysExcludeHarness(t *testing.T) {
	a, _, _ := newTestAgent(t)
	t.Cleanup(a.Close)
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	env := a.newHookEnv("u1")
	// A fresh store: no user skills, no workspaces — the old code returned
	// one harness:<name> key per built-in skill (all never-loaded); the
	// new code returns nothing at all.
	keys := env.unusedSkillKeys(us)
	if len(keys) != 0 {
		t.Fatalf("unused keys on an empty store = %v, want none (harness skills are excluded)", keys)
	}
}
