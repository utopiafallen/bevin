package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// The acceptance tests for agent messaging v2 (spec §12): the unified
// transport end to end — post-backs as marked agentmsg rows, the wake
// runner (its scheduling, deferral, and the deadline's cancel), reply-to
// addressing, the sender receipts (state only — never a model turn), the
// pair cap, the attach validation, and the terminal-state no-op.

// recordingGate is a gateProvider that ALSO records each Chat request
// (the tests that need to inspect a held turn's wire message).
type recordingGate struct {
	mu   sync.Mutex
	gp   *gateProvider
	reqs []provider.ChatRequest
}

func newRecordingGate() *recordingGate {
	return &recordingGate{gp: &gateProvider{gate: make(chan struct{})}}
}

func (p *recordingGate) Name() string { return p.gp.Name() }

func (p *recordingGate) Chat(ctx context.Context, model string, req provider.ChatRequest) (*provider.Result, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	return p.gp.Chat(ctx, model, req)
}

func (p *recordingGate) Stream(ctx context.Context, model string, req provider.ChatRequest, emit func(provider.Chunk) error) (*provider.Result, error) {
	return p.gp.Stream(ctx, model, req, emit)
}

func (p *recordingGate) Models(ctx context.Context) ([]provider.ModelInfo, error) {
	return p.gp.Models(ctx)
}
func (p *recordingGate) Embed(ctx context.Context, model string, in []string) ([][]float32, error) {
	return p.gp.Embed(ctx, model, in)
}

func (p *recordingGate) close() { close(p.gp.gate) }

func (p *recordingGate) callCount() int { return p.gp.callCount() }

func (p *recordingGate) requestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.reqs)
}

func (p *recordingGate) allReqs() []provider.ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]provider.ChatRequest{}, p.reqs...)
}

// reqHasUser reports whether the request carries a user-role message
// containing ALL of subs (the wire-framing assertions).
func reqHasUser(req provider.ChatRequest, subs ...string) bool {
	for _, m := range req.Messages {
		if m.Role != provider.RoleUser {
			continue
		}
		ok := true
		for _, s := range subs {
			if !strings.Contains(m.Text, s) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// sendAgentMsg invokes the agent_message tool from `from`'s context (the
// tests that drive a send without a model turn) and returns the
// tool's result text.
func sendAgentMsg(t *testing.T, a *Agent, from, to, message, kind string, replyTo *int64) string {
	t.Helper()
	tool, ok := a.tools.Get("agent_message")
	if !ok {
		t.Fatal("agent_message is not registered")
	}
	args, err := json.Marshal(map[string]any{
		"to": to, "message": message, "kind": kind, "reply_to": replyTo,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := tool.Execute(context.WithValue(context.Background(), ctxConversationKey, from), "u1", args)
	if err != nil {
		t.Fatalf("agent_message(%q): %v", message, err)
	}
	return res
}

// findAgentMsgRow finds the first agentmsg delivery row in the
// conversation (the bubble).
func findAgentMsgRow(t *testing.T, us *store.UserStore, convID, sub string) *store.Message {
	t.Helper()
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range msgs {
		if msgs[i].Role == roleAgentMsg && (sub == "" || contains(msgs[i].Content, sub)) {
			return &msgs[i]
		}
	}
	return nil
}

// TestAgentMsgPostBackWakesOrigin is the spec test A (and the core
// post-back path): a task settles against a live, IDLE R1 origin — the
// completion summary lands as a MARKED agentmsg row (not an assistant
// row), with the frozen identity line, the kind, and the queue-row
// audit join; the queue row is delivered at settle; FTS finds both the
// text and the identity line; and — the origin being idle — a wake is
// scheduled: the origin's next model call IS the wake turn, and its
// built request carries the framed result as a user-role message with
// the R1 "user may be away" trigger line. [regression-locked]
func TestAgentMsgPostBackWakesOrigin(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"I reviewed the day and learned that the user ships on Fridays."}}
	a.providers["m2"] = fp

	origin, err := a.CreateConversation(context.Background(), "u1", "origin", "m2", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	task, err := a.spawnTask(context.Background(), "u1", TaskSpec{
		Title: "nightly review", Description: "Review the day's conversations.", OriginConvID: origin,
		Model: "m2",
	})
	if err != nil {
		t.Fatalf("spawnTask: %v", err)
	}
	done := waitTaskState(t, a, "u1", task.ID, "done")
	if done.ConversationID == nil || *done.ConversationID == "" {
		t.Fatal("the done task has no owned conversation")
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// The task conversation took the explicit target; the work ran there.
	conv, err := us.GetConversation(*done.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	if conv.ActiveModelID != "m2" {
		t.Fatalf("task conversation model = %q, want the explicit target m2", conv.ActiveModelID)
	}
	// The completion summary posted to the origin as a MARKED agentmsg
	// row: the frozen identity line, the result kind, the queue-row
	// audit join — never an unmarked assistant row again.
	row := findAgentMsgRow(t, us, origin, "ships on Fridays")
	if row == nil {
		msgs, _ := us.ListMessages(origin)
		t.Fatalf("origin has no agentmsg delivery row: %+v", msgs)
	}
	if !contains(row.Content, `Job "nightly review" is complete:`) {
		t.Fatalf("origin row = %q, want the job-framed completion summary", row.Content)
	}
	if row.FromDisplay != "bevin from conversation task: nightly review" {
		t.Fatalf("from_display = %q, want the frozen identity line (the post-back comes from the task's conversation)", row.FromDisplay)
	}
	if row.AMKind != store.AgentMsgResult {
		t.Fatalf("am_kind = %q, want result", row.AMKind)
	}
	if row.AgentMessageID == nil {
		t.Fatalf("agent_message_id missing — the audit join to the queue row is gone: %+v", row)
	}
	// The queue row: delivered at settle, naming the consuming row.
	q, err := us.GetAgentMessage(*row.AgentMessageID)
	if err != nil {
		t.Fatal(err)
	}
	if q.State != store.AgentMsgDelivered || !contains(q.DeliveryRef, "msg:") {
		t.Fatalf("queue row = %+v, want delivered with the consuming-row ref", q)
	}
	// FTS finds both the clean text and the identity line (the
	// verification search that fooled the agent). The
	// store's contract: callers sanitize (SanitizeFTSQuery — the raw
	// line's ":" would be parsed as an FTS5 column qualifier).
	for _, needle := range []string{"ships on Fridays", "bevin from conversation task: nightly review"} {
		hits, err := us.SearchMessages(store.SanitizeFTSQuery(needle), 5)
		if err != nil || len(hits) == 0 {
			t.Fatalf("FTS %q: %d hits, %v — want the delivery row", needle, len(hits), err)
		}
	}
	// AND — the origin being idle — a wake is scheduled: the origin's
	// next model call IS the wake turn (call 0 was the task's work),
	// carrying the framed result as a user-role message with the R1
	// "user may be away" trigger line.
	waitFor(t, func() bool { return fp.callCount() >= 2 }, "the origin's wake turn")
	calls := fp.allCalls()
	wake := calls[1]
	if !reqHasUser(wake, "bevin from conversation task: nightly review", "kind=result", "ships on Fridays") {
		t.Fatalf("wake request missing the framed result as a user-role message:\n%+v", wake.Messages)
	}
	if !reqHasUser(wake, "The user may be away") {
		t.Fatalf("wake request missing the R1 user-may-be-away trigger line:\n%+v", wake.Messages)
	}
	// The wake turn ACTED: the origin has an assistant reply after the
	// delivery row (the turn ran, not just the append).
	waitFor(t, func() bool {
		msgs, err := us.ListMessages(origin)
		if err != nil {
			return false
		}
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == roleAssistant {
				return true
			}
		}
		return false
	}, "the wake turn's reply in the origin")
}

// TestAgentMsgPostBackWakeDefersDuringInFlight is the spec test A2: the
// origin has a USER TURN IN FLIGHT when the task settles — the agentmsg
// row lands at settle, but the wake DEFERS (the single-flight guard:
// the conversation already has its turn). When the in-flight turn
// ends, the turn-end hook fires the wake — the origin's SECOND model
// call, carrying the framed result + the trigger line.
func TestAgentMsgPostBackWakeDefersDuringInFlight(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	rg := newRecordingGate()
	a.providers["m1"] = rg
	fp := &fakeProvider{replies: []string{"the task's final reply"}}
	a.providers["m2"] = fp

	origin, err := a.CreateConversation(context.Background(), "u1", "origin", "m1", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	// A user turn in flight on the origin (holds the conversation until
	// the gate closes).
	turnDone := make(chan struct{})
	go func() {
		defer close(turnDone)
		a.Turn(context.Background(), "u1", origin, "a long interactive turn", nil, nil, 0)
	}()
	waitFor(t, func() bool { return rg.requestCount() >= 1 }, "the in-flight turn to reach the model")

	task, err := a.spawnTask(context.Background(), "u1", TaskSpec{
		Title: "the job", Description: "work it", OriginConvID: origin, Model: "m2",
	})
	if err != nil {
		t.Fatalf("spawnTask: %v", err)
	}
	// Settle while the origin is in flight: the row lands, the wake
	// defers.
	waitTaskState(t, a, "u1", task.ID, "done")
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if row := findAgentMsgRow(t, us, origin, "the task's final reply"); row == nil {
		t.Fatal("the agentmsg row did not land at settle")
	}
	// The wake has NOT run: the origin's only model request is the
	// in-flight user turn's (a deferred wake schedules nothing).
	if n := rg.requestCount(); n != 1 {
		t.Fatalf("origin model requests while in flight = %d, want 1 (the wake must defer on the single-flight guard)", n)
	}
	// Release the turn: it ends, the turn-end hook fires the wake.
	rg.close()
	<-turnDone
	waitFor(t, func() bool { return rg.requestCount() >= 2 }, "the deferred wake at turn end")
	wake := rg.allReqs()[1]
	if !reqHasUser(wake, "bevin from conversation task: the job", "kind=result", "the task's final reply") {
		t.Fatalf("wake request missing the framed result:\n%+v", wake.Messages)
	}
	if !reqHasUser(wake, "The user may be away") {
		t.Fatalf("wake request missing the R1 trigger line:\n%+v", wake.Messages)
	}
}

// TestAgentMsgPostBackBouncesDeletedOrigin is the spec test B: the origin
// is deleted while the task runs — at settle the post-back bounces
// (target_deleted) with the audit row surviving in the queue; nothing is
// appended (the origin is gone); no wake is scheduled; no panic.
func TestAgentMsgPostBackBouncesDeletedOrigin(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	// The task's work call parks at the gate: the origin can disappear
	// MID-RUN and the settle still finds it gone (deterministic).
	gp := &gateProvider{gate: make(chan struct{})}
	a.providers["m2"] = gp

	origin, err := a.CreateConversation(context.Background(), "u1", "origin", "m2", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	task, err := a.spawnTask(context.Background(), "u1", TaskSpec{
		Title: "orphan job", Description: "the origin disappears", OriginConvID: origin, Model: "m2",
	})
	if err != nil {
		t.Fatalf("spawnTask: %v", err)
	}
	waitTaskState(t, a, "u1", task.ID, "in-progress")
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// Delete the origin while the task works: the settle's post-back
	// finds it gone.
	if err := us.DeleteConversation(origin); err != nil {
		t.Fatalf("DeleteConversation: %v", err)
	}
	// Release the work turn: it settles against the deleted origin.
	close(gp.gate)
	done := waitTaskState(t, a, "u1", task.ID, "done")
	// The queue row bounced with the reason (the audit survives); the
	// task conversation keeps the full reply either way (an assistant
	// row — the conversation is the full log). The audit row is a SEND
	// of the task conversation (its post-back to the deleted origin).
	sent, err := us.SentAgentMessages(*done.ConversationID, "")
	if err != nil || len(sent) != 1 {
		t.Fatalf("sender queue after settle = %d rows, %v — want 1 (the bounced audit row)", len(sent), err)
	}
	if sent[0].State != store.AgentMsgBounced || sent[0].BounceReason != store.AgentMsgBounceDeleted {
		t.Fatalf("post-back = state %q reason %q, want bounced/target_deleted: %+v", sent[0].State, sent[0].BounceReason, sent[0])
	}
	var kept *store.Message
	if msgs, merr := us.ListMessages(*done.ConversationID); merr == nil {
		for i := range msgs {
			if msgs[i].Role == roleAssistant && contains(msgs[i].Content, "late answer") {
				kept = &msgs[i]
			}
		}
	}
	if kept == nil {
		t.Fatal("the task conversation lost the reply (it keeps the full log either way)")
	}
	// A wake must not have been scheduled for the deleted origin (the
	// model call count is the task's work call only).
	if n := gp.callCount(); n != 1 {
		t.Fatalf("provider calls = %d, want 1 (a deleted origin is never woken)", n)
	}
}

// readyHoldProvider holds its FIRST model call until the test closes its
// ready channel — the deterministic seam for a WAKE turn: the send that
// schedules the wake is under the test's control, but the wake's turn
// runs on its own goroutine, so the test parks the first model call,
// arms the canned tool call (with the queue id it can now read), and
// releases.
type readyHoldProvider struct {
	mu    sync.Mutex
	ready chan struct{}
	build func() provider.Result
	calls []provider.ChatRequest
	after provider.Result
}

func (p *readyHoldProvider) Name() string { return "readyhold" }

func (p *readyHoldProvider) Chat(_ context.Context, _ string, req provider.ChatRequest) (*provider.Result, error) {
	p.mu.Lock()
	p.calls = append(p.calls, req)
	n := len(p.calls)
	p.mu.Unlock()
	if n == 1 {
		<-p.ready
		res := p.build()
		return &res, nil
	}
	return &p.after, nil
}

func (p *readyHoldProvider) Stream(ctx context.Context, model string, req provider.ChatRequest, emit func(provider.Chunk) error) (*provider.Result, error) {
	return p.Chat(ctx, model, req)
}

func (p *readyHoldProvider) Models(context.Context) ([]provider.ModelInfo, error) { return nil, nil }
func (p *readyHoldProvider) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, nil
}

func (p *readyHoldProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *readyHoldProvider) allCalls() []provider.ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]provider.ChatRequest{}, p.calls...)
}

// TestAgentMsgQuestionWakesAndReplies is the spec test C: a question to
// an idle R2 (a finished task's conversation) wakes it; the woken turn
// sees the question as a first-class agentmsg row (the self-describing
// wire framing carries the reply instruction) and replies through
// agent_message with the reply_to id (reply-to addressing, validated at
// send); the sender's next turn shows the receipts — delivered (wake)
// and reply received (to #N) — and the question no longer awaits.
func TestAgentMsgQuestionWakesAndReplies(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.providers["m1"] = &fakeProvider{replies: []string{"status noted"}}
	sender, err := a.CreateConversation(context.Background(), "u1", "coordinator", "m1", "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	// A finished task's conversation (the idle R2 target).
	a.providers["m2"] = &fakeProvider{replies: []string{"task finished"}}
	task, err := a.spawnTask(context.Background(), "u1", TaskSpec{
		Title: "prior work", Description: "already done", Model: "m2",
	})
	if err != nil {
		t.Fatalf("spawnTask: %v", err)
	}
	done := waitTaskState(t, a, "u1", task.ID, "done")
	taskConv := *done.ConversationID
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// The woken turn: the first model call parks until armed (the
	// reply needs the question's queue id, assigned at send); call 1
	// is the final text.
	wp := &readyHoldProvider{ready: make(chan struct{}), after: provider.Result{Text: "answered the question"}}
	a.providers["m2"] = wp
	// A question to the idle R2: it wakes (the wake turn parks at the
	// model).
	got := sendAgentMsg(t, a, sender, taskConv, "Which port does the export listen on?", store.AgentMsgQuestion, nil)
	if !contains(got, "will wake") {
		t.Fatalf("send confirmation = %q, want the wake notice for an agent conversation", got)
	}
	// Arm the tool call with the question's id, then release the call.
	q, err := us.PendingAgentMessages(taskConv)
	if err != nil || len(q) != 1 {
		t.Fatalf("pending to the task conversation = %d, %v — want 1", len(q), err)
	}
	qid := q[0].ID
	wp.build = func() provider.Result {
		return provider.Result{ToolCalls: []provider.ToolCall{{
			ID: "c1", Name: "agent_message",
			Arguments: `{"to":` + strconv.Quote(sender) + `, "message": "Port 8443, TLS.", "kind": "note", "reply_to": ` + strconv.FormatInt(qid, 10) + `}`,
		}}}
	}
	close(wp.ready)
	// The wake turn runs: it delivers the question as an agentmsg row
	// and the model replies through the tool (reply-to addressing).
	waitFor(t, func() bool { return wp.callCount() >= 2 }, "the woken turn to answer")
	// The question was delivered as a first-class row in the task
	// conversation, with the reply instruction on the wire (call 0).
	row := findAgentMsgRow(t, us, taskConv, "Which port")
	if row == nil {
		t.Fatal("the wake did not deliver the question as an agentmsg row")
	}
	if row.AMKind != store.AgentMsgQuestion {
		t.Fatalf("delivery row kind = %q, want question", row.AMKind)
	}
	first := wp.allCalls()[0]
	if !reqHasUser(first, "bevin from conversation coordinator", "kind=question", "Which port") {
		t.Fatalf("woken request missing the framed question:\n%+v", first.Messages)
	}
	if !reqHasUser(first, "to reply: agent_message(to="+sender+", reply_to="+itoa(int(qid))+")") {
		t.Fatalf("woken request missing the reply instruction (reply-to addressing):\n%+v", first.Messages)
	}
	// The reply resolved the question (by id) — the sender's pair
	// state: no longer awaiting.
	st := questionReplyStates(us, sender, taskConv)
	if !st[qid].resolved || !st[qid].viaID {
		t.Fatalf("question %d not resolved via its id: %+v", qid, st)
	}
	if n := awaitingReplyOut(us, sender); n != 0 {
		t.Fatalf("awaitingReplyOut = %d, want 0 (the reply landed)", n)
	}
	// The sender's next turn: the receipt section shows the delivery
	// path (wake) and the reply state — and the R1 note reply sits
	// pending for the sender's user turn (the user-turn gate).
	if _, _, err := a.Turn(context.Background(), "u1", sender, "status?", nil, nil, 0); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	checkin := findCheckinRow(t, us, sender)
	if checkin == nil {
		t.Fatal("the sender's turn produced no check-in row (the receipts live there)")
	}
	if !contains(checkin.Content, "Messages you sent since your last turn") {
		t.Fatalf("check-in missing the receipts section: %q", checkin.Content)
	}
	if !contains(checkin.Content, "delivered (wake)") {
		t.Fatalf("check-in missing the wake delivery path: %q", checkin.Content)
	}
	if !contains(checkin.Content, "reply received (to #"+itoa(int(qid))+")") {
		t.Fatalf("check-in missing the reply-received state: %q", checkin.Content)
	}
}

// findCheckinRow finds the latest check-in row in the conversation
// (roleCheckin — the harness instruction rows).
func findCheckinRow(t *testing.T, us *store.UserStore, convID string) *store.Message {
	t.Helper()
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var latest *store.Message
	for i := range msgs {
		if msgs[i].Role == roleCheckin {
			latest = &msgs[i]
		}
	}
	return latest
}

// TestAgentMsgReplyToResolution is the spec test C2: two pending
// questions in a pair — a reply carrying reply_to=#N resolves ONLY #N;
// a reply WITHOUT an id resolves the oldest still-awaiting question
// (the deterministic fallback the receipts name).
func TestAgentMsgReplyToResolution(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	// A direct store-level pair (no model turns involved): the
	// resolution rule is a store read.
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateConversation("pair conv", "m1"); err != nil {
		t.Fatal(err)
	}
	q41, err := us.SendAgentMessage("alice", "bob", "first question", store.AgentMsgQuestion, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	q42, err := us.SendAgentMessage("alice", "bob", "second question", store.AgentMsgQuestion, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Both awaiting so far.
	st := questionReplyStates(us, "alice", "bob")
	if st[q41.ID].resolved || st[q42.ID].resolved {
		t.Fatalf("questions resolved before any reply: %+v", st)
	}
	// A reply carrying the SECOND question's id resolves only #42.
	if _, err := us.SendAgentMessage("bob", "alice", "answer two", store.AgentMsgNote, "", &q42.ID); err != nil {
		t.Fatal(err)
	}
	st = questionReplyStates(us, "alice", "bob")
	if !st[q42.ID].resolved || !st[q42.ID].viaID {
		t.Fatalf("reply by id did not resolve the named question: %+v", st)
	}
	if st[q41.ID].resolved {
		t.Fatalf("the id-carrying reply resolved the OTHER question: %+v", st)
	}
	if n := awaitingReplyOut(us, "alice"); n != 1 {
		t.Fatalf("awaiting = %d, want 1 (only #41 is still open)", n)
	}
	// A reply WITHOUT an id resolves the oldest still-awaiting (#41).
	if _, err := us.SendAgentMessage("bob", "alice", "answer one", store.AgentMsgNote, "", nil); err != nil {
		t.Fatal(err)
	}
	st = questionReplyStates(us, "alice", "bob")
	if !st[q41.ID].resolved || st[q41.ID].viaID {
		t.Fatalf("no-id reply must resolve the oldest awaiting via the fallback: %+v", st)
	}
	if n := awaitingReplyOut(us, "alice"); n != 0 {
		t.Fatalf("awaiting = %d, want 0", n)
	}
}

// TestAgentMsgReplyToRejects is the spec test C3: a reply_to that names
// no such message, or one addressed to a different conversation, is a
// clean reject at send — the message is not queued.
func TestAgentMsgReplyToRejects(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	from, err := a.CreateConversation(context.Background(), "u1", "chat-a", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := a.CreateConversation(context.Background(), "u1", "chat-b", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// A message addressed to `other` (not to `from`): a foreign id.
	foreign, err := us.SendAgentMessage("c", other, "not for you", store.AgentMsgQuestion, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Nonexistent id: a clean reject, nothing queued.
	res := sendAgentMsg(t, a, from, other, "an answer", store.AgentMsgNote, int64Ptr(9999))
	if !contains(res, "names no such message") {
		t.Fatalf("nonexistent reply_to = %q, want the clean reject", res)
	}
	// A foreign id (a message addressed to a different conversation):
	// a clean reject naming the rule.
	res = sendAgentMsg(t, a, from, other, "an answer", store.AgentMsgNote, int64Ptr(foreign.ID))
	if !contains(res, "not a message addressed to you") {
		t.Fatalf("foreign reply_to = %q, want the clean reject", res)
	}
	// Neither send queued anything.
	if n, _ := us.CountPendingAgentMessages(from, other); n != 0 {
		t.Fatalf("rejected replies queued %d messages, want 0", n)
	}
}

func int64Ptr(v int64) *int64 { return &v }

// TestAgentMsgToRunningTaskDeliversAfterRun is the spec test D: a message
// to a RUNNING task's conversation is QUEUED, not injected — no model
// call for it mid-run — and is delivered by the wake that fires at the
// run's turn end (single-flight: the queued run + the turn-end hook own
// the conversation).
func TestAgentMsgToRunningTaskDeliversAfterRun(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	rg := newRecordingGate()
	a.providers["m2"] = rg
	sender, err := a.CreateConversation(context.Background(), "u1", "coordinator", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	task, err := a.spawnTask(context.Background(), "u1", TaskSpec{
		Title: "the long job", Description: "a long job", Model: "m2",
	})
	if err != nil {
		t.Fatalf("spawnTask: %v", err)
	}
	waitTaskState(t, a, "u1", task.ID, "in-progress")
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// The run claims the task (todo→in-progress) BEFORE it creates the
	// owned conversation (the dispatch-time model resolution sits in
	// between), so the conversation is polled, not read once after the
	// state flip: a single read can land in the setup window (visible
	// under -race). A run that never gets a conversation (model
	// resolution failed) times out here, which is a test failure anyway.
	var taskConv string
	waitFor(t, func() bool {
		tk, err := us.GetTask(task.ID)
		if err != nil || tk.ConversationID == nil || *tk.ConversationID == "" {
			return false
		}
		taskConv = *tk.ConversationID
		return true
	}, "the run to claim its owned conversation")
	// A turn start DELIVERS whatever is already pending (announceTurnStart
	// runs before the turn's model call), so "mid-run" is only well-defined
	// once the running turn's history is fixed — the model call in flight.
	// The task's in-progress state flips BEFORE the turn start, so sending
	// on that observation would race the run's own turn start: a note that
	// lands before announceTurnStart belongs to the run's turn (delivered
	// at its start, in the model's history) — correct behavior, not an
	// injection. The gate holds the call, so once it is in flight the
	// turn cannot settle before the send.
	waitFor(t, func() bool { return rg.requestCount() >= 1 }, "the run's turn to reach the model")
	// A note to the RUNNING task: queued, deferred (in-flight guard).
	got := sendAgentMsg(t, a, sender, taskConv, "FYI: the staging key rotated", store.AgentMsgNote, nil)
	if !contains(got, "will wake") {
		t.Fatalf("send confirmation = %q, want the wake notice for an agent conversation", got)
	}
	// While the run holds the conversation: still exactly ONE model request
	// (the run's own turn) — the message was not injected, no delivery row.
	if row := findAgentMsgRow(t, us, taskConv, "staging key rotated"); row != nil {
		t.Fatal("the message was delivered mid-run (it must queue, not inject)")
	}
	// Release the run: it settles, the turn-end hook fires the wake,
	// and the note lands as a delivery row on the wake turn.
	rg.close()
	waitTaskState(t, a, "u1", task.ID, "done")
	waitFor(t, func() bool {
		row := findAgentMsgRow(t, us, taskConv, "staging key rotated")
		return row != nil
	}, "the post-run delivery of the queued note")
	// The wake turn ran (the model request count is 2: run + wake). The
	// count is polled, not read once: the delivery row lands at the wake
	// turn's start, BEFORE its model call, so a single read can land in
	// the gap (visible under -race, where the prompt build is slow).
	waitFor(t, func() bool { return rg.requestCount() >= 2 }, "the post-run wake's model call")
	q, err := us.PendingAgentMessages(taskConv)
	if err != nil || len(q) != 0 {
		t.Fatalf("pending after delivery = %d, %v — want 0", len(q), err)
	}
}

// TestAgentMsgWakeSpacingDefers is the spec test E: a wake scheduled
// within the 5-minute spacing of the conversation's last wake DEFERS
// (stays pending) and fires at the next natural trigger — here the
// conversation's next user turn, which delivers it as a delivery row.
func TestAgentMsgWakeSpacingDefers(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"ok"}}
	a.providers["m1"] = fp
	sender, err := a.CreateConversation(context.Background(), "u1", "coordinator", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	target, err := a.CreateConversation(context.Background(), "u1", "target", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// The target just woken (the spacing clock is fresh): a question
	// must not wake it again within the window.
	if err := us.SetConversationLastWake(target, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	got := sendAgentMsg(t, a, sender, target, "the spaced question", store.AgentMsgQuestion, nil)
	if !contains(got, "will be woken") {
		t.Fatalf("send confirmation = %q, want the wake notice for an R1 question", got)
	}
	// Deferred: the target's only model call is… none (no user turn,
	// no wake). The message stays pending.
	time.Sleep(150 * time.Millisecond)
	if n := fp.callCount(); n != 0 {
		t.Fatalf("provider calls = %d, want 0 (the wake must defer on the spacing)", n)
	}
	if n, _ := us.CountPendingAgentMessages(sender, target); n != 1 {
		t.Fatalf("pending = %d, want 1 (the deferral keeps it queued)", n)
	}
	// The next natural trigger — the target's user turn — delivers it.
	if _, _, err := a.Turn(context.Background(), "u1", target, "continue?", nil, nil, 0); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	row := findAgentMsgRow(t, us, target, "the spaced question")
	if row == nil {
		t.Fatal("the next turn did not deliver the deferred question")
	}
	// And the wake request the turn built carries the framing (the
	// delivery rides the turn-start, in history).
	last := fp.lastCall()
	if !reqHasUser(last, "bevin from conversation coordinator", "kind=question", "the spaced question") {
		t.Fatalf("turn request missing the framed question:\n%+v", last.Messages)
	}
}

// TestAgentMsgWakeSpacingDefersThenRetries: a wake deferred by the
// spacing guard must FIRE ON ITS OWN once the window lapses — the
// deferral is a delay, not a drop. Without a retry, an idle origin
// (no user turn, no other send) never wakes: the result sits pending
// until the user happens to type.
func TestAgentMsgWakeSpacingDefersThenRetries(t *testing.T) {
	oldSpacing := wakeSpacing
	// 2 s, not sub-second: LastWake is stored at RFC3339 (whole-second)
	// resolution, so a shorter window could already have lapsed.
	wakeSpacing = 2 * time.Second
	defer func() { wakeSpacing = oldSpacing }()

	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"ok", "ok"}}
	a.providers["m1"] = fp
	sender, err := a.CreateConversation(context.Background(), "u1", "coordinator", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	target, err := a.CreateConversation(context.Background(), "u1", "target", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetConversationLastWake(target, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if got := sendAgentMsg(t, a, sender, target, "the retry question", store.AgentMsgQuestion, nil); !contains(got, "will be woken") {
		t.Fatalf("send confirmation = %q, want the wake notice", got)
	}
	// Deferred at send (spacing): no wake yet.
	time.Sleep(100 * time.Millisecond)
	if n := fp.callCount(); n != 0 {
		t.Fatalf("provider calls = %d, want 0 (spacing deferral)", n)
	}
	// No other trigger: the retry must fire after the window lapses.
	waitFor(t, func() bool { return fp.callCount() >= 1 }, "the deferred wake to retry on its own")
	if row := findAgentMsgRow(t, us, target, "the retry question"); row == nil {
		t.Fatal("the retried wake did not deliver the deferred question")
	}
}

// TestAgentMsgHeartbeatNeverWakes is the spec test F (the wake half —
// the sweep half is the store test): a heartbeat to an idle R2 queues
// but NEVER wakes (a status ping buys nothing a wake turn could do);
// it carries the hour TTL and bounces on expiry at the next contact.
func TestAgentMsgHeartbeatNeverWakes(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"ok"}}
	a.providers["m2"] = fp
	sender, err := a.CreateConversation(context.Background(), "u1", "coordinator", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	task, err := a.spawnTask(context.Background(), "u1", TaskSpec{
		Title: "prior work", Description: "already done", Model: "m2",
	})
	if err != nil {
		t.Fatalf("spawnTask: %v", err)
	}
	done := waitTaskState(t, a, "u1", task.ID, "done")
	taskConv := *done.ConversationID
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	got := sendAgentMsg(t, a, sender, taskConv, "still working, ETA 10m", store.AgentMsgHeartbeat, nil)
	if !contains(got, "expires within an hour") {
		t.Fatalf("send confirmation = %q, want the heartbeat's expiry notice", got)
	}
	// No wake: the task model's call count is the task's work call
	// only (the heartbeat buys no turn).
	time.Sleep(150 * time.Millisecond)
	if n := fp.callCount(); n != 1 {
		t.Fatalf("provider calls = %d, want 1 (a heartbeat never wakes)", n)
	}
	// Queued, pending, with the hour TTL (not the day).
	q, err := us.PendingAgentMessages(taskConv)
	if err != nil || len(q) != 1 {
		t.Fatalf("pending = %d, %v — want 1", len(q), err)
	}
	if q[0].Kind != store.AgentMsgHeartbeat {
		t.Fatalf("queued kind = %q, want heartbeat", q[0].Kind)
	}
	created, err := time.Parse(time.RFC3339, q[0].CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	expires, err := time.Parse(time.RFC3339, q[0].ExpiresAt)
	if err != nil {
		t.Fatal(err)
	}
	if d := expires.Sub(created); d < 50*time.Minute || d > 70*time.Minute {
		t.Fatalf("heartbeat TTL = %v, want ~1h", d)
	}
}

// TestAgentMsgPairCapRefuses is the spec test G: the fourth pending
// message in a pair is REFUSED (the per-pair cap — ping-pong is the
// loop mode of messaging); the first three queue.
func TestAgentMsgPairCapRefuses(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	from, err := a.CreateConversation(context.Background(), "u1", "chat-a", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	to, err := a.CreateConversation(context.Background(), "u1", "chat-b", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// Three notes queue (R1 notes never wake — the pair fills).
	for i := 0; i < 3; i++ {
		res := sendAgentMsg(t, a, from, to, "note number "+strconv.Itoa(i), store.AgentMsgNote, nil)
		if !contains(res, "queued") {
			t.Fatalf("send %d = %q, want queued", i, res)
		}
	}
	if n, _ := us.CountPendingAgentMessages(from, to); n != 3 {
		t.Fatalf("pending = %d, want 3", n)
	}
	// The fourth is refused, cleanly.
	res := sendAgentMsg(t, a, from, to, "note number 3", store.AgentMsgNote, nil)
	if !contains(res, "already 3 queued") {
		t.Fatalf("cap refusal = %q, want the per-pair cap message", res)
	}
	if n, _ := us.CountPendingAgentMessages(from, to); n != 3 {
		t.Fatalf("pending after refusal = %d, want 3 (the refused send queued nothing)", n)
	}
}

// TestAgentMsgAttachValidation is the spec test H: attach must name a
// file under one of the user's workspaces — a non-workspace path and a
// missing file are clean rejects; a valid file rides the delivery row.
func TestAgentMsgAttachValidation(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"the reply"}}
	a.providers["m1"] = fp
	from, err := a.CreateConversation(context.Background(), "u1", "chat-a", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	to, err := a.CreateConversation(context.Background(), "u1", "chat-b", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// A workspace with one real file.
	wsDir := t.TempDir()
	filePath := filepath.Join(wsDir, "report.md")
	if err := os.WriteFile(filePath, []byte("the report body"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := us.CreateWorkspace("the ws", "", wsDir)
	if err != nil {
		t.Fatal(err)
	}
	// A non-workspace path: rejected (write the file first, under a
	// workspace).
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := sendAgentMsgRaw(t, a, from, to, "with an outside file", "note", outside, nil)
	if !contains(res, "not a file under one of the workspaces") {
		t.Fatalf("non-workspace attach = %q, want the clean reject", res)
	}
	// A workspace-relative path that names no file: rejected.
	res = sendAgentMsgRaw(t, a, from, to, "with a missing file", "note", filepath.Join(ws.FolderPath, "nope.md"), nil)
	if !contains(res, "not a file under one of the workspaces") {
		t.Fatalf("missing-file attach = %q, want the clean reject", res)
	}
	// A valid file: it rides the delivery row (an R1 result delivers
	// immediately).
	res = sendAgentMsgRaw(t, a, from, to, "the numbers are in the file", "result", filePath, nil)
	if !contains(res, "posted (result)") {
		t.Fatalf("valid attach send = %q, want the posted confirmation", res)
	}
	row := findAgentMsgRow(t, us, to, "the numbers are in the file")
	if row == nil {
		t.Fatal("no delivery row for the attached result")
	}
	if row.AMAttach != filePath {
		t.Fatalf("delivery row attach = %q, want %q (the file bus reference)", row.AMAttach, filePath)
	}
}

// sendAgentMsgRaw is sendAgentMsg with an explicit attach.
func sendAgentMsgRaw(t *testing.T, a *Agent, from, to, message, kind, attach string, replyTo *int64) string {
	t.Helper()
	tool, ok := a.tools.Get("agent_message")
	if !ok {
		t.Fatal("agent_message is not registered")
	}
	args, err := json.Marshal(map[string]any{
		"to": to, "message": message, "kind": kind, "attach": attach, "reply_to": replyTo,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := tool.Execute(context.WithValue(context.Background(), ctxConversationKey, from), "u1", args)
	if err != nil {
		t.Fatalf("agent_message(%q): %v", message, err)
	}
	return res
}

// TestAgentMsgArchivedTargetRejects is the spec test I: a CLOSED
// (archived) target refuses sends at the send point (a clean refusal
// beats a bounce row — the bounce is for the programmatic post-back),
// and any pending inbound it still held bounces target_closed.
func TestAgentMsgArchivedTargetRejects(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	from, err := a.CreateConversation(context.Background(), "u1", "chat-a", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	closed, err := a.CreateConversation(context.Background(), "u1", "chat-b", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// A pending note already in the closed target's queue.
	if _, err := us.SendAgentMessage(from, closed, "an old note", store.AgentMsgNote, "", nil); err != nil {
		t.Fatal(err)
	}
	// Archive: the pending bounces (the store hook, the audit).
	if err := us.SetConversationArchived(closed, true); err != nil {
		t.Fatal(err)
	}
	if n, _ := us.CountPendingAgentMessages(from, closed); n != 0 {
		t.Fatalf("pending to an archived target = %d, want 0 (bounced)", n)
	}
	// A send to the closed target is refused at the send point.
	res := sendAgentMsg(t, a, from, closed, "a new note", store.AgentMsgNote, nil)
	if !contains(res, "closed (archived)") {
		t.Fatalf("send to archived target = %q, want the clean refusal", res)
	}
}

// TestAgentMsgNoteDeliversAtNextUserTurn is the spec test J: a note to
// an R1 keeps the user-turn gate — it is delivered as a first-class
// agentmsg row at the target's next user turn (visible AND in the
// built request), the check-in carries NO legacy
// "Messages from your sibling conversations" section, and the
// conversation's pending count drops to zero.
func TestAgentMsgNoteDeliversAtNextUserTurn(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"noted"}}
	a.providers["m1"] = fp
	sender, err := a.CreateConversation(context.Background(), "u1", "coordinator", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	target, err := a.CreateConversation(context.Background(), "u1", "target", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	// The note queues (the user-turn gate; the pill shows it waiting).
	res := sendAgentMsg(t, a, sender, target, "heads up: the deploy is tonight", store.AgentMsgNote, nil)
	if !contains(res, "next user turn") {
		t.Fatalf("send confirmation = %q, want the user-turn-gate notice", res)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// The pending read (the conversation detail payload's source).
	pending, err := a.PendingAgentMessagesFor("u1", target)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending payload = %d, %v — want 1", len(pending), err)
	}
	if pending[0].Text != "heads up: the deploy is tonight" || pending[0].Kind != store.AgentMsgNote {
		t.Fatalf("pending payload row = %+v, want the note", pending[0])
	}
	if !strings.HasPrefix(pending[0].FromDisplay, "bevin from conversation coordinator") {
		t.Fatalf("pending payload from_display = %q, want the sender identity line", pending[0].FromDisplay)
	}
	// The next user turn: the note lands as a delivery row — and the
	// turn's stream speaks it (the live agentmsg event the streaming
	// tab renders the row with, spec §7)…
	var emitted []provider.Chunk
	capture := func(c provider.Chunk) error { emitted = append(emitted, c); return nil }
	if _, _, err := a.TurnStream(context.Background(), "u1", target, "what's on my plate?", nil, nil, 0, capture); err != nil {
		t.Fatalf("TurnStream: %v", err)
	}
	var am []provider.Chunk
	for _, c := range emitted {
		if c.AMSeq != 0 {
			am = append(am, c)
		}
	}
	if len(am) != 1 {
		t.Fatalf("turn stream emitted %d agentmsg chunks, want 1 (the queued note)", len(am))
	}
	row := findAgentMsgRow(t, us, target, "the deploy is tonight")
	if row == nil {
		t.Fatal("the next turn did not deliver the note as an agentmsg row")
	}
	if am[0].AMSeq != row.Seq {
		t.Fatalf("agentmsg chunk seq = %d, want the delivery row's %d", am[0].AMSeq, row.Seq)
	}
	if am[0].AMKind != store.AgentMsgNote || am[0].AMContent != "heads up: the deploy is tonight" {
		t.Fatalf("agentmsg chunk = %+v, want the note's kind + content", am[0])
	}
	if am[0].AMMsgID == 0 {
		t.Fatalf("agentmsg chunk missing the queue row's id (the faded pending twin's dedupe key): %+v", am[0])
	}
	// …and in the built request (the self-describing framing)…
	last := fp.lastCall()
	if !reqHasUser(last, "bevin from conversation coordinator", "kind=note", "the deploy is tonight") {
		t.Fatalf("turn request missing the framed note:\n%+v", last.Messages)
	}
	// …the check-in (when it exists) carries the legacy sibling
	// section for NOTHING (the hidden injection is gone)…
	if checkin := findCheckinRow(t, us, target); checkin != nil && contains(checkin.Content, "Messages from your sibling conversations") {
		t.Fatalf("the legacy hidden sibling section is back: %q", checkin.Content)
	}
	// …and the pending count is back to zero (the pill clears).
	pending, err = a.PendingAgentMessagesFor("u1", target)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending after delivery = %d, %v — want 0", len(pending), err)
	}
}

// TestAgentMsgReceiptsNeverSpawnTurns is the spec test K: the sender's
// receipt section (its check-in's "Messages you sent since your last
// turn") is STATE ONLY — computing it never schedules a model turn:
// the sender's own turn makes exactly one model call, regardless of
// how many receipts it shows.
func TestAgentMsgReceiptsNeverSpawnTurns(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.providers["m1"] = &fakeProvider{replies: []string{"ok"}}
	sender, err := a.CreateConversation(context.Background(), "u1", "coordinator", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	target, err := a.CreateConversation(context.Background(), "u1", "target", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// Two notes in the target's queue (no wakes — R1 notes gate).
	for i := 0; i < 2; i++ {
		sendAgentMsg(t, a, sender, target, "receipt material "+strconv.Itoa(i), store.AgentMsgNote, nil)
	}
	// The sender's turn: the check-in shows BOTH receipts (the
	// pending lines)…
	if _, _, err := a.Turn(context.Background(), "u1", sender, "how are my messages doing?", nil, nil, 0); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	// …but the turn made exactly ONE model call (the receipts
	// computed, none of them spawned a turn).
	// (The sender's model is m1's fake — count its calls.)
	// The sender's conversation is on m1; the target's turn would have
	// used m1 too, but none ran (the notes gate on the user turn).
	// Isolate the sender's own call by the request's conversation: the
	// sender's turn request carries the sender's history.
	fp := a.providers["m1"].(*fakeProvider)
	var senderCalls int
	for _, c := range fp.allCalls() {
		for _, m := range c.Messages {
			if m.Role == provider.RoleUser && contains(m.Text, "how are my messages doing?") {
				senderCalls++
				break
			}
		}
	}
	if senderCalls != 1 {
		t.Fatalf("model calls carrying the sender's turn = %d, want exactly 1 (receipts never spawn turns)", senderCalls)
	}
	checkin := findCheckinRow(t, us, sender)
	if checkin == nil {
		t.Fatal("the sender's turn produced no check-in row (the receipts live there)")
	}
	if !contains(checkin.Content, "Messages you sent since your last turn") ||
		!strings.Contains(checkin.Content, "receipt material 0") || !strings.Contains(checkin.Content, "receipt material 1") {
		t.Fatalf("check-in missing the receipts section: %q", checkin.Content)
	}
}

// TestAgentMsgStuckWakeCancelsAtDeadline is the spec test L: a wake
// whose model call never returns is canceled by the task run deadline —
// the conversation is NOT left in-flight, the single-flight mark is
// cleared (a later trigger can schedule again), and the delivery row the
// wake appended BEFORE the model call stands: the message is in history
// (marked delivered via the wake) — no redelivery at the next trigger,
// so no duplication, no loss.
func TestAgentMsgStuckWakeCancelsAtDeadline(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	// Shorten the deadline (the test seam).
	orig := taskRunDeadline
	taskRunDeadline = 300 * time.Millisecond
	defer func() { taskRunDeadline = orig }()

	sender, err := a.CreateConversation(context.Background(), "u1", "coordinator", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	task, err := a.spawnTask(context.Background(), "u1", TaskSpec{
		Title: "prior work", Description: "already done", Model: "m2",
	})
	if err != nil {
		t.Fatalf("spawnTask: %v", err)
	}
	a.providers["m2"] = &fakeProvider{replies: []string{"task finished"}}
	_ = task
	done := waitTaskState(t, a, "u1", task.ID, "done")
	// Re-point the model to a WEDGED one before the wake fires (the gate
	// holds; the call honors the turn's ctx, like the real providers).
	gp := &gateProvider{gate: make(chan struct{})}
	a.providers["m2"] = gp
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	taskConv := *done.ConversationID
	// The question wakes the (wedged) conversation: the wake turn
	// delivers the row, then parks in the model call; the deadline
	// cancels the parked call and the bracket unwinds.
	sendAgentMsg(t, a, sender, taskConv, "the stuck question", store.AgentMsgQuestion, nil)
	// The wake reached its turn (in-flight)…
	waitFor(t, func() bool { return a.isInflight("u1", taskConv) }, "the stuck wake to reach its turn")
	// …and the deadline's cancel released the conversation.
	waitFor(t, func() bool { return !a.isInflight("u1", taskConv) }, "the stuck wake to cancel and leave the conversation")
	// The delivery row STANDS (it was appended before the model call):
	// the message is in history, marked delivered via the wake.
	if row := findAgentMsgRow(t, us, taskConv, "the stuck question"); row == nil {
		t.Fatal("the wake's delivery row is missing (it stands even when the model call wedges)")
	}
	if n, _ := us.CountPendingAgentMessages(sender, taskConv); n != 0 {
		t.Fatalf("pending after the canceled wake = %d, want 0 (the delivery row is the record — the next trigger must not redeliver)", n)
	}
	// The wake accounting cleared (single-flight mark released — a
	// later trigger can schedule again).
	a.tasks.mu.Lock()
	woken := a.tasks.wakes.woken[taskConv]
	a.tasks.mu.Unlock()
	if woken {
		t.Fatal("the canceled wake left its single-flight mark (later triggers would be no-ops)")
	}
}

// TestAgentMsgAdvanceTaskTerminalNoOp is the spec test N: advance_task
// on an already-terminal task is a clean no-op that names the current
// state (a stale report must never flip a settled task).
func TestAgentMsgAdvanceTaskTerminalNoOp(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// A done task with its owned conversation (the reverse link).
	task, err := us.CreateTask("finished", "already settled", "done", nil)
	if err != nil {
		t.Fatal(err)
	}
	taskConv, err := a.CreateConversation(context.Background(), "u1", "task: finished", "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetTaskConversation(task.ID, taskConv); err != nil {
		t.Fatal(err)
	}
	tool, ok := a.tools.Get("advance_task")
	if !ok {
		t.Fatal("advance_task is not registered")
	}
	res, err := tool.Execute(context.WithValue(context.Background(), ctxConversationKey, taskConv), "u1",
		[]byte(`{"state":"done","note":"stale report"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !contains(res, "already done") {
		t.Fatalf("terminal no-op result = %q, want the clean refusal naming the state", res)
	}
	// The task's state is untouched.
	tk, err := us.GetTask(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.State != "done" {
		t.Fatalf("task state = %q, want done (a stale report must not flip it)", tk.State)
	}
}
