package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWorkspaceFilePreviewRender — the markdown preview endpoint:
// the workspace file browser opens .md files as an <iframe> pointing
// here, and the endpoint renders a STATIC document (goldmark, the
// same renderer as agent mail HTML: GFM tables/task lists, raw HTML
// escaped by default). The chat client's BevinMD is streaming-only
// and deliberately absent from the static surface.
func TestWorkspaceFilePreviewRender(t *testing.T) {
	a, _, _ := twoModelApp(t)
	bob := "tok-bob"

	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/workspaces", bob, map[string]string{"title": "PreviewRender"}))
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

	upload := func(name, content string) {
		t.Helper()
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, uploadRequest("/api/workspaces/"+wsID+"/files", "", name, content))
		if rec.Code != http.StatusCreated {
			t.Fatalf("upload %s: code = %d body=%s", name, rec.Code, rec.Body.String())
		}
	}
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, newRequestAs(http.MethodGet, "/api/workspaces/"+wsID+"/files/preview?path="+path, bob, nil))
		return rec
	}

	// previewDoc covers every GFM feature the renderer must show,
	// plus a raw <script> tag that must come out escaped (static by
	// construction — a live script in the output is a security bug).
	doc := "# Preview Doc\n\n" +
		"| col a | col b |\n|---|---|\n| 1 | 2 |\n\n" +
		"- [ ] open task\n- [x] done task\n\n" +
		"<scr" + "ipt>alert(1)</scr" + "ipt>\n\n" +
		"![the image](https://example.com/pic.png)\n\n" +
		"```\nfn main() {}\n```\n"

	t.Run("markdown_renders_static_document", func(t *testing.T) {
		upload("doc.md", doc)
		rec := get("doc.md")
		if rec.Code != http.StatusOK {
			t.Fatalf("code = %d body=%s", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("content-type = %q, want text/html", ct)
		}
		if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "inline") {
			t.Errorf("content-disposition = %q, want inline", cd)
		}
		body := rec.Body.String()
		for _, want := range []string{
			"<!doctype",
			"<h1",
			"Preview Doc",
			"<table",
			"type=\"checkbox\"",
			"<img",
			"pic.png",
			"<!-- raw HTML omitted -->", // goldmark's default: raw HTML is dropped, not escaped
		} {
			if !strings.Contains(body, want) {
				t.Errorf("rendered document missing %q", want)
			}
		}
		if strings.Contains(body, "<scr"+"ipt>alert") {
			t.Error("raw script tag survived rendering unescaped")
		}
	})

	t.Run("markdown_extension_accepted", func(t *testing.T) {
		upload("note.markdown", "# Alt\n\nhi\n")
		rec := get("note.markdown")
		if rec.Code != http.StatusOK {
			t.Fatalf("code = %d body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "<h1") {
			t.Error("expected a rendered heading")
		}
	})

	t.Run("non_markdown_refused", func(t *testing.T) {
		upload("readme.txt", "# not markdown\n")
		rec := get("readme.txt")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("code = %d, want 400", rec.Code)
		}
	})

	t.Run("oversize_refused", func(t *testing.T) {
		upload("big.md", strings.Repeat("x", (1<<20)+1))
		rec := get("big.md")
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("code = %d, want 413", rec.Code)
		}
	})

	t.Run("missing_file_not_found", func(t *testing.T) {
		rec := get("nope.md")
		if rec.Code != http.StatusNotFound {
			t.Errorf("code = %d, want 404", rec.Code)
		}
	})

	t.Run("traversal_refused", func(t *testing.T) {
		rec := get("..%2F..%2Fsecret.md")
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
			t.Errorf("code = %d, want 400/404", rec.Code)
		}
	})
}
