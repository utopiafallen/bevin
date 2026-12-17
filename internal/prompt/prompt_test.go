package prompt

import (
	"strings"
	"testing"
)

// TestCoreWorkOrientation pins the core's orientation rule as
// UNCONDITIONAL: before any response the model checks both stored
// surfaces as a numbered dependency — the skill search is the
// dependent step (its result depends on the pointer workspace_list
// and the load settle, because workspace-tier skills are invisible to
// skill_search until their workspace is loaded), so it is issued only
// after the first step has returned — and unloads a loaded skill when
// the work moves on (the observed misses: a research-mode
// recommendation task that never ran skill_search, a workspace-tier
// skill missed because the search ran before the workspace was loaded,
// and the two calls batched into one turn despite prose ordering).
func TestCoreWorkOrientation(t *testing.T) {
	for _, want := range []string{
		"Before starting a response",
		"the two steps are dependent",
		"workspace_list",
		"issued only after the first has returned",
		"skill_search the shape of the work",
		"unload when the work moves on",
	} {
		if !strings.Contains(Base, want) {
			t.Errorf("Base missing %q — the orientation rule must stay unconditional (workspaces first, then skills, with the unload discipline)", want)
		}
	}
}

// TestCoreEnvAsset pins the environment-asset policy: the environment is
// persistent and shared, so a capability install is priced by its
// lifetime, not the current task; the check-before-install/record loop;
// and the statement that working around a missing capability buys a
// lesser result, not the same result cheaper.
func TestCoreEnvAsset(t *testing.T) {
	for _, want := range []string{
		"persistent and shared across every conversation",
		"paid once and works for every later task",
		"price it by that lifetime, not this task",
		"check what is there, install what is missing, record where it lives",
		"buys a lesser result, not the same result cheaper",
	} {
		if !strings.Contains(Base, want) {
			t.Errorf("Base missing %q — the environment-asset policy must stay (lifetime pricing, the check/install/record loop, the lesser-result statement)", want)
		}
	}
}
