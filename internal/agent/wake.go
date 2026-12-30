package agent

import (
	"context"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// The wake runner (agent messaging v2, spec §5).
//
// A wake = a queued model turn in an R1 or R2 conversation so that an
// action-bearing agent message (R1: result/question; R2: note/question/
// result) is ACTED ON without waiting for the user to type (the point
// of agent-to-agent coordination: a coordinator is not stalled until
// the user happens to be there). A wake is a CONTINUATION turn, not a
// re-run: it runs the conversation's full history + a thin harness
// trigger, and the pending messages are delivered at its turn start as
// agentmsg rows (announceTurnStart) — exactly the delivery a natural
// turn gets.
//
// Event-driven, plus a delayed retry for the two deferrals with no
// natural trigger: the send and the turn-end funnel into maybeWake,
// and a spacing/cap deferral re-arms itself for when the guard
// lapses (scheduleWakeRetry) — a deferral is a delay, not a drop.
// In-flight and run-queued deferrals still rely on the turn-end hook.
// The loop guard is the 5-minute spacing per conversation (no cap — a
// cap is the designed extension if spam is ever observed: per-task/
// per-day + a wake_budget bounce reason).

// wakeSpacing is the loop guard: a wake scheduled within this window of
// the conversation's last wake stays pending and fires at the next
// natural trigger. In an active pair it cools any ping-pong loop to a
// ≥5-minute-per-hop drip, and every hop is a visible bubble (the loop
// is observable and killable). A var as a test seam.
var wakeSpacing = 5 * time.Minute

// wakeConcurrentCap: per-user concurrent-wake cap (4). At the cap the
// schedule defers (no queue timer — the next natural trigger retries).
const wakeConcurrentCap = 4

// wakeTriggerCtxKey marks a turn as a WAKE turn: the turn's content is
// the trigger (a roleCheckin row — user-role on the wire, filtered from
// the UI — never a user row: the trigger is a harness injection, and a
// fake user bubble would lie about who spoke).
type wakeTriggerCtxKey struct{}

// wakeKind distinguishes why a wake turn started: an agent message
// arrived (spec §5), or the idle reflection sweep woke the
// conversation to run its capture check. runTurn derives the turn's
// turnKind from it.
type wakeKind int

const (
	wakeKindAgentMsg wakeKind = iota
	wakeKindReflection
)

type wakeTrigger struct {
	kind    wakeKind
	trigger string
}

// withWakeTrigger marks the turn as a wake turn carrying the trigger
// text (the spec §5 wording, R1 + the user-may-be-away line when the
// recipient is human-facing; the reflection sweep's wording for a
// reflection wake).
func withWakeTrigger(ctx context.Context, kind wakeKind, trigger string) context.Context {
	return context.WithValue(ctx, wakeTriggerCtxKey{}, wakeTrigger{kind: kind, trigger: trigger})
}

// wakeTriggerFromContext reads the wake trigger ("" when the turn is
// not a wake).
func wakeTriggerFromContext(ctx context.Context) (string, wakeKind, bool) {
	t, ok := ctx.Value(wakeTriggerCtxKey{}).(wakeTrigger)
	if !ok {
		return "", 0, false
	}
	return t.trigger, t.kind, true
}

// The spec §5 trigger wording. The wake delivers its pending messages as
// agentmsg rows at the turn's start (announceTurnStart) — AFTER the
// trigger row is appended — while a post-back's row (delivered at settle)
// sits BEFORE it; the trigger therefore points at the MARKED ROWS in the
// history, position-independently (the messages ride the delivery rows,
// not a check-in section: the row IS the delivery).
const wakeTriggerBase = "Agent message(s) from your sibling conversations have arrived as the marked 'bevin from conversation …' rows in this history. Act on them: a question expects a reply via agent_message(to=<sender>, reply_to=<id>); a note/result may not."

// R1 addition (spec §5): the human-facing conversation may have no one
// at the screen — the agent acts within its scope, briefly.
const wakeTriggerR1 = " The user may be away — act within your scope; if you reply in chat, keep it brief and self-explaining (the message bubble above your reply is the record)."

// wakeState is the in-memory wake accounting (per conversation + per
// user; guarded by the taskSystem's mutex). Ephemeral by design — a
// restart drops in-flight wakes (their messages stay pending and fire
// at the next trigger: the queue is the state, the runner is not).
type wakeState struct {
	// inFlight: handle -> the number of wake turns running right now
	// (the per-user concurrent-wake cap's read).
	inFlight map[string]int
	// woken: convID -> a wake is already scheduled/running for this
	// conversation (single-flight: a second schedule is a no-op — the
	// messages stay pending for the next trigger).
	woken map[string]bool
	// owed: convID -> a wakeable message was delivered to the
	// conversation AT SEND (the R1 result's immediate delivery — the
	// row is in history, not pending), and no turn has acted on it
	// yet (spec §12 A2: deferred while a user turn is in flight,
	// fires at turn end). A turn that STARTS clears the mark (its
	// history includes the row — it acts); the wake's own completion
	// clears it too.
	owed map[string]bool
	// retrying: convID -> a delayed retry is already scheduled for a
	// deferred wake (single-flight for the retry itself: one timer
	// per conversation, re-armed only after it fires).
	retrying map[string]bool
	// reflection: convID -> a reflection wake is scheduled/running
	// for this conversation (single-flight: the idle sweep re-peeks
	// every tick, so a duplicate schedule must be a no-op).
	reflection map[string]bool
}

// wakeRetryDelay is the re-check interval for deferrals that have no
// natural trigger of their own (the concurrent-wake cap). Spacing
// deferrals use the remaining window instead.
var wakeRetryDelay = 30 * time.Second

func newWakeState() *wakeState {
	return &wakeState{inFlight: map[string]int{}, woken: map[string]bool{}, owed: map[string]bool{}, retrying: map[string]bool{}, reflection: map[string]bool{}}
}

// taskSystem gains the wake accounting (see newTaskSystem).
var _ = sync.Mutex{}

// maybeWake is the wake runner's single entry (spec §5): called at the
// two event-driven trigger points — a send to a target that can be woken
// (execAgentMessage, the post-back settle) and a conversation's turn just
// ending (wakeAfterTurn) — never from a timer. It schedules a wake turn
// when, in order:
// 1. the target has pending inbound agent messages (after the lazy
// expiry sweep — an expired pending is not woken), OR a wakeable
// message was delivered to it at send (the owed mark — the R1
// result's immediate delivery: the row is in history, not pending);
// 2. some of them can WAKE this recipient type (the policy matrix: R1
// only result/question — a pending R1 result is a failure-mode
// leftover, woken the same way; R2 note/question/result; heartbeat
// NEVER wakes either type — a status ping buys nothing a wake turn
// could do with it);
// 3. the target is IDLE (no in-flight turn — the single-flight guard;
// an R2 task-owned conversation additionally needs no queued task
// run: the run's own turn start delivers the same pending set);
// 4. it is outside the 5-minute spacing (the loop guard — the
// deferral reuses the "stay pending for the next trigger" path);
// 5. the user is under the per-user concurrent-wake cap.
//
// Every deferral is SILENT and RECOVERABLE: the messages stay pending
// (faded bubbles in the UI) and the next natural trigger — a send or a
// turn end touching the conversation — retries.
func (ts *taskSystem) maybeWake(handle, convID string) {
	a := ts.a
	us, err := a.userStore(handle)
	if err != nil {
		return
	}
	// (c) the lazy expiry: a pending whose TTL passed bounces here (the
	// discovery point) and is not woken. Best-effort — a sweep failure
	// is a missed expiry, never a failed trigger.
	_, _ = us.SweepExpiredAgentMessages()
	pending, err := us.PendingAgentMessages(convID)
	if err != nil {
		return
	}
	ts.mu.Lock()
	owedWake := ts.wakes.owed[convID]
	ts.mu.Unlock()
	if len(pending) == 0 && !owedWake {
		return
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		return // deleted in the meantime (its messages bounced with it)
	}
	// (2) the policy: does ANY pending message wake this recipient
	// type? — or did a wakeable message land at send (owed)?
	wakeable := owedWake
	if conv.OwnerTaskID == nil {
		// R1 human-facing: result/question wake (a note/heartbeat keeps
		// the user-turn gate — no waking a human's conversation for
		// context).
		for i := range pending {
			if pending[i].Kind == store.AgentMsgResult || pending[i].Kind == store.AgentMsgQuestion {
				wakeable = true
				break
			}
		}
	} else {
		// R2 agent-facing: note/question/result wake; heartbeat never.
		for i := range pending {
			if pending[i].Kind != store.AgentMsgHeartbeat {
				wakeable = true
				break
			}
		}
	}
	if !wakeable {
		return
	}
	ts.mu.Lock()
	// retryDelay is set by a deferral that needs a timer (spacing/cap);
	// the lock is released before scheduleWakeRetry (it takes ts.mu).
	var retryDelay time.Duration
	defer func() {
		ts.mu.Unlock()
		if retryDelay > 0 {
			ts.scheduleWakeRetry(handle, convID, retryDelay)
		}
	}()
	// (3) single-flight: a wake already scheduled/running, or a turn
	// in flight, owns this conversation.
	if ts.wakes.woken[convID] {
		return
	}
	if a.isInflight(handle, convID) {
		return
	}
	// (3b) R2: a queued task run delivers the same pending set at its
	// turn start (or the run's turn-end hook wakes after it).
	var task *store.Task
	if conv.OwnerTaskID != nil {
		t, terr := us.GetTask(*conv.OwnerTaskID)
		if terr != nil {
			return // the owning task is gone: the messages bounce at the
			// next contact point
		}
		if t.State == "todo" || t.State == "in-progress" {
			return
		}
		task = t
	}
	// (4) the loop guard: within the spacing of the last wake → defer.
	var lastWake string
	if task != nil {
		lastWake = task.LastWakeAt
	} else {
		lastWake = conv.LastWakeAt
	}
	if lastWake != "" {
		if t, perr := time.Parse(time.RFC3339, lastWake); perr == nil && time.Since(t) < wakeSpacing {
			// Deferral is a delay, not a drop: no natural trigger is
			// guaranteed (an idle origin has no turn end), so re-arm
			// for the remainder of the window (deferred to after
			// ts.mu is released).
			retryDelay = wakeSpacing - time.Since(t)
			return
		}
	}
	// (5) the per-user concurrent-wake cap.
	if ts.wakes.inFlight[handle] >= wakeConcurrentCap {
		retryDelay = wakeRetryDelay
		return
	}
	// Commit: stamp the spacing clock + the single-flight mark + the
	// cap count, then run. The stamp precedes the turn: a wake that
	// wedges (the deadline cancels it) still holds the spacing — the
	// messages stay pending for the next trigger, exactly the deferral
	// path.
	at := time.Now().UTC().Format(time.RFC3339)
	if task != nil {
		_ = us.SetTaskLastWake(task.ID, at)
	} else {
		_ = us.SetConversationLastWake(convID, at)
	}
	ts.wakes.woken[convID] = true
	ts.wakes.inFlight[handle]++
	go ts.runWake(handle, convID, at)
}

// runWake is the wake turn's goroutine: a normal turn on the
// conversation (full history + the thin trigger) bounded by
// taskRunDeadline — a wedged wake cancels exactly like a task run and
// must not leave the conversation in-flight (the enterInflight/
// leaveInflight bracket inside the turn covers that; the deadline
// covers the model call that never returns).
func (ts *taskSystem) runWake(handle, convID, stamp string) {
	defer func() {
		ts.mu.Lock()
		ts.wakes.woken[convID] = false
		// The wake turn's history included the delivered-at-send row
		// (it was in the store before the turn started) — the debt is
		// paid.
		delete(ts.wakes.owed, convID)
		ts.wakes.inFlight[handle]--
		if ts.wakes.inFlight[handle] <= 0 {
			delete(ts.wakes.inFlight, handle)
		}
		ts.mu.Unlock()
	}()
	a := ts.a
	us, err := a.userStore(handle)
	if err != nil {
		return
	}
	// R1 (human-facing) gets the user-may-be-away line; R2 (a task's
	// conversation) does not — there is no user at the screen, the
	// other bevin instance is.
	trigger := wakeTriggerBase
	if conv, gerr := us.GetConversation(convID); gerr == nil && conv.OwnerTaskID == nil {
		trigger += wakeTriggerR1
	}
	ctx, cancel := context.WithTimeout(context.Background(), taskRunDeadline)
	defer cancel()
	ctx = withWakeTrigger(ctx, wakeKindAgentMsg, trigger)
	// The turn's userText is EMPTY: the wake branch of runTurn appends
	// the trigger as a harness (roleCheckin) row instead of a user row.
	// The error is swallowed ON PURPOSE: the wake's job is to give the
	// messages a turn; a failed wake leaves them pending for the next
	// trigger (the deferral path), and no one is watching this
	// goroutine — a return value would be dead code.
	_, _, _ = a.Turn(ctx, handle, convID, "", nil, nil, 0)
	_ = stamp
}

const reflectionWakeTrigger = "Idle reflection: the previous turn cleared the real-work bar and no new user turn arrived within an hour. This turn exists only to run the reflection check — the nudge rides the turn-start checkin row. Run the bounded capture/align check, then stop; do not continue the previous work."

// scheduleReflectionWake starts the idle-reflection wake for a due
// stamp (the reflection sweep's delivery B): a harness-triggered turn
// whose start takes the stamp through announceTurnStart, exactly like
// a user turn. Single-flight per conversation (a scheduled or running
// reflection wake — or any other wake, or a running turn — suppresses
// duplicates; the sweep re-peeks every tick, so a wake that fails
// before its turn start retries on the next tick). The stamp itself
// is NOT consumed here — the turn start takes it, so a user returning
// first still wins the delivery.
func (ts *taskSystem) scheduleReflectionWake(handle, convID string) {
	ts.mu.Lock()
	if ts.wakes.reflection[convID] || ts.wakes.woken[convID] || ts.a.isInflight(handle, convID) {
		ts.mu.Unlock()
		return
	}
	ts.wakes.reflection[convID] = true
	ts.mu.Unlock()
	go ts.runReflectionWake(handle, convID)
}

// runReflectionWake is the reflection wake's goroutine: a harness turn
// on the conversation (empty userText, the trigger as a roleCheckin
// row) bounded by taskRunDeadline, like runWake. The error is
// swallowed ON PURPOSE: a failed wake leaves the stamp pending for the
// next sweep tick, and no one is watching this goroutine.
func (ts *taskSystem) runReflectionWake(handle, convID string) {
	defer func() {
		ts.mu.Lock()
		delete(ts.wakes.reflection, convID)
		ts.mu.Unlock()
	}()
	a := ts.a
	us, err := a.userStore(handle)
	if err != nil {
		return
	}
	// A user turn that started after the sweep peeked may already have
	// taken the stamp — then there is nothing to reflect on.
	conv, gerr := us.GetConversation(convID)
	if gerr != nil || conv.ReflectionNudge == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), taskRunDeadline)
	defer cancel()
	ctx = withWakeTrigger(ctx, wakeKindReflection, reflectionWakeTrigger)
	_, _, _ = a.Turn(ctx, handle, convID, "", nil, nil, 0)
}

// wakeAfterTurn is the turn-end trigger (spec §5.2): called from the
// turn's exit bracket, AFTER the conversation's in-flight status
// cleared — pending inbound that arrived MID-TURN (a reply to a message
// delivered at this turn's start, a send that deferred on the
// in-flight guard) gets its wake now. A no-op when nothing is pending
// or within spacing (maybeWake's checks).
func (a *Agent) wakeAfterTurn(handle, convID string) {
	a.tasks.maybeWake(handle, convID)
}

// noteDeliveredWakeable records that a WAKEABLE message was delivered to
// the conversation at SEND — the R1 result's immediate delivery (spec
// §4: the row lands in history, not the pending queue) — and retries the
// wake: it fires when the target is idle, or defers on the in-flight
// guard (the owed mark survives to the turn-end trigger: spec §12 A2).
// Only the wakeable at-send path calls it (an R1 result — a pending R1
// question carries the wake through the pending gate instead).
func (ts *taskSystem) noteDeliveredWakeable(handle, convID string) {
	ts.mu.Lock()
	ts.wakes.owed[convID] = true
	ts.mu.Unlock()
	ts.maybeWake(handle, convID)
}

// scheduleWakeRetry re-checks maybeWake after delay for a deferred
// wake, so a deferral with no natural trigger (spacing, cap) fires
// when the guard lapses instead of waiting for the user to type.
// Single-flight per conversation: at most one timer outstanding.
func (ts *taskSystem) scheduleWakeRetry(handle, convID string, delay time.Duration) {
	if delay < time.Second {
		delay = time.Second
	}
	ts.mu.Lock()
	if ts.wakes.retrying[convID] {
		ts.mu.Unlock()
		return
	}
	ts.wakes.retrying[convID] = true
	ts.mu.Unlock()
	go func() {
		time.Sleep(delay)
		ts.mu.Lock()
		delete(ts.wakes.retrying, convID)
		ts.mu.Unlock()
		ts.maybeWake(handle, convID)
	}()
}

// clearOwedWake drops the owed mark when a turn on the conversation
// STARTS: the turn's history includes everything delivered before it,
// so the debt is paid by this turn (a wake at its end would re-act on
// rows the model just saw).
func (ts *taskSystem) clearOwedWake(convID string) {
	ts.mu.Lock()
	delete(ts.wakes.owed, convID)
	ts.mu.Unlock()
}

// (sync is referenced by the wake accounting's mutex (taskSystem); keep
// the import alive for the type's documentation.)
var _ = sync.Mutex{}
