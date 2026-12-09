package store

import "testing"

// TestDeleteMessage is the 5xx drop-retry's store seam: the broken
// assistant carrier row goes, its P7 tool-call rows go with it (the wire
// can never render the carrier's tool_calls without their results, or the
// results orphaned), the neighbors survive in order, and the freed seq is
// never reused (the display and the sync key on seq values, not
// positions).
func TestDeleteMessage(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("drop", "m1")
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.AppendMessage(c.ID, "user", "before", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	broken, err := s.AppendMessage(c.ID, "assistant", "collapsed mid tool call", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendToolCall(broken.ID, "exec", `{"command":"echo hi"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(c.ID, "user", "after", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMessage(broken.ID); err != nil {
		t.Fatalf("DeleteMessage: %v", err)
	}
	// The row is gone (the record is the drop, not a tombstone).
	if _, err := s.GetMessage(broken.ID); err != ErrNotFound {
		t.Fatalf("GetMessage(deleted) err = %v, want ErrNotFound", err)
	}
	// Its P7 rows cascade with it (a carrier's tool calls never outlive
	// the carrier).
	tcs, err := s.ToolCallsForConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tcs) != 0 {
		t.Fatalf("tool calls after delete = %d, want 0", len(tcs))
	}
	// The neighbors survive, in order (the drop is surgical).
	msgs, err := s.ListMessages(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].ID != before.ID || msgs[1].Content != "after" {
		t.Fatalf("messages after delete = %+v, want before+after", msgs)
	}
	// The freed seq is never reused (the deletion leaves a gap, not a
	// hole the next row falls into).
	next, err := s.AppendMessage(c.ID, "assistant", "next", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.Seq <= before.Seq+1 {
		t.Fatalf("seq reused: next = %d, broken was %d", next.Seq, broken.Seq)
	}
}

// TestDeleteMessageNotFound: deleting an unknown id is a clean ErrNotFound
// (the drop-retry logs a store blip, never a panic).
func TestDeleteMessageNotFound(t *testing.T) {
	s := openTestStore(t)
	if err := s.DeleteMessage(999999); err != ErrNotFound {
		t.Fatalf("DeleteMessage(unknown) err = %v, want ErrNotFound", err)
	}
}
