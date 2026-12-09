// The agent-facing cron tools (JOBS — the agent side of the jobs system). Nine granular tools, one verb each, flat simple
// parameters (the design tenets: remember/forget, the workspace tools,
// exec). The user's board is a SUBSET of this surface (monitor + kill
// only) — creation and edits go through these tools, in chat.
//
// The hook's return contract (the call's signature) stays inline below;
// the authoring knowledge (state keys, the read-only bevin functions,
// the context binding, the bounds, the language's Python-gaps) is the
// "cron-hooks" harness skill — the first shipped harness-builtin skill
// (internal/skills/builtin/cron-hooks.json), discovered via skill_search,
// loaded via skill_load. The dry-run gate is the safety net either way:
// a hook that won't compile is refused, never armed.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// ── rendering (the tool results the model reads) ──────────────────────

// jobLine renders one slim job row (cron_list): identity, schedule,
// action, state, the last run's outcome, the next due, and — while a
// task-action job's run is in flight — the RUNNING pill (the board's
// live state).
func jobLine(v *JobView) string {
	sched := v.ScheduleKind + " " + v.ScheduleValue
	if v.ScheduleKind == "at" {
		if t, err := store.CronAt(v.ScheduleValue); err == nil {
			sched = "once · " + time.Unix(t, 0).UTC().Format("Mon 15:04 MST")
		}
	}
	line := v.ID + " · " + v.Name + " — " + sched + ", action " + v.ActionKind
	if v.Owner == "system" {
		line += " (built-in)"
	}
	if strings.TrimSpace(v.HookSource) != "" {
		line += " [hook]"
	}
	if deps := store.ParseDependsOnJobs(v.DependsOnJobs); len(deps) > 0 {
		line += " [waits for " + strings.Join(deps, ", ") + "]"
	}
	switch {
	case !v.Enabled:
		line += " — PAUSED"
	default:
		line += " — next " + relClock(v.NextDueAt)
	}
	if v.LastStatus != "" {
		seg := " — last: " + v.LastStatus
		if v.LastRunAt != nil {
			seg += " " + relAgo(*v.LastRunAt)
		}
		if r := strings.TrimSpace(v.LastReason); r != "" {
			seg += " (" + r + ")"
		}
		line += seg
	}
	if v.CommandRunning {
		line += " — RUNNING (command)"
	} else if v.TaskState != "" && !isTerminalTaskState(v.TaskState) {
		line += " — RUNNING (task " + v.TaskID + ")"
	}
	return line
}

func jobDetailLines(v *JobView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s)\n", v.Name, v.ID)
	state := "active"
	if !v.Enabled {
		state = "paused"
	}
	fmt.Fprintf(&b, "owner: %s  state: %s  schedule: %s %s  action: %s\n",
		v.Owner, state, v.ScheduleKind, v.ScheduleValue, v.ActionKind)
	if deps := store.ParseDependsOnJobs(v.DependsOnJobs); len(deps) > 0 {
		b.WriteString("dependencies: " + strings.Join(deps, ", "))
		if v.DepStateText != "" {
			b.WriteString(" — " + v.DepStateText)
		}
		b.WriteString("\n")
	}
	if cfg := actionConfigLines(v.ActionConfig); cfg != "" {
		b.WriteString(cfg)
	}
	if strings.TrimSpace(v.HookSource) != "" {
		b.WriteString("hook (Starlark, read-only):\n```\n" + v.HookSource + "\n```\n")
	}
	if v.CommandRunning {
		b.WriteString("run in flight: command (stop it with cron_stop_run)\n")
	} else if v.TaskState != "" && !isTerminalTaskState(v.TaskState) {
		fmt.Fprintf(&b, "run in flight: task %s (%s)\n", v.TaskID, v.TaskState)
	}
	return b.String()
}

// actionConfigLines renders a job's action config (title/description,
// title/body, or path — and the command action's fixed definition) as
// flat lines.
func actionConfigLines(actionConfig string) string {
	var cfg map[string]string
	if err := json.Unmarshal([]byte(actionConfig), &cfg); err != nil {
		// A non-string value fails the string-map unmarshal and would drop
		// the config's whole line set: the built-ins bind hook context with
		// literals (the doc curation job's "mem_start": 0). Stringify from
		// the any map instead.
		var anyCfg map[string]any
		if err := json.Unmarshal([]byte(actionConfig), &anyCfg); err != nil {
			return ""
		}
		cfg = make(map[string]string, len(anyCfg))
		for k, v := range anyCfg {
			switch s := v.(type) {
			case string:
				cfg[k] = s
			case nil:
			default:
				cfg[k] = fmt.Sprint(s)
			}
		}
	}
	if len(cfg) == 0 {
		return ""
	}
	var b strings.Builder
	if c := cfg["command"]; c != "" {
		b.WriteString("command: " + c + "\n")
	}
	if c := cfg["cwd"]; c != "" {
		b.WriteString("cwd: " + c + "\n")
	}
	if t := cfg["timeout"]; t != "" {
		b.WriteString("timeout: " + t + "s\n")
	}
	if p := cfg["output_policy"]; p != "" {
		b.WriteString("output policy: " + p + "\n")
	}
	if s := cfg["task_signal"]; s != "" {
		b.WriteString("task signal: " + s + "\n")
	}
	if t := cfg["title"]; t != "" {
		b.WriteString("title: " + t + "\n")
	}
	if d := cfg["description"]; d != "" {
		b.WriteString("description: " + d + "\n")
	}
	if d := cfg["task_title"]; d != "" {
		b.WriteString("task title: " + d + "\n")
	}
	if d := cfg["task_description"]; d != "" {
		b.WriteString("task description: " + d + "\n")
	}
	if d := cfg["notify_title"]; d != "" {
		b.WriteString("notify title: " + d + "\n")
	}
	if d := cfg["body"]; d != "" {
		b.WriteString("body: " + d + "\n")
	}
	if d := cfg["notify_body"]; d != "" {
		b.WriteString("notify body: " + d + "\n")
	}
	if p := cfg["path"]; p != "" {
		b.WriteString("path: " + p + "\n")
	}
	if p := cfg["log_path"]; p != "" {
		b.WriteString("log path: " + p + "\n")
	}
	if o := cfg["origin_conv_id"]; o != "" {
		b.WriteString("origin conversation: " + o + "\n")
	}
	return b.String()
}

// relAgo renders "12m ago" from a unix-seconds timestamp.
func relAgo(unix int64) string {
	d := time.Since(time.Unix(unix, 0))
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// relClock renders "in 3m" for a future unix-seconds instant ("now" when
// due or past).
func relClock(unix int64) string {
	d := time.Until(time.Unix(unix, 0))
	if d < time.Second {
		return "now"
	}
	switch {
	case d < time.Minute:
		return "in " + fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return "in " + fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return "in " + fmt.Sprintf("%dh", int(d.Hours()))
	}
}

// ── argument shapes (flat, one field per parameter) ───────────────────

type cronCreateArgs struct {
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
	Command        string `json:"command"`
	Cwd            string `json:"cwd"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	OutputPolicy   string `json:"output_policy"`
	TaskSignal     string `json:"task_signal"`
	// depends_on_jobs: the one-shot dependency SET (a job may wait on
	// several upstream jobs); depends_on_job_id is the deprecated
	// single-edge alias (kept so a v22-era call never drops an edge).
	DependsOnJobs  []string `json:"depends_on_jobs"`
	DependsOnJobID string   `json:"depends_on_job_id"`
	HookSource     string   `json:"hook_source"`
}

type cronUpdateArgs struct {
	JobID           string `json:"job_id"`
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
	Command        string `json:"command"`
	Cwd            string `json:"cwd"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	OutputPolicy   string `json:"output_policy"`
	TaskSignal     string `json:"task_signal"`
	// The update's dependency set: nil (omitted) = keep, non-nil =
	// REPLACE (possibly empty = the CLEAR path); depends_on_job_id is
	// the deprecated single-edge alias.
	DependsOnJobs  []string `json:"depends_on_jobs"`
	DependsOnJobID string   `json:"depends_on_job_id"`
	HookSource     string   `json:"hook_source"`
}

type cronJobIDArgs struct {
	JobID string `json:"job_id"`
}

func jobSpecFromCreate(ca cronCreateArgs) JobSpec {
	return JobSpec{
		Name: ca.Name, ScheduleKind: ca.ScheduleKind, ScheduleValue: ca.ScheduleValue,
		ActionKind: ca.ActionKind, TaskTitle: ca.TaskTitle, TaskDescription: ca.TaskDescription,
		NotifyTitle: ca.NotifyTitle, NotifyBody: ca.NotifyBody, LogPath: ca.LogPath,
		Command: ca.Command, Cwd: ca.Cwd, TimeoutSeconds: ca.TimeoutSeconds,
		OutputPolicy: ca.OutputPolicy, TaskSignal: ca.TaskSignal,
		DependsOnJobs:  ca.DependsOnJobs,
		DependsOnJobID: ca.DependsOnJobID,
		HookSource:     ca.HookSource,
	}
}

// ── the nine tools ────────────────────────────────────────────────────

const cronHookContract = `
hook_source is OPTIONAL (empty = always fire): a Starlark trigger script.
Define main(state) and return {'fire': bool, 'reason': str, 'context': dict}
(context omitted when the action needs nothing). reason is USER-VISIBLE:
when fire is false, say why in one human-readable line. The context is
handed to the action ({{context.path}} in the task/notify text) and to the
next tick's state.last_context — keep it small. A hook that will not
COMPILE is refused (the job is NOT armed); one that compiles but errors
at runtime arms with a warning. The full authoring contract — the state
keys, the read-only bevin functions, the bounds, the language's
Python-gaps — is the "cron-hooks" harness skill: skill_search "cron
hooks", then skill_load it, before writing the script.`

func registerCronTools(r *ToolRegistry, a *Agent) error {
	tools := []Tool{
		{
			Name:        "cron_list",
			Description: "List all jobs (the user's scheduled work) with their live state: schedule, action, paused/active, last run outcome, next due, and a RUNNING pill while a task job's run is in flight.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
			Execute: a.execCronList,
		},
		{
			Name:        "cron_show",
			Description: "Show one job in full: its definition (schedule, action, hook source) and its recent run history (status, reason, run link).",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"job_id": map[string]any{"type": "string", "description": "the job's id (from cron_list)"},
				},
				"required": []string{"job_id"},
			},
			Execute: a.execCronShow,
		},
		{
			Name: "cron_create",
			Description: "Create and arm a new job (scheduled work). A job = schedule + optional trigger hook + action.\n" +
				"schedule_kind: 'interval' (repeats) or 'at' (one-shot, fires once and disables itself).\n" +
				"schedule_value: for interval, a Go duration ('5m', '1h') or a day count ('2d'); for at, an RFC3339 time ('2026-11-29T15:00:00Z') or unix seconds.\n" +
				"action_kind: 'task' (run agent work — its result posts back to the conversation you create it from; needs task_title + task_description), 'notify' (push a notification; needs notify_title + notify_body), 'log' (append one line to a file; needs log_path), or 'command' (run a FIXED command in the user's environment — free and deterministic, no model turn; needs command; the command, cwd, and timeout are locked in at creation and never assembled from hook output — the hook may only gate the fire. output_policy: 'log' (default — append the captured output to log_path), 'notify' (web-push the output — notify_title/notify_body may use {{output}}), or 'task' (spawns a model task ONLY when the check signals something's here — needs task_title; task_signal: 'nonempty' (default: non-empty output), 'always', 'exit:<n>', or 'marker:<text>'; the captured output rides the task's prompt via {{output}} in task_description). Optional: cwd (container-absolute), timeout_seconds (default 120, max 300).\n" +
				"Pass ONLY the fields the action kind needs.\n" +
				"depends_on_jobs: ONE-SHOT JOBS ONLY (schedule_kind 'at'): the SET of one-shot jobs this job waits for to COMPLETE before it fires — a job may wait on SEVERAL upstream jobs (the task-graph JOIN node: create the upstream jobs first, point the downstream ones at one or more of them). 'Complete' means the other job's run succeeded: a task action's task settled 'done', or a notify/log/command run settled (a command's, when its process exits). The job fires when EVERY dependency completes; if ANY of them ends WITHOUT a successful action — its hook declined the fire, its run errored, its task settled blocked/canceled, or it was deleted/disabled before firing — this job is TERMINALLY SKIPPED (one audit row naming the failed dependency, then disabled; the edge ends, it never fires). While waiting, this job's due tick is NOT consumed — it re-checks every second and fires on the first tick after the last dependency completes, whether that is before or after its own fire time. Every target must already exist and be one-shot, and the graph must not loop back to this job (cycles and self-dependencies are refused; DIAMONDS — two upstreams sharing a common upstream — are fine). cron_run on a waiting job overrides the wait (an explicit 'run it now').\n" +
				cronHookContract,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name":             map[string]any{"type": "string", "description": "short job name (shown on the board)"},
					"schedule_kind":    map[string]any{"type": "string", "enum": []string{"interval", "at"}},
					"schedule_value":   map[string]any{"type": "string", "description": "Go duration / 'Nd' for interval; RFC3339 or unix seconds for at"},
					"action_kind":      map[string]any{"type": "string", "enum": []string{"task", "notify", "log", "command"}},
					"task_title":       map[string]any{"type": "string", "description": "task action: the run's title; command action (output_policy 'task'): the conditional task's title"},
					"task_description": map[string]any{"type": "string", "description": "task action: the mission the run works (the hook's context is injected); command action (output_policy 'task'): may use {{output}} (the captured command output) and {{context.path}}"},
					"notify_title":     map[string]any{"type": "string", "description": "notify action: the notification title; command action (output_policy 'notify'): the push title (default: the job name)"},
					"notify_body":      map[string]any{"type": "string", "description": "notify action: the notification body; command action (output_policy 'notify'): may use {{output}} (default: the output itself)"},
					"log_path":         map[string]any{"type": "string", "description": "a file INSIDE the user's data dir — relative to it, or absolute inside the container under its data dir (C:\\data\\… on windows, /data/… on linux — the container sees the file at that same path). log action: the file to append to; command action (output_policy 'log'): the file the captured output is appended to (default: cron/<job-id>.command.log)"},
					"command":          map[string]any{"type": "string", "description": "command action: the command line (the environment's shell interprets it) — fixed at creation"},
					"cwd":              map[string]any{"type": "string", "description": "command action: working directory inside the environment (absolute path; default: the mapped data dir)"},
					"timeout_seconds":  map[string]any{"type": "integer", "description": fmt.Sprintf("command action: max run time in seconds (default %d, max %d)", commandTimeoutDefaultSec, commandTimeoutMaxSec)},
					"output_policy":    map[string]any{"type": "string", "enum": []string{"log", "notify", "task"}, "description": "command action: what the captured output is for (default 'log')"},
					"task_signal":      map[string]any{"type": "string", "description": "command action (output_policy 'task'): when to spawn the model task — 'nonempty' (default), 'always', 'exit:<n>', or 'marker:<text>'"},
					"hook_source":      map[string]any{"type": "string", "description": "optional Starlark trigger hook — see the tool description; the \"cron-hooks\" harness skill carries the full authoring contract"},
					"depends_on_jobs":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "ONE-SHOT ('at') JOBS ONLY: the ids of the one-shot jobs this job waits for to complete before firing (the task-graph join node — a job may list several; see the tool description)"},
				},
				"required": []string{"name", "schedule_kind", "schedule_value", "action_kind"},
			},
			Execute: a.execCronCreate,
		},
		{
			Name:        "cron_update",
			Description: "Update a user-owned job's definition: REPLACE-OR-KEEP per field — pass job_id plus only the fields to change (a field you omit is kept). A schedule change re-arms the clock; a hook change (or any update of a hooked job) re-runs the same dry-run gate as cron_create. The command action's fields (command, cwd, timeout_seconds, output_policy, task_signal) work the same way. depends_on_jobs (one-shot jobs only) REPLACES the job's dependency set when passed: a list of one-shot job ids to wait on, or [] to CLEAR it (the job stops waiting — no delete + recreate). Same one-shot-to-one-shot, no-cycle rules as cron_create; an interval job cannot carry a dependency — clear the set (or update the job back to schedule_kind 'at') before flipping it. Built-in jobs refuse edits — pause them instead.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"job_id":           map[string]any{"type": "string"},
					"name":             map[string]any{"type": "string"},
					"schedule_kind":    map[string]any{"type": "string", "enum": []string{"interval", "at"}},
					"schedule_value":   map[string]any{"type": "string"},
					"action_kind":      map[string]any{"type": "string", "enum": []string{"task", "notify", "log", "command"}},
					"task_title":       map[string]any{"type": "string"},
					"task_description": map[string]any{"type": "string"},
					"notify_title":     map[string]any{"type": "string"},
					"notify_body":      map[string]any{"type": "string"},
					"log_path":         map[string]any{"type": "string"},
					"command":          map[string]any{"type": "string"},
					"cwd":              map[string]any{"type": "string"},
					"timeout_seconds":  map[string]any{"type": "integer"},
					"output_policy":    map[string]any{"type": "string", "enum": []string{"log", "notify", "task"}},
					"task_signal":      map[string]any{"type": "string"},
					"hook_source":      map[string]any{"type": "string"},
					"depends_on_jobs":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "the new dependency set (one-shot jobs only) — REPLACES the current set; [] clears it"},
				},
				"required": []string{"job_id"},
			},
			Execute: a.execCronUpdate,
		},
		{
			Name:        "cron_pause",
			Description: "Pause a job (it stops firing; the pause survives restarts; its in-flight run, if any, keeps going until it settles). Built-ins can be paused (their definition is code-owned, their state is not).",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{"job_id": map[string]any{"type": "string"}},
				"required":   []string{"job_id"},
			},
			Execute: a.execCronPause,
		},
		{
			Name:        "cron_resume",
			Description: "Resume a paused job. It fires on the next due tick (a job due while paused fires once — the fire-once catch-up).",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{"job_id": map[string]any{"type": "string"}},
				"required":   []string{"job_id"},
			},
			Execute: a.execCronResume,
		},
		{
			Name:        "cron_run",
			Description: "Run a job NOW: one forced evaluation under the tick lock (the same skip-while-running rule applies — a run already in flight is skipped). A one-shot ('at') job is consumed by the run and disables itself. The report says what happened (fired / skipped with the hook's reason / error).",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{"job_id": map[string]any{"type": "string"}},
				"required":   []string{"job_id"},
			},
			Execute: a.execCronRun,
		},
		{
			Name:        "cron_delete",
			Description: "Delete a user-owned job and its run history. Built-in jobs cannot be deleted (boot would recreate them) — pause them instead.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{"job_id": map[string]any{"type": "string"}},
				"required":   []string{"job_id"},
			},
			Execute: a.execCronDelete,
		},
		{
			Name:        "cron_stop_run",
			Description: "Stop the job's currently in-flight run (cancels the underlying task; it settles as canceled and its transcript stays the audit trail). The schedule is untouched — the job fires again on its next due tick.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{"job_id": map[string]any{"type": "string"}},
				"required":   []string{"job_id"},
			},
			Execute: a.execCronStopRun,
		},
	}
	for _, t := range tools {
		if err := r.Register(t); err != nil {
			return err
		}
	}
	return nil
}

// ── executors ─────────────────────────────────────────────────────────

func (a *Agent) execCronList(ctx context.Context, handle string, _ json.RawMessage) (string, error) {
	views, err := a.JobViews(ctx, handle)
	if err != nil {
		return fmt.Sprintf("no job list: %v", err), nil
	}
	if len(views) == 0 {
		return "no jobs", nil
	}
	lines := make([]string, len(views))
	for i := range views {
		lines[i] = jobLine(&views[i])
	}
	return strings.Join(lines, "\n"), nil
}

func (a *Agent) execCronShow(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ta cronJobIDArgs
	if err := json.Unmarshal(args, &ta); err != nil {
		return `cron_show needs {"job_id": "..."}.`, nil
	}
	view, runs, err := a.JobDetail(ctx, handle, ta.JobID)
	if err != nil {
		return fmt.Sprintf("no such job: %v", err), nil
	}
	out := jobDetailLines(view)
	if len(runs) > 10 {
		runs = runs[:10] // the model needs the recent pattern, not the archive
	}
	out += fmt.Sprintf("recent runs (newest first, last %d):\n", len(runs))
	for _, r := range runs {
		line := relAgo(r.TickAt) + " — " + r.Status
		if r.Reason != "" {
			line += ": " + r.Reason
		}
		if r.TaskID != "" {
			line += " (run " + r.TaskID + ")"
		}
		out += line + "\n"
		if strings.TrimSpace(r.Output) != "" {
			// The command action's captured output (capped by the
			// engine; trimmed further for the model's context).
			op := strings.TrimSpace(r.Output)
			if len(op) > 2048 {
				op = op[:2048] + "…"
			}
			out += "  output:\n" + indentLines(op) + "\n"
		}
	}
	return strings.TrimRight(out, "\n"), nil
}

// indentLines indents every line (a tool-result's nested block).
func indentLines(s string) string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = "  " + lines[i]
	}
	return strings.Join(lines, "\n")
}

func (a *Agent) execCronCreate(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ca cronCreateArgs
	if err := json.Unmarshal(args, &ca); err != nil {
		return fmt.Sprintf("invalid arguments: %v", err), nil
	}
	spec := jobSpecFromCreate(ca)
	// The origin conversation is the conversation the job is created
	// FROM: a task action's result posts back here (the user asked for
	// the job in THIS chat — the summary belongs in THIS chat).
	if convID := conversationFromContext(ctx); convID != "" {
		spec.OriginConv = convID
	}
	_, report, err := a.CreateJob(ctx, handle, spec)
	if err != nil {
		return fmt.Sprintf("job not created: %v", err), nil
	}
	return report, nil
}

func (a *Agent) execCronUpdate(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ua cronUpdateArgs
	if err := json.Unmarshal(args, &ua); err != nil {
		return fmt.Sprintf("invalid arguments: %v", err), nil
	}
	if ua.JobID == "" {
		return `cron_update needs "job_id".`, nil
	}
	spec := JobSpec{
		Name: ua.Name, ScheduleKind: ua.ScheduleKind, ScheduleValue: ua.ScheduleValue,
		ActionKind: ua.ActionKind, TaskTitle: ua.TaskTitle, TaskDescription: ua.TaskDescription,
		NotifyTitle: ua.NotifyTitle, NotifyBody: ua.NotifyBody, LogPath: ua.LogPath,
		Command: ua.Command, Cwd: ua.Cwd, TimeoutSeconds: ua.TimeoutSeconds,
		OutputPolicy: ua.OutputPolicy, TaskSignal: ua.TaskSignal,
		DependsOnJobs:  ua.DependsOnJobs,
		DependsOnJobID: ua.DependsOnJobID,
		HookSource:     ua.HookSource,
	}
	report, err := a.UpdateJob(ctx, handle, ua.JobID, spec)
	if err != nil {
		return fmt.Sprintf("job not updated: %v", err), nil
	}
	return report, nil
}

func (a *Agent) execCronPause(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ta cronJobIDArgs
	if err := json.Unmarshal(args, &ta); err != nil {
		return `cron_pause needs {"job_id": "..."}.`, nil
	}
	if err := a.PauseJob(ctx, handle, ta.JobID); err != nil {
		return fmt.Sprintf("job not paused: %v", err), nil
	}
	return fmt.Sprintf("paused job %s.", ta.JobID), nil
}

func (a *Agent) execCronResume(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ta cronJobIDArgs
	if err := json.Unmarshal(args, &ta); err != nil {
		return `cron_resume needs {"job_id": "..."}.`, nil
	}
	if err := a.ResumeJob(ctx, handle, ta.JobID); err != nil {
		return fmt.Sprintf("job not resumed: %v", err), nil
	}
	return fmt.Sprintf("resumed job %s.", ta.JobID), nil
}

func (a *Agent) execCronRun(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ta cronJobIDArgs
	if err := json.Unmarshal(args, &ta); err != nil {
		return `cron_run needs {"job_id": "..."}.`, nil
	}
	report, err := a.RunJobNow(ctx, handle, ta.JobID)
	if err != nil {
		return fmt.Sprintf("job not run: %v", err), nil
	}
	return report, nil
}

func (a *Agent) execCronDelete(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ta cronJobIDArgs
	if err := json.Unmarshal(args, &ta); err != nil {
		return `cron_delete needs {"job_id": "..."}.`, nil
	}
	if err := a.DeleteJob(ctx, handle, ta.JobID); err != nil {
		return fmt.Sprintf("job not deleted: %v", err), nil
	}
	return fmt.Sprintf("deleted job %s and its run history", ta.JobID), nil
}

func (a *Agent) execCronStopRun(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ta cronJobIDArgs
	if err := json.Unmarshal(args, &ta); err != nil {
		return `cron_stop_run needs {"job_id": "..."}.`, nil
	}
	report, err := a.StopJobRun(ctx, handle, ta.JobID)
	if err != nil {
		return fmt.Sprintf("run not stopped: %v", err), nil
	}
	return report, nil
}
