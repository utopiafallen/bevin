package agent

import (
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/store"
)

// TestSkillSearchWeightedScoring — skill_search rework (b): per-term
// weighted scoring (name 4 / description 2 / content 1, summed across
// all terms). A name match beats a description match, a description
// match beats a content-only mention, and a multi-term name match
// compounds above a multi-term body mention.
func TestSkillSearchWeightedScoring(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)

	// Three globals, one term ("zqx") placed in exactly one field each:
	// name (4) vs description (2) vs content (1).
	for _, sk := range []struct{ name, desc, content string }{
		{"zqx-tool", "a tool with no keyword", "nothing relevant in the body"},
		{"beta-tool", "the zqx reference guide", "nothing relevant in the body"},
		{"gamma-tool", "plain description", "the zqx mention is deep in the body"},
	} {
		if _, err := us.CreateSkill(sk.name, sk.desc, sk.content, nil); err != nil {
			t.Fatal(err)
		}
	}
	out := skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":"zqx"}`)
	order := []string{"zqx-tool", "beta-tool", "gamma-tool"}
	for i := 0; i+1 < len(order); i++ {
		if strings.Index(out, order[i]) > strings.Index(out, order[i+1]) {
			t.Fatalf("score order wrong (%s should precede %s):\n%s", order[i], order[i+1], out)
		}
	}

	// Multi-term compounding: a NAME holding both terms (8) outranks a
	// body holding both terms (2).
	if _, err := us.CreateSkill("zqx zqx2", "plain", "quiet", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateSkill("delta-tool", "plain", "both zqx and zqx2 appear only in this body", nil); err != nil {
		t.Fatal(err)
	}
	out = skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":"zqx zqx2"}`)
	if strings.Index(out, "[global] zqx zqx2") > strings.Index(out, "[global] delta-tool") {
		t.Fatalf("multi-term name match should outrank the multi-term body mention:\n%s", out)
	}
}

// TestSkillSearchContentSnippet — skill_search rework (c): a
// CONTENT-ONLY match (no name or description hit) carries a one-line
// snippet of the matched passage (newlines collapsed, "..." marks the
// cut); a name or description match does NOT carry a snippet (the
// description line already says what the skill is).
func TestSkillSearchContentSnippet(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ctx := skCtx(t, convID)

	// name hit (no snippet expected) + content-only hit (snippet
	// expected, the term sitting deep between newlines).
	if _, err := us.CreateSkill("needle-tool", "plain description", "quiet body", nil); err != nil {
		t.Fatal(err)
	}
	body := "line one\nline two\nthe needle term is here\nline four\nline five\n" +
		strings.Repeat("padding line\n", 20)
	if _, err := us.CreateSkill("hidden-term", "no keyword in this description", body, nil); err != nil {
		t.Fatal(err)
	}
	out := skToolRun(t, a, ctx, a.execSkillSearch, "u1", `{"q":"needle"}`)
	if !strings.Contains(out, "[global] needle-tool") || !strings.Contains(out, "[global] hidden-term") {
		t.Fatalf("both skills should match:\n%s", out)
	}
	nextLine := func(substr string) string {
		lines := strings.Split(out, "\n")
		for i, l := range lines {
			if strings.Contains(l, substr) {
				if i+1 < len(lines) {
					return lines[i+1]
				}
				return ""
			}
		}
		return "<missing>"
	}
	// The name hit has NO snippet line after it.
	if nl := nextLine("[global] needle-tool"); strings.HasPrefix(nl, "  (matched:") {
		t.Fatalf("a name match must not carry a snippet:\n%s", out)
	}
	// The content-only match DOES: one line, with the matched passage,
	// newlines collapsed (no embedded line break possible — it is one
	// line) and the "..." cut marks (the term is far from both ends).
	nl := nextLine("[global] hidden-term")
	if !strings.HasPrefix(nl, "  (matched: ") {
		t.Fatalf("a content-only match must carry the snippet line:\n%s", out)
	}
	if !strings.Contains(nl, "the needle term is here") {
		t.Fatalf("snippet should carry the matched passage: %q", nl)
	}
	if !strings.Contains(nl, "...") {
		t.Fatalf("snippet should mark the cut with ...: %q", nl)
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
	if !strings.Contains(out, "no workspace is loaded") {
		t.Fatalf("the availability note is kept in list mode:\n%s", out)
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
