package store

import "testing"

// TestAgentMessageQueue is the store-level half of the unified agent
// transport (v2): send queues (pending, kind, expiry), pending lists
// oldest-first, the per-pair count feeds the cap, per-message delivery
// marks + stamps the delivery row, and the sender/receiver reads serve
// receipts and reply-state.
func TestAgentMessageQueue(t *testing.T) {
	us, err := OpenUser(t.TempDir())
	if err != nil {
		t.Fatalf("OpenUser: %v", err)
	}
	defer us.Close()

	m1, err := us.SendAgentMessage("a", "b", "first", "", "", nil)
	if err != nil {
		t.Fatalf("SendAgentMessage: %v", err)
	}
	if m1.State != AgentMsgPending {
		t.Fatalf("a fresh message must be pending: %+v", m1)
	}
	if m1.Kind != AgentMsgNote {
		t.Fatalf("default kind must be note: %+v", m1)
	}
	if m1.ExpiresAt == "" {
		t.Fatalf("a fresh message must carry its TTL deadline: %+v", m1)
	}
	if _, err := us.SendAgentMessage("a", "b", "second", AgentMsgQuestion, "", nil); err != nil {
		t.Fatalf("SendAgentMessage: %v", err)
	}
	if _, err := us.SendAgentMessage("c", "b", "other sender", "", "", nil); err != nil {
		t.Fatalf("SendAgentMessage: %v", err)
	}

	pending, err := us.PendingAgentMessages("b")
	if err != nil {
		t.Fatalf("PendingAgentMessages: %v", err)
	}
	if len(pending) != 3 {
		t.Fatalf("pending = %d, want 3: %+v", len(pending), pending)
	}
	if pending[0].Text != "first" || pending[0].ID != m1.ID {
		t.Fatalf("pending is not oldest-first: %+v", pending)
	}
	// The per-pair count (the cap): only a->b counts for pair (a, b).
	if n, err := us.CountPendingAgentMessages("a", "b"); err != nil || n != 2 {
		t.Fatalf("count(a,b) = %d, %v — want 2", n, err)
	}
	if n, err := us.CountPendingAgentMessages("b", "a"); err != nil || n != 0 {
		t.Fatalf("count(b,a) = %d, %v — want 0 (direction matters)", n, err)
	}
	// Delivery marks ONE queue row, naming the consuming delivery row.
	if err := us.MarkAgentMessageDelivered(pending[0].ID, "msg:42"); err != nil {
		t.Fatalf("MarkAgentMessageDelivered: %v", err)
	}
	if err := us.MarkAgentMessageDelivered(pending[0].ID, "msg:42"); err == nil {
		t.Fatalf("marking a non-pending row must fail")
	}
	pending, _ = us.PendingAgentMessages("b")
	if len(pending) != 2 {
		t.Fatalf("pending after one delivery = %d, want 2: %+v", len(pending), pending)
	}
	got, err := us.GetAgentMessage(m1.ID)
	if err != nil {
		t.Fatalf("GetAgentMessage: %v", err)
	}
	if got.State != AgentMsgDelivered || got.DeliveryRef != "msg:42" || got.DeliveredAt == "" {
		t.Fatalf("delivered row wrong: %+v", got)
	}
	// The sender/receiver reads (receipts + reply state).
	sent, err := us.SentAgentMessages("a", "")
	if err != nil || len(sent) != 2 {
		t.Fatalf("SentAgentMessages(a) = %d, %v — want 2", len(sent), err)
	}
	// The reply: b answers a's question #2 (by id) — HasReply must see it.
	if _, err := us.SendAgentMessage("b", "a", "the answer", "", "", &pending[0].ID); err != nil {
		t.Fatalf("SendAgentMessage (reply): %v", err)
	}
	if ok, err := us.HasReply("a", "b", pending[0].ID); err != nil || !ok {
		t.Fatalf("HasReply = %v, %v — want true (reply by id)", ok, err)
	}
	recvd, err := us.ReceivedAgentMessages("b", "a", "")
	if err != nil || len(recvd) != 1 {
		t.Fatalf("ReceivedAgentMessages(b,a) = %d, %v — want 1", len(recvd), err)
	}
	if recvd[0].ReplyToMessageID == nil || *recvd[0].ReplyToMessageID != pending[0].ID {
		t.Fatalf("reply must carry its reply_to_message_id: %+v", recvd[0])
	}
}

// TestAgentMessageBounceAndSweep is the lazy lifecycle half: archive/delete
// bounce a target's pending inbound (the audit keeps text/kind), and the
// sweep bounces expired pending (the TTL discovery — no timers).
func TestAgentMessageBounceAndSweep(t *testing.T) {
	us, err := OpenUser(t.TempDir())
	if err != nil {
		t.Fatalf("OpenUser: %v", err)
	}
	defer us.Close()
	if _, err := us.CreateConversation("closed conv", "m"); err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	if _, err := us.CreateConversation("deleted conv", "m"); err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	closed, _ := us.FindConversationByTitle("closed conv")
	deleted, _ := us.FindConversationByTitle("deleted conv")

	// Two pending inbound per target, one of them a question.
	if _, err := us.SendAgentMessage("s", closed.ID, "to closed", AgentMsgQuestion, "", nil); err != nil {
		t.Fatalf("SendAgentMessage: %v", err)
	}
	if _, err := us.SendAgentMessage("s", closed.ID, "to closed note", "", "", nil); err != nil {
		t.Fatalf("SendAgentMessage: %v", err)
	}
	if _, err := us.SendAgentMessage("s", deleted.ID, "to deleted", "", "", nil); err != nil {
		t.Fatalf("SendAgentMessage: %v", err)
	}

	// Archive bounces (target_closed); delete bounces (target_deleted).
	if err := us.SetConversationArchived(closed.ID, true); err != nil {
		t.Fatalf("SetConversationArchived: %v", err)
	}
	if n, err := us.CountPendingAgentMessages("s", closed.ID); err != nil || n != 0 {
		t.Fatalf("pending to archived target = %d, %v — want 0 (bounced)", n, err)
	}
	pending, err := us.PendingAgentMessages(closed.ID)
	if err != nil || len(pending) != 0 {
		t.Fatalf("PendingAgentMessages(archived) = %d, %v — want 0", len(pending), err)
	}
	if err := us.DeleteConversation(deleted.ID); err != nil {
		t.Fatalf("DeleteConversation: %v", err)
	}
	if n, _ := us.CountPendingAgentMessages("s", deleted.ID); n != 0 {
		t.Fatalf("pending to deleted target = %d, want 0 (bounced)", n)
	}
	// The audit rows survive, with reasons (the deleted target's conv row
	// is gone — the queue row still says where it was headed).
	audit, err := us.SentAgentMessages("s", "")
	if err != nil || len(audit) != 3 {
		t.Fatalf("SentAgentMessages(s) = %d, %v — want 3 (audit rows)", len(audit), err)
	}
	var bouncedClosed, bouncedDeleted int
	for _, m := range audit {
		switch {
		case m.State == AgentMsgBounced && m.BounceReason == AgentMsgBounceClosed:
			bouncedClosed++
		case m.State == AgentMsgBounced && m.BounceReason == AgentMsgBounceDeleted:
			bouncedDeleted++
		}
	}
	if bouncedClosed != 2 || bouncedDeleted != 1 {
		t.Fatalf("bounce audit wrong: closed=%d deleted=%d (want 2/1): %+v", bouncedClosed, bouncedDeleted, audit)
	}

	// The sweep: a backdated expiry bounces on contact.
	if _, err := us.SendAgentMessage("s", "s2", "will expire", AgentMsgHeartbeat, "", nil); err != nil {
		t.Fatalf("SendAgentMessage: %v", err)
	}
	if _, err := us.db.Exec(`UPDATE agent_messages SET expires_at = ? WHERE to_conversation = 's2'`, "2000-01-01T00:00:00Z"); err != nil {
		t.Fatalf("backdate expiry: %v", err)
	}
	n, err := us.SweepExpiredAgentMessages()
	if err != nil || n != 1 {
		t.Fatalf("SweepExpiredAgentMessages = %d, %v — want 1", n, err)
	}
	if n, _ := us.CountPendingAgentMessages("s", "s2"); n != 0 {
		t.Fatalf("pending after sweep = %d, want 0", n)
	}
}

// TestAgentMessageDeliveryRow is the store half of the inter-agent bubble:
// the delivery row lands with its envelope fields (role from the caller),
// and BOTH the text and the frozen identity line are FTS-searchable.
func TestAgentMessageDeliveryRow(t *testing.T) {
	us, err := OpenUser(t.TempDir())
	if err != nil {
		t.Fatalf("OpenUser: %v", err)
	}
	defer us.Close()
	conv, err := us.CreateConversation("task: subagent demo", "m")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	srcID := int64(42)
	row, err := us.AppendAgentMessageRow(conv.ID, "agentmsg", "the result text", "bevin from conversation task: subagent demo", AgentMsgResult, "sender-conv-id", nil, "", &srcID)
	if err != nil {
		t.Fatalf("AppendAgentMessageRow: %v", err)
	}
	if row.Role != "agentmsg" || row.FromDisplay != "bevin from conversation task: subagent demo" ||
		row.AMKind != AgentMsgResult || row.AMFromConv != "sender-conv-id" || row.AgentMessageID == nil || *row.AgentMessageID != 42 {
		t.Fatalf("delivery row fields wrong: %+v", row)
	}
	// FTS: both the clean text and the identity line must hit.
	for _, q := range []string{"result text", "bevin from conversation"} {
		var n int
		if err := us.db.QueryRow(`SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?`, q).Scan(&n); err != nil {
			t.Fatalf("FTS MATCH %q: %v", q, err)
		}
		if n == 0 {
			t.Fatalf("FTS must find %q (the delivery row's text and from_display are indexed)", q)
		}
	}
	// The delivery row is in ListMessages (the wire + UI read it).
	msgs, err := us.ListMessages(conv.ID)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("ListMessages = %d, %v — want 1", len(msgs), err)
	}
	if msgs[0].Role != "agentmsg" {
		t.Fatalf("delivery row role = %q, want agentmsg", msgs[0].Role)
	}
}
