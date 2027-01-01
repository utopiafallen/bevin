// Package server is the HTTP front end. A swappable Router hosts either the
// setup-mode mux or the normal-mode App, so the in-process setup→normal
// transition swaps the router without a restart. The App is the normal-mode
// handler: health, login/logout, the (auth-gated) chat API, and the embedded UI.
package server

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/agent"
	"github.com/utopiafallen/bevin/internal/auth"
	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/email"
	"github.com/utopiafallen/bevin/internal/nodes"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/sandbox"
	"github.com/utopiafallen/bevin/internal/serverlog"
	"github.com/utopiafallen/bevin/internal/setup"
	"github.com/utopiafallen/bevin/internal/store"
	"github.com/utopiafallen/bevin/web"
)

// Router is a swappable http.Handler for the in-process setup→normal transition.
type Router struct {
	mu      sync.RWMutex
	current http.Handler
}

// ServeHTTP delegates to the current handler.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.RLock()
	h := r.current
	r.mu.RUnlock()
	if h == nil {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	h.ServeHTTP(w, req)
}

// Swap atomically replaces the current handler.
func (r *Router) Swap(h http.Handler) {
	r.mu.Lock()
	r.current = h
	r.mu.Unlock()
}

// App is the normal-mode HTTP app.
type App struct {
	cfg     *config.ServerConfig
	prov    auth.Provider
	ag      *agent.Agent
	mux     *http.ServeMux
	ttl     time.Duration
	dataDir string
	edit    *setup.Manager
	srv     *store.ServerStore
	// mail is the SMTP sender (nil when email is not configured; notify is a
	// no-op in that case).
	mail *email.Sender
	// cfgMu guards cfg + mail: a config save (the admin config pages) swaps
	// both in under the lock so readers never see a torn state.
	cfgMu sync.RWMutex
	// sandboxBk is the per-user container backend (nil = sandboxing
	// disabled in the config, or unsupported on this platform). Guarded
	// by cfgMu (rebuilt on a config save when the [sandbox] area changes).
	sandboxBk sandbox.Backend
	// vaultSvc is the credential vault's service: the user's programmatic secrets, server.db v6
	// under a 0o600 key in the data dir. nil = the vault is unavailable
	// (no key — the endpoints 503, the agent's tools answer
	// "unavailable", the exec substitution seam leaves refs
	// unresolved). Built once in NewNormal (the key is not
	// config-reloadable — a key rotation is a manual operation).
	vaultSvc *vaultService
	// oauthMu guards oauthStates: the single-use OAuth flow states.
	oauthMu     sync.Mutex
	oauthStates map[string]time.Time
	// supCancel stops the sidecar supervisor (started by NewNormal).
	supCancel context.CancelFunc
	// diskMon is the per-user disk-usage monitor (background walker +
	// frozen state with hysteresis); the gate + scheduler read its cached
	// frozen state. Nil-safe (a nil monitor never freezes anyone).
	diskMon *diskMonitor
	// diskCancel stops the disk monitor's periodic walk.
	diskCancel context.CancelFunc
	// agentMailCancel stops the agent-mail control-plane loop (the
	// mailbox reconciler — stage 1 of agent mail). The SEND GATE
	// (sendG/sendGOnce — one SMTP session at a time, domain-wide pacing)
	// is lazy: built on first send, not at construction (the tests build
	// App directly).
	agentMailCancel context.CancelFunc
	sendG           *sendGate
	sendGOnce       sync.Once
	// agentMailWake routes a received (stamped) agent-mail message into its
	// conversation (stage 3): called with the mailbox owner's handle, the
	// conversation the stamp names, the composed wake text, and the
	// message's attached images (the turn's images — nil when the mail
	// carried none). Production wires it to a detached turn
	// (wakeAgentMailTurn); the tests wire a recorder (testApp builds no
	// agent).
	agentMailWake func(handle, convID, wakeText string, images []agent.TurnImage)
	// nodeSrv is the BEVIN NODE control plane (the user's paired
	// machines — pairing, the S3 registry, the live-session hub, job
	// wakes). Built unconditionally in NewNormal (cheap; its server
	// key file is only written when pairing first happens); the device
	// tools are offered per user per turn (the wire filter).
	nodeSrv *nodes.Service
	// events is the per-user nudge hub behind GET /api/me/events
	// (multi-device sync); built in routes().
	events *eventHub
	// turns is the in-flight-turn fan-out behind GET
	// /api/conversations/{id}/stream (the re-attach point for a turn the
	// viewer left mid-way); built in routes().
	turns *turnStreamer
	// loginLimiter rate-limits /login (per IP + per handle); lazily built
	// on first use (apps built by hand in tests get the same defaults).
	loginLimitOnce sync.Once
	loginLimiter   *loginLimiter
	// baseProvisioning marks the base-image re-provisioner goroutine as
	// started (it exits by itself once the base image is ready; the flag
	// only stops duplicate launches from config-save rebuilds).
	baseProvisioning bool
}

// NewNormal builds the normal-mode app from a loaded config.
func NewNormal(dataDir string, srv *store.ServerStore, prov auth.Provider) (*App, error) {
	cfg, err := config.Load(dataDir)
	if err != nil {
		return nil, err
	}
	// The handle→role resolver (the server's user table — the agent's
	// per-user stores carry no roles). It is passed to agent.New so the
	// boot built-ins sync + catch-up tick can EXCLUDE admin's curation
	// built-ins before they can fire, and re-wired below via
	// SetUserRoleLookup for the live environment-gate reads (idempotent —
	// the same field). The closure captures srv (stable for the App's
	// life), so it is usable even during agent.New's boot pass.
	roleLookup := func(h string) string {
		u, err := srv.GetUser(h)
		if err != nil {
			return ""
		}
		return u.Role
	}
	// The credential vault: the key
	// lives in the data dir (0o600), the rows in server.db v6. A
	// missing/corrupt key = the vault is UNAVAILABLE (v1's rule: a
	// clear state, never a plaintext fallback, never a silent re-key)
	// — the rest of bevin runs, the vault's surface answers
	// "unavailable", and the log says why.
	vaultService, vaultErr := newVaultService(dataDir, srv)
	if vaultErr != nil {
		log.Printf("bevin: vault unavailable: %v", vaultErr)
		vaultService = nil
	}
	agentOpts := []agent.Option{agent.WithRoleLookup(roleLookup)}
	if vaultService != nil {
		agentOpts = append(agentOpts, agent.WithVault(vaultService))
	}
	// The provider health monitor (PROVIDER HEALTH — the periodic Models()
	// probe pass; the live-call marks + the turn-loop failover work
	// regardless): a down endpoint is detected between calls, and a turn
	// whose provider dies mid-request fails over to a healthy one.
	agentOpts = append(agentOpts, agent.WithHealthProbe())
	ag, err := agent.New(cfg, dataDir, agentOpts...)
	if err != nil {
		return nil, err
	}
	edit := setup.New(dataDir, cfg.Bind, 0, srv, prov, nil)
	// Build the SMTP sender (nil when email is not configured; notify is a
	// no-op in that case). A config save (adminConfigSave) swaps cfg + mail +
	// hot-reloads the agent via applyConfig.
	mail := email.New(cfg.Email)
	a := &App{cfg: cfg, prov: prov, ag: ag, ttl: time.Duration(cfg.Auth.SessionTTLSeconds) * time.Second, dataDir: dataDir, edit: edit, srv: srv, mail: mail, vaultSvc: vaultService}
	a.buildSandbox(cfg)
	a.routes()
	// Multi-device sync: every conversation row the agent persists nudges
	// the user's open tabs (the hub's per-user fan-out) so a second tab —
	// desktop + phone — re-pulls the conversation and stays current. The
	// hook must stay non-blocking (broadcast never blocks) and survives
	// Reload (applyConfig reloads this same Agent, not a new one).
	a.ag.NotifyMessage = func(handle, convID string, seq int) {
		a.events.broadcast(handle, event{Type: "message", ConversationID: convID, Seq: seq})
	}
	// Deletions ride the same event with the deleted flag: only a
	// deletion can need the client's full-history reconciliation
	// (an append is fully served by the paged path).
	a.ag.NotifyMessageDeleted = func(handle, convID string, seq int) {
		a.events.broadcast(handle, event{Type: "message", ConversationID: convID, Seq: seq, Deleted: true})
	}
	// The user message queue's delivery (a queued row became a P3 row at
	// a turn's boundary or start): the "queue" nudge (the clients
	// re-pull the strip — the delivered chip leaves) + the transcript.
	// The delivered row's own "message" nudge fires separately through
	// the store's AfterAppend hook (the row is persisted by the same
	// user store), so this seam is the strip's half of the update.
	a.ag.SetQueueDeliveryHook(func(handle, convID string) {
		a.events.broadcast(handle, event{Type: "queue", ConversationID: convID})
	})
	// A conversation-row change the list must reflect (the rolling purpose,
	// via set_purpose — the purpose renders in place of the title as the
	// list label): the same "conversation" nudge the CRUD handlers fire.
	a.ag.NotifyConversation = func(handle, convID string) {
		a.events.broadcast(handle, event{Type: "conversation", ConversationID: convID})
	}
	// Web push (the PWA stage 2, job-framed — the JOBS rule): a job's run
	// settled into a terminal state (done/blocked —
	// fired from the task runner's settle point, alongside the
	// completion-summary post). The title names the JOB that spawned
	// the run (the board's deep link: ?job= — the SW prefers job_id);
	// the fallback (a task with no cron origin, defensive) keeps the
	// task's title. Same non-blocking contract as the nudges above; the
	// framing + reason first-line compose here.
	a.ag.NotifyTaskTerminal = func(handle, jobID, jobName, taskTitle, convID, state, summary string) {
		name, deep := taskTitle, ""
		if jobName != "" {
			name, deep = jobName, jobID
		}
		a.pushSend(handle, "Job \u201c"+name+"\u201d is "+state, firstLineOf(summary, 120), convID, deep, "job")
	}
	// The cron system's `notify` action: a
	// fired job's title + body (already bound from the hook's context)
	// over the SAME fan-out as the run-terminal pushes — the
	// subscription list is the gate (a no-op when the user has no
	// subscribed devices). Deep-links the board on the job (the job is
	// where the user sees its history + state).
	a.ag.CronNotify = func(handle, jobID, title, body string) {
		a.pushSend(handle, title, firstLineOf(body, 120), "", jobID, "job")
	}
	// The board's live update: a job's state or run
	// changed (a tick evaluated it, a one-shot consumed itself, a
	// pause/resume/stop-run/delete landed) — the event hub's "job"
	// nudge; the board re-pulls its list on it (nudge-then-pull).
	a.ag.NotifyJobChanged = func(handle, jobID string) {
		a.events.broadcast(handle, event{Type: "job", ConversationID: jobID})
	}
	// Start the sidecar supervisor: it ensures the sidecars (Qdrant, the
	// llama-server embedder, ffmpeg, poppler) are up at boot (re-launching any
	// that are down after a bevin restart or machine reboot) and respawns any
	// that die mid-session; the filesystem kinds (ffmpeg, poppler) also
	// auto-provision when setup never recorded them (a server that predates
	// the kind — the endpoints persist to server.toml on first landing). It
	// runs in a background goroutine + is stopped by App.Close. It never
	// blocks the app from coming up (a slow model load or a first-time
	// download happens in the background; the agent degrades until the
	// sidecar is up).
	sm := setup.NewSidecarManager(nil, nil)
	supCtx, supCancel := context.WithCancel(context.Background())
	a.supCancel = supCancel
	go sm.Supervise(supCtx, cfg)
	// Start the disk-usage monitor: a background walker that tracks each
	// user's storage against the per-user cap (a frozen state with
	// hysteresis). Prime does a synchronous initial scan so the gate has
	// data on the first request; Start runs the periodic walk. The cap is
	// read LIVE from config (applyConfig swaps cfg), so an admin edit
	// applies from the next scan without a restart.
	a.diskMon = newDiskMonitor(dataDir,
		func() int { return a.liveCfg().Sandbox.DiskMB },
		a.userHandles,
	)
	// Wire the two-way link between the disk monitor + the scheduler:
	// (1) the scheduler defers a user's queued work while they're over the
	// cap (a disk-monitored frozen state), and (2) when a user gets back
	// under the cap (unfreezes) the monitor re-dispatches the scheduler so
	// their deferred work runs. The cap is read LIVE from config (an admin
	// edit applies from the next scan without a restart).
	dm := a.diskMon
	a.ag.SetDiskFrozen(func(h string) bool { return dm.Frozen(h) })
	a.diskMon.SetOnUnfreeze(func(string) { a.ag.PokeAll() })
	// Wire the container backend into the file tools (edit_file operates
	// INSIDE the user's container — the shared medium between the user's
	// parallel conversations). The resolver tracks the LIVE backend across
	// config-save rebuilds.
	a.ag.SetContainerBackend(func() sandbox.Backend { return a.sandboxBackend() })
	// Wire the user-role lookup into the agent tools' environment gate
	// (the "admin does not participate as a regular user" rule the
	// sandbox HTTP API enforces — the agent tools mirror it so a cron or
	// agent turn for the admin never auto-creates the admin container).
	// Re-wires the SAME resolver passed to agent.New (idempotent — the
	// boot pass already saw it; this keeps it for the live gate reads).
	a.ag.SetUserRoleLookup(roleLookup)
	// Wire the persisted geo quota ledger (server.db — the S2 rows): the
	// geo tools' fail-closed paid-tier boundary must survive a restart (a
	// restarted process must not think the month's free calls are
	// unspent). The adapter qualifies the rows with the counting
	// provider's name (v1: google — nominatim's rate is in-memory).
	a.ag.SetQuotaCounter(&geoQuotaCounter{srv: srv})
	// The agent's workspace_delete re-checks disk usage immediately (same
	// re-check the server's own delete endpoint runs — a delete frees
	// space, and the frozen state should reflect it at once).
	a.ag.SetDiskRecheck(a.recheckDisk)
	a.diskMon.Prime()
	diskCtx, diskCancel := context.WithCancel(context.Background())
	a.diskCancel = diskCancel
	a.diskMon.Start(diskCtx)
	// The agent-mail control plane: a mailbox per user, reconciled on the
	// configured poll interval (inert unless the [agent_mail] section is
	// configured — the loop re-checks the live config every tick, so an
	// admin save applies without a restart).
	amCtx, amCancel := context.WithCancel(context.Background())
	a.agentMailCancel = amCancel
	// The send path (stage 2): the send_agent_mail tool's executor rides
	// this (the server owns the live-config read, the identity store, and
	// the provider — the agent package stays store-free).
	a.ag.SendAgentMail = a.sendAgentMail
	// The receive path (stage 3): a stamped inbound mail wakes its
	// conversation — the production hook is a detached turn (the poll
	// pass must never block on a model call).
	a.agentMailWake = a.wakeAgentMailTurn
	a.startAgentMailLoop(amCtx)
	// The BEVIN NODE control plane: the user's paired machines (the
	// remote halves that drive the heavy creative apps on the user's
	// own hardware). The service
	// is unconditional (a server without paired users simply never
	// writes its key file); the agent bridge + the job wake ride the
	// same seams as agent mail (the agent stays store-free).
	a.nodeSrv = nodes.NewService(a.dataDir, srv)
	a.nodeSrv.SetJobWake(a.wakeDeviceJobTurn)
	a.ag.Node = &agent.NodeBridge{
		Has:         a.nodeSrv.HasNodes,
		List:        a.nodeDeviceList,
		Call:        a.nodeDeviceCall,
		RegisterJob: a.nodeRegisterJob,
		PushFile:    a.nodePushFile,
		PullFile:    a.nodePullFile,
	}
	// Start the base-image re-provisioner: the normal-mode counterpart of
	// the setup's base provisioning. It keeps the base container image
	// provisioned — a bevin upgrade that bumped the image pin, a base in
	// the old on-disk format (the pre-CIM extraction), or a wiped base
	// dir triggers a background (re)provision. It never blocks startup
	// (containers simply can't be created until it is ready) and exits
	// by itself once the base is ready.
	a.startBaseReprovisioner()
	return a, nil
}

// ServeHTTP implements http.Handler. JSON responses are gzip-compressed
// when the client accepts it (a full /messages payload is megabytes of
// text — reasoning traces — and compresses several-fold; the reverse
// proxy may or may not encode, so the origin does it itself). Only
// application/json responses engage: event streams, file downloads, and
// page assets pass through untouched.
func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if acceptsGzip(r) {
		gw := &gzipResponseWriter{ResponseWriter: w}
		a.mux.ServeHTTP(gw, r)
		_ = gw.Close()
		return
	}
	a.mux.ServeHTTP(w, r)
}

func acceptsGzip(r *http.Request) bool {
	for _, tok := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		tok = strings.TrimSpace(tok)
		if tok == "gzip" || strings.HasPrefix(tok, "gzip;") {
			return true
		}
	}
	return false
}

// gzipResponseWriter compresses only when the handler's response is
// JSON: the decision lands at WriteHeader, when the handler has set
// its Content-Type. Other content types (event streams, raw files,
// HTML) are written through uncompressed.
type gzipResponseWriter struct {
	http.ResponseWriter
	gz      *gzip.Writer
	started bool // the gzip decision has been made
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	if !w.started {
		w.started = true
		if strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Vary", "Accept-Encoding")
			w.Header().Del("Content-Length")
			w.gz = gzip.NewWriter(w.ResponseWriter)
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	if !w.started {
		w.WriteHeader(http.StatusOK)
	}
	if w.gz != nil {
		return w.gz.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

func (w *gzipResponseWriter) Flush() {
	if w.gz != nil {
		_ = w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *gzipResponseWriter) Close() error {
	if w.gz != nil {
		return w.gz.Close()
	}
	return nil
}

// Hijack passes through to the underlying writer (the node WebSocket
// upgrade) — a gzip wrapper must not break it.
func (w *gzipResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("underlying ResponseWriter does not support hijacking")
}

// Close releases per-user stores and stops every running user container
// (the server-shutdown cleanup: a browser child or a host-side container
// must not outlive the server). The containers go BEFORE the agent close:
// in-flight work that notices the stopped environment can still persist
// its result while the per-user stores are open.
func (a *App) Close() {
	if a.supCancel != nil {
		a.supCancel()
	}
	if a.diskCancel != nil {
		a.diskCancel()
	}
	if a.agentMailCancel != nil {
		a.agentMailCancel()
	}
	a.stopAllContainers()
	a.ag.Close()
}

func (a *App) routes() {
	a.events = newEventHub()
	a.turns = newTurnStreamer()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", a.health)
	mux.HandleFunc("POST /login", a.login)
	mux.HandleFunc("POST /logout", a.logout)
	mux.HandleFunc("GET /api/me", a.requireAuth(a.me))
	// The per-user nudge channel (multi-device sync): one long-lived SSE
	// per signed-in tab. A second tab of the same user (desktop + phone)
	// learns a conversation changed and re-pulls it — the channel carries
	// events only, never message content.
	mux.HandleFunc("GET /api/me/events", a.requireAuth(a.userEvents))
	// Web push (the PWA stage 2): per-user subscription management.
	// The subscription IS the delivery gate (there is no "notifications
	// on" flag) — a user is automatically enabled for notifications
	// once subscribed; disabling means unsubscribing this device.
	mux.HandleFunc("GET /api/push/status", a.requireAuth(a.pushStatus))
	mux.HandleFunc("POST /api/push/subscribe", a.requireAuth(a.pushSubscribe))
	mux.HandleFunc("DELETE /api/push/subscribe", a.requireAuth(a.pushSubscribe))
	mux.HandleFunc("GET /api/models", a.requireAuth(a.models))
	// The per-user default model (agent.toml) — the same setting onboarding
	// writes, changeable later from the profile page.
	mux.HandleFunc("PUT /api/default-model", a.requireAuth(a.setDefaultModel))
	// The chat API is the user interaction surface: the admin is not a
	// regular user, so it rejects admin sessions (GET / sends them to the
	// dashboard instead; this also stops a stale user tab from chatting as
	// the admin).
	mux.HandleFunc("POST /api/conversations", a.chatGate(a.diskGate(a.createConversation)))
	mux.HandleFunc("GET /api/conversations", a.chatGate(a.listConversations))
	mux.HandleFunc("GET /api/conversations/{id}", a.chatGate(a.getConversation))
	mux.HandleFunc("PATCH /api/conversations/{id}", a.chatGate(a.updateConversation))
	mux.HandleFunc("DELETE /api/conversations/{id}", a.chatGate(a.deleteConversation))
	mux.HandleFunc("POST /api/conversations/{id}/threads", a.chatGate(a.createThread))
	mux.HandleFunc("GET /api/conversations/search", a.chatGate(a.searchConversations))
	mux.HandleFunc("GET /api/search", a.chatGate(a.searchAll))
	// Jobs (the board): the user-facing surface of
	// the scheduled-work system. Monitor + kill only: there is no
	// creation endpoint — creation and edits go through the agent's
	// cron tools (the user says what they want in chat).
	mux.HandleFunc("GET /api/jobs", a.chatGate(a.listJobs))
	mux.HandleFunc("GET /api/jobs/{id}", a.chatGate(a.getJob))
	mux.HandleFunc("POST /api/jobs/{id}/pause", a.chatGate(a.pauseJob))
	mux.HandleFunc("POST /api/jobs/{id}/resume", a.chatGate(a.resumeJob))
	mux.HandleFunc("POST /api/jobs/{id}/stop-run", a.chatGate(a.stopJobRun))
	mux.HandleFunc("DELETE /api/jobs/{id}", a.chatGate(a.deleteJob))
	mux.HandleFunc("GET /api/conversations/{id}/messages", a.chatGate(a.getMessages))
	// The audit forensics view: EVERY row of the
	// conversation in seq order — the display filter bypassed. A NEW
	// endpoint: the chat's messages endpoint above keeps its filter (the
	// client's dedupe/seq machinery assumes it).
	mux.HandleFunc("GET /api/conversations/{id}/raw", a.chatGate(a.getRawMessages))
	// The audit page: the egress trail (zone
	// 1, step 4) + the security review's report (zone 2, step 5).
	mux.HandleFunc("GET /api/audit/egress", a.chatGate(a.getAuditEgress))
	mux.HandleFunc("GET /api/audit/review", a.chatGate(a.getAuditReview))
	// The re-attach point for an in-flight turn (the streaming connection
	// a viewer that left mid-turn loses — see turnstream.go): 409 when no
	// turn is running.
	mux.HandleFunc("GET /api/conversations/{id}/stream", a.chatGate(a.attachTurnStream))
	mux.HandleFunc("GET /api/conversations/{id}/attachments/{att}", a.chatGate(a.getAttachment))
	// The chat UI's explicit workspace upload (the image-path standard's
	// stage 0): the picked image lands in the conversation's active
	// workspace attachments/ dir BEFORE the message sends; the response's
	// file.user_path is the name authority the marker is composed from.
	mux.HandleFunc("POST /api/conversations/{id}/attachments", a.chatGate(a.diskGate(a.uploadChatAttachment)))
	// The browser-flow surface: the card's
	// static preview, the streaming popup (frame stream + input relay),
	// and the card's buttons (complete/cancel). chatGate: the owner's own
	// conversations; the flow endpoints re-check the flow's user +
	// conversation (a flow is only reachable from the conversation that
	// asked for it).
	mux.HandleFunc("GET /api/conversations/{id}/browser-flows/{flow}/snapshot", a.chatGate(a.getBrowserFlowSnapshot))
	mux.HandleFunc("GET /api/conversations/{id}/browser-flows/{flow}/stream", a.chatGate(a.streamBrowserFlow))
	mux.HandleFunc("POST /api/conversations/{id}/browser-flows/{flow}/input", a.chatGate(a.postBrowserFlowInput))
	mux.HandleFunc("POST /api/conversations/{id}/browser-flows/{flow}/finish", a.chatGate(a.postBrowserFlowFinish))
	// The credential vault: the
	// user's own surface (the vault section in the side nav) — the
	// entry list (metadata only), the add form (the card's form,
	// reused), mask→show reveal, delete — and the
	// vault_set card's buttons (complete/cancel; the complete endpoint
	// is the harness's save: form → encrypt → store → resolve, the
	// value never touches the agent).
	mux.HandleFunc("GET /api/vault", a.requireAuth(a.listVault))
	mux.HandleFunc("POST /api/vault", a.requireAuth(a.postVault))
	mux.HandleFunc("DELETE /api/vault/{name}", a.requireAuth(a.deleteVault))
	mux.HandleFunc("GET /api/vault/{name}/reveal", a.requireAuth(a.revealVault))
	mux.HandleFunc("POST /api/conversations/{id}/vault-flows/{flow}/complete", a.chatGate(a.postVaultFlowComplete))
	mux.HandleFunc("POST /api/conversations/{id}/vault-flows/{flow}/cancel", a.chatGate(a.postVaultFlowCancel))
	mux.HandleFunc("POST /api/conversations/{id}/messages", a.chatGate(a.diskGate(a.sendMessage)))
	mux.HandleFunc("POST /api/conversations/{id}/messages/stream", a.chatGate(a.diskGate(a.sendMessageStream)))
	// The user message queue (P27): the strip's data (the live queue in
	// FIFO order) + the row verbs (edit / hold / delete). Every send
	// enqueues first (the send handlers); these are the strip's
	// controls. The "queue" nudge moves the strip on every change.
	mux.HandleFunc("GET /api/conversations/{id}/queue", a.chatGate(a.listQueue))
	mux.HandleFunc("PATCH /api/conversations/{id}/queue/{qid}", a.chatGate(a.diskGate(a.editQueueRow)))
	mux.HandleFunc("POST /api/conversations/{id}/queue/{qid}/hold", a.chatGate(a.holdQueueRow))
	mux.HandleFunc("DELETE /api/conversations/{id}/queue/{qid}", a.chatGate(a.deleteQueueRow))
	mux.HandleFunc("DELETE /api/conversations/{id}/queue/token/{token}", a.chatGate(a.deleteQueueRowByToken))
	mux.HandleFunc("GET /api/email", a.requireAuth(a.emailAddress))
	mux.HandleFunc("PUT /api/email", a.requireAuth(a.setEmail))
	// The user's profile page: what bevin currently knows about them + their
	// user-level settings (the chat UI's user-name button lands here).
	mux.HandleFunc("GET /api/profile", a.requireAuth(a.userProfile))
	// Persona editor (Stage 2): create / edit a persona definition.
	// Edits affect only future conversations and jobs.
	mux.HandleFunc("POST /api/personas", a.requireAuth(a.createPersona))
	mux.HandleFunc("PUT /api/personas/{id}", a.requireAuth(a.updatePersona))
	// The approved facet vocabulary (P28, Section 8a): the persona
	// editor's combobox sees approved facets only.
	mux.HandleFunc("GET /api/facets", a.requireAuth(a.listFacets))
	// Curation proposals (Stage 3): the pending-approval batch is
	// listed by GET /api/profile; approving/rejecting a widening
	// proposal is the user's decision (narrowing ones auto-apply
	// at filing time and never appear here).
	mux.HandleFunc("POST /api/persona-proposals/{id}/approve", a.requireAuth(a.approveCurationProposal))
	mux.HandleFunc("POST /api/persona-proposals/{id}/reject", a.requireAuth(a.rejectCurationProposal))
	// The rail notification dot's count: how many pending (widening)
	// proposals await the user, without fetching the whole batch.
	mux.HandleFunc("GET /api/persona-proposals/count", a.requireAuth(a.countCurationProposals))

	// The BEVIN NODE device surface (the user's paired machines): the
	// pairing flow (pair-request under the session; pair is public — the
	// code is the credential), the device CRUD (the devices page), and
	// the node session upgrade (public — identity is proven in-band by
	// the Ed25519 handshake; see internal/nodes).
	mux.HandleFunc("POST /api/devices/pair-request", a.chatGate(a.devicePairRequest))
	mux.HandleFunc("POST /api/devices/pair", a.devicePair)
	mux.HandleFunc("GET /api/devices", a.chatGate(a.deviceList))
	mux.HandleFunc("PATCH /api/devices/{name}", a.chatGate(a.deviceUpdate))
	mux.HandleFunc("GET /api/devices/{name}/files", a.chatGate(a.deviceFiles))
	mux.HandleFunc("POST /api/devices/{name}/files", a.chatGate(a.deviceFiles))
	mux.HandleFunc("POST /api/devices/{name}/update", a.chatGate(a.deviceSelfUpdate))
	mux.HandleFunc("DELETE /api/devices/{name}", a.chatGate(a.deviceRemove))
	// The node's distribution channel (the server carries the node
	// binaries — the wizard's download + version compare; the
	// self-update manifest + download are node-key-authenticated, no
	// browser session).
	mux.HandleFunc("GET /api/node/info", a.chatGate(a.nodeInfo))
	mux.HandleFunc("GET /api/node/download", a.chatGate(a.nodeDownload))
	mux.HandleFunc("GET /api/node/version", a.nodeVersion)
	mux.HandleFunc("POST /api/node/nonce", a.nodeNonce)
	mux.HandleFunc("GET /api/node/update", a.nodeUpdateDownload)
	mux.HandleFunc("GET /api/node/ws", a.nodeWSHandler)

	// Per-user sandbox (environment) API: the user's OWN environment
	// (the admin may also use it — the only role that sees the runtime
	// detail, needed to diagnose a lost runtime). envGate: any
	// authenticated role (the handle comes from the session).
	mux.HandleFunc("GET /api/sandbox", a.envGate(a.sandboxStatus))
	mux.HandleFunc("POST /api/sandbox/ensure", a.envGate(a.sandboxEnsure))
	mux.HandleFunc("POST /api/sandbox/exec", a.envGate(a.sandboxExec))
	mux.HandleFunc("POST /api/sandbox/stop", a.envGate(a.sandboxStop))
	mux.HandleFunc("DELETE /api/sandbox", a.envGate(a.sandboxRemove))

	// Workspace management: the user's working folders (created under
	// their data dir, mapped into their environment). NO user-facing run
	// endpoint — the agent manages execution (see workspace.go).
	// chatGate: regular users only (same as everything above).
	mux.HandleFunc("GET /api/workspaces", a.chatGate(a.listWorkspaces))
	mux.HandleFunc("POST /api/workspaces", a.chatGate(a.diskGate(a.createWorkspace)))
	mux.HandleFunc("GET /api/skills", a.chatGate(a.listSkills))
	mux.HandleFunc("DELETE /api/skills", a.chatGate(a.deleteSkill))
	mux.HandleFunc("POST /api/skills/harness", a.chatGate(a.setHarnessSkillHidden))
	mux.HandleFunc("PATCH /api/workspaces/{id}", a.chatGate(a.patchWorkspace))
	mux.HandleFunc("DELETE /api/workspaces/{id}", a.chatGate(a.deleteWorkspace))
	mux.HandleFunc("GET /api/workspaces/{id}/files", a.chatGate(a.workspaceFiles))
	mux.HandleFunc("POST /api/workspaces/{id}/files", a.chatGate(a.diskGate(a.uploadWorkspaceFile)))
	mux.HandleFunc("POST /api/workspaces/{id}/files/upload", a.chatGate(a.diskGate(a.uploadInit)))
	mux.HandleFunc("POST /api/workspaces/{id}/files/upload/chunk", a.chatGate(a.diskGate(a.uploadPart)))
	mux.HandleFunc("POST /api/workspaces/{id}/files/upload/finalize", a.chatGate(a.diskGate(a.uploadFinalize)))
	mux.HandleFunc("DELETE /api/workspaces/{id}/files/upload", a.chatGate(a.uploadCancel))
	mux.HandleFunc("GET /api/workspaces/{id}/files/raw", a.chatGate(a.workspaceFileRaw))
	mux.HandleFunc("GET /api/workspaces/{id}/files/preview", a.chatGate(a.workspaceFilePreview))
	mux.HandleFunc("GET /api/workspaces/{id}/files/resolve", a.chatGate(a.workspaceFileResolve))
	mux.HandleFunc("POST /api/workspaces/{id}/files/by-name", a.chatGate(a.workspaceFilesByName))
	mux.HandleFunc("DELETE /api/workspaces/{id}/files", a.chatGate(a.deleteWorkspaceFile))
	mux.HandleFunc("POST /api/workspaces/{id}/folders", a.chatGate(a.newWorkspaceFolder))
	mux.HandleFunc("GET /api/workspaces/skills", a.chatGate(a.allWorkspaceSkills))
	mux.HandleFunc("DELETE /api/workspaces/{id}/skills", a.chatGate(a.deleteWorkspaceSkill))
	// Disk usage: the user's storage against their cap + the cleanup page.
	// NOT behind diskGate (a frozen user must reach the disk page + the
	// deletes to get back under the cap). chatGate: regular users only.
	mux.HandleFunc("GET /disk", a.diskPage)
	mux.HandleFunc("GET /api/disk", a.chatGate(a.diskStatus))
	mux.HandleFunc("POST /api/disk/done", a.chatGate(a.diskDone))
	// First-time onboarding (regular users only — the admin has no user UI).
	mux.HandleFunc("GET /api/onboarding", a.chatGate(a.onboardingStatus))
	mux.HandleFunc("POST /api/onboarding", a.chatGate(a.onboardingComplete))
	// External-IdP (OAuth) login: public routes (they run BEFORE a bevin
	// session exists) — the status probe for the login page + the
	// authorization-code flow (login redirect + provider callback).
	mux.HandleFunc("GET /api/oauth/status", a.apiOAuthStatus)
	mux.HandleFunc("GET /auth/oauth/login", a.oauthLogin)
	mux.HandleFunc("GET /auth/oauth/callback", a.oauthCallback)
	// Admin dashboard (admin role only): the page entry + the live-state APIs
	// it polls (slot pools + queue, sidecar health, email config + test send).
	mux.HandleFunc("GET /admin", a.adminPage)
	mux.HandleFunc("GET /admin/api/status", a.requireAdmin(a.adminStatus))
	mux.HandleFunc("GET /admin/api/sidecars", a.requireAdmin(a.adminSidecars))
	mux.HandleFunc("GET /admin/api/email", a.requireAdmin(a.adminEmail))
	mux.HandleFunc("POST /admin/api/email/test", a.requireAdmin(a.adminEmailTest))
	// Web-push VAPID key generation (the PWA stage 2): the server
	// generates the ES256 pair and stores it in [push]; the response
	// carries the public key only (the private key never leaves the
	// server — the masked-secret pattern).
	mux.HandleFunc("POST /admin/api/push/keys", a.requireAdmin(a.adminPushKeys))
	mux.HandleFunc("GET /admin/api/agent-mail", a.requireAdmin(a.adminAgentMailStatus))
	mux.HandleFunc("POST /admin/api/agent-mail/test", a.requireAdmin(a.adminAgentMailTest))
	mux.HandleFunc("POST /admin/api/agent-mail/reveal", a.requireAdmin(a.adminAgentMailReveal))
	// Admin config pages (the setup wizard is first-time only; in normal mode
	// the admin edits the live config in dedicated pages that reuse the
	// wizard's form components): the gated entry points + the config APIs
	// (read / save + the model Detect probe).
	mux.HandleFunc("GET /admin/models", a.adminModelsPage)
	mux.HandleFunc("GET /admin/email", a.adminEmailPage)
	mux.HandleFunc("GET /admin/users", a.adminUsersPage)
	mux.HandleFunc("GET /admin/api/config", a.requireAdmin(a.adminConfig))
	mux.HandleFunc("POST /admin/api/config", a.requireAdmin(a.adminConfigSave))
	mux.HandleFunc("GET /admin/api/profiles", a.requireAdmin(a.adminProfiles))
	mux.HandleFunc("POST /admin/api/probe-model", a.requireAdmin(a.adminProbeModel))
	// Users panel: the full registry (both IdPs) + admin user management
	// (add an internal account; enable/disable any account).
	mux.HandleFunc("GET /admin/api/users", a.requireAdmin(a.adminUsersList))
	mux.HandleFunc("POST /admin/api/users", a.requireAdmin(a.adminUsersAdd))
	mux.HandleFunc("POST /admin/api/users/status", a.requireAdmin(a.adminUsersStatus))
	// Containers page: the live per-environment health (state + CPU/RAM/disk
	// usage) + the restart-to-apply action. The per-container resource caps
	// live on this page and are saved via the shared config endpoint.
	mux.HandleFunc("GET /admin/api/containers", a.requireAdmin(a.adminContainers))
	mux.HandleFunc("POST /admin/api/containers/restart", a.requireAdmin(a.adminContainersRestart))
	// Server log viewer (admin role only): the retained startup log
	// files + categorized tail reads for the dashboard's Logs page.
	mux.HandleFunc("GET /admin/api/logs", a.requireAdmin(a.adminLogs))
	mux.HandleFunc("GET /admin/api/logs/{name}", a.requireAdmin(a.adminLogTail))
	// Overview timing card: phase aggregates over the current log
	// file's perf lines.
	mux.HandleFunc("GET /admin/api/timing", a.requireAdmin(a.adminTiming))
	if sub, err := fs.Sub(web.FS, "static"); err == nil {
		mux.Handle("GET /", a.rootHandler(sub))
	}
	// Digital Asset Links for the Bubblewrap-built TWA
	// (com.utopiafallen.bevin): proves the signing certificate owns this
	// domain so Chrome opens the app as a trusted full-screen TWA. The
	// file is embedded separately (web.WellKnownFS) because //go:embed
	// static skips dot-directories.
	// Serve the file by name, not via FileServerFS(sub): the sub-FS root
	// IS .well-known, so a FileServer would resolve the request path
	// /.well-known/assetlinks.json inside it (.well-known/.well-known/…)
	// and 404 — which left Chrome unverified and falling back to a
	// Custom Tab with the URL bar visible.
	if sub, err := fs.Sub(web.WellKnownFS, "static/.well-known"); err == nil {
		if assetlinks, err := fs.ReadFile(sub, "assetlinks.json"); err == nil {
			mux.HandleFunc("GET /.well-known/assetlinks.json", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(assetlinks)
			})
		}
	}
	a.mux = mux
}

// rootHandler serves the web root. The index document is the user chat UI —
// the admin is not a regular user (their entry is the dashboard), so an
// authenticated admin requesting the index is redirected to /admin. Asset
// requests pass through untouched (the dashboard pages load their shared
// assets under the same admin session).
func (a *App) rootHandler(sub fs.FS) http.Handler {
	fileServer := http.FileServerFS(sub)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			if u, ok := a.sessionUser(r); ok && u.Role == "admin" {
				http.Redirect(w, r, "/admin", http.StatusSeeOther)
				return
			}
		}
		fileServer.ServeHTTP(w, r)
	})
}

// liveCfg / liveMail read the app's live config + SMTP sender under the lock
// (a config save swaps them in via applyConfig).
func (a *App) liveCfg() *config.ServerConfig {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.cfg
}

func (a *App) liveMail() *email.Sender {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.mail
}

// applyConfig applies a freshly saved config without a restart: hot-reload the
// running agent (models, slot pools, provider endpoints) + swap the app's live
// config + SMTP sender. It reports whether the agent reload succeeded — when
// it fails the config is still saved on disk (the agent keeps the old one
// until the next restart).
func (a *App) applyConfig(cfg *config.ServerConfig) (reloaded bool) {
	var err error
	if a.ag != nil { // a bare test fixture has no agent — there is nothing to reload
		err = a.ag.Reload(cfg)
	}
	a.cfgMu.Lock()
	a.cfg = cfg
	a.mail = email.New(cfg.Email)
	a.cfgMu.Unlock()
	// Rebuild the sandbox backend with the new config (the sandbox is
	// always enabled — its values, if changed, apply here).
	a.buildSandbox(cfg)
	if err != nil {
		log.Printf("bevin: agent reload after config save: %v", err)
		return false
	}
	return true
}

// sessionUser resolves the request's session to the user's account row
// (empty on failure).
func (a *App) sessionUser(r *http.Request) (*store.User, bool) {
	tok, err := auth.SessionToken(r)
	if err != nil {
		return nil, false
	}
	u, err := a.prov.UserFromToken(r.Context(), tok)
	if err != nil {
		return nil, false
	}
	return u, true
}

// adminGate authenticates the request and returns the user's role (empty on
// failure).
func (a *App) adminGate(r *http.Request) (string, bool) {
	u, ok := a.sessionUser(r)
	if !ok {
		return "", false
	}
	return u.Role, true
}

func (a *App) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "time": time.Now().UTC().Format(time.RFC3339)})
}

// loginLimiterFor lazily builds the app's login rate limiter (defaults) so
// apps built by hand (tests) are throttled too.
func (a *App) loginLimiterFor() *loginLimiter {
	a.loginLimitOnce.Do(func() {
		a.loginLimiter = newLoginLimiter(defaultLoginLimit, defaultLoginWindow)
	})
	return a.loginLimiter
}

func (a *App) login(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Handle   string `json:"handle"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Rate limit BEFORE the credential check: the caps bound both an
	// attacker (per IP) and a target account (per handle).
	limit := a.loginLimiterFor()
	if ok, retry := limit.attempt(clientIP(r), req.Handle); !ok {
		log.Printf("login: throttled handle %s from %s", req.Handle, clientIP(r))
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many login attempts — try again later"})
		return
	}
	u, token, err := a.prov.Authenticate(r.Context(), req.Handle, req.Password)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
		return
	}
	// A success clears the handle's failure counter (legitimate typos must
	// not accumulate into a lockout).
	limit.reset(req.Handle)
	log.Printf("login: %s (%s)", u.Handle, clientIP(r))
	auth.SetSessionCookie(w, token, a.ttl)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "handle": u.Handle, "role": u.Role})
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	if tok, err := auth.SessionToken(r); err == nil {
		_ = a.prov.Logout(r.Context(), tok)
	}
	auth.ClearSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *App) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, err := auth.SessionToken(r)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
			return
		}
		u, err := a.prov.UserFromToken(r.Context(), tok)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
			return
		}
		next(w, r.WithContext(auth.ContextWithUser(r.Context(), u)))
	}
}

// chatGate is requireAuth + a non-admin check: the chat endpoints are the
// user interaction surface and the admin does not participate as a regular
// user (GET / redirects them to the dashboard).
func (a *App) chatGate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, err := auth.SessionToken(r)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
			return
		}
		u, err := a.prov.UserFromToken(r.Context(), tok)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
			return
		}
		if u.Role == "admin" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin does not participate as a regular user — use the dashboard"})
			return
		}
		next(w, r.WithContext(auth.ContextWithUser(r.Context(), u)))
	}
}

// me is the client's boot identity check: is this session valid, and who is
// it. The client renders the app from this (handle, display name, role —
// the role gates the admin rail item) and drops to the login card on 401.
// default_model_id is the user's per-user default (agent.toml, set in
// onboarding): the chat's new-conversation preview preselects it exactly the
// way the create endpoint resolves it ("" = none set — the preview falls
// back to the /api/models "default" field).
func (a *App) me(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	defaultModel := ""
	if ac, err := config.LoadAgent(filepath.Join(a.dataDir, "users", u.Handle)); err == nil {
		defaultModel = ac.DefaultModelID
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"handle":           u.Handle,
		"display_name":     u.DisplayName,
		"role":             u.Role,
		"default_model_id": defaultModel,
	})
}

// models is the user's model picker data: one row per DISPLAY NAME
// (deduped — a display name maps one-to-many to model providers, and the
// picker surfaces each display name once, with the POOLED slot count: the
// sum of the slots of every available provider serving it). The "default"
// field is the server default's display name — the client's new-conversation
// preview matches it (and the per-user default) against the rows' ids.
func (a *App) models(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"models":  a.ag.DisplayModels(),
		"default": a.ag.DefaultModelDisplayName(),
		// vision: the live config has a vision-capable aux model (the chat
		// UI's image-attachment controls render from it — attachments are
		// only useful while image_analyze is on the wire).
		"vision": a.ag.HasVisionAux(),
	})
}

// setDefaultModel sets the current user's per-user default model
// (agent.toml's default_model_id — the same setting onboarding writes, so a
// change here takes effect for new conversations exactly as the onboarding
// choice did). Blank clears it back to the server default; otherwise the id
// must be a configured + enabled model (ModelAvailable — the onboarding
// check). Only DefaultModelID is touched: the onboarding flags in the same
// file are preserved.
func (a *App) setDefaultModel(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	var req struct {
		ModelID string `json:"model_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req.ModelID = strings.TrimSpace(req.ModelID)
	if req.ModelID != "" && !a.ag.ModelAvailable(req.ModelID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown or unavailable model"})
		return
	}
	userDir := filepath.Join(a.dataDir, "users", u.Handle)
	ac, err := config.LoadAgent(userDir)
	if err != nil {
		ac = config.DefaultAgent()
	}
	ac.DefaultModelID = req.ModelID
	if err := config.SaveAgent(userDir, ac); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "default_model_id": req.ModelID})
}

// chatImage is one image attachment in a chat message body. The PATH form
// is the current client contract (the image-path standard): the explicit
// upload already landed the file in the workspace's attachments/ dir, and
// path carries that file's user-environment address (the upload
// response's user_path — the name authority). The BASE64 form (data) is
// the unadvertised fallback for older clients: the bytes land through the
// same workspace path at build time.
type chatImage struct {
	Name     string `json:"name"`
	MimeType string `json:"mime_type"`
	Data     string `json:"data"` // base64 (fallback form; the client strips any data: prefix)
	Path     string `json:"path"` // user-environment spelling (current form)
}

// The chat message body's attachment limits: up to maxImagesPerMsg images
// per message. The body cap serves the BASE64 fallback form (4 × 64 MiB
// ≈ 341 MiB of base64 + JSON, so the cap sits a little above that); the
// path form is text-only and rides far under it. The per-image cap is one
// number for the whole image path (the upload endpoint, the fallback) —
// the stored bytes ride the disk in the workspace, so the cap is a
// storage decision, not an inline-body concern.
const (
	maxChatBodyBytes = 360 << 20
	maxImagesPerMsg  = 4
	maxImageBytes    = 64 << 20
)

// errImageTooLarge marks an over-limit attachment (a 413 — payload too
// large — rather than a 400 malformed).
var errImageTooLarge = errors.New("image over the size limit")

// resolveChatImages validates + normalizes the request's image
// attachments to the turn's form: BOTH wire shapes come out as POINTERS
// (Path set, Data empty — the bytes are read on demand at perception),
// so the agent and the marker composition see one shape. The PATH form
// is checked, not trusted: an image extension, a file under one of the
// user's workspaces (the chat contract — a chat image is the explicit
// upload, and the upload response is the name authority), and an image by
// its content. The BASE64 form lands through saveChatImage — the same
// workspace landing + validation as the upload endpoint — and comes out
// the same pointer. The error is a 413 (errImageTooLarge) when a fallback
// attachment is over the per-image size, a 400 otherwise.
func (a *App) resolveChatImages(u *store.User, us *store.UserStore, convID string, raw []chatImage) ([]agent.TurnImage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxImagesPerMsg {
		return nil, fmt.Errorf("at most %d images per message (got %d)", maxImagesPerMsg, len(raw))
	}
	out := make([]agent.TurnImage, 0, len(raw))
	for i, im := range raw {
		t, err := a.resolveOneChatImage(u, us, convID, i+1, im)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// resolveOneChatImage is one attachment's half of resolveChatImages (the
// ordinal numbers the error lines 1..N, request order).
func (a *App) resolveOneChatImage(u *store.User, us *store.UserStore, convID string, ord int, im chatImage) (agent.TurnImage, error) {
	if im.Path != "" {
		base := path.Base(filepath.ToSlash(im.Path))
		if base == "" || base == "." || base == ".." {
			return agent.TurnImage{}, fmt.Errorf("attachment %d has no file name", ord)
		}
		if !agent.IsChatImageExt(base) {
			return agent.TurnImage{}, fmt.Errorf("attachment %d is not an image file (only png jpg jpeg gif webp avif bmp svg ico)", ord)
		}
		wsID, _ := a.ag.ChatImageWorkspacePath(u.Handle, im.Path)
		if wsID == "" {
			return agent.TurnImage{}, fmt.Errorf("attachment %d must be a file in one of your workspaces — chat images are uploaded first", ord)
		}
		if _, err := us.GetWorkspace(wsID); err != nil {
			return agent.TurnImage{}, fmt.Errorf("attachment %d's workspace is not available", ord)
		}
		data, mime, reason := a.ag.ReadImageFile(u.Handle, im.Path)
		if reason != "" {
			return agent.TurnImage{}, fmt.Errorf("attachment %d: %s", ord, reason)
		}
		// The size cap guards the perception read, not the send (the file
		// is already on disk) — but a multi-hundred-MB "image" would
		// OOM the turn, so it still refuses.
		if len(data) > maxImageBytes {
			return agent.TurnImage{}, fmt.Errorf("%w: attachment %d is %d bytes, the limit is %d MiB", errImageTooLarge, ord, len(data), maxImageBytes>>20)
		}
		return agent.TurnImage{Name: base, MimeType: mime, Path: im.Path}, nil
	}
	// The unadvertised BASE64 fallback: the bytes land through
	// saveChatImage — the same workspace landing + validation as the
	// upload endpoint — and come out its pointer form.
	if im.Data == "" {
		return agent.TurnImage{}, fmt.Errorf("attachment %d is empty", ord)
	}
	data, err := base64.StdEncoding.DecodeString(im.Data)
	if err != nil {
		return agent.TurnImage{}, fmt.Errorf("attachment %d is not valid base64: %v", ord, err)
	}
	if len(data) == 0 {
		return agent.TurnImage{}, fmt.Errorf("attachment %d is empty", ord)
	}
	if len(data) > maxImageBytes {
		return agent.TurnImage{}, fmt.Errorf("%w: attachment %d is %d bytes, the limit is %d MiB", errImageTooLarge, ord, len(data), maxImageBytes>>20)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		return agent.TurnImage{}, err
	}
	wsID := agent.ActiveWorkspaceID(us, conv.WorkspaceID)
	if wsID == "" {
		return agent.TurnImage{}, fmt.Errorf("no active workspace for this conversation")
	}
	att, err := a.saveChatImage(u, us, wsID, im.Name, data)
	if err != nil {
		return agent.TurnImage{}, err
	}
	return agent.TurnImage{Name: att.Name, MimeType: att.Mime, Path: att.UserPath}, nil
}

// chatLocation is the user's shared precise location in a chat message body
// (the browser's Geolocation reading — the CHAT LOCATION SHARING section):
// coordinates + the reported accuracy. It is TEXT, not bytes: the server
// validates it and the agent bakes it into the persisted user message as a
// marker line, so it reaches the model's wire + the geo tools exactly as
// stored (the transcript carries the coordinates).
type chatLocation struct {
	Lat       float64 `json:"lat"`
	Lon       float64 `json:"lon"`
	AccuracyM float64 `json:"accuracy_m"` // 0 = the device reported none
}

// decodeChatLocation validates a shared location (nil stays nil — most
// messages have none). Out-of-range coordinates or an implausible accuracy
// are a 400: a shared location is exact data the geo tools build on, so a
// malformed one is rejected loudly rather than persisted into the
// transcript.
func decodeChatLocation(raw *chatLocation) (*agent.TurnLocation, error) {
	if raw == nil {
		return nil, nil
	}
	if raw.Lat < -90 || raw.Lat > 90 || raw.Lon < -180 || raw.Lon > 180 {
		return nil, fmt.Errorf("location is out of range (lat -90..90, lon -180..180)")
	}
	if raw.AccuracyM < 0 || raw.AccuracyM > 1e5 {
		return nil, fmt.Errorf("location accuracy is implausible (0..100000 m)")
	}
	return &agent.TurnLocation{Lat: raw.Lat, Lon: raw.Lon, AccuracyM: raw.AccuracyM}, nil
}

// createConversation is the chat's "new conversation" + first message: the
// conversation row is created HERE (title = the first message's opening
// words — the user has not seen a conversation before this moment), and the
// send streams into it. The optional model_id + reasoning_effort pin the
// choice the UI's new-conversation preview showed before the first send:
// model_id "" = the user's preferred / server default; reasoning_effort ""
// = the model's profile default. A pinned model must be available; a pinned
// effort must be one of the (possibly resolved) model's profile levels —
// both are validated BEFORE anything is written, so a rejection creates
// nothing.
func (a *App) createConversation(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	var req struct {
		Title           string `json:"title"`
		ModelID         string `json:"model_id"`
		ReasoningEffort string `json:"reasoning_effort"`
		WorkspaceID     string `json:"workspace_id"`
		// PersonaID (Stage 2): the creation-time persona (id or
		// name; "" = the 1:1 core default). Frozen at creation.
		PersonaID string `json:"persona_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.ModelID != "" && !a.ag.ModelAvailable(req.ModelID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model not available"})
		return
	}
	// The workspace pointer (the chat's pre-create pick — a brand-new
	// chat has no conversation to PATCH, so the pick rides on the create):
	// an explicit pick is validated the same way as the PATCH (a
	// dangling pointer would 404 the .SKILLS read); with no pick the
	// pointer defaults to the harness workspace (the stored pointer
	// is never "" — ActiveWorkspaceID resolves the default, and the
	// agent's creation path attaches it too). Applied as soon as the
	// row exists.
	wsStore, err := a.ag.UserStoreFor(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not open the user's store"})
		return
	}
	targetWS := req.WorkspaceID
	if targetWS == "" {
		targetWS = agent.ActiveWorkspaceID(wsStore, "")
	} else if _, err := wsStore.GetWorkspace(targetWS); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("workspace %s does not exist", targetWS)})
		return
	}
	if req.ReasoningEffort != "" {
		// The effort is validated against the model the conversation will
		// actually take: the pinned one, else the same resolution
		// newUserConversation applies (user's preferred, then server
		// default).
		target := req.ModelID
		if target == "" {
			target = a.ag.NewConversationModel(u.Handle)
		}
		efforts := a.ag.ReasoningEffortsFor(target)
		if len(efforts) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "this model takes no reasoning effort"})
			return
		}
		supported := false
		for _, e := range efforts {
			if e == req.ReasoningEffort {
				supported = true
				break
			}
		}
		if !supported {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("unsupported reasoning effort %q (supported: %s)", req.ReasoningEffort, strings.Join(efforts, ", "))})
			return
		}
	}
	var id string
	if req.PersonaID != "" {
		var perr error
		id, perr = a.ag.CreateConversationWithPersona(r.Context(), u.Handle, req.Title, req.ModelID, req.ReasoningEffort, req.PersonaID)
		if perr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": perr.Error()})
			return
		}
	} else if id, err = a.ag.CreateConversation(r.Context(), u.Handle, req.Title, req.ModelID, req.ReasoningEffort); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if targetWS != "" {
		// The pre-create pick (or the harness default) applied now —
		// the conversation is born loaded into the workspace (no PATCH
		// round trip). An unresolvable default (seed not yet run)
		// leaves the agent's attach/backfill to settle the row.
		if err := wsStore.SetConversationWorkspace(id, targetWS); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	// Nudge the user's other open tabs: the conversation list changed.
	a.events.broadcast(u.Handle, event{Type: "conversation", ConversationID: id, Action: "created"})
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

// listConversations returns the user's conversations, most recently active
// first (the slim list form — the UI's history panel).
func (a *App) listConversations(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	convos, err := a.ag.Conversations(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"conversations": convos})
}

// getConversation returns one conversation's slim row + its context-window
// usage (the UI reads it to show the conversation's active model + switch
// it, and to seed the context usage visualization above the input).
func (a *App) getConversation(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	summary, err := a.ag.Conversation(u.Handle, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	ctxUsage, ctxErr := a.ag.ContextUsage(u.Handle, r.PathValue("id"))
	if ctxErr != nil {
		ctxUsage = map[string]any{"tokens": 0, "max_tokens": 0}
	}
	// The AGENTS.md staleness hint: "none" | "ok" | "stale" — the UI shows a hint only for
	// "stale" (the workspace file changed outside the agent since the
	// last render; a compaction refreshes the loaded copy).
	ctxUsage["agents_md"] = a.ag.AgentsMDStatus(u.Handle, r.PathValue("id"))
	// The loaded-skills list (the context bar's info popover): the
	// conversation's active skill set resolved against the live sources
	// (stale keys pruned) — name, one-line description, tier.
	ctxUsage["skills"] = a.ag.LoadedSkills(u.Handle, r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]any{"conversation": summary, "context": ctxUsage})
}

// updateConversation changes a conversation's model, title, reasoning-
// effort choice, workspace pointer, and/or archive state (at least one
// required). The model must be available right now; the effort must be
// one of the (possibly new) model's profile levels. Both take effect on
// the next turn (an in-flight turn keeps its model + effort). archived
// (the CHAT ARCHIVE section) closes the conversation into the list's
// archived section (true) or restores it (false).
func (a *App) updateConversation(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	var req struct {
		ModelID         *string `json:"model_id"`
		Title           *string `json:"title"`
		ReasoningEffort *string `json:"reasoning_effort"`
		WorkspaceID     *string `json:"workspace_id"`
		Archived        *bool   `json:"archived"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || (req.ModelID == nil && req.Title == nil && req.ReasoningEffort == nil && req.WorkspaceID == nil && req.Archived == nil) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provide model_id and/or title and/or reasoning_effort and/or workspace_id and/or archived"})
		return
	}
	if req.WorkspaceID != nil && *req.WorkspaceID == "" {
		// The stored pointer is never "": returning to the default
		// means pointing at the harness workspace's id, not clearing.
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "workspace_id must not be empty"})
		return
	}
	if req.WorkspaceID != nil {
		// The pointer names a real workspace — a dangling pointer
		// would 404 the .SKILLS read (WORKSPACE LOADING section).
		if us, err := a.ag.UserStoreFor(u.Handle); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not open the user's store"})
			return
		} else if _, err := us.GetWorkspace(*req.WorkspaceID); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("workspace %s does not exist", *req.WorkspaceID)})
			return
		}
	}
	if req.ModelID != nil && !a.ag.ModelAvailable(*req.ModelID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model not available"})
		return
	}
	if req.Title != nil && strings.TrimSpace(*req.Title) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "title must not be blank"})
		return
	}
	// The effort is validated against the model it will run under: the NEW
	// model when this call also switches models, else the conversation's
	// current one. A non-empty effort the model's profile doesn't support is
	// rejected (the request builder would drop it anyway — failing here
	// names the valid levels instead of silently ignoring the user's choice).
	if req.ReasoningEffort != nil && *req.ReasoningEffort != "" {
		target := ""
		if req.ModelID != nil && *req.ModelID != "" {
			target = *req.ModelID
		} else {
			if cur, err := a.ag.Conversation(u.Handle, r.PathValue("id")); err == nil {
				target = cur.ActiveModelID
			}
		}
		if target == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no model to validate the reasoning effort against"})
			return
		}
		efforts := a.ag.ReasoningEffortsFor(target)
		ok := false
		for _, e := range efforts {
			if e == *req.ReasoningEffort {
				ok = true
				break
			}
		}
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("unsupported reasoning effort %q for this model (supported: %s)", *req.ReasoningEffort, strings.Join(efforts, ", "))})
			return
		}
	}
	summary, err := a.ag.UpdateConversation(r.Context(), u.Handle, r.PathValue("id"), req.ModelID, req.Title, req.ReasoningEffort, req.WorkspaceID, req.Archived)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Nudge the user's other open tabs: the conversation list changed.
	a.events.broadcast(u.Handle, event{Type: "conversation", ConversationID: r.PathValue("id"), Action: "updated"})
	writeJSON(w, http.StatusOK, map[string]any{"conversation": summary})
}

// deleteConversation removes the user's conversation (its message rows, the
// FTS index via triggers, its attachment files — the disk half of P20 — and
// its indexed vectors, best-effort).
func (a *App) deleteConversation(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	err := a.ag.DeleteConversation(r.Context(), u.Handle, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// Nudge the user's other open tabs: the conversation list changed.
	a.events.broadcast(u.Handle, event{Type: "conversation", ConversationID: r.PathValue("id"), Action: "deleted"})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// getMessages returns the conversation's displayable history (user +
// assistant messages, oldest first) so a reloaded page can restore it. It
// supports lazy loading: ?limit=N returns the most recent N messages (the
// chat log's initial page), and ?before=SEQ narrows to the messages OLDER
// than that seq (the scroll-up cursor — the client prepends each page and
// scrolls up to load the rest). Omitting limit returns the full history
// (backward compatible); has_more reports whether older pages exist.
func (a *App) getMessages(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	limit := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	before := 0
	if v := r.URL.Query().Get("before"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			before = n
		}
	}
	var (
		msgs    []agent.ConversationMessage
		hasMore bool
		err     error
	)
	if limit > 0 {
		msgs, hasMore, err = a.ag.ConversationMessagesPaged(u.Handle, id, limit, before)
	} else {
		msgs, err = a.ag.ConversationMessages(u.Handle, id)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// The P20 attachments the display rows carry ride their SERVED preview
	// URL (the web UI renders the restored image grid from it — the URL
	// shape is the API layer's, so the agent/store stay URL-free). Two
	// shapes: the COPIED row serves through the conversation's attachment
	// endpoint (the bytes are in the conversation's attachments dir); the
	// POINTER row (workspace_id set — a chat upload under the image-path
	// standard) serves through the workspace's raw file endpoint (the
	// file is the workspace's, addressed by its workspace-relative path).
	for i := range msgs {
		for j := range msgs[i].Attachments {
			att := &msgs[i].Attachments[j]
			if att.WorkspaceID != "" {
				att.URL = "/api/workspaces/" + att.WorkspaceID + "/files/raw?path=" + url.QueryEscape(att.RelPath)
			} else {
				att.URL = fmt.Sprintf("/api/conversations/%s/attachments/%d", id, att.ID)
			}
		}
	}
	// The browser-flow cards (role browser_flow) carry a small JSON payload
	// in their content (text only — the relay invariant: what the user
	// types never reaches the agent). The preview's SERVED URL is injected
	// here, the same API-layer rule as the attachments: the card row
	// stores the snapshot's flow id, never the URL.
	for i := range msgs {
		if msgs[i].Role != "browser_flow" {
			continue
		}
		var card map[string]any
		if err := json.Unmarshal([]byte(msgs[i].Content), &card); err != nil {
			continue
		}
		if fid, ok := card["snapshot"].(string); ok && fid != "" {
			card["snapshot_url"] = fmt.Sprintf("/api/conversations/%s/browser-flows/%s/snapshot", id, fid)
			if b, err := json.Marshal(card); err == nil {
				msgs[i].Content = string(b)
			}
		}
	}
	// The agent-messaging pending queue (spec §10): the undelivered
	// inbound messages ride the DETAIL payload — the UI renders them as
	// faded bubbles (a pure UI read of the queue; the solid bubble
	// appears with the delivery row). Always present (null when empty —
	// the client guards) so the open-conversation render has one
	// round-trip.
	pending, perr := a.ag.PendingAgentMessagesFor(u.Handle, id)
	if perr != nil {
		pending = nil
	}
	version, verr := a.ag.ConversationStateVersion(u.Handle, id)
	if verr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": verr.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs, "has_more": hasMore, "pending_agent_messages": pending, "state_version": version})
}

// getRawMessages is the audit forensics view's data source: every row of the conversation in seq order, the
// display filter bypassed — the checkin/system/tool rows included (the
// "what the model was actually told" gap, closed by display: the rows
// already persist, this only shows them). Read-only by contract: nothing
// here mutates, and the forensics view itself has no write path.
func (a *App) getRawMessages(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	msgs, err := a.ag.RawConversationMessages(u.Handle, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// The tool calls (EVERY call + its result): a separate table from the
	// message rows — the payload carries them so the inspect view shows
	// the full record (a call is not a row; its carrier's seq is the join).
	calls, err := a.ag.ConversationToolCalls(u.Handle, r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"conversation_id": r.PathValue("id"), "messages": msgs, "tool_calls": calls})
}

// getAttachment serves one stored attachment's bytes (the disk half of P20 —
// IMAGE PERSISTENCE): the web UI
// renders the restored image grid on history reload from it. Auth + scoping
// are the messages route's (chatGate: the owner's own conversations only) —
// the attachment must exist, its message must belong to the named
// conversation, and only image rows have a file (a location row's record is
// the P20 payload, which the history endpoint already returns). The rel
// path comes from OUR OWN row (not the client), and the join is re-checked
// against the attachments root (joinSafe + resolveInside — defense in
// depth: a corrupted row must not escape the user's data dir).
func (a *App) getAttachment(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	convID := r.PathValue("id")
	attID, err := strconv.ParseInt(r.PathValue("att"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid attachment id"})
		return
	}
	us, err := a.ag.UserStoreFor(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not open the user's store"})
		return
	}
	if _, err := us.GetConversation(convID); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found"})
		return
	}
	att, err := us.GetAttachment(attID)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "attachment not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// The attachment's message must be IN this conversation (a row from
	// another conversation — or a deleted one — is not reachable).
	msg, err := us.GetMessage(att.MessageID)
	if err != nil || msg.ConversationID != convID {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "attachment not found"})
		return
	}
	if att.Kind != "image" || att.RelPath == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "this attachment has no stored file"})
		return
	}
	// The COPIED row is user-dir-relative under the conversation's
	// attachments root; a SCRATCH capture row (the .device-shots pointer
	// — dot-prefixed; a conversation id can never be one) is
	// user-dir-relative under the user dir itself.
	root := filepath.Join(a.dataDir, "users", u.Handle, "attachments")
	if strings.HasPrefix(att.RelPath, ".") {
		root = filepath.Join(a.dataDir, "users", u.Handle)
	}
	target, err := joinSafe(root, att.RelPath)
	if err != nil || resolveInside(root, target) != nil {
		log.Printf("attachment %d: stored path escapes the attachments root (%s)", att.ID, att.RelPath)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid attachment path"})
		return
	}
	f, err := os.Open(target)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "attachment file not found"})
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "attachment file not found"})
		return
	}
	w.Header().Set("Content-Type", att.Mime)
	w.Header().Set("Content-Disposition", `inline; filename="`+strconv.Quote(strings.TrimSuffix(filepath.Base(target), filepath.Ext(filepath.Base(target))))+`"`)
	http.ServeContent(w, r, filepath.Base(target), st.ModTime(), f)
}

// searchConversations semantically searches the user's conversation history
// (their per-user Qdrant collection — the message texts are embedded at
// append time; see agent.vectorIndex). q is required; limit defaults to 10
// (max 25). Results are the matched messages (not whole conversations),
// newest-scored; the UI jumps to the hit's conversation.
func (a *App) searchConversations(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "q is required"})
		return
	}
	limit := 10
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 25 {
		limit = 25
	}
	hits, _, err := a.ag.SearchConversations(r.Context(), u.Handle, q, limit)
	if err != nil {
		log.Printf("conversation search: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": hits})
}

// searchAll backs the dedicated search page: it searches the user's data
// across every source (conversations semantically + memories + profile
// lexically) in one query. scope is the workspace id to limit file hits to
// ("" = the default: all of the user's data). q is required; limit defaults
// to 10 (max 100) and caps every leg the caller does not name.
//
// Each leg the page paginates may carry its OWN top-N — the conversations,
// memories, profile, and files params (the workspace-file leg; "files"
// because "workspace" is already the scope param). The page's per-category
// pagers raise one leg at a time (a top-N is a superset of a top-N', so a
// refetch needs no offsets). Each leg is fetched at exactly its N and
// wrapped for the page as {has_more, total, items}: total is the leg's
// ranked universe (from SearchAll's "totals" map) — the pager's "of X" —
// and has_more = total > n, so the page drives its pagers from the flag,
// never from row counts.
func (a *App) searchAll(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "q is required"})
		return
	}
	const maxLimit = 100
	limit := 10
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	legs := map[string]int{
		"conversations": limit,
		"memories":      limit,
		"profile":       limit,
		"files":         limit,
	}
	for name := range legs {
		if v := r.URL.Query().Get(name); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				if n > maxLimit {
					n = maxLimit
				}
				legs[name] = n
			}
		}
	}
	fetchLimit := limit
	for _, n := range legs {
		if n > fetchLimit {
			fetchLimit = n
		}
	}
	out, err := a.ag.SearchAll(r.Context(), u.Handle, q, r.URL.Query().Get("conversation"), r.URL.Query().Get("workspace"), fetchLimit)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation or workspace not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	totals, _ := out["totals"].(map[string]int)
	delete(out, "totals")
	legEnvelope(out, totals, "conversations", legs["conversations"])
	legEnvelope(out, totals, "memories", legs["memories"])
	legEnvelope(out, totals, "profile", legs["profile"])
	legEnvelope(out, totals, "workspace", legs["files"])
	writeJSON(w, http.StatusOK, out)
}

// legEnvelope wraps a SearchAll leg for the page: {has_more, total, items}.
// items is the top-N prefix; total is the leg's ranked universe (the pager's
// "of X"); has_more = total > n — a page past the last window would be
// empty, so the pager knows the end without a probe fetch.
func legEnvelope(out map[string]any, totals map[string]int, key string, n int) {
	s, _ := out[key].([]any)
	if len(s) > n {
		s = s[:n]
	}
	if s == nil {
		s = []any{}
	}
	total := totals[key]
	if total < len(s) {
		total = len(s) // the count lagged — never show a total under the rows on hand
	}
	out[key] = map[string]any{"has_more": total > n, "total": total, "items": s}
}

// ── Jobs (the board) ─────────────────────────────
//
// The user-facing surface of the scheduled-work system. The board is a
// monitor and kill switch: these endpoints cover exactly the board's
// buttons (pause / resume / stop-run / delete) — nothing more. There
// is no creation or edit endpoint: creation and edits go through the
// agent's cron tools (the user says what they want in chat), which
// keeps the symmetry rule (the UI never exposes something the agent
// can't).

func (a *App) listJobs(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	views, err := a.ag.JobViews(r.Context(), u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": views})
}

func (a *App) getJob(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	view, runs, err := a.ag.JobDetail(r.Context(), u.Handle, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": view, "runs": runs})
}

func (a *App) pauseJob(w http.ResponseWriter, r *http.Request) {
	a.jobVerb(w, r, a.ag.PauseJob, nil)
}

func (a *App) resumeJob(w http.ResponseWriter, r *http.Request) {
	a.jobVerb(w, r, a.ag.ResumeJob, nil)
}

func (a *App) stopJobRun(w http.ResponseWriter, r *http.Request) {
	a.jobVerb(w, r, nil, a.ag.StopJobRun)
}

func (a *App) deleteJob(w http.ResponseWriter, r *http.Request) {
	a.jobVerb(w, r, a.ag.DeleteJob, nil)
}

// jobVerb is the shared body of the four kill-switch endpoints (one
// verb, the job id in the path). A NOT FOUND is a real 404; anything
// else that comes back as an error is state news ("no run in flight")
// — 409, so the board's error box stays honest without the user's
// browser getting a server fault. Exactly one of the two op kinds is
// given: the plain ones (pause/resume/delete) return no report;
// stop-run's does (the stopped task's id).
func (a *App) jobVerb(w http.ResponseWriter, r *http.Request,
	plain func(context.Context, string, string) error,
	reported func(context.Context, string, string) (string, error)) {
	u := auth.UserFromContext(r.Context())
	// The verbs talk to a LIVE substrate run: detach from the request
	// context exactly like the turn paths do (a client that walks away
	// must not cancel the stop).
	ctx := context.WithoutCancel(r.Context())
	id := r.PathValue("id")
	var report string
	var err error
	if reported != nil {
		report, err = reported(ctx, u.Handle, id)
	} else {
		err = plain(ctx, u.Handle, id)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
			return
		}
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if report != "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "report": report})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *App) sendMessage(w http.ResponseWriter, r *http.Request) {
	reqStart := time.Now()
	u := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	var req struct {
		Message  string        `json:"message"`
		Images   []chatImage   `json:"images"`   // image attachments (vision aux only)
		Location *chatLocation `json:"location"` // the user's shared precise location
		// ClientToken: the client's name for the row it renders
		// optimistically (the ROW-IDENTITY contract — the send's
		// optimistic row, born with the same token as data-pid). The
		// "user" event echoes it so the client binds by key, not by
		// DOM position. Absent on old clients.
		ClientToken string `json:"client_token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxChatBodyBytes)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.Message == "" && len(req.Images) == 0 && req.Location == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a message, an image attachment, or a location is required"})
		return
	}
	us, err := a.ag.UserStoreFor(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not open the user's store"})
		return
	}
	images, err := a.resolveChatImages(u, us, id, req.Images)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errImageTooLarge) {
			code = http.StatusRequestEntityTooLarge
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	loc, err := decodeChatLocation(req.Location)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// ENQUEUE FIRST (the user message queue, P27): the row is the
	// turn's input (the turn reads the queue's head at its start — an
	// edit or delete that lands while the turn waits for its slot
	// wins), and the queue state is the busy reply.
	enqueueStart := time.Now()
	qrow, err := a.enqueueChatMessage(u.Handle, id, req.Message, images, loc, req.ClientToken)
	enqueueDur := time.Since(enqueueStart)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// Busy: a turn of this conversation is pending (queued for a
	// model slot) or running — the message waits in the queue (its
	// delivery is the running turn's boundary or the pending turn's
	// start). No hanging call: the queue state is the whole reply
	// (the client renders the chip; the "queue" nudge moves it).
	if a.ag.TurnPending(u.Handle, id) {
		serverlog.Perf("http.chat", "handle", u.Handle, "conv", id, "stream", false, "enqueue_ms", enqueueDur.Milliseconds(), "total_ms", time.Since(reqStart).Milliseconds(), "status", "queued")
		version, verr := a.ag.ConversationStateVersion(u.Handle, id)
		if verr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": verr.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"queued": qrow.ID, "queue": a.turnQueueRows(u.Handle, id), "state_version": version})
		return
	}
	// The turn runs on a context DETACHED from the request, exactly like
	// the streaming path: a caller that walks away (or a client that
	// drops) must not cancel in-flight work — it completes and is
	// persisted regardless. ("Conversations run detached" is uniform
	// across both chat paths; this one simply owes no push — its caller
	// holds the reply synchronously.)
	turnCtx := context.WithoutCancel(r.Context())
	convID, reply, err := a.ag.Turn(turnCtx, u.Handle, id, req.Message, images, loc, qrow.ID)
	if err != nil {
		if agent.IsQueuedCanceled(err) {
			// The row left the queue (a delete from any client) while the
			// turn waited for its slot — the turn carried no message; the
			// queue state is the whole reply (the chips reconcile).
			serverlog.Perf("http.chat", "handle", u.Handle, "conv", id, "stream", false, "enqueue_ms", enqueueDur.Milliseconds(), "total_ms", time.Since(reqStart).Milliseconds(), "status", "queued_canceled")
			writeJSON(w, http.StatusOK, map[string]any{"queued_canceled": true, "queue": a.turnQueueRows(u.Handle, id)})
			return
		}
		serverlog.Perf("http.chat", "handle", u.Handle, "conv", id, "stream", false, "enqueue_ms", enqueueDur.Milliseconds(), "total_ms", time.Since(reqStart).Milliseconds(), "status", "error", "err", err.Error())
		log.Printf("turn: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	serverlog.Perf("http.chat", "handle", u.Handle, "conv", id, "stream", false, "enqueue_ms", enqueueDur.Milliseconds(), "total_ms", time.Since(reqStart).Milliseconds(), "reply_chars", len(reply), "status", "ok")
	a.threadParentNudge(u.Handle, convID)
	writeJSON(w, http.StatusOK, map[string]any{"conversation_id": convID, "reply": reply})
}

// streamKeepalive is the chat stream's keepalive cadence (a var, not a
// const, so the test can shorten it): a keepalive comment every 15s.
var streamKeepalive = 15 * time.Second

// sendMessageStream streams a chat turn as SSE (text/event-stream). Each text
// delta is a "message" event (JSON {delta, reasoning}); each tool call the
// model issues is a "tool" event ({name}) with a matching "tool_done"
// ({name, success}) once it finishes (the UI renders one indicator row per
// call — the model's next reply lands below the rows); when the stream
// completes a "done" event carries the conversation id, the full reply, and
// the API-reported usage (from the final SSE chunk); a failure sends an
// "error" event. A client disconnect does NOT cancel the turn: the turn runs
// on a context detached from the request, so in-flight work (a tool loop the
// user walked away from) completes and is persisted even when the viewer
// goes — the SSE stream is just a live view of it, and the emit stops writing
// to a gone client instead of aborting the turn. The non-streaming
// sendMessage remains for clients that don't want incremental updates.
// While the turn waits (a queued scheduler slot, the model's prefill, a
// long tool) the stream would otherwise sit SILENT — a silent stream looks
// dead to the middle boxes, so a keepalive comment (streamKeepalive; the
// nudge channel does the same) keeps the
// connection breathing through reverse-proxy and carrier idle timeouts,
// and the browser's "Thinking…" view alive until the first token or the
// done event.
func (a *App) sendMessageStream(w http.ResponseWriter, r *http.Request) {
	reqStart := time.Now()
	u := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	var req struct {
		Message  string        `json:"message"`
		Images   []chatImage   `json:"images"`   // image attachments (vision aux only)
		Location *chatLocation `json:"location"` // the user's shared precise location
		// ClientToken: the client's name for the row it renders
		// optimistically (the ROW-IDENTITY contract — the send's
		// optimistic row, born with the same token as data-pid). The
		// "user" event echoes it so the client binds by key, not by
		// DOM position. Absent on old clients.
		ClientToken string `json:"client_token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxChatBodyBytes)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.Message == "" && len(req.Images) == 0 && req.Location == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a message, an image attachment, or a location is required"})
		return
	}
	us, err := a.ag.UserStoreFor(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not open the user's store"})
		return
	}
	images, err := a.resolveChatImages(u, us, id, req.Images)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errImageTooLarge) {
			code = http.StatusRequestEntityTooLarge
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	loc, err := decodeChatLocation(req.Location)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// ENQUEUE FIRST (the user message queue, P27) — the busy check
	// happens BEFORE the stream headers (a busy conversation replies
	// with the queue state as PLAIN JSON, no hanging stream: the
	// client's send flow reads the content type and renders the chip
	// instead of opening an event stream).
	enqueueStart := time.Now()
	qrow, err := a.enqueueChatMessage(u.Handle, id, req.Message, images, loc, req.ClientToken)
	enqueueDur := time.Since(enqueueStart)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if a.ag.TurnPending(u.Handle, id) {
		serverlog.Perf("http.chat", "handle", u.Handle, "conv", id, "stream", true, "enqueue_ms", enqueueDur.Milliseconds(), "total_ms", time.Since(reqStart).Milliseconds(), "status", "queued")
		version, verr := a.ag.ConversationStateVersion(u.Handle, id)
		if verr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": verr.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"queued": qrow.ID, "queue": a.turnQueueRows(u.Handle, id), "state_version": version})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // disable reverse-proxy buffering
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// The stream's write lock: the turn's emit writes from the handler
	// goroutine (TurnStream is called synchronously below) while the
	// keepalive writes from its own — the ResponseWriter is not safe for
	// concurrent use, so every write + flush takes the lock.
	var streamMu sync.Mutex
	writeEvent := func(name string, payload any) error {
		streamMu.Lock()
		defer streamMu.Unlock()
		return sseEventWriter(w, flusher)(name, payload)
	}
	// The keepalive goroutine: one ticker per stream, writing an SSE
	// comment (comments carry no data — the client's event parser skips
	// them, as it does the nudge channel's). It stops when the handler
	// returns (turn done / rejected) or the client goes away (write
	// error / request context done).
	keepaliveStop := make(chan struct{})
	defer close(keepaliveStop)
	go func() {
		ticker := time.NewTicker(streamKeepalive)
		defer ticker.Stop()
		for {
			select {
			case <-keepaliveStop:
				return
			case <-r.Context().Done():
				return
			case <-ticker.C:
				streamMu.Lock()
				_, err := w.Write([]byte(": keepalive\n\n"))
				if err == nil {
					flusher.Flush()
				}
				streamMu.Unlock()
				if err != nil {
					return // the client is gone; nothing left to breathe for
				}
			}
		}
	}()

	// The re-attach fan-out (turnstream.go): from here until end() below
	// this turn is the conversation's in-flight live view. A viewer that
	// leaves (navigating away aborts THIS stream) can re-attach via
	// GET /api/conversations/{id}/stream and pick up the in-flight bubble
	// (the reasoning + text the store does not have yet) and the live
	// events from the attach point on.
	a.turns.start(id)
	// Safety net: a panic inside TurnStream (net/http closes the
	// connection) must not strand the registry entry or its attached
	// viewers — end() is idempotent, so the normal paths (which end
	// first) are no-ops through the defer.
	defer a.turns.end(id, "error", map[string]string{"error": "turn ended unexpectedly"})
	// emitEvent: publish to the fan-out ALWAYS (the live view must survive
	// the originating viewer leaving — that is the whole point of the
	// registry) + write to the originating response (skipped when its
	// client is gone — the turn keeps running either way).
	emitEvent := func(name string, payload any) {
		a.turns.publish(id, name, payload)
		select {
		case <-r.Context().Done():
		default:
			_ = writeEvent(name, payload)
		}
	}

	// The emit callback is called synchronously (same goroutine as TurnStream),
	// so capturing the final chunk's usage here is race-free.
	var lastUsage *provider.Usage
	// The final reply row's persisted seq (the ReplySeq chunk — captured
	// like usage, not an event): the done payload's reply_seq.
	var replySeq int
	var replyToken string
	// Turn timing for the perf stats the UI prints under the reply: total
	// elapsed (start → stream end) + the time to the FIRST content delta
	// (reasoning or text — the "thinking" phase counts; a model that thinks
	// a long time before its first token shows it honestly).
	start := time.Now()
	var ttft time.Duration
	// The turn runs on a context DETACHED from the request: a client
	// disconnect (the user navigating away mid-turn, or closing the tab)
	// must not cancel the in-flight work — it completes and is persisted
	// regardless. The SSE stream is just a live view of it; the emit below
	// stops writing to a gone client (and swallows write errors) so the
	// turn never aborts because its viewer left.
	turnCtx := context.WithoutCancel(r.Context())
	// Multi-device sync: snapshot the newest persisted row BEFORE the turn
	// so the done event can carry the seqs of the rows THIS turn persisted
	// (the client tags its optimistically rendered rows with them — the
	// store is the source of truth, the tags stop a sync pull rendering
	// them twice). A snapshot failure degrades to an empty tag list (the
	// pull then reconciles the usual way).
	preSeq := 0
	if us, err := a.ag.UserStoreFor(u.Handle); err == nil {
		if n, err := us.MaxDisplaySeq(id); err == nil {
			preSeq = n
		}
	}
	convID, reply, err := a.ag.TurnStream(turnCtx, u.Handle, id, req.Message, images, loc, qrow.ID, func(c provider.Chunk) error {
		if c.Usage != nil {
			lastUsage = c.Usage
		}
		// Row identity (the multi-device sync's dedupe contract): the
		// user row's seq is known the moment it is persisted (before the
		// model loop) — the "user" event lets the UI tag its optimistic
		// row at render time instead of waiting for the done event's
		// positional mapping. Re-attaching views already have the row
		// from history (tagged) — the event is a no-op for them. The
		// reply row's seq is captured (the done payload's reply_seq).
		if c.UserSeq != nil {
			userPayload := map[string]any{"seq": *c.UserSeq}
			if c.QueueRowID != nil {
				// The delivered queue row's identity (the client's
				// queued-row dedupe — see provider.Chunk.QueueRowID).
				userPayload["queue_row"] = *c.QueueRowID
			}
			if c.ClientToken != nil {
				// The client's name for the row (the optimistic row's
				// data-pid — the binder's key, see provider.Chunk.
				// ClientToken).
				userPayload["client_token"] = *c.ClientToken
			}
			emitEvent("user", userPayload)
			return nil
		}
		// Row identity (the UI's row structure): a mid-turn assistant row
		// was persisted (the tool-call carrier, or the queue-extended
		// final answer) - the "assistant" event tags the UI's live row
		// with its seq. "reply_start" starts the next reply row (a
		// tool-less reply emits no tool event, so the row boundary has
		// no other signal).
		if c.AssistantSeq != nil {
			ev := map[string]any{"seq": *c.AssistantSeq}
			if c.ReplyToken != "" {
				ev["token"] = c.ReplyToken // the row's identity key (ReplyStart minted it)
			}
			emitEvent("assistant", ev)
			return nil
		}
		if c.ReplyStart {
			ev := map[string]any{}
			if c.ReplyToken != "" {
				ev["token"] = c.ReplyToken // the UI binds its fresh bubble by it
			}
			emitEvent("reply_start", ev)
			return nil
		}
		if c.ReplySeq != nil {
			replySeq = *c.ReplySeq
			replyToken = c.ReplyToken
		}
		// (No up-front "client gone" skip: emitEvent publishes to the
		// re-attach fan-out unconditionally — the live view must survive
		// the originating viewer leaving — and skips the own-response
		// write per event when that client is gone.)
		// Live context usage: each model call's final chunk carries the
		// API's usage for THAT call (the OAI wire sets include_usage). The
		// UI updates the context bar on every one — during a long tool loop
		// the bar tracks the context filling, not just the previous turn's
		// settled value. (It fires once per loop iteration, at the end of
		// each call's stream.)
		if c.Usage != nil {
			// Live context usage + the loaded-skills set (the context
			// bar's info popover): the popover rides this event, the
			// bar's own carrier, so it updates on the same cadence —
			// the set is resolved NOW (the same resolution as
			// getConversation's context block), and a mid-turn
			// skill_load / skill_unload / set_workspace lands on the
			// NEXT model call's event instead of waiting for the
			// turn's final meta re-pull. A resolve failure yields nil
			// (JSON null) — the client keeps the last good rows.
			ev := map[string]any{
				"prompt_tokens":     c.Usage.PromptTokens,
				"completion_tokens": c.Usage.CompletionTokens,
				"total_tokens":      c.Usage.TotalTokens,
			}
			ev["skills"] = a.ag.LoadedSkills(u.Handle, id)
			// The conversation's loaded workspace rides the same event
			// (best-effort — a resolve failure omits the field and the
			// client keeps its last good chip): a mid-turn set_workspace
			// shows on the next call instead of waiting for the turn's
			// final meta re-pull.
			if conv, err := us.GetConversation(id); err == nil {
				ev["workspace_id"] = conv.WorkspaceID
			}
			emitEvent("usage", ev)
		}
		// Context compaction: the harness emits a "start" indicator while
		// the summarizer runs, "reasoning" deltas as the summarizer thinks
		// (the UI streams them into the compaction row's thinking block,
		// same behavior as a regular message), and a "done" (with the
		// before/after token sizes + the compacted context) once the summary
		// is stored. The UI shows an animated "Compacting context…" row,
		// then settles it into a persistent "Context compacted from X to Y
		// tokens" marker with the compacted context in a collapsed block.
		if c.CompactionPhase != "" {
			emitEvent("compaction", map[string]any{
				"phase":     c.CompactionPhase,
				"from":      c.CompactedFrom,
				"to":        c.CompactedTo,
				"seq":       c.CompactedSeq,     // phase "done" — the summary row's seq (the UI tags the marker with it)
				"reasoning": c.ReasoningDelta,   // non-empty only for phase "reasoning"
				"summary":   c.CompactedSummary, // non-empty only for phase "done"
			})
			// A "reasoning" chunk carries a ReasoningDelta — without this
			// return it would fall through to the message handler and be
			// appended to the turn's reply (the compaction's thinking is not
			// the reply).
			return nil
		}
		// The browser-flow card: the
		// streaming tab renders the card the moment the flow is issued
		// (phase "pending") and settles it IN PLACE on the same row when
		// it resolves (completed/cancelled/timeout/closed — the seq is
		// unchanged). The snapshot id rides through; the URL shape is
		// injected HERE, the API layer (the history endpoint does the
		// same — the agent/store stay URL-free). The payload is text
		// only: what the user types never reaches the agent.
		if c.FlowID != "" {
			emitEvent("browser_flow", map[string]any{
				"id":           c.FlowID,
				"seq":          c.FlowSeq,
				"phase":        c.FlowPhase,
				"url":          c.FlowURL,
				"title":        c.FlowTitle,
				"note":         c.FlowNote,
				"snapshot":     c.FlowSnapshot,
				"snapshot_url": fmt.Sprintf("/api/conversations/%s/browser-flows/%s/snapshot", id, c.FlowSnapshot),
			})
			return nil
		}
		// The credential-vault card: the streaming tab renders the card (the input form —
		// the prefill + the value field) the moment vault_set is
		// issued (phase "pending") and settles it IN PLACE when the
		// card resolves (completed/cancelled/timeout/closed — the seq
		// is unchanged). Text only: what the user types never reaches
		// the agent (it goes form → complete endpoint → ciphertext
		// store).
		if c.VaultID != "" {
			emitEvent("vault_flow", map[string]any{
				"id":       c.VaultID,
				"seq":      c.VaultSeq,
				"phase":    c.VaultPhase,
				"name":     c.VaultName,
				"label":    c.VaultLabel,
				"bindings": c.VaultBindings,
				"note":     c.VaultNote,
			})
			return nil
		}

		// The inter-agent delivery row (agent messaging v2, spec §7):
		// the queued message delivered at this turn's start — the
		// streaming tab renders the row LIVE (in the persisted order,
		// above the turn's reply bubble), tagged with its seq. The
		// payload mirrors the history endpoint's message fields (the
		// same shape renderHistoryMessage consumes).
		if c.AMSeq != 0 {
			emitEvent("agentmsg", map[string]any{
				"seq":          c.AMSeq,
				"id":           c.AMMsgID,
				"kind":         c.AMKind,
				"from_display": c.AMFrom,
				"content":      c.AMContent,
				"reply_to":     c.AMReplyTo,
				"attach":       c.AMAttach,
				"created_at":   c.AMCreatedAt,
			})
			return nil
		}
		if len(c.ToolCallDeltas) > 0 {
			// Early tool-call indicators (the provider's streamed
			// fragments — the name arrives on a call's first fragment,
			// the arguments on the rest): the UI shows the indicator
			// row the moment the model STARTS the call, instead of
			// waiting for the whole call to decode + issue (the
			// perceived "tool-call delay" — a call with large arguments
			// can stream for seconds). The row is UNTAGGED — the
			// carrier row (and its seq) only exists once the call is
			// issued: the "tool" event below adopts it in place
			// (matched by the wire's call index), the sync pull adopts
			// it the same way, and the turn's terminal settles an
			// orphan (a call that never issued — nothing was stored for
			// it, so nothing re-renders it). The Name is non-empty only
			// on a call's first fragment on the OAI wire (some
			// backends repeat it; the UI's pending-chip dedupe catches
			// that); this branch must not consume the chunk — the same
			// fragment can carry text deltas too.
			for _, td := range c.ToolCallDeltas {
				if td.Name == "" {
					continue
				}
				emitEvent("tool_start", map[string]any{"name": td.Name, "index": td.Index})
			}
		}
		if c.ToolName != "" {
			// Harness-level tool-call indicators (not model deltas): the
			// UI renders one row per issued call — the model's next reply
			// (processing the results) lands below the rows. The "seq"
			// (issue events) is the carrier row's persisted seq — the UI
			// tags the live row with it at render time, the sync pull's
			// dedupe identity (a row rendered live is never re-rendered
			// from the store — the duplicate-tool-row class dies here). A
			// write failure (the client just disconnected) is swallowed —
			// it must never abort the in-flight turn.
			if c.ToolDone {
				emitEvent("tool_done", map[string]any{"name": c.ToolName, "success": c.ToolSuccess})
			} else {
				payload := map[string]any{"name": c.ToolName}
				if c.ToolIndex != nil {
					payload["index"] = *c.ToolIndex
				}
				if c.ToolSeq != nil {
					payload["seq"] = *c.ToolSeq
				}
				emitEvent("tool", payload)
			}
			return nil
		}
		if c.TextDelta != "" || c.ReasoningDelta != "" {
			if ttft == 0 {
				ttft = time.Since(start)
			}
			emitEvent("message", map[string]any{"delta": c.TextDelta, "reasoning": c.ReasoningDelta})
			return nil
		}
		return nil
	})
	if err != nil {
		if agent.IsQueuedCanceled(err) {
			// The row left the queue (a delete from any client) while the
			// turn waited for its slot — the turn carried no message: no
			// reply, no push (nothing was said). The terminal tells the
			// clients the queue state is the whole story.
			serverlog.Perf("http.chat", "handle", u.Handle, "conv", id, "stream", true, "enqueue_ms", enqueueDur.Milliseconds(), "total_ms", time.Since(reqStart).Milliseconds(), "status", "queued_canceled")
			a.turns.end(id, "done", map[string]any{"conversation_id": id, "queued_canceled": true, "queue": a.turnQueueRows(u.Handle, id)})
			_ = writeEvent("queue_canceled", map[string]any{"queue": a.turnQueueRows(u.Handle, id)})
			return
		}
		serverlog.Perf("http.chat", "handle", u.Handle, "conv", id, "stream", true, "enqueue_ms", enqueueDur.Milliseconds(), "total_ms", time.Since(reqStart).Milliseconds(), "ttft_ms", ttft.Milliseconds(), "status", "error", "err", err.Error())
		log.Printf("turn (stream %s): %v", u.Handle, err)
		// Unregister the turn for the re-attach fan-out FIRST: a viewer
		// arriving after the turn is over must get the 409 (the
		// persisted history is the whole story), and the terminal
		// reaches every attached viewer. The originating response gets
		// the same terminal via its own write.
		a.turns.end(id, "error", map[string]string{"error": err.Error()})
		_ = writeEvent("error", map[string]string{"error": err.Error()})
		// Web push (the PWA stage 2): an errored turn notifies too —
		// the user must know the agent could not finish. convID is
		// the resolved conversation (a new chat created it before
		// failing, when it got that far); a push is a no-op when the
		// conversation is gone.
		a.pushTurnFailed(u.Handle, convID, err)
		return
	}
	elapsed := time.Since(start)
	serverlog.Perf("http.chat", "handle", u.Handle, "conv", id, "stream", true, "enqueue_ms", enqueueDur.Milliseconds(), "total_ms", time.Since(reqStart).Milliseconds(), "ttft_ms", ttft.Milliseconds(), "reply_chars", len(reply), "status", "ok")
	var usage map[string]any
	if lastUsage != nil {
		usage = map[string]any{
			"prompt_tokens":     lastUsage.PromptTokens,
			"completion_tokens": lastUsage.CompletionTokens,
			"total_tokens":      lastUsage.TotalTokens,
		}
	}
	// Multi-device sync: the displayable rows this turn persisted (user
	// first, then the assistant rows in display order) — the client tags
	// its optimistically rendered rows with these seqs.
	var seqs []int
	if us, err := a.ag.UserStoreFor(u.Handle); err == nil {
		if s, err := us.DisplaySeqsAfter(convID, preSeq); err == nil {
			seqs = s
		}
	}
	if seqs == nil {
		seqs = []int{}
	}
	newestSeq := 0
	if len(seqs) > 0 {
		newestSeq = seqs[len(seqs)-1]
	}
	donePayload := map[string]any{
		"conversation_id": convID,
		"reply":           reply,
		"usage":           usage,
		"elapsed_ms":      elapsed.Milliseconds(),
		"ttft_ms":         ttft.Milliseconds(),
		"seqs":            seqs,
		// Row identity: the final reply row's seq — the UI tags the
		// bubble it was streaming with it (the view knows that element;
		// no positional mapping). The turn's newest persisted seq — the
		// rendered-watermark advance (post-turn compaction can land
		// AFTER the reply row, so it is not always reply_seq).
		"reply_seq":  replySeq,
		"newest_seq": newestSeq,
	}
	if replyToken != "" {
		donePayload["token"] = replyToken // the final row's identity key
	}
	// The terminal for the re-attach fan-out (turnstream.go): every
	// attached viewer — the tabs that re-attached mid-turn — sees done
	// and closes its stream. Unregistering first bounds the registry:
	// an attach racing the end gets the 409 and the store.
	a.turns.end(id, "done", donePayload)
	_ = writeEvent("done", donePayload)
	// Web push (the PWA stage 2): the turn COMPLETION is the primary
	// notification event — fired here (the settle point) on BOTH
	// outcomes (the error path fires above). Fire-and-forget: it never
	// delays the response, and it is a no-op when push is off or the
	// user has no subscribed devices.
	a.pushTurnDone(u.Handle, convID, reply)
	// The thread badge nudge: a turn in a
	// THREAD leaves the parent's origin-row badge one send stale — nudge
	// the parent (the client re-pulls the parent's newest rows and updates
	// the rendered badges in place). A no-op for plain conversations (one
	// primary-key lookup — negligible on the hot path).
	a.threadParentNudge(u.Handle, convID)
}

// threadParentNudge broadcasts a "thread" nudge to the conversation a given
// conversation FORKED FROM: when convID is
// a thread, the parent's origin-row badge (the live reply count) is stale —
// the client re-pulls the parent's newest rows and updates the rendered
// badges in place, and syncs its list (the thread's row label / reply
// count). A plain conversation is a no-op: one store lookup, one primary-key
// read, one branch.
func (a *App) threadParentNudge(handle, convID string) {
	us, err := a.ag.UserStoreFor(handle)
	if err != nil {
		return
	}
	conv, err := us.GetConversation(convID)
	if err != nil || conv.ParentConversationID == nil {
		return
	}
	a.events.broadcast(handle, event{Type: "thread", ConversationID: *conv.ParentConversationID, Seq: conv.OriginSeq})
}

// createThread forks a thread off a conversation row: POST /api/conversations/{id}/threads {message_id}.
// The response is an SSE stream — "created" (the new thread's id + origin
// seq: the client opens the pane at that point and loads the thread's
// history), then "done". The fork runs no model call: the copied prefix
// compacts at the thread's FIRST USER MESSAGE — the turn's pre-compact
// gate forces the context checkpoint before the first reply call (over or
// under budget — the compaction rows stream on that turn's stream), so
// the thread starts from lean context. Refusals are plain JSON BEFORE
// the stream starts: 404 (no parent, or no such row in it), 400 (a
// non-threadable row, a thread parent, a task conversation). After the
// stream starts, a failure is an "error" event (a fork failure — e.g. a
// concurrent delete — and the client closes the pane).
func (a *App) createThread(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	var req struct {
		MessageID int64 `json:"message_id"`
		// The pane's pre-create picks (the draft commit carries them the
		// way a new chat carries its pick on the create): empty
		// inherits the parent's model / effort.
		ModelID         string `json:"model_id"`
		ReasoningEffort string `json:"reasoning_effort"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil || req.MessageID == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "message_id is required"})
		return
	}
	us, err := a.ag.UserStoreFor(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "store unavailable"})
		return
	}
	// Pre-checks for clean 404/400 codes before the stream starts (the
	// store's fork re-validates inside its own transaction — these are
	// for the error codes, not for safety).
	conv, err := us.GetConversation(id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found"})
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}
	if conv.ParentConversationID != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "threads can't nest"})
		return
	}
	if conv.OwnerTaskID != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "task conversations can't be threaded"})
		return
	}
	origin, err := us.GetMessage(req.MessageID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "message not found"})
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}
	if origin.Role != "user" && origin.Role != "assistant" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "only user or assistant messages can be threaded"})
		return
	}
	// The pinned picks, validated like the create / PATCH: the model must
	// be available right now; the effort against the model the thread
	// will actually take (the pinned one, else the parent's).
	if req.ModelID != "" && !a.ag.ModelAvailable(req.ModelID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model not available"})
		return
	}
	if req.ReasoningEffort != "" {
		target := req.ModelID
		if target == "" {
			target = conv.ActiveModelID
		}
		efforts := a.ag.ReasoningEffortsFor(target)
		ok := false
		for _, e := range efforts {
			if e == req.ReasoningEffort {
				ok = true
				break
			}
		}
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("unsupported reasoning effort %q for this model (supported: %s)", req.ReasoningEffort, strings.Join(efforts, ", "))})
			return
		}
	}
	// One thread per message: a row that
	// already carries a thread gets a 409 — its badge is the entry point
	// to it. (The store re-checks inside the fork's transaction; this is
	// the clean-code half, like the pre-checks above.)
	if byOrigin, terr := us.ThreadsByOrigin(id); terr == nil && len(byOrigin[req.MessageID]) > 0 {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this message already has a thread"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// The stream's write lock: the events write from the handler goroutine
	// while the keepalive writes from its own — the ResponseWriter is not
	// safe for concurrent use (the sendMessageStream idiom).
	var streamMu sync.Mutex
	writeEvent := func(name string, payload any) error {
		streamMu.Lock()
		defer streamMu.Unlock()
		return sseEventWriter(w, flusher)(name, payload)
	}
	keepaliveStop := make(chan struct{})
	defer close(keepaliveStop)
	go func() {
		ticker := time.NewTicker(streamKeepalive)
		defer ticker.Stop()
		for {
			select {
			case <-keepaliveStop:
				return
			case <-r.Context().Done():
				return
			case <-ticker.C:
				streamMu.Lock()
				_, werr := w.Write([]byte(": keepalive\n\n"))
				if werr == nil {
					flusher.Flush()
				}
				streamMu.Unlock()
				if werr != nil {
					return // the client is gone
				}
			}
		}
	}()

	// The fork (one transaction — a failure leaves no partial thread).
	conv, originSeq, err := a.ag.ForkThread(r.Context(), u.Handle, id, req.MessageID, req.ModelID, req.ReasoningEffort)
	if err != nil {
		_ = writeEvent("error", map[string]string{"error": err.Error()})
		return
	}
	// The client opens the pane + loads the thread's history (the copied
	// prefix) between the two events — the fork sends no model call (see
	// the func doc), so the stream is short.
	created := map[string]any{"id": conv.ID, "origin_seq": originSeq, "title": conv.Title}
	_ = writeEvent("created", created)
	// The parent's badge appears in every open tab immediately (the
	// client's "thread" nudge: re-pull the parent's newest rows, update
	// the badges in place, sync the list).
	a.threadParentNudge(u.Handle, conv.ID)
	_ = writeEvent("done", created)
}

// notify sends a notification to a user (by handle) over every
// configured transport: web push (the PWA stage 2 — the subscription
// list is the gate; a no-op when push is unconfigured or the user has
// no subscribed devices) + email. It is fire-and-forget: a
// notification must never block or break the calling path. Each
// transport is independently a no-op when unconfigured (the send
// failure is logged, not returned).
func (a *App) notify(handle, subject, body string) {
	// System notifications (container restart, disk unfreeze) ride the
	// push fan-out as a second transport on the SAME call — zero new
	// call sites. convID is empty: a system notification deep-links the
	// app root.
	a.pushSend(handle, subject, body, "", "", "system")
	if a.liveMail() == nil {
		return
	}
	u, err := a.srv.GetUser(handle)
	if err != nil || u.Email == "" {
		return
	}
	to := u.Email
	m := a.liveMail()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := m.Send(ctx, to, subject, body); err != nil {
			log.Printf("notify %s: %v", u.Handle, err)
		}
	}()
}

// emailAddress reports whether email is configured on the server + the
// current user's email address (so the UI can prompt for it when missing).
func (a *App) emailAddress(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"configured": a.liveMail() != nil,
		"email":      u.Email,
	})
}

// setEmail sets the current user's email address (self-service). An admin may
// set another user's address by passing "handle" in the body.
func (a *App) setEmail(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	var req struct {
		Handle string `json:"handle"`
		Email  string `json:"email"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// A non-admin may only change their own address; an admin may set any.
	target := u.Handle
	if req.Handle != "" && req.Handle != u.Handle {
		if u.Role != "admin" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return
		}
		target = req.Handle
	}
	req.Email = strings.TrimSpace(req.Email)
	if req.Email != "" && !email.ValidAddress(req.Email) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "email address is not valid"})
		return
	}
	if err := a.srv.SetUserEmail(target, req.Email); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}
	log.Printf("email: %s address set by %s", target, u.Handle)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "email": req.Email})
}

// userProfile is the user's profile page data: what bevin currently knows
// about them (their stored profile — the durable KVs injected into the
// system prompt, so this is literally the profile bevin has of the user) +
// their email + the learned facts (active memories) + the persona list
// (Stage 2: the real personas table, edited via /api/personas).
func (a *App) userProfile(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	prof, facts, personas, err := a.ag.UserProfileData(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// Stage 3: the curation task's pending-approval batch. A failure
	// here must not blank the whole profile page — the batch is
	// additive, so degrade to empty rather than 500.
	pending, perr := a.ag.ListPendingCurationProposals(u.Handle)
	proposals := make([]any, 0)
	if perr == nil {
		for _, p := range pending {
			proposals = append(proposals, p)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"handle":       u.Handle,
		"display_name": u.DisplayName,
		"email":        u.Email,
		"profile":      prof,      // bevin's profile of the user (key: value)
		"facts":        facts,     // bevin's learned notes (active memories)
		"personas":     personas,  // the persona editor's rows
		"proposals":    proposals, // pending curation approvals (widening only)
	})
}

// personaRequest is the profile editor's shape: disclosure (allowed
// facets + history, default off), style, and autonomy in prose only.
type personaRequest struct {
	Name           string   `json:"name"`
	AllowedFacets  []string `json:"allowed_facets"`
	HistoryAllowed *bool    `json:"history_allowed"`
	Style          string   `json:"style"`
	Autonomy       string   `json:"autonomy"`
}

func decodePersonaRequest(w http.ResponseWriter, r *http.Request) (personaRequest, bool) {
	var req personaRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return personaRequest{}, false
	}
	return req, true
}

func (a *App) createPersona(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	req, ok := decodePersonaRequest(w, r)
	if !ok {
		return
	}
	history := false
	if req.HistoryAllowed != nil {
		history = *req.HistoryAllowed
	}
	// Saving from the editor is an explicit user action: approve
	// each selected facet first so pending vocabulary facets pass
	// CreatePersona's approved-vocabulary check.
	if err := a.ag.ApproveFacets(u.Handle, req.AllowedFacets); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	p, err := a.ag.CreatePersona(u.Handle, req.Name, req.AllowedFacets, history, req.Style, req.Autonomy)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"persona": p})
}

// listFacets returns the full facet vocabulary (Section 8a),
// each row carrying its approved flag: unapproved facets are
// listed as pending in the editor's combobox and approved when
// the user saves a persona using them.
func (a *App) listFacets(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	facets, err := a.ag.ListFacets(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"facets": facets})
}

func (a *App) updatePersona(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	req, ok := decodePersonaRequest(w, r)
	if !ok {
		return
	}
	history := false
	if req.HistoryAllowed != nil {
		history = *req.HistoryAllowed
	}
	// As on create: saving from the editor approves each selected
	// facet before UpdatePersona's approved-vocabulary check.
	if err := a.ag.ApproveFacets(u.Handle, req.AllowedFacets); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	p, err := a.ag.UpdatePersona(u.Handle, r.PathValue("id"), req.Name, req.AllowedFacets, history, req.Style, req.Autonomy)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"persona": p})
}

func parseProposalID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid proposal id"})
		return 0, false
	}
	return id, true
}

// countCurationProposals returns {pending: N} for the rail
// notification dot: the pending (widening) proposals awaiting the
// user. Narrowing proposals auto-apply at filing time and never
// carry the pending status, so they are never counted.
func (a *App) countCurationProposals(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	n, err := a.ag.CountPendingCurationProposals(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pending": n})
}

func (a *App) approveCurationProposal(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	id, ok := parseProposalID(w, r)
	if !ok {
		return
	}
	p, err := a.ag.ApproveCurationProposal(u.Handle, id)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"proposal": p})
}

func (a *App) rejectCurationProposal(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	id, ok := parseProposalID(w, r)
	if !ok {
		return
	}
	p, err := a.ag.RejectCurationProposal(u.Handle, id)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"proposal": p})
}

// clientIP reads the client IP from X-Forwarded-For (fallback X-Real-IP), else
// the connection IP. Never r.RemoteAddr alone (a reverse proxy is in front).
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i >= 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		return strings.TrimSpace(xri)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
