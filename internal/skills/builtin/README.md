# Harness skills (the built-in set)

This directory IS the harness skill set: every `*.json` file here ships in
the binary (go:embed, `internal/skills`) as a read-only "harness tier"
skill — the design log's HARNESS SKILLS section. No store row, no seed, no
per-user copy; it updates with the build (release-atomic: a skill is a
procedure over the tool surface, so it is versioned with the tools it
calls).

The set is allowed to be empty while a skill is still being iterated —
`research` (the first candidate, the hypothesis-driven research loop) is
STILL WITHHELD: the mechanism shipped, the skill comes back in its own
commit once it has gone through more back-and-forth. The first SHIPPED
harness skill is `cron-hooks` (2026-11-30): the Starlark authoring
contract for the jobs system's cron hooks (the knowledge cron_create's
description points at). The mechanism's tests exercise the tier with a
fixture via `skills.RegisterForTest` instead of a file here.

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
