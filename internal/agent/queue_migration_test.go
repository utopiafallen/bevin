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
// pools are the OTHER catalog entries of the same model BY DISPLAY NAME —
// the same model served by different machines and quantizations carries
// different wire model IDs, and the user names them all the same — that
// are routable (admin-enabled, not auto-disabled) and not known-down
// (unknown health counts as available). A different display name never
// satisfies, even on the same wire model ID — a conversation pinned to a
// model must not run on another model's pools (the only model switch is
// the provider-down failover, mid-turn). An entry with no display name
// falls back to provider + wire model ID.
func TestAgentSatisfyingPools(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.Models = []config.Model{
		{ID: "home", Provider: "openai", BaseURL: "http://u1", ModelID: "glimmer-q4", DisplayName: "Glimmer 1.5", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "sameurl", Provider: "openai", BaseURL: "http://u1", APIKey: "k2", ModelID: "glimmer-q8", DisplayName: "Glimmer 1.5", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "otherend", Provider: "openai", BaseURL: "http://u2", ModelID: "glimmer-q4", DisplayName: "Glimmer 1.5", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "fast", Provider: "openai", BaseURL: "http://u3", ModelID: "glimmer-q4", DisplayName: "Fast", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "down", Provider: "openai", BaseURL: "http://u4", ModelID: "glimmer-q8", DisplayName: "Glimmer 1.5", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "autodis", Provider: "openai", BaseURL: "http://u5", ModelID: "glimmer-q4", DisplayName: "Glimmer 1.5", MaxContext: 1000, Slots: 1, Enabled: true, AutoDisabled: true},
		{ID: "disabled", Provider: "openai", BaseURL: "http://u6", ModelID: "glimmer-q4", DisplayName: "Glimmer 1.5", MaxContext: 1000, Slots: 1, Enabled: false},
		{ID: "plain1", Provider: "openai", BaseURL: "http://u7", ModelID: "plain", DisplayName: "", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "plain2", Provider: "openai", BaseURL: "http://u8", ModelID: "plain", DisplayName: "", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "plain3", Provider: "openai", BaseURL: "http://u9", ModelID: "other", DisplayName: "", MaxContext: 1000, Slots: 1, Enabled: true},
	}
	a.setHealthState("down", &modelHealth{checked: true, healthy: false, lastErr: "down"})

	// The same display name satisfies on ANY endpoint and ANY wire model
	// ID: sameurl (the same endpoint, a different key and quantization —
	// the API key and wire ID are not identity) and otherend (the same
	// model on another machine). fast shares home's wire model ID but is
	// a different display name — it never satisfies (nor is it satisfied
	// by). down (known-down), autodis (auto-disabled), and disabled
	// (admin-disabled) are not routable.
	if got := a.modelSatisfyingPools("home", ""); !sameStringList(got, []string{"home", "sameurl", "otherend"}) {
		t.Fatalf("satisfying(home) = %v, want [home sameurl otherend]", got)
	}
	if got := a.modelSatisfyingPools("otherend", ""); !sameStringList(got, []string{"home", "sameurl", "otherend"}) {
		t.Fatalf("satisfying(otherend) = %v, want the same set (symmetric, catalog order)", got)
	}
	if got := a.modelSatisfyingPools("fast", ""); !sameStringList(got, []string{"fast"}) {
		t.Fatalf("satisfying(fast) = %v, want [fast] (a different display name is a different model)", got)
	}
	// No display name: the provider + wire model ID fallback.
	if got := a.modelSatisfyingPools("plain1", ""); !sameStringList(got, []string{"plain1", "plain2"}) {
		t.Fatalf("satisfying(plain1) = %v, want [plain1 plain2] (no-display-name fallback)", got)
	}
	if got := a.modelSatisfyingPools("plain3", ""); !sameStringList(got, []string{"plain3"}) {
		t.Fatalf("satisfying(plain3) = %v, want [plain3]", got)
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
// conversation keeps its original model pin, and the NEXT turn queues
// on the cache holder (the endpoint that ran the first turn) for prefix
// reuse, not the pin.
func TestTurnQueueMigratesEndpoint(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	splitEndpoints(cfg)
	// m2 is the SAME model as m1 (the same display name — the routing
	// identity) on a different endpoint — the user's other machine
	// running it.
	for i := range cfg.Models {
		if cfg.Models[i].ID == "m2" {
			cfg.Models[i].DisplayName = cfg.Models[0].DisplayName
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
	// Pin the conversation to m1 explicitly: with m1 and m2 sharing a
	// display name, default resolution picks the least-loaded provider
	// (m2, while the holder has m1 busy) — the test's premise is a pin
	// on the BUSY home endpoint.
	if us, err := a.userStore("u1"); err != nil {
		t.Fatal(err)
	} else if err := us.SetConversationModel(convID, "m1"); err != nil {
		t.Fatalf("pin to m1: %v", err)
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
	// The holder goes: the NEXT turn queues on the cache holder (m2 —
	// the endpoint that ran the first turn, whose prefix cache the
	// second turn reuses) instead of retaking the pin, with a notice
	// naming the endpoint. The pin itself is still m1.
	close(releaseHolder)
	<-doneHolder
	if _, _, err := a.Turn(context.Background(), "u1", convID, "again", nil, nil, 0); err != nil {
		t.Fatalf("second Turn: %v", err)
	}
	if n := home.chatCount(); n != 0 {
		t.Fatalf("m1 called %d times, want 0 (the second turn queues on the cache holder)", n)
	}
	if n := live.chatCount(); n != 2 {
		t.Fatalf("m2 called %d times, want 2 (both turns ran on the holder)", n)
	}
	msgs, err = us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	notices, secondOnM2 := 0, false
	for _, m := range msgs {
		if m.Role == roleHarnessNotice {
			notices++
		}
		if m.Role == roleAssistant && m.Content == "ok" && m.ModelID != nil && *m.ModelID == "m2" {
			secondOnM2 = true
		}
	}
	if notices != 2 {
		t.Fatalf("harness notices = %d, want 2 (the migration, then the holder grant)", notices)
	}
	if !secondOnM2 {
		t.Fatalf("the second turn did not run on m2 (the cache holder):\n%+v", msgs)
	}
	conv, err = us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if conv.ActiveModelID != "m1" {
		t.Fatalf("active model = %q, want m1 (the holder preference must not repin the conversation)", conv.ActiveModelID)
	}
}

// TestPoolsSatisfyingLists pins the admin dashboard's routing context:
// PoolStatus.Satisfying names each pool's other migration / re-route
// targets (display-name siblings, health filtered), empty for a pool
// with no siblings and for aux-owned pools.
func TestPoolsSatisfyingLists(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.Models = []config.Model{
		{ID: "home", Provider: "openai", BaseURL: "http://u1", ModelID: "glimmer-q4", DisplayName: "Glimmer 1.5", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "sameurl", Provider: "openai", BaseURL: "http://u1", APIKey: "k2", ModelID: "glimmer-q8", DisplayName: "Glimmer 1.5", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "otherend", Provider: "openai", BaseURL: "http://u2", ModelID: "glimmer-q4", DisplayName: "Glimmer 1.5", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "down", Provider: "openai", BaseURL: "http://u4", ModelID: "glimmer-q8", DisplayName: "Glimmer 1.5", MaxContext: 1000, Slots: 1, Enabled: true},
		{ID: "fast", Provider: "openai", BaseURL: "http://u3", ModelID: "glimmer-q4", DisplayName: "Fast", MaxContext: 1000, Slots: 1, Enabled: true},
	}
	cfg.Aux = []config.AuxModel{
		{Kinds: []string{"audio"}, Provider: "llama", BaseURL: "http://u9", ModelID: "audio-9b", Slots: 2},
	}
	config.AssignAuxPoolIDs(cfg)
	a.setHealthState("down", &modelHealth{checked: true, healthy: false, lastErr: "down"})

	byID := map[string]PoolStatus{}
	for _, p := range a.Pools() {
		byID[p.ID] = p
	}
	if got := byID["home"].Satisfying; !sameStringList(got, []string{"sameurl", "otherend"}) {
		t.Fatalf("home satisfying = %v, want [sameurl otherend] (down is known-down)", got)
	}
	if got := byID["otherend"].Satisfying; !sameStringList(got, []string{"home", "sameurl"}) {
		t.Fatalf("otherend satisfying = %v, want [home sameurl]", got)
	}
	if got := byID["fast"].Satisfying; len(got) != 0 {
		t.Fatalf("fast satisfying = %v, want none (different display name)", got)
	}
	if got := byID["aux-audio-9b"].Satisfying; len(got) != 0 {
		t.Fatalf("aux satisfying = %v, want none (aux pools satisfy only themselves)", got)
	}
}
