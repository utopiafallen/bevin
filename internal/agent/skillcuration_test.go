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

// The recurring skill-curation task (cron built-in #2): the built-in's row,
// the hook's trigger matrix,
// the engine end to end (change trigger + watermark, the tool-surface
// diff's consumption on DONE vs retention on BLOCKED, the spawn guard),
// and the task conversation's tool surface.

// skillCurationTasks lists this user's skill-curation tasks (by the
// fixed title).
func skillCurationTasks(t *testing.T, a *Agent, handle string) []store.Task {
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
		if tk.Title == SkillCurationTaskTitle {
			out = append(out, tk)
		}
	}
	return out
}

// waitForSkillCuration waits until at least one skill-curation task
// exists and returns the newest.
func waitForSkillCuration(t *testing.T, a *Agent, handle string) store.Task {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if list := skillCurationTasks(t, a, handle); len(list) > 0 {
			return list[len(list)-1]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no skill-curation task appeared (got %d)", len(skillCurationTasks(t, a, handle)))
	return store.Task{}
}

// backdateSkill moves a skill's updated_at into the past (outside the
// 24h settle window when ago > skillCurationUpdateGrace) — the
// change-trigger tests' fixtures, so the pass isn't blocked by the
// settle window (a just-created skill is in active iteration).
func backdateSkill(t *testing.T, us *store.UserStore, name string, ago time.Duration) {
	t.Helper()
	if err := us.SetSkillUpdatedAt(name, time.Now().UTC().Add(-ago).Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("backdateSkill(%s): %v", name, err)
	}
}

// TestSkillCurationCronJobDef pins built-in #2's row: the system-owned
// 1-minute schedule, the hook, the task action with the context
// bindings, and — a fresh store synced by the first open — BOTH built-
// in jobs present (mirroring built-in #1).
func TestSkillCurationCronJobDef(t *testing.T) {
	j := skillCurationCronJobDef()
	if j.ID != "skill-curation" || j.Name != SkillCurationTaskTitle || j.Owner != "system" {
		t.Fatalf("row identity: %+v", j)
	}
	if !j.Enabled || j.ScheduleKind != "interval" || j.ScheduleValue != "1m" {
		t.Fatalf("schedule: %+v", j)
	}
	if j.ActionKind != "task" || j.HookSource == "" || j.NextDueAt != 0 {
		t.Fatalf("action: kind=%s hook_empty=%v next_due=%d", j.ActionKind, j.HookSource == "", j.NextDueAt)
	}
	var cfg struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		MemStart    string `json:"mem_start"`
		MemEnd      string `json:"mem_end"`
	}
	if err := json.Unmarshal([]byte(j.ActionConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Title != SkillCurationTaskTitle || cfg.MemStart != "context.mem_start" || cfg.MemEnd != "context.mem_end" {
		t.Fatalf("action config: %+v", cfg)
	}
	if !strings.Contains(cfg.Description, "{{context.mem_end}}") {
		t.Fatal("description lacks the mem_end binding")
	}

	// Both built-ins in a fresh store (the first open's sync).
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
	for _, id := range []string{"memory-curation", "skill-curation"} {
		job, ok := seen[id]
		if !ok || job.Owner != "system" {
			t.Fatalf("built-in %s missing or not system-owned (jobs: %v)", id, seen)
		}
	}
}

// TestSkillCurationHookTriggers pins the hook's trigger matrix (the
// Starlark source compiles and the Go constants splice correctly): the
// curation_active guard, the change trigger (max updated_at >
// watermark), the pending tool-surface diff, the 30-day periodic
// cadence (and its boundary), and the context bundle (mem_start 0,
// mem_end, the tool-surface lists, the unused keys, the current tools).
func TestSkillCurationHookTriggers(t *testing.T) {
	baseState := func(lfa any) map[string]any {
		return map[string]any{"job_id": "skill-curation", "last_fired_at": lfa}
	}
	state := func(diff any, unused []string, tools []string) map[string]any {
		return map[string]any{
			"diff":   diff,
			"unused": unused,
			"tools":  tools,
		}
	}
	env := &stubHookEnv{
		nowVal:             1_000_000,
		watermark:          100,
		maxSkillUpdated:    100,
		skillCurationState: state(nil, []string{"global:deploy-cli"}, []string{"remember", "skill_load"}),
	}
	eval := func() (*hookResult, error) {
		return evalHook(skillCurationHook, env, baseState(env.nowVal-3600), time.Minute)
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

	// Nothing to curate: watermark current, no diff, recently fired.
	res, err = eval()
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if res.Fire || res.Reason != "nothing to curate" {
		t.Fatalf("rest: %+v", res)
	}

	// Trigger (a): a skill changed since the last pass.
	env.maxSkillUpdated = 101
	res, err = eval()
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if !res.Fire || !strings.Contains(res.Reason, "skills changed") {
		t.Fatalf("change trigger: %+v", res)
	}
	if res.Context["mem_start"] != int64(0) || res.Context["mem_end"] != int64(101) {
		t.Fatalf("context range: %v", res.Context)
	}
	tools, ok := res.Context["tools"].([]any)
	if !ok || len(tools) != 2 || tools[0] != "remember" {
		t.Fatalf("context tools: %v", res.Context["tools"])
	}
	removed, _ := res.Context["removed_tools"].([]any)
	if len(removed) != 0 {
		t.Fatalf("removed_tools without a diff: %v", removed)
	}
	// The unused list rides through.
	unused, _ := res.Context["unused"].([]any)
	if len(unused) != 1 || unused[0] != "global:deploy-cli" {
		t.Fatalf("context unused: %v", res.Context["unused"])
	}
	env.maxSkillUpdated = 100

	// The settle window: a change INSIDE the 24h grace is not a trigger
	// (the skill is in active iteration), exactly at the boundary it
	// fires (>=), one second short it does not.
	env.maxSkillUpdated = env.nowVal - 3600 // 1h ago
	res, err = eval()
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if res.Fire {
		t.Fatalf("change inside the settle window fired: %+v", res)
	}
	env.maxSkillUpdated = env.nowVal - int64(skillCurationUpdateGrace.Seconds()) // exactly 24h
	res, err = eval()
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if !res.Fire || !strings.Contains(res.Reason, "skills changed") {
		t.Fatalf("change at the settle boundary did not fire: %+v", res)
	}
	env.maxSkillUpdated = env.nowVal - int64(skillCurationUpdateGrace.Seconds()) + 1 // 1s short
	res, err = eval()
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if res.Fire {
		t.Fatalf("change 1s short of the settle window fired: %+v", res)
	}
	env.maxSkillUpdated = 100

	// Trigger (b): a pending tool-surface diff.
	env.skillCurationState = state(
		map[string]any{"removed": []string{"old-tool"}, "added": []string{"new-tool"}, "at": "x"},
		[]string{}, []string{"remember"},
	)
	res, err = eval()
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if !res.Fire || !strings.Contains(res.Reason, "tool surface changed") {
		t.Fatalf("diff trigger: %+v", res)
	}
	rm, _ := res.Context["removed_tools"].([]any)
	ad, _ := res.Context["added_tools"].([]any)
	if len(rm) != 1 || rm[0] != "old-tool" || len(ad) != 1 || ad[0] != "new-tool" {
		t.Fatalf("diff context: removed=%v added=%v", rm, ad)
	}
	env.skillCurationState = state(nil, []string{}, []string{"remember"})

	// Trigger (c): the periodic cadence (30 days) — and its boundary.
	lfaOld := int64(env.nowVal - int64(skillCurationPeriod.Seconds()) - 60)
	res, err = evalHook(skillCurationHook, env, baseState(lfaOld), time.Minute)
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if !res.Fire || !strings.Contains(res.Reason, "periodic pass") {
		t.Fatalf("periodic trigger: %+v", res)
	}
	lfaRecent := int64(env.nowVal - int64(skillCurationPeriod.Seconds()) + 60)
	res, err = evalHook(skillCurationHook, env, baseState(lfaRecent), time.Minute)
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if res.Fire {
		t.Fatalf("periodic boundary fired early: %+v", res)
	}

	// First run (no last_fired_at): only the change trigger can fire.
	res, err = evalHook(skillCurationHook, env, baseState(nil), time.Minute)
	if err != nil {
		t.Fatalf("evalHook: %v", err)
	}
	if res.Fire {
		t.Fatalf("first run with a current watermark fired: %+v", res)
	}
}

// TestSkillCurationSpawnsOnSkillChange: the engine end to end over the
// change trigger — a skill's first appearance backfills (watermark 0),
// the task carries the fire-time range (mem_start 0, mem_end = the max
// updated_at), a DONE pass becomes the watermark (no immediate
// re-fire), and a later edit re-fires with a newer end.
func TestSkillCurationSpawnsOnSkillChange(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.providers["m1"] = &fakeProvider{replies: []string{"curated the skills.", "curated again."}}
	if _, err := a.CreateConversation(context.Background(), "u1", "chat", "", ""); err != nil {
		t.Fatal(err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := us.CreateSkill("deploy-cli", "deploys the app", "run the deploy script", nil); err != nil {
		t.Fatal(err)
	}
	backdateSkill(t, us, "deploy-cli", 48*time.Hour) // outside the 24h settle window
	forceCronTick(t, a, "u1")                        // one evaluation: change since watermark 0 -> fire
	task := waitForSkillCuration(t, a, "u1")
	if task.MemoryStart == nil || *task.MemoryStart != 0 {
		t.Fatalf("mem_start = %v, want 0 (there is no per-skill id range)", task.MemoryStart)
	}
	if task.MemoryEnd == nil || *task.MemoryEnd <= 0 {
		t.Fatalf("mem_end = %v, want the fire-time max updated_at", task.MemoryEnd)
	}
	firstEnd := *task.MemoryEnd
	done := waitTaskState(t, a, "u1", task.ID, "done")
	if done.ConversationID == nil || *done.ConversationID == "" {
		t.Fatal("the done pass has no owned conversation")
	}

	// The DONE pass IS the watermark: a tick now finds nothing to curate.
	if wm, err := us.CurationWatermark(SkillCurationTaskTitle); err != nil || wm != firstEnd {
		t.Fatalf("watermark = %d (err %v), want the done pass's end %d", wm, err, firstEnd)
	}
	forceCronTick(t, a, "u1")
	if list := skillCurationTasks(t, a, "u1"); len(list) != 1 {
		t.Fatalf("%d passes at rest, want 1 (watermark current)", len(list))
	}

	// A later edit moves the max updated_at: the next tick re-fires with
	// a NEWER end (backdated just outside the settle window — still
	// newer than the first pass's 48h-old end).
	time.Sleep(1100 * time.Millisecond)
	if err := us.UpdateSkill("deploy-cli", "deploys the app (v2)", "run the deploy script v2"); err != nil {
		t.Fatal(err)
	}
	backdateSkill(t, us, "deploy-cli", 25*time.Hour)
	forceCronTick(t, a, "u1")
	second := waitForSkillCuration(t, a, "u1")
	if second.MemoryStart == nil || *second.MemoryStart != 0 || second.MemoryEnd == nil || *second.MemoryEnd <= firstEnd {
		t.Fatalf("second pass range = [%v, %v], want [0, > %d]", second.MemoryStart, second.MemoryEnd, firstEnd)
	}
	waitTaskState(t, a, "u1", second.ID, "done")
}

// seedSurfaceDiff simulates a build whose tool surface moved since the
// store last saw it: rewrite the stored surface (one real tool gone,
// one phantom present) and run the sync — the pending diff lands.
func seedSurfaceDiff(t *testing.T, a *Agent, us *store.UserStore) {
	t.Helper()
	current := a.tools.Names()
	old := make([]string, 0, len(current)+1)
	for _, n := range current {
		if n != "remember" {
			old = append(old, n)
		}
	}
	old = append(old, "phantom-tool")
	oldJSON, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetUserState(store.UserStateKeyToolSurface, string(oldJSON)); err != nil {
		t.Fatal(err)
	}
	a.syncToolSurface(us)
	if d := pendingToolSurfaceDiff(us); d == nil || len(d.Removed) != 1 {
		t.Fatalf("seeded diff missing: %+v", d)
	}
}

// TestSkillCurationConsumesToolSurfaceDiff: the diff's lifecycle — a
// pending diff fires the pass, a DONE pass CONSUMES it (the next tick's
// completion observation deletes the key; nothing re-fires), a BLOCKED
// pass RETAINS it (the next tick re-fires — the retry covers it).
func TestSkillCurationConsumesToolSurfaceDiff(t *testing.T) {
	t.Run("done consumes", func(t *testing.T) {
		a, _, _ := newTestAgent(t)
		defer a.Close()
		a.providers["m1"] = &fakeProvider{replies: []string{"curated the skills."}}
		us, err := a.userStore("u1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := us.CreateSkill("deploy-cli", "deploys the app", "body", nil); err != nil {
			t.Fatal(err)
		}
		seedSurfaceDiff(t, a, us)

		forceCronTick(t, a, "u1") // change + diff -> fire
		task := waitForSkillCuration(t, a, "u1")
		waitTaskState(t, a, "u1", task.ID, "done")
		// The DONE observation consumes the pending diff.
		forceCronTick(t, a, "u1")
		if _, ok, err := us.GetUserState(store.UserStateKeyToolSurfaceChanged); err != nil || ok {
			t.Fatalf("pending diff survived the done pass (ok=%v, err=%v)", ok, err)
		}
		//...and nothing re-fires (no triggers left).
		if list := skillCurationTasks(t, a, "u1"); len(list) != 1 {
			t.Fatalf("%d passes after consumption, want 1", len(list))
		}
	})

	t.Run("blocked retains", func(t *testing.T) {
		a, _, _ := newTestAgent(t)
		defer a.Close()
		// Both models broken: the failover (PROVIDER HEALTH) switches the
		// run to m2 once, m2 fails too — blocked either way; the fake keeps
		// the test off the real (unreachable) m2 endpoint.
		a.providers["m1"] = errProvider{err: fmt.Errorf("model exploded")}
		a.providers["m2"] = errProvider{err: fmt.Errorf("model exploded")}
		us, err := a.userStore("u1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := us.CreateSkill("deploy-cli", "deploys the app", "body", nil); err != nil {
			t.Fatal(err)
		}
		seedSurfaceDiff(t, a, us)

		forceCronTick(t, a, "u1")
		task := waitForSkillCuration(t, a, "u1")
		waitTaskState(t, a, "u1", task.ID, "blocked")
		// The BLOCKED observation keeps the diff: the stale-reference
		// signal is still owed a pass.
		forceCronTick(t, a, "u1")
		v, ok, err := us.GetUserState(store.UserStateKeyToolSurfaceChanged)
		if err != nil || !ok {
			t.Fatalf("the blocked pass consumed the diff (ok=%v, err=%v)", ok, err)
		}
		var d toolSurfaceDiff
		if err := json.Unmarshal([]byte(v), &d); err != nil || len(d.Removed) != 1 {
			t.Fatalf("retained diff = %q (err %v), want the original", v, err)
		}
		//...and the re-fire lands (a fresh attempt over the same signal).
		second := waitForSkillCuration(t, a, "u1")
		if second.ID == task.ID {
			t.Fatal("the re-fire returned the blocked task")
		}
		waitTaskState(t, a, "u1", second.ID, "blocked")
	})
}

// TestSkillCurationWireTools: the pass's tool surface — the skill tools
// are default user tools (the curator fetches + repairs through the
// normal skill tools; no wire grant needed), while the task-conversation
// withholdings hold: the cron tools, interactive_exec, and set_profile
// (the memory curation's sole-writer surface does not extend to this
// pass).
func TestSkillCurationWireTools(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	start, end := int64(0), int64(10)
	task, err := us.CreateTaskNew(store.TaskNew{
		Title: SkillCurationTaskTitle, Description: "d", MemStart: &start, MemEnd: &end,
	})
	if err != nil {
		t.Fatal(err)
	}
	convID, err := a.CreateConversation(context.Background(), "u1", "task: "+SkillCurationTaskTitle, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetTaskConversation(task.ID, convID); err != nil {
		t.Fatal(err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	wire := a.wireTools(us, conv, "u1")

	for _, name := range []string{
		"skill_search", "skill_load", "skill_unload",
		"skill_create", "skill_edit", "skill_delete",
		"advance_task", "remember",
	} {
		if !wireOffers(wire, name) {
			t.Errorf("%s withheld from the skill-curation conversation", name)
		}
	}
	for _, name := range []string{
		"cron_view", "cron_define", "interactive_exec", "set_profile",
	} {
		if wireOffers(wire, name) {
			t.Errorf("%s offered to the skill-curation conversation (a task withholding)", name)
		}
	}
}

// TestSkillCurationSpamGuard: while a pass is queued/running, more
// skill churn does not spawn a second one (the curation_active guard +
// the skip-while-running in-flight mark).
func TestSkillCurationSpamGuard(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	gp := &gateProvider{gate: make(chan struct{})} // holds the turn: the task stays in-progress
	a.providers["m1"] = gp
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := us.CreateSkill("deploy-cli", "deploys the app", "body", nil); err != nil {
		t.Fatal(err)
	}
	backdateSkill(t, us, "deploy-cli", 48*time.Hour) // outside the 24h settle window
	forceCronTick(t, a, "u1")
	waitForSkillCuration(t, a, "u1")

	// More churn while the pass is running: no second task.
	time.Sleep(1100 * time.Millisecond)
	if err := us.UpdateSkill("deploy-cli", "deploys the app (v3)", "body v3"); err != nil {
		t.Fatal(err)
	}
	forceCronTick(t, a, "u1")
	if list := skillCurationTasks(t, a, "u1"); len(list) != 1 {
		t.Fatalf("%d passes with one already running, want 1 (the spawn guard)", len(list))
	}

	close(gp.gate)
	waitTaskState(t, a, "u1", skillCurationTasks(t, a, "u1")[0].ID, "done")
}
