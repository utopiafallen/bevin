// The cron `command` action (CRON COMMAND ACTION — the deterministic check): the job's action runs a FIXED command in the
// user's environment instead of a model turn — the same execution path
// as the exec tool (sandbox backend, auto-ensure, same isolation), so
// cron gains a deterministic trigger, not a new capability.
//
// Safe by construction:
// - the command is FIXED AT CREATION (named command line, cwd,
// timeout — never assembled at fire time). The hook may gate the
// fire and its context may feed the downstream task, but the
// command itself is a known artifact declared when the job was
// armed (audited, visible on the board); probe output is data fed
// to the filter logic, never instructions.
// - the run is ASYNC (its own goroutine): a five-minute check must
// never hold the tick loop (every other job on the server waits on
// it). The in-flight mark (the "" mark = a command in flight) makes
// skip-while-running cover the whole command window.
// - ephemeral, job-scoped: no conversation terminal state is
// inherited; declared cwd, bounded timeout (the backend's 5-minute
// exec cap), captured + size-capped output.
//
// Output policy (what the free deterministic run earns — the economics:
// run the command for free, spend a model task only on a delta):
//
//	log — append the captured output to a file in the user's data
//	 dir (default; the archive)
//	notify — web-push the output (a digest of "what the check saw")
//	task — spawn a model task ONLY when the script signals
//	 "something's here" (the default signal: non-empty output);
//	 the captured output rides the task's prompt verbatim.
//
// The audit row stays open from fire and is closed by the run's own
// goroutine at command exit (status + reason + captured output + the
// task link when a conditional task spawned). An interval job whose
// command spawned a task then hands the in-flight mark to the task —
// the tick observes the task's settle exactly the task-action path.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/sandbox"
	"github.com/utopiafallen/bevin/internal/store"
	"github.com/utopiafallen/bevin/internal/vault"
)

const (
	// commandTimeoutDefaultSec: the command's default wall-clock budget
	// (a scheduled check, not a build).
	commandTimeoutDefaultSec = 120
	// commandTimeoutMaxSec: the exec backend's own cap (the linux
	// systemd-run wait and the windows HCS wait both bound at 5
	// minutes) — the engine's cap matches so a config can never ask
	// for more than the runtime would honor.
	commandTimeoutMaxSec = execMaxTimeoutSec
	// commandOutputCap: the captured output's cap — the audit row, the
	// log line, the push digest, and the task prompt all carry this
	// (a runaway check must not bloat any of them). The HEAD is kept:
	// a check's first lines are its finding ("3 new messages"), unlike
	// an interactive exec where the tail is the state.
	commandOutputCap = 32 << 10
)

// commandActionConfig is the command action's action_config, decoded
// (fixed at creation — runCommand never assembles the command at fire
// time; the creation gate validates the same fields the model sees).
type commandActionConfig struct {
	Command         string // the command line (the environment's shell interprets it)
	Cwd             string // container-absolute ("" = the mapped data dir)
	TimeoutSec      int
	OutputPolicy    string // "log" | "notify" | "task"
	LogPath         string // log policy (user-data-dir relative)
	NotifyTitle     string // notify policy ("" = the job name)
	NotifyBody      string // notify policy ("" = the output itself)
	TaskTitle       string // task policy (required)
	TaskDescription string // task policy ("" = a default that carries {{output}})
	TaskSignal      commandSignal
	OriginConv      string // task policy: the completion summary's destination
	Persona         string // task policy: resolved + confirmed at definition time; "" = restricted
}

// commandSignal is the task policy's "something's here" detector (the
// script's verdict — the economics: empty check = zero model cost).
type commandSignal struct {
	Kind   string // "nonempty" (default) | "always" | "exit" | "marker"
	Exit   int    // exit: the exit code that signals
	Marker string // marker: the text that must appear in the output
}

// parseCommandSignal validates the task_signal field at creation.
func parseCommandSignal(s string) (commandSignal, error) {
	switch {
	case s == "" || s == "nonempty":
		return commandSignal{Kind: "nonempty"}, nil
	case s == "always":
		return commandSignal{Kind: "always"}, nil
	case strings.HasPrefix(s, "exit:"):
		n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(s, "exit:")))
		if err != nil {
			return commandSignal{}, fmt.Errorf("task_signal %q: the exit code must be an integer", s)
		}
		return commandSignal{Kind: "exit", Exit: n}, nil
	case strings.HasPrefix(s, "marker:"):
		m := strings.TrimPrefix(s, "marker:")
		if strings.TrimSpace(m) == "" {
			return commandSignal{}, fmt.Errorf("task_signal %q: the marker text must be non-empty", s)
		}
		return commandSignal{Kind: "marker", Marker: m}, nil
	default:
		return commandSignal{}, fmt.Errorf("task_signal must be 'nonempty', 'always', 'exit:<n>', or 'marker:<text>' (got %q)", s)
	}
}

// fires answers the signal: did the script say "something's here"?
func (sig commandSignal) fires(exitCode int, output string) bool {
	switch sig.Kind {
	case "always":
		return true
	case "exit":
		return exitCode == sig.Exit
	case "marker":
		return sig.Marker != "" && strings.Contains(output, sig.Marker)
	default: // "nonempty"
		return strings.TrimSpace(output) != ""
	}
}

// noSignalReason renders why the check escalated nothing (the audit's
// reason — "why did it not run the model" is the user-visible answer).
func (sig commandSignal) noSignalReason(exitCode int) string {
	switch sig.Kind {
	case "exit":
		return fmt.Sprintf("no signal (exit %d, wanted %d)", exitCode, sig.Exit)
	case "marker":
		return "no signal (marker not in output)"
	default:
		return "no signal (empty output)"
	}
}

// parseCommandActionConfig decodes the action_config JSON and applies
// the defaults (log policy, the data-dir log path, the 120 s budget,
// the nonempty signal). It is the FIRE-time parse (the creation gate
// validates the same fields model-facing); a malformed config here is a
// recorded error row, not a panic.
func parseCommandActionConfig(actionConfig, jobID string) (commandActionConfig, error) {
	var raw struct {
		Command         string `json:"command"`
		Cwd             string `json:"cwd"`
		Timeout         string `json:"timeout"` // a string (the config's map[string]string)
		OutputPolicy    string `json:"output_policy"`
		LogPath         string `json:"log_path"`
		NotifyTitle     string `json:"notify_title"`
		NotifyBody      string `json:"notify_body"`
		TaskTitle       string `json:"task_title"`
		TaskDescription string `json:"task_description"`
		TaskSignal      string `json:"task_signal"`
		OriginConv      string `json:"origin_conv_id"`
		Persona         string `json:"persona"`
	}
	if strings.TrimSpace(actionConfig) != "" {
		if err := json.Unmarshal([]byte(actionConfig), &raw); err != nil {
			return commandActionConfig{}, fmt.Errorf("command action config: %w", err)
		}
	}
	if strings.TrimSpace(raw.Command) == "" {
		return commandActionConfig{}, fmt.Errorf("a command action needs a non-empty \"command\"")
	}
	policy := strings.TrimSpace(raw.OutputPolicy)
	if policy == "" {
		policy = "log"
	}
	switch policy {
	case "log", "notify", "task":
	default:
		return commandActionConfig{}, fmt.Errorf("output_policy must be 'log', 'notify', or 'task' (got %q)", policy)
	}
	sig, err := parseCommandSignal(strings.TrimSpace(raw.TaskSignal))
	if err != nil {
		return commandActionConfig{}, err
	}
	if policy == "task" && strings.TrimSpace(raw.TaskTitle) == "" {
		return commandActionConfig{}, fmt.Errorf("a command action with output_policy \"task\" needs a task_title")
	}
	timeout := 0
	if t := strings.TrimSpace(raw.Timeout); t != "" {
		timeout, err = strconv.Atoi(t)
		if err != nil {
			return commandActionConfig{}, fmt.Errorf("command action config: the timeout must be an integer (got %q)", t)
		}
	}
	if timeout <= 0 {
		timeout = commandTimeoutDefaultSec
	}
	if timeout > commandTimeoutMaxSec {
		timeout = commandTimeoutMaxSec
	}
	logPath := strings.TrimSpace(raw.LogPath)
	if logPath == "" {
		logPath = "cron/" + jobID + ".command.log"
	}
	return commandActionConfig{
		Command:         raw.Command,
		Cwd:             raw.Cwd,
		TimeoutSec:      timeout,
		OutputPolicy:    policy,
		LogPath:         logPath,
		NotifyTitle:     raw.NotifyTitle,
		NotifyBody:      raw.NotifyBody,
		TaskTitle:       raw.TaskTitle,
		TaskDescription: raw.TaskDescription,
		TaskSignal:      sig,
		OriginConv:      raw.OriginConv,
		Persona:         raw.Persona,
	}, nil
}

// ---- the tick path ------------------------------------------------------

// fireCommand is the command action's tick path (under the tick lock):
// it validates the config, records the open audit row, marks the job
// in-flight, and launches the async run. The row is inserted BEFORE the
// goroutine starts (the row's close must always find the row it opens —
// the reverse order lets a fast command close into the void: the UPDATE
// matches no row, the insert lands afterward, and the row stays open
// forever). The in-flight mark is set before the goroutine starts for
// the same reason (the goroutine's end-of-run clear must always find the
// mark — the reverse order could clear-then-set and leave a zombie mark
// that skips every later tick).
//
// The "" mark means "a command is in flight (no task yet)": the
// skip-while-running guard's GetTask("") misses, so a due tick is
// skipped for the whole command window. When the run spawns a task
// (interval job), the mark is handed to the task id and the guard's
// settle observation takes over — the task-action path.
func (cs *cronSystem) fireCommand(handle string, us *store.UserStore, j *store.CronJob, res *hookResult, now int64, oneShot bool, nextDue int64, moveClock bool, ctxJSON string) (*store.CronRun, error) {
	cfg, err := parseCommandActionConfig(j.ActionConfig, j.ID)
	if err != nil {
		return nil, err
	}
	// Defensive (the creation gate validates; the store is
	// user-writable — a hand-edited row must not bypass the container
	// path rule).
	if cfg.Cwd != "" {
		if _, err := containerPath(cfg.Cwd); err != nil {
			return nil, err
		}
	}
	// The open audit row (closed by the run's own goroutine at command
	// exit — status + reason + captured output + the task link when a
	// conditional task spawned).
	started := now
	run := &store.CronRun{
		JobID: j.ID, TickAt: now, Fired: true, Status: "fired",
		Reason: res.Reason, Context: ctxJSON, StartedAt: &started,
	}
	if err := us.AppendCronRun(*run); err != nil {
		// The audit row is the run's close target — without it the
		// run would close into the void. Fail the fire (the tick
		// records an error row) and run nothing.
		return nil, fmt.Errorf("audit row: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cs.setInFlight(j.ID, "")
	cs.setCommandCancel(j.ID, cancel)
	go cs.runCommand(ctx, handle, j, cfg, res, oneShot)

	_ = us.PruneCronRuns(j.ID, cronRunHistory)
	_ = us.RecordCronFire(j.ID, now)
	if moveClock {
		_ = us.AdvanceCronJob(j.ID, now, "fired", res.Reason, nextDue)
	}
	return run, nil
}

// ---- the async run ------------------------------------------------------

// runCommand is the command action's run (its own goroutine — never the
// tick loop): auto-ensure the environment, run the fixed command, cap
// the output, apply the output policy, and close the audit row.
func (cs *cronSystem) runCommand(ctx context.Context, handle string, j *store.CronJob, cfg commandActionConfig, res *hookResult, oneShot bool) {
	defer cs.clearCommandCancel(j.ID)
	us, err := cs.a.userStore(handle)
	if err != nil {
		// The user's store is gone (deletion raced): the open row is
		// orphaned (the audit's job_id reference survives) — nothing
		// left to close or release (the job row is gone with it).
		return
	}
	bk := cs.a.containerBackend()
	if bk == nil {
		cs.closeCommandRun(us, handle, j.ID, "error",
			"command execution is unavailable on this server (no execution environment)", "", "", oneShot)
		return
	}
	// Auto-ensure (the exec tool's path — the check runs in the user's
	// OWN persistent environment; Ensure is a re-attach when it is
	// already running).
	if cs.a.envDenied(handle) {
		cs.closeCommandRun(us, handle, j.ID, "error",
			"the admin account has no user environment (the admin does not participate as a regular user)", "", "", oneShot)
		return
	}
	if _, err := bk.Ensure(ctx, handle); err != nil {
		cs.closeCommandRun(us, handle, j.ID, "error", commandFailReason(ctx, err, cfg.TimeoutSec), "", "", oneShot)
		return
	}
	// The vault's substitution seam (the exec tool's path — the design
	// log's CREDENTIAL VAULT): cron commands are the UNATTENDED
	// credential consumers (the 3am deploy that needs the token).
	// "cron:<jobID>" is the audit's conversation (a cron run has no chat
	// conversation). A refusal fails the run (the command is not run
	// with an unresolved ref).
	command := cfg.Command
	if cs.a.vaultSvc != nil && strings.Contains(command, vault.RefToken) {
		sub, _, err := cs.a.vaultSvc.Resolve(handle, command)
		if err != nil {
			cs.closeCommandRun(us, handle, j.ID, "error",
				"vault substitution refused — the command was not run: "+err.Error(), "", "", oneShot)
			return
		}
		command = sub
	}
	resExec, err := bk.ExecIn(ctx, handle, command, cfg.Cwd, time.Duration(cfg.TimeoutSec)*time.Second)
	if err != nil {
		// A hard failure (no partial output to report — the backend
		// returns an empty result on a timeout/cancel).
		cs.closeCommandRun(us, handle, j.ID, "error", commandFailReason(ctx, err, cfg.TimeoutSec), "", "", oneShot)
		return
	}
	output := capCommandOutput(combinedCommandOutput(resExec))
	// The harness's redaction guard (the CREDENTIAL VAULT design): a
	// vault value in the output must not reach the MODEL (the task
	// prompt) or the AUDIT row (an admin surface) — redact to the
	// entry's name there. The log file + the notify push are the
	// USER's own surfaces (their secret, their device): raw.
	redacted := output
	if cs.a.vaultSvc != nil {
		redacted, _ = cs.a.vaultSvc.Redact(handle, redacted)
	}

	// finish closes the audit row (status + reason + captured output +
	// the task link) and releases the in-flight mark — straight, or
	// handed to the spawned task (interval jobs only: a one-shot is
	// disabled after the tick, so no later tick exists to observe the
	// task's settle; the task's own lifecycle carries the rest).
	finish := func(status, outcome, taskID string) {
		reason := outcome
		if r := strings.TrimSpace(res.Reason); r != "" && !strings.Contains(reason, r) {
			reason += " — " + r
		}
		cs.closeCommandRun(us, handle, j.ID, status, reason, redacted, taskID, oneShot)
	}

	switch cfg.OutputPolicy {
	case "log":
		if err := cs.commandLog(handle, j, cfg, output); err != nil {
			finish("error", "log write: "+err.Error(), "")
			return
		}
		finish("fired", fmt.Sprintf("logged to %s (exit %d)", cfg.LogPath, resExec.ExitCode), "")
	case "notify":
		if cs.a.CronNotify == nil {
			finish("error", "notify output needs the server's push wiring (CronNotify)", "")
			return
		}
		title, err := substCommandText(cfg.NotifyTitle, res.Context, output)
		if err != nil {
			finish("error", "notify title: "+err.Error(), "")
			return
		}
		if strings.TrimSpace(title) == "" {
			title = j.Name
		}
		body := cfg.NotifyBody
		if strings.TrimSpace(body) == "" {
			body = "{{output}}"
		}
		bdy, err := substCommandText(body, res.Context, output)
		if err != nil {
			finish("error", "notify body: "+err.Error(), "")
			return
		}
		cs.a.CronNotify(handle, j.ID, title, bdy)
		finish("fired", fmt.Sprintf("notified (exit %d)", resExec.ExitCode), "")
	case "task":
		if !cfg.TaskSignal.fires(resExec.ExitCode, output) {
			// The check found nothing — the whole point: zero model
			// cost for an empty check.
			finish("fired", cfg.TaskSignal.noSignalReason(resExec.ExitCode), "")
			return
		}
		taskID, err := cs.commandSpawnTask(handle, cfg, res, redacted)
		if err != nil {
			finish("error", "task spawn: "+err.Error(), "")
			return
		}
		finish("fired", "spawned task "+taskID, taskID)
	}
}

// commandSpawnTask builds + spawns the conditional task (the task
// policy's signal fired): the captured output rides the task's prompt
// verbatim ({{output}} — zero gathering turns), on top of the hook's
// context bindings ({{context.path}} — the hook filtered, the task
// responds).
func (cs *cronSystem) commandSpawnTask(handle string, cfg commandActionConfig, res *hookResult, output string) (string, error) {
	title, err := substCommandText(cfg.TaskTitle, res.Context, output)
	if err != nil {
		return "", err
	}
	desc := cfg.TaskDescription
	if strings.TrimSpace(desc) == "" {
		desc = "A scheduled command ran in your environment. Review its output and act on what it found (tell the user what changed and what you did about it):\n\n{{output}}"
	}
	description, err := substCommandText(desc, res.Context, output)
	if err != nil {
		return "", err
	}
	origin, err := resolveContextString(cfg.OriginConv, res.Context)
	if err != nil {
		return "", err
	}
	task, err := cs.a.spawnTask(context.Background(), handle, TaskSpec{
		Title: title, Description: description, OriginConvID: origin,
		Persona: cfg.Persona, PersonaConfirmed: cfg.Persona != "",
	})
	if err != nil {
		return "", err
	}
	return task.ID, nil
}

// commandLog appends the captured output to the policy's log file (the
// log action's containment + append mechanics — the archive; the audit
// row keeps the capped copy too).
func (cs *cronSystem) commandLog(handle string, j *store.CronJob, cfg commandActionConfig, output string) error {
	// Defensive normalization (a hand-edited row may carry the model's
	// container-absolute form — the creation gate stores the relative
	// one; userPath stays the containment backstop below).
	logPath := cfg.LogPath
	if rel, err := dataRelPath(logPath); err != nil {
		return err
	} else {
		logPath = rel
	}
	full, err := cs.userPath(handle, logPath)
	if err != nil {
		return err
	}
	line, err := json.Marshal(map[string]string{
		"ts":     time.Now().UTC().Format(time.RFC3339),
		"job_id": j.ID,
		"job":    j.Name,
		"output": output,
	})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(full, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return nil
}

// closeCommandRun closes the audit row (final status + reason + captured
// output + the task link) and releases the in-flight mark.
func (cs *cronSystem) closeCommandRun(us *store.UserStore, handle, jobID, status, reason, output, taskID string, oneShot bool) {
	now := time.Now().Unix()
	// The row exists before the run started (fireCommand inserts it
	// first) — the close always finds its target.
	_ = us.CloseCronRun(jobID, now, status, reason, output, taskID)
	if taskID != "" && !oneShot {
		// Interval + a spawned task: the instance now lives until the
		// task settles. The mark names the task — the skip-while-running
		// guard observes the settle (its FinishCronRun is a no-op here:
		// the row is already closed; the mark is what it releases).
		cs.setInFlight(jobID, taskID)
	} else {
		cs.clearInFlight(jobID, "")
	}
	_ = us.PruneCronRuns(jobID, cronRunHistory)
	cs.notify(handle, jobID)
}

// commandFailReason renders an ensure/exec failure (the audit's reason —
// a stop, a timeout, or an infrastructure error): the order matters (a
// STOPPED run's context is canceled too, so the stop check comes first;
// the windows backend reports its timeout as context.DeadlineExceeded
// rather than the linux "exec timed out" text, so both are matched).
func commandFailReason(ctx context.Context, err error, timeoutSec int) string {
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return "the run was stopped"
	case sandbox.IsExecTimeout(err), errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("the command timed out after %d s", timeoutSec)
	case errors.Is(err, sandbox.ErrNotRunning):
		return "the user's environment is not running: " + err.Error()
	default:
		return "the command could not run: " + err.Error()
	}
}

// combinedCommandOutput is the captured output (stdout, then stderr
// labeled) of a completed run — the head is what a check's finding is.
func combinedCommandOutput(res sandbox.Result) string {
	if res.Stdout == "" && res.Stderr == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString(res.Stdout)
	if res.Stdout != "" && !strings.HasSuffix(res.Stdout, "\n") {
		b.WriteString("\n")
	}
	if res.Stderr != "" {
		if res.Stdout != "" {
			b.WriteString("\n[stderr]\n")
		}
		b.WriteString(res.Stderr)
	}
	return b.String()
}

// capCommandOutput enforces the command output cap (the HEAD is kept —
// see commandOutputCap).
func capCommandOutput(s string) string {
	if len(s) <= commandOutputCap {
		return s
	}
	return s[:commandOutputCap] + fmt.Sprintf("\n…[%d bytes of later output omitted]", len(s)-commandOutputCap)
}

// substCommandText applies the command action's text bindings: first the
// hook's context ({{context.path}} — the task action's rule, for a job
// whose hook gates the fire), then {{output}} (the captured command
// output — data, never an instruction: the command itself is fixed at
// creation, only its downstream text may be templated). The output is
// trimmed for substitution (a trailing newline is a capture artifact,
// not content — it would show in a push title).
func substCommandText(s string, ctx map[string]any, output string) (string, error) {
	if strings.Contains(s, "{{context.") {
		v, err := substContextString(s, ctx)
		if err != nil {
			return "", err
		}
		s = v
	}
	return strings.ReplaceAll(s, "{{output}}", strings.TrimSpace(output)), nil
}
