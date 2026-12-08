package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// Per-user explicit state: small key/value rows that record facts about
// the user (not a conversation) independently of any conversation's
// existence. Onboarding completion lives here — the "Meet Bevin"
// conversation is a payload the user may delete, and the agent.toml flag
// is a separate file that can drift from this store; the state row is the
// single source of truth, in the same database as the payload it
// describes.
//
// The writer contract mirrors UserStore.AfterAppend: the caller owns the
// call (one at a time per store in practice), and the values are opaque
// strings — the keys are constants below, not free text.

// UserStateKeyOnboardingDone is set ("1") once the user completed the
// first-time "Meet Bevin" flow.
const UserStateKeyOnboardingDone = "onboarding_complete"

// UserStateKeyOnboardingConv holds the id of the seeded "Meet Bevin"
// conversation. "" = the flow is complete but the conversation no longer
// exists (the user deleted it — it is deliberately NOT re-seeded; the
// state, not the artifact, is the truth).
const UserStateKeyOnboardingConv = "onboarding_conversation"

// UserStateKeyHiddenHarnessSkills holds the harness skill names the user
// hid on the Skills page (the design log's HARNESS SKILLS section): a JSON
// array of names. Hiding is per-user and an OFFERING choice, not an
// erasure — skill_search stops offering the skill; a skill already loaded
// in a conversation's active set stays loaded (the body is in the binary
// regardless).
const UserStateKeyHiddenHarnessSkills = "hidden_harness_skills"

// UserStateKeyToolSurface holds the harness TOOL SURFACE this store last
// saw: the sorted tool-name list as JSON (the design log's SKILL SYSTEM
// tool-surface diff). The startup sync compares it against the build's
// registry and records a pending diff when it moved.
const UserStateKeyToolSurface = "tool_surface"

// UserStateKeyToolSurfaceChanged holds the PENDING tool-surface diff
// ({removed: [], added: [], at: ts}) the startup sync wrote because the
// surface moved since the last sync: the skill-curation hook's trigger.
// CONSUMED (deleted) when the skill-curation task settles done — a
// blocked/canceled task leaves it, so the next pass re-fires (retry).
const UserStateKeyToolSurfaceChanged = "tool_surface_changed"

// UserStateKeyHarnessSkillLoads holds the HARNESS TIER's load telemetry
// (the design log's SKILL SYSTEM load telemetry): a JSON map of skill
// name → {count, last}. The harness skills are release-atomic (no store
// row) — the global tier is the P10 columns, the workspace tier the
// .SKILLS files.
const UserStateKeyHarnessSkillLoads = "harness_skill_loads"

// UserStateKeyDocCurationWorkSet holds the doc-curation pass's FIRE-TIME
// working set (the design log's KNOWLEDGE CLASSES section): a JSON array
// of {workspace_id, path} pairs. The hook's context rides the audit row
// capped (a 20-file list can outgrow the cap), so the settle path reads
// the working set from HERE, not the audit: on fire the engine stashes
// the exact list it handed the task; when the pass settles DONE the
// settle stamps every listed file last_curated_at and consumes the row.
// A blocked/canceled pass leaves it (retried) — the next fire overwrites
// it with the fresh working set.
const UserStateKeyDocCurationWorkSet = "doc_curation_work_set"

// UserStateKeyHarnessWorkspace holds the reserved harness workspace's ID
// (the HARNESS DOCS seed — a stable per-user id keeps the boot seeding
// idempotent across restarts; the agent's ensureHarnessWorkspace owns it).
const UserStateKeyHarnessWorkspace = "harness_workspace_id"

// GetUserState returns the value for key (ok = false when unset).
func (s *UserStore) GetUserState(key string) (value string, ok bool, err error) {
	err = s.db.QueryRow(`SELECT value FROM user_state WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get user state %q: %w", key, err)
	}
	return value, true, nil
}

// SetUserState upserts key.
func (s *UserStore) SetUserState(key, value string) error {
	_, err := s.db.Exec(
		`INSERT INTO user_state (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value)
	if err != nil {
		return fmt.Errorf("set user state %q: %w", key, err)
	}
	return nil
}

// DeleteUserState removes key (a no-op when unset — consumption of a row
// that may already be gone, e.g. the tool-surface diff on a pass that
// fired without a pending diff).
func (s *UserStore) DeleteUserState(key string) error {
	if _, err := s.db.Exec(`DELETE FROM user_state WHERE key = ?`, key); err != nil {
		return fmt.Errorf("delete user state %q: %w", key, err)
	}
	return nil
}
