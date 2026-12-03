package store

// The credential vault's store contract (server store migrations v6–v7 —
// the design log's CREDENTIAL VAULT): CRUD on the user's entries
// (ciphertext in, ciphertext out — the store never decrypts), rotation
// (a re-save replaces the value, keeps created_at, moves updated_at),
// the multi-entry allowlist (v7: the bindings column — one or more
// targets, any one suffices at substitution time), the v7 backfill
// (a pre-v3.1 row's legacy triple wraps into a one-entry array), the
// use counters, and the audit trail (append-only, newest-first, capped).

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/utopiafallen/bevin/internal/vault"

	_ "modernc.org/sqlite"
)

func openVaultStore(t *testing.T) *ServerStore {
	t.Helper()
	srv, err := OpenServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	if _, err := srv.CreateUser("alice", "Alice", "user"); err != nil {
		t.Fatal(err)
	}
	return srv
}

func TestVaultCRUD(t *testing.T) {
	srv := openVaultStore(t)

	// Put → Get (the value round-trips as ciphertext — the store is
	// opaque to it; the allowlist round-trips as a JSON array).
	if err := srv.PutVault("alice", "GH_PAT", "GitHub PAT", []vault.Binding{{Kind: "binary", Target: "gh"}}, []byte("ct-1")); err != nil {
		t.Fatalf("PutVault: %v", err)
	}
	if err := srv.PutVault("alice", "EXA", "Exa key", []vault.Binding{{Kind: "domain", Target: "api.exa.ai"}}, []byte("ct-2")); err != nil {
		t.Fatalf("PutVault: %v", err)
	}
	r, err := srv.GetVault("alice", "GH_PAT")
	if err != nil {
		t.Fatalf("GetVault: %v", err)
	}
	if r.Label != "GitHub PAT" || len(r.Bindings) != 1 || r.Bindings[0].Kind != "binary" || r.Bindings[0].Target != "gh" || string(r.Value) != "ct-1" {
		t.Fatalf("row = %+v, want the round-tripped fields", r)
	}
	// The legacy columns stay self-describing (frozen since v7 —
	// written from the first binding, never read by the code).
	if r.Kind != "binary" || r.Target != "gh" {
		t.Fatalf("legacy columns = %q/%q, want the first binding", r.Kind, r.Target)
	}

	// List (sorted by name; both rows, no other user's rows leak in).
	if _, err := srv.CreateUser("bob", "Bob", "user"); err != nil {
		t.Fatal(err)
	}
	_ = srv.PutVault("bob", "BOB_KEY", "", []vault.Binding{{Kind: "binary", Target: "git"}}, []byte("ct-bob"))
	rows, err := srv.ListVault("alice")
	if err != nil {
		t.Fatalf("ListVault: %v", err)
	}
	if len(rows) != 2 || rows[0].Name != "EXA" || rows[1].Name != "GH_PAT" {
		t.Fatalf("ListVault = %v, want alice's two rows sorted", namesOf(rows))
	}

	// The MULTI-ENTRY allowlist round-trips (v3.1: a key may list
	// several targets; use requires any one — the check is the vault
	// package's, the store just round-trips the array).
	if err := srv.PutVault("alice", "SVC", "a service", []vault.Binding{
		{Kind: "binary", Target: "exa-cli"},
		{Kind: "domain", Target: "api.exa.ai"},
		{Kind: "service", Target: "exa", Targets: []string{"api.exa.ai", "exa-cli"}},
	}, []byte("ct-3")); err != nil {
		t.Fatalf("PutVault (multi): %v", err)
	}
	s, err := srv.GetVault("alice", "SVC")
	if err != nil {
		t.Fatalf("GetVault (multi): %v", err)
	}
	if len(s.Bindings) != 3 || s.Bindings[2].Kind != "service" || len(s.Bindings[2].Targets) != 2 || s.Bindings[2].Targets[0] != "api.exa.ai" || s.Bindings[2].Targets[1] != "exa-cli" {
		t.Fatalf("multi bindings = %+v, want the three entries with the service surfaces", s.Bindings)
	}
	// The legacy columns carry the FIRST binding (frozen, inspection).
	if s.Kind != "binary" || s.Target != "exa-cli" {
		t.Fatalf("legacy columns = %q/%q, want the first binding", s.Kind, s.Target)
	}

	// Rotation: the value is replaced, the row's counters survive, and
	// the allowlist rotates with the save.
	_ = srv.TouchVaultUse("alice", "GH_PAT")
	created := r.CreatedAt
	if err := srv.PutVault("alice", "GH_PAT", "GitHub PAT (rotated)", []vault.Binding{{Kind: "binary", Target: "gh"}, {Kind: "domain", Target: "api.github.com"}}, []byte("ct-1-rotated")); err != nil {
		t.Fatalf("PutVault (rotate): %v", err)
	}
	rot, err := srv.GetVault("alice", "GH_PAT")
	if err != nil {
		t.Fatalf("GetVault (rotated): %v", err)
	}
	if string(rot.Value) != "ct-1-rotated" || rot.UsedCount != 1 || rot.CreatedAt != created || len(rot.Bindings) != 2 {
		t.Fatalf("rotated row = %+v, want new value + rotated allowlist, kept counter + created_at", rot)
	}
	if rot.UpdatedAt == "" || rot.UpdatedAt < created {
		t.Fatalf("rotated row: updated_at = %q must be set + not before created_at %q", rot.UpdatedAt, created)
	}

	// The use counters.
	_ = srv.TouchVaultUse("alice", "GH_PAT")
	rot, _ = srv.GetVault("alice", "GH_PAT")
	if rot.UsedCount != 2 || rot.LastUsedAt == "" {
		t.Fatalf("counters = %d/%q, want 2 + a last-used stamp", rot.UsedCount, rot.LastUsedAt)
	}

	// The audit trail (append-only, newest first, capped).
	for i, n := range []string{"GH_PAT", "EXA", "SVC"} {
		if err := srv.LogVaultAccess("alice", n, "cron:job1", "cmd="+string('a'+byte(i))); err != nil {
			t.Fatalf("LogVaultAccess(%d): %v", i, err)
		}
	}
	acc, err := srv.ListVaultAccess("alice", 0)
	if err != nil {
		t.Fatalf("ListVaultAccess: %v", err)
	}
	if len(acc) != 3 || acc[0].Name != "SVC" || acc[2].Name != "GH_PAT" {
		t.Fatalf("access = %+v, want 3 rows newest-first", acc)
	}
	if acc[0].Conversation != "cron:job1" {
		t.Fatalf("access conversation = %q, want the cron stamp", acc[0].Conversation)
	}

	// Delete (the user's button + the agent's vault_delete).
	if err := srv.DeleteVault("alice", "EXA"); err != nil {
		t.Fatalf("DeleteVault: %v", err)
	}
	if _, err := srv.GetVault("alice", "EXA"); !errors.Is(err, ErrVaultNotFound) {
		t.Fatalf("GetVault after delete = %v, want ErrVaultNotFound", err)
	}
	if err := srv.DeleteVault("alice", "EXA"); !errors.Is(err, ErrVaultNotFound) {
		t.Fatalf("double delete = %v, want ErrVaultNotFound", err)
	}
	// The audit trail survives a delete (the history of a removed
	// entry is still the owner's to read).
	acc, _ = srv.ListVaultAccess("alice", 0)
	if len(acc) != 3 {
		t.Fatalf("access after delete = %d rows, want the 3 (the audit survives)", len(acc))
	}
}

// TestVaultAccessCap pins the audit read's cap (an audit trail, not a
// data channel: the read is bounded, the append is not).
func TestVaultAccessCap(t *testing.T) {
	srv := openVaultStore(t)
	_ = srv.PutVault("alice", "K", "", []vault.Binding{{Kind: "binary", Target: "git"}}, []byte("ct"))
	for i := 0; i < 10; i++ {
		_ = srv.LogVaultAccess("alice", "K", "", "d")
	}
	rows, err := srv.ListVaultAccess("alice", 5)
	if err != nil {
		t.Fatalf("ListVaultAccess: %v", err)
	}
	if len(rows) != 5 {
		t.Fatalf("capped read = %d rows, want 5", len(rows))
	}
	// An out-of-range cap falls back to the default (never unbounded).
	rows, err = srv.ListVaultAccess("alice", 10000)
	if err != nil {
		t.Fatalf("ListVaultAccess (default): %v", err)
	}
	if len(rows) != 10 {
		t.Fatalf("default read = %d rows, want all 10 (under the cap)", len(rows))
	}
}

// TestVaultBindingsMigrationBackfill is the v7 migration's contract: a
// pre-v3.1 database (schema v6, rows written with the legacy
// kind/target/targets triple) opens clean and every row's triple is
// wrapped into a one-entry bindings array — INCLUDING the backslash
// escaping (a Windows program path as a binary target is legal per the
// write-time charset, and the backslash is JSON's escape character).
func TestVaultBindingsMigrationBackfill(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", sqliteDSN(filepath.Join(dir, "server.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Stop the migration at v6 (the pre-v3.1 schema — no bindings
	// column yet).
	if err := migrateSchema(db, serverSchema, serverMigrations[:len(serverMigrations)-1], "server.db"); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO users (handle, display_name, role, status, created_at) VALUES ('alice','Alice','user','active','2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	// The v6 write shape: the flat triple. The binary target carries a
	// backslash (the escape edge); the service row carries its
	// surfaces' JSON array.
	_, err = db.Exec(`INSERT INTO vault_entries (handle, name, label, kind, target, targets, value, created_at, updated_at) VALUES
('alice','GIT','Git for Windows','binary','C:\git\cmd\git.exe','[]','ct-git','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'),
('alice','EXA','Exa key','domain','api.exa.ai','[]','ct-exa','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'),
('alice','SVC','a service','service','exa','["api.exa.ai","exa-cli"]','ct-svc','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	// Reopen through the store: the v7 migration (add column +
	// backfill) runs.
	srv := &ServerStore{db: db, dir: dir}
	if err := srv.migrate(); err != nil {
		t.Fatalf("migrate (v7): %v", err)
	}

	g, err := srv.GetVault("alice", "GIT")
	if err != nil {
		t.Fatalf("GetVault(GIT): %v", err)
	}
	if len(g.Bindings) != 1 || g.Bindings[0].Kind != "binary" || g.Bindings[0].Target != `C:\git\cmd\git.exe` {
		t.Fatalf("backfilled GIT bindings = %+v, want the one binary binding with the escaped path intact", g.Bindings)
	}
	e, err := srv.GetVault("alice", "EXA")
	if err != nil {
		t.Fatalf("GetVault(EXA): %v", err)
	}
	if len(e.Bindings) != 1 || e.Bindings[0].Kind != "domain" || e.Bindings[0].Target != "api.exa.ai" {
		t.Fatalf("backfilled EXA bindings = %+v, want the one domain binding", e.Bindings)
	}
	s, err := srv.GetVault("alice", "SVC")
	if err != nil {
		t.Fatalf("GetVault(SVC): %v", err)
	}
	if len(s.Bindings) != 1 || s.Bindings[0].Kind != "service" || s.Bindings[0].Target != "exa" ||
		len(s.Bindings[0].Targets) != 2 || s.Bindings[0].Targets[0] != "api.exa.ai" || s.Bindings[0].Targets[1] != "exa-cli" {
		t.Fatalf("backfilled SVC bindings = %+v, want the one service binding with its surfaces", s.Bindings)
	}
	// The values survive the migration untouched.
	if string(g.Value) != "ct-git" || string(e.Value) != "ct-exa" || string(s.Value) != "ct-svc" {
		t.Fatalf("values after migration = %q/%q/%q, want them untouched", g.Value, e.Value, s.Value)
	}
}

func namesOf(rows []*VaultRow) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Name)
	}
	return out
}
