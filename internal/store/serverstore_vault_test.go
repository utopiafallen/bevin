package store

// The credential vault's store contract (server store migrations
// v6–v7, the v9 drop of the v6 audit table):
// CRUD on the user's entries
// (ciphertext in, ciphertext out — the store never decrypts), rotation
// (a re-save replaces the value, keeps created_at, moves updated_at),
// the multi-entry allowlist (v7: the bindings column — one or more
// targets, any one suffices at substitution time), the v7 backfill
// (a pre-v3.1 row's legacy triple wraps into a one-entry array), the
// use counters, and the v9 drop (a pre-v9 file's audit table is gone
// on open).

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
}

// TestVaultAccessMigrationDrop pins the v9 drop: a pre-v9 server.db
// (v1..v8 — the vault_access table, with rows) opens clean and the
// table is gone (its endpoint is retired; the egress trail's vault
// lane carries the substitution, the entry's counter stays).
func TestVaultAccessMigrationDrop(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", sqliteDSN(filepath.Join(dir, "server.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Stop the migration at v8 (the pre-v9 schema — the table exists).
	if err := migrateSchema(db, serverSchema, migrationsThrough(8), "server.db"); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO users (handle, display_name, role, status, created_at) VALUES ('alice','Alice','user','active','2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO vault_access (ts, handle, name, conversation, detail) VALUES ('2026-01-01T00:00:00Z','alice','GH_PAT','cron:job1','cmd=deadbeef')`)
	if err != nil {
		t.Fatal(err)
	}
	// Reopen through the store: the v9 migration (the drop) runs.
	srv := &ServerStore{db: db, dir: dir}
	if err := srv.migrate(); err != nil {
		t.Fatalf("migrate (v9): %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_list WHERE name = 'vault_access'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("vault_access still present after v9 (table rows: %d)", n)
	}
	// The entries table (and its counters) survive the drop.
	var m int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_list WHERE name = 'vault_entries'`).Scan(&m); err != nil {
		t.Fatal(err)
	}
	if m != 1 {
		t.Fatal("vault_entries table missing (the drop is the access table only)")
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
	if err := migrateSchema(db, serverSchema, migrationsThrough(6), "server.db"); err != nil {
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
