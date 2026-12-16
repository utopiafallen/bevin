package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestChatAttachmentPersistence pins the IMAGE PERSISTENCE contract end to
// end under the image-path standard: a send with an image + a shared
// location lands the image in the active workspace's attachments/ dir (the
// base64 fallback's landing — the exact bytes), the history endpoint
// returns the P20 attachments (the image as the POINTER row — its served
// URL is the workspace's raw file endpoint — and the location), the raw
// endpoint serves the file (scoped to the owning user), and a conversation
// delete does NOT take the file (it is the workspace's, not the
// conversation's). The marker text in the persisted user row names the
// image by its path (the model-wire contract).
func TestChatAttachmentPersistence(t *testing.T) {
	a, _, _, _, _ := visionAuxApp(t)

	mkConv := func() string {
		t.Helper()
		w := httptest.NewRecorder()
		a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/conversations", "tok-bob", map[string]string{"title": "t"}))
		if w.Code != http.StatusOK {
			t.Fatalf("create code = %d body=%s", w.Code, w.Body.String())
		}
		var res map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		return res["id"].(string)
	}

	// 1. Send text + one image + a shared location.
	convID := mkConv()
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/conversations/"+convID+"/messages/stream", "tok-bob",
		map[string]any{
			"message": "what is this?",
			"images":  []any{pngImageMap()},
			"location": map[string]any{
				"lat": 47.6062, "lon": -122.3321, "accuracy_m": 12.0,
			},
		}))
	if w.Code != http.StatusOK {
		t.Fatalf("stream code = %d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "event: done") {
		t.Fatalf("stream missing done: %.400s", w.Body.String())
	}

	// 2. The history endpoint returns the user row WITH its P20
	// attachments (the image — served URL + metadata — and the location —
	// its payload is the record).
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+convID+"/messages", "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("messages code = %d body=%s", w.Code, w.Body.String())
	}
	var hist struct {
		Messages []struct {
			Role        string `json:"role"`
			Content     string `json:"content"`
			Attachments []struct {
				ID          int64  `json:"id"`
				Kind        string `json:"kind"`
				Ord         int    `json:"ord"`
				Name        string `json:"name"`
				Mime        string `json:"mime"`
				Size        int64  `json:"size"`
				SHA256      string `json:"sha256"`
				WorkspaceID string `json:"workspace_id"`
				URL         string `json:"url"`
				Payload     string `json:"payload"`
			} `json:"attachments"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &hist); err != nil {
		t.Fatalf("messages body: %v", err)
	}
	// The first display row is the user's (the image's image_analyze call
	// adds an assistant tool-call row + the final reply row).
	if len(hist.Messages) < 2 || hist.Messages[0].Role != "user" {
		t.Fatalf("messages = %+v, want the user row first", hist.Messages)
	}
	// The marker contract is intact (the model-facing form): the image
	// named by its path, the location marker line.
	if !strings.Contains(hist.Messages[0].Content, "(1 image: ") || !strings.Contains(hist.Messages[0].Content, "cat.png") {
		t.Fatalf("user row = %q, want the path marker", hist.Messages[0].Content)
	}
	if !strings.Contains(hist.Messages[0].Content, "[location shared: 47.60620, -122.33210 (accuracy ±12 m)]") {
		t.Fatalf("user row = %q, want the location marker line", hist.Messages[0].Content)
	}
	atts := hist.Messages[0].Attachments
	if len(atts) != 2 {
		t.Fatalf("attachments = %+v, want 2 (image + location)", atts)
	}
	var img, loc *struct {
		ID          int64  `json:"id"`
		Kind        string `json:"kind"`
		Ord         int    `json:"ord"`
		Name        string `json:"name"`
		Mime        string `json:"mime"`
		Size        int64  `json:"size"`
		SHA256      string `json:"sha256"`
		WorkspaceID string `json:"workspace_id"`
		URL         string `json:"url"`
		Payload     string `json:"payload"`
	}
	for i := range atts {
		switch atts[i].Kind {
		case "image":
			img = &atts[i]
		case "location":
			loc = &atts[i]
		}
	}
	if img == nil || loc == nil {
		t.Fatalf("want one image + one location attachment: %+v", atts)
	}
	if img.Name != "cat.png" || img.Mime != "image/png" || img.Size != int64(len(pngAttachment)) {
		t.Fatalf("image metadata = %+v", img)
	}
	// The POINTER row: its served URL is the workspace's raw file
	// endpoint (the file is the workspace's, addressed by its
	// workspace-relative path).
	us, err := a.ag.UserStoreFor("bob")
	if err != nil {
		t.Fatal(err)
	}
	wss, err := us.ListWorkspaces()
	if err != nil || len(wss) != 1 {
		t.Fatalf("bob's workspaces = %d (%v), want exactly the seeded one", len(wss), err)
	}
	if img.WorkspaceID != wss[0].ID {
		t.Fatalf("image workspace_id = %q, want %q (the pointer form)", img.WorkspaceID, wss[0].ID)
	}
	// The query value is URL-escaped (the endpoint decodes it; the same
	// form the web UI's encodeURIComponent builds for workspace files).
	if want := "/api/workspaces/" + wss[0].ID + "/files/raw?path=" + url.QueryEscape("attachments/cat.png"); img.URL != want {
		t.Fatalf("image url = %q, want %q", img.URL, want)
	}
	var lp struct {
		Lat       float64 `json:"lat"`
		Lon       float64 `json:"lon"`
		AccuracyM float64 `json:"accuracy_m"`
	}
	if err := json.Unmarshal([]byte(loc.Payload), &lp); err != nil {
		t.Fatalf("location payload: %v (%q)", err, loc.Payload)
	}
	if lp.Lat != 47.6062 || lp.Lon != -122.3321 || lp.AccuracyM != 12.0 {
		t.Fatalf("location payload = %+v", lp)
	}

	// 3. The pointer row's URL (the workspace's raw file endpoint)
	// serves the file (the exact bytes, the extension's mime type).
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, img.URL, "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("attachment code = %d body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("content-type = %q, want image/png", ct)
	}
	if !bytes.Equal(w.Body.Bytes(), pngAttachment) {
		t.Fatalf("served bytes = %x, want %x", w.Body.Bytes(), pngAttachment)
	}

	// 4. Scoping: the conversation-scoped attachment endpoint still
	// scopes each row to its conversation (a pointer row's id from
	// another conversation is a 404), and the workspace raw URL is
	// scoped to its OWNER (carol's store has no such workspace).
	otherID := mkConv()
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+otherID+fmt.Sprintf("/attachments/%d", img.ID), "tok-bob", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("another conversation's path code = %d, want 404", w.Code)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/nope/attachments/1", "tok-bob", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown conversation code = %d, want 404", w.Code)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+convID+"/attachments/999999", "tok-bob", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown attachment id code = %d, want 404", w.Code)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+convID+"/attachments/notanumber", "tok-bob", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("non-numeric attachment id code = %d, want 400", w.Code)
	}
	// Another user's session cannot reach bob's attachment (the per-user
	// store scoping: carol's store simply has no such conversation).
	if _, err := a.srv.CreateUser("carol", "Carol", "user"); err != nil {
		t.Fatal(err)
	}
	if err := a.srv.CreateSession("tok-carol", "carol", time.Hour, "test"); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, img.URL, "tok-carol", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("another user's session code = %d, want 404 (the conversation is not in carol's store)", w.Code)
	}

	// 5. The file lives in the WORKSPACE's attachments dir (the upload's
	// landing — the exact bytes), and NO byte copy exists in the
	// conversation's attachments dir (the pointer row points, it does
	// not copy).
	wsFile := filepath.Join(wss[0].FolderPath, "attachments", "cat.png")
	data, err := os.ReadFile(wsFile)
	if err != nil {
		t.Fatalf("workspace file missing: %v", err)
	}
	if !bytes.Equal(data, pngAttachment) {
		t.Fatalf("workspace file bytes = %x, want %x", data, pngAttachment)
	}
	convDir := filepath.Join(a.dataDir, "users", "bob", "attachments", convID)
	if _, err := os.Stat(convDir); !os.IsNotExist(err) {
		t.Fatalf("a pointer image must not copy bytes into the conversation's attachments dir (stat err = %v)", err)
	}

	// 6. The conversation delete does NOT take the file (it is the
	// workspace's — the user's upload, addressable from any conversation
	// that references it); the rows go with the conversation via the
	// cascade (the history 404s).
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodDelete, "/api/conversations/"+convID, "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("delete code = %d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(wsFile); err != nil {
		t.Fatalf("the workspace file must survive the conversation delete: %v", err)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+convID+"/messages", "tok-bob", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("messages after delete code = %d, want 404", w.Code)
	}
}

// TestChatLocationOnlySend pins the location half of the contract in
// isolation: a location-only send (no text, no images) persists the marker
// row + a P20 location row, and the history endpoint returns it.
func TestChatLocationOnlySend(t *testing.T) {
	a, _, _, _, _ := visionAuxApp(t)

	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/conversations", "tok-bob", map[string]string{"title": "t"}))
	if w.Code != http.StatusOK {
		t.Fatalf("create code = %d", w.Code)
	}
	var res map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	convID := res["id"].(string)

	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/conversations/"+convID+"/messages/stream", "tok-bob",
		map[string]any{
			"location": map[string]any{"lat": 1.5, "lon": 2.25, "accuracy_m": 0},
		}))
	if w.Code != http.StatusOK {
		t.Fatalf("stream code = %d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "event: done") {
		t.Fatalf("stream missing done: %.400s", w.Body.String())
	}

	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+convID+"/messages", "tok-bob", nil))
	var hist struct {
		Messages []struct {
			Role        string `json:"role"`
			Content     string `json:"content"`
			Attachments []struct {
				Kind    string `json:"kind"`
				Payload string `json:"payload"`
			} `json:"attachments"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &hist); err != nil {
		t.Fatalf("messages body: %v", err)
	}
	if len(hist.Messages) == 0 || hist.Messages[0].Role != "user" {
		t.Fatalf("messages = %+v", hist.Messages)
	}
	if hist.Messages[0].Content != "[location shared: 1.50000, 2.25000]" {
		t.Fatalf("user row = %q, want the location-only marker", hist.Messages[0].Content)
	}
	atts := hist.Messages[0].Attachments
	if len(atts) != 1 || atts[0].Kind != "location" {
		t.Fatalf("attachments = %+v, want one location row", atts)
	}
	var lp struct {
		Lat float64 `json:"lat"`
		Lon float64 `json:"lon"`
	}
	if err := json.Unmarshal([]byte(atts[0].Payload), &lp); err != nil || lp.Lat != 1.5 || lp.Lon != 2.25 {
		t.Fatalf("location payload = %q (%v)", atts[0].Payload, err)
	}
}
