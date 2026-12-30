// The agent-facing cron tools (JOBS — the agent side of the jobs system):
// three tools over the job lifecycle — cron_view (list/show), cron_action
// (pause/resume/run/stop_run/delete), cron_define (create/update) — flat
// simple parameters (the design tenets: remember/forget, the workspace
// tools, exec). The user's board is a SUBSET of this surface (monitor +
// kill only) — creation and edits go through these tools, in chat.
//
// The hook's return contract (the call's signature) stays inline below;
// the authoring knowledge (state keys, the read-only bevin functions,
// the context binding, the bounds, the language's Python-gaps) is the
// "cron-hooks" harness skill (internal/skills/builtin/cron-hooks.json),
// discovered via skill_search, loaded via skill_load. The dry-run gate
// is the safety net either way: a hook that won't compile is refused,
// never armed.

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// ── rendering (the tool results the model reads) ──────────────────────

// jobLine renders one job row for cron_view's list (the board's rows are
// the same shape).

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
	if p := cfg["persona"]; p != "" {
		b.WriteString("persona: " + p + "\n")
	}
	return b.String()
}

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

// ── argument shapes ─────────────────────────────────────────

// cronDefineArgs is cron_define's flat arguments: the op dispatch +
// job_id (update) + the job's fields (create and update share them;
// empty fields on an update mean keep — depends_on_jobs excepted:
// nil = keep the set, [] = CLEAR it).
type cronDefineArgs struct {
	Op              string `json:"op"`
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
	// depends_on_jobs: the one-shot dependency SET (a job may wait on
	// several upstream jobs); depends_on_job_id is the deprecated
	// single-edge alias (kept so old calls never drop an edge).
	DependsOnJobs  []string `json:"depends_on_jobs"`
	DependsOnJobID string   `json:"depends_on_job_id"`
	HookSource     string   `json:"hook_source"`
	// Persona (Section 10): "" / "restricted" = the built-in restricted
	// default (history off, minimal facets — never core). A named
	// persona (id or name) requires persona_confirmed=true: draft it
	// and confirm with the user before calling. acts_outward marks a
	// task that contacts others / uses external channels: it needs a
	// named, confirmed persona.
	Persona          string `json:"persona"`
	PersonaConfirmed bool   `json:"persona_confirmed"`
	ActsOutward      bool   `json:"acts_outward"`
	// Overlay: a job-scoped narrowing layer on Persona (Stage 3).
	// Same shape as store.OverlayDefinition; facets_set=true with
	// an empty allowed_facets means "no facets at all".
	Overlay *store.OverlayDefinition `json:"overlay,omitempty"`
}

type cronJobIDArgs struct {
	JobID string `json:"job_id"`
}

// ── the three tools ─────────────────────────────────────────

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
			Name:        "cron_view",
			Description: "View the user's jobs board. 'list' — every job with its live state: schedule, action, paused/active, the last run's outcome, next due, and a RUNNING pill while a run is in flight. 'show' — one job in full: its definition (schedule, action, hook source) and its recent run history (status, reason, output, run link).",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"op":     map[string]any{"type": "string", "enum": []string{"list", "show"}, "description": "'list' = the whole board; 'show' = one job in full (needs job_id)"},
					"job_id": map[string]any{"type": "string", "description": "the job's id (from the list)"},
				},
				"required": []string{"op"},
			},
			Execute: a.execCronView,
		},
		{
			Name:        "cron_action",
			Description: "Manage a job's lifecycle. 'pause' — stops firing (the pause survives restarts; an in-flight run keeps going until it settles). 'resume' — the job fires on the next due tick (a job due while paused fires once — the fire-once catch-up). 'run' — one forced evaluation now (a run already in flight is skipped; a one-shot 'at' job is consumed and disables itself). 'stop_run' — cancel the in-flight run (the task's transcript stays the audit trail); the schedule is untouched. 'delete' — remove a user-owned job and its run history (built-in jobs cannot be deleted — pause them instead). Built-ins can be paused, resumed, run, and stopped.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"op":     map[string]any{"type": "string", "enum": []string{"pause", "resume", "run", "stop_run", "delete"}, "description": "the lifecycle verb"},
					"job_id": map[string]any{"type": "string", "description": "the job's id (from cron_view's list)"},
				},
				"required": []string{"op", "job_id"},
			},
			Execute: a.execCronAction,
		},
		{
			Name: "cron_define",
			Description: "Create a job or update an existing job's definition. 'create' — arm a new job: schedule + optional trigger hook + action; pass ONLY the fields the action kind needs (name, schedule_kind, schedule_value, action_kind are required). 'update' — pass job_id plus only the fields to change (REPLACE-OR-KEEP — a field you omit is kept); a schedule change re-arms the clock; a hook change re-runs the dry-run gate; depends_on_jobs REPLACES the set when passed (a list of one-shot job ids, or [] to CLEAR it); built-in jobs refuse edits — pause them instead.\n" +
				"action_kind: 'task' — run agent work; its result posts back to the conversation you create it from (needs task_title + task_description). 'notify' — push a notification (needs notify_title + notify_body). 'log' — append one line to a file (needs log_path). 'command' — run a FIXED command in the user's environment, no model turn (needs command; the command, cwd, and timeout are locked in at creation — the hook may only gate the fire). For command, output_policy routes the captured output: 'log' (default; appended to log_path), 'notify' (web-push; notify_title/notify_body may use {{output}}), or 'task' (spawn a model task only when task_signal matches; the output rides the task's prompt via {{output}} in task_description; needs task_title).\n" +
				"depends_on_jobs (one-shot 'at' jobs only): the ids of EXISTING one-shot jobs that must all complete before this job fires — create the upstream jobs first (a join node: one job may wait on several; diamonds are fine; cycles and self-dependencies are refused). A dep that ends without a successful action (hook declined, run errored, task blocked/canceled, deleted/disabled before firing) TERMINALLY SKIPS this job — one audit row naming it, then disabled. While waiting, this job's due tick is not consumed — it fires on the first tick after the last dep completes. cron_action's 'run' on a waiting job overrides the wait.\n" +
				"persona: the task's disclosure persona — omitted or 'restricted' = the built-in restricted default (history off, minimal facets; jobs NEVER run under core). A named persona (id or name) needs pre-start confirmation: draft it, confirm with the user, then re-call with persona_confirmed=true. A task that will act outward (contact others, external channels) needs a named, confirmed persona — set acts_outward=true to say so; the restricted default alone is refused for it. Internal notify/log/command jobs need no persona.\n" +
				cronHookContract,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"op":                map[string]any{"type": "string", "enum": []string{"create", "update"}, "description": "'create' = a new job (needs name, schedule_kind, schedule_value, action_kind); 'update' = an existing job (needs job_id + only the fields to change)"},
					"job_id":            map[string]any{"type": "string", "description": "update: the job's id (from cron_view's list)"},
					"name":              map[string]any{"type": "string", "description": "short job name (shown on the board)"},
					"schedule_kind":     map[string]any{"type": "string", "enum": []string{"interval", "at"}, "description": "interval (repeats) or at (one-shot, fires once and disables itself)"},
					"schedule_value":    map[string]any{"type": "string", "description": "for interval, a Go duration ('5m', '1h') or a day count ('2d'); for at, an RFC3339 time ('2026-11-29T15:00:00Z') or unix seconds"},
					"action_kind":       map[string]any{"type": "string", "enum": []string{"task", "notify", "log", "command"}},
					"task_title":        map[string]any{"type": "string", "description": "task action: the run's title; command (output_policy 'task'): the conditional task's title"},
					"task_description":  map[string]any{"type": "string", "description": "task action: the mission the run works (the hook's context is injected); command (output_policy 'task'): may use {{output}} and {{context.path}}"},
					"notify_title":      map[string]any{"type": "string", "description": "notify action: the notification title; command action (output_policy 'notify'): the push title (default: the job name)"},
					"notify_body":       map[string]any{"type": "string", "description": "notify action: the notification body; command action (output_policy 'notify'): may use {{output}} (default: the output itself)"},
					"log_path":          map[string]any{"type": "string", "description": "a file INSIDE the user's data dir — relative to it, or absolute inside the container under its data dir (C:\\data\\… on windows, /data/… on linux — the container sees the file at that same path). log action: the file to append to; command action (output_policy 'log'): the file the captured output is appended to (default: cron/<job-id>.command.log)"},
					"command":           map[string]any{"type": "string", "description": "command action: the command line (the environment's shell interprets it) — fixed at creation"},
					"cwd":               map[string]any{"type": "string", "description": "command action: working directory inside the environment (absolute path; default: the mapped data dir)"},
					"timeout_seconds":   map[string]any{"type": "integer", "description": fmt.Sprintf("command action: max run time in seconds (default %d, max %d)", commandTimeoutDefaultSec, commandTimeoutMaxSec)},
					"output_policy":     map[string]any{"type": "string", "enum": []string{"log", "notify", "task"}, "description": "command action: what the captured output is for (default 'log')"},
					"task_signal":       map[string]any{"type": "string", "description": "command action (output_policy 'task'): when to spawn the model task — 'nonempty' (default), 'always', 'exit:<n>', or 'marker:<text>'"},
					"hook_source":       map[string]any{"type": "string", "description": "optional Starlark trigger hook — see the tool description; the \"cron-hooks\" harness skill carries the full authoring contract"},
					"depends_on_jobs":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "one-shot ('at') jobs only: the ids of the one-shot jobs this job waits for to complete before firing (a join node — one job may wait on several; see the tool description). On update: REPLACES the set when passed — [] clears it"},
					"persona":           map[string]any{"type": "string", "description": "task-spawning actions only: a persona id or name. Omitted or 'restricted' = the built-in restricted default (history off, minimal facets); jobs never run under core. A named persona needs persona_confirmed=true (draft + confirm before spawn)."},
					"persona_confirmed": map[string]any{"type": "boolean", "description": "set true only after the user confirmed the drafted named persona in conversation — the pre-start confirmation gate for a named persona."},
					"acts_outward":      map[string]any{"type": "boolean", "description": "true when a task-spawning job will contact others or use external channels — it then requires a named, confirmed persona (the restricted default alone is refused)."},
					"overlay":           map[string]any{"type": "object", "description": "task-spawning actions only: a job-scoped narrowing layer on persona (Stage 3). Fields: base_persona_id, allowed_facets + facets_set (a facet subset of the base — facets_set=true with allowed_facets [] means no facets), history_allowed (false narrows; true clamps to the base), style, autonomy, task_instructions (guidance only, no action grants). Resolved as an intersection at spawn; it can never widen the base."},
				},
				"required": []string{"op"},
			},
			Execute: a.execCronDefine,
		},
	}

	for _, t := range tools {
		if err := r.Register(t); err != nil {
			return err
		}
	}
	return nil
}

// ── dispatchers (the three tools' entry points) ───────────────────────

func (a *Agent) execCronView(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var da struct {
		Op    string `json:"op"`
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(args, &da); err != nil {
		return `cron_view needs {"op": "list"|"show"}.`, nil
	}
	switch da.Op {
	case "list":
		return a.execCronList(ctx, handle, nil)
	case "show":
		if da.JobID == "" {
			return `cron_view's show needs a "job_id" (from the list).`, nil
		}
		raw, _ := json.Marshal(cronJobIDArgs{JobID: da.JobID})
		return a.execCronShow(ctx, handle, raw)
	}
	return `cron_view's op is "list" or "show" (got ` + strconv.Quote(da.Op) + `).`, nil
}

func (a *Agent) execCronAction(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var da struct {
		Op    string `json:"op"`
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(args, &da); err != nil {
		return `cron_action needs {"op": "pause"|"resume"|"run"|"stop_run"|"delete", "job_id": "..."}.`, nil
	}
	if da.JobID == "" {
		return `cron_action needs a "job_id" (from cron_view's list).`, nil
	}
	raw, _ := json.Marshal(cronJobIDArgs{JobID: da.JobID})
	switch da.Op {
	case "pause":
		return a.execCronPause(ctx, handle, raw)
	case "resume":
		return a.execCronResume(ctx, handle, raw)
	case "run":
		return a.execCronRun(ctx, handle, raw)
	case "stop_run":
		return a.execCronStopRun(ctx, handle, raw)
	case "delete":
		return a.execCronDelete(ctx, handle, raw)
	}
	return `cron_action's op is one of pause, resume, run, stop_run, delete (got ` + strconv.Quote(da.Op) + `).`, nil
}

func (a *Agent) execCronDefine(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var da cronDefineArgs
	if err := json.Unmarshal(args, &da); err != nil {
		return `cron_define needs {"op": "create"|"update", ...the job's fields}.`, nil
	}
	switch da.Op {
	case "create":
		// The origin conversation is the conversation the job is created
		// FROM: a task action's result posts back here (the user asked
		// for the job in THIS chat — the summary belongs in THIS chat).
		spec := jobSpecFromDefine(da)
		if convID := conversationFromContext(ctx); convID != "" {
			spec.OriginConv = convID
		}
		_, report, err := a.CreateJob(ctx, handle, spec)
		if err != nil {
			return fmt.Sprintf("job not created: %v", err), nil
		}
		return report, nil
	case "update":
		if da.JobID == "" {
			return `cron_define's update needs a "job_id" (from cron_view's list).`, nil
		}
		report, err := a.UpdateJob(ctx, handle, da.JobID, jobSpecFromDefine(da))
		if err != nil {
			return fmt.Sprintf("job not updated: %v", err), nil
		}
		return report, nil
	}
	return `cron_define's op is "create" or "update" (got ` + strconv.Quote(da.Op) + `).`, nil
}

// jobSpecFromDefine maps cron_define's flat arguments to the JobSpec.
func jobSpecFromDefine(da cronDefineArgs) JobSpec {
	return JobSpec{
		Name: da.Name, ScheduleKind: da.ScheduleKind, ScheduleValue: da.ScheduleValue,
		ActionKind: da.ActionKind, TaskTitle: da.TaskTitle, TaskDescription: da.TaskDescription,
		NotifyTitle: da.NotifyTitle, NotifyBody: da.NotifyBody, LogPath: da.LogPath,
		Command: da.Command, Cwd: da.Cwd, TimeoutSeconds: da.TimeoutSeconds,
		OutputPolicy: da.OutputPolicy, TaskSignal: da.TaskSignal,
		DependsOnJobs:    da.DependsOnJobs,
		DependsOnJobID:   da.DependsOnJobID,
		HookSource:       da.HookSource,
		Persona:          da.Persona,
		PersonaConfirmed: da.PersonaConfirmed,
		ActsOutward:      da.ActsOutward,
		Overlay:          da.Overlay,
	}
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
		return `cron_view's show needs a "job_id" (from the list).`, nil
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

func indentLines(s string) string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = "  " + lines[i]
	}
	return strings.Join(lines, "\n")
}

func (a *Agent) execCronPause(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ta cronJobIDArgs
	if err := json.Unmarshal(args, &ta); err != nil {
		return `cron_action's pause needs a "job_id".`, nil
	}
	if err := a.PauseJob(ctx, handle, ta.JobID); err != nil {
		return fmt.Sprintf("job not paused: %v", err), nil
	}
	return fmt.Sprintf("paused job %s.", ta.JobID), nil
}

func (a *Agent) execCronResume(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ta cronJobIDArgs
	if err := json.Unmarshal(args, &ta); err != nil {
		return `cron_action's resume needs a "job_id".`, nil
	}
	if err := a.ResumeJob(ctx, handle, ta.JobID); err != nil {
		return fmt.Sprintf("job not resumed: %v", err), nil
	}
	return fmt.Sprintf("resumed job %s.", ta.JobID), nil
}

func (a *Agent) execCronRun(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ta cronJobIDArgs
	if err := json.Unmarshal(args, &ta); err != nil {
		return `cron_action's run needs a "job_id".`, nil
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
		return `cron_action's delete needs a "job_id".`, nil
	}
	if err := a.DeleteJob(ctx, handle, ta.JobID); err != nil {
		return fmt.Sprintf("job not deleted: %v", err), nil
	}
	return fmt.Sprintf("deleted job %s and its run history", ta.JobID), nil
}

func (a *Agent) execCronStopRun(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ta cronJobIDArgs
	if err := json.Unmarshal(args, &ta); err != nil {
		return `cron_action's stop_run needs a "job_id".`, nil
	}
	report, err := a.StopJobRun(ctx, handle, ta.JobID)
	if err != nil {
		return fmt.Sprintf("run not stopped: %v", err), nil
	}
	return report, nil
}
