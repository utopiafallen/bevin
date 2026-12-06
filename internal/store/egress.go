package store

import (
	"strings"
	"time"
)

// EGRESS EVENTS (the audit trail's capture seam — design log AUDIT,
// step 2): one row per observed-or-declared outbound action. Two kinds,
// and the difference is load-bearing for the UI:
//
//   - "observed" — the harness SAW the request go out (a CDP network
//     event, a provider call, a mail send, a vault entry resolved).
//   - "declared" — the harness PARSED the intent from command text
//     (exec/pty cannot observe the environment's socket layer in v1):
//     hosts that the command text names. The audit page labels these
//     declared, so the trail never overstates what it actually saw.
//
// Rows are append-only and never deleted (the trail is evidence — an
// edited trail is a false trail).

// Egress kinds (the CHECK constraint admits exactly these two).
const (
	KindObserved = "observed"
	KindDeclared = "declared"
)

// EgressEvent is one row of the egress audit trail.
type EgressEvent struct {
	ID int64 `json:"id"`
	// ConvID is the conversation the action belongs to ("" when the
	// action carries no conversation — e.g. a browser tab no
	// conversation currently works on).
	ConvID    string    `json:"conv_id"`
	Lane      string    `json:"lane"` // browser | web | mail | vault | exec | pty
	Kind      string    `json:"kind"` // observed | declared
	Host      string    `json:"host"` // the destination (host, provider, or first word of the target)
	Detail    string    `json:"detail"`
	CreatedAt time.Time `json:"created_at"`
}

// AppendEgressEvent appends one egress row (the audit trail is
// append-only). A zero CreatedAt is stamped with now (the lane hooks
// leave it to the store).
func (s *UserStore) AppendEgressEvent(ev EgressEvent) error {
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.Exec(`INSERT INTO egress_events (conv_id, lane, kind, host, detail, created_at) VALUES (?,?,?,?,?,?)`,
		ev.ConvID, ev.Lane, ev.Kind, ev.Host, ev.Detail, ev.CreatedAt.Format(time.RFC3339Nano))
	return err
}

// ListEgressEvents returns the trail rows created at or after since
// (zero = all), newest first, bounded by limit (0 → 500, capped at 2000).
func (s *UserStore) ListEgressEvents(since time.Time, limit int) ([]EgressEvent, error) {
	return s.ListEgressEventsFiltered(EgressFilter{Since: since, Limit: limit})
}

// EgressFilter is the audit page's trail query (the design log's AUDIT
// step 4): every axis optional (empty/zero = no filter on it).
type EgressFilter struct {
	Lane   string // browser | web | mail | vault | exec | pty
	Kind   string // observed | declared
	ConvID string
	Since  time.Time
	Limit  int
}

// ListEgressEventsFiltered returns the trail rows matching the filter,
// newest first, bounded by limit (0 → 500, capped at 2000).
func (s *UserStore) ListEgressEventsFiltered(f EgressFilter) ([]EgressEvent, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 500
	}
	if limit > 2000 {
		limit = 2000
	}
	q := `SELECT id, conv_id, lane, kind, host, detail, created_at FROM egress_events`
	var conds []string
	var args []any
	if f.Lane != "" {
		conds = append(conds, "lane = ?")
		args = append(args, f.Lane)
	}
	if f.Kind != "" {
		conds = append(conds, "kind = ?")
		args = append(args, f.Kind)
	}
	if f.ConvID != "" {
		conds = append(conds, "conv_id = ?")
		args = append(args, f.ConvID)
	}
	if !f.Since.IsZero() {
		conds = append(conds, "created_at >= ?")
		args = append(args, f.Since.Format(time.RFC3339Nano))
	}
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]EgressEvent, 0, limit)
	for rows.Next() {
		var ev EgressEvent
		var ts string
		if err := rows.Scan(&ev.ID, &ev.ConvID, &ev.Lane, &ev.Kind, &ev.Host, &ev.Detail, &ts); err != nil {
			return nil, err
		}
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			ev.CreatedAt = t
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}
