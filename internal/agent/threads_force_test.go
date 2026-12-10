package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// TestThreadFirstMessageForceCompactsUnderBudget — the thread's
// first-message compaction is FORCED, not budget-gated: the user's
// direction is that the copied prefix ALWAYS folds at the thread's
// first user message, so the first reply starts from lean (summary +
// verbatim tail) context whether or not the prefix exceeds the
// summarization budget. This case pins the under-budget half: the
// same 12-row prefix as TestThreadFirstMessageCompacts against a
// 200k-token context (budget 160k) — the estimate (~3k prefix +
// system prompt) sits far below it, the budget gate is silent, and
// only the thread's first-message force fires the checkpoint.
// Verified to FAIL before the force: the first model call was the
// plain reply carrying the full 13-row prefix (no summary row). It
// also pins that the force fires exactly once: a second message (the
// budget gate still silent) makes exactly one model call and it is
// a plain reply, not a second checkpoint.
func TestThreadFirstMessageForceCompactsUnderBudget(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	// Under budget: 200k context -> budget 160k; the 12-row x ~1000
	// char prefix (~3k tokens) + the system prompt stay far below it.
	cfg.Models[0].MaxContext = 200000
	fp := &fakeProvider{summarizeReply: "the parent context, folded"}
	a.providers["m1"] = fp
	ctx := context.Background()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	parent, err := a.CreateConversation(ctx, "u1", "parent conv", "", "")
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	// The copied prefix: 12 rows x ~1000 chars, user/assistant
	// alternating, forked off the last row.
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
	conv, _, err := a.ForkThread(ctx, "u1", parent, parentMsgs[len(parentMsgs)-1].ID, "", "")
	if err != nil {
		t.Fatalf("ForkThread: %v", err)
	}
	// The fork made no model call and stored no compaction row: the
	// thread stands with its full copied prefix.
	if got := len(fp.allCalls()); got != 0 {
		t.Fatalf("the fork made %d model call(s), want 0 (the fork runs no model call)", got)
	}
	// The FIRST USER MESSAGE forces the compaction before the first
	// reply call — over or under budget.
	if _, _, err := a.Turn(ctx, "u1", conv.ID, "first question in the thread", nil, nil, 0); err != nil {
		t.Fatalf("first turn: %v", err)
	}
	calls := fp.allCalls()
	if len(calls) < 2 {
		t.Fatalf("first turn made %d model call(s), want >= 2 (checkpoint, then the lean reply)", len(calls))
	}
	if !isCheckpointRequest(calls[0]) {
		t.Fatalf("first model call is not the context checkpoint — the under-budget prefix must still fold at the first message")
	}
	reply := calls[1]
	if isCheckpointRequest(reply) || isSummarizeRequest(reply) {
		t.Fatalf("second model call is a meta-call, want the reply")
	}
	if len(reply.System) < 2 {
		t.Fatalf("reply call carries %d system part(s), want 2 (frozen prompt + the folded summary)", len(reply.System))
	}
	if !strings.Contains(reply.System[1].Text, "the parent context, folded") {
		t.Fatalf("reply call's summary framing = %q, want the checkpoint text", reply.System[1].Text)
	}
	if len(reply.Messages) >= 13 {
		t.Fatalf("reply call sent %d messages, want the verbatim tail (5) — the prefix is folded into the summary", len(reply.Messages))
	}
	questionInReply := false
	for _, m := range reply.Messages {
		if strings.Contains(m.Text, "first question in the thread") {
			questionInReply = true
		}
	}
	if !questionInReply {
		t.Fatalf("the first user message is not in the reply request (it rides the verbatim tail)")
	}
	// The summary row landed on the thread (the full history is retained
	// in the store; the summary only changes what the requests carry).
	thMsgs, err := us.ListMessages(conv.ID)
	if err != nil {
		t.Fatalf("list thread after turn: %v", err)
	}
	summaries := 0
	for _, m := range thMsgs {
		if m.Role == roleSummary {
			summaries++
		}
	}
	if summaries == 0 {
		t.Fatalf("no summary row on the thread after the first message — the forced compaction did not anchor")
	}
	// The force fired exactly once: the second message (the budget gate
	// silent — the context is lean now) makes exactly ONE model call
	// and it is a plain reply, not a second checkpoint.
	before := len(fp.allCalls())
	if _, _, err := a.Turn(ctx, "u1", conv.ID, "second question in the thread", nil, nil, 0); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	calls = fp.allCalls()
	if len(calls) != before+1 {
		t.Fatalf("second turn made %d model call(s), want 1 (the plain reply — the forced fold fires on the first message only)", len(calls)-before)
	}
	if isCheckpointRequest(calls[before]) {
		t.Fatalf("second turn's model call is a checkpoint — the thread's forced fold must not re-fire")
	}
}
