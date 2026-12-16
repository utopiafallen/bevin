package agent

import (
	"math"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/store"
)

// TestSkillSearchCosineScoring — the skill_search rework: the SHARED
// cosine search — the query's vector against each skill's
// name+description (the body stays out of the score), the threshold
// floor, the score-desc sort (name breaking ties), the tier labels,
// the limit. The constant test embedder puts every cosine at 1.0 —
// the mechanics are what get pinned, not the geometry.
func TestSkillSearchCosineScoring(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)
	testEmbedding(t, a)

	if _, err := us.CreateSkill("zqx-tool", "the zqx reference guide", "quiet body", nil); err != nil {
		t.Fatal(err)
	}
	out := skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":"zqx"}`)
	// Every candidate above the floor renders with its score — the
	// constant vector puts all of them exactly at 1.00, across tiers.
	if !strings.Contains(out, "[global] zqx-tool (1.00)") {
		t.Fatalf("want the global hit at (1.00):\n%s", out)
	}
	if !strings.Contains(out, "[harness] ") {
		t.Fatalf("want the harness tier scored too:\n%s", out)
	}
	// A score tie breaks by name (ascending) — the sort contract.
	var names []string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimPrefix(l, "- ")
		if !strings.HasPrefix(l, "[") {
			continue
		}
		rest := l
		if i := strings.Index(l, "] "); i >= 0 {
			rest = l[i+2:]
		}
		names = append(names, strings.SplitN(rest, " (", 2)[0])
	}
	if len(names) == 0 {
		t.Fatalf("no scored hits rendered:\n%s", out)
	}
	for i := 1; i < len(names); i++ {
		if names[i-1] > names[i] {
			t.Fatalf("hits should sort name-ascending on a score tie: %v", names)
		}
	}
	// limit caps the rendered hits.
	out = skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":"zqx","limit":1}`)
	if n := strings.Count(out, "(1.00)"); n != 1 {
		t.Fatalf("limit=1 should render exactly one hit, got %d:\n%s", n, out)
	}

	// The threshold floor itself: a floor above the max possible score
	// rejects everything; a floor at/below the score admits the
	// candidate with its score.
	cands := []skillCandidate{{name: "zqx-tool", desc: "the zqx reference guide"}}
	if scored, err := a.searchSkills(ctx, "zqx", cands, 1.01); err != nil || len(scored) != 0 {
		t.Fatalf("a floor above the max score should reject all, got %v, %v", scored, err)
	}
	scored, err := a.searchSkills(ctx, "zqx", cands, 0.9)
	if err != nil || len(scored) != 1 || math.Abs(scored[0].score-1.0) > 1e-6 {
		t.Fatalf("a candidate above the floor should pass with its score, got %v, %v", scored, err)
	}

	// The configured floor (skills.search_threshold) overrides the
	// built-in; 0/unset keeps the built-in — and the no-match message
	// names the floor in effect.
	if got := skillSearchThreshold(nil); got != defaultSkillSearchThreshold {
		t.Fatalf("unset config should keep the default floor, got %v", got)
	}
	cfg := &config.ServerConfig{Skills: config.Skills{SearchThreshold: 0.5}}
	if got := skillSearchThreshold(cfg); got != 0.5 {
		t.Fatalf("the configured floor should win, got %v", got)
	}
	if a.cfg == nil {
		a.cfg = &config.ServerConfig{}
	}
	a.cfg.Skills.SearchThreshold = 1.5
	out = skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":"zqx"}`)
	if !strings.Contains(out, `(no skill matches "zqx" above the 150% floor)`) {
		t.Fatalf("the no-match message should name the floor:\n%s", out)
	}
	a.cfg.Skills.SearchThreshold = 0
}

// TestSkillSearchBodyOutOfScore — the skill_search rework: the BODY
// stays out of the score (the per-call embed cost stays flat as skills
// accumulate, and a short query matches the one-line trigger better
// than the average of a whole document — the nudge's precedent). The
// recorded embed inputs carry name+description only, and the rendered
// hits carry no snippet line.
func TestSkillSearchBodyOutOfScore(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)
	emb := testEmbedding(t, a)

	body := "the needle phrase sits deep in the body"
	if _, err := us.CreateSkill("hidden-term", "no keyword in this description", body, nil); err != nil {
		t.Fatal(err)
	}
	out := skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":"needle"}`)
	if !strings.Contains(out, "[global] hidden-term") {
		t.Fatalf("the skill should be listed (name+desc surface only):\n%s", out)
	}
	if strings.Contains(out, "needle phrase sits deep") {
		t.Fatalf("the body text must not render (no snippet lines):\n%s", out)
	}
	for _, in := range emb.inputs {
		if strings.Contains(in, "needle phrase sits deep") {
			t.Fatalf("the body must not be embedded for the score: %q", in)
		}
	}
}

// TestSkillSearchListMode — skill_search rework (a): an empty q (or
// "*") lists the WHOLE catalog — every tier, no limit (the limit
// argument is ignored), hidden harness skills stay hidden, no snippet
// lines (nothing is "matched"), and the availability note is kept.
func TestSkillSearchListMode(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	a.ensureHarnessWorkspace("u1", us) // the always-active default
	ctx := skCtx(t, convID)

	if _, err := us.CreateSkill("list-alpha", "first of the list", "body a", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateSkill("list-beta", "second of the list", "body b", nil); err != nil {
		t.Fatal(err)
	}

	out := skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":"","limit":1}`)
	if !strings.Contains(out, "[global] list-alpha") || !strings.Contains(out, "[global] list-beta") {
		t.Fatalf("list mode should list everything (limit ignored):\n%s", out)
	}
	// The build's harness set is listed too (always available).
	if !strings.Contains(out, "[harness]") {
		t.Fatalf("list mode should include the harness tier:\n%s", out)
	}
	if strings.Contains(out, "  (matched:") {
		t.Fatalf("list mode carries no snippets (nothing is matched):\n%s", out)
	}
	if strings.Contains(out, "(no skill matches") {
		t.Fatalf("list mode is not a failed search:\n%s", out)
	}
	// The default workspace is the active one (the always-active
	// default) — the "no workspace is loaded" note is gone with it.
	if strings.Contains(out, "no workspace is loaded") {
		t.Fatalf("the availability note must not appear while the default workspace is active:\n%s", out)
	}

	// "*" is the same mode.
	out = skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":"*"}`)
	if !strings.Contains(out, "[global] list-alpha") || !strings.Contains(out, "[global] list-beta") {
		t.Fatalf("q=* should list everything:\n%s", out)
	}

	// Hidden harness skills stay hidden in list mode (same rule as
	// search mode).
	if err := us.SetUserState(store.UserStateKeyHiddenHarnessSkills, `["research"]`); err != nil {
		t.Fatal(err)
	}
	out = skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":""}`)
	if strings.Contains(out, "[harness] research") {
		t.Fatalf("hidden harness skill listed in list mode:\n%s", out)
	}
}
