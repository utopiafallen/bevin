package agent

import (
	"fmt"
	"regexp"
	"time"

	"github.com/utopiafallen/bevin/internal/profile"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// Bevin-level message roles (stored as Message.Role in the per-user store). The
// provider roles are a subset (system/user/assistant/tool); the summary role is
// bevin-specific — the request builder folds it into the system context.
const (
	roleSystem    = "system"
	roleUser      = "user"
	roleAssistant = "assistant"
	roleTool      = "tool"
	roleSummary   = "summary"
	// roleCheckin is the no-progress check-in: a PERSISTENT, neutral,
	// tail-appended harness instruction that REQUIRES the model to call
	// report_progress (the design log's no-progress section). It is a stored
	// transcript row (so the model sees the trigger when it responds — a
	// one-shot removed check-in would leave the model's % declaration dangling
	// with no visible cause) and is IN the model's request (modelFacingRole
	// admits it). It maps to a provider USER message on the wire
	// (universally supported, and it appears at the tail in transcript order
	// — prefix-safe: the prior prompt stays a prefix, unlike a system-prompt
	// CHANGE). It is filtered from the UI (like summary/tool rows) — it is a
	// harness instruction, not user content.
	roleCheckin = "checkin"
	// roleSecurityReview is the security review's REPORT ROW (the
	// design log's AUDIT step 5): the reviewer's final reply,
	// persisted under its own role so (a) the model's context never
	// sees it (modelFacingRole below EXCLUDES it — a review that read
	// its own prior reports would audit with the suspect's eyes) and
	// (b) the chat's display filter hides it (the audit page's zone 2
	// reads it directly — the store's report seam). The
	// card/flow/checkin role convention: a new role is out of the
	// wire by default (the modelFacingRole whitelist above).
	roleSecurityReview = "security_review"
	// roleAgentMsg is the DELIVERY ROW of an agent message (agent
	// messaging v2): every delivered message from a sibling conversation
	// becomes a first-class row in the TARGET conversation — the row IS
	// the delivery, serving both the user (the visible system-class
	// bubble: the identity line, the kind chip, the "re:" pointer) and
	// the model (a USER-role wire message, self-describing — the framing
	// is added at wire time from the row's delivery fields; the stored
	// content stays CLEAN). It is admitted to model requests exactly
	// like the check-in (a harness injection, NEVER an assistant row —
	// the 2026-12-04 post-back incident: an unmarked assistant row reads
	// as the model's own earlier speech and defeats the verification
	// search). It is a DISPLAYED row (the bubble), unlike the check-in.
	// The wire framing carries the reply ADDRESS (am_from_conversation)
	// so the recipient can reply via agent_message(to=<sender>,
	// reply_to=<id>) without any lookup (REPLY-TO ADDRESSING — this is
	// not a "thread"; that word is reserved for the conversation-fork
	// feature).
	roleAgentMsg = "agentmsg"
)

// modelFacingRole reports whether a stored row belongs in a model request:
// the provider's own roles plus the check-in (assistantFacing maps it to a
// USER message on the wire). Everything else is EXCLUDED — an INCLUSION
// list, deliberately: the display-only card rows (browser_flow, vault_flow
// — UI state, never model text) and the rows the request sends separately
// (system = the frozen prompt, summary = the compaction framing) must never
// reach a model. A template-strict model server rejects an unknown role
// outright (llama.cpp's Jinja template raises "Unexpected message role")
// and bricks the conversation from that row on — an exclusion list
// (everything except system/summary) let the card rows through exactly
// that way. A new display-only role is safe by default here.
func modelFacingRole(role string) bool {
	switch role {
	case roleUser, roleAssistant, roleTool, roleCheckin, roleAgentMsg:
		return true
	}
	return false
}

// estimateTokens is a rough prompt-size estimate. There is no local tokenizer
// (the models are external); the profile's CharsPerToken factor (general:
// ~4 chars/token, a reasonable rule of thumb for English) undercounts
// code/JSON, so the compaction budget (a fraction of the model's max context)
// carries the headroom.
func estimateTokens(s string, prof profile.Profile) int {
	if s == "" {
		return 0
	}
	t := len(s) / prof.CharsPerToken
	if t < 1 {
		t = 1
	}
	return t
}

// budgetFloor is the minimum compaction budget: below it a prompt would
// trigger a compaction on every message (a degenerate context config). A
// universal guard, not model behavior — profiles set the FRACTION, the floor
// is the harness refusing to run in a broken state.
const budgetFloor = 512

// summarizeBudget is the prompt token count that triggers a compaction: the
// profile's trigger fraction of the model's max context (general: 80%,
// leaving room for the reply). A zero / unknown max context falls back to a
// conservative default; the floor keeps a tiny context from triggering on
// every message.
func summarizeBudget(maxContext int, prof profile.Profile) int {
	if maxContext <= 0 {
		maxContext = 8192
	}
	b := int(float64(maxContext) * prof.CompactionTriggerFraction)
	if b < budgetFloor {
		b = budgetFloor
	}
	return b
}

// timestampMarker returns the bracket-ready UTC timestamp for a message
// (RFC3339; the raw CreatedAt when it doesn't parse). Empty when the message
// has no timestamp (tests).
func timestampMarker(m store.Message) string {
	if m.CreatedAt == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, m.CreatedAt)
	if err != nil {
		return m.CreatedAt
	}
	return t.UTC().Format(time.RFC3339)
}

// withTimestamp prepends the message's UTC timestamp (RFC3339) to its content.
// Only USER messages are stamped (assistantFacing gates it): the model knows
// when the user spoke; its own earlier replies carry no prefix. The stored
// content is untouched — the timestamp is only added to what the request
// sends. A message with no CreatedAt (tests) is returned as-is.
func withTimestamp(m store.Message) string {
	marker := timestampMarker(m)
	if marker == "" {
		return m.Content
	}
	return "[" + marker + "] " + m.Content
}

// agentMsgRowID is the delivery row's source queue-row id for the wire
// framing (the "#N" the identity line carries and the reply instruction
// points at). A missing id (a malformed row — should not happen: the
// delivery fields are set together at append) degrades to 0: the framing
// still self-describes, and a 0 reply_to is cleanly rejected at send
// (the recipient retries with the id it should have had).
func agentMsgRowID(m store.Message) int64 {
	if m.AgentMessageID == nil {
		return 0
	}
	return *m.AgentMessageID
}

// assistantFacing renders one stored message as the neutral provider message
// the model receives. Only USER messages carry the UTC timestamp marker —
// the model's own earlier replies are sent with their plain stored content
// (stamped replies confused the model; the UI still shows every message's
// timestamp from the stored created_at, so nothing is lost for the user).
// For an assistant message that carries a stored reasoning trace (when
// includeReasoning is set, see the profile's ReasoningInTranscript) — the
// trace goes in the message's Reasoning field, which the provider encodes in
// the API's native field (OAI wire: reasoning_content; the Anthropic encoder
// deliberately ignores it — see provider.decodeAntResponse). Stored content
// is untouched. A trace is empty when the model didn't think (or thinking
// was disabled), in which case the field is simply absent.
func assistantFacing(m store.Message, includeReasoning bool) provider.Message {
	text := m.Content
	if m.Role == roleUser {
		text = withTimestamp(m)
	}
	role := provider.Role(m.Role)
	switch m.Role {
	case roleCheckin:
		// The no-progress check-in is a harness instruction: sent as a USER
		// message on the wire (the only role every provider supports mid-
		// transcript, and it lands at the tail in transcript order —
		// prefix-safe). It carries no user timestamp (it is not the user
		// speaking — withTimestamp only stamps roleUser, and this is
		// roleCheckin).
		role = provider.RoleUser
	case roleAgentMsg:
		// The inter-agent delivery row (agent messaging v2): a USER-role
		// wire message (a harness injection — never an assistant row, the
		// post-back disguise that fooled the verification search),
		// SELF-DESCRIBING: the identity line (frozen at delivery), the
		// source message id, the kind, then the CLEAN stored text; a
		// question carries the reply instruction (REPLY-TO ADDRESSING —
		// the recipient replies with agent_message(to=<sender>,
		// reply_to=<id>); a note/result does not expect one). The
		// attach path (when present) rides as its own line — the file
		// bus reference the recipient reads with its own tools. The
		// stored content is untouched (the framing is wire-time, like
		// the timestamp marker); the row's created_at is not stamped
		// into the text (the bubble shows it; the framing is the
		// message, not a wall-clock note).
		role = provider.RoleUser
		text = fmt.Sprintf("%s (#%d, kind=%s): %s", m.FromDisplay, agentMsgRowID(m), m.AMKind, m.Content)
		if m.AMAttach != "" {
			text += "\nattached file: " + m.AMAttach
		}
		if m.AMKind == "question" {
			text += fmt.Sprintf("\nto reply: agent_message(to=%s, reply_to=%d)", m.AMFromConv, agentMsgRowID(m))
		}
	}
	pm := provider.Message{Role: role, Text: text}
	if m.Role == roleAssistant && includeReasoning && m.Reasoning != "" {
		pm.Reasoning = m.Reasoning
		pm.ReasoningSignature = m.ReasoningSignature
	}
	return pm
}

// leadingTranscriptTimestamp matches the transcript marker that withTimestamp
// prepends to USER messages. Models occasionally echo a marker they saw in a
// user message into the start of their own reply — the system prompt forbids
// it, but during a long reasoning phase the rule can be lost, so the reply is
// also sanitized deterministically at the persistence boundary.
var leadingTranscriptTimestamp = regexp.MustCompile(`^\[\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z\][ 	]?`)

// stripLeadingTranscriptTimestamp removes a transcript timestamp marker from
// the start of a reply if the model echoed one. Only the leading marker in
// the exact transcript format (UTC, seconds, Z) is removed; a timestamp
// anywhere else in the text, or in any other format, is left alone.
func stripLeadingTranscriptTimestamp(s string) string {
	return leadingTranscriptTimestamp.ReplaceAllString(s, "")
}

// (The per-model "does this model receive earlier reasoning traces" decision
// was the free function reasoningInTranscript; it is now the profile's
// ReasoningInTranscript — the model's assigned profile is the harness's ONE
// source of per-model behavior.)

// summaryFraming moved to the model profile (Profile.SummaryFraming): the
// text the model is given around its context summary is harness MODEL behavior
// (a model-specific profile may frame it differently), so the general
// profile owns the standard wording — see internal/profile.

// wireToolCallID derives the provider-side pairing id for a P7 tool-call row:
// the assistant message's tool_calls entry and the synthesized role=tool
// result message share exactly this id on the wire. It is derived from the
// row's id (not stored) so the P7 row stays the single immutable record and
// pairing can never drift from it.
func wireToolCallID(tc store.ToolCall) string {
	return fmt.Sprintf("tc%d", tc.ID)
}

// toolCallComplete reports whether a P7 row has an outcome to send: a row
// with result="" and success=false is IN-FLIGHT (the process died between
// the model's request and the execution) — sending the assistant's tool call
// without its result is wire-illegal, so in-flight rows are excluded from
// the wire (from BOTH the assistant's tool_calls list and the synthesized
// results — the pairing is derived from the same row set, so they can never
// orphan each other).
func toolCallComplete(tc store.ToolCall) bool {
	return tc.Result != "" || tc.Success
}

// wireTurnMessages renders the selected messages (already chosen by the
// builder) into the provider wire messages. An assistant message whose P7
// tool calls are complete is sent WITH its tool_calls list, immediately
// followed by one role=tool message per call (the pairing id derived from
// the P7 row). This is the single place the tool transcript is turned into
// wire messages — the chat request and the summarization call both go
// through it, so a tool-using message is rendered identically in both.
func wireTurnMessages(msgs []store.Message, tcMap map[int64][]store.ToolCall, includeReasoning bool) []provider.Message {
	out := make([]provider.Message, 0, len(msgs)+len(tcMap))
	for _, m := range msgs {
		pm := assistantFacing(m, includeReasoning)
		var complete []store.ToolCall
		if m.Role == roleAssistant {
			for _, tc := range tcMap[m.ID] {
				if toolCallComplete(tc) {
					complete = append(complete, tc)
					pm.ToolCalls = append(pm.ToolCalls, provider.ToolCall{ID: wireToolCallID(tc), Name: tc.Tool, Arguments: tc.Args})
				}
			}
		}
		out = append(out, pm)
		for _, tc := range complete {
			out = append(out, provider.Message{Role: provider.RoleTool, Text: tc.Result, ToolCallID: wireToolCallID(tc)})
		}
	}
	return out
}

// buildRequest assembles the provider request for a conversation: the frozen
// system prompt + the latest context summary (if any, as a second system
// part) + the raw messages to send. When there's a summary, it covers the
// older messages and the last KeepLastMessages messages (the profile's) are
// sent verbatim (the chat resumes exactly where it left off); when there's
// no summary, all the raw messages are sent (up to the compaction budget).
// It returns the request + an estimated token count of the prompt (for the
// compaction trigger). Full history is retained in the store; this selects
// what each model call sees. tcMap carries the P7 tool-call rows for the
// selected messages' assistant rows (see wireTurnMessages; an empty map = a
// conversation with no tool activity — the request is identical to the
// pre-tools shape).
//
// prof is the conversation's active model's model profile — the request
// builder's model-facing decisions (what the model gets back of its own
// reasoning, how the summary is framed, the estimate factor, the verbatim
// tail) all come from it, so a model-specific profile changes the request
// without the harness special-casing the model.
func buildRequest(conv *store.Conversation, msgs []store.Message, prof profile.Profile, tcMap map[int64][]store.ToolCall, skillBlock string) (provider.ChatRequest, int) {
	// Latest summary (role=summary) — the last one in seq order (summaries are
	// chained; the builder uses only the latest, which already folds in the rest).
	latestSummarySeq := -1
	var latestSummary *store.Message
	for i := range msgs {
		if msgs[i].Role == roleSummary {
			latestSummary = &msgs[i]
			latestSummarySeq = msgs[i].Seq
		}
	}
	// Raw messages for the request (model-facing roles only — see
	// modelFacingRole; the card rows are display state, never model text —
	// seq after the latest summary). When the summary is the latest (stored
	// after all the raw messages), there are no raw messages since it, so the
	// last KeepLastMessages messages are sent verbatim (the chat resumes
	// exactly where it left off). When there's no summary, all the raw
	// messages are sent.
	messages := make([]store.Message, 0, len(msgs))
	for _, m := range msgs {
		if !modelFacingRole(m.Role) {
			continue
		}
		if m.Seq > latestSummarySeq {
			messages = append(messages, m)
		}
	}
	if latestSummary != nil && len(messages) == 0 {
		// The summary is the latest (stored after all the raw messages).
		// Send the last KeepLastMessages verbatim (the chat resumes exactly
		// where it left off).
		for _, m := range msgs {
			if !modelFacingRole(m.Role) {
				continue
			}
			messages = append(messages, m)
		}
		if len(messages) > prof.KeepLastMessages {
			messages = messages[len(messages)-prof.KeepLastMessages:]
		}
	}

	var sysParts []provider.ContentPart
	tokens := estimateTokens(conv.FrozenSystemPrompt, prof)
	if conv.FrozenSystemPrompt != "" {
		sysParts = append(sysParts, provider.ContentPart{Text: conv.FrozenSystemPrompt})
	}
	if latestSummary != nil {
		fr := prof.SummaryFraming(latestSummary.Content)
		sysParts = append(sysParts, provider.ContentPart{Text: fr})
		tokens += estimateTokens(fr, prof)
	}
	// Whether this model receives earlier assistant reasoning traces — the
	// profile's decision (general: yes — the model sees its own earlier
	// reasoning for continuity).
	includeReasoning := prof.ReasoningInTranscript
	reqMsgs := wireTurnMessages(messages, tcMap, includeReasoning)
	// The ACTIVE SKILL SET's block FLOATS at the head of the message list —
	// one ephemeral user message, re-injected every request, injected
	// right AFTER the compaction message (the summary's framing rides the
	// system part above, so the head of Messages is the position after
	// it). Anchored there, it is part of the stable prefix: history
	// GROWS BELOW the block, so every request is an exact extension of
	// the previous one and the KV prefix cache survives all turns — only
	// a load/unload (the block appears/disappears) or a compaction (the
	// summary changes) re-encodes. Never the system prompt (the cached
	// head of every request); never a per-turn insertion point either
	// (a block inserted before the current user message moves every
	// turn, re-encoding everything after the previous insertion).
	if skillBlock != "" {
		reqMsgs = append([]provider.Message{{Role: provider.RoleUser, Text: skillBlock}}, reqMsgs...)
	}
	for _, pm := range reqMsgs {
		tokens += estimateTokens(pm.Text+pm.Reasoning, prof)
		// The tool-call ARGUMENTS ride on the assistant message's tool_calls
		// and are part of the prompt the model sends — count them, or the
		// estimate undercounts a tool-using turn. (The tool RESULTS are
		// separate role=tool messages; their Text is counted above.)
		for _, tc := range pm.ToolCalls {
			tokens += estimateTokens(tc.Arguments, prof)
		}
	}
	req := provider.ChatRequest{System: sysParts, Messages: reqMsgs, ConversationID: conv.ID}
	// The conversation's reasoning-effort choice, when the active model's
	// profile supports it (see profile.ReasoningEffortFor): an unsupported
	// or stale choice is dropped — the provider's own default then applies,
	// and no value the model's API could reject is ever sent.
	if e := prof.ReasoningEffortFor(conv.ReasoningEffort); e != "" {
		req.ReasoningEffort = e
	}
	return req, tokens
}

// latestSummaryAndMessages returns the latest summary's content + the
// model-facing messages since it (modelFacingRole only — the card rows are
// display state, never model text; seq after the summary's seq).
func latestSummaryAndMessages(msgs []store.Message) (prevSummary string, messages []store.Message) {
	latestSummarySeq := -1
	for _, m := range msgs {
		if m.Role == roleSummary {
			latestSummarySeq = m.Seq
			prevSummary = m.Content
		}
	}
	messages = make([]store.Message, 0, len(msgs))
	for _, m := range msgs {
		if !modelFacingRole(m.Role) {
			continue
		}
		if m.Seq > latestSummarySeq {
			messages = append(messages, m)
		}
	}
	return prevSummary, messages
}
