package server

import (
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/serverlog"
)

// TestAdminLogsEndpoints — the log viewer reads through the real
// serverlog package: Open a startup file in the test App's data dir,
// write a perf + a plain line, then list and tail through the admin
// API as the admin session. A traversal name is refused.
func TestAdminLogsEndpoints(t *testing.T) {
	a, _ := testApp(t, config.Email{})
	h, err := serverlog.Open(a.dataDir)
	if err != nil {
		t.Fatalf("serverlog.Open: %v", err)
	}
	defer h.Close()
	serverlog.Perf("turn.done", "handle", "u1", "conv", "c1", "total_ms", 12, "status", "ok")
	log.Print("bevin: turn c1 queue-migrated a → b (queued 1s, routed false)")

	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequest(http.MethodGet, "/admin/api/logs", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/logs = %d, want 200: %s", w.Code, w.Body.String())
	}
	var list struct {
		Current *struct {
			Name string `json:"name"`
		} `json:"current"`
		Files []struct {
			Name string `json:"name"`
		} `json:"files"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Current == nil || list.Current.Name != filepath.Base(h.Path) {
		t.Fatalf("current = %+v, want the open file %s", list.Current, h.Path)
	}
	if len(list.Files) != 1 || list.Files[0].Name != filepath.Base(h.Path) {
		t.Fatalf("files = %+v, want just the startup file", list.Files)
	}

	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequest(http.MethodGet, "/admin/api/logs/"+filepath.Base(h.Path)+"?lines=10", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET tail = %d, want 200: %s", w.Code, w.Body.String())
	}
	var tail struct {
		Lines []struct {
			Category string `json:"category"`
			Text     string `json:"line"`
		} `json:"lines"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &tail); err != nil {
		t.Fatal(err)
	}
	var sawPerf, sawTurn bool
	for _, l := range tail.Lines {
		if l.Category == "perf" && strings.Contains(l.Text, "event=turn.done") {
			sawPerf = true
		}
		if l.Category == "turn" {
			sawTurn = true
		}
	}
	if !sawPerf || !sawTurn {
		t.Fatalf("tail lines = %+v, want a perf and a turn line", tail.Lines)
	}

	// Traversal and foreign names never reach the filesystem.
	for _, path := range []string{"/admin/api/logs/..%2Fserver.db", "/admin/api/logs/server.db"} {
		w = httptest.NewRecorder()
		a.ServeHTTP(w, newRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusBadRequest && w.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 400/404", path, w.Code)
		}
	}
}
