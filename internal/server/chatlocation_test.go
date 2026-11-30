package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestChatLocationSharing — the chat API's location-sharing contract (the
// CHAT LOCATION SHARING section): a location-only send is accepted and the
// persisted user row is the marker (the coordinates ride the transcript);
// a text+location send persists the text with the marker appended; and the
// rejection matrix (out-of-range coordinates, an implausible accuracy, and
// a fully blank send) refuses BEFORE the turn (nothing persisted).
func TestChatLocationSharing(t *testing.T) {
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

	// 1. Location-only: accepted; the persisted user row is the marker.
	convID := mkConv()
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/conversations/"+convID+"/messages/stream", "tok-bob",
		map[string]any{"message": "", "location": map[string]any{"lat": 47.60621, "lon": -122.33214, "accuracy_m": 12}}))
	if w.Code != http.StatusOK {
		t.Fatalf("location-only stream code = %d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "event: done") {
		t.Fatalf("stream missing done: %.400s", w.Body.String())
	}
	msgs, err := a.ag.ConversationMessages("bob", convID)
	if err != nil {
		t.Fatalf("ConversationMessages: %v", err)
	}
	var userText string
	for _, m := range msgs {
		if m.Role == "user" {
			userText = m.Content
		}
	}
	if userText != "[location shared: 47.60621, -122.33214 (accuracy ±12 m)]" {
		t.Fatalf("persisted user row = %q, want the location marker", userText)
	}

	// 2. Text + location: text on top, marker appended.
	convID2 := mkConv()
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/conversations/"+convID2+"/messages/stream", "tok-bob",
		map[string]any{"message": "what's around me?", "location": map[string]any{"lat": 48.8566, "lon": 2.3522}}))
	if w.Code != http.StatusOK {
		t.Fatalf("text+location stream code = %d body=%s", w.Code, w.Body.String())
	}
	msgs, err = a.ag.ConversationMessages("bob", convID2)
	if err != nil {
		t.Fatalf("ConversationMessages: %v", err)
	}
	for _, m := range msgs {
		if m.Role == "user" {
			userText = m.Content
		}
	}
	if userText != "what's around me?\n[location shared: 48.85660, 2.35220]" {
		t.Fatalf("persisted user row = %q, want text + appended marker", userText)
	}

	// 3. Rejection matrix: nothing runs, nothing persists.
	reject := func(name string, body map[string]any, wantBody string) {
		t.Helper()
		c := mkConv()
		w := httptest.NewRecorder()
		a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/conversations/"+c+"/messages/stream", "tok-bob", body))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: code = %d, want 400 (body=%s)", name, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), wantBody) {
			t.Fatalf("%s: body = %s, want it containing %q", name, w.Body.String(), wantBody)
		}
		msgs, err := a.ag.ConversationMessages("bob", c)
		if err != nil {
			t.Fatalf("%s: ConversationMessages: %v", name, err)
		}
		if len(msgs) != 0 {
			t.Fatalf("%s: a rejected send persisted %d rows, want 0", name, len(msgs))
		}
	}
	reject("lat out of range", map[string]any{"message": "hi", "location": map[string]any{"lat": 91, "lon": 0}}, "out of range")
	reject("lon out of range", map[string]any{"message": "hi", "location": map[string]any{"lat": 0, "lon": -181}}, "out of range")
	reject("implausible accuracy", map[string]any{"message": "hi", "location": map[string]any{"lat": 1, "lon": 1, "accuracy_m": 1e6}}, "implausible")
	reject("negative accuracy", map[string]any{"message": "hi", "location": map[string]any{"lat": 1, "lon": 1, "accuracy_m": -5}}, "implausible")
	reject("fully blank send", map[string]any{}, "a message, an image attachment, or a location is required")
}
