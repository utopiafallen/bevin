package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"github.com/utopiafallen/bevin/internal/email"
)

// ServerStore is server-level state (server.db): the user registry (S1),
// credentials, and auth sessions. It is distinct from any user's per-user
// store.
type ServerStore struct {
	db  *sql.DB
	dir string
}

// OpenServer opens (creating if needed) server.db under dir.
func OpenServer(dir string) (*ServerStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", sqliteDSN(filepath.Join(dir, "server.db")))
	if err != nil {
		return nil, err
	}
	s := &ServerStore{db: db, dir: dir}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate server: %w", err)
	}
	return s, nil
}

// Close closes the server store.
func (s *ServerStore) Close() error { return s.db.Close() }

// ErrUserNotFound is returned when a handle has no account.
var ErrUserNotFound = errors.New("user not found")

// serverSchema is the server.db base (v1) DDL: user registry, credentials,
// auth sessions.
const serverSchema = `
CREATE TABLE IF NOT EXISTS schema_version (
	version    INTEGER PRIMARY KEY,
	applied_at TEXT NOT NULL
);
-- S1 user account
CREATE TABLE IF NOT EXISTS users (
	handle       TEXT PRIMARY KEY,
	display_name TEXT NOT NULL,
	role         TEXT NOT NULL DEFAULT 'user',
	status       TEXT NOT NULL DEFAULT 'active',
	email        TEXT NOT NULL DEFAULT '',
	idp          TEXT NOT NULL DEFAULT '',
	idp_subject  TEXT NOT NULL DEFAULT '',
	created_at   TEXT NOT NULL
);
-- internal auth: password hash per user (argon2id)
CREATE TABLE IF NOT EXISTS credentials (
	handle        TEXT PRIMARY KEY,
	password_hash TEXT NOT NULL,
	created_at    TEXT NOT NULL
);
-- P8 auth session (server-scoped)
CREATE TABLE IF NOT EXISTS sessions (
	token      TEXT PRIMARY KEY,
	handle     TEXT NOT NULL REFERENCES users(handle) ON DELETE CASCADE,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	last_seen  TEXT NOT NULL,
	user_agent TEXT
);
CREATE INDEX IF NOT EXISTS idx_sessions_handle ON sessions(handle);
`

// migrate creates the server schema and applies any numbered migrations this
// build has pending.
func (s *ServerStore) migrate() error {
	return migrateSchema(s.db, serverSchema, serverMigrations, "server.db")
}

// serverMigrations is the ordered list of numbered steps on top of the flat
// base (v1) DDL for server.db.
var serverMigrations = []migration{
	{
		// v2 (2026-11-27): agent-mail identities (the AGENT MAIL design):
		// each user's bevin has its own mailbox on the admin's mail
		// provider. One row per user: the address + the SMTP/IMAP
		// credentials bevin generated at provisioning (the provider API
		// takes client-supplied passwords and never returns one, so bevin
		// is the only copy). last_mail_at drives the admin UI's recency;
		// last_error is the reconciler's per-user failure note (a
		// provisioned row with a non-empty last_error is broken-but-known —
		// the reconciler retries it every pass). The table lives in
		// server.db (not the per-user DB): it is a credential + registry
		// datum, and the reconciler/admin UI walk ALL users without opening
		// each user's DB.
		version: 2,
		up: `
CREATE TABLE IF NOT EXISTS agent_mail_identities (
	handle       TEXT PRIMARY KEY REFERENCES users(handle) ON DELETE CASCADE,
	address      TEXT NOT NULL UNIQUE,
	display_name TEXT NOT NULL DEFAULT '',
	smtp_pass    TEXT NOT NULL,
	imap_pass    TEXT NOT NULL,
	created_at   TEXT NOT NULL,
	last_mail_at TEXT NOT NULL DEFAULT '',
	last_error   TEXT NOT NULL DEFAULT ''
);
`,
	},
	{
		// v3 (2026-11-29): the S2 tool quota counter (GEO GROUNDING
		// design) — the persisted (provider, sku, period) call counts
		// behind the fail-closed paid-tier boundary (the
		// QuotaCount/QuotaInc methods live in serverstore_quota.go).
		// METADATA-ONLY: call counts, never provider content. This
		// branch originally shipped this step as a v2 alongside
		// origin's agent-mail v2 — the merge renumbers it v3, since
		// the runner skips every step with version <= the recorded
		// schema version (two v2s would silently drop the second on a
		// fresh DB).
		version: 3,
		up: `
CREATE TABLE IF NOT EXISTS tool_quota (
	provider TEXT NOT NULL,
	sku      TEXT NOT NULL,
	period   TEXT NOT NULL,
	count    INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (provider, sku, period)
);
`,
	},
	{
		// v4 (2026-11-29): agent mail stage 3 (receive) — the
		// receive loop's per-mailbox state on the identity row.
		// imap_last_uid = the highest INBOX UID bevin has processed
		// (the unprocessed set is UNSEEN UIDs above it; bevin never
		// sets flags — READONLY sessions — so the server-side UNSEEN
		// set grows across restarts and the watermark is what prevents
		// reprocessing). last_inbound_at = the last message that woke
		// a conversation (admin recency, the inbound twin of
		// last_mail_at). last_receive_error = the receive loop's
		// per-user failure note — a SEPARATE column from last_error
		// (the reconciler clears its own note on every healthy pass
		// and must not clear the receive loop's).
		version: 4,
		up: `
ALTER TABLE agent_mail_identities ADD COLUMN imap_last_uid INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agent_mail_identities ADD COLUMN last_inbound_at TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_mail_identities ADD COLUMN last_receive_error TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// v5 (2026-11-30): the S3 node registry (the BEVIN NODE
		// design): paired bevin nodes — one machine per row, owned by
		// ONE user. The DDL (nodeSchema) lives in
		// serverstore_nodes.go with the Node type + methods.
		version: 5,
		up:      nodeSchema,
	},
	{
		// v6 (2026-12-02): the CREDENTIAL VAULT (the design log's
		// CREDENTIAL VAULT section — the BROWSER FLOW open item):
		// user-supplied API/token-class secrets, one row per
		// (user, name). The value column is CIPHERTEXT (AES-256-GCM
		// under the server's vault key — the vault package); the
		// binding columns (kind/target/targets) are the allowlist
		// the harness enforces at substitution time. server.db, not
		// the per-user DB: server.db is not in the bind-mounted user
		// data dir, so no container can read it. The DDL (vaultSchema)
		// lives in serverstore_vault.go with the VaultRow type +
		// methods.
		version: 6,
		up:      vaultSchema,
	},
	{
		// v7 (2026-12-03): the CREDENTIAL VAULT's multi-entry ALLOWLIST
		// (the v3.1 design): one `bindings` JSON-array column (an array
		// of {kind, target, targets}) replaces the single
		// kind/target/targets triple — a key may now list SEVERAL
		// targets, and use requires ANY ONE of them to be satisfied.
		// The legacy triple is frozen (kept for inspection, written
		// from the first binding onward). The backfill wraps each row's
		// legacy triple in a one-entry array: targets is already a JSON
		// array (rides as-is); the target is JSON-escaped — its
		// write-time charset is [\w./\:-]+, so the backslash is the
		// only escape character; kind is the three-value enum.
		version: 7,
		up: `
ALTER TABLE vault_entries ADD COLUMN bindings TEXT NOT NULL DEFAULT '[]';
UPDATE vault_entries SET bindings =
  '[{"kind":"' || kind || '","target":"' || replace(target, '\', '\\') || '","targets":'
  || CASE WHEN targets IS NULL OR targets = '' THEN '[]' ELSE targets END || '}]';`,
	},
}

// AgentMailIdentity is a provisioned agent-mailbox row.
type AgentMailIdentity struct {
	Handle      string `json:"handle"`
	Address     string `json:"address"`
	DisplayName string `json:"display_name"`
	SmtpPass    string `json:"-"` // secret: never in a JSON response (reveal endpoint only)
	ImapPass    string `json:"-"`
	CreatedAt   string `json:"created_at"`
	LastMailAt  string `json:"last_mail_at"`
	LastError   string `json:"last_error"`
	// The receive path's per-mailbox state (stage 3). ImapLastUID is the
	// highest UID bevin has processed in the mailbox's INBOX (the
	// unprocessed set is UNSEEN UIDs above it — bevin never sets flags,
	// so the server-side UNSEEN set is the union of everything unread,
	// and the UID watermark is what keeps a restart from reprocessing).
	// LastInboundAt = the last message that woke a conversation (admin
	// UI recency); LastReceiveError is the receive loop's per-user
	// failure note (a SEPARATE column from last_error — the reconciler
	// clears its own note on every healthy pass and must not clear the
	// receive loop's).
	ImapLastUID      int    `json:"-"`
	LastInboundAt    string `json:"last_inbound_at"`
	LastReceiveError string `json:"last_receive_error"`
}

// GetAgentMailIdentity returns the user's agent-mail identity, or (nil, nil)
// when the user has none provisioned yet.
func (s *ServerStore) GetAgentMailIdentity(handle string) (*AgentMailIdentity, error) {
	m := &AgentMailIdentity{}
	err := s.db.QueryRow(
		`SELECT handle, address, display_name, smtp_pass, imap_pass, created_at, last_mail_at, last_error,
		        imap_last_uid, last_inbound_at, last_receive_error
		 FROM agent_mail_identities WHERE handle = ?`,
		handle).Scan(&m.Handle, &m.Address, &m.DisplayName, &m.SmtpPass, &m.ImapPass, &m.CreatedAt, &m.LastMailAt, &m.LastError,
		&m.ImapLastUID, &m.LastInboundAt, &m.LastReceiveError)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

// PutAgentMailIdentity upserts the user's identity (provisioning is
// idempotent: a re-run refreshes the address/credentials + clears
// last_error). created_at survives an update (the first provisioning
// stamp is immutable); last_mail_at does NOT (the send path writes it
// after each successful send, and the reconciler's save preserves the
// stored row's value through the same field). The receive path's IMAP
// state (imap_last_uid / last_inbound_at / last_receive_error) is never
// in the conflict update list — the reconciler's row carries zeros for
// it and a re-provisioning must not reset the receive watermark.
func (s *ServerStore) PutAgentMailIdentity(m *AgentMailIdentity) error {
	_, err := s.db.Exec(
		`INSERT INTO agent_mail_identities (handle, address, display_name, smtp_pass, imap_pass, created_at, last_mail_at, last_error, imap_last_uid, last_inbound_at, last_receive_error)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(handle) DO UPDATE SET
			address = excluded.address,
			display_name = excluded.display_name,
			smtp_pass = excluded.smtp_pass,
			imap_pass = excluded.imap_pass,
			last_mail_at = excluded.last_mail_at,
			last_error = ''`,
		m.Handle, m.Address, m.DisplayName, m.SmtpPass, m.ImapPass, m.CreatedAt, m.LastMailAt, m.LastError,
		m.ImapLastUID, m.LastInboundAt, m.LastReceiveError)
	return err
}

// DeleteAgentMailIdentity removes the row (the mailbox itself is the
// provider's — deletion here is bevin-side bookkeeping).
func (s *ServerStore) DeleteAgentMailIdentity(handle string) error {
	_, err := s.db.Exec(`DELETE FROM agent_mail_identities WHERE handle = ?`, handle)
	return err
}

// ListAgentMailIdentities returns every provisioned identity (admin UI + the
// reconciler's cross-check), handles in ascending order.
func (s *ServerStore) ListAgentMailIdentities() ([]*AgentMailIdentity, error) {
	rows, err := s.db.Query(
		`SELECT handle, address, display_name, smtp_pass, imap_pass, created_at, last_mail_at, last_error,
		        imap_last_uid, last_inbound_at, last_receive_error
		 FROM agent_mail_identities ORDER BY handle`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AgentMailIdentity
	for rows.Next() {
		m := &AgentMailIdentity{}
		if err := rows.Scan(&m.Handle, &m.Address, &m.DisplayName, &m.SmtpPass, &m.ImapPass, &m.CreatedAt, &m.LastMailAt, &m.LastError,
			&m.ImapLastUID, &m.LastInboundAt, &m.LastReceiveError); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// UnprovisionedAddress is the placeholder address an error-only identity
// row carries (a provisioning failure with no credentials yet): it makes
// the UNIQUE(address) constraint hold for a row whose real address is
// still unknown, and it is recognizable enough for the admin UI to
// render it as "pending" rather than as a real address.
func UnprovisionedAddress(handle string) string { return handle + "@unprovisioned" }

// SetAgentMailIdentityError records (or clears) the reconciler's per-user
// failure note. It never touches the credentials — a failed pass must not
// clobber a working identity. The write UPSERTS: a user whose very first
// pass failed has no row yet, and a failure recorded nowhere is invisible
// (the admin's mailbox list is the provisioning dashboard — a silent
// failure there is the worst of both worlds). The row carries the
// UnprovisionedAddress placeholder (a real address is unknown until
// provisioning succeeds); PutAgentMailIdentity replaces it.
func (s *ServerStore) SetAgentMailIdentityError(handle, errMsg string) error {
	_, err := s.db.Exec(
		`INSERT INTO agent_mail_identities (handle, address, display_name, smtp_pass, imap_pass, created_at, last_error)
		 VALUES (?, ?, '', '', '', '', ?)
		 ON CONFLICT(handle) DO UPDATE SET last_error = excluded.last_error`,
		handle, UnprovisionedAddress(handle), errMsg)
	return err
}

// SetAgentMailLastMail stamps the last outbound mail time (admin UI).
func (s *ServerStore) SetAgentMailLastMail(handle, at string) error {
	_, err := s.db.Exec(`UPDATE agent_mail_identities SET last_mail_at = ? WHERE handle = ?`, at, handle)
	return err
}

// SetAgentMailInbound records the receive path's per-mailbox state after a
// pass: the processed-UID watermark (advances monotonically — a lower value
// is ignored, so a pass that saw fewer messages can never roll the watermark
// back), the last-inbound stamp (set only when a message actually woke a
// conversation — at == "" preserves the stored value), and the receive
// failure note ("" clears it — a healthy pass heals the note).
func (s *ServerStore) SetAgentMailInbound(handle string, lastUID int, at, receiveErr string) error {
	_, err := s.db.Exec(
		`UPDATE agent_mail_identities SET
			imap_last_uid = MAX(imap_last_uid, ?),
			last_inbound_at = CASE WHEN ? != '' THEN ? ELSE last_inbound_at END,
			last_receive_error = ?
		 WHERE handle = ?`,
		lastUID, at, at, receiveErr, handle)
	return err
}

// User is an S1 account row.
type User struct {
	Handle      string `json:"handle"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"` // admin | user
	Status      string `json:"status"`
	Email       string `json:"email"`
	IDP         string `json:"idp"`         // "" (the server's own IdP) | "oauth"
	IDPSubject  string `json:"idp_subject"` // stable external subject (provider "sub")
	CreatedAt   string `json:"created_at"`
}

// CreateUser inserts a new account. Fails if the handle already exists.
func (s *ServerStore) CreateUser(handle, displayName, role string) (*User, error) {
	now := nowUTC()
	res, err := s.db.Exec(
		`INSERT INTO users (handle, display_name, role, status, created_at) VALUES (?,?,?,'active',?)`,
		handle, displayName, role, now)
	if err != nil {
		return nil, err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return nil, fmt.Errorf("user %q not created", handle)
	}
	return &User{Handle: handle, DisplayName: displayName, Role: role, Status: "active", CreatedAt: now}, nil
}

// GetUser returns the account for a handle.
func (s *ServerStore) GetUser(handle string) (*User, error) {
	u := &User{}
	err := s.db.QueryRow(
		`SELECT handle, display_name, role, status, email, idp, idp_subject, created_at FROM users WHERE handle = ?`,
		handle).Scan(&u.Handle, &u.DisplayName, &u.Role, &u.Status, &u.Email, &u.IDP, &u.IDPSubject, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	return u, nil
}

// ListUsers returns all accounts.
func (s *ServerStore) ListUsers() ([]User, error) {
	rows, err := s.db.Query(`SELECT handle, display_name, role, status, email, idp, idp_subject, created_at FROM users ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.Handle, &u.DisplayName, &u.Role, &u.Status, &u.Email, &u.IDP, &u.IDPSubject, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CreateOAuthUser provisions an account for a user authenticated by an
// external IdP (auto-provision on first login). subject is the provider's
// stable subject claim; the handle must already be collision-checked by the
// caller. The account is active with no credential row — it can only sign in
// through the external IdP.
func (s *ServerStore) CreateOAuthUser(handle, displayName, subject string) (*User, error) {
	now := nowUTC()
	res, err := s.db.Exec(
		`INSERT INTO users (handle, display_name, role, status, idp, idp_subject, created_at) VALUES (?,?,?,'active','oauth',?,?)`,
		handle, displayName, "user", subject, now)
	if err != nil {
		return nil, err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return nil, fmt.Errorf("user %q not created", handle)
	}
	return &User{Handle: handle, DisplayName: displayName, Role: "user", Status: "active", IDP: "oauth", IDPSubject: subject, CreatedAt: now}, nil
}

// FindOAuthUserBySubject returns the account provisioned from a given
// external-IdP subject ("" subject has no match).
func (s *ServerStore) FindOAuthUserBySubject(subject string) (*User, error) {
	u := &User{}
	err := s.db.QueryRow(
		`SELECT handle, display_name, role, status, email, idp, idp_subject, created_at FROM users WHERE idp_subject = ?`,
		subject).Scan(&u.Handle, &u.DisplayName, &u.Role, &u.Status, &u.Email, &u.IDP, &u.IDPSubject, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	return u, nil
}

// SetUserEmail sets (or clears) a user's email address ("" clears it).
// Addresses that fail email.ValidAddress are rejected: the address is written
// verbatim into the To: header of notifications (a CRLF would inject headers),
// so this is the backstop behind the HTTP-level validation (400s there).
func (s *ServerStore) SetUserEmail(handle, emailAddr string) error {
	if emailAddr != "" && !email.ValidAddress(emailAddr) {
		return fmt.Errorf("invalid email address %q", emailAddr)
	}
	res, err := s.db.Exec(`UPDATE users SET email = ? WHERE handle = ?`, emailAddr, handle)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrUserNotFound
	}
	return nil
}

// SetUserDisplayName sets a user's display name ("" leaves it blank — the
// login UI falls back to the handle).
func (s *ServerStore) SetUserDisplayName(handle, name string) error {
	res, err := s.db.Exec(`UPDATE users SET display_name = ? WHERE handle = ?`, name, handle)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrUserNotFound
	}
	return nil
}

// SetUserStatus sets active | disabled.
func (s *ServerStore) SetUserStatus(handle, status string) error {
	res, err := s.db.Exec(`UPDATE users SET status = ? WHERE handle = ?`, status, handle)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrUserNotFound
	}
	return nil
}

// SetCredential stores (or replaces) the argon2id password hash for a user.
func (s *ServerStore) SetCredential(handle, passwordHash string) error {
	_, err := s.db.Exec(
		`INSERT INTO credentials (handle, password_hash, created_at) VALUES (?,?,?)
		 ON CONFLICT(handle) DO UPDATE SET password_hash = excluded.password_hash`,
		handle, passwordHash, nowUTC())
	return err
}

// PasswordHash returns the stored hash for a user ("" if none).
func (s *ServerStore) PasswordHash(handle string) (string, error) {
	var h string
	err := s.db.QueryRow(`SELECT password_hash FROM credentials WHERE handle = ?`, handle).Scan(&h)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return h, err
}

// Session is a P8 auth session.
type Session struct {
	Token     string `json:"token"`
	Handle    string `json:"handle"`
	CreatedAt string `json:"created_at"`
	ExpiresAt string `json:"expires_at"`
	LastSeen  string `json:"last_seen"`
	UserAgent string `json:"user_agent"`
}

// CreateSession stores a new session token for a user with a TTL.
func (s *ServerStore) CreateSession(token, handle string, ttl time.Duration, userAgent string) error {
	now := time.Now().UTC()
	_, err := s.db.Exec(
		`INSERT INTO sessions (token, handle, created_at, expires_at, last_seen, user_agent) VALUES (?,?,?,?,?,?)`,
		token, handle, now.Format(time.RFC3339Nano), now.Add(ttl).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), userAgent)
	return err
}

// GetSession returns a live (non-expired) session, or ErrSessionNotFound.
func (s *ServerStore) GetSession(token string) (*Session, error) {
	sess := &Session{}
	err := s.db.QueryRow(
		`SELECT token, handle, created_at, expires_at, last_seen, user_agent FROM sessions WHERE token = ?`,
		token).Scan(&sess.Token, &sess.Handle, &sess.CreatedAt, &sess.ExpiresAt, &sess.LastSeen, &sess.UserAgent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSessionNotFound
	}
	if err != nil {
		return nil, err
	}
	exp, perr := time.Parse(time.RFC3339Nano, sess.ExpiresAt)
	if perr != nil {
		return nil, perr
	}
	if time.Now().UTC().After(exp) {
		s.DeleteSession(token)
		return nil, ErrSessionNotFound
	}
	return sess, nil
}

// ErrSessionNotFound is returned for an unknown or expired session token.
var ErrSessionNotFound = errors.New("session not found")

// DeleteSession removes a session by token.
func (s *ServerStore) DeleteSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token = ?`, token)
	return err
}

// PruneSessions removes expired sessions.
func (s *ServerStore) PruneSessions() (int, error) {
	res, err := s.db.Exec(`DELETE FROM sessions WHERE expires_at < ?`, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}
