package store

import (
	"errors"
	"testing"
)

// TestForkConversation — a thread is a forked conversation: the copied prefix (seq <= origin, ALL
// roles, seq/content/reasoning preserved, new row ids), the copied tool
// calls + attachments (new ids, the attachment's rel_path kept — the
// shared on-disk files), the inherited fields (model, effort, workspace,
// skill set + snapshot), the fresh fields (id, title, timestamps, frozen
// prompt, empty purpose, zeroed usage), and the thread pointer.
func TestForkConversation(t *testing.T) {
	s := openTestStore(t)
	parent, err := s.CreateConversation("parent", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetFrozenSystemPrompt(parent.ID, "parent prompt"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetConversationWorkspace(parent.ID, "ws1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetConversationReasoningEffort(parent.ID, "high"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetConversationSkillSet(parent.ID, []string{"global:g1"}); err != nil {
		t.Fatal(err)
	}
	// The history: user, a tool-carrying assistant (empty content row +
	// its P7 sidecar call), the ORIGIN assistant reply, then a row AFTER
	// the origin (must NOT be copied).
	m0, err := s.AppendMessage(parent.ID, "user", "question one", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	m1, err := s.AppendMessage(parent.ID, "assistant", "", "thought", "", ptrStr("m1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO tool_calls (message_id, tool, args, result, success, created_at) VALUES (?,?,?,?,1,'2026-12-04T00:00:00Z')`,
		m1.ID, "search", `{"q":"x"}`, "found it"); err != nil {
		t.Fatal(err)
	}
	m2, err := s.AppendMessage(parent.ID, "assistant", "answer one", "", "", ptrStr("m1"))
	if err != nil {
		t.Fatal(err)
	}
	// A shared location attachment on the origin row (P20 — no file,
	// payload is the record) + an image row reference (the file is
	// parent-owned; only the row is copied).
	if _, err := s.PutAttachment(m2.ID, Attachment{Kind: "location", Ord: 1, Payload: `{"lat":1,"lon":2,"accuracy_m":0}`, SHA256: "abc"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutAttachment(m0.ID, Attachment{Kind: "image", Ord: 1, Name: "a.png", Mime: "image/png", Size: 3, SHA256: "def", RelPath: parent.ID + "/0-1.png", Source: "upload"}); err != nil {
		t.Fatal(err)
	}
	// After the origin: a check-in (non-displayable) + a user row —
	// neither may cross the fork boundary.
	if _, err := s.AppendMessage(parent.ID, "checkin", "internal", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(parent.ID, "user", "question two", "", "", nil); err != nil {
		t.Fatal(err)
	}

	thread, originSeq, err := s.ForkConversation(parent.ID, m2.ID, "thread: answer one", "fresh prompt", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if originSeq != m2.Seq {
		t.Fatalf("originSeq = %d, want %d", originSeq, m2.Seq)
	}
	// The thread pointer.
	if thread.ParentConversationID == nil || *thread.ParentConversationID != parent.ID {
		t.Fatalf("thread parent = %v, want %s", thread.ParentConversationID, parent.ID)
	}
	if thread.OriginMessageID == nil || *thread.OriginMessageID != m2.ID {
		t.Fatalf("thread origin id = %v, want %d", thread.OriginMessageID, m2.ID)
	}
	if thread.OriginSeq != m2.Seq {
		t.Fatalf("thread origin_seq = %d, want %d", thread.OriginSeq, m2.Seq)
	}
	// Fresh fields.
	if thread.ID == parent.ID {
		t.Fatal("thread reuses the parent's id")
	}
	if thread.Title != "thread: answer one" {
		t.Fatalf("thread title = %q", thread.Title)
	}
	if thread.FrozenSystemPrompt != "fresh prompt" {
		t.Fatalf("thread frozen prompt = %q, want the fresh bake", thread.FrozenSystemPrompt)
	}
	if thread.Purpose != "" || thread.LastUsageTokens != 0 || thread.OwnerTaskID != nil || thread.ArchivedAt != nil {
		t.Fatalf("thread fresh state wrong: %+v", thread)
	}
	// Inherited fields.
	if thread.ActiveModelID != "m1" || thread.ReasoningEffort != "high" || thread.WorkspaceID != "ws1" {
		t.Fatalf("thread inherited fields = %q/%q/%q, want m1/high/ws1", thread.ActiveModelID, thread.ReasoningEffort, thread.WorkspaceID)
	}
	// Pinned picks (the draft pane's model selection rides on the fork):
	// they override the inherited values; empty inherits (the call above).
	pinned, _, err := s.ForkConversation(parent.ID, m0.ID, "thread: question one", "fresh prompt", "m9", "low")
	if err != nil {
		t.Fatal(err)
	}
	if pinned.ActiveModelID != "m9" || pinned.ReasoningEffort != "low" {
		t.Fatalf("thread pinned fields = %q/%q, want m9/low", pinned.ActiveModelID, pinned.ReasoningEffort)
	}
	if got := ParseSkillSet(thread.SkillSet); len(got) != 1 || got[0] != "global:g1" {
		t.Fatalf("thread skill set = %v, want [global:g1]", got)
	}

	// The copied prefix: seq 0..origin, all roles, content preserved,
	// new row ids.
	msgs, err := s.ListMessages(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantSeqs := []int{m0.Seq, m1.Seq, m2.Seq}
	if len(msgs) != len(wantSeqs) {
		t.Fatalf("thread rows = %d, want %d (%+v)", len(msgs), len(wantSeqs), msgs)
	}
	for i, m := range msgs {
		if m.Seq != wantSeqs[i] {
			t.Fatalf("thread row %d seq = %d, want %d", i, m.Seq, wantSeqs[i])
		}
		if m.ID == m0.ID || m.ID == m1.ID || m.ID == m2.ID {
			t.Fatalf("thread row %d reuses a parent row id", i)
		}
	}
	if msgs[0].Content != "question one" || msgs[1].Reasoning != "thought" || msgs[2].Content != "answer one" {
		t.Fatalf("thread row content wrong: %+v", msgs)
	}

	// The copied tool call lands on the COPIED assistant row (the
	// sidecar's pair survives the fork).
	var tcCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM tool_calls tc JOIN messages m ON m.id = tc.message_id WHERE m.conversation_id = ?`, thread.ID).Scan(&tcCount); err != nil {
		t.Fatal(err)
	}
	if tcCount != 1 {
		t.Fatalf("thread tool calls = %d, want 1", tcCount)
	}
	var tcTool, tcMsgID string
	if err := s.db.QueryRow(`SELECT tc.tool, m.seq FROM tool_calls tc JOIN messages m ON m.id = tc.message_id WHERE m.conversation_id = ?`, thread.ID).Scan(&tcTool, &tcMsgID); err != nil {
		t.Fatal(err)
	}
	if tcTool != "search" || tcMsgID != "1" {
		t.Fatalf("thread tool call = %q on seq %q, want search on 1", tcTool, tcMsgID)
	}

	// The copied attachments: new ids, SAME rel_path (the shared files),
	// the location payload intact.
	var attCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM attachments a JOIN messages m ON m.id = a.message_id WHERE m.conversation_id = ?`, thread.ID).Scan(&attCount); err != nil {
		t.Fatal(err)
	}
	if attCount != 2 {
		t.Fatalf("thread attachments = %d, want 2", attCount)
	}
	var rel, payload string
	if err := s.db.QueryRow(`SELECT a.rel_path, a.payload FROM attachments a JOIN messages m ON m.id = a.message_id WHERE m.conversation_id = ? AND a.kind = 'image'`, thread.ID).Scan(&rel, &payload); err != nil {
		t.Fatal(err)
	}
	if rel != parent.ID+"/0-1.png" {
		t.Fatalf("thread image rel_path = %q, want the PARENT's (shared file)", rel)
	}
	if err := s.db.QueryRow(`SELECT a.payload FROM attachments a JOIN messages m ON m.id = a.message_id WHERE m.conversation_id = ? AND a.kind = 'location'`, thread.ID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if payload != `{"lat":1,"lon":2,"accuracy_m":0}` {
		t.Fatalf("thread location payload = %q", payload)
	}

	// The parent is untouched.
	if n, err := s.HasMessages(parent.ID); err != nil || !n {
		t.Fatalf("parent messages gone: %v", err)
	}
	pmsgs, err := s.ListMessages(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pmsgs) != 5 {
		t.Fatalf("parent rows = %d, want 5", len(pmsgs))
	}
}

// TestForkConversationRefusals — the fork's guard rails: a threaded
// parent (no nesting), a task-owned parent, a missing parent, a missing
// origin row, and a non-threadable origin (check-in / summary / card).
func TestForkConversationRefusals(t *testing.T) {
	s := openTestStore(t)
	parent, err := s.CreateConversation("p", "m1")
	if err != nil {
		t.Fatal(err)
	}
	mu, err := s.AppendMessage(parent.ID, "user", "hello", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(parent.ID, "checkin", "internal", "", "", nil); err != nil {
		t.Fatal(err)
	}
	msum, err := s.AppendMessage(parent.ID, "summary", "compacted", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	mv, err := s.AppendMessage(parent.ID, "vault_flow", `{"id":"v1"}`, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Missing parent.
	if _, _, err := s.ForkConversation("nope", mu.ID, "t", "p", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing parent = %v, want ErrNotFound", err)
	}
	// Missing origin row (an id from another conversation).
	other, _ := s.CreateConversation("o", "m1")
	om, _ := s.AppendMessage(other.ID, "user", "over there", "", "", nil)
	if _, _, err := s.ForkConversation(parent.ID, om.ID, "t", "p", "", ""); !errors.Is(err, ErrThreadOrigin) {
		t.Fatalf("foreign origin = %v, want ErrThreadOrigin", err)
	}
	// Non-threadable origins.
	if _, _, err := s.ForkConversation(parent.ID, msum.ID, "t", "p", "", ""); !errors.Is(err, ErrThreadOrigin) {
		t.Fatalf("summary origin = %v, want ErrThreadOrigin", err)
	}
	if _, _, err := s.ForkConversation(parent.ID, mv.ID, "t", "p", "", ""); !errors.Is(err, ErrThreadOrigin) {
		t.Fatalf("card origin = %v, want ErrThreadOrigin", err)
	}
	// A task-owned parent.
	taskConv, _ := s.CreateConversation("job run", "m1")
	if err := s.SetConversationOwnerTask(taskConv.ID, "task1"); err != nil {
		t.Fatal(err)
	}
	tm, _ := s.AppendMessage(taskConv.ID, "assistant", "run output", "", "", nil)
	if _, _, err := s.ForkConversation(taskConv.ID, tm.ID, "t", "p", "", ""); !errors.Is(err, ErrThreadTaskConversation) {
		t.Fatalf("task parent = %v, want ErrThreadTaskConversation", err)
	}
	// Nesting: fork the parent, then try to fork the THREAD.
	thread, _, err := s.ForkConversation(parent.ID, mu.ID, "t1", "p", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ForkConversation(thread.ID, mu.ID, "t2", "p", "", ""); !errors.Is(err, ErrThreadNesting) {
		t.Fatalf("nested fork = %v, want ErrThreadNesting", err)
	}
	// One thread per message: the parent row mu already carries t1 —
	// a second fork off the same origin is refused (the badge is the
	// single entry point). Forking a DIFFERENT row of the same parent
	// stays allowed.
	if _, _, err := s.ForkConversation(parent.ID, mu.ID, "t3", "p", "", ""); !errors.Is(err, ErrThreadExists) {
		t.Fatalf("second fork off one row = %v, want ErrThreadExists", err)
	}
	if _, err := s.AppendMessage(parent.ID, "assistant", "answer", "", "", nil); err != nil {
		t.Fatal(err)
	}
	ma, err := s.AppendMessage(parent.ID, "user", "next question", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Forking a DIFFERENT row of the same parent stays allowed.
	if _, _, err := s.ForkConversation(parent.ID, ma.ID, "t4", "p", "", ""); err != nil {
		t.Fatalf("fork off a different row = %v, want success", err)
	}
}

// TestForkConversationDeleteCascade — deleting the parent deletes its
// threads (rows + messages); deleting a thread leaves the parent and its
// files standing.
func TestForkConversationDeleteCascade(t *testing.T) {
	s := openTestStore(t)
	parent, err := s.CreateConversation("p", "m1")
	if err != nil {
		t.Fatal(err)
	}
	mu, err := s.AppendMessage(parent.ID, "user", "hello", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	thread, _, err := s.ForkConversation(parent.ID, mu.ID, "t", "p", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(thread.ID, "user", "reply", "", "", nil); err != nil {
		t.Fatal(err)
	}
	// Delete the PARENT: the thread's conversation + messages go with it.
	if err := s.DeleteConversation(parent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetConversation(thread.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("thread after parent delete = %v, want ErrNotFound", err)
	}
	if n, _ := s.HasMessages(thread.ID); n {
		t.Fatal("thread messages survived the parent delete")
	}
	// A fresh pair: deleting the THREAD alone leaves the parent intact.
	p2, _ := s.CreateConversation("p2", "m1")
	m2, _ := s.AppendMessage(p2.ID, "user", "hi", "", "", nil)
	t2, _, err := s.ForkConversation(p2.ID, m2.ID, "t2", "p", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteConversation(t2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetConversation(p2.ID); err != nil {
		t.Fatalf("parent survived the thread delete: %v", err)
	}
	pmsgs, _ := s.ListMessages(p2.ID)
	if len(pmsgs) != 1 {
		t.Fatalf("parent rows after thread delete = %d, want 1", len(pmsgs))
	}
}

// TestThreadsByOriginAndCounts — the badge data (per-origin-row thread
// id + reply count) and the parent's thread count (the summary's
// thread_count): a just-forked thread has 0 replies, the count advances
// with each displayable row after the origin (check-ins don't count),
// a second fork off the same row is refused (one thread per message),
// and a thread off a different row surfaces under its own origin.
func TestThreadsByOriginAndCounts(t *testing.T) {
	s := openTestStore(t)
	parent, err := s.CreateConversation("p", "m1")
	if err != nil {
		t.Fatal(err)
	}
	mu, _ := s.AppendMessage(parent.ID, "user", "question", "", "", nil)
	ma, _ := s.AppendMessage(parent.ID, "assistant", "answer", "", "", ptrStr("m1"))
	// The thread forks off the assistant row.
	t1, _, err := s.ForkConversation(parent.ID, ma.ID, "t1", "p", "", "")
	if err != nil {
		t.Fatal(err)
	}
	byOrigin, err := s.ThreadsByOrigin(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	infos, ok := byOrigin[ma.ID]
	if !ok || len(infos) != 1 || infos[0].ID != t1.ID || infos[0].Replies != 0 {
		t.Fatalf("byOrigin = %+v, want one fresh thread with 0 replies", byOrigin)
	}
	counts, err := s.ThreadCounts()
	if err != nil {
		t.Fatal(err)
	}
	if counts[parent.ID] != 1 {
		t.Fatalf("thread counts = %+v, want one", counts)
	}
	// Replies: a user row + a check-in (doesn't count) + an assistant row
	// = 2.
	if _, err := s.AppendMessage(t1.ID, "user", "more detail", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(t1.ID, "checkin", "internal", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(t1.ID, "assistant", "more answer", "", "", ptrStr("m1")); err != nil {
		t.Fatal(err)
	}
	byOrigin, err = s.ThreadsByOrigin(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	infos = byOrigin[ma.ID]
	if len(infos) != 1 || infos[0].Replies != 2 {
		t.Fatalf("byOrigin after replies = %+v, want 2 replies", byOrigin)
	}
	// One thread per message: a second fork off the SAME origin row is
	// refused — the badge is the single entry point to the thread (the
	// map's per-origin slice is kept for the query's shape; a row
	// surfaces at most one thread).
	if _, _, err := s.ForkConversation(parent.ID, ma.ID, "t2", "p", "", ""); !errors.Is(err, ErrThreadExists) {
		t.Fatalf("second fork off one row = %v, want ErrThreadExists", err)
	}
	byOrigin, err = s.ThreadsByOrigin(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	infos = byOrigin[ma.ID]
	if len(infos) != 1 || infos[0].ID != t1.ID || infos[0].Replies != 2 {
		t.Fatalf("byOrigin after refused fork = %+v, want the one thread with 2 replies", byOrigin)
	}
	// A thread whose origin was the USER row has no thread pointer data
	// on the assistant row (the badge is per origin row).
	t3, _, err := s.ForkConversation(parent.ID, mu.ID, "t3", "p", "", "")
	if err != nil {
		t.Fatal(err)
	}
	byOrigin, err = s.ThreadsByOrigin(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(byOrigin[mu.ID]) != 1 || byOrigin[mu.ID][0].ID != t3.ID {
		t.Fatalf("byOrigin user row = %+v, want the user-row thread", byOrigin)
	}
	counts, err = s.ThreadCounts()
	if err != nil {
		t.Fatal(err)
	}
	if counts[parent.ID] != 2 {
		t.Fatalf("thread counts = %+v, want two (t1 + t3 — t2 was refused)", counts)
	}
	// The parent's OWN rows are untouched by the forks.
	pmsgs, _ := s.ListMessages(parent.ID)
	if len(pmsgs) != 2 {
		t.Fatalf("parent rows = %d, want 2", len(pmsgs))
	}
}
