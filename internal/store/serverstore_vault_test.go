package store

// The credential vault's store contract (server store migration v6 —
// the design log's CREDENTIAL VAULT): CRUD on the user's entries
// (ciphertext in, ciphertext out — the store never decrypts), rotation
// (a re-save replaces the value, keeps created_at, moves updated_at),
// the use counters, and the audit trail (append-only, newest-first,
// capped).

import (
	"errors"
	"testing"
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
	// opaque to it).
	if err := srv.PutVault("alice", "GH_PAT", "GitHub PAT", "binary", "gh", nil, []byte("ct-1")); err != nil {
		t.Fatalf("PutVault: %v", err)
	}
	if err := srv.PutVault("alice", "EXA", "Exa key", "domain", "api.exa.ai", nil, []byte("ct-2")); err != nil {
		t.Fatalf("PutVault: %v", err)
	}
	r, err := srv.GetVault("alice", "GH_PAT")
	if err != nil {
		t.Fatalf("GetVault: %v", err)
	}
	if r.Label != "GitHub PAT" || r.Kind != "binary" || r.Target != "gh" || string(r.Value) != "ct-1" {
		t.Fatalf("row = %+v, want the round-tripped fields", r)
	}

	// List (sorted by name; both rows, no other user's rows leak in).
	if _, err := srv.CreateUser("bob", "Bob", "user"); err != nil {
		t.Fatal(err)
	}
	_ = srv.PutVault("bob", "BOB_KEY", "", "binary", "git", nil, []byte("ct-bob"))
	rows, err := srv.ListVault("alice")
	if err != nil {
		t.Fatalf("ListVault: %v", err)
	}
	if len(rows) != 2 || rows[0].Name != "EXA" || rows[1].Name != "GH_PAT" {
		t.Fatalf("ListVault = %v, want alice's two rows sorted", namesOf(rows))
	}

	// The targets column round-trips (the service's surfaces).
	if err := srv.PutVault("alice", "SVC", "a service", "service", "exa", []string{"api.exa.ai", "exa-cli"}, []byte("ct-3")); err != nil {
		t.Fatalf("PutVault (service): %v", err)
	}
	s, err := srv.GetVault("alice", "SVC")
	if err != nil {
		t.Fatalf("GetVault (service): %v", err)
	}
	if len(s.Targets) != 2 || s.Targets[0] != "api.exa.ai" || s.Targets[1] != "exa-cli" {
		t.Fatalf("service targets = %v, want the two surfaces", s.Targets)
	}

	// Rotation: the value is replaced, the row's counters survive.
	_ = srv.TouchVaultUse("alice", "GH_PAT")
	created := r.CreatedAt
	if err := srv.PutVault("alice", "GH_PAT", "GitHub PAT (rotated)", "binary", "gh", nil, []byte("ct-1-rotated")); err != nil {
		t.Fatalf("PutVault (rotate): %v", err)
	}
	rot, err := srv.GetVault("alice", "GH_PAT")
	if err != nil {
		t.Fatalf("GetVault (rotated): %v", err)
	}
	if string(rot.Value) != "ct-1-rotated" || rot.UsedCount != 1 || rot.CreatedAt != created {
		t.Fatalf("rotated row = %+v, want new value, kept counter + created_at", rot)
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
	_ = srv.PutVault("alice", "K", "", "binary", "git", nil, []byte("ct"))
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

func namesOf(rows []*VaultRow) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Name)
	}
	return out
}
