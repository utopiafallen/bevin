package store

import (
	"testing"
)

// LegacyTaskOpeningMessageIDs: before the roleTask change, a task's
// boilerplate opening was persisted as a user row and indexed — the
// relevance nudge's self-match source. The sweep (the agent's boot
// sweep) needs exactly those ids to delete the vector points. Rows that
// merely QUOTE the boilerplate (an assistant reply), and ordinary user
// rows, never match.
func TestLegacyTaskOpeningMessageIDs(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("task: skill curation", "m1")
	if err != nil {
		t.Fatal(err)
	}
	legacy1, err := s.AppendMessage(c.ID, "user", "You are working a background task to completion.\n\nTask: t\nReview the day's conversations.\n\nWork it with your normal tools.", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(c.ID, "user", "how do I deploy the payment service today", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(c.ID, "assistant", "You are working a background task to completion. (quoted in a reply — not an opening)", "", "", nil); err != nil {
		t.Fatal(err)
	}
	ids, err := s.LegacyTaskOpeningMessageIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != legacy1.ID {
		t.Fatalf("ids = %v, want only the legacy opening row %d (the ordinary user row and the assistant row quoting the boilerplate stay)", ids, legacy1.ID)
	}
	// Empty store (a fresh conversation's store): nothing, no error.
	s2 := openTestStore(t)
	ids2, err := s2.LegacyTaskOpeningMessageIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids2) != 0 {
		t.Fatalf("ids = %v, want none (no messages)", ids2)
	}
}
