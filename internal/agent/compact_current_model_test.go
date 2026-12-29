package agent

import (
	"context"
	"testing"

	"github.com/utopiafallen/bevin/internal/profile"
)

// TestCompactIfNeededUsesCurrentModelBudget pins the reroute rule: a turn
// that migrated or failed over runs on a different catalog entry than the
// conversation's pin, and the compaction budget must follow the model the
// call actually runs on (the modelID parameter), not the pin
// (conv.ActiveModelID). The pin carries a huge MaxContext and the current
// model a small one; a prompt between the two budgets must compact.
func TestCompactIfNeededUsesCurrentModelBudget(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.Models[0].MaxContext = 100000 // pin (m1): huge budget
	cfg.Models[1].MaxContext = 1000   // current (m2): budget 800
	if got := summarizeBudget(cfg.Models[1].MaxContext, profile.Default()); got != 800 {
		t.Fatalf("test precondition: m2 budget = %d, want 800", got)
	}
	fp := &fakeProvider{summarizeReply: "the folded summary"}
	a.providers["m2"] = fp
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if conv.ActiveModelID != "m1" {
		t.Fatalf("test precondition: pin = %s, want m1", conv.ActiveModelID)
	}
	seedTurns(t, us, convID, conv.ActiveModelID, 3)
	// 900 tokens: over the current model's budget (800), far under the
	// pin's (80000). The compaction must fire on the current model.
	_, _, compacted, err := a.compactIfNeeded(context.Background(), us, "u1", conv, fp, "m2", 900, profile.Default(), false, nil, nil)
	if err != nil {
		t.Fatalf("compactIfNeeded: %v", err)
	}
	if !compacted {
		t.Fatal("compacted = false — the budget followed the conversation pin (m1) instead of the current model (m2)")
	}
	if n := fp.callCount(); n != 1 {
		t.Fatalf("%d provider calls, want 1 (the checkpoint call on the current model)", n)
	}
}
