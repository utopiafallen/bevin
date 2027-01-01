// The admin dashboard. /admin (gated on an ADMIN session — the admin does not
// use the chat UI as a regular user) redirects to the static dashboard page
// (web/static/admin.html), which pulls live state from the /admin/api/*
// endpoints: the per-model execution-slot pools + their utilization, the
// global task queue, sidecar health, and the email config (with a test send).
package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/SherClockHolmes/webpush-go"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/email"
	"github.com/utopiafallen/bevin/internal/geo"
	"github.com/utopiafallen/bevin/internal/profile"
	"github.com/utopiafallen/bevin/internal/setup"
	"github.com/utopiafallen/bevin/internal/store"
	"github.com/utopiafallen/bevin/internal/websearch"
)

// requireAdmin wraps a handler so only an authenticated ADMIN may reach it.
func (a *App) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		role, ok := a.adminGate(r)
		if !ok || role != "admin" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin required"})
			return
		}
		next(w, r)
	}
}

// adminPage is the gated entry point: /admin → /admin.html (the page shell is
// static; all data comes from the gated /admin/api/* endpoints).
func (a *App) adminPage(w http.ResponseWriter, r *http.Request) {
	if role, ok := a.adminGate(r); !ok || role != "admin" {
		http.Error(w, "admin required", http.StatusForbidden)
		return
	}
	http.Redirect(w, r, "/admin.html", http.StatusFound)
}

// adminStatus is the live execution state for the dashboard: every model's
// slot pool (capacity + busy + the turns waiting for a slot) + the server
// basics.
func (a *App) adminStatus(w http.ResponseWriter, _ *http.Request) {
	pools := a.ag.Pools()
	totalSlots, busy, queued := 0, 0, 0
	for _, p := range pools {
		totalSlots += p.Slots
		busy += p.Busy
		queued += len(p.Waiting)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"time":   time.Now().UTC().Format(time.RFC3339),
		"pools":  pools,
		"totals": map[string]any{"slots": totalSlots, "busy": busy, "queued": queued},
		"server": map[string]any{
			"data_dir": a.dataDir,
			"bind":     a.liveCfg().Bind,
			"base_uri": a.liveCfg().BaseURI,
			"sandbox": map[string]any{
				"cores":     a.liveCfg().Sandbox.Cores,
				"memory_mb": a.liveCfg().Sandbox.MemoryMB,
				"disk_mb":   a.liveCfg().Sandbox.DiskMB,
			},
		},
	})
}

// adminSidecars is the live health of every configured sidecar (probed now).
func (a *App) adminSidecars(w http.ResponseWriter, r *http.Request) {
	sm := setup.NewSidecarManager(nil, nil) // the real probes (loopback HTTP / binary check)
	type row struct {
		Kind     string `json:"kind"`
		Endpoint string `json:"endpoint"`
		OK       bool   `json:"ok"`
		Error    string `json:"error"`
	}
	rows := []row{}
	cfg := a.liveCfg()
	for _, sc := range []struct{ kind, endpoint string }{
		{setup.KindQdrant, cfg.Sidecars.Qdrant},
		{setup.KindLlamaServer, cfg.Sidecars.LlamaServer},
		{setup.KindFFmpeg, cfg.Sidecars.FFmpeg},
		{setup.KindPoppler, cfg.Sidecars.Poppler},
	} {
		if sc.endpoint == "" {
			rows = append(rows, row{sc.kind, "", false, "not configured"})
			continue
		}
		ok, err := sm.Probe(r.Context(), a.dataDir, sc.kind, sc.endpoint)
		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		rows = append(rows, row{sc.kind, sc.endpoint, ok, errStr})
	}
	writeJSON(w, http.StatusOK, map[string]any{"sidecars": rows})
}

// adminEmail is the live email config (the password is never returned — only
// whether one is set) + whether a sender is built.
func (a *App) adminEmail(w http.ResponseWriter, _ *http.Request) {
	e := a.liveCfg().Email
	writeJSON(w, http.StatusOK, map[string]any{
		"configured": a.liveMail() != nil,
		"smtp": map[string]any{
			"smtp_host":    e.SMTPHost,
			"smtp_port":    e.SMTPPort,
			"username":     e.Username,
			"has_password": e.Password != "",
			"from_address": e.FromAddress,
			"from_name":    e.FromName,
			"use_starttls": e.UseStartTLS,
		},
	})
}

// adminEmailTest sends a test email. When the body carries an SMTP host it
// tests that draft (the admin email editor tests the draft before saving);
// otherwise it tests the SAVED config (the dashboard's email area). Same
// contract as the wizard's test: a request with a host ALWAYS dials.
func (a *App) adminEmailTest(w http.ResponseWriter, r *http.Request) {
	var p struct {
		To   string       `json:"to"`
		SMTP config.Email `json:"smtp"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	to := strings.TrimSpace(p.To)
	if to != "" && !email.ValidAddress(to) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid email address"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := a.edit.TestEmail(ctx, p.SMTP, to); err != nil {
		code := http.StatusBadGateway
		if strings.Contains(err.Error(), "not configured") {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "to": p.To})
}

// adminConfig is the current server config, the areas the admin config pages
// edit: models + aux (API keys masked: never returned — only has_api_key) +
// email + oauth (both masked: a stored password/secret is never returned —
// only whether one is set). Read from disk: disk is the commit of record, so
// the page always sees the current values (no staleness after a save).
func (a *App) adminConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := config.Load(a.dataDir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"models": maskedModels(cfg.Models),
		"aux":    maskedAux(cfg.Aux),
		"email": map[string]any{
			"enabled":      cfg.Email.Enabled,
			"smtp_host":    cfg.Email.SMTPHost,
			"smtp_port":    cfg.Email.SMTPPort,
			"username":     cfg.Email.Username,
			"has_password": cfg.Email.Password != "",
			"from_address": cfg.Email.FromAddress,
			"from_name":    cfg.Email.FromName,
			"use_starttls": cfg.Email.UseStartTLS,
		},
		// Web push (the PWA stage 2): the VAPID public key IS returned
		// (the client needs it as the applicationServerKey to
		// subscribe); the private key never is (only has_vapid_private
		// — the masked-secret pattern).
		"push": map[string]any{
			"configured":        cfg.Push.Configured(),
			"vapid_public":      cfg.Push.VAPIDPublic,
			"has_vapid_private": cfg.Push.VAPIDPrivate != "",
		},
		// Agent mail (a mailbox per user on the admin's mail provider):
		// the API key is never returned (only has_api_key — the
		// masked-secret pattern). The provisioned identities live in the
		// store, not the config — GET /admin/api/agent-mail lists them.
		"agent_mail": map[string]any{
			"enabled":               cfg.AgentMail.Enabled,
			"configured":            cfg.AgentMail.Configured(),
			"provider":              cfg.AgentMail.Provider,
			"base_url":              cfg.AgentMail.BaseURL,
			"has_api_key":           cfg.AgentMail.APIKey != "",
			"domain":                cfg.AgentMail.Domain,
			"local_part_template":   cfg.AgentMail.LocalPartTemplate,
			"imap_host":             cfg.AgentMail.ImapHost,
			"smtp_host":             cfg.AgentMail.SmtpHost,
			"imap_port":             cfg.AgentMail.ImapPort,
			"smtp_port":             cfg.AgentMail.SmtpPort,
			"poll_interval_seconds": cfg.AgentMail.PollIntervalSeconds,
			"mailbox_quota_mib":     cfg.AgentMail.MailboxQuotaMiB,
		},
		"oauth": map[string]any{
			"enabled":      cfg.Auth.OAuth.Enabled,
			"name":         cfg.Auth.OAuth.Name,
			"client_id":    cfg.Auth.OAuth.ClientID,
			"has_secret":   cfg.Auth.OAuth.ClientSecret != "",
			"auth_url":     cfg.Auth.OAuth.AuthURL,
			"token_url":    cfg.Auth.OAuth.TokenURL,
			"userinfo_url": cfg.Auth.OAuth.UserinfoURL,
			"scopes":       cfg.Auth.OAuth.Scopes,
			// Derived, read-only: what the admin pastes into the provider.
			"redirect_uri": cfg.OAuthRedirectURI(),
		},
		// Server-level settings the admin Server page edits.
		"server": map[string]any{
			"base_uri": cfg.BaseURI,
		},
		// The per-container resource knobs (the admin Server page's sandbox
		// section). Only the resource knobs are editable — Enabled is
		// mandatory and Network is OS-specific (both read-only here).
		"sandbox": map[string]any{
			"cores":     cfg.Sandbox.Cores,
			"memory_mb": cfg.Sandbox.MemoryMB,
			"disk_mb":   cfg.Sandbox.DiskMB,
		},
		// Tool settings the admin Tools page edits. The web_search and
		// geo API keys are never returned (only has_api_key — the
		// masked-secret pattern); providers is the build's search-provider
		// registry and geo_providers the build's maps-provider registry
		// (the UI's select sources — like the profile registry, the UI
		// never hardcodes the lists).
		// The no-progress guard toggle (the Tools page's guard card).
		// Detection params ride along so the card round-trips them
		// unchanged — the admin tunes them in server.toml.
		"no_progress": map[string]any{
			"enabled":  cfg.NoProgress.IsEnabled(),
			"repeat_n": cfg.NoProgress.RepeatN,
			"window":   cfg.NoProgress.Window,
			"state_k":  cfg.NoProgress.StateK,
		},
		"tools": map[string]any{
			"web_search": map[string]any{
				"enabled":     cfg.Tools.WebSearch.Enabled,
				"provider":    cfg.Tools.WebSearch.Provider,
				"has_api_key": cfg.Tools.WebSearch.APIKey != "",
			},
			"providers": websearch.Providers(),
			"geo": map[string]any{
				"enabled":     cfg.Tools.Geo.Enabled,
				"provider":    cfg.Tools.Geo.Provider,
				"has_api_key": cfg.Tools.Geo.APIKey != "",
				"base_url":    cfg.Tools.Geo.BaseURL,
			},
			"geo_providers": geo.Providers(),
		},
	})
}

// maskedModels / maskedAux blank the API keys for the admin config response
// (the masked-secret pattern shared with email/oauth/web_search): the
// browser never receives a stored key (only has_api_key), so a blank key on
// save keeps the stored one (adminConfigSave).
func maskedModels(models []config.Model) []config.Model {
	out := make([]config.Model, len(models))
	for i, m := range models {
		m.HasAPIKey = m.APIKey != ""
		m.APIKey = ""
		out[i] = m
	}
	return out
}

func maskedAux(aux []config.AuxModel) []config.AuxModel {
	out := make([]config.AuxModel, len(aux))
	for i, a := range aux {
		a.HasAPIKey = a.APIKey != ""
		a.APIKey = ""
		out[i] = a
	}
	return out
}

// adminConfigSave saves a config-area edit from the admin config pages (a
// subset of {models, aux, email, oauth, sandbox, tools, push, agent_mail, no_progress};
// a missing key is unchanged) + hot-reloads the running agent so the
// change applies without a restart. A blank email password / OAuth client
// secret / web_search API key / agent-mail API key / model or aux API key
// keeps the stored one (the UI is never given the stored secret to echo
// back).
func (a *App) adminConfigSave(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Models    *[]config.Model    `json:"models"`
		Aux       *[]config.AuxModel `json:"aux"`
		Email     *config.Email      `json:"email"`
		OAuth     *config.OAuth      `json:"oauth"`
		Sandbox   *config.Sandbox    `json:"sandbox"`
		Tools     *config.Tools      `json:"tools"`
		Push      *config.Push       `json:"push"`
		AgentMail *config.AgentMail  `json:"agent_mail"`
		NoProgress *config.NoProgress `json:"no_progress"`
		Server    *struct {
			BaseURI *string `json:"base_uri"`
		} `json:"server"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var serverBase *string
	if p.Server != nil {
		serverBase = p.Server.BaseURI // nil = area present but no key = no change
	}
	if p.Models == nil && p.Aux == nil && p.Email == nil && p.OAuth == nil && p.Sandbox == nil && p.Tools == nil && p.Push == nil && p.AgentMail == nil && p.NoProgress == nil && serverBase == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "nothing to save"})
		return
	}
	if p.Email != nil && p.Email.Password == "" {
		if cur, err := config.Load(a.dataDir); err == nil {
			p.Email.Password = cur.Email.Password // blank = keep the stored one
		}
	}
	if p.AgentMail != nil && p.AgentMail.APIKey == "" {
		if cur, err := config.Load(a.dataDir); err == nil {
			p.AgentMail.APIKey = cur.AgentMail.APIKey // blank = keep the stored one
		}
	}
	if p.OAuth != nil && p.OAuth.ClientSecret == "" {
		if cur, err := config.Load(a.dataDir); err == nil {
			p.OAuth.ClientSecret = cur.Auth.OAuth.ClientSecret // blank = keep the stored one
		}
	}
	if p.Tools != nil && p.Tools.WebSearch.APIKey == "" {
		if cur, err := config.Load(a.dataDir); err == nil {
			p.Tools.WebSearch.APIKey = cur.Tools.WebSearch.APIKey // blank = keep the stored one
		}
	}
	if p.Tools != nil && p.Tools.Geo.APIKey == "" {
		if cur, err := config.Load(a.dataDir); err == nil {
			p.Tools.Geo.APIKey = cur.Tools.Geo.APIKey // blank = keep the stored one
		}
	}
	// The VAPID private key is server-generated (the keygen endpoint
	// writes the pair); a blank one on a generic save keeps the stored
	// one (the masked pattern — it is never sent to the browser).
	if p.Push != nil && p.Push.VAPIDPrivate == "" {
		if cur, err := config.Load(a.dataDir); err == nil {
			p.Push.VAPIDPrivate = cur.Push.VAPIDPrivate // blank = keep the stored one
		}
	}
	// A blank model/aux API key keeps the stored one (the masked pattern —
	// see maskedModels). Main models match by id; aux models have no id, so
	// they match by provider+base+model (a key carries over only when the
	// endpoint and model are unchanged — a changed pair is re-keyed).
	if p.Models != nil || p.Aux != nil {
		if cur, err := config.Load(a.dataDir); err == nil {
			if p.Models != nil {
				stored := make(map[string]string, len(cur.Models))
				for _, m := range cur.Models {
					stored[m.ID] = m.APIKey
				}
				for i := range *p.Models {
					if (*p.Models)[i].APIKey == "" {
						(*p.Models)[i].APIKey = stored[(*p.Models)[i].ID]
					}
				}
			}
			if p.Aux != nil {
				key := func(x config.AuxModel) string {
					return x.Provider + "\x00" + x.BaseURL + "\x00" + x.ModelID
				}
				stored := make(map[string]string, len(cur.Aux))
				for _, x := range cur.Aux {
					stored[key(x)] = x.APIKey
				}
				for i := range *p.Aux {
					if (*p.Aux)[i].APIKey == "" {
						(*p.Aux)[i].APIKey = stored[key((*p.Aux)[i])]
					}
				}
			}
		}
	}
	oldSandbox := a.liveCfg().Sandbox
	cfg, err := a.edit.CommitEdit(p.Models, p.Aux, p.Email, p.OAuth, serverBase, p.Sandbox, p.Tools, p.Push, p.AgentMail, p.NoProgress)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	log.Printf("config: saved by admin (%s)", clientIP(r))
	reloaded := a.applyConfig(cfg)
	// If the per-container CPU/RAM limits changed, restart the running
	// environments (those caps apply at (re)start, never to a running
	// container) + email the affected users. The disk cap needs no restart
	// (the monitor reads it live); a disk-only change is a no-op here. The
	// restart runs synchronously so the response reports the apply
	// definitively (a few environments is a few seconds).
	var restarted []string
	if p.Sandbox != nil && (oldSandbox.Cores != cfg.Sandbox.Cores || oldSandbox.MemoryMB != cfg.Sandbox.MemoryMB) {
		restarted = a.restartRunningContainers(r.Context())
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reloaded": reloaded, "restarted": restarted})
}

// adminPushKeys generates the server's VAPID key pair and stores it in
// [push] (the PWA stage 2: keys present = web push on — there is no
// enabled flag). The pair is generated HERE, server-side: the private
// key never leaves the server (the masked-secret pattern — the
// response carries the public only, and the admin config read never
// returns the private either). Re-running replaces the keys (existing
// device subscriptions keep working — each carries its own keys — but
// the old public key no longer matches, so already-subscribed devices
// simply never hear again until they re-subscribe from the app).
func (a *App) adminPushKeys(w http.ResponseWriter, r *http.Request) {
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	cfg, err := a.edit.CommitEdit(nil, nil, nil, nil, nil, nil, nil, &config.Push{
		VAPIDPublic:  pub,
		VAPIDPrivate: priv,
	}, nil, nil)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	log.Printf("config: web-push VAPID keys generated (by admin, %s)", clientIP(r))
	a.applyConfig(cfg)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "public_key": pub})
}

// adminProbeModel detects the provider + lists the models for a base URL (the
// admin models page's Detect button) — the same probe the setup wizard uses.
func (a *App) adminProbeModel(w http.ResponseWriter, r *http.Request) {
	var p struct {
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := setup.ProbeEndpoint(r.Context(), p.BaseURL, p.APIKey)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// base_url is the RESOLVED variant (scheme + /v1 as tried) — the form
	// adopts it so the saved config is the URL that actually answered.
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "provider": res.Provider, "models": res.Models, "base_url": res.BaseURL})
}

// adminProfiles lists the model profiles this build knows (name +
// description) — the admin models page's profile selects (main + aux forms)
// render from it, so the UI always lists exactly what the binary's registry
// contains.
func (a *App) adminProfiles(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"profiles": profile.List()})
}

// adminModelsPage / adminEmailPage are the gated entry points to the admin
// config pages (static HTML; all data via the gated /admin/api/* endpoints).
// The pages themselves are reachable at their static URLs too (like
// /admin.html) — the APIs are what are gated.
// The MODELS editor is inlined on the dashboard's Models page (admin.html
// #models) — no dedicated page (the user hit the detour to /admin-models.html
// as friction); this URL 303s there for old links/bookmarks.
func (a *App) adminModelsPage(w http.ResponseWriter, r *http.Request) {
	if role, ok := a.adminGate(r); !ok || role != "admin" {
		http.Error(w, "admin required", http.StatusForbidden)
		return
	}
	http.Redirect(w, r, "/admin#models", http.StatusFound)
}

// The EMAIL editor is inlined on the dashboard's Email page (admin.html
// #email) — no dedicated page (same detour friction as the models editor
// had); this URL 303s there for old links/bookmarks.
func (a *App) adminEmailPage(w http.ResponseWriter, r *http.Request) {
	if role, ok := a.adminGate(r); !ok || role != "admin" {
		http.Error(w, "admin required", http.StatusForbidden)
		return
	}
	http.Redirect(w, r, "/admin#email", http.StatusFound)
}

// The USERS panel is inlined on the dashboard's Users page (admin.html
// #users) — no dedicated page (same detour friction as the models editor
// had); this URL 303s there for old links/bookmarks.
func (a *App) adminUsersPage(w http.ResponseWriter, r *http.Request) {
	if role, ok := a.adminGate(r); !ok || role != "admin" {
		http.Error(w, "admin required", http.StatusForbidden)
		return
	}
	http.Redirect(w, r, "/admin#users", http.StatusFound)
}

// adminUsersList is the full user registry — every account the system knows
// about, from BOTH IdPs: the server's own (internal handles) and the external
// one (OAuth, labeled by origin + provider subject).
func (a *App) adminUsersList(w http.ResponseWriter, r *http.Request) {
	users, err := a.srv.ListUsers()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

// adminUsersAdd creates an INTERNAL account (the server's own IdP) — separate
// from any external IdP. Only the admin can create users; the new account
// always gets the "user" role (there is one admin).
func (a *App) adminUsersAdd(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Handle      string `json:"handle"`
		DisplayName string `json:"display_name"`
		Password    string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	p.Handle = strings.TrimSpace(p.Handle)
	p.DisplayName = strings.TrimSpace(p.DisplayName)
	if !setup.ValidHandle(p.Handle) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "handle must be 2-32 chars, lowercase letters/digits, starting with a letter or digit"})
		return
	}
	if p.DisplayName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a display name is required"})
		return
	}
	if len(p.Password) < 8 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the password must be at least 8 characters"})
		return
	}
	if _, err := a.srv.GetUser(p.Handle); err == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a user with that handle already exists"})
		return
	} else if err != nil && !errors.Is(err, store.ErrUserNotFound) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	u, err := a.prov.CreateUserProvisioned(r.Context(), p.Handle, p.DisplayName, "user", p.Password)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	log.Printf("bevin: admin: created internal user %s (%s)", p.Handle, clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": u})
}

// adminUsersStatus enables/disables any account (from either IdP). A
// disabled account can no longer sign in (internal or OAuth) and its live
// sessions stop working on the next request. The admin cannot change their
// own status (locking the last admin out is not a recovery path).
func (a *App) adminUsersStatus(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Handle string `json:"handle"`
		Status string `json:"status"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if p.Status != "active" && p.Status != "disabled" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "status must be active or disabled"})
		return
	}
	selfUser, ok := a.sessionUser(r)
	if !ok || selfUser.Role != "admin" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin required"})
		return
	}
	if strings.TrimSpace(p.Handle) == selfUser.Handle {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "you cannot change your own status"})
		return
	}
	if err := a.srv.SetUserStatus(strings.TrimSpace(p.Handle), p.Status); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	log.Printf("bevin: admin: set user %s → %s (%s)", p.Handle, p.Status, clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
