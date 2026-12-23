package store

import "testing"

// TestStateVersionBumpsOnEveryMutation verifies migration v33's triggers:
// every messages/queued_user_messages row mutation (insert, update, delete)
// bumps the conversation's state_version, and each conversation's counter is
// independent. Assertions are relative to the version right after conversation
// creation, so they hold whether or not creation itself writes a row.
func TestStateVersionBumpsOnEveryMutation(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("versioned", "m1")
	if err != nil {
		t.Fatal(err)
	}
	version := func() int {
		t.Helper()
		v, err := s.StateVersion(c.ID)
		if err != nil {
			t.Fatalf("StateVersion: %v", err)
		}
		return v
	}
	base := version()
	step := func(want int, what string) {
		t.Helper()
		if got := version(); got != base+want {
			t.Fatalf("%s: state_version = %d, want %d", what, got, base+want)
		}
	}

	m1, err := s.AppendMessage(c.ID, "user", "one", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	step(1, "append message")

	if err := s.UpdateMessageContent(m1.ID, "one edited"); err != nil {
		t.Fatal(err)
	}
	step(2, "update message content")

	if err := s.DeleteMessage(m1.ID); err != nil {
		t.Fatal(err)
	}
	step(3, "delete message")

	q, err := s.EnqueueUserMessage(c.ID, "queued", nil, nil, "tok-q")
	if err != nil {
		t.Fatal(err)
	}
	step(4, "enqueue queue row")

	if err := s.EditQueuedUserMessage(q.ID, "edited", nil, nil); err != nil {
		t.Fatal(err)
	}
	step(5, "edit queue row")

	if err := s.SetQueuedUserMessageHeld(q.ID, true); err != nil {
		t.Fatal(err)
	}
	step(6, "hold queue row")
	if err := s.SetQueuedUserMessageHeld(q.ID, false); err != nil {
		t.Fatal(err)
	}
	step(7, "unhold queue row")

	if err := s.MarkQueuedUserMessageDelivered(q.ID); err != nil {
		t.Fatal(err)
	}
	step(8, "mark queue row delivered")

	q2, err := s.EnqueueUserMessage(c.ID, "cancel me", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	step(9, "enqueue second queue row")
	if err := s.CancelQueuedUserMessage(q2.ID); err != nil {
		t.Fatal(err)
	}
	step(10, "cancel queue row")

	if _, err := s.EnqueueUserMessage(c.ID, "cancel by token", nil, nil, "tok-c"); err != nil {
		t.Fatal(err)
	}
	step(11, "enqueue third queue row")
	if err := s.CancelQueuedUserMessageByToken(c.ID, "tok-c"); err != nil {
		t.Fatal(err)
	}
	step(12, "cancel queue row by token")

	other, err := s.CreateConversation("other", "m1")
	if err != nil {
		t.Fatal(err)
	}
	ov, err := s.StateVersion(other.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ov != 0 {
		t.Fatalf("other conversation state_version = %d, want 0", ov)
	}
}
