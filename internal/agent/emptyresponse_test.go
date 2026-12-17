// The empty-response recovery: the model answers a successful call with
// NOTHING (no text, no reasoning, no tool call). Left alone, the loop takes
// it for the final answer and the turn ends with an "(empty reply)" row —
// the work stops. The harness re-issues the conversation instead: the dud
// was never persisted (nothing to drop), and the request goes out again
// unchanged. A second dud in the same turn ends the turn with the harness's
// UI-only notice (no retry loops).
package agent

import (
	"context"
	"testing"

	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// TestEmptyResponseRetry: a dud first, a real reply on the retry — the turn
// completes, the model is called exactly twice, and the history holds
// exactly one assistant row (the recovered reply — the dud was never
// persisted).
func TestEmptyResponseRetry(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"", "recovered"}}
	a.providers["m1"] = fp
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	conv, reply, err := a.TurnStream(context.Background(), "u1", convID, "hi", nil, nil, 0, func(provider.Chunk) error { return nil })
	if err != nil {
		t.Fatalf("TurnStream: %v", err)
	}
	if reply != "recovered" {
		t.Fatalf("reply = %q, want %q", reply, "recovered")
	}
	if conv != convID {
		t.Fatalf("conv = %q, want %q", conv, convID)
	}
	if got := fp.callCount(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (dud + retry)", got)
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
		t.Fatalf("assistant rows = %d, want 1 (the dud was never persisted)", len(assistant))
	}
	if assistant[0].Content != "recovered" {
		t.Fatalf("reply row = %q, want %q", assistant[0].Content, "recovered")
	}
}

// TestEmptyResponseSecondFailureReplacesWithNotice: a second consecutive dud
// ends the turn (no retry loops) with the harness's UI-only notice in place
// of the dud — the 5xx self-heal's second-failure precedent. The error
// names the class; no assistant row is persisted for either dud.
func TestEmptyResponseSecondFailureReplacesWithNotice(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{""}} // the cycle is one dud: every call comes back empty
	a.providers["m1"] = fp
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	_, reply, err := a.TurnStream(context.Background(), "u1", convID, "hi", nil, nil, 0, func(provider.Chunk) error { return nil })
	if err == nil {
		t.Fatal("TurnStream must fail on the second dud (no retry loops)")
	}
	if reply != "" {
		t.Fatalf("reply = %q, want empty (the turn ended without a reply)", reply)
	}
	if got := fp.callCount(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (the second dud ends the turn)", got)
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
		t.Fatalf("assistant rows = %d, want 0 (the duds were never persisted)", assistantRows)
	}
	if notice == nil || notice.Content != emptyResponseNotice {
		t.Fatalf("notice row = %v, want the empty-response notice", notice)
	}
}

// TestReasoningOnlyFinalReplyNotRetried pins the dud gate's boundary: a
// reasoning-only completion (no text, no tool call, but a trace) is the
// genuine empty-reply class, not a dud — the turn ends normally on the
// first call and the reply row keeps the trace.
func TestReasoningOnlyFinalReplyNotRetried(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{""}, reasoning: "the trace"}
	a.providers["m1"] = fp
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	_, _, err = a.TurnStream(context.Background(), "u1", convID, "hi", nil, nil, 0, func(provider.Chunk) error { return nil })
	if err != nil {
		t.Fatalf("TurnStream: %v", err)
	}
	if got := fp.callCount(); got != 1 {
		t.Fatalf("model calls = %d, want 1 (a reasoning-only completion is not a dud)", got)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var replyRow *store.Message
	for i := range msgs {
		if msgs[i].Role == roleAssistant && msgs[i].Content == "" {
			replyRow = &msgs[i]
		}
	}
	if replyRow == nil {
		t.Fatal("no empty assistant reply row (the reasoning-only completion persists as the reply)")
	}
	if replyRow.Reasoning != "the trace" {
		t.Fatalf("reply row reasoning = %q, want %q", replyRow.Reasoning, "the trace")
	}
}
