package agent

import (
	"encoding/json"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// The TOOL SURFACE DIFF (the design log's SKILL SYSTEM section): the
// signal that the build's tool names moved since the user store last
// saw them — a skill that references a removed tool is now stale, and
// the skill-curation pass repairs it.
//
// The surface is the registry's sorted tool names (Names). Per user
// store, the sync (syncBuiltinsFor — boot + a user's first open)
// compares the persisted user_state tool_surface against the current
// one: unset records the baseline (no diff), changed records a PENDING
// diff (user_state tool_surface_changed) and moves the stored surface
// to current. The skill-curation hook fires while a diff is pending;
// the cron tick's completion observation CONSUMES it (deletes the key)
// when the skill-curation task settles done — a blocked/canceled task
// leaves it, so the next pass re-fires (retry).

// toolSurfaceDiff is the pending diff (the user_state
// tool_surface_changed value). removed/added are sorted (both source
// lists are sorted).
type toolSurfaceDiff struct {
	Removed []string `json:"removed"`
	Added   []string `json:"added"`
	At      string   `json:"at"`
}

// syncToolSurface compares the build's tool surface against the store's
// last-seen one and records the pending diff when it moved. Best-effort:
// a telemetry hiccup must not fail the startup / first-open path.
func (a *Agent) syncToolSurface(us *store.UserStore) {
	current := a.tools.Names() // sorted
	curJSON, err := json.Marshal(current)
	if err != nil {
		return
	}
	stored, ok, err := us.GetUserState(store.UserStateKeyToolSurface)
	if err != nil {
		return
	}
	if !ok {
		_ = us.SetUserState(store.UserStateKeyToolSurface, string(curJSON))
		return
	}
	if stored == string(curJSON) {
		return
	}
	var prev []string
	if err := json.Unmarshal([]byte(stored), &prev); err != nil {
		// Unreadable: treat it as unset — re-record the baseline (no
		// diff), never a spurious "everything added" pass.
		_ = us.SetUserState(store.UserStateKeyToolSurface, string(curJSON))
		return
	}
	diff := toolSurfaceDiff{
		Removed: []string{},
		Added:   []string{},
		At:      time.Now().UTC().Format(time.RFC3339),
	}
	curSet := make(map[string]bool, len(current))
	for _, n := range current {
		curSet[n] = true
	}
	prevSet := make(map[string]bool, len(prev))
	for _, n := range prev {
		prevSet[n] = true
		if !curSet[n] {
			diff.Removed = append(diff.Removed, n)
		}
	}
	for _, n := range current {
		if !prevSet[n] {
			diff.Added = append(diff.Added, n)
		}
	}
	b, err := json.Marshal(diff)
	if err != nil {
		return
	}
	_ = us.SetUserState(store.UserStateKeyToolSurfaceChanged, string(b))
	_ = us.SetUserState(store.UserStateKeyToolSurface, string(curJSON))
}

// pendingToolSurfaceDiff reads the pending diff (nil when unset or
// corrupt — a corrupt diff is dropped, the surface row already holds
// the current list).
func pendingToolSurfaceDiff(us *store.UserStore) *toolSurfaceDiff {
	v, ok, err := us.GetUserState(store.UserStateKeyToolSurfaceChanged)
	if err != nil || !ok {
		return nil
	}
	var d toolSurfaceDiff
	if json.Unmarshal([]byte(v), &d) != nil {
		return nil
	}
	return &d
}
