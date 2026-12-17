package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/store"
)

// TestQueueTokenDeleteEndpoint is the HTTP half of the row-identity
// contract: DELETE /api/conversations/{id}/queue/token/{token} removes
// the queued row the client named — the UNCONFIRMED send's ✕ (the
// client holds only the token it generated, never the queue id). The
// list endpoint carries the token back (the re-render keeps the
// identity); a token that names nothing still queued is a 404 the
// client treats as "nothing to remove server-side".
func TestQueueTokenDeleteEndpoint(t *testing.T) {
	a, _, _ := twoModelApp(t)

	mkConv := func(title string) string {
		t.Helper()
		w := httptest.NewRecorder()
		a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/conversations", "tok-bob", map[string]string{"title": title}))
		if w.Code != http.StatusOK {
			t.Fatalf("create %q code = %d body=%s", title, w.Code, w.Body.String())
		}
		var res map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		return res["id"].(string)
	}
	c := mkConv("token delete")

	us, err := a.ag.UserStoreFor("bob")
	if err != nil {
		t.Fatalf("UserStoreFor: %v", err)
	}
	q, err := us.EnqueueUserMessage(c, "unconfirmed send", nil, nil, "tok-123")
	if err != nil {
		t.Fatalf("EnqueueUserMessage: %v", err)
	}

	getQueue := func() string {
		t.Helper()
		w := httptest.NewRecorder()
		a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+c+"/queue", "tok-bob", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("queue list code = %d body=%s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	// The list carries the token (the client's re-render keeps identity).
	if body := getQueue(); !strings.Contains(body, "tok-123") || !strings.Contains(body, "unconfirmed send") {
		t.Fatalf("the queue list must carry the row with its token: %s", body)
	}

	// Delete by token: 200, the queue is empty.
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodDelete, "/api/conversations/"+c+"/queue/token/tok-123", "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("delete by token code = %d body=%s", w.Code, w.Body.String())
	}
	if body := getQueue(); strings.Contains(body, "unconfirmed send") {
		t.Fatalf("the row must be out of the queue after the token delete: %s", body)
	}

	// The row is a canceled lifecycle record (not dropped from the table).
	row, err := us.GetQueuedUserMessage(q.ID)
	if err != nil {
		t.Fatalf("GetQueuedUserMessage: %v", err)
	}
	if row == nil || row.State != store.QueuedUserCanceled {
		t.Fatalf("the token delete must mark the row canceled: %+v", row)
	}

	// The same token again: 404 (nothing still queued — the client's
	// remove is best-effort, it treats the 404 as "nothing to remove").
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodDelete, "/api/conversations/"+c+"/queue/token/tok-123", "tok-bob", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("a second delete of the same token = 404, got %d body=%s", w.Code, w.Body.String())
	}
	// An unknown token (the send never reached the server): 404.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodDelete, "/api/conversations/"+c+"/queue/token/nope", "tok-bob", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("an unknown token = 404, got %d body=%s", w.Code, w.Body.String())
	}
}
