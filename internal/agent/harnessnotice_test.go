package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// providerErr500 is a provider error in the providers' shared format
// ("<provider>: <status>: <body>") — the 5xx the drop-retry keys on. The
// body deliberately matches no context-overflow phrase (that backstop
// runs first and would compact instead of dropping).
func providerErr500() error {
	return errors.New("llama: 500 Internal Server Error: template error: malformed tool call arguments")
}

// seedBrokenCarrier puts the bricked state in a fresh conversation: a
// broken assistant carrier (an assistant row whose tool call the provider
// cannot encode — the model collapsed mid-tool-generation), its completed
// P7 row, the turn's failure marker (a text-only assistant row AFTER the
// carrier — the suspect finder must skip it and find the carrier), and a
// later user message (the conversation is bricked: every request that
// carries the carrier 500s).
func seedBrokenCarrier(t *testing.T, us *store.UserStore, convID string) int64 {
	t.Helper()
	broken, err := us.AppendMessage(convID, roleAssistant, "", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	tcID, err := us.AppendToolCall(broken.ID, "exec", `{"command": oops-malformed`)
	if err != nil {
		t.Fatal(err)
	}
	if err := us.CompleteToolCall(tcID, "tool exec failed: invalid arguments", false); err != nil {
		t.Fatal(err)
	}
	if _, err := us.AppendMessage(convID, roleAssistant, "The reply failed: "+providerErr500().Error(), "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := us.AppendMessage(convID, roleUser, "second", "", "", nil); err != nil {
		t.Fatal(err)
	}
	return broken.ID
}

// TestBrokenRowDropAndRetry is the bricked-chat recovery: the
// conversation's history carries a broken assistant carrier, so the
// turn's first call 500s. The harness drops the suspect carrier (its P7
// rows with it) and retries from the store: the model regenerates the
// conversation from the last user message, and the turn completes.
func TestBrokenRowDropAndRetry(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{
		callErrs: []error{providerErr500()},
		replies:  []string{"fresh answer"},
	}
	a.providers["m1"] = fp

	convID, us := newTestConversation(t, a, "u1")
	brokenID := seedBrokenCarrier(t, us, convID)

	_, reply, err := a.Turn(context.Background(), "u1", convID, "next", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "fresh answer" {
		t.Fatalf("reply = %q, want the retry's answer", reply)
	}
	// The carrier is gone (its P7 rows with it) — the drop is what healed
	// the conversation.
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.ID == brokenID {
			t.Fatal("the broken carrier survived the drop")
		}
	}
	if tcs, err := us.ToolCallsForConversation(convID); err != nil {
		t.Fatal(err)
	} else if len(tcs) != 0 {
		t.Fatalf("tool calls after the drop = %d, want 0", len(tcs))
	}
	if len(msgs) == 0 || msgs[len(msgs)-1].Role != roleAssistant || msgs[len(msgs)-1].Content != "fresh answer" {
		t.Fatalf("the retry's answer is not the tail: %+v", msgs)
	}
	// The retry's request did not carry the carrier (a clean payload is
	// what the provider accepted).
	calls := fp.allCalls()
	if len(calls) != 2 {
		t.Fatalf("model calls = %d, want 2 (the 500 + the retry)", len(calls))
	}
	for _, m := range calls[1].Messages {
		if m.Role == provider.RoleAssistant && len(m.ToolCalls) > 0 {
			t.Fatal("the retry request still carried the broken carrier")
		}
	}
}

// TestBrokenRowSecondFailureReplacesWithNotice: after the drop-retry the
// model emitted a broken message AGAIN (its fresh tool call is malformed
// too — the next call 500s). The harness gives up the silent recovery:
// it replaces the new broken carrier with the UI-only harness notice (the
// user's next message starts a clean request) and ends the turn with the
// provider error.
func TestBrokenRowSecondFailureReplacesWithNotice(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{
		callErrs:        []error{providerErr500(), nil, providerErr500()},
		replies:         []string{"collapsed again"},
		toolCalls:       []provider.ToolCall{{Index: 0, ID: "tc-broken", Name: "exec", Arguments: `{"command": oops-malformed`}},
		alwaysToolCalls: true,
	}
	a.providers["m1"] = fp

	convID, us := newTestConversation(t, a, "u1")
	brokenID := seedBrokenCarrier(t, us, convID)

	if _, _, err := a.Turn(context.Background(), "u1", convID, "next", nil, nil, 0); err == nil {
		t.Fatal("Turn succeeded, want the second 5xx to surface")
	}
	// Neither carrier survives (the first was dropped by the retry, the
	// second replaced by the notice) — the conversation is clean.
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var notice *store.Message
	for i := range msgs {
		if msgs[i].Role == roleHarnessNotice {
			notice = &msgs[i]
		}
	}
	if notice == nil {
		t.Fatalf("no harness notice persisted:\n%+v", msgs)
	}
	if notice.Content != brokenMessageNotice {
		t.Fatalf("notice content = %q, want the notice text", notice.Content)
	}
	for _, m := range msgs {
		if m.ID == brokenID {
			t.Fatal("the broken carrier survived")
		}
	}
	if tcs, err := us.ToolCallsForConversation(convID); err != nil {
		t.Fatal(err)
	} else if len(tcs) != 0 {
		t.Fatalf("tool calls after the replacement = %d, want 0", len(tcs))
	}
	// The notice is the tail (it lands where the broken message was).
	if msgs[len(msgs)-1].Role != roleHarnessNotice {
		t.Fatalf("the notice is not the tail: %+v", msgs)
	}
}
