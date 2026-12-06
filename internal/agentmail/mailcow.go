package agentmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
)

// Mailcow is the v1 agent-mail provider: mailcow: dockerized's REST API
// (X-API-Key auth). Only the CONTROL PLANE lives here — mailbox lifecycle.
// The API facts this client is written against, VERIFIED against a live
// instance (and the current master's json_api.php / route tests):
//
//   - auth: the X-API-Key header; 401 = key rejected, 403 = read-only
//     key on a write route (or insufficient access).
//   - write answers are a JSON ARRAY with one VERDICT OBJECT per
//     addressed object: {"type": success|error|danger, "msg": <key or
//     [key, ...placeholders]>, "log": [...]}. The handlers echo the
//     session's return list, so even a single-item add/edit/delete is
//     wrapped in an array (some older builds answer a bare object —
//     callWrite accepts both).
//   - add/mailbox takes a FLAT object (local_part, domain, name,
//     password, password2, quota, active, tags, ...); the response never
//     returns a password — bevin generates and owns the credentials.
//   - edit/mailbox takes {"items": [address], "attr": {...}}; attr
//     supports password/password2 (the credential-regeneration path).
//   - delete/mailbox takes a BARE JSON ARRAY of addresses: the API
//     json-decodes the WHOLE body into the username list (a
//     {"items": [...]} wrapper object is misparsed — each "address"
//     becomes an array, fails the email validation, and answers
//     access_denied).
//   - a delete of a MISSING mailbox has NO not_found verdict: the
//     handler's object-access check fails on the non-existent address
//     and answers ONE danger verdict "access_denied". Idempotency is
//     therefore established from the list, not the delete's msg.
//   - get/mailbox/all lists mailboxes as [{username, domain, ...}] —
//     each entry is a FULL mailbox-details object (the API loops
//     mailbox_details per box), so the box's `tags` ride along (a
//     string array; the key is absent when the box has no tags) — or
//     "​{}" when nothing is listed. The bundled openapi documents
//     only /all/{domain}, but the bare /all is the route the API's own
//     route test covers ("walks all domains") and the live API serves.
//   - get/mailbox/{address} (the FULL local@domain as the route
//     argument) answers the single mailbox-details object (tags
//     included); a missing box answers without a tags field. Used for
//     the tags read the create-race recovery needs (the box is not in
//     the pass's list snapshot).
//   - tags live in a SEPARATE table (tags_mailbox, one row per
//     tag_name); add/mailbox's `tags` array is written there. The
//     bevin tag is bevin's ownership mark (see bevinTag).
//   - get/domain/{name} for an EXISTING domain answers the single domain
//     object — the name lives in "domain_name" (NOT "address"); an
//     UNKNOWN domain answers "{}" (HTTP 200).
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
	// An existing domain decodes to its object (the name in
	// "domain_name"); a missing one decodes to an empty object
	// ("{}" — HTTP 200, no domain fields).
	obj, ok := payload.(map[string]any)
	if !ok {
		return fmt.Errorf("mailcow: domain %s not found (create it in the provider first — bevin never manages domains)", m.cfg.Domain)
	}
	if t, _ := obj["type"].(string); t == "error" || t == "danger" {
		return fmt.Errorf("mailcow: domain %s: %s", m.cfg.Domain, flattenMsg(obj["msg"]))
	}
	if _, hasName := obj["domain_name"]; !hasName {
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

// ensureOne is the per-user reconcile step (create / adopt / no-churn /
// refuse). Its failure lives on the Outcome, never as a pass error.
// "Adopt" is the credential regeneration of an EXISTING mailbox bevin
// owns (the bevin tag) — the only provider modification this function
// makes beyond a create; a foreign existing mailbox is refused, never
// touched.
func (m *Mailcow) ensureOne(ctx context.Context, d Desired, snapshot map[string][]string) Outcome {
	ref := d.Ref
	local := localPart(m.cfg.LocalPartTemplate, ref.Handle)
	address := local + "@" + m.cfg.Domain
	// The mailbox display name: the user's display name, plain (blank →
	// the handle). It is NOT disambiguated on collision (user decision
	// 2026-11-29): uniqueness lives in the address (the handle is the
	// local part) and in bevin's handle-keyed identity rows.
	name := ref.DisplayName
	if name == "" {
		name = ref.Handle
	}

	base := m.identityBase(address)
	base.Handle = ref.Handle
	if stored := d.Stored; stored != nil && stored.Address == address && stored.SmtpPass != "" && stored.ImapPass != "" {
		if _, exists := snapshot[address]; exists {
			return Outcome{Ref: ref, Identity: mergeStored(base, stored)} // no churn
		}
		// The provider copy is gone (deleted out of band): fall through
		// and create fresh (the stored password is dead anyway).
	}

	pass, err := generatePassword()
	if err != nil {
		return Outcome{Ref: ref, Err: err}
	}
	if _, exists := snapshot[address]; exists {
		// Exists on the provider side but bevin has no usable
		// credentials. The regeneration below MODIFIES the mailbox
		// (its password changes) — allowed only for a mailbox bevin
		// owns (the bevin tag, set on every create). A foreign box is
		// refused and left untouched (bevin never modifies an
		// existing mailbox it doesn't own — the API cannot read a
		// password back, so there is no read-only way to use it).
		if !hasBevinTag(snapshot[address]) {
			return Outcome{Ref: ref, Err: m.foreignErr(address)}
		}
		if err := m.resetPassword(ctx, address, pass); err != nil {
			return Outcome{Ref: ref, Err: fmt.Errorf("recover %s's credentials: %w", address, err)}
		}
	} else {
		err = m.callWrite(ctx, http.MethodPost, "/api/v1/add/mailbox", map[string]any{
			"local_part": local,
			"domain":     m.cfg.Domain,
			"name":       name,
			"password":   pass,
			"password2":  pass,
			"quota":      m.cfg.MailboxQuotaMiB,
			"active":     1,
			"tags":       []string{bevinTag},
		})
		if err != nil {
			// object_exists can land between the list and the create:
			// the box is not in the snapshot, so its tags come from a
			// fresh single read. Ours (a concurrent bevin pass) → the
			// reset is the recovery; not ours (an out-of-band create at
			// the same moment) → refuse, never modify.
			if errors.Is(err, errMailcowExists) {
				if !hasBevinTag(m.mailboxTags(ctx, address)) {
					return Outcome{Ref: ref, Err: m.foreignErr(address)}
				}
				if err2 := m.resetPassword(ctx, address, pass); err2 != nil {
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
// Idempotency comes from the list, not the delete's verdict: mailcow has
// no not_found answer — a delete of a missing mailbox trips the handler's
// object-access check and answers a single danger "access_denied"
// verdict, indistinguishable from a permission denial.
func (m *Mailcow) Revoke(ctx context.Context, ref UserRef) error {
	address := localPart(m.cfg.LocalPartTemplate, ref.Handle) + "@" + m.cfg.Domain
	snapshot, err := m.ListMailboxes(ctx)
	if err != nil {
		return err
	}
	if _, exists := snapshot[address]; !exists {
		return nil // already gone
	}
	// The body is a BARE array of addresses (the API json-decodes the
	// whole body into the username list — see the package's API facts).
	err = m.callWrite(ctx, http.MethodPost, "/api/v1/delete/mailbox", []string{address})
	if err == nil {
		return nil
	}
	// A concurrent or out-of-band delete can land between the list and
	// the write (the access_denied for a missing mailbox looks just
	// like a real one): confirm with a fresh list.
	if again, err2 := m.ListMailboxes(ctx); err2 == nil {
		if _, exists := again[address]; !exists {
			return nil
		}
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

// bevinTag is the ownership mark: every mailbox bevin creates carries
// it (add/mailbox's tags), and it is the ONLY ground on which bevin may
// modify an existing mailbox (the credential regeneration). An existing
// mailbox without the tag is foreign — bevin never touches it.
const bevinTag = "bevin"

// foreignErr is the refusal for an existing mailbox bevin does not own:
// the mailbox is left untouched, and the error tells the admin how to
// resolve the collision.
func (m *Mailcow) foreignErr(address string) error {
	return fmt.Errorf("%s already exists in the provider, but bevin has no credentials for it and it is not bevin's (no %q tag) — bevin never modifies existing mailboxes: delete it, add the %q tag if bevin should take it over, or point local_part_template at an address bevin created", address, bevinTag, bevinTag)
}

// resetPassword regenerates the mailbox's password through edit/mailbox
// (the API cannot read a password back — a reset is the only credential
// capture).
func (m *Mailcow) resetPassword(ctx context.Context, address, pass string) error {
	return m.callWrite(ctx, http.MethodPost, "/api/v1/edit/mailbox", map[string]any{
		"items": []string{address},
		"attr":  map[string]any{"password": pass, "password2": pass},
	})
}

// mailboxTags reads ONE mailbox's tags from the single-mailbox endpoint
// (get/mailbox/{address} — the full local@domain is the route argument):
// the create-race recovery's box is not in the pass's list snapshot. Any
// failure answers an empty tag set — without proof of ownership bevin
// refuses rather than modify (fail closed).
func (m *Mailcow) mailboxTags(ctx context.Context, address string) []string {
	var payload any
	if err := m.call(ctx, http.MethodGet, "/api/v1/get/mailbox/"+url.PathEscape(address), nil, &payload); err != nil {
		return nil
	}
	obj, ok := payload.(map[string]any)
	if !ok || len(obj) == 0 {
		return nil
	}
	if t, _ := obj["type"].(string); t == "error" || t == "danger" {
		return nil
	}
	return parseTags(obj["tags"])
}

// parseTags normalizes the tags field of a mailbox object (the API hands
// back a decoded string array — the key is absent when the box has no
// tags; tolerate an inline JSON string or a bare tag name).
func parseTags(v any) []string {
	switch t := v.(type) {
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		var arr []string
		if err := json.Unmarshal([]byte(t), &arr); err == nil {
			return arr
		}
		if s := strings.TrimSpace(t); s != "" {
			return []string{s}
		}
	}
	return nil
}

// hasBevinTag answers whether a tag set carries the ownership mark.
func hasBevinTag(tags []string) bool {
	for _, s := range tags {
		if s == bevinTag {
			return true
		}
	}
	return false
}

// ListMailboxes lists the caller's mailboxes once and returns the
// address → tags map — mailcow's Reconcile diff source AND the ownership
// read (the list entries are full mailbox-details objects, tags included).
// An implementation detail, not on the Provider interface.
func (m *Mailcow) ListMailboxes(ctx context.Context) (map[string][]string, error) {
	var payload any
	if err := m.call(ctx, http.MethodGet, "/api/v1/get/mailbox/all", nil, &payload); err != nil {
		return nil, err
	}
	set := map[string][]string{}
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
			set[addr] = parseTags(mb["tags"])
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
// logical failure, and the answer is a VERDICT LIST — a JSON array with
// one verdict object per addressed object ({type, msg, log}; older builds
// answer a single object, which is normalized the same way). "msg" is a
// language key, alone or with its placeholder values.
func (m *Mailcow) callWrite(ctx context.Context, method, path string, body any) error {
	var payload any
	if err := m.call(ctx, method, path, body, &payload); err != nil {
		return err
	}
	var verdicts []map[string]any
	switch v := payload.(type) {
	case []any:
		for _, e := range v {
			if o, ok := e.(map[string]any); ok {
				verdicts = append(verdicts, o)
			}
		}
	case map[string]any:
		verdicts = []map[string]any{v}
	}
	if len(verdicts) == 0 {
		// A write answer without a verdict is malformed — treat as
		// failure (a create silently unverified is worse than a loud
		// retry).
		return fmt.Errorf("mailcow: unexpected response to %s %s: %s", method, path, snippetFromAny(payload))
	}
	// Any error/danger verdict is a failure; the object_exists refusal
	// is surfaced (to the concurrent-create recovery) and wins over a
	// later plain failure.
	var existsErr error
	for _, verdict := range verdicts {
		switch verdict["type"] {
		case "success":
		case "error", "danger":
			msg := flattenMsg(verdict["msg"])
			if strings.Contains(msg, "object_exists") || strings.Contains(msg, "already") {
				existsErr = fmt.Errorf("mailcow: %s: %w", msg, errMailcowExists)
			} else {
				return fmt.Errorf("mailcow: %s", msg)
			}
		default:
			return fmt.Errorf("mailcow: unexpected verdict in %s %s: %s", method, path, snippetFromMap(verdict))
		}
	}
	return existsErr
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

func snippetFromAny(v any) string {
	b, _ := json.Marshal(v)
	return snippet(b)
}
