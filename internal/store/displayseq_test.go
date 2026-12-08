package store

import "testing"

// TestDisplaySeqTracking: MaxDisplaySeq + DisplaySeqsAfter — the
// multi-device done-event's seqs: the displayable rows (user/assistant/
// summary) persisted after a snapshot, in seq order. Checkin rows
// (UI-hidden) never count.
func TestDisplaySeqTracking(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("hello", "m1")
	if err != nil {
		t.Fatal(err)
	}
	// A fresh conversation snapshots -1 (NOT 0 — the seq space starts at
	// 0): a first turn into it must report its seq-0 row, or the client's
	// optimistic rows tag out of alignment and the first send renders the
	// user bubble twice.
	if n, err := s.MaxDisplaySeq(c.ID); err != nil || n != -1 {
		t.Fatalf("empty MaxDisplaySeq = %d, %v (want -1)", n, err)
	}
	u0, err := s.AppendMessage(c.ID, "user", "q1", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.DisplaySeqsAfter(c.ID, -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 || first[0] != u0.Seq || u0.Seq != 0 {
		t.Fatalf("DisplaySeqsAfter(-1) after one row = %v (want [%d], the seq-0 user row)", first, u0.Seq)
	}
	a0, err := s.AppendMessage(c.ID, "assistant", "r1", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// A checkin row (UI-hidden): it takes a seq but is not displayable.
	ck, err := s.AppendMessage(c.ID, "checkin", "note", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	s0, err := s.AppendMessage(c.ID, "summary", "folded", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	if n, err := s.MaxDisplaySeq(c.ID); err != nil || n != s0.Seq {
		t.Fatalf("MaxDisplaySeq = %d, %v (want %d, the summary)", n, err, s0.Seq)
	}
	// The pre-turn snapshot: everything after u0 — the checkin row takes a
	// seq but is not displayable, so it is excluded.
	seqs, err := s.DisplaySeqsAfter(c.ID, u0.Seq)
	if err != nil {
		t.Fatal(err)
	}
	if len(seqs) != 2 || seqs[0] != a0.Seq || seqs[1] != s0.Seq {
		t.Fatalf("DisplaySeqsAfter(%d) = %v, want [%d %d] (the checkin %d excluded)",
			u0.Seq, seqs, a0.Seq, s0.Seq, ck.Seq)
	}
	// A snapshot at the head: the whole displayable history (the checkin
	// row is excluded).
	all, err := s.DisplaySeqsAfter(c.ID, -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0] != u0.Seq || all[1] != a0.Seq || all[2] != s0.Seq {
		t.Fatalf("DisplaySeqsAfter(-1) = %v, want the 3 displayable rows in order", all)
	}
	// Nothing past the tail.
	none, err := s.DisplaySeqsAfter(c.ID, s0.Seq)
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Fatalf("DisplaySeqsAfter(tail) = %v, want empty", none)
	}
}

// TestCheckpointRowExcludedFromDisplayAndSearch pins the checkpoint
// directive row's consumer exclusions: it is BORN PENDING (AppendMessage
// stamps checkpoint_state at insert — the request builder admits it from
// the moment of commit, the boot sweep owns the crash case), it takes a
// seq but is NOT displayable (MaxDisplaySeq / DisplaySeqsAfter skip it,
// like the checkin row — the conversation preview/stats ride these lists),
// and it is NOT FTS-searchable (SearchMessages filters it — the directive
// text is a fixed harness contract, identical in every conversation;
// surfacing it in search results would be machinery, not the user's text).
func TestCheckpointRowExcludedFromDisplayAndSearch(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("hello", "m1")
	if err != nil {
		t.Fatal(err)
	}
	// The user row shares the search word with the directive (the positive
	// control: the exclusion assertion only means something when BOTH
	// match the query).
	u, err := s.AppendMessage(c.ID, "user", "note the checkpoint directive for quasar facts", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	cp, err := s.AppendMessage(c.ID, "checkpoint", "CONTEXT CHECKPOINT — a harness instruction, the only active request", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cp.CheckpointState != CheckpointPending {
		t.Fatalf("checkpoint row CheckpointState = %q, want %q (AppendMessage births it pending)", cp.CheckpointState, CheckpointPending)
	}
	a, err := s.AppendMessage(c.ID, "assistant", "a quasar is a luminous nucleus", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// The displayable lists skip the checkpoint row (like the checkin row).
	if n, err := s.MaxDisplaySeq(c.ID); err != nil || n != a.Seq {
		t.Fatalf("MaxDisplaySeq = %d, %v (want %d — the checkpoint row is not displayable)", n, err, a.Seq)
	}
	seqs, err := s.DisplaySeqsAfter(c.ID, u.Seq)
	if err != nil {
		t.Fatal(err)
	}
	if len(seqs) != 1 || seqs[0] != a.Seq {
		t.Fatalf("DisplaySeqsAfter(%d) = %v, want [%d] (the checkpoint row %d is excluded)", u.Seq, seqs, a.Seq, cp.Seq)
	}
	// The FTS search: the user row matches the word, the directive row does
	// NOT surface.
	msgs, err := s.SearchMessages(`"checkpoint"`, 10)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	sawUser := false
	for _, m := range msgs {
		if m.ID == cp.ID {
			t.Fatal("the checkpoint directive row surfaced in the FTS search (its fixed text is identical in every conversation — machinery, not user text)")
		}
		if m.ID == u.ID {
			sawUser = true
		}
	}
	if !sawUser {
		t.Fatal("the user row did not match the search word (the positive control is missing — the exclusion assertion needs it)")
	}
}
