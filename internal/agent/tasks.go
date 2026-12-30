// The minimal task system (tier 2 of the execution model, built on the same per-model slot pools as interactive turns).
//
// A task is a user-level unit of work the AGENT works done: it owns a
// normal conversation (regular system prompt, full tool surface) and runs
// through the model's slot pool like any other turn. The P6 row (state +
// the owned conversation + the origin) is the durable record; runtime
// state (the live run contexts) is in-memory by design — a restart resets
// in-progress tasks to todo and works them again.
//
// Spawn is a harness method (v1 has no model-facing tool and no task API —
// the first caller is the memory curation task). A completed task's final
// reply is its completion summary, posted to the origin conversation when
// one was given (the audit trail: what the agent did and learned).
package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// TaskSpec is the harness's task request.
type TaskSpec struct {
	Title       string // the task's title (the owned conversation is titled "task: <Title>")
	Description string // the unit of work the agent works done
	// OriginConvID is the conversation the task was created from (optional):
	// the completion summary is posted there (the audit trail). It never
	// implies a model (the task model rule).
	OriginConvID string
	// Model is an EXPLICIT model target (the task model rule's override at
	// creation). Empty = ANY AVAILABLE MAIN MODEL, resolved at dispatch
	// (the least-loaded pool — availability is only meaningful then).
	Model string
	// MemStart/MemEnd: the curation task's CLOSED range of memory ids
	// (inclusive; 0 = unset, the non-curation case). Fixed at spawn —
	// memories arriving mid-run wait for the next pass.
	MemStart int64
	MemEnd   int64
	// Interactive marks an interactive_exec job (the pty driver): its
	// run gets the raised no-progress repeat threshold (see npCfgFor).
	Interactive bool
	// Persona is the job's persona reference (id or name): "" or
	// "restricted" = the built-in restricted default (Section 10 —
	// never core); a named persona requires PersonaConfirmed (the
	// pre-start draft confirmation at cron_define time). PersonaSnapshot
	// is the internal override (already-resolved); when set it is
	// checked the same way (core refused, unconfirmed named refused).
	Persona          string
	PersonaConfirmed bool
	PersonaSnapshot  *store.PersonaSnapshot
	// Overlay is a job-scoped narrowing layer on the resolved base
	// persona (Stage 3, Section 2): resolved as intersection at
	// spawn and pinned with the job. It can never widen the base.
	Overlay *store.OverlayDefinition
}

// taskSystem is the Agent's tier-2 dispatcher: one goroutine per task, each
// waiting on (and holding) a slot in the task's model's pool for exactly the
// duration of its turn — interactive turns and tasks share the pools FIFO.
type taskSystem struct {
	a *Agent

	mu      sync.Mutex
	running map[string]context.CancelFunc // taskID -> its live run's cancel (StopTask)
	// pendingPersonas carries a spawn's resolved persona snapshot to
	// its dispatch (the owned conversation is created at dispatch).
	// Absent = restricted default, never core. A boot-reset re-run of
	// a task that already owns a conversation reuses that frozen
	// snapshot instead.
	pendingPersonas map[string]store.PersonaSnapshot

	// wakes: the wake runner's in-memory accounting (agent messaging
	// v2 — spec §5; see wake.go). Ephemeral: a restart drops in-flight
	// wakes (their messages stay pending — the queue is the state).
	wakes *wakeState

	// terminal: the model's own outcome report (the advance_task tool),
	// keyed by the task's owned conversation. Set during the run's turn,
	// consumed ONCE by the settling run (last call wins — the model's
	// latest judgment). A turn that errors before settling consumes it
	// too (an intent from a failed run must not leak into a re-run).
	termMu   sync.Mutex
	terminal map[string]terminalIntent
}

func newTaskSystem(a *Agent) *taskSystem {
	return &taskSystem{a: a, running: map[string]context.CancelFunc{}, terminal: map[string]terminalIntent{}, wakes: newWakeState(), pendingPersonas: map[string]store.PersonaSnapshot{}}
}

// terminalIntent is what advance_task reports: the state the model picked
// (done | blocked) + its optional note (the reason, posted ahead of the
// completion summary).
type terminalIntent struct {
	state string
	note  string
}

func (ts *taskSystem) setTerminalIntent(convID, state, note string) {
	ts.termMu.Lock()
	defer ts.termMu.Unlock()
	ts.terminal[convID] = terminalIntent{state: state, note: note}
}

// takeTerminalIntent returns the model's outcome report for the task
// conversation (clearing it — it applies to this run only).
func (ts *taskSystem) takeTerminalIntent(convID string) (terminalIntent, bool) {
	ts.termMu.Lock()
	defer ts.termMu.Unlock()
	in, ok := ts.terminal[convID]
	delete(ts.terminal, convID)
	return in, ok
}

// spawnTask is the substrate's task-creation method — PRIVATE by design
//: "task" is an execution substrate, not a
// user/agent-facing concept, and the ONLY creation path into it is a
// cron job's task action (the interactive_exec tool routes through an
// immediate one-shot job — ptytools.go). A completed task's final reply
// is its completion summary, posted to the origin conversation when one
// was given (the audit trail: what the agent did and learned).
// (The owned conversation is NOT created here: model resolution happens
// at DISPATCH — the task model rule — and the conversation is created
// with the resolved model at that point; a todo task is a row in tasks,
// not yet a conversation. Non-blocking: the run happens on its own
// goroutine through the model's slot pool.)
// resolveTaskPersona resolves a spawn's persona under Section 10:
// no job ever runs under core; the default is restricted; a named
// persona (or an explicit non-restricted snapshot) requires the
// pre-start confirmation (PersonaConfirmed) — an unconfirmed draft
// refuses the spawn before any task row exists.
func resolveTaskPersona(us *store.UserStore, spec TaskSpec) (store.PersonaSnapshot, error) {
	// An overlay declared without a persona reference takes its base
	// from the overlay itself; a base that disagrees with the
	// persona reference is refused rather than guessed at.
	if spec.Overlay != nil && strings.TrimSpace(spec.Overlay.BasePersonaID) != "" {
		if spec.PersonaSnapshot != nil {
			if spec.PersonaSnapshot.PersonaID != spec.Overlay.BasePersonaID {
				return store.PersonaSnapshot{}, fmt.Errorf("overlay base %q does not match the spawn's persona %q", spec.Overlay.BasePersonaID, spec.PersonaSnapshot.PersonaID)
			}
		} else if strings.TrimSpace(spec.Persona) != "" && !strings.EqualFold(strings.TrimSpace(spec.Persona), spec.Overlay.BasePersonaID) {
			return store.PersonaSnapshot{}, fmt.Errorf("overlay base %q does not match the spawn's persona %q", spec.Overlay.BasePersonaID, spec.Persona)
		} else if strings.TrimSpace(spec.Persona) == "" {
			spec.Persona = spec.Overlay.BasePersonaID
		}
	}
	var snap store.PersonaSnapshot
	switch {
	case spec.PersonaSnapshot != nil:
		snap = *spec.PersonaSnapshot
	case strings.TrimSpace(spec.Persona) == "" || strings.EqualFold(strings.TrimSpace(spec.Persona), store.RestrictedPersonaID):
		snap = jobDefaultSnapshot()
	case strings.EqualFold(strings.TrimSpace(spec.Persona), store.CorePersonaID):
		return store.PersonaSnapshot{}, fmt.Errorf("a job may never run under core — use the restricted default or a named, confirmed persona")
	default:
		resolved, err := resolvePersonaByIDOrName(us, spec.Persona)
		if err != nil {
			return store.PersonaSnapshot{}, err
		}
		snap = resolved
	}
	if snap.IsCore() {
		return store.PersonaSnapshot{}, fmt.Errorf("a job may never run under core — use the restricted default or a named, confirmed persona")
	}
	if !snap.IsRestricted() && !spec.PersonaConfirmed {
		return store.PersonaSnapshot{}, fmt.Errorf("persona %q is drafted but not confirmed — confirm it with the user before spawning the job", snap.Name)
	}
	// Stage 3: an overlay layers on the resolved base as an
	// intersection — it can only narrow (store.ResolveOverlay
	// clamps any widening ask to the base).
	if spec.Overlay != nil {
		overlaid, err := store.ResolveOverlay(snap, *spec.Overlay)
		if err != nil {
			return store.PersonaSnapshot{}, err
		}
		return overlaid, nil
	}
	return snap, nil
}

func (a *Agent) spawnTask(ctx context.Context, handle string, spec TaskSpec) (*store.Task, error) {
	if spec.Title == "" || spec.Description == "" {
		return nil, fmt.Errorf("a task needs a title and a description")
	}
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	// Persona gate first: a core or unconfirmed spawn creates nothing.
	snap, err := resolveTaskPersona(us, spec)
	if err != nil {
		return nil, err
	}
	// Validate the origin (the summary's destination — not a model source).
	if spec.OriginConvID != "" {
		if _, err := us.GetConversation(spec.OriginConvID); err != nil {
			return nil, fmt.Errorf("origin conversation: %w", err)
		}
	}
	// An explicit model target must name an available main model (a typo
	// here would surface as a blocked task at dispatch — reject it at
	// spawn instead).
	if spec.Model != "" && !a.modelAvailable(spec.Model) {
		return nil, fmt.Errorf("unknown or unavailable model %q", spec.Model)
	}
	var model *string
	var memStart, memEnd *int64
	if spec.Model != "" {
		m := spec.Model
		model = &m
	}
	// The curation range (the title-scoped watermark's carrier): stored
	// when it is non-empty — MemEnd > 0 and the closed bounds hold.
	// MemStart 0 is legal: the skill-curation pass carries no per-skill
	// id range (its mem_end is the fire-time max updated_at watermark).
	if spec.MemEnd > 0 && spec.MemStart >= 0 && spec.MemStart <= spec.MemEnd {
		s, e := spec.MemStart, spec.MemEnd
		memStart, memEnd = &s, &e
	}
	task, err := us.CreateTaskNew(store.TaskNew{
		Title: spec.Title, Description: spec.Description,
		// Substrate tasks are ALWAYS system-owned (Refinement B — the
		// guarantee is structural: the cron task action is the only
		// creation path, and it spawns through here).
		Owner: "system",
		Model: model, MemStart: memStart, MemEnd: memEnd,
		// Pin the resolved persona (overlay included) on the task
		// row at spawn: a boot re-dispatch reuses it instead of
		// falling back to restricted.
		PersonaSnapshot: store.MarshalSnapshot(snap),
	})
	if err != nil {
		return nil, err
	}
	if spec.OriginConvID != "" {
		if err := us.SetTaskOrigin(task.ID, spec.OriginConvID); err != nil {
			return nil, err
		}
	}
	a.tasks.mu.Lock()
	a.tasks.pendingPersonas[task.ID] = snap
	a.tasks.mu.Unlock()
	a.tasks.dispatch(handle, task, spec.Interactive)
	return task, nil
}

// StopTask cancels a task: a queued (todo) one is dropped before it runs; a
// running (in-progress) one is canceled at its next step boundary. The CAS
// transitions make the cancel safe against the runner's own writes (see
// TransitionTask). Terminal tasks refuse.
func (a *Agent) StopTask(ctx context.Context, handle, taskID string) error {
	us, err := a.userStore(handle)
	if err != nil {
		return err
	}
	// Two passes: a state can flip between the read and the CAS (the
	// runner starting, settling); the retry then handles the new state.
	for range 2 {
		task, err := us.GetTask(taskID)
		if err != nil {
			return err
		}
		switch task.State {
		case "todo":
			if err := us.TransitionTask(taskID, "todo", "canceled"); err == nil {
				return nil
			}
		case "in-progress":
			a.tasks.mu.Lock()
			cancel, ok := a.tasks.running[taskID]
			a.tasks.mu.Unlock()
			if ok {
				cancel() // the run settles to canceled as it unwinds
			}
			if err := us.TransitionTask(taskID, "in-progress", "canceled"); err == nil {
				return nil
			}
		default:
			return fmt.Errorf("task %s is %s (already terminal)", taskID, task.State)
		}
	}
	return fmt.Errorf("task %s: cancel raced a state change — retry", taskID)
}

// dispatch runs one task on its own goroutine (spawnTask stays
// non-blocking).
func (ts *taskSystem) dispatch(handle string, task *store.Task, interactive bool) {
	go ts.run(handle, task.ID, interactive)
}

// modelAvailable reports whether modelID is one of the user's available
// main models (admin-enabled and not auto-disabled).
func (a *Agent) modelAvailable(modelID string) bool {
	for _, m := range a.Models() {
		if m.ID == modelID {
			return true
		}
	}
	return false
}

// pickAnyMainModel is the task model rule's default: no explicit target →
// ANY available main model (the task is background work; any main model's
// idle slot is fine). The LEAST-LOADED pool wins (busy slots + queued jobs;
// a model with no pool yet is load 0), ties broken by config order. "" when
// no model is available (the caller blocks the task).
func (ts *taskSystem) pickAnyMainModel() string {
	a := ts.a
	models := a.Models()
	if len(models) == 0 {
		return ""
	}
	load := a.sched.Load()
	bestID := ""
	bestLoad := 0
	for _, m := range models {
		l := load[m.ID] // absent pool = no work seen = load 0
		cur := l.Busy + len(l.Waiting)
		if bestID == "" || cur < bestLoad {
			bestID, bestLoad = m.ID, cur
		}
	}
	return bestID
}

// resolveTaskModel applies the task model rule at dispatch: the explicit
// target when the task carries one (the origin never implies a model), else
// any available main model.
func (ts *taskSystem) resolveTaskModel(task *store.Task) string {
	if task.Model != nil && *task.Model != "" {
		return *task.Model
	}
	return ts.pickAnyMainModel()
}

// taskRunDeadline bounds a background task's run. A task stuck somewhere
// unreachable (a lost scheduler wakeup, a hung connection) that never
// settles holds its cron job's skip-while-running gate FOREVER (a task
// whose turn parked with no slot, no socket and zero
// CPU deadlocked its cron job's gate until a server restart). The deadline
// cancels the run's ctx, which settles it (canceled — a terminal state)
// wherever it is parked: a yield, a model call, a tool. Interactive turns
// have no deadline (the user is the watchdog); a task is background work
// — a bound is correct. A var so tests can shorten it.
var taskRunDeadline = time.Hour

// run is the task's lifecycle: CAS the start, resolve the model + create
// the owned conversation (dispatch time — see the task model rule), run the
// work as a normal agent turn, and settle the terminal state (done /
// blocked / canceled) + post the completion summary to the origin when one
// exists.
func (ts *taskSystem) run(handle, taskID string, interactive bool) {
	a := ts.a
	us, err := a.userStore(handle)
	if err != nil {
		return // the user's store is gone: nothing to run or record
	}
	task, err := us.GetTask(taskID)
	if err != nil {
		return // deleted in the meantime
	}
	if task.State != "todo" {
		return // canceled while queued
	}
	if ok, err := us.TaskDepsDone(taskID); err != nil || !ok {
		return // not eligible yet (v1 tasks have no parents — future-proofing)
	}
	// CAS the start: a StopTask that landed between the re-read and this
	// point already set canceled, and this flip simply loses (the task is
	// gone from todo — it never runs).
	if err := us.TransitionTask(taskID, "todo", "in-progress"); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), taskRunDeadline)
	ts.mu.Lock()
	ts.running[taskID] = cancel
	ts.mu.Unlock()
	defer func() {
		ts.mu.Lock()
		delete(ts.running, taskID)
		ts.mu.Unlock()
		cancel()
	}()
	// The owned conversation: kept when a re-run (boot reset) already has
	// one; otherwise created NOW with the dispatch-time resolved model
	// (the task model rule — see resolveTaskModel). A creation failure
	// settles the task blocked (the in-progress→blocked CAS loses cleanly
	// to a racing cancel).
	fail := func() {
		_ = us.TransitionTask(taskID, "in-progress", "blocked")
	}
	convID := ""
	// Settle-release (KV hygiene v2 — supersedes the old system-owned
	// exclusion): a SYSTEM task's owned conversation SAVES its
	// KV cache like any other (normal management for the run's life — a
	// re-run after a boot reset can resume from it), but when the task
	// SETTLES to a terminal state the cache entries are deleted
	// IMMEDIATELY: the conversation is one-shot (a terminal task is never
	// re-dispatched, and a future re-run's fresh prefill is cheap compared
	// to a stale file growing across runs), so a finished conversation's
	// cache file is pure disk waste on the llama host. The re-read sees the
	// state THIS run just settled (a run always ends in a terminal state —
	// the switch below and the fail() paths — or returns early with the
	// task still todo, where convID is "" and this is a no-op). The release
	// is the archive/delete mechanism (unconditional, slot-agnostic, every
	// llama server) — it also clears the pin + holder tracking.
	defer func() {
		if convID == "" {
			return
		}
		t2, err := us.GetTask(taskID)
		if err != nil || t2.Owner != "system" {
			return
		}
		switch t2.State {
		case "done", "blocked", "canceled":
			a.deleteLlamaConversationCache(context.Background(), convID)
			if cerr := us.SetConversationKVBackend(convID, ""); cerr != nil {
				log.Printf("bevin: clearing kv-cache backend tracking for settled task conversation %s: %v", convID, cerr)
			}
		}
	}()
	switch {
	case task.ConversationID != nil && *task.ConversationID != "":
		// Reusing the frozen conversation: drop any pending entry so
		// it cannot leak into a later run.
		ts.mu.Lock()
		delete(ts.pendingPersonas, taskID)
		ts.mu.Unlock()
		convID = *task.ConversationID
	default:
		modelID := ts.resolveTaskModel(task)
		if modelID == "" {
			fail() // no available model: it can't run
			return
		}
		// Persona: the spawn's resolved snapshot (restricted default,
		// never core); a missing pending entry falls back to the
		// snapshot pinned on the task row at spawn (Stage 3), and
		// only an unpinned task falls back to restricted.
		ts.mu.Lock()
		snap, ok := ts.pendingPersonas[taskID]
		delete(ts.pendingPersonas, taskID)
		ts.mu.Unlock()
		if !ok {
			if pinned, perr := store.ParseSnapshot(task.PersonaSnapshot); perr == nil && pinned != nil && !pinned.IsCore() {
				snap = *pinned
			} else {
				snap = jobDefaultSnapshot()
			}
		}
		id, err := a.createTaskConversation(ctx, handle, "task: "+task.Title, modelID, snap)
		if err != nil {
			fail()
			return
		}
		if err := us.SetTaskConversation(taskID, id); err != nil {
			fail()
			return
		}
		convID = id
	}
	// The security review's clean context: the conversation's frozen system prompt is OVERWRITTEN
	// with the review prompt before the first turn — no user profile,
	// no steering (the steering channels are exactly what is under
	// audit; a reviewer steered by them audits with the suspect's
	// eyes). No prefix-cache dependency: nothing has called the model
	// in this conversation yet.
	if task.Title == SecurityReviewTaskTitle {
		if err := a.freezeSecurityReviewPrompt(us, convID); err != nil {
			log.Printf("bevin: security review: freezing the review prompt for %s: %v", convID, err)
		}
	}
	_, reply, terr := a.Turn(withTaskWorkFlags(ctx, interactive), handle, convID, taskWorkMessage(task), nil, nil, 0)
	// The model's own outcome report (advance_task) — consumed once here
	// (even on the error/cancel paths, so a failed run's report never
	// leaks into a later re-run).
	intent, hasIntent := ts.takeTerminalIntent(convID)
	// Job framing ("task" is not a user-facing concept): the push and the origin summary name the JOB
	// that spawned the run; the fallback (a task with no cron origin —
	// shouldn't happen post-fold) keeps the task's title.
	jobID, jobName := "", task.Title
	if job, ok := a.JobForTask(handle, taskID); ok {
		jobID, jobName = job.ID, job.Name
	}
	// The task's pty sessions are bound to the task (task end → the sessions go — a cancel is exactly the standard task op). Runs on every settle path; best-effort.
	a.closeTaskPtySessions(handle, convID)

	switch {
	case ctx.Err() != nil:
		// Canceled (StopTask): whatever ran stays in the task
		// conversation (the audit trail); no summary is posted.
		// A deadline (not a StopTask) is the watchdog's verdict — record
		// it: a run that outlived taskRunDeadline is a bug or a hung
		// dependency, and the task conversation should say so.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			_, _ = us.AppendMessage(convID, roleAssistant, "The run was stopped: it outlived the task deadline ("+taskRunDeadline.String()+").", "", "", nil)
		}
		_ = us.TransitionTask(taskID, "in-progress", "canceled")
	case terr != nil:
		// Infra/model failure: the task is blocked, and its card status
		// area (the conversation's last message) says why. An infra
		// failure beats any report the model managed to make (it is
		// objective).
		_, _ = us.AppendMessage(convID, roleAssistant, "The run failed: "+terr.Error(), "", "", nil)
		_ = us.TransitionTask(taskID, "in-progress", "blocked")
		if a.NotifyTaskTerminal != nil {
			a.NotifyTaskTerminal(handle, jobID, jobName, task.Title, convID, "blocked", "the run failed: "+terr.Error())
		}
	default:
		// The terminal state: the model's report when it made one, the
		// harness default (done) otherwise.
		state := "done"
		if hasIntent {
			state = intent.state
		}
		// The security review's findings push: the report already persists as the
		// conversation's security_review row; when it flagged findings,
		// push the signal line (no findings → no push — the page is
		// the surface, the push is the signal).
		if task.Title == SecurityReviewTaskTitle && state == "done" {
			a.settleSecurityReview(handle, jobID, reply)
		}
		// The completion summary (audit trail + "what the agent learned"):
		// the task's final reply (its advance_task note, when given, posted
		// ahead of it), posted to the origin conversation when one was given.
		// A blocked task posts too — it is exactly the outcome the origin
		// should see.
		//
		// Unified transport (agent messaging v2, spec §10): the post-back is
		// a RESULT agent message — with state (a deleted/closed origin gets
		// a BOUNCED row, the audit survives: no more silent loss) and a
		// marked delivery row (never again an unmarked assistant row — the
		// the sender's own verification search found no
		// trace of "its" result). The task's own conversation keeps the
		// full reply either way (the "conversation = full log" design).
		//
		// ORDER: the row lands BEFORE the state flips — the audit invariant
		// is "a task seen done has its summary in the origin". The flip
		// first, post later (the old order) let an observer of the done
		// state race the delivery and see no trace at all.
		if origin := task.OriginConversationID; origin != nil && *origin != "" {
			summary := reply
			if intent.note != "" {
				summary = intent.note + "\n\n" + reply
			}
			framing := "Job \"" + jobName + "\" is complete:"
			if state == "blocked" {
				framing = "Job \"" + jobName + "\" is blocked:"
			}
			text := framing + "\n\n" + summary
			originConv, gerr := us.GetConversation(*origin)
			switch {
			case gerr != nil:
				// Origin deleted before settle: the send + a bounce
				// (target_deleted) — the audit row survives in the table.
				if _, err := us.SendAgentMessage(convID, *origin, text, store.AgentMsgResult, "", nil); err == nil {
					_, _ = us.BouncePendingAgentMessagesTo(*origin, store.AgentMsgBounceDeleted)
				}
			case originConv.ArchivedAt != nil:
				// Origin closed before settle: the send + a bounce
				// (target_closed).
				if _, err := us.SendAgentMessage(convID, *origin, text, store.AgentMsgResult, "", nil); err == nil {
					_, _ = us.BouncePendingAgentMessagesTo(*origin, store.AgentMsgBounceClosed)
				}
			default:
				// Origin alive: the normal send. An R1 (human-facing) target
				// delivers IMMEDIATELY — the instant post-back, MARKED as an
				// agentmsg row — then wakes (the result acts without the user
				// typing); an R2 target wakes when idle (maybeWake's checks —
				// a deferral keeps it pending for the next trigger).
				if msg, err := us.SendAgentMessage(convID, *origin, text, store.AgentMsgResult, "", nil); err == nil {
					if originConv.OwnerTaskID == nil {
						if _, derr := a.deliverAgentMessage(us, msg, deliverViaSend); derr == nil {
							// The result row landed in history at send —
							// the owed mark carries the wake through the
							// in-flight guard (spec §12 A2).
							a.tasks.noteDeliveredWakeable(handle, *origin)
						}
					} else {
						a.tasks.maybeWake(handle, *origin)
					}
				}
				// A send failure is not fatal to the settle (the reply is in
				// the task's conversation) — same posture as the old path.
			}
		}
		_ = us.TransitionTask(taskID, "in-progress", state)
		// The doc-curation pass's settlement: a DONE pass inspected every file
		// in its fire-time working set (edited ones and judged-fine
		// ones alike) — stamp them, re-arming the 4-week window.
		// Blocked/canceled never reaches here (the stash stays; the
		// retry re-fires the fresh working set).
		if state == "done" && task.Title == DocCurationTaskTitle {
			a.settleDocCuration(handle, us)
		}
		// Web push (the PWA stage 2): the "Job 'X' is done / is
		// blocked" notification (job-framed — the JOBS rule). The summary is
		// the report note (when blocked, that IS
		// the reason), else the final reply — the framing and the
		// first-line truncation happen in the server's fan-out.
		if a.NotifyTaskTerminal != nil {
			summary := reply
			if intent.note != "" {
				summary = intent.note
			}
			a.NotifyTaskTerminal(handle, jobID, jobName, task.Title, convID, state, summary)
		}
	}
	// The post-run wake (spec §4 R2): a message that QUEUED to this
	// conversation while a run was in flight — its send-time wake
	// deferred on the in-flight guard, and the run's turn-end hook
	// fired while the task was still in-progress (the state flips in
	// this settle) — wakes now, for every terminal outcome. A no-op
	// when nothing is pending or within spacing (maybeWake's checks).
	a.tasks.maybeWake(handle, convID)
	// The board's live update: the job's run just
	// settled — the "running" pill goes. (A stopped run settles here
	// too, so the stop button's effect reaches the board.)
	if jobID != "" {
		a.jobChanged(handle, jobID)
	}
}

// taskWorkCtxKey marks a turn as a TASK WORK turn (the wake trigger's
// pattern, wake.go): the turn's content is the task's work message, so
// runTurn persists it as a roleTask row (user-role on the wire — a
// harness instruction, never a user row) and the turn-start relevance
// nudge skips it (the boilerplate opening must not pre-search its own
// text — the self-match that used to nudge every task from every other
// task's indexed opening).
type taskWorkCtxKey struct{}

type interactiveTaskCtxKey struct{}

// withTaskWork marks the turn as a task work turn.
func withTaskWork(ctx context.Context) context.Context {
	return context.WithValue(ctx, taskWorkCtxKey{}, true)
}

// withTaskWorkFlags marks the turn as a task work turn, carrying whether
// it is an interactive_exec job (its no-progress threshold differs).
func withTaskWorkFlags(ctx context.Context, interactive bool) context.Context {
	ctx = withTaskWork(ctx)
	if interactive {
		ctx = context.WithValue(ctx, interactiveTaskCtxKey{}, true)
	}
	return ctx
}

// interactiveTaskFromContext reports whether the turn is an
// interactive_exec job's run.
func interactiveTaskFromContext(ctx context.Context) bool {
	_, ok := ctx.Value(interactiveTaskCtxKey{}).(bool)
	return ok
}

// taskWorkFromContext reports whether the turn is a task work turn.
func taskWorkFromContext(ctx context.Context) bool {
	_, ok := ctx.Value(taskWorkCtxKey{}).(bool)
	return ok
}

// taskWorkMessage frames the task's first turn: the task is a unit worked
// done by the agent — the normal system prompt and tool surface apply, only
// the framing (and the completion-summary contract) is task-specific.
func taskWorkMessage(task *store.Task) string {
	var b strings.Builder
	b.WriteString("You are working a background task to completion.\n\n")
	b.WriteString("Task: " + task.Title + "\n" + task.Description + "\n\n")
	b.WriteString("Work it with your normal tools. When you know how it ended, call advance_task to report it")
	b.WriteString(" (state \"done\", or \"blocked\" with a note on what is missing or stuck) — the task settles on that report. ")
	b.WriteString("Your final reply is recorded as the task's completion summary")
	if task.OriginConversationID != nil && *task.OriginConversationID != "" {
		b.WriteString(" and posted to the conversation the task was created from, for the user's audit trail")
	}
	b.WriteString(" — make it a concise summary of what you did, what you found or learned, and anything the user should know.")
	return b.String()
}

// resetStaleOnBoot (called from NewAgent): a task that was in-progress when
// the process died or restarted cannot resume mid-turn — runtime state is
// in-memory by design — so it resets to todo and is worked again (re-runs
// are safe: the agent's work supersede-merges on top of its earlier half).
// Terminal states are untouched.
func (ts *taskSystem) resetStaleOnBoot() {
	entries, err := os.ReadDir(filepath.Join(ts.a.dataDir, "users"))
	if err != nil {
		return // no users dir yet (a fresh install)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		handle := e.Name()
		us, err := ts.a.userStore(handle)
		if err != nil {
			continue
		}
		tasks, err := us.ListTasks()
		if err != nil {
			continue
		}
		for _, t := range tasks {
			if t.State != "in-progress" {
				continue
			}
			if err := us.SetTaskState(t.ID, "todo"); err != nil {
				continue
			}
			if fresh, err := us.GetTask(t.ID); err == nil {
				ts.dispatch(handle, fresh, false) // recovery re-dispatch: the interactive flag is not persisted
			}
		}
	}
}
