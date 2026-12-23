package store

import "testing"

// TestAfterDeleteHook: the row-deleted lifecycle hook fires exactly once per
// successful delete, with the deleted row's conversation id and seq, and a
// nil hook (the default for every store the agent did not wire) is a safe
// no-op. A delete of an unknown id returns ErrNotFound and fires nothing.
func TestAfterDeleteHook(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("hello", "m1")
	if err != nil {
		t.Fatal(err)
	}
	var fired []int
	s.AfterDelete = func(convID string, seq int) {
		if convID != c.ID {
			t.Fatalf("hook conv = %q, want %q", convID, c.ID)
		}
		fired = append(fired, seq)
	}
	m1, err := s.AppendMessage(c.ID, "user", "a", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := s.AppendMessage(c.ID, "assistant", "b", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMessage(m1.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMessage(m2.ID); err != nil {
		t.Fatal(err)
	}
	if len(fired) != 2 || fired[0] != m1.Seq || fired[1] != m2.Seq {
		t.Fatalf("fired = %v, want [%d %d]", fired, m1.Seq, m2.Seq)
	}

	// A nil hook is the store default — safe no-op.
	s.AfterDelete = nil
	m3, err := s.AppendMessage(c.ID, "user", "c", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMessage(m3.ID); err != nil {
		t.Fatalf("DeleteMessage (nil hook): %v", err)
	}

	// Unknown id: ErrNotFound, and the hook must not fire.
	s.AfterDelete = func(convID string, seq int) { t.Fatal("hook fired for unknown id") }
	if err := s.DeleteMessage(999999); err != ErrNotFound {
		t.Fatalf("DeleteMessage(unknown) err = %v, want ErrNotFound", err)
	}
}
