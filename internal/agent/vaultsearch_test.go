// The vault search leg (the core search's VAULT section + the
// relevance nudge's vault leg): name + label (the entry's
// description), HYBRID — semantic (cosine of the raw query and the
// entry's raw name+label) at or above the core search's candidate
// floor, or lexical (every query token contained in the name+label).
// The workspaces leg's pattern (a handful of rows, scored in Go, no
// Qdrant). The invariant under test: NEVER a value — the leg reads
// VaultMeta (the public shape — names/labels/allowlists), so the
// check is that the rendered result carries the name/label/binding
// and the fake value string, which exists in the store, appears
// nowhere.

package agent

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/vault"
)

// vaultLegSetup: nudgeSetup's agent + vector index + the map embedder
// (per-input cosine control) + a fake vault service with seeded
// entries (the values are set — the invariant test needs them to
// exist, not to be shown).
func vaultLegSetup(t *testing.T) (*Agent, *mapEmbedder, *fakeVaultSvc) {
	t.Helper()
	a, _, _, emb, _ := nudgeSetup(t)
	svc := newFakeVaultSvc()
	svc.entries["GH_PAT"] = vault.Entry{
		Name:     "GH_PAT",
		Label:    "GitHub PAT fine-grained repo read for utopiafallen",
		Bindings: []vault.Binding{{Kind: vault.KindBinary, Target: "gh"}},
	}
	svc.values["GH_PAT"] = "ghp_SUPERSECRETVALUE"
	svc.entries["SLACK_BOT"] = vault.Entry{
		Name:     "SLACK_BOT",
		Label:    "slack bot token for the ops channel",
		Bindings: []vault.Binding{{Kind: vault.KindService, Target: "slack", Targets: []string{"api.slack.com"}}},
	}
	svc.values["SLACK_BOT"] = "xoxb_SUPERSECRETVALUE"
	a.vaultSvc = svc
	return a, emb, svc
}

// The core search's vault leg: one semantic hit (the name+label
// embedded near the query vector) + one lexical hit (every query
// token in the name+label, cosine 0 — words matched, score 0),
// score-ordered with the lexical flag set on the word match.
func TestSearchAllVaultLeg(t *testing.T) {
	a, emb, _ := vaultLegSetup(t)
	query := "token ops"
	emb.vecs[query] = unitVec(0.1)
	emb.vecs["GH_PAT\nGitHub PAT fine-grained repo read for utopiafallen"] = unitVec(0.0)
	out, err := a.SearchAll(context.Background(), "u1", query, "", "", 10)
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	hits := anySlice[vaultHit](out["vault"])
	if len(hits) != 2 {
		t.Fatalf("vault section = %v, want 2 hits (the semantic + the lexical)", hits)
	}
	if hits[0].Entry.Name != "GH_PAT" {
		t.Fatalf("top hit = %q, want GH_PAT (the semantic score orders first)", hits[0].Entry.Name)
	}
	if want := math.Cos(0.1); math.Abs(hits[0].Score-want) > 1e-6 {
		t.Fatalf("semantic hit score = %v, want %v", hits[0].Score, want)
	}
	if hits[0].Lexical {
		t.Fatalf("the semantic hit is flagged lexical (want false)")
	}
	if hits[1].Entry.Name != "SLACK_BOT" || !hits[1].Lexical || hits[1].Score != 0 {
		t.Fatalf("second hit = %+v, want SLACK_BOT (lexical, score 0)", hits[1])
	}
}

// No vault on the server (nil service) = the section is empty, not an
// error — the other sources stay intact (the best-effort rule the
// other vector legs follow).
func TestSearchAllVaultNoService(t *testing.T) {
	a, _, _, emb, _ := nudgeSetup(t)
	emb.vecs["token ops"] = unitVec(0.1)
	out, err := a.SearchAll(context.Background(), "u1", "token ops", "", "", 10)
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	if hits := anySlice[vaultHit](out["vault"]); len(hits) != 0 {
		t.Fatalf("vault section = %v, want empty (no vault service on this server)", hits)
	}
}

// The invariant: the search result NAMES the entry (name, label,
// allowlist, the @vault: usage line) and the values — which exist in
// the fake's store — appear nowhere in the rendered text.
func TestExecSearchVaultSectionNeverShowsValue(t *testing.T) {
	a, emb, svc := vaultLegSetup(t)
	query := "token ops"
	emb.vecs[query] = unitVec(0.1)
	emb.vecs["GH_PAT\nGitHub PAT fine-grained repo read for utopiafallen"] = unitVec(0.0)
	res, err := a.execSearch(context.Background(), "u1", json.RawMessage(`{"q":"`+query+`"}`))
	if err != nil {
		t.Fatalf("execSearch: %v", err)
	}
	for _, frag := range []string{
		"VAULT CREDENTIALS",
		"GH_PAT",
		"GitHub PAT fine-grained repo read for utopiafallen",
		"binary gh",
		"service slack (api.slack.com)",
		"@vault:NAME in the command text",
	} {
		if !strings.Contains(res, frag) {
			t.Errorf("the search result is missing %q:\n%s", frag, res)
		}
	}
	for _, secret := range []string{svc.values["GH_PAT"], svc.values["SLACK_BOT"]} {
		if strings.Contains(res, secret) {
			t.Errorf("the search result carries a vault value (the invariant):\n%s", res)
		}
	}
}
