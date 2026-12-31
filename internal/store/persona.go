package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Persona core Stage 1 (persona-design-core.md Sections 3, 6, 9 Stage 1):
// the disclosure schema and the strict-inclusion visibility rule. A
// persona is strictly about the user: an allowed-facet ceiling plus a
// cross-conversation history flag (style/autonomy are soft guidance
// carried on the snapshot, never gates). Core is a built-in locked
// constant, not a row: all facets, history on.

// CorePersonaID is the built-in persona's id. Conversations created
// before personas existed (and every Stage 1 creation) carry it.
const CorePersonaID = "core"

// RestrictedPersonaID is the built-in job default's id (persona core
// Stage 2, Section 10): history off, no facets allowed. It is a
// constant, not a row, and no job ever runs under core instead.
const RestrictedPersonaID = "restricted"

// MaxFacetList is the cap on an entry's facet list (memory facets,
// profile KV facets, workspace tags): at most three.
const MaxFacetList = 3

// Persona is a P27 row. Core is not a row (see CorePersona).
type Persona struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	AllowedFacets  []string `json:"allowed_facets"`
	HistoryAllowed bool     `json:"history_allowed"`
	Style          string   `json:"style"`
	Autonomy       string   `json:"autonomy"`
	CreatedAt      string   `json:"created_at"`
	UpdatedAt      string   `json:"updated_at"`
}

// Facet is a P28 vocabulary row. Model-invented facets land
// unapproved (fail-closed); curation proposes, the user approves.
type Facet struct {
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
	Approved  bool   `json:"approved"`
}

// OverlaySnapshot is the overlay resolution pinned into a
// conversation's persona_snapshot (Section 2: one base, one overlay,
// intersection computed and pinned at activation). Stage 1 carries the
// shape; job-spawn overlay resolution lands with Stage 2.
type OverlaySnapshot struct {
	PersonaID        string   `json:"persona_id,omitempty"`
	AllowedFacets    []string `json:"allowed_facets,omitempty"`
	HistoryAllowed   *bool    `json:"history_allowed,omitempty"`
	Style            string   `json:"style,omitempty"`
	Autonomy         string   `json:"autonomy,omitempty"`
	TaskInstructions string   `json:"task_instructions,omitempty"`
}

// PersonaSnapshot is the frozen persona resolution stored on a
// conversation (persona_snapshot JSON). It is written at creation and
// never re-read from the persona row: editing a persona definition
// affects only future conversations. Core is represented explicitly:
// AllowedFacets is meaningless (all) when Core is true.
type PersonaSnapshot struct {
	PersonaID      string           `json:"persona_id"`
	BasePersonaID  string           `json:"base_persona_id,omitempty"`
	Name           string           `json:"name,omitempty"`
	Core           bool             `json:"core"`
	AllowedFacets  []string         `json:"allowed_facets,omitempty"`
	HistoryAllowed bool             `json:"history_allowed"`
	Style          string           `json:"style,omitempty"`
	Autonomy       string           `json:"autonomy,omitempty"`
	Version        int              `json:"version"`
	Overlay        *OverlaySnapshot `json:"overlay,omitempty"`
}

// CorePersona returns the built-in locked persona: all facets allowed,
// cross-conversation history on. It is a constant, not a row.
func CorePersona() Persona {
	return Persona{ID: CorePersonaID, Name: "Core", HistoryAllowed: true}
}

// CoreSnapshot returns the frozen snapshot every default conversation
// is created with.
func CoreSnapshot() PersonaSnapshot {
	return PersonaSnapshot{PersonaID: CorePersonaID, Name: "Core", Core: true, HistoryAllowed: true, Version: 1}
}

// RestrictedPersona returns the built-in job default: history off,
// minimal disclosure (no facets allowed). It is a constant, not a row.
func RestrictedPersona() Persona {
	return Persona{ID: RestrictedPersonaID, Name: "Restricted", HistoryAllowed: false}
}

// RestrictedSnapshot returns the frozen snapshot every autonomous job
// is created with unless a named, confirmed persona replaces it
// (Section 10: no job ever runs under core).
func RestrictedSnapshot() PersonaSnapshot {
	return PersonaSnapshot{PersonaID: RestrictedPersonaID, Name: "Restricted", HistoryAllowed: false, Version: 1}
}

// IsRestricted reports whether the snapshot is the built-in job
// default. Nil is core, not restricted.
func (s *PersonaSnapshot) IsRestricted() bool {
	return s != nil && !s.Core && s.PersonaID == RestrictedPersonaID
}

// BeyondRestricted reports whether the snapshot discloses more than
// the restricted default: any allowed facet or cross-conversation
// history. Core is beyond restricted by definition.
func (s *PersonaSnapshot) BeyondRestricted() bool {
	if s == nil {
		return true
	}
	return s.IsCore() || len(s.AllowedFacets) > 0 || s.HistoryAllowed
}

// MostRestrictiveSnapshot picks the most restrictive persona from a
// list (Section 7 multi-party default): fewest allowed facets, then
// history off over history on, then name/id for determinism. An
// empty list resolves to the restricted default — never core.
func MostRestrictiveSnapshot(personas []Persona) PersonaSnapshot {
	if len(personas) == 0 {
		return RestrictedSnapshot()
	}
	best := personas[0]
	for _, p := range personas[1:] {
		if len(p.AllowedFacets) < len(best.AllowedFacets) ||
			(len(p.AllowedFacets) == len(best.AllowedFacets) && !p.HistoryAllowed && best.HistoryAllowed) ||
			(len(p.AllowedFacets) == len(best.AllowedFacets) && p.HistoryAllowed == best.HistoryAllowed && (p.Name < best.Name || (p.Name == best.Name && p.ID < best.ID))) {
			best = p
		}
	}
	return SnapshotFromPersona(best)
}

// IsCore reports whether the snapshot is the built-in core persona. A
// nil snapshot (no persona context — a legacy caller) is core: the
// pre-persona behaviour, everything visible.
func (s *PersonaSnapshot) IsCore() bool {
	return s == nil || s.Core || s.PersonaID == CorePersonaID
}

// HistoryOK reports whether cross-conversation history is allowed.
// Nil (legacy) is core, hence allowed.
func (s *PersonaSnapshot) HistoryOK() bool {
	return s == nil || s.HistoryAllowed
}

// Allows reports strict inclusion: an entry's facet set is visible
// iff it is non-empty and a subset of the snapshot's allowed facets.
// Unfaceted entries are hidden under every non-core persona
// (fail-closed). Core sees everything, including unfaceted entries.
func (s *PersonaSnapshot) Allows(facets []string) bool {
	if s == nil || s.IsCore() {
		return true
	}
	if len(facets) == 0 {
		return false
	}
	allowed := make(map[string]bool, len(s.AllowedFacets))
	for _, f := range s.AllowedFacets {
		allowed[f] = true
	}
	for _, f := range facets {
		if !allowed[f] {
			return false
		}
	}
	return true
}

// FacetsVisible is the package-level strict-inclusion check used by
// the search/nudge/profile legs.
func FacetsVisible(facets []string, snap *PersonaSnapshot) bool {
	return snap.Allows(facets)
}

// WorkspaceTagsVisible gates the workspace-file / workspace legs:
// a workspace's tags must be a subset of the allowed facets, and an
// untagged workspace is core-only (Section 3). Core sees all.
func WorkspaceTagsVisible(tags []string, snap *PersonaSnapshot) bool {
	if snap == nil || snap.IsCore() {
		return true
	}
	if len(tags) == 0 {
		return false
	}
	return snap.Allows(tags)
}

// NormalizeFacetList normalizes a facet list: trims, drops empties,
// dedupes (first occurrence wins). No cap — used for persona
// allowed-facet lists, which may enable any number of facets
// (Section 3/8a: the <=3 cap is on facets attached to an entry,
// never on a persona's allowed list).
func NormalizeFacetList(facets []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, f := range facets {
		f = strings.TrimSpace(f)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

// ValidateFacetList normalizes an ENTRY facet list (memory, profile
// KV, workspace tags) and enforces the <=3 cap on facets attached
// to taggable data. An empty result is valid (unfaceted). Persona
// allowed lists must use NormalizeFacetList instead.
func ValidateFacetList(facets []string) ([]string, error) {
	out := NormalizeFacetList(facets)
	if len(out) > MaxFacetList {
		return nil, fmt.Errorf("facet list has %d entries, max %d", len(out), MaxFacetList)
	}
	return out, nil
}

// MarshalFacetList encodes a validated facet list as JSON ("[]" when
// empty, never an empty string).
func MarshalFacetList(facets []string) string {
	if len(facets) == 0 {
		return "[]"
	}
	b, err := json.Marshal(facets)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// ParseFacetList decodes a stored facet-list JSON column. An empty
// string and invalid JSON decode as nil (unfaceted, fail-closed
// under non-core).
func ParseFacetList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

// MarshalSnapshot encodes a snapshot for the conversation row.
func MarshalSnapshot(snap PersonaSnapshot) string {
	b, err := json.Marshal(snap)
	if err != nil {
		return ""
	}
	return string(b)
}

// ParseSnapshot decodes a stored persona_snapshot. An empty value
// (a pre-persona row) is the core snapshot. Corrupt JSON fails
// closed: a non-core snapshot with no allowed facets and history off.
func ParseSnapshot(raw string) (*PersonaSnapshot, error) {
	if strings.TrimSpace(raw) == "" {
		s := CoreSnapshot()
		return &s, nil
	}
	var snap PersonaSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return &PersonaSnapshot{PersonaID: "", HistoryAllowed: false}, err
	}
	return &snap, nil
}

// Snapshot returns the conversation's frozen persona snapshot,
// parsed. Empty/corrupt values resolve per ParseSnapshot (empty =
// core; corrupt = fail-closed non-core).
func (c *Conversation) Snapshot() *PersonaSnapshot {
	snap, _ := ParseSnapshot(c.PersonaSnapshot)
	return snap
}

// SnapshotFromPersona builds a frozen snapshot from a persona row.
// Core rows are never stored, so any row here is non-core.
func SnapshotFromPersona(p Persona) PersonaSnapshot {
	return PersonaSnapshot{
		PersonaID:      p.ID,
		BasePersonaID:  p.ID,
		Name:           p.Name,
		AllowedFacets:  p.AllowedFacets,
		HistoryAllowed: p.HistoryAllowed,
		Style:          p.Style,
		Autonomy:       p.Autonomy,
		Version:        1,
	}
}

// ---- P27 persona rows ----

// validateApprovedFacets rejects facets that are not in the P28
// approved vocabulary (Section 8a): a persona's disclosure ceiling
// may only name facets the user has approved. The error names every
// unapproved facet so the editor / persona_define can report them.
// An empty list is valid (nothing beyond the current conversation).
func (s *UserStore) validateApprovedFacets(facets []string) error {
	if len(facets) == 0 {
		return nil
	}
	rows, err := s.db.Query(`SELECT name FROM facets WHERE approved = 1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	approved := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		approved[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var bad []string
	for _, f := range facets {
		if !approved[f] {
			bad = append(bad, fmt.Sprintf("%q", f))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("unapproved facets (not in the approved vocabulary): %s", strings.Join(bad, ", "))
	}
	return nil
}

func (s *UserStore) CreatePersona(name string, allowedFacets []string, historyAllowed bool, style, autonomy string) (*Persona, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("persona name is required")
	}
	// A persona's allowed list is uncapped (NormalizeFacetList, not
	// ValidateFacetList's entry cap); only approval is enforced.
	facets := NormalizeFacetList(allowedFacets)
	if err := s.validateApprovedFacets(facets); err != nil {
		return nil, err
	}
	id := newID()
	now := nowUTC()
	if _, err := s.db.Exec(
		`INSERT INTO personas (id, name, allowed_facets, history_allowed, style, autonomy, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?)`,
		id, name, MarshalFacetList(facets), boolInt(historyAllowed), strings.TrimSpace(style), strings.TrimSpace(autonomy), now, now); err != nil {
		return nil, err
	}
	return &Persona{ID: id, Name: name, AllowedFacets: facets, HistoryAllowed: historyAllowed, Style: strings.TrimSpace(style), Autonomy: strings.TrimSpace(autonomy), CreatedAt: now, UpdatedAt: now}, nil
}

// UpdatePersona edits a persona definition. Built-in personas (core,
// restricted) are not rows and refuse edits. Editing affects only
// future conversations/jobs: existing conversations keep their frozen
// snapshot (Section 7).
func (s *UserStore) UpdatePersona(id string, name string, allowedFacets []string, historyAllowed bool, style, autonomy string) (*Persona, error) {
	if id == CorePersonaID || id == RestrictedPersonaID {
		return nil, fmt.Errorf("persona %q is built-in and not editable", id)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("persona name is required")
	}
	facets := NormalizeFacetList(allowedFacets)
	if err := s.validateApprovedFacets(facets); err != nil {
		return nil, err
	}
	now := nowUTC()
	res, err := s.db.Exec(
		`UPDATE personas SET name = ?, allowed_facets = ?, history_allowed = ?, style = ?, autonomy = ?, updated_at = ? WHERE id = ?`,
		name, MarshalFacetList(facets), boolInt(historyAllowed), strings.TrimSpace(style), strings.TrimSpace(autonomy), now, id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return s.GetPersona(id)
}

func (s *UserStore) GetPersona(id string) (*Persona, error) {
	var p Persona
	var facetsRaw string
	var hist int
	err := s.db.QueryRow(`SELECT id, name, allowed_facets, history_allowed, style, autonomy, created_at, updated_at FROM personas WHERE id = ?`, id).
		Scan(&p.ID, &p.Name, &facetsRaw, &hist, &p.Style, &p.Autonomy, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p.AllowedFacets = ParseFacetList(facetsRaw)
	p.HistoryAllowed = hist != 0
	return &p, nil
}

func (s *UserStore) ListPersonas() ([]Persona, error) {
	rows, err := s.db.Query(`SELECT id, name, allowed_facets, history_allowed, style, autonomy, created_at, updated_at FROM personas ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Persona
	for rows.Next() {
		var p Persona
		var facetsRaw string
		var hist int
		if err := rows.Scan(&p.ID, &p.Name, &facetsRaw, &hist, &p.Style, &p.Autonomy, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		p.AllowedFacets = ParseFacetList(facetsRaw)
		p.HistoryAllowed = hist != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---- P28 facet vocabulary ----

// EnsureFacet records a facet name in the vocabulary (idempotent).
// Model-invented facets land unapproved; approved=true records an
// already-approved name. Returns the row.
func (s *UserStore) EnsureFacet(name string, approved bool) (*Facet, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("facet name is required")
	}
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO facets (name, created_at, approved) VALUES (?,?,?)`, name, nowUTC(), boolInt(approved)); err != nil {
		return nil, err
	}
	return s.GetFacet(name)
}

func (s *UserStore) GetFacet(name string) (*Facet, error) {
	var f Facet
	var ap int
	err := s.db.QueryRow(`SELECT name, created_at, approved FROM facets WHERE name = ?`, name).Scan(&f.Name, &f.CreatedAt, &ap)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	f.Approved = ap != 0
	return &f, nil
}

func (s *UserStore) ListFacets() ([]Facet, error) {
	rows, err := s.db.Query(`SELECT name, created_at, approved FROM facets ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Facet{}
	for rows.Next() {
		var f Facet
		var ap int
		if err := rows.Scan(&f.Name, &f.CreatedAt, &ap); err != nil {
			return nil, err
		}
		f.Approved = ap != 0
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListApprovedFacets returns only the approved P28 vocabulary rows.
// (The editor's combobox and GET /api/facets use ListFacets: pending
// facets are listed and selectable, and saving approves them.)
func (s *UserStore) ListApprovedFacets() ([]Facet, error) {
	rows, err := s.db.Query(`SELECT name, created_at, approved FROM facets WHERE approved = 1 ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Facet
	for rows.Next() {
		var f Facet
		var ap int
		if err := rows.Scan(&f.Name, &f.CreatedAt, &ap); err != nil {
			return nil, err
		}
		f.Approved = ap != 0
		out = append(out, f)
	}
	if out == nil {
		out = []Facet{}
	}
	return out, rows.Err()
}

// ApproveFacet marks a vocabulary facet approved (widening is
// user-approved — Section 8; Stage 1 only provides the row write).
func (s *UserStore) ApproveFacet(name string) error {
	res, err := s.db.Exec(`UPDATE facets SET approved = 1 WHERE name = ?`, strings.TrimSpace(name))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
