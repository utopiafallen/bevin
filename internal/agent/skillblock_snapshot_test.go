package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/profile"
	"github.com/utopiafallen/bevin/internal/provider"
)

// The SKILL BLOCK SNAPSHOT section (design log, 2026-12-03): the skill
// block a conversation carries is a STORED SNAPSHOT rendered at the
// compaction (the only re-render point) — load and unload never
// re-render (their tool results carry the content / the invalidation),
// so a skill edit session spanning K turns no longer forces K prefix
// re-encodes. The workspace root's AGENTS.md rides the tail of the
// harness code skill's section while it is active, with a content hash
// the UI's staleness hint compares live.

// TestSkillBlockSnapshotFrozenBetweenCompactions is the design's test
// pin: load a skill, edit its source — the block stays UNCHANGED (no
// per-turn / per-edit invalidation) — and the render point (the
// compaction) is where the new content lands.
func TestSkillBlockSnapshotFrozenBetweenCompactions(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)

	if _, err := us.CreateSkill("deploy-cli", "deploys the app", "run the deploy script", nil); err != nil {
		t.Fatal(err)
	}
	out := skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"deploy-cli"}`)
	if !strings.Contains(out, "run the deploy script") {
		t.Fatalf("skill_load = %s", out)
	}
	// The snapshot is empty until the first render point: the loaded
	// content rides the load's TOOL RESULT, not the block.
	if block := a.activeSkillBlock(us, "u1", convID); block != "" {
		t.Fatalf("block before the first render point = %q (want empty)", block)
	}

	// Edit the source: nothing invalidates (the design's core rule).
	skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"deploy-cli","content":"run the deploy script (v2)"}`)
	if block := a.activeSkillBlock(us, "u1", convID); block != "" {
		t.Fatalf("block after a source edit = %q (want still empty — no invalidation)", block)
	}

	// The render point (the compaction) picks up the CURRENT source.
	if err := a.reRenderSkillBlock(us, "u1", convID); err != nil {
		t.Fatal(err)
	}
	block := a.activeSkillBlock(us, "u1", convID)
	if !strings.Contains(block, "Loaded skills (this conversation)") || !strings.Contains(block, "run the deploy script (v2)") {
		t.Fatalf("rendered block lacks the current content:\n%s", block)
	}

	// A further edit inside the compaction interval: the served bytes are
	// FROZEN (this is what keeps the KV prefix cache alive).
	skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"deploy-cli","content":"run the deploy script (v3)"}`)
	if again := a.activeSkillBlock(us, "u1", convID); again != block {
		t.Fatalf("block changed inside the compaction interval:\nold:\n%s\nnew:\n%s", block, again)
	}

	// The next render point carries v3.
	if err := a.reRenderSkillBlock(us, "u1", convID); err != nil {
		t.Fatal(err)
	}
	if block := a.activeSkillBlock(us, "u1", convID); !strings.Contains(block, "run the deploy script (v3)") {
		t.Fatalf("second rendered block lacks v3:\n%s", block)
	}
}

// TestSkillBlockAgentsMDAppend — the AGENTS.md section: appended at the
// tail of the harness code skill's section while it is active (the file
// content + the post-edit compaction guidance), the content hash stored
// at the render, and the UI staleness status (ok / stale / none) over
// out-of-band file changes.
func TestSkillBlockAgentsMDAppend(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)

	skToolRun(t, a, ctx, a.execWorkspaceCreate, "u1", `{"title":"W1","description":""}`)
	wss, err := us.ListWorkspaces()
	if err != nil || len(wss) != 1 {
		t.Fatalf("workspaces = %+v, %v", wss, err)
	}
	w1 := wss[0].ID
	agentsPath := filepath.Join(a.workspaceFolderRoot("u1"), w1, "AGENTS.md")
	v1 := "Always run make test before committing.\n"
	if err := os.MkdirAll(filepath.Dir(agentsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentsPath, []byte(v1), 0o644); err != nil {
		t.Fatal(err)
	}

	skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w1+`"}`)
	// The harness code skill (auto tier: no user skill holds the name).
	out := skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"code"}`)
	if !strings.Contains(out, "loaded skill") {
		t.Fatalf("code skill load = %s", out)
	}

	// Render: the AGENTS.md section rides the code skill's tail, with the
	// post-edit guidance, and the hash is stored.
	if err := a.reRenderSkillBlock(us, "u1", convID); err != nil {
		t.Fatal(err)
	}
	block := a.activeSkillBlock(us, "u1", convID)
	for _, want := range []string{"### Project conventions (AGENTS.md)", v1, "call compact_context"} {
		if !strings.Contains(block, want) {
			t.Fatalf("rendered block lacks %q:\n%s", want, block)
		}
	}
	row, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(v1))
	if row.SkillBlockAgentsHash == nil || *row.SkillBlockAgentsHash != hex.EncodeToString(sum[:]) {
		t.Fatalf("stored agents hash = %v, want %x", row.SkillBlockAgentsHash, sum)
	}
	if got := a.AgentsMDStatus("u1", convID); got != "ok" {
		t.Fatalf("AgentsMDStatus = %q, want ok", got)
	}

	// Out-of-band edit: the status flips to stale, the served block stays
	// the (now stale) render — frozen until the next render point.
	v2 := "Always run make test AND make lint before committing.\n"
	if err := os.WriteFile(agentsPath, []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := a.AgentsMDStatus("u1", convID); got != "stale" {
		t.Fatalf("AgentsMDStatus after out-of-band edit = %q, want stale", got)
	}
	if again := a.activeSkillBlock(us, "u1", convID); again != block {
		t.Fatalf("block changed after an out-of-band edit:\nold:\n%s\nnew:\n%s", block, again)
	}

	// The render point refreshes the section + the hash.
	if err := a.reRenderSkillBlock(us, "u1", convID); err != nil {
		t.Fatal(err)
	}
	if block := a.activeSkillBlock(us, "u1", convID); !strings.Contains(block, v2) {
		t.Fatalf("refreshed block lacks the new conventions:\n%s", block)
	}
	if got := a.AgentsMDStatus("u1", convID); got != "ok" {
		t.Fatalf("AgentsMDStatus after refresh = %q, want ok", got)
	}

	// File deleted out-of-band: stale again (the loaded copy refers to a
	// file that no longer exists).
	if err := os.Remove(agentsPath); err != nil {
		t.Fatal(err)
	}
	if got := a.AgentsMDStatus("u1", convID); got != "stale" {
		t.Fatalf("AgentsMDStatus after deletion = %q, want stale", got)
	}

	// The code skill unloaded: no append, the hash goes empty (nothing to
	// compare), and the status is not comparable.
	skToolRun(t, a, ctx, a.execSkillUnload, "u1", `{"name":"code"}`)
	if err := a.reRenderSkillBlock(us, "u1", convID); err != nil {
		t.Fatal(err)
	}
	row, err = us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if row.SkillBlockAgentsHash == nil || *row.SkillBlockAgentsHash != "" {
		t.Fatalf("hash after the code skill left = %v, want empty", row.SkillBlockAgentsHash)
	}
	if got := a.AgentsMDStatus("u1", convID); got != "none" {
		t.Fatalf("AgentsMDStatus with nothing appended = %q, want none", got)
	}
}

// TestCompactContextRerendersSkillBlock is the e2e wiring: a real
// mid-turn compaction (the model's compact_context call — the path the
// embedded AGENTS.md guidance points at) re-renders the snapshot, so the
// summary, the marker's "to" estimate, and every later request carry the
// skill sources AS THEY ARE AT THE COMPACTION.
func TestCompactContextRerendersSkillBlock(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	// Same calibration as TestCompactContextToolMidTurn: the seed's
	// estimate stays under the budget, so only the tool's forced
	// compaction fires.
	cfg.Models[0].MaxContext = 1500
	if got := summarizeBudget(cfg.Models[0].MaxContext, profile.Default()); got != 1200 {
		t.Fatalf("test calibration: budget = %d, want 1200 (recalibrate MaxContext)", got)
	}
	convID, us := newTestConversation(t, a, "u1")
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	seedTurns(t, us, convID, conv.ActiveModelID, 6)

	// A skill loaded AND edited before the turn: the compaction's
	// re-render must carry the CURRENT source (v2), not v1 and not
	// nothing (the snapshot was empty before this render point).
	ctx := skCtx(t, convID)
	if _, err := us.CreateSkill("deploy-cli", "deploys the app", "run the deploy script", nil); err != nil {
		t.Fatal(err)
	}
	skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"deploy-cli"}`)
	skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"deploy-cli","content":"run the deploy script (v2)"}`)

	fp := &fakeProvider{
		toolCalls:      []provider.ToolCall{{Name: "compact_context", Arguments: `{}`}},
		summarizeReply: "the folded summary",
		replies:        []string{"narration", "final"},
	}
	a.providers["m1"] = fp
	_, reply, err := a.Turn(context.Background(), "u1", convID, "go", nil, nil)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "final" {
		t.Fatalf("reply = %q, want %q", reply, "final")
	}

	// The compaction ran (a summary row exists).
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var summaries int
	for _, m := range msgs {
		if m.Role == roleSummary {
			summaries++
		}
	}
	if summaries != 1 {
		t.Fatalf("summaries = %d, want 1 (the tool's forced compaction)", summaries)
	}

	// The stored snapshot now carries the CURRENT source — the re-render
	// ran inside the compaction.
	row, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if row.SkillBlock == nil {
		t.Fatal("the compaction did not store a skill block snapshot")
	}
	if !strings.Contains(*row.SkillBlock, "run the deploy script (v2)") {
		t.Fatalf("snapshot after the compaction lacks the current source:\n%s", *row.SkillBlock)
	}
	if again := a.activeSkillBlock(us, "u1", convID); again != *row.SkillBlock {
		t.Fatalf("served block diverged from the stored snapshot:\n%s\nvs\n%s", again, *row.SkillBlock)
	}
}
