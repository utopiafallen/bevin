package store

import (
	"database/sql"
	"errors"
)

// Memory is a P5 row (a single learned fact; embedded + FTS5-indexed).
type Memory struct {
	ID int64 `json:"id"`
	// Facet is the legacy single-facet label, kept as the first
	// element of Facets (the FTS index still keys on it). New writes
	// go through Facets; Facet mirrors Facets[0] ("" when unfaceted).
	Facet string `json:"facet"`
	// Facets is the disclosure facet list (persona core Stage 1):
	// <=3, JSON array in the store. Visibility is strict inclusion
	// against the active persona snapshot.
	Facets       []string  `json:"facets,omitempty"`
	Statement    string    `json:"statement"`
	Subject      *string   `json:"subject,omitempty"`
	Confidence   float64   `json:"confidence"`
	Status       string    `json:"status"`
	SupersededBy *int64    `json:"superseded_by,omitempty"`
	Provenance   string    `json:"provenance"`
	CreatedAt    string    `json:"created_at"`
	UpdatedAt    string    `json:"updated_at"`
	Embedding    []float32 `json:"-"`
}

const memCols = `id, facet, facets, statement, subject, confidence, status, superseded_by, provenance, created_at, updated_at, embedding`

func scanMem(rs interface{ Scan(...any) error }, m *Memory) error {
	var emb []byte
	var facetsRaw string
	if err := rs.Scan(&m.ID, &m.Facet, &facetsRaw, &m.Statement, &m.Subject, &m.Confidence, &m.Status, &m.SupersededBy, &m.Provenance, &m.CreatedAt, &m.UpdatedAt, &emb); err != nil {
		return err
	}
	m.Facets = ParseFacetList(facetsRaw)
	// Heal the two representations against each other: a legacy row
	// whose facets list was never wrapped, or a facets write whose
	// legacy mirror lagged.
	if len(m.Facets) == 0 && m.Facet != "" {
		m.Facets = []string{m.Facet}
	}
	if m.Facet == "" && len(m.Facets) > 0 {
		m.Facet = m.Facets[0]
	}
	if len(emb) > 0 {
		m.Embedding = blobEmbed(emb)
	}
	return nil
}

// CreateMemory stores a fact under a single facet. subject/provenance
// may be empty; emb may be nil. The single facet wraps as a
// 1-element facets list (persona core Stage 1 migration semantics).
func (s *UserStore) CreateMemory(facet, statement string, subject *string, confidence float64, provenance string, emb []float32) (*Memory, error) {
	var facets []string
	if facet != "" {
		facets = []string{facet}
	}
	return s.CreateMemoryWithFacets(facets, statement, subject, confidence, provenance, emb)
}

// CreateMemoryWithFacets stores a fact under a facet list (<=3,
// validated). The legacy facet column mirrors the first facet for
// the FTS index.
func (s *UserStore) CreateMemoryWithFacets(facets []string, statement string, subject *string, confidence float64, provenance string, emb []float32) (*Memory, error) {
	facets, err := ValidateFacetList(facets)
	if err != nil {
		return nil, err
	}
	if confidence <= 0 {
		confidence = 1.0
	}
	legacy := ""
	if len(facets) > 0 {
		legacy = facets[0]
	}
	now := nowUTC()
	var embCol any
	if emb != nil {
		embCol = embedBlob(emb)
	}
	res, err := s.db.Exec(
		`INSERT INTO memories (facet, facets, statement, subject, confidence, status, provenance, created_at, updated_at, embedding)
		 VALUES (?,?,?, ?,?, 'active', ?,?,?,?)`,
		legacy, MarshalFacetList(facets), statement, subject, confidence, provenance, now, now, embCol)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &Memory{ID: id, Facet: legacy, Facets: facets, Statement: statement, Subject: subject, Confidence: confidence, Status: "active", Provenance: provenance, CreatedAt: now, UpdatedAt: now, Embedding: emb}, nil
}

// SetMemoryFacets replaces a memory's facet list (<=3, validated),
// mirroring the first facet into the legacy column. The curation
// task is the single writer of facet assignments (Section 8).
func (s *UserStore) SetMemoryFacets(id int64, facets []string) error {
	facets, err := ValidateFacetList(facets)
	if err != nil {
		return err
	}
	legacy := ""
	if len(facets) > 0 {
		legacy = facets[0]
	}
	res, err := s.db.Exec(`UPDATE memories SET facet = ?, facets = ?, updated_at = ? WHERE id = ?`, legacy, MarshalFacetList(facets), nowUTC(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *UserStore) GetMemory(id int64) (*Memory, error) {
	m := &Memory{}
	err := scanMem(s.db.QueryRow(`SELECT `+memCols+` FROM memories WHERE id = ?`, id), m)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

// ListActiveMemories returns every active memory, with embeddings (for
// in-memory cosine ranking). The per-user set is kept small by consolidation.
func (s *UserStore) ListActiveMemories() ([]Memory, error) {
	rows, err := s.db.Query(`SELECT ` + memCols + ` FROM memories WHERE status = 'active'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Memory
	for rows.Next() {
		var m Memory
		if err := scanMem(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SearchMemories returns active memories matching an FTS5 query, ranked by
// bm25 (lexical recall). query must be valid FTS5 syntax.
func (s *UserStore) SearchMemories(query string, limit int) ([]Memory, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`
		SELECT `+memCols+`
		FROM memories
		WHERE status = 'active'
		  AND EXISTS (SELECT 1 FROM memories_fts WHERE memories_fts.rowid = memories.id AND memories_fts MATCH ?)
		ORDER BY id
		LIMIT ?`, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Memory
	for rows.Next() {
		var m Memory
		if err := scanMem(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SearchMemoriesInConversation is SearchMemories restricted to memories whose
// provenance (memory_provenance → messages) touches the given conversation —
// the search tool / UI's conversation scope. A memory without provenance (or
// provenance only in other conversations) does not match.
func (s *UserStore) SearchMemoriesInConversation(query, conversationID string, limit int) ([]Memory, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`
		SELECT `+memCols+`
		FROM memories
		WHERE status = 'active'
		  AND EXISTS (SELECT 1 FROM memories_fts WHERE memories_fts.rowid = memories.id AND memories_fts MATCH ?)
		  AND EXISTS (
		    SELECT 1
		    FROM memory_provenance mp
		    JOIN messages m ON m.id = mp.message_id
		    WHERE mp.memory_id = memories.id
		      AND m.conversation_id = ?)
		ORDER BY id
		LIMIT ?`, query, conversationID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Memory
	for rows.Next() {
		var m Memory
		if err := scanMem(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListActiveMemoriesInConversation returns every ACTIVE memory whose
// provenance (memory_provenance → messages) touches the given conversation,
// with embeddings — the conversation scope's candidate set for the hybrid
// memory ranking (rankMemories): unlike SearchMemoriesInConversation it
// does NOT require an FTS match, so a semantically close memory about this
// conversation is a candidate even without a keyword hit. A memory without
// provenance (or provenance only in other conversations) is not a candidate.
func (s *UserStore) ListActiveMemoriesInConversation(conversationID string) ([]Memory, error) {
	rows, err := s.db.Query(`
		SELECT `+memCols+`
		FROM memories
		WHERE status = 'active'
		  AND EXISTS (
		    SELECT 1
		    FROM memory_provenance mp
		    JOIN messages m ON m.id = mp.message_id
		    WHERE mp.memory_id = memories.id
		      AND m.conversation_id = ?)
		ORDER BY id`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Memory
	for rows.Next() {
		var m Memory
		if err := scanMem(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SupersedeMemory marks a memory superseded by another (supersession, not
// deletion).
func (s *UserStore) SupersedeMemory(id, supersededBy int64) error {
	res, err := s.db.Exec(`UPDATE memories SET status = 'superseded', superseded_by = ?, updated_at = ? WHERE id = ? AND status = 'active'`,
		supersededBy, nowUTC(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetMemoryConfidence updates a memory's confidence.
func (s *UserStore) SetMemoryConfidence(id int64, confidence float64) error {
	_, err := s.db.Exec(`UPDATE memories SET confidence = ?, updated_at = ? WHERE id = ?`, confidence, nowUTC(), id)
	return err
}

// ForgetMemory marks a memory superseded WITHOUT a replacement (a deliberate
// forget): the row is retained, like all supersession — never deleted.
func (s *UserStore) ForgetMemory(id int64) error {
	res, err := s.db.Exec(`UPDATE memories SET status = 'superseded', updated_at = ? WHERE id = ? AND status = 'active'`, nowUTC(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// MaxMemoryID returns the highest memory id (0 when the store is empty):
// the growth counter's anchor for the curation trigger.
func (s *UserStore) MaxMemoryID() (int64, error) {
	var id int64
	err := s.db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM memories`).Scan(&id)
	return id, err
}

// SetMemoryProvenance replaces the set of messages that a memory was derived
// from.
func (s *UserStore) SetMemoryProvenance(memoryID int64, messageIDs []int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM memory_provenance WHERE memory_id = ?`, memoryID); err != nil {
		return err
	}
	for _, mid := range messageIDs {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO memory_provenance (memory_id, message_id) VALUES (?,?)`, memoryID, mid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MemoryProvenance returns the message IDs a memory was derived from.
func (s *UserStore) MemoryProvenance(memoryID int64) ([]int64, error) {
	rows, err := s.db.Query(`SELECT message_id FROM memory_provenance WHERE memory_id = ? ORDER BY message_id`, memoryID)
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
