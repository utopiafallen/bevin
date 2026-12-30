package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Conversation is a P2 row.
type Conversation struct {
	ID                  string  `json:"id"`
	Title               string  `json:"title"`
	CreatedAt           string  `json:"created_at"`
	LastActivityAt      string  `json:"last_activity_at"`
	State               string  `json:"state"`
	FrozenSystemPrompt  string  `json:"frozen_system_prompt"`
	PromptInputVersions string  `json:"prompt_input_versions"`
	OwnerTaskID         *string `json:"owner_task_id,omitempty"`
	ActiveModelID       string  `json:"active_model_id"`
	// ReasoningEffort: the per-conversation reasoning-effort choice (one of
	// the active model's profile levels, e.g. low/medium/xhigh; "" = the
	// model's own default — the request builder sends nothing).
	ReasoningEffort string `json:"reasoning_effort"`
	// Purpose/Topic: the conversation's rolling self-reported summary
	// (concurrent-instances design, layer 2) — the one-liner the roster
	// shows to sibling conversations so a collision is a one-glance call.
	// Written by the summary nudge (SetConversationSummary), "" = unset.
	Purpose          string `json:"purpose"`
	Topic            string `json:"topic"`
	PurposeUpdatedAt string `json:"purpose_updated_at"`
	// WorkspaceID: the workspace LOADED into this conversation — the pointer the conversation works
	// in. Stored-state invariant: never "" — every conversation is
	// attached to a workspace, the harness workspace when no pick was
	// made. (The raw CreateConversation insert leaves "" for test
	// fixtures; the agent layer attaches the harness default
	// immediately, and ensureHarnessWorkspace backfills legacy "" rows.)
	// Loading is the pointer, not an event: its derived effects are the
	// workspace-local skill availability and the search tool's default
	// workspace scope.
	WorkspaceID string `json:"workspace_id"`
	// SkillSet: the conversation's ACTIVE SKILL SET — the identifiers of the skills the
	// conversation has loaded (a JSON array of "global:<name>" /
	// "ws:<workspace>:<name>" keys, empty = none). IDENTIFIERS ONLY —
	// the request's skill block is this set's RENDERED SNAPSHOT
	// (SkillBlock below), re-rendered at compaction only: a live per-request re-read
	// would make the block's bytes a function of exogenous files — a
	// skill edit session spanning K turns = K prefix re-encodes.
	SkillSet string `json:"skill_set"`
	// SkillBlock: the conversation's RENDERED skill block as a stored
	// SNAPSHOT. nil =
	// a conversation created under this build, not yet rendered (serves
	// "" — its loaded skills' content rides their load tool results
	// until the first compaction promotes them into the block);
	// "__MIGRATE__" = a pre-upgrade conversation with loaded skills,
	// lazily backfilled once on first render (its live-rendered block
	// may already be the only copy of a skill's content after a prior
	// compaction); otherwise the rendered text ("" = rendered, nothing
	// loaded).
	SkillBlock *string `json:"skill_block,omitempty"`
	// SkillBlockAgentsHash: the AGENTS.md content hash AT THE LAST
	// RENDER (the workspace file's sha256 hex; "" = no append: the code
	// skill was not active or the workspace has no file) — the server's
	// staleness hint compares the live file's hash against it. nil =
	// not yet rendered (the hint is not comparable).
	SkillBlockAgentsHash *string `json:"skill_block_agents_hash,omitempty"`
	// ArchivedAt: when the conversation was CLOSED into the chat list's
	// archived section — nil =
	// active. Visibility only: an archived conversation keeps its
	// messages and stays openable/sendable (a restore clears the stamp);
	// only a DELETE destroys the history.
	ArchivedAt *string `json:"archived_at,omitempty"`

	// LastUsageTokens: the API-reported total tokens of the conversation's
	// last model call on its current context (0 = none yet — backends that
	// omit usage, or a fresh post-compaction context). A lower bound on
	// every future call's prompt (history only grows); the context-usage
	// surfaces max it in against the char/4 estimate exactly the way the
	// in-turn compaction trigger does (agent.go), so they never understate
	// dense content.
	LastUsageTokens int `json:"-"`

	// PurposeTurns: user turns since the last set_purpose (the purpose
	// nudge's cadence counter, roster.go). Persisted rather than
	// in-memory so a restart doesn't grant the conversation a fresh
	// silence window: staleness is a fact about the conversation, not
	// about the process.
	PurposeTurns int `json:"-"`

	// NudgeSeen: the relevance nudge's dedupe tracker — the hit keys
	// already surfaced to this conversation (a JSON array, agent-layer
	// owned — see the v24 migration). A restart must not re-nudge what
	// the history already showed; the tracker is cleared at every
	// context compaction (the nudged results ride the history the
	// summary folds away — a fresh context may be nudged again).
	NudgeSeen string `json:"-"`

	// ReflectionNudge: the REFLECTION NUDGE's pending stamp (the v30
	// migration) — a JSON payload {seq, at, calls, reply} set when a
	// turn settles after clearing the "real work" bar, and taken
	// (atomically, the Take* methods below) at the conversation's next
	// turn start or by the idle sweep at the stamp's deadline.
	// '' = nothing pending.
	ReflectionNudge string `json:"-"`

	// LastWakeAt: the wake's 5-minute spacing stamp for this
	// conversation (R1 — human-facing; R2 lives on the owning task row).
	// Fixed-width RFC3339 seconds ("" = never woken). A wake scheduled
	// within the spacing stays pending and fires at the next natural
	// trigger (the loop guard — no cap, by design).
	LastWakeAt string `json:"last_wake_at,omitempty"`

	// Thread pointer: ParentConversationID nil = an ordinary conversation;
	// set = the thread's parent (threads can't nest — the fork refuses a
	// threaded parent). OriginMessageID is the id of the PARENT's row the
	// thread forked from; OriginSeq is that row's seq in the thread's own
	// copy (-1 on a plain conversation = no origin, every row is content).
	ParentConversationID *string `json:"parent_conversation_id,omitempty"`
	OriginMessageID      *int64  `json:"origin_message_id,omitempty"`
	OriginSeq            int     `json:"origin_seq,omitempty"`

	// PersonaID / PersonaSnapshot: the disclosure persona frozen at
	// creation (persona core Stage 1, Section 6). PersonaSnapshot is
	// the JSON resolution (allowed facets, history flag, style,
	// autonomy, base+overlay, version) — parsed via Snapshot().
	// 'core' + '' parse as the built-in core persona, so pre-v37
	// rows keep seeing everything.
	PersonaID       string `json:"persona_id"`
	PersonaSnapshot string `json:"persona_snapshot"`
}

// ErrNotFound is returned when a row is missing.
var ErrNotFound = errors.New("not found")

// ErrEmptyWorkspaceID is returned when a conversation workspace pointer
// write would store "" — a conversation is always attached to a
// workspace (the harness workspace is the default), never to none.
var ErrEmptyWorkspaceID = errors.New("workspace_id must not be empty")

// CreateConversation creates a conversation under the built-in core
// persona (Stage 1 default: 1:1 interactive → core, Section 7).
// Persona choice at creation is Stage 2; the snapshot is frozen here.
func (s *UserStore) CreateConversation(title, activeModelID string) (*Conversation, error) {
	snap := CoreSnapshot()
	return s.CreateConversationWithPersona(title, activeModelID, &snap)
}

// CreateConversationWithPersona creates a conversation frozen under
// the given snapshot (nil = core). The snapshot is serialized once,
// at creation, and never re-read from the persona row.
func (s *UserStore) CreateConversationWithPersona(title, activeModelID string, snap *PersonaSnapshot) (*Conversation, error) {
	if snap == nil {
		s := CoreSnapshot()
		snap = &s
	}
	id := newID()
	now := nowUTC()
	_, err := s.db.Exec(
		`INSERT INTO conversations (id, title, created_at, last_activity_at, state, active_model_id, persona_id, persona_snapshot) VALUES (?,?,?,?, 'active', ?,?,?)`,
		id, title, now, now, activeModelID, snap.PersonaID, MarshalSnapshot(*snap))
	if err != nil {
		return nil, err
	}
	return &Conversation{ID: id, Title: title, CreatedAt: now, LastActivityAt: now, State: "active", ActiveModelID: activeModelID, PersonaID: snap.PersonaID, PersonaSnapshot: MarshalSnapshot(*snap)}, nil
}

// SetConversationPersona freezes a new persona resolution onto a
// conversation. Stage 1 only stamps at creation; this exists for the
// creation paths that resolve the snapshot after the row exists
// (and for tests simulating a non-core creation). It is not a live
// persona-switch API — a switch means a new conversation. Once the
// conversation has any message, the snapshot is immutable: the
// transcript cannot be re-gated retroactively (Section 7).
func (s *UserStore) SetConversationPersona(id string, snap *PersonaSnapshot) error {
	if has, err := s.HasMessages(id); err == nil && has {
		return errors.New("persona is frozen: the conversation already has messages — a persona switch requires a new conversation")
	}
	if snap == nil {
		s := CoreSnapshot()
		snap = &s
	}
	res, err := s.db.Exec(`UPDATE conversations SET persona_id = ?, persona_snapshot = ? WHERE id = ?`, snap.PersonaID, MarshalSnapshot(*snap), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

const convCols = `id, title, created_at, last_activity_at, state, frozen_system_prompt, prompt_input_versions, owner_task_id, active_model_id, reasoning_effort, purpose, topic, purpose_updated_at, workspace_id, skill_set, skill_block, skill_block_agents_hash, archived_at, last_usage_tokens, purpose_turns, nudge_seen, last_wake_at, parent_conversation_id, origin_message_id, origin_seq, reflection_nudge, persona_id, persona_snapshot`

func scanConv(rs interface{ Scan(...any) error }, c *Conversation) error {
	return rs.Scan(&c.ID, &c.Title, &c.CreatedAt, &c.LastActivityAt, &c.State, &c.FrozenSystemPrompt, &c.PromptInputVersions, &c.OwnerTaskID, &c.ActiveModelID, &c.ReasoningEffort, &c.Purpose, &c.Topic, &c.PurposeUpdatedAt, &c.WorkspaceID, &c.SkillSet, &c.SkillBlock, &c.SkillBlockAgentsHash, &c.ArchivedAt, &c.LastUsageTokens, &c.PurposeTurns, &c.NudgeSeen, &c.LastWakeAt, &c.ParentConversationID, &c.OriginMessageID, &c.OriginSeq, &c.ReflectionNudge, &c.PersonaID, &c.PersonaSnapshot)
}

func (s *UserStore) GetConversation(id string) (*Conversation, error) {
	c := &Conversation{}
	err := scanConv(s.db.QueryRow(`SELECT `+convCols+` FROM conversations WHERE id = ?`, id), c)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// FindConversationByTitle returns the conversation with the given exact title
// (ErrNotFound when there is none).
func (s *UserStore) FindConversationByTitle(title string) (*Conversation, error) {
	c := &Conversation{}
	err := scanConv(s.db.QueryRow(`SELECT `+convCols+` FROM conversations WHERE title = ?`, title), c)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// DeleteConversation removes a conversation, ITS THREADS, and all of
// their message rows in one transaction (the FTS5 index follows via its
// triggers; the threads' tool calls + attachments follow via their
// message FKs). The conversation row determines existence: a delete that
// matches nothing is ErrNotFound and rolls back, so a missing id never
// touches message rows. The parent→thread cascade is explicit (the v25
// pointer has no real FK — no table-rebuild for one) and one level deep:
// threads can't nest, so a parent's children are the whole graph. The
// thread's attachment rows share the PARENT's on-disk files (the rel_path
// is parent-prefixed), so the parent's attachment dir is what holds them
// (the agent-layer delete removes it).
func (s *UserStore) DeleteConversation(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(`DELETE FROM conversations WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	// The bounce hook (agent messaging v2): the target conversation is
	// gone — its pending inbound queue rows bounce (target_deleted) and
	// stay in the table as the audit trail (the queue rows have no FK —
	// only the conversation and its messages go).
	if _, err := tx.Exec(`UPDATE agent_messages SET state = ?, bounce_reason = ? WHERE to_conversation = ? AND state = ?`,
		AgentMsgBounced, AgentMsgBounceDeleted, id, AgentMsgPending); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM messages WHERE conversation_id = ?`, id); err != nil {
		return err
	}
	// The threads forked from this conversation die with it (they are views of its history, not independent owners).
	if _, err := tx.Exec(`DELETE FROM messages WHERE conversation_id IN (SELECT id FROM conversations WHERE parent_conversation_id = ?)`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM conversations WHERE parent_conversation_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// HasMessages reports whether the conversation has at least one message.
func (s *UserStore) HasMessages(convID string) (bool, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE conversation_id = ?`, convID).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ErrThreadNesting: the fork's parent is already a thread (threads can't
// nest — a thread's history is the parent's, forking it again would make
// the "origin" a copy-of-a-copy the parent never shows).
var ErrThreadNesting = errors.New("threads can't nest")

// ErrThreadTaskConversation: the fork's parent is owned by a system task
// (a job run's transcript — invisible in the chat list, not threadable).
var ErrThreadTaskConversation = errors.New("task conversations can't be threaded")

// ErrThreadOrigin: the origin row is missing from the parent, or it is
// not a threadable row (user/assistant only — compaction markers, check-
// ins, and cards are context events, not points of the conversation to
// fork from).
var ErrThreadOrigin = errors.New("not a threadable message")

// ErrThreadExists: the parent row already carries a thread (one thread
// per message — the origin row's badge is the single entry point to it).
var ErrThreadExists = errors.New("this message already has a thread")

// ForkConversation creates a THREAD: a new conversation whose messages are a physical copy of the
// parent's rows with seq <= origin (ALL roles — compaction markers,
// check-ins, tool-carrying assistant rows; seq, content, reasoning,
// signatures, models, and timestamps preserved, new row ids), the copied
// rows' tool calls and attachments copied with them (new ids — the
// attachment rows keep the PARENT's rel_path, i.e. the SAME on-disk files
// under the parent's attachment dir: the parent owns the files and dies
// with its threads, so the rows never outlive the files). The thread
// inherits the parent's model, reasoning effort, workspace, skill set +
// rendered snapshot; it gets a fresh id/title/timestamps, the freshly
// baked frozen system prompt (the agent passes it — the store never
// bakes), an empty purpose/topic, zeroed usage/nudge/purpose-turn state,
// no owner task, no KV-cache holder (its context starts fresh on the
// first call).
//
// The origin row must be a user/assistant row of the PARENT (anything
// else is ErrThreadOrigin); the parent must be a plain conversation
// (ErrThreadNesting / ErrThreadTaskConversation); a missing parent or
// origin row is ErrNotFound / ErrThreadOrigin. One transaction: a failed
// fork leaves the parent untouched and no partial thread behind. It
// returns the new conversation + the origin row's seq — the pane's split
// point (the copied prefix below it renders hidden, the row itself pins
// as the origin header, the rows above are thread content).
// modelID + effort pin a pre-create selection onto the new thread (the
// draft pane's model pick rides on the fork, the same way the main
// pane's first send rides its pick on the create); empty inherits the
// parent's value.
func (s *UserStore) ForkConversation(parentID string, originMessageID int64, title, systemPrompt, modelID, effort string) (*Conversation, int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var parent Conversation
	if err := scanConv(tx.QueryRow(`SELECT `+convCols+` FROM conversations WHERE id = ?`, parentID), &parent); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, ErrNotFound
		}
		return nil, 0, err
	}
	if parent.ParentConversationID != nil {
		return nil, 0, ErrThreadNesting
	}
	if parent.OwnerTaskID != nil {
		return nil, 0, ErrThreadTaskConversation
	}
	var originSeq int
	if err := tx.QueryRow(`SELECT seq FROM messages WHERE id = ? AND conversation_id = ?`, originMessageID, parentID).Scan(&originSeq); errors.Is(err, sql.ErrNoRows) {
		return nil, 0, ErrThreadOrigin
	} else if err != nil {
		return nil, 0, err
	}
	var role string
	if err := tx.QueryRow(`SELECT role FROM messages WHERE id = ?`, originMessageID).Scan(&role); err != nil {
		return nil, 0, err
	}
	if role != "user" && role != "assistant" {
		return nil, 0, ErrThreadOrigin
	}
	// One thread per message: a second
	// fork off the same parent row is refused — the badge on the origin
	// row is the single entry point to its thread.
	var existing int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM conversations WHERE parent_conversation_id = ? AND origin_message_id = ?`, parentID, originMessageID).Scan(&existing); err != nil {
		return nil, 0, err
	}
	if existing > 0 {
		return nil, 0, ErrThreadExists
	}
	id := newID()
	now := nowUTC()
	amID, eff := parent.ActiveModelID, parent.ReasoningEffort
	if modelID != "" {
		amID = modelID
	}
	if effort != "" {
		eff = effort
	}
	// A thread inherits the parent's frozen persona snapshot: it is
	// the same context, not a new activation.
	if _, err := tx.Exec(`INSERT INTO conversations (id, title, created_at, last_activity_at, state, frozen_system_prompt, active_model_id, reasoning_effort, workspace_id, skill_set, skill_block, skill_block_agents_hash, parent_conversation_id, origin_message_id, origin_seq, persona_id, persona_snapshot)
		VALUES (?,?,?,?, 'active', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, title, now, now, systemPrompt, amID, eff, parent.WorkspaceID, parent.SkillSet, parent.SkillBlock, parent.SkillBlockAgentsHash, parentID, originMessageID, originSeq, parent.PersonaID, parent.PersonaSnapshot); err != nil {
		return nil, 0, err
	}
	// The copied prefix: every parent row up to and including the origin
	// (new ids, everything else preserved — the thread replays the exact
	// same context up to the origin, so its first call sends what the
	// parent sent up to there) — EXCEPT the role=checkpoint directive rows
	// (the compaction's machinery, not history: a still-pending one — a
	// fork racing a mid-compaction — would ride the thread's first request
	// as a dangling directive the model answers; a settled one is dead
	// weight whose outcome, the summary row, is copied).
	if _, err := tx.Exec(`INSERT INTO messages (conversation_id, role, content, reasoning, reasoning_signature, seq, created_at, model_id, compacted_from, compacted_to)
		SELECT ?, role, content, reasoning, reasoning_signature, seq, created_at, model_id, compacted_from, compacted_to
		FROM messages WHERE conversation_id = ? AND seq <= ? AND role <> 'checkpoint'`, id, parentID, originSeq); err != nil {
		return nil, 0, err
	}
	// The copied rows' tool calls (the P7 sidecar): the SAME calls, new
	// ids, remapped onto the COPIED message rows (joined by seq — unique
	// per conversation). Without them the copied assistant rows would
	// replay with dangling tool calls — a wire-illegal request for the
	// thread's first turn (its first model call is the copied prefix's
	// compaction checkpoint, when the prefix exceeds the budget).
	if _, err := tx.Exec(`INSERT INTO tool_calls (message_id, tool, args, result, success, created_at)
		SELECT nm.id, tc.tool, tc.args, tc.result, tc.success, tc.created_at
		FROM tool_calls tc
		JOIN messages om ON om.id = tc.message_id
		JOIN messages nm ON nm.conversation_id = ? AND nm.seq = om.seq
		WHERE om.conversation_id = ? AND om.seq <= ?`, id, parentID, originSeq); err != nil {
		return nil, 0, err
	}
	// The copied rows' attachments (the P20 rows): new ids, SAME rel_path
	// (the shared files — see the func doc).
	if _, err := tx.Exec(`INSERT INTO attachments (message_id, kind, ord, name, mime, size, sha256, rel_path, payload, source, node, created_at)
		SELECT nm.id, at.kind, at.ord, at.name, at.mime, at.size, at.sha256, at.rel_path, at.payload, at.source, at.node, at.created_at
		FROM attachments at
		JOIN messages om ON om.id = at.message_id
		JOIN messages nm ON nm.conversation_id = ? AND nm.seq = om.seq
		WHERE om.conversation_id = ? AND om.seq <= ?`, id, parentID, originSeq); err != nil {
		return nil, 0, err
	}
	c := &Conversation{}
	if err := scanConv(tx.QueryRow(`SELECT `+convCols+` FROM conversations WHERE id = ?`, id), c); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return c, originSeq, nil
}

// ThreadInfo is one thread forked from a conversation row (the parent
// message's badge data): the
// thread's id + its reply count (the thread's displayable rows strictly
// AFTER the origin — a just-forked thread has 0, and the badge appears
// with the thread's first reply).
type ThreadInfo struct {
	ID      string
	Replies int
}

// ThreadsByOrigin returns the conversation's threads keyed by the id of
// the PARENT row they were forked from (one query — a conversation's
// threads are few, and the parent's message endpoint attaches one entry
// per badge row). A conversation with no threads returns an empty map.
// (Threads themselves have no children — nesting is refused — so this is
// always one level.)
func (s *UserStore) ThreadsByOrigin(convID string) (map[int64][]ThreadInfo, error) {
	rows, err := s.db.Query(`
		SELECT t.origin_message_id, t.id,
			(SELECT COUNT(*) FROM messages m
			 WHERE m.conversation_id = t.id
			   AND m.seq > t.origin_seq
			   AND m.role IN ('user','assistant','summary','browser_flow','vault_flow','task'))
		FROM conversations t
		WHERE t.parent_conversation_id = ?
		ORDER BY t.last_activity_at`, convID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64][]ThreadInfo)
	for rows.Next() {
		var originID int64
		var ti ThreadInfo
		if err := rows.Scan(&originID, &ti.ID, &ti.Replies); err != nil {
			return nil, err
		}
		out[originID] = append(out[originID], ti)
	}
	return out, rows.Err()
}

// ThreadCounts returns the number of DIRECT threads per parent
// conversation in one pass (the conversation summary's thread_count —
// the slim list + the single-conversation endpoint). Conversations with
// no threads are absent.
func (s *UserStore) ThreadCounts() (map[string]int, error) {
	rows, err := s.db.Query(`
		SELECT parent_conversation_id, COUNT(*)
		FROM conversations
		WHERE parent_conversation_id IS NOT NULL
		GROUP BY parent_conversation_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var parentID string
		var n int
		if err := rows.Scan(&parentID, &n); err != nil {
			return nil, err
		}
		out[parentID] = n
	}
	return out, rows.Err()
}

// ListThreads returns the conversation's direct threads in activity
// order (nil when it has none) — the delete path's vector/KV sweep needs
// the ids, and the agent layer keeps no other index of them.
func (s *UserStore) ListThreads(parentID string) ([]Conversation, error) {
	rows, err := s.db.Query(`SELECT `+convCols+` FROM conversations WHERE parent_conversation_id = ? ORDER BY last_activity_at`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Conversation
	for rows.Next() {
		var c Conversation
		if err := scanConv(rows, &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// convListCols is the slim projection for ListConversations: the
// summary + roster read only these fields. The full convCols pulls
// frozen_system_prompt and skill_block (rendered prompt text, KBs
// each) for every row on every list load — the list never shows them.
const convListCols = `id, title, created_at, last_activity_at, owner_task_id, active_model_id, reasoning_effort, purpose, workspace_id, archived_at, parent_conversation_id, origin_message_id, origin_seq`

func scanConvList(rs interface{ Scan(...any) error }, c *Conversation) error {
	return rs.Scan(&c.ID, &c.Title, &c.CreatedAt, &c.LastActivityAt, &c.OwnerTaskID, &c.ActiveModelID, &c.ReasoningEffort, &c.Purpose, &c.WorkspaceID, &c.ArchivedAt, &c.ParentConversationID, &c.OriginMessageID, &c.OriginSeq)
}

func (s *UserStore) ListConversations() ([]Conversation, error) {
	rows, err := s.db.Query(`SELECT ` + convListCols + ` FROM conversations ORDER BY last_activity_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Conversation
	for rows.Next() {
		var c Conversation
		if err := scanConvList(rows, &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ConversationStats is one conversation's display-row stats (the chat
// list's row metadata): MessageCount = its displayable message rows
// (user/assistant/summary — what the chat log renders), MaxDisplaySeq =
// the newest of them (the client's unread watermark — -1 when it has
// none).
type ConversationStats struct {
	MessageCount  int
	MaxDisplaySeq int
}

// ConversationStats returns every conversation's display-row stats in a
// single pass (one GROUP BY over the messages — the chat list needs one
// count + watermark per row, and the per-user store holds a personal
// number of conversations, so a batch beats N+1 round-trips).
func (s *UserStore) ConversationStats() (map[string]ConversationStats, error) {
	rows, err := s.db.Query(`
		SELECT conversation_id, COUNT(*), COALESCE(MAX(seq), -1)
		FROM messages
		WHERE role IN ('user','assistant','summary','browser_flow','vault_flow','agentmsg','task')
		GROUP BY conversation_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]ConversationStats)
	for rows.Next() {
		var id string
		var st ConversationStats
		if err := rows.Scan(&id, &st.MessageCount, &st.MaxDisplaySeq); err != nil {
			return nil, err
		}
		out[id] = st
	}
	return out, rows.Err()
}

// ConversationStatsFor returns one conversation's display-row stats
// (the single-conversation path — the list endpoint's per-row fetch).
func (s *UserStore) ConversationStatsFor(convID string) (ConversationStats, error) {
	var st ConversationStats
	err := s.db.QueryRow(`
		SELECT COUNT(*), COALESCE(MAX(seq), -1)
		FROM messages
		WHERE conversation_id = ? AND role IN ('user','assistant','summary','browser_flow','vault_flow','agentmsg','task')`, convID).Scan(&st.MessageCount, &st.MaxDisplaySeq)
	return st, err
}

// SetConversationArchived closes a conversation into the chat list's
// archived section (archived=true stamps the current time) or restores
// it (archived=false clears the stamp). Visibility only: nothing else
// about the row changes — messages, skill set, workspace pointer, and
// KV cache are untouched, and an archived conversation stays openable
// and sendable. store.ErrNotFound when the conversation is missing.
func (s *UserStore) SetConversationArchived(id string, archived bool) error {
	var at *string
	if archived {
		t := nowUTC()
		at = &t
	}
	res, err := s.db.Exec(`UPDATE conversations SET archived_at = ? WHERE id = ?`, at, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	// The bounce hook (agent messaging v2): a closed (archived) target
	// stops receiving queued agent messages — the pending inbound bounces
	// (target_closed) instead of waiting for a turn that the list no
	// longer promotes. A RESTORE (archived=false) un-bounces nothing
	// (bounces are terminal; the audit stands).
	if archived {
		if _, err := s.db.Exec(`UPDATE agent_messages SET state = ?, bounce_reason = ? WHERE to_conversation = ? AND state = ?`,
			AgentMsgBounced, AgentMsgBounceClosed, id, AgentMsgPending); err != nil {
			return err
		}
	}
	return nil
}

// ArchivedPastGrace returns the conversations whose current archive
// period started before cutoff and whose KV cache has not been purged
// for that period (the deferred archive purge's work list). Only
// id + archived_at are populated. A re-archive re-stamps archived_at,
// which re-arms the purge for the new period.
func (s *UserStore) ArchivedPastGrace(cutoff string) ([]Conversation, error) {
	rows, err := s.db.Query(`SELECT id, archived_at FROM conversations
		WHERE archived_at != '' AND archived_at < ?
		  AND (kv_cache_purged_at = '' OR kv_cache_purged_at != archived_at)
		ORDER BY archived_at`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Conversation
	for rows.Next() {
		var c Conversation
		if err := rows.Scan(&c.ID, &c.ArchivedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MarkKVCachePurged records that the conversation's KV cache was
// purged for the archive period that started at archivedAt (the
// deferred purge's done marker — keyed to the period, not "now", so a
// re-archive that re-stamps archived_at re-arms the purge even when
// the stamps share a second).
func (s *UserStore) MarkKVCachePurged(id, archivedAt string) error {
	_, err := s.db.Exec(`UPDATE conversations SET kv_cache_purged_at = ? WHERE id = ?`, archivedAt, id)
	return err
}

// SetConversationLastWake stamps the wake spacing clock for this
// conversation (R1 — the human-facing recipient; R2 wakes stamp the
// owning task row). Fixed-width RFC3339 seconds.
func (s *UserStore) SetConversationLastWake(id, at string) error {
	_, err := s.db.Exec(`UPDATE conversations SET last_wake_at = ? WHERE id = ?`, at, id)
	return err
}

// SetConversationModel changes the conversation's active model. (The in-flight
// turn completes on the old model; the new model applies from the next turn.)
func (s *UserStore) SetConversationModel(id, modelID string) error {
	res, err := s.db.Exec(`UPDATE conversations SET active_model_id = ?, last_activity_at = ? WHERE id = ?`, modelID, nowUTC(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetConversationKVBackend returns the base URL of the backend holding
// the conversation's prompt-prefix cache (a llama slot-save file or a
// hosted provider's server-side prefix cache; the v12 column) — empty
// when no holder is recorded (a new conversation or a cleared stale
// tracking). store.ErrNotFound when the conversation is missing.
func (s *UserStore) GetConversationKVBackend(id string) (string, error) {
	var backend string
	err := s.db.QueryRow(`SELECT kv_cache_backend FROM conversations WHERE id = ?`, id).Scan(&backend)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return backend, nil
}

// SetConversationKVBackend records ("" clears) the backend holding the
// conversation's prompt-prefix cache. Written after every completed
// model call on any provider (for llama the release-save rule keeps
// the file current there, at every slot release) and cleared when the
// tracked backend disappears from the config; model resolution and the
// scheduler prefer a pool on the recorded holder (cache locality over
// least-loaded). store.ErrNotFound when the conversation is missing.
func (s *UserStore) SetConversationKVBackend(id, backend string) error {
	res, err := s.db.Exec(`UPDATE conversations SET kv_cache_backend = ? WHERE id = ?`, backend, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetConversationLastUsage records the API-reported total tokens of the
// conversation's most recent model call (0 clears it — the compaction
// resets it, since the stored value is a lower bound on the prompt of the
// CURRENT context and a compaction shrinks that context).
func (s *UserStore) SetConversationLastUsage(id string, tokens int) error {
	res, err := s.db.Exec(`UPDATE conversations SET last_usage_tokens = ? WHERE id = ?`, tokens, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// BumpConversationPurposeTurns atomically increments the conversation's
// purpose-nudge turn counter (the turn-start check-in's cadence) and
// returns the new value (set_purpose resets it to 0 via
// SetConversationPurposeTurns).
func (s *UserStore) BumpConversationPurposeTurns(id string) (int, error) {
	var n int
	err := s.db.QueryRow(`UPDATE conversations SET purpose_turns = purpose_turns + 1 WHERE id = ? RETURNING purpose_turns`, id).Scan(&n)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	return n, nil
}

// SetConversationPurposeTurns is the set_purpose-side reset of the
// purpose-nudge turn counter (0).
func (s *UserStore) SetConversationPurposeTurns(id string, n int) error {
	res, err := s.db.Exec(`UPDATE conversations SET purpose_turns = ? WHERE id = ?`, n, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// nudgeSeenCap: the tracker's retention cap — the KEPT half is the
// newest (the keys append in turn order, the oldest drop first). The
// tracker resets at every compaction, so a long conversation only
// accumulates between compactions; 256 keys is far beyond one
// context's worth of nudges.
const nudgeSeenCap = 256

// GetConversationNudgeSeen returns the conversation's relevance-nudge
// dedupe tracker (the hit keys already surfaced to it — a JSON array on
// the row, agent-layer owned). Corrupt or missing content comes back
// empty (a lost tracker re-nudges: a duplicate hint, not a failure).
func (s *UserStore) GetConversationNudgeSeen(id string) ([]string, error) {
	var raw string
	if err := s.db.QueryRow(`SELECT nudge_seen FROM conversations WHERE id = ?`, id).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, nil
	}
	return out, nil
}

// AddConversationNudgeSeen appends freshly surfaced hit keys to the
// conversation's relevance-nudge tracker (deduped, capped at
// nudgeSeenCap — the oldest drop first, so an evicted key re-nudges
// again: the duplicate-hint failure mode, never a lost fresh one). One
// read-modify-write transaction: a conversation runs one turn at a
// time, but the write must not interleave with the row's other writers.
func (s *UserStore) AddConversationNudgeSeen(id string, keys []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw string
	if err := tx.QueryRow(`SELECT nudge_seen FROM conversations WHERE id = ?`, id).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	var ordered []string
	if err := json.Unmarshal([]byte(raw), &ordered); err != nil {
		ordered = nil // corrupt content: rebuild from the fresh keys
	}
	set := make(map[string]bool, len(ordered)+len(keys))
	for _, k := range ordered {
		set[k] = true
	}
	for _, k := range keys {
		if !set[k] {
			set[k] = true
			ordered = append(ordered, k)
		}
	}
	if len(ordered) > nudgeSeenCap {
		ordered = ordered[len(ordered)-nudgeSeenCap:]
	}
	b, err := json.Marshal(ordered)
	if err != nil {
		return err
	}
	res, err := tx.Exec(`UPDATE conversations SET nudge_seen = ? WHERE id = ?`, string(b), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// ResetConversationNudgeSeen clears the conversation's relevance-nudge
// tracker ([] — the context compaction's reset: the nudged results rode
// the history the summary folded away, so a fresh context may be
// nudged again).
func (s *UserStore) ResetConversationNudgeSeen(id string) error {
	res, err := s.db.Exec(`UPDATE conversations SET nudge_seen = '[]' WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetConversationReflectionNudge stores (or, when payload is "", clears)
// the conversation's pending REFLECTION NUDGE stamp (the v30 column).
// The agent layer stamps it when a turn settles after clearing the
// "real work" bar; it is consumed — never read in place — through the
// atomic Take* methods below.
func (s *UserStore) SetConversationReflectionNudge(id, payload string) error {
	res, err := s.db.Exec(`UPDATE conversations SET reflection_nudge = ? WHERE id = ?`, payload, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// TakeReflectionNudge atomically takes the pending stamp — the read and
// the clear are a compare-and-swap on the payload itself, so the
// turn-start delivery and the idle sweep (which take the same flag) can
// never both deliver it. Returns ("", false, nil) when nothing is
// pending or a concurrent taker won.
func (s *UserStore) TakeReflectionNudge(id string) (string, bool, error) {
	var payload string
	if err := s.db.QueryRow(`SELECT reflection_nudge FROM conversations WHERE id = ?`, id).Scan(&payload); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	if payload == "" {
		return "", false, nil
	}
	res, err := s.db.Exec(`UPDATE conversations SET reflection_nudge = '' WHERE id = ? AND reflection_nudge = ?`, id, payload)
	if err != nil {
		return "", false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", false, nil
	}
	return payload, true, nil
}

// TakeDueReflectionNudges returns the pending stamps whose deadline has
// passed — at least delay old AND no user row after the stamped seq
// (the user hasn't come back; their next turn start takes the flag
// first) — and atomically clears them (the per-row take is the same
// CAS as TakeReflectionNudge, so a turn that starts in the gap cannot
// double-deliver). convID -> payload.
func (s *UserStore) TakeDueReflectionNudges(delay time.Duration) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT id, reflection_nudge FROM conversations WHERE reflection_nudge != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type pending struct{ id, payload string }
	var list []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.payload); err != nil {
			return nil, err
		}
		list = append(list, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	out := map[string]string{}
	for _, p := range list {
		var meta struct {
			At  string `json:"at"`
			Seq int    `json:"seq"`
		}
		if err := json.Unmarshal([]byte(p.payload), &meta); err != nil || meta.At == "" {
			continue // corrupt stamp — leave it (a blip, never a wedge)
		}
		at, err := time.Parse(time.RFC3339, meta.At)
		if err != nil || now.Sub(at) < delay {
			continue
		}
		var userSince bool
		if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE conversation_id = ? AND role = 'user' AND seq > ?)`, p.id, meta.Seq).Scan(&userSince); err != nil {
			continue
		}
		if userSince {
			continue
		}
		if payload, ok, err := s.TakeReflectionNudge(p.id); err == nil && ok {
			out[p.id] = payload
		}
	}
	return out, nil
}

// AppendSystemRow appends a harness-internal (UI-filtered) row WITHOUT
// touching the conversation's last_activity_at and WITHOUT firing the
// AfterAppend hook: the idle reflection sweep's nudge targets an IDLE
// conversation — counting it as activity would make a dead conversation
// show "recent activity", and the tab nudge is moot (the UI filters the
// row anyway). The in-turn nudge paths use AppendMessage (their
// activity bump is the user turn's own).
func (s *UserStore) AppendSystemRow(convID, role, content string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var next int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), -1) + 1 FROM messages WHERE conversation_id = ?`, convID).Scan(&next); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO messages (conversation_id, role, content, seq, created_at) VALUES (?,?,?,?,?)`,
		convID, role, content, next, nowUTC()); err != nil {
		return err
	}
	return tx.Commit()
}

// SetConversationOwnerTask links a conversation to the task that owns it
// (pass "" to clear).
func (s *UserStore) SetConversationOwnerTask(convID, taskID string) error {
	var v *string
	if taskID != "" {
		v = &taskID
	}
	res, err := s.db.Exec(`UPDATE conversations SET owner_task_id = ? WHERE id = ?`, v, convID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetConversationTitle updates a conversation's title.
func (s *UserStore) SetConversationTitle(id, title string) error {
	_, err := s.db.Exec(`UPDATE conversations SET title = ? WHERE id = ?`, title, id)
	return err
}

// SetConversationReasoningEffort stores the per-conversation reasoning-effort
// choice ("" clears it — the model's own default then applies). The value is
// validated against the active model's profile by the caller (the store
// stores what it is told; the harness never sends an unsupported effort).
func (s *UserStore) SetConversationReasoningEffort(id, effort string) error {
	res, err := s.db.Exec(`UPDATE conversations SET reasoning_effort = ? WHERE id = ?`, effort, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetConversationWorkspace points the conversation at a workspace.
// "" is rejected (ErrEmptyWorkspaceID): a conversation is always
// attached, never unattached — callers that mean "the default" must
// resolve and pass the harness workspace's id. The value is otherwise
// validated by the caller (the id must be one of the user's
// workspaces); the store stores what it is told.
func (s *UserStore) SetConversationWorkspace(id, workspaceID string) error {
	if workspaceID == "" {
		return ErrEmptyWorkspaceID
	}
	res, err := s.db.Exec(`UPDATE conversations SET workspace_id = ? WHERE id = ?`, workspaceID, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// BackfillEmptyConversationWorkspaces attaches every conversation
// whose stored pointer is still "" (rows created before the
// stored-state invariant, or fixtures) to workspaceID — the harness
// workspace, resolved by the caller. Returns how many rows were
// converted. "" is rejected: a backfill must never re-introduce the
// state it exists to remove. Idempotent: a second call converts 0.
func (s *UserStore) BackfillEmptyConversationWorkspaces(workspaceID string) (int, error) {
	if workspaceID == "" {
		return 0, ErrEmptyWorkspaceID
	}
	res, err := s.db.Exec(`UPDATE conversations SET workspace_id = ? WHERE workspace_id = ''`, workspaceID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// SetConversationSkillSet stores the conversation's ACTIVE SKILL SET (the
// SKILL SYSTEM section): the loaded skills' identifiers (a JSON array —
// empty when nothing is loaded).
func (s *UserStore) SetConversationSkillSet(id string, keys []string) error {
	enc := ""
	if len(keys) > 0 {
		b, err := json.Marshal(keys)
		if err != nil {
			return err
		}
		enc = string(b)
	}
	res, err := s.db.Exec(`UPDATE conversations SET skill_set = ? WHERE id = ?`, enc, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetSkillBlockSnapshot stores the conversation's rendered skill-block
// snapshot + the AGENTS.md hash at that render (the lazy pre-upgrade backfill writes both too).
func (s *UserStore) SetSkillBlockSnapshot(id, block, agentsHash string) error {
	res, err := s.db.Exec(`UPDATE conversations SET skill_block = ?, skill_block_agents_hash = ? WHERE id = ?`, block, agentsHash, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ParseSkillSet decodes a stored active skill set (the JSON array in
// conversations.skill_set). A blank or unparseable value is an EMPTY set,
// never an error — a corrupt set must not kill the request path (the
// block simply renders nothing).
func ParseSkillSet(set string) []string {
	if strings.TrimSpace(set) == "" {
		return nil
	}
	var keys []string
	if err := json.Unmarshal([]byte(set), &keys); err != nil {
		return nil
	}
	return keys
}

// SetFrozenSystemPrompt stores the conversation's frozen system prompt:
// the base core + the user-profile section. The core never changes; the
// profile section is re-baked at every compaction event. It is the content of the
// system message the request builder sends.
func (s *UserStore) SetFrozenSystemPrompt(id, prompt string) error {
	res, err := s.db.Exec(`UPDATE conversations SET frozen_system_prompt = ? WHERE id = ?`, prompt, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetConversationSummary updates the conversation's rolling purpose/topic
// (concurrent-instances design, layer 2) and stamps when it was last updated.
// The summary nudge (set_conversation_summary tool) is the sole writer; the
// roster shows the staleness of this stamp, so an abandoned summary degrades
// visibly to the title instead of asserting a dead world.
func (s *UserStore) SetConversationSummary(id, purpose, topic string) error {
	res, err := s.db.Exec(`UPDATE conversations SET purpose = ?, topic = ?, purpose_updated_at = ? WHERE id = ?`, purpose, topic, nowUTC(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// The role=checkpoint directive row's lifecycle state (the context
// checkpoint compaction — internal/agent/summarize.go): the compaction
// appends ONE directive row to the conversation's own request so the call
// rides the conversation's KV-cached prefix (a foreign meta-call
// re-prefills the whole history); this state decides whether the request
// builder still admits the row. "" = not a checkpoint (every other row —
// the column default). CheckpointPending: the directive is live, admitted
// to the request (the trailing message of the checkpoint call).
// CheckpointConsumed: the checkpoint block parsed and was stored as the
// new summary row; the directive drops out of every later request.
// CheckpointFailed: the call or the parse failed and the row was
// abandoned (the old summary stays); it drops out like a consumed one.
// A boot sweep settles rows still pending after a restart here (their run
// is dead — nothing will ever consume them).
const (
	CheckpointPending  = "pending"
	CheckpointConsumed = "consumed"
	CheckpointFailed   = "failed"
)

// Message is a P3 row.
type Message struct {
	ID                 int64   `json:"id"`
	ConversationID     string  `json:"conversation_id"`
	Role               string  `json:"role"`
	Content            string  `json:"content"`
	Reasoning          string  `json:"reasoning,omitempty"`
	ReasoningSignature string  `json:"-"` // the per-turn signature of the trace (Anthropic replay); never sent to the client
	Seq                int     `json:"seq"`
	CreatedAt          string  `json:"created_at"`
	ModelID            *string `json:"model_id,omitempty"`
	// CompactedFrom / CompactedTo: the prompt size in tokens before / after
	// the context compaction this summary row records (0/0 = a pre-existing
	// summary row, no tokens recorded). Set only on role=summary rows at
	// compaction time; the UI renders them as the persistent compaction
	// marker ("Context compacted from X to Y tokens").
	CompactedFrom int `json:"compacted_from,omitempty"`
	CompactedTo   int `json:"compacted_to,omitempty"`
	// The delivery-row fields (role=agentmsg rows ONLY — every delivered
	// agent message is a first-class row in the target conversation; the
	// row IS the delivery, serving both the user (the visible bubble)
	// and the model (the wire framing). All empty/nil on other roles.)
	// FromDisplay: the identity line "bevin from conversation <…>" —
	// FROZEN at delivery (a later title change doesn't rewrite history).
	FromDisplay string `json:"from_display,omitempty"`
	// AMKind: the queue row's kind (note|question|result|heartbeat) —
	// the bubble's kind chip + the wire framing.
	AMKind string `json:"am_kind,omitempty"`
	// AMFromConv: the sender's conv id — the reply ADDRESS (the wire
	// framing's "to=<sender>"). Stored (not joined at wire time) so the
	// shared wire renderer needs no store access.
	AMFromConv string `json:"am_from_conversation,omitempty"`
	// AMReplyTo: the agent_messages.id this message answers (REPLY-TO
	// ADDRESSING — the "re:" chip; nil = not a reply).
	AMReplyTo *int64 `json:"am_reply_to,omitempty"`
	// AMAttach: the envelope's file reference (one workspace file path;
	// "" = none).
	AMAttach string `json:"am_attach,omitempty"`
	// AgentMessageID: the source queue row — the audit join back to
	// state, receipts, TTL.
	AgentMessageID *int64 `json:"agent_message_id,omitempty"`
	// CheckpointState: the role=checkpoint directive row's lifecycle
	// ("" = not a checkpoint; the Checkpoint* constants above). The
	// request builder admits checkpoint rows only while pending — a
	// consumed or failed directive must never re-surface in a later
	// request as a dangling "write a checkpoint" user message (the
	// tail-window fallback would carry it). Never sent to the client
	// (the row is filtered from the display like a check-in; the state
	// is server-side machinery).
	CheckpointState string `json:"-"`
	// ClientToken: the client's name for this row (the ROW-IDENTITY
	// contract — the send's optimistic row, born with the same token as
	// data-pid). Set on the turn's user row (delivered from the named
	// queue row); '' on every other row. Sent to the client: the
	// /messages reader's match key — the in-stream pull binds the
	// token's on-screen row instead of adopting positionally.
	ClientToken string `json:"client_token,omitempty"`
}

// Messages are searched in the per-user vector DB (semantic) + FTS5 (lexical);
// they carry no local embedding column.
const msgCols = `id, conversation_id, role, content, reasoning, reasoning_signature, seq, created_at, model_id, compacted_from, compacted_to, from_display, am_kind, am_from_conversation, am_reply_to, am_attach, agent_message_id, checkpoint_state, client_token`

func scanMsg(rs interface{ Scan(...any) error }, m *Message) error {
	var (
		replyTo sql.NullInt64
		srcAMID sql.NullInt64
	)
	if err := rs.Scan(&m.ID, &m.ConversationID, &m.Role, &m.Content, &m.Reasoning, &m.ReasoningSignature, &m.Seq, &m.CreatedAt, &m.ModelID, &m.CompactedFrom, &m.CompactedTo, &m.FromDisplay, &m.AMKind, &m.AMFromConv, &replyTo, &m.AMAttach, &srcAMID, &m.CheckpointState, &m.ClientToken); err != nil {
		return err
	}
	if replyTo.Valid {
		m.AMReplyTo = &replyTo.Int64
	}
	if srcAMID.Valid {
		m.AgentMessageID = &srcAMID.Int64
	}
	return nil
}

// AppendMessage adds a message to a conversation with the next seq (atomic).
// reasoning (the model's thinking trace for an assistant turn) +
// reasoningSignature (its per-turn signature, Anthropic) and modelID may be
// empty/nil. The row carries no client token (the send path's user rows use
// AppendMessageWithClientToken).
func (s *UserStore) AppendMessage(convID, role, content, reasoning, reasoningSignature string, modelID *string) (*Message, error) {
	return s.AppendMessageWithClientToken(convID, role, content, reasoning, reasoningSignature, modelID, "")
}

// AppendMessageWithClientToken is AppendMessage + the client token (the
// ROW-IDENTITY contract): the turn's user row is persisted under the name
// the client gave it — the "user" event's echo and the /messages reader
// match the on-screen row by token instead of adopting positionally.
func (s *UserStore) AppendMessageWithClientToken(convID, role, content, reasoning, reasoningSignature string, modelID *string, clientToken string) (*Message, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("append: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var next int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), -1) + 1 FROM messages WHERE conversation_id = ?`, convID).Scan(&next); err != nil {
		return nil, fmt.Errorf("append: seq: %w", err)
	}
	now := nowUTC()
	// A checkpoint directive row is born PENDING (the store owns the state
	// machine — the request builder admits it from the moment of commit, and
	// the boot sweep settles it failed if the compaction run dies before it
	// is consumed). Every other role keeps the column default ("" = not a
	// checkpoint).
	state := ""
	if role == "checkpoint" {
		state = CheckpointPending
	}
	res, err := tx.Exec(`INSERT INTO messages (conversation_id, role, content, reasoning, reasoning_signature, seq, created_at, model_id, checkpoint_state, client_token) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		convID, role, content, reasoning, reasoningSignature, next, now, modelID, state, clientToken)
	if err != nil {
		return nil, fmt.Errorf("append: insert: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("append: lastid: %w", err)
	}
	if _, err := tx.Exec(`UPDATE conversations SET last_activity_at = ? WHERE id = ?`, now, convID); err != nil {
		return nil, fmt.Errorf("append: touch: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("append: commit: %w", err)
	}
	if s.AfterAppend != nil {
		// AFTER the commit: the row is durable, so the observer's view of
		// it is always consistent. A failed append never fires the hook —
		// and a hook that blocks or panics can't roll the row back.
		s.AfterAppend(convID, next)
	}
	return &Message{ID: id, ConversationID: convID, Role: role, Content: content, Reasoning: reasoning, ReasoningSignature: reasoningSignature, Seq: next, CreatedAt: now, ModelID: modelID, CheckpointState: state, ClientToken: clientToken}, nil
}

// AppendAgentMessageRow appends one DELIVERY row (role is set by the
// caller — the agent layer's roleAgentMsg): the first-class message row
// an delivered agent message becomes in the TARGET conversation (the row
// IS the delivery — it serves both the user (the visible bubble) and the
// model (the wire framing)). content is the CLEAN message text (no
// presentation baked in — the framing is added at wire time); the
// delivery fields (fromDisplay/kind/fromConv/replyTo/attach/srcAMID)
// carry the envelope (the identity line, FROZEN here at delivery; the
// reply address; the "re:" pointer; the file reference; the audit join
// back to the queue row). Atomic like AppendMessage (seq + insert +
// touch); the FTS trigger indexes content AND from_display.
func (s *UserStore) AppendAgentMessageRow(convID, role, content, fromDisplay, kind, fromConv string, replyTo *int64, attach string, srcAMID *int64) (*Message, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("append agentmsg: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var next int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), -1) + 1 FROM messages WHERE conversation_id = ?`, convID).Scan(&next); err != nil {
		return nil, fmt.Errorf("append agentmsg: seq: %w", err)
	}
	now := nowUTC()
	res, err := tx.Exec(`INSERT INTO messages (conversation_id, role, content, seq, created_at, from_display, am_kind, am_from_conversation, am_reply_to, am_attach, agent_message_id) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		convID, role, content, next, now, fromDisplay, kind, fromConv, replyTo, attach, srcAMID)
	if err != nil {
		return nil, fmt.Errorf("append agentmsg: insert: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("append agentmsg: lastid: %w", err)
	}
	if _, err := tx.Exec(`UPDATE conversations SET last_activity_at = ? WHERE id = ?`, now, convID); err != nil {
		return nil, fmt.Errorf("append agentmsg: touch: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("append agentmsg: commit: %w", err)
	}
	if s.AfterAppend != nil {
		s.AfterAppend(convID, next)
	}
	return &Message{ID: id, ConversationID: convID, Role: role, Content: content, Seq: next, CreatedAt: now, FromDisplay: fromDisplay, AMKind: kind, AMFromConv: fromConv, AMReplyTo: replyTo, AMAttach: attach, AgentMessageID: srcAMID}, nil
}

// SetMessageCompaction stamps the prompt size in tokens before/after the
// context compaction a summary row records (the UI's "Context compacted from
// X to Y tokens" marker). Called right after the summary row is appended.
func (s *UserStore) SetMessageCompaction(id int64, from, to int) error {
	res, err := s.db.Exec(`UPDATE messages SET compacted_from = ?, compacted_to = ? WHERE id = ?`, from, to, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetMessageCheckpointState moves a role=checkpoint directive row through
// its lifecycle (the context checkpoint compaction): pending -> consumed
// (the checkpoint block was stored as the new summary row) or pending ->
// failed (the call or the parse failed — the old summary stays). The value
// is validated: a typo here would silently wedge the re-entry guard (a
// state the request builder never admits) or leak a settled directive into
// a request. store.ErrNotFound when the id is missing.
func (s *UserStore) SetMessageCheckpointState(id int64, state string) error {
	switch state {
	case CheckpointPending, CheckpointConsumed, CheckpointFailed:
	default:
		return fmt.Errorf("checkpoint state %q is not one of pending/consumed/failed", state)
	}
	res, err := s.db.Exec(`UPDATE messages SET checkpoint_state = ? WHERE id = ?`, state, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteMessage removes a row (two consumers: the context checkpoint
// compaction's failed-call cleanup — a PENDING directive row whose
// provider call never completed is deleted so the conversation's state is
// exactly as it was before the attempt, nothing produced, no audit row
// owed; and the model loop's 5xx drop-retry — a broken assistant carrier
// (a malformed tool call the provider 500s on) is dropped with its P7
// rows so the conversation can advance again). The FTS trigger keeps the
// search index in sync, and the tool-call / attachment sidecars cascade.
// The freed seq is never reused (seq is the persistence-order record, not
// a dense index). store.ErrNotFound when the id is missing.
func (s *UserStore) DeleteMessage(id int64) error {
	// Look the row up first: the delete hook owes the conversation id and
	// the deleted row's seq (the multi-device nudge payload), and an unknown
	// id is ErrNotFound exactly as before.
	var convID string
	var seq int
	if err := s.db.QueryRow(`SELECT conversation_id, seq FROM messages WHERE id = ?`, id).Scan(&convID, &seq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	res, err := s.db.Exec(`DELETE FROM messages WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if s.AfterDelete != nil {
		// AFTER the delete: the row is gone, so the observer's view of it is
		// always consistent. A failed delete never fires the hook.
		s.AfterDelete(convID, seq)
	}
	return nil
}

// SettleStaleCheckpointRows marks every still-pending role=checkpoint
// directive row failed (the boot sweep — the vault cards'
// settleStaleVaultCardsOnBoot precedent, called from the agent's New): a
// pending row whose compaction run is gone (a restart mid-compaction) is
// never consumed; left pending it would wedge the re-entry guard (every
// later compaction skipped) and a thread fork past it would copy the
// dangling directive. Marking it failed keeps the old summary (the
// compaction never anchored) and leaves the row as the audit trail.
// Returns the number of rows settled.
func (s *UserStore) SettleStaleCheckpointRows() (int, error) {
	res, err := s.db.Exec(`UPDATE messages SET checkpoint_state = ? WHERE role = 'checkpoint' AND checkpoint_state = ?`,
		CheckpointFailed, CheckpointPending)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// UpdateMessageContent rewrites a row's content in place (the browser-flow
// card's status update: the row persists ONCE as "pending" and is stamped
// completed/cancelled/timeout when the flow resolves — same seq, so the
// nudge-then-pull sync updates the card in place on every device).
func (s *UserStore) UpdateMessageContent(id int64, content string) error {
	res, err := s.db.Exec(`UPDATE messages SET content = ? WHERE id = ?`, content, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *UserStore) GetMessage(id int64) (*Message, error) {
	m := &Message{}
	err := scanMsg(s.db.QueryRow(`SELECT `+msgCols+` FROM messages WHERE id = ?`, id), m)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

func (s *UserStore) ListMessages(convID string) ([]Message, error) {
	rows, err := s.db.Query(`SELECT `+msgCols+` FROM messages WHERE conversation_id = ? ORDER BY seq`, convID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		if err := scanMsg(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// VaultFlowRows returns the user's vault card rows (the role=vault_flow
// messages — one per vault_set call, few per user): the boot sweep
// settles the ones still pending after a restart, and the card
// endpoints' self-heal matches one by its id.
func (s *UserStore) VaultFlowRows() ([]Message, error) {
	rows, err := s.db.Query(`SELECT ` + msgCols + ` FROM messages WHERE role = 'vault_flow' ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		if err := scanMsg(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListMessagesPaged returns one page of a conversation's DISPLAYABLE messages
// for the chat log's lazy loading: the most recent limit of them in seq order,
// optionally only those with seq < beforeSeq (the scroll-up cursor — the
// client prepends each page as it scrolls up). beforeSeq <= 0 means "no
// cursor" (the newest page).
//
// Only the displayable roles (user/assistant/summary/browser_flow) count
// toward the page size: check-in + system rows are model-facing internal
// rows the display path
// drops, so filtering here keeps "limit = N" meaning "N visible messages"
// instead of N raw rows (which would render as far fewer).
func (s *UserStore) ListMessagesPaged(convID string, limit, beforeSeq int) ([]Message, error) {
	if limit <= 0 {
		return s.ListMessages(convID)
	}
	query := `SELECT ` + msgCols + ` FROM messages WHERE conversation_id = ? AND role IN ('user','assistant','summary','browser_flow','vault_flow','agentmsg','task')`
	args := []any{convID}
	if beforeSeq > 0 {
		query += ` AND seq < ?`
		args = append(args, beforeSeq)
	}
	// Newest-first so the LIMIT takes the most recent `limit`; the result is
	// reversed back to seq order (oldest first) for the display.
	query += ` ORDER BY seq DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	desc := make([]Message, 0, limit)
	for rows.Next() {
		var m Message
		if err := scanMsg(rows, &m); err != nil {
			return nil, err
		}
		desc = append(desc, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Message, 0, len(desc))
	for i := len(desc) - 1; i >= 0; i-- {
		out = append(out, desc[i])
	}
	return out, nil
}

// MaxDisplaySeq returns the highest seq among the conversation's displayable
// rows (user/assistant/summary/browser_flow) — -1 when it has none. The seq space starts
// at 0 (AppendMessage's COALESCE(MAX(seq), -1) + 1), so a turn into a fresh
// conversation must snapshot -1: a "no rows yet" of 0 would make the turn's
// seq-0 row invisible to DisplaySeqsAfter, and the client's optimistic rows
// would tag out of alignment (a duplicate user bubble on the first send).
func (s *UserStore) MaxDisplaySeq(convID string) (int, error) {
	var seq int
	err := s.db.QueryRow(`SELECT COALESCE(MAX(seq), -1) FROM messages WHERE conversation_id = ? AND role IN ('user','assistant','summary','browser_flow','vault_flow','agentmsg','task')`, convID).Scan(&seq)
	return seq, err
}

// DisplaySeqsAfter returns the seqs of the conversation's displayable rows
// (user/assistant/summary/browser_flow) newer than afterSeq, in seq order —
// multi-device done-event payload: the client tags the rows it rendered
// optimistically (which have no seq until persisted) so a sync pull
// recognizes them instead of rendering them twice.
func (s *UserStore) DisplaySeqsAfter(convID string, afterSeq int) ([]int, error) {
	rows, err := s.db.Query(`SELECT seq FROM messages WHERE conversation_id = ? AND role IN ('user','assistant','summary','browser_flow','vault_flow','agentmsg','task') AND seq > ? ORDER BY seq ASC`, convID, afterSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var seqs []int
	for rows.Next() {
		var seq int
		if err := rows.Scan(&seq); err != nil {
			return nil, err
		}
		seqs = append(seqs, seq)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return seqs, nil
}

// LegacyTaskOpeningMessageIDs returns the ids of the LEGACY task-opening
// rows: user-role messages whose content starts with the task work
// message's boilerplate (tasks.go's taskWorkMessage). Before the task
// opening got its own role (roleTask), the boilerplate opening was
// persisted as a user row — and, like every user row, indexed into the
// user's vector collection. That indexing is the relevance nudge's
// self-match source (every task's boilerplate 0.95+-matches every other
// task's). The rows themselves STAY (the task's transcript remains
// searchable); the caller deletes their vector points (the agent's boot
// sweep) so the collection converges to the post-role state.
func (s *UserStore) LegacyTaskOpeningMessageIDs() ([]int64, error) {
	rows, err := s.db.Query(`SELECT id FROM messages WHERE role = 'user' AND content LIKE 'You are working a background task to completion.%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SearchMessages returns messages matching an FTS5 query, ranked by bm25.
// query must be valid FTS5 syntax (the caller sanitizes user text first).
// Checkpoint directive rows are EXCLUDED from the results (not just
// de-ranked): their content is the fixed harness contract, identical in
// every conversation — a search for any of its wording would surface the
// machinery of every conversation instead of the user's text.
func (s *UserStore) SearchMessages(query string, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`
		SELECT `+msgCols+`
		FROM messages
		WHERE EXISTS (SELECT 1 FROM messages_fts WHERE messages_fts.rowid = messages.id AND messages_fts MATCH ?)
		AND messages.role <> 'checkpoint'
		ORDER BY id
		LIMIT ?`, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		if err := scanMsg(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
