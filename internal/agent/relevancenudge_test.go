package agent

import (
	"context"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/qdrant"
	"github.com/utopiafallen/bevin/internal/store"
)

// mapEmbedder returns a per-input vector (cosine control for the nudge's
// memory leg — the stored memory embeddings are set directly, the query
// vector is what the embedder returns for the RAW query).
type mapEmbedder struct {
	mu   sync.Mutex
	vecs map[string][]float32
	fall []float32
}

func (e *mapEmbedder) Name() string { return "map" }
func (e *mapEmbedder) Chat(ctx context.Context, model string, req provider.ChatRequest) (*provider.Result, error) {
	return nil, nil
}
func (e *mapEmbedder) Stream(ctx context.Context, model string, req provider.ChatRequest, emit func(provider.Chunk) error) (*provider.Result, error) {
	return nil, nil
}
func (e *mapEmbedder) Models(ctx context.Context) ([]provider.ModelInfo, error) { return nil, nil }
func (e *mapEmbedder) Embed(_ context.Context, _ string, inputs []string) ([][]float32, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([][]float32, len(inputs))
	for i, in := range inputs {
		v, ok := e.vecs[in]
		if !ok {
			v = e.fall
		}
		out[i] = v
	}
	return out, nil
}

// unitVec builds a unit vector at angle theta on the xy-plane (cosine
// between two such vectors = the angle difference's cosine).
func unitVec(theta float64) []float32 {
	return []float32{float32(math.Cos(theta)), float32(math.Sin(theta)), 0}
}

// nudgeSetup wires a fresh agent with a vector index over the fake
// qdrant + the map embedder, and returns the store, the fake (to rig
// canned hits), and the running conversation's id.
func nudgeSetup(t *testing.T) (*Agent, *store.UserStore, *qdrantFileFake, *mapEmbedder, string) {
	a, _, _ := newTestAgent(t)
	t.Cleanup(a.Close)
	f := &qdrantFileFake{t: t, coll: "user_u1"} // the agent's real handle
	emb := &mapEmbedder{vecs: map[string][]float32{}, fall: []float32{1, 0, 0}}
	srv := f.Server()
	t.Cleanup(srv.Close)
	vi := newVectorIndex(emb, "emb", qdrant.New(srv.URL))
	a.mu.Lock()
	a.vec = vi
	a.mu.Unlock()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	conv, err := us.CreateConversation("running", "m1")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	return a, us, f, emb, conv.ID
}

// The gate: an empty store (no memories, no ingested docs, no indexed
// messages) skips the pre-search entirely — even when qdrant would
// return a high-scoring hit (the embed call itself never happens).
func TestNudgeGateEmptyStore(t *testing.T) {
	a, us, f, _, convID := nudgeSetup(t)
	f.canned = []qdrant.Hit{
		{ID: 1, Score: 0.99, Payload: map[string]any{"kind": "file", "workspace_id": "w", "path": "a.md", "content": "x"}},
	}
	hits := a.relevanceNudge(context.Background(), us, "u1", convID, "anything at all")
	if hits != nil {
		t.Fatalf("empty store nudged with %v, want nil (the gate)", hits)
	}
}

// The FILE leg: an ingested doc + a high-scoring chunk → one hit,
// identity = workspace title + path, key = file:<ws>:<path>:<chunk>.
func TestNudgeFileLeg(t *testing.T) {
	a, us, f, emb, convID := nudgeSetup(t)
	ws, err := us.CreateWorkspace("Deploy Docs", "the runbook", "")
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if err := us.UpsertWorkspaceFile(ws.ID, "runbook.md", "runbook.md", 100, "h", "agent", "doc", ""); err != nil {
		t.Fatalf("UpsertWorkspaceFile: %v", err)
	}
	rows, _ := us.ListWorkspaceFiles(ws.ID)
	if len(rows) != 1 {
		t.Fatalf("files = %d, want 1", len(rows))
	}
	if err := us.SetWorkspaceFileIngested(rows[0].ID, true); err != nil {
		t.Fatalf("SetWorkspaceFileIngested: %v", err)
	}
	emb.vecs["how do we deploy?"] = unitVec(0)
	f.canned = []qdrant.Hit{
		{ID: 11, Score: 0.9, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "runbook.md", "name": "runbook.md", "chunk": float64(0), "content": "the deployment procedure: ..."}},
	}
	hits := a.relevanceNudge(context.Background(), us, "u1", convID, "how do we deploy?")
	if len(hits) != 1 {
		t.Fatalf("file leg hits = %v, want 1", hits)
	}
	h := hits[0]
	if h.key != "file:"+ws.ID+":runbook.md:0" {
		t.Fatalf("key = %q, want file:<ws>:runbook.md:0", h.key)
	}
	if h.identity != `doc "Deploy Docs" / runbook.md` {
		t.Fatalf("identity = %q, want the workspace title + path", h.identity)
	}
	if h.score != 0.9 {
		t.Fatalf("score = %v, want 0.9", h.score)
	}
}

// A chunk with index > 0 renders "(chunk N)" (1-based) on the identity.
func TestNudgeFileLegChunkLabel(t *testing.T) {
	a, us, f, emb, convID := nudgeSetup(t)
	ws, _ := us.CreateWorkspace("Docs", "", "")
	_ = us.UpsertWorkspaceFile(ws.ID, "b.md", "b.md", 10, "h", "agent", "doc", "")
	rows, _ := us.ListWorkspaceFiles(ws.ID)
	_ = us.SetWorkspaceFileIngested(rows[0].ID, true)
	emb.vecs["q"] = unitVec(0)
	f.canned = []qdrant.Hit{
		{ID: 22, Score: 0.8, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "b.md", "name": "b.md", "chunk": float64(2), "content": "deep chunk"}},
	}
	hits := a.relevanceNudge(context.Background(), us, "u1", convID, "q")
	if len(hits) != 1 || !strings.HasSuffix(hits[0].identity, "(chunk 3)") {
		t.Fatalf("chunk label = %v, want the (chunk 3) suffix", hits)
	}
}

// The MEMORY leg: recall cosine over the active set — a memory at 0.9
// cosine qualifies, one at 0.3 does not (the per-leg threshold).
func TestNudgeMemoryLegThreshold(t *testing.T) {
	a, us, _, emb, convID := nudgeSetup(t)
	emb.vecs["the deploy question"] = unitVec(0)                                                                  // the query vector
	if _, err := us.CreateMemory("ops", "how to deploy the service", nil, 1, "test", unitVec(0.45)); err != nil { // cos = cos(0.45) ≈ 0.9
		t.Fatalf("CreateMemory: %v", err)
	}
	if _, err := us.CreateMemory("kitchen", "how to bake bread", nil, 1, "test", unitVec(1.2)); err != nil { // cos = cos(1.2) ≈ 0.36
		t.Fatalf("CreateMemory: %v", err)
	}
	hits := a.relevanceNudge(context.Background(), us, "u1", convID, "the deploy question")
	if len(hits) != 1 {
		t.Fatalf("memory leg hits = %v, want exactly the 0.9-cosine memory", hits)
	}
	if !strings.HasPrefix(hits[0].key, "mem:") || !strings.Contains(hits[0].identity, "(ops)") {
		// The identity is the facet; the text carries the statement.
		t.Fatalf("hit = %+v, want the deploy memory", hits[0])
	}
	if hits[0].text != "how to deploy the service" {
		t.Fatalf("text = %q, want the statement (the snippet source)", hits[0].text)
	}
}

// THE SKILLS leg: a user's global skill at high cosine is a hit (key
// skill:<name>, identity skill "<name>", action skill_load it); a
// low-cosine skill is not. A store with ONLY skills still opens the
// data-presence gate (no memories, no docs, no indexed messages) — this
// test has none of those, so a hit here proves the gate counts skills.
// Harness skills can never appear (they are not in the user store at all).
func TestNudgeSkillsLeg(t *testing.T) {
	a, us, _, emb, convID := nudgeSetup(t)
	emb.vecs["deploy my sycl build"] = unitVec(0) // the query vector
	mk := func(name, desc, body string) {
		if _, err := us.CreateSkill(name, desc, body, nil); err != nil {
			t.Fatalf("CreateSkill: %v", err)
		}
	}
	mk("deploy-sycl", "how to deploy the sycl build to the b70 box", "rsync the tree, rebuild, restart the server.")
	mk("baking", "how to bake bread", "mix, proof, bake at 230c.")
	// The leg scores name+description (the trigger surface — the same
	// string the leg builds; the map embedder keys on exact input).
	emb.vecs[strings.TrimSpace("deploy-sycl\nhow to deploy the sycl build to the b70 box")] = unitVec(0.45) // cos ≈ 0.9
	emb.vecs[strings.TrimSpace("baking\nhow to bake bread")] = unitVec(1.2)                                 // cos ≈ 0.36
	hits := a.relevanceNudge(context.Background(), us, "u1", convID, "deploy my sycl build")
	if len(hits) != 1 {
		t.Fatalf("skills leg hits = %v, want exactly the deploy skill", hits)
	}
	h := hits[0]
	if h.key != "skill:deploy-sycl" {
		t.Fatalf("key = %q, want skill:deploy-sycl", h.key)
	}
	if h.identity != `skill "deploy-sycl"` {
		t.Fatalf("identity = %q, want skill \"deploy-sycl\"", h.identity)
	}
	if h.action != "skill_load it" {
		t.Fatalf("action = %q, want 'skill_load it'", h.action)
	}
	if !strings.Contains(h.text, "rsync the tree") {
		t.Fatalf("text = %q, want the skill's content (the snippet source)", h.text)
	}
}

// THE WORKSPACE SKILLS leg: the nudge may only point at skills THIS
// conversation can load (skill_load resolves ws:<id>:<name> only when the
// conversation points at that workspace) — a skill in the conversation's
// loaded workspace is a hit (key skill:ws:<id>:<name>, identity carries
// the workspace title); a skill in a NOT-loaded workspace must NOT
// appear (a nudge pointing at an unloadable skill would be a lie).
func TestNudgeWorkspaceSkillsLeg(t *testing.T) {
	a, us, _, emb, convID := nudgeSetup(t)
	emb.vecs["deploy my sycl build"] = unitVec(0) // the query vector
	ws, err := us.CreateWorkspace("B70 Rig", "the gpu box", "")
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	other, err := us.CreateWorkspace("Baking Station", "the kitchen", "")
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if err := us.SetConversationWorkspace(convID, ws.ID); err != nil {
		t.Fatalf("SetConversationWorkspace: %v", err)
	}
	mkWsSkill := func(wsid, name, desc, body string) {
		if err := writeWsSkill(a.wsSkillsDir("u1", wsid), wsSkillFile{Name: name, Description: desc, Content: body}); err != nil {
			t.Fatalf("writeWsSkill: %v", err)
		}
	}
	mkWsSkill(ws.ID, "gpu-deploy", "how to deploy builds to the b70 rig", "ssh in, rebuild, restart the server.")
	mkWsSkill(other.ID, "bread", "how to bake bread", "mix, proof, bake.")
	// name+description scoring text.
	emb.vecs[strings.TrimSpace("gpu-deploy\nhow to deploy builds to the b70 rig")] = unitVec(0.45) // cos ≈ 0.9
	emb.vecs[strings.TrimSpace("bread\nhow to bake bread")] = unitVec(1.2)                         // cos ≈ 0.36
	hits := a.relevanceNudge(context.Background(), us, "u1", convID, "deploy my sycl build")
	if len(hits) != 1 {
		t.Fatalf("workspace skills leg hits = %v, want exactly the loaded workspace's gpu skill", hits)
	}
	h := hits[0]
	wantKey := "skill:ws:" + ws.ID + ":gpu-deploy"
	if h.key != wantKey {
		t.Fatalf("key = %q, want %q", h.key, wantKey)
	}
	if h.identity != `skill "gpu-deploy" (workspace "B70 Rig")` {
		t.Fatalf("identity = %q, want the workspace-titled identity", h.identity)
	}
	if h.action != "skill_load it" {
		t.Fatalf("action = %q, want 'skill_load it'", h.action)
	}
}

// renderNudge: a hit with an action renders it after the score (a skill
// hit's next step is skill_load, not the header's re-search).
func TestRenderNudgeAction(t *testing.T) {
	hits := []nudgeHit{{
		key:      "skill:deploy-sycl",
		identity: `skill "deploy-sycl"`,
		text:     "how to deploy...",
		score:    0.9,
		action:   "skill_load it",
	}}
	out := renderNudge("deploy my sycl build", hits)
	if !strings.Contains(out, `skill "deploy-sycl"`) {
		t.Fatalf("render missing the skill identity: %q", out)
	}
	if !strings.Contains(out, "skill_load it") {
		t.Fatalf("render missing the per-hit action: %q", out)
	}
}

// The CONVERSATION leg: the running conversation's own points are
// excluded (mustNot) — a sibling conversation's high-scoring turn
// qualifies.
func TestNudgeConversationLegExcludesSelf(t *testing.T) {
	a, us, f, emb, convID := nudgeSetup(t)
	sib, err := us.CreateConversation("sibling", "m1")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	// Gate: one active memory (any embedding) opens it — orthogonal to
	// the query vector so the memory leg adds nothing of its own.
	emb.vecs["query"] = unitVec(0)
	if _, err := us.CreateMemory("ops", "seed", nil, 1, "test", unitVec(math.Pi/2)); err != nil {
		t.Fatalf("CreateMemory: %v", err)
	}
	f.canned = []qdrant.Hit{
		{ID: 1, Score: 0.95, Payload: map[string]any{"conversation_id": convID, "seq": float64(4), "role": "user", "content": "my own earlier turn", "created_at": "t"}},
		{ID: 2, Score: 0.9, Payload: map[string]any{"conversation_id": sib.ID, "seq": float64(9), "role": "assistant", "content": "the sibling's answer", "created_at": "t"}},
	}
	hits := a.relevanceNudge(context.Background(), us, "u1", convID, "query")
	if len(hits) != 1 {
		t.Fatalf("hits = %v, want only the sibling's (self excluded by mustNot)", hits)
	}
	if hits[0].key != "msg:"+sib.ID+":9" {
		t.Fatalf("key = %q, want msg:<sibling>:9", hits[0].key)
	}
	if hits[0].identity != `conversation "sibling" (assistant)` {
		t.Fatalf("identity = %q, want the sibling's title + role", hits[0].identity)
	}
}

// renderNudge: the query that was run (so the agent can judge it and
// re-search differently) + each hit's identity + snippet + score.
func TestRenderNudgeShape(t *testing.T) {
	query := strings.Repeat("long query ", 30) // > nudgeQueryMax
	hits := []nudgeHit{{
		key: "file:w:a.md:0", identity: `doc "W" / a.md`,
		text:  strings.Repeat("snippet ", 40), // > nudgeSnippetMax
		score: 0.82,
	}}
	out := renderNudge(query, hits)
	if !strings.HasPrefix(out, "RELEVANCE HINT:") {
		t.Fatalf("render = %q…, want the RELEVANCE HINT header", out[:30])
	}
	if !strings.Contains(out, `pre-searched your data with the query "`) {
		t.Fatalf("render missing the run-query clause: %q", out)
	}
	// The query is truncated (the full 300-char query must not ride the
	// hint line).
	if len(out) > 1000 {
		t.Fatalf("render = %d chars, want bounded (query + snippet capped)", len(out))
	}
	if !strings.Contains(out, `[doc "W" / a.md]`) {
		t.Fatalf("render missing the hit identity: %q", out)
	}
	if !strings.Contains(out, "82%") {
		t.Fatalf("render missing the score: %q", out)
	}
}

// The DELTA: announceTurnStart nudges once for a hit set; the same hits
// on the next turn do not re-append a checkin row (nudgeSeen snapshot).
func TestNudgeDeltaTurnStart(t *testing.T) {
	a, us, f, emb, convID := nudgeSetup(t)
	ws, _ := us.CreateWorkspace("Deploy Docs", "", "")
	_ = us.UpsertWorkspaceFile(ws.ID, "a.md", "a.md", 10, "h", "agent", "doc", "")
	rows, _ := us.ListWorkspaceFiles(ws.ID)
	_ = us.SetWorkspaceFileIngested(rows[0].ID, true)
	emb.vecs["deployment query"] = unitVec(0)
	f.canned = []qdrant.Hit{
		{ID: 33, Score: 0.9, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "a.md", "name": "a.md", "chunk": float64(0), "content": "the answer"}},
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	ctx := context.Background()
	countHints := func() int {
		msgs, err := us.ListMessages(convID)
		if err != nil {
			t.Fatalf("ListMessages: %v", err)
		}
		n := 0
		for _, m := range msgs {
			if m.Role == roleCheckin && strings.Contains(m.Content, "RELEVANCE HINT") {
				n++
			}
		}
		return n
	}
	// Turn 1: the fresh hit set → ONE checkin with the hint.
	if err := a.announceTurnStart(ctx, us, "u1", convID, "deployment query", conv); err != nil {
		t.Fatalf("announceTurnStart 1: %v", err)
	}
	if n := countHints(); n != 1 {
		t.Fatalf("after turn 1: %d hint checkins, want 1", n)
	}
	// Turn 2: the same hit set → nothing new (the delta snapshot).
	if err := a.announceTurnStart(ctx, us, "u1", convID, "deployment query", conv); err != nil {
		t.Fatalf("announceTurnStart 2: %v", err)
	}
	if n := countHints(); n != 1 {
		t.Fatalf("after turn 2: %d hint checkins, want still 1 (delta-only)", n)
	}
	// Turn 3: a NEW hit (a different doc) → the fresh one is announced.
	f.canned = append(f.canned, qdrant.Hit{
		ID: 44, Score: 0.88,
		Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "b.md", "name": "b.md", "chunk": float64(0), "content": "the newer answer"},
	})
	if err := a.announceTurnStart(ctx, us, "u1", convID, "deployment query", conv); err != nil {
		t.Fatalf("announceTurnStart 3: %v", err)
	}
	if n := countHints(); n != 2 {
		t.Fatalf("after turn 3: %d hint checkins, want 2 (the new hit is fresh)", n)
	}
}
