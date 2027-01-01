// Package setup implements first-time setup: an in-memory, token-free wizard
// state machine with a deferred commit (nothing is written to disk until
// Finalize), an idempotent forward-only SidecarManager, and admin seeding.
// Setup-mode is detected by the absence of server.toml; Finalize writes it
// (0600), seeds the admin user, and ensures the sidecars.
package setup

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/utopiafallen/bevin/internal/auth"
	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/email"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/sandbox"
	"github.com/utopiafallen/bevin/internal/store"
)

// AdminAnswers is the identity step: the admin is always the self-IdP account.
type AdminAnswers struct {
	Handle      string `json:"handle"`
	DisplayName string `json:"display_name"`
	Password    string `json:"password"`
}

// Answers is the full set of wizard inputs (steps that are not review-only).
type Answers struct {
	Admin     AdminAnswers      `json:"admin"`
	Server    ServerAnswers     `json:"server"`
	OAuth     config.OAuth      `json:"oauth"`
	Models    []config.Model    `json:"models"`
	Aux       []config.AuxModel `json:"aux"`
	Embedder  config.Embedder   `json:"embedder"`
	Sidecars  config.Sidecars   `json:"sidecars"`
	Email     config.Email      `json:"email"`
	AgentMail config.AgentMail  `json:"agent_mail"`
}

// sandboxCheckRuntime is the OS container runtime check Finalize gates on
// — a variable (not the direct call) so the tests can pin the outcome:
// the host's runtime state is host-dependent, and the unit tests must
// neither depend on it nor provision the multi-hundred-MB base image.
var sandboxCheckRuntime = sandbox.Check

// ServerAnswers is the wizard's server step: the public base URI (the one
// server-level value the admin must supply — bevin cannot know its own
// public address behind the reverse proxy). Every system-generated link
// (the OAuth redirect, password-reset emails,...) derives from it.
type ServerAnswers struct {
	BaseURI string `json:"base_uri"`
}

// handleRe is a conservative handle pattern (lowercase alnum + - _.).
var handleRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,31}$`)

// ValidHandle reports whether s is a valid bevin handle (the same pattern the
// admin step enforces).
func ValidHandle(s string) bool { return handleRe.MatchString(s) }

// SetupState is the in-memory wizard state. It is discarded on cancel; nothing
// is persisted until Finalize.
type SetupState struct {
	Answers Answers
}

// Manager drives the wizard. It is safe for concurrent use.
type Manager struct {
	dataDir  string
	bind     string
	port     int
	srv      *store.ServerStore
	prov     auth.Provider
	sidecars *SidecarManager

	mu       sync.Mutex
	state    SetupState
	finished bool

	// onFinalize, when set, is called (normal mode only) right after an edit
	// finalize succeeds, with the freshly saved config — the server uses it to
	// hot-reload the running agent so the edit applies without a restart. A
	// hook error is reported to the wizard (the config is already saved on
	// disk; the running agent stays on the old config until a restart).
	onFinalize func(cfg *config.ServerConfig) error

	// Sidecar provisioning (the display-only sidecars step): provMu guards
	// provState (the in-flight / finished run). See provision.go.
	provMu    sync.Mutex
	provState *provisionState

	// Sandbox base image provisioning (also streamed by the server
	// step): baseMu guards baseStateRun. See sandbox.go.
	baseMu       sync.Mutex
	baseStateRun *sandboxBaseState
}

// SetOnFinalize registers the post-edit-finalize hook (normal mode). See the
// field doc on onFinalize.
func (m *Manager) SetOnFinalize(f func(cfg *config.ServerConfig) error) {
	m.onFinalize = f
}

// New builds a setup Manager. srv/prov are the live server store + auth
// provider (so Finalize can seed the admin into the same store the server
// uses); sidecars provisions the local sidecar processes.
func New(dataDir, bind string, port int, srv *store.ServerStore, prov auth.Provider, sidecars *SidecarManager) *Manager {
	if sidecars == nil {
		sidecars = NewSidecarManager(nil, nil)
	}
	return &Manager{dataDir: dataDir, bind: bind, port: port, srv: srv, prov: prov, sidecars: sidecars}
}

// IsSetup reports whether server.toml already exists (i.e. setup is done).
func (m *Manager) IsSetup() bool { return config.Exists(m.dataDir) }

// Finished reports whether this process has completed setup (in-memory).
func (m *Manager) Finished() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.finished || config.Exists(m.dataDir)
}

// Answers returns a copy of the current in-memory answers.
func (m *Manager) Answers() Answers {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state.Answers
}

// StepBack clears a step's answers (safe: no side effects, sidecars untouched).
func (m *Manager) StepBack(step string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clearStep(step)
}

// Cancel discards all in-memory answers (safe: no side effects; sidecars that
// were already installed are left in place). It also stops an in-flight
// provisioning run + resets it (so a later StartProvision re-starts it); a
// partial download is resumable, so canceling never leaves a broken install.
func (m *Manager) Cancel() {
	m.provMu.Lock()
	if m.provState != nil {
		if m.provState.running {
			m.provState.cancel()
		}
		m.provState = nil
	}
	m.provMu.Unlock()
	m.baseMu.Lock()
	if m.baseStateRun != nil && m.baseStateRun.running && !m.baseStateRun.done {
		m.baseStateRun.cancel()
	}
	m.baseStateRun = nil
	m.baseMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = SetupState{}
}

func (m *Manager) clearStep(step string) {
	switch step {
	case "admin":
		m.state.Answers.Admin = AdminAnswers{}
	case "models":
		m.state.Answers.Models = nil
	case "aux":
		m.state.Answers.Aux = nil
	case "sidecars":
		m.state.Answers.Sidecars = config.Sidecars{}
	case "email":
		// The agent-mail subsection lives on the email step — clearing the
		// step clears both.
		m.state.Answers.Email = config.Email{}
		m.state.Answers.AgentMail = config.AgentMail{}
	}
}

// LoadFromConfig populates the wizard state from an existing server.toml so the
// wizard can be re-run in normal mode to edit the config. It preserves the
// existing session secret, auth, and sidecar endpoints (only the editable
// fields — models, aux, embedder — are surfaced for editing).
func (m *Manager) LoadFromConfig() error {
	cfg, err := config.Load(m.dataDir)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.Answers = Answers{
		Models:    cfg.Models,
		Aux:       cfg.Aux,
		Embedder:  cfg.Embedder,
		Sidecars:  cfg.Sidecars,
		Email:     cfg.Email,
		AgentMail: cfg.AgentMail,
	}
	return nil
}

// FinalizeEdit commits an edited config in normal mode: it updates the models,
// aux, and embedder on the existing server.toml (preserving the session secret,
// auth, bind, port, and sidecar endpoints) without re-seeding the admin.
func (m *Manager) FinalizeEdit(ctx context.Context) (*config.ServerConfig, error) {
	// Sidecars are server-managed (display-only step): start the provisioning
	// (idempotent — in edit mode it probes the already-running sidecars, fast)
	// + wait for it BEFORE taking m.mu, so the recorded endpoints are fresh.
	m.StartProvision()
	if werr := m.WaitForProvision(ctx); werr != nil {
		log.Printf("bevin: setup: sidecar provisioning (edit): %v", werr)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, err := config.Load(m.dataDir)
	if err != nil {
		return nil, err
	}
	a := m.state.Answers
	if err := validateModels(a.Models); err != nil {
		return nil, err
	}
	cfg.Models = a.Models
	cfg.Aux = a.Aux
	cfg.Email = a.Email
	cfg.AgentMail = a.AgentMail // loaded by LoadFromConfig (preserved in edit mode)
	// Sidecars are server-managed: use the endpoints the provisioning run
	// recorded (in edit mode, the already-running sidecars).
	cfg.Sidecars = m.recordedSidecarsLocked()
	// The embedder is server-managed (it is the llama-server sidecar), so its
	// config is derived from the llama-server endpoint, not user-entered.
	cfg.Embedder = deriveEmbedder(cfg.Sidecars.LlamaServer)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := config.Save(m.dataDir, cfg); err != nil {
		return nil, err
	}
	m.finished = true
	return cfg, nil
}

// CommitEdit saves a subset of the config areas the admin config pages edit —
// a non-nil argument replaces that area, a nil one is left unchanged — on the
// existing server.toml and returns the saved config. Unlike FinalizeEdit it
// does NOT run sidecar provisioning: in normal mode the sidecars are
// server-managed and already running, so their recorded endpoints + the
// derived embedder are preserved as-is and a model/email edit is a fast,
// side-effect-free write. The caller hot-reloads the running agent with the
// returned config (there is no in-memory wizard state involved).
func (m *Manager) CommitEdit(models *[]config.Model, aux *[]config.AuxModel, email *config.Email, oauth *config.OAuth, serverBase *string, sandbox *config.Sandbox, tools *config.Tools, push *config.Push, agentMail *config.AgentMail, noProgress *config.NoProgress) (*config.ServerConfig, error) {
	cfg, err := config.Load(m.dataDir)
	if err != nil {
		return nil, err
	}
	if models != nil {
		if err := validateModels(*models); err != nil {
			return nil, err
		}
		cfg.Models = *models
	}
	if aux != nil {
		cfg.Aux = *aux
	}
	if email != nil {
		e, err := validateEmail(*email)
		if err != nil {
			return nil, err
		}
		cfg.Email = e
	}
	if oauth != nil {
		o, err := normalizeOAuth(*oauth)
		if err != nil {
			return nil, err
		}
		cfg.Auth.OAuth = o
	}
	if serverBase != nil {
		cfg.BaseURI = strings.TrimSpace(*serverBase)
	}
	if sandbox != nil {
		// Only the resource knobs are admin-editable: Enabled is mandatory
		// (there is no off switch) and Network is OS-specific — both are
		// preserved, never overwritten by an edit.
		cfg.Sandbox.Cores = sandbox.Cores
		cfg.Sandbox.MemoryMB = sandbox.MemoryMB
		cfg.Sandbox.DiskMB = sandbox.DiskMB
	}
	if tools != nil {
		cfg.Tools = *tools
	}
	if push != nil {
		cfg.Push = *push
	}
	if agentMail != nil {
		cfg.AgentMail = *agentMail // Validate() → AgentMail.Normalize: defaults + checks
	}
	if noProgress != nil {
		cfg.NoProgress = *noProgress // Validate() defaults the detection params; Enabled is preserved as sent
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := config.Save(m.dataDir, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// SetAdmin stores + validates the identity step.
func (m *Manager) SetAdmin(a AdminAnswers) error {
	if err := validateAdmin(a); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.Answers.Admin = a
	return nil
}

// SetModels stores + validates the main-model catalog step.
func (m *Manager) SetModels(models []config.Model) error {
	if err := validateModels(models); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.Answers.Models = models
	return nil
}

// SetAux stores the aux perception models step. Base URLs are canonicalized
// the same way as main models (the aux models dial the same provider
// clients) and must be absolute http(s) URLs when present; each aux model's
// profile gets the same resolution as the main models' (blank -> general,
// unknown -> error) so the assignment surface is uniform.
func (m *Manager) SetAux(aux []config.AuxModel) error {
	for i := range aux {
		if strings.TrimSpace(aux[i].BaseURL) != "" {
			aux[i].BaseURL = config.NormalizeBaseURL(aux[i].BaseURL)
			if err := config.CheckBaseURL(fmt.Sprintf("aux[%d]", i), aux[i].BaseURL); err != nil {
				return err
			}
		}
		if p, err := config.ResolveProfileName(fmt.Sprintf("aux[%d]", i), aux[i].Profile); err != nil {
			return err
		} else {
			aux[i].Profile = p
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.Answers.Aux = aux
	return nil
}

// deriveEmbedder builds the embedder config from the llama-server endpoint. The
// embedder IS the llama-server (running embeddinggemma-2 on loopback), so its
// base URL is the llama-server endpoint + /v1, with no API key. The server
// manages this — the user does not configure the embedder in the wizard. With
// no llama-server endpoint (a sidecar-free config) it returns a zero embedder:
// there is no local embedder to point at (never write a bare "/v1").
func deriveEmbedder(llamaEndpoint string) config.Embedder {
	e := strings.TrimRight(strings.TrimSpace(llamaEndpoint), "/")
	if e == "" {
		return config.Embedder{}
	}
	e = strings.TrimSuffix(e, "/v1") // the endpoint may already carry /v1
	return config.Embedder{
		BaseURL: e + "/v1",
		ModelID: "embeddinggemma-2",
		APIKey:  "",
	}
}

// SetSidecars stores the sidecar endpoints step. A blank endpoint means
// "auto-provision" — the SidecarManager downloads + launches it on loopback and
// records the resulting endpoint into the config at Finalize.
func (m *Manager) SetSidecars(sc config.Sidecars) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.Answers.Sidecars = sc
	return nil
}

// SetEmail stores the (optional) email-notifier step. Email is optional: when
// it is not enabled (or has no host) the config is left blank (no sender).
func (m *Manager) SetEmail(e config.Email) error {
	e, err := validateEmail(e)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.Answers.Email = e
	return nil
}

// SetAgentMail stores the (optional) agent-mail subsection of the email step
// (a mailbox per user on the admin's mail provider). It is optional: a
// blank/disabled section means no agent mail (the reconciler is inert). The
// provider setup is validated here (Normalize) so the review step shows an
// effective, saveable section — the same validation Finalize/CommitEdit run.
func (m *Manager) SetAgentMail(am config.AgentMail) error {
	if err := am.Normalize(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.Answers.AgentMail = am
	return nil
}

// SetServer stores + validates the server step (the public base URI).
func (m *Manager) SetServer(s ServerAnswers) error {
	s.BaseURI = strings.TrimSpace(s.BaseURI)
	// Optional (a local-only setup generates no outside links), but when
	// present it must be an absolute http(s) URL — the same shape
	// config.Validate enforces, checked early for step-level feedback.
	if s.BaseURI != "" {
		bu, err := url.Parse(s.BaseURI)
		if err != nil || (bu.Scheme != "http" && bu.Scheme != "https") || bu.Host == "" {
			return fmt.Errorf("server: base_uri must be an absolute http(s) URL, e.g. https://bevin.example.com (got %q)", s.BaseURI)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.Answers.Server = s
	return nil
}

// SetOAuth stores + validates the optional external-IdP (OAuth) step. When
// enabled it also requires the server step's public base URI (the redirect
// is derived from it) — a gap there is a step error, not a silent config.
func (m *Manager) SetOAuth(o config.OAuth) error {
	o, err := normalizeOAuth(o)
	if err != nil {
		return err
	}
	if o.Enabled {
		m.mu.Lock()
		base := strings.TrimSpace(m.state.Answers.Server.BaseURI)
		m.mu.Unlock()
		if base == "" {
			return errors.New("oauth: the public base URI is required when OAuth is enabled (the redirect is derived from it) — set it on the server step")
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state.Answers.OAuth = o
	return nil
}

// normalizeOAuth trims the fields and applies defaults (scopes). When
// enabled, the endpoint URLs are required + must be absolute http(s) URLs.
// It is the source of truth for validation (the wizard mirrors the
// normalization in the client so the review step shows effective values).
func normalizeOAuth(o config.OAuth) (config.OAuth, error) {
	o.Name = strings.TrimSpace(o.Name)
	o.ClientID = strings.TrimSpace(o.ClientID)
	o.ClientSecret = strings.TrimSpace(o.ClientSecret)
	o.AuthURL = strings.TrimSpace(o.AuthURL)
	o.TokenURL = strings.TrimSpace(o.TokenURL)
	o.UserinfoURL = strings.TrimSpace(o.UserinfoURL)
	o.Scopes = strings.TrimSpace(o.Scopes)
	if !o.Enabled {
		return o, nil
	}
	if o.Name == "" {
		o.Name = "OAuth"
	}
	if o.ClientID == "" {
		return o, errors.New("oauth: a client ID is required when OAuth is enabled")
	}
	for _, u := range []struct {
		name, val string
	}{
		{"authorization (auth) URL", o.AuthURL},
		{"token URL", o.TokenURL},
		{"user-info URL", o.UserinfoURL},
	} {
		if u.val == "" {
			return o, fmt.Errorf("oauth: %s is required when OAuth is enabled", u.name)
		}
		pu, err := url.Parse(u.val)
		if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
			return o, fmt.Errorf("oauth: %s must be an absolute http(s) URL", u.name)
		}
	}
	if o.Scopes == "" {
		o.Scopes = "openid profile email"
	}
	return o, nil
}

// SanitizeHandle maps arbitrary provider text (a preferred_username, an email
// local part, a subject) onto a valid bevin handle: lowercase, restricted to
// [a-z0-9._-], leading non-alphanumeric dropped, max 32 chars. It returns ""
// when nothing valid remains.
func SanitizeHandle(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '.' || r == '_' || r == '-':
			b.WriteRune(r)
		}
	}
	out := b.String()
	out = strings.TrimLeft(out, "._-")
	if len(out) > 32 {
		out = out[:32]
	}
	if len(out) < 2 {
		return ""
	}
	return out
}

// Finalize performs the deferred commit: validate everything, seed the admin
// (idempotent), ensure the sidecars (idempotent, forward-only), then write
// server.toml (0600) as the commit of record. It is safe to call again (a
// re-run is a no-op for already-provisioned pieces).
func (m *Manager) Finalize(ctx context.Context) (*config.ServerConfig, error) {
	m.mu.Lock()
	if m.finished {
		m.mu.Unlock()
		return config.Load(m.dataDir)
	}
	a := m.state.Answers // captured copy (the answers are not mutated during Finalize)
	m.mu.Unlock()

	if err := validateAdmin(a.Admin); err != nil {
		return nil, fmt.Errorf("admin: %w", err)
	}
	if err := validateModels(a.Models); err != nil {
		return nil, err
	}
	oauth, err := normalizeOAuth(a.OAuth)
	if err != nil {
		return nil, fmt.Errorf("oauth: %w", err)
	}

	secret, err := config.GenerateSessionSecret()
	if err != nil {
		return nil, err
	}
	// Start the sidecar provisioning (idempotent — it may already have started
	// on the sidecars step) + wait for it. This runs WITHOUT m.mu held, so the
	// provisioning goroutine can read the answers (existingEndpoint) without
	// deadlocking. A sidecar provisioned on the step is not re-provisioned (no
	// port drift) and its endpoint is recorded; a run failure is not fatal here
	// (EnsureAll below re-tries the failed sidecar).
	m.StartProvision()
	if werr := m.WaitForProvision(ctx); werr != nil {
		log.Printf("bevin: setup: sidecar provisioning: %v (re-trying at finalize)", werr)
	}
	cfg := &config.ServerConfig{
		DataDir:          m.dataDir,
		Bind:             m.bind,
		BaseURI:          a.Server.BaseURI, // the server step's public base (optional)
		Logging:          config.Logging{Level: "info"},
		Auth:             config.Auth{Mode: "internal", SessionSecret: secret, SessionTTLSeconds: config.DefaultSessionTTLSeconds, OAuth: oauth},
		Models:           a.Models,
		Aux:              a.Aux,
		Email:            a.Email,
		AgentMail:        a.AgentMail, // the email step's optional agent-mail subsection
		Sidecars:         m.recordedSidecars(),
		MaxWorkspaceSize: config.DefaultMaxWorkspaceSize,
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	// Seed the admin (idempotent: skip if the handle already exists, else set
	// the password). This is the self-IdP admin account.
	if _, err := m.srv.GetUser(a.Admin.Handle); err != nil {
		if _, err := m.prov.CreateUserProvisioned(ctx, a.Admin.Handle, a.Admin.DisplayName, "admin", a.Admin.Password); err != nil {
			return nil, fmt.Errorf("seed admin: %w", err)
		}
	} else if err := m.prov.SetPassword(ctx, a.Admin.Handle, a.Admin.Password); err != nil {
		return nil, fmt.Errorf("set admin password: %w", err)
	}

	// Ensure sidecars (idempotent, forward-only). It probes the recorded
	// endpoints (healthy → no re-provision, no port drift) and re-provisions any
	// that are blank (a failed sidecar, retried here), recording the final
	// loopback endpoints into cfg.
	if err := m.sidecars.EnsureAll(ctx, cfg); err != nil {
		return nil, fmt.Errorf("sidecars: %w", err)
	}

	// The per-user sandbox (containers) — MANDATORY, no opt-out (user
	// directive): bevin does not install on a machine whose container
	// runtime is not ready. The setup checks the OS runtime and the base
	// image and does NOT proceed until the user has enabled the runtime
	// for their OS; the sidecars step showed the live status +
	// remediation, this is the server-side enforcement.
	if rt := sandboxCheckRuntime(ctx, m.dataDir, sandbox.Config{Enabled: true, Network: "veth"}); !rt.OK {
		return nil, SandboxGateError(rt)
	}
	// The base image (the OS the per-user containers are created from)
	// must be provisioned before the config can point at it.
	if err := m.WaitForSandboxBase(ctx); err != nil {
		return nil, fmt.Errorf("sandbox: %w", err)
	}
	// Setup saves the sandbox enabled (it always is — there is no
	// off switch).
	cfg.Sandbox = config.Sandbox{Enabled: true, Network: "veth"}

	// Derive the embedder from the (now provisioned) llama-server endpoint.
	cfg.Embedder = deriveEmbedder(cfg.Sidecars.LlamaServer)

	// Write server.toml LAST (the commit of record; 0600 — holds secrets).
	if err := config.Save(m.dataDir, cfg); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.finished = true
	m.mu.Unlock()
	return cfg, nil
}

func validateAdmin(a AdminAnswers) error {
	if !handleRe.MatchString(a.Handle) {
		return errors.New("handle must be 2-32 chars, lowercase letters/digits, starting with a letter or digit")
	}
	if strings.TrimSpace(a.DisplayName) == "" {
		return errors.New("display name is required")
	}
	if len(a.Password) < 8 {
		return errors.New("password must be at least 8 characters")
	}
	return nil
}

// validateEmail checks the (optional) email-notifier step and applies the
// field PLACEHOLDERS as defaults for blank values (the wizard shows them as
// hints; leaving a field blank uses the hint value): port -> 587 (standard
// SMTP submission), from name -> "bevin", from address -> the username. When
// email is not enabled it is a no-op (a blank email is valid); when enabled,
// a host is required (the sender is built from it).
func validateEmail(e config.Email) (config.Email, error) {
	if !e.Enabled {
		return e, nil
	}
	if strings.TrimSpace(e.SMTPHost) == "" {
		return e, errors.New("email: an SMTP host is required when email is enabled")
	}
	if e.SMTPPort <= 0 {
		e.SMTPPort = 587 // placeholder default (standard SMTP submission port)
	} else if e.SMTPPort > 65535 {
		return e, errors.New("email: SMTP port must be 1-65535")
	}
	if e.FromName == "" {
		e.FromName = "bevin" // placeholder default
	}
	if e.FromAddress == "" {
		e.FromAddress = e.Username // placeholder: the username
	}
	if e.FromAddress == "" {
		return e, errors.New("email: a from address (or username) is required when email is enabled")
	}
	// The From header is written verbatim into the sent message: a CRLF in
	// the display name or address would inject arbitrary headers (Bcc/Cc/
	// Subject). The address is not required to be a full RFC address (the
	// placeholder is the SMTP username), only control-char-free.
	if !email.NoControl(e.FromName) || !email.NoControl(e.FromAddress) {
		return e, errors.New("email: the from name/address must not contain control characters")
	}
	return e, nil
}

func validateModels(models []config.Model) error {
	if len(models) == 0 {
		return errors.New("at least one main model is required")
	}
	seen := map[string]bool{}
	enabled := 0
	for i := range models {
		m := &models[i]
		// Canonicalize the base URL before anything else (the probe already
		// offers the resolved value; this is the server-side guarantee):
		// schemeless "host:port" -> http://host:port/v1, trailing slashes
		// trimmed, /v1 added when the path is empty. The saved config is
		// always the canonical URL the provider clients can dial.
		m.BaseURL = config.NormalizeBaseURL(m.BaseURL)
		if err := config.CheckBaseURL(fmt.Sprintf("models[%d]", i), m.BaseURL); err != nil {
			return err
		}
		if _, err := provider.New(strings.ToLower(m.Provider), m.BaseURL, m.APIKey); err != nil {
			return fmt.Errorf("models[%d]: %v", i, err)
		}
		if strings.TrimSpace(m.BaseURL) == "" || strings.TrimSpace(m.ModelID) == "" {
			return fmt.Errorf("models[%d]: base_url and model_id are required", i)
		}
		// The internal ID is what everything references (slot pools,
		// conversation active model, per-user defaults) — derive it when the
		// form left it empty (same derivation as config.Validate, so the id
		// is stable across save + reload).
		if m.ID == "" {
			base := config.ModelIDSlug(m.ModelID)
			id, n := base, 2
			for seen[id] {
				id = fmt.Sprintf("%s-%d", base, n)
				n++
			}
			m.ID = id
		}
		if seen[m.ID] {
			return fmt.Errorf("duplicate model id %q", m.ID)
		}
		seen[m.ID] = true
		if m.Slots < 1 {
			m.Slots = 1
		}
		// The model profile (internal/profile): blank self-heals to general
		// (the config file gains the field with this revision; pre-existing
		// files have none), a set unknown name is rejected here (early, with
		// a good error) and again by config.Validate on load.
		if p, err := config.ResolveProfileName(fmt.Sprintf("models[%d]", i), m.Profile); err != nil {
			return err
		} else {
			m.Profile = p
		}
		if m.Enabled {
			enabled++
		}
		if m.DisplayName == "" {
			m.DisplayName = m.ModelID
		}
	}
	if enabled == 0 {
		return errors.New("at least one model must be enabled")
	}
	return nil
}
