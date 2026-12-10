package agent

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// ingestPDFUnits is the PDF pipeline (the poppler sidecar —
// researched, not handrolled):
//
//	text: pdftotext -layout — the pages are form-feed separated; each
//	page is one or more text units (the 8K chunker), the page number
//	on the payload.
//	figures: pdfimages -list (which page each image is on) +
//	pdfimages -png -all (the extraction) — one unit per image ≥32 px
//	in either dimension (dither tiles and mask junk skipped).
//
// popplerPath: the sidecar's pdftotext ("" = system poppler-utils).
// Tri-state, as the other pipelines: units; gate (not a parseable
// PDF, or nothing extractable — a scanned page without OCR);
// err (transient — poppler missing).
func ingestPDFUnits(ctx context.Context, popplerPath, p string) ([]IndexedUnit, bool, error) {
	pdftotext, pdfimages, ok := popplerBinaries(popplerPath)
	if !ok {
		return nil, false, fmt.Errorf("pdf: poppler not configured (the poppler sidecar provides it)")
	}
	out, err := exec.CommandContext(ctx, pdftotext, "-layout", p, "-").Output()
	if err != nil {
		log.Printf("pdf ingest %s: pdftotext failed: %v", p, firstLine(err.Error()))
		return nil, true, nil
	}
	var units []IndexedUnit
	// Pages (form-feed separated; a blank segment — including the
	// trailing one after the last separator — is not a page).
	pageNo := 0
	for _, page := range bytes.Split(out, []byte{'\f'}) {
		pageNo++
		if strings.TrimSpace(string(page)) == "" {
			continue
		}
		for _, c := range chunkFileDoc(string(page)) {
			units = append(units, IndexedUnit{
				Text: c,
				Kind: UnitTextChunk,
				Page: pageNo,
			})
		}
	}
	// The figures (their own points, page-mapped).
	units = append(units, pdfImages(ctx, pdfimages, p)...)
	if len(units) == 0 {
		return nil, true, nil // nothing extractable (scanned / image-less)
	}
	return units, false, nil
}

// pdfImageRow is one pdfimages -list row (the extraction order is the
// list order, so the kth kept file pairs with the kth row).
type pdfImageRow struct {
	page int
	keep bool
	w, h int
}

// pdfImages runs pdfimages (-list for the page map + sizes, -png -all
// for the extraction) and returns one unit per kept image.
func pdfImages(ctx context.Context, pdfimages, p string) []IndexedUnit {
	listOut, err := exec.CommandContext(ctx, pdfimages, "-list", p).Output()
	if err != nil {
		return nil
	}
	var rows []pdfImageRow
	for i, line := range strings.Split(strings.TrimSpace(string(listOut)), "\n") {
		if i == 0 || line == "" {
			continue // the header row
		}
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		// poppler's -list page column is 0-based (the text pages are
		// 1-based — normalize).
		row := pdfImageRow{page: atoiDef(f[0], 0) + 1}
		row.w = atoiDef(f[3], 0)
		row.h = atoiDef(f[4], 0)
		row.keep = row.w >= 32 && row.h >= 32
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil
	}
	dir, merr := os.MkdirTemp("", "bevin-pdfimg-*")
	if merr != nil {
		return nil
	}
	defer os.RemoveAll(dir)
	prefix := filepath.Join(dir, "img")
	if _, err := exec.CommandContext(ctx, pdfimages, "-png", "-all", p, prefix).Output(); err != nil {
		return nil
	}
	entries, _ := os.ReadDir(dir)
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".png") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(files) // img-000.png img-001.png … lexicographic = numeric
	var units []IndexedUnit
	for k, f := range files {
		if k >= len(rows) || !rows[k].keep {
			continue
		}
		b, rerr := os.ReadFile(f)
		if rerr != nil || !isPNG(b) {
			continue
		}
		units = append(units, IndexedUnit{
			Media:     [][]byte{b},
			Kind:      UnitImage,
			MediaMIME: "image/png",
			Page:      rows[k].page,
		})
	}
	return units
}

// atoiDef is the lenient row parser (a malformed field falls back to
// the default rather than aborting the row's siblings).
func atoiDef(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
}

// popplerBinaries resolves pdftotext + pdfimages from the sidecar's
// pdftotext path (they ship in one directory); "" = the system
// poppler-utils (a dev box with the package-manager install). ok=false
// → the caller's transient error (the sidecar's install may still
// land).
func popplerBinaries(popplerPath string) (string, string, bool) {
	if popplerPath == "" {
		p, err := exec.LookPath("pdftotext")
		if err != nil {
			return "", "", false
		}
		popplerPath = p
	}
	dir := filepath.Dir(popplerPath)
	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	pt := filepath.Join(dir, "pdftotext"+exe)
	pim := filepath.Join(dir, "pdfimages"+exe)
	if st, err := os.Stat(pt); err != nil || st.IsDir() {
		return "", "", false
	}
	if st, err := os.Stat(pim); err != nil || st.IsDir() {
		return "", "", false
	}
	return pt, pim, true
}
