package agent

import (
	"context"
	"testing"

	"github.com/utopiafallen/bevin/internal/provider"
)

// TestRowIdentityChunksCarryPersistedSeqs pins the multi-device sync's
// dedupe contract (2026-12-06): every row the UI renders live learns its
// persisted seq at the moment the row is PERSISTED — not late, not
// positionally. The old scheme tagged the turn's rows AFTER the turn, by
// mapping on-screen rows onto the done event's seq array (user row =
// seqs[0], the rest aligned from the tail): parallel tool calls (one
// persisted row, N live rows) broke the count and the mapping bailed,
// and a stream that dropped before "done" never ran it at all — either
// way the sync pull re-rendered the untagged tool rows BELOW the final
// reply (the duplicate-tool-row class, worst after QUIC drops).
//
// The contract, per row type:
//   - UserSeq chunk: the user row (persisted before the model loop).
//   - ToolSeq on tool issue chunks: the carrier row's seq (persisted
//     before the indicator is emitted); all parallel calls of one model
//     reply share it (one persisted row carries N sidecar entries — the
//     history render tags the bubble + all N tool rows with that one
//     seq, the live rows must match or the dedupe check can't hold).
//   - ReplySeq chunk: the final reply row (persisted when the final
//     answer lands — the one row whose identity can only exist at the
//     end; the server's done payload carries it as reply_seq and the UI
//     tags the bubble it was streaming).
func TestRowIdentityChunksCarryPersistedSeqs(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	// TWO parallel calls of one model reply — the 2-live-rows / 1-
	// persisted-row case that also broke the old positional mapping
	// (more live rows than turn seqs).
	fp := &fakeProvider{
		toolCalls: []provider.ToolCall{
			{Name: "context_usage", Arguments: `{}`},
			{Name: "context_usage", Arguments: `{}`},
		},
		replies: []string{"narration", "final"},
	}
	a.providers["m1"] = fp
	var chunks []provider.Chunk
	_, _, err = a.TurnStream(context.Background(), "u1", convID, "go", nil, nil, func(c provider.Chunk) error {
		chunks = append(chunks, c)
		return nil
	})
	if err != nil {
		t.Fatalf("TurnStream: %v", err)
	}
	var userSeq, replySeq int
	var haveUser, haveReply bool
	var issued []int
	var doneCount int
	for _, c := range chunks {
		switch {
		case c.UserSeq != nil:
			if haveUser {
				t.Fatalf("two UserSeq chunks (%d, %d) — the user row is persisted once", userSeq, *c.UserSeq)
			}
			userSeq, haveUser = *c.UserSeq, true
		case c.ReplySeq != nil:
			if haveReply {
				t.Fatalf("two ReplySeq chunks (%d, %d) — the reply row is persisted once", replySeq, *c.ReplySeq)
			}
			replySeq, haveReply = *c.ReplySeq, true
		case c.ToolName == "context_usage" && !c.ToolDone:
			if c.ToolSeq == nil {
				t.Fatal("issue indicator carries no ToolSeq (the carrier row's persisted seq)")
			}
			issued = append(issued, *c.ToolSeq)
		case c.ToolName == "context_usage" && c.ToolDone:
			doneCount++
		}
	}
	// NOTE: the user row is the conversation's FIRST row — seq 0 (the
	// store numbers from 0). Presence, not value, is the contract: a
	// plain int's zero value would have read "absent" for exactly this
	// row, leaving the first message of every conversation to the
	// adoption heuristics.
	if !haveUser {
		t.Fatal("no UserSeq chunk (the user row's identity must ride the turn stream)")
	}
	if !haveReply {
		t.Fatal("no ReplySeq chunk (the reply row's identity must ride the turn stream)")
	}
	if len(issued) != 2 {
		t.Fatalf("issue indicators = %d, want 2 (one row per parallel call)", len(issued))
	}
	if doneCount != 2 {
		t.Fatalf("done indicators = %d, want 2", doneCount)
	}
	if issued[0] != issued[1] {
		t.Fatalf("parallel calls' ToolSeq = %v, want both equal (one carrier row, the history render tags all its tool rows with its seq)", issued)
	}
	// The turn's rows are strictly ordered: user < tool carrier < reply.
	if !(userSeq < issued[0] && issued[0] < replySeq) {
		t.Fatalf("row order = user %d, tool %d, reply %d — want user < tool < reply", userSeq, issued[0], replySeq)
	}
	// Cross-check every identity against the store.
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	bySeq := map[int]string{}
	var carrier int64
	for _, m := range msgs {
		bySeq[m.Seq] = m.Role
		if m.Seq == issued[0] {
			carrier = m.ID
		}
	}
	if bySeq[userSeq] != roleUser {
		t.Fatalf("UserSeq %d is role %q, want %q", userSeq, bySeq[userSeq], roleUser)
	}
	if bySeq[issued[0]] != roleAssistant {
		t.Fatalf("ToolSeq %d is role %q, want %q (the carrier row that holds the tool calls)", issued[0], bySeq[issued[0]], roleAssistant)
	}
	if bySeq[replySeq] != roleAssistant {
		t.Fatalf("ReplySeq %d is role %q, want %q (the final reply row)", replySeq, bySeq[replySeq], roleAssistant)
	}
	calls, err := us.ToolCallsForMessage(carrier)
	if err != nil {
		t.Fatalf("ToolCallsForMessage: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("carrier row %d carries %d tool calls, want 2 (the sidecar entries the live rows stand for)", carrier, len(calls))
	}
}
