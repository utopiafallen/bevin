package server

import (
	"strings"
	"testing"
)

// TestTurnStreamerAssistantBoundary pins the TOOL-LESS row boundary: the
// "assistant" event (a tool-less mid-turn row was persisted — the
// queue-extended final answer) resets the in-flight bubble the same way
// a "tool" event does. The row's content is in the store at that point,
// and a re-attaching view's history fetch renders it — a bubble that
// kept it would double-render it in the attach snapshot (the
// "thinking over the finished reply" class of bug, on the re-attach
// path).
func TestTurnStreamerAssistantBoundary(t *testing.T) {
	ts := newTurnStreamer()
	const conv = "conv-1"
	ts.start(conv)
	ch, cancel, _, _, _, ok := ts.attach(conv)
	if !ok {
		t.Fatal("attach: ok = false, want true")
	}
	defer cancel()

	// The turn's final answer streams...
	ts.publish(conv, "message", map[string]any{"delta": "the final answer"})
	//...and its row is PERSISTED (the queue-extended turn delivers the
	// head after it): the bubble must be empty again — that content is
	// in the store, not in-flight.
	ts.publish(conv, "assistant", map[string]any{"seq": 1})
	if _, _, r, x, _, _ := ts.attach(conv); r != "" || x != "" {
		t.Fatalf("snapshot after assistant = (%q, %q), want empty (the row is persisted)", r, x)
	}

	// The extended reply accumulates into a FRESH bubble (reply_start is
	// fanned out, the message event accumulates) — and carries the
	// ReplyStart-minted identity token (the late joiner's bubble binds
	// by it, like the originating tab's).
	ts.publish(conv, "reply_start", map[string]any{"token": "tok-ext"})
	ts.publish(conv, "message", map[string]any{"delta": "the extended answer"})
	if _, _, r2, x2, tok2, _ := ts.attach(conv); r2 != "" || x2 != "the extended answer" || tok2 != "tok-ext" {
		t.Fatalf("snapshot = (%q, %q, token %q), want (\"\", \"the extended answer\", token \"tok-ext\")", r2, x2, tok2)
	}
	// A boundary clears the token with the bubble (the next reply_start
	// mints a fresh one).
	ts.publish(conv, "assistant", map[string]any{"seq": 2})
	if _, _, _, _, tok3, _ := ts.attach(conv); tok3 != "" {
		t.Fatalf("snapshot token after assistant = %q, want \"\"", tok3)
	}

	ts.end(conv, "done", map[string]any{})
	if got := drain(ch); !strings.EqualFold(strings.Join(got, ","), "message,assistant,reply_start,message,assistant,done") {
		t.Fatalf("events = %v, want [message assistant reply_start message assistant done]", got)
	}
}
