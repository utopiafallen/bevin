package server

// The audit page's data endpoints (the design log's AUDIT, steps 4-5).
// All read-only, all chatGate (the user's own data; admins are refused
// — their sessions carry no per-user store). No new write APIs (the
// design decision): the remediation actions launch EXISTING endpoints.

import (
	"net/http"
	"strconv"
	"time"

	"github.com/utopiafallen/bevin/internal/auth"
	"github.com/utopiafallen/bevin/internal/store"
)

// getAuditEgress is the audit page's zone 1 data (step 4): the egress
// trail, newest first, with the page's filters (lane, kind,
// conversation, since, limit). The rows are the append-only audit
// trail (store v27 — P26): the client renders the declared rows with a
// visible DECLARED label (the kind is load-bearing — the trail never
// overstates what it actually saw).
func (a *App) getAuditEgress(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	q := r.URL.Query()
	var since time.Time
	if v := q.Get("since"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			since = t
		}
	}
	limit := 0
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	us, err := a.ag.UserStoreFor(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	events, err := us.ListEgressEventsFiltered(store.EgressFilter{
		Lane:   q.Get("lane"),
		Kind:   q.Get("kind"),
		ConvID: q.Get("conversation"),
		Since:  since,
		Limit:  limit,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}
