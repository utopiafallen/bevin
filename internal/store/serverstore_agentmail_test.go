package store

import "testing"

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
