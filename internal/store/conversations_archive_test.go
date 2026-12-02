package store

import (
	"testing"
)

// TestConversationArchive — the chat list's archive (the design log's CHAT
// ARCHIVE section): closing a conversation stamps archived_at, restoring
// clears it, and archiving is visibility only (the messages, and the rest
// of the row, are untouched). Unknown conversations are ErrNotFound.
func TestConversationArchive(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("closable", "m1")
	if err != nil {
		t.Fatal(err)
	}
	// A new conversation is active (no stamp).
	c0, err := s.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c0.ArchivedAt != nil {
		t.Fatalf("new conversation ArchivedAt = %v, want nil", *c0.ArchivedAt)
	}
	// The messages survive the archive either way (they are the history
	// only a DELETE destroys).
	if _, err := s.AppendMessage(c.ID, "user", "first words", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(c.ID, "assistant", "first reply", "", "", ptrStr("m1")); err != nil {
		t.Fatal(err)
	}
	// Close it: the stamp lands and is a timestamp, not a flag.
	if err := s.SetConversationArchived(c.ID, true); err != nil {
		t.Fatal(err)
	}
	c1, err := s.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c1.ArchivedAt == nil || *c1.ArchivedAt == "" {
		t.Fatalf("archived conversation ArchivedAt = %v, want a timestamp", c1.ArchivedAt)
	}
	// Visibility only: the messages are intact.
	msgs, err := s.ListMessages(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("messages after archive = %d, want 2", len(msgs))
	}
	// Re-archiving is idempotent-ish (the stamp is re-stamped).
	if err := s.SetConversationArchived(c.ID, true); err != nil {
		t.Fatal(err)
	}
	// Restore: the stamp clears.
	if err := s.SetConversationArchived(c.ID, false); err != nil {
		t.Fatal(err)
	}
	c2, err := s.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c2.ArchivedAt != nil {
		t.Fatalf("restored conversation ArchivedAt = %v, want nil", *c2.ArchivedAt)
	}
	// The list rows carry the stamp (the UI splits the sections on it).
	if err := s.SetConversationArchived(c.ID, true); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListConversations()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ArchivedAt == nil {
		t.Fatalf("list = %+v, want one archived row", list)
	}
	// Unknown conversation: ErrNotFound on both sides.
	if err := s.SetConversationArchived("nope", true); err != ErrNotFound {
		t.Fatalf("archive unknown = %v, want ErrNotFound", err)
	}
	if err := s.SetConversationArchived("nope", false); err != ErrNotFound {
		t.Fatalf("restore unknown = %v, want ErrNotFound", err)
	}
}

// TestConversationStats — the chat list's row metadata (the per-row
// message count + unread watermark) in one batch: only the displayable
// roles (user/assistant/summary) count, a conversation without display
// rows is absent from the batch (its watermark stays -1), and the
// single-conversation path agrees with the batch.
func TestConversationStats(t *testing.T) {
	s := openTestStore(t)
	withMsgs, err := s.CreateConversation("busy", "m1")
	if err != nil {
		t.Fatal(err)
	}
	quiet, err := s.CreateConversation("quiet", "m1")
	if err != nil {
		t.Fatal(err)
	}
	// Busy: user + assistant displayable, a check-in row (non-displayable,
	// but it DOES occupy a seq — the watermark is the displayable max, not
	// the raw max).
	if _, err := s.AppendMessage(withMsgs.ID, "user", "q one", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(withMsgs.ID, "checkin", "not displayable", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(withMsgs.ID, "assistant", "a one", "", "", ptrStr("m1")); err != nil {
		t.Fatal(err)
	}
	// Quiet: a raw check-in row only (displayable count 0).
	if _, err := s.AppendMessage(quiet.ID, "checkin", "raw row", "", "", nil); err != nil {
		t.Fatal(err)
	}
	batch, err := s.ConversationStats()
	if err != nil {
		t.Fatal(err)
	}
	st, ok := batch[withMsgs.ID]
	if !ok || st.MessageCount != 2 || st.MaxDisplaySeq != 2 {
		t.Fatalf("busy stats = %+v (present %v), want {2 2}", st, ok)
	}
	// A conversation WITHOUT displayable rows never appears in the batch
	// (the GROUP BY has no matching message for it) — the caller keeps
	// its -1 watermark.
	if _, ok := batch[quiet.ID]; ok {
		t.Fatalf("quiet conversation present in the batch: %+v, want absent", batch[quiet.ID])
	}
	// The single path: same numbers for the busy one...
	one, err := s.ConversationStatsFor(withMsgs.ID)
	if err != nil {
		t.Fatal(err)
	}
	if one.MessageCount != 2 || one.MaxDisplaySeq != 2 {
		t.Fatalf("single busy stats = %+v, want {2 2}", one)
	}
	// ...and the empty watermark (-1, not 0) for a conversation with no
	// display rows at all.
	empty, err := s.CreateConversation("empty", "m1")
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.ConversationStatsFor(empty.ID)
	if err != nil {
		t.Fatal(err)
	}
	if e.MessageCount != 0 || e.MaxDisplaySeq != -1 {
		t.Fatalf("empty stats = %+v, want {0 -1}", e)
	}
}
