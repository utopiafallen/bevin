# Harness skills (the built-in set)

This directory IS the harness skill set: every `*.json` file here ships in
the binary (go:embed, `internal/skills`) as a read-only "harness tier"
skill — the design log's HARNESS SKILLS section. No store row, no seed, no
per-user copy; it updates with the build (release-atomic: a skill is a
procedure over the tool surface, so it is versioned with the tools it
calls).

The set can legitimately be small or even empty while skills are still
being iterated — an empty `builtin/` is a valid build state (the loader
treats it as "no harness skills in this build yet"). Shipped so far:
`cron-hooks` (2026-11-30) — the Starlark authoring contract for the
jobs system's cron hooks (the knowledge cron_define's description
points at); `research` (2026-11-30) — the general multi-part working
procedure (one loop, four modes: investigate / discover / assess /
plan; the design log's HARNESS SKILLS section, draft v1.3);
`agent-email` (2026-12-10, renamed from email-branding 2026-12-16) — the
outbound-mail procedure (the knowledge send_agent_mail's description
points at; the design content it reads is the brand doc seeded into
every user's default workspace by ensureHarnessWorkspace). The tier's
machinery stays testable for an empty set via
`skills.RegisterForTest` (fixture seam; the embedded set wins on a
name collision).

## File shape

One skill per file, P10 fields minus timestamps (the build is the
changelog):

    {
      "name": "my-skill",
      "description": "one line, <=500 chars — what it is + when to use it",
      "content": "the procedure body the agent loads (markdown)"
    }

The loader validates every file against the same shape the agent's
skill_create enforces (name 1-120 chars with no surrounding whitespace,
description 1-500 chars, non-empty content) and degrades the WHOLE set to
empty on any violation — `go test ./internal/skills` (TestEmbeddedSetValid)
is what makes that loud before it ships.

## Rules the tier carries (enforced in the agent + server, not here)

- READ-ONLY: skill_create refuses a name a harness skill takes;
  skill_edit / skill_delete refuse the tier. The agent's own skills build
  on the floor under new names.
- HIDE-ABLE, per user: a user_state row of names; hidden skills are not
  offered by skill_search (a skill already loaded stays loaded).
