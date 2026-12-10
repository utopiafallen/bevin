package docs

import (
	"os"
	"testing"
)

// TestBrandDocMatchesWebBrand — the seeded brand doc is a byte-exact
// copy of web/BRAND.md (the canonical brand doc, edited on the web
// side): if the embed drifted, the doc the harness seeds into every
// user's default workspace would silently differ from its source. The
// pin makes the re-copy loud: update builtin/brand.md whenever
// web/BRAND.md changes (copy the file, don't retype it).
func TestBrandDocMatchesWebBrand(t *testing.T) {
	// The repo root is two levels up from this package directory.
	web, err := os.ReadFile("../../web/BRAND.md")
	if err != nil {
		t.Fatalf("read web/BRAND.md: %v", err)
	}
	if string(web) != BrandDoc() {
		t.Error("the embedded brand doc (builtin/brand.md) has drifted from web/BRAND.md — re-copy the file")
	}
}
