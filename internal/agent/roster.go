package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// Turn-start awareness (concurrent-instances design, layers 2+4): the roster
// (who is active, what each sibling conversation is doing), the purpose
// nudge (the sole updater of the rolling purpose), and the delivery of
// queued sibling messages — announced as ONE UI-hidden checkin row (the
// existing check-in pattern: user-role on the wire, filtered from the UI).
//
// The coordination machinery is AWARENESS, not exclusion: no leases, no
// claims, no tracking of what the harness can't see. The in-memory state
// below (in-flight set, last-announced snapshots, seen-nudge set) is
// deliberately ephemeral — a restart re-announces the full roster, which is
// correct: a cold start knows nothing. The purpose-nudge counter is the one
// exception — it lives on the conversation row (store v21), because
// staleness is a fact about the conversation, not about the process.
const (
	// purposeNudgeCadence: the purpose nudge fires EVERY this many user
	// turns per conversation (turns 3, 6, 9, … until answered) — a
	// background whisper that re-arms after each nudge instead of
	// demanding attention every turn; set_purpose restarts the count.
	purposeNudgeCadence = 3
)

// rosterQuietGrace: a sibling whose last activity is within this window is
// "active" on the roster (presence-only — the roster shows who is RUNNING
// or recently ACTIVE, never the long tail of idle conversations). A var as
// a test seam (tests shrink it to 0 to age a sibling into idle
// deterministically).
var rosterQuietGrace = 15 * time.Minute

// rosterState is the in-memory awareness state (all maps keyed per
// conversation; guarded by one mutex — the operations are short and the
// contention is one announcement per turn per conversation).
type rosterState struct {
	mu sync.Mutex
	// inflight: handle -> convID -> a turn is running right now (a turn
	// marks itself on entry and clears on exit — the "running" roster
	// state, the only live signal a sibling can get).
	inflight map[string]map[string]bool
	// snap: convID -> (other convID -> the line last announced to it).
	// Delta-only announcements: a line is re-announced only when it
	// changed since this conversation last saw the roster.
	snap map[string]map[string]string
}

func newRosterState() *rosterState {
	return &rosterState{
		inflight: map[string]map[string]bool{},
		snap:     map[string]map[string]string{},
	}
}

// enterInflight / leaveInflight bracket a turn: the conversation shows as
// "running" to its siblings for the turn's whole duration (a concurrent
// turn in a sibling sees this one's live state).
func (a *Agent) enterInflight(handle, convID string) {
	a.roster.mu.Lock()
	defer a.roster.mu.Unlock()
	if a.roster.inflight[handle] == nil {
		a.roster.inflight[handle] = map[string]bool{}
	}
	a.roster.inflight[handle][convID] = true
}

func (a *Agent) leaveInflight(handle, convID string) {
	a.roster.mu.Lock()
	defer a.roster.mu.Unlock()
	if set := a.roster.inflight[handle]; set != nil {
		delete(set, convID)
	}
}

// isInflight reports whether a turn is RUNNING for the conversation
// (the roster's live signal).
func (a *Agent) isInflight(handle, convID string) bool {
	a.roster.mu.Lock()
	defer a.roster.mu.Unlock()
	return a.roster.inflight[handle][convID]
}

// turnPendingInc / turnPendingDec bracket a turn (runScheduled, before
// Submit / after it fully exits): the conversation counts as busy for
// the send path while one of its turns is queued in a pool or running.
func (a *Agent) turnPendingInc(handle, convID string) {
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()
	if a.turnPending[handle] == nil {
		a.turnPending[handle] = map[string]int{}
	}
	a.turnPending[handle][convID]++
}

func (a *Agent) turnPendingDec(handle, convID string) {
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()
	if set := a.turnPending[handle]; set != nil {
		if set[convID] <= 1 {
			delete(set, convID)
		} else {
			set[convID]--
		}
	}
}

// TurnPending reports whether a turn of the conversation is pending
// (queued for a model-slot) or running — the send path's busy signal
// (a user message while it is true ENQUEUEs: delivered by the running
// turn's boundaries or the pending turn's start, never a second
// concurrent turn).
func (a *Agent) TurnPending(handle, convID string) bool {
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()
	return a.turnPending[handle][convID] > 0
}

// lockTurn blocks until no other turn of the conversation is running,
// then holds the conversation's turn mutex for the caller. runScheduled
// takes it around Submit: the scheduler serializes by model slot, not
// by conversation, so without it a wake landing mid-turn runs its loop
// concurrently with the running turn — both re-read the same history
// and both persist the same final answer. The returned unlock releases
// the mutex; a second turn waits here and re-reads history only after
// the first settles.
func (a *Agent) lockTurn(handle, convID string) func() {
	a.turnLocksMu.Lock()
	if a.turnLocks[handle] == nil {
		a.turnLocks[handle] = map[string]*sync.Mutex{}
	}
	m, ok := a.turnLocks[handle][convID]
	if !ok {
		m = &sync.Mutex{}
		a.turnLocks[handle][convID] = m
	}
	a.turnLocksMu.Unlock()
	m.Lock()
	return m.Unlock
}

// waitBackground blocks (up to bound) until the agent's background work
// is quiescent — no turn in flight, no wake scheduled/running, no live
// task run. Close uses it so nothing writes into the stores after they
// close. The wake accounting is the load-bearing read: a wake counts in
// wakes.inFlight BEFORE its goroutine starts (a scheduled-but-not-yet-
// entered turn is invisible to the roster's in-flight set), and a task
// run counts in tasks.running from dispatch to settle. Nil-safe (a zero
// Agent — hand-built in tests — has no task system or roster).
func (a *Agent) waitBackground(bound time.Duration) {
	deadline := time.Now().Add(bound)
	for {
		runs, wakes := 0, 0
		if a.tasks != nil {
			a.tasks.mu.Lock()
			runs = len(a.tasks.running)
			for _, n := range a.tasks.wakes.inFlight {
				wakes += n
			}
			a.tasks.mu.Unlock()
		}
		turns := 0
		if a.roster != nil {
			a.roster.mu.Lock()
			for _, set := range a.roster.inflight {
				turns += len(set)
			}
			a.roster.mu.Unlock()
		}
		if runs == 0 && wakes == 0 && turns == 0 {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// rosterStateWord is the roster's state word for a sibling conversation +
// whether it is IN the roster at all. The roster is presence-only: running
// (a turn in-flight right now — the turn bracket) or active (activity
// within the quiet grace). Idle siblings are not roster entries: the user's
// conversation list is unbounded in theory, and the announcement must stay
// bounded to who is actually around. A lazy classification (no timers, no
// events): "no LLM work observed recently" is what "active" actually means.
// An unparseable activity timestamp is treated as active (presence errs
// toward showing, not hiding, a sibling).
func rosterStateWord(c store.Conversation, inFlight bool) (state string, present bool) {
	if inFlight {
		return "running", true
	}
	t, err := time.Parse(time.RFC3339, c.LastActivityAt)
	if err != nil {
		return "active", true
	}
	if time.Since(t) <= rosterQuietGrace {
		return "active", true
	}
	return "", false
}

// rosterLine: one roster entry. The id is what agent_message takes (the
// model needs no other lookup). No purpose = title only — an unstated
// purpose degrades to the title, never asserts a dead world.
func rosterLine(c store.Conversation, state string) string {
	line := fmt.Sprintf("%s · %q", state, c.Title)
	if c.Purpose != "" {
		line += " — " + c.Purpose
	}
	return line + fmt.Sprintf(" (conv %s)", c.ID)
}

// announceTurnStart runs at the start of every user turn (and every WAKE
// turn), after the turn's triggering row is persisted: it delivers the
// conversation's queued inbound agent messages as FIRST-CLASS agentmsg
// rows (the row IS the delivery — the visible bubble + the model's wire
// framing; spec §7) and EMITS each delivery as a stream chunk (the
// streaming tab renders the row LIVE, in the persisted order — a viewer
// with no live stream — a wake turn's, or a gone client — simply never
// sees the chunk; the row is already on the record for its next history
// pull), assembles the turn-start checkin — roster delta,
// the sender-side receipts (spec §8), the purpose nudge (when due), the
// relevance nudge (delta-only) — and, if any part is non-empty, appends
// ONE roleCheckin row (in the model's request, filtered from the UI).
// The roster snapshot updates when the roster part was announced; each
// queued message is marked delivered only after ITS delivery row was
// appended (a failed append leaves it queued for the next trigger).
func (a *Agent) announceTurnStart(ctx context.Context, us *store.UserStore, handle, convID, userText string, self *store.Conversation, emit func(provider.Chunk) error) error {
	convs, err := us.ListConversations()
	if err != nil {
		return err
	}
	// The lazy expiry (spec §9b): the check-in build sweeps BEFORE it
	// renders — an expired row bounces and never delivers (and is never
	// woken: the wake trigger sweeps the same way).
	_, _ = us.SweepExpiredAgentMessages()
	pending, err := us.PendingAgentMessages(convID)
	if err != nil {
		return err
	}
	// The queued sibling messages, delivered NOW — one first-class row
	// per message (spec §7). The delivery path lands on the queue row's
	// delivery_ref (the receipt's "delivered (wake/turn/send)"): a wake
	// turn (its trigger rides the ctx) marks via=wake, a natural user
	// turn via=turn. A failed append leaves the message pending for the
	// next trigger (the deferral path) — a delivery row never fails the
	// turn.
	via := deliverViaTurn
	if _, _, isWake := wakeTriggerFromContext(ctx); isWake {
		via = deliverViaWake
	}
	for i := range pending {
		row, err := a.deliverAgentMessage(us, &pending[i], via)
		if err != nil {
			// best-effort: it stays pending (the UI's faded bubble
			// stands — the message is on the record, undelivered)
			continue
		}
		// The live view (spec §7): the streaming tab renders the
		// delivery row as it lands (in the persisted order — between
		// the user row and the turn's rows), tagged with the row's
		// seq. Best-effort: a gone client swallows the write (the row
		// is already persisted; the viewer's next history pull has
		// it).
		if emit != nil {
			ch := provider.Chunk{AMSeq: row.Seq, AMKind: row.AMKind, AMFrom: row.FromDisplay, AMContent: row.Content, AMAttach: row.AMAttach, AMCreatedAt: row.CreatedAt}
			if row.AgentMessageID != nil {
				ch.AMMsgID = *row.AgentMessageID
			}
			if row.AMReplyTo != nil {
				ch.AMReplyTo = *row.AMReplyTo
			}
			_ = emit(ch)
		}
	}

	// The roster: the siblings PRESENT right now (presence-only — see
	// rosterStateWord).
	newSnap := map[string]string{}
	convExists := map[string]bool{}
	var lines []string
	a.roster.mu.Lock()
	oldSnap := a.roster.snap[convID]
	firstAnnounce := oldSnap == nil
	a.roster.mu.Unlock()
	for _, c := range convs {
		convExists[c.ID] = true
		if c.ID == convID {
			continue
		}
		state, present := rosterStateWord(c, a.isInflight(handle, c.ID))
		if !present {
			continue
		}
		line := rosterLine(c, state)
		newSnap[c.ID] = line
		switch {
		case firstAnnounce:
			lines = append(lines, line)
		case oldSnap[c.ID] == "":
			lines = append(lines, "+ "+line)
		case oldSnap[c.ID] != line:
			lines = append(lines, "~ "+line)
		}
	}
	// Departures (in the last snapshot, not present now): deleted ("no
	// longer exists") vs simply went idle ("went idle" — it still exists).
	if !firstAnnounce {
		for id, line := range oldSnap {
			if _, ok := newSnap[id]; ok {
				continue
			}
			if convExists[id] {
				lines = append(lines, "- "+line+" (went idle)")
			} else {
				lines = append(lines, "- "+line+" (no longer exists)")
			}
		}
	}

	// The sender-side receipts (spec §8 — STATE ONLY: this computation
	// never schedules a model turn): what happened to the messages THIS
	// conversation sent since its last turn (delivered + via which
	// path, awaiting-reply for questions, pending age, bounced). The
	// "since" watermark is the sender's last activity BEFORE this
	// turn's triggering row (self is the pre-turn snapshot).
	receipts := a.senderReceiptLines(us, self)

	// The rolling-purpose nudge (the sole updater). It fires regardless of
	// whether any sibling is present: the purpose also labels this
	// conversation in the user's chat list, so it serves the user directly,
	// not only the siblings. The counter lives on the conversation row (the
	// bump is the increment — see the file header).
	var nudgeLine string
	if turns, err := us.BumpConversationPurposeTurns(convID); err != nil {
		return err
	} else if turns%purposeNudgeCadence == 0 {
		if self.Purpose == "" {
			nudgeLine = "PURPOSE CHECK: this conversation has no stated purpose — call set_purpose to state it (a short phrase, goal-first). It labels this conversation in the user's chat list and on your siblings' roster."
		} else {
			nudgeLine = fmt.Sprintf("PURPOSE CHECK: the stated purpose is %d turns old — if what this conversation is doing has drifted, call set_purpose to refresh it.", turns)
		}
	}

	// The relevance nudge: a
	// hint that possibly relevant data exists (memories, other
	// conversations' turns, doc chunks), pre-searched over the
	// user's own message (referenced in the row, not re-quoted;
	// see renderNudge). Delta-only against the
	// conversation's PERSISTED tracker (nudge_seen on the row — survives
	// a restart; the context compaction resets it): already-nudged hits
	// are not re-nudged. Best-effort: a search or tracker failure is a
	// missed hint, never a failed turn. SKIPPED on a task work turn
	// (the roleTask opening, tasks.go's ctx marker): the opening is
	// boilerplate — pre-searching it would only self-match the other
	// tasks' indexed history; the task's own turns run their nudges as
	// usual (the model-loop nudge searches the model's text, not the
	// opening).
	var freshKeys []string
	var relevanceLine string
	if !taskWorkFromContext(ctx) {
		relevanceLine, freshKeys = a.nudgeCheckinLine(ctx, us, handle, convID, userText, "the user's last message", nudgeThresholdUser)
		if relevanceLine != "" {
			if nudgeLine == "" {
				nudgeLine = relevanceLine
			} else {
				nudgeLine += "\n\n" + relevanceLine
			}
		}
	}

	// The reflection nudge (REFLECTION NUDGE): the previous turn's
	// stamp — taken atomically (the idle sweep takes the same flag at
	// its deadline; the store's CAS makes a double delivery
	// impossible). Prepend: the bounded capture check runs before
	// anything else this turn. The work is still verbatim in context
	// (the highest-fidelity identification) — and if the stamp is
	// already past its deadline, the line says to re-read it from
	// history first.
	if payload, ok, terr := us.TakeReflectionNudge(convID); terr == nil && ok {
		var p reflectionNudgePayload
		if json.Unmarshal([]byte(payload), &p) == nil {
			delayed := false
			if at, perr := time.Parse(time.RFC3339, p.At); perr == nil {
				delayed = time.Since(at) > reflectionNudgeDelay
			}
			line := renderReflectionNudge(p, delayed)
			if nudgeLine == "" {
				nudgeLine = line
			} else {
				nudgeLine = line + "\n\n" + nudgeLine
			}
		}
	}

	if len(lines) == 0 && len(receipts) == 0 && nudgeLine == "" {
		return nil
	}
	var b strings.Builder
	if len(lines) > 0 {
		if firstAnnounce {
			b.WriteString("Other conversations of yours (who is around right now — running = a turn is in progress, active = recent activity):\n")
		} else {
			b.WriteString("Changes among your other conversations since your last turn (+ new, ~ changed, - gone):\n")
		}
		for _, l := range lines {
			b.WriteString(l + "\n")
		}
		b.WriteString("\n")
	}
	if len(receipts) > 0 {
		b.WriteString("Messages you sent since your last turn:\n")
		for _, l := range receipts {
			b.WriteString(l + "\n")
		}
		b.WriteString("\n")
	}
	if nudgeLine != "" {
		b.WriteString(nudgeLine + "\n")
	}
	text := strings.TrimRight(b.String(), "\n")
	if _, err := us.AppendMessage(convID, roleCheckin, text, "", "", nil); err != nil {
		return err
	}
	// The nudged hits are in this conversation's history now — record
	// them in the PERSISTED tracker (marked only on a persisted row: the
	// tracker must mean "surfaced", so it advances with the row, not
	// before it). Best-effort: a failed mark re-nudges the same hits
	// next turn (a duplicate hint, not a failure).
	if len(freshKeys) > 0 {
		_ = us.AddConversationNudgeSeen(convID, freshKeys)
	}
	// The snapshot tracks what was ANNOUNCED about the siblings (the
	// message/nudge sections don't change it).
	if len(lines) > 0 {
		a.roster.mu.Lock()
		a.roster.snap[convID] = newSnap
		a.roster.mu.Unlock()
	}
	// The delivered messages were marked at delivery (each after its row
	// persisted) — there is nothing left to mark here.
	return nil
}
