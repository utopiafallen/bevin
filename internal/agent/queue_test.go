package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/profile"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// newQueueTestAgent builds the standard test agent with the onQueueDelivery
// seam captured (the count is the delivery's server-visible signal).
func newQueueTestAgent(t *testing.T) (*Agent, *config.ServerConfig, *int) {
	t.Helper()
	a, cfg, _ := newTestAgent(t)
	var mu sync.Mutex
	n := 0
	a.onQueueDelivery = func(handle, convID string) {
		mu.Lock()
		n++
		mu.Unlock()
	}
	return a, cfg, &n
}

func deliveryCount(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}

// headerRowBeforeUser reports whether the mid-turn steering header (the
// midTurnSteerHeader roleCheckin row) lands IMMEDIATELY before the user
// row with the given content in the persisted history (the MID-TURN
// STEERING seam: the header precedes every mid-turn-delivered user row).
func headerRowBeforeUser(msgs []store.Message, userContent string) bool {
	for i, m := range msgs {
		if m.Role == roleCheckin && m.Content == midTurnSteerHeader &&
			i+1 < len(msgs) && msgs[i+1].Role == roleUser && msgs[i+1].Content == userContent {
			return true
		}
	}
	return false
}

// TestQueueTurnStartDelivery is the INTERACTIVE turn's start path: the turn
// delivers the queued row it was started from (the row is the turn's input —
// the P3 user row is built from the row's content, not the Turn arguments),
// and the row is marked delivered after the P3 row persists (the P23 idiom).
func TestQueueTurnStartDelivery(t *testing.T) {
	a, _, delivered := newQueueTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"ok"}}
	a.providers["m1"] = fp

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	q, err := us.EnqueueUserMessage(convID, "the queued question", nil, nil, "")
	if err != nil {
		t.Fatalf("EnqueueUserMessage: %v", err)
	}

	// The INTERACTIVE call: the Turn arguments are empty — the queue row is
	// the input (the server passes the row's id, not its content).
	_, reply, err := a.Turn(context.Background(), "u1", convID, "", nil, nil, q.ID)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "ok" {
		t.Fatalf("reply = %q, want %q", reply, "ok")
	}
	// The P3 user row is the row's content (verbatim — the turn did not
	// persist the empty Turn argument).
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var userText string
	for _, m := range msgs {
		if m.Role == roleUser {
			userText = m.Content
		}
	}
	if userText != "the queued question" {
		t.Fatalf("user row = %q, want the queued row's content verbatim", userText)
	}
	// No steering header on the TURN-START delivery (the row is the turn's
	// input, not mid-turn steering of in-flight work): no checkin row.
	for _, m := range msgs {
		if m.Role == roleCheckin {
			t.Fatalf("unexpected checkin row %q — the turn-start delivery carries no steering header", m.Content)
		}
	}
	// The queue row is marked delivered (the lifecycle record; the P3 row is
	// the delivery).
	row, err := us.GetQueuedUserMessage(q.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != store.QueuedUserDelivered || row.DeliveredAt == "" {
		t.Fatalf("queue row = %+v, want delivered + stamped", row)
	}
	if got := deliveryCount(delivered); got != 1 {
		t.Fatalf("onQueueDelivery fired %d time(s), want 1 (the turn-start delivery)", got)
	}
}

// TestQueueTurnStartCanceledRow is the delete-before-start edge: the user
// cancels the queued row while the turn waits for the slot — the turn carries
// no user message (the sentinel, no P3 row, no model call).
func TestQueueTurnStartCanceledRow(t *testing.T) {
	a, _, delivered := newQueueTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"ok"}}
	a.providers["m1"] = fp

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	q, err := us.EnqueueUserMessage(convID, "deleted mid-flight", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.CancelQueuedUserMessage(q.ID); err != nil {
		t.Fatal(err)
	}

	_, _, err = a.Turn(context.Background(), "u1", convID, "", nil, nil, q.ID)
	if !errors.Is(err, errQueuedCanceled) {
		t.Fatalf("Turn err = %v, want errQueuedCanceled (the row was deleted before the turn started)", err)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Role == roleUser {
			t.Fatalf("a user row was persisted (%q) — a canceled row must carry no message", m.Content)
		}
	}
	if got := fp.callCount(); got != 0 {
		t.Fatalf("%d model call(s), want 0 (a canceled turn makes no calls)", got)
	}
	if got := deliveryCount(delivered); got != 0 {
		t.Fatalf("onQueueDelivery fired %d time(s), want 0 (nothing was delivered)", got)
	}
}

// TestQueueMidLoopInjection is the MID-TOOL-LOOP seam: a queued user message
// is injected at a batch boundary — its P3 row lands in history AFTER the
// tool result and BEFORE the model's next reply (the wire order), the queue
// row is marked delivered, and the next model call carries the row (the
// request builder re-reads history — a strict prefix extension).
func TestQueueMidLoopInjection(t *testing.T) {
	a, _, delivered := newQueueTestAgent(t)
	defer a.Close()
	// The first call issues a tool call; the reply cycle then answers.
	fp := &fakeProvider{
		replies:   []string{"narration", "final"},
		toolCalls: []provider.ToolCall{{Name: "t", Arguments: `{}`}},
	}
	a.providers["m1"] = fp
	if err := a.tools.Register(Tool{Name: "t", Execute: func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
		return "t result", nil
	}}); err != nil {
		t.Fatal(err)
	}

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// The user's steering message, queued while the turn is (about to be)
	// running — the batch boundary below delivers it.
	q, err := us.EnqueueUserMessage(convID, "steer: skip the tool", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	// A NON-interactive turn (queueID=0): its user message is the raw text;
	// the QUEUED row is delivered at the first batch boundary.
	_, reply, err := a.Turn(context.Background(), "u1", convID, "go", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "final" {
		t.Fatalf("reply = %q, want %q", reply, "final")
	}
	// Wire order: the injected row is BETWEEN the tool result and the final
	// assistant reply.
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, m := range msgs {
		if m.Role == roleUser || m.Role == roleAssistant {
			rows = append(rows, m.Role+":"+m.Content)
		}
	}
	// user:go, assistant:narration (the tool-call row), user:steer (injected),
	// assistant:final.
	wantSub := []string{"user:go", "assistant:narration", "user:steer: skip the tool", "assistant:final"}
	found := 0
	for _, r := range rows {
		if found < len(wantSub) && r == wantSub[found] {
			found++
		}
	}
	if found != len(wantSub) {
		t.Fatalf("rows = %v, want the injected row between the tool call and the final reply (%v)", rows, wantSub)
	}
	// The steering header (MID-TURN STEERING): a UI-hidden roleCheckin row
	// immediately PRECEDES the injected user row — the harness's own
	// instruction (respond + continue, stop only on an explicit stop
	// request); the user's text is never rewritten.
	if !headerRowBeforeUser(msgs, "steer: skip the tool") {
		t.Fatalf("rows = %v, want the steering header checkin row immediately before the injected user row", rows)
	}
	// The SECOND model call (after the injection) carried the steering row.
	calls := fp.allCalls()
	if len(calls) < 2 {
		t.Fatalf("%d model calls, want >= 2", len(calls))
	}
	sawSteer := false
	sawHeaderBeforeSteer := false
	for i, m := range calls[1].Messages {
		if m.Role == provider.RoleUser && strings.Contains(m.Text, "steer: skip the tool") {
			sawSteer = true
		}
		if m.Role == provider.RoleUser && m.Text == midTurnSteerHeader &&
			i+1 < len(calls[1].Messages) && strings.Contains(calls[1].Messages[i+1].Text, "steer: skip the tool") {
			sawHeaderBeforeSteer = true
		}
	}
	if !sawSteer {
		t.Fatalf("second model call did not carry the injected row — the steering was lost")
	}
	if !sawHeaderBeforeSteer {
		t.Fatalf("second model call did not carry the steering header row before the injected row")
	}
	// The queue row is delivered (exactly one delivery, one signal).
	row, err := us.GetQueuedUserMessage(q.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != store.QueuedUserDelivered {
		t.Fatalf("queue row = %q, want delivered", row.State)
	}
	if got := deliveryCount(delivered); got != 1 {
		t.Fatalf("onQueueDelivery fired %d time(s), want 1", got)
	}
}

// TestQueueFinalAnswerExtension is the FINAL-ANSWER seam: the model's final
// answer is final ONLY when the queue is empty — a queued message extends the
// turn (the answer persists as a MID-TURN row, the injected row lands after
// it, and the model answers the new message).
func TestQueueFinalAnswerExtension(t *testing.T) {
	a, _, delivered := newQueueTestAgent(t)
	defer a.Close()
	// No tool calls: call 1 is a final answer, call 2 answers the steering.
	fp := &fakeProvider{replies: []string{"first answer", "second answer"}}
	a.providers["m1"] = fp

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	q, err := us.EnqueueUserMessage(convID, "actually, do this instead", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	_, reply, err := a.Turn(context.Background(), "u1", convID, "go", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	// The turn EXTENDED: the reply is the answer to the steering, not the
	// first (would-have-been final) answer.
	if reply != "second answer" {
		t.Fatalf("reply = %q, want %q (the turn extended on the queued message)", reply, "second answer")
	}
	// Wire order: user:go, assistant:first answer (mid-turn), user:steering
	// (injected), assistant:second answer (the reply).
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, m := range msgs {
		if m.Role == roleUser || m.Role == roleAssistant {
			rows = append(rows, m.Role+":"+m.Content)
		}
	}
	wantSub := []string{
		"user:go",
		"assistant:first answer",
		"user:actually, do this instead",
		"assistant:second answer",
	}
	found := 0
	for _, r := range rows {
		if found < len(wantSub) && r == wantSub[found] {
			found++
		}
	}
	if found != len(wantSub) {
		t.Fatalf("rows = %v, want the extended sequence %v", rows, wantSub)
	}
	// The steering header (MID-TURN STEERING): the injected user row is
	// mid-turn (the turn extended on it), so it is preceded by the
	// hidden checkin header row.
	if !headerRowBeforeUser(msgs, "actually, do this instead") {
		t.Fatalf("rows = %v, want the steering header checkin row immediately before the injected user row", rows)
	}
	// The SECOND model call carried the extended prefix (the first answer as
	// a plain assistant row + the injected steering row).
	calls := fp.allCalls()
	if len(calls) < 2 {
		t.Fatalf("%d model calls, want >= 2 (the extension)", len(calls))
	}
	var sawFirst, sawSteer, sawHeader bool
	for i, m := range calls[1].Messages {
		switch {
		case m.Role == provider.RoleAssistant && m.Text == "first answer":
			sawFirst = true
		case m.Role == provider.RoleUser && strings.Contains(m.Text, "actually, do this instead"):
			sawSteer = true
		case m.Role == provider.RoleUser && m.Text == midTurnSteerHeader:
			sawHeader = i+1 < len(calls[1].Messages) &&
				strings.Contains(calls[1].Messages[i+1].Text, "actually, do this instead")
		}
	}
	if !sawFirst || !sawSteer {
		t.Fatalf("second call missing the extended prefix (sawFirst=%v sawSteer=%v)", sawFirst, sawSteer)
	}
	if !sawHeader {
		t.Fatalf("second call did not carry the steering header row before the injected row")
	}
	// Exactly one delivery (the extension), and the row is marked.
	if got := deliveryCount(delivered); got != 1 {
		t.Fatalf("onQueueDelivery fired %d time(s), want 1", got)
	}
	row, err := us.GetQueuedUserMessage(q.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != store.QueuedUserDelivered {
		t.Fatalf("queue row = %q, want delivered", row.State)
	}
}

// TestQueueHeldNotDelivered is the HEAD-HOLD rule: a held head (the user is
// editing it) is never popped at a boundary — the loop continues as normal,
// the row stays queued (the turn completes without it), and no delivery
// signal fires.
func TestQueueHeldNotDelivered(t *testing.T) {
	a, _, delivered := newQueueTestAgent(t)
	defer a.Close()
	// A tool-call turn: the batch boundary is a delivery point.
	fp := &fakeProvider{
		replies:   []string{"narration", "final"},
		toolCalls: []provider.ToolCall{{Name: "t", Arguments: `{}`}},
	}
	a.providers["m1"] = fp
	if err := a.tools.Register(Tool{Name: "t", Execute: func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
		return "t result", nil
	}}); err != nil {
		t.Fatal(err)
	}

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	q, err := us.EnqueueUserMessage(convID, "being edited", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetQueuedUserMessageHeld(q.ID, true); err != nil {
		t.Fatal(err)
	}

	// The turn runs to completion (the held head does not block the loop).
	_, reply, err := a.Turn(context.Background(), "u1", convID, "go", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "final" {
		t.Fatalf("reply = %q, want %q (the held head must not alter the turn)", reply, "final")
	}
	// The row is STILL queued (not delivered, not held-cleared by the turn).
	row, err := us.GetQueuedUserMessage(q.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != store.QueuedUserQueued || !row.Held {
		t.Fatalf("queue row = %+v, want still queued + held (the loop must not pop it)", row)
	}
	// No user row with the held content was injected.
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Role == roleUser && strings.Contains(m.Content, "being edited") {
			t.Fatalf("the held row was delivered (user row %q) — the hold must block it", m.Content)
		}
	}
	if got := deliveryCount(delivered); got != 0 {
		t.Fatalf("onQueueDelivery fired %d time(s), want 0 (the head is held)", got)
	}
}

// TestQueueStopRescind is the no-progress RESCIND: the model is stuck in a
// tool loop (the same action + result repeating), the no-progress detector
// crosses its threshold, and — instead of the forced text-only stop — a queued
// user message is delivered at the stop point (the user's new input breaks
// the no-progress state): the accumulator resets, the tools stay on the wire,
// and the turn completes on the steering's answer.
func TestQueueStopRescind(t *testing.T) {
	a, cfg, delivered := newQueueTestAgent(t)
	defer a.Close()
	// Aggressive detection: the same action/result repeated twice in a small
	// window crosses the confidence threshold quickly (the real defaults are
	// 5/10/5 — this just compresses the loop so the test is deterministic
	// and fast).
	cfg.NoProgress = config.NoProgress{RepeatN: 2, Window: 2, StateK: 2}
	// Calibration: the scenario's estimate (frozen system prompt + tool
	// schemas + the steering header row, ≈1250 after the coreUI file-
	// link guidance, 2026-12-10) must stay under the budget (2000), so
	// the loop never compacts mid-scenario (a mid-loop compaction would
	// consume a reply from the fake's cycle and derail the rescind). If
	// the base prompt or the tool set grows past the margin, raise
	// MaxContext.
	cfg.Models[0].MaxContext = 2500
	if got := summarizeBudget(cfg.Models[0].MaxContext, profile.Default()); got != 2000 {
		t.Fatalf("test calibration: budget = %d, want 2000 (recalibrate MaxContext)", got)
	}

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// The stuck model: it repeats the same tool call (same args, same
	// result) until the steering row appears in its request, then answers.
	// The steering row is enqueued FROM THE TOOL (the user sends it while
	// the loop is stuck) — after two repetitions, so the no-progress
	// detector has seen enough to fire.
	var mu sync.Mutex
	var execs int
	if err := a.tools.Register(Tool{Name: "stuck", Execute: func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
		mu.Lock()
		execs++
		n := execs
		mu.Unlock()
		if n == 2 {
			if _, err := us.EnqueueUserMessage(convID, "stop looping, answer", nil, nil, ""); err != nil {
				t.Errorf("enqueue from tool: %v", err)
			}
		}
		return "same result", nil
	}}); err != nil {
		t.Fatal(err)
	}
	fp := &fakeProvider{
		toolCalls:        []provider.ToolCall{{Name: "stuck", Arguments: `{}`}},
		toolCallsGatedOn: "stop looping, answer",
		// Three entries: the tool-call rides consume cycle positions too
		// (calls 1-2 ride the stuck tool; call 3 is the first gated
		// answer).
		replies: []string{"stuck narration", "stuck narration 2", "the answer"},
	}
	a.providers["m1"] = fp

	_, reply, err := a.Turn(context.Background(), "u1", convID, "go", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	// The turn COMPLETED on the steering's answer — it was not force-stopped
	// (a stopped reply would be the narration + the "stopped, not done"
	// notice, never the steering's answer).
	if reply != "the answer" {
		t.Fatalf("reply = %q, want %q (the queued message must have rescinded the stop and steered the turn)", reply, "the answer")
	}
	if strings.Contains(reply, "stopped") {
		t.Fatalf("reply carries the stopped notice (%q) — the stop was not rescinded", reply)
	}
	// The steering row landed in history before the final answer.
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var lastUser, lastAssistant string
	for _, m := range msgs {
		switch m.Role {
		case roleUser:
			lastUser = m.Content
		case roleAssistant:
			lastAssistant = m.Content
		}
	}
	if lastUser != "stop looping, answer" {
		t.Fatalf("last user row = %q, want the steering message", lastUser)
	}
	if lastAssistant != "the answer" {
		t.Fatalf("last assistant row = %q, want the steering's answer", lastAssistant)
	}
	// The rescind is a MID-TURN delivery: the steering row is preceded by
	// the hidden steering header row.
	if !headerRowBeforeUser(msgs, "stop looping, answer") {
		var all []string
		for _, m := range msgs {
			all = append(all, m.Role+":"+m.Content)
		}
		t.Fatalf("rows = %v, want the steering header checkin row immediately before the steering user row", all)
	}
	// The steering's queue row is delivered, and exactly one delivery
	// happened (the rescind — the earlier batch boundaries saw an empty
	// queue).
	rows, err := us.ListQueuedUserMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("queue still has %d row(s) after the turn — the steering must be delivered", len(rows))
	}
	if got := deliveryCount(delivered); got != 1 {
		t.Fatalf("onQueueDelivery fired %d time(s), want 1 (the rescind)", got)
	}
	// The tool actually looped (the stuck scenario was real, not short-
	// circuited): at least the two executions that armed the detector.
	mu.Lock()
	n := execs
	mu.Unlock()
	if n < 2 {
		t.Fatalf("stuck tool executed %d time(s), want >= 2 (the no-progress scenario must have played out)", n)
	}
}

// TestQueueTurnStartFIFO pins the survivor case: the queue holds a
// survivor row (from an earlier errored/aborted turn) and the user then
// sends a fresh row. The interactive turn's input is the SURVIVOR (the
// head — strict FIFO); the fresh row rides the first batch boundary.
func TestQueueTurnStartFIFO(t *testing.T) {
	a, cfg, _ := newQueueTestAgent(t)
	defer a.Close()
	_ = cfg
	// A tool-call turn: the batch boundary is a delivery point.
	fp := &fakeProvider{
		replies:   []string{"narration", "final"},
		toolCalls: []provider.ToolCall{{Name: "t", Arguments: `{}`}},
	}
	a.providers["m1"] = fp
	if err := a.tools.Register(Tool{Name: "t", Execute: func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
		return "t result", nil
	}}); err != nil {
		t.Fatal(err)
	}

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "fifo")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.EnqueueUserMessage(convID, "survivor", nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	fresh, err := us.EnqueueUserMessage(convID, "fresh", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}

	// The interactive turn was started for the FRESH row, but the
	// SURVIVOR leads (it is the head — strict FIFO).
	_, reply, err := a.Turn(context.Background(), "u1", convID, "ignored", nil, nil, fresh.ID)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "final" {
		t.Fatalf("reply = %q, want %q", reply, "final")
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, m := range msgs {
		rows = append(rows, m.Role+": "+strings.SplitN(m.Content, "\n", 2)[0])
	}
	// (The tool RESULT is not a message row — it rides the P7 table under
	// the assistant carrier row.) The fresh row's mid-turn delivery is
	// preceded by the steering header (the checkin row); the survivor
	// (the turn's input) is not.
	want := []string{
		"user: survivor",
		"assistant: narration",
		"checkin: " + midTurnSteerHeader,
		"user: fresh",
		"assistant: final",
	}
	if len(rows) != len(want) {
		t.Fatalf("row sequence = %v, want %v", rows, want)
	}
	for i, w := range want {
		if rows[i] != w {
			t.Fatalf("row %d = %q, want %q (sequence %v)", i, rows[i], w, rows)
		}
	}
	// Both rows are delivered (the survivor at the start, the fresh at the
	// boundary).
	left, err := us.ListQueuedUserMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("queue still has %d row(s), want empty", len(left))
	}
}
