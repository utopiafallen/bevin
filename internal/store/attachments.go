package store

import (
	"database/sql"
	"errors"
)

// Attachment is one P20 row — the metadata half of a chat message's
// attachment (IMAGE PERSISTENCE).
// kind "image", two shapes: the COPIED form (workspace_id '' — device
// captures and legacy rows) has its bytes on disk under the user's
// attachments dir (rel_path, relative to it); the POINTER form
// (workspace_id set — a chat upload under the image-path standard) has
// no byte copy: the file is a workspace file, and rel_path is
// WORKSPACE-RELATIVE (the served URL is /api/workspaces/<workspace_id>/
// files/raw?path=rel_path, composed by the API layer). kind
// "location": the record IS the row (the payload JSON {lat, lon,
// accuracy_m}); there is no disk file, and the store sits in the user's
// data dir. The model-facing marker lines live in the user row's content
// and are unchanged; these rows serve the persistent UI preview.
//
// URL is set by the API layer (the served preview path) — store reads leave
// it empty.
type Attachment struct {
	ID          int64  `json:"id"`
	MessageID   int64  `json:"message_id"`
	Kind        string `json:"kind"` // image | location
	Ord         int    `json:"ord"`  // position in the message (images 1..4; location 1)
	Name        string `json:"name"` // original file name (images)
	Mime        string `json:"mime"` // image/* (images)
	Size        int64  `json:"size"` // payload bytes (images: the file)
	SHA256      string `json:"sha256"`
	RelPath     string `json:"rel_path"`     // under the user's attachments dir (copied images) | workspace-relative (pointer images)
	WorkspaceID string `json:"workspace_id"` // set = pointer image (the file is this workspace's); '' = copied
	Payload     string `json:"payload"`      // kind-specific structured record (location: JSON)
	Source      string `json:"source"`       // upload | device (v1: upload)
	Node        int    `json:"node"`         // capturing device 0..1 (0 in v1)
	CreatedAt   string `json:"created_at"`
	URL         string `json:"url,omitempty"` // served preview path (API layer only)
}

const attCols = `id, message_id, kind, ord, name, mime, size, sha256, rel_path, workspace_id, payload, source, node, created_at`

func scanAtt(rs interface{ Scan(...any) error }, a *Attachment) error {
	return rs.Scan(&a.ID, &a.MessageID, &a.Kind, &a.Ord, &a.Name, &a.Mime, &a.Size,
		&a.SHA256, &a.RelPath, &a.WorkspaceID, &a.Payload, &a.Source, &a.Node, &a.CreatedAt)
}

// PutAttachment inserts one P20 row for messageID and returns it (id +
// created_at filled). The disk write for a COPIED image is the caller's
// job (the agent owns the filesystem; a POINTER image — workspace_id set —
// has no disk write: the file is already where it belongs). The row (and
// the file, where there is one) is written by the same turn step,
// best-effort (a failure skips the attachment, never the turn).
func (s *UserStore) PutAttachment(messageID int64, a Attachment) (*Attachment, error) {
	if a.Source == "" {
		a.Source = "upload"
	}
	now := nowUTC()
	res, err := s.db.Exec(`INSERT INTO attachments (message_id, kind, ord, name, mime, size, sha256, rel_path, workspace_id, payload, source, node, created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		messageID, a.Kind, a.Ord, a.Name, a.Mime, a.Size, a.SHA256, a.RelPath, a.WorkspaceID, a.Payload, a.Source, a.Node, now)
	if err != nil {
		return nil, err
	}
	a.ID, _ = res.LastInsertId()
	a.CreatedAt = now
	return &a, nil
}

// GetAttachment returns one P20 row by id. ErrNotFound when there is none.
func (s *UserStore) GetAttachment(id int64) (*Attachment, error) {
	a := &Attachment{}
	err := scanAtt(s.db.QueryRow(`SELECT `+attCols+` FROM attachments WHERE id = ?`, id), a)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

// AttachmentsForMessage returns a message's P20 rows in ord order (the
// display order).
func (s *UserStore) AttachmentsForMessage(messageID int64) ([]Attachment, error) {
	rows, err := s.db.Query(`SELECT `+attCols+` FROM attachments WHERE message_id = ? ORDER BY ord, id`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attachment
	for rows.Next() {
		var a Attachment
		if err := scanAtt(rows, &a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AttachmentsForMessages is the batch form of AttachmentsForMessage: the P20
// rows for every given message id, grouped by message (each group in ord
// order). The display history path uses it to restore a message's
// attachments (the image grid / location chip) alongside the assistant
// rows' tool calls — one query for the whole window.
func (s *UserStore) AttachmentsForMessages(messageIDs []int64) (map[int64][]Attachment, error) {
	out := map[int64][]Attachment{}
	if len(messageIDs) == 0 {
		return out, nil
	}
	ph := make([]string, len(messageIDs))
	args := make([]any, len(messageIDs))
	for i, id := range messageIDs {
		ph[i] = "?"
		args[i] = id
	}
	q := `SELECT ` + attCols + ` FROM attachments WHERE message_id IN (`
	for i, p := range ph {
		if i > 0 {
			q += ", "
		}
		q += p
	}
	q += `) ORDER BY message_id, ord, id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var a Attachment
		if err := scanAtt(rows, &a); err != nil {
			return nil, err
		}
		out[a.MessageID] = append(out[a.MessageID], a)
	}
	return out, rows.Err()
}
