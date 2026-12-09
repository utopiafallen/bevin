// File content ingestion (the design log's KNOWLEDGE CLASSES section):
// workspace docs live in the user's Qdrant collection as embedded chunks
// (the file CONTENT leg — search and the relevance nudge see doc content,
// not just names/paths).
//
// Two ingest points:
//
//   - THE AGENT WRITE PATH: an edit_file that lands in a workspace
//     upserts the P12 row and ingests the content immediately (the model
//     is mid-turn — the next turn's nudge/search should already see it).
//   - THE DRIFT SWEEP: a periodic best-effort pass over every workspace
//     (disk is the source of truth — files the agent wrote with exec
//     have no P12 row at all, and files the user changed on the host
//     drifted): new doc files gain rows (source='agent' — the container
//     has no user-facing execution surface, so an on-disk file not
//     created through the upload API is agent-made; the upload API
//     records source='user' itself) and get ingested, drifted files are
//     re-ingested (stale chunk points cleared first), gone files lose
//     their rows + points, un-ingested rows get ingested.
//
// Everything is best-effort by design (the vector index's contract): an
// embed or upsert failure is logged and the sweep continues (a chat turn
// never breaks on an index outage).
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/utopiafallen/bevin/internal/store"
)

const (
	// ingestSweepInterval: the drift sweep's cadence (best-effort —
	// upload-path rows wait at most this long for their points). Named
	// tunable.
	ingestSweepInterval = 5 * time.Minute
	// ingestSweepMaxFiles: the per-pass ingest budget (new + drifted
	// files per sweep, all users): the embed calls are the expensive
	// half, and a first sweep over a big corpus must not hold the loop.
	// The rest rolls forward next pass. Named tunable.
	ingestSweepMaxFiles = 50
	// ingestWalkLimit: runaway-symlink/clone guard on the workspace walk
	// (the server's listing has its own, larger one).
	ingestWalkLimit = 50_000
)

// The ingest size caps, by the file's type (the design log's MULTIMODAL
// INGEST): a file PAST its cap is metadata-only — it keeps its listing
// row (or gains none) but its content never enters the index. A DOCUMENT
// (text / pdf / docx) stays at 20 MB — a point count past that dwarfs
// the index's purpose. MULTIMEDIA (image / audio / video) rides the much
// larger 2 GB media cap (2026-12-04, the user: "20 MB is too small for
// multimedia files — raise it to 2 GB; documents can remain at 20 MB"):
// the payload is one continuous stream the pipeline windows, and the cap
// bounds the sidecar work, not the content. A var (not a const) so the
// tests can shrink them.
var (
	docIngestMaxBytes   = int64(20 << 20)
	mediaIngestMaxBytes = int64(2 << 30)
)

// ingestSizeCap is one file's ingest size cap by its type (multimedia
// rides the media cap; everything else — documents and the un-ingestable
// floor — stays at the doc cap).
func ingestSizeCap(k FileType) int64 {
	if k.IsMedia() {
		return mediaIngestMaxBytes
	}
	return docIngestMaxBytes
}

// startIngestSweep launches the periodic drift sweep (the Agent's
// background loops — the same shape as the cron tick's goroutine).
func (a *Agent) startIngestSweep(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(ingestSweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.sweepFileIngestion(context.WithoutCancel(ctx))
			}
		}
	}()
}

// sweepFileIngestion runs one drift pass over every user's workspaces
// (the tick's pattern: read the users dir, open each store).
func (a *Agent) sweepFileIngestion(ctx context.Context) {
	entries, err := os.ReadDir(filepath.Join(a.dataDir, "users"))
	if err != nil {
		return // no users dir yet (a fresh install)
	}
	ingested := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		handle := e.Name()
		us, err := a.userStore(handle)
		if err != nil {
			continue
		}
		wss, err := us.ListWorkspaces()
		if err != nil {
			continue
		}
		for _, ws := range wss {
			if _, err := a.reconcileWorkspaceFiles(ctx, us, handle, ws, &ingested); err != nil {
				log.Printf("file ingest sweep %s/%s: %v", handle, ws.ID, err)
			}
		}
	}
}

// errIngestWalkAborted ends the walk at the entry cap (a guard, not a
// failure — the pass resumes next tick).
var errIngestWalkAborted = fmt.Errorf("walk aborted (entry cap)")

// reconcileWorkspaceFiles walks one workspace's folder against its P12
// rows and ingests the delta (budgeted: *ingested is the pass-wide
// counter). Hidden entries (dot-prefixed) are skipped whole: .SKILLS is
// the skills system's own surface (its JSON files are skills, not docs),
// .dni is the user's search opt-out.
func (a *Agent) reconcileWorkspaceFiles(ctx context.Context, us *store.UserStore, handle string, ws store.Workspace, ingested *int) (int, error) {
	if ws.FolderPath == "" || a.vec == nil {
		return 0, nil
	}
	rows, err := us.ListWorkspaceFiles(ws.ID)
	if err != nil {
		return 0, err
	}
	byPath := make(map[string]store.WorkspaceFile, len(rows))
	for _, r := range rows {
		byPath[r.RelativePath] = r
	}
	onDisk := map[string]bool{}
	walked := 0
	localIngested := 0
	err = filepath.WalkDir(ws.FolderPath, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil // a vanished entry is a reconcile outcome, not an error
		}
		walked++
		if walked > ingestWalkLimit {
			return errIngestWalkAborted
		}
		name := d.Name()
		if d.IsDir() {
			if p != ws.FolderPath && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") {
			return nil
		}
		rel, rerr := filepath.Rel(ws.FolderPath, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		onDisk[rel] = true
		st, serr := d.Info()
		if serr != nil {
			return nil
		}
		size := st.Size()
		mt := st.ModTime().UTC().Format(time.RFC3339Nano)
		row, hasRow := byPath[rel]
		if size > ingestSizeCap(ClassifyFileType(name)) {
			// The ingest size cap: metadata only. If a row exists it
			// keeps its size/hash current (the listing is truthful), and
			// any points it had go (the content outgrew the index).
			if hasRow {
				sum := hashFileAt(p)
				if sum != "" {
					_ = us.TouchWorkspaceFileHash(ws.ID, rel, size, sum, mt)
				}
				if row.Ingested {
					if err := a.vec.DeleteFile(ctx, handle, ws.ID, rel); err != nil {
						logVectorIndexError("file delete points", err)
					}
					_ = us.SetWorkspaceFileIngested(row.ID, false)
				}
			}
			return nil
		}
		if !hasRow {
			// New on disk (the agent's exec writes land here — no row
			// exists until now). The row is created by the caller after
			// the type check (below); adoption is the sweep's
			// new-file path, provenance 'agent' (see the file header).
			// The type gate (the design log's MULTIMODAL INGEST): the
			// extension decides — allowlisted extensions become doc
			// rows; everything else is an asset (no row, no points —
			// the listing walks disk, so the file is still visible).
			if !ClassifyFileType(name).IsDoc() {
				return nil
			}
			adopted, aerr := adoptWorkspaceFileRow(us, ws, p, rel, size, mt)
			if aerr != nil || adopted == nil {
				return nil
			}
			row = *adopted
		} else if !fileDocShaped(row) {
			return nil // an asset row: nothing to embed
		}
		// Ingest by type (the design log's MULTIMODAL INGEST): every kind
		// shares the hash -> drift -> ingest -> flag decision below; the
		// per-type unit path differs — text rides the 8K chunker, image /
		// audio their pipelines.
		//
		// The content split is the size cap's companion: the sidecar
		// pipelines (audio / video / pdf) read the file THEMSELVES, so a
		// multi-GB media file is never loaded into memory — its hash is
		// streamed and the pipeline takes the path. Only the in-memory
		// pipelines (text / image / docx) load the bytes, and those are the
		// kinds bounded by the 20 MB doc cap anyway.
		kind := ClassifyFileType(name)
		var data []byte
		var sumHex string
		switch kind {
		case FileText, FileImage, FileDOCX:
			b, ok := readIngestContent(p)
			if !ok {
				return nil
			}
			data = b
			sum := sha256.Sum256(data)
			sumHex = hex.EncodeToString(sum[:])
		default:
			sumHex = hashFileAt(p)
			if sumHex == "" {
				return nil // unreadable (vanished mid-walk): skip, not error
			}
		}
		drifted := row.Hash == nil || *row.Hash != sumHex
		if !row.Ingested || drifted {
			if *ingested >= ingestSweepMaxFiles {
				return nil // budget spent — the rest rolls forward
			}
			// The per-type outcome, decided before any mutation:
			//   textOK / units != nil -> index below;
			//   gate -> the content is not that kind: leave everything
			//     (the next pass re-examines — a rewrite can flip it);
			//   ierr -> transient (a missing sidecar, an embedder blip):
			//     log + retry next pass.
			var units []IndexedUnit
			var textOK, gate bool
			var ierr error
			switch kind {
			case FileText:
				if validDocContent(data) {
					textOK = true
				} else {
					gate = true // binary masquerading as text: metadata only
				}
			case FileImage:
				if u, okimg := ingestImageUnits(data); okimg {
					units = u
				} else {
					gate = true // not a real JPEG/PNG: metadata only
				}
			case FileAudio:
				var agate bool
				units, agate, ierr = ingestAudioUnits(ctx, a.cfg.Sidecars.FFmpeg, p)
				if agate {
					gate = true // undecodable audio: metadata only
				}
			case FileVideo:
				var vgate bool
				units, vgate, ierr = ingestVideoUnits(ctx, a.cfg.Sidecars.FFmpeg, p)
				if vgate {
					gate = true // undecodable video: metadata only
				}
			case FilePDF:
				var pgate bool
				units, pgate, ierr = ingestPDFUnits(ctx, a.cfg.Sidecars.Poppler, p)
				if pgate {
					gate = true // not a parseable PDF / nothing extractable
				}
			case FileDOCX:
				if u, okd := ingestDOCXUnits(data); okd {
					units = u
				} else {
					gate = true // not a real docx / empty: metadata only
				}
			}
			if ierr != nil {
				logVectorIndexError("file index", ierr)
				return nil
			}
			if gate {
				return nil
			}
			if drifted {
				if err := us.TouchWorkspaceFileHash(ws.ID, rel, size, sumHex, mt); err != nil {
					return nil
				}
				if err := a.vec.DeleteFile(ctx, handle, ws.ID, rel); err != nil {
					logVectorIndexError("file delete points", err)
				}
			}
			if textOK {
				ierr = a.vec.IndexFile(ctx, handle, row, string(data), ws.Title)
			} else {
				ierr = a.vec.IndexUnits(ctx, handle, row, units, ws.Title)
			}
			if ierr != nil {
				logVectorIndexError("file index", ierr)
				return nil
			}
			if err := us.SetWorkspaceFileIngested(row.ID, true); err != nil {
				log.Printf("file ingest flag %s/%s: %v", handle, rel, err)
			}
			*ingested++
			localIngested++
		}
		return nil
	})
	if err != nil && err != errIngestWalkAborted {
		return localIngested, err
	}
	// Rows whose file is gone (and not hidden — a move into .dni keeps
	// its row until the retraction flow deletes it): delete row + points.
	for rel, r := range byPath {
		if onDisk[rel] || strings.Contains(rel, "/.") {
			continue
		}
		_ = us.DeleteWorkspaceFile(r.ID)
		if err := a.vec.DeleteFile(ctx, handle, ws.ID, rel); err != nil {
			logVectorIndexError("file delete points", err)
		}
	}
	return localIngested, nil
}

// adoptWorkspaceFileRow creates the P12 row for a newly discovered
// on-disk doc file (the sweep's new-file path). Provenance 'agent' —
// the container has no user-facing execution surface, so an on-disk
// file not created through the upload API is agent-made (the upload
// API records source='user' itself). Returns the row (un-ingested —
// the caller's shared ingest path does the embedding, budgeted).
func adoptWorkspaceFileRow(us *store.UserStore, ws store.Workspace, p, rel string, size int64, mt string) (*store.WorkspaceFile, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// The row's hash STREAMS (the 2 GB media cap admits movies — the
	// adoption must not load one); the 512-byte head is the content
	// sniff for the row's mime.
	h := sha256.New()
	head := make([]byte, 512)
	n, _ := f.Read(head)
	_, _ = h.Write(head[:n])
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return us.AddWorkspaceFile(ws.ID, filepath.Base(p), rel, http.DetectContentType(head[:n]), size, hex.EncodeToString(h.Sum(nil)), "agent", "doc", mt)
}

// ingestWorkspaceFileAfterWrite is the AGENT write path's ingest point
// (refreshWorkspaceFileMeta's tail — the row was just upserted with the
// new content's hash). Best-effort: the file is on disk and the
// metadata is recorded; an embed failure is logged, the drift sweep
// retries.
func (a *Agent) ingestWorkspaceFileAfterWrite(handle, wsID, relPath string, content []byte) {
	if a.vec == nil {
		return
	}
	// The write path is the TEXT pipeline (edit_file writes text);
	// media kinds ride the sweep's per-type pipelines.
	if ClassifyFileType(relPath) != FileText {
		return
	}
	if !validDocContent(content) {
		return // binary text content: metadata only
	}
	us, err := a.userStore(handle)
	if err != nil {
		return
	}
	ws, err := us.GetWorkspace(wsID)
	if err != nil {
		return
	}
	rows, err := us.ListWorkspaceFiles(wsID)
	if err != nil {
		return
	}
	var row *store.WorkspaceFile
	for i, r := range rows {
		if r.RelativePath == relPath {
			row = &rows[i]
			break
		}
	}
	if row == nil {
		return
	}
	ctx := context.WithoutCancel(context.Background())
	// The write just changed the content: clear the stale points first
	// (a shrunken file would otherwise keep its old tail chunks).
	if err := a.vec.DeleteFile(ctx, handle, wsID, relPath); err != nil {
		logVectorIndexError("file delete points", err)
	}
	if err := a.vec.IndexFile(ctx, handle, *row, string(content), ws.Title); err != nil {
		logVectorIndexError("file index", err)
		return
	}
	if err := us.SetWorkspaceFileIngested(row.ID, true); err != nil {
		log.Printf("file ingest flag %s: %v", relPath, err)
	}
}

// fileDocShaped reports whether a P12 row's content is an embeddable doc
// (kind 'doc' — assets are binary by definition).
func fileDocShaped(f store.WorkspaceFile) bool {
	return f.Kind == "doc"
}

// validDocContent is the TEXT pipeline's content check (the stage
// filter for text-kind files — the global doc/asset gate is now the
// type registry's extension check): valid UTF-8 with no NUL in the
// head (a binary masquerading as .txt/.md/.doc is never chunked; it
// simply stays un-ingested).
func validDocContent(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	head := b
	if len(head) > 8192 {
		head = head[:8192]
	}
	for _, c := range head {
		if c == 0 {
			return false
		}
	}
	return utf8.Valid(b)
}

// readFileMaybe is the walk's existence-tolerant read (a file that
// vanishes mid-walk reads as "absent" — skip, not error).
func readFileMaybe(p string) []byte {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	return b
}

// readIngestContent reads a file for ingestion (raw bytes — the text
// pipeline content-gates (validDocContent) after the read; the media
// pipelines take the bytes directly). A read failure (the file
// vanished mid-walk) means "skip", not "error".
func readIngestContent(p string) ([]byte, bool) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	return b, true
}

// hashFileAt streams a file's sha256 hex ("" = unreadable — a vanished
// file, a skip not an error). The streaming read is the point: both
// callers meet files PAST the ingest cap (the metadata-only path) or
// multi-GB media (the sidecar kinds' drift hash), and a 2 GB movie must
// never load into memory.
func hashFileAt(p string) string {
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}
