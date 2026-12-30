package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/profile"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// agentMsgRowCount counts the delivery rows in convID whose stored
// content contains sub (the mid-loop delivery's persisted footprint).
func agentMsgRowCount(t *testing.T, us *store.UserStore, convID, sub string) int {
	t.Helper()
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range msgs {
		if m.Role == roleAgentMsg && strings.Contains(m.Content, sub) {
			n++
		}
	}
	return n
}

// TestAgentMsgMidLoopVisibleNextIteration is the mid-loop delivery pin:
// a wakeable agent message sent while a tool loop is running lands as
// an agentmsg row at the batch boundary and rides the NEXT iteration's
// request (history is re-read), while R1 note and heartbeat stay
// pending. The turn-end / next-turn fallbacks then deliver the note
// exactly once and never duplicate the mid-loop delivery.
func TestAgentMsgMidLoopVisibleNextIteration(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{
		replies:   []string{"narration", "final", "second-turn"},
		toolCalls: []provider.ToolCall{{Name: "peer", Arguments: `{}`}},
	}
	a.providers["m1"] = fp

	sender, err := a.CreateConversation(context.Background(), "u1", "peer", "m1", "")
	if err != nil {
		t.Fatalf("CreateConversation(sender): %v", err)
	}
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}

	// The peer's messages arrive DURING the loop (from the tool — the
	// same seam the queue tests use for a mid-turn enqueue): a question
	// (wakeable for R1), a note (user-turn gate for R1) and a heartbeat
	// (never wakes / never mid-loop).
	var mu sync.Mutex
	ids := map[string]int64{}
	if err := a.tools.Register(Tool{Name: "peer", Execute: func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
		mu.Lock()
		first := len(ids) == 0
		mu.Unlock()
		if first {
			for _, kv := range []struct{ key, kind, text string }{
				{"question", store.AgentMsgQuestion, "mid-loop: answer this now"},
				{"note", store.AgentMsgNote, "mid-loop note: context only"},
				{"heartbeat", store.AgentMsgHeartbeat, "mid-loop heartbeat: ping"},
			} {
				msg, serr := us.SendAgentMessage(sender, convID, kv.text, kv.kind, "", nil)
				if serr != nil {
					t.Errorf("SendAgentMessage(%s): %v", kv.key, serr)
					return "peer result", nil
				}
				mu.Lock()
				ids[kv.key] = msg.ID
				mu.Unlock()
			}
		}
		return "peer result", nil
	}}); err != nil {
		t.Fatal(err)
	}

	_, reply, err := a.Turn(context.Background(), "u1", convID, "go", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "final" {
		t.Fatalf("reply = %q, want %q", reply, "final")
	}
	// The second model call (after the batch boundary) carried the
	// framed question — the delivery row rode the re-read history.
	calls := fp.allCalls()
	if len(calls) < 2 {
		t.Fatalf("%d model calls, want >= 2", len(calls))
	}
	if !reqHasUser(calls[1], "bevin from conversation", "kind=question", "mid-loop: answer this now") {
		t.Fatalf("second model call did not carry the mid-loop-delivered question:\n%+v", calls[1].Messages)
	}
	// Only the question delivered (midloop ref); note + heartbeat
	// stay pending for the turn-start fallback.
	if got := agentMsgRowCount(t, us, convID, "mid-loop: answer this now"); got != 1 {
		t.Fatalf("question delivery rows = %d, want 1", got)
	}
	if got := agentMsgRowCount(t, us, convID, "mid-loop note"); got != 0 {
		t.Fatalf("R1 note delivery rows = %d, want 0 (user-turn gate)", got)
	}
	if got := agentMsgRowCount(t, us, convID, "mid-loop heartbeat"); got != 0 {
		t.Fatalf("heartbeat delivery rows = %d, want 0 (never mid-loop)", got)
	}
	for key, wantState := range map[string]string{
		"question":  store.AgentMsgDelivered,
		"note":      store.AgentMsgPending,
		"heartbeat": store.AgentMsgPending,
	} {
		mu.Lock()
		id := ids[key]
		mu.Unlock()
		row, gerr := us.GetAgentMessage(id)
		if gerr != nil {
			t.Fatal(gerr)
		}
		if row.State != wantState {
			t.Fatalf("%s state = %q, want %q", key, row.State, wantState)
		}
	}
	mu.Lock()
	qid := ids["question"]
	mu.Unlock()
	if qrow, _ := us.GetAgentMessage(qid); !strings.HasPrefix(qrow.DeliveryRef, "midloop:msg:") {
		t.Fatalf("question delivery_ref = %q, want the midloop path", qrow.DeliveryRef)
	}

	// The next user turn: the fallback delivers the note exactly once
	// (via=turn) and does NOT re-deliver the mid-loop question.
	_, reply, err = a.Turn(context.Background(), "u1", convID, "follow up", nil, nil, 0)
	if err != nil {
		t.Fatalf("second Turn: %v", err)
	}
	if reply != "second-turn" {
		t.Fatalf("second reply = %q, want %q", reply, "second-turn")
	}
	if got := agentMsgRowCount(t, us, convID, "mid-loop: answer this now"); got != 1 {
		t.Fatalf("question delivery rows after next turn = %d, want 1 (no double delivery)", got)
	}
	if got := agentMsgRowCount(t, us, convID, "mid-loop note"); got != 1 {
		t.Fatalf("note delivery rows after next turn = %d, want 1 (turn-start fallback)", got)
	}
	mu.Lock()
	nid := ids["note"]
	mu.Unlock()
	if nrow, _ := us.GetAgentMessage(nid); !strings.HasPrefix(nrow.DeliveryRef, "turn:msg:") {
		t.Fatalf("note delivery_ref = %q, want the turn-start (turn) path", nrow.DeliveryRef)
	}
}

// TestAgentMsgMidLoopWakeableKinds pins the kind matrix of
// deliverPendingAgentMessagesMidLoop directly: R2 (task-owned) takes
// note/question/result, R1 takes question/result only, and heartbeat
// never delivers mid-loop for either type.
func TestAgentMsgMidLoopWakeableKinds(t *testing.T) {
	kinds := []struct{ key, kind string }{
		{"note", store.AgentMsgNote},
		{"question", store.AgentMsgQuestion},
		{"result", store.AgentMsgResult},
		{"heartbeat", store.AgentMsgHeartbeat},
	}
	sendAll := func(t *testing.T, us *store.UserStore, from, to string) map[string]int64 {
		t.Helper()
		ids := map[string]int64{}
		for _, k := range kinds {
			msg, err := us.SendAgentMessage(from, to, "midloop-kind "+k.key, k.kind, "", nil)
			if err != nil {
				t.Fatalf("SendAgentMessage(%s): %v", k.key, err)
			}
			ids[k.key] = msg.ID
		}
		return ids
	}
	assertStates := func(t *testing.T, us *store.UserStore, ids map[string]int64, want map[string]string) {
		t.Helper()
		for key, wantState := range want {
			row, err := us.GetAgentMessage(ids[key])
			if err != nil {
				t.Fatal(err)
			}
			if row.State != wantState {
				t.Fatalf("%s state = %q, want %q", key, row.State, wantState)
			}
			if wantState == store.AgentMsgDelivered && !strings.HasPrefix(row.DeliveryRef, "midloop:msg:") {
				t.Fatalf("%s delivery_ref = %q, want the midloop path", key, row.DeliveryRef)
			}
		}
	}

	t.Run("R2", func(t *testing.T) {
		a, _, _ := newTestAgent(t)
		defer a.Close()
		us, err := a.userStore("u1")
		if err != nil {
			t.Fatal(err)
		}
		sender, err := a.CreateConversation(context.Background(), "u1", "peer", "m1", "")
		if err != nil {
			t.Fatal(err)
		}
		target, err := a.CreateConversation(context.Background(), "u1", "task: work", "", "")
		if err != nil {
			t.Fatal(err)
		}
		task, err := us.CreateTask("t", "d", "todo", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := us.SetTaskConversation(task.ID, target); err != nil {
			t.Fatal(err)
		}
		ids := sendAll(t, us, sender, target)
		n, err := a.deliverPendingAgentMessagesMidLoop(us, target)
		if err != nil {
			t.Fatalf("deliverPendingAgentMessagesMidLoop: %v", err)
		}
		if n != 3 {
			t.Fatalf("delivered = %d, want 3 (note/question/result)", n)
		}
		assertStates(t, us, ids, map[string]string{
			"note": store.AgentMsgDelivered, "question": store.AgentMsgDelivered,
			"result": store.AgentMsgDelivered, "heartbeat": store.AgentMsgPending,
		})
		if got := agentMsgRowCount(t, us, target, "midloop-kind heartbeat"); got != 0 {
			t.Fatalf("heartbeat delivery rows = %d, want 0", got)
		}
	})

	t.Run("R1", func(t *testing.T) {
		a, _, _ := newTestAgent(t)
		defer a.Close()
		us, err := a.userStore("u1")
		if err != nil {
			t.Fatal(err)
		}
		sender, err := a.CreateConversation(context.Background(), "u1", "peer", "m1", "")
		if err != nil {
			t.Fatal(err)
		}
		target, err := a.CreateConversation(context.Background(), "u1", "target", "m1", "")
		if err != nil {
			t.Fatal(err)
		}
		ids := sendAll(t, us, sender, target)
		n, err := a.deliverPendingAgentMessagesMidLoop(us, target)
		if err != nil {
			t.Fatalf("deliverPendingAgentMessagesMidLoop: %v", err)
		}
		if n != 2 {
			t.Fatalf("delivered = %d, want 2 (question/result only)", n)
		}
		assertStates(t, us, ids, map[string]string{
			"note": store.AgentMsgPending, "question": store.AgentMsgDelivered,
			"result": store.AgentMsgDelivered, "heartbeat": store.AgentMsgPending,
		})
	})
}

// TestAgentMsgMidLoopPingPongStillStops pins guardrail 3: a peer
// message delivered mid-loop does NOT reset the no-progress
// accumulator. A model that keeps repeating the same call while a
// wakeable peer message arrives on EVERY execution (the ping-pong)
// still trips the no-progress stop — the messages were delivered, but
// they did not rescue the stuck trajectory.
func TestAgentMsgMidLoopPingPongStillStops(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.NoProgress = config.NoProgress{RepeatN: 2, Window: 2, StateK: 2}
	cfg.Models[0].MaxContext = 2500
	if got := summarizeBudget(cfg.Models[0].MaxContext, profile.Default()); got != 2000 {
		t.Fatalf("test calibration: budget = %d, want 2000 (recalibrate MaxContext)", got)
	}

	sender, err := a.CreateConversation(context.Background(), "u1", "peer", "m1", "")
	if err != nil {
		t.Fatalf("CreateConversation(sender): %v", err)
	}
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	execs := 0
	if err := a.tools.Register(Tool{Name: "stuck", Execute: func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
		// A wakeable peer message on EVERY execution — the ping-pong.
		// If mid-loop delivery reset the accumulator, this turn would
		// never stop.
		if _, serr := us.SendAgentMessage(sender, convID, "ping-pong: still stuck?", store.AgentMsgQuestion, "", nil); serr != nil {
			t.Errorf("SendAgentMessage: %v", serr)
		}
		mu.Lock()
		execs++
		mu.Unlock()
		return "same result", nil
	}}); err != nil {
		t.Fatal(err)
	}
	fp := &fakeProvider{
		toolCalls:       []provider.ToolCall{{Name: "stuck", Arguments: `{}`}},
		alwaysToolCalls: true,
		replies:         []string{"stuck narration"},
	}
	a.providers["m1"] = fp

	_, reply, err := a.Turn(context.Background(), "u1", convID, "go", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	// The turn STOPPED on no progress (the stopped notice rides the
	// reply) — the mid-loop deliveries did not rescue it.
	if !strings.Contains(reply, "no observed progress") {
		t.Fatalf("reply = %q, want the no-progress stopped notice (mid-loop delivery must not reset the accumulator)", reply)
	}
	mu.Lock()
	n := execs
	mu.Unlock()
	if n < 2 {
		t.Fatalf("stuck tool executed %d time(s), want >= 2 (the ping-pong scenario must have played out)", n)
	}
	// The peer messages WERE delivered mid-loop (the guard is the
	// accumulator, not a delivery block) and none are left pending.
	if got := agentMsgRowCount(t, us, convID, "ping-pong: still stuck?"); got == 0 {
		t.Fatal("no mid-loop agentmsg delivery rows — the ping-pong never delivered")
	}
	pending, err := us.PendingAgentMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("%d pending agent messages left after the turn, want 0", len(pending))
	}
}
