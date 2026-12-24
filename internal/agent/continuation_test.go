package agent

import (
	"context"
	"encoding/json"
	"strings"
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

func countRole(t *testing.T, us *store.UserStore, convID string, role string) int {
	t.Helper()
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range msgs {
		if m.Role == role {
			n++
		}
	}
	return n
}

// declResult scripts a report_progress declaration.
func declResult(percent int, nextStep string) provider.Result {
	args, err := json.Marshal(map[string]any{"percent": percent, "next_step": nextStep})
	if err != nil {
		panic(err)
	}
	return provider.Result{ToolCalls: []provider.ToolCall{{ID: "call_decl", Name: reportProgressTool, Arguments: string(args)}}}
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
// resumes the work. With no declarations, the final answer is probed
// once too (indistinguishable from a stall at the decision point);
// its text-only verdict is then accepted.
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
	if last.Role != provider.RoleUser || !strings.HasPrefix(last.Text, "Continuation check:") {
		t.Fatalf("probed call tail = %+v, want the continuation check-in as a USER message", last)
	}
	// The stalled reply persisted as a mid-turn assistant row, and the
	// check-in is a stored row the next request rides. Two probes fired
	// (stall + final) because no declaration ever made the final trusted.
	if n := countRows(t, us, convID, roleAssistant, "I found that the pulled row rendered"); n != 1 {
		t.Fatalf("mid-turn assistant rows for the stalled reply = %d, want 1", n)
	}
	if n := countRole(t, us, convID, roleCheckin); n != 2 {
		t.Fatalf("continuation check-in rows = %d, want 2 (stall + final probe, no declarations)", n)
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
	if n := countRole(t, us, convID, roleCheckin); n != 1 {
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
	if n := countRole(t, us, convID, roleCheckin); n != 0 {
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
	if n := countRole(t, us, convID, roleCheckin); n != 0 {
		t.Fatalf("continuation check-in rows = %d, want 0", n)
	}
}

// TestTurnContinuationProbeBudgetResetsOnActionWork: a probed call
// that executes an action tool resets the probe budget, so a SECOND
// stall in the same turn is probed again — one probe per stall
// episode, not one per turn.
func TestTurnContinuationProbeBudgetResetsOnActionWork(t *testing.T) {
	a, us, convID, fp := continuationSetup(t, "mistral-5-nano", []provider.Result{
		{Text: "checking", ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "fake_echo", Arguments: `{"x":1}`}}},
		{Text: "stall one"},
		{Text: "resuming", ToolCalls: []provider.ToolCall{{ID: "call_2", Name: "fake_echo", Arguments: `{"x":2}`}}},
		{Text: "stall two"},
		{Text: "resuming again", ToolCalls: []provider.ToolCall{{ID: "call_3", Name: "fake_echo", Arguments: `{"x":3}`}}},
		{Text: "done"},
		// The reset budget probes the final too; its text-only
		// verdict is accepted.
		{Text: "done"},
	})
	_, reply, err := a.Turn(context.Background(), "u1", convID, "use the tool", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "done" {
		t.Fatalf("reply = %q, want the final call's text after two probed stalls", reply)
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
	if last := calls[4].Messages[len(calls[4].Messages)-1]; last.Role != provider.RoleUser || !strings.HasPrefix(last.Text, "Continuation check:") {
		t.Fatalf("second probed call tail = %+v, want the continuation check-in as a USER message", last)
	}
	if n := countRole(t, us, convID, roleCheckin); n != 3 {
		t.Fatalf("continuation check-in rows = %d, want 3 (two stalls + final, budget reset by action work between)", n)
	}
	for _, stall := range []string{"stall one", "stall two"} {
		if n := countRows(t, us, convID, roleAssistant, stall); n != 1 {
			t.Fatalf("mid-turn assistant rows for %q = %d, want 1", stall, n)
		}
	}
}

// TestTurnContinuationProbeEarnedHundredSkipsProbe: a 100% declaration
// made after action work is a trusted done — the following text-only
// reply is accepted with no probe.
func TestTurnContinuationProbeEarnedHundredSkipsProbe(t *testing.T) {
	a, us, convID, fp := continuationSetup(t, "mistral-5-nano", []provider.Result{
		{Text: "checking", ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "fake_echo", Arguments: `{"x":1}`}}},
		declResult(100, "done"),
		{Text: "final"},
	})
	_, reply, err := a.Turn(context.Background(), "u1", convID, "use the tool", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "final" {
		t.Fatalf("reply = %q, want %q", reply, "final")
	}
	var calls []provider.ChatRequest
	for _, c := range fp.allCalls() {
		if !isCheckpointRequest(c) {
			calls = append(calls, c)
		}
	}
	if len(calls) != 3 {
		t.Fatalf("chat provider calls = %d, want 3 (tool, earned 100%% declaration, final)", len(calls))
	}
	if n := countRole(t, us, convID, roleCheckin); n != 0 {
		t.Fatalf("continuation check-in rows = %d, want 0 (trusted done skips the probe)", n)
	}
}

// TestTurnContinuationProbeUnEarnedHundredReprobed: a 100% declaration
// with no action work since the previous declaration is a flip, not
// evidence — the following text-only reply is probed.
func TestTurnContinuationProbeUnEarnedHundredReprobed(t *testing.T) {
	a, us, convID, fp := continuationSetup(t, "mistral-5-nano", []provider.Result{
		{Text: "checking", ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "fake_echo", Arguments: `{"x":1}`}}},
		declResult(60, "do more"),
		declResult(100, "done"),
		{Text: "premature"},
		{Text: "resuming", ToolCalls: []provider.ToolCall{{ID: "call_2", Name: "fake_echo", Arguments: `{"x":2}`}}},
		{Text: "done"},
	})
	_, reply, err := a.Turn(context.Background(), "u1", convID, "use the tool", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "done" {
		t.Fatalf("reply = %q, want %q (the unearned 100%% must not end the turn)", reply, "done")
	}
	var calls []provider.ChatRequest
	for _, c := range fp.allCalls() {
		if !isCheckpointRequest(c) {
			calls = append(calls, c)
		}
	}
	if len(calls) != 6 {
		t.Fatalf("chat provider calls = %d, want 6 (tool, 60%%, unearned 100%%, premature text, probed tool, done)", len(calls))
	}
	if n := countRole(t, us, convID, roleCheckin); n != 1 {
		t.Fatalf("continuation check-in rows = %d, want 1 (the unearned 100%% was probed)", n)
	}
}

// TestTurnContinuationProbeBelowHundredNamesStep: the probe names the
// last declaration's percent and next step, and a declaration-only
// verdict that earns 100% lets the following final through unprobed.
func TestTurnContinuationProbeBelowHundredNamesStep(t *testing.T) {
	a, us, convID, fp := continuationSetup(t, "mistral-5-nano", []provider.Result{
		{Text: "checking", ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "fake_echo", Arguments: `{"x":1}`}}},
		declResult(60, "run the second check"),
		{Text: "stall"},
		{Text: "resuming", ToolCalls: []provider.ToolCall{{ID: "call_2", Name: "fake_echo", Arguments: `{"x":2}`}}},
		declResult(100, "done"),
		{Text: "final"},
	})
	_, reply, err := a.Turn(context.Background(), "u1", convID, "use the tool", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "final" {
		t.Fatalf("reply = %q, want %q", reply, "final")
	}
	var calls []provider.ChatRequest
	for _, c := range fp.allCalls() {
		if !isCheckpointRequest(c) {
			calls = append(calls, c)
		}
	}
	if len(calls) != 6 {
		t.Fatalf("chat provider calls = %d, want 6 (tool, 60%%, stall, probed tool, earned 100%%, final)", len(calls))
	}
	last := calls[3].Messages[len(calls[3].Messages)-1]
	if !strings.HasPrefix(last.Text, "Continuation check:") || !strings.Contains(last.Text, "60%") || !strings.Contains(last.Text, "run the second check") {
		t.Fatalf("probed call tail = %q, want the check-in naming the 60%% declaration and its next step", last.Text)
	}
	if n := countRole(t, us, convID, roleCheckin); n != 1 {
		t.Fatalf("continuation check-in rows = %d, want 1 (earned 100%% lets the final through)", n)
	}
}
