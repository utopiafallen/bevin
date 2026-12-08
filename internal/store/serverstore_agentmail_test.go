package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// TestSetAgentMailIdentityErrorUpserts pins the failure visibility: a
// user whose FIRST pass fails has no identity row — an error recorded
// nowhere is invisible (the admin's mailbox list is the provisioning
// dashboard). The error write therefore creates the row (placeholder
// address, no credentials), a second user's error row cannot collide
// with the first (the UNIQUE address constraint), and an existing row
// keeps its real identity — only last_error moves.
func TestSetAgentMailIdentityErrorUpserts(t *testing.T) {
	dir := t.TempDir()
	srv, err := OpenServer(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	for _, h := range []string{"admin", "one", "two"} {
		if _, err := srv.CreateUser(h, h, "pw"); err != nil {
			t.Fatal(err)
		}
	}

	// A fresh user: the error CREATES the row.
	if err := srv.SetAgentMailIdentityError("one", "boom"); err != nil {
		t.Fatal(err)
	}
	id, err := srv.GetAgentMailIdentity("one")
	if err != nil {
		t.Fatal(err)
	}
	if id == nil {
		t.Fatal("expected an error-only row for 'one'")
	}
	if id.Address != UnprovisionedAddress("one") {
		t.Errorf("address = %q, want the %q placeholder", id.Address, UnprovisionedAddress("one"))
	}
	if id.SmtpPass != "" || id.ImapPass != "" {
		t.Errorf("row = %+v, want no credentials", id)
	}
	if id.LastError != "boom" {
		t.Errorf("last_error = %q, want %q", id.LastError, "boom")
	}

	// A second user's error row must not collide with the first (the
	// UNIQUE address constraint — the placeholder is per-handle).
	if err := srv.SetAgentMailIdentityError("two", "bang"); err != nil {
		t.Fatalf("second user's error row: %v", err)
	}

	// An existing row: the error must not touch credentials or address.
	good := &AgentMailIdentity{
		Handle: "two", Address: "bevin-two@bevin.example.com",
		SmtpPass: "sp", ImapPass: "ip", CreatedAt: "2026-12-05T00:00:00Z",
	}
	if err := srv.PutAgentMailIdentity(good); err != nil {
		t.Fatal(err)
	}
	if err := srv.SetAgentMailIdentityError("two", "later failure"); err != nil {
		t.Fatal(err)
	}
	id, err = srv.GetAgentMailIdentity("two")
	if err != nil {
		t.Fatal(err)
	}
	if id.Address != "bevin-two@bevin.example.com" || id.SmtpPass != "sp" || id.ImapPass != "ip" {
		t.Errorf("row = %+v, want the real identity kept", id)
	}
	if id.LastError != "later failure" {
		t.Errorf("last_error = %q, want %q", id.LastError, "later failure")
	}
}

// TestSetAgentMailInboundTwoWatermarks pins the v8 semantics: the READ
// mark advances over everything fetched, the PROCESSED mark only over
// what bevin acted on (routed, or definitively skipped — a routing miss
// must NOT advance it, that is what keeps the message in the chase
// window). Both are monotonic (a pass that saw less never rolls state
// back); a healthy pass clears the receive error, a failed pass keeps
// the marks and records the note.
func TestSetAgentMailInboundTwoWatermarks(t *testing.T) {
	dir := t.TempDir()
	srv, err := OpenServer(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if _, err := srv.CreateUser("one", "one", "user"); err != nil {
		t.Fatal(err)
	}
	good := &AgentMailIdentity{
		Handle: "one", Address: "bevin-one@bevin.example.com",
		SmtpPass: "sp", ImapPass: "ip", CreatedAt: "2026-12-07T00:00:00Z",
	}
	if err := srv.PutAgentMailIdentity(good); err != nil {
		t.Fatal(err)
	}
	get := func() *AgentMailIdentity {
		id, err := srv.GetAgentMailIdentity("one")
		if err != nil || id == nil {
			t.Fatal(err)
		}
		return id
	}

	// A healthy pass that fetched UIDs 1..5 and routed 3 of them (UIDs
	// 4 and 5 missed routing — they stay in the chase window): the read
	// mark goes to 5, the processed mark only to 3.
	if err := srv.SetAgentMailInbound("one", 5, 3, "2026-12-07T01:00:00Z", ""); err != nil {
		t.Fatal(err)
	}
	id := get()
	if id.ImapLastUID != 5 || id.ImapLastProcessedUID != 3 {
		t.Fatalf("marks = %d/%d, want 5/3", id.ImapLastUID, id.ImapLastProcessedUID)
	}
	if id.LastInboundAt != "2026-12-07T01:00:00Z" {
		t.Errorf("last_inbound_at = %q", id.LastInboundAt)
	}

	// Monotonic: a pass that saw less must not roll either mark back.
	if err := srv.SetAgentMailInbound("one", 2, 2, "", "relay refused"); err != nil {
		t.Fatal(err)
	}
	id = get()
	if id.ImapLastUID != 5 || id.ImapLastProcessedUID != 3 {
		t.Fatalf("marks after a smaller pass = %d/%d, want 5/3 (monotonic)", id.ImapLastUID, id.ImapLastProcessedUID)
	}
	if id.LastInboundAt != "2026-12-07T01:00:00Z" {
		t.Errorf("last_inbound_at must be preserved when no mail routed: %q", id.LastInboundAt)
	}
	if id.LastReceiveError != "relay refused" {
		t.Errorf("last_receive_error = %q, want the recorded failure", id.LastReceiveError)
	}

	// A later pass where the chase window paid off: the previously
	// missed UID 4 now routes (the read mark advances to 6, the
	// processed mark jumps to 4 — above its old value, below the read
	// mark: UID 6 still sits in the window).
	if err := srv.SetAgentMailInbound("one", 6, 4, "2026-12-07T02:00:00Z", ""); err != nil {
		t.Fatal(err)
	}
	id = get()
	if id.ImapLastUID != 6 || id.ImapLastProcessedUID != 4 {
		t.Fatalf("marks = %d/%d, want 6/4", id.ImapLastUID, id.ImapLastProcessedUID)
	}
	if id.LastReceiveError != "" {
		t.Errorf("a healthy pass must clear the receive error: %q", id.LastReceiveError)
	}
}

// TestServerStoreMigrationV8Backfill pins the upgrade path: a pre-v8
// server.db (v1..v7, the old single watermark) with a mailbox that has
// read state opens under the v8 migration with NO divergence —
// processed is backfilled from read (history is known-handled; chasing
// it would re-wake every old message).
func TestServerStoreMigrationV8Backfill(t *testing.T) {
	dir := t.TempDir()
	// Phase 1: an old build (v1..v7) writes its state.
	db, err := sql.Open("sqlite", sqliteDSN(filepath.Join(dir, "server.db")))
	if err != nil {
		t.Fatal(err)
	}
	// Stop the migration at v7 (the pre-v8 schema — one watermark).
	if err := migrateSchema(db, serverSchema, serverMigrations[:len(serverMigrations)-1], "server.db"); err != nil {
		t.Fatalf("migrate to v7: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO users (handle, display_name, role, status, created_at) VALUES ('one', 'one', 'user', 'active', '2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO agent_mail_identities (handle, address, display_name, smtp_pass, imap_pass, created_at, last_mail_at, last_error, imap_last_uid, last_inbound_at, last_receive_error)
		VALUES ('one', 'bevin-one@bevin.example.com', '', 'sp', 'ip', '2026-12-01T00:00:00Z', '', '', 42, '', '')`); err != nil {
		t.Fatalf("seed pre-v8 row: %v", err)
	}
	// Phase 2: reopen through the store — the v8 migration (add
	// column + backfill) runs.
	srv := &ServerStore{db: db, dir: dir}
	if err := srv.migrate(); err != nil {
		t.Fatalf("migrate (v8): %v", err)
	}
	defer srv.Close()
	id, err := srv.GetAgentMailIdentity("one")
	if err != nil || id == nil {
		t.Fatal(err)
	}
	if id.ImapLastUID != 42 {
		t.Errorf("read mark = %d, want 42 (preserved)", id.ImapLastUID)
	}
	if id.ImapLastProcessedUID != 42 {
		t.Errorf("processed mark = %d, want 42 (backfilled from read — no divergence on upgrade)", id.ImapLastProcessedUID)
	}
}

// TestAgentMailSeenDedupe pins the re-fetch idempotency table: a
// processed message is seen (a re-fetch of it must not wake again), a
// different message is not, and the per-handle trim bounds the table
// (2000 rows — a dedupe window, not an archive).
func TestAgentMailSeenDedupe(t *testing.T) {
	dir := t.TempDir()
	srv, err := OpenServer(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if _, err := srv.CreateUser("one", "one", "user"); err != nil {
		t.Fatal(err)
	}

	seen, err := srv.IsAgentMailSeen("one", "<a@x.test>")
	if err != nil {
		t.Fatal(err)
	}
	if seen {
		t.Fatal("a fresh mailbox has no processed messages")
	}
	if err := srv.MarkAgentMailSeen("one", "<a@x.test>", "2026-12-07T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	seen, err = srv.IsAgentMailSeen("one", "<a@x.test>")
	if err != nil {
		t.Fatal(err)
	}
	if !seen {
		t.Fatal("a marked message must be seen (the re-fetch dedupe)")
	}
	// A different id is not seen (the dedupe is exact-match — a relay
	// rewrite wakes once under the new id).
	seen, err = srv.IsAgentMailSeen("one", "<b@x.test>")
	if err != nil {
		t.Fatal(err)
	}
	if seen {
		t.Fatal("a different Message-ID must not be seen")
	}
	// Another user's table is independent.
	seen, err = srv.IsAgentMailSeen("two", "<a@x.test>")
	if err != nil {
		t.Fatal(err)
	}
	if seen {
		t.Fatal("the seen table is per-handle")
	}
	// The trim: marking 2005 messages leaves only the newest 2000.
	for i := 0; i < 2005; i++ {
		if err := srv.MarkAgentMailSeen("one", fmt.Sprintf("<n%d@x.test>", i), "2026-12-07T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := srv.db.QueryRow(`SELECT COUNT(*) FROM agent_mail_seen WHERE handle = 'one'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2000 {
		t.Errorf("the seen table must trim to 2000 per handle (rows=%d)", n)
	}
	// The oldest marked id fell off the window; the newest is seen.
	seen, _ = srv.IsAgentMailSeen("one", "<n0@x.test>")
	if seen {
		t.Error("the oldest row must have been trimmed")
	}
	seen, _ = srv.IsAgentMailSeen("one", "<n2004@x.test>")
	if !seen {
		t.Error("the newest row must be seen")
	}
}
