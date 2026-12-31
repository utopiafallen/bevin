package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/store"
)

func workOnlySnapshot() *store.PersonaSnapshot {
	return &store.PersonaSnapshot{PersonaID: "work", BasePersonaID: "work", Name: "Work", AllowedFacets: []string{"work"}, HistoryAllowed: false, Version: 1}
}

// approveAgentFacets seeds the P28 vocabulary as approved (Section
// 8a: persona creation rejects unapproved facets).
func approveAgentFacets(t *testing.T, us *store.UserStore, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, err := us.EnsureFacet(name, true); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPersonaFilteredBake: a gated profile entry never reaches the
// frozen prompt under a non-core snapshot, an allowed one does, an
// unfaceted one does not; core (the default creation) sees all.
func TestPersonaFilteredBake(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfile("work", "works at Acme", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfile("family", "daughter born Feb 2024", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfile("unfaceted", "secret note", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfileFacets("work", []string{"work"}); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfileFacets("family", []string{"family"}); err != nil {
		t.Fatal(err)
	}
	// Default creation is core: everything is baked.
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"works at Acme", "daughter born Feb 2024", "secret note"} {
		if !strings.Contains(conv.FrozenSystemPrompt, want) {
			t.Fatalf("core bake missing %q: %q", want, conv.FrozenSystemPrompt)
		}
	}
	// Freeze a non-core snapshot on the conversation and re-bake
	// (the compaction path): only the work entry survives.
	if err := us.SetConversationPersona(convID, workOnlySnapshot()); err != nil {
		t.Fatal(err)
	}
	conv, err = us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if err := bakeFrozenPrompt(us, conv); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conv.FrozenSystemPrompt, "works at Acme") {
		t.Fatalf("non-core bake dropped the allowed entry: %q", conv.FrozenSystemPrompt)
	}
	for _, gated := range []string{"daughter born Feb 2024", "secret note"} {
		if strings.Contains(conv.FrozenSystemPrompt, gated) {
			t.Fatalf("non-core bake leaked gated entry %q: %q", gated, conv.FrozenSystemPrompt)
		}
	}
	fresh, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fresh.FrozenSystemPrompt, "daughter") {
		t.Fatalf("stored re-bake leaked a gated entry: %q", fresh.FrozenSystemPrompt)
	}
}

// TestPersonaVoiceBaked: a named persona's style and autonomy reach
// the frozen prompt at creation, and editing the definition
// afterwards does not move the frozen voice — the re-bake reads the
// snapshot, not the live persona row.
func TestPersonaVoiceBaked(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	approveAgentFacets(t, us, "work")
	p, err := a.CreatePersona("u1", "Work", []string{"work"}, false, "formal", "ask first")
	if err != nil {
		t.Fatal(err)
	}
	convID, err := a.CreateConversationWithPersona(context.Background(), "u1", "work chat", "", "", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Active persona (frozen at creation):", "Style: formal", "Autonomy: ask first"} {
		if !strings.Contains(conv.FrozenSystemPrompt, want) {
			t.Fatalf("frozen prompt missing %q: %q", want, conv.FrozenSystemPrompt)
		}
	}
	if _, err := a.UpdatePersona("u1", p.ID, "Work", []string{"work"}, false, "plain", "decide alone"); err != nil {
		t.Fatal(err)
	}
	if err := bakeFrozenPrompt(us, conv); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conv.FrozenSystemPrompt, "Style: formal") || strings.Contains(conv.FrozenSystemPrompt, "Style: plain") {
		t.Fatalf("re-bake moved the frozen voice with the edit: %q", conv.FrozenSystemPrompt)
	}
}

// TestSearchAllWithPersonaGates: a gated memory/profile entry and a
// disallowed/untagged workspace's files never reach a search result
// under a non-core persona; core sees them all.
func TestSearchAllWithPersonaGates(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateMemoryWithFacets([]string{"work"}, "zephyr work fact", nil, 0.9, "test", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateMemoryWithFacets([]string{"family"}, "zephyr family fact", nil, 0.9, "test", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateMemoryWithFacets(nil, "zephyr unfaceted fact", nil, 0.9, "test", nil); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfile("work", "zephyr work profile", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfile("family", "zephyr family profile", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfileFacets("work", []string{"work"}); err != nil {
		t.Fatal(err)
	}
	if err := us.SetProfileFacets("family", []string{"family"}); err != nil {
		t.Fatal(err)
	}
	ws, err := us.CreateWorkspace("Zephyr WS", "zephyr workspace", "/tmp/zephyr-ws")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.AddWorkspaceFile(ws.ID, "zephyr-notes.md", "zephyr-notes.md", "text/plain", 10, "", "user", "doc", ""); err != nil {
		t.Fatal(err)
	}

	// Core: all three memories, both profile entries, the file.
	out, err := a.SearchAllWithPersona(context.Background(), "u1", "zephyr", "", ws.ID, 10, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(memIDs(out["memories"])); n != 3 {
		t.Fatalf("core memories = %d, want 3", n)
	}
	if n := len(anySlice[profileHit](out["profile"])); n != 2 {
		t.Fatalf("core profile hits = %d, want 2", n)
	}
	if n := len(anySlice[store.WorkspaceFile](out["workspace"])); n != 1 {
		t.Fatalf("core workspace files = %d, want 1 (untagged = core only)", n)
	}

	// Non-core (work only, history off): only the work memory and
	// profile entry; the untagged workspace's files are hidden.
	out, err = a.SearchAllWithPersona(context.Background(), "u1", "zephyr", "", ws.ID, 10, workOnlySnapshot(), "")
	if err != nil {
		t.Fatal(err)
	}
	mems := anySlice[store.Memory](out["memories"])
	if len(mems) != 1 || !strings.Contains(mems[0].Statement, "work fact") {
		t.Fatalf("non-core memories = %+v, want only the work fact", mems)
	}
	profs := anySlice[profileHit](out["profile"])
	if len(profs) != 1 || profs[0].Key != "work" {
		t.Fatalf("non-core profile = %+v, want only work", profs)
	}
	if n := len(anySlice[store.WorkspaceFile](out["workspace"])); n != 0 {
		t.Fatalf("non-core workspace files = %d, want 0 (untagged)", n)
	}
	if n := len(anySlice[SearchHit](out["conversations"])); n != 0 {
		t.Fatalf("history-off conversations = %d, want 0", n)
	}

	// Tagging the workspace "work" admits its files under non-core.
	if err := us.SetWorkspaceTags(ws.ID, []string{"work"}); err != nil {
		t.Fatal(err)
	}
	out, err = a.SearchAllWithPersona(context.Background(), "u1", "zephyr", "", ws.ID, 10, workOnlySnapshot(), "")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(anySlice[store.WorkspaceFile](out["workspace"])); n != 1 {
		t.Fatalf("tagged non-core workspace files = %d, want 1", n)
	}
}

// TestExecSearchUsesActivePersona: the search tool resolves the
// active conversation's snapshot from the context, so a non-core
// active conversation cannot search its way to a gated memory.
func TestExecSearchUsesActivePersona(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateMemoryWithFacets([]string{"family"}, "the zephyr family secret", nil, 0.9, "test", nil); err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("active", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetConversationPersona(conv.ID, workOnlySnapshot()); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), ctxConversationKey, conv.ID)
	raw := []byte(`{"q":"zephyr"}`)
	tl, ok := a.tools.Get("user_data_search")
	if !ok {
		t.Fatal("user_data_search not registered")
	}
	out, err := tl.Execute(ctx, "u1", raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "zephyr family secret") {
		t.Fatalf("execSearch leaked a gated memory under a non-core active conversation:\n%s", out)
	}
}

// TestPersonaImmutableAfterFirstMessage: a conversation frozen under
// a named persona cannot be restamped once it has a message, and
// editing the persona definition leaves the frozen snapshot alone.
func TestPersonaImmutableAfterFirstMessage(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	approveAgentFacets(t, us, "work", "family")
	p, err := a.CreatePersona("u1", "Work", []string{"work"}, false, "formal", "ask first")
	if err != nil {
		t.Fatal(err)
	}
	convID, err := a.CreateConversationWithPersona(context.Background(), "u1", "work chat", "", "", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if conv.Snapshot().IsCore() || conv.Snapshot().PersonaID != p.ID {
		t.Fatalf("creation snapshot = %+v, want named persona %s", conv.Snapshot(), p.ID)
	}
	if _, err := us.AppendMessage(convID, "user", "first", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := us.SetConversationPersona(convID, workOnlySnapshot()); err == nil {
		t.Fatal("persona must be immutable after the first message")
	}
	// Editing the definition does not move the frozen snapshot.
	if _, err := a.UpdatePersona("u1", p.ID, "Work", []string{"work", "family"}, true, "plain", "decide alone"); err != nil {
		t.Fatal(err)
	}
	conv, _ = us.GetConversation(convID)
	if conv.Snapshot().HistoryAllowed || len(conv.Snapshot().AllowedFacets) != 1 {
		t.Fatalf("frozen snapshot moved with the edit: %+v", conv.Snapshot())
	}
	// A new conversation takes the edited definition.
	convID2, err := a.CreateConversationWithPersona(context.Background(), "u1", "work 2", "", "", p.Name)
	if err != nil {
		t.Fatal(err)
	}
	conv2, _ := us.GetConversation(convID2)
	if !conv2.Snapshot().HistoryAllowed || len(conv2.Snapshot().AllowedFacets) != 2 {
		t.Fatalf("new conversation snapshot = %+v, want edited definition", conv2.Snapshot())
	}
	// Unknown persona refuses creation (no silent core widening).
	if _, err := a.CreateConversationWithPersona(context.Background(), "u1", "bad", "", "", "no-such-persona"); err == nil {
		t.Fatal("unknown persona must refuse creation")
	}
}

// TestRoomDefaultNeverCore: the multi-party default is the most
// restrictive persona, restricted when there is none — never core.
func TestRoomDefaultNeverCore(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	if snap, err := roomDefaultSnapshot(us); err != nil || snap.IsCore() || !snap.IsRestricted() {
		t.Fatalf("empty room default = %+v err=%v, want restricted", snap, err)
	}
	approveAgentFacets(t, us, "work", "family")
	if _, err := a.CreatePersona("u1", "Broad", []string{"work", "family"}, true, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CreatePersona("u1", "Narrow", []string{"work"}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	snap, err := roomDefaultSnapshot(us)
	if err != nil || snap.IsCore() || snap.Name != "Narrow" {
		t.Fatalf("room default = %+v err=%v, want Narrow", snap, err)
	}
}

// TestNoJobSpawnsUnderCore: spawnTask defaults to restricted, refuses
// core outright, and refuses an unconfirmed named persona.
func TestNoJobSpawnsUnderCore(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	// Default: restricted snapshot pending for dispatch.
	task, err := a.spawnTask(context.Background(), "u1", TaskSpec{Title: "default", Description: "d", Model: "m2"})
	if err != nil {
		t.Fatal(err)
	}
	a.tasks.mu.Lock()
	snap, ok := a.tasks.pendingPersonas[task.ID]
	a.tasks.mu.Unlock()
	if !ok || !snap.IsRestricted() || snap.IsCore() {
		t.Fatalf("default job persona = %+v ok=%v, want restricted", snap, ok)
	}
	_ = a.StopTask(context.Background(), "u1", task.ID)
	// Core refused, nothing created.
	if _, err := a.spawnTask(context.Background(), "u1", TaskSpec{Title: "core", Description: "d", Persona: "core"}); err == nil {
		t.Fatal("spawn under core must be refused")
	}
	// Unconfirmed named persona refused; confirmed accepted.
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	approveAgentFacets(t, us, "work")
	p, err := a.CreatePersona("u1", "Work", []string{"work"}, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.spawnTask(context.Background(), "u1", TaskSpec{Title: "draft", Description: "d", Persona: p.ID}); err == nil {
		t.Fatal("unconfirmed named persona must refuse the spawn")
	}
	task2, err := a.spawnTask(context.Background(), "u1", TaskSpec{Title: "confirmed", Description: "d", Persona: p.ID, PersonaConfirmed: true})
	if err != nil {
		t.Fatalf("confirmed named persona spawn: %v", err)
	}
	_ = a.StopTask(context.Background(), "u1", task2.ID)
}

// TestCronDefinePersonaConfirmation: cron_define refuses core and
// unconfirmed named personas (job not armed), accepts the restricted
// default, and requires a named confirmed persona for outward jobs.
func TestCronDefinePersonaConfirmation(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	// newTestAgent may not run the cron engine; guard like other
	// CreateJob tests do via a.crons check inside CreateJob.
	if a.crons == nil {
		t.Skip("cron engine not running in this harness")
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	// Built-in jobs are pre-seeded; count relative to the baseline.
	before, _ := us.ListCronJobs()
	base := JobSpec{Name: "t", ScheduleKind: "interval", ScheduleValue: "1h", ActionKind: "task", TaskTitle: "t", TaskDescription: "d"}
	id, _, err := a.CreateJob(context.Background(), "u1", base)
	if err != nil {
		t.Fatalf("restricted-default create: %v", err)
	}
	// The stored config carries the restricted default.
	stored, err := us.GetCronJob(id)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]string
	if err := json.Unmarshal([]byte(stored.ActionConfig), &cfg); err != nil || cfg["persona"] != "restricted" {
		t.Fatalf("stored persona = %v err=%v, want restricted", cfg, err)
	}
	jobs, _ := us.ListCronJobs()
	if len(jobs) != len(before)+1 {
		t.Fatalf("jobs after default create = %d, want baseline+1 (%d)", len(jobs), len(before)+1)
	}
	coreSpec := base
	coreSpec.Name, coreSpec.Persona = "core", "core"
	if _, _, err := a.CreateJob(context.Background(), "u1", coreSpec); err == nil {
		t.Fatal("core job must be refused")
	}
	approveAgentFacets(t, us, "work")
	p, err := a.CreatePersona("u1", "Work", []string{"work"}, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	draft := base
	draft.Name, draft.Persona = "draft", p.ID
	if _, _, err := a.CreateJob(context.Background(), "u1", draft); err == nil {
		t.Fatal("unconfirmed named persona must refuse the job")
	}
	confirmed := draft
	confirmed.Name, confirmed.PersonaConfirmed = "confirmed", true
	if _, _, err := a.CreateJob(context.Background(), "u1", confirmed); err != nil {
		t.Fatalf("confirmed named persona create: %v", err)
	}
	outward := base
	outward.Name, outward.ActsOutward = "outward", true
	if _, _, err := a.CreateJob(context.Background(), "u1", outward); err == nil {
		t.Fatal("outward job under the restricted default must be refused")
	}
	jobs, _ = us.ListCronJobs()
	if len(jobs) != len(before)+2 {
		t.Fatalf("jobs after refused creates = %d, want baseline+2 (only the two accepted)", len(jobs))
	}
}

// TestSpawnedTaskConversationIsRestricted: a default spawn's owned
// conversation is frozen restricted at dispatch (never core), so its
// profile bake and history gate already apply.
func TestSpawnedTaskConversationIsRestricted(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &fakeProvider{replies: []string{"done"}}
	a.providers["m2"] = fp
	task, err := a.spawnTask(context.Background(), "u1", TaskSpec{Title: "restricted check", Description: "d", Model: "m2"})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTaskState(t, a, "u1", task.ID, "done")
	if done.ConversationID == nil {
		t.Fatal("task has no owned conversation")
	}
	us, _ := a.userStore("u1")
	conv, err := us.GetConversation(*done.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	if conv.Snapshot().IsCore() || !conv.Snapshot().IsRestricted() || conv.Snapshot().HistoryOK() {
		t.Fatalf("task conversation snapshot = %+v, want restricted, history off", conv.Snapshot())
	}
}

// TestPersonaDefineTool: the conversational editor creates with
// history defaulting off and updates by id.
func TestPersonaDefineTool(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	tl, ok := a.tools.Get("persona_define")
	if !ok {
		t.Fatal("persona_define not registered")
	}
	if us0, err := a.userStore("u1"); err == nil {
		approveAgentFacets(t, us0, "family")
	}
	out, err := tl.Execute(context.Background(), "u1", []byte(`{"op":"create","name":"Family","allowed_facets":["family"],"style":"warm","autonomy":"decide alone on reversible, low-cost things"}`))
	if err != nil || !strings.Contains(out, "created persona") {
		t.Fatalf("create: out=%q err=%v", out, err)
	}
	// An unapproved facet is rejected by persona_define too — both
	// an unknown name and a registered-but-pending one (unlike the
	// HTTP editor, persona_define must not approve on save).
	if us0, err := a.userStore("u1"); err == nil {
		if _, err := us0.EnsureFacet("pendingfacet", false); err != nil {
			t.Fatal(err)
		}
	}
	out, err = tl.Execute(context.Background(), "u1", []byte(`{"op":"create","name":"Pending","allowed_facets":["pendingfacet"],"style":"","autonomy":""}`))
	if err != nil || !strings.Contains(out, "persona not created") || !strings.Contains(out, `"pendingfacet"`) {
		t.Fatalf("pending persona_define: out=%q err=%v", out, err)
	}
	if us0, err := a.userStore("u1"); err == nil {
		if f, err := us0.GetFacet("pendingfacet"); err != nil || f.Approved {
			t.Fatalf("pendingfacet after rejected persona_define = %+v err=%v, want still unapproved", f, err)
		}
	}
	out, err = tl.Execute(context.Background(), "u1", []byte(`{"op":"create","name":"Bogus","allowed_facets":["invented"],"style":"","autonomy":""}`))
	if err != nil || !strings.Contains(out, "persona not created") || !strings.Contains(out, `"invented"`) {
		t.Fatalf("unapproved persona_define: out=%q err=%v", out, err)
	}
	us, _ := a.userStore("u1")
	all, _ := us.ListPersonas()
	if len(all) != 1 || all[0].HistoryAllowed {
		t.Fatalf("created persona = %+v, want history off by default", all)
	}
	out, err = tl.Execute(context.Background(), "u1", []byte(`{"op":"update","persona_id":"`+all[0].ID+`","name":"Family","allowed_facets":["family"],"history_allowed":true,"style":"warm","autonomy":"ask first"}`))
	if err != nil || !strings.Contains(out, "updated persona") {
		t.Fatalf("update: out=%q err=%v", out, err)
	}
}
