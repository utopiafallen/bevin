// The credential vault store (the design log's CREDENTIAL VAULT section,
// server store migration v6). The vault holds the user-supplied
// API/token-class secrets: one row per (user, name). The VALUE column is
// ciphertext (AES-256-GCM under the server's vault key — see the
// vault package); nothing in this file decrypts or renders a value
// (the value's only consumers are the resolution path and the owner's
// reveal endpoint).
//
// The table lives in server.db (not the per-user DB) for the same reason
// the agent_mail_identities row does (the v2 migration's words): "it is
// a credential + registry datum" — and, unlike the per-user DB, server.db
// is NOT in the bind-mounted user data dir, so no container can ls it.
//
// The binding columns are the ALLOWLIST (the vault package enforces
// them at substitution time): kind (binary|domain|service), target
// (the program name / host / service name), and targets (the service
// surface — the hosts and binaries the service is reached through).
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// VaultRow is a vault_entries row. Value is CIPHERTEXT (never rendered
// by the store; the vault package decrypts on the resolution path).
type VaultRow struct {
	Handle      string
	Name        string
	Label       string
	Kind        string
	Target      string
	Targets     []string
	TargetsJSON string // scan plumbing (the targets column, unmarshaled into Targets)
	Value       []byte
	CreatedAt   string
	UpdatedAt   string
	UsedCount   int
	LastUsedAt  string
}

// vaultSchema is the v6 DDL.
const vaultSchema = `
CREATE TABLE IF NOT EXISTS vault_entries (
	handle     TEXT NOT NULL REFERENCES users(handle) ON DELETE CASCADE,
	name       TEXT NOT NULL,
	label      TEXT NOT NULL DEFAULT '',
	kind       TEXT NOT NULL,
	target     TEXT NOT NULL,
	targets    TEXT NOT NULL DEFAULT '[]',
	value      BLOB NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	used_count INTEGER NOT NULL DEFAULT 0,
	last_used_at TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (handle, name)
);
CREATE INDEX IF NOT EXISTS idx_vault_entries_handle ON vault_entries(handle);
CREATE TABLE IF NOT EXISTS vault_access (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	ts           TEXT NOT NULL,
	handle       TEXT NOT NULL,
	name         TEXT NOT NULL,
	conversation TEXT NOT NULL DEFAULT '',
	detail       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_vault_access_handle ON vault_access(handle, ts);
`

const vaultRowCols = `handle, name, label, kind, target, targets, value, created_at, updated_at, used_count, last_used_at`

func scanVaultRow(rs *sql.Rows) (*VaultRow, error) {
	r := &VaultRow{}
	if err := rs.Scan(&r.Handle, &r.Name, &r.Label, &r.Kind, &r.Target, &r.TargetsJSON, &r.Value, &r.CreatedAt, &r.UpdatedAt, &r.UsedCount, &r.LastUsedAt); err != nil {
		return nil, err
	}
	if r.TargetsJSON != "" && r.TargetsJSON != "null" {
		_ = json.Unmarshal([]byte(r.TargetsJSON), &r.Targets)
	}
	return r, nil
}

// PutVault upserts the user's entry (a re-save is a ROTATION: the value
// is replaced, created_at kept, updated_at moved).
func (s *ServerStore) PutVault(handle, name, label, kind, target string, targets []string, value []byte) error {
	targetsJSON := "[]"
	if len(targets) > 0 {
		if b, err := json.Marshal(targets); err == nil {
			targetsJSON = string(b)
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.Exec(`
INSERT INTO vault_entries (handle, name, label, kind, target, targets, value, created_at, updated_at)
VALUES (?,?,?,?,?,?,?,?,?)
ON CONFLICT (handle, name) DO UPDATE SET
	label = excluded.label,
	kind = excluded.kind,
	target = excluded.target,
	targets = excluded.targets,
	value = excluded.value,
	updated_at = excluded.updated_at`,
		handle, name, label, kind, target, targetsJSON, value, now, now)
	return err
}

// GetVault returns one row by (handle, name) — ErrVaultNotFound when
// absent. The value is ciphertext (the caller decrypts).
func (s *ServerStore) GetVault(handle, name string) (*VaultRow, error) {
	rs, err := s.db.Query(`SELECT `+vaultRowCols+` FROM vault_entries WHERE handle = ? AND name = ?`, handle, name)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	if !rs.Next() {
		return nil, ErrVaultNotFound
	}
	return scanVaultRow(rs)
}

// ListVault returns the user's rows (ciphertext included — the store
// does not decrypt; the callers that never see a value simply never
// touch the field).
func (s *ServerStore) ListVault(handle string) ([]*VaultRow, error) {
	rs, err := s.db.Query(`SELECT `+vaultRowCols+` FROM vault_entries WHERE handle = ? ORDER BY name`, handle)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []*VaultRow
	for rs.Next() {
		r, err := scanVaultRow(rs)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// DeleteVault removes the user's entry (the user's delete button + the
// agent's vault_delete tool). ErrVaultNotFound when absent.
func (s *ServerStore) DeleteVault(handle, name string) error {
	res, err := s.db.Exec(`DELETE FROM vault_entries WHERE handle = ? AND name = ?`, handle, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrVaultNotFound
	}
	return nil
}

// TouchVaultUse bumps the entry's use counters (at substitution time —
// the audit's summary view).
func (s *ServerStore) TouchVaultUse(handle, name string) error {
	_, err := s.db.Exec(`
UPDATE vault_entries SET used_count = used_count + 1, last_used_at = ?
WHERE handle = ? AND name = ?`, time.Now().UTC().Format(time.RFC3339), handle, name)
	return err
}

// VaultAccess is a vault_access row (the audit trail: WHEN a secret was
// substituted into WHICH command's environment — the detail carries a
// command DIGEST, never the value and never the full command line).
type VaultAccess struct {
	TS           string `json:"ts"`
	Handle       string `json:"handle"`
	Name         string `json:"name"`
	Conversation string `json:"conversation,omitempty"`
	Detail       string `json:"detail,omitempty"`
}

// LogVaultAccess appends an audit row (one per substitution).
func (s *ServerStore) LogVaultAccess(handle, name, conversation, detail string) error {
	_, err := s.db.Exec(`
INSERT INTO vault_access (ts, handle, name, conversation, detail) VALUES (?,?,?,?,?)`,
		time.Now().UTC().Format(time.RFC3339), handle, name, conversation, detail)
	return err
}

// ListVaultAccess returns the user's recent access rows (newest first),
// capped (an audit trail, not a data channel).
func (s *ServerStore) ListVaultAccess(handle string, limit int) ([]VaultAccess, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rs, err := s.db.Query(`
SELECT ts, handle, name, conversation, detail FROM vault_access
WHERE handle = ? ORDER BY id DESC LIMIT ?`, handle, limit)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []VaultAccess
	for rs.Next() {
		var a VaultAccess
		if err := rs.Scan(&a.TS, &a.Handle, &a.Name, &a.Conversation, &a.Detail); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// ErrVaultNotFound is returned for an unknown (handle, name).
var ErrVaultNotFound = errors.New("vault entry not found")
