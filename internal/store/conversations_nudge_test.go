package store

import (
	"fmt"
	"testing"
)

// TestConversationNudgeSeen — the relevance-nudge dedupe tracker
// (conversations.nudge_seen): a fresh conversation reads empty, appends
// dedupe (a key twice is stored once), appends across calls accumulate,
// Reset clears, and an unknown conversation is ErrNotFound (all three
// methods). The persisted tracker is what makes the nudge delta-only
// across RESTARTS (an in-memory tracker would re-nudge on boot) and
// resets at the next context compaction.
func TestConversationNudgeSeen(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("nudge", "m1")
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetConversationNudgeSeen(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("new conversation tracker = %v, want empty", got)
	}
	if err := s.AddConversationNudgeSeen(c.ID, []string{"file:w:a.md:0", "mem:m1", "file:w:a.md:0"}); err != nil {
		t.Fatalf("Add (dedupe): %v", err)
	}
	got, err = s.GetConversationNudgeSeen(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("tracker after deduped add = %v, want the 2 unique keys", got)
	}
	if got[0] != "file:w:a.md:0" || got[1] != "mem:m1" {
		t.Fatalf("tracker order = %v, want first-seen order", got)
	}
	// A second append: the known key stays once, the new one lands.
	if err := s.AddConversationNudgeSeen(c.ID, []string{"mem:m1", "skill:deploy-sycl"}); err != nil {
		t.Fatalf("Add (accumulate): %v", err)
	}
	got, err = s.GetConversationNudgeSeen(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[2] != "skill:deploy-sycl" {
		t.Fatalf("tracker after accumulate = %v, want 3 keys (no duplicate)", got)
	}
	// Reset (the compaction's reset path): empty again.
	if err := s.ResetConversationNudgeSeen(c.ID); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	got, err = s.GetConversationNudgeSeen(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("tracker after reset = %v, want empty", got)
	}
	// Unknown conversation: all three methods report ErrNotFound.
	if _, err := s.GetConversationNudgeSeen("nope"); err != ErrNotFound {
		t.Fatalf("Get(unknown) err = %v, want ErrNotFound", err)
	}
	if err := s.AddConversationNudgeSeen("nope", []string{"x"}); err != ErrNotFound {
		t.Fatalf("Add(unknown) err = %v, want ErrNotFound", err)
	}
	if err := s.ResetConversationNudgeSeen("nope"); err != ErrNotFound {
		t.Fatalf("Reset(unknown) err = %v, want ErrNotFound", err)
	}
}

// TestConversationNudgeSeenCap — the tracker is bounded (nudgeSeenCap):
// appends beyond the cap drop the OLDEST keys first (the newest survive
// — an evicted key re-nudges again, the duplicate-hint failure mode,
// never a lost fresh one).
func TestConversationNudgeSeenCap(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("nudgecap", "m1")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < nudgeSeenCap+10; i++ {
		if err := s.AddConversationNudgeSeen(c.ID, []string{fmt.Sprintf("k%03d", i)}); err != nil {
			t.Fatalf("Add %d: %v", i, err)
		}
	}
	got, err := s.GetConversationNudgeSeen(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != nudgeSeenCap {
		t.Fatalf("tracker size = %d, want the cap %d", len(got), nudgeSeenCap)
	}
	// The oldest 10 dropped, the newest cap kept, order preserved.
	if got[0] != fmt.Sprintf("k%03d", 10) {
		t.Fatalf("oldest survivor = %q, want k%03d (the oldest 10 dropped)", got[0], 10)
	}
}
