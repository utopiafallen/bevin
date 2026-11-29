package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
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
// provider must not hang the loop).
//
// The pass hands the provider the GOAL STATE — every user's desired mailbox
// plus the stored credential hints — in one Reconcile call, and the
// provider performs whatever access pattern is optimal for it (for mailcow:
// one list + diff, so the pass cost is one list call no matter the user
// count). Per-user failures are recorded on the identity row (visible in
// the admin UI) and retried on the next pass.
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
	users, err := a.srv.ListUsers()
	if err != nil {
		log.Printf("agent mail: list users: %v", err)
		return
	}
	// The goal state: one Desired per user (admin excluded), carrying the
	// stored credential hint (the provider's no-churn contract). The
	// display name is disambiguated on collision (the provider registers
	// it as the mailbox name — GAL and provider admin UI stay
	// distinguishable when two users share a name).
	dups := duplicateDisplayNames(users)
	storedRows := map[string]*store.AgentMailIdentity{}
	desired := make([]agentmail.Desired, 0, len(users))
	for _, u := range users {
		// The admin is not a user: bevin's per-user functionality (agent
		// mail included) does not extend to the admin account.
		if u.Role == "admin" {
			continue
		}
		d := agentmail.Desired{Ref: agentmail.UserRef{Handle: u.Handle, DisplayName: mailboxNameFor(&u, dups)}}
		stored, err := a.srv.GetAgentMailIdentity(u.Handle)
		if err != nil {
			log.Printf("agent mail: %s: read identity: %v", u.Handle, err) // continue without the hint
		} else if stored != nil {
			storedRows[u.Handle] = stored
			d.Stored = &agentmail.Stored{Address: stored.Address, SmtpPass: stored.SmtpPass, ImapPass: stored.ImapPass}
		}
		desired = append(desired, d)
	}
	outcomes, err := provider.Reconcile(ctx, desired)
	if err != nil {
		// Pass-level failure (the provider could not operate — auth, the
		// initial list): record on every user, retry on the next pass.
		log.Printf("agent mail: reconcile: %v", err)
		for _, d := range desired {
			if perr := a.srv.SetAgentMailIdentityError(d.Ref.Handle, err.Error()); perr != nil {
				log.Printf("agent mail: %s: record error: %v", d.Ref.Handle, perr)
			}
		}
		return
	}
	for _, o := range outcomes {
		if o.Err != nil {
			if perr := a.srv.SetAgentMailIdentityError(o.Ref.Handle, o.Err.Error()); perr != nil {
				log.Printf("agent mail: %s: record error: %v", o.Ref.Handle, perr)
			}
			log.Printf("agent mail: %s: %v", o.Ref.Handle, o.Err)
			continue
		}
		if !o.Changed {
			continue // stored copy returned as-is — the store row already matches
		}
		a.saveAgentMailIdentity(o, storedRows[o.Ref.Handle])
	}
}

// saveAgentMailIdentity caches a reconciled identity (preserving the
// stored row's CreatedAt / LastMailAt — the provider never knows them).
func (a *App) saveAgentMailIdentity(o agentmail.Outcome, prev *store.AgentMailIdentity) {
	row := &store.AgentMailIdentity{
		Handle:      o.Ref.Handle,
		DisplayName: o.Ref.DisplayName,
		Address:     o.Identity.Address,
		SmtpPass:    o.Identity.SmtpPass,
		ImapPass:    o.Identity.ImapPass,
		CreatedAt:   nowUTCStr(),
	}
	if prev != nil {
		row.CreatedAt = prev.CreatedAt
		row.LastMailAt = prev.LastMailAt
	}
	if err := a.srv.PutAgentMailIdentity(row); err != nil {
		log.Printf("agent mail: %s: save identity: %v", o.Ref.Handle, err)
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

// ---- the send path (stage 2: the data plane behind send_agent_mail) ----

// sendGate is the domain-wide SEND GATE: the one place that decides WHEN
// and WHETHER an agent-mail message may leave the domain. It exists
// because the shared resource is the DOMAIN's sending reputation (all
// users' agent mailboxes sit in one domain), not any single mailbox:
//
//   - SERIALIZATION — the lock is held across the whole SMTP session:
//     exactly one send is in flight at a time, ever. A single assistant
//     message can request up to 10 tool calls, and a user's conversations
//     (and other users') run in parallel — without the gate those would
//     be concurrent SMTP sessions from one domain, the exact traffic
//     shape that gets a domain flagged as a spam bot.
//   - SPACING — at least SendIntervalSeconds between two completed
//     sends (domain-wide), so a burst leaves the domain as a paced
//     stream, not a flood.
//   - RECIPIENT COOLDOWN — a repeat send to the same recipient within
//     RecipientCooldownSeconds is throttled (a structured result to the
//     model, no SMTP) — the anti-repeat-spam guard.
//   - CONVERSATION BUDGET — at most SendCapPerWindow successful sends
//     per conversation within the sliding SendWindowSeconds window — the
//     runaway guard (a looping task conversation gets a budget and a
//     "stop and report to the user" result).
//
// Only SUCCESSFUL sends advance the gate state (a failure or a rejection
// consumes nothing — a transient SMTP error stays retryable, a rejected
// call stays budgeted). The state is in-memory (a restart clears the
// cooldowns — a bounded, documented exposure).
type sendGate struct {
	mu         sync.Mutex
	nextSendAt time.Time              // the earliest moment the next send may start (domain spacing)
	recipient  map[string]time.Time   // lower-cased recipient -> last successful send (cooldown)
	window     map[string][]time.Time // conversation key -> successful-send timestamps (budget)
}

func newSendGate() *sendGate {
	return &sendGate{
		recipient: map[string]time.Time{},
		window:    map[string][]time.Time{},
	}
}

// sendGateState returns the app's send gate (lazy — App is also built
// directly by the tests, which never run NewNormal's init).
func (a *App) sendGateState() *sendGate {
	a.sendGOnce.Do(func() { a.sendG = newSendGate() })
	return a.sendG
}

// gatedSend runs one send through the domain-wide gate: budget check,
// cooldown check, the spacing wait (context-aware — a canceled turn
// abandons its queue place), the serialized SMTP session, and the state
// advance on success. Rejections are model-facing errors (the tool
// passes them through as results).
func (a *App) gatedSend(ctx context.Context, cfg config.AgentMail, handle, convID, to string, send func() error) error {
	g := a.sendGateState()
	convKey := convID
	if convKey == "" {
		convKey = handle // a turn without a conversation (defensive) is budgeted per user
	}
	recipient := strings.ToLower(strings.TrimSpace(to))
	window := time.Duration(cfg.SendWindowSeconds) * time.Second
	cooldown := time.Duration(cfg.RecipientCooldownSeconds) * time.Second
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	// (1) The conversation budget (a sliding window of successful sends).
	// A cap of 0/absent means unlimited (the raw config path — the tests
	// set the struct directly; Normalize supplies the default in the
	// loaded config).
	if cfg.SendCapPerWindow > 0 {
		stamps := g.window[convKey]
		keep := stamps[:0]
		for _, ts := range stamps {
			if now.Sub(ts) <= window {
				keep = append(keep, ts)
			}
		}
		if len(keep) >= cfg.SendCapPerWindow {
			g.window[convKey] = keep
			return fmt.Errorf("this conversation has reached its send budget (%d emails per %d minutes) — stop sending email; tell the user in the conversation what you intended to send", cfg.SendCapPerWindow, int(window.Minutes()))
		}
	}
	// (2) The per-recipient cooldown (the anti-repeat-spam guard).
	if last, ok := g.recipient[recipient]; ok {
		if d := now.Sub(last); cooldown > 0 && d < cooldown {
			return fmt.Errorf("%s already received a message %ds ago (the per-recipient cooldown is %ds) — do not resend; if there is something to add, say it in the conversation instead", to, int(d.Seconds()), int(cooldown.Seconds()))
		}
	}
	// (3) The domain spacing: wait the caller's turn (context-aware).
	if wait := time.Until(g.nextSendAt); wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("the send was canceled while waiting its turn in the send queue: %w", ctx.Err())
		}
	}
	// (4) The send — the lock is held across the WHOLE session, so no
	// two SMTP sessions ever overlap (one email at a time, domain-wide).
	err := send()
	if err != nil {
		return err
	}
	// (5) Only success advances the state (and prunes the stale entries).
	now = time.Now()
	g.nextSendAt = now.Add(time.Duration(cfg.SendIntervalSeconds) * time.Second)
	g.recipient[recipient] = now
	g.window[convKey] = append(g.window[convKey], now)
	for r, ts := range g.recipient {
		if cooldown > 0 && now.Sub(ts) > cooldown {
			delete(g.recipient, r)
		}
	}
	return nil
}

// sendAgentMail is the server-installed send path for the send_agent_mail
// tool (wired in NewNormal as a.ag.SendAgentMail): the live-config read,
// the identity lookup, the 1-element Reconcile for a missing mailbox, and
// the SMTP send (internal/agentmail's data plane — provider-agnostic).
// Returns the from address (the tool's result text) and an error the tool
// reports to the model. Runs on the turn's goroutine under the turn's
// context — a dead SMTP relay must not hang the turn.
func (a *App) sendAgentMail(ctx context.Context, handle, convID, to, subject, bodyMarkdown string) (string, error) {
	cfg := a.liveCfg().AgentMail
	if !cfg.Configured() {
		return "", fmt.Errorf("agent mail is not configured on this server")
	}
	u, err := a.srv.GetUser(handle)
	if err != nil {
		return "", fmt.Errorf("look up the user: %w", err)
	}
	// The admin is not a user: per-user functionality (agent mail
	// included) does not extend to the admin account — the reconciler
	// never provisions it a mailbox, and the send path says so plainly.
	if u == nil || u.Role == "admin" {
		return "", fmt.Errorf("agent mail is not available for this account (the admin account has no agent mailbox)")
	}
	id, err := a.srv.GetAgentMailIdentity(handle)
	if err != nil {
		return "", fmt.Errorf("read the agent mailbox identity: %w", err)
	}
	// A missing (or passwordless) identity is ensured on demand: a
	// 1-element Reconcile — the provider's no-churn contract means a
	// mailbox the reconciler already provisioned costs one list call and
	// returns the stored credentials as-is.
	if id == nil || id.SmtpPass == "" {
		provider, err := agentmail.New(cfg)
		if err != nil {
			return "", err
		}
		// The display name is disambiguated on collision, same as the
		// reconciler (the provider registers it as the mailbox name).
		// A user-list hiccup degrades to the plain name — sending must
		// not block on a name-collision computation.
		dups := map[string]bool{}
		if users, err := a.srv.ListUsers(); err == nil {
			dups = duplicateDisplayNames(users)
		}
		ref := agentmail.UserRef{Handle: u.Handle, DisplayName: mailboxNameFor(u, dups)}
		outcomes, err := provider.Reconcile(ctx, []agentmail.Desired{{Ref: ref}})
		if err != nil {
			return "", fmt.Errorf("provision the agent mailbox: %w", err)
		}
		if len(outcomes) != 1 || outcomes[0].Err != nil {
			if len(outcomes) == 1 {
				return "", fmt.Errorf("provision the agent mailbox: %w", outcomes[0].Err)
			}
			return "", fmt.Errorf("provision the agent mailbox: the provider returned no outcome")
		}
		if outcomes[0].Changed {
			a.saveAgentMailIdentity(outcomes[0], id)
			id, err = a.srv.GetAgentMailIdentity(handle)
			if err != nil {
				return "", fmt.Errorf("read the agent mailbox identity after provisioning: %w", err)
			}
		}
		if id == nil || id.SmtpPass == "" {
			return "", fmt.Errorf("the agent mailbox could not be provisioned (no credentials)")
		}
	}
	// The send identity: the stored address + credentials, the config's
	// hosts/ports (blank hosts resolve to the base URL's host).
	identity := agentmail.Identity{
		Handle:   u.Handle,
		Address:  id.Address,
		SmtpHost: agentmail.SmtpHostFor(cfg),
		SmtpPort: agentmail.SmtpPortFor(cfg),
		SmtpUser: id.Address,
		SmtpPass: id.SmtpPass,
	}
	// The From display name, unique even when two users share a display
	// name (the handle disambiguates — it is unique by construction).
	// Computed per send, so a rename or a newcomer with the same name
	// takes effect on the very next send. A user-list hiccup degrades to
	// the plain name — sending must not block on the collision math.
	dups := map[string]bool{}
	if users, err := a.srv.ListUsers(); err == nil {
		dups = duplicateDisplayNames(users)
	}
	fromName := senderNameFor(u, dups)
	mid := agentmail.UnstampedMessageID(cfg.Domain)
	html := agentmail.RenderHTML(bodyMarkdown)
	if convID != "" {
		mid = agentmail.StampedMessageID(convID, cfg.Domain)
		html = agentmail.WithConversationStamp(html, convID)
	}
	if err := a.gatedSend(ctx, cfg, handle, convID, to, func() error {
		return agentmail.SendAs(ctx, identity, agentmail.Message{
			To:        to,
			Subject:   subject,
			Plain:     bodyMarkdown,
			HTML:      html,
			MessageID: mid,
			FromName:  fromName,
		})
	}); err != nil {
		return "", err
	}
	// Record the send (best-effort — the mail has gone out either way).
	if row, err := a.srv.GetAgentMailIdentity(handle); err == nil && row != nil {
		row.LastMailAt = nowUTCStr()
		if perr := a.srv.PutAgentMailIdentity(row); perr != nil {
			log.Printf("agent mail: %s: record last mail: %v", handle, perr)
		}
	}
	return id.Address, nil
}

// ---- sender-name uniqueness ----
//
// The From display name is "<display>'s bevin" — friendly, but display
// names collide (two users named "John Smith"). The ADDRESS is always
// unique (the handle is the local part), but most clients show the name
// and hide the address. So on a display-name collision the name carries
// the handle: "John Smith (john2)'s bevin". The handle is unique by
// construction, so the rendered name is unique too. The admin is not a
// user (no mailbox, cannot send) and does not count toward collisions.
// Blank display names never collide: they render as the (unique) handle.

// duplicateDisplayNames returns the set of handles whose (trimmed,
// case-insensitive) display name is shared with at least one other user.
func duplicateDisplayNames(users []store.User) map[string]bool {
	counts := map[string]int{}
	for _, u := range users {
		if u.Role == "admin" {
			continue
		}
		if d := strings.ToLower(strings.TrimSpace(u.DisplayName)); d != "" {
			counts[d]++
		}
	}
	dups := map[string]bool{}
	for _, u := range users {
		if u.Role == "admin" {
			continue
		}
		if d := strings.ToLower(strings.TrimSpace(u.DisplayName)); d != "" && counts[d] > 1 {
			dups[u.Handle] = true
		}
	}
	return dups
}

// senderNameFor renders the From display name: "<display>'s bevin", with
// the handle appended when the display name is shared (so it is unique).
func senderNameFor(u *store.User, dups map[string]bool) string {
	name := strings.TrimSpace(u.DisplayName)
	if name == "" {
		name = u.Handle
	}
	if dups[u.Handle] {
		name = fmt.Sprintf("%s (%s)", name, u.Handle)
	}
	return name + "'s bevin"
}

// mailboxNameFor is the mailbox display name the provider registers (the
// GAL + the provider's admin UI) — the disambiguated display name, or
// blank for a user without one (the provider then falls back to the
// handle).
func mailboxNameFor(u *store.User, dups map[string]bool) string {
	name := strings.TrimSpace(u.DisplayName)
	if name == "" {
		return ""
	}
	if dups[u.Handle] {
		return fmt.Sprintf("%s (%s)", name, u.Handle)
	}
	return name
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
