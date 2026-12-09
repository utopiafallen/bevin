package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeFakePopplerBin drops fake pdftotext + pdfimages shell scripts
// into dir (the sidecar's binary layout — one directory): pdftotext
// prints the canned two-page text; pdfimages serves a -list table
// (a kept 64x64 on page 1, a filtered 10x10 on page 2, a kept 200x150
// on page 2) and extracts three tiny PNGs in list order.
func writeFakePopplerBin(t *testing.T, dir string) {
	t.Helper()
	// pdftotext: "pdftotext -layout <file> -" → the pages, form-feed
	// separated, the last separator included (poppler's habit).
	pdftotext := `#!/bin/sh
# args: -layout <file> -
printf 'Page one with some body text.\fPage two continues.\f'
`
	// pdfimages: "-list <file>" → the table (0-based pages, like the
	// real poppler); "-png -all <file> <prefix>" → prefix-000.png ..
	// in list order.
	pdfimages := `#!/bin/sh
if [ "$1" = "-list" ]; then
	printf 'page   num  type   width height color comp bpc  smask image\n'
	printf '   0     0 image     64    64  RGB   3   8    0     Im0\n'
	printf '   1     1 image     10    10  RGB   3   8    0     Im1\n'
	printf '   1     2 image    200   150  RGB   3   8    0     Im2\n'
	exit 0
fi
if [ "$1" = "-png" ] && [ "$2" = "-all" ]; then
	prefix="$4"
	i=0
	while [ $i -lt 3 ]; do
		# the PNG magic (octal — POSIX printf has no \x) + 4 payload bytes
		printf '\211P\116G\015\012\032\012\000\001\002\003' > "$prefix-$(printf '%03d' $i).png"
		i=$((i+1))
	done
	exit 0
fi
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "pdftotext"), []byte(pdftotext), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pdfimages"), []byte(pdfimages), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestIngestPDFUnitsFake pins the PDF pipeline's assembly against a
// canned poppler: two page text units (page numbers on the payload)
// and two image units (the 10x10 filtered out, pages mapped from
// -list).
func TestIngestPDFUnitsFake(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake poppler bin is a POSIX shell script — this test runs on Linux")
	}
	dir := t.TempDir()
	writeFakePopplerBin(t, dir)
	src := filepath.Join(dir, "doc.pdf")
	if err := os.WriteFile(src, []byte("fake pdf"), 0o644); err != nil {
		t.Fatal(err)
	}
	units, gate, err := ingestPDFUnits(context.Background(), filepath.Join(dir, "pdftotext"), src)
	if err != nil {
		t.Fatal(err)
	}
	if gate {
		t.Fatal("a text+image PDF gated")
	}
	var textUnits, imageUnits int
	for _, u := range units {
		switch u.Kind {
		case UnitTextChunk:
			textUnits++
			if u.Page < 1 || u.Page > 2 {
				t.Fatalf("text unit page = %d, want 1..2", u.Page)
			}
		case UnitImage:
			imageUnits++
			if u.Page != 1 && u.Page != 2 {
				t.Fatalf("image unit page = %d, want 1 or 2", u.Page)
			}
		default:
			t.Fatalf("unit kind %q, want text-chunk or image", u.Kind)
		}
	}
	if textUnits != 2 {
		t.Fatalf("text units = %d, want 2 (one per page)", textUnits)
	}
	if imageUnits != 2 {
		t.Fatalf("image units = %d, want 2 (the 10x10 is filtered)", imageUnits)
	}
}

// TestIngestPDFGate pins the not-a-PDF path (pdftotext refuses →
// gate, no error).
func TestIngestPDFGate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake poppler bin is a POSIX shell script — this test runs on Linux")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pdftotext"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pdfimages"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "notapdf.pdf")
	if err := os.WriteFile(src, []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	units, gate, err := ingestPDFUnits(context.Background(), filepath.Join(dir, "pdftotext"), src)
	if err != nil {
		t.Fatalf("err = %v, want the gate", err)
	}
	if !gate || units != nil {
		t.Fatalf("gate=%v units=%v, want the gate", gate, units)
	}
}

// TestIngestPDFMissingPoppler pins the transient path: no sidecar
// path and no system poppler → error (retry), not a gate.
func TestIngestPDFMissingPoppler(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	src := filepath.Join(t.TempDir(), "doc.pdf")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, gate, err := ingestPDFUnits(context.Background(), "", src)
	if err == nil {
		t.Fatalf("gate=%v, want the transient error", gate)
	}
	if gate || !strings.Contains(err.Error(), "poppler not configured") {
		t.Fatalf("gate=%v err=%v, want the not-configured error", gate, err)
	}
}

// writeTestDOCX builds a minimal real DOCX (a zip: the document part
// with two paragraphs — the first carrying a tab run — plus a PNG in
// word/media).
func writeTestDOCX(t *testing.T, p string) {
	t.Helper()
	docXML := `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
<w:body>
<w:p><w:r><w:t>First line, </w:t></w:r><w:r><w:tab/></w:r><w:r><w:t>then a tab.</w:t></w:r></w:p>
<w:p><w:r><w:t>Second line.</w:t></w:r></w:p>
</w:body></w:document>`
	tinyPNG := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0, 1, 2, 3}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(docXML)); err != nil {
		t.Fatal(err)
	}
	w, err = zw.Create("word/media/image1.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(tinyPNG); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestIngestDOCXUnits pins the DOCX pipeline against a real (minimal)
// OOXML zip: the body text is extracted (paragraphs as lines, the tab
// run preserved) into text units, and the embedded PNG is an image
// unit.
func TestIngestDOCXUnits(t *testing.T) {
	p := filepath.Join(t.TempDir(), "note.docx")
	writeTestDOCX(t, p)
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	units, ok := ingestDOCXUnits(data)
	if !ok {
		t.Fatal("a real docx gated")
	}
	var text, image int
	for _, u := range units {
		switch u.Kind {
		case UnitTextChunk:
			text++
		case UnitImage:
			image++
		default:
			t.Fatalf("unit kind %q", u.Kind)
		}
	}
	if text != 1 {
		t.Fatalf("text units = %d, want 1 (the short doc is one chunk)", text)
	}
	if image != 1 {
		t.Fatalf("image units = %d, want 1", image)
	}
	joined := ""
	for _, u := range units {
		joined += u.Text
	}
	if !strings.Contains(joined, "First line, \tthen a tab.") || !strings.Contains(joined, "Second line.") {
		t.Fatalf("text = %q, want both paragraphs with the tab run", joined)
	}
	// Not a docx (a plain zip without the document part) → gate.
	if _, ok := ingestDOCXUnits([]byte("not a zip at all")); ok {
		t.Fatal("garbage bytes passed the docx gate")
	}
}
