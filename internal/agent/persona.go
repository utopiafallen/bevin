package agent

import (
	"github.com/utopiafallen/bevin/internal/prompt"
	"github.com/utopiafallen/bevin/internal/store"
)

// Persona core Stage 1 (persona-design-core.md Sections 3, 6, 9):
// the disclosure gates' agent side. The frozen system prompt is the
// only profile surface buildRequestCore renders, so the gate lives
// in the bake: ProfileTextForSnapshot filters by the conversation's
// frozen snapshot at creation and at compaction re-bake. A persona
// switch is a new conversation — the snapshot never changes live.

// bakeFrozenPrompt freezes (or re-freezes) a conversation's system
// prompt from the persona-filtered profile view of its frozen
// snapshot. It mirrors the store write into the in-memory row so the
// next request (and the compaction "to" estimate) carries the fresh
// prompt. Used by every creation path and the compaction re-bake.
func bakeFrozenPrompt(us *store.UserStore, conv *store.Conversation) error {
	ptxt, err := us.ProfileTextForSnapshot(conv.Snapshot())
	if err != nil {
		return err
	}
	fresh := prompt.SystemPrompt(ptxt)
	if fresh == conv.FrozenSystemPrompt {
		return nil
	}
	if err := us.SetFrozenSystemPrompt(conv.ID, fresh); err != nil {
		return err
	}
	conv.FrozenSystemPrompt = fresh
	return nil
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
