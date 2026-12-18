package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
)

// sameStringList compares two string lists element by element (catalog
// order matters in the satisfying relation).
func sameStringList(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestAgentSatisfyingPools pins the migration policy: a model's satisfying
// pools are the OTHER catalog entries of the same upstream model (same
// provider + model ID — including a different endpoint/machine, the user's
// other machines running that model) that are routable (admin-enabled, not
// auto-disabled) and not known-down (unknown health counts as available);
// a DIFFERENT model never satisfies — a conversation pinned to it must not
// run on another model's pools (the only model switch is the provider-down
// failover, mid-turn).
func TestAgentSatisfyingPools(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.Models = []config.Model{
		{ID: "home", Provider: "openai", BaseURL: "http://u1", ModelID: "x", DisplayName: "Home", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "sameurl", Provider: "openai", BaseURL: "http://u1", APIKey: "k2", ModelID: "x", DisplayName: "SameURL", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "otherend", Provider: "openai", BaseURL: "http://u2", ModelID: "x", DisplayName: "OtherEnd", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "fast", Provider: "openai", BaseURL: "http://u3", ModelID: "y", DisplayName: "Fast", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "down", Provider: "openai", BaseURL: "http://u4", ModelID: "x", DisplayName: "Down", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "autodis", Provider: "openai", BaseURL: "http://u5", ModelID: "x", DisplayName: "AutoDis", MaxContext: 1000, Slots: 1, Enabled: true, AutoDisabled: true},
		{ID: "disabled", Provider: "openai", BaseURL: "http://u6", ModelID: "x", DisplayName: "Disabled", MaxContext: 1000, Slots: 1, Enabled: false},
	}
	a.setHealthState("down", &modelHealth{checked: true, healthy: false, lastErr: "down"})

	// The same upstream model satisfies on ANY endpoint: sameurl (the same
	// endpoint, a different key — the API key is not identity) and otherend
	// (the same model on another machine). fast is a different model — it
	// never satisfies (nor is it satisfied by). down (known-down), autodis
	// (auto-disabled), and disabled (admin-disabled) are not routable.
	if got := a.modelSatisfyingPools("home", ""); !sameStringList(got, []string{"home", "sameurl", "otherend"}) {
		t.Fatalf("satisfying(home) = %v, want [home sameurl otherend]", got)
	}
	if got := a.modelSatisfyingPools("otherend", ""); !sameStringList(got, []string{"home", "sameurl", "otherend"}) {
		t.Fatalf("satisfying(otherend) = %v, want the same set (symmetric, catalog order)", got)
	}
	if got := a.modelSatisfyingPools("fast", ""); !sameStringList(got, []string{"fast"}) {
		t.Fatalf("satisfying(fast) = %v, want [fast] (a different model is a different model)", got)
	}
	// A recovered endpoint rejoins.
	a.setHealthState("down", &modelHealth{checked: true, healthy: true})
	if got := a.modelSatisfyingPools("home", ""); !sameStringList(got, []string{"home", "sameurl", "otherend", "down"}) {
		t.Fatalf("satisfying(home) after recovery = %v, want [home sameurl otherend down]", got)
	}
	// An aux-owned pool id (perception work) and a removed model satisfy
	// only themselves.
	if got := a.modelSatisfyingPools("aux-x", ""); !sameStringList(got, []string{"aux-x"}) {
		t.Fatalf("satisfying(aux-x) = %v, want [aux-x]", got)
	}
	if got := a.modelSatisfyingPools("ghost", ""); !sameStringList(got, []string{"ghost"}) {
		t.Fatalf("satisfying(ghost) = %v, want [ghost]", got)
	}
}

// TestTurnQueueMigratesEndpoint is the end-to-end cross-endpoint migration:
// the conversation's model pool is full (a holder holds the only slot), the
// turn's job waits past the (shortened) threshold, and the scheduler
// migrates it to the SAME upstream model's other endpoint's free slot — the
// turn runs on the other endpoint, a harness notice names it, the
// conversation keeps its original model pin, and the NEXT turn (the holder
// gone) runs on the home endpoint again (the migration is per-turn).
func TestTurnQueueMigratesEndpoint(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	splitEndpoints(cfg)
	// m2 is the SAME upstream model as m1 (same provider + model ID) on a
	// different endpoint — the user's other machine running it.
	for i := range cfg.Models {
		if cfg.Models[i].ID == "m2" {
			cfg.Models[i].ModelID = cfg.Models[0].ModelID
		}
	}
	home := &probeProvider{}
	a.providers["m1"] = home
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
		t.Fatalf("Turn: %v (the queue migration should have landed the turn on m2)", err)
	}
	if gotID != convID || reply != "ok" {
		t.Fatalf("turn = (%q, %q), want (%q, ok)", gotID, reply, convID)
	}
	if n := live.chatCount(); n != 1 {
		t.Fatalf("m2 called %d times, want 1 (the turn migrated to the other endpoint)", n)
	}
	if n := home.chatCount(); n != 0 {
		t.Fatalf("m1 called %d times, want 0 (its slot was held — the turn must not run on it)", n)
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
		t.Fatalf("active model = %q, want m1 (the queue migration must not repin the conversation)", conv.ActiveModelID)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var sawNotice, sawReply bool
	for _, m := range msgs {
		if m.Role == roleHarnessNotice && strings.Contains(m.Content, "queue was full for") && strings.Contains(m.Content, "endpoint") {
			sawNotice = true
		}
		if m.Role == roleAssistant && m.Content == "ok" {
			sawReply = true
			if m.ModelID == nil || *m.ModelID != "m2" {
				t.Fatalf("the reply row's model = %v, want m2 (the endpoint that actually generated it)", m.ModelID)
			}
		}
	}
	if !sawNotice {
		t.Fatalf("no queue-migration notice row:\n%+v", msgs)
	}
	if !sawReply {
		t.Fatalf("no reply row:\n%+v", msgs)
	}
	// The holder goes: the NEXT turn runs on the home endpoint again
	// (per-turn migration — the pin was never changed), with no second
	// notice.
	close(releaseHolder)
	<-doneHolder
	if _, _, err := a.Turn(context.Background(), "u1", convID, "again", nil, nil, 0); err != nil {
		t.Fatalf("second Turn: %v (the home pool is free — it must run on m1)", err)
	}
	if n := home.chatCount(); n != 1 {
		t.Fatalf("m1 called %d times, want 1 (the second turn runs on the home endpoint)", n)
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
		t.Fatalf("harness notices = %d, want 1 (the second turn ran on the home endpoint — no new migration)", notices)
	}
	if !secondOnM1 {
		t.Fatalf("the second turn did not run on m1 (the home endpoint):\n%+v", msgs)
	}
}
