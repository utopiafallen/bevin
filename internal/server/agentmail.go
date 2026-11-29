package server

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/utopiafallen/bevin/internal/agentmail"
	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/store"
)

// startAgentMailLoop starts the agent-mail control-plane loop (the
// reconciler — stage 1 of agent mail). The sensor tick is 5 seconds (so an
// admin save of the [agent_mail] section is picked up within seconds,
// enabled or disabled, without a restart); the ACTUAL reconcile pass runs
// at most once per configured poll_interval (the provider is not polled
// on every sensor tick). Stage 2/3 (send/receive) will extend this loop.
func (a *App) startAgentMailLoop(ctx context.Context) {
	go func() {
		var last time.Time
		a.maybeReconcileAgentMail(&last) // once on start, don't wait a tick
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.maybeReconcileAgentMail(&last)
			}
		}
	}()
}

// maybeReconcileAgentMail runs a reconcile pass when the section is
// configured AND the configured poll interval has elapsed since the last
// pass (or no pass has run yet). A pass that errored still counts as a
// pass — the poll interval is the retry cadence for a dead provider, not
// the 5-second sensor tick. Single goroutine, no lock.
func (a *App) maybeReconcileAgentMail(last *time.Time) {
	cfg := a.liveCfg().AgentMail
	if !cfg.Configured() {
		return
	}
	interval := time.Duration(cfg.PollIntervalSeconds) * time.Second
	if interval < 5*time.Second {
		interval = 5 * time.Second
	}
	if !last.IsZero() && time.Since(*last) < interval {
		return
	}
	a.reconcileAgentMail()
	*last = time.Now()
}

// reconcileAgentMail ensures every user's agent mailbox exists on the
// provider and that bevin's credential cache matches (the admin account is
// not a user and is skipped). Runs the whole pass under one timeout (a dead
// provider must not hang the loop); per-user failures are recorded on the
// identity row (visible in the admin UI) and retried on the next pass.
//
// The pass takes ONE mailbox snapshot (ListMailboxes) and threads it into
// every EnsureIdentity — the per-user existence check is a set lookup, so
// a pass costs one provider list call no matter the user count (the
// snapshot is point-in-time: out-of-band deletes are caught by the next
// pass's fresh snapshot; after-snapshot creates hit the object_exists
// recovery).
func (a *App) reconcileAgentMail() {
	cfg := a.liveCfg().AgentMail
	if !cfg.Configured() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	provider, err := agentmail.New(cfg)
	if err != nil {
		log.Printf("agent mail: %v", err)
		return
	}
	snapshot, err := provider.ListMailboxes(ctx)
	if err != nil {
		log.Printf("agent mail: list mailboxes: %v", err)
		return
	}
	users, err := a.srv.ListUsers()
	if err != nil {
		log.Printf("agent mail: list users: %v", err)
		return
	}
	for _, u := range users {
		// The admin is not a user: bevin's per-user functionality (agent
		// mail included) does not extend to the admin account.
		if u.Role == "admin" {
			continue
		}
		a.ensureUserMailbox(ctx, provider, u, snapshot)
	}
}

// ensureUserMailbox is the per-user reconcile step: stored credentials
// win (no provider churn), otherwise EnsureIdentity creates or resets the
// mailbox and the fresh identity is cached. snapshot is the pass's mailbox
// view (see reconcileAgentMail).
func (a *App) ensureUserMailbox(ctx context.Context, provider agentmail.Provider, u store.User, snapshot map[string]bool) {
	stored, err := a.srv.GetAgentMailIdentity(u.Handle)
	if err != nil {
		log.Printf("agent mail: %s: read identity: %v", u.Handle, err)
		return
	}
	var st *agentmail.Stored
	if stored != nil {
		st = &agentmail.Stored{Address: stored.Address, SmtpPass: stored.SmtpPass, ImapPass: stored.ImapPass}
	}
	id, err := provider.EnsureIdentity(ctx, agentmail.UserRef{Handle: u.Handle, DisplayName: u.DisplayName}, st, snapshot)
	if err != nil {
		if perr := a.srv.SetAgentMailIdentityError(u.Handle, err.Error()); perr != nil {
			log.Printf("agent mail: %s: record error: %v", u.Handle, perr)
		}
		log.Printf("agent mail: %s: %v", u.Handle, err)
		return
	}
	row := &store.AgentMailIdentity{
		Handle:      u.Handle,
		Address:     id.Address,
		DisplayName: u.DisplayName,
		SmtpPass:    id.SmtpPass,
		ImapPass:    id.ImapPass,
		CreatedAt:   nowUTCStr(),
	}
	if stored != nil {
		row.CreatedAt = stored.CreatedAt
		row.LastMailAt = stored.LastMailAt
	}
	if err := a.srv.PutAgentMailIdentity(row); err != nil {
		log.Printf("agent mail: %s: save identity: %v", u.Handle, err)
	}
}

// nowUTCStr is the store's timestamp format (RFC3339 UTC) for new identity
// rows.
func nowUTCStr() string { return time.Now().UTC().Format(time.RFC3339) }

// ---- admin surface (stage 1: status + one-time credential reveal + a
// provider connection test) ----

type adminAgentMailIdentity struct {
	Handle      string `json:"handle"`
	Address     string `json:"address"`
	LastMailAt  string `json:"last_mail_at"`
	LastError   string `json:"last_error"`
	HasPassword bool   `json:"has_password"`
}

// adminAgentMailStatus reports the section state + every provisioned
// identity (NO passwords — the reveal endpoint is the only way out, and it
// is admin-only).
func (a *App) adminAgentMailStatus(w http.ResponseWriter, r *http.Request) {
	cfg := a.liveCfg().AgentMail
	ids, err := a.srv.ListAgentMailIdentities()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "agent mail: " + err.Error()})
		return
	}
	out := map[string]any{
		"configured":            cfg.Configured(),
		"enabled":               cfg.Enabled,
		"provider":              cfg.Provider,
		"domain":                cfg.Domain,
		"poll_interval_seconds": cfg.PollIntervalSeconds,
		"identities":            []adminAgentMailIdentity{},
	}
	for _, id := range ids {
		out["identities"] = append(out["identities"].([]adminAgentMailIdentity), adminAgentMailIdentity{
			Handle:      id.Handle,
			Address:     id.Address,
			LastMailAt:  id.LastMailAt,
			LastError:   id.LastError,
			HasPassword: id.SmtpPass != "" || id.ImapPass != "",
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// adminAgentMailTest runs Provider.Verify against the DRAFT section from
// the request body (so the wizard/admin card can test before saving), or
// the live section when the body is empty.
func (a *App) adminAgentMailTest(w http.ResponseWriter, r *http.Request) {
	var draft config.AgentMail
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&draft) // empty body → zero draft
	live := a.liveCfg().AgentMail
	target := live
	if draft.Enabled || draft.BaseURL != "" || draft.APIKey != "" || draft.Domain != "" {
		target = draft
		if target.APIKey == "" {
			target.APIKey = live.APIKey // a draft without a new key re-uses the stored one
		}
	}
	if err := target.Normalize(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	provider, err := agentmail.New(target)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := provider.Verify(ctx); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "provider check failed: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "provider": target.Provider, "domain": target.Domain})
}

// adminAgentMailReveal is the admin-only one-time credential reveal (the
// mailcow API cannot read passwords back — bevin's store is the only copy).
// The password is the mailbox password for BOTH IMAP and SMTP.
func (a *App) adminAgentMailReveal(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Handle string `json:"handle"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&p); err != nil || p.Handle == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reveal needs a handle"})
		return
	}
	id, err := a.srv.GetAgentMailIdentity(p.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if id == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no agent mailbox provisioned for that user"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"handle": id.Handle, "address": id.Address, "password": id.SmtpPass})
}
