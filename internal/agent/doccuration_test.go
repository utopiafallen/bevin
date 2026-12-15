package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// The recurring doc-curation task (cron built-in #3): the built-in's row, the
// hook's working-set
// re-check, and the engine end to end (fire → stash → DONE settle stamps
// every file + consumes the stash → the 4-week window re-arms; a blocked
// pass retains the stash and re-fires).

// docCurationTasks lists this user's doc-curation tasks (by the fixed
// title).
func docCurationTasks(t *testing.T, a *Agent, handle string) []store.Task {
	t.Helper()
	us, err := a.userStore(handle)
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := us.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Task
	for _, tk := range tasks {
		if tk.Title == DocCurationTaskTitle {
			out = append(out, tk)
		}
	}
	return out
}

// waitForDocCuration waits until at least one doc-curation task exists
// and returns the newest.
func waitForDocCuration(t *testing.T, a *Agent, handle string) store.Task {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if list := docCurationTasks(t, a, handle); len(list) > 0 {
			return list[len(list)-1]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no doc-curation task appeared (got %d)", len(docCurationTasks(t, a, handle)))
	return store.Task{}
}

// TestDocCurationCronJobDef pins built-in #3's row: the system-owned
// 1-minute schedule, the hook, the task action with the mem_end binding,
// and — a fresh store synced by the first open — ALL THREE built-ins
// present.
func TestDocCurationCronJobDef(t *testing.T) {
	j := docCurationCronJobDef()
	if j.ID != "doc-curation" || j.Name != DocCurationTaskTitle || j.Owner != "system" {
		t.Fatalf("row identity: %+v", j)
	}
	if !j.Enabled || j.ScheduleKind != "interval" || j.ScheduleValue != "1m" {
		t.Fatalf("schedule: %+v", j)
	}
	if j.ActionKind != "task" || j.HookSource == "" || j.NextDueAt != 0 {
		t.Fatalf("action: kind=%s hook_empty=%v next_due=%d", j.ActionKind, j.HookSource == "", j.NextDueAt)
	}
	var cfg struct {
		Title    string `json:"title"`
		MemStart any    `json:"mem_start"`
		MemEnd   string `json:"mem_end"`
	}
	if err := json.Unmarshal([]byte(j.ActionConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Title != DocCurationTaskTitle || cfg.MemEnd != "context.mem_end" {
		t.Fatalf("action config: %+v", cfg)
	}
	var desc struct {
		Description string `json:"description"`
	}
	_ = json.Unmarshal([]byte(j.ActionConfig), &desc)
	if !strings.Contains(desc.Description, "{{context.file_list}}") {
		t.Fatal("description lacks the file_list binding")
	}

	// All three built-ins in a fresh store (the first open's sync).
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := us.ListCronJobs()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]*store.CronJob{}
	for _, job := range jobs {
		seen[job.ID] = job
	}
	for _, id := range []string{"memory-curation", "skill-curation", "doc-curation"} {
		job, ok := seen[id]
		if !ok || job.Owner != "system" {
			t.Fatalf("built-in %s missing or not system-owned (jobs: %v)", id, seen)
		}
	}
}

// TestDocCurationHookTriggers pins the hook's decision matrix: the
// curation_active guard, the empty working set (the windows gate), and
// the fire with its context bundle (mem_end = the max doc mtime, the
// file dicts, the rendered file list).
func TestDocCurationHookTriggers(t *testing.T) {
	env := &stubHookEnv{
		nowVal:      1_000_000,
		maxDocMtime: 900,
		docWorkSet:  []map[string]any{}, // nothing due
	}
	eval := func() (*hookResult, error) {
		return evalHook(docCurationHook, env, map[string]any{"job_id": "doc-curation"}, time.Minute)
	}

	// Guard: a queued/running pass skips.
	env.curationActive = true
	res, err := eval()
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if res.Fire || !strings.Contains(res.Reason, "already queued or running") {
		t.Fatalf("guard: %+v", res)
	}
	env.curationActive = false

	// Nothing due (the windows gate): skip with the window reason.
	res, err = eval()
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if res.Fire || res.Reason != "no agent docs due (2-week grace / 4-week window)" {
		t.Fatalf("rest: %+v", res)
	}

	// Two docs due: fire with the full context bundle.
	env.docWorkSet = []map[string]any{
		{"id": int64(7), "workspace_id": "ws1", "workspace_title": "W1", "path": "notes/a.md", "mtime": int64(800), "last_curated_at": int64(0)},
		{"id": int64(9), "workspace_id": "ws2", "workspace_title": "W2", "path": "b.md", "mtime": int64(850), "last_curated_at": int64(500)},
	}
	res, err = eval()
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if !res.Fire || res.Reason != "curating 2 agent docs" {
		t.Fatalf("fire: %+v", res)
	}
	if res.Context["mem_end"] != int64(900) {
		t.Fatalf("mem_end = %v, want the max doc mtime (900)", res.Context["mem_end"])
	}
	files, ok := res.Context["files"].([]any)
	if !ok || len(files) != 2 {
		t.Fatalf("files: %v", res.Context["files"])
	}
	f0, _ := files[0].(map[string]any)
	if f0["workspace_id"] != "ws1" || f0["path"] != "notes/a.md" || f0["workspace_title"] != "W1" {
		t.Fatalf("file dict: %v", f0)
	}
	list, _ := res.Context["file_list"].(string)
	if !strings.Contains(list, "- ws1 / notes/a.md  (workspace \"W1\")") || !strings.Contains(list, "- ws2 / b.md  (workspace \"W2\")") {
		t.Fatalf("file_list = %q, want the rendered lines", list)
	}
}

// seedDueDoc adds an AGENT doc to ws with mtime n days ago (RFC3339 UTC —
// the column's type) and returns its row.
func seedDueDoc(t *testing.T, us *store.UserStore, ws *store.Workspace, name string, daysAgo int) store.WorkspaceFile {
	t.Helper()
	mtime := time.Now().Add(-time.Duration(daysAgo) * 24 * time.Hour).UTC().Format(time.RFC3339Nano)
	if err := us.UpsertWorkspaceFile(ws.ID, name, name, 10, "h", "agent", "doc", mtime); err != nil {
		t.Fatalf("UpsertWorkspaceFile: %v", err)
	}
	rows, err := us.ListWorkspaceFiles(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("seeded %s not in %v", name, rows)
	return store.WorkspaceFile{}
}

// TestDocCurationSpawnsSettlesRearms: the engine end to end. An agent
// doc past BOTH windows fires the pass; the fire-time working set is
// stashed in user_state; the DONE settle stamps every listed file
// last_curated_at + consumes the stash; the 4-week window re-arms (no
// re-fire), and the scope is airtight — a fresh agent doc (inside the
// 2-week grace) and an old USER doc never enter the pass.
func TestDocCurationSpawnsSettlesRearms(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.providers["m1"] = &fakeProvider{replies: []string{"no changes needed."}}
	if _, err := a.CreateConversation(context.Background(), "u1", "chat", "", ""); err != nil {
		t.Fatal(err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	ws, err := us.CreateWorkspace("Deploy Docs", "the runbook", "")
	if err != nil {
		t.Fatal(err)
	}
	doc := seedDueDoc(t, us, ws, "runbook.md", 30) // 30 days: past both windows

	// The working set agrees with the store (the hook's data).
	due, err := us.AgentDocsDueForCuration(
		time.Now().Add(-14*24*time.Hour).UTC().Format(time.RFC3339Nano),
		time.Now().Add(-28*24*time.Hour).UTC().Format(time.RFC3339Nano), 20)
	if err != nil || len(due) != 1 || due[0].ID != doc.ID {
		t.Fatalf("working set = %v (err %v), want the one old agent doc", due, err)
	}

	forceCronTick(t, a, "u1")
	task := waitForDocCuration(t, a, "u1")
	if task.MemoryStart != nil && *task.MemoryStart != 0 {
		t.Fatalf("mem_start = %v, want 0", task.MemoryStart)
	}
	if task.MemoryEnd == nil || *task.MemoryEnd <= 0 {
		t.Fatalf("mem_end = %v, want the fire-time max doc mtime", task.MemoryEnd)
	}
	// The task's description carries the rendered file list.
	if !strings.Contains(task.Description, ws.ID+" / runbook.md") || !strings.Contains(task.Description, "Deploy Docs") {
		t.Fatalf("task description lacks the file list: %q", task.Description)
	}
	// The fire-time working set was stashed (the settle's stamp list).
	stash, ok, err := us.GetUserState(store.UserStateKeyDocCurationWorkSet)
	if err != nil || !ok {
		t.Fatalf("stash missing (ok=%v, err=%v)", ok, err)
	}
	var entries []docCurationWorkSetEntry
	if err := json.Unmarshal([]byte(stash), &entries); err != nil || len(entries) != 1 ||
		entries[0].WorkspaceID != ws.ID || entries[0].Path != "runbook.md" {
		t.Fatalf("stash = %q (err %v), want the fire-time file", stash, err)
	}

	done := waitTaskState(t, a, "u1", task.ID, "done")
	if done.ConversationID == nil || *done.ConversationID == "" {
		t.Fatal("the done pass has no owned conversation")
	}
	// The DONE settle stamped the file + consumed the stash.
	rows, err := us.ListWorkspaceFiles(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].LastCuratedAt == nil || *rows[0].LastCuratedAt == "" {
		t.Fatalf("last_curated_at not stamped after the done settle: %+v", rows[0])
	}
	if _, ok, _ := us.GetUserState(store.UserStateKeyDocCurationWorkSet); ok {
		t.Fatal("the done settle left the stash (it must consume it)")
	}
	// The 4-week window re-armed: a tick finds nothing due.
	forceCronTick(t, a, "u1")
	if list := docCurationTasks(t, a, "u1"); len(list) != 1 {
		t.Fatalf("%d passes after the done settle, want 1 (window re-armed)", len(list))
	}

	// The scope: a FRESH agent doc (inside the 2-week grace) and an old
	// USER doc (provenance frozen) never enter the pass.
	seedDueDoc(t, us, ws, "fresh.md", 3)
	if err := us.UpsertWorkspaceFile(ws.ID, "userdoc.md", "userdoc.md", 10, "h", "user", "doc",
		time.Now().Add(-30*24*time.Hour).UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	forceCronTick(t, a, "u1")
	if list := docCurationTasks(t, a, "u1"); len(list) != 1 {
		t.Fatalf("%d passes with only in-grace/user docs due, want 1 (the scope)", len(list))
	}
	// And the scope at the store level: the working set sees neither.
	due, err = us.AgentDocsDueForCuration(
		time.Now().Add(-14*24*time.Hour).UTC().Format(time.RFC3339Nano),
		time.Now().Add(-28*24*time.Hour).UTC().Format(time.RFC3339Nano), 20)
	if err != nil || len(due) != 0 {
		t.Fatalf("working set = %v (err %v), want empty (fresh agent doc in grace, user doc excluded)", due, err)
	}
}

// TestDocCurationBlockedRetainsStash: a blocked pass never settles — the
// stash stays (the retry's stamp list) and the next tick re-fires (the
// re-fire overwrites the stash with the fresh working set).
func TestDocCurationBlockedRetainsStash(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	// Both models broken: the failover (PROVIDER HEALTH) switches the run
	// to m2 once, m2 fails too — blocked either way; the fake keeps the
	// test off the real (unreachable) m2 endpoint.
	a.providers["m1"] = errProvider{err: fmt.Errorf("model exploded")}
	a.providers["m2"] = errProvider{err: fmt.Errorf("model exploded")}
	if _, err := a.CreateConversation(context.Background(), "u1", "chat", "", ""); err != nil {
		t.Fatal(err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	ws, err := us.CreateWorkspace("Docs", "", "")
	if err != nil {
		t.Fatal(err)
	}
	seedDueDoc(t, us, ws, "old.md", 30)

	forceCronTick(t, a, "u1")
	task := waitForDocCuration(t, a, "u1")
	waitTaskState(t, a, "u1", task.ID, "blocked")
	// The BLOCKED pass left the stash.
	if v, ok, _ := us.GetUserState(store.UserStateKeyDocCurationWorkSet); !ok || !strings.Contains(v, "old.md") {
		t.Fatalf("the blocked pass consumed the stash (ok=%v, v=%q)", ok, v)
	}
	//...and the next tick re-fires (a fresh attempt).
	forceCronTick(t, a, "u1")
	second := waitForDocCuration(t, a, "u1")
	if second.ID == task.ID {
		t.Fatal("the re-fire returned the blocked task")
	}
	waitTaskState(t, a, "u1", second.ID, "blocked")
	// The file was never stamped (only DONE settles).
	rows, err := us.ListWorkspaceFiles(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].LastCuratedAt != nil && *rows[0].LastCuratedAt != "" {
		t.Fatalf("the blocked passes stamped the file: %+v", rows[0])
	}
}
