package agent

import (
	"context"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/provider"
)

// TestTurnLockSerializesConcurrentTurns: two turns of one conversation
// (an interactive turn and a wake landing mid-turn) must not run their
// loops concurrently — the scheduler serializes by model slot, so
// without the per-conversation lock both re-read the same history and
// both persist the same final answer. The second turn waits and runs
// only after the first settles: the rows land strictly grouped.
func TestTurnLockSerializesConcurrentTurns(t *testing.T) {
	a, us, convID, _ := continuationSetup(t, "glimmer-1.5", []provider.Result{
		{Text: "checking", ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "fake_echo", Arguments: `{"x":1}`}}},
		{Text: "final answer", Reasoning: "think"},
		{Text: "checking", ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "fake_echo", Arguments: `{"x":1}`}}},
		{Text: "final answer", Reasoning: "think"},
	})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := a.Turn(context.Background(), "u1", convID, "use the tool", nil, nil, 0); err != nil {
				t.Errorf("Turn: %v", err)
			}
		}()
	}
	wg.Wait()
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var seq []string
	for _, m := range msgs {
		seq = append(seq, m.Role+":"+m.Content)
	}
	want := []string{
		"user:use the tool",
		"assistant:checking",
		"assistant:final answer",
		"user:use the tool",
		"assistant:checking",
		"assistant:final answer",
	}
	if len(seq) < len(want) {
		t.Fatalf("rows = %v, want at least %v", seq, want)
	}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("rows = %v, want strictly grouped %v", seq, want)
		}
	}
}
