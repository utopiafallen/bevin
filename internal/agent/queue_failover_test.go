package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
)

// TestAgentQueueFailoverPools pins the failover policy: the candidates are
// the OTHER healthy, available main models that can carry the home model's
// context (catalog order); same-upstream-model entries (the migration's
// territory), unhealthy, auto-disabled, admin-disabled, and
// context-too-small models are excluded; an aux-owned pool id (or a removed
// model) fails over nowhere.
func TestAgentQueueFailoverPools(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.Models = []config.Model{
		{ID: "home", Provider: "openai", BaseURL: "http://u1", ModelID: "x", DisplayName: "Home", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "twin", Provider: "openai", BaseURL: "http://u1", APIKey: "k2", ModelID: "x", DisplayName: "Twin", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "ok1", Provider: "openai", BaseURL: "http://u2", ModelID: "y", DisplayName: "Ok1", MaxContext: 2000, Slots: 1, Enabled: true},
		{ID: "down", Provider: "openai", BaseURL: "http://u3", ModelID: "z", DisplayName: "Down", MaxContext: 2000, Slots: 1, Enabled: true},
		{ID: "autodis", Provider: "openai", BaseURL: "http://u4", ModelID: "w", DisplayName: "AutoDis", MaxContext: 2000, Slots: 1, Enabled: true, AutoDisabled: true},
		{ID: "disabled", Provider: "openai", BaseURL: "http://u5", ModelID: "v", DisplayName: "Disabled", MaxContext: 2000, Slots: 1, Enabled: false},
		{ID: "small", Provider: "openai", BaseURL: "http://u6", ModelID: "q", DisplayName: "Small", MaxContext: 500, Slots: 1, Enabled: true},
	}
	a.setHealthState("down", &modelHealth{checked: true, healthy: false, lastErr: "down"})

	if got := a.modelFailoverPools("home"); len(got) != 1 || got[0] != "ok1" {
		t.Fatalf("failover(home) = %v, want [ok1] (twin is the same upstream model — the migration's; down is unhealthy; autodis + disabled are not available; small can't carry the context)", got)
	}
	// A recovered target rejoins — catalog order (ok1 is before down).
	a.setHealthState("down", &modelHealth{checked: true, healthy: true})
	if got := a.modelFailoverPools("home"); len(got) != 2 || got[0] != "ok1" || got[1] != "down" {
		t.Fatalf("failover(home) = %v, want [ok1 down] (catalog order)", got)
	}
	// The twin's own failover list: the home model is the same upstream
	// model (excluded either way) — the same candidates.
	if got := a.modelFailoverPools("twin"); len(got) != 2 || got[0] != "ok1" || got[1] != "down" {
		t.Fatalf("failover(twin) = %v, want [ok1 down]", got)
	}
	// An aux-owned pool id (perception work) fails over nowhere.
	if got := a.modelFailoverPools("aux-x"); len(got) != 0 {
		t.Fatalf("failover(aux-x) = %v, want none", got)
	}
	// A removed model fails over nowhere.
	if got := a.modelFailoverPools("ghost"); len(got) != 0 {
		t.Fatalf("failover(ghost) = %v, want none", got)
	}
	// From ok1's side (MaxContext 2000): home + twin are other models, but
	// their 1000 context can't carry ok1's 2000 — the capacity filter
	// works both directions. Only down (2000) remains. (Unknown health
	// counting as available is already pinned above: ok1 was never probed
	// and is in home's list.)
	if got := a.modelFailoverPools("ok1"); len(got) != 1 || got[0] != "down" {
		t.Fatalf("failover(ok1) = %v, want [down] (home + twin can't carry the 2000 context)", got)
	}
}

// TestTurnQueueFailsOver is the end-to-end queue failover: the
// conversation's model pool is full (a holder holds the only slot), the
// turn's job waits past the (shortened) threshold, and the scheduler fails
// it over to the other healthy model's free slot — the turn runs on the
// target, the reply row records the target, a harness notice explains the
// switch, the conversation keeps its original model pin, and the NEXT turn
// (the holder gone) runs on the home model again (the failover is per-turn).
func TestTurnQueueFailsOver(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	splitEndpoints(cfg)
	a.providers["m1"] = &probeProvider{}
	live := &probeProvider{}
	a.providers["m2"] = live
	// Shorten the threshold (New installs QueueMigrateAfter).
	a.sched.SetMigration(a.modelSatisfyingPools, 100*time.Millisecond)

	// A holder keeps m1's only slot (the pool is full — the turn's job
	// queues).
	holderStarted := make(chan struct{})
	releaseHolder := make(chan struct{})
	doneHolder := make(chan error, 1)
	go func() {
		doneHolder <- a.sched.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "m1"}, func(context.Context) error {
			close(holderStarted)
			<-releaseHolder
			return nil
		})
	}()
	<-holderStarted

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	gotID, reply, err := a.Turn(context.Background(), "u1", convID, "hi", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v (the queue failover should have landed the turn on m2)", err)
	}
	if gotID != convID || reply != "ok" {
		t.Fatalf("turn = (%q, %q), want (%q, ok)", gotID, reply, convID)
	}
	if n := live.chatCount(); n != 1 {
		t.Fatalf("m2 called %d times, want 1 (the turn failed over to it)", n)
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
		t.Fatalf("active model = %q, want m1 (the queue failover must not repin the conversation)", conv.ActiveModelID)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var sawNotice, sawReply bool
	for _, m := range msgs {
		if m.Role == roleHarnessNotice && strings.Contains(m.Content, "queue was full for") && strings.Contains(m.Content, "generated by Y") {
			sawNotice = true
		}
		if m.Role == roleAssistant && m.Content == "ok" {
			sawReply = true
			if m.ModelID == nil || *m.ModelID != "m2" {
				t.Fatalf("the reply row's model = %v, want m2 (the model that actually generated it)", m.ModelID)
			}
		}
	}
	if !sawNotice {
		t.Fatalf("no queue-failover notice row:\n%+v", msgs)
	}
	if !sawReply {
		t.Fatalf("no reply row:\n%+v", msgs)
	}
	// The holder goes: the NEXT turn runs on the home model again (per-turn
	// failover — the pin was never changed), with no second notice.
	close(releaseHolder)
	<-doneHolder
	if _, _, err := a.Turn(context.Background(), "u1", convID, "again", nil, nil, 0); err != nil {
		t.Fatalf("second Turn: %v (the home pool is free — it must run on m1)", err)
	}
	msgs, err = us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	notices, secondOnM1 := 0, false
	for _, m := range msgs {
		if m.Role == roleHarnessNotice {
			notices++
		}
		if m.Role == roleAssistant && m.Content == "ok" && m.ModelID != nil && *m.ModelID == "m1" {
			secondOnM1 = true
		}
	}
	if notices != 1 {
		t.Fatalf("harness notices = %d, want 1 (the second turn ran on the home model — no new failover)", notices)
	}
	if !secondOnM1 {
		t.Fatalf("the second turn did not run on m1 (the home model):\n%+v", msgs)
	}
}
