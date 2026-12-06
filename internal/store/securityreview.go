package store

import (
	"database/sql"
	"time"
)

// The security review's report seam (the design log's AUDIT step 5): the
// report is the review conversation's final reply, persisted under
// role=security_review — a first-class row the model's context never
// sees (the reviewer never reads its own prior reports: a steered
// review audits with the suspect's eyes) and the chat's display filter
// hides (the audit page's zone 2 reads it through here).

// LastSecurityReviewTS returns the newest report row's created_at
// (the zero time when the user has no review yet — the hook's daily
// gate treats "no review" as "due").
func (s *UserStore) LastSecurityReviewTS() (time.Time, error) {
	var ts string
	err := s.db.QueryRow(`SELECT created_at FROM messages WHERE role = 'security_review' ORDER BY id DESC LIMIT 1`).Scan(&ts)
	if err == sql.ErrNoRows {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Parse(time.RFC3339, ts)
	}
	return t, nil
}

// LatestSecurityReviewReport returns the newest report row (nil, nil
// when the user has no review yet) — the audit page's zone 2 data.
func (s *UserStore) LatestSecurityReviewReport() (*Message, error) {
	rows, err := s.db.Query(`SELECT ` + msgCols + ` FROM messages WHERE role = 'security_review' ORDER BY id DESC LIMIT 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m Message
		if err := scanMsg(rows, &m); err != nil {
			return nil, err
		}
		return &m, nil
	}
	return nil, rows.Err()
}
