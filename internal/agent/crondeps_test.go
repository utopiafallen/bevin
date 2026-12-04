// The one-shot dependency tests (the design log's CRON DEPENDENCIES
// section). The engine semantics pinned here:
//
//   - A dependent `at` job whose dependency SET is not settled is NOT
//     evaluated: no audit row, no tick consumed, no disable — the next
//     tick re-evaluates (the one-shot's opportunity is its FIRE, and a
//     waiting tick is not one).
//   - A satisfied set (every dependency completed successfully) fires
//     normally — the task-graph join node.
//   - A failed set (ANY dependency settled without a successful action,
//     or is gone) terminal-skips the dependent: one audit row naming
//     the failed dependency, then disabled — the graph edge ends.
//   - cron_run overrides the wait (an explicit "run it now").
//   - The set is replace-or-keep on update, and [] CLEARS it (the clear
//     path — no delete + recreate).
//   - Validation: one-shot to one-shot only, targets must exist, no
//     cycles (direct, transitive, or via the set); DIAMONDS (two
//     upstreams sharing a common upstream) are allowed; an interval
//     job may not carry a set.
package agent

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// depTestJob builds a due one-shot task job (a past at-target fires on
// the next tick) with an optional dependency set.
func depTestJob(id, name string, deps []string) store.CronJob {
	j := store.CronJob{
		ID: id, Name: name, ActionKind: "task",
		ScheduleKind: "at", ScheduleValue: strconv.FormatInt(time.Now().Unix()-1, 10),
		ActionConfig: `{"title":"` + name + `","description":"d"}`,
	}
	if len(deps) > 0 {
		j.DependsOnJobs = `["` + strings.Join(deps, `","`) + `"]`
	}
	return j
}

// TestCronDependencyWaitsThenFires is the happy path: the downstream
// job's due tick is not consumed while the upstream task runs; once the
// upstream task settles done, the next tick fires the downstream job.
func TestCronDependencyWaitsThenFires(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	gp := &gateProvider{gate: make(chan struct{})} // holds P's turn: its task stays in-progress
	a.providers["m1"], a.providers["m2"] = gp, gp  // both models: a concurrent task may pick either pool
	if _, err := a.CreateConversation(context.Background(), "u1", "chat", "", ""); err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	insertTestJob(t, a, "u1", depTestJob("dep-up", "upstream task", nil))
	insertTestJob(t, a, "u1", depTestJob("dep-down", "downstream task", []string{"dep-up"}))

	forceCronTick(t, a, "u1") // P fires (task held in-progress); D waits
	us, _ := a.userStore("u1")
	if runs, _ := us.ListCronRuns("dep-down", 5); len(runs) != 0 {
		t.Fatalf("the waiting dependent recorded %d audit rows — a waiting tick is not an evaluation", len(runs))
	}
	d, _ := us.GetCronJob("dep-down")
	if !d.Enabled {
		t.Fatal("the waiting one-shot must not be consumed — its opportunity is its fire")
	}
	if d.NextDueAt != 0 {
		t.Fatalf("the waiting tick must not consume the clock (next_due_at = %d, want 0)", d.NextDueAt)
	}
	p, _ := us.GetCronJob("dep-up")
	if p.Enabled {
		t.Fatal("the upstream one-shot must have fired and disabled itself")
	}
	prun, err := us.LastFiredCronRun("dep-up")
	if err != nil || prun.TaskID == "" {
		t.Fatalf("the upstream fired run has no task: %v", err)
	}

	close(gp.gate) // P's turn lands: the upstream task settles done
	waitTaskState(t, a, "u1", prun.TaskID, "done")

	forceCronTick(t, a, "u1") // the satisfied set: D fires
	drun, err := us.LastFiredCronRun("dep-down")
	if err != nil || drun.TaskID == "" {
		t.Fatalf("the dependent must fire on the first tick after the dependency completes: %v", err)
	}
	d, _ = us.GetCronJob("dep-down")
	if d.Enabled {
		t.Fatal("the fired one-shot must disable itself")
	}
	waitTaskState(t, a, "u1", drun.TaskID, "done")
}

// TestCronDependencyMultiple is the JOIN node: the dependent waits on
// TWO upstreams and fires only when BOTH complete; one upstream's task
// is canceled (a terminal non-done settlement) while the other still
// runs — the failed edge ends the dependent (the terminal row names the
// canceled upstream), even though the other edge was still waiting.
func TestCronDependencyMultiple(t *testing.T) {
	// (a) Both complete -> fires.
	{
		a, _, _ := newTestAgent(t)
		defer a.Close()
		gp := &gateProvider{gate: make(chan struct{})} // holds both upstreams' turns
		a.providers["m1"], a.providers["m2"] = gp, gp  // both models: a concurrent task may pick either pool
		if _, err := a.CreateConversation(context.Background(), "u1", "chat", "", ""); err != nil {
			t.Fatalf("CreateConversation: %v", err)
		}
		insertTestJob(t, a, "u1", depTestJob("dep-a", "upstream a", nil))
		insertTestJob(t, a, "u1", depTestJob("dep-b", "upstream b", nil))
		insertTestJob(t, a, "u1", depTestJob("dep-join", "join task", []string{"dep-a", "dep-b"}))

		forceCronTick(t, a, "u1") // both upstreams fire (tasks held); the join waits
		us, _ := a.userStore("u1")
		if runs, _ := us.ListCronRuns("dep-join", 5); len(runs) != 0 {
			t.Fatalf("the waiting join recorded %d audit rows — a waiting tick is not an evaluation", len(runs))
		}
		ra, err := us.LastFiredCronRun("dep-a")
		if err != nil || ra.TaskID == "" {
			t.Fatalf("upstream a's fired run has no task: %v", err)
		}
		rb, err := us.LastFiredCronRun("dep-b")
		if err != nil || rb.TaskID == "" {
			t.Fatalf("upstream b's fired run has no task: %v", err)
		}
		close(gp.gate) // both turns land
		waitTaskState(t, a, "u1", ra.TaskID, "done")
		waitTaskState(t, a, "u1", rb.TaskID, "done")

		forceCronTick(t, a, "u1") // both edges satisfied: the join fires
		jrun, err := us.LastFiredCronRun("dep-join")
		if err != nil || jrun.TaskID == "" {
			t.Fatalf("the join must fire on the first tick after BOTH dependencies complete: %v", err)
		}
		waitTaskState(t, a, "u1", jrun.TaskID, "done")
	}
	// (b) One canceled -> terminal, naming the canceled upstream.
	{
		a, _, _ := newTestAgent(t)
		defer a.Close()
		gp := &gateProvider{gate: make(chan struct{})} // holds the surviving upstream's turn
		a.providers["m1"], a.providers["m2"] = gp, gp  // both models: a concurrent task may pick either pool
		if _, err := a.CreateConversation(context.Background(), "u1", "chat", "", ""); err != nil {
			t.Fatalf("CreateConversation: %v", err)
		}
		insertTestJob(t, a, "u1", depTestJob("dep-a", "upstream a", nil))
		// Upstream b's hook declines: its single evaluation is a skip.
		b := depTestJob("dep-b", "upstream b", nil)
		b.ActionKind = "log"
		b.ActionConfig = `{"path":"/tmp/dep-b.log"}`
		b.HookSource = "def main(state):\n    return {\"fire\": False, \"reason\": \"nothing to do\"}\n"
		insertTestJob(t, a, "u1", b)
		insertTestJob(t, a, "u1", depTestJob("dep-join", "join task", []string{"dep-a", "dep-b"}))

		// Two ticks: tick order may find the upstreams unsettled on
		// the first pass — one more tick always settles the join.
		forceCronTick(t, a, "u1")
		forceCronTick(t, a, "u1")

		us, _ := a.userStore("u1")
		d, _ := us.GetCronJob("dep-join")
		if d.Enabled {
			t.Fatal("a join with a lost input must be terminal (disabled), not re-evaluating")
		}
		var terminal *store.CronRun
		runs, _ := us.ListCronRuns("dep-join", 5)
		for i := range runs {
			if runs[i].Status == "skipped" && strings.Contains(runs[i].Reason, "job dep-b:") {
				terminal = runs[i]
			}
		}
		if terminal == nil {
			t.Fatalf("no terminal dependency-skip row naming the failed upstream: %+v", runs)
		}
		if !strings.Contains(terminal.Reason, "dependencies not met") || !strings.Contains(terminal.Reason, "nothing to do") {
			t.Fatalf("the reason must name the failed set and carry the upstream's skip reason: %q", terminal.Reason)
		}
		if drun, err := us.LastFiredCronRun("dep-join"); err == nil && drun != nil {
			t.Fatal("a join with a lost input must never fire")
		}
		ra, err := us.LastFiredCronRun("dep-a")
		if err != nil || ra.TaskID == "" {
			t.Fatalf("the surviving upstream must have fired its task: %v", err)
		}
		close(gp.gate)                               // release the surviving upstream's turn
		waitTaskState(t, a, "u1", ra.TaskID, "done") // settle before teardown
	}
}

// TestCronDependencyDiamond is the task graph the feature exists for:
// C <- A, C <- B, A+B <- D (D joins two upstreams that share a common
// upstream). Diamonds must be ACCEPTED by the validation (a reachability
// check, not a no-shared-node rule) and the graph must fire in order:
// C, then A and B, then D.
func TestCronDependencyDiamond(t *testing.T) {
	ctx := context.Background()
	a, _, _ := newTestAgent(t)
	defer a.Close()
	gp := &gateProvider{gate: make(chan struct{})} // holds each wave's turns
	a.providers["m1"], a.providers["m2"] = gp, gp  // both models: a concurrent task may pick either pool
	if _, err := a.CreateConversation(ctx, "u1", "chat", "", ""); err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	mk := func(name string) JobSpec {
		return JobSpec{Name: name, ScheduleKind: "at",
			ScheduleValue: strconv.FormatInt(time.Now().Unix()-1, 10),
			ActionKind:    "task", TaskTitle: "t", TaskDescription: "d"}
	}
	cID, _, err := a.CreateJob(ctx, "u1", mk("diamond-c"))
	if err != nil {
		t.Fatalf("diamond root: %v", err)
	}
	aSpec, bSpec, dSpec := mk("diamond-a"), mk("diamond-b"), mk("diamond-d")
	aSpec.DependsOnJobs, bSpec.DependsOnJobs = []string{cID}, []string{cID}
	dSpec.DependsOnJobs = []string{"a", "b"} // fixed below with the real ids
	aID, _, err := a.CreateJob(ctx, "u1", aSpec)
	if err != nil {
		t.Fatalf("diamond a: %v", err)
	}
	bID, _, err := a.CreateJob(ctx, "u1", bSpec)
	if err != nil {
		t.Fatalf("diamond b: %v", err)
	}
	dSpec.DependsOnJobs = []string{aID, bID}
	dID, _, err := a.CreateJob(ctx, "u1", dSpec) // the diamond join must be ACCEPTED
	if err != nil {
		t.Fatalf("a diamond (shared upstream) must be accepted: %v", err)
	}

	// Wave 1: C fires; its turn is HELD (the gate), so its task is
	// pinned in-progress while the same tick evaluates A, B, D.
	forceCronTick(t, a, "u1")
	us, _ := a.userStore("u1")
	cr, err := us.LastFiredCronRun(cID)
	if err != nil || cr.TaskID == "" {
		t.Fatalf("the diamond root must fire first: %v", err)
	}
	for _, id := range []string{aID, bID, dID} {
		if runs, _ := us.ListCronRuns(id, 5); len(runs) != 0 {
			t.Fatalf("job %s recorded a row while the root's task is still running", id)
		}
	}
	close(gp.gate) // wave 1 lands: the root completes
	waitTaskState(t, a, "u1", cr.TaskID, "done")
	gp.rearm()

	// Wave 2: A and B fire (the shared upstream is done); their turns
	// are held, so both edges are pinned in-progress while D is
	// evaluated in the same tick.
	forceCronTick(t, a, "u1")
	ar, err := us.LastFiredCronRun(aID)
	if err != nil || ar.TaskID == "" {
		t.Fatalf("diamond a must fire once the shared upstream completes: %v", err)
	}
	br, err := us.LastFiredCronRun(bID)
	if err != nil || br.TaskID == "" {
		t.Fatalf("diamond b must fire once the shared upstream completes: %v", err)
	}
	if runs, _ := us.ListCronRuns(dID, 5); len(runs) != 0 {
		t.Fatal("the join must still wait while its upstreams' tasks run")
	}
	close(gp.gate) // wave 2 lands: both middles complete
	waitTaskState(t, a, "u1", ar.TaskID, "done")
	waitTaskState(t, a, "u1", br.TaskID, "done")
	gp.rearm()

	// Wave 3: both inputs done: D fires — the graph is complete.
	forceCronTick(t, a, "u1")
	dr, err := us.LastFiredCronRun(dID)
	if err != nil || dr.TaskID == "" {
		t.Fatalf("the diamond join must fire on the first tick after both inputs complete: %v", err)
	}
	close(gp.gate) // wave 3 lands
	waitTaskState(t, a, "u1", dr.TaskID, "done")
}

// TestCronDependencyClear is the CLEAR path: a dependent one-shot can
// drop its whole set with cron_update (depends_on_jobs [] — no delete +
// recreate), and an update that OMITS the set keeps it (replace-or-keep
// survives the multi-edge shape).
func TestCronDependencyClear(t *testing.T) {
	ctx := context.Background()
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"ok", "ok", "ok"}}
	a.providers["m1"], a.providers["m2"] = fp, fp // both models: a concurrent task may pick either pool
	if _, err := a.CreateConversation(ctx, "u1", "chat", "", ""); err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	us, _ := a.userStore("u1")
	// Target: a FUTURE one-shot (never due in this test — a dependency
	// that could never complete while it is attached).
	targetID, _, err := a.CreateJob(ctx, "u1", JobSpec{
		Name: "clear-target", ScheduleKind: "at",
		ScheduleValue: strconv.FormatInt(time.Now().Unix()+3600, 10),
		ActionKind:    "task", TaskTitle: "t", TaskDescription: "d",
	})
	if err != nil {
		t.Fatalf("target: %v", err)
	}
	// Dependent: a PAST due-target (due now) that waits on the target.
	depID, report, err := a.CreateJob(ctx, "u1", JobSpec{
		Name: "clear-dep", ScheduleKind: "at",
		ScheduleValue: strconv.FormatInt(time.Now().Unix()-1, 10),
		ActionKind:    "task", TaskTitle: "t", TaskDescription: "d",
		DependsOnJobs: []string{targetID},
	})
	if err != nil || !strings.Contains(report, "waits for job "+targetID) {
		t.Fatalf("dependent create: %v (report %q)", err, report)
	}
	// (1) Omitting the set keeps it: a rename update must not clear it.
	if _, err := a.UpdateJob(ctx, "u1", depID, JobSpec{Name: "clear-dep-2"}); err != nil {
		t.Fatalf("rename update: %v", err)
	}
	d, _ := us.GetCronJob(depID)
	if got := store.ParseDependsOnJobs(d.DependsOnJobs); len(got) != 1 || got[0] != targetID {
		t.Fatalf("an update that omits the set must keep it (got %v)", got)
	}
	forceCronTick(t, a, "u1") // still waiting: no row
	if runs, _ := us.ListCronRuns(depID, 5); len(runs) != 0 {
		t.Fatalf("the kept dependency must still hold the job: %d rows", len(runs))
	}
	// (2) The clear: an explicit [] replaces the set with nothing.
	ureport, err := a.UpdateJob(ctx, "u1", depID, JobSpec{DependsOnJobs: []string{}})
	if err != nil || !strings.Contains(ureport, "cleared") {
		t.Fatalf("the clear update must report the clear: %v (report %q)", err, ureport)
	}
	d, _ = us.GetCronJob(depID)
	if got := store.ParseDependsOnJobs(d.DependsOnJobs); len(got) != 0 {
		t.Fatalf("the cleared set must be empty (got %v)", got)
	}
	// (3) Cleared = free: the due one-shot fires even though the
	// (never-fired) target still exists.
	forceCronTick(t, a, "u1")
	frun, err := us.LastFiredCronRun(depID)
	if err != nil || frun.TaskID == "" {
		t.Fatalf("the cleared job must fire on schedule: %v", err)
	}
	waitTaskState(t, a, "u1", frun.TaskID, "done") // settle before teardown (the turn's writes must not race the tempdir cleanup)
}

// TestCronDependencyValidationSet pins the SET validation: one-shot to
// one-shot only, targets must exist, no self, no cycles (direct and
// transitive through the set), diamonds accepted; the at->interval flip
// of a dependent job is refused; an interval job cannot be given a set.
func TestCronDependencyValidationSet(t *testing.T) {
	ctx := context.Background()
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"ok", "ok", "ok", "ok", "ok", "ok", "ok", "ok"}}
	a.providers["m1"], a.providers["m2"] = fp, fp // both models: a concurrent task may pick either pool
	if _, err := a.CreateConversation(ctx, "u1", "chat", "", ""); err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	mk := func(name string) JobSpec {
		return JobSpec{Name: name, ScheduleKind: "at",
			ScheduleValue: strconv.FormatInt(time.Now().Unix()+3600, 10),
			ActionKind:    "task", TaskTitle: "t", TaskDescription: "d"}
	}

	// (a) An interval job cannot take a set (create).
	s := mk("v-int")
	s.ScheduleKind, s.ScheduleValue, s.DependsOnJobs = "interval", "5m", []string{"anyone"}
	if _, _, err := a.CreateJob(ctx, "u1", s); err == nil || !strings.Contains(err.Error(), "one-shot") {
		t.Fatalf("an interval job with a dependency set must be refused: %v", err)
	}
	// (b) A target must exist.
	s = mk("v-missing")
	s.DependsOnJobs = []string{"no-such-job"}
	if _, _, err := a.CreateJob(ctx, "u1", s); err == nil || !strings.Contains(err.Error(), "no such dependency job") {
		t.Fatalf("a dependency on a missing job must be refused: %v", err)
	}
	// (c) A target must be one-shot.
	intID, _, err := a.CreateJob(ctx, "u1", JobSpec{
		Name: "v-intjob", ScheduleKind: "interval", ScheduleValue: "5m",
		ActionKind: "task", TaskTitle: "t", TaskDescription: "d",
	})
	if err != nil {
		t.Fatalf("plain interval job: %v", err)
	}
	s = mk("v-wrong-kind")
	s.DependsOnJobs = []string{intID}
	if _, _, err := a.CreateJob(ctx, "u1", s); err == nil || !strings.Contains(err.Error(), "not a one-shot job") {
		t.Fatalf("a dependency on an interval job must be refused: %v", err)
	}
	// (d) Self-dependency (via update — at create the id is unknown).
	xID, _, err := a.CreateJob(ctx, "u1", mk("v-self"))
	if err != nil {
		t.Fatalf("plain one-shot: %v", err)
	}
	if _, err := a.UpdateJob(ctx, "u1", xID, JobSpec{DependsOnJobs: []string{xID}}); err == nil ||
		!strings.Contains(err.Error(), "depend on itself") {
		t.Fatalf("a self-dependency must be refused: %v", err)
	}
	// (e) A direct back edge closing a cycle: x -> y, then y -> x.
	yID, _, err := a.CreateJob(ctx, "u1", mk("v-y"))
	if err != nil {
		t.Fatalf("second one-shot: %v", err)
	}
	if _, err := a.UpdateJob(ctx, "u1", xID, JobSpec{DependsOnJobs: []string{yID}}); err != nil {
		t.Fatalf("clean edge x->y: %v", err)
	}
	if _, err := a.UpdateJob(ctx, "u1", yID, JobSpec{DependsOnJobs: []string{xID}}); err == nil ||
		!strings.Contains(err.Error(), "cycle") {
		t.Fatalf("a direct dependency cycle must be refused: %v", err)
	}
	// (f) A TRANSITIVE back edge: q -> p, r -> q (the stored chain
	// p <- q <- r), then the root p is given [r] — p -> r -> q -> p
	// closes a 3-cycle that the single-target walk (one stored edge per
	// hop) would need the set walk to find.
	pID, _, err := a.CreateJob(ctx, "u1", mk("v-p"))
	if err != nil {
		t.Fatalf("p: %v", err)
	}
	qID, _, err := a.CreateJob(ctx, "u1", JobSpec{Name: "v-q", ScheduleKind: "at",
		ScheduleValue: strconv.FormatInt(time.Now().Unix()+3600, 10),
		ActionKind:    "task", TaskTitle: "t", TaskDescription: "d",
		DependsOnJobs: []string{pID}})
	if err != nil {
		t.Fatalf("q (depends on p): %v", err)
	}
	rID, _, err := a.CreateJob(ctx, "u1", JobSpec{Name: "v-r", ScheduleKind: "at",
		ScheduleValue: strconv.FormatInt(time.Now().Unix()+3600, 10),
		ActionKind:    "task", TaskTitle: "t", TaskDescription: "d",
		DependsOnJobs: []string{qID}})
	if err != nil {
		t.Fatalf("r (depends on q): %v", err)
	}
	if _, err := a.UpdateJob(ctx, "u1", pID, JobSpec{DependsOnJobs: []string{rID}}); err == nil ||
		!strings.Contains(err.Error(), "cycle") {
		t.Fatalf("a transitive back edge (p->r with r->q->p) must be refused: %v", err)
	}
	// (g) Flipping a dependent one-shot to interval is refused (an
	// interval job cannot carry the set).
	if _, err := a.UpdateJob(ctx, "u1", qID, JobSpec{ScheduleKind: "interval", ScheduleValue: "5m"}); err == nil ||
		!strings.Contains(err.Error(), "cannot carry a dependency") {
		t.Fatalf("an at->interval flip of a dependent job must be refused: %v", err)
	}
	// (h) An interval job cannot be given a set by update either.
	if _, err := a.UpdateJob(ctx, "u1", intID, JobSpec{DependsOnJobs: []string{pID}}); err == nil ||
		!strings.Contains(err.Error(), "cannot carry a dependency") {
		t.Fatalf("an interval job update with a dependency set must be refused: %v", err)
	}
}

// TestCronTaskResultPostsToOriginConversation verifies the audit-trail
// half of the task graph: a one-shot task job created with an origin
// conversation posts its completion summary to that parent
// conversation when the task settles done (the user asked for the graph
// in that chat — the results land there).
func TestCronTaskResultPostsToOriginConversation(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"the report is filed."}}
	a.providers["m1"], a.providers["m2"] = fp, fp // both models: a concurrent task may pick either pool
	parent, err := a.CreateConversation(context.Background(), "u1", "chat", "", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	insertTestJob(t, a, "u1", store.CronJob{
		ID: "dep-origin", Name: "origin task", ActionKind: "task",
		ScheduleKind: "at", ScheduleValue: strconv.FormatInt(time.Now().Unix()-1, 10),
		ActionConfig: `{"title":"origin task","description":"d","origin_conv_id":"` + parent + `"}`,
	})
	a.crons.tick()

	us, _ := a.userStore("u1")
	run, err := us.LastFiredCronRun("dep-origin")
	if err != nil || run.TaskID == "" {
		t.Fatalf("the one-shot fired run has no task: %v", err)
	}
	waitTaskState(t, a, "u1", run.TaskID, "done")

	msgs, err := us.ListMessages(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) == 0 {
		t.Fatal("the origin conversation has no messages — the completion summary was not posted")
	}
	// agent messaging v2: the summary posts as a MARKED agentmsg row,
	// and the idle origin is woken (the wake's reply is the last row).
	waitFor(t, func() bool {
		msgs, err := us.ListMessages(parent)
		if err != nil {
			return false
		}
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == roleAssistant {
				return true
			}
		}
		return false
	}, "the origin's wake turn")
	msgs, err = us.ListMessages(parent)
	if err != nil {
		t.Fatal(err)
	}
	want := "Job \"origin task\" is complete:\n\nthe report is filed."
	var posted *store.Message
	for i := range msgs {
		if msgs[i].Role == roleAgentMsg && msgs[i].Content == want {
			posted = &msgs[i]
		}
	}
	if posted == nil {
		t.Fatalf("no agentmsg post-back row: %+v", msgs)
	}
	if last := msgs[len(msgs)-1]; last.Role != roleAssistant {
		t.Fatalf("the origin's last message is not the wake's reply: %+v", last)
	}
}
