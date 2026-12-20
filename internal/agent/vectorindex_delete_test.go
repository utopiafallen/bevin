package agent

// vectorindex_delete_test.go — the conversation-delete contract the user
// hit: deleting a chat must make its history unsearchable. The Qdrant
// points (point id = the message id) are swept with the SQLite rows —
// parent AND its forked threads — and a search afterwards finds nothing
// of the deleted conversation. The fake is stateful for has_id deletes
// (see qdrantFileFake), so the assertion is the one the user makes: run
// a search, the deleted conversation is not there.

import (
	"context"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/qdrant"
	"github.com/utopiafallen/bevin/internal/store"
)

func TestDeleteConversationSweepsVectors(t *testing.T) {
	f := &qdrantFileFake{t: t, coll: "user_alice"}
	srv := f.Server()
	t.Cleanup(srv.Close)

	a, _, dir := newTestAgent(t)
	defer a.Close()
	a.mu.Lock()
	a.vec = &vectorIndex{emb: &recordingEmbedder{}, embModel: "emb", qd: qdrant.New(srv.URL), collDim: map[string]int{}}
	a.mu.Unlock()

	ctx := context.Background()
	us, err := a.userStore("alice")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	conv, err := us.CreateConversation("Payment rollout", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	m1, err := us.AppendMessage(conv.ID, roleUser, "What was the deployment procedure for the payment service?", "", "", nil)
	if err != nil {
		t.Fatalf("AppendMessage(user): %v", err)
	}
	m2, err := us.AppendMessage(conv.ID, roleAssistant, "The payment service deploys via the canary pipeline: staging, contract tests, then a 5% canary.", "", "", nil)
	if err != nil {
		t.Fatalf("AppendMessage(assistant): %v", err)
	}
	// A THREAD forked from the conversation: the cascade deletes it with
	// its parent, so its vectors must go too.
	thread, _, err := us.ForkConversation(conv.ID, m1.ID, "Payment rollout (thread)", "", "", "")
	if err != nil {
		t.Fatalf("ForkConversation: %v", err)
	}
	m3, err := us.AppendMessage(thread.ID, roleUser, "And the rollback plan for the payment canary?", "", "", nil)
	if err != nil {
		t.Fatalf("AppendMessage(thread): %v", err)
	}
	// Index through the agent's real path (the retry-on-sidecar-down
	// wrapper — the embedder + fake are both up, so it lands on the
	// first try).
	for _, m := range []*store.Message{m1, m2, m3} {
		a.indexMessage(ctx, "alice", m, "Payment rollout")
	}
	// All three messages are indexed (one point each — the recording
	// embedder gives every input a vector).
	f.mu.Lock()
	n := len(f.points)
	f.mu.Unlock()
	if n != 3 {
		t.Fatalf("live points = %d, want 3 (parent x2 + thread x1)", n)
	}
	// A search BEFORE the delete finds the conversation (the points are
	// live and queryable).
	if hits, _, err := a.SearchConversations(ctx, "alice", "deployment procedure payment service", 10); err != nil {
		t.Fatalf("SearchConversations (pre-delete): %v", err)
	} else if len(hits) != 3 {
		t.Fatalf("pre-delete search hits = %d, want 3", len(hits))
	}

	if err := a.DeleteConversation(ctx, "alice", conv.ID); err != nil {
		t.Fatalf("DeleteConversation: %v", err)
	}

	// THE contract: a search afterwards finds nothing of the deleted
	// conversation — parent or thread.
	if hits, _, err := a.SearchConversations(ctx, "alice", "deployment procedure payment service", 10); err != nil {
		t.Fatalf("SearchConversations (post-delete): %v", err)
	} else if len(hits) != 0 {
		t.Fatalf("post-delete search found %d hit(s) for the deleted conversation — its vectors were not swept", len(hits))
	}
	f.mu.Lock()
	deleted := append([]int64(nil), f.deletedIDs...)
	f.mu.Unlock()
	want := map[int64]bool{m1.ID: true, m2.ID: true, m3.ID: true}
	if len(deleted) != 3 {
		t.Fatalf("swept point ids = %v, want the 3 message ids %v", deleted, want)
	}
	for _, id := range deleted {
		if !want[id] {
			t.Errorf("swept unexpected point id %d (want only %v)", id, want)
		}
	}
	// The store side went too (the parent, the thread, the rows):
	if _, err := us.GetConversation(conv.ID); err == nil {
		t.Fatal("the parent conversation is still in the store")
	}
	if _, err := us.GetConversation(thread.ID); err == nil {
		t.Fatal("the forked thread is still in the store")
	}
	_ = dir
}

// TestSearchSweepsOrphanVectors — the residue case the user hit: a chat
// deleted by a build WITHOUT the delete-time sweep (or a crash in the
// commit→sweep window) leaves its points behind. Search must never
// surface them — and it self-heals: the orphaned conversation's points
// are swept when they surface, so the collection converges with use.
func TestSearchSweepsOrphanVectors(t *testing.T) {
	f := &qdrantFileFake{t: t, coll: "user_alice"}
	srv := f.Server()
	t.Cleanup(srv.Close)

	a, _, dir := newTestAgent(t)
	defer a.Close()
	a.mu.Lock()
	a.vec = &vectorIndex{emb: &recordingEmbedder{}, embModel: "emb", qd: qdrant.New(srv.URL), collDim: map[string]int{}}
	a.mu.Unlock()

	ctx := context.Background()
	us, err := a.userStore("alice")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	// Two conversations: the OLD one (orphaned) and a CURRENT one (must
	// survive the sweep — the payload match is per-conversation).
	oldConv, err := us.CreateConversation("Old chat", "")
	if err != nil {
		t.Fatalf("CreateConversation(old): %v", err)
	}
	curConv, err := us.CreateConversation("Current chat", "")
	if err != nil {
		t.Fatalf("CreateConversation(current): %v", err)
	}
	mOld, err := us.AppendMessage(oldConv.ID, roleAssistant, "The payment service deploys via the canary pipeline.", "", "", nil)
	if err != nil {
		t.Fatalf("AppendMessage(old): %v", err)
	}
	mCur, err := us.AppendMessage(curConv.ID, roleAssistant, "The canary pipeline runs the contract tests first.", "", "", nil)
	if err != nil {
		t.Fatalf("AppendMessage(current): %v", err)
	}
	a.indexMessage(ctx, "alice", mOld, "Old chat")
	a.indexMessage(ctx, "alice", mCur, "Current chat")
	f.mu.Lock()
	n := len(f.points)
	f.mu.Unlock()
	if n != 2 {
		t.Fatalf("live points = %d, want 2", n)
	}

	// The old conversation is deleted by a build WITHOUT the vector
	// sweep: the store rows go, the points stay (the residue).
	if err := us.DeleteConversation(oldConv.ID); err != nil {
		t.Fatalf("store-only delete: %v", err)
	}
	f.mu.Lock()
	n = len(f.points)
	f.mu.Unlock()
	if n != 2 {
		t.Fatalf("points after store-only delete = %d, want 2 (the residue the old build left)", n)
	}

	// A search SURFACES the orphan — and discards it.
	hits, _, err := a.SearchConversations(ctx, "alice", "canary pipeline", 10)
	if err != nil {
		t.Fatalf("SearchConversations: %v", err)
	}
	for _, h := range hits {
		if h.ConversationID == oldConv.ID {
			t.Fatalf("search surfaced the deleted conversation %s (the orphan was not discarded)", oldConv.ID)
		}
	}
	if len(hits) != 1 || hits[0].ConversationID != curConv.ID {
		t.Fatalf("hits = %+v, want exactly the current conversation's hit", hits)
	}
	// And the residue is SWEEPED: the collection converged (one point
	// left — the current conversation's, untouched by the sweep).
	f.mu.Lock()
	n = len(f.points)
	ids := append([]int64(nil), f.deletedIDs...)
	f.mu.Unlock()
	if n != 1 {
		t.Fatalf("live points after the search sweep = %d, want 1 (the orphaned conversation's points were not removed)", n)
	}
	foundOld, foundCur := false, false
	for _, id := range ids {
		if id == mOld.ID {
			foundOld = true
		}
		if id == mCur.ID {
			foundCur = true
		}
	}
	if !foundOld {
		t.Errorf("the orphan's point id %d was not swept (deleted: %v)", mOld.ID, ids)
	}
	if foundCur {
		t.Errorf("the sweep removed the CURRENT conversation's point %d — the payload match must be per-conversation", mCur.ID)
	}
	// A second search is clean with nothing left to sweep.
	if hits, _, err := a.SearchConversations(ctx, "alice", "canary pipeline", 10); err != nil {
		t.Fatalf("SearchConversations (second): %v", err)
	} else if len(hits) != 1 || hits[0].ConversationID != curConv.ID {
		t.Fatalf("second search hits = %+v, want the current conversation only", hits)
	}
	_ = dir
}

// THE LEGACY TASK-OPENING SWEEP (the roleTask convergence): a legacy
// boilerplate opening (a user row, indexed before the role existed) loses
// its vector point; the ordinary user + assistant rows keep theirs; a
// MODERN task opening (roleTask) was never indexed (IndexMessage's role
// gate) and is untouched. After the sweep, a search finds no boilerplate.
func TestSweepLegacyTaskOpenings(t *testing.T) {
	f := &qdrantFileFake{t: t, coll: "user_alice"}
	srv := f.Server()
	t.Cleanup(srv.Close)

	a, _, _ := newTestAgent(t)
	t.Cleanup(a.Close)
	a.mu.Lock()
	a.vec = &vectorIndex{emb: &recordingEmbedder{}, embModel: "emb", qd: qdrant.New(srv.URL), collDim: map[string]int{}}
	a.mu.Unlock()

	ctx := context.Background()
	us, err := a.userStore("alice")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	conv, err := us.CreateConversation("task: skill curation", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	const boilerplate = "You are working a background task to completion.\n\nTask: skill curation\nReview the day's conversations.\n\nWork it with your normal tools."
	legacy, err := us.AppendMessage(conv.ID, roleUser, boilerplate, "", "", nil)
	if err != nil {
		t.Fatalf("AppendMessage(legacy): %v", err)
	}
	normal, err := us.AppendMessage(conv.ID, roleUser, "how do I deploy the payment service today", "", "", nil)
	if err != nil {
		t.Fatalf("AppendMessage(normal): %v", err)
	}
	reply, err := us.AppendMessage(conv.ID, roleAssistant, "the canary pipeline: staging, contract tests, then a 5% canary", "", "", nil)
	if err != nil {
		t.Fatalf("AppendMessage(reply): %v", err)
	}
	// A modern task opening: never a point (the role gate).
	if _, err := us.AppendMessage(conv.ID, roleTask, boilerplate, "", "", nil); err != nil {
		t.Fatalf("AppendMessage(roleTask): %v", err)
	}
	for _, m := range []*store.Message{legacy, normal, reply} {
		a.indexMessage(ctx, "alice", m, "task: skill curation")
	}
	f.mu.Lock()
	n := len(f.points)
	f.mu.Unlock()
	if n != 3 {
		t.Fatalf("live points before the sweep = %d, want 3 (the roleTask row was never indexed)", n)
	}
	a.sweepLegacyTaskOpeningPoints()
	f.mu.Lock()
	n = len(f.points)
	f.mu.Unlock()
	if n != 2 {
		t.Fatalf("live points after the sweep = %d, want 2 (the legacy boilerplate point went; the normal + reply points stay)", n)
	}
	// The search contract: the boilerplate text is gone, the reply stays.
	vi := a.vectorIndex()
	hits, err := vi.Search(ctx, "alice", "the payment service deployment procedure", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	var sawBoilerplate, sawReply bool
	for _, h := range hits {
		if strings.Contains(h.Content, "background task to completion") {
			sawBoilerplate = true
		}
		if strings.Contains(h.Content, "canary pipeline") {
			sawReply = true
		}
	}
	if sawBoilerplate {
		t.Fatalf("the legacy boilerplate point survived the sweep: %+v", hits)
	}
	if !sawReply {
		t.Fatalf("the reply point was swept (only the legacy boilerplate may go): %+v", hits)
	}
}
