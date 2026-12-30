package store

import (
	"errors"
	"testing"
)

// The skill system's store half: the v10 conversations.workspace_id
// pointer (its setter, the empty-pointer refusal, the
// unknown-conversation 404), the empty-pointer backfill, the
// workspace-delete pointer reassignment to the harness workspace (a
// dangling pointer would 404 the .SKILLS read), and the
// global-skill hard delete.

func TestConversationWorkspacePointer(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("hello", "m1")
	if err != nil {
		t.Fatal(err)
	}
	// The raw store insert leaves "" — the agent layer attaches the
	// harness default immediately (and backfills legacy rows); the
	// store itself never accepts "" as a stored pointer.
	if c.WorkspaceID != "" {
		t.Fatalf("raw insert workspace_id = %q, want empty (agent layer attaches the default)", c.WorkspaceID)
	}
	if err := s.SetConversationWorkspace(c.ID, "ws1"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkspaceID != "ws1" {
		t.Fatalf("workspace_id = %q, want ws1", got.WorkspaceID)
	}
	// "" is rejected and the stored pointer is untouched.
	if err := s.SetConversationWorkspace(c.ID, ""); !errors.Is(err, ErrEmptyWorkspaceID) {
		t.Fatalf("empty pointer: err = %v, want ErrEmptyWorkspaceID", err)
	}
	got, err = s.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkspaceID != "ws1" {
		t.Fatalf("after rejected empty write = %q, want ws1", got.WorkspaceID)
	}
	if err := s.SetConversationWorkspace("no-such-conv", "ws1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown conversation: err = %v, want ErrNotFound", err)
	}
}

func TestBackfillEmptyConversationWorkspaces(t *testing.T) {
	s := openTestStore(t)
	empty, err := s.CreateConversation("legacy", "m1")
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := s.CreateConversation("pinned", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetConversationWorkspace(pinned.ID, "ws1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BackfillEmptyConversationWorkspaces(""); !errors.Is(err, ErrEmptyWorkspaceID) {
		t.Fatalf("empty backfill target: err = %v, want ErrEmptyWorkspaceID", err)
	}
	n, err := s.BackfillEmptyConversationWorkspaces("harness-1")
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("backfill converted %d rows, want 1", n)
	}
	got, err := s.GetConversation(empty.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkspaceID != "harness-1" {
		t.Fatalf("backfilled pointer = %q, want harness-1", got.WorkspaceID)
	}
	got, err = s.GetConversation(pinned.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkspaceID != "ws1" {
		t.Fatalf("pinned row touched by backfill: %q", got.WorkspaceID)
	}
	// Idempotent: nothing left to convert.
	if n, err := s.BackfillEmptyConversationWorkspaces("harness-1"); err != nil || n != 0 {
		t.Fatalf("second backfill = %d, %v; want 0, nil", n, err)
	}
}

func TestWorkspaceDeleteReassignsConversationPointersToHarness(t *testing.T) {
	s := openTestStore(t)
	// The harness workspace (the reassignment target) + its
	// remembered id, as ensureHarnessWorkspace would leave them.
	if _, err := s.CreateWorkspaceWithID("harness-1", "bevin", "harness docs", "/tmp/harness"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetUserState(UserStateKeyHarnessWorkspace, "harness-1"); err != nil {
		t.Fatal(err)
	}
	ws, err := s.CreateWorkspace("w", "d", "/tmp/w")
	if err != nil {
		t.Fatal(err)
	}
	c1, err := s.CreateConversation("a", "m1")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := s.CreateConversation("b", "m1")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*Conversation{c1, c2} {
		if err := s.SetConversationWorkspace(c.ID, ws.ID); err != nil {
			t.Fatal(err)
		}
	}
	// c1 also carries a loaded-skill set (v11): a global key that must
	// survive + a ws key of the doomed workspace that must not.
	if err := s.SetConversationSkillSet(c1.ID, []string{"global:keep", "ws:" + ws.ID + ":gone"}); err != nil {
		t.Fatal(err)
	}
	// The third conversation already sits on the harness workspace —
	// it must survive untouched (not re-pointed at the doomed one).
	c3, err := s.CreateConversation("c", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetConversationWorkspace(c3.ID, "harness-1"); err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteWorkspace(ws.ID); err != nil {
		t.Fatal(err)
	}
	for i, c := range []*Conversation{c1, c2} {
		got, err := s.GetConversation(c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.WorkspaceID != "harness-1" {
			t.Fatalf("conversation %d workspace_id = %q after the workspace delete, want the harness workspace", i+1, got.WorkspaceID)
		}
	}
	got, err := s.GetConversation(c3.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkspaceID != "harness-1" {
		t.Fatalf("harness-attached conversation touched: %q", got.WorkspaceID)
	}
	// Deleting the (gone) workspace again is a 404, not a silent no-op.
	if err := s.DeleteWorkspace(ws.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: err = %v, want ErrNotFound", err)
	}
	// The cascade scrubbed c1's ws key (same tx) and kept its global.
	got, err = s.GetConversation(c1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if keys := ParseSkillSet(got.SkillSet); len(keys) != 1 || keys[0] != "global:keep" {
		t.Fatalf("c1 skill_set after the cascade = %v, want [global:keep]", keys)
	}
}

// The v11 active skill set: the round-trip (identifiers only — a JSON
// array, empty = none) and ParseSkillSet's robustness (a blank or
// corrupt set is empty, never an error — it must not kill the request
// path).
func TestConversationSkillSet(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("hello", "m1")
	if err != nil {
		t.Fatal(err)
	}
	// v11's default: nothing loaded.
	if c.SkillSet != "" {
		t.Fatalf("new conversation skill_set = %q, want empty (the v11 default)", c.SkillSet)
	}
	if err := s.SetConversationSkillSet(c.ID, []string{"global:deploy-cli", "ws:ws1:build-notes"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	keys := ParseSkillSet(got.SkillSet)
	if len(keys) != 2 || keys[0] != "global:deploy-cli" || keys[1] != "ws:ws1:build-notes" {
		t.Fatalf("skill_set = %v (stored %q), want the two keys in order", keys, got.SkillSet)
	}
	// Empty back again: the column is blank, not "null" or "[]".
	if err := s.SetConversationSkillSet(c.ID, nil); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetConversation(c.ID)
	if got.SkillSet != "" {
		t.Fatalf("cleared skill_set = %q, want empty", got.SkillSet)
	}
	if err := s.SetConversationSkillSet("no-such-conv", []string{"global:x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown conversation: err = %v, want ErrNotFound", err)
	}
}

func TestParseSkillSetRobust(t *testing.T) {
	for _, in := range []string{"", "   ", "not json", `"a string"`, `{"a":1}`, `42`} {
		if keys := ParseSkillSet(in); keys != nil {
			t.Fatalf("ParseSkillSet(%q) = %v, want nil", in, keys)
		}
	}
	if keys := ParseSkillSet(`["global:a","ws:b:c"]`); len(keys) != 2 || keys[1] != "ws:b:c" {
		t.Fatalf("valid set = %v", keys)
	}
}

func TestDeleteSkill(t *testing.T) {
	s := openTestStore(t)
	if _, err := s.CreateSkill("deploy-cli", "deploys the app", "run the deploy script", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSkill("deploy-cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSkillByName("deploy-cli"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: err = %v, want ErrNotFound", err)
	}
	if err := s.DeleteSkill("deploy-cli"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: err = %v, want ErrNotFound", err)
	}
}
