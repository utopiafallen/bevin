package store

import (
	"reflect"
	"testing"
)

func openCurationStore(t *testing.T) *UserStore {
	t.Helper()
	s, err := OpenUser(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// approveFacets seeds the P28 vocabulary as approved (Section 8a:
// persona creation rejects unapproved facets).
func approveFacets(t *testing.T, s *UserStore, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, err := s.EnsureFacet(name, true); err != nil {
			t.Fatal(err)
		}
	}
}

// TestFacetAssignmentWideningRequiresApproval: adding a facet to an
// entry queues pending and does not apply; approval applies it and
// approves the new vocabulary facet; rejection leaves it untouched.
func TestFacetAssignmentWideningRequiresApproval(t *testing.T) {
	s := openCurationStore(t)
	m, err := s.CreateMemory("work", "works at Acme", nil, 1, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.CreateCurationProposal("batch1", ProposalKindFacetAssignment, CurationProposalPayload{
		MemoryID: m.ID, ToFacets: []string{"work", "family"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Widening || p.Status != ProposalStatusPending {
		t.Fatalf("widening proposal = %+v, want pending widening", p)
	}
	got, _ := s.GetMemory(m.ID)
	if !reflect.DeepEqual(got.Facets, []string{"work"}) {
		t.Fatalf("pending widening applied early: facets = %v", got.Facets)
	}
	if _, err := s.CreateCurationProposal("batch1", ProposalKindFacetAssignment, CurationProposalPayload{
		MemoryID: m.ID, ToFacets: []string{"work"},
	}); err == nil {
		t.Fatal("no-change assignment must be refused")
	}
	// Reject a second widening proposal: nothing applies.
	p2, err := s.CreateCurationProposal("batch1", ProposalKindFacetAssignment, CurationProposalPayload{
		MemoryID: m.ID, ToFacets: []string{"family"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RejectProposal(p2.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetMemory(m.ID); !reflect.DeepEqual(got.Facets, []string{"work"}) {
		t.Fatalf("rejected proposal applied: facets = %v", got.Facets)
	}
	// Approve the first: facets apply, vocabulary approves family.
	if _, err := s.ApproveProposal(p.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetMemory(m.ID); !reflect.DeepEqual(got.Facets, []string{"work", "family"}) {
		t.Fatalf("approved facets = %v", got.Facets)
	}
	f, err := s.GetFacet("family")
	if err != nil || !f.Approved {
		t.Fatalf("approved proposal must approve the new facet: %+v err=%v", f, err)
	}
	if _, err := s.ApproveProposal(p.ID); err == nil {
		t.Fatal("double-approval of a decided proposal must be refused")
	}
}

// TestFacetAssignmentNarrowingAutoApplies: removing facets (incl.
// stripping all) applies immediately without approval.
func TestFacetAssignmentNarrowingAutoApplies(t *testing.T) {
	s := openCurationStore(t)
	if err := s.SetProfile("work", "works at Acme", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProfileFacets("work", []string{"work", "family"}); err != nil {
		t.Fatal(err)
	}
	p, err := s.CreateCurationProposal("", ProposalKindFacetAssignment, CurationProposalPayload{
		ProfileKey: "work", ToFacets: []string{"work"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.Widening || p.Status != ProposalStatusAutoApplied {
		t.Fatalf("narrowing proposal = %+v, want auto_applied non-widening", p)
	}
	entries, _ := s.GetProfileEntries()
	if !reflect.DeepEqual(entries[0].Facets, []string{"work"}) {
		t.Fatalf("narrowing did not apply: %+v", entries[0])
	}
	p2, err := s.CreateCurationProposal("", ProposalKindFacetAssignment, CurationProposalPayload{
		ProfileKey: "work", ToFacets: nil,
	})
	if err != nil || p2.Status != ProposalStatusAutoApplied {
		t.Fatalf("strip-all proposal = %+v err=%v, want auto_applied", p2, err)
	}
	if entries, _ := s.GetProfileEntries(); len(entries[0].Facets) != 0 {
		t.Fatalf("strip-all did not apply: %+v", entries[0])
	}
}

// TestFacetRenameWideningAndNarrowing: under Section 8a a persona
// may only allow approved facets, so a target a persona allows is
// already a vocabulary row — moving into it is a merge (widening,
// pending), not a rename; a rename to a brand-new name no persona
// gains from auto-applies.
func TestFacetRenameWideningAndNarrowing(t *testing.T) {
	s := openCurationStore(t)
	approveFacets(t, s, "work", "family")
	if _, err := s.CreatePersona("Work", []string{"work"}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreatePersona("Family", []string{"family"}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	m, err := s.CreateMemory("fam", "daughter born Feb 2024", nil, 1, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureFacet("fam", false); err != nil {
		t.Fatal(err)
	}
	// fam -> family as a rename: refused (family already exists).
	if _, err := s.CreateCurationProposal("", ProposalKindFacetRename, CurationProposalPayload{FromFacet: "fam", ToFacet: "family"}); err == nil {
		t.Fatal("rename onto an existing approved facet must be refused (use merge)")
	}
	// fam -> family as a merge: Family persona gains the entry.
	// Widening, pending until approved.
	p, err := s.CreateCurationProposal("", ProposalKindFacetMerge, CurationProposalPayload{FromFacet: "fam", ToFacet: "family"})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Widening || p.Status != ProposalStatusPending {
		t.Fatalf("merge into a persona's facet = %+v, want pending widening", p)
	}
	if got, _ := s.GetMemory(m.ID); got.Facets[0] != "fam" {
		t.Fatalf("pending merge applied early: %v", got.Facets)
	}
	if _, err := s.ApproveProposal(p.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetMemory(m.ID); !reflect.DeepEqual(got.Facets, []string{"family"}) {
		t.Fatalf("approved merge facets = %v", got.Facets)
	}
	// family -> fam2: no persona allows fam2. Narrowing, auto.
	p2, err := s.CreateCurationProposal("", ProposalKindFacetRename, CurationProposalPayload{FromFacet: "family", ToFacet: "fam2"})
	if err != nil {
		t.Fatal(err)
	}
	if p2.Widening || p2.Status != ProposalStatusAutoApplied {
		t.Fatalf("rename to an unallowed facet = %+v, want auto_applied", p2)
	}
	if got, _ := s.GetMemory(m.ID); !reflect.DeepEqual(got.Facets, []string{"fam2"}) {
		t.Fatalf("auto rename facets = %v", got.Facets)
	}
	// Rename onto an existing facet is a merge, not a rename.
	if _, err := s.EnsureFacet("work", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateCurationProposal("", ProposalKindFacetRename, CurationProposalPayload{FromFacet: "fam2", ToFacet: "work"}); err == nil {
		t.Fatal("rename onto an existing facet must be refused (use merge)")
	}
}

// TestFacetMergeBroadeningRequiresApproval: merging a facet into
// one another persona allows broadens that persona's reach.
func TestFacetMergeBroadeningRequiresApproval(t *testing.T) {
	s := openCurationStore(t)
	approveFacets(t, s, "work")
	if _, err := s.CreatePersona("Work", []string{"work"}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureFacet("job", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureFacet("work", false); err != nil {
		t.Fatal(err)
	}
	m, err := s.CreateMemory("job", "works at Acme", nil, 1, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.CreateCurationProposal("", ProposalKindFacetMerge, CurationProposalPayload{FromFacet: "job", ToFacet: "work"})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Widening || p.Status != ProposalStatusPending {
		t.Fatalf("broadening merge = %+v, want pending widening", p)
	}
	if _, err := s.RejectProposal(p.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetMemory(m.ID); got.Facets[0] != "job" {
		t.Fatalf("rejected merge applied: %v", got.Facets)
	}
	// Merge into a facet no persona allows: auto-applies.
	if _, err := s.EnsureFacet("misc", false); err != nil {
		t.Fatal(err)
	}
	p2, err := s.CreateCurationProposal("", ProposalKindFacetMerge, CurationProposalPayload{FromFacet: "job", ToFacet: "misc"})
	if err != nil || p2.Widening || p2.Status != ProposalStatusAutoApplied {
		t.Fatalf("non-broadening merge = %+v err=%v, want auto_applied", p2, err)
	}
	if got, _ := s.GetMemory(m.ID); !reflect.DeepEqual(got.Facets, []string{"misc"}) {
		t.Fatalf("auto merge facets = %v", got.Facets)
	}
}

// TestPersonaEditProposalWideningNarrowing: adding a facet or
// turning history on queues; removing a facet auto-applies.
func TestPersonaEditProposalWideningNarrowing(t *testing.T) {
	s := openCurationStore(t)
	approveFacets(t, s, "work")
	pers, err := s.CreatePersona("Work", []string{"work"}, false, "formal", "ask first")
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.CreateCurationProposal("", ProposalKindPersonaEdit, CurationProposalPayload{
		PersonaID: pers.ID,
		Persona:   &Persona{Name: "Work", AllowedFacets: []string{"work", "family"}, HistoryAllowed: false, Style: "formal", Autonomy: "ask first"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Widening || p.Status != ProposalStatusPending {
		t.Fatalf("facet-adding persona edit = %+v, want pending widening", p)
	}
	if got, _ := s.GetPersona(pers.ID); len(got.AllowedFacets) != 1 {
		t.Fatalf("pending persona edit applied early: %+v", got)
	}
	// History on is widening too.
	pHist, err := s.CreateCurationProposal("", ProposalKindPersonaEdit, CurationProposalPayload{
		PersonaID: pers.ID,
		Persona:   &Persona{Name: "Work", AllowedFacets: []string{"work"}, HistoryAllowed: true, Style: "formal", Autonomy: "ask first"},
	})
	if err != nil || !pHist.Widening {
		t.Fatalf("history-on edit = %+v err=%v, want widening", pHist, err)
	}
	if _, err := s.RejectProposal(pHist.ID); err != nil {
		t.Fatal(err)
	}
	// Narrowing: drop the only facet (style-only change would also
	// be narrowing, but facet removal is the load-bearing case).
	narrow, err := s.CreateCurationProposal("", ProposalKindPersonaEdit, CurationProposalPayload{
		PersonaID: pers.ID,
		Persona:   &Persona{Name: "Work", AllowedFacets: nil, HistoryAllowed: false, Style: "formal", Autonomy: "ask first"},
	})
	if err != nil || narrow.Widening || narrow.Status != ProposalStatusAutoApplied {
		t.Fatalf("facet-removing edit = %+v err=%v, want auto_applied", narrow, err)
	}
	if got, _ := s.GetPersona(pers.ID); len(got.AllowedFacets) != 0 {
		t.Fatalf("narrowing edit did not apply: %+v", got)
	}
}

// TestListStaleFacets: facets on active entries allowed by no
// persona are stale; persona-allowed ones are not.
func TestListStaleFacets(t *testing.T) {
	s := openCurationStore(t)
	approveFacets(t, s, "work")
	if _, err := s.CreatePersona("Work", []string{"work"}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateMemory("work", "works at Acme", nil, 1, "test", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateMemory("orphan", "nobody allows this", nil, 1, "test", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProfile("misc", "note", "curation"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProfileFacets("misc", []string{"ghost"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListStaleFacets()
	if err != nil || !reflect.DeepEqual(got, []string{"ghost", "orphan"}) {
		t.Fatalf("stale facets = %v err=%v, want [ghost orphan]", got, err)
	}
}

// TestResolveOverlayNeverWidensBase: intersection clamps extra
// facets and history-on asks; style/autonomy override, task
// instructions ride as guidance; chains and core are refused.
func TestResolveOverlayNeverWidensBase(t *testing.T) {
	base := PersonaSnapshot{PersonaID: "work", BasePersonaID: "work", Name: "Work", AllowedFacets: []string{"work", "calendar"}, HistoryAllowed: true, Style: "formal", Autonomy: "ask first", Version: 1}
	hist := false
	out, err := ResolveOverlay(base, OverlayDefinition{
		AllowedFacets: []string{"calendar", "family"}, FacetsSet: true,
		HistoryAllowed: &hist, Style: "plain", TaskInstructions: "cap at 3 emails",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out.AllowedFacets, []string{"calendar"}) {
		t.Fatalf("overlay facets = %v, want intersection [calendar]", out.AllowedFacets)
	}
	if out.HistoryAllowed {
		t.Fatal("overlay history true->false did not apply")
	}
	if out.Style != "plain" || out.Overlay == nil || out.Overlay.TaskInstructions != "cap at 3 emails" {
		t.Fatalf("overlay style/instructions = %+v", out)
	}
	if out.PersonaID != "work" || out.BasePersonaID != "work" {
		t.Fatalf("overlay must keep the base identity: %+v", out)
	}
	// History-on ask on a history-off base clamps to off.
	histOn := true
	out2, err := ResolveOverlay(PersonaSnapshot{PersonaID: "x", AllowedFacets: []string{"work"}, HistoryAllowed: false}, OverlayDefinition{HistoryAllowed: &histOn})
	if err != nil || out2.HistoryAllowed {
		t.Fatalf("history-on overlay must clamp to base off: %+v err=%v", out2, err)
	}
	// No facet subset declared: base facets inherited.
	out3, err := ResolveOverlay(base, OverlayDefinition{Style: "plain"})
	if err != nil || !reflect.DeepEqual(out3.AllowedFacets, base.AllowedFacets) {
		t.Fatalf("undeclared facet subset must inherit: %+v err=%v", out3, err)
	}
	// Chains and core refused.
	if _, err := ResolveOverlay(out, OverlayDefinition{}); err == nil {
		t.Fatal("overlay on an already-overlaid snapshot must be refused")
	}
	core := CoreSnapshot()
	if _, err := ResolveOverlay(core, OverlayDefinition{}); err == nil {
		t.Fatal("overlay on core must be refused")
	}
	if OverlayExpired("done") != true || OverlayExpired("todo") != false || OverlayExpired("in-progress") != false {
		t.Fatal("OverlayExpired state matrix wrong")
	}
}
