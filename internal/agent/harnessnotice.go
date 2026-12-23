package agent

import (
	"github.com/utopiafallen/bevin/internal/store"
)

// roleHarnessNotice is a HARNESS NOTICE row: a display-only message the
// harness persists to explain one of its own decisions to the user (the
// broken-message replacement — see brokenMessageNotice). It is UI-only by
// construction: modelFacingRole's INCLUSION list excludes it (the model
// never sees a harness notice — an unmarked assistant row would read as
// the model's own earlier speech, and this one is the harness speaking),
// and the display filter admits it (the chat renders it as a system-class
// row). A new display-only role is safe by default on the wire (see
// modelFacingRole).
const roleHarnessNotice = "harness_notice"

// brokenMessageNotice is the replacement notice's text: the model's loop
// hit the provider's 5xx twice — a malformed tool call the provider
// cannot encode 500s every request that carries the row, so a
// conversation with a broken carrier in its history is bricked (no user
// message can advance it). The harness dropped the broken message and
// retried the conversation from the last user message; the model emitted
// a broken message AGAIN, so this row replaces the new broken one
// instead of looping (the user's next message starts a clean request —
// the row itself is display-only and never in the wire).
const brokenMessageNotice = "Bevin note: the model kept emitting malformed results, so the broken message was replaced with this notice. The conversation is clean — the assistant may need a user message to stop generating malformed results; send a new message to continue."

// emptyResponseNotice is the replacement notice's text: the model returned
// empty responses in a row — a successful call with no text, no reasoning,
// and no tool call, which left alone ends the turn with an "(empty reply)"
// row and stops the work. The harness re-issued the conversation once; the
// model came back empty AGAIN, so this row replaces the dud instead of
// looping (the user's next message starts a clean request — the row itself
// is display-only and never in the wire).
const emptyResponseNotice = "Bevin note: the model returned empty responses in a row (no text, no tool call), so this turn ended without a reply. The conversation is clean — send a new message to continue."

// lengthOverflowNotice is the replacement notice's text: the model hit the
// output-token budget (the request builder's cap) twice in a row — a
// completion cut off by its own length. The harness re-issued the
// conversation once (the truncated completion was never persisted —
// nothing to drop); the model hit the cap again, so this row replaces it
// instead of looping (the user's next message starts a clean request —
// the row itself is display-only and never in the wire). The cap is a
// budget, not a failure: the request asked for more than the model can
// produce in one completion, so the user may need to narrow it.
const lengthOverflowNotice = "Bevin note: the model hit the output length limit twice in a row, so this turn ended without a complete reply. The conversation is clean — you may need to narrow your request (or lower the reasoning effort) and send it again."

// exceededOutputBudget reports whether a completion's stop reason means
// the model was cut off by the output-token budget: "length" (the
// OpenAI-wire finish_reason, incl. llama.cpp) and "max_tokens" (the
// Anthropic stop_reason). Other stops — "stop", "tool_calls", "end_turn",
// "tool_use" — are completions, not overflows.
func exceededOutputBudget(stopReason string) bool {
	return stopReason == "length" || stopReason == "max_tokens"
}

// latestAssistantCarrier returns the newest assistant row in hist that
// carries P7 tool-call rows (a "carrier" — the only row shape that can
// break the provider's request encoding: a tool_calls payload the
// template/encoder rejects 500s the whole call; a text-only row cannot).
// Its id is what the 5xx drop-retry deletes (its P7 rows cascade with
// it); its seq is the suspect boundary (a carrier persisted after the
// last accepted request is the one the provider rejected).
func latestAssistantCarrier(hist []store.Message, tcMap map[int64][]store.ToolCall) (id int64, seq int, ok bool) {
	for i := len(hist) - 1; i >= 0; i-- {
		m := hist[i]
		if m.Role != roleAssistant {
			continue
		}
		if len(tcMap[m.ID]) > 0 {
			return m.ID, m.Seq, true
		}
	}
	return 0, 0, false
}
