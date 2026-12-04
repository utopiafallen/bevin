package agent

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// defaultSkillSearchThreshold: the skill_search floor when the config
// leaves it unset — lenient on purpose (an explicit search is a
// request for discovery; the nudge keeps its interrupting 0.67).
const defaultSkillSearchThreshold = 0.35

// skillCandidate is one skill in the search's candidate set (a tier
// label + the name/description scoring surface + the body for the
// caller's rendering).
type skillCandidate struct {
	name, desc, body string
	wsID             string // "" = global; set = a workspace skill
	harness          bool   // the build ships it (the harness tier)
}

// skillScored is a candidate that cleared the threshold (embedded
// tier/name/desc/body + the score).
type skillScored struct {
	skillCandidate
	score float64
}

// searchSkills is the SHARED semantic skill search — cosine of the
// query against each skill's name+description (the one-line trigger
// surface). The body stays out of the score: the per-call embed cost
// stays flat as skills accumulate, and a short query matches a
// one-line trigger better than the average of a whole document (the
// nudge's precedent). One implementation serves both consumers:
// skill_search (the discovery tool, the configured threshold) and the
// relevance nudge's SKILLS leg (the nudge's own floor — it passes its
// already-embedded query vector, so the leg pays no extra embed).
//
// Returns the candidates above the threshold, sorted by score
// (descending, name breaking ties). Embed blips: a per-candidate
// embed failing skips that candidate (best-effort, as the nudge's
// legs are).
func (a *Agent) searchSkills(ctx context.Context, q string, candidates []skillCandidate, threshold float64) ([]skillScored, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, nil
	}
	vi := a.vectorIndex()
	if vi == nil {
		return nil, nil
	}
	qvec, err := vi.embedInputs(ctx, []string{q})
	if err != nil {
		return nil, fmt.Errorf("skill search embed: %w", err)
	}
	return a.searchSkillsVec(ctx, qvec, candidates, threshold)
}

// searchSkillsVec is the shared search over a ready query vector
// (the nudge's path — its qvec is already embedded for the memory
// leg; re-embedding would double a per-turn cost).
func (a *Agent) searchSkillsVec(ctx context.Context, qvec []float32, candidates []skillCandidate, threshold float64) ([]skillScored, error) {
	if qvec == nil || len(candidates) == 0 {
		return nil, nil
	}
	vi := a.vectorIndex()
	if vi == nil {
		return nil, nil
	}
	var out []skillScored
	for _, c := range candidates {
		text := strings.TrimSpace(c.name + "\n" + c.desc)
		if text == "" {
			continue
		}
		svec, err := vi.embedInputs(ctx, []string{text})
		if err != nil {
			continue
		}
		if s := cosine(qvec, svec); s >= threshold {
			out = append(out, skillScored{skillCandidate: c, score: s})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].name < out[j].name
	})
	return out, nil
}
