package prompt

import (
	"strings"
	"testing"
)

// TestCoreKnowledgeSkillBullet pins the core's skill bullet as an
// UNCONDITIONAL load rule: it must name the mechanism (skill_load), the
// coding skill ('code'), and the plan-driven case (the observed miss —
// a plan-driven implementation that never loaded the 'code' skill,
// because the old text made skill_search the trigger for 'editing
// source files' only).
func TestCoreKnowledgeSkillBullet(t *testing.T) {
	for _, want := range []string{
		"before ANY coding work on a project",
		"skill_load it",
		"the 'code' skill",
		"plan-driven implementation",
	} {
		if !strings.Contains(Base, want) {
			t.Errorf("Base missing %q — the skill bullet must stay an unconditional load rule (mechanism + the 'code' skill + the plan-driven case)", want)
		}
	}
}
