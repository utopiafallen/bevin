package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/sandbox"
)

// TestTurnFailureMarkerPersisted is the regression for the lost-final-line
// bug (live 2026-12-02): when a turn's model call fails (a transient
// provider outage), the error used to reach only the server console and the
// (possibly already gone) stream — the conversation showed the user message
// and then SILENCE, indistinguishable from "still thinking". The marker row
// makes the failure visible in the conversation itself.
func TestTurnFailureMarkerPersisted(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{firstCallErr: errors.New("model connection lost")}
	a.providers["m1"] = fp

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	if _, _, err := a.Turn(context.Background(), "u1", convID, "hi", nil, nil); err == nil {
		t.Fatal("Turn succeeded, want the model error to surface")
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var saw bool
	for _, m := range msgs {
		if m.Role == roleAssistant && strings.HasPrefix(m.Content, "The reply failed: ") && strings.Contains(m.Content, "model connection lost") {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("no failure marker persisted — the conversation shows the user message and silence:\n%+v", msgs)
	}
}

// TestPersistTurnFailureSkipsTaskConversations: a task-owned conversation is
// settled by the task runner (its own job-framed row), so the turn-level
// marker must not double it.
func TestPersistTurnFailureSkipsTaskConversations(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetConversationOwnerTask(convID, "task-1"); err != nil {
		t.Fatalf("SetConversationOwnerTask: %v", err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if conv.OwnerTaskID == nil || *conv.OwnerTaskID != "task-1" {
		t.Fatalf("owner task = %v, want task-1 (round-trip)", conv.OwnerTaskID)
	}
	a.persistTurnFailure(us, conv, errors.New("boom"))
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 {
		t.Fatalf("task-owned conversation has %d messages, want 0 (the task runner settles with its own row)", len(msgs))
	}
}

// TestExecToolAdminDenied is the regression for the admin container
// auto-creation (live 2026-12-02): the agent's exec tool called Ensure with
// no role check — the admin's skill-curation cron started the admin's
// container at every server boot, though the admin "does not participate as
// a regular user" (the rule the sandbox HTTP API already enforces). The tool
// path mirrors the rule: the admin's environment is never started.
func TestExecToolAdminDenied(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	bk := wireContainerBackend(t, a)
	a.SetUserRoleLookup(func(string) string { return "admin" })

	out, err := a.execExec(context.Background(), "u1", []byte(`{"command":"echo hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "admin account has no user environment") {
		t.Fatalf("out = %s, want the admin rejection", out)
	}
	bk.mu.Lock()
	ensures, calls := bk.ensureCalls, len(bk.execCalls)
	bk.mu.Unlock()
	if ensures != 0 {
		t.Fatalf("ensure calls = %d, want 0 (the admin environment must never start)", ensures)
	}
	if calls != 0 {
		t.Fatalf("exec calls = %d, want 0", calls)
	}

	// A non-admin handle passes the gate (the environment starts as usual).
	a.SetUserRoleLookup(func(string) string { return "user" })
	bk.mu.Lock()
	bk.execResult = sandbox.Result{Stdout: "hello\n", ExitCode: 0}
	bk.mu.Unlock()
	out, err = a.execExec(context.Background(), "u1", []byte(`{"command":"echo hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "exit code: 0") {
		t.Fatalf("out = %s, want a successful exec (a non-admin is not denied)", out)
	}
}

// ctxGateProvider blocks its Chat call until its gate closes OR the call's
// context is canceled — mirroring the real providers (an HTTP call honors
// its context). Unlike the plain gateProvider (which ignores the context),
// the task deadline can rescue a turn parked inside a call on this one.
type ctxGateProvider struct {
	mu    sync.Mutex
	calls int
	gate  chan struct{}
}

func (p *ctxGateProvider) Name() string { return "ctxgate" }

func (p *ctxGateProvider) Chat(ctx context.Context, _ string, _ provider.ChatRequest) (*provider.Result, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	select {
	case <-p.gate:
		return &provider.Result{Text: "late answer"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *ctxGateProvider) Stream(ctx context.Context, model string, req provider.ChatRequest, _ func(provider.Chunk) error) (*provider.Result, error) {
	return p.Chat(ctx, model, req)
}

func (p *ctxGateProvider) Models(_ context.Context) ([]provider.ModelInfo, error) { return nil, nil }

func (p *ctxGateProvider) Embed(_ context.Context, _ string, _ []string) ([][]float32, error) {
	return nil, nil
}

func (p *ctxGateProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// TestTaskDeadlineSettlesStuckRun is the regression for the cron deadlock
// (live 2026-12-02): a task whose turn parked somewhere unreachable (no
// slot, no socket, zero CPU) never settled — the row stayed in-progress and
// the task's cron job skipped every tick ("previous instance still running")
// until a server restart. The run deadline cancels the task's ctx, which
// settles the run (canceled — a terminal state) wherever a ctx-honoring
// boundary is, and the cron gate clears.
func TestTaskDeadlineSettlesStuckRun(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	gp := &ctxGateProvider{gate: make(chan struct{})}
	a.providers["m1"] = gp
	old := taskRunDeadline
	taskRunDeadline = 300 * time.Millisecond
	defer func() { taskRunDeadline = old }()

	task, err := a.spawnTask(context.Background(), "u1", TaskSpec{
		Title: "stuck", Description: "the turn parks in a model call",
	})
	if err != nil {
		t.Fatalf("SpawnTask: %v", err)
	}
	// The run parked in the model call; the deadline cancels the run's ctx,
	// the call returns ctx.Err, and the run settles CANCELED (a terminal
	// state — the cron's skip-while-running gate clears).
	canceled := waitTaskState(t, a, "u1", task.ID, "canceled")
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if canceled.ConversationID == nil {
		t.Fatal("the task has no owned conversation")
	}
	msgs, err := us.ListMessages(*canceled.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) == 0 {
		t.Fatal("the task conversation is empty")
	}
	last := msgs[len(msgs)-1]
	if last.Role != roleAssistant || !strings.Contains(last.Content, "outlived the task deadline") {
		t.Fatalf("card status (last message) = %+v, want the deadline verdict", last)
	}
	close(gp.gate) // release the parked goroutine (hygiene)
}

// TestTaskDeadlineDoesNotFireOnNormalCompletion: a task that finishes well
// inside the deadline settles done (the deadline is a bound, not a timer
// that changes normal outcomes).
func TestTaskDeadlineDoesNotFireOnNormalCompletion(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.providers["m1"] = &fakeProvider{replies: []string{"done"}}
	old := taskRunDeadline
	taskRunDeadline = 2 * time.Second
	defer func() { taskRunDeadline = old }()

	task, err := a.spawnTask(context.Background(), "u1", TaskSpec{
		Title: "quick", Description: "finishes fast",
	})
	if err != nil {
		t.Fatalf("SpawnTask: %v", err)
	}
	done := waitTaskState(t, a, "u1", task.ID, "done")
	if done.State != "done" {
		t.Fatalf("state = %q, want done (a fast task is not deadline-canceled)", done.State)
	}
}
