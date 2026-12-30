package store

import (
	"database/sql"
	"testing"
)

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

// TestMigrateV25AgentMessagingBackfill rolls a v25 file back to the v24
// shape (the legacy agent_messages table, no delivery columns, no
// last_wake_at, version 24) and verifies the v25 migration: the backfill
// (delivered_at -> 'delivered', created_at + 24h expiry, note/pending
// defaults), the new columns landing, and the FTS rebuild (content and
// from_display both searchable).
func TestMigrateV25AgentMessagingBackfill(t *testing.T) {
	dir := t.TempDir()
	us, err := OpenUser(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Roll the file to the v24 shape (what the previous build wrote).
	if _, err := us.db.Exec(`
		DROP TRIGGER IF EXISTS messages_ai;
		DROP TRIGGER IF EXISTS messages_ad;
		DROP TRIGGER IF EXISTS messages_au;
		DROP TABLE IF EXISTS messages_fts;
		CREATE TABLE agent_messages_v24 AS
			SELECT id, from_conversation, to_conversation, text, delivered_at, created_at FROM agent_messages;
		DROP TABLE agent_messages;
		ALTER TABLE agent_messages_v24 RENAME TO agent_messages;
		INSERT INTO agent_messages (id, from_conversation, to_conversation, text, delivered_at, created_at) VALUES
			(1, 'a', 'b', 'an old delivered note', '2026-12-01T10:00:00Z', '2026-12-01T09:00:00Z'),
			(2, 'a', 'b', 'an old pending note', NULL, '2026-12-01T09:30:00Z');
	`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"from_display", "am_kind", "am_from_conversation", "am_reply_to", "am_attach", "agent_message_id"} {
		if _, err := us.db.Exec(`ALTER TABLE messages DROP COLUMN ` + c); err != nil {
			t.Fatalf("dropping messages.%s: %v", c, err)
		}
	}
	if _, err := us.db.Exec(`ALTER TABLE tasks DROP COLUMN last_wake_at`); err != nil {
		t.Fatal(err)
	}
	if _, err := us.db.Exec(`ALTER TABLE conversations DROP COLUMN last_wake_at`); err != nil {
		t.Fatal(err)
	}
	// v26 (threads) sits above v25 — the rollback must strip its
	// additions too, or the re-open applies v26 on top of a file that
	// already carries the columns.
	if _, err := us.db.Exec(`DROP INDEX IF EXISTS idx_conv_parent`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"parent_conversation_id", "origin_message_id", "origin_seq"} {
		if _, err := us.db.Exec(`ALTER TABLE conversations DROP COLUMN ` + c); err != nil {
			t.Fatalf("dropping conversations.%s: %v", c, err)
		}
	}
	// v28 (checkpoint compaction) sits above v26 the same way (v27 is a
	// CREATE TABLE — idempotent, nothing to strip): the rollback drops
	// its column or the re-open's v28 ALTER hits a duplicate.
	if _, err := us.db.Exec(`ALTER TABLE messages DROP COLUMN checkpoint_state`); err != nil {
		t.Fatalf("dropping messages.checkpoint_state: %v", err)
	}
	// v30 (reflection nudge) sits above v29 the same way (v29 is a
	// CREATE TABLE — idempotent, nothing to strip): the rollback drops
	// its column or the re-open's v30 ALTER hits a duplicate.
	if _, err := us.db.Exec(`ALTER TABLE conversations DROP COLUMN reflection_nudge`); err != nil {
		t.Fatalf("dropping conversations.reflection_nudge: %v", err)
	}
	// v31 (chat-image pointer rows) sits above v30 the same way: the
	// rollback drops its column or the re-open's v31 ALTER hits a
	// duplicate.
	if _, err := us.db.Exec(`ALTER TABLE attachments DROP COLUMN workspace_id`); err != nil {
		t.Fatalf("dropping attachments.workspace_id: %v", err)
	}
	// v32 (row identity — the client token) sits above v31 the same way:
	// the rollback drops its column in BOTH tables, or the re-open's v32
	// ALTERs hit duplicates.
	for _, tbl := range []string{"queued_user_messages", "messages"} {
		if _, err := us.db.Exec(`ALTER TABLE ` + tbl + ` DROP COLUMN client_token`); err != nil {
			t.Fatalf("dropping %s.client_token: %v", tbl, err)
		}
	}
	// v36 (archive KV-cache purge stamp) sits above v35 the same way
	// (v35 is a CREATE INDEX — idempotent, nothing to strip): the
	// rollback drops its column or the re-open's v36 ALTER hits a
	// duplicate.
	if _, err := us.db.Exec(`ALTER TABLE conversations DROP COLUMN kv_cache_purged_at`); err != nil {
		t.Fatalf("dropping conversations.kv_cache_purged_at: %v", err)
	}
	// v37 (persona core) sits above v36 the same way (its CREATE
	// TABLEs are idempotent): the rollback drops its columns or the
	// re-open's v37 ALTERs hit duplicates.
	for _, drop := range []string{
		`ALTER TABLE memories DROP COLUMN facets`,
		`ALTER TABLE profile DROP COLUMN facets`,
		`ALTER TABLE workspaces DROP COLUMN tags`,
		`ALTER TABLE conversations DROP COLUMN persona_id`,
		`ALTER TABLE conversations DROP COLUMN persona_snapshot`,
		// v38 (persona curation): tasks.persona_snapshot is an ALTER
		// (the proposals table is a CREATE TABLE — idempotent).
		`ALTER TABLE tasks DROP COLUMN persona_snapshot`,
	} {
		if _, err := us.db.Exec(drop); err != nil {
			t.Fatal(err)
		}
	}
	// The version table carries one row per APPLIED migration — drop
	// the v25 row (the max becomes 24).
	if _, err := us.db.Exec(`DELETE FROM schema_version WHERE version > 24`); err != nil {
		t.Fatal(err)
	}
	if err := us.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen: the v25 step applies to the v24 file.
	us, err = OpenUser(dir)
	if err != nil {
		t.Fatalf("re-open (v24 file): %v", err)
	}
	defer us.Close()

	// The queue rows backfilled: the delivered row stays delivered; the
	// pending row becomes a note with created_at + 24h expiry.
	all, err := us.SentAgentMessages("a", "")
	if err != nil || len(all) != 2 {
		t.Fatalf("want 2 backfilled queue rows, got %d (%v)", len(all), err)
	}
	var gotDelivered, gotPending bool
	for _, m := range all {
		switch m.ID {
		case 1:
			if m.State != AgentMsgDelivered || m.Kind != AgentMsgNote {
				t.Fatalf("delivered row backfill = state %q kind %q, want delivered/note", m.State, m.Kind)
			}
			gotDelivered = true
		case 2:
			if m.State != AgentMsgPending || m.Kind != AgentMsgNote {
				t.Fatalf("pending row backfill = state %q kind %q, want pending/note", m.State, m.Kind)
			}
			if m.ExpiresAt != "2026-12-02T09:30:00Z" {
				t.Fatalf("pending row expiry backfill = %q, want created_at + 24h", m.ExpiresAt)
			}
			gotPending = true
		}
	}
	if !gotDelivered || !gotPending {
		t.Fatalf("backfill rows missing: delivered=%v pending=%v", gotDelivered, gotPending)
	}
	// The new columns landed (the SELECTs parse — no rows required).
	for name, q := range map[string]string{
		"tasks.last_wake_at":         `SELECT last_wake_at FROM tasks WHERE 1=0`,
		"conversations.last_wake_at": `SELECT last_wake_at FROM conversations WHERE 1=0`,
		"messages.from_display":      `SELECT from_display FROM messages WHERE 1=0`,
	} {
		if err := us.db.QueryRow(q).Scan(new(string)); err != nil && err != sql.ErrNoRows {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// The FTS rebuild: a content row AND a delivery row's from_display
	// are both searchable (the external-content table was dropped,
	// recreated with the wider column set, and re-populated).
	c, err := us.CreateConversation("fts conv", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.AppendMessage(c.ID, "assistant", "needle xyzzy here", "", "", nil); err != nil {
		t.Fatal(err)
	}
	srcID := int64(1)
	row, err := us.AppendAgentMessageRow(c.ID, "agentmsg", "the backfilled delivery", "bevin from conversation legacy", "note", "a", nil, "", &srcID)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	for _, q := range []string{"needle xyzzy", "bevin from conversation legacy"} {
		if err := us.db.QueryRow(`SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?`, q).Scan(&n); err != nil {
			t.Fatalf("FTS MATCH %q: %v", q, err)
		}
		if n != 1 {
			t.Fatalf("FTS after rebuild: %d hits for %q, want 1", n, q)
		}
	}
	if row.Role != "agentmsg" {
		t.Fatalf("delivery row role = %q, want agentmsg", row.Role)
	}
}
