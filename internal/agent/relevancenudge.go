// The relevance nudge (the design log's KNOWLEDGE CLASSES section): at turn
// start, after the user message persists, the harness runs a GLOBAL search
// over the raw latest user message — conversations (semantic, excluding this
// conversation — its own recent turns are already in context), memories
// (the recall cosine), and file chunks (all workspaces). When any leg
// returns a hit at or above the per-leg threshold, the agent gets ONE
// section in the existing turn-start awareness row (the roster checkin
// pattern: user-role on the wire, UI-hidden, appended AFTER the user
// message — the tail placement that can't break the KV prefix cache)
// HINTING that possibly relevant data exists: the truncated query that was
// run + the top hits with source identity, a short snippet, and the score.
// The nudge is a hint, never a compulsion: the model may act on it, run a
// different targeted search, or ignore it.
//
// Delta-only per conversation (the roster delta idiom): an in-memory
// last-announced hit-set snapshot — the same hit set is not re-nudged every
// turn of the same conversation.
package agent

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/utopiafallen/bevin/internal/store"
)

const (
	// nudgeThreshold: the per-leg relevance floor — a hit below it never
	// nudges (cosine on the semantic legs; the user's number, a starting
	// point). Named tunable.
	nudgeThreshold = 0.67
	// nudgeMsgGate: the data-presence gate's message floor — the search is
	// skipped when the user has no memories AND no ingested file chunks
	// AND fewer than this many indexed messages (a fresh user is not worth
	// a per-turn embed + search). Named tunable.
	nudgeMsgGate = 20
	// nudgeMaxHits: the top hits the nudge carries (across all legs,
	// score-ordered). Named tunable.
	nudgeMaxHits = 3
	// nudgeQueryMax: the query's display cap in the section (~1 line —
	// the full message can be a paragraph; the hint needs its shape, not
	// its text). Named tunable.
	nudgeQueryMax = 160
	// nudgeSnippetMax: a hit's snippet cap (~200 chars — recognition +
	// context, not a copy). Named tunable.
	nudgeSnippetMax = 200
)

// nudgeHit is one leg's qualifying result, rendered identity-first (the
// key is the delta snapshot's identity — stable for the same hit across
// turns).
type nudgeHit struct {
	key      string // e.g. "file:<wsid>:<path>:<chunk>", "msg:<conv>:<seq>", "mem:<id>"
	identity string // the source's recognition line (no score)
	text     string // the snippet source (full content; rendered truncated)
	score    float64
}

// relevanceNudge runs the global pre-search over the user's raw latest
// message and returns the qualifying hits (score-ordered, capped). It
// returns nil (not an error — the nudge is best-effort by construction:
// a blip is a missed hint, never a broken turn) when: the vector index is
// unconfigured, the message is empty, the data-presence gate fails, or no
// leg cleared the threshold.
func (a *Agent) relevanceNudge(ctx context.Context, us *store.UserStore, handle, convID, query string) []nudgeHit {
	vi := a.vectorIndex()
	if vi == nil {
		return nil
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	// The data-presence gate (don't pay a per-turn embed + search for an
	// empty store): skip when there are no memories AND no ingested file
	// chunks AND fewer than nudgeMsgGate indexed messages.
	var hasMem bool
	if mems, err := us.ListActiveMemories(); err == nil {
		hasMem = len(mems) > 0
	}
	ingestedDocs, _ := us.IngestedDocCount()
	if !hasMem && ingestedDocs == 0 {
		if n, err := us.IndexedMessageCount(); err == nil && n < nudgeMsgGate {
			return nil
		}
	}
	var out []nudgeHit
	// THE CONVERSATION leg: this conversation's own points are excluded
	// (its recent turns are already in context — a self-nudge would
	// point at what the model just said).
	if hits, err := vi.SearchFilterEx(ctx, handle, query, nudgeMaxHits*2, nil, map[string]string{"conversation_id": convID}); err == nil {
		for _, h := range hits {
			// File-chunk points carry no conversation_id — the file leg
			// owns them (a mustNot exclusion can't express "kind !=
			// file", so the bogus conversation entry is dropped here).
			if h.ConversationID == "" {
				continue
			}
			if h.Score < nudgeThreshold {
				continue
			}
			title := h.ConversationID
			if c, err := us.GetConversation(h.ConversationID); err == nil {
				title = c.Title
			}
			out = append(out, nudgeHit{
				key:      fmt.Sprintf("msg:%s:%d", h.ConversationID, h.Seq),
				identity: fmt.Sprintf("conversation %q (%s)", title, h.Role),
				text:     h.Content,
				score:    h.Score,
			})
		}
	}
	// THE FILE leg: ingested doc chunks, all workspaces (the domain
	// knowledge corpus — the nudge's flagship leg).
	if ingestedDocs > 0 {
		if hits, err := vi.SearchFiles(ctx, handle, query, "", nudgeMaxHits*2); err == nil {
			for _, h := range hits {
				if h.Score < nudgeThreshold {
					continue
				}
				identity := "doc " + h.Path
				if h.WorkspaceID != "" {
					if ws, err := us.GetWorkspace(h.WorkspaceID); err == nil {
						identity = fmt.Sprintf("doc %q / %s", ws.Title, h.Path)
					}
				}
				if h.Chunk > 0 {
					identity += fmt.Sprintf(" (chunk %d)", h.Chunk+1)
				}
				out = append(out, nudgeHit{
					key:      fmt.Sprintf("file:%s:%s:%d", h.WorkspaceID, h.Path, h.Chunk),
					identity: identity,
					text:     h.Content,
					score:    h.Score,
				})
			}
		}
	}
	// THE MEMORY leg: the recall cosine over the active set (the query is
	// embedded RAW — memories are stored raw, no search prefix; the same
	// apples-to-apples rule as the search tool's memory leg).
	if hasMem {
		if qvec, err := vi.embedInputs(ctx, []string{query}); err == nil {
			mems, err := us.ListActiveMemories()
			if err == nil {
				type scoredMem struct {
					m store.Memory
					c float64
				}
				var kept []scoredMem
				for _, m := range mems {
					c := cosine(qvec, m.Embedding)
					if c >= nudgeThreshold {
						kept = append(kept, scoredMem{m, c})
					}
				}
				sort.Slice(kept, func(i, j int) bool {
					if kept[i].c != kept[j].c {
						return kept[i].c > kept[j].c
					}
					return kept[i].m.ID < kept[j].m.ID
				})
				for _, s := range kept {
					out = append(out, nudgeHit{
						key:      fmt.Sprintf("mem:%d", s.m.ID),
						identity: fmt.Sprintf("memory #%d (%s)", s.m.ID, s.m.Facet),
						text:     s.m.Statement,
						score:    s.c,
					})
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].key < out[j].key
	})
	if len(out) > nudgeMaxHits {
		out = out[:nudgeMaxHits]
	}
	return out
}

// renderNudge renders the awareness-row section: the query that was run
// (so the agent can judge the pre-emptive query itself and re-search
// differently) + the fresh hits, identity + snippet + score.
func renderNudge(query string, hits []nudgeHit) string {
	var b strings.Builder
	b.WriteString("RELEVANCE HINT: before answering, note the harness pre-searched your data with the query ")
	b.WriteString(`"` + snippet(query, nudgeQueryMax) + `"` + fmt.Sprintf(" and found these matches above the %.0f%% relevance floor. If this turn touches them, run a targeted user_data_search (the query above, or a better one) first — these are hints, not answers.\n", nudgeThreshold*100))
	for _, h := range hits {
		fmt.Fprintf(&b, "- [%s] %s (%.0f%%)\n", h.identity, snippet(h.text, nudgeSnippetMax), h.score*100)
	}
	return strings.TrimRight(b.String(), "\n")
}
