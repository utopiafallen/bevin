package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// REFLECTION NUDGE — after a work session, nudge the agent to capture
// what is reusable (a skill, a workspace doc, a memory — the
// knowledge-store policy) and to align the loaded skill surface with
// the next request (load what it needs, unload what it no longer calls
// for), with a bounded budget, silent when there is nothing to do.
//
// Shape: a SIGNAL plus two delivery paths — the action never runs in
// the completing turn (turn completion is never derailed):
//
//   - Signal (sync, no model spend): when a turn settles successfully
//     after clearing the "real work" bar (at least
//     reflectionNudgeMinToolCalls issued tool calls), runTurn stamps
//     the conversation (the store's v30 column) with a compact
//     payload: the reply row's seq, the stamp time, the call count,
//     and the head of the final reply (the re-reading anchor).
//   - Delivery A (next turn start, preferred): announceTurnStart
//     takes the stamp atomically and rides the nudge on the turn's
//     checkin row — the work is still verbatim in context (the
//     highest-fidelity identification), and the marginal cost is a
//     small judgment inside a turn the user already pays for.
//   - Delivery B (idle sweep, the deadline): if the user sends no new
//     turn within reflectionNudgeDelay, the periodic sweep takes the
//     due stamps and appends them as checkin rows — a no-activity
//     append (AppendSystemRow: an idle conversation must not light up
//     as "recent activity", and the tab nudge is moot — the UI
//     filters the row). The row rides the next turn whenever that
//     comes; the reply snippet re-anchors the work if the context
//     compacted in the meantime.
//
// Both paths take the same flag through the store's CAS (Take*), so a
// double delivery is impossible. Everything is best-effort: a blip is
// a missed nudge, never a failed turn.
const (
	// reflectionNudgeMinToolCalls: the "real work" bar — a turn that
	// issued at least this many tool calls stamps the flag (below it,
	// the turn is small talk and the nudge is noise). The Agent field
	// overrides (tests shorten it; 0 = this default).
	reflectionNudgeMinToolCalls = 8
	// reflectionNudgeDelay: the stamp's deadline — if the user doesn't
	// send a new turn within this window, the idle sweep delivers the
	// nudge anyway.
	reflectionNudgeDelay = 1 * time.Hour
	// reflectionSweepInterval: the idle sweep's cadence (a stamp waits
	// at most delay + interval for delivery; the ingest sweep's shape
	// — fileingest.go).
	reflectionSweepInterval = 5 * time.Minute
	// reflectionNudgeReplyMax: how much of the final reply the stamp
	// carries (the re-reading anchor — the full reply stays on the
	// conversation's own row).
	reflectionNudgeReplyMax = 200
)

// reflectionNudgePayload — the stamp's JSON (the v30 column): seq =
// the flagged turn's reply row's seq (the user hasn't returned = no
// user row after it), at = the stamp time (the sweep's deadline),
// calls = the turn's issued tool calls, reply = the head of the final
// reply (the re-reading anchor).
type reflectionNudgePayload struct {
	Seq   int    `json:"seq"`
	At    string `json:"at"`
	Calls int    `json:"calls"`
	Reply string `json:"reply,omitempty"`
	// PersonaCheck (Stage 2, Section 10): the turn involved job
	// creation, external contact, or a new audience/context, so the
	// persona check rides alongside capture/align. Ordinary private
	// 1:1 work leaves it false — the nudge stays silent on personas.
	PersonaCheck bool `json:"persona_check,omitempty"`
}

// reflectionNudgeMin — the "real work" bar (the test/admin override,
// 0 = the default).
func (a *Agent) reflectionNudgeMin() int {
	if a.ReflectionNudgeMinToolCalls > 0 {
		return a.ReflectionNudgeMinToolCalls
	}
	return reflectionNudgeMinToolCalls
}

// maybeStampReflectionNudge — the SIGNAL (the turn-end gate): a
// successfully settled USER conversation turn that cleared the bar
// stamps the flag for the next turn start (or the idle sweep). System
// conversations (task-owned, security review) are out — the nudge is
// for the user's work sessions. Best-effort: a blip is a missed
// nudge, never a failed turn.
// personaCheckNeeded reports whether a turn's tool calls involved
// job creation, external contact, or a new audience/context — the
// only turns whose reflection nudge carries the persona check
// (Section 10). Ordinary private 1:1 work (remember, search, exec…)
// is silent.
func personaCheckNeeded(toolNames []string) bool {
	for _, name := range toolNames {
		switch name {
		case "cron_define", "interactive_exec", "send_agent_mail", "agent_message":
			return true
		}
	}
	return false
}

func (a *Agent) maybeStampReflectionNudge(us *store.UserStore, conv *store.Conversation, reviewConv bool, turnToolCalls int, seq int, replyText string, toolNames []string) {
	if conv.OwnerTaskID != nil || reviewConv || turnToolCalls < a.reflectionNudgeMin() {
		return
	}
	p := reflectionNudgePayload{Seq: seq, At: nowUTC(), Calls: turnToolCalls, Reply: reflectionReplySnippet(replyText), PersonaCheck: personaCheckNeeded(toolNames)}
	payload, err := json.Marshal(p)
	if err != nil {
		return
	}
	if err := us.SetConversationReflectionNudge(conv.ID, string(payload)); err != nil {
		log.Printf("reflection nudge stamp %s: %v", conv.ID, err)
	}
}

// reflectionReplySnippet — the head of the final reply for the stamp:
// whitespace flattened (the nudge line is one logical line) and cut to
// reflectionNudgeReplyMax runes.
func reflectionReplySnippet(text string) string {
	flat := strings.Join(strings.Fields(text), " ")
	if len([]rune(flat)) <= reflectionNudgeReplyMax {
		return flat
	}
	return string([]rune(flat)[:reflectionNudgeReplyMax]) + "…"
}

// renderReflectionNudge — the nudge line that rides the conversation's
// checkin row. Bounded and self-limiting (the design's derailment
// guard): at most 4 tool calls on two checks — capture reusable
// substance (the knowledge-store policy) and align the skill surface
// to the incoming request (load what it needs, unload what it no
// longer calls for) — silent when both come up empty, never a detour.
// delayed = the stamp is past its deadline (the context may have
// compacted — the reply snippet is the re-reading anchor).
func renderReflectionNudge(p reflectionNudgePayload, delayed bool) string {
	b := strings.Builder{}
	fmt.Fprintf(&b, "REFLECTION NUDGE: the turn before this one issued %d tool calls — a work session that may carry reusable substance.", p.Calls)
	if p.Reply != "" {
		fmt.Fprintf(&b, " It ended with: %q.", p.Reply)
	}
	if delayed {
		b.WriteString(" If that work is no longer in your context, re-read it from the conversation's history before deciding.")
	}
	b.WriteString(" Before addressing the user's request, spend at most 4 tool calls on two checks — capture: apply the knowledge-store policy to the work just done: a skill (a repeatable procedure), a workspace doc (how the project works), or a memory (a durable fact); align: load a skill the request needs that is not loaded, unload any it no longer calls for (the loaded set should fit the work ahead, not what just finished). If nothing is reusable and the surface already fits, proceed silently — do not mention the checks.")
	if p.PersonaCheck {
		b.WriteString(" Persona check: that turn created a job, contacted someone externally, or opened a new audience/context — was it run under the restricted default or core when a specific persona was needed, and does this new context deserve a persona? If so, draft one for the user to confirm; never self-activate a persona, and never change this conversation's frozen persona.")
	}
	return b.String()
}

// startReflectionSweep launches the idle sweep (the Agent's background
// loops — the same shape as the ingest sweep and the cron tick's
// goroutine).
func (a *Agent) startReflectionSweep(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(reflectionSweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.sweepReflectionNudges(context.WithoutCancel(ctx))
			}
		}
	}()
}

// sweepReflectionNudges runs one idle pass over every user store (the
// tick's pattern: read the users dir, open each store): take the
// stamps that are due (deadline passed, the user hasn't returned since
// the stamped turn — the store's TakeDueReflectionNudges is atomic)
// and append them as checkin rows.
func (a *Agent) sweepReflectionNudges(ctx context.Context) {
	entries, err := os.ReadDir(filepath.Join(a.dataDir, "users"))
	if err != nil {
		return // no users dir yet (a fresh install)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		handle := e.Name()
		us, err := a.userStore(handle)
		if err != nil {
			continue
		}
		due, err := us.TakeDueReflectionNudges(reflectionNudgeDelay)
		if err != nil {
			log.Printf("reflection sweep %s: %v", handle, err)
			continue
		}
		for convID, payload := range due {
			var p reflectionNudgePayload
			if err := json.Unmarshal([]byte(payload), &p); err != nil {
				continue // corrupt stamp — drop it (a blip, never a wedge)
			}
			if err := us.AppendSystemRow(convID, roleCheckin, renderReflectionNudge(p, true)); err != nil {
				log.Printf("reflection sweep %s/%s: %v", handle, convID, err)
			}
		}
	}
}
