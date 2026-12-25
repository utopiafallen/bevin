package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Agent messaging v2 — the unified transport (one table, one lifecycle,
// one addressing convention, one delivery channel: the check-in channel
// plus a wake runner). A message one conversation sends to another of the
// same user: agent-to-agent coordination, task result post-backs, and
// human-chat notes all ride these rows.
//
// STATE LIFECYCLE: pending -> delivered (a delivery row landed in the
// target's history — delivery_ref names it) | pending -> bounced (a dead
// target or an expired message — bounce_reason names why; bounce rows keep
// text/kind as the audit trail and never deliver). Expiry and bounces are
// DISCOVERED at contact points (send, turn start, wake, settle,
// archive/delete) — never scheduled (no timer daemons).
type AgentMessage struct {
	ID               int64  `json:"id"`
	FromConversation string `json:"from_conversation"`
	ToConversation   string `json:"to_conversation"`
	Text             string `json:"text"`
	// Kind: note (default — context, no reply expected) | question (a
	// reply is expected; the sender's check-in shows "awaiting reply"
	// until one exists) | result (a final deliverable — the task
	// post-back kind) | heartbeat (ephemeral status — short TTL, never
	// wakes either recipient type).
	Kind string `json:"kind"`
	// Attach: one workspace file path (the file bus as cargo — bulk data
	// never inlines the envelope). "" = none. The recipient reads it
	// with its own file tools.
	Attach string `json:"attach,omitempty"`
	// ReplyToMessageID: REPLY-TO ADDRESSING — the agent_messages.id of
	// the message this one answers (the reply TARGET). NULL = not a
	// reply. ("thread" is reserved for the conversation-fork feature —
	// this pointer is never a thread.)
	ReplyToMessageID *int64 `json:"reply_to_message_id,omitempty"`
	// State: pending | delivered | bounced (see the type comment).
	State string `json:"state"`
	// BounceReason: target_deleted | target_closed | expired (set on
	// bounced rows only — the audit).
	BounceReason string `json:"bounce_reason,omitempty"`
	// ExpiresAt: the kind TTL deadline (fixed-width RFC3339 seconds —
	// comparable lexicographically; the v13 caveat about RFC3339Nano's
	// variable fractional width).
	ExpiresAt string `json:"expires_at,omitempty"`
	// DeliveryRef: the consuming turn/row id (set on delivery — the
	// receipt's substance: the messages.id of the delivery row).
	DeliveryRef string `json:"delivery_ref,omitempty"`
	CreatedAt   string `json:"created_at"`
	// DeliveredAt: the legacy column (v1 delivery stamp). New deliveries
	// write state + delivery_ref; DeliveredAt is written too, for the
	// pre-v25 rows' continuity.
	DeliveredAt string `json:"delivered_at,omitempty"`
}

const agentMessageCols = `id, from_conversation, to_conversation, text, kind, attach, reply_to_message_id, state, bounce_reason, expires_at, delivery_ref, created_at, delivered_at`

func scanAgentMessage(rs interface{ Scan(...any) error }, m *AgentMessage) error {
	var (
		replyTo   sql.NullInt64
		bounce    sql.NullString
		expiresAt sql.NullString
		delivery  sql.NullString
		delivered sql.NullString
	)
	if err := rs.Scan(&m.ID, &m.FromConversation, &m.ToConversation, &m.Text, &m.Kind, &m.Attach, &replyTo, &m.State, &bounce, &expiresAt, &delivery, &m.CreatedAt, &delivered); err != nil {
		return err
	}
	if replyTo.Valid {
		m.ReplyToMessageID = &replyTo.Int64
	}
	m.BounceReason = bounce.String
	m.ExpiresAt = expiresAt.String
	m.DeliveryRef = delivery.String
	m.DeliveredAt = delivered.String
	return nil
}

// The message kinds and their TTLs (expiry is discovered at contact — see
// SweepExpiredAgentMessages — never scheduled).
const (
	AgentMsgNote      = "note"      // context; no reply expected (default)
	AgentMsgQuestion  = "question"  // a reply is expected
	AgentMsgResult    = "result"    // a final deliverable (the task post-back kind)
	AgentMsgHeartbeat = "heartbeat" // ephemeral status; never wakes
)

var agentMessageKinds = map[string]bool{
	AgentMsgNote:      true,
	AgentMsgQuestion:  true,
	AgentMsgResult:    true,
	AgentMsgHeartbeat: true,
}

// AgentMsgTTL is the kind's TTL (24h note/question/result, 1h heartbeat —
// waking a model turn for a status ping is pure cost).
func AgentMsgTTL(kind string) time.Duration {
	if kind == AgentMsgHeartbeat {
		return time.Hour
	}
	return 24 * time.Hour
}

// The message states + the bounce reasons (the audit).
const (
	AgentMsgPending   = "pending"   // undelivered (the queue)
	AgentMsgDelivered = "delivered" // a delivery row is in the target's history
	AgentMsgBounced   = "bounced"   // dead target or expired — never delivers

	AgentMsgBounceDeleted = "target_deleted" // the target conversation was deleted
	AgentMsgBounceClosed  = "target_closed"  // the target conversation was archived/closed
	AgentMsgBounceExpired = "expired"        // the kind TTL passed undelivered
)

// clockNow is the fixed-width RFC3339 SECONDS clock the agent_messages
// expiry and the wake spacing compare (the v13 caveat: RFC3339Nano's
// variable fractional width does not compare lexicographically). A var as
// a test seam.
var clockNow = func() string { return time.Now().UTC().Format(time.RFC3339) }

// SendAgentMessage queues a message from one conversation to another
// (both in this user's store; the caller validates target existence,
// kind, attach, reply_to). expires_at = now + the kind TTL.
func (s *UserStore) SendAgentMessage(from, to, text, kind, attach string, replyTo *int64) (*AgentMessage, error) {
	if kind == "" {
		kind = AgentMsgNote
	}
	if !agentMessageKinds[kind] {
		return nil, fmt.Errorf("invalid agent message kind %q (note|question|result|heartbeat)", kind)
	}
	now := clockNow()
	expires := addTTL(now, AgentMsgTTL(kind))
	res, err := s.db.Exec(`INSERT INTO agent_messages (from_conversation, to_conversation, text, kind, attach, reply_to_message_id, state, expires_at, created_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		from, to, text, kind, attach, replyTo, AgentMsgPending, expires, now)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return &AgentMessage{ID: id, FromConversation: from, ToConversation: to, Text: text, Kind: kind, Attach: attach, ReplyToMessageID: replyTo, State: AgentMsgPending, ExpiresAt: expires, CreatedAt: now}, nil
}

// addTTL advances a fixed-width RFC3339 timestamp by d (seconds precision —
// the clock format agent_messages compares in).
func addTTL(rfc3339Seconds string, d time.Duration) string {
	t, err := time.Parse(time.RFC3339, rfc3339Seconds)
	if err != nil {
		return t0Add(d)
	}
	return t.Add(d).UTC().Format(time.RFC3339)
}

// t0Add is the unparseable-timestamp fallback for addTTL (tests that leave
// CreatedAt empty): the deadline is now + d.
func t0Add(d time.Duration) string { return time.Now().UTC().Add(d).Format(time.RFC3339) }

// GetAgentMessage fetches one queue row (reply_to validation, test
// assertions).
func (s *UserStore) GetAgentMessage(id int64) (*AgentMessage, error) {
	m := &AgentMessage{}
	err := scanAgentMessage(s.db.QueryRow(`SELECT `+agentMessageCols+` FROM agent_messages WHERE id = ?`, id), m)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

// PendingAgentMessages returns the messages queued TO the conversation
// (state=pending), oldest first.
func (s *UserStore) PendingAgentMessages(toConvID string) ([]AgentMessage, error) {
	rows, err := s.db.Query(`SELECT `+agentMessageCols+` FROM agent_messages WHERE to_conversation = ? AND state = ? ORDER BY id`, toConvID, AgentMsgPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentMessage
	for rows.Next() {
		var m AgentMessage
		if err := scanAgentMessage(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CountPendingAgentMessages counts the messages still queued from one
// conversation to another (the per-pair cap: a sender that keeps replying
// without its messages being processed is refused, not queued forever).
func (s *UserStore) CountPendingAgentMessages(from, to string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM agent_messages WHERE from_conversation = ? AND to_conversation = ? AND state = ?`, from, to, AgentMsgPending).Scan(&n)
	return n, err
}

// CountPendingAgentMessagesTo counts the conversation's undelivered
// INBOUND queue (the conversation list row's "N pending" pill — spec
// §10). Run the expiry sweep first when the count feeds a display
// (an expired pending is not pending the user is waiting on).
func (s *UserStore) CountPendingAgentMessagesTo(toConvID string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM agent_messages WHERE to_conversation = ? AND state = ?`, toConvID, AgentMsgPending).Scan(&n)
	return n, err
}

// PendingAgentMessageCounts is CountPendingAgentMessagesTo for every
// conversation in one pass (the chat list's per-row pill — a GROUP BY
// beats N+1 per-row queries). Conversations with no pending inbound
// are absent.
func (s *UserStore) PendingAgentMessageCounts() (map[string]int, error) {
	rows, err := s.db.Query(`SELECT to_conversation, COUNT(*) FROM agent_messages WHERE state = ? GROUP BY to_conversation`, AgentMsgPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var to string
		var n int
		if err := rows.Scan(&to, &n); err != nil {
			return nil, err
		}
		out[to] = n
	}
	return out, rows.Err()
}

// MarkAgentMessageDelivered stamps one queue row delivered, naming the
// consuming delivery row (the receipt's substance). The caller runs it
// AFTER the delivery row is persisted in the target's history — marking
// before the append would lose the message if the append failed.
func (s *UserStore) MarkAgentMessageDelivered(id int64, deliveryRef string) error {
	res, err := s.db.Exec(`UPDATE agent_messages SET state = ?, delivered_at = ?, delivery_ref = ? WHERE id = ? AND state = ?`,
		AgentMsgDelivered, clockNow(), deliveryRef, id, AgentMsgPending)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("agent message %d is not pending (state already advanced)", id)
	}
	return nil
}

// BouncePendingAgentMessagesTo bounces every pending message TO the
// conversation (the target went away — deleted or archived/closed). The
// rows keep text/kind as the audit trail; they never deliver.
func (s *UserStore) BouncePendingAgentMessagesTo(toConvID, reason string) (int, error) {
	res, err := s.db.Exec(`UPDATE agent_messages SET state = ?, bounce_reason = ? WHERE to_conversation = ? AND state = ?`,
		AgentMsgBounced, reason, toConvID, AgentMsgPending)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// SweepExpiredAgentMessages bounces every pending message whose TTL passed
// (lazy expiry — the discovery points call this: send time, turn start,
// wake scheduling). Returns the bounced count (0 = nothing expired).
func (s *UserStore) SweepExpiredAgentMessages() (int, error) {
	res, err := s.db.Exec(`UPDATE agent_messages SET state = ?, bounce_reason = ? WHERE state = ? AND expires_at < ?`,
		AgentMsgBounced, AgentMsgBounceExpired, AgentMsgPending, clockNow())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// SentAgentMessages returns the sender's outbound queue rows since the
// given timestamp (fixed-width RFC3339 seconds; "" = since the
// beginning — the "awaiting reply" pill's all-time read), oldest first.
// The sender-side receipt section (§8) reads this.
func (s *UserStore) SentAgentMessages(from, since string) ([]AgentMessage, error) {
	q := `SELECT ` + agentMessageCols + ` FROM agent_messages WHERE from_conversation = ?`
	args := []any{from}
	if since != "" {
		q += ` AND created_at > ?`
		args = append(args, since)
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentMessage
	for rows.Next() {
		var m AgentMessage
		if err := scanAgentMessage(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ReceivedAgentMessages returns the messages FROM sender TO recipient
// since the given timestamp ("" = since the beginning), oldest first —
// the reply-state computation's read (§3: a question is resolved when a
// message from the recipient back to the sender carries its id).
func (s *UserStore) ReceivedAgentMessages(from, to, since string) ([]AgentMessage, error) {
	q := `SELECT ` + agentMessageCols + ` FROM agent_messages WHERE from_conversation = ? AND to_conversation = ?`
	args := []any{from, to}
	if since != "" {
		q += ` AND created_at > ?`
		args = append(args, since)
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentMessage
	for rows.Next() {
		var m AgentMessage
		if err := scanAgentMessage(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AllAgentMessages returns every agent message in the user's store,
// oldest first — the batch read behind the conversation list's
// awaiting-reply counts (one pass, grouped in memory, instead of a
// SentAgentMessages + ReceivedAgentMessages pair per conversation).
func (s *UserStore) AllAgentMessages() ([]AgentMessage, error) {
	rows, err := s.db.Query(`SELECT ` + agentMessageCols + ` FROM agent_messages ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentMessage
	for rows.Next() {
		var m AgentMessage
		if err := scanAgentMessage(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// HasReply reports whether a message with reply_to_message_id = questionID
// exists from recipient back to sender (REPLY-TO ADDRESSING's resolved
// check — any state: a sent reply resolves the question, delivered or
// still queued).
func (s *UserStore) HasReply(sender, recipient string, questionID int64) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM agent_messages WHERE from_conversation = ? AND to_conversation = ? AND reply_to_message_id = ?`,
		recipient, sender, questionID).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}
