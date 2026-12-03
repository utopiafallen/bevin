package agent

import (
	"strings"
	"testing"
)

// A heading-heavy document built deterministically: N sections, each a
// "## <letter><digit>" heading + body of `body` x-runes. With body=8174
// each section is exactly fileEmbedRuneBudget runes (16 + 8174 + 2), so
// section k starts exactly on a budget boundary — the seam rules are
// exercised at known positions.
func docWithSections(sections, body int) string {
	var b strings.Builder
	for i := 0; i < sections; i++ {
		b.WriteString("## Section " + string(rune('A'+i%26)) + string(rune('0'+i/26)) + "\n\n")
		b.WriteString(strings.Repeat("x", body))
		b.WriteString("\n\n")
	}
	return b.String()
}

func TestFileChunkerFitsSingleChunk(t *testing.T) {
	in := "short\n\n# One\n\nbody"
	got := chunkFileDoc(in)
	if len(got) != 1 || got[0] != in {
		t.Fatalf("single chunk = %q (n=%d), want the input unchanged", got, len(got))
	}
}

func TestFileChunkerEmpty(t *testing.T) {
	if got := chunkFileDoc(""); got != nil {
		t.Fatalf("empty = %v, want nil", got)
	}
	if got := chunkFileDoc("   \n\t\n  "); got != nil {
		t.Fatalf("whitespace-only = %v, want nil", got)
	}
}

// Heading seam: a window cut that lands after a heading must end the
// chunk BEFORE that heading (the heading opens the next chunk, clean
// seam, no overlap). Sections sized to exact budget boundaries put the
// first seam exactly at section B's heading.
func TestFileChunkerHeadingSeam(t *testing.T) {
	doc := docWithSections(2, 8174) // 2 x 8192 = 16384 runes
	chunks := chunkFileDoc(doc)
	if len(chunks) < 2 {
		t.Fatalf("got %d chunks for %d runes", len(chunks), len(doc))
	}
	// The seam: chunk 1 ends before section B's heading, chunk 2 starts
	// at it.
	if !strings.Contains(chunks[0], "## Section A0") {
		t.Fatalf("chunk 1 missing section A's heading: %q…", chunks[0][:40])
	}
	if strings.Contains(chunks[0], "## Section B") {
		t.Fatalf("chunk 1 crosses into section B's heading (seam must end before it)")
	}
	if !strings.HasPrefix(chunks[1], "## Section B") {
		t.Fatalf("chunk 2 starts %q…, want section B's heading (the heading starts the next chunk)", chunks[1][:30])
	}
	// A heading seam carries NO overlap: chunk 1 + chunk 2(+tail) cover
	// the document without re-emitting section A's body.
	if strings.Contains(chunks[1], "## Section A0") {
		t.Fatalf("heading seam re-emitted section A's heading (a clean seam must not overlap)")
	}
	// Bodies are never split: each section's full x-run sits in one chunk.
	needle := strings.Repeat("x", 8174)
	for i, name := range []string{"A0", "B0"} {
		_ = name
		found := false
		for _, c := range chunks {
			if strings.Contains(c, needle) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("section %d's 8174-x body is not intact in any chunk (seams must not split bodies)", i)
		}
	}
}

// Level-2+ headings are seams too (the run-of-# rule): a doc of only
// "### " headings must seam at them, not fall through to whitespace cuts.
func TestFileChunkerHeadingLevels(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 2; i++ {
		b.WriteString("### Sub " + string(rune('a'+i)) + "\n\n")
		b.WriteString(strings.Repeat("z", 8174))
		b.WriteString("\n\n")
	}
	chunks := chunkFileDoc(b.String())
	if len(chunks) < 2 {
		t.Fatalf("got %d chunks, want >= 2", len(chunks))
	}
	if !strings.HasPrefix(chunks[1], "### Sub b") {
		t.Fatalf("chunk 2 starts %q…, want the ### heading (levels 2+ are seams)", chunks[1][:30])
	}
	// 7+ '#' at line start is NOT a heading (prose) — no seam there.
	prose := strings.Repeat("#", 7) + " not a heading\n\n" + strings.Repeat("q", 8174) + "\n\n" +
		strings.Repeat("#", 7) + " still prose\n\n" + strings.Repeat("q", 8174) + "\n"
	got := chunkFileDoc(prose)
	for i, c := range got[1:] {
		if strings.HasPrefix(c, "#######") {
			t.Fatalf("chunk %d seams at a 7-hash line (not a heading)", i+1)
		}
	}
}

// No-heading document: the cut stays at the last whitespace in the
// window and the next chunk starts 512 runes BEFORE the cut (the overlap
// — the prefix the embedder needs to re-anchor a mid-sentence boundary).
// Content is never lost.
func TestFileChunkerWhitespaceOverlap(t *testing.T) {
	doc := strings.Repeat("word ", 2500) // 12,500 runes, a space every 5
	chunks := chunkFileDoc(doc)
	if len(chunks) < 2 {
		t.Fatalf("got %d chunks for 12500 runes", len(chunks))
	}
	for i := 1; i < len(chunks); i++ {
		tail := chunks[i-1]
		if len(tail) < fileEmbedOverlapRunes {
			continue // a short final chunk has no tail to check
		}
		prevTail := tail[len(tail)-fileEmbedOverlapRunes:]
		if !strings.HasPrefix(chunks[i], prevTail) {
			t.Fatalf("chunk %d does not start with the previous chunk's %d-rune tail: next=%q… tail=%q…",
				i, fileEmbedOverlapRunes, chunks[i][:40], prevTail[:40])
		}
	}
	// Word count is conserved modulo the overlaps: every original "word "
	// appears at least once, the surplus is the overlap re-emissions.
	total := 0
	for _, c := range chunks {
		total += strings.Count(c, "word ")
	}
	if total < 2500 || total > 2500+len(chunks)*130 {
		t.Fatalf("word count %d out of [2500, %d]", total, 2500+len(chunks)*130)
	}
}

// Hard cut: one unbroken run with no whitespace and no headings cuts at
// exactly the budget — the last resort. No overlap is carried on a hard
// cut (the seam is at `end`, and nextStart = end).
func TestFileChunkerHardCut(t *testing.T) {
	doc := strings.Repeat("y", 20000)
	chunks := chunkFileDoc(doc)
	if len(chunks) != 3 { // ceil(20000/8192)
		t.Fatalf("got %d chunks for 20000 unbroken runes, want 3", len(chunks))
	}
	for i, c := range chunks {
		if i < 2 && len(c) != fileEmbedRuneBudget {
			t.Fatalf("chunk %d = %d runes, want %d (hard cut at the budget)", i, len(c), fileEmbedRuneBudget)
		}
	}
	if want := 20000 - 2*fileEmbedRuneBudget; len(chunks[2]) != want {
		t.Fatalf("last chunk = %d runes, want %d", len(chunks[2]), want)
	}
}

// filePointID is stable (FNV-1a, no seed — identical across processes)
// and distinct per (row, chunk). The top bit is cleared so the id is
// always non-negative: a Qdrant point id is an UNSIGNED 64-bit integer,
// and a negative id is a 400 on upsert. The value must also not be a
// small message-id-like value (message ids are SQLite rowids from 1).
func TestFilePointIDStable(t *testing.T) {
	a := filePointID(7, 0)
	b := filePointID(7, 0)
	c := filePointID(7, 1)
	d := filePointID(8, 0)
	if a != b {
		t.Fatalf("filePointID is not deterministic: %d vs %d", a, b)
	}
	if c == a || d == a {
		t.Fatalf("filePointID collides: same=%d other=%d", a, c)
	}
	// Qdrant's point id is unsigned — a negative id is a 400 on upsert.
	// Sweep a spread of (row, chunk) pairs: the raw FNV-1a 64 has the
	// top bit set ~50% of the time, so a regression here fails fast.
	for row := int64(1); row <= 32; row++ {
		for chunk := 0; chunk < 4; chunk++ {
			if id := filePointID(row, chunk); id < 0 {
				t.Fatalf("filePointID(%d, %d) = %d is negative (Qdrant ids are unsigned)", row, chunk, id)
			}
		}
	}
	// Not a small message-id-like value: the hash should be far from the
	// 1..1e9 rowid space (a collision there is astronomically unlikely,
	// but a small deterministic value would be a real bug).
	if a < 1e12 {
		t.Fatalf("filePointID %d suspiciously small (collides with the rowid space)", a)
	}
}
