package agent

import (
	"context"
	"testing"
)

// TestKVHolderPoolFor pins the submit-time holder resolution: the
// tracked KV holder's base URL maps to the satisfying, healthy pool on
// that backend — the pool the next turn should queue in after a
// reroute. No tracking, a holder on the pin's own backend, a down
// holder, and a pin without a display name all fall back to "" (the
// pin).
func TestKVHolderPoolFor(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	// m2 becomes a twin of m1 (same display name, different backend).
	cfg.Models[1].DisplayName = cfg.Models[0].DisplayName
	cfg.Models[1].BaseURL = "http://u2"
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	if got := a.kvHolderPoolFor("u1", convID, "m1"); got != "" {
		t.Fatalf("no tracking: holder pool = %q, want \"\"", got)
	}
	if err := us.SetConversationKVBackend(convID, "http://u2"); err != nil {
		t.Fatal(err)
	}
	if got := a.kvHolderPoolFor("u1", convID, "m1"); got != "m2" {
		t.Fatalf("holder on m2's backend: pool = %q, want m2", got)
	}
	// The pin's own backend is not a preference (no change).
	if err := us.SetConversationKVBackend(convID, "http://u"); err != nil {
		t.Fatal(err)
	}
	if got := a.kvHolderPoolFor("u1", convID, "m1"); got != "" {
		t.Fatalf("holder on pin's backend: pool = %q, want \"\"", got)
	}
	// A down holder is not preferred (the scheduler's routability
	// check is the backstop; the helper refuses it first).
	if err := us.SetConversationKVBackend(convID, "http://u2"); err != nil {
		t.Fatal(err)
	}
	a.setHealthState("m2", &modelHealth{checked: true, healthy: false})
	if got := a.kvHolderPoolFor("u1", convID, "m1"); got != "" {
		t.Fatalf("down holder: pool = %q, want \"\"", got)
	}
}
