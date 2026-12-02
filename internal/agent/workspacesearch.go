// The workspaces search leg (the design log's KNOWLEDGE CLASSES section):
// user_data_search gains a WORKSPACES leg — title + description, HYBRID
// (lexical containment + Go-side semantic scoring over the handful of
// rows, the memories precedent: score in Go, no Qdrant for this leg). The
// leg makes "does a workspace already cover this?" a SEARCH, not a guess:
// the model's rule is to file domain knowledge under an existing matching
// workspace and create a new one only when none matches.
package agent

import (
	"context"
	"sort"
	"strings"

	"github.com/utopiafallen/bevin/internal/store"
)

const (
	// workspaceSemanticFloor: the workspaces leg's semantic floor (a
	// search lists CANDIDATES the model picks from — deliberately below
	// the nudge's 0.67 threshold, which gates an unsolicited hint).
	// Named tunable.
	workspaceSemanticFloor = 0.50
)

// workspaceHit is one workspace matched by the search's workspaces leg:
// the row + its semantic score + whether the lexical (title/description
// containment) signal fired (the model sees which leg qualified it).
type workspaceHit struct {
	Workspace store.Workspace `json:"workspace"`
	Score     float64         `json:"score"`
	Lexical   bool            `json:"lexical"`
}

// searchWorkspaces is the workspaces leg: every active workspace scored
// for the query. A workspace qualifies on EITHER signal — semantic
// (cosine of the raw query and the workspace's raw title+description,
// the memories leg's apples-to-apples encoding) at or above
// workspaceSemanticFloor, or lexical (every query token contained in the
// title+description, case-insensitive). Results are score-ordered (the
// lexical floor breaks score ties), capped at limit. The per-workspace
// embedding is on-the-fly (a handful of rows — the cost is a local
// embedder call each; the user's workspaces are few by design, and the
// leg runs on an EXPLICIT search, never per turn).
func (a *Agent) searchWorkspaces(ctx context.Context, us *store.UserStore, query string, limit int) []workspaceHit {
	if limit <= 0 {
		limit = searchToolDefaultTop
	}
	wss, err := us.ListWorkspaces()
	if err != nil || len(wss) == 0 {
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
	var out []workspaceHit
	for _, w := range wss {
		text := strings.TrimSpace(w.Title + "\n" + w.Description)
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
			if wvec, err := a.vectorIndex().embedInputs(ctx, []string{text}); err == nil {
				score = cosine(qvec, wvec)
			}
		}
		if score >= workspaceSemanticFloor || lexical {
			out = append(out, workspaceHit{Workspace: w, Score: score, Lexical: lexical})
		}
	}
	// Score-ordered (the lexical floor breaks score ties — a word match
	// is more actionable than a same-score semantic near-miss); the
	// title as the final deterministic key.
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.Lexical != b.Lexical {
			return a.Lexical
		}
		return a.Workspace.Title < b.Workspace.Title
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
