package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/profile"
)

// TestCompactIfNeededLoopsWindowsOverLargeDelta pins the windowed fold: a
// delta far larger than the budget folds in several checkpoint windows,
// each window chaining the previous window's transient summary, and the
// loop writes exactly one summary row and no directive rows. The next
// live request then carries only that summary + the verbatim tail.
func TestCompactIfNeededLoopsWindowsOverLargeDelta(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.Models[0].MaxContext = 1000 // budget 800
	fp := &fakeProvider{summarizeReply: "the folded summary"}
	a.providers["m1"] = fp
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
	conv.FrozenSystemPrompt = "sys" // keep the window math small and deterministic
	// 8 long pairs: the un-summarized delta (11 messages) estimates well
	// over the 800-token budget, so one window cannot hold it.
	long := strings.Repeat("word ", 100) // ~500 chars each side
	for i := 0; i < 8; i++ {
		if _, err := us.AppendMessage(convID, roleUser, long, "", "", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := us.AppendMessage(convID, roleAssistant, long, "", "", &conv.ActiveModelID); err != nil {
			t.Fatal(err)
		}
	}
	_, _, compacted, err := a.compactIfNeeded(context.Background(), us, "u1", conv, fp, "m1", 9999, profile.Default(), false, nil, nil)
	if err != nil {
		t.Fatalf("compactIfNeeded: %v", err)
	}
	if !compacted {
		t.Fatal("compacted = false — the large delta must fold")
	}
	if n := fp.callCount(); n < 2 {
		t.Fatalf("%d checkpoint calls, want >= 2 (the delta exceeds one window)", n)
	}
	// The second window must chain the first window's transient summary
	// in the summary slot (not the stored summary — there is none).
	if len(fp.calls) < 2 || len(fp.calls[1].System) != 2 || !strings.Contains(fp.calls[1].System[1].Text, "the folded summary") {
		t.Fatalf("second window System = %+v, want the transient summary chained in the slot", fp.calls[1].System)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var summaries, checkpointRows int
	for _, m := range msgs {
		switch m.Role {
		case roleSummary:
			summaries++
		case roleCheckpoint:
			checkpointRows++
		}
	}
	if summaries != 1 || checkpointRows != 0 {
		t.Fatalf("summaries = %d, checkpoint rows = %d — want exactly one summary append and no directive rows", summaries, checkpointRows)
	}
	// The next live request: summary + verbatim tail only.
	tcMap, err := toolCallsForMessages(us, msgs)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := buildRequest(conv, msgs, profile.Default(), tcMap, "")
	if len(req.Messages) != profile.Default().KeepLastMessages {
		t.Fatalf("post-compaction request sent %d messages, want the %d verbatim tail only", len(req.Messages), profile.Default().KeepLastMessages)
	}
}

// TestCompactIfNeededHalvesWindowOnOverflow pins the shrink retry: a
// window that overflows (the estimate undercounted) is retried halved,
// and the messages the shrink left behind are folded by the NEXT
// window, not skipped.
func TestCompactIfNeededHalvesWindowOnOverflow(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.Models[0].MaxContext = 1000
	fp := &fakeProvider{
		summarizeReply: "the folded summary",
		callErrs:       []error{errors.New("request (900 tokens) exceeds the available context size (524,288)")},
	}
	a.providers["m1"] = fp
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
	conv.FrozenSystemPrompt = "sys"                 // keep the window math small and deterministic
	seedTurns(t, us, convID, conv.ActiveModelID, 4) // 8 messages, 3 to fold
	_, _, compacted, err := a.compactIfNeeded(context.Background(), us, "u1", conv, fp, "m1", 9999, profile.Default(), false, nil, nil)
	if err != nil {
		t.Fatalf("compactIfNeeded: %v", err)
	}
	if !compacted {
		t.Fatal("compacted = false — the halved window must fold and the loop must finish")
	}
	if n := fp.callCount(); n != 3 {
		t.Fatalf("%d calls, want 3 (overflow + halved retry + the remaining messages)", n)
	}
	// The window shapes pin the shrink: the first attempt carried all 3
	// to-fold messages, the halved retry carried 1, and the loop's next
	// window carried the 2 the shrink left behind — nothing skipped.
	wantLens := []int{3, 1, 2}
	for i, want := range wantLens {
		if got := len(fp.calls[i].Messages) - 1; got != want {
			t.Fatalf("call %d carried %d messages before the directive, want %d", i, got, want)
		}
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var summaries int
	for _, m := range msgs {
		if m.Role == roleSummary {
			summaries++
		}
	}
	if summaries != 1 {
		t.Fatalf("summaries = %d, want 1", summaries)
	}
}
