package skills

import (
	"sort"
	"strings"
	"testing"
)

// TestEmbeddedSetValid pins the EMBEDDED harness set at BUILD TIME: the
// runtime degrades a corrupt set to empty (the binary must not fail to
// start over skill content), so the test is what makes "a malformed file
// degrades the whole set" loud — a broken builtin file fails here, before
// it ships. An EMPTY set is a valid state (a withheld skill — research,
// 2026-11-29: the mechanism ships, the skill comes back once it settles),
// so this test validates every file that IS present without requiring
// any.
func TestEmbeddedSetValid(t *testing.T) {
	all := All()
	seen := map[string]bool{}
	for i, s := range all {
		if s.Name == "" || len(s.Name) > 120 {
			t.Fatalf("skill %d: invalid name %q (1-120 chars)", i, s.Name)
		}
		if s.Name != strings.TrimSpace(s.Name) {
			t.Fatalf("skill %d: name has leading/trailing whitespace: %q", i, s.Name)
		}
		if s.Description == "" || len(s.Description) > 500 {
			t.Fatalf("skill %q: invalid description (1-500 chars, got %d)", s.Name, len(s.Description))
		}
		if strings.Contains(s.Description, "\n") {
			t.Fatalf("skill %q: description must be one line", s.Name)
		}
		if s.Content == "" {
			t.Fatalf("skill %q: empty content", s.Name)
		}
		if seen[s.Name] {
			t.Fatalf("duplicate harness skill name %q", s.Name)
		}
		seen[s.Name] = true
	}
	// Sorted by name, and ByName aliases the same set.
	if !sort.SliceIsSorted(all, func(i, j int) bool { return all[i].Name < all[j].Name }) {
		t.Fatalf("set not sorted: %v", Names())
	}
	for _, s := range all {
		if ByName(s.Name) == nil {
			t.Fatalf("ByName(%q) = nil but the set lists it", s.Name)
		}
	}
}

// TestRegisterForTest — the fixture seam the tier tests depend on: with
// the embedded set empty (a withheld skill), the machinery is exercised
// by a registered fixture, and the embedded set always wins on a name
// collision (the build is truth).
func TestRegisterForTest(t *testing.T) {
	if ByName("fixture-skill") != nil {
		t.Fatal("fixture-skill exists before registration (the embedded set should not ship it)")
	}
	RegisterForTest("fixture-skill", "a test-only harness skill", "fixture body")
	s := ByName("fixture-skill")
	if s == nil || s.Description != "a test-only harness skill" || s.Content != "fixture body" {
		t.Fatalf("ByName after register = %+v", s)
	}
	found := false
	for _, x := range All() {
		if x.Name == "fixture-skill" {
			found = true
		}
	}
	if !found {
		t.Fatalf("All() = %v (want fixture-skill)", Names())
	}
	// A fixture never shadows an embedded skill of the same name.
	for _, x := range All() {
		if x.Name == "fixture-skill" {
			if _, embedded := baseByName["fixture-skill"]; embedded {
				t.Fatal("the fixture shadowed an embedded skill of the same name")
			}
		}
	}
}
