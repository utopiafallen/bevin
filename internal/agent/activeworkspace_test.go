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
	if got := activeWorkspaceID(us, "ws-explicit"); got != "ws-explicit" {
		t.Fatalf("explicit pointer = %q, want the passthrough", got)
	}
	a.ensureHarnessWorkspace(handle, us)
	id, ok := harnessWorkspaceID(us)
	if !ok || id == "" {
		t.Fatal("the seed did not remember the workspace id")
	}
	if got := activeWorkspaceID(us, ""); got != id {
		t.Fatalf("seeded fallback = %q, want %q", got, id)
	}
	// A remembered id whose row is gone (deleted out from under us): ""
	// (the next boot re-seeds; a turn must degrade, not dangle).
	if err := us.DeleteWorkspace(id); err != nil {
		t.Fatalf("DeleteWorkspace: %v", err)
	}
	if got := activeWorkspaceID(us, ""); got != "" {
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
// default: report / no-op clear / clear-from-explicit all name the
// default workspace; the stored pointer stays raw (clear = back to the
// default, not a stored pointer; the default is resolved, not written).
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

	out := skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{}`)
	if !strings.Contains(out, "default workspace "+id) {
		t.Fatalf("report (none) = %s", out)
	}
	out = skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":""}`)
	if !strings.Contains(out, "already works in the default workspace "+id) || !strings.Contains(out, "no change") {
		t.Fatalf("clear (none) = %s", out)
	}
	skToolRun(t, a, ctx, a.execWorkspaceCreate, "u1", `{"title":"W1","description":""}`)
	w1 := workspaceIDByTitle(t, us, "W1")
	skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w1+`"}`)
	out = skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":""}`)
	if !strings.Contains(out, "cleared") || !strings.Contains(out, "default workspace "+id) {
		t.Fatalf("clear (explicit) = %s", out)
	}
	if row, _ := us.GetConversation(convID); row.WorkspaceID != "" {
		t.Fatalf("pointer = %q after clear, want empty (the default resolves, not a stored pointer)", row.WorkspaceID)
	}
}
