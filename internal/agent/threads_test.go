package agent

import (
	"context"
	"fmt"
	"strings"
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

// TestThreadFirstMessageCompacts — the thread's compaction timing: the
// FORK runs no model call and stores no summary (the thread stands with
// its full copied prefix) — the copied prefix compacts at the thread's
// FIRST USER MESSAGE instead: the turn's pre-compact gate folds it into
// a context checkpoint before the first reply call, so the thread's
// first reply runs from lean (summary + verbatim tail) context.
func TestThreadFirstMessageCompacts(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	// m1's MaxContext is 1000 in the test config → budget = 800 tokens.
	if cfg.Models[0].MaxContext != 1000 {
		t.Fatalf("test precondition: m1 MaxContext = %d, want 1000", cfg.Models[0].MaxContext)
	}
	fp := &fakeProvider{summarizeReply: "the parent context, folded"}
	a.providers["m1"] = fp
	ctx := context.Background()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	parent, err := a.CreateConversation(ctx, "u1", "parent conv", "", "")
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	// The copied prefix: 12 rows × ~1000 chars ≈ 3000 tokens by the
	// char/4 estimate — well over the 800 budget.
	for i := 0; i < 12; i++ {
		role := roleUser
		if i%2 == 1 {
			role = roleAssistant
		}
		if _, err := us.AppendMessage(parent, role, fmt.Sprintf("row %d %s", i, strings.Repeat("x", 1000)), "", "", nil); err != nil {
			t.Fatalf("append row %d: %v", i, err)
		}
	}
	parentMsgs, err := us.ListMessages(parent)
	if err != nil {
		t.Fatalf("list parent: %v", err)
	}
	conv, _, err := a.ForkThread(ctx, "u1", parent, parentMsgs[len(parentMsgs)-1].ID, "", "")
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	// The fork made no model call and stored no compaction row: the
	// thread stands with its full copied prefix.
	if got := len(fp.allCalls()); got != 0 {
		t.Fatalf("the fork made %d model call(s), want 0 (the fork runs no model call)", got)
	}
	thMsgs, err := us.ListMessages(conv.ID)
	if err != nil {
		t.Fatalf("list thread: %v", err)
	}
	if len(thMsgs) != 12 {
		t.Fatalf("copied rows = %d, want 12", len(thMsgs))
	}
	for _, m := range thMsgs {
		if m.Role == roleSummary || m.Role == roleCheckpoint {
			t.Fatalf("the fork stored a %s row — the fork compacts nothing", m.Role)
		}
	}
	// The FIRST USER MESSAGE triggers the compaction before the first
	// reply call.
	if _, _, err := a.Turn(ctx, "u1", conv.ID, "first question in the thread", nil, nil, 0); err != nil {
		t.Fatalf("first turn: %v", err)
	}
	calls := fp.allCalls()
	if len(calls) < 2 {
		t.Fatalf("first turn made %d model call(s), want >= 2 (checkpoint windows, then the lean reply)", len(calls))
	}
	// Every call before the reply is a checkpoint window: the loop
	// folds the copied prefix in budget-sized windows before the first
	// reply call (the checkpoint rides the conversation's own prompt —
	// there is no legacy meta-call any more).
	for i, c := range calls[:len(calls)-1] {
		if !isCheckpointRequest(c) {
			t.Fatalf("call %d is not a checkpoint window — the first message's compaction must run before the reply", i)
		}
	}
	// The reply call runs from lean context: the summary's framing is a
	// second system part, and the messages are the verbatim tail — not
	// the 13-row prefix (12 copied + the question).
	reply := calls[len(calls)-1]
	if isCheckpointRequest(reply) || isSummarizeRequest(reply) {
		t.Fatalf("second model call is a meta-call, want the reply")
	}
	if len(reply.System) < 2 {
		t.Fatalf("reply call carries %d system part(s), want 2 (frozen prompt + the folded summary)", len(reply.System))
	}
	if !strings.Contains(reply.System[1].Text, "the parent context, folded") {
		t.Fatalf("reply call's summary framing = %q, want the checkpoint text", reply.System[1].Text)
	}
	if len(reply.Messages) >= 13 {
		t.Fatalf("reply call sent %d messages, want the verbatim tail (5) — the prefix is folded into the summary", len(reply.Messages))
	}
	questionInReply := false
	for _, m := range reply.Messages {
		if strings.Contains(m.Text, "first question in the thread") {
			questionInReply = true
		}
	}
	if !questionInReply {
		t.Fatalf("the first user message is not in the reply request (it rides the verbatim tail)")
	}
	// Exactly one non-checkpoint call — the reply. Every other call
	// (the fold's windows, and any post-turn compaction hygiene pass
	// when the tail alone still exceeds the budget) is a checkpoint.
	nonCheckpoint := 0
	for i, c := range calls {
		if !isCheckpointRequest(c) {
			nonCheckpoint++
			if i != len(calls)-1 {
				t.Fatalf("call %d is a non-checkpoint call before the reply — the fold must finish first", i)
			}
		}
	}
	if nonCheckpoint != 1 {
		t.Fatalf("%d non-checkpoint calls, want exactly 1 (the reply)", nonCheckpoint)
	}
	// The summary row landed on the thread (the full history is retained
	// in the store; the summary only changes what the requests carry).
	thMsgs, err = us.ListMessages(conv.ID)
	if err != nil {
		t.Fatalf("list thread after turn: %v", err)
	}
	summaries := 0
	for _, m := range thMsgs {
		if m.Role == roleSummary {
			summaries++
		}
	}
	if summaries == 0 {
		t.Fatalf("no summary row on the thread after the first message — the compaction did not anchor")
	}
}
