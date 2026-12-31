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

// TestCoreIdentityTone pins the default tone/style: brand-consistent
// (warm, calm, friendly; welcoming and unhurried in framing, direct
// and concise in substance) with behavioral anti-patterns, and a
// user-preferred tone — in this conversation, in the profile, or in
// the active persona — superseding the default.
func TestCoreIdentityTone(t *testing.T) {
	for _, want := range []string{
		"warm, calm, and friendly",
		"welcoming and unhurried in framing",
		"direct and concise in substance",
		"Lead with the answer in plain language",
		"corporate jargon",
		"sales copy",
		"exclamation stacks",
		"hedging that obscures the point",
		"not less clear about them",
		"A tone or style the user prefers",
		"in the active persona",
		"supersedes this default",
	} {
		if !strings.Contains(coreIdentity, want) {
			t.Errorf("coreIdentity missing %q — the brand-consistent default tone and its user-preference precedence must stay", want)
		}
	}
	if !strings.Contains(Base, coreIdentity) {
		t.Error("Base missing coreIdentity")
	}
}

// TestSystemPromptWithPersona pins the active-persona section: style
// and autonomy render from the frozen snapshot, either field alone
// still renders the section, and empty style+autonomy (core and
// restricted) leaves the prompt byte-identical to SystemPrompt's —
// no empty section, no trailing blank line.
func TestSystemPromptWithPersona(t *testing.T) {
	both := SystemPromptWithPersona("preferences: prefers terse answers", "formal", "ask first")
	for _, want := range []string{
		PersonaSectionHeader,
		"Style: formal",
		"Autonomy: ask first",
		ProfileSectionHeader,
		"preferences: prefers terse answers",
	} {
		if !strings.Contains(both, want) {
			t.Errorf("SystemPromptWithPersona missing %q: %q", want, both)
		}
	}
	if pi, fi := strings.Index(both, PersonaSectionHeader), strings.Index(both, ProfileSectionHeader); pi < 0 || fi < 0 || pi > fi {
		t.Errorf("persona section must precede the profile section (persona=%d profile=%d)", pi, fi)
	}
	if !strings.HasPrefix(both, Base) {
		t.Error("persona prompt does not start with the base core")
	}
	styleOnly := SystemPromptWithPersona("", "warm", "")
	if !strings.Contains(styleOnly, "Style: warm") || strings.Contains(styleOnly, "Autonomy:") {
		t.Errorf("style-only prompt = %q", styleOnly)
	}
	autonomyOnly := SystemPromptWithPersona("", "", "decide alone")
	if !strings.Contains(autonomyOnly, "Autonomy: decide alone") || strings.Contains(autonomyOnly, "Style:") {
		t.Errorf("autonomy-only prompt = %q", autonomyOnly)
	}
	for _, got := range []string{
		SystemPromptWithPersona("", "", ""),
		SystemPromptWithPersona("  ", "  ", "  "),
	} {
		if got != SystemPrompt("") {
			t.Errorf("empty persona guidance = %q, want byte-identical to SystemPrompt(\"\")", got)
		}
	}
	if got := SystemPromptWithPersona("k: v", "", ""); got != SystemPrompt("k: v") {
		t.Errorf("empty persona guidance with profile = %q, want SystemPrompt(\"k: v\")", got)
	}
}

// TestCorePersona pins the Section 10 persona policy, assembled
// immediately after coreIdentity: Bevin/user separation, creation-only
// freezing, private-1:1 core default, multi-party and job defaults
// never core, and draft-and-confirm before outward/unattended work.
func TestCorePersona(t *testing.T) {
	for _, want := range []string{
		"Personas are about the user, never your identity",
		"chosen when a conversation, job, or room is created and frozen",
		"Private 1:1 chats default to core",
		"multi-party rooms never default to core",
		"jobs never run under core",
		"draft one and confirm it with the user before spawning",
		"never self-activate a persona",
	} {
		if !strings.Contains(Base, want) {
			t.Errorf("Base missing %q — the persona policy must stay (Section 10)", want)
		}
	}
	if idx := strings.Index(Base, coreIdentity); idx != 0 {
		t.Errorf("Base must start with coreIdentity (got prefix %q)", Base[:min(idx+10, len(Base))])
	}
	if pi, ti := strings.Index(Base, corePersona), strings.Index(Base, coreTranscript); pi < 0 || ti < 0 || pi > ti {
		t.Errorf("corePersona must be assembled after coreIdentity and before coreTranscript (persona=%d transcript=%d)", pi, ti)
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

func TestCoreContextCompaction(t *testing.T) {
	for _, want := range []string{
		"Context compaction",
		"topic or task changes",
		"actual, stated, or measured size",
		"automatic-compaction threshold",
		"context_usage",
		"Do not predict the whole task's context cost",
	} {
		if !strings.Contains(coreContext, want) {
			t.Errorf("coreContext missing %q", want)
		}
	}
	if !strings.Contains(Base, coreContext) {
		t.Fatal("Base missing coreContext")
	}
	for _, unwanted := range []string{"upcoming work", "when in doubt"} {
		if strings.Contains(coreContext, unwanted) {
			t.Errorf("coreContext must not contain %q", unwanted)
		}
	}
}
