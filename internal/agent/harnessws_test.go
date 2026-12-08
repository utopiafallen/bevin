package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/utopiafallen/bevin/internal/docs"
	"github.com/utopiafallen/bevin/internal/store"
)

// TestEnsureHarnessWorkspace pins the boot seed: the reserved workspace
// (row + folder skeleton), the doc file at the root, the source='harness'
// file row, idempotence (a second call changes nothing), and the edit
// rule (a user edit is never overwritten; a deleted doc comes back).
func TestEnsureHarnessWorkspace(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	handle := "u1"
	us, err := a.userStore(handle)
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}

	a.ensureHarnessWorkspace(handle, us)

	id, ok := harnessWorkspaceID(us)
	if !ok || id == "" {
		t.Fatal("the seed did not remember the workspace id")
	}
	ws, err := us.GetWorkspace(id)
	if err != nil {
		t.Fatalf("GetWorkspace: %v", err)
	}
	if ws.Title != HarnessWorkspaceTitle {
		t.Errorf("title = %q, want %q", ws.Title, HarnessWorkspaceTitle)
	}
	folder := filepath.Join(a.workspaceFolderRoot(handle), id)
	for _, sub := range []string{".SKILLS", ".dni"} {
		st, err := os.Stat(filepath.Join(folder, sub))
		if err != nil || !st.IsDir() {
			t.Errorf("missing skeleton dir %s: %v", sub, err)
		}
	}
	docPath := filepath.Join(folder, harnessDocRelPath)
	content, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read seeded doc: %v", err)
	}
	if string(content) != docs.WorkspacesDoc() {
		t.Error("seeded doc does not match the harness doc")
	}
	rows, err := us.ListWorkspaceFiles(id)
	if err != nil {
		t.Fatalf("ListWorkspaceFiles: %v", err)
	}
	var seeded *store.WorkspaceFile
	for i := range rows {
		if rows[i].RelativePath == harnessDocRelPath {
			seeded = &rows[i]
		}
	}
	if seeded == nil {
		t.Fatal("no file row for the seeded doc")
	}
	if seeded.Source != "harness" {
		t.Errorf("file row source = %q, want harness", seeded.Source)
	}

	// Idempotence: a second call keeps the id and leaves one file row.
	a.ensureHarnessWorkspace(handle, us)
	id2, _ := harnessWorkspaceID(us)
	if id2 != id {
		t.Errorf("second seed changed the workspace id: %s -> %s", id, id2)
	}
	rows2, err := us.ListWorkspaceFiles(id)
	if err != nil {
		t.Fatalf("ListWorkspaceFiles (2): %v", err)
	}
	if len(rows2) != 1 {
		t.Errorf("second seed left %d file rows, want 1", len(rows2))
	}

	// A user edit is never overwritten...
	edited := "# edited by the user\n"
	if err := os.WriteFile(docPath, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	a.ensureHarnessWorkspace(handle, us)
	after, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != edited {
		t.Error("the seed overwrote the user's edit")
	}
	// ...and a deleted doc comes back (the doc is part of the build).
	if err := os.Remove(docPath); err != nil {
		t.Fatal(err)
	}
	a.ensureHarnessWorkspace(handle, us)
	if _, err := os.Stat(docPath); err != nil {
		t.Errorf("the seed did not restore the deleted doc: %v", err)
	}
}
