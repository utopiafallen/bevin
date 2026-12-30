package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---- P7 tool call ----

type ToolCall struct {
	ID        int64  `json:"id"`
	MessageID int64  `json:"message_id"`
	Tool      string `json:"tool"`
	Args      string `json:"args"`
	Result    string `json:"result"`
	Success   bool   `json:"success"`
	CreatedAt string `json:"created_at"`
}

func (s *UserStore) RecordToolCall(messageID int64, tool, args, result string, success bool) error {
	_, err := s.db.Exec(`INSERT INTO tool_calls (message_id, tool, args, result, success, created_at) VALUES (?,?,?,?,?,?)`,
		messageID, tool, args, result, boolInt(success), nowUTC())
	return err
}

// AppendToolCall persists one tool call as IN-FLIGHT before it runs: the row
// exists the instant the model requested it, so a crash mid-execution leaves
// an in-flight row (result="", success=0) instead of the assistant row
// silently lacking the call. Returns the new row's id.
func (s *UserStore) AppendToolCall(messageID int64, tool, args string) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO tool_calls (message_id, tool, args, result, success, created_at) VALUES (?,?,?,?,?,?)`,
		messageID, tool, args, "", 0, nowUTC())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// CompleteToolCall fills in an in-flight row's result.
func (s *UserStore) CompleteToolCall(id int64, result string, success bool) error {
	_, err := s.db.Exec(`UPDATE tool_calls SET result = ?, success = ? WHERE id = ?`, result, boolInt(success), id)
	return err
}

// UpdateToolCallText rewrites a tool-call row's args + result in place
// (the PLAINTEXT-PASTE FLOW's retroactive rewrite — the vault card's
// complete endpoint replaces a pasted credential in the rows the
// transcript rebuild re-sends to the model; the message rows are the
// sibling UpdateMessageContent's job).
func (s *UserStore) UpdateToolCallText(id int64, args, result string) error {
	res, err := s.db.Exec(`UPDATE tool_calls SET args = ?, result = ? WHERE id = ?`, args, result, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ConversationToolCall: a tool-call row + the seq of the message that
// carries it (the CARRIER — the assistant row the model issued the call
// in). The raw forensics payload joins the call to its carrier so the
// inspect view renders the call under the message it belongs to.
type ConversationToolCall struct {
	ToolCall
	CarrierSeq int `json:"carrier_seq"`
}

// ToolCallsForConversation returns EVERY tool-call row of the
// conversation (call + its result — a call is not a message row, it
// lives in the separate tool_calls table), joined to the carrier's seq.
// Order: the carrier's seq, then the call's id (the order the model
// requested the calls). The audit inspect view's full record.
func (s *UserStore) ToolCallsForConversation(convID string) ([]ConversationToolCall, error) {
	rows, err := s.db.Query(`SELECT tc.id, tc.message_id, tc.tool, tc.args, tc.result, tc.success, tc.created_at, m.seq
		FROM tool_calls tc JOIN messages m ON m.id = tc.message_id
		WHERE m.conversation_id = ? ORDER BY m.seq, tc.id`, convID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ConversationToolCall
	for rows.Next() {
		var ctc ConversationToolCall
		var ok int
		if err := rows.Scan(&ctc.ID, &ctc.MessageID, &ctc.Tool, &ctc.Args, &ctc.Result, &ok, &ctc.CreatedAt, &ctc.CarrierSeq); err != nil {
			return nil, err
		}
		ctc.Success = ok == 1
		out = append(out, ctc)
	}
	return out, rows.Err()
}

func (s *UserStore) ToolCallsForMessage(messageID int64) ([]ToolCall, error) {
	rows, err := s.db.Query(`SELECT id, message_id, tool, args, result, success, created_at FROM tool_calls WHERE message_id = ? ORDER BY id`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ToolCall
	for rows.Next() {
		var tc ToolCall
		var ok int
		if err := rows.Scan(&tc.ID, &tc.MessageID, &tc.Tool, &tc.Args, &tc.Result, &ok, &tc.CreatedAt); err != nil {
			return nil, err
		}
		tc.Success = ok == 1
		out = append(out, tc)
	}
	return out, rows.Err()
}

// ToolCallsForMessages is the batch form of ToolCallsForMessage: the rows
// for every given assistant message id, grouped by message id (each group
// in P7 id order = the order the model requested the calls). The request
// builder needs it to pair every assistant tool_calls message in the turn
// window with its results in one query.
func (s *UserStore) ToolCallsForMessages(messageIDs []int64) (map[int64][]ToolCall, error) {
	out := map[int64][]ToolCall{}
	if len(messageIDs) == 0 {
		return out, nil
	}
	ph := make([]string, len(messageIDs))
	args := make([]any, len(messageIDs))
	for i, id := range messageIDs {
		ph[i] = "?"
		args[i] = id
	}
	q := `SELECT id, message_id, tool, args, result, success, created_at FROM tool_calls WHERE message_id IN (`
	for i, p := range ph {
		if i > 0 {
			q += ", "
		}
		q += p
	}
	q += `) ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var tc ToolCall
		var ok int
		if err := rows.Scan(&tc.ID, &tc.MessageID, &tc.Tool, &tc.Args, &tc.Result, &ok, &tc.CreatedAt); err != nil {
			return nil, err
		}
		tc.Success = ok == 1
		out[tc.MessageID] = append(out[tc.MessageID], tc)
	}
	return out, rows.Err()
}

// ---- P9 audit event ----

type AuditEvent struct {
	ID        int64  `json:"id"`
	Kind      string `json:"kind"`
	Detail    string `json:"detail"`
	CreatedAt string `json:"created_at"`
}

func (s *UserStore) RecordAudit(kind, detail string) error {
	_, err := s.db.Exec(`INSERT INTO audit_events (kind, detail, created_at) VALUES (?,?,?)`, kind, detail, nowUTC())
	return err
}

// ---- P10 skill (user-global) ----

type Skill struct {
	ID           int64   `json:"id"`
	Name         string  `json:"name"`
	Description  string  `json:"description"`
	Content      string  `json:"content"`
	CreatedAt    string  `json:"created_at"`
	UpdatedAt    string  `json:"updated_at"`
	LoadCount    int64   `json:"load_count"`
	LastLoadedAt string  `json:"last_loaded_at"`
	MemoryRefs   []int64 `json:"memory_refs,omitempty"`
}

func (s *UserStore) CreateSkill(name, description, content string, memoryRefs []int64) (*Skill, error) {
	now := nowUTC()
	res, err := s.db.Exec(`INSERT INTO skills (name, description, content, created_at, updated_at) VALUES (?,?,?,?,?)`,
		name, description, content, now, now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	for _, mid := range memoryRefs {
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO skill_memory_refs (skill_id, memory_id) VALUES (?,?)`, id, mid); err != nil {
			return nil, err
		}
	}
	return &Skill{ID: id, Name: name, Description: description, Content: content, CreatedAt: now, UpdatedAt: now, MemoryRefs: memoryRefs}, nil
}

func (s *UserStore) ListSkills() ([]Skill, error) {
	rows, err := s.db.Query(`SELECT id, name, description, content, created_at, updated_at, load_count, last_loaded_at FROM skills ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Skill
	for rows.Next() {
		var sk Skill
		if err := rows.Scan(&sk.ID, &sk.Name, &sk.Description, &sk.Content, &sk.CreatedAt, &sk.UpdatedAt, &sk.LoadCount, &sk.LastLoadedAt); err != nil {
			return nil, err
		}
		out = append(out, sk)
	}
	return out, rows.Err()
}

func (s *UserStore) GetSkillByName(name string) (*Skill, error) {
	sk := &Skill{}
	err := s.db.QueryRow(`SELECT id, name, description, content, created_at, updated_at, load_count, last_loaded_at FROM skills WHERE name = ?`, name).
		Scan(&sk.ID, &sk.Name, &sk.Description, &sk.Content, &sk.CreatedAt, &sk.UpdatedAt, &sk.LoadCount, &sk.LastLoadedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	sk.MemoryRefs, err = s.GetSkillMemoryRefs(sk.ID)
	return sk, err
}

// GetSkillMemoryRefs returns the memory IDs a skill references.
func (s *UserStore) GetSkillMemoryRefs(skillID int64) ([]int64, error) {
	rows, err := s.db.Query(`SELECT memory_id FROM skill_memory_refs WHERE skill_id = ? ORDER BY memory_id`, skillID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var mid int64
		if err := rows.Scan(&mid); err != nil {
			return nil, err
		}
		out = append(out, mid)
	}
	return out, rows.Err()
}

func (s *UserStore) UpdateSkill(name, description, content string) error {
	res, err := s.db.Exec(`UPDATE skills SET description = ?, content = ?, updated_at = ? WHERE name = ?`,
		description, content, nowUTC(), name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetSkillUpdatedAt stamps a skill's updated_at directly (the column's
// RFC3339 format). Test seam for the skill-curation settle window: a
// fresh skill sits inside the 24h grace and cannot trigger the change
// pass, so the change-trigger tests backdate their fixtures (a real
// 24h wait is not an option).
func (s *UserStore) SetSkillUpdatedAt(name, ts string) error {
	res, err := s.db.Exec(`UPDATE skills SET updated_at = ? WHERE name = ?`, ts, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteSkill removes a global skill by name (its memory refs cascade via
// the FK). ErrNotFound when no skill has the name. The user's delete is a
// hard delete in v1 (the zombie-skill guard is deferred).
func (s *UserStore) DeleteSkill(name string) error {
	res, err := s.db.Exec(`DELETE FROM skills WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RecordSkillLoad records one successful skill_load for a global skill
//: the counter bumps and
// the last-load stamp is refreshed. ErrNotFound when no skill has the
// name (callers record only loads they just resolved).
func (s *UserStore) RecordSkillLoad(name string) error {
	res, err := s.db.Exec(`UPDATE skills SET load_count = load_count + 1, last_loaded_at = ? WHERE name = ?`, nowUTC(), name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// MaxSkillUpdatedAt returns the newest global skill's updated_at as unix
// seconds (0 when the user has no global skills): one half of the
// skill-curation hook's change trigger (the workspace tier's.SKILLS
// files are maxed by the caller — see the agent's hook env).
func (s *UserStore) MaxSkillUpdatedAt() (int64, error) {
	var ts sql.NullString
	if err := s.db.QueryRow(`SELECT MAX(updated_at) FROM skills`).Scan(&ts); err != nil {
		return 0, err
	}
	if !ts.Valid {
		return 0, nil
	}
	t, err := time.Parse(time.RFC3339Nano, ts.String)
	if err != nil {
		return 0, err
	}
	return t.Unix(), nil
}

// ---- P11 workspace ----

type Workspace struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	AgentNotes  string `json:"agent_notes"`
	CreatedAt   string `json:"created_at"`
	Size        int64  `json:"size"`
	Status      string `json:"status"`
	FolderPath  string `json:"folder_path"`
	// Tags: user-set disclosure tags (<=3, persona core Stage 1).
	// The workspace-file search leg returns only workspaces whose
	// tags are a subset of the active persona's allowed facets;
	// untagged workspaces are core-only. Agent-created workspaces
	// default untagged.
	Tags      []string  `json:"tags,omitempty"`
	Embedding []float32 `json:"-"`
}

const wsCols = `id, title, description, agent_notes, created_at, size, status, folder_path, embedding, tags`

func scanWS(rs interface{ Scan(...any) error }, w *Workspace) error {
	var emb []byte
	var tagsRaw string
	if err := rs.Scan(&w.ID, &w.Title, &w.Description, &w.AgentNotes, &w.CreatedAt, &w.Size, &w.Status, &w.FolderPath, &emb, &tagsRaw); err != nil {
		return err
	}
	w.Tags = ParseFacetList(tagsRaw)
	if len(emb) > 0 {
		w.Embedding = blobEmbed(emb)
	}
	return nil
}

func (s *UserStore) CreateWorkspace(title, description, folderPath string) (*Workspace, error) {
	id := newID()
	return s.CreateWorkspaceWithID(id, title, description, folderPath)
}

// CreateWorkspaceWithID is CreateWorkspace with a caller-chosen id (the
// workspace folder is named after it).
func (s *UserStore) CreateWorkspaceWithID(id, title, description, folderPath string) (*Workspace, error) {
	now := nowUTC()
	_, err := s.db.Exec(`INSERT INTO workspaces (id, title, description, agent_notes, created_at, size, status, folder_path) VALUES (?,?,?,?,?,0,'active',?)`,
		id, title, description, "", now, folderPath)
	if err != nil {
		return nil, err
	}
	return &Workspace{ID: id, Title: title, Description: description, CreatedAt: now, Status: "active", FolderPath: folderPath}, nil
}

func (s *UserStore) GetWorkspace(id string) (*Workspace, error) {
	w := &Workspace{}
	err := scanWS(s.db.QueryRow(`SELECT `+wsCols+` FROM workspaces WHERE id = ?`, id), w)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return w, nil
}

func (s *UserStore) ListWorkspaces() ([]Workspace, error) {
	rows, err := s.db.Query(`SELECT ` + wsCols + ` FROM workspaces ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workspace
	for rows.Next() {
		var w Workspace
		if err := scanWS(rows, &w); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// UpdateWorkspaceNotes updates the hidden agent_notes (agent-written, <=1000
// chars) used as a routing signal.
func (s *UserStore) UpdateWorkspaceNotes(id, notes string) error {
	_, err := s.db.Exec(`UPDATE workspaces SET agent_notes = ? WHERE id = ?`, notes, id)
	return err
}

// UpdateWorkspaceDescription updates the user-adjustable description. This is
// the mirrored write surface: the agent's workspace_edit tool and the user's
// UI edit (PATCH /api/workspaces/{id}) both land here — the same validation
// upstream, one row. A missing workspace is ErrNotFound (the callers turn it
// into a not-found answer).
func (s *UserStore) UpdateWorkspaceDescription(id, description string) error {
	res, err := s.db.Exec(`UPDATE workspaces SET description = ? WHERE id = ?`, description, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetWorkspaceTags replaces a workspace's user-set tags (<=3,
// validated). The disclosure gate on the workspace-file search leg
// keys on these; setting tags is a user act (Stage 2 UI), not an
// agent write.
func (s *UserStore) SetWorkspaceTags(id string, tags []string) error {
	tags, err := ValidateFacetList(tags)
	if err != nil {
		return err
	}
	res, err := s.db.Exec(`UPDATE workspaces SET tags = ? WHERE id = ?`, MarshalFacetList(tags), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *UserStore) SetWorkspaceSize(id string, size int64) error {
	_, err := s.db.Exec(`UPDATE workspaces SET size = ? WHERE id = ?`, size, id)
	return err
}

// SetWorkspaceEmbedding stores the workspace routing vector (title+desc+notes).
func (s *UserStore) SetWorkspaceEmbedding(id string, emb []float32) error {
	var col any
	if emb != nil {
		col = embedBlob(emb)
	}
	_, err := s.db.Exec(`UPDATE workspaces SET embedding = ? WHERE id = ?`, col, id)
	return err
}

// DeleteWorkspace removes the workspace (its file metadata rows cascade
// via the FK) and reassigns every conversation loaded into it to the
// harness workspace (a dangling pointer would 404 the.SKILLS read, and
// the stored pointer is never "": the harness workspace is the default
// attachment). The reassignment target is read from the remembered
// harness id inside the transaction and must still exist and not be
// the workspace being deleted; only when the harness workspace itself
// is deleted (or not yet seeded) do pointers fall back to "" — the
// next harness seed backfills them (ensureHarnessWorkspace). Both
// halves run in one transaction. The on-disk folder is the server's
// job (it owns the filesystem); this is the database half of a delete.
func (s *UserStore) DeleteWorkspace(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Resolve the reassignment target BEFORE deleting: the remembered
	// harness id, if it names a live workspace other than this one.
	fallback := ""
	var remembered string
	if err := tx.QueryRow(`SELECT value FROM user_state WHERE key = ?`, UserStateKeyHarnessWorkspace).Scan(&remembered); err == nil && remembered != "" && remembered != id {
		var live int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM workspaces WHERE id = ?`, remembered).Scan(&live); err == nil && live > 0 {
			fallback = remembered
		}
	}
	res, err := tx.Exec(`DELETE FROM workspaces WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(`UPDATE conversations SET workspace_id = ? WHERE workspace_id = ?`, fallback, id); err != nil {
		return err
	}
	// Scrub the deleted workspace's skills from those conversations'
	// ACTIVE SKILL SETS (the pointer is reassigned above): a
	// "ws:<id>:<name>" key can never resolve again. (The block render
	// prunes stale keys lazily too — this keeps the stored set true.)
	rows, err := tx.Query(`SELECT id, skill_set FROM conversations WHERE skill_set != ''`)
	if err != nil {
		return err
	}
	var scrubs [][2]string // (conversation id, pruned set)
	for rows.Next() {
		var cid, set string
		if err := rows.Scan(&cid, &set); err != nil {
			rows.Close()
			return err
		}
		prefix := "ws:" + id + ":"
		var kept []string
		for _, k := range ParseSkillSet(set) {
			if !strings.HasPrefix(k, prefix) {
				kept = append(kept, k)
			}
		}
		if len(kept) != len(ParseSkillSet(set)) {
			enc := ""
			if len(kept) > 0 {
				b, err := json.Marshal(kept)
				if err != nil {
					rows.Close()
					return err
				}
				enc = string(b)
			}
			scrubs = append(scrubs, [2]string{cid, enc})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, s := range scrubs {
		if _, err := tx.Exec(`UPDATE conversations SET skill_set = ? WHERE id = ?`, s[1], s[0]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- P12 workspace file ----

type WorkspaceFile struct {
	ID           int64   `json:"id"`
	WorkspaceID  string  `json:"workspace_id"`
	Name         string  `json:"name"`
	RelativePath string  `json:"relative_path"`
	Mime         *string `json:"mime,omitempty"`
	Size         int64   `json:"size"`
	Hash         *string `json:"hash,omitempty"`
	AddedAt      string  `json:"added_at"`
	Source       string  `json:"source"` // user | agent
	Kind         string  `json:"kind"`   // doc | asset
	Ingested     bool    `json:"ingested"`
	// Mtime: the file's last modification (RFC3339; set at index time,
	// refreshed on drift) — the doc-curation grace window's clock. NULL
	// on rows indexed before v18 (treated as AddedAt where a time is
	// needed).
	Mtime *string `json:"mtime,omitempty"`
	// LastCuratedAt: the doc-curation pass's per-file stamp (written only
	// by the pass on a DONE settle; only agent docs ever get one).
	LastCuratedAt *string `json:"last_curated_at,omitempty"`
}

const wfCols = `id, workspace_id, name, relative_path, mime, size, hash, added_at, source, kind, ingested, mtime, last_curated_at`

func scanWF(rs interface{ Scan(...any) error }, f *WorkspaceFile) error {
	var ok int
	if err := rs.Scan(&f.ID, &f.WorkspaceID, &f.Name, &f.RelativePath, &f.Mime, &f.Size, &f.Hash, &f.AddedAt, &f.Source, &f.Kind, &ok, &f.Mtime, &f.LastCuratedAt); err != nil {
		return err
	}
	f.Ingested = ok == 1
	return nil
}

func (s *UserStore) AddWorkspaceFile(wsid, name, relPath, mime string, size int64, hash, source, kind, mtime string) (*WorkspaceFile, error) {
	if source == "" {
		source = "user"
	}
	if kind == "" {
		kind = "doc"
	}
	now := nowUTC()
	var mimeCol, hashCol, mtimeCol any
	if mime != "" {
		mimeCol = mime
	}
	if hash != "" {
		hashCol = hash
	}
	if mtime == "" {
		mtime = now
	}
	mtimeCol = mtime
	res, err := s.db.Exec(`INSERT INTO workspace_files (workspace_id, name, relative_path, mime, size, hash, added_at, source, kind, mtime) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		wsid, name, relPath, mimeCol, size, hashCol, now, source, kind, mtimeCol)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &WorkspaceFile{ID: id, WorkspaceID: wsid, Name: name, RelativePath: relPath, Size: size, AddedAt: now, Source: source, Kind: kind, Mtime: &mtime}, nil
}

// UpsertWorkspaceFile records an AGENT-side file write (the file tools):
// it refreshes the size + hash + mtime (and name) of the existing metadata
// row at relative_path, or inserts one — so search/ingest sees the change
// without a duplicate row. source/kind are recorded ONCE (at insert) and
// frozen for the file's lifetime — an update never rewrites provenance (a
// user-created file the agent later edits stays a user file; the
// doc-curation scope keys on it). mtime is the write time (the grace
// window's clock).
func (s *UserStore) UpsertWorkspaceFile(wsid, name, relPath string, size int64, hash, source, kind, mtime string) error {
	if source == "" {
		source = "agent"
	}
	if kind == "" {
		kind = "doc"
	}
	if mtime == "" {
		mtime = nowUTC()
	}
	var id int64
	err := s.db.QueryRow(`SELECT id FROM workspace_files WHERE workspace_id = ? AND relative_path = ?`, wsid, relPath).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = s.AddWorkspaceFile(wsid, name, relPath, "", size, hash, source, kind, mtime)
		return err
	} else if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE workspace_files SET name = ?, size = ?, hash = ?, mtime = ? WHERE id = ?`, name, size, hash, mtime, id)
	return err
}

// TouchWorkspaceFileHash refreshes ONLY the hash + size + mtime of the
// metadata row at relPath (the ingestion sweep's drift path: the content
// changed, the name is unchanged). The file is gone when the row is not
// found (the caller deletes it).
func (s *UserStore) TouchWorkspaceFileHash(wsid, relPath string, size int64, hash, mtime string) error {
	res, err := s.db.Exec(`UPDATE workspace_files SET size = ?, hash = ?, mtime = ? WHERE workspace_id = ? AND relative_path = ?`,
		size, hash, mtime, wsid, relPath)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *UserStore) ListWorkspaceFiles(wsid string) ([]WorkspaceFile, error) {
	rows, err := s.db.Query(`SELECT `+wfCols+` FROM workspace_files WHERE workspace_id = ? ORDER BY relative_path`, wsid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkspaceFile
	for rows.Next() {
		var f WorkspaceFile
		if err := scanWF(rows, &f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SearchWorkspaceFiles matches a query against a workspace's file names +
// relative paths (case-insensitive substring — file CONTENTS are not indexed
// yet, only the metadata). The search page's per-workspace scope.
func (s *UserStore) SearchWorkspaceFiles(wsid, query string, limit int) ([]WorkspaceFile, error) {
	if limit <= 0 {
		limit = 20
	}
	like := "%" + strings.ToLower(strings.TrimSpace(query)) + "%"
	rows, err := s.db.Query(`SELECT `+wfCols+` FROM workspace_files WHERE workspace_id = ? AND (lower(name) LIKE ? OR lower(relative_path) LIKE ?) ORDER BY added_at DESC LIMIT ?`,
		wsid, like, like, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkspaceFile
	for rows.Next() {
		var f WorkspaceFile
		if err := scanWF(rows, &f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// CountWorkspaceFiles is SearchWorkspaceFiles' total: the workspace files
// whose name or relative path matches the query (the same predicate, minus
// the LIMIT) — the search page's file section "of X".
func (s *UserStore) CountWorkspaceFiles(wsid, query string) (int, error) {
	like := "%" + strings.ToLower(strings.TrimSpace(query)) + "%"
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM workspace_files WHERE workspace_id = ? AND (lower(name) LIKE ? OR lower(relative_path) LIKE ?)`,
		wsid, like, like).Scan(&n)
	return n, err
}

func (s *UserStore) SetWorkspaceFileIngested(id int64, ingested bool) error {
	_, err := s.db.Exec(`UPDATE workspace_files SET ingested = ? WHERE id = ?`, boolInt(ingested), id)
	return err
}

// MarkDocCurated stamps the doc-curation pass's per-file record (written
// only by the pass on a DONE settle — the 4-week no-recurate window).
// Only agent-created docs are ever marked; a missing row is a no-op
// (the file may have gone between the fire and the settle).
func (s *UserStore) MarkDocCurated(wsid, relPath, at string) error {
	_, err := s.db.Exec(`UPDATE workspace_files SET last_curated_at = ? WHERE workspace_id = ? AND relative_path = ? AND source = 'agent'`, at, wsid, relPath)
	return err
}

// AgentDocsDueForCuration is the doc-curation pass's working set: the AGENT-created docs (source
// = 'agent' — provenance is frozen for the file's lifetime, user docs
// never appear here) that are BOTH
//
// - older than the grace window: mtime before graceCutoff (a doc being
// actively worked on gets a fresh window — the pass never touches a
// file modified within the last 2 weeks); AND
// - stale under the re-curation window: never curated, or
// last_curated_at before recurateCutoff (a curated doc waits 4 weeks).
//
// Newest first, capped — the cap bounds the pass even on the first run
// over an accumulated corpus (the rest rolls forward pass by pass: each
// settle stamps the pass's files, so the working set shrinks). mtime-less
// rows (pre-v18) order on added_at. The cutoffs are RFC3339 strings (the
// columns' type — an integer cutoff would compare wrong against the
// text stamps: SQLite affinity converts it to a string and "2026-..."
// never sorts before "176...").
func (s *UserStore) AgentDocsDueForCuration(graceCutoff, recurateCutoff string, cap int) ([]WorkspaceFile, error) {
	if cap <= 0 {
		cap = 20
	}
	rows, err := s.db.Query(`SELECT `+wfCols+` FROM workspace_files
		WHERE source = 'agent'
		  AND COALESCE(mtime, added_at) < ?
		  AND (last_curated_at IS NULL OR last_curated_at < ?)
		ORDER BY COALESCE(mtime, added_at) DESC
		LIMIT ?`, graceCutoff, recurateCutoff, cap)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkspaceFile
	for rows.Next() {
		var f WorkspaceFile
		if err := scanWF(rows, &f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// MaxDocMtime is the newest mtime across the user's AGENT-created docs
// (unix seconds; the doc-curation hook's change trigger, the same
// watermark shape as MaxSkillUpdatedAt). 0 = no agent doc. Pre-v18 rows
// (mtime NULL) fall back on added_at.
func (s *UserStore) MaxDocMtime() (int64, error) {
	var max int64
	rows, err := s.db.Query(`SELECT COALESCE(mtime, added_at) FROM workspace_files WHERE source = 'agent'`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return 0, err
		}
		parsed, err := time.Parse(time.RFC3339Nano, t)
		if err != nil {
			continue // a corrupt stamp is skipped, not an error
		}
		if u := parsed.Unix(); u > max {
			max = u
		}
	}
	return max, rows.Err()
}

// IngestedDocCount is the number of workspace files flagged ingested
// (the relevance nudge's data-presence gate: a store with no memories,
// no ingested docs, and few indexed messages is not worth a per-turn
// embed + search).
func (s *UserStore) IngestedDocCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM workspace_files WHERE ingested = 1`).Scan(&n)
	return n, err
}

// IndexedMessageCount is the number of INDEXED conversation rows (user +
// assistant — the roles the vector index stores; the nudge gate's third
// leg).
func (s *UserStore) IndexedMessageCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE role IN ('user', 'assistant')`).Scan(&n)
	return n, err
}

// DeleteWorkspaceFile removes a file's metadata (used on retraction into.dni).
func (s *UserStore) DeleteWorkspaceFile(id int64) error {
	_, err := s.db.Exec(`DELETE FROM workspace_files WHERE id = ?`, id)
	return err
}

// DeleteWorkspaceFilesAt removes the metadata rows for the file at
// relPath, or — when relPath names a directory — everything beneath it.
// Called when the server deletes the file(s) from disk.
func (s *UserStore) DeleteWorkspaceFilesAt(wsid, relPath string) error {
	files, err := s.ListWorkspaceFiles(wsid)
	if err != nil {
		return err
	}
	for _, f := range files {
		if f.RelativePath == relPath || strings.HasPrefix(f.RelativePath, relPath+"/") {
			if _, err := s.db.Exec(`DELETE FROM workspace_files WHERE id = ?`, f.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---- P1 profile (durable, small, injected) ----

type ProfileKV struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	Source    string `json:"source"`
	UpdatedAt string `json:"updated_at"`
	// Facets: disclosure facet list (<=3, persona core Stage 1).
	// Unfaceted KVs are hidden under every non-core persona.
	Facets []string `json:"facets,omitempty"`
}

func (s *UserStore) SetProfile(key, value, source string) error {
	if source == "" {
		source = "learned"
	}
	_, err := s.db.Exec(`
		INSERT INTO profile (key, value, source, updated_at) VALUES (?,?,?,?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, source = excluded.source, updated_at = excluded.updated_at`,
		key, value, source, nowUTC())
	return err
}

// SetProfileFacets replaces a profile KV's facet list (<=3,
// validated). Curation maintains it (Section 8); a value upsert via
// SetProfile preserves the existing facets.
func (s *UserStore) SetProfileFacets(key string, facets []string) error {
	facets, err := ValidateFacetList(facets)
	if err != nil {
		return err
	}
	res, err := s.db.Exec(`UPDATE profile SET facets = ? WHERE key = ?`, MarshalFacetList(facets), key)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetProfileEntries returns every profile KV with its facets, in
// key order (the persona-filtered bake's input).
func (s *UserStore) GetProfileEntries() ([]ProfileKV, error) {
	rows, err := s.db.Query(`SELECT key, value, source, updated_at, facets FROM profile ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProfileKV
	for rows.Next() {
		var kv ProfileKV
		var facetsRaw string
		if err := rows.Scan(&kv.Key, &kv.Value, &kv.Source, &kv.UpdatedAt, &facetsRaw); err != nil {
			return nil, err
		}
		kv.Facets = ParseFacetList(facetsRaw)
		out = append(out, kv)
	}
	return out, rows.Err()
}

func (s *UserStore) GetProfile() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT key, value FROM profile`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// ProfileText assembles the profile into "key: value" lines (for
// injection into the system prompt) — the core view: every entry.
func (s *UserStore) ProfileText() (string, error) {
	return s.ProfileTextForSnapshot(nil)
}

// ProfileTextForSnapshot assembles the profile filtered by a persona
// snapshot (strict inclusion): a KV reaches the frozen prompt only
// when its facet set is non-empty and a subset of the allowed
// facets. Nil/core sees everything, including unfaceted KVs. This is
// the persona-filtered bake used at conversation creation and at
// compaction re-bake (buildRequestCore renders only the frozen
// prompt, so the bake is the gate).
func (s *UserStore) ProfileTextForSnapshot(snap *PersonaSnapshot) (string, error) {
	entries, err := s.GetProfileEntries()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, kv := range entries {
		if kv.Value == "" {
			continue
		}
		if !FacetsVisible(kv.Facets, snap) {
			continue
		}
		b.WriteString(kv.Key)
		b.WriteString(": ")
		b.WriteString(kv.Value)
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n"), nil
}
