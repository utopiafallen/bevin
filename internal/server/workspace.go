package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/agent"
	"github.com/utopiafallen/bevin/internal/agentmail"
	"github.com/utopiafallen/bevin/internal/auth"
	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/store"
)

// Workspaces are the user's working folders on the server. Each is a
// real directory in the user's data dir —
//
//	<data>/users/<handle>/workspaces/<id>/
//
// created with a.SKILLS/ subfolder (per-workspace agent skills) and a
//.dni/ (Do Not Index — the opt-out from search/ingestion). Because the
// user's environment maps their data dir into it (/data on linux,
// C:\data on windows), the workspace shows up inside the user's
// environment at <data dir>/workspaces/<id>: it is the user's persistent
// working state. There is deliberately NO user-facing execution
// surface: the AGENT manages the user's environment —
// ensuring it and running commands in workspaces via the sandbox
// backend's ExecIn — and the user focuses on workspace state.
//
// File management is host-side (bevin writes the user's own data dir
// directly — no container needed); execution goes through the
// environment (the agent's path), so a server without the container
// runtime can still manage workspace files. Files are tracked in the
// workspace_files table (metadata: name, path, size, hash, source,
// kind) when they arrive through the API — files that appear on disk
// some other way (e.g. the agent ran a git clone in the user's
// environment) are visible in the listing (it walks the disk) but gain
// no metadata row.

// wsMaxUploadBytes caps a single upload (the per-workspace global cap is
// the server config's MaxWorkspaceSize; this keeps one request bounded).
// 2 GB = the ingest media cap (the agent's ingestSizeCap): the largest
// file indexing would do anything with — bigger ones reach the workspace
// via exec or on disk, not the upload API. A var (not a const) so the
// tests can shrink it.
var wsMaxUploadBytes int64 = 2 << 30

// wsUploadPartMax: one part of a session upload (below). 512 KB keeps a
// single request under the most restrictive common reverse-proxy body
// limit — nginx's default client_max_body_size is 1 m — so a 2 GB upload
// is thousands of short, retryable requests instead of one giant body a
// proxy can reject (or time out) "mysteriously". Bump it — client AND
// server — if the fronting proxy is known to allow more.
var wsUploadPartMax int64 = 1 << 19

// wsWalkLimit caps how many entries a workspace walk returns (a personal
// server will never get close; this is a runaway-symlink/clone guard).
const wsWalkLimit = 100000

// wsEntry is one file or directory in a workspace listing (relative,
// slash-separated paths).
type wsEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Size int64  `json:"size,omitempty"`
	Mod  string `json:"modified_at,omitempty"`
	Dir  bool   `json:"dir,omitempty"`
}

// workspaceUser resolves the session user for a workspace route.
func (a *App) workspaceUser(r *http.Request) *store.User {
	return auth.UserFromContext(r.Context())
}

// workspaceFolder returns the workspace's on-disk folder (creating the
// workspaces root on the way).
func (a *App) workspaceFolder(u *store.User, w *store.Workspace) string {
	if w.FolderPath != "" {
		return w.FolderPath
	}
	return filepath.Join(a.dataDir, "users", u.Handle, "workspaces", w.ID)
}

// workspaceStore opens the user's store (the agent's cached connection).
func (a *App) workspaceStore(w http.ResponseWriter, r *http.Request) (*store.User, *store.UserStore, bool) {
	u := a.workspaceUser(r)
	us, err := a.ag.UserStoreFor(u.Handle)
	if err != nil {
		log.Printf("workspace store: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return nil, nil, false
	}
	return u, us, true
}

// workspaceFor resolves the {id} path segment to the user's workspace.
func (a *App) workspaceFor(w http.ResponseWriter, r *http.Request, us *store.UserStore) (*store.Workspace, bool) {
	ws, err := us.GetWorkspace(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "workspace not found"})
		return nil, false
	}
	if err != nil {
		log.Printf("workspace get: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return nil, false
	}
	return ws, true
}

// walkWorkspace lists a workspace folder (files + directories, relative
// slash-separated paths, sorted by path) and totals the file bytes.
// Unreadable entries are skipped rather than failing the whole listing.
func walkWorkspace(folder string) ([]wsEntry, int64, error) {
	var entries []wsEntry
	var total int64
	var truncated bool
	err := filepath.Walk(folder, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // unreadable entry: skip
		}
		if p == folder {
			return nil
		}
		rel, rerr := filepath.Rel(folder, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		e := wsEntry{Name: info.Name(), Path: rel}
		if info.IsDir() {
			e.Dir = true
		} else {
			e.Size = info.Size()
			e.Mod = info.ModTime().UTC().Format(time.RFC3339)
			total += info.Size()
		}
		entries = append(entries, e)
		if len(entries) >= wsWalkLimit {
			truncated = true
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	if truncated {
		entries = entries[:wsWalkLimit]
	}
	return entries, total, nil
}

// refreshWorkspaceSize recomputes the workspace's size from disk and
// stores it (best-effort — a size bookkeeping failure never fails the
// operation that triggered it).
func refreshWorkspaceSize(us *store.UserStore, ws *store.Workspace) {
	_, total, err := walkWorkspace(ws.FolderPath)
	if err == nil {
		_ = us.SetWorkspaceSize(ws.ID, total)
	}
}

// windowsPathOK rejects a path segment that, on Windows, would target an
// alternate data stream: a colon in a name is the NTFS ADS separator
// ("file.txt:evil" — content invisible to listings, retrievable by name).
// Colons are legal filename characters on other OSes, so it is a no-op
// there. (The agent's file tools carry the same check; the server package
// is not importable from there, so each keeps its own copy.)
func windowsPathOK(p string) error {
	if runtime.GOOS == "windows" && strings.ContainsRune(p, ':') {
		return errors.New("the name must not contain ':' (on Windows a colon is the NTFS data-stream separator)")
	}
	return nil
}

// safeRelPath validates a client-supplied workspace-relative path:
// forward-slash, not absolute, no ".." escapes ("" = the workspace root).
func safeRelPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil
	}
	if strings.ContainsRune(p, '\x00') {
		return "", errors.New("invalid path")
	}
	if err := windowsPathOK(p); err != nil {
		return "", err
	}
	p = strings.ReplaceAll(p, "\\", "/")
	if strings.HasPrefix(p, "/") {
		return "", errors.New("path must be relative to the workspace")
	}
	clean := path.Clean(p)
	if clean == "." {
		return "", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errors.New("path escapes the workspace")
	}
	return clean, nil
}

// joinSafe joins a workspace-relative path under base and verifies the
// result is still inside base (defense in depth on top of safeRelPath).
func joinSafe(base, rel string) (string, error) {
	abs := filepath.Join(base, filepath.FromSlash(rel))
	back, err := filepath.Rel(base, abs)
	if err != nil || back == ".." || strings.HasPrefix(back, ".."+string(filepath.Separator)) {
		return "", errors.New("path escapes the workspace")
	}
	return abs, nil
}

// resolveInside re-checks, with the disk consulted, that abs stays inside
// base, resolving symlinks (the lexical checks above cannot see a link
// inside the workspace pointing anywhere — os.Open/os.Create would follow
// it). The file target must not BE a symlink, and the deepest existing
// ancestor must resolve to at or under the resolved root (security;
// the agent's file tools keep the mirror copy,
// fileResolveInside).
func resolveInside(base, abs string) error {
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return fmt.Errorf("could not resolve the workspace root: %v", err)
	}
	if st, err := os.Lstat(abs); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return errors.New("path is a symlink — it is not followed outside the workspace")
	}
	anc := abs
	for {
		if _, err := os.Lstat(anc); err == nil {
			break
		}
		parent := filepath.Dir(anc)
		if parent == anc {
			break
		}
		anc = parent
	}
	realAnc, err := filepath.EvalSymlinks(anc)
	if err != nil {
		return fmt.Errorf("could not resolve %q: %v", abs, err)
	}
	if realAnc != realBase && !strings.HasPrefix(realAnc, realBase+string(filepath.Separator)) {
		return errors.New("path escapes the workspace (a symlink points outside)")
	}
	return nil
}

// GET /api/workspaces — the user's workspaces, each with its live size
// (walked from disk) and file count. ?meta=1 skips the walk: titles +
// the stored size only. The chat's loadWorkspaces only ever reads
// titles (the chip / picker / history labels), and a full walk of
// every workspace on every conversation open cost 500ms+ — the
// workspace browser and disk pages keep the live walk.
func (a *App) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	_, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	wss, err := us.ListWorkspaces()
	if err != nil {
		log.Printf("workspace list: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	type listed struct {
		store.Workspace
		Files *int `json:"files,omitempty"`
	}
	out := make([]listed, 0, len(wss))
	for _, ws := range wss {
		l := listed{Workspace: ws}
		if r.URL.Query().Get("meta") == "1" {
			out = append(out, l) // stored size rides on the row; no walk
			continue
		}
		if entries, total, err := walkWorkspace(ws.FolderPath); err == nil {
			l.Size = total
			n := 0
			for _, e := range entries {
				if !e.Dir {
					n++
				}
			}
			l.Files = &n
		}
		out = append(out, l)
	}
	writeJSON(w, http.StatusOK, map[string]any{"workspaces": out})
}

// POST /api/workspaces — create a workspace: the folder (with.SKILLS/
// and.dni/) first, then the metadata row (a row with a missing folder
// would 404 on every file op, so the folder is the source of truth).
// Body: {"title": "...", "description": "..."}.
func (a *App) createWorkspace(w http.ResponseWriter, r *http.Request) {
	u, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	var req struct {
		Title       string `json:"title"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	req.Description = strings.TrimSpace(req.Description)
	if req.Title == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "title is required"})
		return
	}
	if len(req.Title) > 120 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "title too long (max 120)"})
		return
	}
	if len(req.Description) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "description too long (max 500)"})
		return
	}
	id := store.NewID()
	folder := filepath.Join(a.dataDir, "users", u.Handle, "workspaces", id)
	if err := os.MkdirAll(filepath.Join(folder, ".SKILLS"), 0o700); err != nil {
		log.Printf("workspace mkdir: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create the workspace folder"})
		return
	}
	if err := os.MkdirAll(filepath.Join(folder, ".dni"), 0o700); err != nil {
		os.RemoveAll(folder)
		log.Printf("workspace mkdir .dni: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create the workspace folder"})
		return
	}
	ws, err := us.CreateWorkspaceWithID(id, req.Title, req.Description, folder)
	if err != nil {
		os.RemoveAll(folder)
		log.Printf("workspace insert: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"workspace": ws})
}

// PATCH /api/workspaces/{id} — edit the user-adjustable workspace metadata.
// v1 that set is the description (the title is the creation-time identity,
// fixed on both surfaces). This is the user's half of the EDIT MIRROR: the
// agent's workspace_edit tool and this endpoint carry the same validation
// and write the same row. Body: {"description": "..."} (absent = unchanged).
// Not disk-gated: a metadata edit writes no bytes into the user's data dir.
func (a *App) patchWorkspace(w http.ResponseWriter, r *http.Request) {
	_, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	var req struct {
		Description *string `json:"description"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if req.Description == nil {
		writeJSON(w, http.StatusNoContent, nil)
		return
	}
	desc := strings.TrimSpace(*req.Description)
	if len(desc) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "description too long (max 500)"})
		return
	}
	if err := us.UpdateWorkspaceDescription(ws.ID, desc); err != nil {
		log.Printf("workspace update: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	ws.Description = desc
	writeJSON(w, http.StatusOK, map[string]any{"workspace": ws})
}

// DELETE /api/workspaces/{id} — delete the workspace: its folder (and
// everything in it) from disk, then its metadata row (the file rows
// cascade).
func (a *App) deleteWorkspace(w http.ResponseWriter, r *http.Request) {
	u, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	if err := os.RemoveAll(ws.FolderPath); err != nil {
		log.Printf("workspace delete: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete the workspace folder"})
		return
	}
	if err := us.DeleteWorkspace(ws.ID); err != nil {
		log.Printf("workspace delete row: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	_ = u
	// A delete frees space — re-check immediately so the frozen state (and
	// the disk page) reflect the new usage without waiting for the next scan.
	a.recheckDisk(u.Handle)
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// GET /api/workspaces/{id}/files — the workspace's contents, walked from
// disk (the disk is the source of truth: files the user created in their
// own container show up here without any bevin-side bookkeeping).
func (a *App) workspaceFiles(w http.ResponseWriter, r *http.Request) {
	_, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	entries, total, err := walkWorkspace(ws.FolderPath)
	if err != nil {
		log.Printf("workspace walk: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	_ = us.SetWorkspaceSize(ws.ID, total)
	writeJSON(w, http.StatusOK, map[string]any{"files": entries, "size": total})
}

// POST /api/workspaces/{id}/files — upload a file into the workspace.
// Multipart form: "file" (required) + "path" (optional: a
// workspace-relative directory, e.g. "docs/reports"). The file is hashed
// (sha256) and a metadata row is added (source=user). An existing file
// of the same name is replaced. 413 when the upload would push the
// workspace past the server's max workspace size.
func (a *App) uploadWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	_, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	if cl := r.ContentLength; cl > wsMaxUploadBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": fmt.Sprintf("upload too large (max %d bytes per file)", wsMaxUploadBytes)})
		return
	}
	dirRel, err := safeRelPath(r.FormValue("path"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Budget: current disk total + this file must fit under the cap.
	_, currentTotal, err := walkWorkspace(ws.FolderPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	maxSize := a.liveCfg().MaxWorkspaceSize
	if maxSize <= 0 {
		maxSize = config.DefaultMaxWorkspaceSize
	}
	if currentTotal >= maxSize {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "the workspace is at its size limit"})
		return
	}
	h, fh, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing file field (multipart form: file, path)"})
		return
	}
	defer h.Close()
	name := path.Base(filepath.Clean("/" + fh.Filename))
	if name == "." || name == ".." || name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the file has no name"})
		return
	}
	if err := windowsPathOK(name); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	target, err := joinSafe(ws.FolderPath, path.Join(dirRel, name))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := resolveInside(ws.FolderPath, target); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if st, err := os.Stat(target); err == nil && st.IsDir() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a directory already exists at that path"})
		return
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		log.Printf("workspace upload mkdir: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	tmp := target + ".upload"
	out, err := os.Create(tmp)
	if err != nil {
		log.Printf("workspace upload create: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	hasher := sha256.New()
	// The caps are enforced MID-STREAM (security): the declared
	// ContentLength check at the top is only the fast path — a chunked
	// request has none, so without this the copy could write unbounded
	// bytes to disk. The per-file cap stops the source reader; the budget
	// writer stops the moment the workspace would cross its limit
	// (nothing past the crossing reaches disk).
	src := io.LimitReader(h, wsMaxUploadBytes+1)
	capW := &uploadCapWriter{w: out, limit: maxSize - currentTotal}
	mw := io.MultiWriter(capW, hasher)
	head := make([]byte, 512)
	n, _ := src.Read(head)
	mimeDet := http.DetectContentType(head[:n])
	if n > 0 {
		if _, err := mw.Write(head[:n]); err != nil {
			out.Close()
			os.Remove(tmp)
			finishUploadError(w, err)
			return
		}
	}
	cw, cerr := io.Copy(mw, src)
	if cl := out.Close(); cerr == nil {
		cerr = cl
	}
	if cerr != nil {
		os.Remove(tmp)
		finishUploadError(w, cerr)
		return
	}
	written := int64(n) + cw
	if written > wsMaxUploadBytes {
		os.Remove(tmp)
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": fmt.Sprintf("upload too large (max %d bytes per file)", wsMaxUploadBytes)})
		return
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		log.Printf("workspace upload rename: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	rel, _ := filepath.Rel(ws.FolderPath, target)
	rel = filepath.ToSlash(rel)
	// The row's kind follows the shared type registry (the design
	// log's MULTIMODAL INGEST): allowlisted extensions are docs
	// (indexable — the embedder's surface is exactly the allowlist);
	// everything else is an asset (stored + listed, never indexed).
	// The old MIME heuristic is gone — it marked the embedder's real
	// audio/video/image inputs "asset" (skipped) while letting PDFs
	// through as "docs" the ingest could never embed.
	kind := agent.ClassifyFileType(name).RowKind()
	if _, err := us.AddWorkspaceFile(ws.ID, name, rel, mimeDet, written, hex.EncodeToString(hasher.Sum(nil)), "user", kind, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		log.Printf("workspace upload metadata: %v", err) // the file is on disk; metadata is best-effort
	}
	refreshWorkspaceSize(us, ws)
	writeJSON(w, http.StatusCreated, map[string]any{
		"file": map[string]any{"name": name, "path": rel, "size": written, "mime": mimeDet, "kind": kind},
		"size": currentTotal + written,
	})
}

// errUploadBudgetExceeded is the mid-stream budget crossing (an uploadCap
// writer stopped the copy): a 413, not a 500 — the request's fault.
var errUploadBudgetExceeded = errors.New("upload would exceed the workspace size limit")

// finishUploadError renders a failed upload copy: a budget crossing is a
// 413 (the request's fault), anything else a 500 (logged).
func finishUploadError(w http.ResponseWriter, err error) {
	if errors.Is(err, errUploadBudgetExceeded) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "upload would exceed the workspace size limit"})
		return
	}
	log.Printf("workspace upload: %v", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "upload failed"})
}

// uploadCapWriter stops a workspace upload the moment a write would cross
// the remaining budget (the incremental half of the upload cap — see the
// mid-stream comment in uploadWorkspaceFile).
type uploadCapWriter struct {
	w        io.Writer
	written  int64
	limit    int64
	exceeded bool
}

func (c *uploadCapWriter) Write(p []byte) (int, error) {
	if c.exceeded {
		return 0, errUploadBudgetExceeded
	}
	if c.limit <= 0 || c.written+int64(len(p)) > c.limit {
		c.exceeded = true
		return 0, errUploadBudgetExceeded
	}
	n, err := c.w.Write(p)
	c.written += int64(n)
	return n, err
}

// ---- Chunked (session) uploads ----
//
// A multi-GB upload as one request body is exactly the shape a reverse
// proxy fails "mysteriously": nginx's default client_max_body_size is
// 1 m, and a long single request also meets idle/proxy timeouts. The
// session upload splits a file into 512 KB parts — each its own short
// request, under any sensible body limit — and the client retries a
// dropped part (part writes are idempotent) instead of restarting the
// file.
//
// In-flight sessions live OUTSIDE the workspace folder —
// <data>/users/<handle>/uploads/<id>/ — so the listing walk and the
// ingest sweep never see a half-arrived file. Finalize assembles the
// parts (streaming, hashing) into the workspace, creates the P12 row,
// and deletes the session: the end state is identical to the single-shot
// upload. A session that never finalizes (a closed tab, a dead client)
// is reaped by the lazy purge (1 h TTL, run on each init); cancel is the
// polite path.

type uploadSession struct {
	UploadID    string `json:"upload_id"`
	WorkspaceID string `json:"workspace_id"`
	Name        string `json:"name"`
	Dir         string `json:"dir"`
	Size        int64  `json:"size"`
	// BaseTotal is the workspace's disk total at init — the parts'
	// budget headroom is maxSize - BaseTotal, re-checked per part.
	BaseTotal int64 `json:"base_total"`
	// Written = the sum of the part files' sizes (a retried part adds a
	// delta, never a double count).
	Written   int64     `json:"written"`
	CreatedAt time.Time `json:"created_at"`
}

// sessionUploadTTL: how long an unfinished session survives before the
// lazy purge reaps it (a 2 GB upload over a slow line takes minutes, not
// an hour).
const sessionUploadTTL = time.Hour

func sessionRoot(a *App, handle string) string {
	return filepath.Join(a.dataDir, "users", handle, "uploads")
}

func sessionDir(a *App, handle, id string) string {
	return filepath.Join(sessionRoot(a, handle), id)
}

// loadSession reads a session's meta (the id is spliced into a path, so a
// malformed one is rejected before it touches the disk).
func loadSession(a *App, handle, id string) (*uploadSession, error) {
	if id == "" || id == "." || id == ".." || filepath.Base(id) != id || len(id) > 128 {
		return nil, errors.New("bad upload id")
	}
	b, err := os.ReadFile(filepath.Join(sessionDir(a, handle, id), "meta.json"))
	if err != nil {
		return nil, err
	}
	var s uploadSession
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	if s.UploadID != id {
		return nil, errors.New("session mismatch")
	}
	return &s, nil
}

func saveSession(a *App, handle string, s *uploadSession) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(sessionDir(a, handle, s.UploadID), "meta.json"), b, 0o644)
}

func removeSession(a *App, handle, id string) {
	os.RemoveAll(sessionDir(a, handle, id))
}

// purgeStaleSessions reaps sessions older than the TTL (the backstop for
// a client that dies mid-upload).
func purgeStaleSessions(a *App, handle string) {
	root := sessionRoot(a, handle)
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-sessionUploadTTL)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		s, err := loadSession(a, handle, e.Name())
		if err != nil || s.CreatedAt.Before(cutoff) {
			os.RemoveAll(filepath.Join(root, e.Name()))
		}
	}
}

// uploadTarget checks a (dir, name) pair against the workspace's
// containment rules and returns the absolute target path — shared by init
// and finalize so the two can never disagree.
func uploadTarget(ws *store.Workspace, dirRel, name string) (string, error) {
	clean := filepath.Base(filepath.Clean("/" + name))
	if clean == "." || clean == ".." || clean == "" {
		return "", errors.New("the file has no name")
	}
	if err := windowsPathOK(clean); err != nil {
		return "", err
	}
	target, err := joinSafe(ws.FolderPath, path.Join(dirRel, clean))
	if err != nil {
		return "", err
	}
	if err := resolveInside(ws.FolderPath, target); err != nil {
		return "", err
	}
	return target, nil
}

// POST /api/workspaces/{id}/files/upload — begin a chunked (session)
// upload. Body: {"name": "f.mp4", "path": "docs" (optional dir), "size":
// <declared bytes>}. The declared size is checked against BOTH caps
// here, so a doomed upload is refused before a single part is sent.
func (a *App) uploadInit(w http.ResponseWriter, r *http.Request) {
	u, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Size int64  `json:"size"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Size < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "size must be non-negative"})
		return
	}
	if req.Size > wsMaxUploadBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": fmt.Sprintf("upload too large (max %d bytes per file)", wsMaxUploadBytes)})
		return
	}
	dirRel, err := safeRelPath(req.Path)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	target, err := uploadTarget(ws, dirRel, req.Name)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if st, err := os.Stat(target); err == nil && st.IsDir() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a directory already exists at that path"})
		return
	}
	_, currentTotal, err := walkWorkspace(ws.FolderPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	maxSize := a.liveCfg().MaxWorkspaceSize
	if maxSize <= 0 {
		maxSize = config.DefaultMaxWorkspaceSize
	}
	if currentTotal >= maxSize {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "the workspace is at its size limit"})
		return
	}
	if currentTotal+req.Size > maxSize {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "the upload would exceed the workspace size limit"})
		return
	}
	id := store.NewID()
	if err := os.MkdirAll(sessionDir(a, u.Handle, id), 0o755); err != nil {
		log.Printf("upload session mkdir: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not start the upload"})
		return
	}
	s := &uploadSession{
		UploadID: id, WorkspaceID: ws.ID, Name: req.Name, Dir: dirRel,
		Size: req.Size, BaseTotal: currentTotal, CreatedAt: time.Now().UTC(),
	}
	if err := saveSession(a, u.Handle, s); err != nil {
		removeSession(a, u.Handle, id)
		log.Printf("upload session meta: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not start the upload"})
		return
	}
	purgeStaleSessions(a, u.Handle)
	writeJSON(w, http.StatusOK, map[string]string{"upload_id": id})
}

// POST /api/workspaces/{id}/files/upload/chunk?upload_id=..&part=N — one
// 512 KB part of a session upload (raw body, not multipart). Part writes
// are idempotent (a retry rewrites the same file), so a dropped request
// is the client's to retry, not the session's to restart.
func (a *App) uploadPart(w http.ResponseWriter, r *http.Request) {
	u, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	s, err := loadSession(a, u.Handle, r.URL.Query().Get("upload_id"))
	if err != nil || s.WorkspaceID != ws.ID {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such upload"})
		return
	}
	part, err := strconv.Atoi(r.URL.Query().Get("part"))
	if err != nil || part < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad part index"})
		return
	}
	offset := int64(part) * wsUploadPartMax
	if s.Size == 0 || offset >= s.Size {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "part index beyond the file"})
		return
	}
	// The final part is shorter than the max — over it is a lying client.
	maxPart := wsUploadPartMax
	if rem := s.Size - offset; rem < maxPart {
		maxPart = rem
	}
	partFile := filepath.Join(sessionDir(a, u.Handle, s.UploadID), fmt.Sprintf("part-%05d", part))
	var prev int64
	if st, err := os.Stat(partFile); err == nil {
		prev = st.Size()
	}
	out, err := os.Create(partFile)
	if err != nil {
		log.Printf("upload part create: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not write the part"})
		return
	}
	n, err := io.Copy(out, http.MaxBytesReader(w, r.Body, maxPart+1))
	if cl := out.Close(); err == nil {
		err = cl
	}
	if n > maxPart {
		os.Remove(partFile)
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "part exceeds the size limit"})
		return
	}
	if err != nil {
		os.Remove(partFile)
		log.Printf("upload part write: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not write the part"})
		return
	}
	// Budget: the session's headroom, measured from its base total and
	// re-checked per part (the incremental half of the upload cap).
	maxSize := a.liveCfg().MaxWorkspaceSize
	if maxSize <= 0 {
		maxSize = config.DefaultMaxWorkspaceSize
	}
	if s.BaseTotal+s.Written+(n-prev) > maxSize {
		removeSession(a, u.Handle, s.UploadID)
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "the upload would exceed the workspace size limit"})
		return
	}
	s.Written += n - prev
	_ = saveSession(a, u.Handle, s) // best-effort: the part files are the truth
	writeJSON(w, http.StatusOK, map[string]int64{"written": s.Written})
}

// POST /api/workspaces/{id}/files/upload/finalize?upload_id=.. — assemble
// the session's parts into the workspace file. Every expected part must
// be present and the bytes must add up to the declared size; the file is
// written as <target>.upload and renamed (the single-shot upload's
// atomicity), hashed while copying, and given its P12 row. The session's
// dir is deleted on success (a failed finalize keeps it — the client can
// resend parts and retry).
func (a *App) uploadFinalize(w http.ResponseWriter, r *http.Request) {
	u, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	s, err := loadSession(a, u.Handle, r.URL.Query().Get("upload_id"))
	if err != nil || s.WorkspaceID != ws.ID {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such upload"})
		return
	}
	target, err := uploadTarget(ws, s.Dir, s.Name)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if st, err := os.Stat(target); err == nil && st.IsDir() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a directory already exists at that path"})
		return
	}
	sd := sessionDir(a, u.Handle, s.UploadID)
	required := (s.Size + wsUploadPartMax - 1) / wsUploadPartMax
	// Every expected part present, and the bytes add up (a part that died
	// mid-write would not).
	var total int64
	for i := int64(0); i < required; i++ {
		st, err := os.Stat(filepath.Join(sd, fmt.Sprintf("part-%05d", i)))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the upload is incomplete (a part is missing)"})
			return
		}
		total += st.Size()
	}
	if total != s.Size {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the upload is incomplete (sizes mismatch)"})
		return
	}
	// Final budget gate: the init's walk can be stale (a concurrent
	// upload in between) — re-walk before assembling, so the crossing is
	// refused at the moment the bytes would land in the workspace.
	_, curTotal, err := walkWorkspace(ws.FolderPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	maxSize := a.liveCfg().MaxWorkspaceSize
	if maxSize <= 0 {
		maxSize = config.DefaultMaxWorkspaceSize
	}
	if curTotal+s.Size > maxSize {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "the upload would exceed the workspace size limit"})
		return
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		log.Printf("upload finalize mkdir: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	tmp := target + ".upload"
	out, err := os.Create(tmp)
	if err != nil {
		log.Printf("upload finalize create: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	hasher := sha256.New()
	mw := io.MultiWriter(out, hasher)
	var head [512]byte
	var headN int
	fail := func(err error) {
		out.Close()
		os.Remove(tmp)
		log.Printf("upload finalize: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "upload failed"})
	}
	for i := int64(0); i < required; i++ {
		pf, err := os.Open(filepath.Join(sd, fmt.Sprintf("part-%05d", i)))
		if err != nil {
			fail(err)
			return
		}
		if i == 0 {
			// The head is consumed from the part stream — it must still
			// reach the output (and the hash), or the file loses its
			// first 512 bytes.
			headN, _ = io.ReadFull(pf, head[:])
			if headN > 0 {
				if _, werr := mw.Write(head[:headN]); werr != nil {
					pf.Close()
					fail(werr)
					return
				}
			}
		}
		if _, cerr := io.Copy(mw, pf); cerr != nil {
			pf.Close()
			fail(cerr)
			return
		}
		pf.Close()
	}
	if cl := out.Close(); cl != nil {
		os.Remove(tmp)
		log.Printf("upload finalize close: %v", cl)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "upload failed"})
		return
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		log.Printf("upload finalize rename: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	removeSession(a, u.Handle, s.UploadID)
	rel, _ := filepath.Rel(ws.FolderPath, target)
	rel = filepath.ToSlash(rel)
	mimeDet := http.DetectContentType(head[:headN])
	kind := agent.ClassifyFileType(s.Name).RowKind()
	if _, err := us.AddWorkspaceFile(ws.ID, s.Name, rel, mimeDet, s.Size, hex.EncodeToString(hasher.Sum(nil)), "user", kind, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		log.Printf("upload finalize metadata: %v", err) // the file is on disk; metadata is best-effort
	}
	refreshWorkspaceSize(us, ws)
	writeJSON(w, http.StatusCreated, map[string]any{
		"file": map[string]any{"name": s.Name, "path": rel, "size": s.Size, "mime": mimeDet, "kind": kind},
		"size": s.BaseTotal + s.Size, // the workspace's approximate new total
	})
}

// DELETE /api/workspaces/{id}/files/upload?upload_id=.. — abandon a
// session (the client calls it on failure/abort; the TTL purge is the
// backstop for a client that cannot).
func (a *App) uploadCancel(w http.ResponseWriter, r *http.Request) {
	u, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	if s, err := loadSession(a, u.Handle, r.URL.Query().Get("upload_id")); err == nil && s.WorkspaceID == ws.ID {
		removeSession(a, u.Handle, s.UploadID)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// GET /api/workspaces/{id}/files/raw?path=... — download a workspace
// file (the disk is the source of truth).
func (a *App) workspaceFileRaw(w http.ResponseWriter, r *http.Request) {
	_, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	rel, err := safeRelPath(r.URL.Query().Get("path"))
	if err != nil || rel == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path (a workspace-relative file path) is required"})
		return
	}
	target, err := joinSafe(ws.FolderPath, rel)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := resolveInside(ws.FolderPath, target); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	f, err := os.Open(target)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
		return
	}
	head := make([]byte, 512)
	n, _ := f.Read(head)
	ctype := mime.TypeByExtension(filepath.Ext(target))
	if ctype == "" {
		ctype = http.DetectContentType(head[:n])
	}
	// inline=1: the file browser's previewer (pdf/html through an <iframe>)
	// renders in place. The default stays attachment — a bare link to the
	// endpoint is a download, not a render.
	qinline := r.URL.Query().Get("inline")
	dispo := "attachment"
	if qinline == "1" || qinline == "true" {
		dispo = "inline"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", dispo+"; filename="+strconv.Quote(path.Base(rel)))
	// ServeContent sets Content-Length + handles Range requests.
	http.ServeContent(w, r, path.Base(rel), st.ModTime(), f)
}

// GET /api/workspaces/{id}/files/preview?path=... — render a markdown
// file for the file browser's previewer. The markdown is rendered by
// the SAME approved static renderer the agent mail uses (goldmark with
// the GFM extensions — NOT BevinMD, which is the chat streaming
// client's subset renderer and is not for static documents); goldmark
// escapes raw HTML in the source by default, so the framed output is
// script-free by construction. Capped like the client's text previews
// (a 50MB log is a download, not a preview — the client applies the
// same cap from the listing's size).
const wsPreviewMaxBytes = 1 << 20

func (a *App) workspaceFilePreview(w http.ResponseWriter, r *http.Request) {
	_, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	rel, err := safeRelPath(r.URL.Query().Get("path"))
	if err != nil || rel == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path (a workspace-relative file path) is required"})
		return
	}
	target, err := joinSafe(ws.FolderPath, rel)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := resolveInside(ws.FolderPath, target); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	ext := strings.ToLower(filepath.Ext(target))
	if ext != ".md" && ext != ".markdown" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "only markdown files (.md, .markdown) can be previewed"})
		return
	}
	f, err := os.Open(target)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
		return
	}
	if st.Size() > wsPreviewMaxBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "file too large to preview (1 MB max)"})
		return
	}
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, f); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "read error"})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Disposition", "inline")
	// The document is static by construction (no scripts in the wrapper,
	// goldmark escapes raw HTML): the CSP says so out loud — no resource
	// may load except the images the markdown references.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src * data: blob:")
	w.Write([]byte(wsPreviewDocument(agentmail.RenderHTML(buf.String()))))
}

// wsPreviewDocument wraps the rendered fragment in a minimal
// self-contained document: neutral light theme (the iframe cannot see
// the app's theme), the system font stack, no external assets — the
// document renders exactly what the markdown says, nothing else.
func wsPreviewDocument(fragment string) string {
	const style = `<style>
body{margin:1.5rem auto;max-width:46rem;padding:0 1.25rem;font:15px/1.6 system-ui,-apple-system,'Segoe UI',sans-serif;color:#1a1a1a;background:#fff}
h1,h2,h3,h4{line-height:1.3;margin:1.2em 0 .5em}
h1{font-size:1.6rem}h2{font-size:1.35rem}h3{font-size:1.15rem}
p{margin:.6em 0}
code{font-family:ui-monospace,Consolas,monospace;font-size:.9em;background:#f2f2f2;padding:.1em .3em;border-radius:3px}
pre{background:#f6f6f6;border:1px solid #e2e2e2;border-radius:6px;padding:.7rem .9rem;overflow:auto}
pre code{background:none;padding:0}
blockquote{margin:.6em 0;padding:.3em 1em;border-left:3px solid #d0d0d0;color:#555}
table{border-collapse:collapse;margin:.8em 0}
th,td{border:1px solid #d0d0d0;padding:.3em .7em}
th{background:#f6f6f6}
img{max-width:100%}
a{color:#0b5fff}
ul.contains-task-list{padding-left:1.4em}
.task-list-item{margin:.15em 0}
input[type=checkbox]{margin-right:.45em}
hr{border:none;border-top:1px solid #ddd;margin:1.2em 0}
</style>`
	return "<!doctype html>\n<html><head><meta charset=\"utf-8\">" + style + "</head>\n<body>" + fragment + "</body></html>\n"
}

// GET /api/workspaces/{id}/files/resolve?path=... — STAT one workspace
// file: the chat's file-reference auto-linking resolves every reference
// (a path the assistant wrote) against the disk BEFORE linking, so only
// real files become links (a renamed or deleted file simply stops
// resolving — the link never 404s behind stale text). Same path
// discipline as the raw + preview endpoints (safeRelPath/joinSafe/
// resolveInside — the same traversal and symlink escapes are refused);
// the response is the entry in the listing's shape (the size feeds the
// previewer's 1MB note, the dir flag lets the client link files only).
func (a *App) workspaceFileResolve(w http.ResponseWriter, r *http.Request) {
	_, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	rel, err := safeRelPath(r.URL.Query().Get("path"))
	if err != nil || rel == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path (a workspace-relative file path) is required"})
		return
	}
	target, err := joinSafe(ws.FolderPath, rel)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := resolveInside(ws.FolderPath, target); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	st, err := os.Stat(target)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
		return
	}
	e := wsEntry{Name: path.Base(rel), Path: rel, Dir: st.IsDir()}
	if !st.IsDir() {
		e.Size = st.Size()
		e.Mod = st.ModTime().UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, e)
}

// POST /api/workspaces/{id}/files/by-name — resolve a BATCH of bare file
// names (the chat's file-reference auto-linking, when the assistant wrote
// a name with no folder) in one disk walk. Body: {"names": ["plan.md", ...]}.
// Response: {"files": {"plan.md": <entry>}} with one entry per UNIQUE,
// non-directory basename match; a name with no match, or a name in two
// folders, is simply absent (the client leaves it as plain text — the
// same rule the listing scan used). One walk per batch, not per name,
// and only the matched entries cross the wire (never the full listing).
func (a *App) workspaceFilesByName(w http.ResponseWriter, r *http.Request) {
	_, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	var req struct {
		Names []string `json:"names"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if len(req.Names) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "names is required"})
		return
	}
	for _, name := range req.Names {
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "names must be bare file names"})
			return
		}
	}
	matches, err := matchWorkspaceByName(ws.FolderPath, req.Names)
	if err != nil {
		log.Printf("workspace by-name walk: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": matches})
}

// errWalkStopped aborts a matchWorkspaceByName walk early: either every
// requested name is already known-ambiguous, or the wsWalkLimit cap hit
// (the same truncation the full listing applies).
var errWalkStopped = errors.New("by-name walk stopped")

// matchWorkspaceByName walks folder once and returns, for each requested
// bare name with exactly one non-directory match, its listing-shaped
// entry. A second match drops the name (ambiguous) and, once every
// requested name is ambiguous, the walk stops. Unreadable entries are
// skipped, as in walkWorkspace.
func matchWorkspaceByName(folder string, names []string) (map[string]wsEntry, error) {
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[name] = true
	}
	counts := make(map[string]int, len(wanted))
	matches := make(map[string]wsEntry, len(wanted))
	ambiguous := 0
	scanned := 0
	err := filepath.Walk(folder, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // unreadable entry: skip
		}
		if p == folder {
			return nil
		}
		scanned++
		if scanned >= wsWalkLimit {
			return errWalkStopped
		}
		if info.IsDir() || !wanted[info.Name()] {
			return nil
		}
		counts[info.Name()]++
		if counts[info.Name()] == 1 {
			rel, rerr := filepath.Rel(folder, p)
			if rerr != nil {
				return nil
			}
			matches[info.Name()] = wsEntry{
				Name: info.Name(), Path: filepath.ToSlash(rel),
				Size: info.Size(), Mod: info.ModTime().UTC().Format(time.RFC3339),
			}
			return nil
		}
		// Second match: ambiguous — drop it and stop once all are.
		delete(matches, info.Name())
		ambiguous++
		if ambiguous == len(wanted) {
			return errWalkStopped
		}
		return nil
	})
	if err != nil && !errors.Is(err, errWalkStopped) {
		return nil, err
	}
	return matches, nil
}

// DELETE /api/workspaces/{id}/files?path=... — delete a file or
// directory from the workspace (disk first, then the metadata rows for
// the path and everything beneath it).
func (a *App) deleteWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	u, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	rel, err := safeRelPath(r.URL.Query().Get("path"))
	if err != nil || rel == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
		return
	}
	target, err := joinSafe(ws.FolderPath, rel)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if _, err := os.Stat(target); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
		return
	}
	if err := os.RemoveAll(target); err != nil {
		log.Printf("workspace file delete: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete the file"})
		return
	}
	if err := us.DeleteWorkspaceFilesAt(ws.ID, rel); err != nil {
		log.Printf("workspace file metadata delete: %v", err)
	}
	refreshWorkspaceSize(us, ws)
	// A delete frees space — re-check immediately so the frozen state (and
	// the disk page) reflect the new usage without waiting for the next scan.
	a.recheckDisk(u.Handle)
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// POST /api/workspaces/{id}/folders — create a (possibly nested)
// directory from its workspace-relative path (body: {"path": "docs/
// reports"}). The client's "New folder" control — the user's only other
// ways to make a folder are an upload (the server mkdir's the upload's
// parents on demand) or the agent writing files. MkdirAll semantics:
// existing folders are a no-op success; a FILE at the path is a 409.
func (a *App) newWorkspaceFolder(w http.ResponseWriter, r *http.Request) {
	u, us, ok := a.workspaceStore(w, r)
	if !ok {
		return
	}
	ws, ok := a.workspaceFor(w, r, us)
	if !ok {
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a JSON body with \"path\" is required"})
		return
	}
	rel, err := safeRelPath(body.Path)
	if err != nil || rel == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a workspace-relative folder path is required"})
		return
	}
	target, err := joinSafe(ws.FolderPath, rel)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if st, err := os.Stat(target); err == nil && !st.IsDir() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a file already exists at that path"})
		return
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		log.Printf("workspace folder create: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create the folder"})
		return
	}
	refreshWorkspaceSize(us, ws)
	_ = u
	writeJSON(w, http.StatusCreated, map[string]bool{"created": true})
}

// Note: there is deliberately NO user-facing "run a command in the
// workspace" endpoint: the AGENT is the one that
// manages the user's environment (ensuring it + running commands in a
// workspace via the sandbox backend's ExecIn) — the user focuses on
// workspace STATE (the files here), not on execution details. The
// sandbox API (internal/server/sandbox.go) stays as the admin-diagnostic
// surface; the agent sandbox tool (a later revision) is the execution
// path.
