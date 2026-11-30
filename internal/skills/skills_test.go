package skills

import (
	"strings"
	"testing"
)

// TestEmbeddedSetValid pins the embedded harness set at BUILD TIME: the
// runtime degrades a corrupt set to empty (the binary must not fail to
// start over skill content), so the test is what makes "a malformed file
// degrades the whole set" loud — a broken builtin file fails here, before
// it ships. It also pins that the 'research' skill (the first harness
// skill, the hypothesis loop) is in the set: the design's floor is
// expected to be non-empty.
func TestEmbeddedSetValid(t *testing.T) {
	all := All()
	if len(all) == 0 {
		t.Fatal("the embedded harness set is empty (a builtin file is malformed — the loader degrades the whole set on any violation)")
	}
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
	if ByName("research") == nil {
		t.Fatalf("the 'research' harness skill is missing from the set (have: %v)", Names())
	}
	// Sorted by name, and ByName aliases the same set.
	for i := 1; i < len(all); i++ {
		if all[i-1].Name >= all[i].Name {
			t.Fatalf("set not sorted: %v", Names())
		}
	}
}
