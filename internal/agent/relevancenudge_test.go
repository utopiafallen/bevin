package agent

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/profile"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/qdrant"
	"github.com/utopiafallen/bevin/internal/skills"
	"github.com/utopiafallen/bevin/internal/store"
	"github.com/utopiafallen/bevin/internal/vault"
)

// mapEmbedder returns a per-input vector (cosine control for the nudge's
// memory leg — the stored memory embeddings are set directly, the query
// vector is what the embedder returns for the RAW query). Un-keyed input
// returns fall — ORTHOGONAL to the xy-plane test vectors, so un-keyed
// text scores cosine 0 (a [1,0,0] fall would score 1.0 against a
// unitVec(0) query — a trap the harness leg would have triggered for
// every un-keyed skill text).
type mapEmbedder struct {
	mu         sync.Mutex
	vecs       map[string][]float32
	fall       []float32
	embedCalls int // per-input embeds (the gate tests pin it at 0 — the per-turn cost the gate exists to skip)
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
	e.embedCalls += len(inputs)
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

// embedCount reports the per-input embeds so far (the gate tests pin it
// at zero — the harness set must not unlock the per-turn embed for an
// empty store).
func (e *mapEmbedder) embedCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.embedCalls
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
	emb := &mapEmbedder{vecs: map[string][]float32{}, fall: []float32{0, 0, 1}}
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
	a, us, f, emb, convID := nudgeSetup(t)
	f.canned = []qdrant.Hit{
		{ID: 1, Score: 0.99, Payload: map[string]any{"kind": "file", "workspace_id": "w", "path": "a.md", "content": "x"}},
	}
	// 8 words — clears the message-length gate (the point here is the
	// data-presence gate, not the word gate).
	hits, sk := a.relevanceNudge(context.Background(), us, "u1", convID, "anything at all really at all here today", nudgeThresholdUser)
	if hits != nil || sk != nil {
		t.Fatalf("empty store nudged with %v/%v, want nil (the gate)", hits, sk)
	}
	// The harness set is PRESENT (the build ships skills) but must NOT
	// open the gate — the per-turn embed never happens for an empty
	// store (the cost intent the harness leg's scoping preserves).
	if n := emb.embedCount(); n != 0 {
		t.Fatalf("empty store ran %d embeds, want 0 (the harness set must not unlock the per-turn embed)", n)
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
	emb.vecs["how do we deploy the service today now"] = unitVec(0)
	f.canned = []qdrant.Hit{
		{ID: 11, Score: 0.9, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "runbook.md", "name": "runbook.md", "chunk": float64(0), "content": "the deployment procedure: ..."}},
	}
	hits, _ := a.relevanceNudge(context.Background(), us, "u1", convID, "how do we deploy the service today now", nudgeThresholdUser)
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
	emb.vecs["the chunked document question we asked here today"] = unitVec(0)
	f.canned = []qdrant.Hit{
		{ID: 22, Score: 0.8, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "b.md", "name": "b.md", "chunk": float64(2), "content": "deep chunk"}},
	}
	hits, _ := a.relevanceNudge(context.Background(), us, "u1", convID, "the chunked document question we asked here today", nudgeThresholdUser)
	if len(hits) != 1 || !strings.HasSuffix(hits[0].identity, "(chunk 3)") {
		t.Fatalf("chunk label = %v, want the (chunk 3) suffix", hits)
	}
}

// The MEMORY leg: recall cosine over the active set — a memory at 0.9
// cosine qualifies, one at 0.3 does not (the per-leg threshold).
func TestNudgeMemoryLegThreshold(t *testing.T) {
	a, us, _, emb, convID := nudgeSetup(t)
	emb.vecs["the deploy question about the service ops team"] = unitVec(0)                                       // the query vector
	if _, err := us.CreateMemory("ops", "how to deploy the service", nil, 1, "test", unitVec(0.45)); err != nil { // cos = cos(0.45) ≈ 0.9
		t.Fatalf("CreateMemory: %v", err)
	}
	if _, err := us.CreateMemory("kitchen", "how to bake bread", nil, 1, "test", unitVec(1.2)); err != nil { // cos = cos(1.2) ≈ 0.36
		t.Fatalf("CreateMemory: %v", err)
	}
	hits, _ := a.relevanceNudge(context.Background(), us, "u1", convID, "the deploy question about the service ops team", nudgeThresholdUser)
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

// The MEMORY leg runs the SHARED hybrid ranker (rankMemoriesScored —
// the search tool's own memory leg, recall's blend), not a private
// cosine loop: the nudge's FLOOR still gates the COSINE part (its
// threshold predates the blend — apples-to-apples, unchanged), but the
// ORDER is the full blend — confidence, recency and the lexical hit
// participate. A higher-cosine, low-confidence, non-lexical memory must
// rank BELOW a lower-cosine, high-confidence, fresh, lexical-hit one
// (the inline-cosine order would list it first).
func TestNudgeMemoryLegHybridOrdering(t *testing.T) {
	a, us, _, emb, convID := nudgeSetup(t)
	query := "the deploy question about the service ops team" // 8 words — over the word gate
	emb.vecs[query] = unitVec(0)
	// memA: cosine 0.85 (above the floor), confidence 0.2, no lexical
	// hit ("question", "about", "service", "ops", "team" absent) →
	// blend ≈ 0.55·0.85 + 0.20·0.2 + 0.15·1 ≈ 0.66.
	if _, err := us.CreateMemory("ops", "how the deploy pipeline stages to staging", nil, 0.2, "test", unitVec(math.Acos(0.85))); err != nil {
		t.Fatalf("CreateMemory A: %v", err)
	}
	// memB: cosine 0.78 (ALSO above the floor — lower than A's),
	// confidence 1.0, fresh, and every query token in the statement (a
	// lexical hit) → blend ≈ 0.55·0.78 + 0.20·1 + 0.15·1 + 0.10 ≈ 0.88.
	if _, err := us.CreateMemory("ops", query, nil, 1, "test", unitVec(math.Acos(0.78))); err != nil {
		t.Fatalf("CreateMemory B: %v", err)
	}
	hits, _ := a.relevanceNudge(context.Background(), us, "u1", convID, query, nudgeThresholdUser)
	var memHits []nudgeHit
	for _, h := range hits {
		if strings.HasPrefix(h.key, "mem:") {
			memHits = append(memHits, h)
		}
	}
	if len(memHits) != 2 {
		t.Fatalf("memory hits = %v, want both (both clear the cosine floor)", memHits)
	}
	if !strings.Contains(memHits[0].text, query) {
		t.Fatalf("first memory hit = %+v, want the blend winner (the fresh high-confidence lexical hit) — inline cosine order would list the 0.85-cosine low-confidence memory first", memHits[0])
	}
}

// The nudge's floor gates the COSINE part, not the blend: a memory
// below the cosine floor must not surface as an unsolicited hint even
// when its blend (confidence + recency + lexical) clears the floor —
// the threshold is calibrated on apples-to-apples cosine (raw query vs
// raw memory), and re-gating the blend would silently loosen the gate.
func TestNudgeMemoryLegGateIsCosine(t *testing.T) {
	a, us, _, emb, convID := nudgeSetup(t)
	query := "the deploy question about the service ops team"
	emb.vecs[query] = unitVec(0)
	// cos 0.60 (below the 0.75 floor), confidence 1.0, fresh, every
	// query token in the statement → blend ≈ 0.55·0.6 + 0.2 + 0.15 +
	// 0.1 ≈ 0.78 — above the floor, but the gate is the cosine part.
	if _, err := us.CreateMemory("ops", query, nil, 1, "test", unitVec(math.Acos(0.60))); err != nil {
		t.Fatalf("CreateMemory: %v", err)
	}
	hist, sk := a.relevanceNudge(context.Background(), us, "u1", convID, query, nudgeThresholdUser)
	for _, h := range append(hist, sk...) {
		if strings.HasPrefix(h.key, "mem:") {
			t.Fatalf("below-floor memory surfaced: %+v (the gate is the cosine part, not the blend)", h)
		}
	}
}

// THE SKILLS leg: a user's global skill at high cosine is a hit (key
// skill:<name>, identity skill "<name>", action skill_load it); a
// low-cosine skill is not. A store with ONLY skills still opens the
// data-presence gate (no memories, no docs, no indexed messages) — this
// test has none of those, so a hit here proves the gate counts skills.
// The harness set is scored on the leg too, but its un-keyed texts score
// 0 (the orthogonal fall) — and a harness hit would additionally need to
// out-score the top user hit (the scope the next tests pin).
func TestNudgeSkillsLeg(t *testing.T) {
	a, us, _, emb, convID := nudgeSetup(t)
	emb.vecs["deploy my sycl build to the b70 box"] = unitVec(0) // the query vector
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
	_, hits := a.relevanceNudge(context.Background(), us, "u1", convID, "deploy my sycl build to the b70 box", nudgeThresholdUser)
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
	emb.vecs["deploy my sycl build to the b70 box"] = unitVec(0) // the query vector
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
	_, hits := a.relevanceNudge(context.Background(), us, "u1", convID, "deploy my sycl build to the b70 box", nudgeThresholdUser)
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

// A skill this conversation has ALREADY loaded is excluded from the
// RELEVANT SKILLS section — a loaded skill is not a load instruction.
// The exclusion is BEFORE the cap: the loaded skill sits at the top of
// the scores and three loadable skills clear the floor, so a render-time
// filter (cap first, drop after) would surface only the first loadable
// — the test pins the two loadable that actually fit the section.
func TestNudgeSkillsLegExcludesLoaded(t *testing.T) {
	a, us, _, emb, convID := nudgeSetup(t)
	emb.vecs["deploy my sycl build to the b70 box"] = unitVec(0) // the query vector
	mk := func(name, desc, body string) {
		if _, err := us.CreateSkill(name, desc, body, nil); err != nil {
			t.Fatalf("CreateSkill: %v", err)
		}
	}
	mk("deploy-sycl", "how to deploy the sycl build to the b70 box", "rsync the tree, rebuild, restart the server.")
	mk("baking", "how to bake bread", "mix, proof, bake at 230c.")
	mk("cleaning", "how to clean the rig", "wipe the fans, re-apply the paste.")
	mk("tuning", "how to tune the build", "profile, lower the parallelism, retest.")
	// name+description scoring text.
	emb.vecs[strings.TrimSpace("deploy-sycl\nhow to deploy the sycl build to the b70 box")] = unitVec(0.3) // cos ≈ 0.955 (the loaded one, on top)
	emb.vecs[strings.TrimSpace("baking\nhow to bake bread")] = unitVec(0.65)                               // cos ≈ 0.796
	emb.vecs[strings.TrimSpace("cleaning\nhow to clean the rig")] = unitVec(0.70)                          // cos ≈ 0.765
	emb.vecs[strings.TrimSpace("tuning\nhow to tune the build")] = unitVec(0.75)                           // cos ≈ 0.732 (below the floor)
	if err := us.SetConversationSkillSet(convID, []string{"global:deploy-sycl"}); err != nil {
		t.Fatalf("SetConversationSkillSet: %v", err)
	}
	_, hits := a.relevanceNudge(context.Background(), us, "u1", convID, "deploy my sycl build to the b70 box", nudgeThresholdUser)
	if len(hits) != 2 {
		t.Fatalf("skill hits = %v, want the two loadable skills above the floor", hits)
	}
	if hits[0].key != "skill:baking" || hits[1].key != "skill:cleaning" {
		t.Fatalf("keys = %q, %q, want skill:baking, skill:cleaning (the loaded deploy-sycl holds no section slot)", hits[0].key, hits[1].key)
	}
}

// The exclusion reaches the workspace and harness tiers too (their
// active-set keys: ws:<id>:<name>, harness:<name>): a loaded workspace
// skill and a loaded harness skill both drop out — and the loaded
// harness skill is absent although it OUTSCORES the top loadable user
// skill (0.878 > 0.786), so its absence is the load-exclusion, not the
// harness-scoping floor that would also drop a sub-floor harness hit.
func TestNudgeSkillsLegExcludesLoadedWorkspaceAndHarness(t *testing.T) {
	a, us, _, emb, convID := nudgeSetup(t)
	emb.vecs["deploy my sycl build to the b70 box"] = unitVec(0) // the query vector
	ws, err := us.CreateWorkspace("B70 Rig", "the gpu box", "")
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if err := us.SetConversationWorkspace(convID, ws.ID); err != nil {
		t.Fatalf("SetConversationWorkspace: %v", err)
	}
	if err := writeWsSkill(a.wsSkillsDir("u1", ws.ID), wsSkillFile{Name: "gpu-deploy", Description: "how to deploy builds to the b70 rig", Content: "ssh in, rebuild, restart the server."}); err != nil {
		t.Fatalf("writeWsSkill: %v", err)
	}
	if _, err := us.CreateSkill("baking", "how to bake bread", "mix, proof, bake at 230c.", nil); err != nil {
		t.Fatalf("CreateSkill: %v", err)
	}
	hs := skills.ByName("research")
	if hs == nil {
		t.Fatalf("the build ships no harness skill named research")
	}
	// name+description scoring text.
	emb.vecs[strings.TrimSpace("gpu-deploy\nhow to deploy builds to the b70 rig")] = unitVec(0.45) // cos ≈ 0.900 (the loaded ws skill)
	emb.vecs[strings.TrimSpace("baking\nhow to bake bread")] = unitVec(0.67)                       // cos ≈ 0.786 (loadable)
	emb.vecs[strings.TrimSpace(hs.Name+"\n"+hs.Description)] = unitVec(0.5)                        // cos ≈ 0.878 (the loaded harness skill — above baking's floor)
	if err := us.SetConversationSkillSet(convID, []string{"ws:" + ws.ID + ":gpu-deploy", "harness:research"}); err != nil {
		t.Fatalf("SetConversationSkillSet: %v", err)
	}
	_, hits := a.relevanceNudge(context.Background(), us, "u1", convID, "deploy my sycl build to the b70 box", nudgeThresholdUser)
	if len(hits) != 1 {
		t.Fatalf("skill hits = %v, want exactly the loadable baking skill", hits)
	}
	if hits[0].key != "skill:baking" {
		t.Fatalf("key = %q, want skill:baking (the loaded ws and harness skills are out)", hits[0].key)
	}
}

// The exclusion is from the CANDIDATES, not just the render: a loaded
// user skill must not raise the harness-scoping floor against a harness
// skill that outscores every LOADABLE user skill (the scoping protects a
// user skill the model can still load — one the context already carries
// is already in it).
func TestNudgeSkillsLegLoadedDoesNotRaiseHarnessFloor(t *testing.T) {
	a, us, _, emb, convID := nudgeSetup(t)
	emb.vecs["deploy my sycl build to the b70 box"] = unitVec(0) // the query vector
	if _, err := us.CreateSkill("deploy-sycl", "how to deploy the sycl build to the b70 box", "rsync the tree, rebuild, restart the server.", nil); err != nil {
		t.Fatalf("CreateSkill: %v", err)
	}
	hs := skills.ByName("research")
	if hs == nil {
		t.Fatalf("the build ships no harness skill named research")
	}
	// name+description scoring text.
	emb.vecs[strings.TrimSpace("deploy-sycl\nhow to deploy the sycl build to the b70 box")] = unitVec(0.3) // cos ≈ 0.955 (loaded — no other user skill clears the floor)
	emb.vecs[strings.TrimSpace(hs.Name+"\n"+hs.Description)] = unitVec(0.45)                               // cos ≈ 0.900
	if err := us.SetConversationSkillSet(convID, []string{"global:deploy-sycl"}); err != nil {
		t.Fatalf("SetConversationSkillSet: %v", err)
	}
	_, hits := a.relevanceNudge(context.Background(), us, "u1", convID, "deploy my sycl build to the b70 box", nudgeThresholdUser)
	if len(hits) != 1 {
		t.Fatalf("skill hits = %v, want exactly the harness skill (the loaded user skill is out of the candidates, so it must not raise the floor against it)", hits)
	}
	if hits[0].key != "skill:harness:research" {
		t.Fatalf("key = %q, want skill:harness:research", hits[0].key)
	}
	if hits[0].identity != `skill "research" (harness)` {
		t.Fatalf("identity = %q, want the harness identity", hits[0].identity)
	}
}

// renderNudge: a skill hit renders in its OWN section (RELEVANT SKILLS,
// the cap split's render) with its per-hit action (a skill's next step
// is skill_load, not the header's re-search).
func TestRenderNudgeAction(t *testing.T) {
	hits := []nudgeHit{{
		key:      "skill:deploy-sycl",
		identity: `skill "deploy-sycl"`,
		text:     "how to deploy...",
		score:    0.9,
		action:   "skill_load it",
	}}
	out := renderNudge("the user's last message", nil, hits, nudgeThresholdUser)
	if !strings.Contains(out, "RELEVANT SKILLS:") {
		t.Fatalf("render missing the RELEVANT SKILLS section header: %q", out)
	}
	if !strings.Contains(out, `skill "deploy-sycl"`) {
		t.Fatalf("render missing the skill identity: %q", out)
	}
	if !strings.Contains(out, "skill_load it") {
		t.Fatalf("render missing the per-hit action: %q", out)
	}
}

// renderNudge: the history section alone (no skills) keeps the original
// shape — and a skills-only row (no history) renders just the RELEVANT
// SKILLS section (its own header, no dangling RELEVANCE HINT).
func TestRenderNudgeSections(t *testing.T) {
	hist := []nudgeHit{{
		key: "file:w:a.md:0", identity: `doc "W" / a.md`,
		text:  "a snippet",
		score: 0.82,
	}}
	sk := []nudgeHit{{
		key:      "skill:code",
		identity: `skill "code"`,
		text:     "a skill",
		score:    0.88,
		action:   "skill_load it",
	}}
	// History only: the classic shape, no skills section.
	out := renderNudge("the user's last message", hist, nil, nudgeThresholdUser)
	if !strings.HasPrefix(out, "RELEVANCE HINT:") || strings.Contains(out, "RELEVANT SKILLS:") {
		t.Fatalf("history-only render = %q, want the classic RELEVANCE HINT shape without a skills section", out)
	}
	// Both: the history section first, the skills section after (a
	// blank line apart), the floor printed in each.
	both := renderNudge("the user's last message", hist, sk, nudgeThresholdUser)
	iHist := strings.Index(both, "RELEVANCE HINT:")
	iSk := strings.Index(both, "RELEVANT SKILLS:")
	if iHist < 0 || iSk < 0 || iHist > iSk {
		t.Fatalf("both-section render = %q, want RELEVANCE HINT before RELEVANT SKILLS", both)
	}
	// Skills only: its own header, no RELEVANCE HINT at all.
	skOnly := renderNudge("the user's last message", nil, sk, nudgeThresholdUser)
	if strings.Contains(skOnly, "RELEVANCE HINT") || !strings.HasPrefix(skOnly, "RELEVANT SKILLS:") {
		t.Fatalf("skills-only render = %q, want just the RELEVANT SKILLS section", skOnly)
	}
}

// THE CAP SPLIT (the design decision's regression): the skill section
// has its OWN cap — a scored skill must NOT be crowded out of the nudge
// by the history pool's top-N. Pre-split, three strong doc chunks plus a
// fourth capped one pushed the 0.87 skill out of the shared top-3
// entirely; post-split, the history pool carries its own three AND the
// skill carries its own section.
func TestNudgeSkillsSectionSurvivesHistoryCap(t *testing.T) {
	a, us, f, emb, convID := nudgeSetup(t)
	ws, _ := us.CreateWorkspace("Docs", "", "")
	_ = us.UpsertWorkspaceFile(ws.ID, "a.md", "a.md", 10, "h", "agent", "doc", "")
	rows, _ := us.ListWorkspaceFiles(ws.ID)
	_ = us.SetWorkspaceFileIngested(rows[0].ID, true)
	query := "how do we deploy the sycl build to the b70 box today" // 11 words — over the word gate
	emb.vecs[query] = unitVec(0)
	// Four doc chunks above the floor — the history pool's cap (3)
	// drops the 0.84 one.
	f.canned = []qdrant.Hit{
		{ID: 1, Score: 0.95, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "a.md", "name": "a.md", "chunk": float64(0), "content": "the top chunk"}},
		{ID: 2, Score: 0.92, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "a.md", "name": "a.md", "chunk": float64(1), "content": "the next chunk"}},
		{ID: 3, Score: 0.88, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "a.md", "name": "a.md", "chunk": float64(2), "content": "the third chunk"}},
		{ID: 4, Score: 0.84, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "a.md", "name": "a.md", "chunk": float64(3), "content": "the capped-out chunk"}},
	}
	// The skill at 0.87: above the floor, BELOW all three top chunks —
	// exactly the crowd-out the shared pool used to deliver.
	if _, err := us.CreateSkill("deploy-sycl", "how to deploy the sycl build to the b70 box", "rsync the tree, rebuild, restart the server.", nil); err != nil {
		t.Fatalf("CreateSkill: %v", err)
	}
	emb.vecs[strings.TrimSpace("deploy-sycl\nhow to deploy the sycl build to the b70 box")] = unitVec(math.Acos(0.87))
	hist, sk := a.relevanceNudge(context.Background(), us, "u1", convID, query, nudgeThresholdUser)
	if len(hist) != nudgeMaxHits {
		t.Fatalf("history hits = %v, want the capped top-3 (the 0.84 chunk drops)", hist)
	}
	if len(sk) != 1 || sk[0].key != "skill:deploy-sycl" {
		t.Fatalf("skill hits = %v, want the scored skill in its own pool", sk)
	}
	// The rendered row carries BOTH sections: the history's three and
	// the skill (the pre-split render lost the skill to the cap).
	line, keys := a.nudgeCheckinLine(context.Background(), us, "u1", convID, query, "the user's last message", nudgeThresholdUser)
	if !strings.Contains(line, "RELEVANCE HINT:") || !strings.Contains(line, "RELEVANT SKILLS:") {
		t.Fatalf("rendered row = %q, want both sections", line)
	}
	if !strings.Contains(line, `skill "deploy-sycl"`) || !strings.Contains(line, "the top chunk") {
		t.Fatalf("rendered row missing the skill or the top history hit: %q", line)
	}
	if strings.Contains(line, "the capped-out chunk") {
		t.Fatalf("the capped-out history chunk leaked into the render: %q", line)
	}
	if len(keys) != nudgeMaxHits+1 {
		t.Fatalf("fresh keys = %v, want 3 history + 1 skill (the tracker marks every surfaced hit)", keys)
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
	emb.vecs["the query about the conversation leg here now"] = unitVec(0)
	if _, err := us.CreateMemory("ops", "seed", nil, 1, "test", unitVec(math.Pi/2)); err != nil {
		t.Fatalf("CreateMemory: %v", err)
	}
	f.canned = []qdrant.Hit{
		{ID: 1, Score: 0.95, Payload: map[string]any{"conversation_id": convID, "seq": float64(4), "role": "user", "content": "my own earlier turn", "created_at": "t"}},
		{ID: 2, Score: 0.9, Payload: map[string]any{"conversation_id": sib.ID, "seq": float64(9), "role": "assistant", "content": "the sibling's answer", "created_at": "t"}},
	}
	hits, _ := a.relevanceNudge(context.Background(), us, "u1", convID, "the query about the conversation leg here now", nudgeThresholdUser)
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

// renderNudge: the query's source is REFERENCED, never re-quoted — the
// source text already sits in the transcript above the checkin row, and
// echoing it in a user-role row reads as the user resending the
// message. Each hit's identity + snippet + score ride the row.
func TestRenderNudgeShape(t *testing.T) {
	source := "the user's last message"
	hits := []nudgeHit{{
		key: "file:w:a.md:0", identity: `doc "W" / a.md`,
		text:  strings.Repeat("snippet ", 40), // > nudgeSnippetMax
		score: 0.82,
	}}
	out := renderNudge(source, hits, nil, nudgeThresholdUser)
	if !strings.HasPrefix(out, "RELEVANCE HINT:") {
		t.Fatalf("render = %q…, want the RELEVANCE HINT header", out[:30])
	}
	if !strings.Contains(out, "pre-searched your data using the user's last message") {
		t.Fatalf("render missing the source-reference clause: %q", out)
	}
	// The source-text-never-rides invariant is pinned end-to-end in
	// TestNudgeDeltaTurnStart (the query text only enters via
	// nudgeCheckinLine, not here).
	// The hit snippet is still capped.
	if len(out) > 1000 {
		t.Fatalf("render = %d chars, want bounded (snippet capped)", len(out))
	}
	if !strings.Contains(out, `[doc "W" / a.md]`) {
		t.Fatalf("render missing the hit identity: %q", out)
	}
	if !strings.Contains(out, "82%") {
		t.Fatalf("render missing the hit score: %q", out)
	}
}

// The DELTA: announceTurnStart nudges once for a hit set; the same hits
// on the next turn do not re-append a checkin row (the persisted tracker).
// The tracker SURVIVES A RESTART (a fresh agent over the same data dir
// does not re-nudge what the history already showed) and RESETS AT THE
// NEXT CONTEXT COMPACTION (the nudged results folded into the summary —
// a fresh context may be nudged again).
func TestNudgeDeltaTurnStart(t *testing.T) {
	a, cfg, dir := newTestAgent(t)
	t.Cleanup(a.Close)
	f := &qdrantFileFake{t: t, coll: "user_u1"}
	emb := &mapEmbedder{vecs: map[string][]float32{}, fall: []float32{0, 0, 1}}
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
	ws, _ := us.CreateWorkspace("Deploy Docs", "", "")
	_ = us.UpsertWorkspaceFile(ws.ID, "a.md", "a.md", 10, "h", "agent", "doc", "")
	rows, _ := us.ListWorkspaceFiles(ws.ID)
	_ = us.SetWorkspaceFileIngested(rows[0].ID, true)
	emb.vecs["deployment query about the docs we kept earlier"] = unitVec(0)
	f.canned = []qdrant.Hit{
		{ID: 33, Score: 0.9, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "a.md", "name": "a.md", "chunk": float64(0), "content": "the answer"}},
	}
	conv0, err := us.CreateConversation("running", "m1")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	convID := conv0.ID
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	ctx := context.Background()
	countHints := func(uss *store.UserStore) int {
		msgs, err := uss.ListMessages(convID)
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
	if err := a.announceTurnStart(ctx, us, "u1", convID, "deployment query about the docs we kept earlier", conv, nil); err != nil {
		t.Fatalf("announceTurnStart 1: %v", err)
	}
	if n := countHints(us); n != 1 {
		t.Fatalf("after turn 1: %d hint checkins, want 1", n)
	}
	// The user message is referenced, not re-quoted: the hint line must
	// not carry the message text (re-quoting it in a user-role row reads
	// as the user resending the message).
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	for _, m := range msgs {
		if m.Role == roleCheckin && strings.Contains(m.Content, "RELEVANCE HINT") {
			if strings.Contains(m.Content, "deployment query about the docs") {
				t.Fatalf("the hint checkin re-quotes the user message (the resend appearance):\n%s", m.Content)
			}
			if !strings.Contains(m.Content, "using the user's last message") {
				t.Fatalf("the hint checkin lacks the source reference:\n%s", m.Content)
			}
		}
	}
	// Turn 2: the same hit set → nothing new (the delta tracker).
	if err := a.announceTurnStart(ctx, us, "u1", convID, "deployment query about the docs we kept earlier", conv, nil); err != nil {
		t.Fatalf("announceTurnStart 2: %v", err)
	}
	if n := countHints(us); n != 1 {
		t.Fatalf("after turn 2: %d hint checkins, want still 1 (delta-only)", n)
	}
	// Turn 3: a NEW hit (a different doc) → the fresh one is announced.
	f.canned = append(f.canned, qdrant.Hit{
		ID: 44, Score: 0.88,
		Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "b.md", "name": "b.md", "chunk": float64(0), "content": "the newer answer"},
	})
	if err := a.announceTurnStart(ctx, us, "u1", convID, "deployment query about the docs we kept earlier", conv, nil); err != nil {
		t.Fatalf("announceTurnStart 3: %v", err)
	}
	if n := countHints(us); n != 2 {
		t.Fatalf("after turn 3: %d hint checkins, want 2 (the new hit is fresh)", n)
	}
	// A RESTART (a fresh agent over the same data dir): the tracker is
	// PERSISTED on the conversation row, so the same hits are still not
	// re-nudged (an in-memory tracker would re-nudge here).
	a.Close()
	a2, err := New(cfg, dir)
	if err != nil {
		t.Fatalf("New (restart): %v", err)
	}
	defer a2.Close()
	a2.mu.Lock()
	a2.vec = vi
	a2.mu.Unlock()
	us2, err := a2.userStore("u1")
	if err != nil {
		t.Fatalf("userStore (restart): %v", err)
	}
	conv2, err := us2.GetConversation(convID)
	if err != nil {
		t.Fatalf("GetConversation (restart): %v", err)
	}
	if err := a2.announceTurnStart(ctx, us2, "u1", convID, "deployment query about the docs we kept earlier", conv2, nil); err != nil {
		t.Fatalf("announceTurnStart (restart): %v", err)
	}
	if n := countHints(us2); n != 2 {
		t.Fatalf("after restart: %d hint checkins, want still 2 (the tracker survived the restart)", n)
	}
	// A COMPACTION: the tracker is a fact about the CURRENT context —
	// the nudged results folded into the summary, so the context is
	// fresh and the hits are fresh again (the same query re-nudges).
	seen, err := us2.GetConversationNudgeSeen(convID)
	if err != nil {
		t.Fatalf("GetConversationNudgeSeen: %v", err)
	}
	if len(seen) != 2 {
		t.Fatalf("persisted tracker = %v, want both hit keys", seen)
	}
	fp := &fakeProvider{summarizeReply: "the summary of the old context"}
	a2.providers["m1"] = fp
	for i := 0; i < 45; i++ {
		if _, err := us2.AppendMessage(convID, roleUser, "hello "+strings.Repeat("x", 100), "", "", nil); err != nil {
			t.Fatalf("AppendMessage %d: %v", i, err)
		}
		if _, err := us2.AppendMessage(convID, roleAssistant, "hi", "", "", &conv2.ActiveModelID); err != nil {
			t.Fatalf("AppendMessage %d: %v", i, err)
		}
	}
	if _, _, _, err := a2.compactIfNeeded(ctx, us2, "u1", conv2, fp, conv2.ActiveModelID, 0, profile.Default(), false, nil, nil); err != nil {
		t.Fatalf("compactIfNeeded: %v", err)
	}
	seen, err = us2.GetConversationNudgeSeen(convID)
	if err != nil {
		t.Fatalf("GetConversationNudgeSeen (post-compaction): %v", err)
	}
	if len(seen) != 0 {
		t.Fatalf("tracker after compaction = %v, want reset (empty)", seen)
	}
	if err := a2.announceTurnStart(ctx, us2, "u1", convID, "deployment query about the docs we kept earlier", conv2, nil); err != nil {
		t.Fatalf("announceTurnStart (post-compaction): %v", err)
	}
	if n := countHints(us2); n != 3 {
		t.Fatalf("after compaction + turn: %d hint checkins, want 3 (the compaction reset the tracker)", n)
	}
}

// The MESSAGE-LENGTH gate: the nudge runs only when the user message
// EXCEEDS nudgeWordGate words — the boundary pinned at both sides (7
// words → nil, 8 words → the hit), with the data present so the only
// gate in play is the word gate.
func TestNudgeWordGate(t *testing.T) {
	a, us, f, emb, convID := nudgeSetup(t)
	ws, _ := us.CreateWorkspace("Docs", "", "")
	_ = us.UpsertWorkspaceFile(ws.ID, "a.md", "a.md", 10, "h", "agent", "doc", "")
	rows, _ := us.ListWorkspaceFiles(ws.ID)
	_ = us.SetWorkspaceFileIngested(rows[0].ID, true)
	emb.vecs["the sycl build deploy question here today now"] = unitVec(0)
	f.canned = []qdrant.Hit{
		{ID: 55, Score: 0.9, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "a.md", "name": "a.md", "chunk": float64(0), "content": "the answer"}},
	}
	// 7 words (the gate's floor) → no nudge.
	if hits, sk := a.relevanceNudge(context.Background(), us, "u1", convID, "the sycl build deploy question here today", nudgeThresholdUser); hits != nil || sk != nil {
		t.Fatalf("7-word message nudged with %v/%v, want nil (the word gate)", hits, sk)
	}
	// 8 words (exceeds the floor) → the hit.
	hits, _ := a.relevanceNudge(context.Background(), us, "u1", convID, "the sycl build deploy question here today now", nudgeThresholdUser)
	if len(hits) != 1 {
		t.Fatalf("8-word message hits = %v, want 1 (the gate is exceeded)", hits)
	}
}

// THE HARNESS leg (the build's set): a user with NO user skills, but
// data that opens the gate — the build's coding skill must still be able
// to surface (the observed miss: the harness set was out of the leg
// entirely, so a coding conversation with an empty user skill set never
// got the hint). A harness skill at high cosine, no user skill at all →
// the hint fires (key skill:harness:<name>, identity carries the
// (harness) tag, action skill_load it — skill_load auto-resolves the
// bare name to the harness tier).
func TestNudgeHarnessLegSurfacesWhenTopHint(t *testing.T) {
	skills.RegisterForTest("nudge-harness-fixture", "how to write and verify code on a project", "worktree, decompose, verify, merge.")
	a, us, _, emb, convID := nudgeSetup(t)
	// Gate: one active memory, orthogonal to the query (opens the gate,
	// surfaces nothing — the cosine gate skips it).
	query := "implement the feature in the project repository now"
	emb.vecs[query] = unitVec(0)
	if _, err := us.CreateMemory("ops", "seed memory that opens the data gate", nil, 1, "test", unitVec(math.Pi/2)); err != nil {
		t.Fatalf("CreateMemory: %v", err)
	}
	// The fixture's scoring text — name+description, the leg's exact
	// string (resolved from the set, not hardcoded).
	fx := skills.ByName("nudge-harness-fixture")
	if fx == nil {
		t.Fatal("fixture skill not in the set")
	}
	emb.vecs[strings.TrimSpace(fx.Name+"\n"+fx.Description)] = unitVec(0.45) // cos ≈ 0.9
	_, hits := a.relevanceNudge(context.Background(), us, "u1", convID, query, nudgeThresholdUser)
	var h *nudgeHit
	for i := range hits {
		if hits[i].key == "skill:harness:nudge-harness-fixture" {
			h = &hits[i]
		}
	}
	if h == nil {
		t.Fatalf("harness leg hits = %v, want the fixture skill (no user skill to yield to)", hits)
	}
	if h.identity != `skill "nudge-harness-fixture" (harness)` {
		t.Fatalf("identity = %q, want the (harness) tag", h.identity)
	}
	if h.action != "skill_load it" {
		t.Fatalf("action = %q, want 'skill_load it'", h.action)
	}
	if h.score < nudgeThresholdUser || h.score > 0.95 {
		t.Fatalf("score = %v, want ≈0.9", h.score)
	}
}

// THE HARNESS leg, SCOPED: a harness skill at high cosine must NOT
// surface when the conversation's top user-skill hit scores HIGHER — the
// static floor yields to the user's own skills (the cost intent that kept
// the harness set out of the data-presence gate, carried into the leg).
func TestNudgeHarnessLegYieldsToTopUserSkill(t *testing.T) {
	skills.RegisterForTest("nudge-harness-fixture", "how to write and verify code on a project", "worktree, decompose, verify, merge.")
	a, us, _, emb, convID := nudgeSetup(t)
	query := "deploy my sycl build to the b70 box today"
	emb.vecs[query] = unitVec(0)
	if _, err := us.CreateSkill("deploy-sycl", "how to deploy the sycl build to the b70 box", "rsync the tree, rebuild, restart the server.", nil); err != nil {
		t.Fatalf("CreateSkill: %v", err)
	}
	// The user skill at ~0.998 (the top hit); the harness fixture at
	// ~0.9 (above the floor, below the user hit).
	emb.vecs[strings.TrimSpace("deploy-sycl\nhow to deploy the sycl build to the b70 box")] = unitVec(0.05)
	fx := skills.ByName("nudge-harness-fixture")
	if fx == nil {
		t.Fatal("fixture skill not in the set")
	}
	emb.vecs[strings.TrimSpace(fx.Name+"\n"+fx.Description)] = unitVec(0.45)
	_, hits := a.relevanceNudge(context.Background(), us, "u1", convID, query, nudgeThresholdUser)
	if len(hits) != 1 || hits[0].key != "skill:deploy-sycl" {
		t.Fatalf("hits = %v, want exactly the user skill (the harness fixture yielded)", hits)
	}
}

// A HIDDEN harness skill (the Skills page's per-user hide — the
// user_state row) must not be nudged: hidden = not offered (the same
// rule skill_search applies).
func TestNudgeHarnessLegRespectsHidden(t *testing.T) {
	skills.RegisterForTest("nudge-harness-fixture", "how to write and verify code on a project", "worktree, decompose, verify, merge.")
	a, us, _, emb, convID := nudgeSetup(t)
	if err := us.SetUserState(store.UserStateKeyHiddenHarnessSkills, `["nudge-harness-fixture"]`); err != nil {
		t.Fatalf("SetUserState: %v", err)
	}
	query := "implement the feature in the project repository now"
	emb.vecs[query] = unitVec(0)
	if _, err := us.CreateMemory("ops", "seed memory that opens the data gate", nil, 1, "test", unitVec(math.Pi/2)); err != nil {
		t.Fatalf("CreateMemory: %v", err)
	}
	fx := skills.ByName("nudge-harness-fixture")
	if fx == nil {
		t.Fatal("fixture skill not in the set")
	}
	emb.vecs[strings.TrimSpace(fx.Name+"\n"+fx.Description)] = unitVec(0.45)
	hist, sk := a.relevanceNudge(context.Background(), us, "u1", convID, query, nudgeThresholdUser)
	for _, h := range append(hist, sk...) {
		if strings.HasPrefix(h.key, "skill:harness:") {
			t.Fatalf("hidden harness skill surfaced: %+v (hidden = not offered)", h)
		}
	}
}

// THE TWO FLOORS: a hit between the assistant floor and the user floor
// (0.80 — above the user-message floor, below the assistant-message
// floor) qualifies for the turn-start (user-driven) nudge but never for
// the model-loop (assistant-driven) one: the assistant messages are the
// model's own text, already in context, so only the stronger matches
// earn a hint.
func TestNudgeThresholdSplit(t *testing.T) {
	a, us, f, emb, convID := nudgeSetup(t)
	ws, _ := us.CreateWorkspace("Docs", "", "")
	_ = us.UpsertWorkspaceFile(ws.ID, "a.md", "a.md", 10, "h", "agent", "doc", "")
	rows, _ := us.ListWorkspaceFiles(ws.ID)
	_ = us.SetWorkspaceFileIngested(rows[0].ID, true)
	query := "the deploy question about the service ops team"
	emb.vecs[query] = unitVec(0)
	f.canned = []qdrant.Hit{
		{ID: 61, Score: 0.80, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "a.md", "name": "a.md", "chunk": float64(0), "content": "the answer"}},
	}
	if hits, _ := a.relevanceNudge(context.Background(), us, "u1", convID, query, nudgeThresholdUser); len(hits) != 1 {
		t.Fatalf("user-floor nudge hits = %v, want 1 (0.80 clears the 0.75 floor)", hits)
	}
	if hits, _ := a.relevanceNudge(context.Background(), us, "u1", convID, query, nudgeThresholdAssistant); hits != nil {
		t.Fatalf("assistant-floor nudge hits = %v, want nil (0.80 is below the 0.85 floor)", hits)
	}
}

// The VAULT leg: the user's stored credentials — name + label (the
// description), NEVER the value — ride the core search's own vault
// leg (searchVault), re-gated at the caller's floor over the COSINE.
// A store whose only data is credentials is NOT an empty store: the
// data-presence gate opens on the vault alone (the per-turn embed is
// paid — a user whose credentials the turn touches is worth the hint).
func TestNudgeVaultLeg(t *testing.T) {
	a, us, _, emb, convID := nudgeSetup(t)
	svc := newFakeVaultSvc()
	svc.entries["GH_PAT"] = vault.Entry{
		Name:     "GH_PAT",
		Label:    "GitHub PAT fine-grained repo read",
		Bindings: []vault.Binding{{Kind: vault.KindBinary, Target: "gh"}},
	}
	svc.values["GH_PAT"] = "ghp_SUPERSECRETVALUE"
	a.vaultSvc = svc
	query := "github personal access token for the repo today" // 8 words — clears the word gate
	emb.vecs[query] = unitVec(0.1)
	emb.vecs["GH_PAT\nGitHub PAT fine-grained repo read"] = unitVec(0.0)
	hits, _ := a.relevanceNudge(context.Background(), us, "u1", convID, query, nudgeThresholdUser)
	if len(hits) != 1 {
		t.Fatalf("vault-leg nudge hits = %v, want 1 (the vault alone opens the data gate)", hits)
	}
	h := hits[0]
	if h.key != "vault:GH_PAT" {
		t.Errorf("hit key = %q, want vault:GH_PAT (the delta tracker's identity)", h.key)
	}
	if h.identity != `vault entry "GH_PAT"` {
		t.Errorf("hit identity = %q, want vault entry \"GH_PAT\"", h.identity)
	}
	if want := math.Cos(0.1); math.Abs(h.score-want) > 1e-6 {
		t.Errorf("hit score = %v, want %v", h.score, want)
	}
	if !strings.Contains(h.action, "@vault:GH_PAT") {
		t.Errorf("hit action = %q, want the @vault: usage hint", h.action)
	}
	line := renderNudge("the user's last message", hits, nil, nudgeThresholdUser)
	if strings.Contains(line, svc.values["GH_PAT"]) {
		t.Errorf("the nudge line carries a vault value (the invariant):\n%s", line)
	}
	if !strings.Contains(line, "GitHub PAT fine-grained repo read") {
		t.Errorf("the nudge line is missing the entry's label:\n%s", line)
	}
}

// The re-gate: searchVault (the core search's leg) admits both hits —
// the 0.5403 cosine clears its 0.50 candidate floor, the lexical-only
// entry qualifies on words — but the nudge's 0.75 floor gates the
// COSINE, so neither nudges (the memory leg's division of labor: the
// search lists candidates, the hint needs a strong match).
func TestNudgeVaultLegCosineGate(t *testing.T) {
	a, us, _, emb, convID := nudgeSetup(t)
	svc := newFakeVaultSvc()
	svc.entries["GH_PAT"] = vault.Entry{
		Name:     "GH_PAT",
		Label:    "GitHub PAT fine-grained repo read",
		Bindings: []vault.Binding{{Kind: vault.KindBinary, Target: "gh"}},
	}
	// Lexical-only: the label carries EVERY query token; the embedding
	// is un-keyed (the fall vector — cosine 0 against the xy-plane
	// query).
	svc.entries["GHTOK"] = vault.Entry{
		Name:     "GHTOK",
		Label:    "github personal access token for the repo today",
		Bindings: []vault.Binding{{Kind: vault.KindDomain, Target: "github.com"}},
	}
	a.vaultSvc = svc
	query := "github personal access token for the repo today"
	emb.vecs[query] = unitVec(0.0)
	// cos(1.0) ≈ 0.5403 — above the search floor (0.50), below the
	// nudge floor (0.75).
	emb.vecs["GH_PAT\nGitHub PAT fine-grained repo read"] = unitVec(1.0)
	if cands := a.searchVault(context.Background(), "u1", query, 10); len(cands) != 2 {
		t.Fatalf("searchVault candidates = %v, want 2 (the search floor admits both — the nudge's floor is the gate)", cands)
	}
	if hits, sk := a.relevanceNudge(context.Background(), us, "u1", convID, query, nudgeThresholdUser); hits != nil || sk != nil {
		t.Fatalf("vault-leg nudge hits = %v/%v, want nil (cosine below the nudge floor; lexical-only is not a hint)", hits, sk)
	}
}

// turnNudgeSetup wires a turn-capable nudge fixture: nudgeSetup's vector
// index + an ingested doc + a canned file-leg hit + the fake_echo tool +
// the scripted provider on the conversation's model. The canned hit is
// the ONLY leg output (the query vectors are keyed, so the un-keyed
// harness-skill texts score cosine 0 against them).
func turnNudgeSetup(t *testing.T, score float64) (*Agent, *store.UserStore, *qdrantFileFake, *mapEmbedder, string, *scriptedProvider) {
	a, us, f, emb, convID := nudgeSetup(t)
	ws, _ := us.CreateWorkspace("Docs", "", "")
	_ = us.UpsertWorkspaceFile(ws.ID, "a.md", "a.md", 10, "h", "agent", "doc", "")
	rows, _ := us.ListWorkspaceFiles(ws.ID)
	_ = us.SetWorkspaceFileIngested(rows[0].ID, true)
	f.canned = []qdrant.Hit{
		{ID: 62, Score: score, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "a.md", "name": "a.md", "chunk": float64(0), "content": "the answer"}},
	}
	if err := a.tools.Register(Tool{
		Name:       "fake_echo",
		Parameters: map[string]any{"type": "object"},
		Execute:    func(context.Context, string, json.RawMessage) (string, error) { return "echo", nil },
	}); err != nil {
		t.Fatalf("Register fake_echo: %v", err)
	}
	sp := &scriptedProvider{}
	a.providers["m1"] = sp
	return a, us, f, emb, convID, sp
}

// hintRows returns the RELEVANCE HINT checkin rows in order.
func hintRows(t *testing.T, us *store.UserStore, convID string) []store.Message {
	t.Helper()
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var out []store.Message
	for _, m := range msgs {
		if m.Role == roleCheckin && strings.Contains(m.Content, "RELEVANCE HINT") {
			out = append(out, m)
		}
	}
	return out
}

// rowIndex finds the 0-based index of the first row with the role +
// content in the conversation.
func rowIndex(t *testing.T, us *store.UserStore, convID, role, content string) int {
	t.Helper()
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	for i, m := range msgs {
		if m.Role == role && m.Content == content {
			return i
		}
	}
	t.Fatalf("no %s row with content %q among %d rows", role, content, len(msgs))
	return -1
}

// MID-LOOP assistant nudge: a tool-loop narration (the model's own
// message) that strongly matches an ingested doc gets a RELEVANCE HINT
// checkin AFTER the narration row — and the row rides the NEXT model
// call in the same turn (the loop re-reads the history). The short user
// message is word-gated (no turn-start nudge), and the final reply's
// nudge is delta-suppressed (the same hit key was already surfaced by
// the mid-loop nudge — one hint per hit per conversation).
func TestTurnAssistantNudgeMidLoop(t *testing.T) {
	a, us, _, emb, convID, sp := turnNudgeSetup(t, 0.9)
	narration := "now I will run the deployment check against the staging service" // 11 words — over the word gate
	finalReply := "the deployment check finished and the service is healthy now"   // 11 words — over the word gate
	emb.vecs[narration] = unitVec(0)
	emb.vecs[finalReply] = unitVec(0)
	sp.script = []provider.Result{
		{Text: narration, ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "fake_echo", Arguments: `{"x":1}`}}},
		{Text: finalReply},
	}
	// 3 words — under the word gate: no turn-start (user) nudge.
	if _, _, err := a.Turn(context.Background(), "u1", convID, "use the tool", nil, nil, 0); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	hints := hintRows(t, us, convID)
	if len(hints) != 1 {
		t.Fatalf("hint checkins = %d, want 1 (the mid-loop narration nudge; the final reply never fires — no tool calls)", len(hints))
	}
	if !strings.Contains(hints[0].Content, "85%") {
		t.Fatalf("mid-loop hint floor = %q, want the 85%% assistant floor", hints[0].Content)
	}
	// Row order (Seq orders the rows): the hint sits between the
	// narration row and the final-reply row.
	var seqNarr, seqHint, seqReply int
	for _, m := range hints {
		seqHint = m.Seq
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	for _, m := range msgs {
		switch {
		case m.Role == roleAssistant && m.Content == narration:
			seqNarr = m.Seq
		case m.Role == roleAssistant && m.Content == finalReply:
			seqReply = m.Seq
		}
	}
	if !(seqNarr < seqHint && seqHint < seqReply) {
		t.Fatalf("row order: narration seq=%d, hint seq=%d, reply seq=%d — the hint must sit between the narration and the final reply", seqNarr, seqHint, seqReply)
	}
	// The row rides the NEXT model call (the loop re-reads the history
	// — the hint is in the second call's wire).
	calls := sp.allCalls()
	if len(calls) != 2 {
		t.Fatalf("model calls = %d, want 2 (tool call + final answer)", len(calls))
	}
	seen := false
	for _, m := range calls[1].Messages {
		if strings.Contains(m.Text, "RELEVANCE HINT") {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("the second model call lacks the hint row — the mid-loop checkin must ride the next call in the same turn")
	}
}

// FINAL-REPLY assistant nudge — REMOVED (the user's fix): the old
// final-reply edition nudged on the reply itself, and a strong match
// in the model's own conclusion text led to duplicate conclusion
// messages (a hint that re-invited the answer the turn had just
// finished giving). The assistant edition fires only for a tool-loop
// row with BOTH tool calls and a message body. The pin: a text-only
// final reply never leaves a hint row — even when the reply text is a
// strong match. The short user message is word-gated (no user nudge).
func TestTurnAssistantNudgeFinalReplyNeverFires(t *testing.T) {
	a, us, _, emb, convID, sp := turnNudgeSetup(t, 0.9)
	finalReply := "the deployment check finished and the service is healthy now" // 11 words — over the word gate
	emb.vecs[finalReply] = unitVec(0)
	sp.script = []provider.Result{{Text: finalReply}}
	_, reply, err := a.Turn(context.Background(), "u1", convID, "use the tool", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != finalReply {
		t.Fatalf("reply = %q, want the final answer", reply)
	}
	if hints := hintRows(t, us, convID); len(hints) != 0 {
		t.Fatalf("hint checkins = %d, want 0 — the final reply (no tool calls) never triggers the assistant nudge", len(hints))
	}
}

// SHARED TRACKER ACROSS DRIVERS: the turn-start user nudge (0.75 floor)
// surfaces the hit and marks its key; the MID-LOOP assistant nudge
// (0.85 floor — the same strong narration clears it too) must NOT
// re-nudge it (the same persisted tracker the user nudge advanced).
// Exactly one hint, at the user floor, before the narration row. (The
// assistant driver is the tool-loop narration — the final reply
// never fires, so the mid-loop row is the assistant edition's only
// driver.)
func TestTurnNudgeTrackerSharedAcrossDrivers(t *testing.T) {
	a, us, _, emb, convID, sp := turnNudgeSetup(t, 0.9)
	userText := "please deploy the staging service right now for me"      // 9 words — over the word gate
	narration := "the deployment finished and the service is healthy now" // 10 words — over the word gate
	emb.vecs[userText] = unitVec(0)
	emb.vecs[narration] = unitVec(0)
	sp.script = []provider.Result{
		{Text: narration, ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "fake_echo", Arguments: `{"x":1}`}}},
		{Text: "done"},
	}
	if _, _, err := a.Turn(context.Background(), "u1", convID, userText, nil, nil, 0); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	hints := hintRows(t, us, convID)
	if len(hints) != 1 {
		t.Fatalf("hint checkins = %d, want 1 (the user nudge; the mid-loop assistant nudge is delta-suppressed by the shared tracker)", len(hints))
	}
	if !strings.Contains(hints[0].Content, "75%") {
		t.Fatalf("hint floor = %q, want the 75%% user floor (the turn-start nudge)", hints[0].Content)
	}
	iUser, iNarr := rowIndex(t, us, convID, roleUser, userText), rowIndex(t, us, convID, roleAssistant, narration)
	if !(iUser < rowIndex(t, us, convID, roleCheckin, hints[0].Content) && rowIndex(t, us, convID, roleCheckin, hints[0].Content) < iNarr) {
		t.Fatalf("the user-nudge hint must sit between the user message and the narration row")
	}
}

// TASK-OPENING NUDGE SKIP: the task work turn's boilerplate opening
// (persisted as a roleTask row, the withTaskWork ctx marker) must NOT run
// the turn-start relevance nudge — the boilerplate matches every other
// task's indexed history at 0.95+ (the observed self-match pathology:
// every task run nudged from the same five prompt points). Control: the
// SAME text as a natural user turn DOES nudge — the gate is the task
// marker, not the text.
func TestTurnTaskOpeningNudgeSkipped(t *testing.T) {
	a, us, _, emb, convID, sp := turnNudgeSetup(t, 0.9)
	opening := "you are working a background task to completion and must deploy the staging service now" // 15 words — over the word gate
	emb.vecs[opening] = unitVec(0)
	sp.script = []provider.Result{{Text: "the staging deployment is complete and healthy now"}}
	// The task work turn: the opening matches the ingested doc at 0.9 —
	// yet no turn-start nudge.
	if _, _, err := a.Turn(withTaskWork(context.Background()), "u1", convID, opening, nil, nil, 0); err != nil {
		t.Fatalf("Turn (task): %v", err)
	}
	if hints := hintRows(t, us, convID); len(hints) != 0 {
		t.Fatalf("task-opening hint checkins = %d, want 0 — the roleTask opening must not run the turn-start nudge", len(hints))
	}
	// The opening persisted as a roleTask row (the filter key) — never a
	// user row.
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(msgs) == 0 || msgs[0].Role != roleTask || msgs[0].Content != opening {
		t.Fatalf("first row = %+v, want the roleTask opening row", msgs[0])
	}
	// Control: the same text as a natural user turn nudges (the skip is
	// the task marker, not the text).
	other, err := us.CreateConversation("control", "m1")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	sp.script = []provider.Result{{Text: "ok"}}
	if _, _, err := a.Turn(context.Background(), "u1", other.ID, opening, nil, nil, 0); err != nil {
		t.Fatalf("Turn (control): %v", err)
	}
	if hints := hintRows(t, us, other.ID); len(hints) != 1 {
		t.Fatalf("control hint checkins = %d, want 1 — the same text as a user turn must nudge (the gate is the task marker)", len(hints))
	}
}
