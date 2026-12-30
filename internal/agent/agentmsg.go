package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// Inter-agent delivery + sender receipts (agent messaging v2, spec §7, §8).
//
// Every delivered agent message becomes a first-class row in the TARGET
// conversation (role agentmsg — the row IS the delivery: the user's
// system-class bubble AND the model's self-describing wire message).
// Delivery is the harness's job at the points the policy matrix
// names: the target's turn start (announceTurnStart — a user turn or a
// wake turn), for an R1 result IMMEDIATELY at send, and mid-loop at a
// tool-batch boundary (deliverPendingAgentMessagesMidLoop — wakeable
// kinds only, so a peer's message reaches a running turn without
// waiting for it to end; turn-start and the wake deferral stay as
// fallbacks for idle conversations). The queue row
// is marked delivered only AFTER the delivery row is persisted (a failed
// append leaves it pending for the next trigger).

// fromDisplayCap: the identity line's name budget (the spec's ~40 chars —
// the shorter of title/purpose wins, each capped at this).
const fromDisplayCap = 40

// agentMsgFromDisplay builds the FROZEN identity line for a delivery row:
// "bevin from conversation <title or purpose, whichever is shorter>"
// (each capped at fromDisplayCap). The sender gone at delivery:
// "bevin from conversation <deleted> (<short id>)" — the audit line
// still says where the message came from.
func agentMsgFromDisplay(sender *store.Conversation, senderID string) string {
	if sender == nil {
		short := senderID
		if len(short) > 8 {
			short = short[:8]
		}
		return "bevin from conversation <deleted> (" + short + ")"
	}
	capName := func(s string) string {
		if len(s) > fromDisplayCap {
			return s[:fromDisplayCap] + "…"
		}
		return s
	}
	name := capName(sender.Title)
	if p := capName(sender.Purpose); p != "" && len(p) < len(name) {
		name = p
	}
	return "bevin from conversation " + name
}

// deliverVia marks on a queue row's delivery_ref: the PATH the delivery
// took (send = the R1 result's immediate at-send append; turn = a user
// turn's turn-start delivery; wake = a wake turn's turn-start delivery;
// midloop = a tool-batch-boundary delivery mid-turn)
// + the consuming row's id ("msg:<id>"). The receipt renders the path
// ("delivered (wake)") and the id is the audit join.
const (
	deliverViaSend    = "send"
	deliverViaTurn    = "turn"
	deliverViaWake    = "wake"
	deliverViaMidloop = "midloop"
)

// deliverAgentMessage appends the delivery row for one queue message to
// its target conversation and — only after the row is persisted — marks
// the queue row delivered, naming the row (the receipt's substance).
// The returned row is the conversation's history row (the bubble).
func (a *Agent) deliverAgentMessage(us *store.UserStore, m *store.AgentMessage, via string) (*store.Message, error) {
	sender, gerr := us.GetConversation(m.FromConversation)
	if gerr != nil {
		sender = nil // the identity line degrades to the <deleted> form
	}
	row, err := us.AppendAgentMessageRow(m.ToConversation, roleAgentMsg, m.Text,
		agentMsgFromDisplay(sender, m.FromConversation), m.Kind, m.FromConversation,
		m.ReplyToMessageID, m.Attach, &m.ID)
	if err != nil {
		return nil, err
	}
	// The row is durable — mark the queue row (it must mean "in the
	// history", so it advances with the row, not before it). A state
	// race (a bounce landing between the append and the mark — the
	// target closed mid-delivery) is tolerated: the content arrived
	// before the close, and the queue row keeps its audit state.
	_ = us.MarkAgentMessageDelivered(m.ID, via+":msg:"+fmt.Sprint(row.ID))
	return row, nil
}

// agentMsgMidLoopDeliverable reports whether a pending message of the
// given kind may be delivered at a tool-batch boundary mid-turn. It
// mirrors the wake policy (maybeWake step 2) exactly: a wakeable kind
// for this recipient type. R2 (task-owned, OwnerTaskID != nil):
// note/question/result; R1 (human-facing): result/question only — a
// note keeps the user-turn gate. Heartbeat NEVER delivers mid-loop
// (ephemeral status; the turn-start path still takes it, as before).
// The restriction matters because mid-loop delivery bypasses the wake
// spacing guard: only kinds that would have woken the conversation
// anyway may interrupt it.
func agentMsgMidLoopDeliverable(ownerTaskID *string, kind string) bool {
	if kind == store.AgentMsgHeartbeat {
		return false
	}
	if ownerTaskID == nil {
		return kind == store.AgentMsgResult || kind == store.AgentMsgQuestion
	}
	return kind == store.AgentMsgNote || kind == store.AgentMsgQuestion || kind == store.AgentMsgResult
}

// deliverPendingAgentMessagesMidLoop delivers, at a tool-batch
// boundary, the wakeable pending agent messages for convID through
// deliverAgentMessage (append-then-mark-delivered, via=midloop) in
// queue order. The next iteration re-reads history from the store, so
// a delivered row rides the next model call as a strict prefix
// extension. Non-wakeable kinds stay pending for the turn-start /
// wake fallbacks. Best-effort per message: a failed append leaves
// that message pending (it never fails the turn). The caller must NOT
// reset the no-progress accumulator on delivery — peer input is not
// a new user instruction, and the accumulator's stop is the
// ping-pong guard for delivery that bypasses wake spacing.
func (a *Agent) deliverPendingAgentMessagesMidLoop(us *store.UserStore, convID string) (int, error) {
	conv, err := us.GetConversation(convID)
	if err != nil {
		return 0, err
	}
	// The lazy expiry (same rule as announceTurnStart / maybeWake):
	// an expired pending bounces and never delivers mid-loop.
	_, _ = us.SweepExpiredAgentMessages()
	pending, err := us.PendingAgentMessages(convID)
	if err != nil {
		return 0, err
	}
	delivered := 0
	for i := range pending {
		if !agentMsgMidLoopDeliverable(conv.OwnerTaskID, pending[i].Kind) {
			continue
		}
		if _, derr := a.deliverAgentMessage(us, &pending[i], deliverViaMidloop); derr != nil {
			// Best-effort: it stays pending for the next trigger
			// (turn start / wake), exactly as a failed turn-start
			// append does.
			continue
		}
		delivered++
	}
	return delivered, nil
}

// replyState is one question's resolution (spec §3): resolved by an
// id-carrying reply, by the no-id oldest-awaiting fallback, or awaiting.
type replyState struct {
	resolved bool
	viaID    bool // true = a reply carried the id; false = the no-id fallback
}

// questionReplyStates computes the reply state of EVERY question FROM
// sender TO recipient (the pair, all-time — deterministic, spec §3):
// a reply carrying reply_to_message_id = N resolves N; a reply WITHOUT
// an id resolves the OLDEST unresolved question in the pair it postdates
// (consumed in order — the receipts say so: "reply (no id → #41, oldest
// awaiting)"). A recipient that never turns back leaves its questions
// awaiting (the limbo the spec states, not papers).
func questionReplyStates(us *store.UserStore, sender, recipient string) map[int64]replyState {
	questions, err := us.SentAgentMessages(sender, "")
	if err != nil {
		return map[int64]replyState{}
	}
	replies, err := us.ReceivedAgentMessages(recipient, sender, "")
	if err != nil {
		return map[int64]replyState{}
	}
	return questionReplyStatesFrom(questions, replies)
}

// questionReplyStatesFrom is the pure core of questionReplyStates over
// already-fetched rows (questions = everything the sender sent,
// replies = everything the recipient sent back), so the conversation
// list can compute every pair from one AllAgentMessages pass.
func questionReplyStatesFrom(questions, replies []store.AgentMessage) map[int64]replyState {
	states := map[int64]replyState{}
	// First pass: id-carrying replies resolve by id.
	resolved := map[int64]replyState{}
	for _, r := range replies {
		if r.ReplyToMessageID != nil {
			resolved[*r.ReplyToMessageID] = replyState{resolved: true, viaID: true}
		}
	}
	// Second pass: the no-id replies, in order, each resolving the
	// OLDEST still-unresolved question it postdates.
	for _, q := range questions {
		if q.Kind != store.AgentMsgQuestion {
			continue
		}
		states[q.ID] = resolved[q.ID] // zero value = awaiting (unless set)
	}
	for _, r := range replies {
		if r.ReplyToMessageID != nil {
			continue
		}
		for _, q := range questions {
			if q.Kind != store.AgentMsgQuestion || q.ID >= r.ID {
				continue
			}
			if st := states[q.ID]; !st.resolved {
				states[q.ID] = replyState{resolved: true, viaID: false}
				break
			}
		}
	}
	return states
}

// receiptQuestionSuffix renders one question's reply state for the
// sender's receipt line (spec §8's examples).
func receiptQuestionSuffix(q *store.AgentMessage, st replyState) string {
	switch {
	case st.resolved && st.viaID:
		return fmt.Sprintf("reply received (to #%d)", q.ID)
	case st.resolved:
		return fmt.Sprintf("reply received (no id → #%d, oldest awaiting)", q.ID)
	default:
		return fmt.Sprintf("awaiting reply (#%d)", q.ID)
	}
}

// senderReceiptLines builds the sender check-in's "Messages you sent
// since your last turn" section (spec §8): state per row, the target's
// title, the delivery path, and — for questions — the reply state.
// Receipts are STATE ONLY: this computation never schedules a model
// turn (test K). since is the sender's last activity timestamp
// ("" = since the beginning).
func (a *Agent) senderReceiptLines(us *store.UserStore, self *store.Conversation) []string {
	sent, err := us.SentAgentMessages(self.ID, self.LastActivityAt)
	if err != nil || len(sent) == 0 {
		return nil
	}
	// The reply states are computed per recipient pair (not per row —
	// the no-id fallback is a pair-level rule).
	pairStates := map[string]map[int64]replyState{}
	for _, m := range sent {
		if _, ok := pairStates[m.ToConversation]; !ok {
			pairStates[m.ToConversation] = questionReplyStates(us, self.ID, m.ToConversation)
		}
	}
	var lines []string
	for _, m := range sent {
		target, gerr := us.GetConversation(m.ToConversation)
		who := "conv " + m.ToConversation
		if gerr == nil {
			who = fmt.Sprintf("%q", target.Title)
		}
		var state string
		switch m.State {
		case store.AgentMsgDelivered:
			state = "delivered"
			if path, _, ok := splitDeliveryRef(m.DeliveryRef); ok {
				state += " (" + path + ")"
			}
			if m.Kind == store.AgentMsgQuestion {
				state += " — " + receiptQuestionSuffix(&m, pairStates[m.ToConversation][m.ID])
			}
		case store.AgentMsgPending:
			state = "pending (" + messageAge(m.CreatedAt) + ")"
		case store.AgentMsgBounced:
			state = "bounced: " + m.BounceReason
		default:
			state = m.State
		}
		lines = append(lines, fmt.Sprintf("- -> %s — %s: %s", who, state, receiptText(m.Text)))
	}
	return lines
}

// receiptText is the receipts section's message excerpt: the first line,
// clipped — the sender must be able to tell WHICH pending message is
// which (two bare "pending" lines are indistinguishable).
func receiptText(text string) string {
	t := strings.TrimSpace(text)
	if i := strings.IndexByte(t, '\n'); i >= 0 {
		t = t[:i]
	}
	if len(t) > 80 {
		t = t[:77] + "..."
	}
	return t
}

// splitDeliveryRef parses a delivery_ref ("path:msg:<id>") into its parts.
func splitDeliveryRef(ref string) (path string, id string, ok bool) {
	i := strings.IndexByte(ref, ':')
	if i <= 0 {
		return "", "", false
	}
	return ref[:i], ref[i+1:], true
}

// awaitingReplyOut counts the conversation's sent questions with no
// reply yet (spec §10's list marker — the "awaiting reply" chip). The
// resolution is the PAIR rule (questionReplyStates: a reply carrying the
// id, or the no-id oldest-awaiting fallback); a BOUNCED question (expired
// before delivery) does not count — the recipient never saw it, and
// "awaiting" would promise a reply the question can no longer get.
func awaitingReplyOut(us *store.UserStore, convID string) int {
	sent, err := us.SentAgentMessages(convID, "")
	if err != nil || len(sent) == 0 {
		return 0
	}
	recipients := map[string]bool{}
	for _, m := range sent {
		if m.Kind == store.AgentMsgQuestion {
			recipients[m.ToConversation] = true
		}
	}
	n := 0
	for rec := range recipients {
		states := questionReplyStates(us, convID, rec)
		for _, m := range sent {
			if m.ToConversation != rec || m.Kind != store.AgentMsgQuestion {
				continue
			}
			if m.State == store.AgentMsgBounced {
				continue
			}
			if !states[m.ID].resolved {
				n++
			}
		}
	}
	return n
}

// awaitingReplyOutByConversation is awaitingReplyOut for every sender
// in one AllAgentMessages pass (the conversation list's per-row chip —
// the per-row version re-reads the sender's rows, and then every pair's
// rows again, once per conversation). Same pair rule, same bounced
// exclusion. Conversations with nothing awaiting are absent.
func awaitingReplyOutByConversation(us *store.UserStore) map[string]int {
	all, err := us.AllAgentMessages()
	if err != nil {
		return nil
	}
	sentByFrom := map[string][]store.AgentMessage{}
	byPair := map[[2]string][]store.AgentMessage{} // [from, to] -> rows
	for _, m := range all {
		sentByFrom[m.FromConversation] = append(sentByFrom[m.FromConversation], m)
		byPair[[2]string{m.FromConversation, m.ToConversation}] = append(byPair[[2]string{m.FromConversation, m.ToConversation}], m)
	}
	out := map[string]int{}
	for sender, sent := range sentByFrom {
		recipients := map[string]bool{}
		for _, m := range sent {
			if m.Kind == store.AgentMsgQuestion {
				recipients[m.ToConversation] = true
			}
		}
		n := 0
		for rec := range recipients {
			states := questionReplyStatesFrom(sent, byPair[[2]string{rec, sender}])
			for _, m := range sent {
				if m.ToConversation != rec || m.Kind != store.AgentMsgQuestion {
					continue
				}
				if m.State == store.AgentMsgBounced {
					continue
				}
				if !states[m.ID].resolved {
					n++
				}
			}
		}
		if n > 0 {
			out[sender] = n
		}
	}
	return out
}

// PendingAgentMessageInfo is one UNDELIVERED inbound agent message from
// the pending-queue read that rides the conversation detail payload
// (spec §10: the UI renders these as FADED bubbles while the message
// waits — a pure UI read, no model-side effect; the solid bubble appears
// with the delivery row).
type PendingAgentMessageInfo struct {
	// ID: the queue row's id (the "re: #N" the delivered reply will
	// point at — the faded bubble shows it too).
	ID int64 `json:"id"`
	// Kind: note | question | result | heartbeat (the faded bubble's
	// chip).
	Kind string `json:"kind"`
	// FromDisplay: the sender's identity line (the same frozen rule as
	// the delivery row — computed from the sender's title/purpose NOW;
	// the row freezes its own copy at delivery).
	FromDisplay string `json:"from_display"`
	// CreatedAt: when it was sent (the faded bubble's "waiting since"
	// read).
	CreatedAt string `json:"created_at"`
	// Text: the message body (the faded bubble's text — the user reads
	// what is coming before it lands).
	Text string `json:"text"`
	// ReplyTo: the message this one answers (the "re: #N" chip, same
	// rule as the delivery row).
	ReplyTo *int64 `json:"reply_to,omitempty"`
}

// PendingAgentMessagesFor reads the conversation's undelivered inbound
// queue for the detail payload (the list's sweep-then-count rule applies
// here: the lazy expiry first, so an expired pending is not shown as
// waiting). store.ErrNotFound when the conversation is not in the
// user's store.
func (a *Agent) PendingAgentMessagesFor(handle, convID string) ([]PendingAgentMessageInfo, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	if _, err := us.GetConversation(convID); err != nil {
		return nil, err
	}
	_, _ = us.SweepExpiredAgentMessages()
	pending, err := us.PendingAgentMessages(convID)
	if err != nil {
		return nil, err
	}
	out := make([]PendingAgentMessageInfo, 0, len(pending))
	for _, m := range pending {
		sender, gerr := us.GetConversation(m.FromConversation)
		if gerr != nil {
			sender = nil // the identity line degrades to the <deleted> form
		}
		out = append(out, PendingAgentMessageInfo{ID: m.ID, Kind: m.Kind, FromDisplay: agentMsgFromDisplay(sender, m.FromConversation), CreatedAt: m.CreatedAt, Text: m.Text, ReplyTo: m.ReplyToMessageID})
	}
	return out, nil
}

// messageAge is the human "2h" / "45m" / "3d" age of a timestamp (the
// receipt's pending line — how long the message has been waiting).
func messageAge(rfc3339 string) string {
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return "a while"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// (The wake trigger's context key lives in wake.go — the turn reads it
// to append the trigger as a harness row instead of a user row.)
var _ = context.Background
