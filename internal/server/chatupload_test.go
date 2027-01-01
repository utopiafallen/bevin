package server

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestChatAttachmentUpload — the chat upload endpoint's contract (the
// image-path standard's stage 0): owner-scoped (a foreign user's
// conversation is a 404, the messages route's scoping), the destination
// fixed (no client path, no traversal — a hostile file name lands
// sanitized under attachments/), the chat caps (the 64 MiB per-image
// limit is a 413; non-image bytes a 400 even under an image extension),
// the collision suffix (a second same-name upload never replaces the
// first), and the response as NAME AUTHORITY (the workspace-relative
// path + the user-environment spelling, the file on disk exactly where
// the marker points). The default-workspace scenario pins the
// always-active invariant: an unpointed conversation's upload lands in
// the seeded bevin workspace.
func TestChatAttachmentUpload(t *testing.T) {
	a, cfg, srv, _, _ := visionAuxApp(t)

	mkConv := func(tok string) string {
		t.Helper()
		w := httptest.NewRecorder()
		a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/conversations", tok, map[string]string{"title": "t"}))
		if w.Code != http.StatusOK {
			t.Fatalf("create conversation code = %d body=%s", w.Code, w.Body.String())
		}
		var res map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		return res["id"].(string)
	}

	upload := func(tok, convID, name string, data []byte) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/api/conversations/"+convID+"/attachments", &buf)
		r.Header.Set("Content-Type", mw.FormDataContentType())
		r.AddCookie(&http.Cookie{Name: "bevin_session", Value: tok})
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return w
	}

	var attResp struct {
		File struct {
			Name     string `json:"name"`
			Path     string `json:"path"`
			UserPath string `json:"user_path"`
			Size     int64  `json:"size"`
			Mime     string `json:"mime"`
		} `json:"file"`
	}

	// 1. Explicit workspace: the upload lands in the pointed workspace's
	// attachments/ dir; the response is the name authority.
	wsW := httptest.NewRecorder()
	a.ServeHTTP(wsW, newRequestAs(http.MethodPost, "/api/workspaces", "tok-bob", map[string]string{"title": "w"}))
	if wsW.Code != http.StatusCreated {
		t.Fatalf("create workspace code = %d body=%s", wsW.Code, wsW.Body.String())
	}
	var wsRes struct {
		Workspace struct {
			ID string `json:"id"`
		} `json:"workspace"`
	}
	_ = json.Unmarshal(wsW.Body.Bytes(), &wsRes)
	wsID := wsRes.Workspace.ID
	if wsID == "" {
		t.Fatal("no workspace id in the create response")
	}
	convID := mkConv("tok-bob")
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPatch, "/api/conversations/"+convID, "tok-bob", map[string]string{"workspace_id": wsID}))
	if w.Code != http.StatusOK {
		t.Fatalf("point conversation code = %d body=%s", w.Code, w.Body.String())
	}

	w = upload("tok-bob", convID, "photo.png", pngAttachment)
	if w.Code != http.StatusCreated {
		t.Fatalf("upload code = %d body=%s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &attResp); err != nil {
		t.Fatalf("upload response: %v (%s)", err, w.Body.String())
	}
	if attResp.File.Name != "photo.png" || attResp.File.Path != "attachments/photo.png" {
		t.Fatalf("response file = %+v, want the original name + the attachments/ path", attResp.File)
	}
	if !filepath.IsAbs(attResp.File.UserPath) || !strings.HasSuffix(filepath.ToSlash(attResp.File.UserPath), filepath.ToSlash("attachments/photo.png")) {
		t.Fatalf("user_path = %q, want the absolute user-environment spelling under attachments/", attResp.File.UserPath)
	}
	if attResp.File.Size != int64(len(pngAttachment)) {
		t.Fatalf("size = %d, want %d", attResp.File.Size, len(pngAttachment))
	}
	disk := filepath.Join(a.dataDir, "users", "bob", "workspaces", wsID, "attachments", "photo.png")
	got, err := os.ReadFile(disk)
	if err != nil {
		t.Fatalf("file on disk: %v", err)
	}
	if !bytes.Equal(got, pngAttachment) {
		t.Fatal("the on-disk bytes differ from the upload")
	}

	// 2. Collision suffix: the second same-name upload gets a suffix and
	// the first file stays untouched (a chat upload never replaces).
	w = upload("tok-bob", convID, "photo.png", []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 9, 9})
	if w.Code != http.StatusCreated {
		t.Fatalf("collision upload code = %d body=%s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &attResp)
	if attResp.File.Name != "photo-1.png" || attResp.File.Path != "attachments/photo-1.png" {
		t.Fatalf("collision response file = %+v, want photo-1.png", attResp.File)
	}
	again, _ := os.ReadFile(disk)
	if !bytes.Equal(again, pngAttachment) {
		t.Fatal("the first upload was replaced by the collision")
	}

	// 3. Traversal: a hostile file name lands sanitized under
	// attachments/ — nothing escapes the workspace.
	w = upload("tok-bob", convID, `..\..\evil.png`, pngAttachment)
	if w.Code != http.StatusCreated {
		t.Fatalf("traversal upload code = %d body=%s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &attResp)
	if attResp.File.Name != "evil.png" || attResp.File.Path != "attachments/evil.png" {
		t.Fatalf("traversal response file = %+v, want evil.png under attachments/", attResp.File)
	}
	for _, esc := range []string{
		filepath.Join(a.dataDir, "users", "bob", "workspaces", wsID, "..", "evil.png"),
		filepath.Join(a.dataDir, "users", "bob", "evil.png"),
	} {
		if _, err := os.Stat(filepath.Clean(esc)); err == nil {
			t.Fatalf("an escape file exists at %s", esc)
		}
	}

	// 4. The caps and the kind: over the 64 MiB limit is a 413, non-image
	// bytes a 400 (even under an image extension — the sniff decides),
	// and an extension outside the chat allowlist a 400.
	over := make([]byte, maxImageBytes+1)
	w = upload("tok-bob", convID, "big.png", over)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-limit code = %d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(a.dataDir, "users", "bob", "workspaces", wsID, "attachments", "big.png")); !os.IsNotExist(err) {
		t.Fatal("the over-limit upload wrote a file")
	}
	w = upload("tok-bob", convID, "notes.png", []byte("plain text, no image magic here"))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "not an image") {
		t.Fatalf("non-image bytes code = %d body=%s", w.Code, w.Body.String())
	}
	w = upload("tok-bob", convID, "notes.bin", pngAttachment)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "unsupported file type") {
		t.Fatalf("unsupported extension code = %d body=%s", w.Code, w.Body.String())
	}

	// 5. Owner scoping: a foreign user's conversation is a 404 (the
	// per-handle store — the messages route's scoping).
	if _, err := srv.CreateUser("carol", "Carol", "user"); err != nil {
		t.Fatal(err)
	}
	if err := srv.CreateSession("tok-carol", "carol", time.Hour, "test"); err != nil {
		t.Fatal(err)
	}
	w = upload("tok-carol", convID, "photo.png", pngAttachment)
	if w.Code != http.StatusNotFound {
		t.Fatalf("foreign upload code = %d body=%s", w.Code, w.Body.String())
	}

	// 6. The default: an UNPOINTED conversation's upload lands in the
	// seeded bevin workspace (the always-active invariant — the
	// "no workspace" state is gone).
	conv2 := mkConv("tok-bob")
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+conv2, "tok-bob", nil))
	var convRes struct {
		Conversation struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"conversation"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &convRes)
	defWS := convRes.Conversation.WorkspaceID
	if defWS == "" {
		t.Fatal("the unpointed conversation has no active workspace (the always-active default is missing)")
	}
	wsListW := httptest.NewRecorder()
	a.ServeHTTP(wsListW, newRequestAs(http.MethodGet, "/api/workspaces", "tok-bob", nil))
	var wsListRes struct {
		Workspaces []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"workspaces"`
	}
	_ = json.Unmarshal(wsListW.Body.Bytes(), &wsListRes)
	wsList := wsListRes.Workspaces
	titles := map[string]string{}
	for _, x := range wsList {
		titles[x.ID] = x.Title
	}
	if titles[defWS] != "bevin" {
		t.Fatalf("the default workspace %s is %q, want the seeded bevin workspace", defWS, titles[defWS])
	}
	w = upload("tok-bob", conv2, "default.png", pngAttachment)
	if w.Code != http.StatusCreated {
		t.Fatalf("default upload code = %d body=%s", w.Code, w.Body.String())
	}
	defDisk := filepath.Join(a.dataDir, "users", "bob", "workspaces", defWS, "attachments", "default.png")
	if _, err := os.Stat(defDisk); err != nil {
		t.Fatalf("the default upload did not land in the bevin workspace: %v", err)
	}

	// 7. General files use the same destination and name authority, with
	// streaming metadata (a text document and a binary document both land).
	for _, tc := range []struct {
		name string
		data []byte
		mime string
	}{
		{"notes.txt", []byte("hello workspace"), "text/plain"},
		{"report.pdf", []byte("%PDF-1.4 fake bytes"), "application/pdf"},
	} {
		w = upload("tok-bob", convID, tc.name, tc.data)
		if w.Code != http.StatusCreated {
			t.Fatalf("general upload %s code = %d body=%s", tc.name, w.Code, w.Body.String())
		}
		_ = json.Unmarshal(w.Body.Bytes(), &attResp)
		if attResp.File.Name != tc.name || attResp.File.Path != "attachments/"+tc.name || !strings.HasPrefix(attResp.File.Mime, tc.mime) {
			t.Fatalf("general upload %s response = %+v, want name/path/%s", tc.name, attResp.File, tc.mime)
		}
		got, err := os.ReadFile(filepath.Join(a.dataDir, "users", "bob", "workspaces", wsID, "attachments", tc.name))
		if err != nil || !bytes.Equal(got, tc.data) {
			t.Fatalf("general upload %s disk bytes = %q, err=%v", tc.name, got, err)
		}
	}

	// 8. Empty general files are rejected without leaving a temp file.
	w = upload("tok-bob", convID, "empty.txt", nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "empty") {
		t.Fatalf("empty general upload code = %d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(a.dataDir, "users", "bob", "workspaces", wsID, "attachments", "empty.txt.upload")); !os.IsNotExist(err) {
		t.Fatal("the empty upload left a temp file")
	}

	// 9. The general per-file cap is enforced mid-stream and removes the
	// partial file (the test shrinks the shared workspace-upload cap).
	oldMax := wsMaxUploadBytes
	wsMaxUploadBytes = 8
	defer func() { wsMaxUploadBytes = oldMax }()
	w = upload("tok-bob", convID, "big.txt", []byte("123456789"))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-limit general upload code = %d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(a.dataDir, "users", "bob", "workspaces", wsID, "attachments", "big.txt.upload")); !os.IsNotExist(err) {
		t.Fatal("the over-limit general upload left a temp file")
	}
	wsMaxUploadBytes = oldMax

	// 10. The workspace budget is also enforced mid-stream: four bytes of
	// headroom let a larger general upload start, then stop it with a 413.
	_, currentTotal, err := walkWorkspace(filepath.Join(a.dataDir, "users", "bob", "workspaces", wsID))
	if err != nil {
		t.Fatal(err)
	}
	oldWorkspaceMax := cfg.MaxWorkspaceSize
	cfg.MaxWorkspaceSize = currentTotal + 4
	defer func() { cfg.MaxWorkspaceSize = oldWorkspaceMax }()
	w = upload("tok-bob", convID, "budget.txt", []byte("12345678"))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-budget general upload code = %d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(a.dataDir, "users", "bob", "workspaces", wsID, "attachments", "budget.txt.upload")); !os.IsNotExist(err) {
		t.Fatal("the over-budget general upload left a temp file")
	}
	cfg.MaxWorkspaceSize = oldWorkspaceMax
}
