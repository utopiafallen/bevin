package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/utopiafallen/bevin/internal/store"
)

// Persona core Stage 3 (persona-design-core.md Section 8): the
// curation task's facet surface.
//
// The curation task is the single writer of facet assignments and
// profile facets. It writes through facet_propose only, which
// files a proposal with the store: widening proposals queue for
// the user's approval on the profile page, narrowing ones apply
// immediately. The tool is offered ONLY in the curation task's
// conversation (wireTools) and the executor refuses every other
// conversation, exactly like set_profile — no mid-conversation
// path can bypass the approval gate or the single-writer rule.

func (a *Agent) ProposeCurationChange(handle, batchID, kind string, payload store.CurationProposalPayload) (*store.CurationProposal, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	return us.CreateCurationProposal(batchID, kind, payload)
}

// ListPendingCurationProposals returns the pending-approval batch
// for the profile page.
func (a *Agent) ListPendingCurationProposals(handle string) ([]store.CurationProposal, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	return us.ListPendingCurationProposals()
}

// CountPendingCurationProposals returns how many widening
// proposals await the user's approval — the rail notification
// dot's count.
func (a *Agent) CountPendingCurationProposals(handle string) (int, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return 0, err
	}
	return us.CountPendingCurationProposals()
}

// ApproveCurationProposal applies a pending widening proposal —
// the user's approval is the widening gate.
func (a *Agent) ApproveCurationProposal(handle string, id int64) (*store.CurationProposal, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	return us.ApproveProposal(id)
}

// RejectCurationProposal marks a pending proposal rejected.
func (a *Agent) RejectCurationProposal(handle string, id int64) (*store.CurationProposal, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	return us.RejectProposal(id)
}

// StaleFacets lists facets on active entries that no persona
// allows (the expiry candidates for the curation pass).
func (a *Agent) StaleFacets(handle string) ([]string, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	return us.ListStaleFacets()
}

func registerFacetProposeTool(r *ToolRegistry, a *Agent) error {
	return r.Register(Tool{
		Name:        "facet_propose",
		Description: "Propose a facet change as part of memory curation (only available in the memory-curation task). Kinds: facet_assignment (memory_id or profile_key + to_facets — re-facet one entry), facet_rename (from_facet -> to_facet, a synonym; the target must be new), facet_merge (from_facet -> to_facet, both existing vocabulary facets), persona_edit (persona_id + persona definition). WIDENING proposals — adding any facet to an entry, a rename/merge that exposes entries to a persona allowing the new facet but not the old, a persona edit adding facets or turning history on — are queued for the user's approval on the profile page and do NOT apply yet. NARROWING proposals (removing facets, incl. stale facets no persona allows) apply immediately. Never invent a widening directly: propose it and report that it is pending.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"kind":        map[string]any{"type": "string", "enum": []string{"facet_assignment", "facet_rename", "facet_merge", "persona_edit"}, "description": "the proposal kind"},
				"batch_id":    map[string]any{"type": "string", "description": "optional: groups this pass's proposals (the task id)"},
				"memory_id":   map[string]any{"type": "integer", "description": "facet_assignment: the memory to re-facet"},
				"profile_key": map[string]any{"type": "string", "description": "facet_assignment: the profile key to re-facet"},
				"to_facets":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "facet_assignment: the entry's new facet list (at most 3)"},
				"from_facet":  map[string]any{"type": "string", "description": "facet_rename / facet_merge: the source facet"},
				"to_facet":    map[string]any{"type": "string", "description": "facet_rename / facet_merge: the target facet"},
				"persona_id":  map[string]any{"type": "string", "description": "persona_edit: the persona to edit"},
				"persona":     map[string]any{"type": "object", "description": "persona_edit: the full proposed definition {name, allowed_facets, history_allowed, style, autonomy}"},
				"reason":      map[string]any{"type": "string", "description": "why (shown with the pending batch)"},
			},
			"required": []string{"kind"},
		},
		Execute: a.execFacetPropose,
	})
}

func (a *Agent) execFacetPropose(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	// Single-writer check, mirroring execSetProfile: only the
	// curation task's own conversation may file proposals.
	convID := conversationFromContext(ctx)
	us, err := a.userStore(handle)
	if err != nil {
		return "internal error: could not open the user store.", nil
	}
	if convID == "" {
		return "facet_propose is only available in the memory-curation task.", nil
	}
	c, err := us.GetConversation(convID)
	if err != nil || c.OwnerTaskID == nil {
		return "facet_propose is only available in the memory-curation task.", nil
	}
	t, err := us.GetTask(*c.OwnerTaskID)
	if err != nil || t.Title != CurationTaskTitle {
		return "facet_propose is only available in the memory-curation task.", nil
	}
	var in struct {
		Kind       string         `json:"kind"`
		BatchID    string         `json:"batch_id"`
		MemoryID   int64          `json:"memory_id"`
		ProfileKey string         `json:"profile_key"`
		ToFacets   []string       `json:"to_facets"`
		FromFacet  string         `json:"from_facet"`
		ToFacet    string         `json:"to_facet"`
		PersonaID  string         `json:"persona_id"`
		Persona    *store.Persona `json:"persona"`
		Reason     string         `json:"reason"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return fmt.Sprintf("invalid arguments: %v", err), nil
	}
	if in.BatchID == "" {
		in.BatchID = t.ID
	}
	p, err := a.ProposeCurationChange(handle, in.BatchID, in.Kind, store.CurationProposalPayload{
		MemoryID: in.MemoryID, ProfileKey: in.ProfileKey, ToFacets: in.ToFacets,
		FromFacet: in.FromFacet, ToFacet: in.ToFacet, PersonaID: in.PersonaID,
		Persona: in.Persona, Reason: in.Reason,
	})
	if err != nil {
		return fmt.Sprintf("proposal not filed: %v", err), nil
	}
	switch p.Status {
	case store.ProposalStatusAutoApplied:
		return fmt.Sprintf("proposal %d (%s) applied — narrowing, no approval needed.", p.ID, p.Kind), nil
	case store.ProposalStatusPending:
		return fmt.Sprintf("proposal %d (%s) is WIDENING — queued for the user's approval on the profile page; it has NOT been applied.", p.ID, p.Kind), nil
	}
	return fmt.Sprintf("proposal %d (%s) filed: %s.", p.ID, p.Kind, p.Status), nil
}
