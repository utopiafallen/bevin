package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"time"

	"github.com/utopiafallen/bevin/internal/docs"
	"github.com/utopiafallen/bevin/internal/store"
)

// The HARNESS WORKSPACE (the design log's KNOWLEDGE CLASSES section): a
// reserved per-user workspace carrying the harness-shipped docs, seeded at
// boot (the per-user builtin sync — startup and first open) so the docs
// are indexed and immediately searchable. The tool descriptions point at
// them: the pointer carries the timing, the doc the content — no
// duplicated skill.
//
// Provenance is the load-bearing detail: the seeded file row is written
// source='harness' before the first reconcile pass can adopt the file, and
// provenance is frozen for the file's lifetime — so the doc-curation pass
// (agent-created docs only, source='agent') never curates a harness doc.
// The seed restores only what is absent: a file the user has edited stays
// as edited; a file they delete comes back at the next boot (the doc is
// part of the build, like a harness skill).
const (
	// HarnessWorkspaceTitle — the reserved workspace's title (stable; it
	// is how workspace_list and the search results name the doc's home).
	HarnessWorkspaceTitle = "bevin"
	// harnessDocRelPath — the doc's path in the workspace root (indexed by
	// the ingest walk; the doc's title doubles as the search key the tool
	// descriptions point at).
	harnessDocRelPath = "workspaces.md"
)

// ensureHarnessWorkspace seeds (or repairs) the user's reserved harness
// workspace: the folder skeleton, the row, the doc file, and the
// source='harness' file row. Idempotent — every step is a no-op when its
// artifact exists. Errors are swallowed: the seed is a convenience of the
// boot path, not a correctness gate; the next boot retries.
func (a *Agent) ensureHarnessWorkspace(handle string, us *store.UserStore) {
	id, ok := harnessWorkspaceID(us)
	if !ok {
		id = store.NewID()
	} else if _, err := us.GetWorkspace(id); err != nil {
		id = store.NewID() // the row is gone (deleted out from under us) — reseed
	}
	folder := filepath.Join(a.workspaceFolderRoot(handle), id)
	// The folder skeleton first: a row with a missing folder 404s every
	// file op, so the folder is the source of truth (the create tool's
	// order).
	if err := os.MkdirAll(filepath.Join(folder, ".SKILLS"), 0o700); err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Join(folder, ".dni"), 0o700); err != nil {
		return
	}
	if _, err := us.GetWorkspace(id); err != nil {
		desc := "Harness-shipped docs — reference material, seeded at boot."
		if _, err := us.CreateWorkspaceWithID(id, HarnessWorkspaceTitle, desc, folder); err != nil {
			return
		}
	}
	// The doc file (restore only — an edited file stays as edited).
	docPath := filepath.Join(folder, harnessDocRelPath)
	if _, err := os.Stat(docPath); err != nil {
		if err := os.WriteFile(docPath, []byte(docs.WorkspacesDoc()), 0o600); err != nil {
			return
		}
	}
	st, err := os.Stat(docPath)
	if err != nil {
		return
	}
	// The file row, source='harness' (provenance must predate the first
	// reconcile pass, or adoption would stamp it source='agent').
	rows, err := us.ListWorkspaceFiles(id)
	if err != nil {
		return
	}
	for _, f := range rows {
		if f.RelativePath == harnessDocRelPath {
			_ = us.SetUserState(store.UserStateKeyHarnessWorkspace, id)
			return
		}
	}
	content, err := os.ReadFile(docPath)
	if err != nil {
		return
	}
	sum := sha256.Sum256(content)
	mtime := st.ModTime().UTC().Format(time.RFC3339)
	if _, err := us.AddWorkspaceFile(id, harnessDocRelPath, harnessDocRelPath, "text/markdown", st.Size(), hex.EncodeToString(sum[:]), "harness", "doc", mtime); err != nil {
		return
	}
	_ = us.SetUserState(store.UserStateKeyHarnessWorkspace, id)
}

// harnessWorkspaceID reads the reserved workspace's remembered id (the
// user-state key is the seed's idempotence memory).
func harnessWorkspaceID(us *store.UserStore) (string, bool) {
	v, ok, err := us.GetUserState(store.UserStateKeyHarnessWorkspace)
	if err != nil || !ok {
		return "", false
	}
	return v, true
}
