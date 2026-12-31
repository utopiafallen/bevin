package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/utopiafallen/bevin/internal/store"
)

// TestCurationProposalEndpoints pins Stage 3's HTTP surface: a
// widening proposal is listed in GET /api/profile and applies
// only after POST .../approve; reject leaves it unapplied.
func TestCurationProposalEndpoints(t *testing.T) {
	a, _ := reasoningModelApp(t)
	us, err := a.ag.UserStoreFor("bob")
	if err != nil {
		t.Fatal(err)
	}
	m, err := us.CreateMemory("work", "works at Acme", nil, 1, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := us.CreateCurationProposal("batch", store.ProposalKindFacetAssignment, store.CurationProposalPayload{
		MemoryID: m.ID, ToFacets: []string{"work", "family"},
	})
	if err != nil || !p.Widening {
		t.Fatalf("seeded proposal = %+v err=%v, want widening", p, err)
	}
	// Profile lists the pending batch.
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/profile", "tok-bob", nil))
	var prof struct {
		Proposals []struct {
			ID       int64  `json:"id"`
			Kind     string `json:"kind"`
			Widening bool   `json:"widening"`
			Status   string `json:"status"`
		} `json:"proposals"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &prof) != nil {
		t.Fatalf("profile code=%d body=%s", w.Code, w.Body.String())
	}
	if len(prof.Proposals) != 1 || prof.Proposals[0].ID != p.ID || !prof.Proposals[0].Widening {
		t.Fatalf("profile proposals = %+v, want the pending widening", prof.Proposals)
	}
	// Still unapplied before approval.
	if got, _ := us.GetMemory(m.ID); len(got.Facets) != 1 {
		t.Fatalf("widening applied before approval: %v", got.Facets)
	}
	// Approve via HTTP: applies.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/persona-proposals/"+strconv.FormatInt(p.ID, 10)+"/approve", "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("approve code=%d body=%s", w.Code, w.Body.String())
	}
	if got, _ := us.GetMemory(m.ID); len(got.Facets) != 2 {
		t.Fatalf("approved proposal facets = %v", got.Facets)
	}
	// A second widening proposal, rejected: stays unapplied.
	p2, err := us.CreateCurationProposal("batch", store.ProposalKindFacetAssignment, store.CurationProposalPayload{
		MemoryID: m.ID, ToFacets: []string{"work", "family", "home"},
	})
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/persona-proposals/"+strconv.FormatInt(p2.ID, 10)+"/reject", "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("reject code=%d body=%s", w.Code, w.Body.String())
	}
	if got, _ := us.GetMemory(m.ID); len(got.Facets) != 2 {
		t.Fatalf("rejected proposal applied: %v", got.Facets)
	}
	// Re-approving a decided proposal is refused.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/persona-proposals/"+strconv.FormatInt(p.ID, 10)+"/approve", "tok-bob", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("double approve code=%d, want 400", w.Code)
	}
}

// TestCurationProposalCountEndpoint pins GET
// /api/persona-proposals/count: 0 with none pending, N with N
// pending widening proposals, and narrowing proposals (which
// auto-apply) never counted.
func TestCurationProposalCountEndpoint(t *testing.T) {
	a, _ := reasoningModelApp(t)
	us, err := a.ag.UserStoreFor("bob")
	if err != nil {
		t.Fatal(err)
	}
	getCount := func() int {
		w := httptest.NewRecorder()
		a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/persona-proposals/count", "tok-bob", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("count code=%d body=%s", w.Code, w.Body.String())
		}
		var resp struct {
			Pending int `json:"pending"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("count body=%s: %v", w.Body.String(), err)
		}
		return resp.Pending
	}
	if got := getCount(); got != 0 {
		t.Fatalf("initial count = %d, want 0", got)
	}
	// A narrowing proposal auto-applies and must not count.
	m, err := us.CreateMemoryWithFacets([]string{"work", "family"}, "works at Acme", nil, 1, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	narrow, err := us.CreateCurationProposal("batch", store.ProposalKindFacetAssignment, store.CurationProposalPayload{
		MemoryID: m.ID, ToFacets: []string{"work"},
	})
	if err != nil || narrow.Widening || narrow.Status != store.ProposalStatusAutoApplied {
		t.Fatalf("narrowing seed = %+v err=%v, want auto-applied non-widening", narrow, err)
	}
	if got := getCount(); got != 0 {
		t.Fatalf("count after narrowing = %d, want 0", got)
	}
	// Two widening proposals queue pending and count.
	p1, err := us.CreateCurationProposal("batch", store.ProposalKindFacetAssignment, store.CurationProposalPayload{
		MemoryID: m.ID, ToFacets: []string{"work", "family"},
	})
	if err != nil || !p1.Widening || p1.Status != store.ProposalStatusPending {
		t.Fatalf("widening seed 1 = %+v err=%v, want pending widening", p1, err)
	}
	m2, err := us.CreateMemory("work", "second fact", nil, 1, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateCurationProposal("batch", store.ProposalKindFacetAssignment, store.CurationProposalPayload{
		MemoryID: m2.ID, ToFacets: []string{"work", "family"},
	}); err != nil {
		t.Fatal(err)
	}
	if got := getCount(); got != 2 {
		t.Fatalf("count with two pending widening = %d, want 2", got)
	}
	// Deciding one drops the count.
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/persona-proposals/"+strconv.FormatInt(p1.ID, 10)+"/approve", "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("approve code=%d body=%s", w.Code, w.Body.String())
	}
	if got := getCount(); got != 1 {
		t.Fatalf("count after deciding one = %d, want 1", got)
	}
}
