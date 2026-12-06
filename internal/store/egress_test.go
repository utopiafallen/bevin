package store

import (
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// TestEgressEventsCoversAppendAndList exercises the audit trail's store
// seam end to end: append, list with the since filter, the newest-first
// ordering, and the limit. (The migration itself rides every store
// test that opens a fresh db — OpenUser runs migrateSchema.)
func TestEgressEventsCoversAppendAndList(t *testing.T) {
	us, err := OpenUser(filepath.Join(t.TempDir(), "u"))
	if err != nil {
		t.Fatal(err)
	}
	defer us.Close()
	// A row predating the since window (the audit page's "last 7 days"
	// default must not pull it in).
	old := time.Now().Add(-30 * 24 * time.Hour)
	if err := us.AppendEgressEvent(EgressEvent{ConvID: "c1", Lane: "exec", Kind: KindDeclared, Host: "old.example", Detail: "predates window", CreatedAt: old}); err != nil {
		t.Fatalf("append old: %v", err)
	}
	now := time.Now()
	if err := us.AppendEgressEvent(EgressEvent{ConvID: "c1", Lane: "browser", Kind: KindObserved, Host: "api.example.com", Detail: "GET https://api.example.com/x"}); err != nil {
		t.Fatalf("append 1: %v", err)
	}
	if err := us.AppendEgressEvent(EgressEvent{ConvID: "c2", Lane: "mail", Kind: KindObserved, Host: "example.org", Detail: "to: a@example.org"}); err != nil {
		t.Fatalf("append 2: %v", err)
	}
	// The since window excludes the 30-day-old row and includes the rest.
	evs, err := us.ListEgressEvents(now.Add(-time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 {
		t.Fatalf("want 2 rows since the window, got %d", len(evs))
	}
	// Newest first: the mail row (appended last) leads.
	if evs[0].Lane != "mail" || evs[1].Lane != "browser" {
		t.Fatalf("wrong order: %q then %q", evs[0].Lane, evs[1].Lane)
	}
	if evs[0].ID <= evs[1].ID {
		t.Fatalf("ids not descending: %d then %d", evs[0].ID, evs[1].ID)
	}
	// The limit bounds the list.
	if evs, err := us.ListEgressEvents(time.Time{}, 1); err != nil {
		t.Fatal(err)
	} else if len(evs) != 1 {
		t.Fatalf("want 1 row with limit 1, got %d", len(evs))
	}
	// The kind column enforces its domain (the UI labels on it).
	if err := us.AppendEgressEvent(EgressEvent{ConvID: "c1", Lane: "exec", Kind: "sneaky"}); err == nil {
		t.Fatal("a kind outside observed|declared must be refused by the CHECK constraint")
	}
	// A zero CreatedAt stamps now (the lane hooks leave it to the store).
	var ts string
	if err := us.db.QueryRow(`SELECT created_at FROM egress_events WHERE detail = 'predates window'`).Scan(&ts); err != nil {
		t.Fatal(err)
	}
	if ts == "" {
		t.Fatal("created_at must be populated")
	}
}

// TestEgressEventsFilters exercises the audit page's filter axes (the
// design log's AUDIT step 4): lane, kind, conversation — each alone and
// combined — over the same rows as the list test.
func TestEgressEventsFilters(t *testing.T) {
	us, err := OpenUser(filepath.Join(t.TempDir(), "u"))
	if err != nil {
		t.Fatal(err)
	}
	defer us.Close()
	rows := []EgressEvent{
		{ConvID: "c1", Lane: "exec", Kind: KindDeclared, Host: "git.example.com"},
		{ConvID: "c1", Lane: "browser", Kind: KindObserved, Host: "api.example.com"},
		{ConvID: "c2", Lane: "mail", Kind: KindObserved, Host: "example.org"},
		{ConvID: "c2", Lane: "pty", Kind: KindDeclared, Host: "10.0.0.5"},
	}
	for _, ev := range rows {
		if err := us.AppendEgressEvent(ev); err != nil {
			t.Fatalf("append %s/%s: %v", ev.Lane, ev.Host, err)
		}
	}
	check := func(name string, f EgressFilter, wantLanes []string) {
		t.Helper()
		evs, err := us.ListEgressEventsFiltered(f)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(evs) != len(wantLanes) {
			t.Fatalf("%s: got %d rows, want %d: %+v", name, len(evs), len(wantLanes), evs)
		}
		for i, want := range wantLanes {
			if evs[i].Lane != want {
				t.Fatalf("%s: row %d lane = %q, want %q (newest first)", name, i, evs[i].Lane, want)
			}
		}
	}
	check("lane=exec", EgressFilter{Lane: "exec"}, []string{"exec"})
	check("kind=declared", EgressFilter{Kind: KindDeclared}, []string{"pty", "exec"})
	check("conv=c2", EgressFilter{ConvID: "c2"}, []string{"pty", "mail"})
	check("lane+kind", EgressFilter{Lane: "exec", Kind: KindDeclared}, []string{"exec"})
	check("conv+kind", EgressFilter{ConvID: "c1", Kind: KindObserved}, []string{"browser"})
	check("limit over filter", EgressFilter{Kind: KindObserved, Limit: 1}, []string{"mail"})
}
