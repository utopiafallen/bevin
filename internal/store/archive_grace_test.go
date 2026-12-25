package store

import (
	"testing"
	"time"
)

// TestArchivedPastGrace — the deferred archive purge's work list:
// archived past the cutoff and not yet purged for this period. A
// recent archive, an active conversation, and a purged one are all
// excluded; re-archiving (re-stamping archived_at) re-arms the purge.
func TestArchivedPastGrace(t *testing.T) {
	s := openTestStore(t)
	mk := func(title string) string {
		t.Helper()
		c, err := s.CreateConversation(title, "m1")
		if err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	old, recent, active := mk("old"), mk("recent"), mk("active")
	for _, id := range []string{old, recent} {
		if err := s.SetConversationArchived(id, true); err != nil {
			t.Fatal(err)
		}
	}
	// Backdate the old archive by 15 days, the recent one by 1 day.
	backdate := func(id string, d time.Duration) {
		t.Helper()
		at := time.Now().UTC().Add(-d).Format(time.RFC3339Nano)
		if _, err := s.db.Exec(`UPDATE conversations SET archived_at = ? WHERE id = ?`, at, id); err != nil {
			t.Fatal(err)
		}
	}
	backdate(old, 15*24*time.Hour)
	backdate(recent, 24*time.Hour)

	due, err := s.ArchivedPastGrace(time.Now().UTC().Add(-14 * 24 * time.Hour).Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].ID != old {
		t.Fatalf("due = %+v, want only the 15-day-old archive", due)
	}

	// Purging marks the period done — a second listing drops it.
	cur, err := s.GetConversation(old)
	if err != nil {
		t.Fatal(err)
	}
	if cur.ArchivedAt == nil {
		t.Fatal("archived row lost its stamp")
	}
	if err := s.MarkKVCachePurged(old, *cur.ArchivedAt); err != nil {
		t.Fatal(err)
	}
	due, err = s.ArchivedPastGrace(time.Now().UTC().Add(-14 * 24 * time.Hour).Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 {
		t.Fatalf("due after purge = %+v, want none", due)
	}

	// Re-archiving re-stamps archived_at (now — later than the purge
	// stamp), re-arming the purge for the new period. With a cutoff
	// just past it, the row is due again.
	if err := s.SetConversationArchived(old, true); err != nil {
		t.Fatal(err)
	}
	due, err = s.ArchivedPastGrace(time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 2 {
		t.Fatalf("due after re-archive = %+v (ids: old=%s recent=%s active=%s), want both archived rows", due, old, recent, active)
	}
	foundOld := false
	for _, c := range due {
		if c.ID == old {
			foundOld = true
		}
	}
	if !foundOld {
		t.Fatalf("due after re-archive = %+v, want the re-armed old archive", due)
	}
	_ = active // the active conversation was never in any listing
}
