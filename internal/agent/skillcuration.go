// The recurring skill-curation task (the design log's SKILL SYSTEM
// section) — cron BUILT-IN #2, mirroring the memory-curation built-in
// #1: a 1-minute schedule whose hook re-checks the triggers (policy in
// the script), and whose task action bounds the pass's context.
//
// Where memory curation MAINTAINS the memory store (the capture path is
// mid-turn remember), skill curation MAINTAINS the skill store: it
// enforces the taxonomy (a skill is a repeatable PROCEDURE — durable
// facts belong in memory), consolidates near-duplicates, trims over-cap
// content, repairs stale references to changed harness tools (the
// tool-surface diff), and flags/handles unused skills (the load
// telemetry heuristic).
//
// Trigger (a) rides the same watermark machinery as memory curation —
// the task row's memory_end column, but carrying the fire-time UNIX
// timestamp of the max skill updated_at (there is no per-skill id
// range; mem_start is always 0) — plus a 24h SETTLE WINDOW: the newest
// change must be at least skillCurationUpdateGrace old before it
// triggers (a just-edited skill is in active iteration — the user's
// 2026-12-03 directive; the doc curation's 2-week grace is the same
// shape). A DONE pass advances
// CurationWatermark("skill curation"); blocked/canceled does not (the
// next tick re-fires = the retry covers the range). Trigger (b) is the
// pending tool-surface diff (toolsurface.go — consumed when this pass
// settles done). Trigger (c) is the periodic cadence (a skill created
// months ago, unused and unchanged, still needs a look).
package agent

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// The SKILL SYSTEM tunables (the design log's SKILL SYSTEM section —
// the user's starting values, explicitly tunable):
const (
	// skillUnusedMinLoads: a skill with fewer total loads is "unused"
	// (the 5-load half of the user's starting heuristic).
	skillUnusedMinLoads = 5
	// skillUnusedWindow: a skill with no load within this window is
	// "unused" (the "past 3 months" half).
	skillUnusedWindow = 90 * 24 * time.Hour
	// skillCurationPeriod: the periodic pass cadence (catches the
	// created-months-ago, unused, unchanged skill).
	skillCurationPeriod = 30 * 24 * time.Hour
	// skillCurationUpdateGrace: the settle window on the change trigger
	// — a skill's newest change must be this old before it fires the
	// pass (the user's 2026-12-03 directive: skills are curated only
	// once >24h has elapsed since the last update; a just-edited skill
	// is in active iteration — the doc curation's 2-week grace is the
	// same shape).
	skillCurationUpdateGrace = 24 * time.Hour
	// skillContentMaxBytes: the write-time size cap (create + edit).
	skillContentMaxBytes = 20_000
	// skillNearDupJaccard: the create-time near-dup advisory threshold
	// (lowercased name+description tokens).
	skillNearDupJaccard = 0.5
)

// skillUnused is the unused heuristic: too few total loads, never
// loaded, or no load within the window. An unreadable last-load stamp
// counts as unused (no evidence of recent use).
func skillUnused(total int64, last string, now time.Time) bool {
	if total < skillUnusedMinLoads {
		return true
	}
	if last == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339Nano, last)
	if err != nil {
		return true
	}
	return now.Sub(t) > skillUnusedWindow
}

// SkillCurationTaskTitle: the skill-curation task's title (the owned
// conversation is "task: " + this; the curation_active guard and the
// watermark are title-scoped on it, like CurationTaskTitle).
const SkillCurationTaskTitle = "skill curation"

const skillCurationCronJobID = "skill-curation"

// skillCurationHook: the trigger re-check + the pre-action context
// (the mem_start/mem_end binding + the tool-surface lists + the unused
// key list). The periodic cadence and the settle window are Go
// constants, spliced in (one source of truth for the tunable — hence a
// var, not a const).
var skillCurationHook = `def main(state):
    if bevin.curation_active("skill curation"):
        return {"fire": False, "reason": "skill curation already queued or running"}
    st = bevin.skill_curation_state()
    wm = bevin.curation_watermark("skill curation")
    end = bevin.max_skill_updated()
    reasons = []
    if end > wm and bevin.now() - end >= ` + fmt.Sprintf("%d", int64(skillCurationUpdateGrace.Seconds())) + `:
        reasons.append("skills changed since the last pass (settled 24h)")
    if st["diff"] != None:
        reasons.append("harness tool surface changed")
    lfa = state["last_fired_at"]
    if lfa != None and bevin.now() - int(lfa) >= ` + fmt.Sprintf("%d", int64(skillCurationPeriod.Seconds())) + `:
        reasons.append("periodic pass")
    if not reasons:
        return {"fire": False, "reason": "nothing to curate"}
    diff = st["diff"] or {"removed": [], "added": []}
    return {"fire": True,
            "context": {"mem_start": 0, "mem_end": end,
                        "unused": st["unused"],
                        "removed_tools": diff["removed"],
                        "added_tools": diff["added"],
                        "tools": st["tools"]},
            "reason": "; ".join(reasons)}
`

// skillCurationDescriptionTemplate is the pass's work framing (the v1
// rule: no per-task prompt override — the framing lives in the task
// description). The closed scope + the tool-surface lists + the unused
// keys ride the cron hook's context ({{context.x}} — the engine's
// context binding, design log: CRON). The curator fetches the skills
// itself via the normal skill tools (default user tools — no wire
// grant needed). The taxonomy clause enforces the KNOWLEDGE CLASSES
// design in the skill's direction (2026-12-02, reconciled 2026-12-03):
// a bundle of facts is the wrong class — user facts go to memory,
// domain knowledge to a workspace doc — never both to memory as the
// pre-reconciliation text said.
const skillCurationDescriptionTemplate = "You are curating the user's skill store — reviewing the skills bevin has written, not capturing anything new.\n\n" +
	"Scope: the user's skills (global + workspace) updated up to {{context.mem_end}} (unix seconds) — everything changed since the last pass. Harness skills (they ship with the build) are OUT OF SCOPE: never load, edit, delete, or report on them — the build owns them.\n\n" +
	"Taxonomy: a skill is a REPEATABLE PROCEDURE (steps, commands, workflows, conventions) — and only that. A skill that is really a bundle of facts is the wrong knowledge class: durable facts about the user → remember; domain knowledge (how something works, project or domain state) → a plain-markdown doc in the relevant workspace (workspace_list finds workspaces; workspace_create registers one when none matches; workspaces live under the container's data dir at workspaces/<workspace_id>/). Move the knowledge to its class, then trim the skill to its remaining procedure — or delete it if none remains. Two skills that are really one: consolidate (skill_edit the survivor, skill_delete the duplicate). Content over 20,000 bytes is over the write cap: trim it to the procedure (durable detail → memory or a workspace doc, by class).\n\n" +
	"Tool surface: the current harness tools are {{context.tools}}. Since the last pass, removed: {{context.removed_tools}}; added: {{context.added_tools}} (an empty list = none). Repair every skill that references a removed or renamed tool — rewrite the stale reference against the current list, or drop the step that no longer works.\n\n" +
	"Unused skills flagged by the harness: {{context.unused}} (an empty list = none). For each, say in your summary why it is kept or deleted — a skill is deleted only with a stated reason.\n\n" +
	"As your FINAL step, call advance_task to report done (or blocked, with a note), and make your final reply a concise summary: what you moved to memory or a workspace doc, consolidated, trimmed, repaired, and what you flagged or deleted."

// skillCurationCronJobDef builds the built-in's row definition (the
// clock fields are zero on first insert — the job is due on the first
// tick — and SURVIVE re-syncs: UpsertCronJob only overwrites a system
// row's definition fields).
func skillCurationCronJobDef() store.CronJob {
	cfg, _ := json.Marshal(map[string]any{
		"title":       SkillCurationTaskTitle,
		"description": skillCurationDescriptionTemplate,
		"mem_start":   "context.mem_start",
		"mem_end":     "context.mem_end",
	})
	return store.CronJob{
		ID:            skillCurationCronJobID,
		Name:          SkillCurationTaskTitle,
		Owner:         "system",
		Enabled:       true,
		ScheduleKind:  "interval",
		ScheduleValue: "1m",
		HookSource:    skillCurationHook,
		ActionKind:    "task",
		ActionConfig:  string(cfg),
		NextDueAt:     0,
	}
}
