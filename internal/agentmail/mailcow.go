package agentmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
)

// Mailcow is the v1 agent-mail provider: mailcow: dockerized's REST API
// (X-API-Key auth). Only the CONTROL PLANE lives here — mailbox lifecycle.
// The API facts this client is written against (mailcow's openapi.yaml):
//
//   - auth: the X-API-Key header; 401 = key rejected, 403 = insufficient.
//   - write calls return HTTP 200 even on logical failure — the body's
//     "type" field is the verdict ("success" vs "error"/"danger"), and
//     "msg" is a language key, alone or with its placeholder values.
//   - add/mailbox takes client-supplied passwords (password + password2,
//     policy-checked) and the response NEVER returns a generated password —
//     bevin generates and owns the credentials.
//   - edit/mailbox takes {items: [address], attr: {...}} and attr supports
//     password/password2 (the credential-regeneration path).
//   - delete/mailbox takes {items: [address]} (or a bare address).
//   - get/mailbox/all lists mailboxes as [{username, domain, ...}] — or
//     "{}" when the caller manages none (decode accordingly).
//     get/mailbox/all/{domains} with an UNKNOWN domain returns ALL of the
//     caller's mailboxes, so a pass lists once and diffs client-side.
//   - get/domain/{name} returns the domain object for an existing domain.
type Mailcow struct {
	cfg  config.AgentMail
	http *http.Client
}

// NewMailcow builds the mailcow provider. BaseURL/APIKey/Domain are required
// (the config layer enforces them when enabled — this is the runtime's
// defensive read).
func NewMailcow(cfg config.AgentMail) (*Mailcow, error) {
	if cfg.BaseURL == "" || cfg.APIKey == "" || cfg.Domain == "" {
		return nil, errors.New("agent mail (mailcow): base_url, api_key and domain are required")
	}
	return &Mailcow{
		cfg:  cfg,
		http: &http.Client{Timeout: 30 * time.Second},
	}, nil
}

// Verify checks the connection: the API key is accepted and the domain
// exists. Read-only.
func (m *Mailcow) Verify(ctx context.Context) error {
	var payload any
	if err := m.call(ctx, http.MethodGet, "/api/v1/get/domain/"+url.PathEscape(m.cfg.Domain), nil, &payload); err != nil {
		return err
	}
	// An existing domain decodes to its object; a missing one does not carry
	// the domain's fields (an error-shaped message or an empty body).
	obj, ok := payload.(map[string]any)
	if !ok {
		return fmt.Errorf("mailcow: domain %s not found (create it in the provider first — bevin never manages domains)", m.cfg.Domain)
	}
	if t, _ := obj["type"].(string); t == "error" || t == "danger" {
		return fmt.Errorf("mailcow: domain %s: %s", m.cfg.Domain, flattenMsg(obj["msg"]))
	}
	if _, hasAddress := obj["address"]; !hasAddress {
		return fmt.Errorf("mailcow: domain %s not found (create it in the provider first — bevin never manages domains)", m.cfg.Domain)
	}
	return nil
}

// Reconcile is mailcow's optimal access pattern: there is no per-address
// existence endpoint, so the pass lists ONCE (one get/mailbox/all, no
// matter the user count) and diffs the desired set against it, writing
// only where something changed. The list is a point-in-time view: an
// out-of-band delete after the list is caught by the next pass's fresh
// list; a create after the list hits the object_exists recovery. Per-user
// failures live on the Outcome; the pass continues.
func (m *Mailcow) Reconcile(ctx context.Context, desired []Desired) ([]Outcome, error) {
	outcomes := make([]Outcome, 0, len(desired))
	if len(desired) == 0 {
		return outcomes, nil // nothing to diff against — no list call
	}
	snapshot, err := m.ListMailboxes(ctx)
	if err != nil {
		return nil, fmt.Errorf("mailcow: list mailboxes: %w", err)
	}
	for _, d := range desired {
		outcomes = append(outcomes, m.ensureOne(ctx, d, snapshot))
	}
	return outcomes, nil
}

// ensureOne is the per-user reconcile step (create / reset / no-churn).
// Its failure lives on the Outcome, never as a pass error.
func (m *Mailcow) ensureOne(ctx context.Context, d Desired, snapshot map[string]mailboxEntry) Outcome {
	ref := d.Ref
	local := localPart(m.cfg.LocalPartTemplate, ref.Handle)
	address := local + "@" + m.cfg.Domain
	// The name the mailbox should carry. The SERVER decides the display
	// name (disambiguating collisions with the handle) — the provider
	// just registers what it's given; a blank display falls back to the
	// handle.
	desiredName := ref.DisplayName
	if desiredName == "" {
		desiredName = ref.Handle
	}

	base := m.identityBase(address)
	base.Handle = ref.Handle
	if stored := d.Stored; stored != nil && stored.Address == address && stored.SmtpPass != "" && stored.ImapPass != "" {
		if e, ok := snapshot[address]; ok {
			// No churn: the stored credentials are still the live ones.
			out := Outcome{Ref: ref, Identity: mergeStored(base, stored)}
			// NAME DRIFT: a collision appeared or went away since the
			// mailbox was created (the display name is recomputed every
			// pass). Refresh the registered name with one edit — a
			// cosmetic field: a failure is logged and simply retried on
			// the next pass (the drift stays visible on every list),
			// never failing the (still valid) credentials. An empty
			// listed name (an older API that omits it) can't be judged.
			if e.name != "" && e.name != desiredName {
				if err := m.callWrite(ctx, http.MethodPost, "/api/v1/edit/mailbox", map[string]any{
					"items": []string{address},
					"attr":  map[string]any{"name": desiredName},
				}); err != nil {
					log.Printf("mailcow: refresh %s's name: %v (the credentials are unaffected; retried next pass)", address, err)
				} else {
					out.Changed = true
				}
			}
			return out
		}
		// The provider copy is gone (deleted out of band): fall through
		// and create fresh (the stored password is dead anyway).
	}

	pass, err := generatePassword()
	if err != nil {
		return Outcome{Ref: ref, Err: err}
	}
	if _, exists := snapshot[address]; exists {
		// Exists on the provider side but bevin has no usable credentials:
		// regenerate (the API cannot read a password back). The reset is
		// the only way to re-capture the credential — and the same write
		// refreshes the name (one edit, not two).
		if err := m.callWrite(ctx, http.MethodPost, "/api/v1/edit/mailbox", map[string]any{
			"items": []string{address},
			"attr":  map[string]any{"password": pass, "password2": pass, "name": desiredName},
		}); err != nil {
			return Outcome{Ref: ref, Err: fmt.Errorf("regenerate %s's credentials: %w", address, err)}
		}
	} else {
		err = m.callWrite(ctx, http.MethodPost, "/api/v1/add/mailbox", map[string]any{
			"local_part": local,
			"domain":     m.cfg.Domain,
			"name":       desiredName,
			"password":   pass,
			"password2":  pass,
			"quota":      m.cfg.MailboxQuotaMiB,
			"active":     1,
			"tags":       []string{"bevin"},
		})
		if err != nil {
			// object_exists can land between the list and the create (a
			// concurrent pass): recover as a reset (name included).
			if errors.Is(err, errMailcowExists) {
				if err2 := m.callWrite(ctx, http.MethodPost, "/api/v1/edit/mailbox", map[string]any{
					"items": []string{address},
					"attr":  map[string]any{"password": pass, "password2": pass, "name": desiredName},
				}); err2 != nil {
					return Outcome{Ref: ref, Err: fmt.Errorf("create %s: %w (recovery reset: %v)", address, err, err2)}
				}
			} else {
				return Outcome{Ref: ref, Err: fmt.Errorf("create %s: %w", address, err)}
			}
		}
	}
	id := base
	id.SmtpPass = pass
	id.ImapPass = pass
	return Outcome{Ref: ref, Identity: id, Changed: true}
}

// Revoke deletes the user's mailbox (all data, provider-side).
func (m *Mailcow) Revoke(ctx context.Context, ref UserRef) error {
	address := localPart(m.cfg.LocalPartTemplate, ref.Handle) + "@" + m.cfg.Domain
	err := m.callWrite(ctx, http.MethodPost, "/api/v1/delete/mailbox", map[string]any{
		"items": []string{address},
	})
	if err != nil && strings.Contains(err.Error(), "not_found") {
		return nil // already gone — revoke is idempotent
	}
	return err
}

// ---- plumbing ----

// identityBase returns the Identity with everything except the passwords
// (derived from the config — the hosts default to the base URL's host).
func (m *Mailcow) identityBase(address string) Identity {
	return Identity{
		Address:  address,
		SmtpHost: smtpHostOrDefault(m.cfg),
		SmtpPort: m.cfg.SmtpPort,
		SmtpUser: address,
		ImapHost: m.ImapHostOrDefault(),
		ImapPort: m.cfg.ImapPort,
		ImapUser: address,
	}
}

// smtpHostOrDefault resolves a blank SMTP host to the base URL's host (the
// config layer leaves the hosts blank by design — one address, two ports).
func smtpHostOrDefault(c config.AgentMail) string {
	return SmtpHostFor(c)
}

// ImapHostOrDefault is the ImapHost accessor with the same blank-defaults-to-
// base-host rule (kept on the provider side; the config field stays raw).
func (m *Mailcow) ImapHostOrDefault() string {
	return ImapHostFor(m.cfg)
}

// mergeStored overlays stored credentials onto the config-derived base.
func mergeStored(base Identity, s *Stored) Identity {
	base.SmtpPass = s.SmtpPass
	base.ImapPass = s.ImapPass
	return base
}

// errMailcowExists marks the provider's object_exists refusal (the
// concurrent-create recovery in EnsureIdentity).
var errMailcowExists = errors.New("object exists")

// mailboxEntry is one listed mailbox: its registered display name (the
// provider's GAL name — the Reconcile's name-drift source). The name is
// best-effort: an API that omits it yields an empty string (the drift
// check then skips, rather than guess).
type mailboxEntry struct {
	name string
}

// ListMailboxes lists the caller's mailboxes once and returns the
// address set — mailcow's Reconcile diff source (an implementation
// detail, not on the Provider interface).
func (m *Mailcow) ListMailboxes(ctx context.Context) (map[string]mailboxEntry, error) {
	var payload any
	if err := m.call(ctx, http.MethodGet, "/api/v1/get/mailbox/all", nil, &payload); err != nil {
		return nil, err
	}
	set := map[string]mailboxEntry{}
	list, ok := payload.([]any)
	if !ok {
		return set, nil // "{}" — the caller manages no mailboxes
	}
	for _, item := range list {
		mb, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if addr, ok := mb["username"].(string); ok {
			e := mailboxEntry{}
			if n, ok := mb["name"].(string); ok {
				e.name = n
			}
			set[addr] = e
		}
	}
	return set, nil
}

// call performs one API call and decodes the JSON body into out (when
// non-nil). HTTP-level failures (401/403/other) are errors; logical write
// failures are NOT checked here (write calls return 200 — callWrite does).
func (m *Mailcow) call(ctx context.Context, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(m.cfg.BaseURL, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", m.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := m.http.Do(req)
	if err != nil {
		return fmt.Errorf("mailcow: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("mailcow: reading %s %s: %w", method, path, err)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("mailcow: API key rejected (401) — check the agent_mail api_key")
	case resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("mailcow: API key lacks permission (403)")
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return fmt.Errorf("mailcow: %s %s: HTTP %d: %s", method, path, resp.StatusCode, snippet(b))
	}
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("mailcow: decoding %s %s: %w (body: %s)", method, path, err, snippet(b))
		}
	}
	return nil
}

// callWrite is call + the write-call verdict: mailcow answers 200 even on
// logical failure, so the body's "type" field decides (and "msg" carries a
// language key, alone or with its placeholders).
func (m *Mailcow) callWrite(ctx context.Context, method, path string, body any) error {
	var payload map[string]any
	if err := m.call(ctx, method, path, body, &payload); err != nil {
		return err
	}
	switch payload["type"] {
	case "success":
		return nil
	case "error", "danger":
		msg := flattenMsg(payload["msg"])
		if strings.Contains(msg, "object_exists") || strings.Contains(msg, "already") {
			return fmt.Errorf("mailcow: %s: %w", msg, errMailcowExists)
		}
		return fmt.Errorf("mailcow: %s", msg)
	default:
		// A write answer without a verdict is malformed — treat as failure
		// (a create silently unverified is worse than a loud retry).
		return fmt.Errorf("mailcow: unexpected response to %s %s: %s", method, path, snippetFromMap(payload))
	}
}

// flattenMsg renders mailcow's msg field (a language key alone, or a list
// mixing the key and its placeholder values) into one readable string.
func flattenMsg(msg any) string {
	switch v := msg.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, p := range v {
			if s, ok := p.(string); ok {
				parts = append(parts, s)
			} else if p != nil {
				parts = append(parts, fmt.Sprintf("%v", p))
			}
		}
		return strings.Join(parts, " ")
	case nil:
		return "no message"
	default:
		return fmt.Sprintf("%v", v)
	}
}

// snippet bounds a raw body for error messages.
func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

func snippetFromMap(m map[string]any) string {
	b, _ := json.Marshal(m)
	return snippet(b)
}
