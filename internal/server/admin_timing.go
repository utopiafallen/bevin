package server

import (
	"log"
	"net/http"

	"github.com/utopiafallen/bevin/internal/serverlog"
)

// adminTiming serves the Overview's timing card: phase aggregates
// (avg/p95/max) over the current startup log file's structured perf
// lines, plus the recent turns. The aggregation is read-time over the
// file (serverlog.TimingSummary), so it always matches the Logs
// page. A log read failure is a 500 — the card keeps its last render
// client-side rather than going blank.
func (a *App) adminTiming(w http.ResponseWriter, _ *http.Request) {
	sum, err := serverlog.TimingSummary()
	if err != nil {
		log.Printf("bevin: admin timing: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, sum)
}
