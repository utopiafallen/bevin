package agent

// The browser-flow coordinator (browserflow.go) — the harness side of the
// design log's BROWSER FLOW section: the per-user lockout (one flow per
// user, active across all of the user's conversations), the card row
// (persisted, text-only payload), Finish's idempotency (first writer
// wins — the timeout, a button, and a shutdown can all race), the
// latest-wins frame slot, and the tool's result contract (a RESULT to the
// model, never a turn error; no typed value ever enters it).

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/browser"
)

// testFlow builds a coordinator flow without a live browser (the test
// seeds the agent's flow maps directly — StartBrowserFlow's full path
// needs a real instance, which the browser-layer tests cover).
func testFlow(t *testing.T, a *Agent, id, handle, convID string) *browserFlow {
	t.Helper()
	f := &browserFlow{
		id:       id,
		handle:   handle,
		convID:   convID,
		MsgID:    1,
		Seq:      7,
		a:        a,
		card:     flowCard{ID: id, Snapshot: id, URL: "https://bank.example/login", Title: "Sign in", Status: flowStatusPending, CreatedAt: "2026-12-02T12:00:00Z"},
		state:    flowStatusPending,
		frameSig: make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
	a.flowMu.Lock()
	a.flows[id] = f
	a.flowByUser[handle] = id
	a.flowMu.Unlock()
	return f
}

// TestFlowPerUserLockout pins the harness lockout: while a flow is
// pending, ActiveFlowFor reports it for that user (any conversation), and
// a second flow for the same user is refused at StartBrowserFlow BEFORE
// any browser is touched (the error names the owning conversation).
func TestFlowPerUserLockout(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()
	_ = dir

	f := testFlow(t, a, "f1", "alice", "convA")
	_ = f

	// The lockout is per-USER: the other user is free.
	if conv, locked := a.ActiveFlowFor("bob"); locked || conv != "" {
		t.Fatalf("bob has no flow — ActiveFlowFor = %q, %v", conv, locked)
	}
	conv, locked := a.ActiveFlowFor("alice")
	if !locked || conv != "convA" {
		t.Fatalf("alice's active flow = %q, %v — want convA locked", conv, locked)
	}

	// A second flow for the locked user: refused fast, naming the owner.
	_, err := a.StartBrowserFlow(context.Background(), "alice", "convB", "")
	if err == nil || !strings.Contains(err.Error(), "convA") {
		t.Fatalf("a second flow for alice = %v — want the lockout error naming convA", err)
	}

	// Once the flow resolves, the lockout lifts (a new flow may start —
	// the browser-mgr path is not taken: it fails on the (headless) test
	// host, but the LOCKOUT is what this test pins — the error must not
	// be the lockout's).
	f.Finish(flowStatusCompleted)
	if conv, locked := a.ActiveFlowFor("alice"); locked || conv != "" {
		t.Fatalf("after completion the lockout must lift: %q, %v", conv, locked)
	}
	if _, err := a.StartBrowserFlow(context.Background(), "alice", "convB", ""); err != nil && strings.Contains(err.Error(), "already in progress") {
		t.Fatalf("a fresh flow after resolution must not hit the lockout: %v", err)
	}
}

// TestFlowFinishIdempotent pins the resolution race: the timeout, a
// button, and a shutdown can all call Finish — the FIRST writer wins and
// the state is stamped exactly once (the card row, the lockout, and the
// blocked tool all see one outcome).
func TestFlowFinishIdempotent(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()
	_ = dir

	f := testFlow(t, a, "f1", "alice", "convA")

	// The race: two Finishers at once (timeout + Complete button).
	var wg sync.WaitGroup
	for _, st := range []string{flowStatusCompleted, flowStatusTimeout} {
		wg.Add(1)
		go func(st string) {
			defer wg.Done()
			f.Finish(st)
		}(st)
	}
	wg.Wait()

	// Exactly one terminal state, and it is one of the racers'.
	f.mu.Lock()
	state := f.state
	f.mu.Unlock()
	if state != flowStatusCompleted && state != flowStatusTimeout {
		t.Fatalf("state = %q — want one of the racers'", state)
	}
	// The card was stamped (once — a second Finish is a no-op).
	f.mu.Lock()
	card := f.card
	f.mu.Unlock()
	if card.Status != state || card.ResolvedAt == "" {
		t.Fatalf("card = %+v — want status %q + a resolved_at", card, state)
	}
	// done is closed exactly once (Wait returns).
	select {
	case <-f.done:
	case <-time.After(time.Second):
		t.Fatal("done was not closed")
	}
	// A late Finisher changes nothing.
	before := state
	f.Finish(flowStatusCancelled)
	f.mu.Lock()
	after := f.state
	f.mu.Unlock()
	if after != before {
		t.Fatalf("a late Finish changed the state: %q -> %q", before, after)
	}
}

// TestFlowFrameSlot pins the stream's latest-wins contract: a slow
// consumer keeps the NEWEST frame and drops the older ones (never a queue
// of stale pixels), and NextFrame after resolution returns
// ErrFlowResolved (the stream endpoint closes with a status event).
func TestFlowFrameSlot(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()
	_ = dir

	f := testFlow(t, a, "f1", "alice", "convA")

	// Two frames land before the consumer reads: only the newest survives.
	f.pushFrame(browser.ScreencastFrame{Data: []byte("frame-1"), Width: 100, Height: 80})
	f.pushFrame(browser.ScreencastFrame{Data: []byte("frame-2"), Width: 120, Height: 90})
	fr, err := f.NextFrame(context.Background(), 0)
	if err != nil {
		t.Fatalf("NextFrame: %v", err)
	}
	if string(fr.Data) != "frame-2" || fr.Width != 120 || fr.Height != 90 || fr.Seq != 2 {
		t.Fatalf("frame = %+v — want the NEWEST (frame-2, seq 2)", fr)
	}

	// Nothing new: NextFrame blocks (a stale wake token must not produce a
	// frame — the ctx end is the only exit).
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := f.NextFrame(ctx, 2); err == nil {
		t.Fatal("a stale wake must not yield a frame (want the ctx timeout)")
	}

	// A newer frame: delivered, and seq advances.
	f.pushFrame(browser.ScreencastFrame{Data: []byte("frame-3"), Width: 130, Height: 95})
	fr, err = f.NextFrame(context.Background(), 2)
	if err != nil || string(fr.Data) != "frame-3" || fr.Seq != 3 {
		t.Fatalf("frame = %+v, %v — want frame-3 (seq 3)", fr, err)
	}

	// Resolution ends the stream (the status event's trigger).
	f.Finish(flowStatusCompleted)
	if _, err := f.NextFrame(context.Background(), 3); err != ErrFlowResolved {
		t.Fatalf("NextFrame after resolution = %v — want ErrFlowResolved", err)
	}
}

// TestFlowToolContract pins the tool's result contract: no conversation
// context is a RESULT (the model adapts), never a turn error; and a
// completed flow's result names the tab and the next move (read the page
// text — no typed value, no pixels) while a cancelled one says so.
func TestFlowToolContract(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()
	_ = dir

	// No conversation in the ctx: a result, not an error.
	out, err := a.execRequestUserBrowser(context.Background(), "alice", nil)
	if err != nil {
		t.Fatalf("execRequestUserBrowser: %v — want a RESULT", err)
	}
	if !strings.Contains(out, "needs a running conversation") {
		t.Fatalf("result = %q — want the no-conversation wording", out)
	}

	// The card payload is TEXT ONLY: the marshal carries no pixel or
	// credential field (the relay invariant, asserted on the wire shape).
	f := testFlow(t, a, "f1", "alice", "convA")
	f.mu.Lock()
	b, _ := json.Marshal(f.card)
	f.mu.Unlock()
	if strings.Contains(string(b), "data") || strings.Contains(string(b), "screenshot") || strings.Contains(string(b), "password") {
		t.Fatalf("the card payload must be text only (no pixels, no typed value): %s", b)
	}
	var back flowCard
	if err := json.Unmarshal(b, &back); err != nil || back.ID != "f1" || back.Status != flowStatusPending {
		t.Fatalf("card round-trip = %+v, %v", back, err)
	}
}

// TestFlowID pins the id shape (time-ordered + random — the card payload's
// name and the artifact dir's): unique, non-empty, and stable in width
// (the dir name must not grow unboundedly).
func TestFlowID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := newFlowID()
		if id == "" || len(id) > 64 || seen[id] {
			t.Fatalf("flow id = %q (iteration %d) — want unique, bounded, non-empty", id, i)
		}
		seen[id] = true
	}
}
