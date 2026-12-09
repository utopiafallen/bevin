package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestWorkspaceFileResolve — the stat endpoint behind the chat's
// file-reference auto-linking: a reference the assistant wrote becomes
// a link only if the disk resolves it to a real file (a rename or
// delete is self-healing — the dead reference simply stops resolving,
// no link 404s behind stale text).
func TestWorkspaceFileResolve(t *testing.T) {
	a, _, _ := twoModelApp(t)
	bob := "tok-bob"

	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/workspaces", bob, map[string]string{"title": "Resolve"}))
	if w.Code != http.StatusCreated {
		t.Fatalf("create code = %d body=%s", w.Code, w.Body.String())
	}
	var created struct {
		Workspace struct {
			ID string `json:"id"`
		} `json:"workspace"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	wsID := created.Workspace.ID
	if wsID == "" {
		t.Fatal("no workspace id in the create response")
	}

	upload := func(dir, name, content string) {
		t.Helper()
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, uploadRequest("/api/workspaces/"+wsID+"/files", dir, name, content))
		if rec.Code != http.StatusCreated {
			t.Fatalf("upload %s/%s: code = %d body=%s", dir, name, rec.Code, rec.Body.String())
		}
	}
	resolve := func(p string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, newRequestAs(http.MethodGet, "/api/workspaces/"+wsID+"/files/resolve?path="+p, bob, nil))
		return rec
	}

	upload("", "plan.md", "# the plan\n")
	upload("docs", "report.csv", "a,b\n1,2\n")

	t.Run("file_resolves_with_listing_shape", func(t *testing.T) {
		rec := resolve("docs/report.csv")
		if rec.Code != http.StatusOK {
			t.Fatalf("code = %d body=%s", rec.Code, rec.Body.String())
		}
		var e struct {
			Name string `json:"name"`
			Path string `json:"path"`
			Size int64  `json:"size"`
			Mod  string `json:"modified_at"`
			Dir  bool   `json:"dir"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		if e.Name != "report.csv" || e.Path != "docs/report.csv" || e.Dir {
			t.Fatalf("entry = %+v, want name report.csv path docs/report.csv file", e)
		}
		if e.Size != int64(len("a,b\n1,2\n")) {
			t.Fatalf("size = %d, want the uploaded size", e.Size)
		}
		if e.Mod == "" {
			t.Fatal("no modified_at on the file entry")
		}
	})

	t.Run("directory_resolves_with_dir_flag", func(t *testing.T) {
		rec := resolve("docs")
		if rec.Code != http.StatusOK {
			t.Fatalf("code = %d body=%s", rec.Code, rec.Body.String())
		}
		var e struct {
			Name string `json:"name"`
			Path string `json:"path"`
			Size int64  `json:"size"`
			Dir  bool   `json:"dir"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		if e.Name != "docs" || e.Path != "docs" || !e.Dir {
			t.Fatalf("entry = %+v, want the docs directory", e)
		}
	})

	t.Run("missing_file_404", func(t *testing.T) {
		rec := resolve("docs/nope.md")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("code = %d body=%s, want 404", rec.Code, rec.Body.String())
		}
	})

	t.Run("traversal_refused", func(t *testing.T) {
		rec := resolve("../secrets.txt")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("code = %d body=%s, want 400", rec.Code, rec.Body.String())
		}
	})

	t.Run("empty_path_400", func(t *testing.T) {
		rec := resolve("")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("code = %d body=%s, want 400", rec.Code, rec.Body.String())
		}
	})

	t.Run("ads_name_never_resolves", func(t *testing.T) {
		// A colon in a name (the NTFS alternate-data-stream separator):
		// it must never come back as a file — refused on Windows, a
		// plain miss everywhere else.
		rec := resolve("plan.md:evil")
		if rec.Code == http.StatusOK {
			t.Fatalf("code = %d body=%s, an ADS name must not resolve", rec.Code, rec.Body.String())
		}
	})
}
