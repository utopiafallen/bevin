package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/serverlog"
)

// TestAdminTimingEndpoint — the Overview card reads the current log
// file's perf lines through the admin API. Write two turns, then
// assert the aggregates and the recent-turn ordering.
func TestAdminTimingEndpoint(t *testing.T) {
	a, _ := testApp(t, config.Email{})
	h, err := serverlog.Open(a.dataDir)
	if err != nil {
		t.Fatalf("serverlog.Open: %v", err)
	}
	defer h.Close()
	serverlog.Perf("turn.scheduled", "handle", "u1", "conv", "c1", "model", "m1", "total_ms", 1000, "lock_wait_ms", 0, "queue_wait_ms", 100, "run_ms", 900, "status", "ok")
	serverlog.Perf("turn.done", "handle", "u1", "conv", "c1", "model", "m1", "total_ms", 1000, "first_delta_ms", 300, "model_ms", 800, "tool_ms", 50, "compact_ms", 10, "status", "ok")
	serverlog.Perf("turn.scheduled", "handle", "u2", "conv", "c2", "model", "m1", "total_ms", 3000, "lock_wait_ms", 0, "queue_wait_ms", 2000, "run_ms", 1000, "status", "ok")
	serverlog.Perf("turn.done", "handle", "u2", "conv", "c2", "model", "m1", "total_ms", 3000, "first_delta_ms", 900, "model_ms", 2500, "tool_ms", 400, "compact_ms", 0, "status", "ok")

	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequest(http.MethodGet, "/admin/api/timing", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/timing = %d, want 200: %s", w.Code, w.Body.String())
	}
	var sum struct {
		Turns int `json:"turns"`
		Total struct {
			Count int   `json:"count"`
			Avg   int64 `json:"avg"`
			P95   int64 `json:"p95"`
			Max   int64 `json:"max"`
		} `json:"total_ms"`
		QueueWait struct {
			Avg int64 `json:"avg"`
		} `json:"queue_wait_ms"`
		Recent []struct {
			Conv string `json:"conv"`
		} `json:"recent"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Turns != 2 || sum.Total.Avg != 2000 || sum.Total.P95 != 3000 || sum.QueueWait.Avg != 1050 {
		t.Fatalf("summary = %+v, want 2 turns, total avg 2000 p95 3000, queue avg 1050", sum)
	}
	if len(sum.Recent) != 2 || sum.Recent[0].Conv != "c2" {
		t.Fatalf("recent = %+v, want c2 first (newest)", sum.Recent)
	}
}
