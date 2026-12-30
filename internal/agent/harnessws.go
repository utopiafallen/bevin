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

// The HARNESS WORKSPACE: a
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
// HarnessWorkspaceTitle — the reserved workspace's title (stable; it is
// how workspace_list and the search results name the doc's home).
const HarnessWorkspaceTitle = "bevin"

// harnessDocs — the docs seeded at the workspace root, one embed per
// doc: the file name (indexed by the ingest walk; it doubles as the
// search key the tool descriptions and harness skills point at) and its
// build-shipped content.
var harnessDocs = []struct {
	relPath string
	content string
}{
	{relPath: "workspaces.md", content: docs.WorkspacesDoc()},
	{relPath: "brand.md", content: docs.BrandDoc()},
}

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
	rows, err := us.ListWorkspaceFiles(id)
	if err != nil {
		return
	}
	rowSet := make(map[string]bool, len(rows))
	for _, f := range rows {
		rowSet[f.RelativePath] = true
	}
	for _, d := range harnessDocs {
		docPath := filepath.Join(folder, d.relPath)
		// The doc file (restore only — an edited file stays as edited).
		if _, err := os.Stat(docPath); err != nil {
			if err := os.WriteFile(docPath, []byte(d.content), 0o600); err != nil {
				return
			}
		}
		// The file row, source='harness' (provenance must predate the
		// first reconcile pass, or adoption would stamp it
		// source='agent').
		if rowSet[d.relPath] {
			continue
		}
		st, err := os.Stat(docPath)
		if err != nil {
			return
		}
		content, err := os.ReadFile(docPath)
		if err != nil {
			return
		}
		sum := sha256.Sum256(content)
		mtime := st.ModTime().UTC().Format(time.RFC3339)
		if _, err := us.AddWorkspaceFile(id, d.relPath, d.relPath, "text/markdown", st.Size(), hex.EncodeToString(sum[:]), "harness", "doc", mtime); err != nil {
			return
		}
	}
	if err := us.SetUserState(store.UserStateKeyHarnessWorkspace, id); err != nil {
		return
	}
	// The stored-state invariant, repaired for legacy rows: any
	// conversation still carrying "" (created before the invariant, or
	// pointed at the harness workspace when it was deleted) attaches
	// to the harness workspace just seeded. Best-effort like the rest
	// of the seed — the next boot retries; the count is not surfaced.
	_, _ = us.BackfillEmptyConversationWorkspaces(id)
}

// attachHarnessDefault stores the harness workspace id on a freshly
// created conversation whose pointer is still "" (the raw store insert
// leaves it empty) and returns the id stored. A no-op (returns "")
// when the harness workspace cannot be resolved yet (the seed has
// not run) — ensureHarnessWorkspace's backfill attaches the row on
// the next seed instead of leaving the invariant unmet forever.
// Returns an error only when a resolved default cannot be stored.
func attachHarnessDefault(us *store.UserStore, convID string) (string, error) {
	def := ActiveWorkspaceID(us, "")
	if def == "" {
		return "", nil
	}
	if err := us.SetConversationWorkspace(convID, def); err != nil {
		return "", err
	}
	return def, nil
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

// ActiveWorkspaceID resolves the workspace a conversation is ACTIVE in:
// the stored pointer, or — when the pointer is empty — the reserved
// harness workspace (the always-active default: no conversation works in
// "no workspace"; the bevin workspace's docs are the standing reference
// and every conversation's default file scope). Stored rows are never
// "" (creation attaches the harness default and ensureHarnessWorkspace
// backfills legacy rows), so the fallback is defense-in-depth for
// unseeded fixtures and the window before a seed repairs a row — it
// should be unreachable for stored rows. "" only when the fallback
// cannot resolve (the seed not yet run, or the row deleted out from
// under the remembered id).
func ActiveWorkspaceID(us *store.UserStore, wsID string) string {
	if wsID != "" {
		return wsID
	}
	id, ok := harnessWorkspaceID(us)
	if !ok {
		return ""
	}
	if _, err := us.GetWorkspace(id); err != nil {
		return ""
	}
	return id
}
