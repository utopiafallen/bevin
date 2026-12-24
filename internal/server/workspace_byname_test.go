package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestWorkspaceFilesByName — the batched bare-name endpoint behind the
// chat's file-reference auto-linking: one walk resolves every name in
// the batch, and only UNIQUE non-directory basename matches come back
// (a name in two folders, or a directory, is absent — the client
// leaves it as plain text).
func TestWorkspaceFilesByName(t *testing.T) {
	a, _, _ := twoModelApp(t)
	bob := "tok-bob"

	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/workspaces", bob, map[string]string{"title": "ByName"}))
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
	byName := func(names ...string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, newRequestAs(http.MethodPost, "/api/workspaces/"+wsID+"/files/by-name", bob,
			map[string]any{"names": names}))
		return rec
	}
	type entry struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Size int64  `json:"size"`
		Mod  string `json:"modified_at"`
		Dir  bool   `json:"dir"`
	}
	files := func(rec *httptest.ResponseRecorder) map[string]entry {
		t.Helper()
		var d struct {
			Files map[string]entry `json:"files"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
			t.Fatalf("unmarshal body %s: %v", rec.Body.String(), err)
		}
		return d.Files
	}

	upload("", "plan.md", "# the plan\n")
	upload("docs", "report.csv", "a,b\n1,2\n")
	upload("x", "dup.md", "x\n")
	upload("y", "dup.md", "y\n")

	t.Run("batch_resolves_unique_matches_only", func(t *testing.T) {
		rec := byName("plan.md", "report.csv", "dup.md", "missing.md")
		if rec.Code != http.StatusOK {
			t.Fatalf("code = %d body=%s", rec.Code, rec.Body.String())
		}
		f := files(rec)
		if len(f) != 2 {
			t.Fatalf("files = %v, want exactly the two unique matches", f)
		}
		if e, ok := f["plan.md"]; !ok || e.Name != "plan.md" || e.Path != "plan.md" || e.Dir {
			t.Fatalf("plan.md entry = %+v (present=%v)", e, ok)
		}
		if e, ok := f["report.csv"]; !ok || e.Name != "report.csv" || e.Path != "docs/report.csv" || e.Dir {
			t.Fatalf("report.csv entry = %+v (present=%v)", e, ok)
		}
		if _, ok := f["dup.md"]; ok {
			t.Fatal("dup.md is ambiguous (x/ and y/) — must be absent")
		}
		if _, ok := f["missing.md"]; ok {
			t.Fatal("missing.md does not exist — must be absent")
		}
	})

	t.Run("duplicate_names_in_batch_dedupe", func(t *testing.T) {
		rec := byName("plan.md", "plan.md")
		if rec.Code != http.StatusOK {
			t.Fatalf("code = %d body=%s", rec.Code, rec.Body.String())
		}
		if f := files(rec); len(f) != 1 || f["plan.md"].Path != "plan.md" {
			t.Fatalf("files = %v, want the single plan.md entry", f)
		}
	})

	t.Run("empty_names_400", func(t *testing.T) {
		rec := byName()
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("code = %d body=%s, want 400", rec.Code, rec.Body.String())
		}
	})

	t.Run("non_bare_name_400", func(t *testing.T) {
		for _, bad := range []string{"docs/report.csv", `docs\report.csv`, "..", ""} {
			rec := byName(bad)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("name %q: code = %d body=%s, want 400", bad, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("invalid_json_400", func(t *testing.T) {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/workspaces/"+wsID+"/files/by-name", nil)
		r.AddCookie(&http.Cookie{Name: "bevin_session", Value: bob})
		a.ServeHTTP(rec, r)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("code = %d body=%s, want 400", rec.Code, rec.Body.String())
		}
	})
}  
