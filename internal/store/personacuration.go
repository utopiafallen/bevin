package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Persona core Stage 3 (persona-design-core.md Section 8, Build
// order Stage 3): the curation proposal batch.
//
// The memory-curation task is the single writer of facet
// assignments and profile facets. It does not write them directly:
// it files proposals here. Every proposal is classified at filing
// time, from the store's own current state (never from a
// model-supplied "from" or widening flag):
//
//   - WIDENING proposals are queued as "pending" and applied only
//     when the user approves them on the profile page. Widening is:
//     a facet assignment that adds any facet to an entry; a
//     synonym rename or merge that would expose entries to a
//     persona allowing the new facet but not the old one; a
//     persona-definition edit that adds a facet or turns history
//     on.
//   - NARROWING proposals (facet removal, a rename/merge no
//     persona gains from, a persona edit that only removes facets
//     or turns history off) apply immediately as "auto_applied".
//     Expiry is the same shape: stripping a stale facet (one no
//     persona allows) is a removal, so it auto-applies.
//
// Nothing is ever deleted: memory consolidation still goes
// through supersede, and facet renames/merges rewrite the active
// entries' facet lists while the source vocabulary row is kept.

const (
	ProposalKindFacetAssignment = "facet_assignment"
	ProposalKindFacetRename     = "facet_rename"
	ProposalKindFacetMerge      = "facet_merge"
	ProposalKindPersonaEdit     = "persona_edit"

	ProposalStatusPending     = "pending"
	ProposalStatusApplied     = "applied"
	ProposalStatusAutoApplied = "auto_applied"
	ProposalStatusRejected    = "rejected"
)

// CurationProposalPayload is the proposal's shape. FromFacets /
// FromHistoryAllowed are filled by CreateCurationProposal from the
// store's current state at filing time (the stale check on apply
// compares against them); callers may pass them but they are
// overwritten.
type CurationProposalPayload struct {
	MemoryID           int64    `json:"memory_id,omitempty"`
	ProfileKey         string   `json:"profile_key,omitempty"`
	FromFacets         []string `json:"from_facets,omitempty"`
	ToFacets           []string `json:"to_facets,omitempty"`
	FromHistoryAllowed *bool    `json:"from_history_allowed,omitempty"`
	FromFacet          string   `json:"from_facet,omitempty"`
	ToFacet            string   `json:"to_facet,omitempty"`
	PersonaID          string   `json:"persona_id,omitempty"`
	Persona            *Persona `json:"persona,omitempty"`
	Reason             string   `json:"reason,omitempty"`
}

// CurationProposal is one row of a curation batch (P29, migration
// v38). BatchID groups a pass's proposals (the curation task's id
// when filed by the task; "" for direct store callers).
type CurationProposal struct {
	ID        int64                   `json:"id"`
	BatchID   string                  `json:"batch_id,omitempty"`
	Kind      string                  `json:"kind"`
	Target    string                  `json:"target"`
	Payload   CurationProposalPayload `json:"payload"`
	Widening  bool                    `json:"widening"`
	Status    string                  `json:"status"`
	CreatedAt string                  `json:"created_at"`
	DecidedAt string                  `json:"decided_at,omitempty"`
}

func facetListEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	aa, bb := SortedFacetList(a), SortedFacetList(b)
	for i := range aa {
		if aa[i] != bb[i] {
			return false
		}
	}
	return true
}

func facetContains(list []string, facet string) bool {
	for _, f := range list {
		if f == facet {
			return true
		}
	}
	return false
}

func (s *UserStore) currentProfileFacets(key string) ([]string, error) {
	entries, err := s.GetProfileEntries()
	if err != nil {
		return nil, err
	}
	for _, kv := range entries {
		if kv.Key == key {
			return append([]string(nil), kv.Facets...), nil
		}
	}
	return nil, ErrNotFound
}

// personaGainsFromRename reports whether some persona allows the
// target facet but not the source facet: renaming/merging the
// source into the target would expose source-facet entries to
// that persona — a widening.
func (s *UserStore) personaGainsFromRename(from, to string) (bool, error) {
	all, err := s.ListPersonas()
	if err != nil {
		return false, err
	}
	for _, p := range all {
		if facetContains(p.AllowedFacets, to) && !facetContains(p.AllowedFacets, from) {
			return true, nil
		}
	}
	return false, nil
}

// prepareProposal validates a proposal against current state,
// fills Payload.From* from that state, and classifies widening.
// It applies nothing.
func (s *UserStore) prepareProposal(kind string, p *CurationProposalPayload) (target string, widening bool, err error) {
	switch kind {
	case ProposalKindFacetAssignment:
		if (p.MemoryID != 0) == (p.ProfileKey != "") {
			return "", false, errors.New("facet_assignment needs exactly one of memory_id or profile_key")
		}
		to, verr := ValidateFacetList(p.ToFacets)
		if verr != nil {
			return "", false, verr
		}
		p.ToFacets = to
		var from []string
		if p.MemoryID != 0 {
			m, gerr := s.GetMemory(p.MemoryID)
			if gerr != nil {
				return "", false, gerr
			}
			from = append([]string(nil), m.Facets...)
			target = fmt.Sprintf("memory:%d", p.MemoryID)
		} else {
			f, gerr := s.currentProfileFacets(p.ProfileKey)
			if gerr != nil {
				return "", false, gerr
			}
			from = f
			target = "profile:" + p.ProfileKey
		}
		if facetListEqual(from, to) {
			return "", false, fmt.Errorf("facet_assignment for %s is a no change (already %v)", target, from)
		}
		p.FromFacets = from
		// Any added facet widens the entry's reach; removal-only is
		// narrowing (including stripping a stale facet).
		return target, !IsSubset(to, from), nil
	case ProposalKindFacetRename, ProposalKindFacetMerge:
		from, to := strings.TrimSpace(p.FromFacet), strings.TrimSpace(p.ToFacet)
		if from == "" || to == "" || from == to {
			return "", false, errors.New("facet rename/merge needs distinct non-empty from_facet and to_facet")
		}
		p.FromFacet, p.ToFacet = from, to
		if _, gerr := s.GetFacet(from); gerr != nil {
			return "", false, fmt.Errorf("source facet %q is not in the vocabulary: %w", from, gerr)
		}
		if kind == ProposalKindFacetRename {
			if _, gerr := s.GetFacet(to); gerr == nil {
				return "", false, fmt.Errorf("target facet %q already exists in the vocabulary — use a facet_merge, not a rename", to)
			}
		} else {
			if _, gerr := s.GetFacet(to); gerr != nil {
				return "", false, fmt.Errorf("merge target facet %q is not in the vocabulary: %w", to, gerr)
			}
		}
		gains, gerr := s.personaGainsFromRename(from, to)
		if gerr != nil {
			return "", false, gerr
		}
		return fmt.Sprintf("facet:%s->%s", from, to), gains, nil
	case ProposalKindPersonaEdit:
		if p.Persona == nil || strings.TrimSpace(p.PersonaID) == "" {
			return "", false, errors.New("persona_edit needs persona_id and a proposed persona definition")
		}
		cur, gerr := s.GetPersona(p.PersonaID)
		if gerr != nil {
			return "", false, gerr
		}
		prop := *p.Persona
		prop.ID = cur.ID
		prop.Name = strings.TrimSpace(prop.Name)
		if prop.Name == "" {
			return "", false, errors.New("persona_edit needs a non-empty name")
		}
		// A persona's allowed list is uncapped (Section 8a).
		to := NormalizeFacetList(prop.AllowedFacets)
		prop.AllowedFacets = to
		*p.Persona = prop
		if prop.Name == cur.Name && facetListEqual(to, cur.AllowedFacets) && prop.HistoryAllowed == cur.HistoryAllowed && prop.Style == cur.Style && prop.Autonomy == cur.Autonomy {
			return "", false, fmt.Errorf("persona_edit for %q is a no change", cur.Name)
		}
		p.FromFacets = append([]string(nil), cur.AllowedFacets...)
		h := cur.HistoryAllowed
		p.FromHistoryAllowed = &h
		addsFacet := !IsSubset(to, cur.AllowedFacets)
		historyWidens := !cur.HistoryAllowed && prop.HistoryAllowed
		return "persona:" + cur.ID, addsFacet || historyWidens, nil
	}
	return "", false, fmt.Errorf("unknown proposal kind %q", kind)
}

// replaceFacetInEntries rewrites from->to in every active memory
// and profile entry (dedup, order preserved). Superseded memories
// keep their original facets — the audit trail is never rewritten.
// The source vocabulary row is kept (no deletion).
func (s *UserStore) replaceFacetInEntries(from, to string) error {
	replace := func(list []string) ([]string, bool) {
		changed := false
		seen := map[string]bool{}
		out := []string{}
		for _, f := range list {
			if f == from {
				f = to
				changed = true
			}
			if !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
		return out, changed
	}
	mems, err := s.ListActiveMemories()
	if err != nil {
		return err
	}
	for _, m := range mems {
		if out, changed := replace(m.Facets); changed {
			if err := s.SetMemoryFacets(m.ID, out); err != nil {
				return err
			}
		}
	}
	entries, err := s.GetProfileEntries()
	if err != nil {
		return err
	}
	for _, kv := range entries {
		if out, changed := replace(kv.Facets); changed {
			if err := s.SetProfileFacets(kv.Key, out); err != nil {
				return err
			}
		}
	}
	return nil
}

// ensureAndMaybeApprove records facets in the vocabulary (idempotent,
// unapproved on first sight) and, when approve is set, approves
// them — the user-approved widening path.
func (s *UserStore) ensureAndMaybeApprove(facets []string, approve bool) error {
	for _, f := range facets {
		if _, err := s.EnsureFacet(f, false); err != nil {
			return err
		}
		if approve {
			if err := s.ApproveFacet(f); err != nil {
				return err
			}
		}
	}
	return nil
}

// applyProposal applies a prepared proposal. approve reports the
// user-approved path (widening approval also approves new facets
// in the vocabulary).
func (s *UserStore) applyProposal(p *CurationProposal, approve bool) error {
	pl := p.Payload
	switch p.Kind {
	case ProposalKindFacetAssignment:
		var from []string
		var err error
		if pl.MemoryID != 0 {
			m, gerr := s.GetMemory(pl.MemoryID)
			if gerr != nil {
				return gerr
			}
			from = m.Facets
		} else {
			from, err = s.currentProfileFacets(pl.ProfileKey)
			if err != nil {
				return err
			}
		}
		if !facetListEqual(from, pl.FromFacets) {
			return fmt.Errorf("stale %s proposal: %s now has facets %v (proposed from %v) — re-propose against current state", p.Kind, p.Target, from, pl.FromFacets)
		}
		if pl.MemoryID != 0 {
			err = s.SetMemoryFacets(pl.MemoryID, pl.ToFacets)
		} else {
			err = s.SetProfileFacets(pl.ProfileKey, pl.ToFacets)
		}
		if err != nil {
			return err
		}
		return s.ensureAndMaybeApprove(pl.ToFacets, approve)
	case ProposalKindFacetRename:
		if err := s.ensureAndMaybeApprove([]string{pl.ToFacet}, approve); err != nil {
			return err
		}
		return s.replaceFacetInEntries(pl.FromFacet, pl.ToFacet)
	case ProposalKindFacetMerge:
		if err := s.ensureAndMaybeApprove([]string{pl.ToFacet}, approve); err != nil {
			return err
		}
		return s.replaceFacetInEntries(pl.FromFacet, pl.ToFacet)
	case ProposalKindPersonaEdit:
		cur, err := s.GetPersona(pl.PersonaID)
		if err != nil {
			return err
		}
		if !facetListEqual(cur.AllowedFacets, pl.FromFacets) {
			return fmt.Errorf("stale persona_edit proposal: %q now has facets %v (proposed from %v) — re-propose against current state", cur.Name, cur.AllowedFacets, pl.FromFacets)
		}
		// A user-approved widening approves its facets FIRST: UpdatePersona
		// (Section 8a) rejects facets outside the approved vocabulary, and
		// the approval is exactly what puts them in it. Narrowing edits
		// carry only facets the persona already allowed, so they pass
		// without new approvals.
		if approve {
			if err := s.ensureAndMaybeApprove(pl.Persona.AllowedFacets, true); err != nil {
				return err
			}
		}
		if _, err := s.UpdatePersona(pl.PersonaID, pl.Persona.Name, pl.Persona.AllowedFacets, pl.Persona.HistoryAllowed, pl.Persona.Style, pl.Persona.Autonomy); err != nil {
			return err
		}
		return s.ensureAndMaybeApprove(pl.Persona.AllowedFacets, approve)
	}
	return fmt.Errorf("unknown proposal kind %q", p.Kind)
}

// CreateCurationProposal files a proposal. Narrowing proposals
// apply immediately (status auto_applied); widening proposals are
// queued (status pending) and apply only via ApproveProposal.
// The store, not the caller, fills From* and classifies widening.
func (s *UserStore) CreateCurationProposal(batchID, kind string, payload CurationProposalPayload) (*CurationProposal, error) {
	target, widening, err := s.prepareProposal(kind, &payload)
	if err != nil {
		return nil, err
	}
	now := nowUTC()
	p := &CurationProposal{
		BatchID: strings.TrimSpace(batchID), Kind: kind, Target: target,
		Payload: payload, Widening: widening, CreatedAt: now,
	}
	if !widening {
		if err := s.applyProposal(p, false); err != nil {
			return nil, err
		}
		p.Status = ProposalStatusAutoApplied
		p.DecidedAt = now
	} else {
		p.Status = ProposalStatusPending
	}
	raw, _ := json.Marshal(payload)
	res, err := s.db.Exec(`INSERT INTO persona_curation_proposals (batch_id, kind, target, payload, widening, status, created_at, decided_at) VALUES (?,?,?,?,?,?,?,?)`,
		p.BatchID, p.Kind, p.Target, string(raw), boolInt(p.Widening), p.Status, p.CreatedAt, nullIfEmpty(p.DecidedAt))
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	p.ID = id
	return p, nil
}

func nullIfEmpty(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func (s *UserStore) scanProposal(rs interface{ Scan(...any) error }, p *CurationProposal) error {
	var raw, decided sql.NullString
	var widening int
	if err := rs.Scan(&p.ID, &p.BatchID, &p.Kind, &p.Target, &raw, &widening, &p.Status, &p.CreatedAt, &decided); err != nil {
		return err
	}
	p.Widening = widening != 0
	if decided.Valid {
		p.DecidedAt = decided.String
	}
	if raw.Valid && raw.String != "" {
		_ = json.Unmarshal([]byte(raw.String), &p.Payload)
	}
	return nil
}

func (s *UserStore) GetCurationProposal(id int64) (*CurationProposal, error) {
	p := &CurationProposal{}
	err := s.scanProposal(s.db.QueryRow(`SELECT id, batch_id, kind, target, payload, widening, status, created_at, decided_at FROM persona_curation_proposals WHERE id = ?`, id), p)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return p, nil
}

// ListCurationProposals returns proposals in filing order; a
// non-empty status filters to that status.
func (s *UserStore) ListCurationProposals(status string) ([]CurationProposal, error) {
	q := `SELECT id, batch_id, kind, target, payload, widening, status, created_at, decided_at FROM persona_curation_proposals`
	var args []any
	if strings.TrimSpace(status) != "" {
		q += ` WHERE status = ?`
		args = append(args, strings.TrimSpace(status))
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CurationProposal
	for rows.Next() {
		var p CurationProposal
		if err := s.scanProposal(rows, &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if out == nil {
		out = []CurationProposal{}
	}
	return out, rows.Err()
}

// ListPendingCurationProposals is the profile page's pending-approval
// batch: widening proposals awaiting the user.
func (s *UserStore) ListPendingCurationProposals() ([]CurationProposal, error) {
	return s.ListCurationProposals(ProposalStatusPending)
}

// CountPendingCurationProposals counts the pending-approval batch
// (widening proposals awaiting the user) without materialising it:
// the rail notification dot only needs the number.
func (s *UserStore) CountPendingCurationProposals() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM persona_curation_proposals WHERE status = ?`, ProposalStatusPending).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// ApproveProposal applies a pending (widening) proposal — the
// user's approval on the profile page is the widening gate.
func (s *UserStore) ApproveProposal(id int64) (*CurationProposal, error) {
	p, err := s.GetCurationProposal(id)
	if err != nil {
		return nil, err
	}
	if p.Status != ProposalStatusPending {
		return nil, fmt.Errorf("proposal %d is %s, not pending", id, p.Status)
	}
	if err := s.applyProposal(p, true); err != nil {
		return nil, err
	}
	now := nowUTC()
	if _, err := s.db.Exec(`UPDATE persona_curation_proposals SET status = ?, decided_at = ? WHERE id = ?`, ProposalStatusApplied, now, id); err != nil {
		return nil, err
	}
	p.Status = ProposalStatusApplied
	p.DecidedAt = now
	return p, nil
}

// RejectProposal marks a pending proposal rejected (no apply).
func (s *UserStore) RejectProposal(id int64) (*CurationProposal, error) {
	p, err := s.GetCurationProposal(id)
	if err != nil {
		return nil, err
	}
	if p.Status != ProposalStatusPending {
		return nil, fmt.Errorf("proposal %d is %s, not pending", id, p.Status)
	}
	now := nowUTC()
	if _, err := s.db.Exec(`UPDATE persona_curation_proposals SET status = ?, decided_at = ? WHERE id = ?`, ProposalStatusRejected, now, id); err != nil {
		return nil, err
	}
	p.Status = ProposalStatusRejected
	p.DecidedAt = now
	return p, nil
}

// ListStaleFacets returns facets that appear on active memories
// or profile entries but are allowed by no persona: such entries
// are hidden under every non-core persona, so stripping the
// facet is pure narrowing — curation proposes it as a
// facet_assignment removal, which auto-applies.
func (s *UserStore) ListStaleFacets() ([]string, error) {
	personas, err := s.ListPersonas()
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, p := range personas {
		for _, f := range p.AllowedFacets {
			allowed[f] = true
		}
	}
	used := map[string]bool{}
	mems, err := s.ListActiveMemories()
	if err != nil {
		return nil, err
	}
	for _, m := range mems {
		for _, f := range m.Facets {
			used[f] = true
		}
	}
	entries, err := s.GetProfileEntries()
	if err != nil {
		return nil, err
	}
	for _, kv := range entries {
		for _, f := range kv.Facets {
			used[f] = true
		}
	}
	out := []string{}
	for f := range used {
		if !allowed[f] {
			out = append(out, f)
		}
	}
	// Deterministic order: sort by name (map iteration is random).
	sort.Strings(out)
	return out, nil
}
