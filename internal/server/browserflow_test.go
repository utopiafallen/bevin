package server

// The browser-flow's HTTP surface (the design log's BROWSER FLOW): the
// history contract (the browser_flow card row is a displayable role, and
// the snapshot's SERVED URL is injected by the API layer — the agent/store
// stay URL-free, the same rule as the attachments) and the dead-flow
// contract (no live flow — a restart settled it — the endpoints 404, and
// the terminal card carries the story).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/agent"
	"github.com/utopiafallen/bevin/internal/config"
)

// flowTestApp wires the flow test's app: a regular user (bob) + a session
// + the agent (the flow coordinator's store access).
func flowTestApp(t *testing.T) (*App, string, *agent.Agent) {
	t.Helper()
	a, srv := testApp(t, config.Email{})
	if _, err := srv.CreateUser("bob", "Bob", "user"); err != nil {
		t.Fatal(err)
	}
	if err := srv.CreateSession("tok-bob", "bob", time.Hour, "test"); err != nil {
		t.Fatal(err)
	}
	cfg := &config.ServerConfig{
		Version: config.ConfigVersion,
		Auth:    config.Auth{Mode: "internal", SessionSecret: "test-secret"},
		DataDir: a.dataDir,
		Models: []config.Model{
			{ID: "m1", Provider: "openai", BaseURL: "http://127.0.0.1:1/v1", ModelID: "m1", DisplayName: "X", MaxContext: 1000, Slots: 1, Enabled: true},
		},
	}
	ag, err := agent.New(cfg, a.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ag.Close() })
	a.ag = ag
	return a, "tok-bob", ag
}

// flowTestConversation creates a conversation for bob (the flow's home).
func flowTestConversation(t *testing.T, a *App, token string) string {
	t.Helper()
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/conversations", token, map[string]string{"title": "bank"}))
	if w.Code != http.StatusOK {
		t.Fatalf("create code = %d body=%s", w.Code, w.Body.String())
	}
	var res map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	return res["id"].(string)
}

// TestBrowserFlowHistoryCard pins the history contract: the browser_flow
// card row (a NEW displayable role) comes back on the messages page, and
// the snapshot's SERVED URL is injected into its payload by the API layer
// (the row stores the flow id, never the URL — the same API-layer rule as
// the attachments).
func TestBrowserFlowHistoryCard(t *testing.T) {
	a, tok, ag := flowTestApp(t)
	convID := flowTestConversation(t, a, tok)

	// The harness persists the card row (the test writes it the same way —
	// through the user store, the card payload text-only).
	us, err := ag.UserStoreFor("bob")
	if err != nil {
		t.Fatal(err)
	}
	card := map[string]string{
		"id": "flow123", "snapshot": "flow123",
		"url": "https://bank.example/login", "title": "Sign in",
		"note":   "the bank login expired — please sign in again",
		"status": "pending", "created_at": "2026-12-02T12:00:00Z",
	}
	content, _ := json.Marshal(card)
	if _, err := us.AppendMessage(convID, "browser_flow", string(content), "", "", nil); err != nil {
		t.Fatal(err)
	}

	// The messages page: the card row is there (a displayable role) and
	// its payload carries the injected snapshot_url.
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+convID+"/messages", tok, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("messages code = %d body=%s", w.Code, w.Body.String())
	}
	var hist struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &hist); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range hist.Messages {
		if m.Role != "browser_flow" {
			continue
		}
		found = true
		var payload map[string]any
		if err := json.Unmarshal([]byte(m.Content), &payload); err != nil {
			t.Fatalf("the card content must be JSON: %v (%s)", err, m.Content)
		}
		want := "/api/conversations/" + convID + "/browser-flows/flow123/snapshot"
		if payload["snapshot_url"] != want {
			t.Fatalf("snapshot_url = %v, want %q (the API layer injects it)", payload["snapshot_url"], want)
		}
		// The payload stays text-only: no pixels, no typed value.
		if payload["url"] != "https://bank.example/login" || payload["status"] != "pending" {
			t.Fatalf("the card payload must keep its text fields: %v", payload)
		}
	}
	if !found {
		t.Fatal("the browser_flow card row is not a displayable role on the messages page")
	}

	// Another user's pull of THIS conversation: 404 (the per-user store
	// scopes it — cross-user isolation, on top of chatGate).
	tokCarol, err := srv2User(t, a, "carol")
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+convID+"/messages", tokCarol, nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("cross-user pull = %d, want 404: %s", w.Code, w.Body.String())
	}
}

// srv2User creates a second regular user (carol) for the cross-user check.
func srv2User(t *testing.T, a *App, handle string) (string, error) {
	t.Helper()
	if _, err := a.srv.CreateUser(handle, handle, "user"); err != nil {
		return "", err
	}
	tok := "tok-" + handle
	if err := a.srv.CreateSession(tok, handle, time.Hour, "test"); err != nil {
		return "", err
	}
	return tok, nil
}

// TestBrowserFlowDeadEndpoints pins the dead-flow contract: with no live
// flow (a restart settled it — the flow's in-memory object is gone), all
// four flow endpoints 404 cleanly. The terminal card (its persisted row)
// carries the story; the client hides the unserveable preview.
func TestBrowserFlowDeadEndpoints(t *testing.T) {
	a, tok, _ := flowTestApp(t)
	convID := flowTestConversation(t, a, tok)

	for _, tc := range []struct {
		method, target string
	}{
		{http.MethodGet, "/api/conversations/" + convID + "/browser-flows/gone/snapshot"},
		{http.MethodGet, "/api/conversations/" + convID + "/browser-flows/gone/stream"},
		{http.MethodPost, "/api/conversations/" + convID + "/browser-flows/gone/input"},
		{http.MethodPost, "/api/conversations/" + convID + "/browser-flows/gone/finish"},
	} {
		body := ""
		if tc.method == http.MethodPost {
			body = `{"action":"complete"}`
		}
		var req *http.Request
		if body != "" {
			req = httptest.NewRequest(tc.method, tc.target, strings.NewReader(body))
		} else {
			req = httptest.NewRequest(tc.method, tc.target, nil)
		}
		req.AddCookie(&http.Cookie{Name: "bevin_session", Value: tok})
		w := httptest.NewRecorder()
		a.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s %s = %d, want 404 (dead flow): %s", tc.method, tc.target, w.Code, w.Body.String())
		}
	}
}
