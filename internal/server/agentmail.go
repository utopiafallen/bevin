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

	"github.com/utopiafallen/bevin/internal/agent"
	"github.com/utopiafallen/bevin/internal/agentmail"
	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/store"
)

// startAgentMailLoop starts the agent-mail control-plane loop: the
// reconciler (stage 1) and the receive pass (stage 3) on independent
// cadences. The sensor tick is 5 seconds (so an admin save of the
// [agent_mail] section is picked up within seconds, enabled or disabled,
// without a restart); the ACTUAL passes run at most once per configured
// interval (reconcile: poll_interval — the provider is not polled on
// every sensor tick; receive: imap_poll_interval — mailboxes are not
// polled on every sensor tick either).
func (a *App) startAgentMailLoop(ctx context.Context) {
	go func() {
		var lastReconcile, lastReceive time.Time
		a.maybeReconcileAgentMail(&lastReconcile) // once on start, don't wait a tick
		a.maybeReceiveAgentMail(&lastReceive)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.maybeReconcileAgentMail(&lastReconcile)
				a.maybeReceiveAgentMail(&lastReceive)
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
	// stored credential hint (the provider's no-churn contract). Uniqueness
	// lives in the ADDRESS (the handle is the local part) and in bevin's
	// handle-keyed identity rows — the display name is registered plain
	// (two same-named users are distinguishable by address, which is what
	// the recipient's client and bevin's tracking key on).
	storedRows := map[string]*store.AgentMailIdentity{}
	desired := make([]agentmail.Desired, 0, len(users))
	for _, u := range users {
		// The admin is not a user: bevin's per-user functionality (agent
		// mail included) does not extend to the admin account.
		if u.Role == "admin" {
			continue
		}
		d := agentmail.Desired{Ref: agentmail.UserRef{Handle: u.Handle, DisplayName: u.DisplayName}}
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
			// The stored copy was returned as-is — the store row already
			// matches. A STALE provisioning error from a previous pass
			// is cleared here (a no-churn pass never goes through
			// saveAgentMailIdentity): a provider that recovered
			// shouldn't keep showing as broken in the admin's list.
			if prev := storedRows[o.Ref.Handle]; prev != nil && prev.LastError != "" {
				if perr := a.srv.SetAgentMailIdentityError(o.Ref.Handle, ""); perr != nil {
					log.Printf("agent mail: %s: clear error: %v", o.Ref.Handle, perr)
				}
			}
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
	Handle           string `json:"handle"`
	Address          string `json:"address"`
	LastMailAt       string `json:"last_mail_at"`
	LastError        string `json:"last_error"`
	HasPassword      bool   `json:"has_password"`
	LastInboundAt    string `json:"last_inbound_at"`
	LastReceiveError string `json:"last_receive_error"`
	// The two inbound watermarks (the v8): last_uid is the highest UID
	// READ from IMAP, last_processed_uid the highest bevin acted on.
	// Their gap is the chase window — mail read but not yet processed
	// (re-examined every pass, capped); a healthy mailbox sits at 0.
	ImapLastUID          int `json:"imap_last_uid"`
	ImapLastProcessedUID int `json:"imap_last_processed_uid"`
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
			Handle:               id.Handle,
			Address:              id.Address,
			LastMailAt:           id.LastMailAt,
			LastError:            id.LastError,
			HasPassword:          id.SmtpPass != "" || id.ImapPass != "",
			LastInboundAt:        id.LastInboundAt,
			LastReceiveError:     id.LastReceiveError,
			ImapLastUID:          id.ImapLastUID,
			ImapLastProcessedUID: id.ImapLastProcessedUID,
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
// - SERIALIZATION — the lock is held across the whole SMTP session:
// exactly one send is in flight at a time, ever. A single assistant
// message can request up to 10 tool calls, and a user's conversations
// (and other users') run in parallel — without the gate those would
// be concurrent SMTP sessions from one domain, the exact traffic
// shape that gets a domain flagged as a spam bot.
// - SPACING — at least SendIntervalSeconds between two completed
// sends (domain-wide), so a burst leaves the domain as a paced
// stream, not a flood.
// - RECIPIENT COOLDOWN — a repeat send to the same recipient within
// RecipientCooldownSeconds (default 120 s, always on — Normalize maps
// 0/negative to the default) is throttled (a structured result to the
// model, no SMTP) — the anti-repeat-spam guard.
// - CONVERSATION BUDGET — at most SendCapPerWindow successful sends
// per conversation within the sliding SendWindowSeconds window — the
// runaway guard (a looping task conversation gets a budget and a
// "stop and report to the user" result).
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
// bodyMarkdown is the markdown source (the default: the plain part, and
// the HTML is rendered from it); bodyHTML, when non-empty, selects the
// raw-HTML mode — the model's layout markup goes out VERBATIM as the HTML
// part (no render, no escape), and the plain part is derived from it
// (agentmail.TextFromHTML) unless bodyMarkdown is given alongside as the
// better plain version. The security posture is documented at the tool
// (the threat model is model-output → the user's chosen recipient — no
// public surface). attachments are the executor's read files (basename +
// bytes) — mapped to the data plane's OutboundAttachment; presentation is
// that layer's. Returns the from address (the tool's result text) and an
// error the tool reports to the model. Runs on the turn's goroutine under
// the turn's context — a dead SMTP relay must not hang the turn.
func (a *App) sendAgentMail(ctx context.Context, handle, convID, to, subject, bodyMarkdown, bodyHTML string, attachments []agent.MailAttachment) (string, error) {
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
		ref := agentmail.UserRef{Handle: u.Handle, DisplayName: u.DisplayName}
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
	fromName := displayNameOrHandle(u.DisplayName, u.Handle) + "'s bevin"
	mid := agentmail.UnstampedMessageID(cfg.Domain)
	// The body, by mode: markdown (default) renders to the HTML part;
	// raw HTML (body_html non-empty) goes out verbatim and its plain part
	// is derived (the text-only client reads the message, and a text
	// client must never see HTML source).
	var html string
	plain := bodyMarkdown
	if strings.TrimSpace(bodyHTML) != "" {
		html = bodyHTML
		if strings.TrimSpace(bodyMarkdown) == "" {
			plain = agentmail.TextFromHTML(bodyHTML)
		}
	} else {
		html = agentmail.RenderHTML(bodyMarkdown)
	}
	if convID != "" {
		mid = agentmail.StampedMessageID(convID, cfg.Domain)
		html = agentmail.WithConversationStamp(html, convID)
	}
	atts := make([]agentmail.OutboundAttachment, len(attachments))
	for i, at := range attachments {
		atts[i] = agentmail.OutboundAttachment{Name: at.Name, Data: at.Data}
	}
	if err := a.gatedSend(ctx, cfg, handle, convID, to, func() error {
		return agentmail.SendAs(ctx, identity, agentmail.Message{
			To:          to,
			Subject:     subject,
			Plain:       plain,
			HTML:        html,
			MessageID:   mid,
			FromName:    fromName,
			Attachments: atts,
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

// displayNameOrHandle falls back to the handle for a blank display name
// (the From name is "<display>'s bevin"). The display name stays PLAIN
// even when two users share it: uniqueness
// lives in the address (the handle is the local part) and in bevin's
// handle-keyed identity rows — not in the visible name.
func displayNameOrHandle(display, handle string) string {
	if d := strings.TrimSpace(display); d != "" {
		return d
	}
	return handle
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
	if id == nil || id.SmtpPass == "" {
		// An error-only row (provisioning failing, no credentials yet)
		// is not a provisioned mailbox — revealing an empty password
		// would be worse than the refusal.
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no agent mailbox provisioned for that user"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"handle": id.Handle, "address": id.Address, "password": id.SmtpPass})
}

// ---- the receive path (stage 3: the data plane behind the IMAP poll) ----
//
// The receive pass reads each user's INBOX with a hand-rolled IMAP
// client (internal/agentmail's FetchInbox — stdlib only) and routes the
// STAMPED mail back into bevin: the conversation stamp is recovered from
// the reply's own Message-ID (when a relay preserved it), the RFC 5322
// thread headers (In-Reply-To / References — the parent carries bevin's
// stamp; the source that survives Gmail's ID regeneration and comment
// stripping), or the HTML-comment fallback (tertiary), and the mail
// wakes its conversation as a user message.
//
// The TWO watermarks make a routing failure recoverable instead of
// silent: the READ mark advances over everything fetched, the PROCESSED
// mark only over what bevin acted on (routed+woken, or definitively
// skipped as malformed/empty). The next pass searches from the
// PROCESSED mark, so mail that was read but not processed (a routing
// miss, a pass that died before recording) is re-examined every pass —
// a later fixed routing picks it up retroactively — instead of the old
// single watermark advancing past it and the message vanishing (the
// live Gmail incident: stripped comment + nested parts = "unstamped" =
// advanced over, never retried, nothing logged). Unsolicited mail is
// logged when skipped and re-examined within the (capped) chase window;
// it stays in the mailbox, owned by its recipient.

// maybeReceiveAgentMail runs a receive pass when the section is
// configured AND the configured IMAP poll interval has elapsed since the
// last pass (or no pass has run yet). Same sensor-tick discipline as the
// reconciler: a pass that errored still counts as a pass — the poll
// interval is the retry cadence for a dead relay, not the 5-second tick.
// Single goroutine, no lock.
func (a *App) maybeReceiveAgentMail(last *time.Time) {
	cfg := a.liveCfg().AgentMail
	if !cfg.Configured() {
		return
	}
	interval := time.Duration(cfg.ImapPollIntervalSeconds) * time.Second
	if interval < 5*time.Second {
		interval = 5 * time.Second
	}
	if !last.IsZero() && time.Since(*last) < interval {
		return
	}
	a.receiveAgentMail()
	*last = time.Now()
}

// receiveAgentMail is one receive pass over every provisioned mailbox.
// Mailboxes are polled SEQUENTIALLY in one pass (like the reconciler, one
// pass = one bounded burst of network activity; the IMAP sessions are
// read-only and independent, so no gate is needed — the send gate paces
// the OUTBOUND side, where the shared resource is the domain's sending
// reputation). A per-mailbox failure is recorded on that mailbox's row
// and the pass moves on.
func (a *App) receiveAgentMail() {
	cfg := a.liveCfg().AgentMail
	if !cfg.Configured() {
		return
	}
	ids, err := a.srv.ListAgentMailIdentities()
	if err != nil {
		log.Printf("agent mail: receive: list identities: %v", err)
		return
	}
	for _, id := range ids {
		// A half-provisioned row (no address or no IMAP credential) is the
		// reconciler's to finish — the receive pass cannot use it.
		if id.Address == "" || id.ImapPass == "" {
			continue
		}
		a.receiveMailbox(cfg, id)
	}
}

// receiveMailbox is one mailbox's pass: a single read-only IMAP session
// (bounded — a hung relay must not hang the loop), routing of the
// stamped mail, and the watermark advance (SetAgentMailInbound is
// monotonic on BOTH marks, so a pass can never roll state back).
//
// The pass searches from the PROCESSED mark (the chase window, capped):
// everything between the two watermarks — read but not processed — is
// re-examined on every pass until it routes. Routed mail advances the
// processed mark past itself immediately, so a re-fetched window never
// re-wakes mail that was already delivered (the wake is at-least-once
// only in the pre-existing crash-before-record gap, as before).
func (a *App) receiveMailbox(cfg config.AgentMail, id *store.AgentMailIdentity) {
	// The mailbox belongs to a USER: a deleted account has nothing to
	// wake, and the admin is not a user (its row, if any, is skipped).
	u, err := a.srv.GetUser(id.Handle)
	if err != nil || u == nil || u.Role == "admin" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	identity := agentmail.Identity{
		Handle:   id.Handle,
		Address:  id.Address,
		ImapHost: agentmail.ImapHostFor(cfg),
		ImapPort: cfg.ImapPort,
		ImapUser: id.Address,
		ImapPass: id.ImapPass,
	}
	// The chase window: the search starts above the PROCESSED mark (not
	// the READ mark) — new mail, plus everything read-but-unprocessed
	// (a routing miss, a pass that died before recording). If the
	// window outran the cap (a mailbox flooded with un-routable mail),
	// the oldest excess is ABANDONED — the processed mark advances past
	// it, logged — so the pass stays O(cap) and the divergence the
	// admin sees stays bounded.
	sinceUID := id.ImapLastProcessedUID
	if gap := id.ImapLastUID - sinceUID; gap > agentMailChaseCap {
		abandoned := sinceUID + 1
		sinceUID = id.ImapLastUID - agentMailChaseCap
		log.Printf("agent mail: %s: %d unprocessed UIDs exceed the chase cap of %d — abandoning UIDs %d..%d (not re-examined)", id.Handle, gap, agentMailChaseCap, abandoned, sinceUID)
	}
	res, err := agentmail.FetchInbox(ctx, identity, uint32(sinceUID))
	if err != nil {
		// Pass-level failure: record the error, advance NO mark (the
		// current values under MAX() are a no-op). The next pass
		// retries the whole window — nothing routed this pass (the
		// fetch all-or-nothing contract: a mid-pass failure returns an
		// error, not a partial result), so nothing can be double-woken.
		if perr := a.srv.SetAgentMailInbound(id.Handle, id.ImapLastUID, id.ImapLastProcessedUID, "", err.Error()); perr != nil {
			log.Printf("agent mail: %s: record receive error: %v", id.Handle, perr)
		}
		log.Printf("agent mail: %s: receive: %v", id.Handle, err)
		return
	}
	if res == nil {
		return // nothing above the processed mark — no mark movement
	}
	// The READ mark: the highest UID this pass saw (fetched, parsed,
	// or skipped — a transport fact).
	lastRead := id.ImapLastUID
	for _, m := range res.Messages {
		if int(m.UID) > lastRead {
			lastRead = int(m.UID)
		}
	}
	for _, uid := range append(res.Unparseable, res.Empty...) {
		if int(uid) > lastRead {
			lastRead = int(uid)
		}
	}
	routedAt := ""
	var missed []uint32 // fetched + parsed + no stamp: they BLOCK the processed mark
	for _, m := range res.Messages {
		// The routing chain: the reply's own Message-ID (stamped when
		// a relay preserved it), then the thread headers (the reply's
		// parent carries bevin's stamp — the source that survives
		// Gmail regenerating the reply's ID and stripping the comment
		// from the quoted original), then the HTML comment (tertiary —
		// a relay that rewrote the ID but kept the comment).
		convID, source, ok := agentmail.ConvIDFromReplyChain(m.MessageID, m.InReplyTo, m.References)
		if !ok {
			convID, ok = agentmail.ConvIDFromHTML(m.HTML)
			if ok {
				source = "html-comment"
			}
		}
		if !ok {
			// A routing MISS: logged (the old behavior skipped
			// silently) and NOT acted on — the UID blocks the
			// processed mark, so the chase window re-examines it
			// every pass until it routes or the cap abandons it.
			log.Printf("agent mail: %s: UID %d from %q: no conversation stamp in Message-ID, thread headers, or HTML — skipped (subject: %q)", id.Handle, m.UID, m.From, m.Subject)
			missed = append(missed, m.UID)
			continue
		}
		// Re-fetch idempotency: the chase window re-fetches UIDs
		// above the processed mark EVERY pass, so a message that
		// already routed (above the mark, in the window) must not
		// wake a second time. A message with no Message-ID header
		// cannot be deduped — it wakes (the at-least-once tail).
		if m.MessageID != "" {
			seen, serr := a.srv.IsAgentMailSeen(id.Handle, m.MessageID)
			if serr != nil {
				log.Printf("agent mail: %s: UID %d: check processed mail: %v (waking anyway)", id.Handle, m.UID, serr)
			} else if seen {
				log.Printf("agent mail: %s: UID %d already processed (Message-ID %s) — not waking again", id.Handle, m.UID, m.MessageID)
			} else {
				if a.agentMailWake != nil {
					wakeText, wakeImages := mailWake(m, a.mailImageSaver(id.Handle, convID))
					a.agentMailWake(id.Handle, convID, wakeText, wakeImages)
				}
				if perr := a.srv.MarkAgentMailSeen(id.Handle, m.MessageID, nowUTCStr()); perr != nil {
					log.Printf("agent mail: %s: UID %d: record processed mail: %v", id.Handle, m.UID, perr)
				}
				log.Printf("agent mail: %s: UID %d routed to %s via %s (from %q)", id.Handle, m.UID, convID, source, m.From)
				routedAt = nowUTCStr()
			}
		} else {
			if a.agentMailWake != nil {
				wakeText, wakeImages := mailWake(m, a.mailImageSaver(id.Handle, convID))
				a.agentMailWake(id.Handle, convID, wakeText, wakeImages)
			}
			log.Printf("agent mail: %s: UID %d routed to %s via %s (from %q; no Message-ID — not deduped)", id.Handle, m.UID, convID, source, m.From)
			routedAt = nowUTCStr()
		}
	}
	// The PROCESSED mark: the highest UID at which everything below
	// it was ACTED on — routed (or a re-fetch of routed mail,
	// deduped), or definitively skipped (an empty payload). A
	// routing miss or an unparsable payload BLOCKS the mark: it
	// stays in the chase window and is re-examined on the next
	// pass. (The mark starts at the search boundary — the cap's
	// abandoned excess counts as definitively done — and the
	// store's MAX() keeps it monotonic regardless.)
	minBlocked := lastRead + 1
	for _, uid := range append(res.Unparseable, missed...) {
		if int(uid) < minBlocked {
			minBlocked = int(uid)
		}
	}
	lastProcessed := sinceUID
	if p := minBlocked - 1; p > lastProcessed {
		lastProcessed = p
	}
	if lastProcessed > lastRead {
		lastProcessed = lastRead
	}
	// Record the pass (a healthy pass clears last_receive_error;
	// routedAt == "" preserves the stored last_inbound_at).
	if perr := a.srv.SetAgentMailInbound(id.Handle, lastRead, lastProcessed, routedAt, ""); perr != nil {
		log.Printf("agent mail: %s: record receive state: %v", id.Handle, perr)
	}
}

// agentMailChaseCap bounds the re-examination window (see
// receiveMailbox): a mailbox flooded with un-routable mail still costs
// at most cap FETCHes per pass, and the abandoned excess is logged.
const agentMailChaseCap = 500

// mailBodyCap is the wake text's body cap in runes (an 8 MiB email must
// not eat the conversation's context) — the inlined text attachments
// share the same number as their TOTAL budget (all of them together).
const mailBodyCap = 20000

// maxMailTextAttachments bounds the text attachments inlined into one
// wake text (the rest ride the summary named-only — the same "4" the
// chat's image contract uses, per kind).
const maxMailTextAttachments = 4

// mailWake builds the wake pair for one received message: the user
// message text (the [agent mail] routing header — the marker tells the
// model this is external mail, not the user's own web input — + the
// sender headers + the body + the attachment summary + inlined text
// attachments) and the turn's images (the message's image attachments —
// the pointer form when the saver lands them, the bytes otherwise). The
// body prefers text/plain; the HTML part is the fallback (it is also
// where the stamp comment lives, so an HTML-only reply still routes).
//
// Attachment handling, one pass, in document order: image/* parts land
// in the conversation's ACTIVE workspace's attachments/ at wake time
// (the saveChatImage landing, through the save seam — a user-provided
// file: searchable, user-owned, surviving conversation delete) and
// attach to the turn as the POINTER form (the user-environment path —
// the wake line and the stored row's marker both carry it), under the
// CHAT's image contract (maxImagesPerMsg of maxImageBytes each — the
// same limits a chat upload gets, defined in server.go); a part the
// saver cannot land (or no saver is wired) rides its bytes — the
// graceful fallback; text/* parts that carry a filename are inlined
// under a shared mailBodyCap rune budget (first
// maxMailTextAttachments); everything else is NAMED ONLY — without the
// summary line the model could not even tell the user one arrived.
//
// save is the WAKE-TIME LANDING seam (a.mailImageSaver at the production
// call sites; nil in fixtures without an agent): it lands one image in
// the conversation's active workspace's attachments/ and reports the
// final name + the user-environment path.
func mailWake(m agentmail.Inbound, save func(origName string, data []byte) (finalName, userPath string, ok bool)) (string, []agent.TurnImage) {
	body := m.PlainText
	if strings.TrimSpace(body) == "" {
		body = m.HTML
	}
	body = capRunes(body, mailBodyCap)
	var images []agent.TurnImage
	var sb, tb strings.Builder
	textBudget := mailBodyCap
	inlined := 0
	for _, a := range m.Attachments {
		label := a.Name
		if label == "" {
			label = a.MediaType
		}
		switch {
		case a.ImageData != nil && len(a.ImageData) <= maxImageBytes && len(images) < maxImagesPerMsg:
			// The WAKE-TIME LANDING (the image-path standard's mail
			// half): the image goes to the active workspace's
			// attachments/ (the saveChatImage landing — user-provided
			// files live there), and the wake line carries the path.
			if save != nil {
				if finalName, userPath, ok := save(a.Name, a.ImageData); ok {
					images = append(images, agent.TurnImage{
						Name:     finalName,
						MimeType: a.MediaType,
						Path:     userPath,
						Source:   "mail",
					})
					fmt.Fprintf(&sb, "- %s (%s, %s) — saved to %s (view it with image_analyze)\n", label, a.MediaType, humanByteSize(a.Size), userPath)
					continue
				}
			}
			images = append(images, agent.TurnImage{
				Name:     a.Name,
				MimeType: a.MediaType,
				Data:     a.ImageData,
				Source:   "mail",
			})
			fmt.Fprintf(&sb, "- %s (%s, %s) — attached to this message (view it with image_analyze)\n", label, a.MediaType, humanByteSize(a.Size))
		case a.TextData != "" && inlined < maxMailTextAttachments:
			inlined++
			fmt.Fprintf(&sb, "- %s (%s, %s) — content inlined below\n", label, a.MediaType, humanByteSize(a.Size))
			content := a.TextData
			if rn := len([]rune(content)); rn > textBudget {
				content = capRunes(content, textBudget)
			}
			textBudget -= len([]rune(content))
			fmt.Fprintf(&tb, "\n--- %s (text attachment) ---\n%s\n", label, content)
		default:
			note := "bevin cannot read its contents"
			if a.ImageData != nil {
				note = "over the chat's image limit — not attached"
			}
			fmt.Fprintf(&sb, "- %s (%s, %s) — named only: %s\n", label, a.MediaType, humanByteSize(a.Size), note)
		}
	}
	var b strings.Builder
	b.WriteString("[agent mail] An email has arrived in this conversation's mailbox.\n\n")
	if m.From != "" {
		b.WriteString("From: " + m.From + "\n")
	}
	if m.Subject != "" {
		b.WriteString("Subject: " + m.Subject + "\n")
	}
	if m.Date != "" {
		b.WriteString("Received: " + m.Date + "\n")
	}
	b.WriteString("\n" + body)
	if len(m.Attachments) > 0 {
		b.WriteString("\nAttachments:\n")
		b.WriteString(sb.String())
		b.WriteString(tb.String())
	}
	return b.String(), images
}

// mailImageSaver is mailWake's save seam built at a wake: the
// saveChatImage landing (the same name authority + P12 row as a chat
// upload) into the conversation's ACTIVE workspace's attachments/ dir.
// nil when the landing cannot resolve — no agent wired (testApp
// fixtures), no user store, no conversation, or no active workspace:
// the images then ride their bytes (the legacy form, the wake line says
// so).
func (a *App) mailImageSaver(handle, convID string) func(origName string, data []byte) (string, string, bool) {
	if a.ag == nil {
		return nil
	}
	us, err := a.ag.UserStoreFor(handle)
	if err != nil {
		return nil
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		return nil
	}
	wsID := agent.ActiveWorkspaceID(us, conv.WorkspaceID)
	if wsID == "" {
		return nil
	}
	u, err := a.srv.GetUser(handle)
	if err != nil {
		return nil
	}
	return func(origName string, data []byte) (string, string, bool) {
		att, err := a.saveChatImage(u, us, wsID, origName, data)
		if err != nil {
			log.Printf("agent mail: %s: mail image %q: %v (riding its bytes)", handle, origName, err)
			return "", "", false
		}
		return att.Name, att.UserPath, true
	}
}

// humanByteSize renders a byte count in the wake text's units.
func humanByteSize(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// capRunes truncates s to at most max runes, marking the truncation.
func capRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "\n…[truncated]"
}

// wakeAgentMailTurn is the PRODUCTION wake (wired as a.agentMailWake in
// NewNormal): the received mail is delivered to its conversation as a
// user message — a DETACHED turn. The poll pass must never block on a
// model call ("conversations run detached"), and a concurrent
// interactive turn on the same conversation serializes inside the
// scheduler's model pool, so the two cannot interleave mid-turn.
func (a *App) wakeAgentMailTurn(handle, convID, wakeText string, images []agent.TurnImage) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		if _, _, err := a.ag.Turn(ctx, handle, convID, wakeText, images, nil, 0); err != nil {
			log.Printf("agent mail: %s: wake %s: %v", handle, convID, err)
		}
	}()
}
