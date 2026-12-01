package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestChatAttachmentPersistence pins the IMAGE PERSISTENCE contract end to
// end (the BEVIN NODE section of the design log): a send with an image + a
// shared location stores the image bytes under the user's data dir (the
// per-conversation directory, the exact bytes), the history endpoint
// returns the P20 attachments (with their served URLs), the attachment
// endpoint serves the stored file scoped to the owning conversation, and a
// conversation delete removes the stored files. The marker text in the
// persisted user row is untouched (the model-wire contract).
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
				ID      int64  `json:"id"`
				Kind    string `json:"kind"`
				Ord     int    `json:"ord"`
				Name    string `json:"name"`
				Mime    string `json:"mime"`
				Size    int64  `json:"size"`
				SHA256  string `json:"sha256"`
				URL     string `json:"url"`
				Payload string `json:"payload"`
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
	// The marker contract is intact (the model-facing form).
	if !strings.Contains(hist.Messages[0].Content, "[location shared: 47.60620, -122.33210 (accuracy ±12 m)]") {
		t.Fatalf("user row = %q, want the location marker line", hist.Messages[0].Content)
	}
	atts := hist.Messages[0].Attachments
	if len(atts) != 2 {
		t.Fatalf("attachments = %+v, want 2 (image + location)", atts)
	}
	var img, loc *struct {
		ID      int64  `json:"id"`
		Kind    string `json:"kind"`
		Ord     int    `json:"ord"`
		Name    string `json:"name"`
		Mime    string `json:"mime"`
		Size    int64  `json:"size"`
		SHA256  string `json:"sha256"`
		URL     string `json:"url"`
		Payload string `json:"payload"`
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
	if want := "/api/conversations/" + convID + fmt.Sprintf("/attachments/%d", img.ID); img.URL != want {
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

	// 3. The attachment endpoint serves the stored file (the exact bytes,
	// the stored mime type).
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

	// 4. Scoping: the attachment is reachable only through its own
	// conversation.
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

	// 5. The files live under the user's data dir (the per-conversation
	// directory, named <seq>-<ord>.<ext>).
	convDir := filepath.Join(a.dataDir, "users", "bob", "attachments", convID)
	if _, err := os.Stat(filepath.Join(convDir, "0-1.png")); err != nil {
		t.Fatalf("stored file missing: %v", err)
	}

	// 6. The conversation delete removes the stored files (+ the rows go
	// via the cascade; the history 404s).
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodDelete, "/api/conversations/"+convID, "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("delete code = %d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(convDir); !os.IsNotExist(err) {
		t.Fatalf("attachment dir survived the delete (stat err = %v)", err)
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
