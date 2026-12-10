package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSkillsEndpoints — the user side of the SKILL SYSTEM (the agent AUTHORS skills, the user REVIEWs and DELETEs them): GET/DELETE the global skills (store rows) +
// GET/DELETE a workspace's.SKILLS/ files (the disk is the source of
// truth — the listing reads the files, the delete removes one).
func TestSkillsEndpoints(t *testing.T) {
	a, _, _ := twoModelApp(t)
	bob := "tok-bob"

	// A workspace (created with its.SKILLS/ folder).
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/workspaces", bob, map[string]string{"title": "Notes"}))
	if w.Code != http.StatusCreated {
		t.Fatalf("create code = %d body=%s", w.Code, w.Body.String())
	}
	var created struct {
		Workspace struct {
			ID         string `json:"id"`
			FolderPath string `json:"folder_path"`
		} `json:"workspace"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	wsID := created.Workspace.ID
	base := created.Workspace.FolderPath

	// The global list starts empty.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/skills", bob, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("global list code = %d body=%s", w.Code, w.Body.String())
	}
	var gl struct {
		Skills []map[string]any `json:"skills"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &gl)
	if len(gl.Skills) != 0 {
		t.Fatalf("initial global skills = %+v, want none", gl.Skills)
	}

	// A global skill row (the agent's skill_create writes it — the test
	// writes the same row directly).
	us, err := a.ag.UserStoreFor("bob")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.CreateSkill("deploy-cli", "deploys the app", "run the deploy script", nil); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/skills", bob, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("global list2 code = %d", w.Code)
	}
	var gl2 struct {
		Skills []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Content     string `json:"content"`
			ContentHTML string `json:"content_html"`
		} `json:"skills"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &gl2)
	if len(gl2.Skills) != 1 || gl2.Skills[0].Name != "deploy-cli" || gl2.Skills[0].Content != "run the deploy script" {
		t.Fatalf("global list = %+v, want the full skill (the review surface carries the body)", gl2.Skills)
	}
	if gl2.Skills[0].ContentHTML != "<p>run the deploy script</p>\n" {
		t.Fatalf("global content_html = %q, want the goldmark render (the view modal inserts it)", gl2.Skills[0].ContentHTML)
	}

	// A workspace-local skill file on disk (the agent's writer layout:
	// one JSON file per skill in.SKILLS/).
	body, _ := json.Marshal(map[string]string{
		"name": "build-notes", "description": "the build recipe", "content": "make && test",
		"created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z",
	})
	skillFile := filepath.Join(base, ".SKILLS", "build-notes.json")
	if err := os.WriteFile(skillFile, body, 0o600); err != nil {
		t.Fatal(err)
	}
	// The workspace-local skills (the design's second list, with the
	// workspace column): the AGGREGATE endpoint walks every workspace.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/workspaces/skills", bob, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("ws skills code = %d body=%s", w.Code, w.Body.String())
	}
	var wl struct {
		Skills []struct {
			WorkspaceID    string `json:"workspace_id"`
			WorkspaceTitle string `json:"workspace_title"`
			Name           string `json:"name"`
			Content        string `json:"content"`
			ContentHTML    string `json:"content_html"`
		} `json:"skills"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &wl)
	if len(wl.Skills) != 1 || wl.Skills[0].Name != "build-notes" || wl.Skills[0].Content != "make && test" ||
		wl.Skills[0].WorkspaceID != wsID || wl.Skills[0].WorkspaceTitle != "Notes" {
		t.Fatalf("ws skills = %+v, want the on-disk skill attributed to its workspace", wl.Skills)
	}
	if wl.Skills[0].ContentHTML != "<p>make &amp;&amp; test</p>\n" {
		t.Fatalf("ws content_html = %q, want the goldmark render with entities escaped", wl.Skills[0].ContentHTML)
	}

	// Validation: an unknown global skill is a 404, a missing name a 400.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodDelete, "/api/skills?name=ghost", bob, nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("ghost delete code = %d, want 404", w.Code)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodDelete, "/api/skills", bob, nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("nameless delete code = %d, want 400", w.Code)
	}

	// Delete the global skill: 204, then gone from the list.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodDelete, "/api/skills?name=deploy-cli", bob, nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("global delete code = %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/skills", bob, nil))
	if err := json.Unmarshal(w.Body.Bytes(), &gl); err != nil {
		t.Fatal(err)
	}
	if len(gl.Skills) != 0 {
		t.Fatalf("global list after delete = %+v, want none", gl.Skills)
	}

	// Delete the workspace skill: 204, the FILE goes from disk.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodDelete, "/api/workspaces/"+wsID+"/skills?name=build-notes", bob, nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("ws skill delete code = %d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(skillFile); !os.IsNotExist(err) {
		t.Fatalf("the .SKILLS/ file survived the delete: %v", err)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/workspaces/skills", bob, nil))
	if err := json.Unmarshal(w.Body.Bytes(), &wl); err != nil {
		t.Fatal(err)
	}
	if len(wl.Skills) != 0 {
		t.Fatalf("ws skills after delete = %+v, want none", wl.Skills)
	}

	// Unknowns: an unknown workspace 404s (the per-workspace DELETE keeps
	// its lookup), a nameless match 404s.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodDelete, "/api/workspaces/doesnotexist/skills?name=x", bob, nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown ws skill delete code = %d, want 404", w.Code)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodDelete, "/api/workspaces/"+wsID+"/skills?name=ghost", bob, nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("ghost ws skill delete code = %d, want 404", w.Code)
	}
}

// TestHarnessSkillsEndpoint — the user side: GET /api/skills lists the
// build's harness skills (read-only,
// full body, the per-user hidden flag) and POST /api/skills/harness
// toggles the hide (per-user user_state); DELETE of a harness name is a
// structured 400 (the floor is hide-able, not deletable).
func TestHarnessSkillsEndpoint(t *testing.T) {
	a, _, _ := twoModelApp(t)
	bob := "tok-bob"

	// The build ships the 'research' harness skill (the embedded set) —
	// the endpoint surfaces exactly what All() holds.

	get := func() []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Content     string `json:"content"`
		Hidden      bool   `json:"hidden"`
	} {
		w := httptest.NewRecorder()
		a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/skills", bob, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("list code = %d body=%s", w.Code, w.Body.String())
		}
		var d struct {
			Harness []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Content     string `json:"content"`
				Hidden      bool   `json:"hidden"`
			} `json:"harness"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
			t.Fatal(err)
		}
		if d.Harness == nil {
			t.Fatal("the response lacks the harness list")
		}
		return d.Harness
	}
	hidden := func(list []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Content     string `json:"content"`
		Hidden      bool   `json:"hidden"`
	}) bool {
		for _, s := range list {
			if s.Name == "research" {
				return s.Hidden
			}
		}
		t.Fatal("'research' missing from the harness list")
		return false
	}

	// The build's set is listed, unhidden, with the full body (the view
	// modal renders it).
	list := get()
	var research *struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Content     string `json:"content"`
		Hidden      bool   `json:"hidden"`
	}
	for i := range list {
		if list[i].Name == "research" {
			research = &list[i]
		}
	}
	if research == nil {
		t.Fatalf("harness list = %+v (want the build's 'research' skill)", list)
	}
	if research.Hidden || research.Content == "" || research.Description == "" {
		t.Fatalf("research = %+v (want the unhidden full body)", *research)
	}

	// The view modal's renderer: the harness bodies carry their goldmark
	// render (content_html) — the email-branding skill's headings and
	// lists must survive it (they are the modal's real content).
	{
		w := httptest.NewRecorder()
		a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/skills", bob, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("list2 code = %d body=%s", w.Code, w.Body.String())
		}
		var d2 struct {
			Harness []struct {
				Name        string `json:"name"`
				ContentHTML string `json:"content_html"`
			} `json:"harness"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &d2); err != nil {
			t.Fatal(err)
		}
		var eb string
		for _, s := range d2.Harness {
			if s.Name == "email-branding" {
				eb = s.ContentHTML
			}
		}
		if eb == "" || !strings.Contains(eb, "<h2>") {
			t.Fatalf("email-branding content_html = %q (want the goldmark render with headings)", eb)
		}
	}

	// Hide it: the flag flips (per-user).
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/skills/harness", bob, map[string]any{"name": "research", "hidden": true}))
	if w.Code != http.StatusOK {
		t.Fatalf("hide code = %d body=%s", w.Code, w.Body.String())
	}
	if !hidden(get()) {
		t.Fatalf("after hide = %+v (want hidden)", get())
	}
	// Un-hide: back to false.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/skills/harness", bob, map[string]any{"name": "research", "hidden": false}))
	if w.Code != http.StatusOK {
		t.Fatalf("unhide code = %d body=%s", w.Code, w.Body.String())
	}
	if hidden(get()) {
		t.Fatalf("after unhide = %+v (want unhidden)", get())
	}
	// A name that is not a harness skill is a structured 400.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/skills/harness", bob, map[string]any{"name": "ghost", "hidden": true}))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unknown hide code = %d, want 400", w.Code)
	}

	// DELETE of a harness name: 400 read-only (not a 404 — the skill
	// exists, it just isn't a store row).
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodDelete, "/api/skills?name=research", bob, nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("harness delete code = %d, want 400 (read-only)", w.Code)
	}
	if us, err := a.ag.UserStoreFor("bob"); err != nil {
		t.Fatal(err)
	} else if _, err := us.GetSkillByName("research"); err == nil {
		t.Fatal("a harness delete touched the store (it must not)")
	}
}
