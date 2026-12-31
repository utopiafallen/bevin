package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/utopiafallen/bevin/internal/prompt"
	"github.com/utopiafallen/bevin/internal/store"
)

// Persona core (persona-design-core.md Sections 3, 6, 9 Stage 2):
// the disclosure gates' agent side. The frozen system prompt is the
// only profile surface buildRequestCore renders, so the gate lives
// in the bake: ProfileTextForSnapshot filters by the conversation's
// frozen snapshot at creation and at compaction re-bake. A persona
// switch is a new conversation — the snapshot never changes live.
// Stage 2 adds activation: resolve a named persona at creation,
// contextual defaults (1:1 core, multi-party most-restrictive, jobs
// restricted), and the persona editor's agent surface.

// bakeFrozenPrompt freezes (or re-freezes) a conversation's system
// prompt from its frozen snapshot: the persona-filtered profile view
// plus the snapshot's style and autonomy, so the persona's soft
// guidance reaches the model from the first turn. It mirrors the
// store write into the in-memory row so the next request (and the
// compaction "to" estimate) carries the fresh prompt. Used by every
// creation path and the compaction re-bake.
func bakeFrozenPrompt(us *store.UserStore, conv *store.Conversation) error {
	snap := conv.Snapshot()
	ptxt, err := us.ProfileTextForSnapshot(snap)
	if err != nil {
		return err
	}
	fresh := prompt.SystemPromptWithPersona(ptxt, snap.Style, snap.Autonomy)
	if fresh == conv.FrozenSystemPrompt {
		return nil
	}
	if err := us.SetFrozenSystemPrompt(conv.ID, fresh); err != nil {
		return err
	}
	conv.FrozenSystemPrompt = fresh
	return nil
}

// resolvePersonaByIDOrName looks a persona up by id first, then by
// exact name. Built-in ids resolve to their snapshots without a row
// lookup; "core" and "restricted" are the only built-ins. Unknown
// references are errors — a typo must not silently widen to core.
func resolvePersonaByIDOrName(us *store.UserStore, ref string) (store.PersonaSnapshot, error) {
	ref = strings.TrimSpace(ref)
	switch strings.ToLower(ref) {
	case store.CorePersonaID:
		return store.CoreSnapshot(), nil
	case store.RestrictedPersonaID:
		return store.RestrictedSnapshot(), nil
	case "":
		return store.CoreSnapshot(), nil
	}
	if p, err := us.GetPersona(ref); err == nil {
		return store.SnapshotFromPersona(*p), nil
	}
	all, err := us.ListPersonas()
	if err != nil {
		return store.PersonaSnapshot{}, err
	}
	for _, p := range all {
		if p.Name == ref {
			return store.SnapshotFromPersona(p), nil
		}
	}
	return store.PersonaSnapshot{}, fmt.Errorf("no persona %q", ref)
}

// personaSnapshotForConversation resolves a conversation's frozen
// snapshot. A missing/unreadable conversation fails closed: a
// non-core snapshot with no allowed facets and history off, so a
// lookup blip never widens disclosure.
func personaSnapshotForConversation(us *store.UserStore, convID string) *store.PersonaSnapshot {
	if convID == "" {
		s := store.CoreSnapshot()
		return &s
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		return &store.PersonaSnapshot{PersonaID: "", HistoryAllowed: false}
	}
	return conv.Snapshot()
}

// roomDefaultSnapshot is the multi-party default (Section 7): the
// user's most restrictive persona, never core by accident. With no
// user personas it is the restricted default. Rooms do not exist as
// a creation surface yet (P14–P19 out of v1), so this is the single
// resolution every future room-join path must call — and the guard
// every such path is tested against.
func roomDefaultSnapshot(us *store.UserStore) (store.PersonaSnapshot, error) {
	all, err := us.ListPersonas()
	if err != nil {
		return store.PersonaSnapshot{}, err
	}
	return store.MostRestrictiveSnapshot(all), nil
}

// jobDefaultSnapshot is the autonomous-job default (Section 10):
// restricted, never core. A named persona replaces it only after
// pre-start confirmation (see resolveJobPersona).
func jobDefaultSnapshot() store.PersonaSnapshot { return store.RestrictedSnapshot() }

// CreatePersona creates a user persona (the conversational editor's
// write path). The store validates facets against the P28 approved
// vocabulary (Section 8a) — unapproved facets are rejected, naming
// the unapproved ones; history defaults off at the callers (tool +
// HTTP) when omitted.
func (a *Agent) CreatePersona(handle, name string, allowedFacets []string, historyAllowed bool, style, autonomy string) (*store.Persona, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	p, err := us.CreatePersona(name, allowedFacets, historyAllowed, style, autonomy)
	if err == nil {
		a.RequestSeedPass()
	}
	return p, err
}

// UpdatePersona edits a persona definition; existing conversations
// keep their frozen snapshots (Section 7). Facets are validated
// against the approved vocabulary, as on create.
func (a *Agent) UpdatePersona(handle, id, name string, allowedFacets []string, historyAllowed bool, style, autonomy string) (*store.Persona, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	p, err := us.UpdatePersona(id, name, allowedFacets, historyAllowed, style, autonomy)
	if err == nil {
		a.RequestSeedPass()
	}
	return p, err
}

// ListFacets returns the full P28 facet vocabulary for the
// editor's combobox (GET /api/facets, Section 8a), with each
// facet's approved flag: unapproved facets are listed as pending
// and become approved when the user saves a persona using them.
func (a *Agent) ListFacets(handle string) ([]store.Facet, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	return us.ListFacets()
}

// ApproveFacets approves each named facet in the vocabulary,
// registering it first if it is not there yet. This is the HTTP
// editor's explicit-user-action approval path (POST/PUT
// /api/personas): picking a facet and saving approves it. The
// persona_define agent path deliberately does not call this — it
// keeps rejecting unapproved facets.
func (a *Agent) ApproveFacets(handle string, facets []string) error {
	us, err := a.userStore(handle)
	if err != nil {
		return err
	}
	for _, f := range facets {
		if strings.TrimSpace(f) == "" {
			continue
		}
		if _, err := us.EnsureFacet(f, false); err != nil {
			return err
		}
		if err := us.ApproveFacet(f); err != nil {
			return err
		}
	}
	return nil
}

// ListPersonas returns the user's personas for the profile page.
func (a *Agent) ListPersonas(handle string) ([]store.Persona, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	all, err := us.ListPersonas()
	if err != nil {
		return nil, err
	}
	if all == nil {
		all = []store.Persona{}
	}
	return all, nil
}

// CreateConversationWithPersona creates a fresh 1:1 conversation
// frozen under the named persona ("" or "core" = the 1:1 core
// default). The snapshot is frozen at creation; there is no live
// switch. Adding a person to an existing 1:1 is a new conversation
// under the room default, never an edit of this one.
func (a *Agent) CreateConversationWithPersona(ctx context.Context, handle, title, modelID, effort, personaRef string) (string, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return "", err
	}
	snap, err := resolvePersonaByIDOrName(us, personaRef)
	if err != nil {
		return "", err
	}
	c, err := a.newUserConversationWithPersona(us, handle, title, modelID, effort, &snap)
	if err != nil {
		return "", err
	}
	return c.ID, nil
}

// createTaskConversation creates a task's owned conversation frozen
// under an explicit snapshot (the spawn's resolved persona —
// restricted by default, never core). A core snapshot is refused:
// the caller must have gone through resolveTaskPersona.
func (a *Agent) createTaskConversation(ctx context.Context, handle, title, modelID string, snap store.PersonaSnapshot) (string, error) {
	if snap.IsCore() {
		return "", fmt.Errorf("a job may never run under core")
	}
	us, err := a.userStore(handle)
	if err != nil {
		return "", err
	}
	c, err := a.newUserConversationWithPersona(us, handle, title, modelID, "", &snap)
	if err != nil {
		return "", err
	}
	return c.ID, nil
}

// ---- the conversational editor (persona_define) ----

// personaDefineArgs is persona_define's flat arguments: op create/update
// plus the editor's three questions only — disclosure (allowed_facets +
// history_allowed, default off), style, and autonomy posture in prose.
// No tool allowlists, recipient lists, or action policies: a persona
// never carries those (Section 1).
type personaDefineArgs struct {
	Op             string   `json:"op"`
	ID             string   `json:"persona_id"`
	Name           string   `json:"name"`
	AllowedFacets  []string `json:"allowed_facets"`
	HistoryAllowed *bool    `json:"history_allowed"`
	Style          string   `json:"style"`
	Autonomy       string   `json:"autonomy"`
}

func registerPersonaTools(r *ToolRegistry, a *Agent) error {
	return r.Register(Tool{
		Name:        "persona_define",
		Description: "Create or edit a persona (a disclosure + style envelope for the user — never an identity you assume). Ask the user only three things, in prose: disclosure — which facets may be revealed (allowed_facets, any number — the <=3 cap is on facets attached to entries, not on a persona's allowed list; and allowed_facets must come from the approved vocabulary only — never invent a facet; unapproved facets are rejected) and whether cross-conversation history is allowed (history_allowed, default off); style/tone; and autonomy posture in stakes terms (reversibility, cost, externality, exposure, uncertainty). 'create' needs a name; 'update' needs persona_id (from a list — ask first if you do not know it). Confirm the draft with the user before calling. Editing affects only future conversations and jobs — never the current one.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"op":              map[string]any{"type": "string", "enum": []string{"create", "update"}, "description": "'create' = a new persona (needs name); 'update' = an existing persona (needs persona_id)"},
				"persona_id":      map[string]any{"type": "string", "description": "update: the persona's id"},
				"name":            map[string]any{"type": "string", "description": "the persona's name (e.g. Work, Family)"},
				"allowed_facets":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "disclosure ceiling: the facets this persona may reveal (any number; empty = nothing beyond the current conversation). Must come from the approved vocabulary only — never invent a facet; unapproved facets are rejected."},
				"history_allowed": map[string]any{"type": "boolean", "description": "whether cross-conversation history may be used (default off)"},
				"style":           map[string]any{"type": "string", "description": "your voice/register in this context, in prose"},
				"autonomy":        map[string]any{"type": "string", "description": "autonomy posture in stakes terms (reversibility, cost, externality, exposure, uncertainty), in prose"},
			},
			"required": []string{"op"},
		},
		Execute: a.execPersonaDefine,
	})
}

func (a *Agent) execPersonaDefine(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var da personaDefineArgs
	if err := json.Unmarshal(args, &da); err != nil {
		return `persona_define needs {"op": "create"|"update", ...the persona's fields}.`, nil
	}
	history := false
	if da.HistoryAllowed != nil {
		history = *da.HistoryAllowed
	}
	switch da.Op {
	case "create":
		if strings.TrimSpace(da.Name) == "" {
			return `persona_define create needs a "name" — ask the user what to call it first.`, nil
		}
		p, err := a.CreatePersona(handle, da.Name, da.AllowedFacets, history, da.Style, da.Autonomy)
		if err != nil {
			return fmt.Sprintf("persona not created: %v", err), nil
		}
		return fmt.Sprintf("created persona %q (id %s): facets %v, history %v. It applies to future conversations and jobs only — the current conversation keeps its frozen persona.", p.Name, p.ID, p.AllowedFacets, p.HistoryAllowed), nil
	case "update":
		if strings.TrimSpace(da.ID) == "" {
			return `persona_define update needs a "persona_id".`, nil
		}
		if strings.TrimSpace(da.Name) == "" {
			return `persona_define update needs a "name" (pass the current name to keep it).`, nil
		}
		p, err := a.UpdatePersona(handle, da.ID, da.Name, da.AllowedFacets, history, da.Style, da.Autonomy)
		if err != nil {
			return fmt.Sprintf("persona not updated: %v", err), nil
		}
		return fmt.Sprintf("updated persona %q (id %s). Existing conversations keep their frozen snapshots; only future ones use this definition.", p.Name, p.ID), nil
	}
	return `persona_define's op is "create" or "update" (got ` + fmt.Sprintf("%q", da.Op) + `).`, nil
}
