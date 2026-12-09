// The vault search leg:
// the core search (SearchAll) gains a VAULT section — the user's
// stored credentials, by NAME + LABEL (the entry's description),
// HYBRID: lexical containment + Go-side semantic scoring over the
// handful of rows (the workspaces leg's pattern — score in Go, no
// Qdrant for this leg). The relevance nudge's vault leg rides this
// same function and re-gates each hit at its own (higher) floor over
// the COSINE — the memory leg's division of labor: the search lists
// candidates the model picks from, the unsolicited hint needs a
// strong match.
//
// The invariant: NEVER a value. The leg reads VaultMeta (the vault
// package's public shape — names/labels/allowlists/counters; the
// value's only consumers are the resolution path and the owner's
// reveal endpoint), so the value cannot reach a result even if a
// future label edit were careless — the shape has no value field.
package agent

import (
	"context"
	"sort"
	"strings"

	"github.com/utopiafallen/bevin/internal/vault"
)

// vaultHit is one vault entry matched by the search's vault leg: the
// entry's PUBLIC shape (never a value) + its semantic score + whether
// the lexical (name/label containment) signal fired (the model sees
// which leg qualified it — the workspaces hit's same framing).
type vaultHit struct {
	Entry   vault.Entry `json:"entry"`
	Score   float64     `json:"score"`
	Lexical bool        `json:"lexical"`
}

// searchVault is the vault leg: every entry the user has stored,
// scored for the query. An entry qualifies on EITHER signal —
// semantic (cosine of the raw query and the entry's raw name+label,
// the memories leg's apples-to-apples encoding) at or above
// workspaceSemanticFloor (the core search's candidate floor —
// REUSED, not re-derived: the small-corpus legs list candidates the
// same way), or lexical (every query token contained in the
// name+label, case-insensitive). Results are score-ordered (the
// lexical floor breaks score ties — a word match is more actionable
// than a same-score semantic near-miss; the name is the final
// deterministic key), capped at limit. The per-entry embedding is
// on-the-fly (a handful of rows — the cost is a local embedder call
// each; credentials are few by design, and the leg runs on an
// EXPLICIT search or the nudge's gated turn, never a hot path). A
// server without a vault (nil service) has no leg at all — nil, like
// every other absent source (the section stays empty, not an error).
func (a *Agent) searchVault(ctx context.Context, handle, query string, limit int) []vaultHit {
	if a.vaultSvc == nil {
		return nil
	}
	if limit <= 0 {
		limit = searchToolDefaultTop
	}
	metas, err := a.vaultSvc.ListMeta(handle)
	if err != nil || len(metas) == 0 {
		return nil
	}
	lowerQ := strings.ToLower(query)
	tokens := strings.Fields(lowerQ)
	var qvec []float32
	if vi := a.vectorIndex(); vi != nil {
		if v, err := vi.embedInputs(ctx, []string{query}); err == nil {
			qvec = v
		}
	}
	var out []vaultHit
	for _, e := range metas {
		text := strings.TrimSpace(e.Name + "\n" + e.Label)
		if text == "" {
			continue
		}
		lower := strings.ToLower(text)
		lexical := len(tokens) > 0
		for _, t := range tokens {
			if !strings.Contains(lower, t) {
				lexical = false
				break
			}
		}
		score := 0.0
		if qvec != nil {
			if evec, err := a.vectorIndex().embedInputs(ctx, []string{text}); err == nil {
				score = cosine(qvec, evec)
			}
		}
		if score >= workspaceSemanticFloor || lexical {
			out = append(out, vaultHit{Entry: e, Score: score, Lexical: lexical})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		x, y := out[i], out[j]
		if x.Score != y.Score {
			return x.Score > y.Score
		}
		if x.Lexical != y.Lexical {
			return x.Lexical
		}
		return x.Entry.Name < y.Entry.Name
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// vaultBindingSummary renders an entry's allowlist as the
// "binary gh · host api.github.com · service slack (api.slack.com)"
// line — the vault_list and the search leg's shared rendering. "" for
// a bindingless entry (the legacy rows the code no longer reads
// without bindings can't reach a command anyway — the empty
// allowlist refuses).
func vaultBindingSummary(e vault.Entry) string {
	bl := e.BindingList()
	if len(bl) == 0 {
		return ""
	}
	descs := make([]string, 0, len(bl))
	for _, bb := range bl {
		switch bb.Kind {
		case vault.KindBinary:
			descs = append(descs, "binary "+bb.Target)
		case vault.KindDomain:
			descs = append(descs, "host "+bb.Target)
		case vault.KindService:
			descs = append(descs, "service "+bb.Target+" ("+strings.Join(bb.Targets, ", ")+")")
		}
	}
	return strings.Join(descs, " · ")
}
