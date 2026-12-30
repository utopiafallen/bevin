package store

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"
)

// Persona core Stage 3 (persona-design-core.md Sections 2, 6, 9
// Stage 3): overlays.
//
// An overlay is a job-scoped narrowing layer on a base persona. It
// may only narrow: a facet subset, history true->false, stricter
// autonomy prose, a style override, and task instructions as
// guidance only. It carries no action grants (there is no field for
// tools, recipients, or thresholds — Section 1/5: personas never
// add action configuration). No overlay chains: one base, one
// overlay. Resolution is intersection, computed once and pinned
// with the job's spawn (the resolved snapshot is stored on the task
// row and frozen into its conversation at dispatch).
//
// Resolution is clamping, not trusting: an overlay that asks for a
// facet outside the base, or history on when the base has it off,
// resolves to the base's narrower value. An overlay therefore can
// never widen its base, whatever it asks for.

// OverlayDefinition is the overlay as declared at job definition
// time (before resolution against a base). FacetsSet distinguishes
// "no facet subset declared — inherit the base's" from "an explicit
// subset, possibly empty". HistoryAllowed is a pointer for the
// same reason: nil inherits the base's flag, false narrows it,
// true is clamped to the base's flag.
type OverlayDefinition struct {
	BasePersonaID    string   `json:"base_persona_id,omitempty"`
	AllowedFacets    []string `json:"allowed_facets,omitempty"`
	FacetsSet        bool     `json:"facets_set,omitempty"`
	HistoryAllowed   *bool    `json:"history_allowed,omitempty"`
	Style            string   `json:"style,omitempty"`
	Autonomy         string   `json:"autonomy,omitempty"`
	TaskInstructions string   `json:"task_instructions,omitempty"`
}

// Validate checks an overlay definition's shape (not its base).
// An overlay's AllowedFacets is a subset of a persona's allowed
// list, which is uncapped (Section 8a) — there is no shape error
// left to reject; resolution clamps against the base.
func (d OverlayDefinition) Validate() error {
	return nil
}

// ResolveOverlay intersects a base snapshot with an overlay
// definition. The result is a new snapshot: same PersonaID /
// BasePersonaID / Name / Version as the base, with AllowedFacets
// intersected, history narrowed, style/autonomy overridden when
// the overlay declares them, and the overlay pinned in the
// Overlay field. The base snapshot is not mutated. A base that
// already carries an overlay (a chain) and a core base are
// refused: overlays layer on a real (named or restricted)
// persona, one deep.
func ResolveOverlay(base PersonaSnapshot, def OverlayDefinition) (PersonaSnapshot, error) {
	if base.Overlay != nil {
		return PersonaSnapshot{}, errors.New("overlay chains are not allowed: the base already carries an overlay")
	}
	if base.IsCore() {
		return PersonaSnapshot{}, errors.New("an overlay may not layer on the core persona")
	}
	if err := def.Validate(); err != nil {
		return PersonaSnapshot{}, err
	}
	// Facets: intersection when a subset is declared, else the base's.
	allowed := base.AllowedFacets
	if def.FacetsSet {
		inBase := make(map[string]bool, len(base.AllowedFacets))
		for _, f := range base.AllowedFacets {
			inBase[f] = true
		}
		seen := map[string]bool{}
		intersected := []string{}
		for _, f := range def.AllowedFacets {
			f = strings.TrimSpace(f)
			if f == "" || seen[f] || !inBase[f] {
				continue // outside the base: clamped away, never widening
			}
			seen[f] = true
			intersected = append(intersected, f)
		}
		allowed = intersected
	}
	// History: only ever narrows. true on the overlay clamps to the
	// base's flag; false narrows a true base; nil inherits.
	history := base.HistoryAllowed
	if def.HistoryAllowed != nil && !*def.HistoryAllowed {
		history = false
	}
	out := base
	out.AllowedFacets = allowed
	out.HistoryAllowed = history
	if strings.TrimSpace(def.Style) != "" {
		out.Style = strings.TrimSpace(def.Style)
	}
	if strings.TrimSpace(def.Autonomy) != "" {
		out.Autonomy = strings.TrimSpace(def.Autonomy)
	}
	ov := &OverlaySnapshot{
		PersonaID:        base.PersonaID,
		AllowedFacets:    allowed,
		TaskInstructions: strings.TrimSpace(def.TaskInstructions),
	}
	// Record the overlay's history request as resolved (clamped),
	// so the pinned snapshot shows the effective flag, not the ask.
	h := history
	ov.HistoryAllowed = &h
	if strings.TrimSpace(def.Style) != "" {
		ov.Style = strings.TrimSpace(def.Style)
	}
	if strings.TrimSpace(def.Autonomy) != "" {
		ov.Autonomy = strings.TrimSpace(def.Autonomy)
	}
	out.Overlay = ov
	return out, nil
}

// OverlayExpired reports whether a task's overlay has expired: an
// overlay is pinned to its job's spawn and lives only in that
// job's frozen conversation snapshot. Once the job is terminal
// (done/blocked/canceled) the overlay is dead — no future spawn
// may reuse it, and a new spawn without an overlay declaration
// carries none. A non-terminal task's overlay is still live.
func OverlayExpired(state string) bool {
	switch state {
	case "done", "blocked", "canceled":
		return true
	}
	return false
}

// IsSubset reports whether every element of sub appears in sup.
func IsSubset(sub, sup []string) bool {
	inSup := make(map[string]bool, len(sup))
	for _, f := range sup {
		inSup[f] = true
	}
	for _, f := range sub {
		if !inSup[f] {
			return false
		}
	}
	return true
}

// SortedFacetList returns a sorted copy (comparison helper for
// classification and tests).
func SortedFacetList(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// MarshalOverlayDefinition encodes an overlay definition for a
// cron job's action config. An empty definition encodes as "".
func MarshalOverlayDefinition(d *OverlayDefinition) string {
	if d == nil {
		return ""
	}
	if d.BasePersonaID == "" && !d.FacetsSet && d.HistoryAllowed == nil && d.Style == "" && d.Autonomy == "" && d.TaskInstructions == "" && len(d.AllowedFacets) == 0 {
		return ""
	}
	b, err := json.Marshal(d)
	if err != nil {
		return ""
	}
	return string(b)
}
