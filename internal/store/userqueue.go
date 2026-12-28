// P27 queued user message (the user message queue, one FIFO per
// conversation, shared by all of the user's clients).
//
// Every user send enqueues a row FIRST; delivery happens at a turn's
// assistant-message boundaries (a running turn's tool-batch tail,
// final-answer, and stop decision points) and at the next interactive
// turn's start. The queue row is the lifecycle record; the P3 message row
// is the delivery (the P23 agent_messages idiom — the delivered mark
// follows the persisted row).
//
// FIFO by id, no reorder. Any queued row is editable while queued; `held`
// marks an in-progress edit and gates delivery only for the HEAD (editing
// a later row never blocks its head — when the head comes up it is
// delivered as-is).
//
// location/images are JSON (” = none). The image bytes live in the row
// until delivery: the P20 attachment rows are keyed by the MESSAGE row,
// which exists only at delivery (persistTurnAttachments writes them from
// the delivered row's images).
package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
)

// P27 states (the row's lifecycle).
const (
	QueuedUserQueued    = "queued"
	QueuedUserDelivered = "delivered"
	QueuedUserCanceled  = "canceled"
)

// QueuedImage is one attached image of a queued message. The PATH form is
// the current one (the image-path standard): path names the file in the
// user environment (it already lives in a workspace's attachments/ dir —
// the explicit upload landed it before the message could be sent), and the
// agent lifts it into a TurnImage at delivery (the bytes are read on
// demand, at perception time). The BASE64 form (data) is the legacy of
// rows an older build enqueued mid-flight: the agent still decodes it
// (a graceful upgrade, not a bridge — the marker falls back to the name).
// URL is the API layer's computed served path (the queue strip's grid —
// the queued row's path is a user-environment address, which the browser
// cannot resolve); store writes leave it empty, the server's queue
// serialization fills it.
type QueuedImage struct {
	Name     string `json:"name"`
	MimeType string `json:"mime_type"`
	Data     string `json:"data,omitempty"`   // base64 (legacy rows only)
	Path     string `json:"path,omitempty"`   // user-environment spelling (current form)
	Source   string `json:"source,omitempty"` // "" = upload | "device"
	URL      string `json:"url,omitempty"`    // served path (API layer only)
}

// QueuedLocation is the precise shared location (the agent's TurnLocation,
// stored JSON so the store stays agent-free).
type QueuedLocation struct {
	Lat       float64 `json:"lat"`
	Lon       float64 `json:"lon"`
	AccuracyM float64 `json:"accuracy_m"`
}

// QueuedUserMessage is one P27 row (timestamps are the store's RFC3339
// strings, the Message convention).
type QueuedUserMessage struct {
	ID             int64           `json:"id"`
	ConversationID string          `json:"conversation_id"`
	Content        string          `json:"content"`
	Location       *QueuedLocation `json:"location,omitempty"`
	Images         []QueuedImage   `json:"images,omitempty"`
	State          string          `json:"state"`
	Held           bool            `json:"held"`
	CreatedAt      string          `json:"created_at"`
	DeliveredAt    string          `json:"delivered_at,omitempty"`
	// ClientToken: the client's name for this row (the send POST's
	// client_token — the row the client rendered optimistically, born
	// with the same token as data-pid). '' = a row the client never
	// named (old clients). The "user" event's client_token echo + the
	// P3 row's column are the token's journey (the row-identity
	// contract: bind by key, not by DOM position).
	ClientToken string `json:"client_token,omitempty"`
}

// DeliveryToken returns the stable identity shared by a queued row and its
// delivered message. Older/tokenless clients use the queue id as a fallback.
func (m *QueuedUserMessage) DeliveryToken() string {
	if m.ClientToken != "" {
		return m.ClientToken
	}
	return fmt.Sprintf("queue-%d", m.ID)
}

// queuedSelect is the P27 row's column list (every reader uses it, so the
// scan shape has one definition). delivered_at is COALESCEd: fresh rows
// carry NULL (a NULL would not scan into a string).
const queuedSelect = `id, conversation_id, content, location, images, state, held, created_at, COALESCE(delivered_at, '') AS delivered_at, client_token`

// queueRowToMsg decodes one P27 row (the location/images JSON, the held
// flag, the optional delivered_at, the client token).
func queueRowToMsg(id int64, convID, content, locStr, imgStr, state string, held int, createdAt, deliveredAt, clientToken string) (*QueuedUserMessage, error) {
	m := &QueuedUserMessage{
		ID: id, ConversationID: convID, Content: content,
		State: state, Held: held != 0, CreatedAt: createdAt,
		DeliveredAt: deliveredAt, ClientToken: clientToken,
	}
	if locStr != "" {
		var loc QueuedLocation
		if err := json.Unmarshal([]byte(locStr), &loc); err != nil {
			return nil, fmt.Errorf("queue location %q: %w", locStr, err)
		}
		m.Location = &loc
	}
	if imgStr != "" {
		if err := json.Unmarshal([]byte(imgStr), &m.Images); err != nil {
			return nil, fmt.Errorf("queue images %q: %w", imgStr, err)
		}
	}
	return m, nil
}

// EnqueueUserMessage appends a queued user message to the conversation's
// FIFO (the P27 row). The conversation must exist; an empty message (no
// content, images, or location) is rejected — the send path validates the
// same way it rejects empty turns today. clientToken is the client's name
// for the row (the send's optimistic row's data-pid; "" when the client
// sent none).
func (s *UserStore) EnqueueUserMessage(convID, content string, loc *QueuedLocation, images []QueuedImage, clientToken string) (*QueuedUserMessage, error) {
	if _, err := s.GetConversation(convID); err != nil {
		return nil, err
	}
	if content == "" && len(images) == 0 && loc == nil {
		return nil, fmt.Errorf("empty queued message: no content, images, or location")
	}
	locStr, imgStr := "", ""
	if loc != nil {
		b, err := json.Marshal(loc)
		if err != nil {
			return nil, err
		}
		locStr = string(b)
	}
	if len(images) > 0 {
		b, err := json.Marshal(images)
		if err != nil {
			return nil, err
		}
		imgStr = string(b)
	}
	var (
		id         int64
		content2   string
		loc2Str    string
		img2Str    string
		state      string
		held       int
		createdAt  string
		delivAt    string
		convID2    string
		clientTok2 string
	)
	err := s.db.QueryRow(
		`INSERT INTO queued_user_messages (conversation_id, content, location, images, state, held, created_at, client_token)
		 VALUES (?, ?, ?, ?, ?, 0, ?, ?)
		 RETURNING `+queuedSelect,
		convID, content, locStr, imgStr, QueuedUserQueued, nowUTC(), clientToken,
	).Scan(&id, &convID2, &content2, &loc2Str, &img2Str, &state, &held, &createdAt, &delivAt, &clientTok2)
	if err != nil {
		return nil, err
	}
	return queueRowToMsg(id, convID2, content2, loc2Str, img2Str, state, held, createdAt, delivAt, clientTok2)
}

// GetQueuedUserMessage returns one P27 row by id (any state) or nil when
// the id is unknown.
func (s *UserStore) GetQueuedUserMessage(id int64) (*QueuedUserMessage, error) {
	var (
		id2                int64
		convID             string
		content            string
		locStr             string
		imgStr             string
		state              string
		held               int
		createdAt, delivAt string
		clientToken        string
	)
	err := s.db.QueryRow(
		`SELECT `+queuedSelect+` FROM queued_user_messages WHERE id = ?`, id,
	).Scan(&id2, &convID, &content, &locStr, &imgStr, &state, &held, &createdAt, &delivAt, &clientToken)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return queueRowToMsg(id2, convID, content, locStr, imgStr, state, held, createdAt, delivAt, clientToken)
}

// PeekQueuedUserMessage returns the head of the conversation's queue (the
// next message to be delivered — oldest first) or nil when the queue is
// empty.
func (s *UserStore) PeekQueuedUserMessage(convID string) (*QueuedUserMessage, error) {
	var (
		id                             int64
		convID2                        string
		content, locStr, imgStr, state string
		held                           int
		createdAt, delivAt             string
		clientToken                    string
	)
	err := s.db.QueryRow(
		`SELECT `+queuedSelect+` FROM queued_user_messages
		 WHERE conversation_id = ? AND state = ?
		 ORDER BY id LIMIT 1`, convID, QueuedUserQueued,
	).Scan(&id, &convID2, &content, &locStr, &imgStr, &state, &held, &createdAt, &delivAt, &clientToken)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The row's conversation_id is the parameter (the WHERE clause) — the
	// throwaway scan keeps the shared select list intact.
	return queueRowToMsg(id, convID, content, locStr, imgStr, state, held, createdAt, delivAt, clientToken)
}

// ListQueuedUserMessages returns the conversation's queued rows in FIFO
// order (the delivered/canceled rows stay in the table as lifecycle
// records, the P23 idiom — the UI lists only the queued ones).
func (s *UserStore) ListQueuedUserMessages(convID string) ([]QueuedUserMessage, error) {
	rows, err := s.db.Query(
		`SELECT `+queuedSelect+` FROM queued_user_messages
		 WHERE conversation_id = ? AND state = ?
		 ORDER BY id`, convID, QueuedUserQueued)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueuedUserMessage
	for rows.Next() {
		var (
			id                             int64
			convID2                        string
			content, locStr, imgStr, state string
			held                           int
			createdAt, delivAt             string
			clientToken                    string
		)
		if err := rows.Scan(&id, &convID2, &content, &locStr, &imgStr, &state, &held, &createdAt, &delivAt, &clientToken); err != nil {
			return nil, err
		}
		m, err := queueRowToMsg(id, convID, content, locStr, imgStr, state, held, createdAt, delivAt, clientToken)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

// EditQueuedUserMessage rewrites a queued row's content/location/images
// (the user's in-place edit). Only QUEUED rows are editable — a delivered
// row's message exists (P3), a canceled row is gone.
func (s *UserStore) EditQueuedUserMessage(id int64, content string, loc *QueuedLocation, images []QueuedImage) error {
	if content == "" && len(images) == 0 && loc == nil {
		return fmt.Errorf("empty queued message: no content, images, or location")
	}
	locStr, imgStr := "", ""
	if loc != nil {
		b, err := json.Marshal(loc)
		if err != nil {
			return err
		}
		locStr = string(b)
	}
	if len(images) > 0 {
		b, err := json.Marshal(images)
		if err != nil {
			return err
		}
		imgStr = string(b)
	}
	res, err := s.db.Exec(
		`UPDATE queued_user_messages SET content = ?, location = ?, images = ?
		 WHERE id = ? AND state = ?`,
		content, locStr, imgStr, id, QueuedUserQueued)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("queued message %d: not editable (not in the queue)", id)
	}
	return nil
}

// SetQueuedUserMessageHeld marks an in-progress edit (held = delivery is
// paused for this row; only the head's held state actually gates delivery).
// Only QUEUED rows can be held.
func (s *UserStore) SetQueuedUserMessageHeld(id int64, held bool) error {
	v := 0
	if held {
		v = 1
	}
	res, err := s.db.Exec(
		`UPDATE queued_user_messages SET held = ? WHERE id = ? AND state = ?`,
		v, id, QueuedUserQueued)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("queued message %d: not in the queue", id)
	}
	return nil
}

// CancelQueuedUserMessage drops a queued row (the user's delete — the row
// becomes the canceled lifecycle record; its image bytes go with it, the
// P20 rows never existed). Only QUEUED rows can be canceled.
func (s *UserStore) CancelQueuedUserMessage(id int64) error {
	res, err := s.db.Exec(
		`UPDATE queued_user_messages SET state = ? WHERE id = ? AND state = ?`,
		QueuedUserCanceled, id, QueuedUserQueued)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("queued message %d: not in the queue", id)
	}
	return nil
}

// CancelQueuedUserMessageByToken cancels the conversation's queued row the
// client named with this token — the UNCONFIRMED send's remove: the
// client's optimistic row never learned the row's queue id (the
// turn-start POST opens a stream, no id in the response), so the client's
// own token is the only key it holds. Same semantics as the id form
// (canceled lifecycle record, queued rows only); 0 rows = the token named
// nothing still queued (the send never reached the server, or the row
// already delivered — the caller treats both as "nothing to remove").
func (s *UserStore) CancelQueuedUserMessageByToken(convID, token string) error {
	if token == "" {
		return fmt.Errorf("queued message: empty client token")
	}
	res, err := s.db.Exec(
		`UPDATE queued_user_messages SET state = ?
		 WHERE conversation_id = ? AND client_token = ? AND state = ?`,
		QueuedUserCanceled, convID, token, QueuedUserQueued)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("queued message: token named no queued row (not in the queue)")
	}
	return nil
}

// MarkQueuedUserMessageDelivered stamps the delivery (the P23 idiom: called
// AFTER the P3 message row is persisted). Only QUEUED rows can be marked —
// a concurrent delete between the peek and the mark surfaces here.
func (s *UserStore) MarkQueuedUserMessageDelivered(id int64) error {
	res, err := s.db.Exec(
		`UPDATE queued_user_messages SET state = ?, delivered_at = ?
		 WHERE id = ? AND state = ?`,
		QueuedUserDelivered, nowUTC(), id, QueuedUserQueued)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("queued message %d: not in the queue (deleted or delivered before the mark)", id)
	}
	return nil
}
