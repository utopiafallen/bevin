package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/provider"
)

// deadStreamProvider is a provider whose model calls block until the
// call's context is canceled — the shape of a call on a dead endpoint
// that nothing on the call side can see (no data, no error, no RST).
type deadStreamProvider struct {
	mu      sync.Mutex
	streams int
	chats   int
}

func (p *deadStreamProvider) Name() string { return "dead" }

func (p *deadStreamProvider) Chat(ctx context.Context, _ string, _ provider.ChatRequest) (*provider.Result, error) {
	p.mu.Lock()
	p.chats++
	p.mu.Unlock()
	<-ctx.Done()
	return nil, ctx.Err()
}

func (p *deadStreamProvider) Stream(ctx context.Context, _ string, _ provider.ChatRequest, emit func(provider.Chunk) error) (*provider.Result, error) {
	p.mu.Lock()
	p.streams++
	p.mu.Unlock()
	<-ctx.Done()
	return nil, ctx.Err()
}

func (p *deadStreamProvider) Models(context.Context) ([]provider.ModelInfo, error) { return nil, nil }
func (p *deadStreamProvider) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, nil
}

func (p *deadStreamProvider) streamCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.streams
}

// waitStreamStart polls until the dead provider's Stream has been entered
// (the turn is now blocked on the dead connection).
func waitStreamStart(t *testing.T, p *deadStreamProvider) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if p.streamCount() > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the turn never reached the model call")
}

// TestHealthFlipFailsOver is the end-to-end probe-driven cancel: the home
// model's stream is dead (blocked on a connection nothing on the call side
// can see), the health monitor marks the model unhealthy (the probe's own
// fresh connection proved the death — the passive live-call seam is
// markModelUnhealthy, which the test drives directly), the in-flight call
// is canceled immediately, and the turn fails over to the live model: the
// reply comes from the live endpoint, a harness notice names both
// providers, the home model stays marked unhealthy, and the conversation
// keeps its model pin (the failover is per-turn).
func TestHealthFlipFailsOver(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	splitEndpoints(cfg)
	dead := &deadStreamProvider{}
	live := &probeProvider{streamText: "ok"}
	a.providers["m1"] = dead
	a.providers["m2"] = live

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	emit := func(provider.Chunk) error { return nil }
	type outcome struct {
		id    string
		reply string
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		id, reply, err := a.TurnStream(context.Background(), "u1", convID, "hi", nil, nil, 0, emit)
		done <- outcome{id, reply, err}
	}()
	waitStreamStart(t, dead)
	// The flip (the probe's own connection refused — the passive seam's
	// input): the in-flight call must be cut and the turn failed over.
	a.markModelUnhealthy("m1", errors.New("openai: GET http://u1/v1/models: dial tcp: connection refused"))
	select {
	case out := <-done:
		if out.err != nil {
			t.Fatalf("TurnStream: %v (the health flip should have failed the turn over to m2)", out.err)
		}
		if out.id != convID || out.reply != "ok" {
			t.Fatalf("turn = (%q, %q), want (%q, ok)", out.id, out.reply, convID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the turn did not settle after the health flip (the cancel seam missed)")
	}
	if n := dead.streamCount(); n != 1 {
		t.Fatalf("m1 Stream called %d times, want 1 (one failover per turn)", n)
	}
	if n := live.streamCount(); n != 1 {
		t.Fatalf("m2 Stream called %d times, want 1 (the retry)", n)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if conv.ActiveModelID != "m1" {
		t.Fatalf("active model = %q, want m1 (the failover must not repin the conversation)", conv.ActiveModelID)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var sawNotice, sawReply bool
	for _, m := range msgs {
		if m.Role == roleHarnessNotice && strings.Contains(m.Content, "is unavailable") && strings.Contains(m.Content, "went unhealthy") {
			sawNotice = true
		}
		if m.Role == "assistant" && m.Content == "ok" {
			sawReply = true
		}
	}
	if !sawNotice {
		t.Errorf("no failover harness notice persisted (it must name the flip: 'Provider X is unavailable (…went unhealthy…)…')")
	}
	if !sawReply {
		t.Errorf("the failed-over reply row is missing from the transcript")
	}
	h := a.healthState("m1")
	if h == nil || !h.checked || h.healthy {
		t.Fatalf("m1 health = %+v, want marked unhealthy (the next turn's routing sees it)", h)
	}
}

// TestUserAbortIsNotAFailOver pins the flag semantics: a canceled stream
// the harness did NOT kill is an aborted turn — no failover, no notice,
// no retry. The flip's cancellation (the harnessKilled flag), not any
// health state, is what makes a ctx-canceled error a provider failure.
func TestUserAbortIsNotAFailOver(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	splitEndpoints(cfg)
	dead := &deadStreamProvider{}
	live := &probeProvider{streamText: "ok"}
	a.providers["m1"] = dead
	a.providers["m2"] = live
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_, _, _ = a.TurnStream(ctx, "u1", convID, "hi", nil, nil, 0, func(provider.Chunk) error { return nil })
	}()
	waitStreamStart(t, dead)
	cancel()                           // the user's tab closed
	time.Sleep(200 * time.Millisecond) // enough for a (wrong) failover to have hit m2
	if n := live.streamCount(); n != 0 {
		t.Fatalf("m2 Stream called %d times after a USER abort — a user cancel never fails over", n)
	}
}

// TestCancelInflightCalls pins the registry: a health flip marks + cancels
// every in-flight call on the model; a later flip on an empty registry is
// a no-op, not a panic.
func TestCancelInflightCalls(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := a.registerInflightCall("m1", cancel)
	a.markModelUnhealthy("m1", errors.New("boom"))
	if !c.harnessKilled.Load() {
		t.Fatal("the in-flight call was not marked harness-killed")
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("the in-flight call's context was not canceled")
	}
	a.deregisterInflightCall("m1", c)
	a.markModelUnhealthy("m1", errors.New("boom2")) // empty registry: no-op
}
