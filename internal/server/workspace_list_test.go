package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestWorkspaceListMeta — GET /api/workspaces walks every workspace
// folder for live size + file count; ?meta=1 skips the walk and
// returns titles + the stored size (the chat's title cache, which
// never displays a count). The full form keeps the live numbers.
func TestWorkspaceListMeta(t *testing.T) {
	a, _, _ := twoModelApp(t)
	bob := "tok-bob"

	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/workspaces", bob, map[string]string{"title": "Listed"}))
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

	content := "# the plan\n"
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, uploadRequest("/api/workspaces/"+wsID+"/files", "", "plan.md", content))
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload: code = %d body=%s", rec.Code, rec.Body.String())
	}

	list := func(query string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, newRequestAs(http.MethodGet, "/api/workspaces"+query, bob, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("list %s: code = %d body=%s", query, rec.Code, rec.Body.String())
		}
		var d struct {
			Workspaces []map[string]any `json:"workspaces"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
			t.Fatal(err)
		}
		// twoModelApp seeds a harness workspace — pick the one under test.
		for _, w := range d.Workspaces {
			if w["id"] == wsID {
				return w
			}
		}
		t.Fatalf("list %s: workspace %s not in response %v", query, wsID, d.Workspaces)
		return nil
	}

	full := list("")
	if full["title"] != "Listed" {
		t.Fatalf("full title = %v, want Listed", full["title"])
	}
	if full["files"] != float64(1) {
		t.Fatalf("full files = %v, want 1", full["files"])
	}
	if full["size"] != float64(len(content)) {
		t.Fatalf("full size = %v, want %d", full["size"], len(content))
	}

	meta := list("?meta=1")
	if meta["title"] != "Listed" {
		t.Fatalf("meta title = %v, want Listed", meta["title"])
	}
	if _, ok := meta["files"]; ok {
		t.Fatalf("meta files = %v, want the key absent (no walk)", meta["files"])
	}
	if meta["size"] != float64(len(content)) {
		t.Fatalf("meta size = %v, want the stored %d", meta["size"], len(content))
	}
} 
