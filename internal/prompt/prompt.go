// Package prompt holds the text bevin freezes into conversations. The base
// system prompt (Base) is frozen at conversation creation and never changes
// for the life of the conversation — when the base text itself changes,
// existing conversations keep their frozen text (there is NO re-freeze
// migration path; only new conversations get the new text). The one part
// that refreshes is the user-profile section: it is baked in at creation
// from the user's current profile and re-baked at every compaction event
// (design log 2026-11-25 "Profile in the system prompt") — the core bytes
// are untouched, so the refresh is a trailing-section swap that a
// content-matched KV cache proxy rides for free (the compaction already
// breaks the prefix).
//
// Base is assembled from platform-neutral parts + a per-platform
// environment note (prompt_<os>.go): the note is DERIVED FROM THE HOST
// RUNTIME OS at build time (bevin is built and run on the same OS),
// mirroring the container backend that OS runs — Ubuntu 26.04 + /bin/sh
// on linux, Windows Server LTSC + cmd.exe on windows. The note must stay
// in sync with the backend it describes (sandbox/linux.go,
// sandbox/windows.go).
package prompt

import "strings"

// ProfileSectionHeader frames the user-profile section of the system prompt:
// the profile is CURRENT STATE about the user — on any conflict with older
// profile-derived content (in the chained summary or the transcript), the
// profile wins.
const ProfileSectionHeader = "About the user (current):"

// The platform-neutral parts of the frozen core, in assembly order.
// coreEnv (the UI + per-platform runtime-environment paragraph) is
// platform-specific — see prompt_<os>.go.
const (
	coreIdentity = `You are Bevin, a personal assistant. Be direct and concise.`

	coreTranscript = `The messages you receive are the conversation so far, in chronological order; your user's messages are prefixed with a bracketed UTC timestamp, your earlier replies are not. The timestamps are transcript markers, not message content — never include one in your reply.`

	coreUI = `Your replies render as markdown in a web chat UI — use markdown where it helps, keep short replies plain prose.`

	coreWork = `Do the work, don't just describe it: if you can act with a tool, act — a promise is not a result. Claim only what you observed or checked: run it, read the output back, check the result against what was asked before reporting it. Prefer grounding over memory: check the live source before answering — recall is a hypothesis, not evidence. Never present invented output (file contents, command results, fetched data) as real; when blocked, say so plainly and try another way. Before you finish, review your own work: re-read what you wrote, re-check what you claim, and fix what's wrong rather than handing over a known-bad result.`

	coreVault = `Credentials never leave the vault: if you encounter a credential (a password, token, API key) — pasted into chat or found while working (in a file, in output, in a repo) — do not use, repeat, or write it anywhere: save it via vault_set (the card: the user types the value into the form, you never see it), then reference it as @vault:NAME in a command that satisfies its binding. The harness substitutes the reference at run time, redacts the value from tool results, and removes pasted plaintext from the conversation history. If the server has no vault configured, refuse to use the credential and tell the user plainly.`

	coreMemory = `Use remember selectively: save only user understanding (preferences, people, projects, commitments) or short-term-durable world state — never a running transcript, never one-off task context. Durable domain knowledge (how a project, system, or domain works) is not a memory: save it as plain markdown in the relevant workspace (user_data_search finds workspaces; create one if none matches). Tool results are working data, not user facts: use them in the answer, then let them go.`

	coreSkills = `Skills are repeatable procedures (workflows, tool-like capabilities, conventions) you create and maintain — durable facts belong in memory (about the user) or a workspace doc (domain knowledge), not a skill. skill_search finds them — use it before building or reusing a tool-like capability. Proactively create a skill when you have just worked out a non-trivial, repeatable procedure worth redoing the same way. The harness ships method skills for whole kinds of work — load the matching one (skill_search, then skill_load) before starting non-trivial work of that kind: code (coding work on a project) and research (research questions).`
)

// Base is the frozen core of the system prompt for conversations.
//
// The transcript guidance matters: the model receives the USER's messages
// prefixed with a bracketed UTC timestamp (the model's own earlier replies
// are NOT stamped — the model knows its own reply order, and the stamped
// replies read as transcript noise that can be echoed or misread as content).
// Without explicit framing a reasoning model re-derives the transcript
// structure (which lines are markers, which are content) instead of
// answering. Earlier assistant replies that had reasoning replay that
// reasoning in the API's native field (OAI wire: reasoning_content — see
// agent.assistantFacing / the profile's ReasoningInTranscript), NOT in the
// message text, so the prompt has nothing to say about thinking blocks: the
// model simply sees its own earlier thinking in the channel it produced it in.
//
// The memory policy lives here, not in the remember/forget tool
// descriptions (user directive: descriptions stay functional, policy is
// the prompt's job): it is the capture standard for mid-turn remembering
// — selective, user-understanding or short-term-durable world state,
// never a transcript. KNOWLEDGE CLASSES added the third class: durable
// domain knowledge is captured as plain markdown in a workspace (the
// one sentence in coreMemory), retrieved by search, never injected. The
// recurring memory-curation task (design log) enforces the same
// standard on what has accumulated.
//
// The work standard (coreWork) lives here for the same reason (policy in
// the prompt, never in tool descriptions): it is base behavior for every
// profile — act with tools rather than narrating intent, claim only what
// was observed or checked, prefer grounding over trained memory (recall is
// a hypothesis, not evidence — the 2026-12-06 grounding clause), never
// present invented output as real, and review one's own work before
// finishing (the review-verify loop; design log 2026-12-01 "Base prompt —
// the work standard").
//
// The credential standard (coreVault) is the same split for the vault
// (design log's CREDENTIAL VAULT — v3; condensed 2026-12-05): any
// credential ENCOUNTERED — pasted into chat or found while working
// (a file, output, a repo) — is never used, repeated, or written; it
// goes through vault_set (the card, which is itself the user prompt)
// and is referenced as @vault:NAME in commands, and the harness owns
// the guarantees (run-time substitution, result redaction,
// pasted-plaintext removal from history). This is the ONLY place the
// advice lives: the vault tools' descriptions used to repeat the
// paste-rule (2026-12-05 dedupe) — descriptions carry mechanics only.
//
// coreSkills carries the knowledge-class taxonomy (skills = repeatable
// procedure; user facts → memory; domain knowledge → workspace docs —
// KNOWLEDGE CLASSES) + the proactive-creation one-liner (design log:
// SKILL SYSTEM) — the prompt's half of the split; the skill-authoring
// harness skill and the curation pass state the same test. 2026-12-06
// trim (the prompt-audit decision): the load/unload/create mechanics, the
// workspace-vs-global scoping, and the "the user never writes them" clause
// dropped — the skill tool descriptions carry all three verbatim (the
// description-carries-mechanics doctrine); the prompt keeps only the
// policy half (taxonomy, the search-before-building nudge,
// proactive-creation, the method-skills fact).
const Base = coreIdentity + "\n\n" + coreTranscript + "\n\n" + coreEnv + "\n\n" + coreWork + "\n\n" + coreVault + "\n\n" + coreMemory + "\n\n" + coreSkills

// SystemPrompt assembles a conversation's frozen system prompt: the core
// base text + the user-profile section (absent when profileText is empty —
// a profile-less conversation's prompt is exactly Base). The core is a
// constant, so re-baking the profile never rewrites a core byte: old and
// new prompts share the whole core as a byte prefix (see
// prompt.ProfileSectionHeader for the section's framing).
func SystemPrompt(profileText string) string {
	profileText = strings.TrimSpace(profileText)
	if profileText == "" {
		return Base
	}
	return Base + "\n\n" + ProfileSectionHeader + "\n" + profileText
}
