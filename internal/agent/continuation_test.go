package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// continuationSetup builds a test agent on the given profile with a
// scripted provider and a fake_echo tool, and opens a conversation.
func continuationSetup(t *testing.T, profileName string, script []provider.Result) (*Agent, *store.UserStore, string, *scriptedProvider) {
	t.Helper()
	a, cfg, _ := newTestAgent(t)
	t.Cleanup(a.Close)
	cfg.Models[0].Profile = profileName
	if err := a.tools.Register(Tool{
		Name:        "fake_echo",
		Description: "echo its arguments back",
		Parameters:  map[string]any{"type": "object"},
		Execute: func(_ context.Context, _ string, args json.RawMessage) (string, error) {
			return "echo:" + string(args), nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	fp := &scriptedProvider{script: script}
	a.providers["m1"] = fp
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	return a, us, convID, fp
}

func countRows(t *testing.T, us *store.UserStore, convID string, role, content string) int {
	t.Helper()
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range msgs {
		if m.Role == role && m.Content == content {
			n++
		}
	}
	return n
}

// TestTurnContinuationProbeResumesWork: a profile that opts in probes a
// text-only reply after tool work — persisting it as a mid-turn row and
// appending the continuation check-in — and the next call's tool call
// resumes the work. The successful probe refunds the budget, so the
// final answer (indistinguishable from a stall at the decision point)
// is probed once too; its text-only verdict is then accepted.
func TestTurnContinuationProbeResumesWork(t *testing.T) {
	a, us, convID, fp := continuationSetup(t, "mistral-5-nano", []provider.Result{
		{Text: "checking", ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "fake_echo", Arguments: `{"x":1}`}}},
		{Text: "I found that the pulled row rendered"},
		{Text: "resuming", ToolCalls: []provider.ToolCall{{ID: "call_2", Name: "fake_echo", Arguments: `{"x":2}`}}},
		{Text: "done"},
		{Text: "done"},
	})
	_, reply, err := a.Turn(context.Background(), "u1", convID, "use the tool", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "done" {
		t.Fatalf("reply = %q, want the final call's text after the probe resumed the work", reply)
	}
	// allCalls includes the post-turn checkpoint compaction call (the
	// scripted provider answers it without consuming a script entry);
	// only the chat calls count here.
	var calls []provider.ChatRequest
	for _, c := range fp.allCalls() {
		if !isCheckpointRequest(c) {
			calls = append(calls, c)
		}
	}
	if len(calls) != 5 {
		t.Fatalf("chat provider calls = %d, want 5 (tool, stalled text, probed tool, final, probed final)", len(calls))
	}
	// The probed call's wire ends with the check-in as a USER message.
	last := calls[2].Messages[len(calls[2].Messages)-1]
	if last.Role != provider.RoleUser || last.Text != continuationCheckinText {
		t.Fatalf("probed call tail = %+v, want the continuation check-in as a USER message", last)
	}
	// The stalled reply persisted as a mid-turn assistant row, and the
	// check-in is a stored row the next request rides. Two probes fired
	// (stall + final) because the first probe's success refunded it.
	if n := countRows(t, us, convID, roleAssistant, "I found that the pulled row rendered"); n != 1 {
		t.Fatalf("mid-turn assistant rows for the stalled reply = %d, want 1", n)
	}
	if n := countRows(t, us, convID, roleCheckin, continuationCheckinText); n != 2 {
		t.Fatalf("continuation check-in rows = %d, want 2 (stall + refunded final probe)", n)
	}
}

// TestTurnContinuationProbeExhaustedAcceptsFinal: with the probe budget
// spent, a second text-only reply is accepted as final — exactly one
// probe, no loop.
func TestTurnContinuationProbeExhaustedAcceptsFinal(t *testing.T) {
	a, us, convID, fp := continuationSetup(t, "mistral-5-nano", []provider.Result{
		{Text: "checking", ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "fake_echo", Arguments: `{"x":1}`}}},
		{Text: "stall"},
		{Text: "final answer"},
	})
	_, reply, err := a.Turn(context.Background(), "u1", convID, "use the tool", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "final answer" {
		t.Fatalf("reply = %q, want the second text-only reply once the budget is spent", reply)
	}
	if len(fp.allCalls()) != 3 {
		t.Fatalf("provider calls = %d, want 3 (tool, probed stall, final)", len(fp.allCalls()))
	}
	if n := countRows(t, us, convID, roleCheckin, continuationCheckinText); n != 1 {
		t.Fatalf("continuation check-in rows = %d, want 1 (budget 1, spent once)", n)
	}
}

// TestTurnContinuationProbeFirstIterationNotProbed: a first-iteration
// text-only reply is an answer to the user's prompt, never a stall.
func TestTurnContinuationProbeFirstIterationNotProbed(t *testing.T) {
	a, us, convID, fp := continuationSetup(t, "mistral-5-nano", []provider.Result{
		{Text: "hello"},
	})
	_, reply, err := a.Turn(context.Background(), "u1", convID, "hi", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "hello" {
		t.Fatalf("reply = %q, want %q", reply, "hello")
	}
	if len(fp.allCalls()) != 1 {
		t.Fatalf("provider calls = %d, want 1 (no probe on the first iteration)", len(fp.allCalls()))
	}
	if n := countRows(t, us, convID, roleCheckin, continuationCheckinText); n != 0 {
		t.Fatalf("continuation check-in rows = %d, want 0", n)
	}
}

// TestTurnContinuationProbeOptInOnly: a profile with no ContinuationRetries
// takes a text-only reply after tool work as final, with no probe.
func TestTurnContinuationProbeOptInOnly(t *testing.T) {
	a, us, convID, fp := continuationSetup(t, "general", []provider.Result{
		{Text: "checking", ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "fake_echo", Arguments: `{"x":1}`}}},
		{Text: "stall"},
	})
	_, reply, err := a.Turn(context.Background(), "u1", convID, "use the tool", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "stall" {
		t.Fatalf("reply = %q, want %q (general never probes)", reply, "stall")
	}
	if len(fp.allCalls()) != 2 {
		t.Fatalf("provider calls = %d, want 2 (no probe for general)", len(fp.allCalls()))
	}
	if n := countRows(t, us, convID, roleCheckin, continuationCheckinText); n != 0 {
		t.Fatalf("continuation check-in rows = %d, want 0", n)
	}
}

// TestTurnContinuationProbeSuccessRefundsBudget: a probed call that
// comes back with tool calls refunds the probe, so a SECOND stall in
// the same turn is probed again — one probe per stall, not one per
// turn, once success is proven.
func TestTurnContinuationProbeSuccessRefundsBudget(t *testing.T) {
	a, us, convID, fp := continuationSetup(t, "mistral-5-nano", []provider.Result{
		{Text: "checking", ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "fake_echo", Arguments: `{"x":1}`}}},
		{Text: "stall one"},
		{Text: "resuming", ToolCalls: []provider.ToolCall{{ID: "call_2", Name: "fake_echo", Arguments: `{"x":2}`}}},
		{Text: "stall two"},
		{Text: "resuming again", ToolCalls: []provider.ToolCall{{ID: "call_3", Name: "fake_echo", Arguments: `{"x":3}`}}},
		{Text: "done"},
		// The refunded budget probes the final too; its text-only
		// verdict is accepted.
		{Text: "done"},
	})
	_, reply, err := a.Turn(context.Background(), "u1", convID, "use the tool", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "done" {
		t.Fatalf("reply = %q, want the final call's text after two refunded probes", reply)
	}
	// Chat calls only (allCalls also records the post-turn checkpoint).
	var calls []provider.ChatRequest
	for _, c := range fp.allCalls() {
		if !isCheckpointRequest(c) {
			calls = append(calls, c)
		}
	}
	if len(calls) != 7 {
		t.Fatalf("chat provider calls = %d, want 7 (tool, stall, probed tool, stall, probed tool, final, probed final)", len(calls))
	}
	// The second stall was probed too: its call also ends with the
	// check-in, and two check-in rows landed in the store.
	if last := calls[4].Messages[len(calls[4].Messages)-1]; last.Role != provider.RoleUser || last.Text != continuationCheckinText {
		t.Fatalf("second probed call tail = %+v, want the continuation check-in as a USER message", last)
	}
	if n := countRows(t, us, convID, roleCheckin, continuationCheckinText); n != 3 {
		t.Fatalf("continuation check-in rows = %d, want 3 (two stalls + final, refunded between)", n)
	}
	for _, stall := range []string{"stall one", "stall two"} {
		if n := countRows(t, us, convID, roleAssistant, stall); n != 1 {
			t.Fatalf("mid-turn assistant rows for %q = %d, want 1", stall, n)
		}
	}
}
