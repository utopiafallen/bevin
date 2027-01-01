package server

import (
	"errors"
	"net/http"
	"os"
	"strconv"

	"github.com/utopiafallen/bevin/internal/serverlog"
)

// The admin log viewer: the retained startup log files (one per
// process start, <dataDir>/logs/bevin-<UTC timestamp>.log) and
// categorized tail reads. The viewer filters client-side on the
// category each line carries (serverlog.CategoryForLine) and on
// free text; the perf lines are structured key=value records
// (serverlog.Perf) so the same files feed data analytics offline.
// Admin-only, like every /admin/api/* endpoint.

// adminLogs lists the retained log files, newest first, and names the
// currently open startup file (null when the process was built by
// hand without serverlog.Open, e.g. in tests).
func (a *App) adminLogs(w http.ResponseWriter, _ *http.Request) {
	var current any
	if h := serverlog.Current(); h != nil {
		if fi, err := os.Stat(h.Path); err == nil {
			current = map[string]any{"name": baseName(h.Path), "started_at": h.Started, "size": fi.Size()}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"current": current,
		"files":   serverlog.List(),
	})
}

// adminLogTail returns the last ?lines= (default 200, max 2000)
// categorized lines of one retained log file. The name is validated
// by serverlog.Tail (bare bevin-*.log only); a missing file is a 404,
// anything else an error.
func (a *App) adminLogTail(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("lines"))
	lines, err := serverlog.Tail(r.PathValue("name"), n)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "log file not found"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": r.PathValue("name"), "lines": lines})
}

func baseName(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' || path[i] == '\\' {
			return path[i+1:]
		}
	}
	return path
}
