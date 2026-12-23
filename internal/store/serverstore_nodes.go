// S3 node registry: a paired bevin node
// is a machine of one user's running the bevin-node binary. One row per
// node: the owner handle, the display name (unique among the user's PAIRED
// nodes — a revoked node's name is reusable, the re-pair flow), the node's
// Ed25519 PUBLIC key (the handshake proof target — the private key never
// leaves the machine), the capability mask (the machine is the authority on
// its own grants; the server filters routing too), and presence stamps.
//
// Pairing codes are NOT here: they are in-memory single-use 10-minute
// values (the OAuth state pattern), held by the nodes service.
//
// The DDL below is applied as server store migration v5 (registered in
// serverstore.go's serverMigrations, the v2–v4 pattern).
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// Node is an S3 row.
type Node struct {
	ID        string   `json:"id"`
	Handle    string   `json:"handle"`
	Name      string   `json:"name"`
	PubKey    string   `json:"-"` // secret-ish: never in a JSON response
	Caps      []string `json:"caps"`
	OS        string   `json:"os"`
	Status    string   `json:"status"` // paired | revoked
	LastSeen  string   `json:"last_seen"`
	CreatedAt string   `json:"created_at"`
}

// ErrNodeNotFound is returned for an unknown node id.
var ErrNodeNotFound = errors.New("node not found")

// ErrNodeNameTaken is returned when (handle, name) already exists.
var ErrNodeNameTaken = errors.New("node name taken")

// ErrNodeRevoked is returned for a node whose session was revoked (the
// handshake rejects it with a 4404 close).
var ErrNodeRevoked = errors.New("node revoked")

// nodeSchema is the S3 DDL (server store migration v5).
const nodeSchema = `
CREATE TABLE IF NOT EXISTS nodes (
	id         TEXT PRIMARY KEY,
	handle     TEXT NOT NULL REFERENCES users(handle) ON DELETE CASCADE,
	name       TEXT NOT NULL,
	pubkey     TEXT NOT NULL,
	caps       TEXT NOT NULL DEFAULT '[]',
	os         TEXT NOT NULL DEFAULT '',
	status     TEXT NOT NULL DEFAULT 'paired',
	last_seen  TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	UNIQUE (handle, name)
);
CREATE INDEX IF NOT EXISTS idx_nodes_handle ON nodes(handle);
`

// NodeRow is the raw row (caps as JSON text) — the scan target.
type nodeRow struct {
	ID, Handle, Name, PubKey, Caps, OS, Status, LastSeen, CreatedAt string
}

func scanNode(r interface{ Scan(...any) error }) (*Node, error) {
	row := &nodeRow{}
	if err := r.Scan(&row.ID, &row.Handle, &row.Name, &row.PubKey, &row.Caps, &row.OS, &row.Status, &row.LastSeen, &row.CreatedAt); err != nil {
		return nil, err
	}
	n := &Node{ID: row.ID, Handle: row.Handle, Name: row.Name, PubKey: row.PubKey, OS: row.OS, Status: row.Status, LastSeen: row.LastSeen, CreatedAt: row.CreatedAt}
	if err := json.Unmarshal([]byte(row.Caps), &n.Caps); err != nil {
		n.Caps = nil
	}
	return n, nil
}

const nodeCols = `id, handle, name, pubkey, caps, os, status, last_seen, created_at`

// CreateNode inserts a paired node (pairing). Fails with
// ErrNodeNameTaken only when a PAIRED (handle, name) already exists — a
// revoked row with the same name does not block re-pairing (the partial
// unique index from migration v10 enforces exactly this).
func (s *ServerStore) CreateNode(n *Node) error {
	caps, _ := json.Marshal(n.Caps)
	_, err := s.db.Exec(
		`INSERT INTO nodes (id, handle, name, pubkey, caps, os, status, last_seen, created_at) VALUES (?,?,?,?,?,?,'paired',?,?)`,
		n.ID, n.Handle, n.Name, n.PubKey, string(caps), n.OS, n.LastSeen, n.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrNodeNameTaken
		}
		return err
	}
	return nil
}

// GetNode returns the node by id (revoked nodes are returned — the caller
// decides; the handshake checks Status itself).
func (s *ServerStore) GetNode(id string) (*Node, error) {
	n, err := scanNode(s.db.QueryRow(`SELECT `+nodeCols+` FROM nodes WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNodeNotFound
	}
	return n, err
}

// FindNodeByHandleName resolves a device NAME to its node (the device
// tools take names). (nil, nil) when the user has no such PAIRED node
// (a revoked device is unresolvable by name — its session is closed
// separately).
func (s *ServerStore) FindNodeByHandleName(handle, name string) (*Node, error) {
	n, err := scanNode(s.db.QueryRow(`SELECT `+nodeCols+` FROM nodes WHERE handle = ? AND name = ? AND status = 'paired'`, handle, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return n, err
}

// ListNodes returns the user's nodes, name order.
func (s *ServerStore) ListNodes(handle string) ([]*Node, error) {
	rows, err := s.db.Query(`SELECT `+nodeCols+` FROM nodes WHERE handle = ? ORDER BY name`, handle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// UpdateNodeName renames a node ("" → ErrNodeNameTaken when taken).
func (s *ServerStore) UpdateNodeName(id, name string) error {
	res, err := s.db.Exec(`UPDATE nodes SET name = ? WHERE id = ?`, name, id)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrNodeNameTaken
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNodeNotFound
	}
	return nil
}

// SetNodeCaps replaces the capability mask.
func (s *ServerStore) SetNodeCaps(id string, caps []string) error {
	c, _ := json.Marshal(caps)
	res, err := s.db.Exec(`UPDATE nodes SET caps = ? WHERE id = ?`, string(c), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNodeNotFound
	}
	return nil
}

// RevokeNode revokes a node (its public key is no longer accepted; the live
// session is closed by the caller). Revocation is terminal — re-pairing
// creates a new node (key rotation = re-pair, the settled design).
func (s *ServerStore) RevokeNode(id string) error {
	res, err := s.db.Exec(`UPDATE nodes SET status = 'revoked' WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNodeNotFound
	}
	return nil
}

// SetNodeLastSeen stamps the last handshake time (presence recency).
func (s *ServerStore) SetNodeLastSeen(id string, at string) error {
	_, err := s.db.Exec(`UPDATE nodes SET last_seen = ? WHERE id = ?`, at, id)
	return err
}

// CountNodes counts a user's paired (non-revoked) nodes (the device tools'
// wire filter).
func (s *ServerStore) CountNodes(handle string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE handle = ? AND status = 'paired'`, handle).Scan(&n)
	return n, err
}

// isUniqueViolation reports whether err is a SQLite UNIQUE constraint
// failure (modernc surfaces it as "UNIQUE constraint failed: <table>(...)").
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
