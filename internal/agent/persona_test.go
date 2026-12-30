package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/store"
)

func workOnlySnapshot() *store.PersonaSnapshot {
	return &store.PersonaSnapshot{PersonaID: "work", BasePersonaID: "work", Name: "Work", AllowedFacets: []string{"work"}, HistoryAllowed: false, Version: 1}
}

// TestPersonaFilteredBake: a gated profile entry never reaches the
// frozen prompt under a non-core snapshot, an allowed one does, an
// unfaceted one does not; core (the default creation) sees all.
func TestPersonaFilteredBake(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfile("work", "works at Acme", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfile("family", "daughter born Feb 2024", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfile("unfaceted", "secret note", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfileFacets("work", []string{"work"}); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfileFacets("family", []string{"family"}); err != nil {
		t.Fatal(err)
	}
	// Default creation is core: everything is baked.
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"works at Acme", "daughter born Feb 2024", "secret note"} {
		if !strings.Contains(conv.FrozenSystemPrompt, want) {
			t.Fatalf("core bake missing %q: %q", want, conv.FrozenSystemPrompt)
		}
	}
	// Freeze a non-core snapshot on the conversation and re-bake
	// (the compaction path): only the work entry survives.
	if err := us.SetConversationPersona(convID, workOnlySnapshot()); err != nil {
		t.Fatal(err)
	}
	conv, err = us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if err := bakeFrozenPrompt(us, conv); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conv.FrozenSystemPrompt, "works at Acme") {
		t.Fatalf("non-core bake dropped the allowed entry: %q", conv.FrozenSystemPrompt)
	}
	for _, gated := range []string{"daughter born Feb 2024", "secret note"} {
		if strings.Contains(conv.FrozenSystemPrompt, gated) {
			t.Fatalf("non-core bake leaked gated entry %q: %q", gated, conv.FrozenSystemPrompt)
		}
	}
	fresh, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fresh.FrozenSystemPrompt, "daughter") {
		t.Fatalf("stored re-bake leaked a gated entry: %q", fresh.FrozenSystemPrompt)
	}
}

// TestSearchAllWithPersonaGates: a gated memory/profile entry and a
// disallowed/untagged workspace's files never reach a search result
// under a non-core persona; core sees them all.
func TestSearchAllWithPersonaGates(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateMemoryWithFacets([]string{"work"}, "zephyr work fact", nil, 0.9, "test", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateMemoryWithFacets([]string{"family"}, "zephyr family fact", nil, 0.9, "test", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateMemoryWithFacets(nil, "zephyr unfaceted fact", nil, 0.9, "test", nil); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfile("work", "zephyr work profile", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfile("family", "zephyr family profile", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfileFacets("work", []string{"work"}); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfileFacets("family", []string{"family"}); err != nil {
		t.Fatal(err)
	}
	ws, err := us.CreateWorkspace("Zephyr WS", "zephyr workspace", "/tmp/zephyr-ws")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.AddWorkspaceFile(ws.ID, "zephyr-notes.md", "zephyr-notes.md", "text/plain", 10, "", "user", "doc", ""); err != nil {
		t.Fatal(err)
	}

	// Core: all three memories, both profile entries, the file.
	out, err := a.SearchAllWithPersona(context.Background(), "u1", "zephyr", "", ws.ID, 10, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(memIDs(out["memories"])); n != 3 {
		t.Fatalf("core memories = %d, want 3", n)
	}
	if n := len(anySlice[profileHit](out["profile"])); n != 2 {
		t.Fatalf("core profile hits = %d, want 2", n)
	}
	if n := len(anySlice[store.WorkspaceFile](out["workspace"])); n != 1 {
		t.Fatalf("core workspace files = %d, want 1 (untagged = core only)", n)
	}

	// Non-core (work only, history off): only the work memory and
	// profile entry; the untagged workspace's files are hidden.
	out, err = a.SearchAllWithPersona(context.Background(), "u1", "zephyr", "", ws.ID, 10, workOnlySnapshot(), "")
	if err != nil {
		t.Fatal(err)
	}
	mems := anySlice[store.Memory](out["memories"])
	if len(mems) != 1 || !strings.Contains(mems[0].Statement, "work fact") {
		t.Fatalf("non-core memories = %+v, want only the work fact", mems)
	}
	profs := anySlice[profileHit](out["profile"])
	if len(profs) != 1 || profs[0].Key != "work" {
		t.Fatalf("non-core profile = %+v, want only work", profs)
	}
	if n := len(anySlice[store.WorkspaceFile](out["workspace"])); n != 0 {
		t.Fatalf("non-core workspace files = %d, want 0 (untagged)", n)
	}
	if n := len(anySlice[SearchHit](out["conversations"])); n != 0 {
		t.Fatalf("history-off conversations = %d, want 0", n)
	}

	// Tagging the workspace "work" admits its files under non-core.
	if err := us.SetWorkspaceTags(ws.ID, []string{"work"}); err != nil {
		t.Fatal(err)
	}
	out, err = a.SearchAllWithPersona(context.Background(), "u1", "zephyr", "", ws.ID, 10, workOnlySnapshot(), "")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(anySlice[store.WorkspaceFile](out["workspace"])); n != 1 {
		t.Fatalf("tagged non-core workspace files = %d, want 1", n)
	}
}

// TestExecSearchUsesActivePersona: the search tool resolves the
// active conversation's snapshot from the context, so a non-core
// active conversation cannot search its way to a gated memory.
func TestExecSearchUsesActivePersona(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateMemoryWithFacets([]string{"family"}, "the zephyr family secret", nil, 0.9, "test", nil); err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("active", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetConversationPersona(conv.ID, workOnlySnapshot()); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), ctxConversationKey, conv.ID)
	raw := []byte(`{"q":"zephyr"}`)
	tl, ok := a.tools.Get("user_data_search")
	if !ok {
		t.Fatal("user_data_search not registered")
	}
	out, err := tl.Execute(ctx, "u1", raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "zephyr family secret") {
		t.Fatalf("execSearch leaked a gated memory under a non-core active conversation:\n%s", out)
	}
}
