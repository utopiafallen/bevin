package agent

import (
	"testing"

	"github.com/utopiafallen/bevin/internal/store"
)

// TestConversationsBatchedMarkers — the list's agent-messaging markers
// (pending inbound + awaiting reply out) come from one-pass batch
// reads now, not one query per conversation (and per recipient pair).
// The batched values must equal the per-row computation on the same
// state: a reply by id resolves only its question, pending counts
// every undelivered inbound row, notes never await.
func TestConversationsBatchedMarkers(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	mk := func(title string) string {
		t.Helper()
		c, err := us.CreateConversation(title, "m1")
		if err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	sender, recipient, idle := mk("sender"), mk("recipient"), mk("idle")

	send := func(from, to, text, kind string, replyTo *int64) *store.AgentMessage {
		t.Helper()
		m, err := us.SendAgentMessage(from, to, text, kind, "", replyTo)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	q1 := send(sender, recipient, "first question", store.AgentMsgQuestion, nil)
	q2 := send(sender, recipient, "second question", store.AgentMsgQuestion, nil)
	send(sender, recipient, "a note", store.AgentMsgNote, nil)
	// A reply carrying q2's id resolves only #q2.
	send(recipient, sender, "answer two", store.AgentMsgNote, &q2.ID)
	// One more open question from the sender.
	send(sender, recipient, "third question", store.AgentMsgQuestion, nil)
	_ = q1

	// The batch maps directly.
	pending, err := us.PendingAgentMessageCounts()
	if err != nil {
		t.Fatal(err)
	}
	if pending[recipient] != 4 {
		t.Fatalf("PendingAgentMessageCounts[recipient] = %d, want 4", pending[recipient])
	}
	if pending[sender] != 1 {
		t.Fatalf("PendingAgentMessageCounts[sender] = %d, want 1 (the reply)", pending[sender])
	}
	awaiting := awaitingReplyOutByConversation(us)
	if awaiting[sender] != 2 {
		t.Fatalf("awaitingReplyOutByConversation[sender] = %d, want 2 (q1 + q3)", awaiting[sender])
	}
	if _, ok := awaiting[idle]; ok {
		t.Fatalf("awaitingReplyOutByConversation has an idle entry: %v", awaiting)
	}

	// The list itself carries the same markers.
	summaries, err := a.Conversations("u1")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]ConversationSummary{}
	for _, s := range summaries {
		byID[s.ID] = s
	}
	if got := byID[sender].AwaitingReplyOut; got != 2 {
		t.Fatalf("list AwaitingReplyOut[sender] = %d, want 2", got)
	}
	if got := byID[sender].PendingAgentIn; got != 1 {
		t.Fatalf("list PendingAgentIn[sender] = %d, want 1 (the reply)", got)
	}
	if got := byID[recipient].PendingAgentIn; got != 4 {
		t.Fatalf("list PendingAgentIn[recipient] = %d, want 4", got)
	}
	if got := byID[recipient].AwaitingReplyOut; got != 0 {
		t.Fatalf("list AwaitingReplyOut[recipient] = %d, want 0", got)
	}
	if got := byID[idle].PendingAgentIn; got != 0 {
		t.Fatalf("list PendingAgentIn[idle] = %d, want 0", got)
	}
	// Equivalence with the per-row computation the list used to run.
	if n := awaitingReplyOut(us, sender); n != 2 {
		t.Fatalf("per-row awaitingReplyOut[sender] = %d, want 2 (batch must agree)", n)
	}
}
