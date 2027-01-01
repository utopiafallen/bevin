// Package config loads and writes bevin's TOML configuration.
//
// Configuration is TOML files only — no environment variables. Two tiers live
// on disk: server.toml (admin tier, at the data-dir root; holds secrets so it
// is written 0600) and a per-user agent.toml (user preferences). The data
// directory defaults to the server binary's own directory; it is CLI-only
// (-data), never editable from the UI.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/utopiafallen/bevin/internal/profile"
)

const (
	ServerFileName = "server.toml"
	AgentFileName  = "agent.toml"
)

// ConfigVersion is the schema version of server.toml. It is a single flat
// version with NO migration steps (no live data worth migrating — user
// directive): Save stamps it, Load refuses a config newer than this build,
// and a config with a lower (or missing) version key is accepted as-is when
// it validates — the next Save restamps it.
const ConfigVersion = 1

// DefaultSessionTTL is 30 days.
const DefaultSessionTTLSeconds = 30 * 24 * 3600

// DefaultMaxWorkspaceSize is 5 GiB.
const DefaultMaxWorkspaceSize = int64(5 * 1024 * 1024 * 1024)

// ServerConfig is the admin-tier configuration (server.toml).
type ServerConfig struct {
	Version int    `toml:"version"`
	DataDir string `toml:"data_dir"`
	Bind    string `toml:"bind"`
	// BaseURI is the server's PUBLIC base (scheme + host[:port] + optional
	// subpath — it sits behind the reverse proxy's TLS, so https). This is
	// the one address the system can't derive itself, so the admin sets it;
	// every link the system generates for the outside world is derived from
	// it (OAuth redirect via OAuthRedirectURI, and password-reset /
	// notification / share links via PublicURL as they land). Optional:
	// blank is fine for a local-only setup, but required when OAuth is
	// enabled (Validate enforces it).
	BaseURI    string     `toml:"base_uri" json:"base_uri"`
	Logging    Logging    `toml:"logging"`
	Auth       Auth       `toml:"auth"`
	Models     []Model    `toml:"models"`
	Aux        []AuxModel `toml:"aux"`
	Embedder   Embedder   `toml:"embedder" json:"embedder"`
	Sidecars   Sidecars   `toml:"sidecars" json:"sidecars"`
	Email      Email      `toml:"email" json:"email"`
	Push       Push       `toml:"push" json:"push"`
	AgentMail  AgentMail  `toml:"agent_mail" json:"agent_mail"`
	Sandbox    Sandbox    `toml:"sandbox" json:"sandbox"`
	NoProgress NoProgress `toml:"no_progress" json:"no_progress"`
	Tools      Tools      `toml:"tools" json:"tools"`
	// Skills — the skill tier's discovery knobs (the design log's
	// SKILLS section: skill_search's floor).
	Skills           Skills `toml:"skills" json:"skills"`
	MaxWorkspaceSize int64  `toml:"max_workspace_size"`
}

// Tools is the admin's tool-level settings (server.toml [tools]): per-tool
// configuration for the agent's tools (v1: web_search; geo). The admin's
// Tools page on the dashboard edits this area; future
// tool settings live here too.
type Tools struct {
	WebSearch WebSearch `toml:"web_search" json:"web_search"`
	Geo       Geo       `toml:"geo" json:"geo"`
}

// Skills — the skill tier's discovery knobs (the design log's SKILLS
// section).
type Skills struct {
	// SearchThreshold: skill_search's cosine floor — the query
	// against each skill's name+description (the shared search the
	// nudge's SKILLS leg runs too, with its own floor). 0 (the
	// default) = the lenient built-in value: an explicit search errs
	// toward recall, unlike the nudge's interrupting floor.
	SearchThreshold float64 `toml:"search_threshold" json:"search_threshold"`
}

// Geo is the geo tools' settings (server.toml [tools.geo]): ONE maps
// provider behind the four geo tools
// (geocode, reverse_geocode, nearby_places, route). The provider seam is
// internal/geo; v1 providers: "google" (keyed — Google Maps Platform) and
// "nominatim" (keyless — the public OSM Nominatim endpoint, or a
// self-hosted one via base_url). Enabled=false (the default) = none of the
// tools is offered. The API key is a secret (server.toml is written 0600);
// the admin API never returns it (only has_api_key) and a blank key on save
// keeps the stored one (the web_search masked pattern).
type Geo struct {
	Enabled bool `toml:"enabled" json:"enabled"`
	// Provider: the maps backend. v1: "google" | "nominatim" — an unknown
	// or blank provider while enabled is a loud config error (the
	// web_search pattern: a typo must never silently break a tool at use
	// time). A DISABLED entry may carry a stale provider/key — it is
	// inert; enabling re-validates.
	Provider string `toml:"provider" json:"provider"`
	APIKey   string `toml:"api_key" json:"api_key"`
	// BaseURL overrides the provider's endpoint host: a self-hosted
	// instance (a loopback Nominatim, in the design's deployment
	// shapes). "" = the provider's public default.
	BaseURL string `toml:"base_url" json:"base_url"`
}

// Configured reports whether the chosen provider has what it needs
// (google: a key; nominatim: nothing — it is keyless). (Validate enforces
// provider + key whenever Enabled — this is the runtime's defensive read
// of the same state; wireTools offers the geo tools only while it holds.)
func (g Geo) Configured() bool {
	if !g.Enabled || g.Provider == "" {
		return false
	}
	if g.Provider == "google" {
		return strings.TrimSpace(g.APIKey) != ""
	}
	return true
}

// WebSearch is the web_search tool's settings (server.toml
// [tools.web_search]): the third-party search API the agent uses to search
// the web. v1 supports ONE provider: Exa (https://exa.ai — the Search API at
// POST https://api.exa.ai/search, Bearer API key). Enabled=false (the
// default) = the tool is NOT offered to the model: web searches then happen
// by the agent opening a search-engine tab in web_browser (the model is
// told so in the per-turn web_browser description).
// The API key is a secret (server.toml is written 0600); the admin API never
// returns it (only has_api_key) and a blank key on save keeps the stored one
// (the email-password / OAuth-secret masked pattern).
type WebSearch struct {
	Enabled bool `toml:"enabled" json:"enabled"`
	// Provider: the search API backing the tool. v1: "exa" only — an unknown
	// or blank provider while enabled is a loud config error (the
	// profile-name pattern: a typo must never silently break a tool at use
	// time). A DISABLED entry may carry a stale provider/key — it is inert;
	// enabling re-validates.
	Provider string `toml:"provider" json:"provider"`
	APIKey   string `toml:"api_key" json:"api_key"`
}

// Configured reports whether web_search is usable right now: enabled, a
// known provider, and a key present. (Validate enforces provider + key
// whenever Enabled — this is the runtime's defensive read of the same state.)
func (w WebSearch) Configured() bool {
	return w.Enabled && w.Provider != "" && strings.TrimSpace(w.APIKey) != ""
}

// NoProgress is the tool-loop no-progress / stuck-detection DETECTION tuning
// (server.toml [no_progress]): what counts as "no progress." These are
// admin-configurable (admin tier) because no-progress is work-specific — a
// research task that legitimately polls a page repeats, a debugging task that
// re-runs a broken command is stuck, and the admin knows the deployment's
// work. The CONFIDENCE params (weights, decay, threshold) are deliberately NOT
// here: they are the harness's risk model, named internal constants in the
// agent package (a design decision, not a per-deployment dial — see the design
// log's no-progress section).
type NoProgress struct {
	// Enabled: the guard's on/off switch (the admin runtime toggle). A
	// pointer so an explicit false survives Validate: nil (missing) =
	// enabled, the historical default — a partial or missing
	// [no_progress] section must not silently switch the guard off.
	Enabled *bool `toml:"enabled" json:"enabled"`
	// RepeatN: the same ACTION tool+args repeated this many times IN A ROW
	// fires L0 (the repeat detector). Default 5 (0 = default).
	RepeatN int `toml:"repeat_n" json:"repeat_n"`
	// Window: the sliding window of recent action calls the detectors look
	// over — and the check-in rate-limit (at most one check-in per Window
	// iterations). Must be >= RepeatN and >= StateK (a smaller value is
	// clamped at use time). Default 10 (0 = default).
	Window int `toml:"window" json:"window"`
	// StateK: the same tool RESULT repeated this many times IN A ROW fires L1
	// (the no-state-change detector — "acted, but the world didn't change").
	// Default 5 (0 = default).
	StateK int `toml:"state_k" json:"state_k"`
}

// IsEnabled reports whether the guard is on: nil (unset) = enabled, the
// historical default; only an explicit false switches it off.
func (n NoProgress) IsEnabled() bool {
	return n.Enabled == nil || *n.Enabled
}

// Sandbox is the per-user execution environment (server.toml [sandbox]):
// each user gets a container from the OS's native container API (Windows:
// HCS Hyper-V isolated containers; Linux: systemd-nspawn), mapped to the
// user's data directory, with persistent per-user storage for installed
// applications.
//
// Per-user containers are a CORE part of bevin, not an option (user
// directive): first-time setup gates on the OS runtime + base image and
// saves this section enabled. Enabled is CANONICALIZED to true at load
// (like the model profile names — canonicalization, not a migration): a
// pre-mandatory config carrying enabled=false (the old setup opt-out) is
// turned on at the next load — the admin's remedy for a machine without
// the runtime is to enable the runtime, not to keep the feature off.
type Sandbox struct {
	Enabled bool `toml:"enabled" json:"enabled"` // always true (canonicalized at load)
	// Network is the linux container networking mode: "veth" (default —
	// a private per-container /24 with NATed outbound) or "private" (no
	// network at all). Ignored on Windows (Hyper-V isolated containers
	// get the host's NAT by default).
	Network string `toml:"network" json:"network"`
	// Cores is the per-container CPU count (0 = platform default).
	Cores int `toml:"cores" json:"cores"`
	// MemoryMB is the per-container memory cap in MiB (0 = platform
	// default).
	MemoryMB int `toml:"memory_mb" json:"memory_mb"`
	// DiskMB is the per-user DISK usage cap in MiB (0 = no cap). It covers
	// the user's data dir (counted in full) + their container storage's
	// GROWTH OVER a baseline captured at creation (the base OS image does
	// not count). Enforced by a host-side periodic check (the DiskMonitor)
	// + a server-side diskGate (a frozen user is blocked from work and the
	// UI redirects to the disk cleanup page).
	DiskMB int `toml:"disk_mb" json:"disk_mb"`
}

// PublicURL derives an absolute public link for a server-relative path
// ("/password-reset", "/share/x") from the public base: trailing slashes on
// the base are trimmed, the path is appended verbatim (callers pass paths
// with a leading slash). Blank base -> blank (the caller decides what to do
// — typically "no link can be generated").
func (c *ServerConfig) PublicURL(path string) string {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURI), "/")
	if base == "" {
		return ""
	}
	return base + path
}

type Logging struct {
	Level string `toml:"level"` // debug | info | warn | error
}

type Auth struct {
	Mode              string `toml:"mode"` // "internal" — the server is always its own IdP; OAuth is an additive second IdP (see OAuth.Enabled)
	SessionSecret     string `toml:"session_secret"`
	SessionTTLSeconds int    `toml:"session_ttl_seconds"`
	OAuth             OAuth  `toml:"oauth"`
}

// OAuth is the external-IdP tier (authorization-code flow), e.g. authentik or
// any OIDC provider. The server ALWAYS keeps its own IdP (internal accounts)
// in parallel; when Enabled, users enabled in the provider are auto-provisioned
// on first login (no explicit admin add needed). Claims are read from a
// user-info endpoint (OIDC-style); the mapping is sub → identity,
// preferred_username / email local part / sub → handle, name → display name.
type OAuth struct {
	Enabled      bool   `toml:"enabled" json:"enabled"`
	Name         string `toml:"name" json:"name"` // shown on the sign-in button
	ClientID     string `toml:"client_id" json:"client_id"`
	ClientSecret string `toml:"client_secret" json:"client_secret"`
	AuthURL      string `toml:"auth_url" json:"auth_url"`
	TokenURL     string `toml:"token_url" json:"token_url"`
	UserinfoURL  string `toml:"userinfo_url" json:"userinfo_url"`
	Scopes       string `toml:"scopes" json:"scopes"` // default "openid profile email"
}

// OAuthCallbackPath is the route the OAuth callback lands on.
const OAuthCallbackPath = "/auth/oauth/callback"

// OAuthRedirectURI derives the OAuth redirect URI from the server's public
// base: base + /auth/oauth/callback. The admin pastes this into the
// provider's app registration. The base lives at the SERVER level (see
// ServerConfig.BaseURI) — it is the public address of the whole instance,
// and the OAuth redirect is just one derived link. Blank base -> blank
// (an enabled provider with a blank base is rejected by Validate).
func (c *ServerConfig) OAuthRedirectURI() string {
	return c.PublicURL(OAuthCallbackPath)
}

// Model is a main text model in the admin catalog. A model is a provider
// endpoint (Provider + BaseURL + APIKey) plus the API model name (ModelID).
type Model struct {
	ID       string `toml:"id" json:"id"`
	Provider string `toml:"provider" json:"provider"` // openai | anthropic | llama
	BaseURL  string `toml:"base_url" json:"base_url"`
	APIKey   string `toml:"api_key" json:"api_key"`
	// HasAPIKey is the masked-secret flag for API responses: the admin
	// config API never returns the key itself (only whether one is set),
	// and a blank key on save keeps the stored one (the UI is never given
	// a stored key to echo back). Derived at read time — not persisted.
	HasAPIKey   bool   `toml:"-" json:"has_api_key"`
	ModelID     string `toml:"model_id" json:"model_id"`
	DisplayName string `toml:"display_name" json:"display_name"`
	MaxContext  int    `toml:"max_context" json:"max_context"`
	Slots       int    `toml:"slots" json:"slots"`
	// Profile is the model's MODEL PROFILE (internal/profile): the named
	// bundle of harness behavior applied while this model runs (what it gets
	// back of its own reasoning, how its context is framed/compacted,...).
	// Blank = general (Validate self-heals — pre-existing configs have no
	// profile field; the flat-v1 rule, no migrations). A SET unknown name is
	// a loud config error (a typo silently changing harness behavior must
	// never happen).
	Profile string `toml:"profile" json:"profile"`
	Enabled bool   `toml:"enabled" json:"enabled"`
	// AutoDisabled is set by the agent when the provider reports this model is
	// unavailable (e.g. the model was deleted/renamed upstream) and cleared when
	// a later attempt succeeds. It is independent of the admin's Enabled flag:
	// a model is usable only when Enabled && !AutoDisabled.
	AutoDisabled bool     `toml:"auto_disabled" json:"auto_disabled"`
	Metadata     Metadata `toml:"metadata" json:"metadata"`
}

// Metadata is the admin choice-metadata surfaced to help users pick a model
// (each on a 1-10 scale).
type Metadata struct {
	Reasoning int `toml:"reasoning" json:"reasoning"`
	Knowledge int `toml:"knowledge" json:"knowledge"`
	Speed     int `toml:"speed" json:"speed"`
}

// Available reports whether the model is usable by the agent: admin-enabled and
// not auto-disabled (e.g. the provider reported it unavailable). The two flags
// are independent, so an admin can disable a model while the auto-disable state
// is tracked separately.
func (m Model) Available() bool { return m.Enabled && !m.AutoDisabled }

// AuxModel is an admin-set perception model, hidden from the user and used
// mid-conversation to comprehend one or more non-text assets. A single model may
// perceive multiple modalities (e.g. a VLM that takes both image + audio), so
// Kinds is a set, not a single value.
type AuxModel struct {
	Kinds    []string `toml:"kinds" json:"kinds"` // vision/audio/video/image-generation/image-edit — one or more
	Provider string   `toml:"provider" json:"provider"`
	BaseURL  string   `toml:"base_url" json:"base_url"`
	APIKey   string   `toml:"api_key" json:"api_key"`
	// License is admin-supplied metadata (e.g. "Apache 2.0", "FLUX
	// Kommunity — commercial under $5M") surfaced in tool results so the
	// agent can flag commercial-use constraints. Metadata only — the
	// harness does not enforce it.
	License string `toml:"license" json:"license"`
	// HasAPIKey — the masked-secret flag (see Model.HasAPIKey).
	HasAPIKey bool   `toml:"-" json:"has_api_key"`
	ModelID   string `toml:"model_id" json:"model_id"`
	// Profile is the model's MODEL PROFILE (internal/profile) — the same
	// assignable surface as the main models (blank self-heals to general, a
	// set unknown name is a loud config error). The perception calls consume
	// it when the aux-model perception loop lands; the assignment exists now
	// so the surface is uniform across both model kinds.
	Profile string `toml:"profile" json:"profile"`
	// Slots is this aux model's execution-slot count (min 1 — self-heals at
	// load, like the main models): the capacity of the pool its perception
	// requests run in. Meaningful only while the aux keeps its OWN pool —
	// an exact match of a main model reuses that model's pool (PoolID), so
	// the main model's slots are the bound.
	Slots int `toml:"slots" json:"slots"`
	// PoolID is the execution-slot pool this aux model's perception requests
	// join (the scheduler pool key). Derived — NOT persisted — and
	// recomputed at every Validate (AssignAuxPoolIDs): an EXACT match of an
	// existing main model (same provider + base URL + model id) reuses that
	// main model's pool, so perception requests share that model's
	// execution slots with its conversations; an unmatched aux gets its own
	// pool under a derived id ("aux-" + the model-id slug, collision-
	// suffixed against the main ids + the other aux entries).
	PoolID string `toml:"-" json:"pool_id"`
}

// Embedder is the local llama-server serving /v1/embeddings (embeddinggemma-2).
// It is server-managed: the embedder IS the llama-server sidecar, so the server
// derives its base URL (loopback) from the llama-server endpoint at setup. It is
// not user-configured in the wizard.
type Embedder struct {
	BaseURL string `toml:"base_url" json:"base_url"`
	APIKey  string `toml:"api_key" json:"api_key"`
	ModelID string `toml:"model_id" json:"model_id"`
}

// EmbeddingMaxTokens is the maximum input the self-provisioned embedder can
// process in ONE /v1/embeddings call. embeddinggemma-2 has an 8,192-token
// context window (google/embeddinggemma-2 HF model card), so the llama-server
// sidecar is launched with -c/-b/-ub set to this value: llama.cpp's embedding
// path processes the whole input in a single physical batch (ubatch), and with
// the default ubatch of 512 it answers 500 "input (N tokens) is too large to
// process. increase the physical batch size" for anything longer. The vector
// index (agent) additionally chunks inputs that still exceed this, so a
// message of any length stays embeddable.
const EmbeddingMaxTokens = 8192

// Sidecars holds endpoints/paths of external sidecar processes. In production
// these bind to loopback so only bevin (behind the reverse proxy) reaches
// them.
type Sidecars struct {
	Qdrant      string `toml:"qdrant" json:"qdrant"`
	LlamaServer string `toml:"llama_server" json:"llama_server"`
	FFmpeg      string `toml:"ffmpeg" json:"ffmpeg"`
	// Poppler: the pdftotext path (the PDF ingest's poppler-utils — the
	// ingest derives pdfimages/pdfinfo from the same directory).
	Poppler string `toml:"poppler" json:"poppler"`
}

// Email is the server-managed SMTP configuration used to send email
// notifications to users + admin. It is optional: when SMTPHost is empty (or
// Enabled is false) the EmailSender is nil and no emails are sent. The password
// is a secret (server.toml is written 0600). This is the server-level notifier;
// a per-user email configuration for the agent's (future) email tool is a
// later revision.
type Email struct {
	Enabled     bool   `toml:"enabled" json:"enabled"`
	SMTPHost    string `toml:"smtp_host" json:"smtp_host"`
	SMTPPort    int    `toml:"smtp_port" json:"smtp_port"`
	Username    string `toml:"username" json:"username"`
	Password    string `toml:"password" json:"password"`
	FromAddress string `toml:"from_address" json:"from_address"`
	FromName    string `toml:"from_name" json:"from_name"`
	UseStartTLS bool   `toml:"use_starttls" json:"use_starttls"`
}

// Configured reports whether email sending is configured (enabled + a host is
// set). When false, the harness's EmailSender is nil and Send is a no-op.
func (e Email) Configured() bool { return e.Enabled && strings.TrimSpace(e.SMTPHost) != "" }

// Push is the web-push (PWA notification) configuration (server.toml
// [push]). Optional: when no keys are present web push is off — the
// server neither accepts subscriptions nor sends. There is deliberately
// no enabled flag: keys present = on (the flat-v1 convention). The keys
// are a VAPID ES256 pair generated by the server itself (POST
// /admin/api/push/keys) — the private key never leaves the server (the
// admin read returns the public only, and a blank private on save keeps
// the stored one — the masked-secret pattern).
type Push struct {
	VAPIDPublic  string `toml:"vapid_public" json:"vapid_public"`
	VAPIDPrivate string `toml:"vapid_private" json:"vapid_private"`
}

// Configured reports whether web push can send (both keys present).
func (p Push) Configured() bool {
	return strings.TrimSpace(p.VAPIDPublic) != "" && strings.TrimSpace(p.VAPIDPrivate) != ""
}

// AgentMailProviderMailcow is the v1 agent-mail provider: mailcow: dockerized
// (REST API, X-API-Key auth).
const AgentMailProviderMailcow = "mailcow"

// AgentMail is the agent-mail configuration (server.toml [agent_mail]): each
// user's bevin gets its OWN mailbox on the admin's mail provider, so the
// agent can send and receive email autonomously on the user's behalf — a
// different identity from the user's own address, and different from the
// server's [email] notifier (which sends bevin's system notices through one
// shared relay).
//
// The admin provides a domain that is ALREADY DNS-configured in the provider
// (MX/SPF/DKIM/DMARC are the admin's responsibility — bevin never manages
// domains). Bevin's job is everything after that: it creates one mailbox per
// user inside the domain, keeps the credentials, and (later stages) sends and
// polls. When Enabled a mailbox is provisioned for EVERY user, automatically.
type AgentMail struct {
	Enabled  bool   `toml:"enabled" json:"enabled"`
	Provider string `toml:"provider" json:"provider"` // v1: "mailcow"
	BaseURL  string `toml:"base_url" json:"base_url"` // e.g. https://mail.example.com
	// APIKey is the provider's admin API key (a secret — server.toml is
	// written 0600; the admin API never returns it, only has_api_key, and a
	// blank key on save keeps the stored one — the masked-secret pattern).
	APIKey    string `toml:"api_key" json:"api_key"`
	HasAPIKey bool   `toml:"-" json:"has_api_key"`
	// Domain is the admin's bevin domain (already in the provider + DNS).
	Domain string `toml:"domain" json:"domain"`
	// LocalPartTemplate renders the mailbox's local part (before the @)
	// from the user's handle; the only substitution is {handle}. Default
	// "bevin-{handle}" → bevin-xinli@bevin.example.com. The prefix keeps
	// the agent mailboxes in their own local-part namespace on a shared
	// domain (a mailbox bevin provisions can never collide with a
	// mailbox the admin made by hand).
	LocalPartTemplate string `toml:"local_part_template" json:"local_part_template"`
	// ImapHost/SmtpHost: blank = the base URL's host. ImapPort default 993,
	// SmtpPort default 465 (implicit TLS).
	ImapHost string `toml:"imap_host" json:"imap_host"`
	ImapPort int    `toml:"imap_port" json:"imap_port"`
	SmtpHost string `toml:"smtp_host" json:"smtp_host"`
	SmtpPort int    `toml:"smtp_port" json:"smtp_port"`
	// PollIntervalSeconds is the reconciler/poller cadence (default 120).
	PollIntervalSeconds int `toml:"poll_interval_seconds" json:"poll_interval_seconds"`
	// ImapPollIntervalSeconds is the receive loop's cadence: how often
	// every agent mailbox is checked for new mail (default 30 — a
	// recipient's reply should wake the conversation promptly, but the
	// check is a full IMAP session per mailbox, so this stays well above
	// the reconciler's 5-second sensor tick). Below 5 is clamped to 30.
	ImapPollIntervalSeconds int `toml:"imap_poll_interval_seconds" json:"imap_poll_interval_seconds"`
	// MailboxQuotaMiB is the per-mailbox quota at creation (default 1024).
	MailboxQuotaMiB int `toml:"mailbox_quota_mib" json:"mailbox_quota_mib"`
	// Send pacing (the send gate — one SMTP session at a time, domain-
	// wide; the shared resource is the domain's sending reputation, not
	// any single mailbox):
	//
	// SendIntervalSeconds is the minimum space between two completed
	// sends, across ALL users and conversations (default 5 — a burst of
	// N sends leaves the domain as a paced stream, not a flood). 0 = no
	// enforced spacing (still serialized).
	SendIntervalSeconds int `toml:"send_interval_seconds" json:"send_interval_seconds"`
	// RecipientCooldownSeconds: after a successful send, another send to
	// the SAME recipient within this window is throttled (a structured
	// result back to the model, no SMTP — the anti-repeat-spam guard:
	// the duplicate-send shape, a resent draft landing 40 s after the
	// original, is exactly what this catches). Default 120; 0 and
	// negative normalize to it, so the guard is ALWAYS ON (the TOML
	// cannot distinguish "unset" from "explicit 0" — a deliberate
	// near-zero value, e.g. 1, is the escape hatch).
	RecipientCooldownSeconds int `toml:"recipient_cooldown_seconds" json:"recipient_cooldown_seconds"`
	// SendCapPerWindow: the max successful sends per conversation within
	// SendWindowSeconds (the runaway guard — a looping task conversation
	// gets a budget and a structured "stop and report" result). Default
	// 5 per SendWindowSeconds (default 600).
	SendCapPerWindow  int `toml:"send_cap_per_window" json:"send_cap_per_window"`
	SendWindowSeconds int `toml:"send_window_seconds" json:"send_window_seconds"`
}

// Configured reports whether agent mail can provision: enabled, the v1
// provider, a base URL, an API key, and a domain. (Normalize enforces the
// rest — this is the runtime's defensive read of the same state.)
func (m AgentMail) Configured() bool {
	return m.Enabled && m.Provider == AgentMailProviderMailcow &&
		strings.TrimSpace(m.BaseURL) != "" &&
		strings.TrimSpace(m.APIKey) != "" && strings.TrimSpace(m.Domain) != ""
}

// Normalize applies the [agent_mail] defaults and validates the section.
// It runs at load time (ServerConfig.Validate) and on every admin save
// (CommitEdit), so a section can never drift into a half-configured state
// that the reconciler would churn on. A DISABLED section may carry stale
// values (inert — enabling re-validates); an ENABLED one must name a known
// provider + a base URL + a domain. The API key is checked by Configured at
// use time, so a key-only mistake surfaces as a readable provider error,
// not a config refusal.
func (m *AgentMail) Normalize() error {
	m.Domain = strings.TrimSpace(m.Domain)
	m.LocalPartTemplate = strings.TrimSpace(m.LocalPartTemplate)
	if !m.Enabled {
		return nil
	}
	switch m.Provider {
	case AgentMailProviderMailcow:
	case "":
		return fmt.Errorf("agent_mail: enabled requires a provider (v1: %q)", AgentMailProviderMailcow)
	default:
		return fmt.Errorf("agent_mail: unknown provider %q (v1 supports %q)", m.Provider, AgentMailProviderMailcow)
	}
	bu, err := url.Parse(m.BaseURL)
	if err != nil || (bu.Scheme != "http" && bu.Scheme != "https") || bu.Host == "" {
		return fmt.Errorf("agent_mail: base_url must be an absolute http(s) URL, e.g. https://mail.example.com (got %q)", m.BaseURL)
	}
	if m.Domain == "" || strings.ContainsAny(m.Domain, " 	@") || !strings.Contains(m.Domain, ".") {
		return fmt.Errorf("agent_mail: enabled requires the admin's bevin domain (an already DNS-configured domain in the provider, e.g. bevin.example.com)")
	}
	if m.LocalPartTemplate == "" {
		m.LocalPartTemplate = "bevin-{handle}"
	}
	if !strings.Contains(m.LocalPartTemplate, "{handle}") {
		return fmt.Errorf("agent_mail: local_part_template must contain {handle} (got %q)", m.LocalPartTemplate)
	}
	if m.ImapPort <= 0 || m.ImapPort > 65535 {
		m.ImapPort = 993
	}
	if m.SmtpPort <= 0 || m.SmtpPort > 65535 {
		m.SmtpPort = 465
	}
	if m.PollIntervalSeconds <= 0 {
		m.PollIntervalSeconds = 120
	}
	if m.ImapPollIntervalSeconds < 5 {
		m.ImapPollIntervalSeconds = 30
	}
	if m.MailboxQuotaMiB <= 0 {
		m.MailboxQuotaMiB = 1024
	}
	if m.SendIntervalSeconds < 0 {
		m.SendIntervalSeconds = 5
	}
	if m.RecipientCooldownSeconds <= 0 {
		m.RecipientCooldownSeconds = 120
	}
	if m.SendCapPerWindow <= 0 {
		m.SendCapPerWindow = 5
	}
	if m.SendWindowSeconds <= 0 {
		m.SendWindowSeconds = 600
	}
	return nil
}

// Path is the location of server.toml for a data dir.
func Path(dir string) string { return filepath.Join(filepath.Clean(dir), ServerFileName) }

// AgentPath is the location of a user's agent.toml (in the user's dir).
func AgentPath(dir string) string { return filepath.Join(filepath.Clean(dir), AgentFileName) }

// Exists reports whether server.toml is present (drives setup-mode detection).
func Exists(dir string) bool {
	_, err := os.Stat(Path(dir))
	return err == nil
}

// Load reads and validates server.toml from the data dir. A config whose
// version is newer than this build is refused (the operator must upgrade); a
// config at or below the current version is validated as-is (the next Save
// stamps the current version).
func Load(dir string) (*ServerConfig, error) {
	dir = filepath.Clean(dir)
	b, err := os.ReadFile(Path(dir))
	if err != nil {
		return nil, err
	}
	var cfg ServerConfig
	if err := toml.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", ServerFileName, err)
	}
	if cfg.Version > ConfigVersion {
		return nil, fmt.Errorf("server.toml version %d is newer than this bevin build (v%d) — upgrade bevin", cfg.Version, ConfigVersion)
	}
	if cfg.DataDir == "" {
		cfg.DataDir = dir
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Save writes server.toml atomically with 0600 permissions (it holds secrets).
func Save(dir string, cfg *ServerConfig) error {
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if cfg.DataDir == "" {
		cfg.DataDir = dir
	}
	cfg.Version = ConfigVersion
	b, err := toml.Marshal(cfg)
	if err != nil {
		return err
	}
	tmp := Path(dir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, Path(dir)); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// Validate applies defaults and checks required fields.
func (c *ServerConfig) Validate() error {
	// Defaults.
	if c.Bind == "" {
		c.Bind = "0.0.0.0"
	}
	if c.Logging.Level == "" {
		c.Logging.Level = "info"
	}
	if c.Auth.SessionTTLSeconds <= 0 {
		c.Auth.SessionTTLSeconds = DefaultSessionTTLSeconds
	}
	if c.MaxWorkspaceSize <= 0 {
		c.MaxWorkspaceSize = DefaultMaxWorkspaceSize
	}
	// NoProgress: the tool-loop stuck-detection DETECTION params (admin-tier).
	// Zero/invalid values fall back to the defaults — a partial or missing
	// [no_progress] section must not disable the detector. (The confidence
	// params are not config — they live in the agent package as named
	// constants.)
	if c.NoProgress.Enabled == nil {
		enabled := true
		c.NoProgress.Enabled = &enabled
	}
	if c.NoProgress.RepeatN <= 0 {
		c.NoProgress.RepeatN = 5
	}
	if c.NoProgress.Window <= 0 {
		c.NoProgress.Window = 10
	}
	if c.NoProgress.StateK <= 0 {
		c.NoProgress.StateK = 5
	}
	// Public base URI: optional (a local-only setup generates no outside
	// links) but must be a well-formed absolute http(s) URL when set, and is
	// REQUIRED when OAuth is enabled (the redirect is derived from it).
	c.BaseURI = strings.TrimSpace(c.BaseURI)
	if c.BaseURI != "" {
		bu, err := url.Parse(c.BaseURI)
		if err != nil || (bu.Scheme != "http" && bu.Scheme != "https") || bu.Host == "" {
			return fmt.Errorf("base_uri: must be an absolute http(s) URL, e.g. https://bevin.example.com (got %q)", c.BaseURI)
		}
	}
	if c.Auth.OAuth.Enabled && c.BaseURI == "" {
		return fmt.Errorf("base_uri: a public base URI is required when OAuth is enabled (the OAuth redirect is derived from it — set it in the wizard's server step or the admin's Server page)")
	}
	// Web push: the VAPID keys come as a pair (server-generated — the
	// admin keygen endpoint writes both at once). A half-set pair is a
	// broken state (public without private can never send), so it is a
	// loud config error, not a silent off.
	if (strings.TrimSpace(c.Push.VAPIDPublic) == "") != (strings.TrimSpace(c.Push.VAPIDPrivate) == "") {
		return fmt.Errorf("push: the VAPID keys must be set together (vapid_public + vapid_private) — they are server-generated as a pair (the admin Server page's Generate keys)")
	}
	// Email defaults (applied when the notifier is configured).
	if c.Email.Enabled {
		if c.Email.SMTPPort <= 0 {
			c.Email.SMTPPort = 587 // standard SMTP submission port
		}
		if c.Email.FromName == "" {
			c.Email.FromName = "bevin"
		}
		if c.Email.FromAddress == "" {
			c.Email.FromAddress = c.Email.Username
		}
	}
	// Agent mail: defaults + validation (see AgentMail.Normalize).
	if err := c.AgentMail.Normalize(); err != nil {
		return err
	}
	// Tools: the admin's per-tool settings. v1 = web_search (the Exa Search
	// API): when ENABLED it requires the one known provider ("exa") + a
	// non-blank API key — a typo'd provider or a missing key would otherwise
	// break the tool the first time the model used it, so the failure is a
	// loud config error at save/load instead. A DISABLED entry may carry
	// stale provider/key values (inert — enabling re-validates), so nothing
	// is enforced there.
	c.Tools.WebSearch.Provider = strings.TrimSpace(c.Tools.WebSearch.Provider)
	if c.Tools.WebSearch.Enabled {
		if c.Tools.WebSearch.Provider != "exa" {
			return fmt.Errorf("tools.web_search.provider: must be \"exa\" when web search is enabled (got %q)", c.Tools.WebSearch.Provider)
		}
		if strings.TrimSpace(c.Tools.WebSearch.APIKey) == "" {
			return errors.New("tools.web_search.api_key: an Exa API key is required when web search is enabled")
		}
	}
	// geo: the four geo tools'
	// single maps provider. When ENABLED it requires a known provider
	// ("google" | "nominatim") and, for the keyed one, a non-blank API
	// key — a typo'd provider or a missing key would otherwise break the
	// tools the first time the model used them, so the failure is a loud
	// config error at save/load instead (the web_search pattern). A
	// DISABLED entry may carry stale provider/key values (inert —
	// enabling re-validates). base_url is free-form (a self-hosted
	// endpoint — only meaningful for nominatim in v1, harmless otherwise).
	c.Tools.Geo.Provider = strings.TrimSpace(c.Tools.Geo.Provider)
	if c.Tools.Geo.Enabled {
		switch c.Tools.Geo.Provider {
		case "google":
			if strings.TrimSpace(c.Tools.Geo.APIKey) == "" {
				return errors.New("tools.geo.api_key: a Google Maps Platform API key is required when geo is enabled with the google provider")
			}
		case "nominatim":
		case "":
			return errors.New("tools.geo.provider: a provider is required when geo is enabled (this build knows: google, nominatim)")
		default:
			return fmt.Errorf("tools.geo.provider: unknown provider %q when geo is enabled (this build knows: google, nominatim)", c.Tools.Geo.Provider)
		}
	}
	// Sandbox: per-user containers are not optional —
	// canonicalize Enabled to true at load (a pre-mandatory config's
	// enabled=false, the old setup opt-out, is turned on), then loud
	// validation of the values (a typo in the network mode must not
	// silently fall back to a default).
	c.Sandbox.Enabled = true
	{
		if c.Sandbox.Network == "" {
			c.Sandbox.Network = "veth"
		}
		if c.Sandbox.Network != "veth" && c.Sandbox.Network != "private" {
			return fmt.Errorf("sandbox.network: must be \"veth\" or \"private\" (got %q)", c.Sandbox.Network)
		}
		if c.Sandbox.Cores < 0 || c.Sandbox.Cores > 128 {
			return fmt.Errorf("sandbox.cores: must be 0 (platform default) or 1-128 (got %d)", c.Sandbox.Cores)
		}
		if c.Sandbox.MemoryMB < 0 || c.Sandbox.MemoryMB > 1048576 {
			return fmt.Errorf("sandbox.memory_mb: must be 0 (platform default) or 1-1048576 (got %d)", c.Sandbox.MemoryMB)
		}
		if c.Sandbox.DiskMB < 0 || c.Sandbox.DiskMB > 1048576 {
			return fmt.Errorf("sandbox.disk_mb: must be 0 (no cap) or 1-1048576 (got %d)", c.Sandbox.DiskMB)
		}
	}
	// Internal model IDs are what everything references (slot pools,
	// conversation active model, per-user defaults) — fill any missing ones
	// (also repairs pre-existing files saved before IDs were derived).
	assignModelIDs(c.Models)
	for i := range c.Models {
		if c.Models[i].Slots < 1 {
			c.Models[i].Slots = 1 // every model has at least one execution slot
		}
		if c.Models[i].DisplayName == "" {
			c.Models[i].DisplayName = c.Models[i].ModelID
		}
		// The model profile (internal/profile): blank self-heals to general
		// (pre-existing configs have no profile field — the flat-v1 rule), a
		// SET unknown name is a loud config error (a typo silently changing
		// harness behavior must never happen).
		if p, err := ResolveProfileName(fmt.Sprintf("models[%d]", i), c.Models[i].Profile); err != nil {
			return err
		} else {
			c.Models[i].Profile = p
		}
		// Canonicalize the base URL (also repairs pre-existing files with a
		// schemeless "host:port" — such a value made the provider client
		// fail at request time with "unsupported protocol scheme").
		c.Models[i].BaseURL = NormalizeBaseURL(c.Models[i].BaseURL)
	}
	for i := range c.Aux {
		c.Aux[i].BaseURL = NormalizeBaseURL(c.Aux[i].BaseURL)
		if c.Aux[i].Slots < 1 {
			c.Aux[i].Slots = 1 // every aux model has at least one execution slot
		}
		if err := validateAuxKinds(fmt.Sprintf("aux[%d]", i), c.Aux[i]); err != nil {
			return err
		}
		// The same profile resolution as the main models (uniform surface —
		// see the models loop above).
		if p, err := ResolveProfileName(fmt.Sprintf("aux[%d]", i), c.Aux[i].Profile); err != nil {
			return err
		} else {
			c.Aux[i].Profile = p
		}
	}
	// The aux execution-slot pools (derived from the live model set — see
	// AssignAuxPoolIDs): after both base-URL canonicalization passes, so an
	// exact match compares canonical forms.
	AssignAuxPoolIDs(c)
	// Required.
	if len(c.Models) == 0 {
		return errors.New("server.toml: at least one [[models]] entry is required")
	}
	for i, m := range c.Models {
		if m.Provider == "" || m.BaseURL == "" || m.ModelID == "" {
			return fmt.Errorf("server.toml: models[%d] (%q) needs provider, base_url and model_id", i, m.ID)
		}
		if err := CheckBaseURL(fmt.Sprintf("models[%d]", i), m.BaseURL); err != nil {
			return err
		}
	}
	for i, m := range c.Aux {
		if m.BaseURL != "" {
			if err := CheckBaseURL(fmt.Sprintf("aux[%d]", i), m.BaseURL); err != nil {
				return err
			}
		}
	}
	if c.Auth.SessionSecret == "" {
		return errors.New("server.toml: auth.session_secret is required")
	}
	return nil
}

// NormalizeBaseURL brings a model's API base URL to the canonical form the
// provider clients require: an absolute http(s) URL, trailing slashes
// trimmed, and the /v1 path present. A missing scheme defaults to http (the
// common case for a local llama.cpp / Ollama on a LAN; an https endpoint
// should be written with its scheme); a missing path gets /v1 appended
// (OpenAI-compatible endpoints live under /v1); an existing path — /v1
// already typed or a custom prefix — is preserved as-is. Applied at every
// save path (validateModels, CommitEdit) and at load (Validate), so a
// schemeless "host:port" can never reach the provider client.
func NormalizeBaseURL(s string) string {
	u := strings.TrimSpace(s)
	if u == "" {
		return ""
	}
	// A schemeless value (a bare "host:port" — what users actually type for a
	// local model) gets the http default. Values that DO carry a scheme
	// (http, https, or something else like ftp) pass through untouched here;
	// checkBaseURL is the one that rejects the non-http(s) schemes.
	if !strings.Contains(u, "://") {
		u = "http://" + u
	}
	u = strings.TrimRight(u, "/")
	pu, err := url.Parse(u)
	if err != nil || pu.Scheme == "" || pu.Host == "" {
		return u // malformed — left as-is for Validate to reject
	}
	if pu.Path == "" || pu.Path == "/" {
		u += "/v1"
	}
	return u
}

// CheckBaseURL rejects a model base URL that is not an absolute http(s) URL
// — the check that turns a garbage value into a loud config error instead of
// a request-time "unsupported protocol scheme" failure.
func CheckBaseURL(where, base string) error {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("server.toml: %s base_url %q must be an absolute http(s) URL, e.g. http://host:port/v1", where, base)
	}
	return nil
}

// ModelIDSlug derives a model's internal ID from its provider model id:
// lowercased, non-alphanumerics collapsed to single dashes, capped at 40
// chars. The internal ID is what every other piece references (conversation
// active model, per-user default, slot pools, depends_on), so it must never
// be empty.
func ModelIDSlug(modelID string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(modelID) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == '.' || r == ' ' || r == '/':
			b.WriteRune('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		s = "model"
	}
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}

// ResolveProfileName resolves a model's profile name: a blank becomes the
// default profile (general — pre-existing configs have no profile field, the
// flat-v1 rule: no migrations), and a set name must be known to the registry
// (internal/profile) — an unknown name is a loud config error, so a typo can
// never silently change the harness behavior a model runs under.
func ResolveProfileName(where, name string) (string, error) {
	n := strings.TrimSpace(name)
	if n == "" {
		return profile.General, nil
	}
	if _, err := profile.Get(n); err != nil {
		return "", fmt.Errorf("server.toml: %s: %w", where, err)
	}
	return n, nil
}

// assignModelIDs fills any missing internal model IDs, deterministically
// derived from model_id with a collision suffix (m, m-2, m-3,...) so two
// entries can never collapse onto one slot pool.
func assignModelIDs(models []Model) {
	seen := map[string]bool{}
	for i := range models {
		if models[i].ID != "" {
			seen[models[i].ID] = true
			continue
		}
		base := ModelIDSlug(models[i].ModelID)
		id, n := base, 2
		for seen[id] {
			id = fmt.Sprintf("%s-%d", base, n)
			n++
		}
		models[i].ID = id
		seen[id] = true
	}
}

// validateAuxKinds checks an aux model's Kinds set: non-empty, every
// kind known, and image kinds on a provider that can serve them (only
// "openai" implements ImageGenerator — a typo or a wrong provider is a
// loud config error at save/load, never a surprise at generation time).
func validateAuxKinds(where string, a AuxModel) error {
	if len(a.Kinds) == 0 {
		return fmt.Errorf("server.toml: %s: at least one kind is required (vision, audio, video, image-generation, image-edit)", where)
	}
	seen := map[string]bool{}
	for _, k := range a.Kinds {
		switch k {
		case "vision", "audio", "video":
		case "image-generation", "image-edit":
			if a.Provider != "openai" {
				return fmt.Errorf("server.toml: %s: kind %q requires provider \"openai\" (got %q)", where, k, a.Provider)
			}
		default:
			return fmt.Errorf("server.toml: %s: unknown kind %q (vision, audio, video, image-generation, image-edit)", where, k)
		}
		if seen[k] {
			return fmt.Errorf("server.toml: %s: duplicate kind %q", where, k)
		}
		seen[k] = true
	}
	return nil
}

// AssignAuxPoolIDs derives each aux model's execution-slot pool id (the
// scheduler pool key its perception requests submit to). It is a RELATIONSHIP
// against the live model set, so it is recomputed at every Validate — never
// trusted from a stored file — and the agent re-derives it at (re)load as a
// defense against configs that skipped validation:
//
// - an aux model that EXACTLY matches an existing main model — same
// provider, base URL, and model id (the same upstream model behind the
// same endpoint; the API key is an auth detail, not identity) — reuses
// THAT MAIN MODEL'S pool (its internal id). Its perception requests then
// share that model's execution slots with its conversations — the same
// physical capacity, one bound. Two matching main models (the same
// endpoint listed twice) resolve to the FIRST in catalog order.
// - an unmatched aux model gets its OWN pool under a derived id: "aux-" +
// ModelIDSlug(model_id), collision-suffixed (aux-v, aux-v-2,...) against
// the main ids and the earlier aux entries, so it can never collapse
// onto a main model's pool or a sibling aux's.
//
// Matched or not, the result is deterministic for a given config.
func AssignAuxPoolIDs(c *ServerConfig) {
	taken := make(map[string]bool, len(c.Models))
	for _, m := range c.Models {
		taken[m.ID] = true
	}
	for i := range c.Aux {
		id := ""
		for _, m := range c.Models {
			if m.Provider == c.Aux[i].Provider && m.BaseURL == c.Aux[i].BaseURL && m.ModelID == c.Aux[i].ModelID {
				id = m.ID // exact match: reuse the main model's pool
				break
			}
		}
		if id == "" {
			base := "aux-" + ModelIDSlug(c.Aux[i].ModelID)
			id = base
			for n := 2; taken[id]; n++ {
				id = fmt.Sprintf("%s-%d", base, n)
			}
		}
		taken[id] = true
		c.Aux[i].PoolID = id
	}
}

// DefaultDataDir is the server binary's own directory (cross-platform: works
// for a Windows.exe and a Linux ELF alike).
func DefaultDataDir() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err2 := filepath.EvalSymlinks(exe); err2 == nil {
		exe = r
	}
	return filepath.Dir(exe), nil
}

// CleanPath expands a leading "~" and resolves to an absolute, cleaned path.
func CleanPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		rel := strings.TrimPrefix(p, "~")
		rel = strings.TrimPrefix(rel, "/")
		rel = strings.TrimPrefix(rel, `\`)
		p = filepath.Join(home, rel)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

// GenerateSessionSecret returns a 32-byte random secret, hex-encoded.
func GenerateSessionSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// ResolveDisplayName maps a (possibly overloaded) display name to the concrete
// Model a conversation should use. Several configured models may share one
// display name (many-to-one); among the AVAILABLE models (Enabled and not
// auto-disabled) with that display name, it returns the one with the most idle
// execution capacity.
//
// idleSlots reports a model's currently idle slots (from the per-model slot
// scheduler); pass nil before that exists to fall back to total slot capacity,
// then catalog order (ties keep the earlier model). The conversation stores the
// returned Model and keeps it fixed for the rest of the conversation, re-running
// resolution only when the user picks a different model, at which point the new
// choice is what gets resolved.
func ResolveDisplayName(models []Model, displayName string, idleSlots func(Model) int) (Model, bool) {
	var candidates []Model
	for _, m := range models {
		if m.Available() && m.DisplayName == displayName {
			candidates = append(candidates, m)
		}
	}
	if len(candidates) == 0 {
		return Model{}, false
	}
	best, bestScore := candidates[0], -1
	for i, m := range candidates {
		score := m.Slots
		if idleSlots != nil {
			score = idleSlots(m)
		}
		if i == 0 || score > bestScore {
			best, bestScore = m, score
		}
	}
	return best, true
}
