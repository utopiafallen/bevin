package agent

import "testing"

// TestConversationSummaryModelUnavailable — the composer heal signal:
// a conversation pinned to a model with no provider (removed from the
// config, or admin-disabled) reports ModelUnavailable so loadConvMeta
// can apply the shown fallback instead of displaying it while the
// stored pin keeps failing every turn. An auto-disabled model KEEPS
// its provider (in-flight conversations can still attempt + re-enable
// it), so it must NOT be flagged — healing it would steal the pin.
func TestConversationSummaryModelUnavailable(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1") // pinned to m1

	sum, err := a.Conversation("u1", convID)
	if err != nil {
		t.Fatalf("Conversation: %v", err)
	}
	if sum.ModelUnavailable {
		t.Fatalf("healthy pin m1: ModelUnavailable = true, want false")
	}
	if sum.DisplayName != "X" {
		t.Fatalf("healthy pin m1: DisplayName = %q, want X", sum.DisplayName)
	}

	// Removed from the config: the pin names no model at all.
	if err := us.SetConversationModel(convID, "unsloth-qwen3-8-27b-ggufq6-k"); err != nil {
		t.Fatalf("SetConversationModel(removed): %v", err)
	}
	sum, err = a.Conversation("u1", convID)
	if err != nil {
		t.Fatalf("Conversation(removed): %v", err)
	}
	if !sum.ModelUnavailable {
		t.Fatalf("removed pin: ModelUnavailable = false, want true (display_name=%q)", sum.DisplayName)
	}
	if sum.DisplayName != "" {
		t.Fatalf("removed pin: DisplayName = %q, want empty (the client fallback trigger)", sum.DisplayName)
	}

	// Admin-disabled: still configured (display name resolves) but no
	// provider is built for it — a turn fails the same way.
	if err := us.SetConversationModel(convID, "m1"); err != nil {
		t.Fatalf("SetConversationModel(m1): %v", err)
	}
	cfg.Models[0].Enabled = false
	sum, err = a.Conversation("u1", convID)
	if err != nil {
		t.Fatalf("Conversation(disabled): %v", err)
	}
	if !sum.ModelUnavailable {
		t.Fatalf("disabled pin: ModelUnavailable = false, want true")
	}
	cfg.Models[0].Enabled = true

	// Auto-disabled: provider retained, so the pin stays usable.
	a.SetModelAutoDisabled("m1", true)
	sum, err = a.Conversation("u1", convID)
	if err != nil {
		t.Fatalf("Conversation(auto-disabled): %v", err)
	}
	if sum.ModelUnavailable {
		t.Fatalf("auto-disabled pin: ModelUnavailable = true, want false (provider retained)")
	}
}
