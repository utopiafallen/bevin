// The ingest size cap's doc/media split (2026-12-04: documents stay at
// 20 MB, multimedia rides 2 GB — the caps are shrunken vars here, the
// boundary is what is pinned, not the production magnitudes).
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/utopiafallen/bevin/internal/store"
)

// TestIngestSizeCapByType pins the selector: multimedia rides the media
// cap; documents (and the unknown floor) stay at the doc cap.
func TestIngestSizeCapByType(t *testing.T) {
	oldDoc, oldMedia := docIngestMaxBytes, mediaIngestMaxBytes
	defer func() { docIngestMaxBytes, mediaIngestMaxBytes = oldDoc, oldMedia }()
	docIngestMaxBytes, mediaIngestMaxBytes = 100, 10_000

	for _, k := range []FileType{FileText, FilePDF, FileDOCX} {
		if got := ingestSizeCap(k); got != 100 {
			t.Errorf("ingestSizeCap(%s) = %d, want the doc cap (100)", k, got)
		}
	}
	for _, k := range []FileType{FileImage, FileAudio, FileVideo} {
		if got := ingestSizeCap(k); got != 10_000 {
			t.Errorf("ingestSizeCap(%s) = %d, want the media cap (10000)", k, got)
		}
	}
	if got := ingestSizeCap(FileUnknown); got != 100 {
		t.Errorf("ingestSizeCap(FileUnknown) = %d, want the doc cap", got)
	}
}

// testSweepAgent is the sweep's test harness: an agent wired to a vector
// index backed by the fake qdrant (the handle is "alice" — the fake's
// collection is pinned to user_alice), plus the shrunken caps.
func testSweepAgent(t *testing.T) (*Agent, *store.UserStore, *qdrantFake) {
	t.Helper()
	a, _, _ := newTestAgent(t)
	vec := make([]float32, 768)
	for i := range vec {
		vec[i] = 0.5
	}
	qd := &qdrantFake{t: t}
	srv := httptest.NewServer(qd.handler())
	t.Cleanup(srv.Close)
	// Under the lock: New() already spawned the boot sweep goroutine,
	// whose vectorIndex() reads a.vec (the other test sites' idiom —
	// an unlocked write here raced it under -race).
	a.mu.Lock()
	a.vec = newVectorIndex(&embedFake{vec: vec}, "emb-model", newQdrantForTest(srv.URL))
	a.mu.Unlock()
	_, us := newTestConversation(t, a, "alice")
	oldDoc, oldMedia := docIngestMaxBytes, mediaIngestMaxBytes
	t.Cleanup(func() { docIngestMaxBytes, mediaIngestMaxBytes = oldDoc, oldMedia })
	docIngestMaxBytes, mediaIngestMaxBytes = 100, 10_000
	return a, us, qd
}

// TestIngestCapDocVsMedia is the sweep-level boundary: an over-cap DOC
// gains no row (metadata only), an over-cap MEDIA file is the same,
// while a MEDIA file under the (raised) media cap is adopted like any
// doc (its pipeline then gates — no decodable video here — so the row
// exists but stays un-ingested: the cap let it through).
func TestIngestCapDocVsMedia(t *testing.T) {
	a, us, _ := testSweepAgent(t)
	defer a.Close()
	ws, err := us.CreateWorkspace("W", "", "")
	if err != nil {
		t.Fatal(err)
	}
	wsDir := filepath.Join(a.workspaceFolderRoot("alice"), ws.ID)
	ws.FolderPath = wsDir

	writeAt := func(rel string, n int) {
		t.Helper()
		p := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		b := make([]byte, n)
		for i := range b {
			b[i] = byte('a' + i%26)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// small doc: under the doc cap -> adopted + ingested (text pipeline)
	writeAt("small.md", 50)
	// over-cap doc: 150 > 100 -> metadata only, NO row
	writeAt("big.md", 150)
	// media under the (raised) media cap: 150 < 10000 -> adopted
	writeAt("movie.mp4", 150)
	// media over the media cap: 20000 > 10000 -> NO row
	writeAt("huge.mkv", 20000)

	ingested := 0
	if _, err := a.reconcileWorkspaceFiles(context.Background(), us, "alice", *ws, &ingested); err != nil {
		t.Fatal(err)
	}
	rows, err := us.ListWorkspaceFiles(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]store.WorkspaceFile{}
	for _, r := range rows {
		byPath[r.RelativePath] = r
	}
	if r, ok := byPath["small.md"]; !ok || !r.Ingested {
		t.Error("small.md: want an ingested doc row (under the doc cap)")
	}
	if _, ok := byPath["big.md"]; ok {
		t.Error("big.md: over the doc cap -> no row (metadata only)")
	}
	if r, ok := byPath["movie.mp4"]; !ok {
		t.Error("movie.mp4: under the media cap -> a row must exist")
	} else if r.Ingested {
		t.Error("movie.mp4: undecodable in the test -> un-ingested, but the row stays")
	}
	if _, ok := byPath["huge.mkv"]; ok {
		t.Error("huge.mkv: over the media cap -> no row (metadata only)")
	}
}

// TestIngestCapClearsExistingRow is the cap branch that has a row: a
// doc that outgrows the cap keeps its (refreshed) row, loses its points
// (the delete), and is un-flagged — the content no longer fits the
// index, the listing stays truthful.
func TestIngestCapClearsExistingRow(t *testing.T) {
	a, us, qd := testSweepAgent(t)
	defer a.Close()
	ws, err := us.CreateWorkspace("W", "", "")
	if err != nil {
		t.Fatal(err)
	}
	wsDir := filepath.Join(a.workspaceFolderRoot("alice"), ws.ID)
	ws.FolderPath = wsDir
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(wsDir, "old.md")
	small := make([]byte, 50)
	for i := range small {
		small[i] = 'a'
	}
	if err := os.WriteFile(p, small, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(small)
	hash := hex.EncodeToString(sum[:])
	row, err := us.AddWorkspaceFile(ws.ID, "old.md", "old.md", "text/markdown", int64(len(small)), hash, "user", "doc", "2026-12-04T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetWorkspaceFileIngested(row.ID, true); err != nil {
		t.Fatal(err)
	}

	// Pass 1: the content fits (hash matches) -> nothing happens.
	if _, err := a.reconcileWorkspaceFiles(context.Background(), us, "alice", *ws, new(int)); err != nil {
		t.Fatal(err)
	}
	if len(qd.deletes) != 0 {
		t.Fatalf("pass 1 deletes = %v, want none (no drift)", qd.deletes)
	}

	// Rewrite the doc PAST the doc cap -> the cap branch with a row.
	big := make([]byte, 150)
	for i := range big {
		big[i] = 'b'
	}
	if err := os.WriteFile(p, big, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.reconcileWorkspaceFiles(context.Background(), us, "alice", *ws, new(int)); err != nil {
		t.Fatal(err)
	}
	if len(qd.deletes) != 1 {
		t.Fatalf("pass 2 deletes = %v, want the one point-clear", qd.deletes)
	}
	after, err := us.ListWorkspaceFiles(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 || after[0].RelativePath != "old.md" {
		t.Fatalf("rows after = %+v, want the one (refreshed) row", after)
	}
	if after[0].Size != 150 {
		t.Errorf("row size = %d, want the refreshed 150", after[0].Size)
	}
	if after[0].Ingested {
		t.Error("row ingested = true, want false (the content outgrew the index)")
	}
}
