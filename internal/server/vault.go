// The credential vault's HTTP surface + service (the design log's
// CREDENTIAL VAULT section — the BROWSER FLOW's open item). The
// vaultService implements the agent's VaultService (the tools' backend +
// the exec substitution seam's resolver); the endpoints are the user's
// own surface (the vault section in the side nav): the entry list
// (metadata only), the add form (the card's form, reused), mask→show
// reveal, delete, and the audit trail.
//
// The card's write path (vault_set): the agent's blocking tool renders
// the card (the agent package's vaultFlow); the card's Complete button
// posts the FORM (the prefill + the value) to the complete endpoint —
// the harness validates, encrypts, stores, and only then resolves the
// card. The value's path is: the user's form → this endpoint → the
// ciphertext store. It never enters chat, never becomes a tool result,
// never reaches the model (the invariant).
//
// The value's ONLY other consumer is the owner's reveal endpoint
// (mask→show in the vault section — auth-gated to the owner's session).
// Admin sees nothing: not even the names (v1's open item, resolved by
// the design: the vault is the user's, period).

package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/utopiafallen/bevin/internal/agent"
	"github.com/utopiafallen/bevin/internal/auth"
	"github.com/utopiafallen/bevin/internal/store"
	"github.com/utopiafallen/bevin/internal/vault"
)

// The vault's limits (v1's spec): env-safe names double as env var
// names (the vault package enforces), values cap at 16 KiB, 200 entries
// per user, and the substitution caps at 32 references per command.
const (
	vaultMaxValueBytes = 16 * 1024
	vaultMaxEntries    = 200
	vaultMaxInjections = 32
)

// vaultKeyFile is the vault key's name in the data dir (the config dir
// — the vault key's home; it is NOT in the bind-mounted user data dir).
const vaultKeyFile = "vault.key"

// vaultService is the agent.VaultService implementation: the server
// store (the ciphertext rows) + the vault key (the encryption).
type vaultService struct {
	srv *store.ServerStore
	key *vault.Key
}

// newVaultService builds the vault service. A MISSING key = the vault
// is unavailable (v1's rule: a clear "unavailable" state, never a
// plaintext fallback, never a silent re-key) — the caller keeps a nil
// service and the agent answers "unavailable".
func newVaultService(dataDir string, srv *store.ServerStore) (*vaultService, error) {
	key, err := vault.LoadOrCreateKey(filepath.Join(dataDir, vaultKeyFile))
	if err != nil {
		return nil, err
	}
	return &vaultService{srv: srv, key: key}, nil
}

// ListMeta returns the user's entries' public shapes (the vault_list
// result — names/labels/allowlists/counters; never values).
func (s *vaultService) ListMeta(handle string) ([]agent.VaultMeta, error) {
	rows, err := s.srv.ListVault(handle)
	if err != nil {
		return nil, err
	}
	metas := make([]agent.VaultMeta, 0, len(rows))
	for _, r := range rows {
		metas = append(metas, agent.VaultMeta{
			Name: r.Name, Label: r.Label, Bindings: r.Bindings,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, UsedCount: r.UsedCount, LastUsedAt: r.LastUsedAt,
		})
	}
	return metas, nil
}

// resolveRows is the shared row load + entry closure for the two
// substitution paths (Resolve / ResolveData): the entries WITHOUT
// values would suffice for the check, but the closure hands the
// decrypt+entry pair — a decrypt failure is a REFUSAL (the row is
// corrupt or the key rotated): never a guess, never an empty
// substitution.
func (s *vaultService) resolveRows(handle string) (map[string]*store.VaultRow, error) {
	rows, err := s.srv.ListVault(handle)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]*store.VaultRow, len(rows))
	for _, r := range rows {
		byName[r.Name] = r
	}
	return byName, nil
}

func (s *vaultService) resolveClosure(byName map[string]*store.VaultRow) func(name string) (vault.Entry, string, bool) {
	return func(name string) (vault.Entry, string, bool) {
		r, ok := byName[name]
		if !ok {
			return vault.Entry{}, "", false
		}
		value, err := s.key.Decrypt(r.Value)
		if err != nil {
			return vault.Entry{}, "", false
		}
		entry := vault.Entry{
			Name: r.Name, Label: r.Label, Bindings: r.Bindings,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, UsedCount: r.UsedCount, LastUsedAt: r.LastUsedAt,
		}
		return entry, value, true
	}
}

// auditVaultUse writes the substitution's audit + counters (one row per
// name: WHEN, WHICH entry, WHERE, a command DIGEST — never the value,
// never the command text).
func (s *vaultService) auditVaultUse(handle, conversation, text string, byName map[string]*store.VaultRow, used []string, source string) {
	digest := sha256.Sum256([]byte(text))
	for _, name := range used {
		via := ""
		if r := byName[name]; r != nil && len(r.Bindings) > 0 {
			via = r.Bindings[0].Kind + ":" + r.Bindings[0].Target
			if len(r.Bindings) > 1 {
				via += fmt.Sprintf(" +%d more", len(r.Bindings)-1)
			}
		}
		_ = s.srv.LogVaultAccess(handle, name, conversation, source+"="+hex.EncodeToString(digest[:8])+" via="+via)
		_ = s.srv.TouchVaultUse(handle, name)
	}
}

// Resolve is the harness-driven substitution (the CREDENTIAL VAULT
// design): it scans the command for @vault:NAME references, enforces
// each entry's allowlist against the command (the multi-entry rule —
// ANY ONE of the entry's bindings satisfied suffices), and rewrites
// each satisfied reference to the LITERAL secret text (the value
// rides in the command text; the shell binds it to an env var only if
// the command itself assigns one). A refusal is an error — the caller
// must not run the command.
func (s *vaultService) Resolve(handle, conversation, command string) (string, []string, error) {
	byName, err := s.resolveRows(handle)
	if err != nil {
		return "", nil, err
	}
	sub, used, err := vault.Substitute(command, s.resolveClosure(byName), true)
	if err != nil {
		// The error names the entry (never the value — the vault
		// package's contract). The command is not run.
		return "", nil, err
	}
	if len(used) > vaultMaxInjections {
		return "", nil, fmt.Errorf("the command references %d vault entries — the cap is %d per command", len(used), vaultMaxInjections)
	}
	if len(used) == 0 {
		return sub, nil, nil
	}
	s.auditVaultUse(handle, conversation, command, byName, used, "cmd")
	return sub, used, nil
}

// ResolveData is the PTY SEAM's input path (the CREDENTIAL VAULT — PTY
// SEAM design): it substitutes the references in text — the pty's
// INPUT, the bytes that go to the session's stdin (a prompt answer —
// the value is inserted RAW, no shell quoting: the text is data the
// program reads, not a command line) — and enforces each entry's
// allowlist against checkText, the session's LAUNCH COMMAND (the
// program that owns the terminal must be what at least one of the
// entry's bindings covers). A refusal is an error — the caller must
// send the input NOTHING.
func (s *vaultService) ResolveData(handle, conversation, text, checkText string) (string, []string, error) {
	byName, err := s.resolveRows(handle)
	if err != nil {
		return "", nil, err
	}
	sub, used, err := vault.SubstituteData(text, checkText, s.resolveClosure(byName))
	if err != nil {
		return "", nil, err
	}
	if len(used) > vaultMaxInjections {
		return "", nil, fmt.Errorf("the input references %d vault entries — the cap is %d", len(used), vaultMaxInjections)
	}
	if len(used) == 0 {
		return sub, nil, nil
	}
	s.auditVaultUse(handle, conversation, checkText, byName, used, "pty-launch")
	return sub, used, nil
}

// Redact is the harness's result guard (the CREDENTIAL VAULT design):
// every known value of the user's vault is replaced in text by the
// entry's key name ([REDACTED:NAME]) before the text reaches the model
// (a tool result, a task prompt, an audit row the model reads). The
// user's own surfaces (their vault section, their cron logs, their
// notify pushes) do not pass through this.
func (s *vaultService) Redact(handle, text string) (string, bool) {
	rows, err := s.srv.ListVault(handle)
	if err != nil || len(rows) == 0 || text == "" {
		return text, false
	}
	pairs := make([]vault.RedactPair, 0, len(rows))
	for _, r := range rows {
		value, err := s.key.Decrypt(r.Value)
		if err != nil {
			continue // an undecryptable value cannot match anything
		}
		pairs = append(pairs, vault.RedactPair{Name: r.Name, Value: value})
	}
	return vault.RedactText(text, pairs)
}

// Save stores/rotates the user's entry (the card's Complete + the vault
// section's add form — USER actions only). Validation is the vault
// package's (the name, each binding of the allowlist — at least one)
// + the limits (value size, entry count).
func (s *vaultService) Save(handle, name, label string, bindings []vault.Binding, value string) error {
	if !vault.ValidName(name) {
		return errors.New("the name must be an env-safe name (uppercase letters, digits, underscore; starts with a letter)")
	}
	if len(value) == 0 {
		return errors.New("the value is empty — nothing to store")
	}
	if len(value) > vaultMaxValueBytes {
		return fmt.Errorf("the value is %d bytes — the cap is %d", len(value), vaultMaxValueBytes)
	}
	if len(bindings) == 0 {
		return errors.New("the entry needs at least one allowlist binding (where the secret may reach)")
	}
	for i, b := range bindings {
		if err := b.Validate(); err != nil {
			return fmt.Errorf("binding %d: %w", i+1, err)
		}
	}
	rows, err := s.srv.ListVault(handle)
	if err != nil {
		return err
	}
	if len(rows) >= vaultMaxEntries {
		exists := false
		for _, r := range rows {
			if r.Name == name {
				exists = true // a rotation is allowed at the cap
				break
			}
		}
		if !exists {
			return fmt.Errorf("the vault already has %d entries — the cap is %d (remove one first)", len(rows), vaultMaxEntries)
		}
	}
	ct, err := s.key.Encrypt(value)
	if err != nil {
		return err
	}
	return s.srv.PutVault(handle, name, label, bindings, ct)
}

// Delete removes the user's entry (the agent's vault_delete + the
// user's delete button).
func (s *vaultService) Delete(handle, name string) error {
	return s.srv.DeleteVault(handle, name)
}

// Reveal returns one entry's plaintext value for the OWNER (the vault
// section's mask→show — the endpoint is auth-gated to the owner's
// session; the agent never calls this).
func (s *vaultService) Reveal(handle, name string) (string, error) {
	r, err := s.srv.GetVault(handle, name)
	if err != nil {
		if errors.Is(err, store.ErrVaultNotFound) {
			return "", errors.New("no such entry")
		}
		return "", err
	}
	return s.key.Decrypt(r.Value)
}

// vaultService is the App's vault surface accessor (nil = unavailable:
// no key — the endpoints 503, the agent's tools answer "unavailable",
// the exec seam leaves refs unresolved).
func (a *App) vaultService() (*vaultService, bool) {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.vaultSvc, a.vaultSvc != nil
}

// ---- the user's vault endpoints (the vault section) ----

// listVault is the vault section's entry list (metadata only — the
// names, labels, bindings, counters; the values stay ciphertext; the
// UI's mask is a client-side mask over the reveal).
func (a *App) listVault(w http.ResponseWriter, r *http.Request) {
	svc, ok := a.vaultService()
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the vault is unavailable on this server (no vault key)"})
		return
	}
	u := auth.UserFromContext(r.Context())
	metas, err := svc.ListMeta(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": metas})
}

// postVault is the vault section's add form (the card's form, reused —
// the user's own add path: the value goes form → endpoint → store, no
// agent involved).
func (a *App) postVault(w http.ResponseWriter, r *http.Request) {
	svc, ok := a.vaultService()
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the vault is unavailable on this server (no vault key)"})
		return
	}
	u := auth.UserFromContext(r.Context())
	var req vaultForm
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	name := strings.ToUpper(strings.TrimSpace(req.Name))
	if err := svc.Save(u.Handle, name, strings.TrimSpace(req.Label), req.BindingsList(), req.Value); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name})
}

// deleteVault is the vault section's delete button (the agent's
// vault_delete tool does the same through the service).
func (a *App) deleteVault(w http.ResponseWriter, r *http.Request) {
	svc, ok := a.vaultService()
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the vault is unavailable on this server (no vault key)"})
		return
	}
	u := auth.UserFromContext(r.Context())
	name := strings.ToUpper(strings.TrimSpace(r.PathValue("name")))
	if err := svc.Delete(u.Handle, name); err != nil {
		if errors.Is(err, store.ErrVaultNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such entry"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// revealVault is the vault section's mask→show (the owner only — the
// value returns to the OWNER's screen for copy usage; it never reaches
// the agent, and the endpoint is the value's only egress besides the
// substitution seam).
func (a *App) revealVault(w http.ResponseWriter, r *http.Request) {
	svc, ok := a.vaultService()
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the vault is unavailable on this server (no vault key)"})
		return
	}
	u := auth.UserFromContext(r.Context())
	name := strings.ToUpper(strings.TrimSpace(r.PathValue("name")))
	value, err := svc.Reveal(u.Handle, name)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "value": value})
}

// listVaultAccess is the vault section's audit trail (the recent
// resolutions: when, which entry, where — command digests, never
// values).
func (a *App) listVaultAccess(w http.ResponseWriter, r *http.Request) {
	if a.srv == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
		return
	}
	u := auth.UserFromContext(r.Context())
	rows, err := a.srv.ListVaultAccess(u.Handle, 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"access": rows})
}

// vaultForm is the add form's payload (the card's complete payload +
// the vault section's form — the SAME form, the design's reuse).
// Bindings is the allowlist (v3.1: one or more). The legacy
// kind/target/targets fields are a lenient read (a pre-v3.1 card form
// payload): they fold into a one-entry bindings list when set.
type vaultForm struct {
	Name     string          `json:"name"`
	Label    string          `json:"label"`
	Bindings []vault.Binding `json:"bindings"`
	Value    string          `json:"value"`
	Kind     string          `json:"kind,omitempty"`
	Target   string          `json:"target,omitempty"`
	Targets  []string        `json:"targets,omitempty"`
}

// BindingsList is the form's allowlist (lenient: the legacy flat
// fields fold in when the array is absent; every field is trimmed —
// the form text is user-typed).
func (f vaultForm) BindingsList() []vault.Binding {
	list := f.Bindings
	if len(list) == 0 && f.Kind != "" {
		list = []vault.Binding{{Kind: f.Kind, Target: f.Target, Targets: f.Targets}}
	}
	out := make([]vault.Binding, 0, len(list))
	for _, b := range list {
		b.Kind = strings.TrimSpace(b.Kind)
		b.Target = strings.TrimSpace(b.Target)
		targets := make([]string, 0, len(b.Targets))
		for _, t := range b.Targets {
			if t = strings.TrimSpace(t); t != "" {
				targets = append(targets, t)
			}
		}
		b.Targets = targets
		out = append(out, b)
	}
	return out
}

// vaultEndpoint resolves a vault-card route's target: the card must
// exist, belong to the session user, and be the card of the named
// conversation (the browser flow's scoping rule).
func (a *App) vaultEndpoint(r *http.Request) (agent.Vault, bool) {
	u := auth.UserFromContext(r.Context())
	f, ok := a.ag.VaultFlowByID(r.PathValue("flow"))
	if !ok {
		return nil, false
	}
	if f.Handle() != u.Handle || f.ConvID() != r.PathValue("id") {
		return nil, false
	}
	return f, true
}

// postVaultFlowComplete is the card's Complete button: the harness
// validates the form (the name/binding re-validated — the card's
// prefill came from the model, and the user may have adjusted it),
// encrypts + stores the value, and ONLY THEN resolves the card (a
// failed save leaves the card pending — the user sees the error and can
// retry). The value's path ends in the ciphertext store.
func (a *App) postVaultFlowComplete(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	f, ok := a.vaultEndpoint(r)
	if !ok {
		// A malformed conversation id (a client bug stringified a
		// missing id — "null" is the JS signature): a 400 that says so,
		// not the "card not found" 404 that points at the card.
		if id := r.PathValue("id"); id == "" || id == "null" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "malformed request — the card's conversation id is missing"})
			return
		}
		if a.staleVaultCard(w, r, u) {
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "card not found"})
		return
	}
	if f.State() != "pending" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the card is no longer pending"})
		return
	}
	svc, ok := a.vaultService()
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the vault is unavailable on this server (no vault key)"})
		return
	}
	var req vaultForm
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	name := strings.ToUpper(strings.TrimSpace(req.Name))
	if err := svc.Save(u.Handle, name, strings.TrimSpace(req.Label), req.BindingsList(), req.Value); err != nil {
		// The card stays pending — the user fixes the form and retries.
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// The PLAINTEXT-PASTE FLOW (the CREDENTIAL VAULT design): the user
	// may have pasted this credential into chat BEFORE the card — the
	// plaintext is still in the transcript the model reads. The value
	// is known ONLY in this moment (the form POST — the invariant
	// keeps it out of every stored path), so the sweep runs HERE,
	// before the card resolves: every message row + tool-call row
	// (args/result) carrying it is rewritten to the @vault:NAME
	// reference. The messages_fts trigger follows the content updates.
	rewritten := a.sanitizePastedCredential(f.ConvID(), u.Handle, name, req.Value)
	if rewritten > 0 {
		f.CompleteNoted(fmt.Sprintf("Note: the harness replaced the plaintext in %d earlier message/tool-call row(s) with @vault:%s — the conversation history no longer contains the pasted value; do not repeat it, use the reference.", rewritten, name))
	} else {
		f.Complete()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name, "rewritten": rewritten})
}

// sanitizePastedCredential is the paste flow's sweep (called from the
// card's complete endpoint, the one moment the value is in memory):
// it replaces the freshly-saved value with the @vault:NAME reference
// in every conversation message row and every tool-call row (the args
// the model built with the pasted value, the results that echoed it)
// that carries it. The value must be long enough to be identifiable
// (the redaction guard's rule — a short value matches ordinary text).
// Returns the number of rewritten rows; best effort (a store failure
// returns 0 — the entry is saved either way and the card resolves).
func (a *App) sanitizePastedCredential(convID, handle, name, value string) int {
	if value == "" || len(value) < vault.RedactMinValueLen {
		return 0
	}
	ref := vault.RefToken + name
	us, err := a.ag.UserStoreFor(handle)
	if err != nil {
		return 0
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		return 0
	}
	rewritten := 0
	var assistantIDs []int64
	for i := range msgs {
		if msgs[i].Role == "assistant" {
			assistantIDs = append(assistantIDs, msgs[i].ID)
		}
		if strings.Contains(msgs[i].Content, value) {
			if err := us.UpdateMessageContent(msgs[i].ID, strings.ReplaceAll(msgs[i].Content, value, ref)); err == nil {
				rewritten++
			}
		}
	}
	tcs, err := us.ToolCallsForMessages(assistantIDs)
	if err != nil {
		return rewritten
	}
	for _, group := range tcs {
		for i := range group {
			changed := false
			args, result := group[i].Args, group[i].Result
			if strings.Contains(args, value) {
				args = strings.ReplaceAll(args, value, ref)
				changed = true
			}
			if strings.Contains(result, value) {
				result = strings.ReplaceAll(result, value, ref)
				changed = true
			}
			if changed {
				if err := us.UpdateToolCallText(group[i].ID, args, result); err == nil {
					rewritten++
				}
			}
		}
	}
	return rewritten
}

// staleVaultCard is the card endpoints' self-heal, on their lookup miss:
// the card's flow is gone from memory (a server restart while it was
// pending — the flow maps are in-memory, the row is not) but the row
// itself may still be pending. It settles that row in place (the
// agent's SettleStaleVaultCard) and answers with the reason in words
// the user can act on; a truly absent row falls through (the caller's
// plain 404). Returns true when it answered.
func (a *App) staleVaultCard(w http.ResponseWriter, r *http.Request, u *store.User) bool {
	settled, _ := a.ag.SettleStaleVaultCard(u.Handle, r.PathValue("id"), r.PathValue("flow"))
	if !settled {
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]string{"error": "this card expired (bevin restarted while it was waiting) — add the entry from the vault section, or ask bevin to save it again"})
	return true
}

// postVaultFlowCancel is the card's Cancel button (the tool returns the
// graceful-failure result — the user declined).
func (a *App) postVaultFlowCancel(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	f, ok := a.vaultEndpoint(r)
	if !ok {
		// A malformed conversation id (a client bug stringified a
		// missing id — "null" is the JS signature): a 400 that says so,
		// not the "card not found" 404 that points at the card.
		if id := r.PathValue("id"); id == "" || id == "null" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "malformed request — the card's conversation id is missing"})
			return
		}
		if a.staleVaultCard(w, r, u) {
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "card not found"})
		return
	}
	f.Cancel()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
