package store

import (
	"strings"
	"testing"
)

// TestListConversationsSlim — the chat list's read must carry the
// summary fields (title / purpose / workspace / archived / thread
// pointer) without pulling frozen_system_prompt or skill_block.
func TestListConversationsSlim(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("slim me", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetConversationSummary(c.ID, "optimize the list", "conv-list"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetConversationWorkspace(c.ID, "ws-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetConversationArchived(c.ID, true); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListConversations()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("list = %d rows, want 1", len(list))
	}
	got := list[0]
	if got.ID != c.ID || got.Title != "slim me" || got.ActiveModelID != "m1" {
		t.Fatalf("slim row = %+v, want id/title/model", got)
	}
	if got.Purpose != "optimize the list" || got.WorkspaceID != "ws-1" {
		t.Fatalf("slim row purpose/workspace = %q/%q", got.Purpose, got.WorkspaceID)
	}
	if got.ArchivedAt == nil || *got.ArchivedAt == "" {
		t.Fatal("slim row lost the archived stamp")
	}
	if got.CreatedAt == "" || got.LastActivityAt == "" {
		t.Fatal("slim row lost its timestamps")
	}
	// The heavy prompt columns are deliberately NOT read by the list.
	if got.FrozenSystemPrompt != "" || (got.SkillBlock != nil && *got.SkillBlock != "") {
		t.Fatal("slim row pulled heavy columns")
	}
}

// TestConversationStatsUsesCoveringIndex — the per-row stats query
// must walk the (conversation_id, role, seq) index only, never the
// message rows themselves.
func TestConversationStatsUsesCoveringIndex(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("indexed", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(c.ID, "user", "hello", "", "", nil); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN SELECT conversation_id, COUNT(*), COALESCE(MAX(seq), -1)
		FROM messages
		WHERE role IN ('user','assistant','summary','browser_flow','vault_flow','agentmsg','task')
		GROUP BY conversation_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(detail + "\n")
	}
	if !strings.Contains(plan.String(), "COVERING INDEX") || !strings.Contains(plan.String(), "idx_msg_conv_role_seq") {
		t.Fatalf("query plan does not use the covering index:\n%s", plan.String())
	}
}
