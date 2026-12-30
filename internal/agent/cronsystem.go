// The cron engine (CRON — SCHEDULED JOBS WITH DETERMINISTIC HOOKS): the schedule layer.
//
// A job = schedule (interval cadence) + hook (a Starlark script that
// observes and decides, returning {fire, context, reason}) + a declared
// action (task | notify | log). The tick loop is a cheap background
// goroutine (NOT the model scheduler — zero model work per tick): it
// walks the users dir (ReadDir only), asks each user store for the
// enabled jobs whose next_due_at <= now (one indexed query), and
// evaluates each due job.
//
// Instance semantics (user-specified): SKIP-WHILE-RUNNING — cron jobs do
// not queue behind themselves. An "instance" is the hook evaluation + the
// action it fires; if a previous instance is still running when the next
// tick is due, the new firing is skipped ENTIRELY (no hook, no action) and
// the tick is consumed (next_due_at advances a full period from the tick —
// also the fire-once catch-up: a job overdue after a downtime gets exactly
// one evaluation, not a burst). In-flight state is in-memory by design
// (a restart clears it, exactly like the task system's in-memory running
// map — the hook's own store-level guards, e.g. curation_active, cover the
// gap).
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

const (
	// cronTickInterval: the poll cadence of the due query. The smallest
	// job period v1 ships is 1m, so a 1 s poll bounds a fire to <=1 s
	// late; the query is one indexed SELECT per user store.
	cronTickInterval = time.Second
	// cronHookTimeoutMin: the floor on a hook's wall-clock timeout — a hook longer
	// than the period would delay the next instance, so the period is
	// the natural bound; the floor keeps a 1 s test job from getting a
	// 1 s hook budget).
	cronHookTimeoutMin = 10 * time.Second
	// cronOneShotHookTimeout: the fixed wall-clock budget of an `at`
	// (one-shot) job's hook. The auto-scale rule has no period to scale
	// from — a one-shot has no next instance to delay — so a fixed
	// generous bound instead: one-shot hooks often do a one-time
	// external fetch (bevin.http_get is itself capped at 30s).
	cronOneShotHookTimeout = 60 * time.Second
	// cronRunHistory: the audit rows kept per job (a 1-minute job
	// appends ~1.4k rows a day — pruned opportunistically after appends).
	cronRunHistory = 200
	// cronContextCap: the hook context payload's size cap for the audit
	// row AND the task prompt (a runaway hook must not bloat either).
	cronContextCap = 4096
)

// cronSystem is the Agent's schedule layer.
type cronSystem struct {
	a *Agent

	mu       sync.Mutex
	inFlight map[string]string // jobID -> taskID ("" = a command in flight, no task yet; the mark is cleared when the instance settles)
	// cmdCancel is the "" mark's twin: the in-flight command's cancel
	// (cron_action's stop_run / the board's stop button kills the exec — the
	// backend terminates the process, the async run settles the error
	// row).
	cmdCancel map[string]context.CancelFunc
	stopCh    chan struct{}
	doneCh    chan struct{}
	// tickMu is single-flight: the 1 s ticker and the synchronous callers
	// (the boot catch-up, the tests' force-due helper) must never evaluate
	// due jobs concurrently (two ticks racing a due job would double-fire
	// it — the in-flight mark is set only after the evaluation starts).
	tickMu sync.Mutex
}

func newCronSystem(a *Agent) *cronSystem {
	return &cronSystem{a: a, inFlight: map[string]string{}, cmdCancel: map[string]context.CancelFunc{}, stopCh: make(chan struct{}), doneCh: make(chan struct{})}
}

// run is the tick loop: one indexed due-query per user store every
// second. It never blocks startup (started as a goroutine after the
// boot catch-up tick) and is stopped by stop() on Agent.Close.
func (cs *cronSystem) run() {
	defer close(cs.doneCh)
	ticker := time.NewTicker(cronTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-cs.stopCh:
			return
		case <-ticker.C:
			cs.tick()
		}
	}
}

// stop halts the tick loop (Agent.Close — a closing store must not be
// queried mid-tick).
func (cs *cronSystem) stop() {
	select {
	case <-cs.stopCh:
	default:
		close(cs.stopCh)
	}
	<-cs.doneCh
}

// tick evaluates every due job of every user (the boot catch-up is this
// exact pass, called once synchronously from New). Single-flight via
// tickMu (see the field).
func (cs *cronSystem) tick() {
	cs.tickMu.Lock()
	defer cs.tickMu.Unlock()
	now := time.Now().Unix()
	entries, err := os.ReadDir(filepath.Join(cs.a.dataDir, "users"))
	if err != nil {
		return // no users dir yet (a fresh install)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		handle := e.Name()
		us, err := cs.a.userStore(handle)
		if err != nil {
			continue
		}
		jobs, err := us.ListDueCronJobs(now)
		if err != nil {
			continue
		}
		for _, j := range jobs {
			cs.evaluate(handle, us, j, now)
		}
	}
}

// evaluate runs one due job's instance (the scheduled tick's path).
// Every path consumes the tick (next_due_at = now + period) and leaves
// an audit row — a job never queues behind itself, and a persistent
// hook error retries at the job's own cadence.
//
// An `at` job (one-shot) is the exception: it has no period — the tick
// that evaluates it DISABLES the job (fire, skip, or error alike: a
// one-shot's opportunity IS the single evaluation; there is no "next
// tick" to retry on), so its clock lands at the tick, not a period
// ahead. The row stays (disabled) — the audit's job_id references and
// the record of what fired survive; re-enabling it re-runs it once.
//
// A dependent one-shot (a dependency set — depends_on_jobs) whose edges
// are not all settled is NOT evaluated at all: no audit row, no tick
// consumed, no disable — its opportunity is its FIRE, and a waiting tick
// is not one. The next tick re-evaluates (the job stays enabled + due),
// until every edge settles: all satisfied -> the normal evaluation; any
// failed -> a terminal skip row + the disable (the graph edge ends, the
// board's run history shows which dependency ended it).
func (cs *cronSystem) evaluate(handle string, us *store.UserStore, j *store.CronJob, now int64) {
	oneShot := j.ScheduleKind == "at"
	if oneShot {
		deps := store.ParseDependsOnJobs(j.DependsOnJobs)
		if len(deps) > 0 {
			if state, _ := cs.dependencySettlement(us, j, deps); state == depWaiting {
				return // not yet an evaluation: re-check on the next tick
			}
		}
	}
	if oneShot {
		// The one-shot is consumed by its single evaluation, whatever the
		// outcome (the defer covers every return path below, the schedule
		// error included).
		defer func() { _ = us.SetCronJobEnabled(j.ID, false) }()
	}
	cs.runInstance(handle, us, j, now, true, true)
	cs.notify(handle, j.ID)
}

// runInstance is one job's full instance — schedule sanity, the
// dependency gate (dependent one-shots), the skip-while-running guard,
// the hook (trigger + pre-action context provider), the declared
// action, and the audit row. moveClock=true (the scheduled tick)
// advances next_due_at: every outcome consumes the tick.
// moveClock=false (RunJobNow's run-now) leaves the schedule alone — a
// manual extra does not consume the next scheduled fire. checkDep=false
// (RunJobNow) bypasses the dependency gate — an explicit "run it now"
// overrides the wait (the scheduled path checks). Returns the audit row
// it recorded (RunJobNow reports it; the tick ignores it).
func (cs *cronSystem) runInstance(handle string, us *store.UserStore, j *store.CronJob, now int64, moveClock, checkDep bool) *store.CronRun {
	oneShot := j.ScheduleKind == "at"
	var (
		timeout  time.Duration
		nextDue  int64
		schedErr error
	)
	if oneShot {
		if _, err := store.CronAt(j.ScheduleValue); err != nil {
			schedErr = err
		}
		timeout = cronOneShotHookTimeout
		nextDue = now // the job disables after the tick — the clock lands at the tick
	} else {
		period, err := store.CronPeriod(j.ScheduleKind, j.ScheduleValue)
		if err != nil {
			schedErr = err
		}
		nextDue = now + int64(period.Seconds())
		timeout = time.Duration(period)
		if timeout < cronHookTimeoutMin {
			timeout = cronHookTimeoutMin
		}
	}
	// record appends the audit row (moves the clock and prunes the
	// history on the scheduled-tick path) and returns the row.
	record := func(status string, fired bool, reason, taskID, contextJSON string, finishedAt int64) *store.CronRun {
		started := now
		run := &store.CronRun{
			JobID: j.ID, TickAt: now, Fired: fired, Status: status,
			Reason: reason, TaskID: taskID, Context: contextJSON,
			StartedAt: &started, FinishedAt: &finishedAt,
		}
		_ = us.AppendCronRun(*run)
		if moveClock {
			_ = us.AdvanceCronJob(j.ID, now, status, reason, nextDue)
		}
		_ = us.PruneCronRuns(j.ID, cronRunHistory)
		return run
	}
	if schedErr != nil {
		run := record("error", false, "schedule: "+schedErr.Error(), "", "", now)
		// A malformed schedule (either kind) must not hot-loop (the tick
		// would re-evaluate it every second): disable the job until it is
		// fixed (cron_update re-arms the clock).
		_ = us.SetCronJobEnabled(j.ID, false)
		return run
	}
	// The dependency gate (dependent one-shots). The scheduled path re-checked in
	// evaluate
	// (the waiting case short-circuits there, unrecorded); a recompute
	// here settles the outcome: all-satisfied falls through to the
	// hook, any failed records a TERMINAL skip (the at-defer disables
	// the job — the graph edge ends; a dependency that can never
	// complete must not leave the dependent re-evaluating every second
	// forever). The reason names the first failed edge (the board's
	// run history shows each dependency's own row for the rest).
	if checkDep && oneShot {
		deps := store.ParseDependsOnJobs(j.DependsOnJobs)
		if state, reason := cs.dependencySettlement(us, j, deps); state == depFailed {
			return record("skipped", false,
				"dependencies not met: "+reason, "", "", now)
		}
	}
	// Skip-while-running (the locked instance semantics): if the previous
	// instance is still live, this instance is skipped ENTIRELY. A task
	// action's instance lives until the task settles — observed here at
	// tick time (one row read, only for due jobs that are in flight): a
	// settled task clears the mark AND closes the instance's open audit
	// row, and this tick proceeds to a fresh evaluation (spawn as soon
	// as one finishes and there is still new work — at most one running,
	// re-checked every period).
	if taskID, ok := cs.inFlightTaskID(j.ID); ok {
		if t, err := us.GetTask(taskID); err == nil && isTerminalTaskState(t.State) {
			cs.clearInFlight(j.ID, taskID)
			_ = us.FinishCronRun(j.ID, now)
			// The skill-curation pass's DONE settles the pending
			// tool-surface diff: the curator had the full current tool
			// surface, so the stale-reference signal is spent. A
			// blocked/canceled task leaves the diff — the next tick
			// re-fires (retry).
			if j.ID == skillCurationCronJobID && t.State == "done" {
				_ = us.DeleteUserState(store.UserStateKeyToolSurfaceChanged)
			}
		} else {
			reason := "previous instance still running"
			if taskID != "" {
				reason += " (task " + taskID + ")"
			} else {
				reason += " (command)"
			}
			return record("skipped-running", false, reason, "", "", now)
		}
	}
	// The hook: ONE script for the "complex checks" and the pre-action
	// context (fetch → filter → decide → hand the state forward). An
	// empty hook source = always fire (a plain periodic action).
	var res *hookResult
	if strings.TrimSpace(j.HookSource) == "" {
		res = &hookResult{Fire: true}
	} else {
		r, err := evalHook(j.HookSource, cs.a.newHookEnv(handle), cronState(j, now, cs.lastFiredContext(us, j.ID)), timeout)
		if err != nil {
			return record("error", false, err.Error(), "", "", now)
		}
		res = r
	}
	if !res.Fire {
		return record("skipped", false, res.Reason, "", store.EncodeCronContext(res.Context, cronContextCap), now)
	}
	// The declared action (the ONLY effect a hook can have).
	ctxJSON := store.EncodeCronContext(res.Context, cronContextCap)
	if j.ActionKind == "command" {
		// The command action is ASYNC (its run lives on its own
		// goroutine — a five-minute check must never hold the tick
		// loop): fireCommand marks the job in-flight, launches the run,
		// and records the open audit row the run's goroutine closes at
		// command exit.
		run, aerr := cs.fireCommand(handle, us, j, res, now, oneShot, nextDue, moveClock, ctxJSON)
		if aerr != nil {
			return record("error", true, "action: "+aerr.Error(), "", ctxJSON, now)
		}
		return run
	}
	taskID, aerr := cs.runAction(handle, us, j, res)
	if aerr != nil {
		return record("error", true, "action: "+aerr.Error(), "", ctxJSON, now)
	}
	if taskID != "" {
		if oneShot {
			// A one-shot's audit row CLOSES at fire: the job disables
			// after this tick, so no later tick exists to observe the
			// task's settle — and skip-while-running is moot for a
			// disabled job, so no in-flight mark either (the task's own
			// lifecycle belongs to the task system; the row's task_id
			// links it).
			return record("fired", true, res.Reason, taskID, ctxJSON, now)
		}
		// The instance is now live until the task settles (observed at
		// the next due tick — see the guard above). The audit row stays
		// OPEN (finished_at NULL) until that observation.
		cs.setInFlight(j.ID, taskID)
		started := now
		run := &store.CronRun{
			JobID: j.ID, TickAt: now, Fired: true, Status: "fired",
			Reason: res.Reason, TaskID: taskID, Context: ctxJSON,
			StartedAt: &started,
		}
		_ = us.AppendCronRun(*run)
		_ = us.PruneCronRuns(j.ID, cronRunHistory)
		_ = us.RecordCronFire(j.ID, now)
		if moveClock {
			_ = us.AdvanceCronJob(j.ID, now, "fired", res.Reason, nextDue)
		}
		return run
	}
	_ = us.RecordCronFire(j.ID, now)
	return record("fired", true, res.Reason, "", ctxJSON, now)
}

// RunJobNow forces one evaluation of the job right now, under the tick
// lock (single-flight with the ticker — the same race the boot catch-up
// faces): cron_action's run path ("run it once now"). The schedule clock is
// left alone (a manual extra does not consume the next scheduled fire);
// a one-shot is consumed by the evaluation (the caller-side disable).
// Returns the audit row recorded.
func (cs *cronSystem) RunJobNow(ctx context.Context, handle, jobID string) (*store.CronRun, error) {
	cs.tickMu.Lock()
	defer cs.tickMu.Unlock()
	us, err := cs.a.userStore(handle)
	if err != nil {
		return nil, err
	}
	j, err := us.GetCronJob(jobID)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	if j.ScheduleKind == "at" {
		// The one-shot's single-evaluation consumption (the tick's defer,
		// here).
		defer func() { _ = us.SetCronJobEnabled(j.ID, false) }()
	}
	// checkDep=false: the explicit "run it now" overrides a pending
	// dependency (a scheduled wait is a scheduling constraint, not a
	// manual-action gate).
	run := cs.runInstance(handle, us, j, now, false, false)
	cs.notify(handle, jobID)
	return run, nil
}

// EvalCronJob dry-runs a job's hook against the live state — the
// creation gate (CreateJob) and the "what would it do right now?"
// answer: compile + evaluate, returning {fire, context, reason}. It
// records nothing (no audit row, no clock, no action, no last_context
// update). A compile failure is a *hookCompileError (the gate refuses
// to arm); a runtime error is returned as-is (the gate arms with a
// warning — that class can self-heal, and the first tick's audit row
// shows it).
func (cs *cronSystem) EvalCronJob(handle string, j *store.CronJob) (*hookResult, error) {
	us, err := cs.a.userStore(handle)
	if err != nil {
		return nil, err
	}
	var timeout time.Duration
	if j.ScheduleKind == "at" {
		timeout = cronOneShotHookTimeout
	} else {
		period, err := store.CronPeriod(j.ScheduleKind, j.ScheduleValue)
		if err != nil {
			return nil, err
		}
		timeout = time.Duration(period)
		if timeout < cronHookTimeoutMin {
			timeout = cronHookTimeoutMin
		}
	}
	if strings.TrimSpace(j.HookSource) == "" {
		return &hookResult{Fire: true}, nil
	}
	return evalHook(j.HookSource, cs.a.newHookEnv(handle),
		cronState(j, time.Now().Unix(), cs.lastFiredContext(us, j.ID)), timeout)
}

// StopJobRun stops the job's in-flight run instance (cron_action's stop_run /
// the board's "stop run"). A task instance: the standard task cancel
// (it settles as canceled). A COMMAND instance (the "" mark): its exec
// is canceled — the backend terminates the process and the async run
// settles the error row ("the run was stopped"). A one-shot carries no
// mark, so fall back to the newest run row's task. Nothing in flight is
// an error (there is nothing to stop).
func (cs *cronSystem) StopJobRun(ctx context.Context, handle, jobID string) (string, error) {
	cs.tickMu.Lock()
	defer cs.tickMu.Unlock()
	us, err := cs.a.userStore(handle)
	if err != nil {
		return "", err
	}
	if _, err := us.GetCronJob(jobID); err != nil {
		return "", err
	}
	// A command run in flight (the "" mark — no task yet): cancel its
	// exec (the run settles as a stopped error row on its own goroutine).
	if taskID, ok := cs.inFlightTaskID(jobID); ok && taskID == "" {
		if cs.cancelCommandRun(jobID) {
			return "stopped the job's running command (it settles as a stopped error row)", nil
		}
		// The mark was released in the meantime (the command settled
		// between the check and now): fall through to the task lookup.
	}
	taskID, ok := cs.inFlightTaskID(jobID)
	if !ok {
		runs, err := us.ListCronRuns(jobID, 1)
		if err == nil && len(runs) > 0 && runs[0].TaskID != "" {
			taskID, ok = runs[0].TaskID, true
		}
	}
	if !ok {
		return "", errors.New("no run in flight for the job (its run, if any, already settled)")
	}
	t, err := us.GetTask(taskID)
	if err != nil {
		return "", err
	}
	if isTerminalTaskState(t.State) {
		return "", fmt.Errorf("the job's run already settled (%s)", t.State)
	}
	if err := cs.a.StopTask(ctx, handle, taskID); err != nil {
		return "", err
	}
	cs.clearInFlight(jobID, taskID)
	return "stopped the job's run (task " + taskID + " settles as canceled)", nil
}

// notify fires the job-changed nudge (the board's live update) — the
// server wires it to the event hub's "job" event; nil-safe.
func (cs *cronSystem) notify(handle, jobID string) {
	if cs.a.NotifyJobChanged != nil {
		cs.a.NotifyJobChanged(handle, jobID)
	}
}

// cronState is the state dict a hook's main(state) receives: the job's
// identity + its clock state + the last fired run's context (the
// "since last run" record — a hook tracking an external source anchors
// on state.last_context, the way the bug-tracker hook anchors on its
// last scan).
func cronState(j *store.CronJob, now int64, lastContext any) map[string]any {
	return map[string]any{
		"job_id":        j.ID,
		"name":          j.Name,
		"owner":         j.Owner,
		"now":           now,
		"last_run_at":   nullOrNone(j.LastRunAt),
		"last_status":   j.LastStatus,
		"last_reason":   j.LastReason,
		"last_fired_at": nullOrNone(j.LastFiredAt),
		"last_context":  lastContext,
	}
}

func nullOrNone(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// lastFiredContext decodes the job's most recent fired run's context
// payload (the hook's state handoff, kept in the audit — cron_runs is the
// "since last run" source).
func (cs *cronSystem) lastFiredContext(us *store.UserStore, jobID string) any {
	run, err := us.LastFiredCronRun(jobID)
	if err != nil || run == nil || run.Context == "" {
		return nil
	}
	var v any
	if json.Unmarshal([]byte(run.Context), &v) != nil {
		return nil
	}
	return v
}

// ---- actions ------------------------------------------------------------

// runAction executes a fired job's declared action. The hook's context
// binds into the action_config per the Context binding rule: a string field
// that is exactly "context.<dot.path>" resolves to
// the VALUE (for non-string fields like task mem_start/mem_end), and
// string fields additionally take textual {{context.path}} substitution
// (the task description — the bug list lands in the agent's hand, zero
// gathering turns). Returns the spawned task id (task actions — the
// in-flight mark) or "" (notify/log — instant).
func (cs *cronSystem) runAction(handle string, us *store.UserStore, j *store.CronJob, res *hookResult) (string, error) {
	switch j.ActionKind {
	case "task":
		var cfg struct {
			Title       string `json:"title"`
			Description string `json:"description"`
			Model       string `json:"model"`
			OriginConv  string `json:"origin_conv_id"`
			MemStart    any    `json:"mem_start"`
			MemEnd      any    `json:"mem_end"`
			Interactive string `json:"interactive"`
			Persona     string `json:"persona"`
			Overlay     string `json:"overlay"`
		}
		if err := json.Unmarshal([]byte(j.ActionConfig), &cfg); err != nil {
			return "", fmt.Errorf("task action config: %w", err)
		}
		title, err := substContextString(cfg.Title, res.Context)
		if err != nil {
			return "", err
		}
		description, err := substContextString(cfg.Description, res.Context)
		if err != nil {
			return "", err
		}
		model, err := resolveContextString(cfg.Model, res.Context)
		if err != nil {
			return "", err
		}
		origin, err := resolveContextString(cfg.OriginConv, res.Context)
		if err != nil {
			return "", err
		}
		memStart, err := resolveContextValue(cfg.MemStart, res.Context)
		if err != nil {
			return "", err
		}
		memEnd, err := resolveContextValue(cfg.MemEnd, res.Context)
		if err != nil {
			return "", err
		}
		// Persona: stored at definition time (already confirmed there);
		// "" / legacy = restricted default at spawn, never core.
		spec := TaskSpec{Title: title, Description: description, Model: model, OriginConvID: origin, Interactive: cfg.Interactive == "1", Persona: cfg.Persona, PersonaConfirmed: cfg.Persona != ""}
		// Overlay (Stage 3): a narrowing layer on the persona above,
		// resolved as intersection at spawn. Stored as JSON in the
		// action config at definition time.
		if strings.TrimSpace(cfg.Overlay) != "" {
			var def store.OverlayDefinition
			if err := json.Unmarshal([]byte(cfg.Overlay), &def); err != nil {
				return "", fmt.Errorf("overlay action config: %w", err)
			}
			spec.Overlay = &def
		}
		if ms, ok := toInt64ContextValue(memStart); ok {
			spec.MemStart = ms
		}
		if me, ok := toInt64ContextValue(memEnd); ok {
			spec.MemEnd = me
		}
		// The doc-curation pass's fire-time working set (the settle's
		// stamp list — stashed in user_state, not left to the capped
		// audit context: see stashDocCurationWorkSet). The stash goes
		// down BEFORE the spawn: dispatch starts the run on its own
		// goroutine, and a fast DONE must never settle (and read the
		// stash) before it exists.
		if j.ID == docCurationCronJobID {
			if err := stashDocCurationWorkSet(us, res.Context); err != nil {
				return "", err
			}
		}
		task, err := cs.a.spawnTask(context.Background(), handle, spec)
		if err != nil {
			return "", err
		}
		return task.ID, nil
	case "notify":
		var cfg struct {
			Title string `json:"title"`
			Body  string `json:"body"`
		}
		if err := json.Unmarshal([]byte(j.ActionConfig), &cfg); err != nil {
			return "", fmt.Errorf("notify action config: %w", err)
		}
		title, err := substContextString(cfg.Title, res.Context)
		if err != nil {
			return "", err
		}
		body, err := substContextString(cfg.Body, res.Context)
		if err != nil {
			return "", err
		}
		if cs.a.CronNotify == nil {
			return "", errors.New("notify actions need the server's push wiring (CronNotify)")
		}
		cs.a.CronNotify(handle, j.ID, title, body)
		return "", nil
	case "log":
		var cfg struct {
			Path string `json:"path"`
		}
		if j.ActionConfig != "" {
			if err := json.Unmarshal([]byte(j.ActionConfig), &cfg); err != nil {
				return "", fmt.Errorf("log action config: %w", err)
			}
		}
		p := cfg.Path
		if p == "" {
			p = "cron/" + j.ID + ".log"
		}
		// Defensive normalization (a hand-edited row may carry the
		// model's container-absolute form — the creation gate stores
		// the relative one; userPath stays the containment backstop).
		if rel, err := dataRelPath(p); err != nil {
			return "", err
		} else {
			p = rel
		}
		full, err := cs.userPath(handle, p)
		if err != nil {
			return "", err
		}
		line := fmt.Sprintf("%s job=%q reason=%s context=%s\n",
			time.Now().UTC().Format(time.RFC3339), j.Name, res.Reason,
			store.EncodeCronContext(res.Context, cronContextCap))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return "", err
		}
		f, err := os.OpenFile(full, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if _, err := f.WriteString(line); err != nil {
			return "", err
		}
		return "", nil
	default:
		return "", fmt.Errorf("unknown action kind %q", j.ActionKind)
	}
}

// userPath confines an action's file path to the user's data dir (the
// same containment rule as the hook's fs capabilities — a cron action
// writing arbitrary host paths is not a declared action).
func (cs *cronSystem) userPath(handle, p string) (string, error) {
	root := filepath.Join(cs.a.dataDir, "users", handle)
	clean := filepath.Clean(filepath.Join(root, p))
	if clean != root && !strings.HasPrefix(clean, root+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q is outside the user's data dir", p)
	}
	return clean, nil
}

// ---- context binding -----------------------------------------------------

// resolveContextValue resolves a non-string action_config field: a
// literal (a number, e.g. a fixed mem_start) or the string form
// "context.<dot.path>" — a VALUE binding (the resolved value keeps its
// JSON type).
func resolveContextValue(v any, ctx map[string]any) (any, error) {
	s, ok := v.(string)
	if !ok {
		return v, nil
	}
	if !strings.HasPrefix(s, "context.") {
		return nil, fmt.Errorf("context binding must be a number or %q (got %q)", "context.<path>", s)
	}
	return contextPath(s[len("context."):], ctx)
}

// resolveContextString resolves a string action_config field: a literal
// string or "context.<dot.path>" (the value's string form — numbers
// render as numbers, structs/lists as JSON).
func resolveContextString(s string, ctx map[string]any) (string, error) {
	if s == "" {
		return "", nil
	}
	if strings.HasPrefix(s, "context.") {
		v, err := contextPath(s[len("context."):], ctx)
		if err != nil {
			return "", err
		}
		return stringForm(v), nil
	}
	return s, nil
}

// substContextString applies textual {{context.path}} substitution
// inside a string field (the filtered bug list rides the prompt verbatim).
func substContextString(s string, ctx map[string]any) (string, error) {
	if !strings.Contains(s, "{{context.") {
		return s, nil
	}
	out := s
	for {
		start := strings.Index(out, "{{context.")
		if start < 0 {
			return out, nil
		}
		rest := out[start:]
		end := strings.Index(rest, "}}")
		if end < 0 {
			return "", fmt.Errorf("unterminated {{context...}} in %q", s)
		}
		path := rest[len("{{context."):end]
		v, err := contextPath(path, ctx)
		if err != nil {
			return "", err
		}
		out = out[:start] + stringForm(v) + out[start+end+2:]
	}
}

// contextPath walks a dot path against the hook's context dict.
func contextPath(path string, ctx map[string]any) (any, error) {
	var cur any = ctx
	for _, p := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("context path %q: %q is not a dict", path, p)
		}
		cur, ok = m[p]
		if !ok {
			return nil, fmt.Errorf("context path %q: missing key %q", path, p)
		}
	}
	return cur, nil
}

// toInt64ContextValue accepts the int64 literals a hook returns AND the
// whole float64s a value becomes after the JSON round-trip through
// state.last_context (JSON has no int type — a hook's anchored ids come
// back as floats on the second and later runs).
func toInt64ContextValue(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		if n == math.Trunc(n) {
			return int64(n), true
		}
	}
	return 0, false
}

// stringForm renders a context value for text: strings verbatim, whole
// floats as integers, everything else as JSON.
func stringForm(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		if v == math.Trunc(v) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// ---- in-flight -----------------------------------------------------------

func (cs *cronSystem) inFlightTaskID(jobID string) (string, bool) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	t, ok := cs.inFlight[jobID]
	return t, ok
}

func (cs *cronSystem) setInFlight(jobID, taskID string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.inFlight[jobID] = taskID
}

// clearInFlight clears the mark only if it still names THIS task (a
// newer instance may have taken the slot in the meantime).
func (cs *cronSystem) clearInFlight(jobID, taskID string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.inFlight[jobID] == taskID {
		delete(cs.inFlight, jobID)
	}
}

// setCommandCancel registers an in-flight command's cancel (the ""
// mark's twin — the stop button's target).
func (cs *cronSystem) setCommandCancel(jobID string, cancel context.CancelFunc) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.cmdCancel[jobID] = cancel
}

// clearCommandCancel drops the job's command cancel (the command
// settled — the run's goroutine, last to see it).
func (cs *cronSystem) clearCommandCancel(jobID string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	delete(cs.cmdCancel, jobID)
}

// cancelCommandRun cancels the job's in-flight command exec (true when a
// command was in flight and got the cancel signal — the backend
// terminates the process, the async run settles the error row).
func (cs *cronSystem) cancelCommandRun(jobID string) bool {
	cs.mu.Lock()
	cancel, ok := cs.cmdCancel[jobID]
	cs.mu.Unlock()
	if !ok {
		return false
	}
	cancel()
	return true
}

// isTerminalTaskState: a settled task (the in-flight instance is over).
func isTerminalTaskState(state string) bool {
	return state == "done" || state == "blocked" || state == "canceled"
}

// ---- one-shot dependencies --------

// depState is a dependency edge's settlement (the dependent job's gate).
const (
	depSatisfied int = iota // the depended-on job completed successfully
	depWaiting              // not settled yet (no run, or its run/task is live)
	depFailed               // settled without a successful action (or gone)
)

// edgeState settles ONE dependency edge (target jobID, a member of the
// job's depends_on_jobs set) against live state. The depended-on job is
// one-shot (enforced at create/update), so after its single evaluation
// it is disabled — the edge has a terminal answer: its run's outcome
// (fired task done = satisfied; anything else = failed) — while the
// run's TASK is still live the edge is waiting (a one-shot's audit row
// closes at fire, but the task's lifecycle belongs to the task system).
//
// The failure set is exactly "the dependency can never complete": the
// job was deleted, was disabled before it ever ran, its hook declined
// the fire, its run errored, or its task settled blocked/canceled.
func (cs *cronSystem) edgeState(us *store.UserStore, j *store.CronJob, targetID string) (int, string) {
	p, err := us.GetCronJob(targetID)
	if err != nil {
		return depFailed, "job " + targetID + ": the depended-on job no longer exists"
	}
	if p.ID == j.ID {
		return depFailed, "the job depends on itself"
	}
	runs, err := us.ListCronRuns(p.ID, 1)
	if err != nil {
		// A read error is not a settlement (a store failure is not the
		// dependency's answer): wait for the next tick.
		return depWaiting, "job " + targetID + ": the dependency's run record is unreadable"
	}
	if len(runs) == 0 {
		if p.Enabled {
			return depWaiting, "job " + targetID + ": the depended-on job has not fired yet"
		}
		return depFailed, "job " + targetID + ": the depended-on job was disabled before it ever ran"
	}
	run := runs[0]
	switch run.Status {
	case "fired":
		if run.TaskID != "" {
			t, terr := us.GetTask(run.TaskID)
			if terr != nil {
				return depFailed, "job " + targetID + ": the depended-on run's task no longer exists"
			}
			switch t.State {
			case "done":
				return depSatisfied, ""
			case "blocked":
				return depFailed, "job " + targetID + ": the depended-on task settled blocked"
			case "canceled":
				return depFailed, "job " + targetID + ": the depended-on task was canceled"
			default:
				return depWaiting, "job " + targetID + ": the depended-on task is still " + t.State
			}
		}
		// A non-task action (notify / log / command): the action ran at
		// fire; for a command the row stays open until the command exits.
		if run.FinishedAt != nil {
			return depSatisfied, ""
		}
		return depWaiting, "job " + targetID + ": the depended-on run is still in flight"
	case "skipped":
		return depFailed, "job " + targetID + ": the depended-on job's hook declined to fire (" + run.Reason + ")"
	case "error":
		return depFailed, "job " + targetID + ": the depended-on job's run errored (" + run.Reason + ")"
	default: // skipped-running — only possible for an interval dependency
		// target, which create/update refuse; defensive: keep waiting.
		return depWaiting, "job " + targetID + ": the depended-on job's previous instance is still running"
	}
}

// dependencySettlement settles the job's whole dependency SET (the
// task-graph join node): the outcome is ANY-failed, else ANY-waiting,
// else all-satisfied — a fan-in node fires only when every input
// completed, and one lost input ends it (a dependent that can never
// complete must not leave the job re-evaluating every second forever).
// A waiting set records nothing (evaluate short-circuits) — the re-
// evaluation cadence is the tick (1 s), bounded by the dependencies'
// own completion, so no hot loop: every terminal answer lands in at
// most one tick after the last edge settles. The reason names the first
// failed edge (or the waiting edges) — the board's run history shows
// each dependency's own row for the detail.
func (cs *cronSystem) dependencySettlement(us *store.UserStore, j *store.CronJob, deps []string) (int, string) {
	if len(deps) == 0 {
		return depSatisfied, ""
	}
	var failed, firstWait string
	waiting := 0
	for _, targetID := range deps {
		state, reason := cs.edgeState(us, j, targetID)
		switch state {
		case depFailed:
			if failed == "" {
				failed = reason
			}
		case depWaiting:
			waiting++
			if firstWait == "" {
				firstWait = reason
			}
		}
	}
	switch {
	case failed != "":
		return depFailed, failed
	case waiting > 0:
		return depWaiting, firstWait
	}
	return depSatisfied, ""
}

// ---- built-ins -----------------------------------------------------------

// curationCronJob is built-in #1: memory
// curation on a 1-minute schedule, REPLACING the old instant trigger
// (curation.go's maybeSpawnCuration — removed). The threshold (10) lives
// in the hook source — policy in the script. The accepted behavioral
// change: the old trigger's curator-own-writes exclusion becomes the
// curation_active guard + the threshold (a re-pass can only happen if
// the curator's output grew the store by >= 10 net-new memories, which
// the curation prompt forbids).
const curationCronJobID = "memory-curation"

const curationCronHook = `def main(state):
    if bevin.curation_active("memory curation"):
        return {"fire": False, "reason": "curation already queued or running"}
    wm = bevin.curation_watermark("memory curation")
    end = bevin.max_memory_id()
    if end - wm < 10:
        return {"fire": False, "reason": "growth below threshold"}
    return {"fire": True,
            "context": {"mem_start": wm + 1, "mem_end": end},
            "reason": "growth " + str(end - wm) + " past watermark"}
`

// curationCronJobDef builds the built-in's row definition (the clock
// fields are zero on first insert — the job is due on the first tick —
// and SURVIVE re-syncs: UpsertCronJob only overwrites a system row's
// definition fields).
func curationCronJobDef() store.CronJob {
	cfg, _ := json.Marshal(map[string]any{
		"title":       CurationTaskTitle,
		"description": curationDescriptionTemplate,
		"mem_start":   "context.mem_start",
		"mem_end":     "context.mem_end",
	})
	return store.CronJob{
		ID:            curationCronJobID,
		Name:          CurationTaskTitle,
		Owner:         "system",
		Enabled:       true,
		ScheduleKind:  "interval",
		ScheduleValue: "1m",
		HookSource:    curationCronHook,
		ActionKind:    "task",
		ActionConfig:  string(cfg),
		NextDueAt:     0,
	}
}

// syncBuiltins upserts the code-defined built-ins into every user store
// (boot — New calls this before the catch-up tick). A system row's
// drifted definition is overwritten; its clock state survives. User
// rows are never touched.
func (cs *cronSystem) syncBuiltins() {
	entries, err := os.ReadDir(filepath.Join(cs.a.dataDir, "users"))
	if err != nil {
		return // no users dir yet (a fresh install)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		us, err := cs.a.userStore(e.Name())
		if err != nil {
			continue
		}
		cs.syncBuiltinsFor(e.Name(), us)
	}
}

// syncBuiltinsFor is the per-store sync — also called from userStore on
// first open, so a user created mid-session gets the built-ins without
// a restart. The tool-surface sync rides the same path (its state is
// per user store; the startup loop and the first open both reach it).
//
// The curation built-ins are per-user conveniences; admin does not
// participate as a regular user, so it is excluded (its boot curation fired
// at startup and fought the user's in-progress turn for the model slot —
// and, before the environment gate, auto-created the admin container). Any
// pre-existing rows are DELETED (the upgrade path from before the
// exclusion — a restart cannot re-arm them).
func (cs *cronSystem) syncBuiltinsFor(handle string, us *store.UserStore) {
	// The reserved harness workspace (the HARNESS DOCS seed) — before the
	// curation gate on purpose: it is passive (a folder, a row, a doc), it
	// never fires a task, so it runs for every user store.
	cs.a.ensureHarnessWorkspace(handle, us)
	if cs.a.envDenied(handle) {
		_ = us.DeleteCronJob(curationCronJobID)
		_ = us.DeleteCronJob(skillCurationCronJobID)
		_ = us.DeleteCronJob(docCurationCronJobID)
	} else {
		_ = us.UpsertCronJob(curationCronJobDef())
		_ = us.UpsertCronJob(skillCurationCronJobDef())
		_ = us.UpsertCronJob(docCurationCronJobDef())
		_ = us.UpsertCronJob(securityReviewCronJobDef())
	}
	cs.a.syncToolSurface(us)
}
