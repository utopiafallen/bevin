// The length-overflow recovery: the model answers a successful call cut
// off by its output-token budget (stop reason "length" / "max_tokens") —
// the completion is truncated, not final. Left alone, the loop takes it
// for the final answer and the turn ends with a partial reply. The
// harness re-issues the conversation instead: the truncated completion
// was never persisted (nothing to drop), and the request goes out again
// unchanged. A second overflow in the same turn ends the turn with the
// harness's UI-only notice (no retry loops) and an error naming the
// class, so the user can narrow the request.
package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/profile"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// TestLengthOverflowRetry: a length-cut first call, a clean reply on the
// retry — the turn completes, the model is called exactly twice, and the
// history holds exactly one assistant row (the recovered reply — the
// truncated completion was never persisted). Also pins Part A end-to-end:
// every main request carries MaxTokens = DefaultMaxOutputTokens (no
// registry profile sets an override).
func TestLengthOverflowRetry(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"truncated…", "recovered"}, stopReasons: []string{"length", "stop"}}
	a.providers["m1"] = fp
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	_, reply, err := a.TurnStream(context.Background(), "u1", convID, "hi", nil, nil, 0, func(provider.Chunk) error { return nil })
	if err != nil {
		t.Fatalf("TurnStream: %v", err)
	}
	if reply != "recovered" {
		t.Fatalf("reply = %q, want %q", reply, "recovered")
	}
	if got := fp.callCount(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (overflow + retry)", got)
	}
	for i, c := range fp.allCalls() {
		if c.MaxTokens == nil || *c.MaxTokens != profile.DefaultMaxOutputTokens {
			t.Fatalf("call %d MaxTokens = %v, want %d (the harness default)", i+1, c.MaxTokens, profile.DefaultMaxOutputTokens)
		}
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var assistant []store.Message
	for _, m := range msgs {
		if m.Role == roleAssistant {
			assistant = append(assistant, m)
		}
	}
	if len(assistant) != 1 {
		t.Fatalf("assistant rows = %d, want 1 (the truncated completion was never persisted)", len(assistant))
	}
	if assistant[0].Content != "recovered" {
		t.Fatalf("reply row = %q, want %q", assistant[0].Content, "recovered")
	}
}

// TestLengthOverflowSecondFailureReplacesWithNotice: a second consecutive
// overflow (the Anthropic "max_tokens" stop reason) ends the turn (no
// retry loops) with the harness's UI-only notice in place of the
// truncated completion — the empty-response self-heal's second-failure
// precedent. The error names the class; no assistant row is persisted for
// either overflow.
func TestLengthOverflowSecondFailureReplacesWithNotice(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"truncated…"}, stopReasons: []string{"length", "max_tokens"}}
	a.providers["m1"] = fp
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	_, reply, err := a.TurnStream(context.Background(), "u1", convID, "hi", nil, nil, 0, func(provider.Chunk) error { return nil })
	if err == nil {
		t.Fatal("TurnStream must fail on the second overflow (no retry loops)")
	}
	if !strings.Contains(err.Error(), "output length limit") {
		t.Fatalf("error = %q, want it to name the output length limit", err)
	}
	if reply != "" {
		t.Fatalf("reply = %q, want empty (the turn ended without a reply)", reply)
	}
	if got := fp.callCount(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (the second overflow ends the turn)", got)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	assistantRows := 0
	var notice *store.Message
	for i := range msgs {
		switch msgs[i].Role {
		case roleAssistant:
			assistantRows++
		case roleHarnessNotice:
			notice = &msgs[i]
		}
	}
	if assistantRows != 0 {
		t.Fatalf("assistant rows = %d, want 0 (the overflows were never persisted)", assistantRows)
	}
	if notice == nil || notice.Content != lengthOverflowNotice {
		t.Fatalf("notice row = %v, want the length-overflow notice", notice)
	}
}

// TestExceededOutputBudget pins the stop-reason predicate: only the two
// budget-cut reasons count — ordinary completions and tool-call stops do
// not.
func TestExceededOutputBudget(t *testing.T) {
	for _, r := range []string{"length", "max_tokens"} {
		if !exceededOutputBudget(r) {
			t.Fatalf("exceededOutputBudget(%q) = false, want true", r)
		}
	}
	for _, r := range []string{"", "stop", "end_turn", "tool_calls", "tool_use", "pause_turn"} {
		if exceededOutputBudget(r) {
			t.Fatalf("exceededOutputBudget(%q) = true, want false", r)
		}
	}
}