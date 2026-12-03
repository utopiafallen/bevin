package agent

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// The SKILL SYSTEM section's agent-side behavior: load telemetry
// (every tier records a load), the write-time gates (size cap,
// near-dup advisory), the unused heuristic, and the tool-surface diff.

// TestSkillLoadTelemetryAllTiers: every successful skill_load records a
// load against the skill's TIER — the P10 columns (global), the .SKILLS
// file's fields (workspace), the user_state harness_skill_loads map
// (harness); a reload counts. The hook env's MaxSkillUpdatedAt maxes the
// global rows AND every workspace's .SKILLS files (the harness tier
// excluded — release-atomic).
func TestSkillLoadTelemetryAllTiers(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)

	// GLOBAL: two loads (the second is a reload — it counts too).
	if _, err := us.CreateSkill("deploy-cli", "deploys the app", "run the deploy script", nil); err != nil {
		t.Fatal(err)
	}
	skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"deploy-cli"}`)
	skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"deploy-cli"}`)
	sk, err := us.GetSkillByName("deploy-cli")
	if err != nil {
		t.Fatal(err)
	}
	if sk.LoadCount != 2 {
		t.Fatalf("global load_count = %d, want 2 (a reload counts)", sk.LoadCount)
	}
	if sk.LastLoadedAt == "" {
		t.Fatal("global last_loaded_at empty")
	}

	// WORKSPACE: the .SKILLS file carries the same two fields.
	skToolRun(t, a, ctx, a.execWorkspaceCreate, "u1", `{"title":"W1","description":""}`)
	wss, err := us.ListWorkspaces()
	if err != nil || len(wss) != 1 {
		t.Fatalf("workspaces = %+v, %v", wss, err)
	}
	w1 := wss[0].ID
	if err := writeWsSkill(a.wsSkillsDir("u1", w1), wsSkillFile{Name: "build-notes", Description: "the build recipe", Content: "make && test"}); err != nil {
		t.Fatal(err)
	}
	skToolRun(t, a, ctx, a.execSetWorkspace, "u1", `{"workspace_id":"`+w1+`"}`)
	skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"build-notes"}`)
	f, ok := a.skillContent(us, "u1", skillRef{name: "build-notes", tier: "workspace", wsID: w1})
	if !ok {
		t.Fatal("ws skill missing after load")
	}
	if f.LoadCount != 1 || f.LastLoadedAt == "" {
		t.Fatalf("ws file telemetry = %+v, want count 1 + a stamp", f)
	}

	// HARNESS: the user_state map (release-atomic — no store row).
	skToolRun(t, a, ctx, a.execSkillLoad, "u1", `{"name":"research","tier":"harness"}`)
	v, ok, err := us.GetUserState(store.UserStateKeyHarnessSkillLoads)
	if err != nil || !ok {
		t.Fatalf("harness_skill_loads missing (ok=%v, err=%v)", ok, err)
	}
	var loads map[string]harnessSkillLoad
	if err := json.Unmarshal([]byte(v), &loads); err != nil {
		t.Fatal(err)
	}
	if loads["research"].Count != 1 || loads["research"].Last == "" {
		t.Fatalf("harness load entry = %+v, want count 1 + a stamp", loads["research"])
	}
	if _, err := us.GetSkillByName("research"); err == nil {
		t.Fatal("a harness load created a global skill row (it must not)")
	}

	// The hook env's change trigger: the newest stamp over the global
	// rows + the ws files (both just touched → ~now).
	e := a.newHookEnv("u1")
	n, err := e.MaxSkillUpdatedAt()
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(time.Unix(n, 0)); d > time.Minute || d < -time.Minute {
		t.Fatalf("MaxSkillUpdatedAt = %d (%v), want ~now", n, time.Unix(n, 0))
	}
}

// TestSkillWriteGates: the design's write-time enforcement — the size
// cap (create AND edit: a structured result, nothing written) and the
// create-time near-dup advisory (surfaced, never refused — the curation
// pass performs the merge).
func TestSkillWriteGates(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)

	over := strings.Repeat("x", skillContentMaxBytes+1)

	// CREATE cap: refused, nothing created.
	out := skToolRun(t, a, ctx, a.execSkillCreate, "u1", `{"name":"big","description":"d","content":"`+over+`"}`)
	if !strings.Contains(out, "content is too long") {
		t.Fatalf("create cap = %s", out)
	}
	if _, err := us.GetSkillByName("big"); err == nil {
		t.Fatal("over-cap skill was created")
	}

	// EDIT cap: refused, the content is preserved.
	skToolRun(t, a, ctx, a.execSkillCreate, "u1", `{"name":"small","description":"d","content":"keep me"}`)
	out = skToolRun(t, a, ctx, a.execSkillEdit, "u1", `{"name":"small","content":"`+over+`"}`)
	if !strings.Contains(out, "content is too long") {
		t.Fatalf("edit cap = %s", out)
	}
	if sk, err := us.GetSkillByName("small"); err != nil || sk.Content != "keep me" {
		t.Fatalf("content after refused edit = %+v (err %v)", sk, err)
	}

	// NEAR-DUP advisory: a second "deploys the app" skill is created
	// (advisory, not refusal) and the result names the incumbent.
	skToolRun(t, a, ctx, a.execSkillCreate, "u1", `{"name":"deploy-cli","description":"deploys the app","content":"run the deploy script"}`)
	out = skToolRun(t, a, ctx, a.execSkillCreate, "u1", `{"name":"deploy-cli-two","description":"deploys the app","content":"run it a second way"}`)
	if !strings.Contains(out, `resembles the existing skill "deploy-cli"`) {
		t.Fatalf("near-dup advisory missing: %s", out)
	}
	if _, err := us.GetSkillByName("deploy-cli-two"); err != nil {
		t.Fatalf("advisory must not refuse the create: %v", err)
	}

	// No advisory for an unrelated skill.
	out = skToolRun(t, a, ctx, a.execSkillCreate, "u1", `{"name":"zephyr-notes","description":"notes about the zephyr wind","content":"z"}`)
	if strings.Contains(out, "resembles") {
		t.Fatalf("spurious near-dup advisory: %s", out)
	}
}

// TestNearDupSkill: the Jaccard gate over lowercased name+description
// tokens — case-insensitive, same-name candidates skipped, below the
// threshold is no advisory, empty tokens never match.
func TestNearDupSkill(t *testing.T) {
	cands := []wsSkillFile{
		{Name: "Deploy CLI", Description: "deploys the app to production over ssh"},
		{Name: "deploy-cli", Description: "a different skill that happens to share the name"},
		{Name: "mail-notes", Description: "how the mail relay is configured"},
	}
	// Case-insensitive match above the 0.5 threshold (the description
	// tokens dominate; the hyphenated names are single distinct tokens).
	if name, score := nearDupSkill(cands, "deploy-cli", "deploys the app to production over ssh"); name != "Deploy CLI" || score < skillNearDupJaccard {
		t.Fatalf("case-insensitive: (%q, %v)", name, score)
	}
	// Same name is never its own near-dup (the exact-name duplicate is
	// the separate "already exists" path) — even with full token overlap.
	if name, _ := nearDupSkill(cands, "deploy-cli", "a different skill that happens to share the name"); name != "" {
		t.Fatalf("same-name candidate must be skipped: %q", name)
	}
	// Disjoint tokens: below threshold.
	if name, _ := nearDupSkill(cands, "vhd-formatting", "resizing the block-CIM vhd"); name != "" {
		t.Fatalf("disjoint tokens matched: %q", name)
	}
	// Empty tokens: no match.
	if name, _ := nearDupSkill(cands, "", ""); name != "" {
		t.Fatalf("empty tokens matched: %q", name)
	}
}

// TestSkillUnusedHeuristic: the design's starting heuristic (tunable
// constants) — too few loads, never loaded, or no load within the 90-day
// window; an unreadable stamp counts as unused.
func TestSkillUnusedHeuristic(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-24 * time.Hour).Format(time.RFC3339)
	stale := now.Add(-100 * 24 * time.Hour).Format(time.RFC3339)
	cases := []struct {
		total int64
		last  string
		want  bool
		why   string
	}{
		{4, recent, true, "below the 5-load minimum"},
		{5, "", true, "never loaded"},
		{5, stale, true, "no load within 90 days"},
		{5, recent, false, "enough loads, recent"},
		{100, "not-a-timestamp", true, "unreadable stamp"},
	}
	for _, c := range cases {
		if got := skillUnused(c.total, c.last, now); got != c.want {
			t.Errorf("skillUnused(%d, %q) = %v, want %v (%s)", c.total, c.last, got, c.want, c.why)
		}
	}
}

// TestSyncToolSurface: the startup/first-open comparison — unset records
// the baseline (no diff); changed records the PENDING diff (removed +
// added) and moves the stored surface to current; a repeat sync is a
// no-op while the diff waits for the curation pass to consume it; an
// unreadable stored surface is treated as unset (re-baselined, never a
// spurious "everything added" diff).
func TestSyncToolSurface(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}

	current := a.tools.Names()
	curJSON, _ := json.Marshal(current)

	// The first open (above) already ran the sync: baseline recorded,
	// no diff.
	stored, ok, err := us.GetUserState(store.UserStateKeyToolSurface)
	if err != nil || !ok || stored != string(curJSON) {
		t.Fatalf("baseline = %q (ok=%v, err=%v), want the current surface", stored, ok, err)
	}
	if d := pendingToolSurfaceDiff(us); d != nil {
		t.Fatalf("baseline sync recorded a diff: %+v", d)
	}

	// The surface moved: one real tool vanished, one phantom appears in
	// the old list (a removed tool in the NEW list is impossible —
	// "removed" = present before, gone now).
	removedTool := "remember"
	phantom := "phantom-tool"
	old := make([]string, 0, len(current)+1)
	for _, n := range current {
		if n != removedTool {
			old = append(old, n)
		}
	}
	old = append(old, phantom)
	sort.Strings(old)
	oldJSON, _ := json.Marshal(old)
	if err := us.SetUserState(store.UserStateKeyToolSurface, string(oldJSON)); err != nil {
		t.Fatal(err)
	}
	a.syncToolSurface(us)

	d := pendingToolSurfaceDiff(us)
	if d == nil {
		t.Fatal("no pending diff after the surface moved")
	}
	if len(d.Removed) != 1 || d.Removed[0] != phantom || len(d.Added) != 1 || d.Added[0] != removedTool {
		t.Fatalf("diff = %+v, want removed [phantom-tool] added [remember]", d)
	}
	if d.At == "" {
		t.Fatal("diff timestamp missing")
	}
	// The stored surface moved to current (the next sync compares
	// against it).
	if stored, _, _ := us.GetUserState(store.UserStateKeyToolSurface); stored != string(curJSON) {
		t.Fatalf("stored surface = %q, want current", stored)
	}

	// A repeat sync is a no-op: the pending diff survives until the
	// curation pass's DONE consumes it.
	a.syncToolSurface(us)
	if d2 := pendingToolSurfaceDiff(us); d2 == nil || len(d2.Removed) != 1 {
		t.Fatalf("repeat sync lost the pending diff: %+v", d2)
	}

	// Unreadable stored surface: re-baselined, no diff.
	if err := us.DeleteUserState(store.UserStateKeyToolSurfaceChanged); err != nil {
		t.Fatal(err)
	}
	if err := us.SetUserState(store.UserStateKeyToolSurface, "not-json"); err != nil {
		t.Fatal(err)
	}
	a.syncToolSurface(us)
	if d := pendingToolSurfaceDiff(us); d != nil {
		t.Fatalf("unreadable surface produced a diff: %+v", d)
	}
	if stored, _, _ := us.GetUserState(store.UserStateKeyToolSurface); stored != string(curJSON) {
		t.Fatalf("unreadable surface was not re-baselined: %q", stored)
	}
}

// TestSkillCurationDescriptionTemplate pins the pass's framing: the
// closed scope, the out-of-scope harness tier, the taxonomy, the
// tool-surface repair, the unused handling, and the advance_task final
// step — with every bound value as a {{context.x}} placeholder (the
// engine's context binding substitutes at spawn).
func TestSkillCurationDescriptionTemplate(t *testing.T) {
	for _, ph := range []string{
		"{{context.mem_end}}", "{{context.tools}}",
		"{{context.removed_tools}}", "{{context.added_tools}}",
		"{{context.unused}}",
	} {
		if !strings.Contains(skillCurationDescriptionTemplate, ph) {
			t.Errorf("description template missing placeholder %s", ph)
		}
	}
	for _, must := range []string{
		"OUT OF SCOPE", "REPEATABLE PROCEDURE", "advance_task",
	} {
		if !strings.Contains(skillCurationDescriptionTemplate, must) {
			t.Errorf("description template missing %q", must)
		}
	}
	// The periodic cadence is spliced from the named constant (one
	// source of truth) — the hook must carry the same seconds.
	wantPeriod := fmt.Sprintf(">= %d", int64(skillCurationPeriod.Seconds()))
	if !strings.Contains(skillCurationHook, wantPeriod) {
		t.Errorf("hook missing the spliced periodic constant (%s)", wantPeriod)
	}
}
