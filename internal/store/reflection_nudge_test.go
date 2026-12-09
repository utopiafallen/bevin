package store

import (
	"fmt"
	"testing"
	"time"
)

func reflectionStamp(t *testing.T, seq int, at string, calls int) string {
	t.Helper()
	return fmt.Sprintf(`{"seq":%d,"at":%q,"calls":%d,"reply":"shipped the thing"}`, seq, at, calls)
}

// TestReflectionNudgeStampAndTake — the stamp's atomic lifecycle (the
// v30 column): a fresh conversation takes nothing, a stored stamp is
// taken exactly once (the take IS the clear — the flag never survives
// a delivery), and Set on an unknown conversation is ErrNotFound.
func TestReflectionNudgeStampAndTake(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("refl", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if p, ok, err := s.TakeReflectionNudge(c.ID); err != nil || ok || p != "" {
		t.Fatalf("take on a fresh conversation = (%q, %v, %v), want (\"\", false, nil)", p, ok, err)
	}
	stamp := reflectionStamp(t, 7, time.Now().UTC().Format(time.RFC3339), 9)
	if err := s.SetConversationReflectionNudge(c.ID, stamp); err != nil {
		t.Fatalf("Set: %v", err)
	}
	// The row carries the stamp (a restart-safe fact — the column is
	// what makes the flag survive a bevin restart mid-window).
	row, err := s.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.ReflectionNudge != stamp {
		t.Fatalf("stored stamp = %q, want %q", row.ReflectionNudge, stamp)
	}
	p, ok, err := s.TakeReflectionNudge(c.ID)
	if err != nil || !ok || p != stamp {
		t.Fatalf("take = (%q, %v, %v), want the stamp", p, ok, err)
	}
	if p, ok, err := s.TakeReflectionNudge(c.ID); err != nil || ok || p != "" {
		t.Fatalf("second take = (%q, %v, %v), want (\"\", false, nil) — the take cleared it", p, ok, err)
	}
	if err := s.SetConversationReflectionNudge("nope", stamp); err != ErrNotFound {
		t.Fatalf("Set on unknown = %v, want ErrNotFound", err)
	}
}

// TestTakeDueReflectionNudges — the idle sweep's deadline logic: a
// stamp is delivered only when it is at least delay old AND the user
// hasn't come back after the stamped seq (their next turn start takes
// the flag instead). Every case also verifies that delivery consumes
// the stamp.
func TestTakeDueReflectionNudges(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().UTC()
	freshAt := now.Add(-5 * time.Minute).Format(time.RFC3339) // under the 1h delay
	dueAt := now.Add(-2 * time.Hour).Format(time.RFC3339)     // over it

	mk := func(title string) *Conversation {
		t.Helper()
		c, err := s.CreateConversation(title, "m1")
		if err != nil {
			t.Fatal(err)
		}
		// A stamped turn's shape: user row (seq 0) + the reply row
		// (seq 1) the stamp points at.
		if _, err := s.AppendMessage(c.ID, "user", "work", "", "", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AppendMessage(c.ID, "assistant", "done it", "", "", nil); err != nil {
			t.Fatal(err)
		}
		return c
	}
	cFresh := mk("fresh")
	cDue := mk("due")
	cUserBack := mk("user-back")
	if err := s.SetConversationReflectionNudge(cFresh.ID, reflectionStamp(t, 1, freshAt, 9)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetConversationReflectionNudge(cDue.ID, reflectionStamp(t, 1, dueAt, 9)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetConversationReflectionNudge(cUserBack.ID, reflectionStamp(t, 1, dueAt, 9)); err != nil {
		t.Fatal(err)
	}
	// The user returned (a user row after the stamped seq) — their next
	// turn start takes the flag, not the sweep.
	if _, err := s.AppendMessage(cUserBack.ID, "user", "back", "", "", nil); err != nil {
		t.Fatal(err)
	}

	due, err := s.TakeDueReflectionNudges(1 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[cDue.ID] == "" {
		t.Fatalf("due = %v, want exactly the over-deadline idle conversation", due)
	}
	// Delivery consumed the taken stamp; the others stay pending.
	for id, want := range map[string]string{cFresh.ID: "fresh", cUserBack.ID: "user-back"} {
		row, err := s.GetConversation(id)
		if err != nil {
			t.Fatal(err)
		}
		if row.ReflectionNudge == "" {
			t.Fatalf("%s: the sweep took a stamp that is not due", want)
		}
	}
	row, _ := s.GetConversation(cDue.ID)
	if row.ReflectionNudge != "" {
		t.Fatalf("delivered stamp not cleared: %q", row.ReflectionNudge)
	}
	// Nothing due on the second pass.
	if again, err := s.TakeDueReflectionNudges(1 * time.Hour); err != nil || len(again) != 0 {
		t.Fatalf("second pass = (%v, %v), want empty", again, err)
	}
}

// TestAppendSystemRow — the no-activity append: the row lands (with the
// next seq), but last_activity_at does NOT move (an idle conversation
// nudged by the sweep must not light up as "recent activity") and the
// AfterAppend hook does NOT fire (no tab nudge for a UI-filtered row).
func TestAppendSystemRow(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("sys", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendMessage(c.ID, "user", "hello", "", "", nil); err != nil {
		t.Fatal(err)
	}
	hookFired := false
	s.AfterAppend = func(convID string, seq int) { hookFired = true } // armed AFTER the user row (whose bump + nudge are its own)
	before, err := s.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // nowUTC() is second-granular
	if err := s.AppendSystemRow(c.ID, "checkin", "a harness nudge"); err != nil {
		t.Fatal(err)
	}
	after, err := s.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.LastActivityAt != before.LastActivityAt {
		t.Fatalf("AppendSystemRow moved last_activity_at (%q -> %q)", before.LastActivityAt, after.LastActivityAt)
	}
	if hookFired {
		t.Fatal("AppendSystemRow fired the AfterAppend hook (the tab nudge is moot — the UI filters the row)")
	}
	msgs, err := s.ListMessages(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[1].Role != "checkin" || msgs[1].Seq != 1 || msgs[1].Content != "a harness nudge" {
		t.Fatalf("rows = %+v, want the checkin row at seq 1", msgs)
	}
}
