package agent

import (
	"strings"
	"testing"
)

// TestActiveWorkspaceID — the resolver: an explicit pointer always wins,
// an empty pointer falls back to the seeded harness workspace, and the
// fallback degrades to "" when the seed has not run or the row is gone
// (a turn must degrade, never dangle on a dead id).
func TestActiveWorkspaceID(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	handle := "u1"
	us, err := a.userStore(handle)
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	if got := ActiveWorkspaceID(us, "ws-explicit"); got != "ws-explicit" {
		t.Fatalf("explicit pointer = %q, want the passthrough", got)
	}
	a.ensureHarnessWorkspace(handle, us)
	id, ok := harnessWorkspaceID(us)
	if !ok || id == "" {
		t.Fatal("the seed did not remember the workspace id")
	}
	if got := ActiveWorkspaceID(us, ""); got != id {
		t.Fatalf("seeded fallback = %q, want %q", got, id)
	}
	// A remembered id whose row is gone (deleted out from under us): ""
	// (the next boot re-seeds; a turn must degrade, not dangle).
	if err := us.DeleteWorkspace(id); err != nil {
		t.Fatalf("DeleteWorkspace: %v", err)
	}
	if got := ActiveWorkspaceID(us, ""); got != "" {
		t.Fatalf("deleted-row fallback = %q, want %q", got, "")
	}
}

// TestLoadedWorkspaceDefault — the chokepoint: a conversation with no
// explicit pointer is ACTIVE in the default workspace (search's file leg
// + skill resolution see it); an explicit pointer still wins; the
// unseeded fixture degrades to today's behavior.
func TestLoadedWorkspaceDefault(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	a.ensureHarnessWorkspace("u1", us)
	id, ok := harnessWorkspaceID(us)
	if !ok {
		t.Fatal("the seed did not remember the workspace id")
	}
	if got := a.loadedWorkspace("u1", convID); got != id {
		t.Fatalf("loadedWorkspace(no pointer) = %q, want the default %q", got, id)
	}
	ctx := skCtx(t, convID)
	skToolRun(t, a, ctx, a.execWorkspaceCreate, "u1", `{"title":"W1","description":""}`)
	w1 := workspaceIDByTitle(t, us, "W1")
	skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w1+`"}`)
	if got := a.loadedWorkspace("u1", convID); got != w1 {
		t.Fatalf("loadedWorkspace(explicit) = %q, want %q", got, w1)
	}
}

// TestConversationsSummaryActiveWorkspace — the API surface: a
// conversation with no explicit pointer reports the default workspace
// (the UI chip reads this field), single fetch and list alike.
func TestConversationsSummaryActiveWorkspace(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	a.ensureHarnessWorkspace("u1", us)
	id, ok := harnessWorkspaceID(us)
	if !ok {
		t.Fatal("the seed did not remember the workspace id")
	}
	sum, err := a.Conversation("u1", convID)
	if err != nil {
		t.Fatalf("Conversation: %v", err)
	}
	if sum.WorkspaceID != id {
		t.Fatalf("summary.WorkspaceID = %q, want the default %q", sum.WorkspaceID, id)
	}
	list, err := a.Conversations("u1")
	if err != nil {
		t.Fatalf("Conversations: %v", err)
	}
	found := false
	for _, s := range list {
		if s.ID == convID {
			found = true
			if s.WorkspaceID != id {
				t.Fatalf("list row WorkspaceID = %q, want the default %q", s.WorkspaceID, id)
			}
		}
	}
	if !found {
		t.Fatalf("conversation %s missing from the list", convID)
	}
}

// TestSetWorkspaceDefaultSemantics — the tool under the always-active
// default: report / return-to-default / return-from-explicit all name
// the default workspace, and the stored pointer is the default's id
// ("" stores the default, never an empty pointer).
func TestSetWorkspaceDefaultSemantics(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	a.ensureHarnessWorkspace("u1", us)
	id, ok := harnessWorkspaceID(us)
	if !ok {
		t.Fatal("the seed did not remember the workspace id")
	}
	ctx := skCtx(t, convID)

	// The seed's backfill already stored the default on this raw
	// fixture, so the report names the stored pointer.
	out := skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{}`)
	if !strings.Contains(out, "workspace "+id) {
		t.Fatalf("report (none) = %s", out)
	}
	// "" on a stored default is a no-op.
	out = skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":""}`)
	if !strings.Contains(out, "already works in the default workspace "+id) || !strings.Contains(out, "no change") {
		t.Fatalf("return-to-default (already) = %s", out)
	}
	if row, _ := us.GetConversation(convID); row.WorkspaceID != id {
		t.Fatalf("pointer = %q after return-to-default, want the stored default %q", row.WorkspaceID, id)
	}
	skToolRun(t, a, ctx, a.execWorkspaceCreate, "u1", `{"title":"W1","description":""}`)
	w1 := workspaceIDByTitle(t, us, "W1")
	skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w1+`"}`)
	out = skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":""}`)
	if !strings.Contains(out, "default workspace "+id) || !strings.Contains(out, "set to the default") {
		t.Fatalf("return-to-default (explicit) = %s", out)
	}
	if row, _ := us.GetConversation(convID); row.WorkspaceID != id {
		t.Fatalf("pointer = %q after return-to-default, want the stored default %q", row.WorkspaceID, id)
	}
}

// TestCreateConversationDefaultsToHarnessWorkspace — creation without
// a pick stores the harness workspace id (the stored-state invariant,
// not a resolution-time fallback).
func TestCreateConversationDefaultsToHarnessWorkspace(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	a.ensureHarnessWorkspace("u1", us)
	id, ok := harnessWorkspaceID(us)
	if !ok || id == "" {
		t.Fatal("the seed did not remember the workspace id")
	}
	convID, err := a.CreateConversation(t.Context(), "u1", "plain", "", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	row, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if row.WorkspaceID != id {
		t.Fatalf("stored pointer = %q, want the harness workspace %q", row.WorkspaceID, id)
	}
}

// TestEnsureHarnessWorkspaceBackfillsEmptyPointers — a legacy "" row
// converts to the harness workspace on the next seed (the startup /
// first-open pass), leaving pinned rows untouched.
func TestEnsureHarnessWorkspaceBackfillsEmptyPointers(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	legacy, err := us.CreateConversation("legacy", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if legacy.WorkspaceID != "" {
		t.Fatalf("fixture pointer = %q, want the legacy empty state", legacy.WorkspaceID)
	}
	a.ensureHarnessWorkspace("u1", us)
	id, ok := harnessWorkspaceID(us)
	if !ok || id == "" {
		t.Fatal("the seed did not remember the workspace id")
	}
	got, err := us.GetConversation(legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkspaceID != id {
		t.Fatalf("backfilled pointer = %q, want the harness workspace %q", got.WorkspaceID, id)
	}
}
