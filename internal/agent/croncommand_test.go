// Tests for the cron command action (internal/agent/croncommand.go) —
// the deterministic check: the command FIXED AT CREATION (never
// assembled at fire time), the async run (its own goroutine, never the
// tick loop), the output policies (log / notify / conditional task),
// the signal semantics (empty check = zero model cost),
// skip-while-running over the whole command window, stop-run on the
// in-flight command, the timeout classification, and the output cap.
package agent

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/sandbox"
	"github.com/utopiafallen/bevin/internal/store"
)

// testContainerCwd is a container-absolute path that is valid on the
// test's host platform (containerPath is platform-aware: /data/... on
// Linux, C:\data\... on Windows).
func testContainerCwd() string {
	if runtime.GOOS == "windows" {
		return `C:\data\workspaces\ws1`
	}
	return "/data/workspaces/ws1"
}

// commandJob creates a user-owned command job. The ActionConfig goes
// through jobActionConfig — the same creation gate cron_define's create uses —
// so the tests round-trip the creation validation against the fire-time
// parse.
func commandJob(t *testing.T, a *Agent, handle, id, name string, spec JobSpec) *store.CronJob {
	t.Helper()
	cfg, err := jobActionConfig(spec)
	if err != nil {
		t.Fatalf("jobActionConfig(%+v): %v", spec, err)
	}
	scheduleKind, scheduleValue := spec.ScheduleKind, spec.ScheduleValue
	if scheduleKind == "" {
		scheduleKind = "interval"
	}
	if scheduleValue == "" {
		scheduleValue = "1m"
	}
	return insertTestJob(t, a, handle, store.CronJob{
		ID: id, Name: name, ActionKind: "command", ActionConfig: cfg,
		ScheduleKind: scheduleKind, ScheduleValue: scheduleValue,
	})
}

// waitForCommandRun polls the job's newest fired run until the run's
// own goroutine closes it (FinishedAt set), and returns it.
func waitForCommandRun(t *testing.T, a *Agent, handle, jobID string) *store.CronRun {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		us, err := a.userStore(handle)
		if err != nil {
			t.Fatalf("userStore: %v", err)
		}
		run, err := us.LastFiredCronRun(jobID)
		if err == nil && run != nil && run.FinishedAt != nil {
			return run
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the command run for job %s never closed", jobID)
	return nil
}

// waitForMark polls until the job's in-flight mark reaches want
// (want "" = the mark is RELEASED). closeCommandRun flips the mark
// just after the audit row closes — poll the seam, don't assume the
// order.
func waitForMark(t *testing.T, a *Agent, jobID, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, ok := a.crons.inFlightTaskID(jobID)
		if (want == "" && !ok) || (want != "" && ok && got == want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, ok := a.crons.inFlightTaskID(jobID)
	t.Fatalf("in-flight mark for %s = %q (ok=%v), want %q", jobID, got, ok, want)
}

// TestCronCommandLogAction: the fixed command runs in the user's
// environment through the same exec substrate (the exact command line,
// the declared cwd, the declared budget); the captured output lands in
// the policy's log file; the audit row closes with the output; the
// in-flight mark is released.
func TestCronCommandLogAction(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	bk.execResult = sandbox.Result{Stdout: "3 new messages\n", ExitCode: 0}

	commandJob(t, a, "u1", "cmd-log", "check inbox", JobSpec{
		ActionKind:     "command",
		Command:        "python3 inbox_check.py --imap user@x.com",
		Cwd:            testContainerCwd(),
		TimeoutSeconds: 60,
		OutputPolicy:   "log",
		LogPath:        "engine/check.log",
	})

	forceCronTick(t, a, "u1")
	run := waitForCommandRun(t, a, "u1", "cmd-log")

	// The command is the fixed line (one call, the declared cwd, the
	// declared budget — nothing assembled at fire time).
	bk.mu.Lock()
	calls := append([]fakeExecCall(nil), bk.execCalls...)
	bk.mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("ExecIn calls = %d, want 1", len(calls))
	}
	if calls[0].Command != "python3 inbox_check.py --imap user@x.com" {
		t.Fatalf("command = %q, want the fixed command line", calls[0].Command)
	}
	if calls[0].Cwd != testContainerCwd() {
		t.Fatalf("cwd = %q, want the declared cwd", calls[0].Cwd)
	}
	if calls[0].Timeout != 60*time.Second {
		t.Fatalf("timeout = %v, want 60s (the declared budget)", calls[0].Timeout)
	}

	// The output archive: a JSON line carrying the captured output.
	b, err := os.ReadFile(filepath.Join(dir, "users", "u1", "engine", "check.log"))
	if err != nil {
		t.Fatalf("the log policy did not write the log: %v", err)
	}
	if !strings.Contains(string(b), "3 new messages") {
		t.Fatalf("log = %q, want the captured output", b)
	}

	// The audit row: closed + fired + the output, no task (log never
	// escalates).
	if run.Status != "fired" {
		t.Fatalf("status = %q, want fired", run.Status)
	}
	if !strings.Contains(run.Output, "3 new messages") {
		t.Fatalf("audit output = %q, want the captured output", run.Output)
	}
	if run.TaskID != "" {
		t.Fatalf("audit task_id = %q, want none (the log policy does not escalate)", run.TaskID)
	}
	// The in-flight mark was released (a later tick can fire again).
	waitForMark(t, a, "cmd-log", "")
}

// TestCronCommandNotifyAction: the notify policy pushes the output
// through the CronNotify seam (title default = the job name, body
// default = the output itself; {{output}} substitution when given).
func TestCronCommandNotifyAction(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	bk.execResult = sandbox.Result{Stdout: "1 new message\n", ExitCode: 0}

	var gotHandle, gotJobID, gotTitle, gotBody string
	a.CronNotify = func(handle, jobID, title, body string) {
		gotHandle, gotJobID, gotTitle, gotBody = handle, jobID, title, body
	}
	commandJob(t, a, "u1", "cmd-notify", "inbox digest", JobSpec{
		ActionKind:    "command",
		Command:       "inbox_digest.py",
		OutputPolicy:  "notify",
		ScheduleKind:  "at", // one-shot: it must not re-fire on the later tick
		ScheduleValue: "2030-01-01T00:00:00Z",
	})

	forceCronTick(t, a, "u1")
	run := waitForCommandRun(t, a, "u1", "cmd-notify")

	if gotHandle != "u1" || gotJobID != "cmd-notify" {
		t.Fatalf("CronNotify got (handle=%q jobID=%q), want (u1, cmd-notify)", gotHandle, gotJobID)
	}
	if gotTitle != "inbox digest" {
		t.Fatalf("title = %q, want the job name (the default)", gotTitle)
	}
	if !strings.Contains(gotBody, "1 new message") {
		t.Fatalf("body = %q, want the captured output (the default)", gotBody)
	}
	if run.Status != "fired" {
		t.Fatalf("status = %q, want fired", run.Status)
	}

	// {{output}} substitution in an explicit title.
	bk.execResult = sandbox.Result{Stdout: "42\n", ExitCode: 0}
	commandJob(t, a, "u1", "cmd-notify2", "digest2", JobSpec{
		ActionKind:   "command",
		Command:      "count.py",
		OutputPolicy: "notify",
		NotifyTitle:  "count: {{output}}",
	})
	forceCronTick(t, a, "u1")
	waitForCommandRun(t, a, "u1", "cmd-notify2")
	if gotTitle != "count: 42" {
		t.Fatalf("title = %q, want the {{output}} substitution (count: 42)", gotTitle)
	}
}

// TestCronCommandTaskSignalFires: the task policy escalates ONLY when
// the signal fires (here: the default nonempty signal) — the task's
// prompt carries the captured output verbatim ({{output}} in the
// default description), the audit row links the task, and the
// one-shot's in-flight mark is released at the spawn (no later tick
// exists to observe the settle).
func TestCronCommandTaskSignalFires(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	bk.execResult = sandbox.Result{Stdout: "3 new messages\n", ExitCode: 0}
	a.providers["m1"] = &fakeProvider{replies: []string{"ok"}}

	commandJob(t, a, "u1", "cmd-task", "triage inbox", JobSpec{
		ActionKind:    "command",
		Command:       "inbox_check.py",
		OutputPolicy:  "task",
		TaskTitle:     "triage the new mail",
		ScheduleKind:  "at",
		ScheduleValue: "2030-01-01T00:00:00Z",
	})

	forceCronTick(t, a, "u1")
	run := waitForCommandRun(t, a, "u1", "cmd-task")
	if run.Status != "fired" || run.TaskID == "" {
		t.Fatalf("run = {status:%q task:%q}, want fired + a task link", run.Status, run.TaskID)
	}
	us, _ := a.userStore("u1")
	task, err := us.GetTask(run.TaskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.Title != "triage the new mail" {
		t.Fatalf("task title = %q, want the declared task_title", task.Title)
	}
	if !strings.Contains(task.Description, "3 new messages") {
		t.Fatalf("task description = %q, want the captured output ({{output}} in the default prompt)", task.Description)
	}
	// One-shot: the mark was released at the spawn (the row's task_id
	// links the task — no tick will observe its settle).
	waitForMark(t, a, "cmd-task", "")
	// The task ran to completion on the fake provider.
	waitTaskState(t, a, "u1", task.ID, "done")
}

// TestCronCommandTaskSignalEmpty: the economics — an empty check
// escalates nothing (zero model cost): no task, the row closes as
// fired with the no-signal reason, the mark is released.
func TestCronCommandTaskSignalEmpty(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	bk.execResult = sandbox.Result{Stdout: "", ExitCode: 0}

	commandJob(t, a, "u1", "cmd-taskempty", "quiet inbox", JobSpec{
		ActionKind:   "command",
		Command:      "inbox_check.py",
		OutputPolicy: "task",
		TaskTitle:    "triage the new mail",
	})

	forceCronTick(t, a, "u1")
	run := waitForCommandRun(t, a, "u1", "cmd-taskempty")
	if run.Status != "fired" {
		t.Fatalf("status = %q, want fired (a clean check is not an error)", run.Status)
	}
	if run.TaskID != "" {
		t.Fatalf("task_id = %q, want none (empty output — the default signal did not fire)", run.TaskID)
	}
	if !strings.Contains(run.Reason, "no signal") {
		t.Fatalf("reason = %q, want the no-signal answer", run.Reason)
	}
	us, _ := a.userStore("u1")
	tasks, err := us.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 {
		t.Fatalf("%d tasks, want 0 (zero model cost for an empty check)", len(tasks))
	}
	waitForMark(t, a, "cmd-taskempty", "")
}

// TestCronCommandTaskSignalExit: the exit:<n> signal fires on the
// script's verdict, not the output (an empty-output check with the
// wanted exit code still escalates).
func TestCronCommandTaskSignalExit(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	bk.execResult = sandbox.Result{Stdout: "", ExitCode: 3}
	a.providers["m1"] = &fakeProvider{replies: []string{"ok"}}

	commandJob(t, a, "u1", "cmd-exit", "delta check", JobSpec{
		ActionKind:   "command",
		Command:      "delta_check.py",
		OutputPolicy: "task",
		TaskTitle:    "handle the delta",
		TaskSignal:   "exit:3",
	})

	forceCronTick(t, a, "u1")
	run := waitForCommandRun(t, a, "u1", "cmd-exit")
	if run.TaskID == "" {
		t.Fatalf("no task spawned — the exit:3 signal must fire on exit code 3 (empty output is fine)")
	}
	// The wrong exit code escalates nothing.
	bk.execResult = sandbox.Result{Stdout: "some chatter", ExitCode: 0}
	commandJob(t, a, "u1", "cmd-exit2", "delta check 2", JobSpec{
		ActionKind:   "command",
		Command:      "delta_check.py",
		OutputPolicy: "task",
		TaskTitle:    "handle the delta",
		TaskSignal:   "exit:3",
	})
	forceCronTick(t, a, "u1")
	run2 := waitForCommandRun(t, a, "u1", "cmd-exit2")
	if run2.TaskID != "" {
		t.Fatalf("task_id = %q, want none (exit 0, wanted 3)", run2.TaskID)
	}
}

// TestCronCommandTaskSignalMarker: the marker:<text> signal fires only
// when the text appears in the output.
func TestCronCommandTaskSignalMarker(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	bk.execResult = sandbox.Result{Stdout: "scanned 14\nNO NEW", ExitCode: 0}
	a.providers["m1"] = &fakeProvider{replies: []string{"ok"}}

	commandJob(t, a, "u1", "cmd-marker", "marker check", JobSpec{
		ActionKind:   "command",
		Command:      "scan.py",
		OutputPolicy: "task",
		TaskTitle:    "respond to the mail",
		TaskSignal:   "marker:HAS NEW",
	})
	forceCronTick(t, a, "u1")
	run := waitForCommandRun(t, a, "u1", "cmd-marker")
	if run.TaskID != "" {
		t.Fatalf("task_id = %q, want none (the marker is absent)", run.TaskID)
	}

	bk.execResult = sandbox.Result{Stdout: "scanned 14\nHAS NEW (2)", ExitCode: 0}
	commandJob(t, a, "u1", "cmd-marker2", "marker check 2", JobSpec{
		ActionKind:   "command",
		Command:      "scan.py",
		OutputPolicy: "task",
		TaskTitle:    "respond to the mail",
		TaskSignal:   "marker:HAS NEW",
	})
	forceCronTick(t, a, "u1")
	run2 := waitForCommandRun(t, a, "u1", "cmd-marker2")
	if run2.TaskID == "" {
		t.Fatal("no task spawned — the marker is in the output, the signal must fire")
	}
}

// TestCronCommandIntervalTaskHandoff: an INTERVAL job whose command
// spawns a task hands the in-flight mark to the task — a due tick while
// the task is live is skipped (the guard's settle observation), and the
// settled task's next due tick proceeds (the instance lived until the
// settle, as for a task action).
func TestCronCommandIntervalTaskHandoff(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	bk.execResult = sandbox.Result{Stdout: "1 new\n", ExitCode: 0}
	gp := &gateProvider{gate: make(chan struct{})} // holds the spawned task
	a.providers["m1"] = gp

	commandJob(t, a, "u1", "cmd-handoff", "held triage", JobSpec{
		ActionKind:   "command",
		Command:      "inbox_check.py",
		OutputPolicy: "task",
		TaskTitle:    "held triage",
	})

	forceCronTick(t, a, "u1") // fires: the task spawns (and is held)
	run := waitForCommandRun(t, a, "u1", "cmd-handoff")
	if run.TaskID == "" {
		t.Fatal("no task spawned")
	}
	// The mark names the task (the handoff).
	waitForMark(t, a, "cmd-handoff", run.TaskID)
	forceCronTick(t, a, "u1") // due while the task is live: skipped entirely
	us, _ := a.userStore("u1")
	tasks, _ := us.ListTasks()
	if len(tasks) != 1 {
		t.Fatalf("%d tasks with the task still held, want 1 (skip-while-running)", len(tasks))
	}
	runs, err := us.ListCronRuns("cmd-handoff", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("run audit has %d rows, want 2", len(runs))
	}
	if runs[0].Status != "skipped-running" || runs[0].Fired {
		t.Fatalf("newest audit row = {fired:%v status:%q}, want the skip record", runs[0].Fired, runs[0].Status)
	}
	if !strings.Contains(runs[0].Reason, "(task "+run.TaskID+")") {
		t.Fatalf("skip reason = %q, want the task id (the guard's observation)", runs[0].Reason)
	}
	close(gp.gate)
	waitTaskState(t, a, "u1", tasks[0].ID, "done")
	// The settled task: the next due tick clears the mark and fires a
	// fresh instance (spawn as soon as one finishes) — which hands the
	// mark to ITS task again (the interval semantics). The rearm holds
	// the FRESH task on a new gate: the handoff observation (the mark)
	// is against a LIVE task, and the test settles its own work before
	// ending (no in-flight run left for the store cleanup to race).
	gp.rearm()
	forceCronTick(t, a, "u1")
	fresh := waitForCommandRun(t, a, "u1", "cmd-handoff")
	if fresh.TaskID == "" || fresh.TaskID == run.TaskID {
		t.Fatalf("fresh fire's task = %q, want a NEW task (the settled task's instance re-fired)", fresh.TaskID)
	}
	waitForMark(t, a, "cmd-handoff", fresh.TaskID)
	close(gp.gate)
	waitTaskState(t, a, "u1", fresh.TaskID, "done")
}

// TestCronCommandSkipWhileRunning: skip-while-running covers the WHOLE
// command window (the "" mark = a command in flight, no task yet): a
// due tick while the command runs is skipped entirely, and the run
// settles when the command exits.
func TestCronCommandSkipWhileRunning(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	release := make(chan struct{})
	bk.execBlock = release // holds the command in flight
	bk.execResult = sandbox.Result{Stdout: "done\n", ExitCode: 0}

	commandJob(t, a, "u1", "cmd-skip", "slow check", JobSpec{
		ActionKind:   "command",
		Command:      "slow_check.py",
		OutputPolicy: "log",
	})

	forceCronTick(t, a, "u1") // fires: the command is in flight (held)
	// The fired row is still open (the run's goroutine is blocked in
	// ExecIn).
	us, _ := a.userStore("u1")
	if run, _ := us.LastFiredCronRun("cmd-skip"); run == nil || run.FinishedAt != nil {
		t.Fatalf("the in-flight run's audit row must be open (got %+v)", run)
	}
	forceCronTick(t, a, "u1") // due again while the command runs: skipped
	runs, err := us.ListCronRuns("cmd-skip", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("run audit has %d rows, want 2", len(runs))
	}
	if runs[0].Status != "skipped-running" || runs[0].Fired {
		t.Fatalf("newest audit row = {fired:%v status:%q}, want the skip record", runs[0].Fired, runs[0].Status)
	}
	if !strings.Contains(runs[0].Reason, "(command)") {
		t.Fatalf("skip reason = %q, want the command marker (the \"\" in-flight mark)", runs[0].Reason)
	}
	// No second exec (the skip is entire — no hook, no action).
	bk.mu.Lock()
	n := len(bk.execCalls)
	bk.mu.Unlock()
	if n != 1 {
		t.Fatalf("ExecIn calls = %d with one run in flight, want 1 (no self-queueing)", n)
	}
	close(release) // the command exits
	run := waitForCommandRun(t, a, "u1", "cmd-skip")
	if run.Status != "fired" {
		t.Fatalf("status = %q, want fired (the command completed)", run.Status)
	}
	waitForMark(t, a, "cmd-skip", "")
}

// TestCronCommandStopRun: stop-run on a command in flight cancels its
// exec (the same kill as the exec tool's stop) — the run settles as a
// stopped error row on its own goroutine, and the mark is released.
func TestCronCommandStopRun(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	release := make(chan struct{})
	bk.execBlock = release
	bk.execResult = sandbox.Result{Stdout: "never", ExitCode: 0}

	commandJob(t, a, "u1", "cmd-stop", "hung check", JobSpec{
		ActionKind:   "command",
		Command:      "hung_check.py",
		OutputPolicy: "log",
	})

	forceCronTick(t, a, "u1") // the command is in flight (held)
	report, err := a.crons.StopJobRun(context.Background(), "u1", "cmd-stop")
	if err != nil {
		t.Fatalf("StopJobRun: %v", err)
	}
	if !strings.Contains(report, "running command") {
		t.Fatalf("stop report = %q, want the command-stop answer", report)
	}
	// The run settles as a stopped error row (no release needed — the
	// cancel propagated to the exec's context).
	run := waitForCommandRun(t, a, "u1", "cmd-stop")
	if run.Status != "error" {
		t.Fatalf("status = %q, want error (a stopped run)", run.Status)
	}
	if !strings.Contains(run.Reason, "stopped") {
		t.Fatalf("reason = %q, want the stop answer", run.Reason)
	}
	waitForMark(t, a, "cmd-stop", "")
}

// TestCronCommandTimeout: an exec timeout classifies as a timeout
// error row (the command's own budget — distinct from a stop).
func TestCronCommandTimeout(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	bk.execErr = context.DeadlineExceeded // the windows backend's timeout form

	commandJob(t, a, "u1", "cmd-timeout", "slowpoke", JobSpec{
		ActionKind:     "command",
		Command:        "slowpoke.py",
		TimeoutSeconds: 90,
		OutputPolicy:   "log",
	})

	forceCronTick(t, a, "u1")
	run := waitForCommandRun(t, a, "u1", "cmd-timeout")
	if run.Status != "error" {
		t.Fatalf("status = %q, want error", run.Status)
	}
	if !strings.Contains(run.Reason, "timed out after 90 s") {
		t.Fatalf("reason = %q, want the timeout classification (the declared budget)", run.Reason)
	}
	// The linux backend's text form classifies the same way.
	bk.execErr = nil
	bk.execResult = sandbox.Result{}
	a2, _, _ := newTestAgent(t)
	defer a2.Close()
	bk2 := wireContainerBackend(t, a2)
	bk2.execErr = errExecTimeout
	commandJob(t, a2, "u1", "cmd-timeout2", "slowpoke2", JobSpec{
		ActionKind:     "command",
		Command:        "slowpoke.py",
		TimeoutSeconds: 45,
		OutputPolicy:   "log",
	})
	forceCronTick(t, a2, "u1")
	run2 := waitForCommandRun(t, a2, "u1", "cmd-timeout2")
	if !strings.Contains(run2.Reason, "timed out after 45 s") {
		t.Fatalf("reason = %q, want the timeout classification (the linux text form)", run2.Reason)
	}
}

// errExecTimeout is the linux backend's timeout error text (the
// IsExecTimeout match).
var errExecTimeout = &execTimeoutError{}

type execTimeoutError struct{}

func (e *execTimeoutError) Error() string { return "exec timed out after 45s" }

// TestCronCommandOutputCap: a runaway check must not bloat the audit
// row (or the downstream log/notify/task) — the output is capped at
// 32 KiB, the head kept.
func TestCronCommandOutputCap(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	big := strings.Repeat("x", 40*1024) // 40 KiB
	bk.execResult = sandbox.Result{Stdout: big, ExitCode: 0}

	commandJob(t, a, "u1", "cmd-cap", "chatty", JobSpec{
		ActionKind:   "command",
		Command:      "chatty.py",
		OutputPolicy: "log",
	})

	forceCronTick(t, a, "u1")
	run := waitForCommandRun(t, a, "u1", "cmd-cap")
	if len(run.Output) > commandOutputCap+128 { // the cap + the omission marker
		t.Fatalf("audit output is %d bytes, want the %d cap (+ the marker)", len(run.Output), commandOutputCap)
	}
	if !strings.Contains(run.Output, "bytes of later output omitted") {
		t.Fatalf("audit output = %q…%q, want the omission marker", run.Output[:32], run.Output[len(run.Output)-32:])
	}
	if !strings.HasPrefix(run.Output, strings.Repeat("x", 32)) {
		t.Fatal("the cap must keep the HEAD (a check's first lines are its finding)")
	}
}

// TestCronCommandValidation: the creation gate (the model-facing
// contract) — the command is required, the policy is checked, the
// task policy needs a title, the signal must parse, the timeout is
// bounded, the cwd must be container-absolute.
func TestCronCommandValidation(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	_ = a
	cases := []struct {
		name string
		spec JobSpec
		want string // the error must contain ("" = must succeed)
	}{
		{"no command", JobSpec{ActionKind: "command"}, "needs command"},
		{"task policy without title", JobSpec{ActionKind: "command", Command: "x", OutputPolicy: "task"}, "task_title"},
		{"bogus policy", JobSpec{ActionKind: "command", Command: "x", OutputPolicy: "shout"}, "output_policy"},
		{"bogus signal", JobSpec{ActionKind: "command", Command: "x", OutputPolicy: "task", TaskTitle: "t", TaskSignal: "maybe"}, "task_signal"},
		{"non-integer exit", JobSpec{ActionKind: "command", Command: "x", OutputPolicy: "task", TaskTitle: "t", TaskSignal: "exit:abc"}, "integer"},
		{"empty marker", JobSpec{ActionKind: "command", Command: "x", OutputPolicy: "task", TaskTitle: "t", TaskSignal: "marker:   "}, "marker"},
		{"timeout over cap", JobSpec{ActionKind: "command", Command: "x", TimeoutSeconds: commandTimeoutMaxSec + 1}, "timeout_seconds"},
		{"relative cwd", JobSpec{ActionKind: "command", Command: "x", Cwd: "engine/sub"}, "absolute"},
		{"happy", JobSpec{ActionKind: "command", Command: "x", Cwd: testContainerCwd(), TimeoutSeconds: 30, OutputPolicy: "log", LogPath: "engine/x.log"}, ""},
	}
	for _, c := range cases {
		_, err := jobActionConfig(c.spec)
		if c.want == "" {
			if err != nil {
				t.Fatalf("%s: jobActionConfig: %v (want success)", c.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: err = %v, want an error containing %q", c.name, err, c.want)
		}
	}
}
