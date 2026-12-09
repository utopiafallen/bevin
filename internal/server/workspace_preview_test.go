package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWorkspaceFileRawInline — the previewer's Content-Disposition
// switch: the workspace file browser opens pdf/html in an <iframe>,
// which renders in place only with disposition inline (attachment
// downloads instead). The default stays attachment — a bare link to
// the endpoint (the download anchor) is a download, not a render.
func TestWorkspaceFileRawInline(t *testing.T) {
	a, _, _ := twoModelApp(t)
	bob := "tok-bob"

	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/workspaces", bob, map[string]string{"title": "Preview"}))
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

	w = httptest.NewRecorder()
	a.ServeHTTP(w, uploadRequest("/api/workspaces/"+wsID+"/files", "", "doc.pdf", "%PDF-1.4 fake bytes"))
	if w.Code != http.StatusCreated {
		t.Fatalf("upload code = %d body=%s", w.Code, w.Body.String())
	}

	get := func(qs string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, newRequestAs(http.MethodGet, "/api/workspaces/"+wsID+"/files/raw?path=doc.pdf"+qs, bob, nil))
		return rec
	}
	check := func(label, qs, want string) {
		rec := get(qs)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: code = %d body=%s", label, rec.Code, rec.Body.String())
		}
		cd := rec.Header().Get("Content-Disposition")
		if !strings.Contains(cd, want) {
			t.Fatalf("%s: Content-Disposition = %q, want %s", label, cd, want)
		}
		if want == "inline" && strings.Contains(cd, "attachment") {
			t.Fatalf("%s: Content-Disposition = %q, still attachment", label, cd)
		}
	}
	check("default is a download", "", "attachment")
	check("inline=1 renders in place", "&inline=1", "inline")
	check("inline=true renders in place", "&inline=true", "inline")
	check("inline=0 stays a download", "&inline=0", "attachment")

	// The switch changes only the disposition, never the bytes.
	rec := get("&inline=1")
	if got := rec.Body.String(); got != "%PDF-1.4 fake bytes" {
		t.Fatalf("inline body = %q, want the uploaded bytes", got)
	}
}
