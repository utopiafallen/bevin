// The one-shot dependency tests (the design log's CRON DEPENDENCIES
// section). The engine semantics pinned here:
//
//   - A dependent `at` job whose edge is not settled is NOT evaluated:
//     no audit row, no tick consumed, no disable — the next tick
//     re-evaluates (the one-shot's opportunity is its FIRE, and a
//     waiting tick is not one).
//   - A satisfied edge (the dependency completed successfully) fires
//     normally.
//   - A failed edge (the dependency settled without a successful
//     action, or is gone) terminal-skips the dependent: one audit row
//     with the reason, then disabled — the graph edge ends.
//   - cron_run overrides the wait (an explicit "run it now").
//   - Creation-time validation: one-shot to one-shot only, the target
//     must exist, no cycles; an interval job may not carry a
//     dependency.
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
// the next tick) with an optional dependency.
func depTestJob(id, name, deps string) store.CronJob {
	return store.CronJob{
		ID: id, Name: name, ActionKind: "task",
		ScheduleKind: "at", ScheduleValue: strconv.FormatInt(time.Now().Unix()-1, 10),
		ActionConfig:   `{"title":"` + name + `","description":"d"}`,
		DependsOnJobID: deps,
	}
}

// TestCronDependencyWaitsThenFires is the happy path: the downstream
// job's due tick is not consumed while the upstream task runs; once the
// upstream task settles done, the next tick fires the downstream job.
func TestCronDependencyWaitsThenFires(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	gp := &gateProvider{gate: make(chan struct{})} // holds P's turn: its task stays in-progress
	a.providers["m1"] = gp
	if _, err := a.CreateConversation(context.Background(), "u1", "chat", "", ""); err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	insertTestJob(t, a, "u1", depTestJob("dep-up", "upstream task", ""))
	insertTestJob(t, a, "u1", depTestJob("dep-down", "downstream task", "dep-up"))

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

	forceCronTick(t, a, "u1") // the satisfied edge: D fires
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

// TestCronDependencyTerminalOnDepSkip: the upstream one-shot's hook
// declines — its single evaluation is a skip, so it can never complete;
// the dependent is terminal-skipped (one row, the reason names the
// dependency) and disabled. The graph edge ends; nothing hot-loops.
func TestCronDependencyTerminalOnDepSkip(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.providers["m1"] = &fakeProvider{replies: []string{"never"}}
	if _, err := a.CreateConversation(context.Background(), "u1", "chat", "", ""); err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	up := depTestJob("dep-up", "upstream skip", "")
	up.ActionKind = "log"
	up.ActionConfig = `{"path":"/tmp/dep-up.log"}`
	up.HookSource = "def main(state):\n    return {\"fire\": False, \"reason\": \"nothing to do\"}\n"
	insertTestJob(t, a, "u1", up)
	insertTestJob(t, a, "u1", depTestJob("dep-down", "downstream skip", "dep-up"))

	// Two ticks: whichever job the tick order evaluates first, the
	// second tick settles the dependent (tick 1 may find P not yet
	// skipped and wait — one more tick is always enough).
	forceCronTick(t, a, "u1")
	forceCronTick(t, a, "u1")

	us, _ := a.userStore("u1")
	d, _ := us.GetCronJob("dep-down")
	if d.Enabled {
		t.Fatal("a dependent whose dependency can never complete must be terminal (disabled), not re-evaluating")
	}
	// The terminal record is the RUN row (the job row's last_* is
	// clobbered by forceCronTick's re-arming, even for disabled jobs).
	runs, _ := us.ListCronRuns("dep-down", 5)
	var terminal *store.CronRun
	for i := range runs {
		if runs[i].Status == "skipped" && strings.Contains(runs[i].Reason, "dependency on job dep-up") {
			terminal = runs[i]
		}
	}
	if terminal == nil {
		t.Fatalf("no terminal dependency-skip row for the dependent: %+v", runs)
	}
	if !strings.Contains(terminal.Reason, "nothing to do") {
		t.Fatalf("the reason must carry the upstream's skip reason: %q", terminal.Reason)
	}
	if drun, err := us.LastFiredCronRun("dep-down"); err == nil && drun != nil {
		t.Fatal("the terminal-dependent must never fire")
	}
}

// TestCronDependencyTerminalOnDepCanceled: the upstream task is canceled
// mid-run — a terminal non-done settlement — so the dependent is
// terminal-skipped with the cancellation as the reason.
func TestCronDependencyTerminalOnDepCanceled(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	gp := &gateProvider{gate: make(chan struct{})}
	a.providers["m1"] = gp
	if _, err := a.CreateConversation(context.Background(), "u1", "chat", "", ""); err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	insertTestJob(t, a, "u1", depTestJob("dep-up", "upstream cancel", ""))
	insertTestJob(t, a, "u1", depTestJob("dep-down", "downstream cancel", "dep-up"))

	forceCronTick(t, a, "u1") // P fires (task held in-progress); D waits
	us, _ := a.userStore("u1")
	prun, err := us.LastFiredCronRun("dep-up")
	if err != nil || prun.TaskID == "" {
		t.Fatalf("the upstream fired run has no task: %v", err)
	}
	waitTaskState(t, a, "u1", prun.TaskID, "in-progress")
	if err := a.StopTask(context.Background(), "u1", prun.TaskID); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	waitTaskState(t, a, "u1", prun.TaskID, "canceled")
	close(gp.gate)

	forceCronTick(t, a, "u1") // the canceled edge settles the dependent
	d, _ := us.GetCronJob("dep-down")
	if d.Enabled {
		t.Fatal("a dependent on a canceled task must be terminal (disabled)")
	}
	runs, _ := us.ListCronRuns("dep-down", 5)
	var terminal *store.CronRun
	for i := range runs {
		if runs[i].Status == "skipped" && strings.Contains(runs[i].Reason, "dependency on job dep-up") {
			terminal = runs[i]
		}
	}
	if terminal == nil || !strings.Contains(terminal.Reason, "canceled") {
		t.Fatalf("the terminal row must name the dependency and the cancellation: %+v", runs)
	}
	if drun, err := us.LastFiredCronRun("dep-down"); err == nil && drun != nil {
		t.Fatal("the dependent on a canceled task must never fire")
	}
}

// TestCronDependencyRunNowOverrides: cron_run on a WAITING dependent
// fires it anyway — an explicit "run it now" is a manual override of the
// scheduling constraint, not subject to the gate.
func TestCronDependencyRunNowOverrides(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	gp := &gateProvider{gate: make(chan struct{})}
	a.providers["m1"] = gp
	if _, err := a.CreateConversation(context.Background(), "u1", "chat", "", ""); err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	insertTestJob(t, a, "u1", depTestJob("dep-up", "upstream override", ""))
	insertTestJob(t, a, "u1", depTestJob("dep-down", "downstream override", "dep-up"))

	forceCronTick(t, a, "u1") // P fires (task held); D waits
	us, _ := a.userStore("u1")
	if runs, _ := us.ListCronRuns("dep-down", 5); len(runs) != 0 {
		t.Fatalf("D must still be waiting before the override: %d rows", len(runs))
	}
	report, err := a.RunJobNow(context.Background(), "u1", "dep-down")
	if err != nil {
		t.Fatalf("RunJobNow: %v", err)
	}
	if !strings.Contains(report, "fired") {
		t.Fatalf("the override must fire despite the pending dependency: %q", report)
	}
	d, _ := us.GetCronJob("dep-down")
	if d.Enabled {
		t.Fatal("the run-now consumes the one-shot (disabled)")
	}
	if drun, err := us.LastFiredCronRun("dep-down"); err != nil || drun.TaskID == "" {
		t.Fatalf("the override's fired run has no task: %v", err)
	}
	close(gp.gate) // release both held turns before teardown
}

// depSpec builds a clean one-shot task spec for the validation cases.
func depSpec(name string) JobSpec {
	return JobSpec{
		Name: name, ScheduleKind: "at",
		ScheduleValue: strconv.FormatInt(time.Now().Unix()+3600, 10),
		ActionKind:    "task", TaskTitle: "t", TaskDescription: "d",
	}
}

// TestCronDependencyCreateValidation pins the create/update edge rules:
// one-shot to one-shot only, the target must exist, no cycles (direct
// or via a back edge), an interval job may not carry a dependency, and
// a clean edge is accepted (stored + reported).
func TestCronDependencyCreateValidation(t *testing.T) {
	ctx := context.Background()
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.providers["m1"] = &fakeProvider{replies: []string{"ok"}}
	if _, err := a.CreateConversation(ctx, "u1", "chat", "", ""); err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	// (a) An interval job cannot take a dependency.
	s := depSpec("v-int")
	s.ScheduleKind, s.ScheduleValue, s.DependsOnJobID = "interval", "5m", "anyone"
	if _, _, err := a.CreateJob(ctx, "u1", s); err == nil || !strings.Contains(err.Error(), "one-shot") {
		t.Fatalf("an interval job with a dependency must be refused: %v", err)
	}
	// (b) The target must exist.
	s = depSpec("v-missing")
	s.DependsOnJobID = "no-such-job"
	if _, _, err := a.CreateJob(ctx, "u1", s); err == nil || !strings.Contains(err.Error(), "no such job") {
		t.Fatalf("a dependency on a missing job must be refused: %v", err)
	}
	// (c) The target must be one-shot.
	intID, _, err := a.CreateJob(ctx, "u1", JobSpec{
		Name: "v-intjob", ScheduleKind: "interval", ScheduleValue: "5m",
		ActionKind: "task", TaskTitle: "t", TaskDescription: "d",
	})
	if err != nil {
		t.Fatalf("plain interval job: %v", err)
	}
	s = depSpec("v-wrong-kind")
	s.DependsOnJobID = intID
	if _, _, err := a.CreateJob(ctx, "u1", s); err == nil || !strings.Contains(err.Error(), "not a one-shot job") {
		t.Fatalf("a dependency on an interval job must be refused: %v", err)
	}
	// (d) A clean edge is accepted, stored, and reported.
	targetID, _, err := a.CreateJob(ctx, "u1", depSpec("v-target"))
	if err != nil {
		t.Fatalf("plain one-shot: %v", err)
	}
	s = depSpec("v-clean")
	s.DependsOnJobID = targetID
	cleanID, report2, err := a.CreateJob(ctx, "u1", s)
	if err != nil {
		t.Fatalf("a clean one-shot-to-one-shot edge must be accepted: %v", err)
	}
	if !strings.Contains(report2, "waits for job "+targetID) {
		t.Fatalf("the create report must name the dependency: %q", report2)
	}
	us, _ := a.userStore("u1")
	saved, _ := us.GetCronJob(cleanID)
	if saved.DependsOnJobID != targetID {
		t.Fatalf("stored dependency = %q, want %q", saved.DependsOnJobID, targetID)
	}
	// (e) Self-dependency (via update — at create the id is unknown).
	if _, err := a.UpdateJob(ctx, "u1", targetID, JobSpec{DependsOnJobID: targetID}); err == nil ||
		!strings.Contains(err.Error(), "depend on itself") {
		t.Fatalf("a self-dependency must be refused: %v", err)
	}
	// (f) A back edge closing a cycle: v-clean -> v-target, then
	// v-target -> v-clean.
	if _, err := a.UpdateJob(ctx, "u1", targetID, JobSpec{DependsOnJobID: cleanID}); err == nil ||
		!strings.Contains(err.Error(), "cycle") {
		t.Fatalf("a dependency cycle must be refused: %v", err)
	}
	// (g) Flipping a dependent one-shot to interval is refused (an
	// interval job cannot carry the edge).
	if _, err := a.UpdateJob(ctx, "u1", cleanID, JobSpec{ScheduleKind: "interval", ScheduleValue: "5m"}); err == nil ||
		!strings.Contains(err.Error(), "interval job cannot have a dependency") {
		t.Fatalf("an at->interval flip of a dependent job must be refused: %v", err)
	}
	// (h) An interval job cannot be given a dependency by update either.
	if _, err := a.UpdateJob(ctx, "u1", intID, JobSpec{DependsOnJobID: targetID}); err == nil ||
		!strings.Contains(err.Error(), "interval job cannot have a dependency") {
		t.Fatalf("an interval job update with a dependency must be refused: %v", err)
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
	a.providers["m1"] = &fakeProvider{replies: []string{"the report is filed."}}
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
	last := msgs[len(msgs)-1]
	want := "Job \"origin task\" is complete:\n\nthe report is filed."
	if last.Role != roleAssistant || last.Content != want {
		t.Fatalf("the origin's last message = role %q content %q, want %q", last.Role, last.Content, want)
	}
}
