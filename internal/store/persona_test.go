package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// nonCoreSnap is a work-only persona with history off.
func nonCoreSnap() *PersonaSnapshot {
	return &PersonaSnapshot{PersonaID: "work", BasePersonaID: "work", Name: "Work", AllowedFacets: []string{"work"}, HistoryAllowed: false, Version: 1}
}

func TestPersonaVisibilityStrictInclusion(t *testing.T) {
	snap := nonCoreSnap()
	if FacetsVisible([]string{"work"}, snap) != true {
		t.Fatal("single allowed facet must be visible")
	}
	if FacetsVisible([]string{"work", "family"}, snap) {
		t.Fatal("facet set with a disallowed facet must be hidden whole")
	}
	if FacetsVisible(nil, snap) || FacetsVisible([]string{}, snap) {
		t.Fatal("unfaceted must be hidden under non-core")
	}
	if !FacetsVisible(nil, nil) || !FacetsVisible([]string{"anything"}, nil) {
		t.Fatal("nil snapshot (core) must see everything")
	}
	core := CoreSnapshot()
	if !FacetsVisible(nil, &core) || !FacetsVisible([]string{"x"}, &core) {
		t.Fatal("core must see everything including unfaceted")
	}
	if snap.HistoryOK() || !core.HistoryOK() {
		t.Fatal("history flags wrong")
	}
	if WorkspaceTagsVisible(nil, snap) || WorkspaceTagsVisible([]string{"family"}, snap) {
		t.Fatal("untagged / disallowed-tag workspaces must be hidden under non-core")
	}
	if !WorkspaceTagsVisible([]string{"work"}, snap) || !WorkspaceTagsVisible(nil, &core) {
		t.Fatal("allowed-tag / core workspace visibility wrong")
	}
}

func TestValidateFacetListCapAndDedupe(t *testing.T) {
	got, err := ValidateFacetList([]string{" work ", "work", "family", ""})
	if err != nil || !reflect.DeepEqual(got, []string{"work", "family"}) {
		t.Fatalf("dedupe/trim = %v err=%v", got, err)
	}
	if _, err := ValidateFacetList([]string{"a", "b", "c", "d"}); err == nil {
		t.Fatal("4 facets must exceed the <=3 cap")
	}
	// NormalizeFacetList (persona allowed lists) has no cap.
	if got := NormalizeFacetList([]string{" a ", "a", "b", "c", "d", ""}); !reflect.DeepEqual(got, []string{"a", "b", "c", "d"}) {
		t.Fatalf("NormalizeFacetList = %v, want uncapped deduped [a b c d]", got)
	}
}

func TestCreateConversationStampsCoreSnapshot(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenUser(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := s.CreateConversation("hello", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if c.PersonaID != CorePersonaID || !c.Snapshot().IsCore() || !c.Snapshot().HistoryOK() {
		t.Fatalf("new conversation persona = %q %+v, want core", c.PersonaID, c.Snapshot())
	}
	fresh, err := s.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.PersonaID != CorePersonaID || !fresh.Snapshot().IsCore() {
		t.Fatalf("re-read persona = %q %+v, want core", fresh.PersonaID, fresh.Snapshot())
	}
}

func TestCreateMemoryWrapsSingleFacetAndCap(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenUser(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, err := s.CreateMemory("work", "the user works at Acme", nil, 0.9, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m.Facets, []string{"work"}) || m.Facet != "work" {
		t.Fatalf("legacy create facets = %v facet=%q", m.Facets, m.Facet)
	}
	got, err := s.GetMemory(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Facets, []string{"work"}) {
		t.Fatalf("re-read facets = %v", got.Facets)
	}
	if _, err := s.CreateMemoryWithFacets([]string{"a", "b", "c", "d"}, "too many", nil, 1, "test", nil); err == nil {
		t.Fatal("CreateMemoryWithFacets with 4 facets must error")
	}
	if err := s.SetMemoryFacets(m.ID, []string{"work", "family"}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetMemory(m.ID)
	if !reflect.DeepEqual(got.Facets, []string{"work", "family"}) || got.Facet != "work" {
		t.Fatalf("after SetMemoryFacets = %v facet=%q", got.Facets, got.Facet)
	}
}

func TestProfileFacetsAndFilteredText(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenUser(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetProfile("work", "works at Acme", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProfile("family", "daughter born Feb 2024", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProfile("unfaceted", "secret note", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProfileFacets("work", []string{"work"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProfileFacets("family", []string{"family"}); err != nil {
		t.Fatal(err)
	}
	core, err := s.ProfileTextForSnapshot(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"works at Acme", "daughter born Feb 2024", "secret note"} {
		if !strings.Contains(core, want) {
			t.Fatalf("core profile text missing %q: %q", want, core)
		}
	}
	filtered, err := s.ProfileTextForSnapshot(nonCoreSnap())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(filtered, "works at Acme") || strings.Contains(filtered, "daughter") || strings.Contains(filtered, "secret note") {
		t.Fatalf("non-core profile text = %q, want only the work entry", filtered)
	}
}

func TestWorkspaceTags(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenUser(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	w, err := s.CreateWorkspace("W", "desc", "/tmp/w")
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Tags) != 0 {
		t.Fatalf("new workspace tags = %v, want untagged", w.Tags)
	}
	if err := s.SetWorkspaceTags(w.ID, []string{"work", "work", "family"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetWorkspace(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Tags, []string{"work", "family"}) {
		t.Fatalf("workspace tags = %v", got.Tags)
	}
	if err := s.SetWorkspaceTags(w.ID, []string{"a", "b", "c", "d"}); err == nil {
		t.Fatal("4 workspace tags must exceed the <=3 cap")
	}
}

func TestPersonaAndFacetVocabularyCRUD(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenUser(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Section 8a: a persona may only name approved facets.
	if _, err := s.EnsureFacet("work", true); err != nil {
		t.Fatal(err)
	}
	p, err := s.CreatePersona("Work", []string{"work"}, false, "formal", "ask first")
	if err != nil {
		t.Fatal(err)
	}
	if p.ID == "" || p.HistoryAllowed {
		t.Fatalf("created persona = %+v", p)
	}
	got, err := s.GetPersona(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.AllowedFacets, []string{"work"}) || got.Name != "Work" {
		t.Fatalf("re-read persona = %+v", got)
	}
	// A facet first seen unapproved stays unapproved until approved.
	f, err := s.EnsureFacet("home", false)
	if err != nil || f.Approved {
		t.Fatalf("EnsureFacet unapproved = %+v err=%v", f, err)
	}
	if err := s.ApproveFacet("home"); err != nil {
		t.Fatal(err)
	}
	f, err = s.GetFacet("home")
	if err != nil || !f.Approved {
		t.Fatalf("approved facet = %+v err=%v", f, err)
	}
	f, err = s.GetFacet("work")
	if err != nil || !f.Approved {
		t.Fatalf("approved facet = %+v err=%v", f, err)
	}
	snap := SnapshotFromPersona(*got)
	if snap.IsCore() || snap.HistoryAllowed || !reflect.DeepEqual(snap.AllowedFacets, []string{"work"}) {
		t.Fatalf("snapshot from persona = %+v", snap)
	}
}

// TestRestrictedDefaultAndMostRestrictive pins Stage 2's defaults:
// restricted is non-core with history off and no facets, and the
// multi-party default picks the most restrictive persona — never
// core, and restricted when there is no persona to pick.
func TestRestrictedDefaultAndMostRestrictive(t *testing.T) {
	rs := RestrictedSnapshot()
	if rs.IsCore() || rs.IsRestricted() != true || rs.HistoryOK() || len(rs.AllowedFacets) != 0 || rs.BeyondRestricted() {
		t.Fatalf("restricted snapshot = %+v", rs)
	}
	core := CoreSnapshot()
	if !core.BeyondRestricted() || !nonCoreSnap().BeyondRestricted() {
		t.Fatal("core / facet-bearing snapshots must be beyond restricted")
	}
	if got := MostRestrictiveSnapshot(nil); !got.IsRestricted() {
		t.Fatalf("empty persona list default = %+v, want restricted", got)
	}
	pick := MostRestrictiveSnapshot([]Persona{
		{ID: "broad", Name: "Broad", AllowedFacets: []string{"work", "family"}, HistoryAllowed: true},
		{ID: "narrow", Name: "Narrow", AllowedFacets: []string{"work"}, HistoryAllowed: false},
	})
	if pick.PersonaID != "narrow" || pick.IsCore() {
		t.Fatalf("most restrictive pick = %+v, want narrow", pick)
	}
	// Tie on facets: history off beats history on.
	pick = MostRestrictiveSnapshot([]Persona{
		{ID: "hist", Name: "Hist", AllowedFacets: []string{"work"}, HistoryAllowed: true},
		{ID: "nohist", Name: "NoHist", AllowedFacets: []string{"work"}, HistoryAllowed: false},
	})
	if pick.PersonaID != "nohist" {
		t.Fatalf("history tie-break pick = %+v, want nohist", pick)
	}
}

// TestUpdatePersonaAndUncappedAllowedFacets pins the editor's
// update path and Section 8a's split cap: a persona's allowed
// list is uncapped (any number of approved facets), while the
// <=3 entry cap lives in ValidateFacetList (TestValidateFacetListCapAndDedupe).
func TestUpdatePersonaAndUncappedAllowedFacets(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenUser(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, name := range []string{"a", "b", "c", "d", "work", "family", "home"} {
		if _, err := s.EnsureFacet(name, true); err != nil {
			t.Fatal(err)
		}
	}
	// Four approved facets: no entry cap on a persona's allowed list.
	broad, err := s.CreatePersona("Broad", []string{"a", "b", "c", "d"}, false, "", "")
	if err != nil {
		t.Fatalf("CreatePersona with 4 approved facets must not hit the entry cap: %v", err)
	}
	if len(broad.AllowedFacets) != 4 {
		t.Fatalf("broad persona facets = %v, want 4", broad.AllowedFacets)
	}
	// Unapproved facets are rejected, naming the unapproved ones.
	if _, err := s.CreatePersona("Bad", []string{"work", "bogus"}, false, "", ""); err == nil || !strings.Contains(err.Error(), `"bogus"`) || strings.Contains(err.Error(), `"work"`) {
		t.Fatalf("unapproved create err = %v, want naming only bogus", err)
	}
	p, err := s.CreatePersona("Work", []string{"work"}, false, "formal", "ask first")
	if err != nil {
		t.Fatal(err)
	}
	updated, err := s.UpdatePersona(p.ID, "Work+", []string{"work", "family"}, true, "plain", "decide alone")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != "Work+" || !updated.HistoryAllowed || !reflect.DeepEqual(updated.AllowedFacets, []string{"work", "family"}) {
		t.Fatalf("updated persona = %+v", updated)
	}
	// Update to five approved facets is likewise uncapped.
	updated, err = s.UpdatePersona(p.ID, "Work+", []string{"work", "family", "home", "a", "b"}, false, "", "")
	if err != nil || len(updated.AllowedFacets) != 5 {
		t.Fatalf("update to 5 approved facets = %+v err=%v", updated, err)
	}
	if _, err := s.UpdatePersona(p.ID, "Work+", []string{"work", "nope"}, false, "", ""); err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Fatalf("unapproved update err = %v, want naming nope", err)
	}
	if _, err := s.UpdatePersona(CorePersonaID, "X", nil, false, "", ""); err == nil {
		t.Fatal("core must refuse edits")
	}
	if _, err := s.UpdatePersona("no-such", "X", nil, false, "", ""); err == nil {
		t.Fatal("updating a missing persona must error")
	}
}

// TestSetConversationPersonaImmutableAfterFirstMessage pins the
// creation-only freeze: a fresh conversation may be stamped, a
// conversation with a message may not.
func TestSetConversationPersonaImmutableAfterFirstMessage(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenUser(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := s.CreateConversation("hello", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetConversationPersona(c.ID, nonCoreSnap()); err != nil {
		t.Fatalf("fresh conversation stamp: %v", err)
	}
	if _, err := s.AppendMessage(c.ID, "user", "first", "", "", nil); err != nil {
		t.Fatal(err)
	}
	core := CoreSnapshot()
	if err := s.SetConversationPersona(c.ID, &core); err == nil {
		t.Fatal("persona must be immutable after the first message")
	}
	if got, _ := s.GetConversation(c.ID); got.Snapshot().PersonaID != "work" {
		t.Fatalf("snapshot after refused restamp = %+v, want work", got.Snapshot())
	}
}

// TestMigrationV37WrapsLegacyFacet simulates a pre-v37 store (all
// migrations through v36, a memory written with only the legacy
// facet column) and asserts v37 wraps it as a 1-element facets list.
func TestMigrationV37WrapsLegacyFacet(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "bevin.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Up to v36: v37 (and v38) are the pending migrations OpenUser applies.
	if err := migrateSchema(raw, userSchema, userMigrations[:len(userMigrations)-2], "bevin.db"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO memories (facet, statement, subject, confidence, status, provenance, created_at, updated_at) VALUES ('work', 'the user works at Acme', NULL, 1.0, 'active', 'test', 'x', 'x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO memories (facet, statement, subject, confidence, status, provenance, created_at, updated_at) VALUES ('', 'unfaceted fact', NULL, 1.0, 'active', 'test', 'x', 'x')`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := OpenUser(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mems, err := s.ListActiveMemories()
	if err != nil {
		t.Fatal(err)
	}
	if len(mems) != 2 {
		t.Fatalf("mems = %d, want 2", len(mems))
	}
	byStmt := map[string]Memory{}
	for _, m := range mems {
		byStmt[m.Statement] = m
	}
	if !reflect.DeepEqual(byStmt["the user works at Acme"].Facets, []string{"work"}) {
		t.Fatalf("wrapped facets = %v", byStmt["the user works at Acme"].Facets)
	}
	if len(byStmt["unfaceted fact"].Facets) != 0 {
		t.Fatalf("empty legacy facet must stay unfaceted, got %v", byStmt["unfaceted fact"].Facets)
	}
	// Persona columns exist with core defaults on pre-v37 rows.
	if err := raw2Query(dbPath); err != nil {
		t.Fatal(err)
	}
}

// TestMigrationV39BackfillsFacetVocabulary simulates a store at
// v38 — memories/profile carry facets JSON (as v37 wrapped them)
// but the facets table is empty except for one already-approved
// row — and asserts v39 registers the distinct non-empty values
// as unapproved vocabulary rows, preserving existing approvals.
func TestMigrationV39BackfillsFacetVocabulary(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "bevin.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Up to v38: v39 is the pending migration OpenUser applies.
	if err := migrateSchema(raw, userSchema, userMigrations[:len(userMigrations)-1], "bevin.db"); err != nil {
		t.Fatal(err)
	}
	insMem := `INSERT INTO memories (facet, statement, facets, subject, confidence, status, provenance, created_at, updated_at) VALUES (?, ?, ?, NULL, 1.0, 'active', 'test', 'x', 'x')`
	if _, err := raw.Exec(insMem, "work", "the user works at Acme", `["work"," family ",""]`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(insMem, "home", "the user lives in Lisbon", `["home","work"]`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(insMem, "", "unfaceted fact", `[]`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO profile (key, value, source, updated_at, facets) VALUES ('city', 'Lisbon', 'learned', 'x', '["home","travel"]')`); err != nil {
		t.Fatal(err)
	}
	// Already approved before v39: the backfill must not demote it.
	if _, err := raw.Exec(`INSERT INTO facets (name, created_at, approved) VALUES ('work', 'x', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := OpenUser(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.ListFacets()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"family": false, "home": false, "travel": false, "work": true}
	if len(got) != len(want) {
		t.Fatalf("backfilled facets = %+v, want %v", got, want)
	}
	for _, f := range got {
		ap, ok := want[f.Name]
		if !ok {
			t.Fatalf("unexpected facet %q in backfill %+v", f.Name, got)
		}
		if f.Approved != ap {
			t.Fatalf("facet %q approved = %v, want %v (all %+v)", f.Name, f.Approved, ap, got)
		}
	}
	// Reopening applies nothing new and the backfill is stable.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := OpenUser(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if got2, err := s2.ListFacets(); err != nil || len(got2) != len(want) {
		t.Fatalf("reopened facets = %+v err=%v, want %d rows", got2, err, len(want))
	}
}

func raw2Query(path string) error {
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer raw.Close()
	var n int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('conversations') WHERE name IN ('persona_id','persona_snapshot')`).Scan(&n); err != nil {
		return err
	}
	if n != 2 {
		return fmt.Errorf("persona columns = %d, want 2", n)
	}
	return nil
}
