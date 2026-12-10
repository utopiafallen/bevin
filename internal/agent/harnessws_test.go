package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/utopiafallen/bevin/internal/store"
)

// TestEnsureHarnessWorkspace pins the boot seed: the reserved workspace
// (row + folder skeleton), every doc file at the root with its content,
// the source='harness' file rows, idempotence (a second call changes
// nothing), and the edit rule (a user edit is never overwritten; a
// deleted doc comes back).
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
	for _, d := range harnessDocs {
		docPath := filepath.Join(folder, d.relPath)
		content, err := os.ReadFile(docPath)
		if err != nil {
			t.Fatalf("read seeded doc %s: %v", d.relPath, err)
		}
		if string(content) != d.content {
			t.Errorf("seeded doc %s does not match the harness doc", d.relPath)
		}
	}
	rows, err := us.ListWorkspaceFiles(id)
	if err != nil {
		t.Fatalf("ListWorkspaceFiles: %v", err)
	}
	seeded := make(map[string]*store.WorkspaceFile, len(rows))
	for i := range rows {
		seeded[rows[i].RelativePath] = &rows[i]
	}
	for _, d := range harnessDocs {
		if seeded[d.relPath] == nil {
			t.Errorf("no file row for the seeded doc %s", d.relPath)
		} else if seeded[d.relPath].Source != "harness" {
			t.Errorf("file row %s source = %q, want harness", d.relPath, seeded[d.relPath].Source)
		}
	}

	// Idempotence: a second call keeps the id and leaves one row per doc.
	a.ensureHarnessWorkspace(handle, us)
	id2, _ := harnessWorkspaceID(us)
	if id2 != id {
		t.Errorf("second seed changed the workspace id: %s -> %s", id, id2)
	}
	rows2, err := us.ListWorkspaceFiles(id)
	if err != nil {
		t.Fatalf("ListWorkspaceFiles (2): %v", err)
	}
	if len(rows2) != len(harnessDocs) {
		t.Errorf("second seed left %d file rows, want %d", len(rows2), len(harnessDocs))
	}

	// Per doc: a user edit is never overwritten...
	for _, d := range harnessDocs {
		docPath := filepath.Join(folder, d.relPath)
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
			t.Errorf("the seed overwrote the user's edit of %s", d.relPath)
		}
		//...and a deleted doc comes back (the doc is part of the build).
		if err := os.Remove(docPath); err != nil {
			t.Fatal(err)
		}
		a.ensureHarnessWorkspace(handle, us)
		if _, err := os.Stat(docPath); err != nil {
			t.Errorf("the seed did not restore the deleted doc %s: %v", d.relPath, err)
		}
	}
}
