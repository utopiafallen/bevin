package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/utopiafallen/bevin/internal/store"
)

// agent_message (agent messaging v2 — the unified transport): a message to
// one of the user's sibling conversations, by the conv id from the roster.
// It rides the ONE queue (agent_messages) with its kind (note | question |
// result | heartbeat), its optional file-bus reference (attach), and its
// optional reply-to pointer (REPLY-TO ADDRESSING — never a "thread"; that
// word is reserved for the conversation-fork feature). Delivery is POLICY
// on the unified transport (spec §4): R1 results deliver IMMEDIATELY at
// send (the human-visible instant post-back) and wake the conversation;
// R1 questions wake; R1 note/heartbeat keep the user-turn gate (faded
// pending bubbles until the user's next turn); R2 (a task's conversation)
// wakes on note/question/result when idle; heartbeat never wakes. The
// per-pair pending cap refuses a sender that keeps replying without its
// messages being processed (ping-pong is the loop mode of messaging).
type agentMessageArgs struct {
	To      string `json:"to"`
	Message string `json:"message"`
	// Kind: note (default — context, no reply expected) | question (a
	// reply is expected) | result (a final deliverable) | heartbeat
	// (ephemeral status — short TTL, never wakes).
	Kind string `json:"kind"`
	// Attach: one WORKSPACE FILE PATH (the file bus as cargo — bulk
	// data never inlines the envelope). The recipient reads it with
	// its own file tools.
	Attach string `json:"attach"`
	// ReplyTo: the id of the message being answered (the "reply_to=<id>"
	// the check-in printed with the message) — reply-to addressing.
	// Validated at send: it must name an existing message ADDRESSED TO
	// THE SENDER (a wrong or foreign id is a clean reject — the
	// recipient retries with the printed id).
	ReplyTo *int64 `json:"reply_to"`
}

const (
	// agentMsgPendingCap: max queued (undelivered) messages one
	// conversation may hold to another before sends are refused (the
	// design's per-pair tunable — all kinds).
	agentMsgPendingCap = 3
	// maxAgentMsgLen: a message that needs more than this is a document,
	// not a coordination note — write it to a file and say where (the
	// envelope stays ≤2000; bulk goes to attach).
	maxAgentMsgLen = 2000
)

func registerAgentMessageTool(r *ToolRegistry, a *Agent) error {
	return r.Register(Tool{
		Name: "agent_message",
		Description: "Send a message to one of the user's other (sibling) conversations, by the conv id from the roster. " +
			"Delivery: a note/heartbeat to a human conversation arrives at their next user turn; a question (or any kind to an agent conversation) wakes the recipient to act; " +
			"to an agent conversation, reply to the message's printed id with the reply_to parameter (reply-to addressing). " +
			"The recipient sees only your message, not your history; bulk data goes in a file (the attach parameter), not the message.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"to": map[string]any{
					"type":        "string",
					"description": "the recipient conversation's id (the conv <id> in its roster line)",
				},
				"message": map[string]any{
					"type":        "string",
					"description": "the message (concise — it is the only context the recipient gets; ≤2000 chars)",
				},
				"kind": map[string]any{
					"type":        "string",
					"enum":        []string{"note", "question", "result", "heartbeat"},
					"description": "note (default, no reply expected) | question (a reply is expected) | result (a final deliverable) | heartbeat (ephemeral status; short-lived, never wakes)",
				},
				"attach": map[string]any{
					"type":        "string",
					"description": "optional — one workspace file path carrying the bulk data (the recipient reads it with its own tools)",
				},
				"reply_to": map[string]any{
					"type":        "integer",
					"description": "optional — the id of the message being answered (the reply_to=<id> printed with that message)",
				},
			},
			"required": []string{"to", "message"},
		},
		Execute: a.execAgentMessage,
	})
}

func (a *Agent) execAgentMessage(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ma agentMessageArgs
	if err := json.Unmarshal(args, &ma); err != nil {
		return fmt.Sprintf("invalid arguments: %v — \"to\" and \"message\" are required.", err), nil
	}
	from := conversationFromContext(ctx)
	if from == "" {
		return "agent_message has no conversation context.", nil
	}
	to := strings.TrimSpace(ma.To)
	text := strings.TrimSpace(ma.Message)
	if text == "" {
		return "agent_message needs a non-empty \"message\".", nil
	}
	if len(text) > maxAgentMsgLen {
		return fmt.Sprintf("message is too long (%d chars, max %d) — condense it (or write it to a file and pass the path in \"attach\").", len(text), maxAgentMsgLen), nil
	}
	if to == from {
		return "you can't message your own conversation.", nil
	}
	kind := strings.TrimSpace(ma.Kind)
	if kind == "" {
		kind = store.AgentMsgNote
	}
	switch kind {
	case store.AgentMsgNote, store.AgentMsgQuestion, store.AgentMsgResult, store.AgentMsgHeartbeat:
	default:
		return "kind must be one of note | question | result | heartbeat (\"\" = note).", nil
	}
	us, err := a.userStore(handle)
	if err != nil {
		return fmt.Sprintf("no user store: %v", err), nil
	}
	recv, err := us.GetConversation(to)
	if err != nil {
		return fmt.Sprintf("no conversation with id %q — the roster lines carry each sibling's conv id.", to), nil
	}
	// A closed (archived) or deleted target: REJECTED at send (a clean
	// refusal beats a bounce row — the bounce is for the programmatic
	// post-back, which cannot refuse).
	if recv.ArchivedAt != nil {
		return fmt.Sprintf("%q is closed (archived) — its queued messages bounce; pick another conversation or reopen it first.", recv.Title), nil
	}
	// REPLY-TO ADDRESSING, validated at SEND (spec §3): the id must name
	// an existing message in this user's store AND one addressed TO THE
	// SENDER (to_conversation == from). A wrong or foreign id is a clean
	// reject with a hint — never a silent misroute (the recipient
	// retries with the id its check-in printed).
	if ma.ReplyTo != nil {
		if *ma.ReplyTo <= 0 {
			return "reply_to must be a positive message id (the \"reply_to=<id>\" the check-in printed).", nil
		}
		ref, rerr := us.GetAgentMessage(*ma.ReplyTo)
		if rerr != nil {
			return fmt.Sprintf("reply_to %d names no such message — the check-in prints each delivered message's id (\"reply_to=<id>\"); retry with the printed one.", *ma.ReplyTo), nil
		}
		if ref.ToConversation != from {
			return fmt.Sprintf("reply_to %d is not a message addressed to you (it goes to a different conversation) — reply only to messages you received; use the printed id.", *ma.ReplyTo), nil
		}
	}
	// ATTACH validation (spec §6): one workspace file path that RESOLVES
	// under one of the user's workspaces (or the attachment dir) and
	// EXISTS — a reference to empty cargo is a broken envelope.
	attach := strings.TrimSpace(ma.Attach)
	if attach != "" {
		if !a.attachPathValid(handle, from, attach) {
			return fmt.Sprintf("attach %q is not a file under one of the workspaces — write the file first, then reference it (the path must exist).", attach), nil
		}
	}
	// The pair cap (after the send-time sweep — an expired pending does
	// not count against the cap it will never consume).
	_, _ = us.SweepExpiredAgentMessages()
	n, err := us.CountPendingAgentMessages(from, to)
	if err != nil {
		return fmt.Sprintf("could not check the queue: %v", err), nil
	}
	if n >= agentMsgPendingCap {
		return fmt.Sprintf("already %d queued messages to %q — process the messages you have when they are delivered, don't keep replying.", n, recv.Title), nil
	}
	msg, err := us.SendAgentMessage(from, to, text, kind, attach, ma.ReplyTo)
	if err != nil {
		return fmt.Sprintf("could not queue the message: %v", err), nil
	}
	// DELIVERY POLICY (spec §4) — the confirmation classifies the target
	// so the sender learns the delivery semantics up front.
	r1 := recv.OwnerTaskID == nil // human-facing
	switch {
	case r1 && kind == store.AgentMsgResult:
		// IMMEDIATE: the human-visible instant post-back, now MARKED
		// (a first-class agentmsg row — never an unmarked assistant row
		// again) + a wake so the conversation's agent acts without
		// waiting for the user to type.
		if _, err := a.deliverAgentMessage(us, msg, deliverViaSend); err != nil {
			return fmt.Sprintf("queued to %q (conv %s), but its delivery row failed — it will be delivered at their next turn.", recv.Title, recv.ID), nil
		}
		// The result row landed in history at send — the owed mark
		// carries the wake through the in-flight guard (spec §12 A2).
		a.tasks.noteDeliveredWakeable(handle, to)
		return fmt.Sprintf("posted (result) to %q (conv %s) — delivered now; the conversation is being woken to act on it.", recv.Title, recv.ID), nil
	case r1 && kind == store.AgentMsgQuestion:
		a.tasks.maybeWake(handle, to)
		return fmt.Sprintf("queued (question) to %q (conv %s) — it will be woken to answer (shown as a pending pill until then).", recv.Title, recv.ID), nil
	case r1:
		// note/heartbeat: the user-turn gate — no wake for context.
		return fmt.Sprintf("queued to %q (conv %s) — arrives at their next user turn (shown as a pending pill).", recv.Title, recv.ID), nil
	case kind == store.AgentMsgHeartbeat:
		// R2 heartbeat: never wakes (a status ping buys nothing a wake
		// turn could do) — next natural turn or TTL bounce.
		return fmt.Sprintf("queued (heartbeat) to %q (conv %s) — it expires within an hour if undelivered.", recv.Title, recv.ID), nil
	default:
		// R2 note/question/result: the delivery IS a wake (when the
		// conversation is idle — maybeWake's checks; a deferral keeps it
		// pending for the next trigger).
		a.tasks.maybeWake(handle, to)
		return fmt.Sprintf("queued to %q (conv %s) — the recipient is an agent conversation: it will wake.", recv.Title, recv.ID), nil
	}
}

// attachPathValid reports whether the attach reference names an EXISTING
// file the recipient can read (spec §6: a reference to empty cargo is a
// broken envelope). Valid forms: a path under one of the user's
// WORKSPACES — relative to a workspace root, or absolute lying under one
// — or the SENDER CONVERSATION's attachment dir (files it attached in
// this conversation). An absolute path outside every root is rejected.
func (a *Agent) attachPathValid(handle, fromConv, p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	var roots []string
	// The sender conversation's attachment dir (the same dir the turn's
	// image/location persistence uses — a file there is a file-bus
	// reference like any other).
	roots = append(roots, a.attachmentDir(handle, fromConv))
	if us, uerr := a.userStore(handle); uerr == nil {
		if ws, werr := us.ListWorkspaces(); werr == nil {
			for _, w := range ws {
				if w.FolderPath != "" {
					roots = append(roots, w.FolderPath)
				}
			}
		}
	}
	for _, r := range roots {
		if r == "" {
			continue
		}
		var c string
		if filepath.IsAbs(p) {
			c = p // absolute: must lie under the root (prefix check)
		} else {
			c = filepath.Join(r, p)
		}
		rel, rerr := filepath.Rel(r, c)
		if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if fi, serr := os.Stat(c); serr == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}
