// The relevance nudge: at turn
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
// Delta-only per conversation (the roster delta idiom): the hit keys
// already surfaced to the conversation are not re-nudged. The tracker
// PERSISTS on the conversation row (the nudge_seen column — a restart
// does not re-nudge what the history already showed) and RESETS at the
// next context compaction (the nudged results rode the history the
// summary folded away — a fresh context may be nudged again).
package agent

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/utopiafallen/bevin/internal/skills"
	"github.com/utopiafallen/bevin/internal/store"
)

const (
	// nudgeThresholdUser / nudgeThresholdAssistant: the per-leg
	// relevance floors, by which message drives the search — a hit
	// below its caller's floor never nudges (cosine on the semantic
	// legs). The turn-start nudge (driven by the USER message) runs at
	// the original floor. The model-loop nudges (driven by ASSISTANT
	// messages — the tool-loop narration and the final reply) run at
	// the higher floor: the assistant's own text already sits in this
	// conversation's context (and the conversation leg excludes it
	// anyway), so only strong cross-data matches are worth the embed +
	// search and the hint the nudge costs. Named tunables.
	nudgeThresholdUser      = 0.75
	nudgeThresholdAssistant = 0.85
	// nudgeMsgGate: the data-presence gate's message floor — the search is
	// skipped when the user has no memories AND no ingested file chunks
	// AND fewer than this many indexed messages (a fresh user is not worth
	// a per-turn embed + search). Named tunable.
	nudgeMsgGate = 20
	// nudgeWordGate: the message-length gate — the nudge runs only when
	// the user message EXCEEDS this many words (a greeting, a ping, or a
	// one-line pointer is not a query: the embed + global search it would
	// pay buys nothing, and a hint fired on "thanks" is noise). Named
	// tunable.
	nudgeWordGate = 7
	// nudgeMaxHits: the top hits the nudge carries (across all legs,
	// score-ordered). Named tunable.
	nudgeMaxHits = 3
	// nudgeSnippetMax: a hit's snippet cap (~200 chars — recognition +
	// context, not a copy). Named tunable.
	nudgeSnippetMax = 200
	// nudgeMemCandidatePool: the memory leg's candidate budget for the
	// SHARED ranker — the nudge's floor gates the COSINE part, and a
	// low-blend memory can still clear it (cosine 0.68, stale, zero
	// confidence ≈ blend 0.37), so the pool must not pre-truncate the
	// gated set (the pre-consolidation leg gated the WHOLE active set).
	// The memory corpus is small by design (a manageable list); 100 is a
	// generous budget, and the leg's final cap stays nudgeMaxHits.
	nudgeMemCandidatePool = 100
)

// nudgeHit is one leg's qualifying result, rendered identity-first (the
// key is the delta snapshot's identity — stable for the same hit across
// turns).
type nudgeHit struct {
	key      string // e.g. "file:<wsid>:<path>:<chunk>", "msg:<conv>:<seq>", "mem:<id>", "skill:<name>"
	identity string // the source's recognition line (no score)
	text     string // the snippet source (full content; rendered truncated)
	score    float64
	action   string // optional per-hit next step (e.g. a skill hit: "skill_load it") — empty for the search-tool legs
}

// relevanceNudge runs the global pre-search over a message text (the
// user message at turn start, or an assistant message mid model loop)
// and returns the qualifying hits (score-ordered, capped). It
// returns nil (not an error — the nudge is best-effort by construction:
// a blip is a missed hint, never a broken turn) when: the vector index is
// unconfigured, the message is empty or nudgeWordGate words or fewer,
// the data-presence gate fails, or no leg cleared the caller's
// threshold.
func (a *Agent) relevanceNudge(ctx context.Context, us *store.UserStore, handle, convID, query string, threshold float64) []nudgeHit {
	vi := a.vectorIndex()
	if vi == nil {
		return nil
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	// The message-length gate (before the search's costs): a message of
	// nudgeWordGate words or fewer is not a query.
	if len(strings.Fields(query)) <= nudgeWordGate {
		return nil
	}
	// The SKILLS the nudge may point at — the ones THIS conversation can
	// actually load: the user's GLOBAL skills + the skills of the
	// workspace loaded into this conversation (skill_load resolves a
	// ws:<id>:<name> key only when the conversation points at that
	// workspace — a nudge pointing at a skill the conversation cannot
	// load would be a lie) + the build's HARNESS set (skills.All(),
	// minus the ones this user hid on the Skills page — hidden = not
	// offered, the same rule skill_search applies). The harness set is
	// deliberately OUT of the data-presence gate below (it is present
	// for every user, so counting it would make the gate vacuous and pay
	// a per-turn embed for a static corpus on an empty store): it is
	// scored only when the gate has passed on the user's own data, and
	// it surfaces only when it OUTSCORES the top user-skill hit (the
	// static floor yields to the user's own skills).
	var globalSkills []store.Skill
	if l, err := us.ListSkills(); err == nil {
		globalSkills = l
	}
	var wsSkills []wsSkillFile
	var wsID, wsTitle string
	if conv, err := us.GetConversation(convID); err == nil && conv.WorkspaceID != "" {
		wsID = conv.WorkspaceID
		wsSkills = listWsSkills(a.wsSkillsDir(handle, conv.WorkspaceID))
		if ws, err := us.GetWorkspace(conv.WorkspaceID); err == nil {
			wsTitle = ws.Title
		}
	}
	hidden := a.hiddenHarnessNames(handle)
	var harnessSkills []skills.Skill
	for _, hs := range skills.All() {
		if hidden[hs.Name] {
			continue
		}
		harnessSkills = append(harnessSkills, hs)
	}
	hasSkills := len(globalSkills) > 0 || len(wsSkills) > 0
	// The data-presence gate (don't pay a per-turn embed + search for an
	// empty store): skip when there are no memories AND no user skills
	// (global or in the loaded workspace) AND no vault entries AND no
	// ingested file chunks AND fewer than nudgeMsgGate indexed
	// messages. The vault opens the gate on its own: a user whose only
	// data is credentials is not an empty store (a turn that touches
	// those credentials is worth the hint — the leg searches names +
	// labels only, never values).
	var hasMem bool
	if mems, err := us.ListActiveMemories(); err == nil {
		hasMem = len(mems) > 0
	}
	hasVault := false
	if a.vaultSvc != nil {
		if metas, err := a.vaultSvc.ListMeta(handle); err == nil {
			hasVault = len(metas) > 0
		}
	}
	ingestedDocs, _ := us.IngestedDocCount()
	if !hasMem && !hasSkills && !hasVault && ingestedDocs == 0 {
		if n, err := us.IndexedMessageCount(); err == nil && n < nudgeMsgGate {
			return nil
		}
	}
	var out []nudgeHit
	// THE CONVERSATION leg: this conversation's own points are excluded
	// (its recent turns are already in context — a self-nudge would
	// point at what the model just said).
	if hits, err := vi.SearchFilterEx(ctx, handle, query, nudgeMaxHits*2, nil, map[string]string{"conversation_id": convID}); err == nil {
		swept := map[string]bool{}
		// The instrument's candidates (the leg's raw consideration
		// set — every non-file point, pre-gate: the sub-floor rows are
		// the floor's data, the nudge's 0.75/0.85 operating point's
		// calibration input). Orphans are swept only when they clear
		// the floor (the pre-existing cost order), so a rare
		// crash-window residue may ride a log line un-swept — the
		// instrument tolerates its rank noise.
		cands := make([]RankCandidate, 0, len(hits))
		for _, h := range hits {
			// File-chunk points carry no conversation_id — the file leg
			// owns them (a mustNot exclusion can't express "kind !=
			// file", so the bogus conversation entry is dropped here).
			if h.ConversationID == "" {
				continue
			}
			cands = append(cands, RankCandidate{Cosine: h.Score})
			if h.Score < threshold {
				continue
			}
			// The title lookup doubles as the ORPHAN check: a point
			// whose conversation is gone (a deletion made before the
			// delete-time sweep, or a crash in the commit→sweep window)
			// must not feed a deleted conversation's text into the
			// model's context — drop it, and sweep the residue so the
			// collection converges.
			c, cerr := us.GetConversation(h.ConversationID)
			if cerr != nil {
				if !swept[h.ConversationID] {
					swept[h.ConversationID] = true
					if serr := vi.DeleteConversationPoints(ctx, handle, h.ConversationID); serr != nil {
						logVectorIndexError("sweep orphan points (nudge)", serr)
					}
				}
				continue
			}
			out = append(out, nudgeHit{
				key:      fmt.Sprintf("msg:%s:%d", h.ConversationID, h.Seq),
				identity: fmt.Sprintf("conversation %q (%s)", c.Title, h.Role),
				text:     h.Content,
				score:    h.Score,
			})
		}
		a.rankSearchLeg(handle, RankLegConversation, query, threshold, cands)
	}
	// THE FILE leg: ingested doc chunks, all workspaces (the domain
	// knowledge corpus — the nudge's flagship leg).
	if ingestedDocs > 0 {
		if hits, err := vi.SearchFiles(ctx, handle, query, "", nudgeMaxHits*2); err == nil {
			// The instrument's candidates (the leg's raw consideration
			// set — every hit, pre-gate: the sub-floor rows are the
			// floor's data, the nudge's 0.75/0.85 operating point's
			// calibration input; the unit kind tagged — the per-kind
			// split's axis).
			cands := make([]RankCandidate, 0, len(hits))
			for _, h := range hits {
				cands = append(cands, RankCandidate{Cosine: h.Score, Kind: h.Unit})
				if h.Score < threshold {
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
			a.rankSearchLeg(handle, RankLegFile, query, threshold, cands)
		}
	}
	// THE QUERY VECTOR, shared by the Go-side legs (memory + skills +
	// vault) — embedded once when a Go-side leg needs it (memory rows,
	// user-skill rows, the build's harness set, or the user's vault
	// entries — the Qdrant legs embed internally; an embed blip skips
	// the Go legs only — best-effort, as always).
	var qvec []float32
	if hasMem || hasSkills || len(harnessSkills) > 0 || hasVault {
		if v, err := vi.embedInputs(ctx, []string{query}); err == nil {
			qvec = v
		}
	}
	// THE MEMORY leg: the SHARED memory ranker (rankMemoriesScored — the
	// search tool's own memory leg, recall's hybrid blend; this leg
	// stopped re-deriving it inline — one memory ranker). The
	// nudge's floor gates the COSINE part (it predates the blend — the
	// gate stays apples-to-apples with raw query vs raw memory, no
	// loosening); the hit's SCORE — and the leg's order — is the full
	// blend, so confidence, recency and the lexical hit participate in
	// the same relevance judgment the search tool makes. The query is
	// embedded RAW by the ranker (memories are stored raw — the same
	// apples-to-apples rule).
	if hasMem && qvec != nil {
		if scored, err := a.rankMemoriesScored(ctx, us, query, "", nudgeMemCandidatePool, qvec); err == nil {
			for _, s := range scored {
				if s.cosine < threshold {
					continue
				}
				out = append(out, nudgeHit{
					key:      fmt.Sprintf("mem:%d", s.mem.ID),
					identity: fmt.Sprintf("memory #%d (%s)", s.mem.ID, s.mem.Facet),
					text:     s.mem.Statement,
					score:    s.score,
				})
			}
		}
	}
	// THE SKILLS leg: the user's global skills + the loaded workspace's
	// skills (the collection above), through the SHARED cosine search —
	// the same implementation skill_search runs (the design decision:
	// the nudge effectively calls skill_search, with the nudge's own
	// interrupting floor instead of the tool's configured one). The
	// SCORE rides name+description only: the per-turn embed stays cheap
	// as workspaces accumulate, and a short query matches a one-line
	// trigger better than the average of a whole document; the SNIPPET
	// the hint shows still carries the content head. The build's
	// HARNESS set rides the same leg, SCOPED: a harness skill surfaces
	// only when it strictly OUTSCORES the top user-skill hit (a tie
	// goes to the user's own skill; when no user skill cleared the
	// floor, the harness hits are hints worth making — the observed
	// miss was a coding conversation, the user's own skill set empty,
	// and the harness leg out of the picture).
	if (hasSkills || len(harnessSkills) > 0) && qvec != nil {
		cands := make([]skillCandidate, 0, len(globalSkills)+len(wsSkills)+len(harnessSkills))
		for _, s := range globalSkills {
			cands = append(cands, skillCandidate{name: s.Name, desc: s.Description, body: s.Content})
		}
		for _, f := range wsSkills {
			cands = append(cands, skillCandidate{name: f.Name, desc: f.Description, body: f.Content, wsID: wsID})
		}
		for _, hs := range harnessSkills {
			cands = append(cands, skillCandidate{name: hs.Name, desc: hs.Description, body: hs.Content, harness: true})
		}
		// The nudge's qvec (already embedded for the memory leg) — the
		// shared search scores against it, so the leg pays no extra
		// query embed; the leg keeps its best-effort contract (a nil
		// qvec skips it, as before).
		if scored, err := a.searchSkillsVec(ctx, qvec, cands, threshold); err == nil {
			// The harness scoping (above): the floor is the top
			// user-skill hit's score (scored is descending — the first
			// non-harness row); 0 when no user skill cleared the floor.
			var topUserSkill float64
			for _, s := range scored {
				if !s.harness {
					topUserSkill = s.score
					break
				}
			}
			for _, s := range scored {
				if s.harness && s.score <= topUserSkill {
					continue // a harness skill yields to the user's own
				}
				identity := fmt.Sprintf("skill %q", s.name)
				if s.harness {
					identity = fmt.Sprintf("skill %q (harness)", s.name)
				} else if s.wsID != "" && wsTitle != "" {
					identity = fmt.Sprintf("skill %q (workspace %q)", s.name, wsTitle)
				}
				key := "skill:" + s.name
				if s.harness {
					key = "skill:harness:" + s.name
				} else if s.wsID != "" {
					key = "skill:ws:" + s.wsID + ":" + s.name
				}
				out = append(out, nudgeHit{
					key:      key,
					identity: identity,
					text:     s.desc + "\n" + s.body,
					score:    s.score,
					action:   "skill_load it",
				})
			}
		}
	}
	// THE VAULT leg: the user's stored credentials — name + label (the
	// description), NEVER a value (the leg reads the public shape; the
	// invariant is structural, not a rendering discipline). It rides
	// the core search's own vault leg (searchVault — the workspaces
	// precedent, hybrid, Go-side) and RE-GATES each hit at the
	// caller's floor over the COSINE (the memory leg's division of
	// labor: the search floor 0.50 lists candidates, the hint floor
	// 0.75/0.85 gates an unsolicited nudge — a lexical-only hit is a
	// search candidate, not a hint). The action names the usage path
	// (the skill leg's precedent): @vault:NAME in a command — the
	// allowlist still gates the run.
	if hasVault && qvec != nil {
		for _, h := range a.searchVault(ctx, handle, query, nudgeMaxHits*2) {
			if h.Score < threshold {
				continue
			}
			text := strings.TrimSpace(h.Entry.Label)
			if text == "" {
				text = h.Entry.Name
			}
			out = append(out, nudgeHit{
				key:      "vault:" + h.Entry.Name,
				identity: fmt.Sprintf("vault entry %q", h.Entry.Name),
				text:     text,
				score:    h.Score,
				action:   fmt.Sprintf("use @vault:%s in a command that satisfies its binding", h.Entry.Name),
			})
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

// renderNudge renders the awareness-row section: a REFERENCE to the
// query's source (never the query text itself: the source already sits
// in the transcript above this row, and re-quoting it in a user-role
// checkin reads as the user resending the message) + the fresh hits,
// identity + snippet + score. threshold is the caller's floor; the
// header prints it so the model can weigh how selective the pre-search
// was (the user-message and the assistant-message nudges run at
// different floors).
func renderNudge(querySource string, hits []nudgeHit, threshold float64) string {
	var b strings.Builder
	b.WriteString("RELEVANCE HINT: before answering, note the harness pre-searched your data using ")
	b.WriteString(querySource + " and found these matches above each leg's relevance floor (" + fmt.Sprintf("%.0f%%", threshold*100) + "). If this turn touches them, run a targeted user_data_search (a query over that source, or a better one) first — these are hints, not answers.\n")
	for _, h := range hits {
		if h.action != "" {
			fmt.Fprintf(&b, "- [%s] %s (%.0f%%) — %s\n", h.identity, snippet(h.text, nudgeSnippetMax), h.score*100, h.action)
		} else {
			fmt.Fprintf(&b, "- [%s] %s (%.0f%%)\n", h.identity, snippet(h.text, nudgeSnippetMax), h.score*100)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// nudgeCheckinLine runs the relevance pre-search over query at the
// caller's threshold, filters the hits down to the ones not yet
// surfaced to this conversation (the delta-only tracker — the same
// persistence/compaction-reset contract the turn-start nudge keeps),
// and renders the awareness-row section. It returns ("", nil) when
// there is nothing fresh to nudge (the caller persists nothing).
//
// The caller owns the two persistence steps, in order: append the
// returned line as a roleCheckin row, and ONLY on a persisted row mark
// the returned freshKeys as seen. Marking must follow the row, not
// precede it — the tracker means "surfaced", so it advances with the
// row, not before it (a failed mark re-nudges the same hits next time;
// a mark without a row would suppress a hint the model never saw).
// Best-effort throughout: a search or tracker blip is a missed hint,
// never a failed turn.
func (a *Agent) nudgeCheckinLine(ctx context.Context, us *store.UserStore, handle, convID, query, querySource string, threshold float64) (string, []string) {
	hits := a.relevanceNudge(ctx, us, handle, convID, query, threshold)
	if len(hits) == 0 {
		return "", nil
	}
	var seenSet map[string]bool
	if seen, serr := us.GetConversationNudgeSeen(convID); serr == nil {
		seenSet = make(map[string]bool, len(seen))
		for _, k := range seen {
			seenSet[k] = true
		}
	}
	fresh := make([]nudgeHit, 0, len(hits))
	for _, h := range hits {
		if !seenSet[h.key] {
			fresh = append(fresh, h)
		}
	}
	if len(fresh) == 0 {
		return "", nil
	}
	keys := make([]string, len(fresh))
	for i, h := range fresh {
		keys[i] = h.key
	}
	return renderNudge(querySource, fresh, threshold), keys
}
