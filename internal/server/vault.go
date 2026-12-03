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
	"runtime"
	"strings"

	"github.com/utopiafallen/bevin/internal/agent"
	"github.com/utopiafallen/bevin/internal/auth"
	"github.com/utopiafallen/bevin/internal/store"
	"github.com/utopiafallen/bevin/internal/vault"
)

// The vault's limits (v1's spec): env-safe names double as env var
// names (the vault package enforces), values cap at 16 KiB, 200 entries
// per user, and the substitution caps at 32 injections per command.
const (
	vaultMaxValueBytes = 16 * 1024
	vaultMaxEntries    = 200
	vaultMaxInjections = 32
)

// vaultKeyFile is the vault key's name in the data dir (the config dir
// — the vault key's home; it is NOT in the bind-mounted user data dir).
const vaultKeyFile = "vault.key"

// vaultService is the agent.VaultService implementation: the server
// store (the ciphertext rows) + the vault key (the encryption) + the
// container OS (the expansion syntax: $NAME on linux, %NAME% on
// windows — the container matches the host's OS).
type vaultService struct {
	srv     *store.ServerStore
	key     *vault.Key
	windows bool
}

// newVaultService builds the vault service. A MISSING key = the vault
// is unavailable (v1's rule: a clear "unavailable" state, never a
// plaintext fallback, never a silent re-key) — the caller keeps a nil
// service and the agent answers "unavailable". The container matches
// the host's OS (the linux containers run on the linux host, the
// windows containers on the windows host), so runtime.GOOS picks the
// expansion syntax.
func newVaultService(dataDir string, srv *store.ServerStore) (*vaultService, error) {
	key, err := vault.LoadOrCreateKey(filepath.Join(dataDir, vaultKeyFile))
	if err != nil {
		return nil, err
	}
	return &vaultService{srv: srv, key: key, windows: runtime.GOOS == "windows"}, nil
}

// ListMeta returns the user's entries' public shapes (the vault_list
// result — names/labels/bindings/counters; never values).
func (s *vaultService) ListMeta(handle string) ([]agent.VaultMeta, error) {
	rows, err := s.srv.ListVault(handle)
	if err != nil {
		return nil, err
	}
	metas := make([]agent.VaultMeta, 0, len(rows))
	for _, r := range rows {
		metas = append(metas, agent.VaultMeta{
			Name: r.Name, Label: r.Label, Kind: r.Kind, Target: r.Target, Targets: r.Targets,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, UsedCount: r.UsedCount, LastUsedAt: r.LastUsedAt,
		})
	}
	return metas, nil
}

// Resolve is the harness-driven substitution (the CREDENTIAL VAULT
// design): it scans the command for @vault:NAME references, enforces
// each entry's binding against the command (the allowlist — a binary
// must be the execution target, a domain must be reached, a service
// through its surface), and rewrites each satisfied reference to the
// backend's env-var expansion. The returned env is the value injection
// (the sandbox's ExecIn process env). A refusal is an error — the
// caller must not run the command.
func (s *vaultService) Resolve(handle, conversation, command string) (string, map[string]string, []string, error) {
	rows, err := s.srv.ListVault(handle)
	if err != nil {
		return "", nil, nil, err
	}
	byName := make(map[string]*store.VaultRow, len(rows))
	for _, r := range rows {
		byName[r.Name] = r
	}
	resolve := func(name string) (vault.Entry, string, bool) {
		r, ok := byName[name]
		if !ok {
			return vault.Entry{}, "", false
		}
		value, err := s.key.Decrypt(r.Value)
		if err != nil {
			// A decrypt failure is a REFUSAL (the row is corrupt or the
			// key rotated) — never a guess, never an empty injection.
			return vault.Entry{}, "", false
		}
		entry := vault.Entry{
			Name: r.Name, Label: r.Label, Kind: r.Kind, Target: r.Target, Targets: r.Targets,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, UsedCount: r.UsedCount, LastUsedAt: r.LastUsedAt,
		}
		return entry, value, true
	}
	expand := func(name string) string {
		if s.windows {
			return "%" + name + "%"
		}
		return "$" + name
	}
	sub, resolved, err := vault.Substitute(command, resolve, expand)
	if err != nil {
		// The error names the entry (never the value — the vault
		// package's contract). The command is not run.
		return "", nil, nil, err
	}
	if len(resolved) > vaultMaxInjections {
		return "", nil, nil, fmt.Errorf("the command references %d vault entries — the cap is %d per command", len(resolved), vaultMaxInjections)
	}
	if len(resolved) == 0 {
		return sub, nil, nil, nil
	}
	env := make(map[string]string, len(resolved))
	var used []string
	digest := sha256.Sum256([]byte(command))
	for _, rs := range resolved {
		env[rs.Entry.Name] = rs.Value
		used = append(used, rs.Entry.Name)
		// The audit row: WHEN, WHICH entry, WHERE (the conversation),
		// and a command DIGEST (16 hex chars — the command's identity,
		// never its text: the text may contain OTHER user data). The
		// value is never in the row.
		_ = s.srv.LogVaultAccess(handle, rs.Entry.Name, conversation,
			"cmd="+hex.EncodeToString(digest[:8])+" via="+rs.Target)
		_ = s.srv.TouchVaultUse(handle, rs.Entry.Name)
	}
	return sub, env, used, nil
}

// Save stores/rotates the user's entry (the card's Complete + the vault
// section's add form — USER actions only). Validation is the vault
// package's (the name, the binding) + the limits (value size, entry
// count).
func (s *vaultService) Save(handle, name, label, kind, target string, targets []string, value string) error {
	if !vault.ValidName(name) {
		return errors.New("the name must be an env-safe name (uppercase letters, digits, underscore; starts with a letter)")
	}
	if len(value) == 0 {
		return errors.New("the value is empty — nothing to store")
	}
	if len(value) > vaultMaxValueBytes {
		return fmt.Errorf("the value is %d bytes — the cap is %d", len(value), vaultMaxValueBytes)
	}
	b := vault.Binding{Kind: kind, Target: target, Targets: targets}
	if err := b.Validate(); err != nil {
		return err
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
	return s.srv.PutVault(handle, name, label, kind, target, targets, ct)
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
	if err := svc.Save(u.Handle, name, strings.TrimSpace(req.Label), strings.TrimSpace(req.Kind), strings.TrimSpace(req.Target), req.Targets, req.Value); err != nil {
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
type vaultForm struct {
	Name    string   `json:"name"`
	Label   string   `json:"label"`
	Kind    string   `json:"kind"`
	Target  string   `json:"target"`
	Targets []string `json:"targets"`
	Value   string   `json:"value"`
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
	f, ok := a.vaultEndpoint(r)
	if !ok {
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
	u := auth.UserFromContext(r.Context())
	name := strings.ToUpper(strings.TrimSpace(req.Name))
	if err := svc.Save(u.Handle, name, strings.TrimSpace(req.Label), strings.TrimSpace(req.Kind), strings.TrimSpace(req.Target), req.Targets, req.Value); err != nil {
		// The card stays pending — the user fixes the form and retries.
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	f.Complete()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name})
}

// postVaultFlowCancel is the card's Cancel button (the tool returns the
// graceful-failure result — the user declined).
func (a *App) postVaultFlowCancel(w http.ResponseWriter, r *http.Request) {
	f, ok := a.vaultEndpoint(r)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "card not found"})
		return
	}
	f.Cancel()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
