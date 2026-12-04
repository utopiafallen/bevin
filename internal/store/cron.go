package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The cron system (design log: CRON — SCHEDULED JOBS WITH DETERMINISTIC
// HOOKS): per-user scheduled jobs, each a schedule (interval cadence) + a
// hook (a Starlark script that observes and decides — returning
// {fire, context, reason}) + a declared action (task | notify | log |
// command — the command action runs a fixed command in the user's
// environment instead of a model turn; its captured output lives on the
// audit row).
//
// The store is the durable record: the job row (definition + clock state)
// and the append-only run audit. Runtime state (in-flight instances,
// compiled hooks) is in-memory by design — a restart clears it, exactly
// like the task system (boot catch-up + the hook's own store-level guards
// cover the gap).
//
// Clock values are unix SECONDS (int64): comparable in SQL, exact. The
// store's RFC3339Nano display timestamps (nowUTC) do NOT compare
// lexicographically once the fractional-second width varies, so the cron
// tables deliberately use ints for every clock column.

// CronJob is a cron_jobs row.
type CronJob struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Owner         string `json:"owner"` // "system" | "user"
	Enabled       bool   `json:"enabled"`
	ScheduleKind  string `json:"schedule_kind"`  // "interval" | "at"
	ScheduleValue string `json:"schedule_value"` // interval: duration / "Nd"; at: RFC3339 or unix seconds
	// HookSource is the Starlark script ("" = always fire). The script
	// defines main(state) and returns a dict: {"fire": bool, "context":
	// <value>, "reason": str}.
	HookSource   string `json:"hook_source"`
	ActionKind   string `json:"action_kind"` // "task" | "notify" | "log" | "command"
	ActionConfig string `json:"action_config"`
	// DependsOnJobs is the one-shot dependency SET (v22 single edge,
	// v23 array): a JSON array of job IDs ("[]" / "" = none) the job
	// waits for, all COMPLETED, before it fires (design log: CRON
	// DEPENDENCIES). Settable on `at` jobs only, one edge per target,
	// acyclic (diamonds allowed) — the restrictions live in the agent
	// layer (the store stays dumb; a hand-written row with dependencies
	// is inert for interval jobs: the engine gates on one-shot
	// evaluation).
	DependsOnJobs string `json:"depends_on_jobs,omitempty"`
	// Clock state (unix seconds; NULL until first use).
	LastFiredAt *int64 `json:"last_fired_at,omitempty"`
	LastRunAt   *int64 `json:"last_run_at,omitempty"`
	LastStatus  string `json:"last_status,omitempty"` // fired | skipped | skipped-running | error
	LastReason  string `json:"last_reason,omitempty"`
	NextDueAt   int64  `json:"next_due_at"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

// CronRun is a cron_runs row (the append-only audit + the "since last
// run" record: the hook's context payload is kept for debugging — "what
// did the hook hand the task?"). Output is the command action's captured
// (capped) stdout+stderr — the run history's "what did the check see".
type CronRun struct {
	ID         int64  `json:"id"`
	JobID      string `json:"job_id"`
	TickAt     int64  `json:"tick_at"`
	Fired      bool   `json:"fired"`
	Status     string `json:"status"` // fired | skipped | skipped-running | error
	Reason     string `json:"reason"`
	TaskID     string `json:"task_id,omitempty"` // task actions (and a command action's conditional task)
	Context    string `json:"context,omitempty"` // the hook's context payload (JSON, capped)
	Output     string `json:"output,omitempty"`  // command action: the captured (capped) output
	StartedAt  *int64 `json:"started_at,omitempty"`
	FinishedAt *int64 `json:"finished_at,omitempty"`
	// TaskConvID is the run's task conversation (the board's per-run
	// transcript link) — populated by the agent's JobDetail (the store
	// leaves it empty; it's a presentation join, not audit data).
	TaskConvID *string `json:"task_conversation_id,omitempty"`
}

const cronJobCols = `id, name, owner, enabled, schedule_kind, schedule_value, hook_source, action_kind, action_config, depends_on_jobs, last_fired_at, last_run_at, last_status, last_reason, next_due_at, created_at, updated_at`

// cronRunCols is the cron_runs SELECT list (ListCronRuns and
// LastFiredCronRun scan into the same shape — one definition).
const cronRunCols = `id, job_id, tick_at, fired, status, reason, task_id, context, output, started_at, finished_at`

func scanCronJob(rs interface{ Scan(...any) error }, j *CronJob) error {
	var enabled int
	var lastFired, lastRun *int64
	err := rs.Scan(&j.ID, &j.Name, &j.Owner, &enabled, &j.ScheduleKind, &j.ScheduleValue,
		&j.HookSource, &j.ActionKind, &j.ActionConfig, &j.DependsOnJobs, &lastFired, &lastRun,
		&j.LastStatus, &j.LastReason, &j.NextDueAt, &j.CreatedAt, &j.UpdatedAt)
	if err != nil {
		return err
	}
	j.Enabled = enabled == 1
	j.LastFiredAt = lastFired
	j.LastRunAt = lastRun
	return nil
}

// CronPeriod parses a job's schedule into its duration. v1 kind: interval
// with a Go-duration value ("30s", "5m", "2h") plus a day unit ("1d" —
// Go's ParseDuration has no "d", so an integral N+"d" expands to N*24h).
// The cron-expression kind is a v2 follow-up (design log: CRON).
func CronPeriod(kind, value string) (time.Duration, error) {
	if kind != "interval" {
		return 0, fmt.Errorf("unknown cron schedule kind %q (v1: interval)", kind)
	}
	if num, isDay := strings.CutSuffix(value, "d"); isDay {
		n, err := strconv.ParseInt(num, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("cron schedule %q: %w", value, err)
		}
		if n <= 0 {
			return 0, fmt.Errorf("cron schedule %q: the period must be positive", value)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("cron schedule %q: %w", value, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("cron schedule %q: the period must be positive", value)
	}
	return d, nil
}

// CronAt parses an `at` schedule's value into its unix-seconds target
// time (the one-shot's fire time): an RFC3339 timestamp or a bare
// unix-seconds integer. The creator stores the same instant in
// next_due_at (a past instant = due now, the fire-once catch-up); the
// job is evaluated exactly once and the engine disables it after the
// tick (the row stays — the audit's job_id references survive).
func CronAt(value string) (int64, error) {
	if sec, err := strconv.ParseInt(value, 10, 64); err == nil {
		if sec <= 0 {
			return 0, fmt.Errorf("cron `at` schedule %q: the target must be a positive unix time", value)
		}
		return sec, nil
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t.Unix(), nil
	}
	return 0, fmt.Errorf("cron `at` schedule %q: want an RFC3339 timestamp or a unix-seconds integer", value)
}

// UpsertCronJob inserts the job, or — for a row that exists — replaces
// the code-defined DEFINITION fields (name, schedule, hook, action) of a
// SYSTEM-owned job: this is the boot built-in sync (a drifted system row
// is overwritten; its state — enabled, last_*, next_due_at — survives, so
// a restart never loses where the job is in its period AND a user's
// pause of a built-in survives the restart).
// A USER-owned row is never clobbered: the definition fields of an
// existing user job are left as-is (the agent's cron tools own them).
func (s *UserStore) UpsertCronJob(j CronJob) error {
	now := time.Now().Unix()
	if j.CreatedAt == 0 {
		j.CreatedAt = now
	}
	j.UpdatedAt = now
	_, err := s.db.Exec(`
		INSERT INTO cron_jobs (`+cronJobCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			schedule_kind = excluded.schedule_kind,
			schedule_value = excluded.schedule_value,
			hook_source = excluded.hook_source,
			action_kind = excluded.action_kind,
			action_config = excluded.action_config,
			updated_at = excluded.updated_at
		WHERE owner = 'system'`,
		j.ID, j.Name, j.Owner, boolInt(j.Enabled), j.ScheduleKind, j.ScheduleValue,
		j.HookSource, j.ActionKind, j.ActionConfig, j.DependsOnJobs, j.LastFiredAt, j.LastRunAt,
		j.LastStatus, j.LastReason, j.NextDueAt, j.CreatedAt, j.UpdatedAt)
	return err
}

// ParseDependsOnJobs decodes a P21 depends_on_jobs column (a JSON array
// of job IDs; "" / "[]" = none). Defensive: invalid JSON is read as NO
// edges — a corrupt edge never holds a job's fire, it lets it fire on
// schedule (the alternative is a permanent wait on garbage data).
func ParseDependsOnJobs(raw string) []string {
	if raw == "" || raw == "[]" {
		return nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil
	}
	return ids
}

// SetCronJobDependsOns sets a USER-owned job's dependency set (the
// cron_update path). depsJSON is the serialized set ("[]" clears it —
// the CLEAR path, no delete + recreate); the agent layer validates
// (one-shot to one-shot, targets exist, acyclic) before calling.
func (s *UserStore) SetCronJobDependsOns(id, depsJSON string) error {
	if depsJSON == "" {
		depsJSON = "[]"
	}
	res, err := s.db.Exec(`UPDATE cron_jobs SET depends_on_jobs = ?, updated_at = ? WHERE id = ? AND owner = 'user'`,
		depsJSON, time.Now().Unix(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateCronJobDefinition replaces a USER-owned job's definition fields
// (name, schedule, hook, action) — the cron_update tool's path. State
// (enabled) and the clock (last_*, next_due_at) are untouched; the
// caller re-arms the clock (SetCronJobNextDue) when the schedule itself
// changed.
func (s *UserStore) UpdateCronJobDefinition(id, name, scheduleKind, scheduleValue, hookSource, actionKind, actionConfig string) error {
	res, err := s.db.Exec(`
		UPDATE cron_jobs SET name = ?, schedule_kind = ?, schedule_value = ?, hook_source = ?,
			action_kind = ?, action_config = ?, updated_at = ?
		WHERE id = ? AND owner = 'user'`,
		name, scheduleKind, scheduleValue, hookSource, actionKind, actionConfig,
		time.Now().Unix(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetCronJobNextDue moves a job's next-due instant — the cron_update
// clock re-arm (schedule changed: interval -> due now, at -> due at the
// new target).
func (s *UserStore) SetCronJobNextDue(id string, nextDueAt int64) error {
	res, err := s.db.Exec(`UPDATE cron_jobs SET next_due_at = ?, updated_at = ? WHERE id = ?`,
		nextDueAt, time.Now().Unix(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// JobForTask returns the job that spawned a task — the newest run row
// that names it (the task->job link: job-framed notifications, the
// board's origin badge). ErrNotFound when the task has no cron origin.
func (s *UserStore) JobForTask(taskID string) (string, error) {
	var jobID string
	err := s.db.QueryRow(`SELECT job_id FROM cron_runs WHERE task_id = ? ORDER BY id DESC LIMIT 1`, taskID).Scan(&jobID)
	if err != nil {
		return "", err
	}
	return jobID, nil
}

// GetCronJob returns the job, or ErrNotFound.
func (s *UserStore) GetCronJob(id string) (*CronJob, error) {
	row := s.db.QueryRow(`SELECT `+cronJobCols+` FROM cron_jobs WHERE id = ?`, id)
	j := &CronJob{}
	if err := scanCronJob(row, j); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return j, nil
}

// ListCronJobs lists all of the user's jobs (order by name; the UI /
// tests' view). v1: every job — system built-ins included.
func (s *UserStore) ListCronJobs() ([]*CronJob, error) {
	rows, err := s.db.Query(`SELECT ` + cronJobCols + ` FROM cron_jobs ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*CronJob
	for rows.Next() {
		j := &CronJob{}
		if err := scanCronJob(rows, j); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ListDueCronJobs returns the enabled jobs whose next_due_at is at or
// before now (unix seconds) — the tick query. A job stays "due" until the
// engine advances it (fires, skips, or errors): the engine's in-flight
// mark, not the row, is what stops a second tick from re-evaluating a
// running instance.
func (s *UserStore) ListDueCronJobs(now int64) ([]*CronJob, error) {
	rows, err := s.db.Query(`SELECT `+cronJobCols+` FROM cron_jobs WHERE enabled = 1 AND next_due_at <= ?`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*CronJob
	for rows.Next() {
		j := &CronJob{}
		if err := scanCronJob(rows, j); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// AdvanceCronJob records a tick's outcome and moves the clock:
// last_run_at/last_status/last_reason are set and next_due_at becomes
// nextDue (a FULL period from the tick — fired, skipped-while-running,
// and error alike all consume the tick, so a job never queues behind
// itself and a persistent hook error retries at the job's own cadence).
func (s *UserStore) AdvanceCronJob(id string, tickAt int64, status, reason string, nextDue int64) error {
	res, err := s.db.Exec(`
		UPDATE cron_jobs SET last_run_at = ?, last_status = ?, last_reason = ?, next_due_at = ?, updated_at = ?
		WHERE id = ?`, tickAt, status, reason, nextDue, tickAt, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RecordCronFire stamps the job's last_fired_at (fired ticks only — a
// skip/error leaves the previous fire standing).
func (s *UserStore) RecordCronFire(id string, firedAt int64) error {
	res, err := s.db.Exec(`UPDATE cron_jobs SET last_fired_at = ?, updated_at = ? WHERE id = ?`, firedAt, firedAt, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetCronJobEnabled flips a job's enabled flag (paused jobs are never due;
// their next_due_at stands — on re-enable the next tick fires, which is
// the fire-once-catch-up semantics for a pause).
func (s *UserStore) SetCronJobEnabled(id string, enabled bool) error {
	res, err := s.db.Exec(`UPDATE cron_jobs SET enabled = ?, updated_at = ? WHERE id = ?`,
		boolInt(enabled), time.Now().Unix(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteCronJob removes the job and its run history.
func (s *UserStore) DeleteCronJob(id string) error {
	res, err := s.db.Exec(`DELETE FROM cron_jobs WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	_, err = s.db.Exec(`DELETE FROM cron_runs WHERE job_id = ?`, id)
	return err
}

// AppendCronRun adds an audit row. Context is the hook's payload as JSON
// (already size-capped by the engine); Output is the command action's
// captured output (capped by the engine, set at close — the row is
// inserted empty for the command's open row).
func (s *UserStore) AppendCronRun(r CronRun) error {
	_, err := s.db.Exec(`
		INSERT INTO cron_runs (job_id, tick_at, fired, status, reason, task_id, context, output, started_at, finished_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.JobID, r.TickAt, boolInt(r.Fired), r.Status, r.Reason, orEmpty(r.TaskID),
		r.Context, r.Output, r.StartedAt, r.FinishedAt)
	return err
}

// ListCronRuns returns a job's audit, newest first, capped at limit.
func (s *UserStore) ListCronRuns(jobID string, limit int) ([]*CronRun, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT `+cronRunCols+`
		FROM cron_runs WHERE job_id = ? ORDER BY id DESC LIMIT ?`, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*CronRun
	for rows.Next() {
		r := &CronRun{}
		var fired int
		var taskID sql.NullString
		var started, finished *int64
		if err := rows.Scan(&r.ID, &r.JobID, &r.TickAt, &fired, &r.Status, &r.Reason, &taskID, &r.Context, &r.Output, &started, &finished); err != nil {
			return nil, err
		}
		r.Fired = fired == 1
		r.TaskID = taskID.String
		r.StartedAt = started
		r.FinishedAt = finished
		out = append(out, r)
	}
	return out, rows.Err()
}

// LastFiredCronRun returns the job's most recent FIRED run row — the
// hook's context payload is the "since last run" state the engine hands
// the next hook as state.last_context — or ErrNotFound (never fired).
func (s *UserStore) LastFiredCronRun(jobID string) (*CronRun, error) {
	row := s.db.QueryRow(`SELECT `+cronRunCols+`
		FROM cron_runs WHERE job_id = ? AND fired = 1 ORDER BY id DESC LIMIT 1`, jobID)
	return scanOneCronRun(row)
}

// CloseCronRun closes the job's NEWEST open row with the final status +
// reason + captured output (and the task link, when the command action's
// conditional task spawned): the command action's row is closed by its
// own goroutine at command exit — there is no later tick to observe the
// settle the way a task action's row is closed by one.
func (s *UserStore) CloseCronRun(jobID string, finishedAt int64, status, reason, output, taskID string) error {
	_, err := s.db.Exec(`
		UPDATE cron_runs SET finished_at = ?, status = ?, reason = ?, output = ?, task_id = ?
		WHERE job_id = ? AND finished_at IS NULL
		AND id = (SELECT id FROM cron_runs WHERE job_id = ? AND finished_at IS NULL ORDER BY id DESC LIMIT 1)`,
		finishedAt, status, reason, output, orEmpty(taskID), jobID, jobID)
	return err
}

// FinishCronRun closes the job's open fired run row (a task action's
// row — open from spawn until a due tick observes the task's settle; the
// stamp is that observation, within one period of the actual settle).
func (s *UserStore) FinishCronRun(jobID string, finishedAt int64) error {
	_, err := s.db.Exec(`
		UPDATE cron_runs SET finished_at = ?
		WHERE job_id = ? AND finished_at IS NULL
		AND id = (SELECT id FROM cron_runs WHERE job_id = ? AND finished_at IS NULL ORDER BY id DESC LIMIT 1)`,
		finishedAt, jobID, jobID)
	return err
}

func scanOneCronRun(row interface{ Scan(...any) error }) (*CronRun, error) {
	r := &CronRun{}
	var fired int
	var taskID sql.NullString
	var started, finished *int64
	if err := row.Scan(&r.ID, &r.JobID, &r.TickAt, &fired, &r.Status, &r.Reason, &taskID, &r.Context, &r.Output, &started, &finished); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	r.Fired = fired == 1
	r.TaskID = taskID.String
	r.StartedAt = started
	r.FinishedAt = finished
	return r, nil
}

// PruneCronRuns keeps the most recent keep rows for the job (the audit is
// unbounded otherwise — a 1-minute job appends ~1.4k rows a day).
// Opportunistic: the engine calls it after appends, not on a schedule.
func (s *UserStore) PruneCronRuns(jobID string, keep int) error {
	if keep <= 0 {
		keep = 200
	}
	_, err := s.db.Exec(`
		DELETE FROM cron_runs WHERE job_id = ? AND id NOT IN
		(SELECT id FROM cron_runs WHERE job_id = ? ORDER BY id DESC LIMIT ?)`, jobID, jobID, keep)
	return err
}

// EncodeCronContext caps a hook's context payload for the audit (and the
// task prompt): JSON-marshal it, and over the cap keep a marker + the
// head, so a runaway hook can neither bloat the store nor the prompt.
func EncodeCronContext(v any, capBytes int) string {
	if v == nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	if len(b) <= capBytes {
		return string(b)
	}
	return string(b[:capBytes]) + "...(truncated)"
}

func orEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
