package agent

import (
	"context"
	"testing"

	"github.com/utopiafallen/bevin/internal/store"
)

// TestForkThread — the agent's fork path (the server's POST
// /api/conversations/{id}/threads): the parent's rows up to the origin
// are copied, the pointers + title are set, the workspace/model/effort
// inherit, and the store's refusals (nesting, task conversation, a
// non-threadable origin row) pass through.
func TestForkThread(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	ctx := context.Background()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}

	parent, err := a.CreateConversation(ctx, "u1", "parent conv", "", "")
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	// Four display rows: user, assistant, user, assistant (seq 0..3 —
	// seqs are 0-based: the first row is seq 0).
	roles := []string{"user", "assistant", "user", "assistant"}
	contents := []string{"first user", "first assistant", "second user", "second assistant"}
	originMsg := int64(0)
	for i := range roles {
		m, err := us.AppendMessage(parent, roles[i], contents[i], "", "", nil)
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		if i == 2 {
			originMsg = m.ID // fork off the SECOND user message (seq 3)
		}
	}

	conv, originSeq, err := a.ForkThread(ctx, "u1", parent, originMsg, "", "")
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	// The pointers.
	if conv.ParentConversationID == nil || *conv.ParentConversationID != parent {
		t.Fatalf("parent pointer = %v, want %s", conv.ParentConversationID, parent)
	}
	if conv.OriginMessageID == nil || *conv.OriginMessageID != originMsg {
		t.Fatalf("origin pointer = %v, want %d", conv.OriginMessageID, originMsg)
	}
	if originSeq != 2 {
		t.Fatalf("originSeq = %d, want 2 (seqs are 0-based)", originSeq)
	}
	// The title: the first ~40 chars of the origin's content.
	if conv.Title != "second user" {
		t.Fatalf("title = %q, want %q", conv.Title, "second user")
	}
	// The inheritance: the parent's model / effort / workspace.
	pconv, err := us.GetConversation(parent)
	if err != nil {
		t.Fatalf("get parent: %v", err)
	}
	if conv.ActiveModelID != pconv.ActiveModelID || conv.ReasoningEffort != pconv.ReasoningEffort || conv.WorkspaceID != pconv.WorkspaceID {
		t.Fatalf("inheritance mismatch: thread (%v %q %v) vs parent (%v %q %v)",
			conv.ActiveModelID, conv.ReasoningEffort, conv.WorkspaceID,
			pconv.ActiveModelID, pconv.ReasoningEffort, pconv.WorkspaceID)
	}
	// The copied prefix: exactly seq 1..3, the same roles/contents.
	msgs, err := us.ListMessages(conv.ID)
	if err != nil {
		t.Fatalf("list thread messages: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("copied rows = %d, want 3", len(msgs))
	}
	for i, m := range msgs {
		if m.Seq != i || m.Role != roles[i] || m.Content != contents[i] {
			t.Fatalf("copied row %d = (seq %d, %q, %q), want (seq %d, %q, %q)",
				i, m.Seq, m.Role, m.Content, i, roles[i], contents[i])
		}
	}
	// The parent is untouched: all four rows.
	pmsgs, err := us.ListMessages(parent)
	if err != nil {
		t.Fatalf("list parent messages: %v", err)
	}
	if len(pmsgs) != 4 {
		t.Fatalf("parent rows = %d, want 4", len(pmsgs))
	}

	// Refusals: nesting (the thread is itself a thread parent), a
	// non-threadable origin (a row the chat log never renders — the
	// summary role), and one thread per message (the origin row already
	// carries the fork above). A nonexistent row is a store-level 404
	// (the server maps it before the stream).
	if _, _, err := a.ForkThread(ctx, "u1", conv.ID, originMsg, "", ""); err != store.ErrThreadNesting {
		t.Fatalf("fork from a thread = %v, want ErrThreadNesting", err)
	}
	if _, _, err := a.ForkThread(ctx, "u1", parent, originMsg, "", ""); err != store.ErrThreadExists {
		t.Fatalf("second fork off one row = %v, want ErrThreadExists", err)
	}
	sumMsg, err := us.AppendMessage(parent, "summary", "a compacted summary", "", "", nil)
	if err != nil {
		t.Fatalf("append summary: %v", err)
	}
	if _, _, err := a.ForkThread(ctx, "u1", parent, sumMsg.ID, "", ""); err != store.ErrThreadOrigin {
		t.Fatalf("fork from a summary row = %v, want ErrThreadOrigin", err)
	}
	if _, _, err := a.ForkThread(ctx, "u1", parent, originMsg+1000, "", ""); err == nil {
		t.Fatal("fork from a nonexistent row should fail")
	}
}
