package store

import (
	"database/sql"
	"errors"
)

// StateVersion returns the conversation's monotonic state version. Migration
// v33 bumps it via triggers on EVERY messages/queued_user_messages row
// mutation (insert, update, delete), inside the mutation's own transaction —
// so a client can discard stale snapshots and apply newer ones as whole
// replacements, deletions included.
func (s *UserStore) StateVersion(convID string) (int, error) {
	var v int
	err := s.db.QueryRow(`SELECT COALESCE((SELECT version FROM conversation_state WHERE conversation_id = ?), 0) FROM conversations WHERE id = ?`, convID, convID).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	return v, nil
}
