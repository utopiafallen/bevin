package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/skills"
	"github.com/utopiafallen/bevin/internal/store"
)

// The skill system: the six skill tools + set_workspace — search over the two
// tiers (global always, workspace-local while loaded), load/unload as the
// per-conversation active set (content re-injected into the request),
// create/edit/delete (the disk-freeze gate, the ws.SKILLS file layout),
// the workspace pointer (set/clear/report, the switch eviction rule), and
// the search tool's default file scope (the loaded workspace).

func skToolRun(t *testing.T, a *Agent, ctx context.Context, fn func(context.Context, string, json.RawMessage) (string, error), handle, args string) string {
	t.Helper()
	out, err := fn(ctx, handle, []byte(args))
	if err != nil {
		t.Fatalf("tool(%s): %v", args, err)
	}
	return out
}

func skCtx(t *testing.T, convID string) context.Context {
	t.Helper()
	if convID == "" {
		t.Fatal("skCtx: empty conversation id")
	}
	return context.WithValue(context.Background(), ctxConversationKey, convID)
}

// workspaceIDByTitle — the boot-seeded harness workspace (the reserved
// "bevin" row, created per user at boot) shares every user's workspace
// list with the test's rows, so a positional [0] index is no longer
// stable: the fixtures are looked up by title instead.
func workspaceIDByTitle(t *testing.T, us *store.UserStore, want string) string {
	t.Helper()
	wss, err := us.ListWorkspaces()
	if err != nil {
		t.Fatalf("ListWorkspaces: %v", err)
	}
	for i := range wss {
		if wss[i].Title == want {
			return wss[i].ID
		}
	}
	t.Fatalf("workspace %q missing: %+v", want, wss)
	return ""
}

// testEmbedding wires a fake embedder into the agent (the skill_search
// cosine path — the shared search needs a vector index; the fake's
// constant vector makes every cosine 1.0, so every candidate clears
// any floor: these tests exercise the mechanics — tier collection,
// threshold, rendering — not the semantics).
func testEmbedding(t *testing.T, a *Agent) *embedFake {
	t.Helper()
	vec := make([]float32, 768)
	for i := range vec {
		vec[i] = 0.5
	}
	emb := &embedFake{vec: vec}
	a.mu.Lock()
	a.vec = newVectorIndex(emb, "emb-test", nil)
	a.mu.Unlock()
	return emb
}

// TestWorkspaceAgentsMDDiscovery — the workspace-layout convention:
// the root AGENTS.md wins outright; absent, the SHALLOWEST one below
// the workspace wins (a repo at <repo>/ beats .dni/<repo>/); the walk
// skips .git/node_modules and files past the depth cap, and blank
// files never count.
func TestWorkspaceAgentsMDDiscovery(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	_, us := newTestConversation(t, a, "u1")
	ws, err := us.CreateWorkspace("W", "", "")
	if err != nil {
		t.Fatal(err)
	}
	root := a.workspaceFolderRoot("u1")
	wsDir := filepath.Join(root, ws.ID)
	writeAt := func(rel, content string) {
		t.Helper()
		p := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// No file at all.
	if c, h, r := a.workspaceAgentsMD("u1", ws.ID); c != "" || h != "" || r != "" {
		t.Fatalf("empty workspace = (%q %q %q), want empty", c, h, r)
	}

	// The .dni/<repo>/ convention (depth 2) is found.
	writeAt(".dni/myrepo/AGENTS.md", "repo conventions")
	c, h, r := a.workspaceAgentsMD("u1", ws.ID)
	if c != "repo conventions" || r != ".dni/myrepo/AGENTS.md" || h == "" {
		t.Fatalf("discovery = (%q %q %q), want the .dni repo's file", c, h, r)
	}

	// A SHALLOWER file (depth 1) beats the depth-2 one.
	writeAt("other/AGENTS.md", "shallow conventions")
	c, _, r = a.workspaceAgentsMD("u1", ws.ID)
	if c != "shallow conventions" || r != "other/AGENTS.md" {
		t.Fatalf("shallow-first = (%q %q), want the depth-1 file", c, r)
	}

	// The ROOT wins outright.
	writeAt("AGENTS.md", "root conventions")
	c, _, r = a.workspaceAgentsMD("u1", ws.ID)
	if c != "root conventions" || r != "" {
		t.Fatalf("root priority = (%q %q), want the root file", c, r)
	}

	// .git and node_modules are never walked; a depth-4 file is past
	// the cap; blank files don't count.
	os.RemoveAll(filepath.Join(wsDir, "AGENTS.md"))
	os.RemoveAll(filepath.Join(wsDir, "other"))
	os.RemoveAll(filepath.Join(wsDir, ".dni"))
	writeAt(".git/AGENTS.md", "vc junk")
	writeAt("node_modules/pkg/AGENTS.md", "dep junk")
	writeAt("a/b/c/d/AGENTS.md", "too deep")
	writeAt("blank/AGENTS.md", "   \n")
	if c, _, r := a.workspaceAgentsMD("u1", ws.ID); c != "" || r != "" {
		t.Fatalf("junk/blank/deep discovered = (%q %q), want nothing", c, r)
	}

	// Equal depth → the lexicographically smaller path.
	writeAt("x/AGENTS.md", "x conventions")
	writeAt("y/AGENTS.md", "y conventions")
	c, _, r = a.workspaceAgentsMD("u1", ws.ID)
	if c != "x conventions" || r != "x/AGENTS.md" {
		t.Fatalf("tie-break = (%q %q), want the lexicographically smaller", c, r)
	}
}

func TestSkillSearchLoadUnload(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()
	testEmbedding(t, a)
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)

	// A global skill (P10) and a workspace workspace-local skill (.SKILLS
	// file).
	if _, err := us.CreateSkill("deploy-cli", "deploys the app", "run the deploy script", nil); err != nil {
		t.Fatal(err)
	}
	out := skToolRun(t, a, ctx, a.execWorkspaceCreate, "u1", `{"title":"W1","description":""}`)
	if !strings.Contains(out, "created workspace") {
		t.Fatalf("workspace create = %s", out)
	}
	w1 := workspaceIDByTitle(t, us, "W1")
	if err := writeWsSkill(a.wsSkillsDir("u1", w1), wsSkillFile{Name: "build-notes", Description: "the build recipe", Content: "make && test"}); err != nil {
		t.Fatal(err)
	}

	// search: the default workspace is active (the always-active default)
	// but holds no skills — only the global tier is visible, and the old
	// "no workspace is loaded" note is gone with the default.
	a.ensureHarnessWorkspace("u1", us)
	out = skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":"the"}`)
	if !strings.Contains(out, "[global] deploy-cli") {
		t.Fatalf("search without workspace = %s (want the global hit)", out)
	}
	if strings.Contains(out, "build-notes") {
		t.Fatalf("skill of an un-pointed workspace is visible: %s", out)
	}
	if strings.Contains(out, "no workspace is loaded") {
		t.Fatalf("the availability note must not appear while the default workspace is active: %s", out)
	}

	// Load the workspace: both tiers come into view.
	out = skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w1+`"}`)
	if !strings.Contains(out, "works in workspace "+w1) {
		t.Fatalf("set_workspace = %s", out)
	}
	out = skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":"the"}`)
	if !strings.Contains(out, "[global] deploy-cli") || !strings.Contains(out, "[workspace "+w1+"] build-notes") {
		t.Fatalf("search with workspace = %s (want both tiers)", out)
	}

	// load: the auto tier resolves to the loaded workspace; the content
	// comes back AND joins the active set (re-injected into the request).
	out = skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"build-notes"}`)
	if !strings.Contains(out, "make && test") || !strings.Contains(out, "workspace "+w1) {
		t.Fatalf("skill_load = %s", out)
	}
	keys := a.activeSkillKeys("u1", convID)
	if len(keys) != 1 || keys[0] != "ws:"+w1+":build-notes" {
		t.Fatalf("active keys = %v", keys)
	}
	// The loaded skill's block is a stored SNAPSHOT: it is rendered at the render point (the
	// compaction), not at load — the load's tool result already carried
	// the content. Render here, then assert the served block. (The
	// block floats at the HEAD of every request's message list — see
	// TestBuildRequestSkillBlockStable for the placement + the
	// prefix-cache invariant — and the frozen row on disk is never
	// touched.)
	if err := a.reRenderSkillBlock(us, "u1", convID); err != nil {
		t.Fatal(err)
	}
	block := a.activeSkillBlock(us, "u1", convID)
	if !strings.Contains(block, "Loaded skills (this conversation)") || !strings.Contains(block, "the build recipe") {
		t.Fatalf("the skill block lacks the loaded skill:\n%s", block)
	}
	row, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(row.FrozenSystemPrompt, "Loaded skills") {
		t.Fatal("the frozen row was modified by a load (it must stay clean)")
	}

	// load a second (global) skill; load is idempotent.
	out = skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"deploy-cli"}`)
	if !strings.Contains(out, "run the deploy script") {
		t.Fatalf("global load = %s", out)
	}
	if n := len(a.activeSkillKeys("u1", convID)); n != 2 {
		t.Fatalf("active keys = %d, want 2", n)
	}
	skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"deploy-cli"}`)
	if n := len(a.activeSkillKeys("u1", convID)); n != 2 {
		t.Fatalf("idempotent load failed: %d keys", n)
	}

	// SWITCH: the previous workspace's loaded skills are evicted (the user
	// decision); globals persist.
	skToolRun(t, a, ctx, a.execWorkspaceCreate, "u1", `{"title":"W2","description":""}`)
	w2 := workspaceIDByTitle(t, us, "W2")
	if err := writeWsSkill(a.wsSkillsDir("u1", w2), wsSkillFile{Name: "w2-note", Description: "a w2 note", Content: "w2 body"}); err != nil {
		t.Fatal(err)
	}
	out = skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w2+`"}`)
	if !strings.Contains(out, "were unloaded") {
		t.Fatalf("switch result missing the eviction: %s", out)
	}
	keys = a.activeSkillKeys("u1", convID)
	if len(keys) != 1 || keys[0] != "global:deploy-cli" {
		t.Fatalf("after switch keys = %v (want only the global)", keys)
	}

	// unload drops a skill from the set.
	out = skToolRun(t, a, ctx, a.execSkillUnload, "u1", `{"name":"deploy-cli"}`)
	if !strings.Contains(out, "stop referencing that skill's content from the block now") {
		t.Fatalf("skill_unload = %s", out)
	}
	if n := len(a.activeSkillKeys("u1", convID)); n != 0 {
		t.Fatalf("after unload keys = %d, want 0", n)
	}
	out = skToolRun(t, a, ctx, a.execSkillUnload, "u1", `{"name":"deploy-cli"}`)
	if !strings.Contains(out, "not loaded") {
		t.Fatalf("unload of an unloaded skill = %s", out)
	}

	// CLEAR: the pointer goes to the stored default (the harness
	// workspace) and the loaded workspace skills are evicted too.
	skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"w2-note"}`)
	out = skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":""}`)
	if !strings.Contains(out, "default workspace") || !strings.Contains(out, "unloaded") {
		t.Fatalf("clear = %s", out)
	}
	defID, _ := harnessWorkspaceID(us)
	if row, _ := us.GetConversation(convID); row.WorkspaceID != defID {
		t.Fatalf("pointer = %q after clear, want the stored default %q", row.WorkspaceID, defID)
	}
	if n := len(a.activeSkillKeys("u1", convID)); n != 0 {
		t.Fatalf("keys after clear = %d, want 0", n)
	}
	_ = dir
}

func TestSkillCreateEditDelete(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)

	// create: the default tier is GLOBAL with no workspace loaded.
	out := skToolRun(t, a, ctx, a.execSkillCreate, "u1", `{"name":"g-skill","description":"a global one","content":"g body"}`)
	if !strings.Contains(out, "created global skill") {
		t.Fatalf("create = %s", out)
	}
	if _, err := us.GetSkillByName("g-skill"); err != nil {
		t.Fatalf("global row missing: %v", err)
	}
	out = skToolRun(t, a, ctx, a.execSkillCreate, "u1", `{"name":"g-skill","description":"x","content":"y"}`)
	if !strings.Contains(out, "already exists") {
		t.Fatalf("duplicate = %s", out)
	}

	// create: the default tier flips to WORKSPACE-LOCAL once a workspace is
	// loaded; the file lands in.SKILLS with the mirrored fields.
	skToolRun(t, a, ctx, a.execWorkspaceCreate, "u1", `{"title":"W1","description":""}`)
	w1 := workspaceIDByTitle(t, us, "W1")
	skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w1+`"}`)
	out = skToolRun(t, a, ctx, a.execSkillCreate, "u1", `{"name":"Ws Skill","description":"a local one","content":"ws body"}`)
	if !strings.Contains(out, "created skill \"Ws Skill\" in workspace "+w1) {
		t.Fatalf("create local = %s", out)
	}
	data, err := os.ReadFile(filepath.Join(a.wsSkillsDir("u1", w1), "ws-skill.json"))
	if err != nil {
		t.Fatalf("skill file missing: %v (slug wrong?)", err)
	}
	var f wsSkillFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if f.Name != "Ws Skill" || f.Description != "a local one" || f.Content != "ws body" || f.CreatedAt == "" {
		t.Fatalf("file = %+v", f)
	}

	// create: tier=workspace with NO loaded workspace needs the id named;
	// a bad id is a structured result.
	skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":""}`)
	out = skToolRun(t, a, ctx, a.execSkillCreate, "u1", `{"name":"named-ws","description":"x","content":"y","tier":"workspace","workspace":"`+w1+`"}`)
	if !strings.Contains(out, "created skill") {
		t.Fatalf("named-workspace create = %s", out)
	}
	out = skToolRun(t, a, ctx, a.execSkillCreate, "u1", `{"name":"bad","description":"x","content":"y","tier":"workspace","workspace":"nope"}`)
	if !strings.Contains(out, "does not exist") {
		t.Fatalf("bad workspace = %s", out)
	}

	// The disk-freeze gate: create AND edit are refused while the user is
	// over the cap.
	a.sched.SetFrozen(func(h string) bool { return true })
	out = skToolRun(t, a, ctx, a.execSkillCreate, "u1", `{"name":"frozen","description":"x","content":"y"}`)
	if !strings.Contains(out, "over their disk cap") {
		t.Fatalf("frozen create = %s", out)
	}
	out = skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"g-skill","old_string":"body","new_string":"bodies"}`)
	if !strings.Contains(out, "over their disk cap") {
		t.Fatalf("frozen edit = %s", out)
	}
	a.sched.SetFrozen(func(h string) bool { return false })

	// edit: one field at a time; unknown skills are named.
	out = skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"g-skill","description":"a global one (edited)"}`)
	if !strings.Contains(out, "updated global skill") {
		t.Fatalf("edit global = %s", out)
	}
	sk, err := us.GetSkillByName("g-skill")
	if err != nil {
		t.Fatal(err)
	}
	if sk.Description != "a global one (edited)" || sk.Content != "g body" {
		t.Fatalf("after edit = %+v (content must be preserved)", sk)
	}
	// edit: the surgical path (the edit_file semantics) — an exact match
	// against the CURRENT content, the closest-region signal on a miss,
	// replace_all for repeats.
	out = skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"g-skill","old_string":"g body","new_string":"g body v2"}`)
	if !strings.Contains(out, "updated global skill") {
		t.Fatalf("surgical edit = %s", out)
	}
	sk, err = us.GetSkillByName("g-skill")
	if err != nil {
		t.Fatal(err)
	}
	if sk.Content != "g body v2" {
		t.Fatalf("after surgical edit = %+v", sk)
	}
	out = skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"g-skill","old_string":"g bodx","new_string":"x"}`)
	if !strings.Contains(out, "no exact match") {
		t.Fatalf("miss = %s (want the closest-region signal)", out)
	}
	out = skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"g-skill","old_string":"v2","new_string":"xy xy"}`)
	if !strings.Contains(out, "updated global skill") {
		t.Fatalf("repeat seed = %s", out)
	}
	out = skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"g-skill","old_string":"xy","new_string":"x"}`)
	if !strings.Contains(out, "occurrences") {
		t.Fatalf("multi without replace_all = %s (want the uniqueness ask)", out)
	}
	out = skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"g-skill","old_string":"xy","new_string":"x","replace_all":true}`)
	if !strings.Contains(out, "updated global skill") {
		t.Fatalf("replace_all = %s", out)
	}
	sk, err = us.GetSkillByName("g-skill")
	if err != nil || sk.Content != "g body x x" {
		t.Fatalf("after replace_all = %+v (%v)", sk, err)
	}
	// The pointer was cleared above — the ws skill is reached by NAMING its
	// workspace (the edit's workspace arg).
	out = skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"Ws Skill","old_string":"ws body","new_string":"ws body v2","tier":"workspace","workspace":"`+w1+`"}`)
	if !strings.Contains(out, "updated skill") {
		t.Fatalf("edit ws = %s", out)
	}
	if f, ok := a.skillContent(us, "u1", skillRef{name: "Ws Skill", tier: "workspace", wsID: w1}); !ok || f.Content != "ws body v2" {
		t.Fatalf("ws skill after edit = %+v", f)
	}
	out = skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"ghost","old_string":"a","new_string":"b"}`)
	if !strings.Contains(out, "no global skill named") {
		t.Fatalf("edit unknown = %s", out)
	}
	out = skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"g-skill"}`)
	if !strings.Contains(out, "at least one") {
		t.Fatalf("edit empty = %s", out)
	}

	// delete: global row, ws file; deleting a LOADED skill also unloads it.
	// (Loading a ws skill needs the pointer set — the availability rule —
	// so point it back.)
	skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w1+`"}`)
	skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"Ws Skill"}`)
	out = skToolRun(t, a, ctx, a.execSkillDelete, "u1", `{"name":"Ws Skill"}`)
	if !strings.Contains(out, "deleted skill") {
		t.Fatalf("delete ws = %s", out)
	}
	if _, err := os.Stat(filepath.Join(a.wsSkillsDir("u1", w1), "ws-skill.json")); !os.IsNotExist(err) {
		t.Fatalf("ws skill file still present: %v", err)
	}
	if n := len(a.activeSkillKeys("u1", convID)); n != 0 {
		t.Fatalf("deleted skill still in the active set: %d keys", n)
	}
	out = skToolRun(t, a, ctx, a.execSkillDelete, "u1", `{"name":"g-skill"}`)
	if !strings.Contains(out, "deleted global skill") {
		t.Fatalf("delete global = %s", out)
	}
	if _, err := us.GetSkillByName("g-skill"); err == nil {
		t.Fatal("global row still present after delete")
	}
	out = skToolRun(t, a, ctx, a.execSkillDelete, "u1", `{"name":"ghost"}`)
	if !strings.Contains(out, "no skill named") {
		t.Fatalf("delete unknown = %s", out)
	}
}

func TestSetWorkspaceTool(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)

	a.ensureHarnessWorkspace("u1", us) // the always-active default
	defID, _ := harnessWorkspaceID(us)
	// The seed's backfill stored the default on this fixture, so the
	// report names the stored pointer.
	out := skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{}`)
	if !strings.Contains(out, "works in workspace "+defID) {
		t.Fatalf("report (none) = %s", out)
	}
	out = skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"nope"}`)
	if !strings.Contains(out, "does not exist") {
		t.Fatalf("bad id = %s", out)
	}
	skToolRun(t, a, ctx, a.execWorkspaceCreate, "u1", `{"title":"W1","description":""}`)
	w1 := workspaceIDByTitle(t, us, "W1")
	out = skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w1+`"}`)
	if !strings.Contains(out, `works in workspace `+w1+` ("W1")`) {
		t.Fatalf("set = %s", out)
	}
	out = skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{}`)
	if !strings.Contains(out, "works in workspace "+w1) {
		t.Fatalf("report (set) = %s", out)
	}
	out = skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w1+`"}`)
	if !strings.Contains(out, "no change") {
		t.Fatalf("same set = %s", out)
	}
}

// TestSearchDefaultWorkspaceScope — the WORKSPACE LOADING section's second
// derived effect: with a workspace loaded, the search tool's file leg
// defaults to it (an explicit workspace arg still overrides; no loaded
// workspace = today's behavior, no file leg).
func TestSearchDefaultWorkspaceScope(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convA, convB, wsID, _, _, _ := seedSearchFixtures(t, a, "u1")
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetConversationWorkspace(convA, wsID); err != nil {
		t.Fatal(err)
	}

	tl, ok := a.tools.Get("user_data_search")
	if !ok {
		t.Fatal("tool \"user_data_search\" not registered")
	}
	run := func(convID string, args map[string]any) string {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		if convID != "" {
			ctx = context.WithValue(ctx, ctxConversationKey, convID)
		}
		out, err := tl.Execute(ctx, "u1", raw)
		if err != nil {
			t.Fatalf("search(%v): %v", args, err)
		}
		return out
	}

	// Loaded conversation: the file leg runs against the loaded workspace
	// with NO explicit workspace arg.
	out := run(convA, map[string]any{"q": "zephyr"})
	if !strings.Contains(out, "scoped to workspace "+wsID) || !strings.Contains(out, "zephyr-notes.md") {
		t.Fatalf("default scope = %s", out)
	}
	// The un-loaded conversation: no file leg (today's behavior).
	out = run(convB, map[string]any{"q": "zephyr"})
	if strings.Contains(out, "WORKSPACE FILES") {
		t.Fatalf("no loaded workspace must not add a file leg: %s", out)
	}
	// An explicit arg still overrides (and the no-context fallback keeps
	// today's behavior: no file leg without a named workspace).
	out = run(convA, map[string]any{"q": "zephyr", "workspace": "nope"})
	if !strings.Contains(out, "does not exist") && !strings.Contains(out, "unknown workspace") {
		t.Fatalf("bad explicit workspace = %s", out)
	}
	out = run("", map[string]any{"q": "zephyr"})
	if strings.Contains(out, "WORKSPACE FILES") {
		t.Fatalf("no conversation context must not add a file leg: %s", out)
	}
}

// TestSkillSetSurvivesRestart — the v11 amendment (the user): the active
// set is STATE on the conversation row (skill_set), not a runtime handle
// — a fresh Agent over the same data dir restores the set, and the
// render point (the compaction) rebuilds the block from the stored
// identifiers (the content re-read, so a skill edited while loaded
// renders its CURRENT content, and the loaded context is intact across
// the restart).
func TestSkillSetSurvivesRestart(t *testing.T) {
	a, cfg, dir := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)

	if _, err := us.CreateSkill("deploy-cli", "deploys the app", "run the deploy script", nil); err != nil {
		t.Fatal(err)
	}
	skToolRun(t, a, ctx, a.execWorkspaceCreate, "u1", `{"title":"W1","description":""}`)
	w1 := workspaceIDByTitle(t, us, "W1")
	if err := writeWsSkill(a.wsSkillsDir("u1", w1), wsSkillFile{Name: "build-notes", Description: "the build recipe", Content: "make && test"}); err != nil {
		t.Fatal(err)
	}
	skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w1+`"}`)
	skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"build-notes"}`)
	skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"deploy-cli"}`)
	if keys := a.activeSkillKeys("u1", convID); len(keys) != 2 {
		t.Fatalf("keys before restart = %v", keys)
	}
	// Edited while loaded: the content is re-read, never cached.
	skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"deploy-cli","old_string":"the deploy script","new_string":"the deploy script (v2)"}`)

	// The RESTART: a fresh Agent over the same data dir.
	a2, err := New(cfg, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer a2.Close()
	us2, err := a2.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if keys := a2.activeSkillKeys("u1", convID); len(keys) != 2 {
		t.Fatalf("restarted agent's keys = %v (want the two loaded)", keys)
	}
	// Snapshot semantics: for a
	// conversation created under this build the block renders at the
	// render point (the compaction), not on load — what survived the
	// restart is the SET, and the render re-reads the sources (a skill
	// edited while loaded renders its CURRENT content).
	if block := a2.activeSkillBlock(us2, "u1", convID); block != "" {
		t.Fatalf("block before the render point = %q (want empty — not yet rendered)", block)
	}
	if err := a2.reRenderSkillBlock(us2, "u1", convID); err != nil {
		t.Fatal(err)
	}
	block := a2.activeSkillBlock(us2, "u1", convID)
	if !strings.Contains(block, "Loaded skills (this conversation)") ||
		!strings.Contains(block, "make && test") ||
		!strings.Contains(block, "run the deploy script (v2)") {
		t.Fatalf("restarted agent's rendered block lacks the loaded skills:\\n%s", block)
	}
}

// TestSkillBlockPrunesUnresolvable — keys whose skills no longer exist
// (or whose workspace is gone) never linger: the workspace-delete
// cascade scrubs its ws keys from the pointing conversations' sets (same
// tx as the pointer clear), and the render prunes any remaining stale
// key (self-heal) instead of failing the request.
func TestSkillBlockPrunesUnresolvable(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)

	if _, err := us.CreateSkill("temp", "a temp skill", "temp body", nil); err != nil {
		t.Fatal(err)
	}
	skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"temp"}`)
	skToolRun(t, a, ctx, a.execWorkspaceCreate, "u1", `{"title":"W1","description":""}`)
	w1 := workspaceIDByTitle(t, us, "W1")
	if err := writeWsSkill(a.wsSkillsDir("u1", w1), wsSkillFile{Name: "note", Description: "a note", Content: "note body"}); err != nil {
		t.Fatal(err)
	}
	skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w1+`"}`)
	skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"note"}`)

	// Delete the workspace: the cascade reassigns the pointer to the
	// harness workspace AND scrubs the ws key from the set (same tx).
	if err := us.DeleteWorkspace(w1); err != nil {
		t.Fatal(err)
	}
	row, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	defID, _ := harnessWorkspaceID(us)
	if row.WorkspaceID != defID {
		t.Fatalf("pointer not reassigned by the cascade: %q, want the harness workspace %q", row.WorkspaceID, defID)
	}
	if keys := store.ParseSkillSet(row.SkillSet); len(keys) != 1 || keys[0] != "global:temp" {
		t.Fatalf("cascade did not scrub the ws key: %v", keys)
	}

	// Delete the last (global) skill: the serve path serves the stored
	// snapshot (never rendered here — empty), and the render point
	// prunes the stale key from the stored set (self-heal) and renders
	// an empty block.
	if err := us.DeleteSkill("temp"); err != nil {
		t.Fatal(err)
	}
	if err := a.reRenderSkillBlock(us, "u1", convID); err != nil {
		t.Fatal(err)
	}
	if block := a.activeSkillBlock(us, "u1", convID); block != "" {
		t.Fatalf("block after all skills are gone = %q (want empty)", block)
	}
	if row, _ := us.GetConversation(convID); row.SkillSet != "" {
		t.Fatalf("stored set not pruned: %q", row.SkillSet)
	}
}

// TestHarnessSkills — the harness tier — the skills the build ships (the
// embedded set): search offers them
// with the tier marker (always available, no workspace needed), load pulls
// the body from the BUILD (active-set key "harness:<name>"), create/edit/
// delete refuse the name (the reservation / read-only), and a hidden
// harness skill is not offered (per-user user_state) but stays loadable.
func TestHarnessSkills(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	testEmbedding(t, a)
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)

	// The build ships the 'research' harness skill (the embedded set —
	// the general multi-part working procedure, one loop / four modes).

	// The build also ships the 'email-branding' harness skill (the
	// on-brand rich-HTML mail procedure; the brand doc it reads is
	// seeded by ensureHarnessWorkspace).
	if s := skills.ByName("agent-email"); s == nil || !strings.Contains(s.Description, "brand doc") {
		t.Fatalf("email-branding harness skill missing or wrong: %+v", s)
	}

	// search offers it with the tier marker — no workspace involved.
	out := skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":"research"}`)
	if !strings.Contains(out, "[harness] research") {
		t.Fatalf("search = %s (want the [harness] hit)", out)
	}

	// load (auto tier: no user skill holds the name → resolves to the
	// harness copy); the body comes from the build and joins the active
	// set under "harness:research".
	out = skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"research"}`)
	if !strings.Contains(out, `loaded skill "research" (harness (ships with bevin))`) || !strings.Contains(out, "THE LOOP") {
		t.Fatalf("load = %s", out)
	}
	if keys := a.activeSkillKeys("u1", convID); len(keys) != 1 || keys[0] != "harness:research" {
		t.Fatalf("active keys = %v (want [harness:research])", keys)
	}
	// The block is a stored SNAPSHOT:
	// it renders at the render point, re-reading the body from the BUILD
	// (never a store row) — the design's release-atomic update: what the
	// build ships is what loads.
	if err := a.reRenderSkillBlock(us, "u1", convID); err != nil {
		t.Fatal(err)
	}
	if block := a.activeSkillBlock(us, "u1", convID); !strings.Contains(block, "THE LOOP") {
		t.Fatalf("the rendered skill block lacks the harness skill:\n%s", block)
	}
	// A store row was never created.
	if _, err := us.GetSkillByName("research"); err == nil {
		t.Fatal("a harness load created a global skill row (it must not)")
	}

	// The name is reserved: skill_create refuses it (the user can't hold a
	// harness name either — same rule).
	out = skToolRun(t, a, ctx, a.execSkillCreate, "u1", `{"name":"research","description":"x","content":"y"}`)
	if !strings.Contains(out, "taken by a harness skill") {
		t.Fatalf("create = %s (want the name reservation)", out)
	}
	// edit + delete refuse the read-only tier (auto resolution finds the
	// harness copy).
	out = skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"research","old_string":"a","new_string":"b"}`)
	if !strings.Contains(out, "read-only") {
		t.Fatalf("edit = %s (want the read-only refusal)", out)
	}
	out = skToolRun(t, a, ctx, a.execSkillDelete, "u1", `{"name":"research"}`)
	if !strings.Contains(out, "read-only") {
		t.Fatalf("delete = %s (want the read-only refusal)", out)
	}

	// HIDE (per-user, the user_state row): skill_search stops offering it.
	if err := us.SetUserState(store.UserStateKeyHiddenHarnessSkills, `["research"]`); err != nil {
		t.Fatal(err)
	}
	out = skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":"research"}`)
	if strings.Contains(out, "[harness] research") {
		t.Fatalf("hidden harness skill still offered: %s", out)
	}
	//...but an explicit load still works (hiding is an offering choice,
	// not an erasure), and unload clears it.
	out = skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"research","tier":"harness"}`)
	if !strings.Contains(out, "loaded skill") && !strings.Contains(out, "was already loaded") {
		t.Fatalf("explicit harness load while hidden = %s", out)
	}
	out = skToolRun(t, a, ctx, a.execSkillUnload, "u1", `{"name":"research"}`)
	if !strings.Contains(out, "unloaded skill") {
		t.Fatalf("unload = %s", out)
	}
	if n := len(a.activeSkillKeys("u1", convID)); n != 0 {
		t.Fatalf("keys after unload = %d, want 0", n)
	}
	// Unknown names still get the tier-specific "no X skill" message.
	out = skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"ghost","tier":"harness"}`)
	if !strings.Contains(out, "no harness skill named") {
		t.Fatalf("harness load of unknown = %s", out)
	}
}

// TestLoadedSkills — the chat UI's loaded-skills popover data (the
// context bar's info icon): the conversation's STORED set resolved
// against the live sources, sorted by name — the same per-key
// resolution the model's active skill block uses, so the popover never
// lists a row the model does not see. Unresolvable keys (a global skill
// that never existed, a harness skill the build no longer ships, a
// workspace-local skill with no file) are dropped, not shown.
func TestLoadedSkills(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)

	// Live sources: two global skills + one workspace-local skill.
	if _, err := us.CreateSkill("alpha", "the first skill", "alpha body", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateSkill("beta", "the second skill", "beta body", nil); err != nil {
		t.Fatal(err)
	}
	skToolRun(t, a, ctx, a.execWorkspaceCreate, "u1", `{"title":"W1","description":""}`)
	wss, _ := us.ListWorkspaces()
	w1 := wss[0].ID
	if err := writeWsSkill(a.wsSkillsDir("u1", w1), wsSkillFile{Name: "local", Description: "a workspace-local skill", Content: "local body"}); err != nil {
		t.Fatal(err)
	}
	skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w1+`"}`)
	// The stored set: the live keys (UNsorted, to pin the sort) + the
	// build-shipped harness skill + three unresolvable keys.
	if err := us.SetConversationSkillSet(convID, []string{
		"global:beta", "ws:" + w1 + ":local", "harness:research", "global:alpha",
		"global:ghost", "harness:nope", "ws:" + w1 + ":missing",
	}); err != nil {
		t.Fatal(err)
	}
	researchDesc := ""
	if s := skills.ByName("research"); s != nil {
		researchDesc = s.Description
	}
	want := []struct {
		name, desc, scope, wsid string
	}{
		{"alpha", "the first skill", "global", ""},
		{"beta", "the second skill", "global", ""},
		{"local", "a workspace-local skill", "workspace-local", w1},
		{"research", researchDesc, "harness", ""},
	}
	got := a.LoadedSkills("u1", convID)
	if len(got) != len(want) {
		t.Fatalf("LoadedSkills = %+v (want %d rows)", got, len(want))
	}
	for i := range want {
		if got[i].Name != want[i].name || got[i].Description != want[i].desc || got[i].Scope != want[i].scope || got[i].WorkspaceID != want[i].wsid {
			t.Fatalf("row %d = %+v (want name=%q desc=%q scope=%q wsid=%q)", i, got[i], want[i].name, want[i].desc, want[i].scope, want[i].wsid)
		}
	}

	// A source going away drops its row: deleting the global skill and
	// the workspace (the cascade clears the pointer, so the ws key
	// stops resolving) each prune the set the popover would show.
	if err := us.DeleteSkill("beta"); err != nil {
		t.Fatal(err)
	}
	if err := us.DeleteWorkspace(w1); err != nil {
		t.Fatal(err)
	}
	got = a.LoadedSkills("u1", convID)
	if len(got) != 2 || got[0].Name != "alpha" || got[0].Scope != "global" || got[1].Name != "research" || got[1].Scope != "harness" {
		t.Fatalf("after deletes = %+v (want alpha + research only)", got)
	}
}
