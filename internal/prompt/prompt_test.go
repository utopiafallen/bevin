package prompt

import (
	"strings"
	"testing"
)

// TestCoreWorkOrientation pins the core's orientation rule as
// UNCONDITIONAL: before any response the model checks both stored
// surfaces, workspaces first — the workspace step (search, plus the
// load when a workspace is needed) completes before the skill search,
// because workspace-tier skills are invisible to skill_search until
// their workspace is loaded — then skills, and unloads a loaded skill
// when the work moves on (the observed misses: a research-mode
// recommendation task that never ran skill_search, and a workspace-tier
// skill missed because the search ran before the workspace was loaded).
func TestCoreWorkOrientation(t *testing.T) {
	for _, want := range []string{
		"Before starting a response",
		"workspace_list",
		"before you run the skill search",
		"skill_search the shape of the work",
		"Workspace before skill",
		"unload when the work moves on",
	} {
		if !strings.Contains(Base, want) {
			t.Errorf("Base missing %q — the orientation rule must stay unconditional (workspaces first, then skills, with the unload discipline)", want)
		}
	}
}
