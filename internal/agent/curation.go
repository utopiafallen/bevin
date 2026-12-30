// The recurring memory-curation task: growth-triggered, closed-range, the user profile's sole
// writer.
//
// Mid-turn remember is the CAPTURE path (opportunistic, in-context);
// this task is the MAINTENANCE path — it enforces the prompt's capture
// standard on what has accumulated, and distills the curated store into
// the user profile as its final step.
//
// The trigger is a CRON job: a
// 1-minute schedule whose hook re-checks the growth past the watermark
// (threshold in the hook source — policy in the script) + the
// curation_active guard, and whose task action bounds mem_start/mem_end
// from the hook's context. The old instant trigger (maybeSpawnCuration,
// called from the remember handler) is REMOVED — curation is no longer
// instant the moment the memories exceed the threshold; the <=1 min
// latency is accepted, and the curator-own-writes exclusion becomes the
// curation_active guard + the threshold (a re-pass can only happen if
// the curator's output grew the store by >= 10 net-new memories, which
// the curation prompt forbids).
package agent

// CurationTaskTitle: the curation task's title (the owned conversation
// is "task: " + this; the wire filter grants set_profile to exactly
// this task's conversation).
const CurationTaskTitle = "memory curation"

// curationDescriptionTemplate is the curation task's work framing (the v1
// rule: no per-task prompt override — the framing lives in the task
// description; the capture policy itself is the one sentence in the
// system prompt). The closed memory range rides the cron hook's context
// ({{context.mem_start}} / {{context.mem_end}} — the engine's context
// binding).
const curationDescriptionTemplate = "You are curating the user's memory store — reviewing what the model has saved, not capturing anything new.\n\n" +
	"Review the memories with ids from {{context.mem_start}} to {{context.mem_end}} (INCLUSIVE) — nothing outside that range. The store may grow while you work; memories outside the range belong to a later pass, so do not chase them.\n\n" +
	"For each memory, judge from the STATEMENT ALONE (you have no access to the conversations it came from): does it pass the memory policy in your system prompt — a fact that deepens your understanding of the user or their external life, the people, places, and events of their life outside the machine? A machine-side fact (the container, its installed tools, paths, quirks) is system knowledge in the wrong store: move it to the plain-markdown doc in the relevant workspace (workspace_list finds workspaces; workspace_create registers one when none matches), then forget the memory. Trivia, one-off task context, stale or contradicted facts: forget them (the store supersession handles it — nothing is ever deleted). Two memories that are really one fact: consolidate them by supersede. Do NOT add new memories — capturing is the mid-turn remember's job, not this pass's.\n\n" +
	"Facets (disclosure, Stage 3): you are the single writer of facet assignments and profile facets, and you write them ONLY through facet_propose, in batches — never by editing a persona directly. Propose facet_assignment for memories in the closed range and for profile entries (at most 3 facets each), facet_rename for synonym facets, and facet_merge when two vocabulary facets are really one. WIDENING proposals — adding any facet to an entry, a rename/merge that would expose entries to a persona allowing the new facet but not the old, or a persona_edit that adds facets or turns history on — are queued for the user's approval on the profile page and do NOT apply yet; report them as pending, do not try to force them. NARROWING proposals — removing facets, including stale facets no persona allows — apply immediately. Supersede, never delete: consolidation is supersede, facet changes are proposals, and nothing is ever removed from the store.\n\n" +
	"As your FINAL step, update the user profile: the distilled, durable key: value notes that are bevin's understanding of the user (a handful of small entries — preferences, people, projects, stable facts — not a transcript). Then call advance_task to report done (or blocked, with a note), and make your final reply a concise summary: what you pruned, merged and kept, what facet proposals you filed (and which are pending approval), and what the profile now says."
