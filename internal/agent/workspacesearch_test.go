package agent

import (
	"context"
	"math"
	"testing"

	"github.com/utopiafallen/bevin/internal/store"
)

// dropSeededWorkspace — the boot-seeded harness workspace (the reserved
// "bevin" row) is not a fixture of these tests; the fake embedder would
// score it into the results, so the tests drop it up front. (Reseeding
// happens only at boot, so the row stays gone for the test's lifetime.)
func dropSeededWorkspace(t *testing.T, us *store.UserStore) {
	t.Helper()
	wss, err := us.ListWorkspaces()
	if err != nil {
		t.Fatalf("ListWorkspaces: %v", err)
	}
	for i := range wss {
		if wss[i].Title == HarnessWorkspaceTitle {
			if err := us.DeleteWorkspace(wss[i].ID); err != nil {
				t.Fatalf("DeleteWorkspace: %v", err)
			}
		}
	}
}

// The workspaces leg WITHOUT a vector index: the semantic leg is simply
// off (qvec nil) and the LEXICAL signal decides — every query token
// contained in the title+description qualifies.
func TestSearchWorkspacesLexicalOnly(t *testing.T) {
	a, _, _ := newTestAgent(t)
	t.Cleanup(a.Close)
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	if _, err := us.CreateWorkspace("Deployment Runbook", "how to deploy the service and roll back", ""); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if _, err := us.CreateWorkspace("Cooking", "pasta recipes", ""); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	hits := a.searchWorkspaces(context.Background(), us, "deploy the service", 10)
	if len(hits) != 1 {
		t.Fatalf("hits = %v, want exactly the deployment runbook (lexical)", hits)
	}
	if hits[0].Workspace.Title != "Deployment Runbook" || !hits[0].Lexical || hits[0].Score != 0 {
		t.Fatalf("hit = %+v, want the runbook, lexical-qualified, score 0 (no embedder)", hits[0])
	}
}

// No workspaces at all → nil (the leg is a no-op, not an error).
func TestSearchWorkspacesEmpty(t *testing.T) {
	a, _, _ := newTestAgent(t)
	t.Cleanup(a.Close)
	us, _ := a.userStore("u1")
	if hits := a.searchWorkspaces(context.Background(), us, "anything", 10); hits != nil {
		t.Fatalf("hits = %v, want nil for a workspace-less user", hits)
	}
}

// The SEMANTIC leg: the raw query's cosine against each workspace's raw
// title+description (the memories leg's apples-to-apples encoding) —
// above the floor qualifies even with no shared words, below it does not.
func TestSearchWorkspacesSemantic(t *testing.T) {
	a, us, _, emb, _ := nudgeSetup(t)
	if a.vectorIndex() == nil {
		t.Fatalf("nudgeSetup must wire a vector index")
	}
	// The boot-seeded harness workspace is not this test's fixture (the
	// fake embedder would score it into the results): remove it.
	dropSeededWorkspace(t, us)
	// A query with NO shared words with the workspace text (so the
	// lexical leg cannot fire) — only the cosine can qualify it.
	emb.vecs["how to quantize a model"] = unitVec(0)
	wsA, err := us.CreateWorkspace("Quantization Recipes", "gguf quantization notes", "")
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	emb.vecs[wsA.Title+"\n"+wsA.Description] = unitVec(0) // cos = 1.0
	if _, err := us.CreateWorkspace("Pasta", "dinner ideas", ""); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	emb.vecs["Pasta\ndinner ideas"] = unitVec(2.0) // cos = cos(2) ≈ -0.42
	hits := a.searchWorkspaces(context.Background(), us, "how to quantize a model", 10)
	if len(hits) != 1 {
		t.Fatalf("hits = %v, want only the semantic match", hits)
	}
	if hits[0].Workspace.Title != "Quantization Recipes" || hits[0].Score < 0.99 || hits[0].Lexical {
		t.Fatalf("hit = %+v, want the quantization ws, score ≈ 1, not lexical", hits[0])
	}
}

// Ordering: score desc, the LEXICAL flag breaks score ties, the title is
// the final deterministic key; the limit caps the list.
func TestSearchWorkspacesOrderingAndLimit(t *testing.T) {
	a, us, _, emb, _ := nudgeSetup(t)
	dropSeededWorkspace(t, us)
	emb.vecs["beta"] = unitVec(0)
	tie := unitVec(math.Acos(0.6)) // cos = 0.6 exactly
	low := unitVec(math.Acos(0.55))
	wsAlpha, _ := us.CreateWorkspace("Alpha", "alpha notes", "")
	emb.vecs[wsAlpha.Title+"\n"+wsAlpha.Description] = tie
	wsBeta, _ := us.CreateWorkspace("Beta", "beta notes", "")
	emb.vecs[wsBeta.Title+"\n"+wsBeta.Description] = tie // same score, lexical (the query is "beta")
	wsGamma, _ := us.CreateWorkspace("Gamma", "gamma notes", "")
	emb.vecs[wsGamma.Title+"\n"+wsGamma.Description] = low
	hits := a.searchWorkspaces(context.Background(), us, "beta", 10)
	if len(hits) != 3 {
		t.Fatalf("hits = %v, want all three", hits)
	}
	if hits[0].Workspace.Title != "Beta" || hits[0].Lexical != true {
		t.Fatalf("first = %+v, want Beta (the lexical tie-break at score 0.6)", hits[0])
	}
	if hits[1].Workspace.Title != "Alpha" || hits[1].Lexical != false {
		t.Fatalf("second = %+v, want Alpha (same score, no lexical)", hits[1])
	}
	if hits[2].Workspace.Title != "Gamma" {
		t.Fatalf("third = %+v, want Gamma (the lower score)", hits[2])
	}
	// The limit caps the list (order preserved).
	capped := a.searchWorkspaces(context.Background(), us, "beta", 2)
	if len(capped) != 2 || capped[0].Workspace.Title != "Beta" || capped[1].Workspace.Title != "Alpha" {
		t.Fatalf("capped = %v, want [Beta, Alpha]", capped)
	}
}

// SearchAll exposes the leg as `workspaces` (empty when nothing
// qualifies — the key is always present for the search page).
func TestSearchAllWorkspacesLeg(t *testing.T) {
	a, _, _ := newTestAgent(t)
	t.Cleanup(a.Close)
	us, _ := a.userStore("u1")
	if _, err := us.CreateWorkspace("Deployment Runbook", "how to deploy the service", ""); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	out, err := a.SearchAll(context.Background(), "u1", "deploy the service", "", "", 10)
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	ws, ok := out["workspaces"].([]workspaceHit)
	if !ok {
		t.Fatalf("workspaces = %T, want []workspaceHit", out["workspaces"])
	}
	if len(ws) != 1 || ws[0].Workspace.Title != "Deployment Runbook" {
		t.Fatalf("workspaces = %+v, want the one matching workspace", ws)
	}
	if _, ok := out["file_content"]; !ok {
		t.Fatalf("SearchAll output missing the file_content leg key")
	}
	// A non-matching query leaves the key present but empty.
	out2, err := a.SearchAll(context.Background(), "u1", "zzz qqq", "", "", 10)
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	ws2, _ := out2["workspaces"].([]workspaceHit)
	if len(ws2) != 0 {
		t.Fatalf("workspaces = %+v, want empty for a non-matching query", ws2)
	}
}
