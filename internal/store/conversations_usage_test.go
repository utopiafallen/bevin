package store

import (
	"testing"
)

// TestConversationLastUsage — the context-usage surfaces' measurement
// (conversations.last_usage_tokens, the API-reported total tokens of the
// conversation's last model call on its current context): a fresh
// conversation reads 0, a record round-trips, 0 clears it, and an unknown
// conversation is ErrNotFound.
func TestConversationLastUsage(t *testing.T) {
	s := openTestStore(t)
	c, err := s.CreateConversation("usage", "m1")
	if err != nil {
		t.Fatal(err)
	}
	c0, err := s.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c0.LastUsageTokens != 0 {
		t.Fatalf("new conversation LastUsageTokens = %d, want 0", c0.LastUsageTokens)
	}
	if err := s.SetConversationLastUsage(c.ID, 1234); err != nil {
		t.Fatal(err)
	}
	c1, err := s.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c1.LastUsageTokens != 1234 {
		t.Fatalf("recorded LastUsageTokens = %d, want 1234", c1.LastUsageTokens)
	}
	if err := s.SetConversationLastUsage(c.ID, 0); err != nil {
		t.Fatal(err)
	}
	c2, err := s.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c2.LastUsageTokens != 0 {
		t.Fatalf("cleared LastUsageTokens = %d, want 0", c2.LastUsageTokens)
	}
	if err := s.SetConversationLastUsage("no-such-conversation", 5); err != ErrNotFound {
		t.Fatalf("unknown conversation err = %v, want ErrNotFound", err)
	}
}
