package store

import (
	"database/sql"
	"fmt"
)

// A migration is one numbered schema step on top of the flat base (v1) DDL.
// Steps run in version order, each in a single transaction (its DDL and its
// schema_version record commit or roll back together), so each runs at most
// once and a failing step retries on the next open.
//
// The old no-migrations rule is lifted (setup phase done): schema now grows
// forward via this runner. A file stamped NEWER than this build is still
// refused — bevin never downgrades state, only forwards.
type migration struct {
	version int
	up      string // DDL, applied as one transaction
}

// userMigrations is the ordered list of numbered steps for the per-user
// store; the base v1 DDL (userSchema) creates everything else.
var userMigrations = []migration{
	{
		// v2: rolling-purpose columns (concurrent-instances design, layer 2).
		// The conversation's self-reported purpose/topic — the one-line "what
		// is this conversation doing" the roster shows to its siblings.
		// Updated by the summary nudge, surfaced as the roster's purpose field.
		version: 2,
		up: `
ALTER TABLE conversations ADD COLUMN purpose TEXT NOT NULL DEFAULT '';
ALTER TABLE conversations ADD COLUMN topic TEXT NOT NULL DEFAULT '';
ALTER TABLE conversations ADD COLUMN purpose_updated_at TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// v3: agent-to-agent message queue (layer 4). A message one
		// conversation sends to another; delivered at the recipient's next
		// user turn. delivered_at NULL = still queued.
		version: 3,
		up: `
CREATE TABLE IF NOT EXISTS agent_messages (
	id                INTEGER PRIMARY KEY AUTOINCREMENT,
	from_conversation TEXT NOT NULL,
	to_conversation   TEXT NOT NULL,
	text              TEXT NOT NULL,
	created_at        TEXT NOT NULL,
	delivered_at      TEXT
);
CREATE INDEX IF NOT EXISTS idx_am_to ON agent_messages(to_conversation, delivered_at);
`,
	},
	{
		// v4: tasks.origin_conversation_id — the conversation
		// a task was created from (the minimal task system, tier 2): its
		// completion summary is posted there (the audit trail). NULL = a
		// harness task with no origin (the summary stays in the task's own
		// conversation).
		version: 4,
		up: `
ALTER TABLE tasks ADD COLUMN origin_conversation_id TEXT REFERENCES conversations(id) ON DELETE SET NULL;
`,
	},
	{
		// v5: task model targeting + the curation range (the
		// CURATION TASK design). tasks.model = an EXPLICIT model target
		// (the task model rule: no explicit target → any available main
		// model, resolved at dispatch; the origin never implies one).
		// memory_start/memory_end = the curation task's CLOSED range of
		// memory ids (fixed at spawn — parallel growth mid-run waits for
		// the next pass); the watermark is the max memory_end of DONE
		// curation tasks. NULL on non-curation tasks.
		version: 5,
		up: `
ALTER TABLE tasks ADD COLUMN model TEXT;
ALTER TABLE tasks ADD COLUMN memory_start INTEGER;
ALTER TABLE tasks ADD COLUMN memory_end INTEGER;
`,
	},
	{
		// v6: the context-compaction marker. The summary row
		// (role=summary) IS the compaction event; these two columns carry the
		// prompt size in tokens before (compacted_from) and after
		// (compacted_to) the compaction so the UI can render a persistent
		// "Context compacted from X to Y tokens" marker in the chat flow.
		// 0/0 = a pre-existing summary row (no tokens recorded yet).
		version: 6,
		up: `
		ALTER TABLE messages ADD COLUMN compacted_from INTEGER NOT NULL DEFAULT 0;
		ALTER TABLE messages ADD COLUMN compacted_to INTEGER NOT NULL DEFAULT 0;
		`,
	},
	{
		// v7: per-user explicit state — small key/value rows
		// for facts about the USER (not a conversation) that must not
		// depend on any conversation's existence. Onboarding completion
		// lives here: the "Meet Bevin" conversation is a payload the user
		// may delete, and the agent.toml flag is a separate file that can
		// drift from this store. The state row is the source of truth, in
		// the same DB as the payload it describes. Keys in use:
		// onboarding_complete = "1"
		// onboarding_conversation = the seeded conversation id
		// ("" = complete, conversation deleted)
		version: 7,
		up: `
		CREATE TABLE IF NOT EXISTS user_state (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
		);
		`,
	},
	{
		// v8: web-push subscriptions (the PWA stage 2). One
		// row per subscribed DEVICE — the per-user store is already
		// per-user, so no handle column. The subscription IS the delivery
		// gate (there is no separate "notifications on" flag): a device
		// leaves by removing its row. p256dh/auth are the device's
		// subscription keys exactly as the browser reports them
		// (base64url); user_agent is diagnostic (which platform the
		// subscription is from — Android is first-class, iOS best-effort).
		version: 8,
		up: `
		CREATE TABLE IF NOT EXISTS push_subscriptions (
		endpoint   TEXT PRIMARY KEY,
		p256dh     TEXT NOT NULL,
		auth       TEXT NOT NULL,
		user_agent TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL
		);
		`,
	},
	{
		// v9: tasks.owner — the task-ownership axis: user|system, ALWAYS set explicitly
		// at creation. The user's board shows user-owned tasks only
		// (system hidden); v1 has no user task-creation path (the board
		// is a stub) so EVERY v1 task is system — the agent's only
		// task-creation tool is interactive_exec. The DEFAULT covers the
		// pre-v9 rows (all of them system work).
		version: 9,
		up: `
		ALTER TABLE tasks ADD COLUMN owner TEXT NOT NULL DEFAULT 'system';
		`,
	},
	{
		// v10: conversations.workspace_id — the workspace
		// LOADED into the conversation: the pointer the conversation works in. The
		// column default was '' at introduction; stored pointers are
		// since never empty (the harness workspace is the default —
		// see BackfillEmptyConversationWorkspaces). Loading IS the
		// pointer — no runtime event; its derived effects are the
		// workspace-local skill availability and the search tool's
		// default workspace scope.
		version: 10,
		up: `
		ALTER TABLE conversations ADD COLUMN workspace_id TEXT NOT NULL DEFAULT '';
		`,
	},
	{
		// v11: conversations.skill_set — the conversation's
		// ACTIVE SKILL SET: the
		// identifiers of the loaded skills (a JSON array of
		// "global:<name>" / "ws:<workspace>:<name>" keys, empty = none).
		// The request's skill block is REBUILT from these identifiers on
		// every request (the content re-read from the store /.SKILLS
		// file), so the loaded context survives a bevin restart — the set
		// is state, not a runtime handle (the user's amendment: the
		// identifiers are trackable, so the block is rebuildable). The
		// column is internal: the agent's skill tools and the
		// workspace-pointer change paths own it, never the UI.
		version: 11,
		up: `
		ALTER TABLE conversations ADD COLUMN skill_set TEXT NOT NULL DEFAULT '';
		`,
	},
	{
		// v12: conversations.kv_cache_backend — the base URL of
		// the llama backend that holds this conversation's KV cache file
		// (bevin-side explicit KV management). The file
		// (cache_conv_<id>.bin) lives on the backend that last saved it;
		// model resolution (a display name served by several providers)
		// prefers a provider on the holder, so the conversation's next
		// model call loads the cache and prefills only the delta instead of
		// the full prefix. '' = no holder recorded (new conversation,
		// non-llama model, or a cleared stale tracking).
		version: 12,
		up: `
		ALTER TABLE conversations ADD COLUMN kv_cache_backend TEXT NOT NULL DEFAULT '';
		`,
	},
	{
		// v13: the cron system (CRON — SCHEDULED JOBS WITH DETERMINISTIC HOOKS). cron_jobs: a scheduled job =
		// schedule (interval cadence) + hook (a Starlark script that
		// observes and decides, returning {fire, context, reason}) +
		// action (task | notify | log). Clock values are unix seconds
		// (comparable; RFC3339Nano strings are display timestamps and do
		// not compare lexicographically once the fractional width varies).
		// next_due_at drives the tick query; skip-while-running advances it
		// a full period so a job never queues behind itself. cron_runs: the
		// append-only audit (fired | skipped-running | error) and the
		// "since last run" record (the hook's context payload).
		version: 13,
		up: `
		CREATE TABLE cron_jobs (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			owner TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			schedule_kind TEXT NOT NULL,
			schedule_value TEXT NOT NULL,
			hook_source TEXT NOT NULL DEFAULT '',
			action_kind TEXT NOT NULL,
			action_config TEXT NOT NULL DEFAULT '',
			last_fired_at INTEGER,
			last_run_at INTEGER,
			last_status TEXT,
			last_reason TEXT,
			next_due_at INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);
		CREATE INDEX idx_cron_jobs_due ON cron_jobs(enabled, next_due_at);
		CREATE TABLE cron_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			job_id TEXT NOT NULL,
			tick_at INTEGER NOT NULL,
			fired INTEGER NOT NULL,
			status TEXT NOT NULL,
			reason TEXT NOT NULL DEFAULT '',
			task_id TEXT,
			context TEXT NOT NULL DEFAULT '',
			started_at INTEGER,
			finished_at INTEGER
		);
		CREATE INDEX idx_cron_runs_job ON cron_runs(job_id, id);
		`,
	},
	{
		// v14: cron_runs.output — the command action's
		// captured (capped) stdout+stderr. The run history carries "what the check saw": the
		// board's run detail and the agent's cron_view's show render it. '' =
		// no captured output (a non-command row, a command that
		// produced none, or a hard error before any output).
		version: 14,
		up: `
		ALTER TABLE cron_runs ADD COLUMN output TEXT NOT NULL DEFAULT '';
		`,
	},
	{
		// v15: attachments — the disk-backed half of a chat
		// message's attachments (IMAGE PERSISTENCE). The user's attached
		// image BYTES live on disk
		// under the user's data dir (users/<handle>/attachments/
		// <conv-id>/<seq>-<ord>.<ext>); this row is the DB half (the P12
		// pattern — disk holds the bytes, the DB holds the metadata).
		// kind: "image" (a chat image upload; the device-screenshot source
		// lands with the node half) | "location" (the user's shared
		// precise location — its record IS this row: the payload JSON
		// (lat/lon/accuracy_m); there is no disk file, the store is in
		// the data dir). The marker line in the user row's content
		// ("(N image(s) attached)", "(location shared)") is the
		// model-facing form and is unchanged; these rows serve the
		// PERSISTENT UI preview (history reload, other devices).
		// rel_path is relative to the user's attachments dir (images
		// only). sha256 covers the bytes (images) or the payload (location)
		// — integrity for the /disk audit. message_id cascades, so a
		// conversation delete takes its attachments with it.
		version: 15,
		up: `
			CREATE TABLE IF NOT EXISTS attachments (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
				kind       TEXT NOT NULL,
				ord        INTEGER NOT NULL DEFAULT 1,
				name       TEXT NOT NULL DEFAULT '',
				mime       TEXT NOT NULL DEFAULT '',
				size       INTEGER NOT NULL DEFAULT 0,
				sha256     TEXT NOT NULL DEFAULT '',
				rel_path   TEXT NOT NULL DEFAULT '',
				payload    TEXT NOT NULL DEFAULT '',
				source     TEXT NOT NULL DEFAULT 'upload',
				node       INTEGER NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL
			);
			CREATE INDEX IF NOT EXISTS idx_att_message ON attachments(message_id);
			`,
	},
	{
		// v16: conversations.archived_at — the chat list's
		// ARCHIVE: a closed
		// conversation (the list row's × on an ACTIVE row) moves to the
		// list's archived section instead of being deleted. NULL =
		// active; the timestamp = when it was closed (the section's
		// order is last activity, not this). Archiving is VISIBILITY,
		// not a lifecycle change — the row keeps its messages, skill
		// set, workspace pointer, and KV cache, and stays openable and
		// sendable from the archived section (a restore clears the
		// stamp). DELETE stays the only history-destroying path.
		version: 16,
		up: `
			ALTER TABLE conversations ADD COLUMN archived_at TEXT;
			`,
	},
	{
		// v17: skills load tracking: per-skill LOAD TELEMETRY for the
		// global tier — load_count (total successful skill_loads) +
		// last_loaded_at (the most recent one; '' = never loaded). The
		// workspace tier carries the same two fields in its.SKILLS
		// files, the harness tier (release-atomic — no store row) in
		// the user_state harness_skill_loads map. The skill-curation
		// pass's unused heuristic reads these.
		version: 17,
		up: `
			ALTER TABLE skills ADD COLUMN load_count INTEGER NOT NULL DEFAULT 0;
			ALTER TABLE skills ADD COLUMN last_loaded_at TEXT NOT NULL DEFAULT '';
			`,
	},
	{
		// v18: workspace_files mtime + last_curated_at: mtime is the file's
		// LAST MODIFICATION (RFC3339, set at index time and refreshed on
		// drift) — the doc-curation grace window measures from it (a doc
		// being actively worked on gets a fresh window); last_curated_at
		// is the doc-curation pass's per-file stamp (written only by the
		// pass on a DONE settle; only agent-created docs ever get one —
		// the 4-week no-recurate window).
		version: 18,
		up: `
			ALTER TABLE workspace_files ADD COLUMN mtime TEXT;
			ALTER TABLE workspace_files ADD COLUMN last_curated_at TEXT;
			`,
	},
	{
		// v19: conversations.last_usage_tokens — the
		// API-reported total tokens of the conversation's last model call
		// on its current context (0 = none yet). The context-usage
		// surfaces (the context_usage tool, the web bar's seed) read it
		// and max it in against the char/4 estimate the same way the
		// in-turn compaction trigger does: the estimate undercounts dense
		// content, a real measurement is worth more.
		version: 19,
		up: `
			ALTER TABLE conversations ADD COLUMN last_usage_tokens INTEGER NOT NULL DEFAULT 0;
			`,
	},
	{
		// v20: skill-block snapshot. skill_block
		// is the conversation's RENDERED skill block as a STORED
		// SNAPSHOT, re-rendered at COMPACTION ONLY (compaction is the
		// single re-render point in steady state — a live per-turn
		// re-read would make the block a function of exogenous files: a
		// skill edit session spanning K turns = K back-to-back prefix
		// re-encodes). NULL = a conversation created under this build,
		// not yet rendered (serves "" — its loaded skills' content rides
		// their load tool results until the first compaction promotes
		// them into the block); the "__MIGRATE__" sentinel = a
		// pre-upgrade conversation with loaded skills (its block was
		// live-rendered and may already be the only copy of a skill's
		// content after a prior compaction) — lazily backfilled once on
		// first render. skill_block_agents_hash = the AGENTS.md
		// content hash AT THE LAST RENDER ('' = no append: the code
		// skill was not active or the workspace has no file) — the
		// server's staleness hint compares the live file's hash against
		// it (NULL = not yet rendered: the hint is not comparable).
		version: 20,
		up: `
			ALTER TABLE conversations ADD COLUMN skill_block TEXT;
			ALTER TABLE conversations ADD COLUMN skill_block_agents_hash TEXT;
			UPDATE conversations SET skill_block = '__MIGRATE__' WHERE skill_set != '';
			`,
	},
	{
		// v21: conversations.purpose_turns — the
		// purpose-nudge cadence counter (user turns since the last
		// set_purpose) moved from the agent's in-memory roster state to
		// the conversation row: a restart no longer grants the
		// conversation a fresh silence window (staleness is a fact about
		// the conversation, not about the process).
		version: 21,
		up: `
			ALTER TABLE conversations ADD COLUMN purpose_turns INTEGER NOT NULL DEFAULT 0;
		`,
	},
	{
		// v22: cron_jobs.depends_on_job_id — one-shot
		// dependencies: an
		// `at` job can wait for another one-shot job's COMPLETION before
		// firing, so the agent can wire task graphs from one-shot jobs
		// (upstream task done -> downstream task fires; the graph is
		// jobs + the dependency edges, no new substrate). Plain TEXT, no
		// FK (the P21 convention): a deleted dependency target is a
		// FAILED dependency (the engine layer decides — it terminal-
		// skips the dependent), never a dangling-reference error.
		// (Landed as v21 in its branch; renumbered on the publish
		// rebase — v21 went to purpose_turns the same day.)
		version: 22,
		up: `
			ALTER TABLE cron_jobs ADD COLUMN depends_on_job_id TEXT;
		`,
	},
	{
		// v23: cron_jobs.depends_on_jobs — the dependency
		// SET (CRON DEPENDENCIES, multi-edge follow-up):
		// the single v22 edge becomes a JSON array of job IDs (the
		// conversations.skill_set pattern — a JSON array of identifiers
		// owned by the agent layer, never the UI), so a job may wait on
		// SEVERAL upstream jobs (fan-in / join nodes in the task graph;
		// diamonds allowed, cycles still refused at the agent layer).
		// "[]" = no dependencies — and [] is the CLEAR path
		// (cron_update with an empty set), where v22's single field was
		// replace-or-keep only. The backfill moves a v22 single edge
		// into the array (job ids are 24-hex, safe to interpolate); the
		// v22 column stays (legacy: read once here, never written
		// again).
		version: 23,
		up: `
			ALTER TABLE cron_jobs ADD COLUMN depends_on_jobs TEXT NOT NULL DEFAULT '[]';
			UPDATE cron_jobs SET depends_on_jobs = '["' || depends_on_job_id || '"]'
			WHERE depends_on_job_id IS NOT NULL AND depends_on_job_id <> '';
			`,
	},
	{
		// v24: conversations.nudge_seen — the relevance
		// nudge's dedupe tracker (the hit keys already surfaced to this
		// conversation) moved from the agent's in-memory roster state to
		// the conversation row: a restart no longer re-nudges what the
		// history already showed (the returned search results are a fact
		// about the conversation, not about the process). A JSON array
		// of identifiers owned by the agent layer (the skill_set /
		// depends_on_jobs convention); RESET to [] at every context
		// compaction (the nudged results ride the history the summary
		// folds away — the tracker is a fact about the CURRENT context,
		// and a fresh context may be nudged again).
		version: 24,
		up: `
				ALTER TABLE conversations ADD COLUMN nudge_seen TEXT NOT NULL DEFAULT '[]';
				`,
	},
	{
		// v25: agent messaging v2 — the unified transport
		// (one table, one lifecycle, one addressing convention, one
		// delivery channel).
		//
		// agent_messages gains the message model: kind (note | question
		// | result | heartbeat), attach (one workspace file path — the
		// file bus as cargo), reply_to_message_id (REPLY-TO ADDRESSING —
		// the message being answered; "thread" is reserved for the
		// conversation-fork feature, never this), state (pending |
		// delivered | bounced; the legacy delivered_at backfills it),
		// bounce_reason (target_deleted | target_closed | expired —
		// lazy discovery at contact points, no timers), expires_at (the
		// kind TTL: 24h note/question/result, 1h heartbeat), delivery_ref
		// (the consuming row/turn id — the receipt's substance).
		// Pre-existing pending rows backfill as note/pending with their
		// expiry computed from created_at + 24h; most are already expired
		// by first contact (the sweep on the first turn finds them).
		//
		// Clock values: fixed-width RFC3339 SECONDS ("…T12:00:00Z") —
		// comparable lexicographically (the v13 caveat: RFC3339Nano's
		// variable fractional width does not compare).
		//
		// tasks + conversations gain last_wake_at (the wake's 5-minute
		// spacing: R2 on the task row, R1 on the conversation row).
		//
		// messages gains the delivery-row fields for role=agentmsg rows
		// (every delivered agent message is a first-class row in the
		// target conversation — the row IS the delivery): from_display
		// (the identity line "bevin from conversation <…>", frozen at
		// delivery), am_kind, am_from_conversation (the reply ADDRESS —
		// the wire framing's "to=<sender>"; stored so the shared wire
		// renderer needs no store access), am_reply_to (the message
		// answered — the "re:" chip), am_attach (the envelope's file
		// reference), agent_message_id (the audit join back to the queue
		// row: state, receipts, TTL). All empty/nil on other roles.
		//
		// messages_fts gains from_display as an indexed column ("bevin
		// from conversation X" must be searchable — the verification
		// search that fooled the agent finds post-backs
		// unambiguously): an external-content FTS5 table cannot grow a
		// column, so it is dropped, recreated with the wider column set,
		// re-attached with its triggers, and rebuilt from the content
		// table.
		version: 25,
		up: `
				ALTER TABLE agent_messages ADD COLUMN kind TEXT NOT NULL DEFAULT 'note';
				ALTER TABLE agent_messages ADD COLUMN attach TEXT NOT NULL DEFAULT '';
				ALTER TABLE agent_messages ADD COLUMN reply_to_message_id INTEGER;
				ALTER TABLE agent_messages ADD COLUMN state TEXT NOT NULL DEFAULT 'pending';
				ALTER TABLE agent_messages ADD COLUMN bounce_reason TEXT;
				ALTER TABLE agent_messages ADD COLUMN expires_at TEXT;
				ALTER TABLE agent_messages ADD COLUMN delivery_ref TEXT;
				UPDATE agent_messages SET state = 'delivered' WHERE delivered_at IS NOT NULL;
				UPDATE agent_messages SET expires_at = strftime('%Y-%m-%dT%H:%M:%SZ', datetime(created_at, '+24 hours'));
				CREATE INDEX IF NOT EXISTS idx_am_from ON agent_messages(from_conversation, created_at);
				CREATE INDEX IF NOT EXISTS idx_am_state ON agent_messages(to_conversation, state);

				ALTER TABLE tasks ADD COLUMN last_wake_at TEXT NOT NULL DEFAULT '';
				ALTER TABLE conversations ADD COLUMN last_wake_at TEXT NOT NULL DEFAULT '';

				ALTER TABLE messages ADD COLUMN from_display TEXT NOT NULL DEFAULT '';
				ALTER TABLE messages ADD COLUMN am_kind TEXT NOT NULL DEFAULT '';
				ALTER TABLE messages ADD COLUMN am_from_conversation TEXT NOT NULL DEFAULT '';
				ALTER TABLE messages ADD COLUMN am_reply_to INTEGER;
				ALTER TABLE messages ADD COLUMN am_attach TEXT NOT NULL DEFAULT '';
				ALTER TABLE messages ADD COLUMN agent_message_id INTEGER;

				DROP TRIGGER IF EXISTS messages_ai;
				DROP TRIGGER IF EXISTS messages_ad;
				DROP TRIGGER IF EXISTS messages_au;
				DROP TABLE IF EXISTS messages_fts;
				CREATE VIRTUAL TABLE messages_fts USING fts5(
					content,
					from_display,
					content='messages', content_rowid='id',
					tokenize='porter unicode61'
				);
				CREATE TRIGGER messages_ai AFTER INSERT ON messages BEGIN
					INSERT INTO messages_fts(rowid, content, from_display) VALUES (new.id, new.content, new.from_display);
				END;
				CREATE TRIGGER messages_ad AFTER DELETE ON messages BEGIN
					INSERT INTO messages_fts(messages_fts, rowid, content, from_display) VALUES ('delete', old.id, old.content, old.from_display);
				END;
				CREATE TRIGGER messages_au AFTER UPDATE OF content ON messages BEGIN
					INSERT INTO messages_fts(messages_fts, rowid, content, from_display) VALUES ('delete', old.id, old.content, old.from_display);
					INSERT INTO messages_fts(rowid, content, from_display) VALUES (new.id, new.content, new.from_display);
				END;
				INSERT INTO messages_fts(messages_fts) VALUES ('rebuild');
				`,
	},
	{
		// v25: conversation threads: a thread is a FORKED conversation — its rows
		// are a physical copy of the parent's seq 0..origin (all roles,
		// new row ids), after which it behaves like any conversation.
		// parent_conversation_id: NULL = an ordinary conversation; the
		// thread's parent otherwise. Deleting the parent deletes its
		// threads: DeleteConversation cascades the children explicitly in
		// its transaction (no table-rebuild for a real FK — and threads
		// can't nest, so one level is the whole graph).
		// origin_message_id: the id of the PARENT's row the thread was
		// forked from (the pane's pinned origin header shows it);
		// origin_seq: that row's seq IN THE THREAD'S OWN COPY — the pane
		// hides the copied prefix below it, shows the row itself as the
		// pinned origin, and renders the rows above it as thread content
		// (a plain conversation's -1 marks "not a thread" — it has no
		// origin, and every row is content).
		// (Numbered v26 — upstream's agent-messaging-v2 transport took v25
		// first; the version must match the entry's position in the list.)
		version: 26,
		up: `
			ALTER TABLE conversations ADD COLUMN parent_conversation_id TEXT;
			ALTER TABLE conversations ADD COLUMN origin_message_id INTEGER;
			ALTER TABLE conversations ADD COLUMN origin_seq INTEGER NOT NULL DEFAULT -1;
			CREATE INDEX IF NOT EXISTS idx_conv_parent ON conversations(parent_conversation_id);
			`,
	},
	{
		// v27: the egress audit trail —
		// one append-only row per observed/declared outbound action
		// (internal/store/egress.go). The audit page (steps 3-5) reads
		// it; the lane hooks write it.
		version: 27,
		up: `
			CREATE TABLE IF NOT EXISTS egress_events (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				conv_id TEXT NOT NULL DEFAULT '',
				lane TEXT NOT NULL,
				kind TEXT NOT NULL CHECK (kind IN ('observed', 'declared')),
				host TEXT NOT NULL DEFAULT '',
				detail TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL
			);
			CREATE INDEX IF NOT EXISTS idx_egress_events_created ON egress_events (created_at);
			CREATE INDEX IF NOT EXISTS idx_egress_events_conv ON egress_events (conv_id);
			`,
	},
	{
		// v28: the context checkpoint compaction's directive-row state
		// (internal/agent/summarize.go): the compaction appends ONE
		// role=checkpoint row to the conversation's own request so the
		// call rides the conversation's KV-cached prefix (the old meta-
		// call re-prefilled the whole history); the state (pending /
		// consumed / failed) decides whether the request builder still
		// admits the row. '' = not a checkpoint (every other row — the
		// column default).
		version: 28,
		up:      `ALTER TABLE messages ADD COLUMN checkpoint_state TEXT NOT NULL DEFAULT '';`,
	},
	{
		// v29: the user message queue (P27, internal/store/userqueue.go):
		// every user send enqueues a row FIRST; the running turn's
		// boundaries (and the next interactive turn's start) deliver the
		// head. The queue row is the lifecycle record; the P3 message row
		// is the delivery (the P23 agent_messages idiom). FIFO by id.
		// held = an edit is in progress: only the head's held state gates
		// delivery (editing a later row never blocks its head).
		// location/images are JSON ('' = none): the image BYTES live in
		// the row until delivery (the P20 rows are keyed by the message
		// row, which exists only at delivery).
		version: 29,
		up: `
		CREATE TABLE IF NOT EXISTS queued_user_messages (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
			content         TEXT NOT NULL DEFAULT '',
			location        TEXT NOT NULL DEFAULT '',
			images          TEXT NOT NULL DEFAULT '',
			state           TEXT NOT NULL DEFAULT 'queued',
			held            INTEGER NOT NULL DEFAULT 0,
			created_at      TEXT NOT NULL,
			delivered_at    TEXT
		);
		CREATE INDEX IF NOT EXISTS idx_queued_user_messages ON queued_user_messages(conversation_id, state, id);
		`,
	},
	{
		// v30: conversations.reflection_nudge — the REFLECTION NUDGE's
		// pending stamp (internal/agent/reflectionnudge.go): a JSON
		// payload {seq, at, calls, reply} set when a turn settles after
		// clearing the "real work" bar (at least
		// reflectionNudgeMinToolCalls issued tool calls). Consumed at
		// the conversation's NEXT turn start (the agent is nudged to a
		// bounded capture check while the work is still in context) —
		// or, if the user doesn't return within reflectionNudgeDelay,
		// by the idle sweep (appended as a checkin row; the payload's
		// reply snippet is the re-reading anchor). '' = nothing
		// pending.
		version: 30,
		up: `
			ALTER TABLE conversations ADD COLUMN reflection_nudge TEXT NOT NULL DEFAULT '';
		`,
	},
	{
		// v31: attachments.workspace_id — the pointer half of the
		// IMAGE-PATH standard: a chat image that lives in a workspace's
		// attachments/ dir (an explicit upload — the file lands BEFORE
		// the message can be sent) gets a P20 row that POINTS at the
		// workspace file (workspace_id + the workspace-relative
		// rel_path) instead of a byte copy in the conversation's
		// attachments dir. '' = the copied form (device captures and
		// legacy rows: the bytes are under the user's attachments dir,
		// per rel_path).
		version: 31,
		up: `
			ALTER TABLE attachments ADD COLUMN workspace_id TEXT NOT NULL DEFAULT '';
		`,
	},
	{
		// v32: client_token on both row types of the send path — the
		// ROW-IDENTITY contract. The client's send POST carries a
		// client-generated token for the row it renders optimistically
		// (the turn-start bubble, born with data-pid). The token rides
		// the queue row (the send's P27) and the persisted user row
		// (the P3 delivered from it), and the "user" stream event
		// echoes it — so every path that must answer "which on-screen
		// row is this persisted row?" matches on the token instead of
		// guessing (the last-untagged-row heuristic, the snapshot
		// taken at fetch start). '' = a row the client never named
		// (old clients, task/wake rows).
		version: 32,
		up: `
			ALTER TABLE queued_user_messages ADD COLUMN client_token TEXT NOT NULL DEFAULT '';
			ALTER TABLE messages ADD COLUMN client_token TEXT NOT NULL DEFAULT '';
		`,
	},
	{
		// v33: per-conversation state version — a monotonic counter bumped by
		// triggers on EVERY messages/queued_user_messages row mutation
		// (insert, update, delete), inside the mutation's own transaction.
		// The client discards stale snapshots and applies newer ones as whole
		// replacements, deletions included; triggers make the bump coverage
		// complete without editing each mutation method.
		version: 33,
		up: `
			CREATE TABLE IF NOT EXISTS conversation_state (
				conversation_id TEXT PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
				version         INTEGER NOT NULL DEFAULT 0
			);
			CREATE TRIGGER IF NOT EXISTS messages_state_version_ai AFTER INSERT ON messages BEGIN
				INSERT INTO conversation_state (conversation_id, version)
				SELECT new.conversation_id, 1 WHERE EXISTS (SELECT 1 FROM conversations WHERE id = new.conversation_id)
				ON CONFLICT(conversation_id) DO UPDATE SET version = version + 1;
			END;
			CREATE TRIGGER IF NOT EXISTS messages_state_version_au AFTER UPDATE ON messages BEGIN
				INSERT INTO conversation_state (conversation_id, version)
				SELECT new.conversation_id, 1 WHERE EXISTS (SELECT 1 FROM conversations WHERE id = new.conversation_id)
				ON CONFLICT(conversation_id) DO UPDATE SET version = version + 1;
			END;
			CREATE TRIGGER IF NOT EXISTS messages_state_version_ad AFTER DELETE ON messages BEGIN
				INSERT INTO conversation_state (conversation_id, version)
				SELECT old.conversation_id, 1 WHERE EXISTS (SELECT 1 FROM conversations WHERE id = old.conversation_id)
				ON CONFLICT(conversation_id) DO UPDATE SET version = version + 1;
			END;
			CREATE TRIGGER IF NOT EXISTS queued_user_messages_state_version_ai AFTER INSERT ON queued_user_messages BEGIN
				INSERT INTO conversation_state (conversation_id, version)
				SELECT new.conversation_id, 1 WHERE EXISTS (SELECT 1 FROM conversations WHERE id = new.conversation_id)
				ON CONFLICT(conversation_id) DO UPDATE SET version = version + 1;
			END;
			CREATE TRIGGER IF NOT EXISTS queued_user_messages_state_version_au AFTER UPDATE ON queued_user_messages BEGIN
				INSERT INTO conversation_state (conversation_id, version)
				SELECT new.conversation_id, 1 WHERE EXISTS (SELECT 1 FROM conversations WHERE id = new.conversation_id)
				ON CONFLICT(conversation_id) DO UPDATE SET version = version + 1;
			END;
			CREATE TRIGGER IF NOT EXISTS queued_user_messages_state_version_ad AFTER DELETE ON queued_user_messages BEGIN
				INSERT INTO conversation_state (conversation_id, version)
				SELECT old.conversation_id, 1 WHERE EXISTS (SELECT 1 FROM conversations WHERE id = old.conversation_id)
				ON CONFLICT(conversation_id) DO UPDATE SET version = version + 1;
			END;
		`,
	},
	{
		// v34: covering index for ConversationStats — the chat list's
		// per-row count + watermark GROUP BY over messages. Without
		// the role in the index, every list load fetched every message
		// row just to filter on role; (conversation_id, role, seq)
		// makes it an index-only walk.
		version: 34,
		up:      `CREATE INDEX IF NOT EXISTS idx_msg_conv_role_seq ON messages(conversation_id, role, seq);`,
	},
	{
		// v35: every history load sweeps expired agent messages. The sweep
		// filters state + expires_at; without this index SQLite scans the
		// whole queue on each /messages response.
		version: 35,
		up:      `CREATE INDEX IF NOT EXISTS idx_am_state_expires ON agent_messages(state, expires_at);`,
	},
	{
		// v36: conversations.kv_cache_purged_at — the archived_at
		// stamp of the archive period whose KV cache the deferred
		// purge already deleted ('' = not yet purged). Archiving no
		// longer deletes the cache synchronously; the background sweep
		// purges conversations that have stayed archived past the
		// grace period, and this stamp keeps it from re-deleting on
		// every tick. A re-archive re-stamps archived_at, which
		// re-arms the purge.
		version: 36,
		up:      `ALTER TABLE conversations ADD COLUMN kv_cache_purged_at TEXT NOT NULL DEFAULT '';`,
	},
	{
		// v37: persona core Stage 1 (persona-design-core.md Section 6).
		// P27 personas + P28 facet vocabulary; Memory.Facet (single
		// string) gains a facets JSON array (existing values wrap as
		// 1-element lists — the legacy facet column is retained for
		// the FTS index and mirrors the first facet); profile KVs
		// gain facets; workspaces gain tags (<=3, user-set); every
		// conversation gains persona_id + persona_snapshot, frozen at
		// creation. Core is a built-in constant, not a row: the
		// persona_id default 'core' + empty snapshot parse as core,
		// so pre-v37 conversations keep seeing everything.
		version: 37,
		up: `
CREATE TABLE IF NOT EXISTS personas (
	id              TEXT PRIMARY KEY,
	name            TEXT NOT NULL,
	allowed_facets  TEXT NOT NULL DEFAULT '[]',
	history_allowed INTEGER NOT NULL DEFAULT 0,
	style           TEXT NOT NULL DEFAULT '',
	autonomy        TEXT NOT NULL DEFAULT '',
	created_at      TEXT NOT NULL,
	updated_at      TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS facets (
	name       TEXT PRIMARY KEY,
	created_at TEXT NOT NULL,
	approved   INTEGER NOT NULL DEFAULT 0
);
ALTER TABLE memories ADD COLUMN facets TEXT NOT NULL DEFAULT '[]';
UPDATE memories SET facets = '[' || json_quote(facet) || ']' WHERE facet <> '';
ALTER TABLE profile ADD COLUMN facets TEXT NOT NULL DEFAULT '[]';
ALTER TABLE workspaces ADD COLUMN tags TEXT NOT NULL DEFAULT '[]';
ALTER TABLE conversations ADD COLUMN persona_id TEXT NOT NULL DEFAULT 'core';
ALTER TABLE conversations ADD COLUMN persona_snapshot TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// v38: persona core Stage 3 (persona-design-core.md Section 8).
		// P29 persona_curation_proposals: the curation task's
		// facet-assignment / rename / merge / persona-edit batch.
		// Widening proposals queue as pending for user approval on
		// the profile page; narrowing ones auto-apply. And tasks
		// gain persona_snapshot: the resolved persona (including
		// any overlay, intersected) pinned at spawn, so a boot
		// re-dispatch of a not-yet-dispatched task reuses the
		// pinned resolution instead of falling back to restricted.
		version: 38,
		up: `
CREATE TABLE IF NOT EXISTS persona_curation_proposals (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	batch_id   TEXT NOT NULL DEFAULT '',
	kind       TEXT NOT NULL,
	target     TEXT NOT NULL,
	payload    TEXT NOT NULL,
	widening   INTEGER NOT NULL DEFAULT 0,
	status     TEXT NOT NULL DEFAULT 'pending',
	created_at TEXT NOT NULL,
	decided_at TEXT
);
ALTER TABLE tasks ADD COLUMN persona_snapshot TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// v39: facet-vocabulary bootstrap. v37 wrapped legacy memory
		// facet strings into memories.facets (and profile rows gained
		// facets) without registering any of them in the P28 facets
		// table, so the editor's combobox was empty for real users.
		// Backfill the distinct non-empty values from memories.facets
		// and profile.facets as unapproved vocabulary rows: picking
		// one in the editor and saving is what approves it. INSERT OR
		// IGNORE keeps already-registered rows (and their approval
		// state) untouched, so re-running is a no-op.
		version: 39,
		up: `
INSERT OR IGNORE INTO facets (name, created_at, approved)
SELECT DISTINCT TRIM(json_each.value), strftime('%Y-%m-%dT%H:%M:%SZ', 'now'), 0
FROM memories, json_each(memories.facets)
WHERE json_valid(memories.facets) AND typeof(json_each.value) = 'text' AND TRIM(json_each.value) <> '';
INSERT OR IGNORE INTO facets (name, created_at, approved)
SELECT DISTINCT TRIM(json_each.value), strftime('%Y-%m-%dT%H:%M:%SZ', 'now'), 0
FROM profile, json_each(profile.facets)
WHERE json_valid(profile.facets) AND typeof(json_each.value) = 'text' AND TRIM(json_each.value) <> '';
`,
	},
}
var currentSchemaVersion = 1 + len(userMigrations)

// migrateSchema runs the idempotent base DDL, refuses a file stamped by a
// newer build, then applies the numbered migrations this build has pending
// (file version below the step's). A fresh file records the base version too,
// so schema_version always starts at 1.
func migrateSchema(db *sql.DB, baseDDL string, migrations []migration, label string) error {
	if _, err := db.Exec(baseDDL); err != nil {
		return err
	}
	cur := 1 + len(migrations)
	var v int
	if err := db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&v); err != nil {
		return err
	}
	if v > cur {
		return fmt.Errorf("%s was written by a newer bevin build (schema v%d > v%d) — delete the data dir or upgrade bevin", label, v, cur)
	}
	// Record the base version (a fresh file has no rows at all).
	if _, err := db.Exec(`INSERT OR IGNORE INTO schema_version (version, applied_at) VALUES (1, ?)`, nowUTC()); err != nil {
		return err
	}
	for _, m := range migrations {
		if m.version <= v {
			continue
		}
		if err := applyMigration(db, m); err != nil {
			return fmt.Errorf("applying migration v%d: %w", m.version, err)
		}
	}
	return nil
}

// applyMigration runs one numbered step and its version record in a single
// transaction: either the DDL and the record land together, or neither does.
func applyMigration(db *sql.DB, m migration) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(m.up); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO schema_version (version, applied_at) VALUES (?, ?)`, m.version, nowUTC()); err != nil {
		return err
	}
	return tx.Commit()
}
