// The agent- and user-facing job surface (JOBS — the agent-facing tools + the board). "Task" is an execution substrate,
// not a user/agent-facing concept: the only concept both sides share is
// the JOB (schedule + hook + action), and the only creation path into
// the substrate is a job's task action (SpawnTask is private; the
// interactive_exec tool routes through an immediate one-shot job).
//
// Symmetry: the user's board offers a SUBSET of the agent's operations
// (view, pause/resume, stop run, delete-user-owned); the agent offers
// all of them plus create/update/run-now. Every board button maps to a
// tool — "do that" in chat always works.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// JobView is a job + its live execution state (the board's row and
// cron_view's list payload): the job row, its newest audit run, and — for a
// task-action job — the state of the task the newest run spawned (the
// "running" pill + the transcript link). For a one-shot the run row
// closes at fire, so the task's own state is the run's state.
// CommandRunning is the command action's twin of the task pill: the
// job's command is in flight (no task yet — the run's own output is
// the result, and stop kills the exec). DepStateText is the live
// settlement of a one-shot dependency (the board's waiting pill /
// cron_view's show line).
type JobView struct {
	store.CronJob
	LastRun        *store.CronRun `json:"last_run,omitempty"`
	TaskID         string         `json:"task_id,omitempty"`
	TaskState      string         `json:"task_state,omitempty"`
	TaskConvID     *string        `json:"task_conversation_id,omitempty"`
	CommandRunning bool           `json:"command_running,omitempty"`
	DepStateText   string         `json:"dep_state_text,omitempty"`
}

// jobView assembles one row (best-effort: a missing run or task leaves
// the corresponding fields empty).
func (a *Agent) jobView(us *store.UserStore, j *store.CronJob) *JobView {
	v := &JobView{CronJob: *j}
	if a.crons != nil {
		if taskID, ok := a.crons.inFlightTaskID(j.ID); ok && taskID == "" {
			v.CommandRunning = true
		}
	}
	deps := store.ParseDependsOnJobs(j.DependsOnJobs)
	if len(deps) > 0 && a.crons != nil {
		state, reason := a.crons.dependencySettlement(us, j, deps)
		switch state {
		case depSatisfied:
			v.DepStateText = "dependencies satisfied (" + strings.Join(deps, ", ") + " completed)"
		case depFailed:
			v.DepStateText = "dependency failed: " + reason
		default:
			v.DepStateText = "waiting: " + reason
		}
	}
	runs, err := us.ListCronRuns(j.ID, 1)
	if err != nil || len(runs) == 0 {
		return v
	}
	v.LastRun = runs[0]
	if runs[0].TaskID == "" {
		return v
	}
	v.TaskID = runs[0].TaskID
	t, err := us.GetTask(runs[0].TaskID)
	if err != nil {
		return v
	}
	v.TaskState = t.State
	v.TaskConvID = t.ConversationID
	return v
}

// JobViews lists the user's jobs with their live execution state (the
// board's list — cron_view's list op).
func (a *Agent) JobViews(ctx context.Context, handle string) ([]JobView, error) {
	if a.crons == nil {
		return nil, errors.New("the cron engine is not running")
	}
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	jobs, err := us.ListCronJobs()
	if err != nil {
		return nil, err
	}
	out := make([]JobView, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, *a.jobView(us, j))
	}
	return out, nil
}

// JobDetail returns one job + its run history (the board's detail,
// cron_view's show): the job with its live state, and the audit, newest first
// (capped — the board's full history view). Each task run gets its
// conversation id (the board's per-run transcript link — a presentation
// join over the task row).
func (a *Agent) JobDetail(ctx context.Context, handle, jobID string) (*JobView, []*store.CronRun, error) {
	if a.crons == nil {
		return nil, nil, errors.New("the cron engine is not running")
	}
	us, err := a.userStore(handle)
	if err != nil {
		return nil, nil, err
	}
	j, err := us.GetCronJob(jobID)
	if err != nil {
		return nil, nil, err
	}
	runs, err := us.ListCronRuns(jobID, 50)
	if err != nil {
		return nil, nil, err
	}
	for _, r := range runs {
		if r.TaskID == "" {
			continue
		}
		if t, terr := us.GetTask(r.TaskID); terr == nil && t.ConversationID != nil {
			r.TaskConvID = t.ConversationID
		}
	}
	return a.jobView(us, j), runs, nil
}

// jobChanged fires the job-changed nudge (the board's live update) —
// the server wires it to the event hub's "job" event; nil-safe.
func (a *Agent) jobChanged(handle, jobID string) {
	if a.NotifyJobChanged != nil {
		a.NotifyJobChanged(handle, jobID)
	}
}

// PauseJob pauses a job — ANY owner: a built-in's definition is
// code-owned, but its state (the pause) belongs to the user/agent and
// survives restarts (the boot sync reconciles definition, not state).
func (a *Agent) PauseJob(ctx context.Context, handle, jobID string) error {
	us, err := a.userStore(handle)
	if err != nil {
		return err
	}
	if _, err := us.GetCronJob(jobID); err != nil {
		return err
	}
	if err := us.SetCronJobEnabled(jobID, false); err != nil {
		return err
	}
	a.jobChanged(handle, jobID)
	return nil
}

// ResumeJob re-enables a paused job (the fire-once catch-up applies: the
// next tick fires if the job is due).
func (a *Agent) ResumeJob(ctx context.Context, handle, jobID string) error {
	us, err := a.userStore(handle)
	if err != nil {
		return err
	}
	if _, err := us.GetCronJob(jobID); err != nil {
		return err
	}
	if err := us.SetCronJobEnabled(jobID, true); err != nil {
		return err
	}
	a.jobChanged(handle, jobID)
	return nil
}

// DeleteJob removes a USER-owned job (and its audit). A built-in is
// refused: deleting it is futile (boot recreates the definition) —
// pause it instead.
func (a *Agent) DeleteJob(ctx context.Context, handle, jobID string) error {
	us, err := a.userStore(handle)
	if err != nil {
		return err
	}
	j, err := us.GetCronJob(jobID)
	if err != nil {
		return err
	}
	if j.Owner == "system" {
		return fmt.Errorf("job %s is a built-in: it can't be deleted (boot would recreate it) — pause it instead", jobID)
	}
	if err := us.DeleteCronJob(jobID); err != nil {
		return err
	}
	a.crons.clearInFlight(jobID, "") // drop a stale in-flight mark (best-effort)
	a.jobChanged(handle, jobID)
	return nil
}

// JobForTask returns the job that spawned a task (its newest run row) —
// the settle path's job framing for pushes (JOBS — the push says "Job X finished", not "Task Y finished"). (nil, false) when the
// task has no cron origin (defensive: post-fold every task has one).
func (a *Agent) JobForTask(handle, taskID string) (*store.CronJob, bool) {
	if a.crons == nil {
		return nil, false
	}
	us, err := a.userStore(handle)
	if err != nil {
		return nil, false
	}
	jobID, err := us.JobForTask(taskID)
	if err != nil {
		return nil, false
	}
	j, err := us.GetCronJob(jobID)
	if err != nil {
		return nil, false
	}
	return j, true
}

// RunJobNow forces one evaluation of the job right now (cron_action's run —
// "run it once now"): scheduled under the tick lock like any due tick,
// so the skip-while-running rule holds; the report names what happened
// (fired / skipped with the hook's reason / error).
func (a *Agent) RunJobNow(ctx context.Context, handle, jobID string) (string, error) {
	if a.crons == nil {
		return "", errors.New("the cron engine is not running")
	}
	run, err := a.crons.RunJobNow(ctx, handle, jobID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("job %q evaluated now: %s", jobID, runReport(run)), nil
}

// StopJobRun stops the job's in-flight run instance (cron_action's stop_run /
// the board's stop button): a task run is canceled (the standard task
// cancel — it settles as canceled, and its transcript stays the audit
// trail); a COMMAND run is killed (the backend terminates the process,
// the run settles as a stopped error row). The schedule is untouched —
// the job fires again on its next due tick.
func (a *Agent) StopJobRun(ctx context.Context, handle, jobID string) (string, error) {
	if a.crons == nil {
		return "", errors.New("the cron engine is not running")
	}
	return a.crons.StopJobRun(ctx, handle, jobID)
}

// runReport renders an audit row's outcome for tool reports (cron_action's run).
func runReport(run *store.CronRun) string {
	if run == nil {
		return "no record"
	}
	switch run.Status {
	case "fired":
		if run.TaskID != "" {
			return "fired (spawned run " + run.TaskID + ")"
		}
		return "fired"
	case "skipped", "skipped-running":
		if r := strings.TrimSpace(run.Reason); r != "" {
			return "skipped (" + r + ")"
		}
		return "skipped"
	default:
		if r := strings.TrimSpace(run.Reason); r != "" {
			return run.Status + ": " + r
		}
		return run.Status
	}
}

// ---- creation (the agent's cron tools) ---------------------------------

// dataRelPath normalizes a model-written file path into the canonical
// data-dir-RELATIVE form the job action configs store. The model thinks
// in container paths (its exec/edit_file world is the container, where
// the user's data dir is C:\data on windows and /data on linux), but the
// action's files are written host-side under the user's data dir — a
// container-absolute path rooted at the data dir names exactly that
// place, so both forms are accepted and the stored form is the relative
// one: the job's artifact shows the same path the model would use to
// read the file back from the container. Paths outside the data dir
// (the container's C:\Windows, the host's /etc) are refused — the same
// containment as userPath, which stays the fire-time backstop.
func dataRelPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", errors.New("path is required")
	}
	norm := p
	if runtime.GOOS == "windows" {
		norm = strings.ReplaceAll(norm, "/", `\`)
	} else {
		norm = strings.ReplaceAll(norm, "\\", "/")
	}
	var rel string
	if runtime.GOOS == "windows" {
		// C:\data\… (case-insensitive drive, backslash-normalized above).
		if len(norm) >= 9 && isASCIILetter(norm[0]) && norm[1] == ':' && norm[2] == '\\' &&
			strings.EqualFold(norm[3:7], "data") && norm[7] == '\\' {
			rel = norm[8:]
		}
	} else if strings.HasPrefix(norm, "/data/") {
		rel = norm[len("/data/"):]
	}
	if rel == "" {
		// Not data-rooted: it must be a plain relative path (the original
		// contract) — never another drive or a host-absolute path.
		if runtime.GOOS == "windows" {
			if len(norm) >= 2 && isASCIILetter(norm[0]) && norm[1] == ':' {
				return "", fmt.Errorf(`path %q is outside the user's data dir — use a path relative to it, or absolute inside the container under its data dir (C:\data\…)`, p)
			}
		} else if strings.HasPrefix(norm, "/") {
			return "", fmt.Errorf("path %q is outside the user's data dir — use a path relative to it, or absolute inside the container under its data dir (/data/…)", p)
		}
		rel = norm
	}
	clean := filepath.Clean(rel)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q is outside the user's data dir — use a path relative to it", p)
	}
	return clean, nil
}

// JobSpec is the agent-facing job definition (cron_define's
// flat arguments): schedule + action + optional hook.
// Empty fields on an update mean "keep" (replace-or-keep per field).
// The per-action fields are kind-agnostic: jobActionConfig interprets
// them for the kind (task_title/description for the task action and the
// command action's task output policy; notify_title/body for notify and
// the command's notify policy; log_path for log and the command's log
// policy; command/cwd/timeout_seconds/output_policy/task_signal for the
// command action only).
type JobSpec struct {
	Name            string `json:"name"`
	ScheduleKind    string `json:"schedule_kind"`
	ScheduleValue   string `json:"schedule_value"`
	ActionKind      string `json:"action_kind"`
	TaskTitle       string `json:"task_title"`
	TaskDescription string `json:"task_description"`
	NotifyTitle     string `json:"notify_title"`
	NotifyBody      string `json:"notify_body"`
	LogPath         string `json:"log_path"`
	// command action only:
	Command        string `json:"command"`         // the fixed command line (required)
	Cwd            string `json:"cwd"`             // container-absolute ("" = the data dir)
	TimeoutSeconds int    `json:"timeout_seconds"` // the command's budget (default 120, max 300)
	OutputPolicy   string `json:"output_policy"`   // "log" | "notify" | "task" (default "log")
	TaskSignal     string `json:"task_signal"`     // "nonempty" (default) | "always" | "exit:<n>" | "marker:<text>"
	OriginConv     string `json:"origin_conv"`
	HookSource     string `json:"hook_source"`
	// Persona (Section 10): the job's persona reference (id or name).
	// "" or "restricted" = the built-in restricted default (history
	// off, minimal facets) — never core. A named persona requires
	// PersonaConfirmed (draft + confirm before spawn). ActsOutward
	// marks a task that will contact others or use external channels:
	// such a job requires a named, confirmed persona.
	Persona          string `json:"persona"`
	PersonaConfirmed bool   `json:"persona_confirmed"`
	ActsOutward      bool   `json:"acts_outward"`
	// Overlay (Stage 3, Section 2): a job-scoped narrowing layer
	// on Persona, resolved as intersection at spawn and pinned
	// with the job. Nil = no overlay. An overlay on a named
	// persona needs the same pre-start confirmation as the
	// persona itself; it can never widen it.
	Overlay *store.OverlayDefinition `json:"overlay,omitempty"`
	// Interactive marks a task job spawned by interactive_exec (the pty
	// driver). Internal only: the agent-facing surface never sets it.
	// It raises the no-progress detector's repeat threshold for the
	// run (see npCfgFor) — a long pty session's repeated session
	// management is not a stuck loop.
	Interactive bool `json:"-"`
	// DependsOnJobs: the one-shot dependency SET (one-shot jobs only —
	// the validation lives in validateJobDependencies): the job waits
	// for ALL of these jobs to complete before it fires (the task-graph
	// join node). On an update: omitted = keep the current set; [] =
	// CLEAR the set (the clear path — no delete + recreate); non-empty
	// = replace the set.
	DependsOnJobs []string `json:"depends_on_jobs"`
	// DependsOnJobID is the deprecated single-edge alias: a single ID
	// = a one-element set. Kept so old calls never silently drop an
	// edge; prefer DependsOnJobs.
	DependsOnJobID string `json:"depends_on_job_id"`
}

func validateJobSchedule(kind, value string) error {
	switch kind {
	case "interval":
		_, err := store.CronPeriod("interval", value)
		return err
	case "at":
		_, err := store.CronAt(value)
		return err
	default:
		return fmt.Errorf("schedule_kind must be 'interval' or 'at' (got %q)", kind)
	}
}

// dedupeJobIDs drops duplicate dependency ids (keeping order; empties
// dropped) — a set is a set: duplicate edges change nothing but would
// clutter the reports.
func dedupeJobIDs(ids []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// validateJobDependencies checks a one-shot's dependency SET (create
// and update share it). The restriction (user-specified): dependencies
// are ONE-SHOT TO ONE-SHOT — a repeating job has no single completion
// to wait on, and a dependent one-shot waiting on a repeating job
// would have an undefined "the" instance. Every target must exist, be
// one-shot, and not be the job itself; and the graph must stay
// ACYCLIC: for each target, walk the EXISTING edge graph forward (a
// node's own depends_on_jobs set) and refuse if the walk reaches this
// job — a direct or transitive back edge. A cycle left unguarded is a
// permanent mutual wait (every member due + enabled + re-evaluated
// every tick, forever). DIAMONDS — two upstreams sharing a common
// upstream — are NOT cycles and are exactly what task graphs are for;
// the walk is a reachability check, so shared nodes just stop being
// re-expanded.
func (a *Agent) validateJobDependencies(us *store.UserStore, jobID, kind string, deps []string) error {
	if len(deps) == 0 {
		return nil
	}
	if kind != "at" {
		return errors.New("dependencies are for one-shot ('at') jobs only — a repeating job has no single completion to wait on")
	}
	seen := map[string]bool{}
	for _, target := range deps {
		if target == jobID {
			return fmt.Errorf("a job cannot depend on itself (job %s)", jobID)
		}
		t, err := us.GetCronJob(target)
		if err != nil {
			return fmt.Errorf("no such dependency job %q (create it first — the dependency set is set at create/update time)", target)
		}
		if t.ScheduleKind != "at" {
			return fmt.Errorf("job %q is not a one-shot job — dependencies are one-shot to one-shot", target)
		}
		queue := []string{target}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if cur == jobID {
				return fmt.Errorf("dependency cycle: job %q would (transitively) wait for itself — remove the back edge", jobID)
			}
			if seen[cur] {
				continue
			}
			seen[cur] = true
			step, err := us.GetCronJob(cur)
			if err != nil {
				continue // a missing row in the existing graph cannot loop back to us
			}
			for _, nx := range store.ParseDependsOnJobs(step.DependsOnJobs) {
				queue = append(queue, nx)
			}
		}
	}
	return nil
}

// jobActionConfig validates a spec's action fields and builds the
// action_config JSON (the shape runAction / fireCommand parse).
func jobActionConfig(spec JobSpec) (string, error) {
	var cfg map[string]string
	switch spec.ActionKind {
	case "task":
		if strings.TrimSpace(spec.TaskTitle) == "" || strings.TrimSpace(spec.TaskDescription) == "" {
			return "", errors.New("a task action needs task_title and task_description")
		}
		cfg = map[string]string{"title": spec.TaskTitle, "description": spec.TaskDescription}
		if spec.OriginConv != "" {
			cfg["origin_conv_id"] = spec.OriginConv
		}
		if spec.Interactive {
			cfg["interactive"] = "1"
		}
		// Persona (resolved by CreateJob/UpdateJob): restricted default,
		// or a named, confirmed persona. Absent on legacy configs =
		// restricted at spawn.
		if spec.Persona != "" {
			cfg["persona"] = spec.Persona
		}
		if overlay := store.MarshalOverlayDefinition(spec.Overlay); overlay != "" {
			cfg["overlay"] = overlay
		}
	case "notify":
		if strings.TrimSpace(spec.NotifyTitle) == "" || strings.TrimSpace(spec.NotifyBody) == "" {
			return "", errors.New("a notify action needs notify_title and notify_body")
		}
		cfg = map[string]string{"title": spec.NotifyTitle, "body": spec.NotifyBody}
	case "log":
		if strings.TrimSpace(spec.LogPath) == "" {
			return "", errors.New("a log action needs log_path")
		}
		rel, err := dataRelPath(spec.LogPath)
		if err != nil {
			return "", err
		}
		cfg = map[string]string{"path": rel}
	case "command":
		if strings.TrimSpace(spec.Command) == "" {
			return "", errors.New("a command action needs command")
		}
		policy := strings.TrimSpace(spec.OutputPolicy)
		if policy == "" {
			policy = "log"
		}
		switch policy {
		case "log", "notify", "task":
		default:
			return "", fmt.Errorf("output_policy must be 'log', 'notify', or 'task' (got %q)", policy)
		}
		if _, err := parseCommandSignal(spec.TaskSignal); err != nil {
			return "", err
		}
		if spec.TimeoutSeconds < 0 {
			return "", errors.New("timeout_seconds must be non-negative (0 = the 120 s default)")
		}
		if spec.TimeoutSeconds > commandTimeoutMaxSec {
			return "", fmt.Errorf("timeout_seconds is at most %d (the exec backend's cap)", commandTimeoutMaxSec)
		}
		if spec.Cwd != "" {
			if _, err := containerPath(spec.Cwd); err != nil {
				return "", err
			}
		}
		if policy == "task" && strings.TrimSpace(spec.TaskTitle) == "" {
			return "", errors.New("a command action with output_policy \"task\" needs task_title")
		}
		// FIXED AT CREATION: the command, its cwd, its budget, and the
		// output policy are the job's declared artifact (audited, shown
		// on the board) — never assembled at fire time.
		cfg = map[string]string{"command": spec.Command, "output_policy": policy}
		if spec.Cwd != "" {
			cfg["cwd"] = spec.Cwd
		}
		if spec.TimeoutSeconds > 0 {
			cfg["timeout"] = strconv.Itoa(spec.TimeoutSeconds)
		}
		switch policy {
		case "log":
			if spec.LogPath != "" {
				rel, err := dataRelPath(spec.LogPath)
				if err != nil {
					return "", err
				}
				cfg["log_path"] = rel
			}
		case "notify":
			if spec.NotifyTitle != "" {
				cfg["notify_title"] = spec.NotifyTitle
			}
			if spec.NotifyBody != "" {
				cfg["notify_body"] = spec.NotifyBody
			}
		case "task":
			cfg["task_title"] = spec.TaskTitle
			if spec.TaskDescription != "" {
				cfg["task_description"] = spec.TaskDescription
			}
			if spec.TaskSignal != "" {
				cfg["task_signal"] = spec.TaskSignal
			}
			if spec.Persona != "" {
				cfg["persona"] = spec.Persona
			}
			if overlay := store.MarshalOverlayDefinition(spec.Overlay); overlay != "" {
				cfg["overlay"] = overlay
			}
		}
		if spec.OriginConv != "" {
			cfg["origin_conv_id"] = spec.OriginConv
		}
	default:
		return "", fmt.Errorf("action_kind must be 'task', 'notify', 'log', or 'command' (got %q)", spec.ActionKind)
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// resolveJobPersona validates a job definition's persona under
// Section 10 and returns the resolved reference to store in the
// action config ("" for legacy notify/log/command-log jobs, which
// spawn no conversation). Rules: core is always refused; "" or
// "restricted" is the restricted default (no confirmation); a named
// persona requires PersonaConfirmed (draft + confirm before spawn);
// a task-spawning job flagged ActsOutward requires a named,
// confirmed persona. Internal/system jobs never pass through here
// (their configs carry no persona) — they spawn restricted.
func resolveJobPersona(us *store.UserStore, spec JobSpec) (string, error) {
	spawnsTask := spec.ActionKind == "task" ||
		(spec.ActionKind == "command" && strings.TrimSpace(spec.OutputPolicy) == "task")
	if spec.Overlay != nil {
		if err := spec.Overlay.Validate(); err != nil {
			return "", fmt.Errorf("overlay: %w", err)
		}
	}
	raw := strings.TrimSpace(spec.Persona)
	if raw == "" && spec.Overlay != nil {
		raw = strings.TrimSpace(spec.Overlay.BasePersonaID)
	}
	if raw == "" || strings.EqualFold(raw, store.RestrictedPersonaID) {
		if spawnsTask && spec.ActsOutward {
			return "", errors.New("a job that acts outward (contacts others, external channels) needs a named persona — draft one, confirm it with the user, and re-call with persona + persona_confirmed=true")
		}
		if spawnsTask {
			return store.RestrictedPersonaID, nil
		}
		return "", nil
	}
	if strings.EqualFold(raw, store.CorePersonaID) {
		return "", errors.New("a job may never run under core — use the restricted default or a named, confirmed persona")
	}
	snap, err := resolvePersonaByIDOrName(us, raw)
	if err != nil {
		return "", err
	}
	if snap.IsCore() {
		return "", errors.New("a job may never run under core — use the restricted default or a named, confirmed persona")
	}
	if !spec.PersonaConfirmed {
		return "", fmt.Errorf("persona %q is drafted but not confirmed — confirm it with the user, then re-call with persona_confirmed=true; the job was NOT armed", snap.Name)
	}
	if !spawnsTask {
		return "", nil
	}
	return snap.PersonaID, nil
}

// CreateJob validates + arms a USER-owned job (cron_define's create). The next
// fire: an interval job is due NOW (a created check runs promptly on
// the next tick); an at job is due at its target (a past/now target
// fires on the next tick — the fire-once catch-up).
//
// The dry-run gate (before the row exists, so an armed job can never
// first-tick with a broken hook): a hook that fails to COMPILE is
// refused (it will never run); a hook that compiles and evaluates
// (fire or skip) arms cleanly; a hook that errors at RUNTIME arms with
// a warning in the report (that class can self-heal, and the first
// tick's audit row shows it).
func (a *Agent) CreateJob(ctx context.Context, handle string, spec JobSpec) (jobID, report string, err error) {
	if a.crons == nil {
		return "", "", errors.New("the cron engine is not running")
	}
	if strings.TrimSpace(spec.Name) == "" {
		return "", "", errors.New("name is required")
	}
	if err := validateJobSchedule(spec.ScheduleKind, spec.ScheduleValue); err != nil {
		return "", "", err
	}
	us, err := a.userStore(handle)
	if err != nil {
		return "", "", err
	}
	// Persona gate before the row exists: a core or unconfirmed job is
	// never armed (Section 10).
	if resolved, perr := resolveJobPersona(us, spec); perr != nil {
		return "", "", perr
	} else {
		spec.Persona = resolved
	}
	cfg, err := jobActionConfig(spec)
	if err != nil {
		return "", "", err
	}
	id := store.NewID()
	deps := dedupeJobIDs(spec.DependsOnJobs)
	if len(deps) == 0 && spec.DependsOnJobID != "" {
		deps = []string{spec.DependsOnJobID} // the deprecated single-edge alias
	}
	if err := a.validateJobDependencies(us, id, spec.ScheduleKind, deps); err != nil {
		return "", "", err
	}
	var depsJSON string
	if len(deps) > 0 {
		if b, merr := json.Marshal(deps); merr == nil {
			depsJSON = string(b)
		}
	}
	now := time.Now().Unix()
	nextDue := now
	if spec.ScheduleKind == "at" {
		nextDue, err = store.CronAt(spec.ScheduleValue)
		if err != nil {
			return "", "", err
		}
	}
	job := store.CronJob{
		ID: id, Name: spec.Name, Owner: "user", Enabled: true,
		ScheduleKind: spec.ScheduleKind, ScheduleValue: spec.ScheduleValue,
		HookSource: spec.HookSource, ActionKind: spec.ActionKind, ActionConfig: cfg,
		DependsOnJobs: depsJSON,
		NextDueAt:     nextDue,
	}
	warn := ""
	if strings.TrimSpace(spec.HookSource) != "" {
		res, herr := a.crons.EvalCronJob(handle, &job)
		var hf *hookFailure
		switch {
		case herr != nil && errors.As(herr, &hf) && hf.IsCompile():
			return "", "", fmt.Errorf("hook does not compile (%v) — fix it and retry; the job was NOT armed", hf)
		case herr != nil:
			warn = "the hook armed WITH A WARNING: it errored at runtime during the dry-run, so it may still fail on the first tick — " + herr.Error()
		case !res.Fire:
			warn = fmt.Sprintf("note: the hook's dry-run returned skip (%s) — the first tick will be skipped until its condition is met", hookSkipReason(res))
		}
	}
	if err := us.UpsertCronJob(job); err != nil {
		return "", "", err
	}
	a.jobChanged(handle, job.ID)
	report = fmt.Sprintf("created job %q (id %s): %s %s, action %s — next run due in %s",
		job.Name, job.ID, job.ScheduleKind, job.ScheduleValue, job.ActionKind, humanDueDelta(now, nextDue))
	if spec.Persona != "" {
		report += fmt.Sprintf(" — persona %s", spec.Persona)
	}
	if n := len(store.ParseDependsOnJobs(job.DependsOnJobs)); n > 0 {
		report += fmt.Sprintf(" — waits for job %s to complete first (its due tick is not consumed while waiting)",
			strings.Join(store.ParseDependsOnJobs(job.DependsOnJobs), ", "))
	}
	if warn != "" {
		report += "; " + warn
	}
	return job.ID, report, nil
}

// hookSkipReason renders a dry-run skip's reason (empty reason -> a
// generic phrasing; the hook should always give one — the reason is the
// user-facing "why did it not fire" text).
func hookSkipReason(res *hookResult) string {
	if r := strings.TrimSpace(res.Reason); r != "" {
		return r
	}
	return "the hook returned fire=false without a reason"
}

// UpdateJob applies a partial definition change to a USER-owned job (cron_define's
// update): each non-empty spec field replaces the current value
// (replace-or-keep per field — the live-config pattern); a schedule
// change re-arms the clock (interval -> due now; at -> due at the new
// target); a hook change (or any update of a hooked job) re-runs the
// dry-run gate. Built-ins refuse (their definition is code-owned).
func (a *Agent) UpdateJob(ctx context.Context, handle, jobID string, spec JobSpec) (report string, err error) {
	if a.crons == nil {
		return "", errors.New("the cron engine is not running")
	}
	us, err := a.userStore(handle)
	if err != nil {
		return "", err
	}
	j, err := us.GetCronJob(jobID)
	if err != nil {
		return "", err
	}
	if j.Owner != "user" {
		return "", fmt.Errorf("job %s is a built-in: its definition is code-owned — pause it instead", jobID)
	}
	name := j.Name
	if strings.TrimSpace(spec.Name) != "" {
		name = spec.Name
	}
	kind := j.ScheduleKind
	if spec.ScheduleKind != "" {
		kind = spec.ScheduleKind
	}
	value := j.ScheduleValue
	if spec.ScheduleValue != "" {
		value = spec.ScheduleValue
	}
	hook := j.HookSource
	if spec.HookSource != "" {
		hook = spec.HookSource
	}
	actKind := j.ActionKind
	if spec.ActionKind != "" {
		actKind = spec.ActionKind
	}
	// Rebuild the target kind's config from the spec, falling back to
	// the existing config's values (a partial update keeps what it
	// doesn't name).
	var oldCfg map[string]string
	if j.ActionConfig != "" {
		_ = json.Unmarshal([]byte(j.ActionConfig), &oldCfg)
	}
	// Persona (replace-or-keep like every other field): an explicit
	// persona (or an acts_outward claim) goes through the same gate
	// as create — core refused, named requires confirmation. An
	// update that does not name a persona keeps the stored one
	// ("" on legacy jobs = restricted at spawn).
	persona := oldCfg["persona"]
	if spec.Persona != "" || spec.ActsOutward || spec.Overlay != nil {
		effective := spec
		effective.ActionKind = actKind
		if effective.OutputPolicy == "" {
			effective.OutputPolicy = oldCfg["output_policy"]
		}
		if effective.Persona == "" {
			// Keep the stored persona as the overlay's base
			// reference when the update only changes the overlay.
			effective.Persona = persona
		}
		resolved, perr := resolveJobPersona(us, effective)
		if perr != nil {
			return "", perr
		}
		persona = resolved
	}
	var newCfg map[string]string
	switch actKind {
	case "task":
		title := spec.TaskTitle
		if title == "" {
			title = oldCfg["title"]
		}
		desc := spec.TaskDescription
		if desc == "" {
			desc = oldCfg["description"]
		}
		origin := spec.OriginConv
		if origin == "" {
			origin = oldCfg["origin_conv_id"]
		}
		if strings.TrimSpace(title) == "" || strings.TrimSpace(desc) == "" {
			return "", errors.New("a task action needs a title and a description")
		}
		newCfg = map[string]string{"title": title, "description": desc}
		if origin != "" {
			newCfg["origin_conv_id"] = origin
		}
		if persona != "" {
			newCfg["persona"] = persona
		}
		// Overlay: replace when the update names one, else keep the
		// stored one (replace-or-keep, like the persona).
		if overlay := store.MarshalOverlayDefinition(spec.Overlay); overlay != "" {
			newCfg["overlay"] = overlay
		} else if oldCfg["overlay"] != "" {
			newCfg["overlay"] = oldCfg["overlay"]
		}
	case "notify":
		title := spec.NotifyTitle
		if title == "" {
			title = oldCfg["title"]
		}
		body := spec.NotifyBody
		if body == "" {
			body = oldCfg["body"]
		}
		if strings.TrimSpace(title) == "" || strings.TrimSpace(body) == "" {
			return "", errors.New("a notify action needs a title and a body")
		}
		newCfg = map[string]string{"title": title, "body": body}
	case "log":
		path := spec.LogPath
		if path == "" {
			path = oldCfg["path"]
		}
		if strings.TrimSpace(path) == "" {
			return "", errors.New("a log action needs a path")
		}
		rel, err := dataRelPath(path)
		if err != nil {
			return "", err
		}
		newCfg = map[string]string{"path": rel}
	case "command":
		command := spec.Command
		if command == "" {
			command = oldCfg["command"]
		}
		if strings.TrimSpace(command) == "" {
			return "", errors.New("a command action needs a command")
		}
		cwd := spec.Cwd
		if cwd == "" {
			cwd = oldCfg["cwd"]
		}
		if cwd != "" {
			if _, err := containerPath(cwd); err != nil {
				return "", err
			}
		}
		timeout := oldCfg["timeout"]
		if spec.TimeoutSeconds > 0 {
			timeout = strconv.Itoa(spec.TimeoutSeconds)
		}
		if timeout != "" {
			n, err := strconv.Atoi(timeout)
			if err != nil || n <= 0 || n > commandTimeoutMaxSec {
				return "", fmt.Errorf("the command's timeout must be between 1 and %d seconds (got %q)", commandTimeoutMaxSec, timeout)
			}
		}
		policy := oldCfg["output_policy"]
		if spec.OutputPolicy != "" {
			policy = spec.OutputPolicy
		}
		if policy == "" {
			policy = "log"
		}
		switch policy {
		case "log", "notify", "task":
		default:
			return "", fmt.Errorf("output_policy must be 'log', 'notify', or 'task' (got %q)", policy)
		}
		signal := oldCfg["task_signal"]
		if spec.TaskSignal != "" {
			signal = spec.TaskSignal
		}
		if _, err := parseCommandSignal(signal); err != nil {
			return "", err
		}
		logPath := spec.LogPath
		if logPath == "" {
			logPath = oldCfg["log_path"]
		}
		if logPath != "" {
			rel, err := dataRelPath(logPath)
			if err != nil {
				return "", err
			}
			logPath = rel
		}
		notifyTitle := spec.NotifyTitle
		if notifyTitle == "" {
			notifyTitle = oldCfg["notify_title"]
		}
		notifyBody := spec.NotifyBody
		if notifyBody == "" {
			notifyBody = oldCfg["notify_body"]
		}
		taskTitle := spec.TaskTitle
		if taskTitle == "" {
			taskTitle = oldCfg["task_title"]
		}
		taskDesc := spec.TaskDescription
		if taskDesc == "" {
			taskDesc = oldCfg["task_description"]
		}
		origin := spec.OriginConv
		if origin == "" {
			origin = oldCfg["origin_conv_id"]
		}
		if policy == "task" && strings.TrimSpace(taskTitle) == "" {
			return "", errors.New("a command action with output_policy \"task\" needs a task_title")
		}
		newCfg = map[string]string{"command": command, "output_policy": policy}
		if cwd != "" {
			newCfg["cwd"] = cwd
		}
		if timeout != "" {
			newCfg["timeout"] = timeout
		}
		if logPath != "" {
			newCfg["log_path"] = logPath
		}
		if notifyTitle != "" {
			newCfg["notify_title"] = notifyTitle
		}
		if notifyBody != "" {
			newCfg["notify_body"] = notifyBody
		}
		if taskTitle != "" {
			newCfg["task_title"] = taskTitle
		}
		if taskDesc != "" {
			newCfg["task_description"] = taskDesc
		}
		if signal != "" {
			newCfg["task_signal"] = signal
		}
		if policy == "task" && persona != "" {
			newCfg["persona"] = persona
		}
		if origin != "" {
			newCfg["origin_conv_id"] = origin
		}
	default:
		return "", fmt.Errorf("action_kind must be 'task', 'notify', 'log', or 'command' (got %q)", actKind)
	}
	cfgBytes, err := json.Marshal(newCfg)
	if err != nil {
		return "", err
	}
	if err := validateJobSchedule(kind, value); err != nil {
		return "", err
	}
	// The dependency SET (one-shot to one-shot, the create-time
	// invariant): the spec's set REPLACES the current one (omitted =
	// keep; an explicit [] CLEARS it — the clear path, no delete +
	// recreate). An interval job may not CARRY a dependency either —
	// flipping an existing one-shot (which had one) to interval is
	// refused rather than silently keeping a dead edge (the engine
	// gates only one-shots).
	var deps []string
	replacedDeps := false
	if spec.DependsOnJobs != nil {
		deps = dedupeJobIDs(spec.DependsOnJobs)
		replacedDeps = true
	} else if spec.DependsOnJobID != "" {
		deps = []string{spec.DependsOnJobID} // the deprecated single-edge alias
		replacedDeps = true
	} else {
		deps = store.ParseDependsOnJobs(j.DependsOnJobs)
	}
	if len(deps) > 0 && kind != "at" {
		return "", fmt.Errorf("an interval job cannot carry a dependency (job %q would wait for %s) — dependencies are one-shot to one-shot: update it back to schedule_kind 'at', or clear the set (depends_on_jobs []) / delete and recreate it without one",
			j.ID, strings.Join(deps, ", "))
	}
	if replacedDeps {
		if err := a.validateJobDependencies(us, j.ID, kind, deps); err != nil {
			return "", err
		}
		depsJSON := "[]"
		if len(deps) > 0 {
			if b, merr := json.Marshal(deps); merr == nil {
				depsJSON = string(b)
			}
		}
		if depsJSON != j.DependsOnJobs {
			if err := us.SetCronJobDependsOns(j.ID, depsJSON); err != nil {
				return "", err
			}
		}
	}
	// The dry-run gate: a hook that won't compile must not be saved
	// (the job would error every tick).
	warn := ""
	if strings.TrimSpace(hook) != "" {
		candidate := *j
		candidate.ScheduleKind, candidate.ScheduleValue, candidate.HookSource = kind, value, hook
		_, herr := a.crons.EvalCronJob(handle, &candidate)
		var hf *hookFailure
		switch {
		case herr != nil && errors.As(herr, &hf) && hf.IsCompile():
			return "", fmt.Errorf("hook does not compile (%v) — fix it and retry; the job was NOT updated", hf)
		case herr != nil:
			warn = "the hook updated WITH A WARNING: it errored at runtime during the dry-run, so it may still fail on the next tick — " + herr.Error()
		}
	}
	if err := us.UpdateCronJobDefinition(jobID, name, kind, value, hook, actKind, string(cfgBytes)); err != nil {
		return "", err
	}
	scheduleChanged := kind != j.ScheduleKind || value != j.ScheduleValue
	if scheduleChanged {
		now := time.Now().Unix()
		nextDue := now
		if kind == "at" {
			nextDue, _ = store.CronAt(value) // validated above
		}
		if err := us.SetCronJobNextDue(jobID, nextDue); err != nil {
			return "", err
		}
	}
	a.jobChanged(handle, jobID)
	report = fmt.Sprintf("updated job %q (id %s): %s %s, action %s", name, jobID, kind, value, actKind)
	if scheduleChanged {
		report += " — the clock re-armed"
	}
	if replacedDeps {
		if len(deps) == 0 {
			report += " — the dependency set is cleared (the job no longer waits)"
		} else {
			report += fmt.Sprintf(" — waits for job %s to complete first", strings.Join(deps, ", "))
		}
	}
	if warn != "" {
		report += "; " + warn
	}
	return report, nil
}

// humanDueDelta renders a next-due delta for reports ("now", "in 30m").
func humanDueDelta(now, nextDue int64) string {
	d := time.Duration(nextDue-now) * time.Second
	if d <= time.Second {
		return "now (the next tick)"
	}
	return "in " + d.Round(time.Second).String()
}
