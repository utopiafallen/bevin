// Tests for the cron engine (internal/agent/cronsystem.go): the generic
// schedule + hook + action semantics that the curation tests only exercise
// through built-in #1 — context binding, the notify/log actions, the
// fire-once catch-up, hook-error retry, the state handoff
// (state.last_context), and the built-in sync's clock preservation.
//
// These tests drive the engine deterministically with forceCronTick (the
// curation test file): the real 1 s poll + the job's own period are pinned
// by the store tests; here every evaluation is a synchronous, single
// tick.
package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// insertTestJob creates a USER-owned job in the user's store (the engine's
// tests exercise the generic engine; the curation tests cover built-in
// #1). Sane defaults are filled in; NextDueAt 0 = due on the next tick.
func insertTestJob(t *testing.T, a *Agent, handle string, j store.CronJob) *store.CronJob {
	t.Helper()
	if j.ID == "" {
		t.Fatal("insertTestJob: ID required")
	}
	if j.Owner == "" {
		j.Owner = "user"
	}
	if !j.Enabled {
		j.Enabled = true
	}
	if j.ScheduleKind == "" {
		j.ScheduleKind = "interval"
	}
	if j.ScheduleValue == "" {
		j.ScheduleValue = "1m"
	}
	us, err := a.userStore(handle)
	if err != nil {
		t.Fatal(err)
	}
	if err := us.UpsertCronJob(j); err != nil {
		t.Fatal(err)
	}
	return &j
}

// TestCronEmptyHookLogAction: an empty hook source = always fire; the log
// action appends one line to a path confined to the user's data dir.
func TestCronEmptyHookLogAction(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()
	conv, err := a.CreateConversation(context.Background(), "u1", "chat", "", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	_ = conv
	insertTestJob(t, a, "u1", store.CronJob{
		ID: "log-job", Name: "log job", ActionKind: "log",
		ActionConfig: `{"path":"engine/heartbeat.log"}`,
	})
	forceCronTick(t, a, "u1")

	p := filepath.Join(dir, "users", "u1", "engine", "heartbeat.log")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("log action did not write %s: %v", p, err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 1 {
		t.Fatalf("log has %d lines, want 1 (one tick, one line)\n%s", len(lines), b)
	}
	if !strings.Contains(lines[0], `job="log job"`) {
		t.Fatalf("log line missing the job name: %q", lines[0])
	}
}

// TestCronCatchUpFireOnce: a job overdue by many periods (the downtime
// catch-up) gets exactly ONE evaluation — not a burst of the missed
// ticks — and its clock lands a full period from the tick (fire-once
// semantics, user-specified).
func TestCronCatchUpFireOnce(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()
	conv, err := a.CreateConversation(context.Background(), "u1", "chat", "", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	_ = conv
	before := time.Now().Unix()
	overdue := before - 1000*60 // ~16 h overdue: 16 missed periods
	insertTestJob(t, a, "u1", store.CronJob{
		ID: "catchup-job", Name: "catchup", ActionKind: "log",
		ActionConfig: `{"path":"engine/catchup.log"}`,
		NextDueAt:    overdue,
	})

	a.crons.tick() // the single due evaluation (no forcing needed)

	p := filepath.Join(dir, "users", "u1", "engine", "catchup.log")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("catch-up tick did not fire: %v", err)
	}
	if n := strings.Count(string(b), "\n"); n != 1 {
		t.Fatalf("catch-up fired %d times, want 1 (fire-once — no burst)\n%s", n, b)
	}
	us, _ := a.userStore("u1")
	j, err := us.GetCronJob("catchup-job")
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now().Unix()
	// The clock is a full period from the TICK (now), not from the
	// overdue point (now - 16h + 1m would still be past — the burst case).
	if j.NextDueAt <= after || j.NextDueAt > after+60 {
		t.Fatalf("next_due_at = %d (now %d), want a full 1m period from the tick — got %s",
			j.NextDueAt, after, time.Unix(j.NextDueAt, 0).Format(time.RFC3339))
	}
}

// TestCronHookErrorRetriesAtOwnCadence: a hook that errors is recorded
// (status error + the reason), consumes the tick (next_due advances a full
// period — the job retries at its own cadence, it does not hot-loop), and
// the action never runs.
func TestCronHookErrorRetriesAtOwnCadence(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()
	conv, err := a.CreateConversation(context.Background(), "u1", "chat", "", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	_ = conv
	// bevin.does_not_exist: a capability the module does not provide —
	// a hook error (this Starlark has no try/except; the engine is the
	// error boundary).
	insertTestJob(t, a, "u1", store.CronJob{
		ID: "err-job", Name: "err job", ActionKind: "log",
		HookSource: "def main(state):\n    return bevin.does_not_exist()\n",
	})

	forceCronTick(t, a, "u1")
	us, _ := a.userStore("u1")
	j, err := us.GetCronJob("err-job")
	if err != nil {
		t.Fatal(err)
	}
	if j.LastStatus != "error" {
		t.Fatalf("last_status = %q, want error", j.LastStatus)
	}
	if !strings.Contains(j.LastReason, "does_not_exist") {
		t.Fatalf("last_reason = %q, want the hook error", j.LastReason)
	}
	if j.NextDueAt <= time.Now().Unix() {
		t.Fatalf("next_due_at = %d not advanced — the error tick must be consumed (own-cadence retry, no hot loop)", j.NextDueAt)
	}
	if _, err := os.Stat(filepath.Join(dir, "users", "u1", "engine", "err-job.log")); !os.IsNotExist(err) {
		t.Fatal("the action ran despite the hook error")
	}
	// The audit keeps both failed ticks (the second forced evaluation).
	forceCronTick(t, a, "u1")
	runs, err := us.ListCronRuns("err-job", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("run audit has %d rows, want 2 (each failed tick leaves one)", len(runs))
	}
	for _, r := range runs {
		if r.Status != "error" || r.Fired {
			t.Fatalf("audit row = {fired:%v status:%q}, want the error record", r.Fired, r.Status)
		}
	}
}

// TestCronTaskContextBinding: the hook's context binds into the task action
// per the design log's binding rule — {{context.path}} textual
// substitution in the description (the filtered bug list rides the prompt
// verbatim, zero gathering turns) and context.<path> VALUE binding for the
// closed memory range.
func TestCronTaskContextBinding(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.providers["m1"] = &fakeProvider{replies: []string{"ok"}}
	conv, err := a.CreateConversation(context.Background(), "u1", "chat", "", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	_ = conv
	insertTestJob(t, a, "u1", store.CronJob{
		ID: "bug-job", Name: "bug triage", ActionKind: "task",
		HookSource: `def main(state):
    return {"fire": True,
            "context": {"bugs": "BUG-1 disk full; BUG-2 oom",
                        "mem_start": 5, "mem_end": 9},
            "reason": "2 active bugs"}
`,
		ActionConfig: `{"title":"Bug triage",
		                  "description":"Review and file fixes for:\n{{context.bugs}}",
		                  "mem_start":"context.mem_start",
		                  "mem_end":"context.mem_end"}`,
	})
	forceCronTick(t, a, "u1")

	us, _ := a.userStore("u1")
	tasks, err := us.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	var task *store.Task
	for i := range tasks {
		if tasks[i].Title == "Bug triage" {
			task = &tasks[i]
		}
	}
	if task == nil {
		t.Fatal("the task action did not spawn its task")
	}
	if !strings.Contains(task.Description, "BUG-1 disk full; BUG-2 oom") {
		t.Fatalf("description = %q, want the {{context.bugs}} substitution verbatim", task.Description)
	}
	if task.MemoryStart == nil || *task.MemoryStart != 5 {
		t.Fatalf("memory_start = %v, want 5 (the context.mem_start value binding)", task.MemoryStart)
	}
	if task.MemoryEnd == nil || *task.MemoryEnd != 9 {
		t.Fatalf("memory_end = %v, want 9 (the context.mem_end value binding)", task.MemoryEnd)
	}
	// The audit row keeps the fired context + the task link.
	run, err := us.LastFiredCronRun("bug-job")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(run.Context, "BUG-1 disk full") {
		t.Fatalf("audit context = %q, want the hook's payload (what the task was handed)", run.Context)
	}
	if run.TaskID != task.ID {
		t.Fatalf("audit task_id = %q, want %q", run.TaskID, task.ID)
	}
}

// TestCronNotifyAction: the notify action delivers through the Agent's
// CronNotify seam (the server wires it to the push client) with the
// {{context.path}} substitution applied, and its audit row closes at fire
// time (instant action — no in-flight mark).
func TestCronNotifyAction(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	conv, err := a.CreateConversation(context.Background(), "u1", "chat", "", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	_ = conv
	var gotTitle, gotBody string
	var gotHandle string
	a.CronNotify = func(handle, title, body string) {
		gotHandle, gotTitle, gotBody = handle, title, body
	}
	insertTestJob(t, a, "u1", store.CronJob{
		ID: "notify-job", Name: "alert", ActionKind: "notify",
		HookSource: `def main(state):
    return {"fire": True, "context": {"n": 3, "detail": "3 items pending"},
            "reason": "threshold"}
`,
		ActionConfig: `{"title":"{{context.n}} items waiting", "body":"{{context.detail}}"}`,
	})
	forceCronTick(t, a, "u1")

	if gotHandle != "u1" || gotTitle != "3 items waiting" || gotBody != "3 items pending" {
		t.Fatalf("CronNotify got (handle=%q title=%q body=%q), want (u1, '3 items waiting', '3 items pending')",
			gotHandle, gotTitle, gotBody)
	}
	us, _ := a.userStore("u1")
	run, err := us.LastFiredCronRun("notify-job")
	if err != nil {
		t.Fatal(err)
	}
	if run.FinishedAt == nil {
		t.Fatal("the notify action's audit row must close at fire time (instant — no in-flight)")
	}
	if run.TaskID != "" {
		t.Fatalf("notify action's audit row carries task_id %q, want none", run.TaskID)
	}
}

// TestCronSkipWhileRunningGeneric: the skip-while-running instance
// semantics (user-locked: cron jobs do not queue behind themselves) holds
// for any task action — not just the curation built-in: a second due tick
// while the first instance's task is still running is skipped ENTIRELY
// (no hook, no action), and the tick is consumed.
func TestCronSkipWhileRunningGeneric(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	gp := &gateProvider{gate: make(chan struct{})} // holds the turn: the task stays in-progress
	a.providers["m1"] = gp
	conv, err := a.CreateConversation(context.Background(), "u1", "chat", "", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	_ = conv
	insertTestJob(t, a, "u1", store.CronJob{
		ID: "held-job", Name: "held", ActionKind: "task",
		ActionConfig: `{"title":"held task","description":"d"}`,
	})

	forceCronTick(t, a, "u1") // fires: the task spawns (and is held)
	us, _ := a.userStore("u1")
	tasks, _ := us.ListTasks()
	if len(tasks) != 1 || tasks[0].Title != "held task" {
		t.Fatalf("tasks = %v, want the one spawned held task", tasks)
	}
	forceCronTick(t, a, "u1") // due again while in flight: skipped entirely
	tasks, _ = us.ListTasks()
	if len(tasks) != 1 {
		t.Fatalf("%d tasks with one still running, want 1 (skip-while-running — no self-queueing)", len(tasks))
	}
	runs, err := us.ListCronRuns("held-job", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("run audit has %d rows, want 2", len(runs))
	}
	// Newest first: the skip, then the fire.
	if runs[0].Status != "skipped-running" || runs[0].Fired {
		t.Fatalf("newest audit row = {fired:%v status:%q}, want the skip record", runs[0].Fired, runs[0].Status)
	}
	if runs[1].Status != "fired" || !runs[1].Fired {
		t.Fatalf("older audit row = {fired:%v status:%q}, want the fire record", runs[1].Fired, runs[1].Status)
	}
	close(gp.gate)
	waitTaskState(t, a, "u1", tasks[0].ID, "done")
}

// TestCronStateHandoff: state.last_context is the job's most recent FIRED
// run's context (the "since last run" record — the bug-tracker hook anchors
// its next scan on it). Run 1 sees None; run 2 sees run 1's payload.
func TestCronStateHandoff(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()
	conv, err := a.CreateConversation(context.Background(), "u1", "chat", "", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	_ = conv
	insertTestJob(t, a, "u1", store.CronJob{
		ID: "handoff-job", Name: "handoff", ActionKind: "log",
		ActionConfig: `{"path":"engine/handoff.log"}`,
		HookSource: `def main(state):
    last = state.get("last_context")
    if last == None:
        return {"fire": True, "context": {"n": 1}, "reason": "first run"}
    return {"fire": True, "context": {"n": last["n"] + 1},
            "reason": "continued from " + str(last["n"])}
`,
	})
	forceCronTick(t, a, "u1")
	forceCronTick(t, a, "u1")

	b, err := os.ReadFile(filepath.Join(dir, "users", "u1", "engine", "handoff.log"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 {
		t.Fatalf("log has %d lines, want 2 (one per fired tick)\n%s", len(lines), b)
	}
	// Newest line is the SECOND run: it must have seen run 1's payload.
	if !strings.Contains(lines[1], `"n":2`) {
		t.Fatalf("second line = %q, want the continued count n=2 (state.last_context handoff)", lines[1])
	}
	if !strings.Contains(lines[1], "continued from 1") {
		t.Fatalf("second line = %q, want the reason built from state.last_context", lines[1])
	}
	if !strings.Contains(lines[0], `"n":1`) {
		t.Fatalf("first line = %q, want the initial n=1", lines[0])
	}
}

// TestCronSyncBuiltinsPreservesClock: the built-in sync (boot re-sync and
// first-open sync) overwrites a system row's drifted DEFINITION but never
// its clock state — a restart loses nothing of where the job is in its
// period. A user-owned row is never touched at all.
func TestCronSyncBuiltinsPreservesClock(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	conv, err := a.CreateConversation(context.Background(), "u1", "chat", "", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	_ = conv
	us, _ := a.userStore("u1") // first open: the built-in is synced in

	// Simulate the clock moving (a tick fired) — the state a restart must
	// preserve.
	adv := time.Now().Unix() + 999
	if err := us.AdvanceCronJob(curationCronJobID, time.Now().Unix(), "fired", "test", adv); err != nil {
		t.Fatal(err)
	}
	// A user job coexists in the same store.
	userJob := insertTestJob(t, a, "u1", store.CronJob{
		ID: "user-job", Name: "user job", ActionKind: "log",
		HookSource: "user-defined hook",
	})
	_ = userJob

	// The re-sync (a later first-open / boot pass over the same store).
	a.crons.syncBuiltinsFor(us)

	bi, err := us.GetCronJob(curationCronJobID)
	if err != nil {
		t.Fatal(err)
	}
	if bi.HookSource != curationCronHook {
		t.Fatal("the built-in's definition was not (re)applied by the sync")
	}
	if bi.NextDueAt != adv {
		t.Fatalf("next_due_at = %d after re-sync, want %d (the clock state must survive)", bi.NextDueAt, adv)
	}
	if bi.LastStatus != "fired" {
		t.Fatalf("last_status = %q after re-sync, want fired (the clock state must survive)", bi.LastStatus)
	}
	uj, err := us.GetCronJob("user-job")
	if err != nil {
		t.Fatal(err)
	}
	if uj.HookSource != "user-defined hook" {
		t.Fatalf("the user job's hook = %q after the sync — user rows must never be touched", uj.HookSource)
	}
}
