package agent

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/store"
)

// TestFacetProposeScopingAndWideningGate: facet_propose is offered
// only in the curation conversation, refused elsewhere; a widening
// proposal queues pending (entry unchanged), a narrowing one
// applies immediately.
func TestFacetProposeScopingAndWideningGate(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	tool, ok := a.tools.Get("facet_propose")
	if !ok {
		t.Fatal("facet_propose is not registered")
	}
	m, err := us.CreateMemory("work", "works at Acme", nil, 1, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Wire + executor: withheld/refused outside curation.
	chat, err := a.CreateConversation(context.Background(), "u1", "chat", "", "")
	if err != nil {
		t.Fatal(err)
	}
	chatConv, _ := us.GetConversation(chat)
	if wireOffers(a.wireTools(us, chatConv, ""), "facet_propose") {
		t.Fatal("facet_propose offered to a plain chat conversation")
	}
	res, err := tool.Execute(context.WithValue(context.Background(), ctxConversationKey, chat), "u1",
		[]byte(`{"kind":"facet_assignment","memory_id":`+strconv.FormatInt(m.ID, 10)+`,"to_facets":["work","family"]}`))
	if err != nil || !contains(res, "only available in the memory-curation task") {
		t.Fatalf("non-curation call = %q err=%v, want single-writer refusal", res, err)
	}
	// Curation conversation: widening queues pending.
	taskConvID, taskConv := makeCurationConv(t, a, us, "u1")
	if !wireOffers(a.wireTools(us, taskConv, ""), "facet_propose") {
		t.Fatal("facet_propose not offered to the curation conversation")
	}
	ctx := context.WithValue(context.Background(), ctxConversationKey, taskConvID)
	res, err = tool.Execute(ctx, "u1",
		[]byte(`{"kind":"facet_assignment","memory_id":`+strconv.FormatInt(m.ID, 10)+`,"to_facets":["work","family"],"reason":"family fact"}`))
	if err != nil || !contains(res, "WIDENING") || !contains(res, "NOT been applied") {
		t.Fatalf("widening proposal result = %q err=%v", res, err)
	}
	if got, _ := us.GetMemory(m.ID); len(got.Facets) != 1 {
		t.Fatalf("widening applied early: %v", got.Facets)
	}
	pending, err := us.ListPendingCurationProposals()
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending batch = %+v err=%v, want 1", pending, err)
	}
	// Approve the pending widening through the Agent wrapper.
	if _, err := a.ApproveCurationProposal("u1", pending[0].ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := us.GetMemory(m.ID); len(got.Facets) != 2 {
		t.Fatalf("approved widening facets = %v", got.Facets)
	}
	// Narrowing applies immediately.
	res, err = tool.Execute(ctx, "u1",
		[]byte(`{"kind":"facet_assignment","memory_id":`+strconv.FormatInt(m.ID, 10)+`,"to_facets":[]}`))
	if err != nil || !contains(res, "applied") {
		t.Fatalf("narrowing proposal result = %q err=%v", res, err)
	}
	if got, _ := us.GetMemory(m.ID); len(got.Facets) != 0 {
		t.Fatalf("narrowing did not apply: %v", got.Facets)
	}
}

// TestSpawnOverlayIntersectionPinned: a job spawned with an overlay
// asking for facets outside the base and history on gets the
// intersection pinned on the task row; the next spawn without an
// overlay carries none (expiry by spawn).
func TestSpawnOverlayIntersectionPinned(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	approveAgentFacets(t, us, "work", "calendar")
	p, err := a.CreatePersona("u1", "Work", []string{"work", "calendar"}, true, "formal", "ask first")
	if err != nil {
		t.Fatal(err)
	}
	hist := false
	task, err := a.spawnTask(context.Background(), "u1", TaskSpec{
		Title: "overlayed", Description: "d", Persona: p.ID, PersonaConfirmed: true,
		Overlay: &store.OverlayDefinition{
			BasePersonaID: p.ID, AllowedFacets: []string{"calendar", "family"}, FacetsSet: true,
			HistoryAllowed: &hist, Style: "plain", TaskInstructions: "cap at 3",
		},
	})
	if err != nil {
		t.Fatalf("overlay spawn: %v", err)
	}
	stored, err := us.GetTask(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	snap, perr := store.ParseSnapshot(stored.PersonaSnapshot)
	if perr != nil || snap == nil {
		t.Fatalf("task persona_snapshot = %q err=%v", stored.PersonaSnapshot, perr)
	}
	if len(snap.AllowedFacets) != 1 || snap.AllowedFacets[0] != "calendar" {
		t.Fatalf("pinned facets = %v, want intersection [calendar]", snap.AllowedFacets)
	}
	if snap.HistoryAllowed || snap.Overlay == nil || snap.Overlay.TaskInstructions != "cap at 3" {
		t.Fatalf("pinned overlay = %+v", snap)
	}
	a.tasks.mu.Lock()
	pending, _ := a.tasks.pendingPersonas[task.ID]
	a.tasks.mu.Unlock()
	if len(pending.AllowedFacets) != 1 || pending.AllowedFacets[0] != "calendar" {
		t.Fatalf("pending snapshot = %+v, want calendar-only", pending)
	}
	_ = a.StopTask(context.Background(), "u1", task.ID)
	// Overlay on an already-overlaid base (chain) is refused at spawn.
	if _, err := a.spawnTask(context.Background(), "u1", TaskSpec{
		Title: "chain", Description: "d", Persona: p.ID, PersonaConfirmed: true,
		PersonaSnapshot: snap,
		Overlay:         &store.OverlayDefinition{FacetsSet: true},
	}); err == nil {
		t.Fatal("overlay chain spawn must be refused")
	}
	// A plain spawn afterwards carries no overlay (expiry).
	task2, err := a.spawnTask(context.Background(), "u1", TaskSpec{Title: "plain", Description: "d", Persona: p.ID, PersonaConfirmed: true})
	if err != nil {
		t.Fatal(err)
	}
	stored2, _ := us.GetTask(task2.ID)
	snap2, _ := store.ParseSnapshot(stored2.PersonaSnapshot)
	if snap2.Overlay != nil || len(snap2.AllowedFacets) != 2 {
		t.Fatalf("next spawn must carry the full base, no overlay: %+v", snap2)
	}
	_ = a.StopTask(context.Background(), "u1", task2.ID)
}

// TestCronOverlayStoredOnJob: a cron job defined with an overlay
// stores it in its action config.
func TestCronOverlayStoredOnJob(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	if a.crons == nil {
		t.Skip("cron engine not running in this harness")
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	approveAgentFacets(t, us, "work", "calendar")
	p, err := a.CreatePersona("u1", "Work", []string{"work", "calendar"}, true, "", "")
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := a.CreateJob(context.Background(), "u1", JobSpec{
		Name: "overlayed", ScheduleKind: "interval", ScheduleValue: "1h",
		ActionKind: "task", TaskTitle: "t", TaskDescription: "d",
		Persona: p.ID, PersonaConfirmed: true,
		Overlay: &store.OverlayDefinition{BasePersonaID: p.ID, AllowedFacets: []string{"work"}, FacetsSet: true, TaskInstructions: "guidance only"},
	})
	if err != nil {
		t.Fatalf("overlay job create: %v", err)
	}
	stored, err := us.GetCronJob(id)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]string
	if err := json.Unmarshal([]byte(stored.ActionConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	var def store.OverlayDefinition
	if err := json.Unmarshal([]byte(cfg["overlay"]), &def); err != nil || !def.FacetsSet || len(def.AllowedFacets) != 1 || def.AllowedFacets[0] != "work" {
		t.Fatalf("stored overlay = %+v err=%v (cfg=%v)", def, err, cfg)
	}
	if strings.Contains(cfg["overlay"], "tool") {
		t.Fatal("overlay config must carry no action grants")
	}
}
