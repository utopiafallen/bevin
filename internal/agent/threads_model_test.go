package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
)

// TestThreadFirstMessageCompactsOnParentModel — the thread's forced
// first-message compaction runs on the ORIGINAL conversation's model
// (the parent's), not on the model the thread was forked with. The
// parent's prefix cache is warm on its model, so the checkpoint folds
// the copied prefix there; the compacted thread then starts on the
// user-selected model. The fork itself pins the selected model
// (ActiveModelID = m2), so before this behavior the first turn's
// checkpoint went to m2 as well — the parent's warm prefix was never
// used.
func TestThreadFirstMessageCompactsOnParentModel(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	// Under budget for both models (200k context -> budget 160k): the
	// 12-row x ~1000-char prefix stays far below it, so only the
	// thread's first-message force fires the checkpoint.
	cfg.Models[0].MaxContext = 200000
	cfg.Models[1].MaxContext = 200000
	fpParent := &fakeProvider{summarizeReply: "the parent context, folded"}
	fpSelected := &fakeProvider{}
	a.providers["m1"] = fpParent
	a.providers["m2"] = fpSelected
	ctx := context.Background()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	parent, err := a.CreateConversation(ctx, "u1", "parent conv", "", "")
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	pconv, err := us.GetConversation(parent)
	if err != nil {
		t.Fatalf("get parent: %v", err)
	}
	if pconv.ActiveModelID != "m1" {
		t.Fatalf("test precondition: parent model = %q, want m1", pconv.ActiveModelID)
	}
	for i := 0; i < 12; i++ {
		role := roleUser
		if i%2 == 1 {
			role = roleAssistant
		}
		if _, err := us.AppendMessage(parent, role, fmt.Sprintf("row %d %s", i, strings.Repeat("x", 1000)), "", "", nil); err != nil {
			t.Fatalf("append row %d: %v", i, err)
		}
	}
	parentMsgs, err := us.ListMessages(parent)
	if err != nil {
		t.Fatalf("list parent: %v", err)
	}
	// Fork with the user-selected model (m2) — the thread pins m2.
	conv, _, err := a.ForkThread(ctx, "u1", parent, parentMsgs[len(parentMsgs)-1].ID, "m2", "")
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	if conv.ActiveModelID != "m2" {
		t.Fatalf("thread model = %q, want m2 (the selected model)", conv.ActiveModelID)
	}
	if _, _, err := a.Turn(ctx, "u1", conv.ID, "first question in the thread", nil, nil, 0); err != nil {
		t.Fatalf("first turn: %v", err)
	}
	// The checkpoint(s) ran on the PARENT's model (m1) only.
	parentCalls := fpParent.allCalls()
	if len(parentCalls) == 0 {
		t.Fatalf("parent model made no calls — the forced compaction must run on the original model")
	}
	for i, c := range parentCalls {
		if !isCheckpointRequest(c) {
			t.Fatalf("parent-model call %d is not a checkpoint", i)
		}
	}
	// The reply ran on the SELECTED model (m2) only, from lean context.
	selectedCalls := fpSelected.allCalls()
	if len(selectedCalls) != 1 {
		t.Fatalf("selected model made %d call(s), want 1 (the lean reply)", len(selectedCalls))
	}
	reply := selectedCalls[0]
	if isCheckpointRequest(reply) || isSummarizeRequest(reply) {
		t.Fatalf("selected model's call is a meta-call, want the reply")
	}
	if len(reply.System) < 2 || !strings.Contains(reply.System[1].Text, "the parent context, folded") {
		t.Fatalf("reply system parts = %+v, want the folded summary", reply.System)
	}
	if len(reply.Messages) >= 13 {
		t.Fatalf("reply sent %d messages, want the verbatim tail", len(reply.Messages))
	}
	// The summary row records the model that produced it: m1.
	thMsgs, err := us.ListMessages(conv.ID)
	if err != nil {
		t.Fatalf("list thread: %v", err)
	}
	found := false
	for _, m := range thMsgs {
		if m.Role == roleSummary {
			found = true
			if m.ModelID == nil || *m.ModelID != "m1" {
				t.Fatalf("summary row model = %v, want m1", m.ModelID)
			}
		}
	}
	if !found {
		t.Fatal("no summary row on the thread after the first message")
	}
	// A second message stays on the selected model (no re-fold, no
	// parent-model call).
	if _, _, err := a.Turn(ctx, "u1", conv.ID, "second question in the thread", nil, nil, 0); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	if got := len(fpParent.allCalls()); got != len(parentCalls) {
		t.Fatalf("parent model calls grew on the second turn (%d -> %d)", len(parentCalls), got)
	}
	if got := len(fpSelected.allCalls()); got != 2 {
		t.Fatalf("selected model calls = %d after second turn, want 2", got)
	}
}

// TestThreadFirstMessageCompactsOnParentHolderPool — the parent's
// ActiveModelID is its PIN: a re-route never repins it, it moves the
// conversation to a twin pool (same upstream model, different
// backend) and records that backend as the KV holder. The forced
// fold must run on the HOLDER pool, not the pin — the warm prefix
// lives on the backend that ran the parent's last call. Here the
// parent pins m1 (http://u) but its tracked KV backend is m2's
// (http://u2, a twin of m1), and the thread is forked onto m3: the
// checkpoint must land on m2, the pin must see no calls, and the
// reply must run on m3.
func TestThreadFirstMessageCompactsOnParentHolderPool(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.Models[0].MaxContext = 200000
	cfg.Models[1].MaxContext = 200000
	cfg.Models[1].DisplayName = cfg.Models[0].DisplayName
	cfg.Models[1].BaseURL = "http://u2"
	cfg.Models = append(cfg.Models, config.Model{ID: "m3", Provider: "openai", BaseURL: "http://u3", ModelID: "z", DisplayName: "Z", MaxContext: 200000, Slots: 1, Enabled: true})
	fpPin := &fakeProvider{}
	fpHolder := &fakeProvider{summarizeReply: "the parent context, folded"}
	fpSelected := &fakeProvider{}
	a.providers["m1"] = fpPin
	a.providers["m2"] = fpHolder
	a.providers["m3"] = fpSelected
	ctx := context.Background()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	parent, err := a.CreateConversation(ctx, "u1", "parent conv", "", "")
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	// The parent was re-routed: pin stays m1, holder is m2's backend.
	if err := us.SetConversationKVBackend(parent, "http://u2"); err != nil {
		t.Fatalf("set parent KV backend: %v", err)
	}
	for i := 0; i < 12; i++ {
		role := roleUser
		if i%2 == 1 {
			role = roleAssistant
		}
		if _, err := us.AppendMessage(parent, role, fmt.Sprintf("row %d %s", i, strings.Repeat("x", 1000)), "", "", nil); err != nil {
			t.Fatalf("append row %d: %v", i, err)
		}
	}
	parentMsgs, err := us.ListMessages(parent)
	if err != nil {
		t.Fatalf("list parent: %v", err)
	}
	conv, _, err := a.ForkThread(ctx, "u1", parent, parentMsgs[len(parentMsgs)-1].ID, "m3", "")
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	if _, _, err := a.Turn(ctx, "u1", conv.ID, "first question in the thread", nil, nil, 0); err != nil {
		t.Fatalf("first turn: %v", err)
	}
	if got := len(fpPin.allCalls()); got != 0 {
		t.Fatalf("pin model made %d call(s), want 0 — the fold must run on the holder pool, not the pin", got)
	}
	holderCalls := fpHolder.allCalls()
	if len(holderCalls) == 0 {
		t.Fatal("holder pool made no calls — the forced compaction must run on the parent's KV holder")
	}
	for i, c := range holderCalls {
		if !isCheckpointRequest(c) {
			t.Fatalf("holder-pool call %d is not a checkpoint", i)
		}
	}
	if got := len(fpSelected.allCalls()); got != 1 {
		t.Fatalf("selected model made %d call(s), want 1 (the lean reply)", got)
	}
	thMsgs, err := us.ListMessages(conv.ID)
	if err != nil {
		t.Fatalf("list thread: %v", err)
	}
	found := false
	for _, m := range thMsgs {
		if m.Role == roleSummary {
			found = true
			if m.ModelID == nil || *m.ModelID != "m2" {
				t.Fatalf("summary row model = %v, want m2 (the holder)", m.ModelID)
			}
		}
	}
	if !found {
		t.Fatal("no summary row on the thread after the first message")
	}
}
