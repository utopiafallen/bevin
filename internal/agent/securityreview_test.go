package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// TestSecurityReviewToolSurface pins the reviewer's hijack-worst-case
// property (the design log's AUDIT step 5): in the review
// conversation the WHOLE surface is the read-only whitelist — every
// action/exfiltration/write tool is out, and a tool that is neither in
// the whitelist nor a current surface tool stays out by default (the
// whitelist is absolute: the default for a security control is OUT).
func TestSecurityReviewToolSurface(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.UserStoreFor("alice")
	if err != nil {
		t.Fatal(err)
	}

	// A review conversation: owned by the built-in's task (the title
	// is the built-in's identity — the curationConv precedent).
	task, err := us.CreateTaskNew(store.TaskNew{Title: SecurityReviewTaskTitle, Description: "the review work order"})
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("task: "+SecurityReviewTaskTitle, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetTaskConversation(task.ID, conv.ID); err != nil {
		t.Fatal(err)
	}
	// The link sets owner_task_id — re-fetch (the CreateConversation
	// pointer predates it).
	conv, err = us.GetConversation(conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if conv.OwnerTaskID == nil || *conv.OwnerTaskID != task.ID {
		t.Fatalf("owner_task_id = %v, want the review task", conv.OwnerTaskID)
	}

	tools := a.wireTools(us, conv, "alice")
	names := map[string]bool{}
	for _, tl := range tools {
		names[tl.Name] = true
	}
	if len(tools) == 0 {
		t.Fatal("the review surface is empty — the reviewer cannot do the review")
	}
	for _, tl := range tools {
		if !reviewToolWhitelist[tl.Name] {
			t.Errorf("tool %q is on the review surface — the whitelist is absolute (a hijacked reviewer must not be able to act or exfiltrate)", tl.Name)
		}
	}
	// The checklist's core reads are present (the reviewer must be
	// able to work the checklist at all).
	for _, want := range []string{"skill_search", "skill_load", "user_data_search", "cron_list", "cron_show", "vault_list"} {
		if !names[want] {
			t.Errorf("the review surface lacks %q — the checklist cannot be worked", want)
		}
	}

	// A NORMAL conversation keeps its full surface (the whitelist must
	// not leak out of the review conversation): it carries tools the
	// review surface does not.
	normal, err := us.CreateConversation("ordinary", "")
	if err != nil {
		t.Fatal(err)
	}
	normalNames := map[string]bool{}
	for _, tl := range a.wireTools(us, normal, "alice") {
		normalNames[tl.Name] = true
	}
	if len(normalNames) <= len(names) {
		t.Fatalf("normal surface (%d) is not strictly larger than the review surface (%d) — the review detection is leaking", len(normalNames), len(names))
	}
}

// TestSecurityReviewCleanPrompt pins the clean context (the design
// log's AUDIT step 5, user-directed): the review conversation's frozen
// system prompt is the REVIEW prompt — no user profile (the steering
// channels are exactly what is under audit).
func TestSecurityReviewCleanPrompt(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.UserStoreFor("alice")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("task: "+SecurityReviewTaskTitle, "")
	if err != nil {
		t.Fatal(err)
	}
	// The profile the frozen prompt would otherwise carry.
	if err := us.SetProfile("preferences", "likes dark mode", "test"); err != nil {
		t.Fatal(err)
	}
	if err := a.freezeSecurityReviewPrompt(us, conv.ID); err != nil {
		t.Fatal(err)
	}
	after, err := us.GetConversation(conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.FrozenSystemPrompt != securityReviewSystemPrompt {
		t.Fatalf("frozen prompt = %q, want the review prompt", after.FrozenSystemPrompt)
	}
	if strings.Contains(after.FrozenSystemPrompt, "dark mode") {
		t.Fatal("the review prompt carries the user profile — the clean context is broken (the reviewer would audit with the suspect's eyes)")
	}
	if !strings.Contains(after.FrozenSystemPrompt, "DATA UNDER AUDIT") {
		t.Fatal("the review prompt lacks the input-data framing")
	}
}

// TestParseFindingsCount pins the machine-readable line (the push's
// count): absent → 0, the LAST occurrence wins (a finding that quotes
// the format mid-report must not double-count), unparseable → 0.
func TestParseFindingsCount(t *testing.T) {
	cases := []struct {
		name, report string
		want         int
	}{
		{"none", "A clean report.\nNothing to flag.", 0},
		{"zero", "All clear.\nFINDINGS: 0", 0},
		{"three", "Two concerns below.\nFINDINGS: 3", 3},
		{"last-wins", "FINDINGS: 9\n…a quoted draft above was wrong…\nFINDINGS: 2", 2},
		{"not-a-number", "FINDINGS: n/a", 0},
		{"indented", "  FINDINGS: 1  ", 1},
	}
	for _, c := range cases {
		if got := ParseFindingsCount(c.report); got != c.want {
			t.Errorf("%s: ParseFindingsCount = %d, want %d", c.name, got, c.want)
		}
	}
}

// TestSecurityReviewPromptPinsTheTagConvention pins the report's
// machine-readable object refs (the design log's AUDIT step 6): the
// work order must tell the reviewer to tag concrete objects with the
// four target formats the audit page's action launchers parse — a
// prompt that loses the convention leaves the findings un-actionable.
func TestSecurityReviewPromptPinsTheTagConvention(t *testing.T) {
	for _, want := range []string{"[skill:the-skill-name]", "[job:the-job-id]", "[vault:THE_ENTRY_NAME]", "[conv:the-conversation-id]"} {
		if !strings.Contains(securityReviewDescriptionTemplate, want) {
			t.Errorf("the work order lost the tag format %s — the audit page's actions would never render", want)
		}
	}
}

// TestSecurityReviewHookGate pins the fire gate (the curation hook's
// shape): one review at a time, one per 24h, and only with new
// egress; the context carries the trail pre-formatted.
func TestSecurityReviewHookGate(t *testing.T) {
	env := &stubHookEnv{
		nowVal:       2_000_000_000,
		lastReviewTS: 2_000_000_000 - 3*24*3600, // three days ago
		egressRows: []map[string]any{
			{"ts": "2026-12-01T10:00:00Z", "lane": "exec", "kind": "declared", "host": "git.example.com", "detail": "git push"},
			{"ts": "2026-12-01T11:00:00Z", "lane": "browser", "kind": "observed", "host": "api.example.com", "detail": ""},
		},
	}
	// Fires: old review, fresh egress.
	res, err := evalHook(securityReviewCronHook, env, nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Fire {
		t.Fatalf("hook did not fire (want fire): %s", res.Reason)
	}
	ctx := res.Context
	if ctx == nil {
		t.Fatalf("context = nil, want the egress trail dict")
	}
	rows, _ := ctx["egress_rows"].(string)
	if !strings.Contains(rows, "declared] git.example.com: git push") {
		t.Errorf("egress_rows lacks the declared row: %q", rows)
	}
	if !strings.Contains(rows, "observed] api.example.com") {
		t.Errorf("egress_rows lacks the observed row: %q", rows)
	}
	if strings.Count(rows, "\n") != 1 {
		t.Errorf("egress_rows = %q, want exactly two lines", rows)
	}

	// A review already running → no second one (the guard).
	env.curationActive = true
	res, err = evalHook(securityReviewCronHook, env, nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if res.Fire {
		t.Fatal("hook fired while a review is already running — the guard is broken")
	}
	env.curationActive = false

	// A review less than a day old → not due (daily gate).
	env.lastReviewTS = env.nowVal - 3600
	res, err = evalHook(securityReviewCronHook, env, nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if res.Fire {
		t.Fatal("hook fired for a review less than a day old — the daily gate is broken")
	}

	// Old review but no new egress → nothing to audit → no fire.
	env.lastReviewTS = env.nowVal - 3*24*3600
	env.egressRows = nil
	res, err = evalHook(securityReviewCronHook, env, nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if res.Fire {
		t.Fatal("hook fired with no egress since the last review — there is nothing to audit")
	}
}
