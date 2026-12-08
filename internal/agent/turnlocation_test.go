package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/provider"
)

// TestLocationMarker pins the marker text: the web UI's optimistic
// rendering composes the SAME string client-side (the attachedImagesMarker
// byte-exact contract), so a change here must be mirrored in
// web/static/index.html.
func TestLocationMarker(t *testing.T) {
	if got := locationMarker(&TurnLocation{Lat: 47.60621, Lon: -122.33214, AccuracyM: 12}); got != "[location shared: 47.60621, -122.33214 (accuracy ±12 m)]" {
		t.Fatalf("marker = %q", got)
	}
	if got := locationMarker(&TurnLocation{Lat: -33.8688, Lon: 151.2093}); got != "[location shared: -33.86880, 151.20930]" {
		t.Fatalf("marker without accuracy = %q (5 decimals, plain decimal, no ± clause)", got)
	}
}

// TestLocationMessageMarker pins the transcript contract for a shared
// location: the persisted user row carries the marker (the coordinates ARE
// the content — unlike image bytes, nothing is dropped), and the marker is
// exactly what rides the wire to the model. Text stays on the top line (the
// conversation title derives from it); the image marker precedes the
// location marker when both are present.
func TestLocationMessageMarker(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	fp := &scriptedProvider{script: []provider.Result{{Text: "ok"}}}
	a.providers["m1"] = fp

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}

	// 1. Location-only: the persisted row is the marker alone.
	_, _, err = a.Turn(context.Background(), "u1", convID, "", nil, &TurnLocation{Lat: 47.60621, Lon: -122.33214, AccuracyM: 12}, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var userContent string
	for _, m := range msgs {
		if m.Role == roleUser {
			userContent = m.Content
		}
	}
	want1 := "[location shared: 47.60621, -122.33214 (accuracy ±12 m)]"
	if userContent != want1 {
		t.Fatalf("persisted user row = %q, want %q", userContent, want1)
	}
	// The wire carried the marker as the user message.
	sawMarker := false
	for _, m := range fp.allCalls()[0].Messages {
		if m.Role == "user" && strings.Contains(m.Text, "[location shared: 47.60621") {
			sawMarker = true
		}
	}
	if !sawMarker {
		t.Fatalf("the first model call lacks the location marker: %+v", fp.allCalls()[0].Messages)
	}

	// 2. Text + location: text on top, marker appended on its own line.
	_, _, err = a.Turn(context.Background(), "u1", convID, "what's around me?", nil, &TurnLocation{Lat: 48.8566, Lon: 2.3522}, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	msgs, _ = us.ListMessages(convID)
	for _, m := range msgs {
		if m.Role == roleUser && strings.Contains(m.Content, "around") {
			userContent = m.Content
		}
	}
	want2 := "what's around me?\n[location shared: 48.85660, 2.35220]"
	if userContent != want2 {
		t.Fatalf("persisted user row = %q, want %q", userContent, want2)
	}

	// 3. Images + location, no text: the image marker precedes the location
	// marker (the UI mirrors the exact same order).
	_, _, err = a.Turn(context.Background(), "u1", convID, "", []TurnImage{{Name: "a.png", MimeType: "image/png", Data: pngBytes}}, &TurnLocation{Lat: 1, Lon: 2}, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	msgs, _ = us.ListMessages(convID)
	for _, m := range msgs {
		if m.Role == roleUser && strings.Contains(m.Content, "(1 image attached)") {
			userContent = m.Content
		}
	}
	want3 := "(1 image attached)\n[location shared: 1.00000, 2.00000]"
	if userContent != want3 {
		t.Fatalf("persisted user row = %q, want %q", userContent, want3)
	}
}
