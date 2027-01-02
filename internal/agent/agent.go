// Package agent is Bevin's harness: it runs a conversation turn for a user —
// persist the user message, call the conversation's active model, persist the
// reply. The provider abstraction isolates each API's quirks; the harness never
// special-cases a vendor.
//
// This is the functional v1 turn. The full agentic loop (memory/retrieval via
// the Retriever seam, tool loop, per-model slot scheduler, dependency gating,
// aux-model multimodal) layers on top in later revisions.
package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/browser"
	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/geo"
	"github.com/utopiafallen/bevin/internal/profile"
	"github.com/utopiafallen/bevin/internal/prompt"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/qdrant"
	"github.com/utopiafallen/bevin/internal/sandbox"
	"github.com/utopiafallen/bevin/internal/serverlog"
	"github.com/utopiafallen/bevin/internal/store"
)

// Agent runs conversation turns for users, using the enabled models from the
// config. Per-user SQLite stores are opened lazily and cached.
type Agent struct {
	cfg          *config.ServerConfig
	dataDir      string
	providers    map[string]provider.Provider // by model ID (admin-enabled; auto-disabled ones stay so in-flight conversations can still attempt + re-enable them)
	defaultModel string
	// sched schedules turns through the per-model execution-slot pools (see
	// scheduler.go): each model's turns run up to its slot count, FIFO.
	sched *Scheduler

	// seedMu guards seedCancels: the in-flight prefix-seed passes,
	// keyed by model ID (see kv_seed.go). A new RequestSeedPass
	// cancels and replaces a pool's in-flight pass.
	seedMu      sync.Mutex
	seedCancels map[string]*seedCancel

	// onQueueDelivery is the server-installed hook for a queued user
	// message's delivery (the mid-loop injection, or an interactive
	// turn's start delivery): the server broadcasts the "queue" nudge —
	// the clients re-pull the queue strip (the delivered chip is gone)
	// and the conversation (the delivered row is new history). nil in
	// the CLI and tests.
	onQueueDelivery func(handle, convID string)

	mu    sync.Mutex
	users map[string]*store.UserStore

	// vec is the conversation vector index (embedder + per-user Qdrant
	// collection); nil when the embedder or the Qdrant endpoint is not
	// configured — turns then skip indexing and search returns no hits.
	vec *vectorIndex

	// tools is the user agent's tool registry (the plan's WS1): the turn
	// loop dispatches the model's tool calls into it (see runTurn). The
	// registry is shared across users — the executors resolve per-user
	// state from the handle. browserMgr is the per-user desktop browser
	// manager behind the web_browser tool (WS5); the browser launches
	// lazily on the user's first web_browser call, never at agent start.
	tools      *ToolRegistry
	browserMgr *browser.Manager

	// The user's pending browser flows (request_user_browser): flows by flow
	// id + the per-user
	// active flow (the harness lockout: one flow per user, and while one
	// is pending the user's browser is locked to the agent in EVERY
	// conversation). BrowserFlowTimeout is the no-response ceiling
	// (tests shorten it; <= 0 = the default).
	flowMu             sync.Mutex
	flows              map[string]*browserFlow
	flowByUser         map[string]string
	BrowserFlowTimeout time.Duration

	// ReflectionNudgeMinToolCalls is the REFLECTION NUDGE's "real work"
	// bar (a settled turn stamps the conversation when it issued at
	// least this many tool calls — see reflectionnudge.go). Tests
	// shorten it; 0 = the default (reflectionNudgeMinToolCalls).
	ReflectionNudgeMinToolCalls int

	// The user's pending vault cards (vault_set): cards by card id + the
	// per-user active card
	// (one card per user, the browser flow's rule). Guarded by flowMu
	// (the same flow-lock domain: a user has one pending card AND one
	// pending browser flow at a time, and both are the same "the user
	// is at the keyboard" class of wait). VaultFlowTimeout is the
	// no-response ceiling (tests shorten it; <= 0 = the default).
	// vaultSvc is the server-side vault surface (WithVault; nil = the
	// vault is unavailable — the tools answer "unavailable", the exec
	// substitution seam leaves refs unresolved and runs the command
	// as-is, loudly).
	vaultFlows       map[string]*vaultFlow
	vaultByUser      map[string]string
	VaultFlowTimeout time.Duration
	vaultSvc         VaultService

	// containerBk resolves the LIVE container backend (nil = a platform
	// with no container backend, where the file tools answer
	// "unavailable"). Set once at startup by the server; it resolves on
	// every use because the backend is (re)built on config save.
	containerBk func() sandbox.Backend

	// userRole resolves a handle's role from the server's user table
	// (server.db — the agent's per-user stores carry no roles). The
	// environment gate (envDenied) mirrors the sandbox HTTP API's "admin
	// does not participate as a regular user" rule into the agent's
	// tools, so an agent or cron turn for the admin never auto-creates
	// the admin container. Nil = no one is denied (tests, pre-wiring).
	userRole func(handle string) string

	// quotaLedger is the persisted tool-quota counter (the server's
	// server.db — the S2 rows) behind the geo tools' fail-closed
	// paid-tier boundary: a restart cannot reset what has been billed
	// this period. Set once at startup by the server (the other hooks'
	// pattern); nil = the provider counts in-memory (tests).
	quotaLedger geo.QuotaCounter

	// diskRecheck re-checks a user's disk usage immediately after a
	// workspace delete (the server's delete endpoint calls the same
	// re-check — a delete frees space, and the frozen state + the disk
	// page should reflect it without waiting for the next monitor walk).
	// Nil-safe (a nil hook = the 45 s monitor walk catches it).
	diskRecheck func(handle string)

	// roster is the in-memory turn-start awareness state (concurrent-
	// instances, layers 2+4): the in-flight set, the last-announced roster
	// snapshots, and the purpose-nudge counters (see roster.go).
	roster *rosterState
	// turnPending: handle -> convID -> the count of turns PENDING for
	// that conversation (queued in a model pool waiting for a slot, or
	// running) — set in runScheduled before Submit, cleared when the
	// turn fully exits (the clear outlives the slot: a turn queued
	// behind a full pool still counts). The send path's BUSY signal:
	// a user message while the count is non-zero ENQUEUEs (its
	// delivery is the running turn's boundary or the pending turn's
	// start) instead of starting a second turn of the conversation.
	// A counter, not a flag: wake/task/user turns of one conversation
	// can overlap (a wake landing while a turn runs).
	turnPending map[string]map[string]int
	pendingMu   sync.Mutex
	// turnLocks: handle -> convID -> the per-conversation turn mutex
	// (see lockTurn): at most one turn of a conversation runs at a
	// time. The scheduler serializes by model SLOT, not by
	// conversation, so without this a wake landing mid-turn runs its
	// loop concurrently with the running turn â€” both re-read the same
	// history and both persist the same final answer.
	turnLocks   map[string]map[string]*sync.Mutex
	turnLocksMu sync.Mutex

	// tasks is the minimal task system (tier 2): harness-spawned units of
	// work the agent works done in owned conversations, through the same
	// per-model slot pools (see tasks.go).
	tasks *taskSystem

	// crons is the cron system: the per-user scheduled
	// jobs — schedule (interval cadence) + hook (a Starlark script that
	// observes and decides, returning {fire, context, reason}) + a
	// declared action (task | notify | log). The tick loop is a cheap
	// background goroutine (1 s poll of the indexed due query — zero
	// model work); in-flight instances are in-memory (skip-while-running:
	// a job never queues behind itself). See cronsystem.go.
	crons *cronSystem

	// ingestCancel stops the file-content ingestion sweep (KNOWLEDGE CLASSES — the periodic disk ↔ P12 ↔ Qdrant drift pass, see fileingest.go). Set in New; called from Close before the
	// stores close. Nil only in the zero Agent (tests that build one by
	// hand).
	ingestCtx    context.Context
	ingestCancel context.CancelFunc

	// health tracks the provider health-check state (PROVIDER HEALTH — the
	// periodic Models() probe pass + the passive live-call marks, see
	// healthcheck.go): model ID → last probe outcome. The monitor marks a
	// model down between probes, the live calls mark it up/down with traffic;
	// routing and the turn-loop fallback refuse a known-unhealthy model.
	// healthProbeEnabled opts the monitor in (WithHealthProbe — the server
	// wiring enables it; test agents build without it, so their fake
	// endpoints are never probed): the passive marks work either way.
	healthMu           sync.Mutex
	health             map[string]*modelHealth
	healthProbeEnabled bool

	// callsMu guards calls: the IN-FLIGHT model calls per model — the
	// health monitor's cancellation seam (a health flip cancels every
	// in-flight call on the model: cancelInflightCalls). A call registers
	// under the model it runs on and carries its own cancel func.
	callsMu sync.Mutex
	calls   map[string][]*inflightCall

	// ptySessions is the task-bound pty session tracker (a pty session's lifetime is bound to its task — task end, whatever the outcome, ends the sessions). conversation id →
	// the session ids the conversation started (env_pty_start records
	// here; the task runner's settle path closes them).
	ptySessMu   sync.Mutex
	ptySessions map[string]map[string]bool

	// ptySessCmd is the PTY SEAM's session record (the CREDENTIAL VAULT
	// — PTY SEAM design): session id → the session's LAUNCH COMMAND as
	// the model wrote it (references still in place — the substituted
	// values are never stored). The input-time binding check runs
	// against it: the program that owns the terminal must be what the
	// entry's allowlist covers. Same mutex as ptySessions.
	ptySessCmd map[string]string

	// NotifyMessage, if set, is called after EVERY row persisted into a
	// user's conversation (any role — user, assistant, checkin, summary).
	// The server wires it to the per-user event hub: the nudge that tells
	// the user's other open tabs (desktop + phone) the conversation
	// changed, so they re-pull (multi-device sync). The agent reaches it
	// through each user store's AfterAppend lifecycle hook (set in
	// userStore), so EVERY persistence site fires it — a new call site
	// can't forget. It runs synchronously in the persisting goroutine —
	// keep it non-blocking and cheap (the client reconciles from the
	// store, so a dropped nudge only delays the other tab by one nudge; it
	// can never lose or duplicate content).
	NotifyMessage func(handle, convID string, seq int)

	// NotifyMessageDeleted, if set, is called after a row is DELETED from
	// a conversation (the AfterDelete hook) — the deletion twin of
	// NotifyMessage. The server wires it to a "message" nudge with the
	// deleted flag, so the client can reserve the full-history
	// reconciliation for actual deletions (a paged merge cannot prove a
	// row vanished) and keep appends on the cheap paged path.
	NotifyMessageDeleted func(handle, convID string, seq int)

	// NotifyConversation, if set, is called after one of the user's
	// conversation rows changed in a way the conversation LIST must
	// reflect (currently: the rolling purpose, via the set_purpose tool —
	// the purpose renders in place of the title as the list label). The
	// server wires it to the per-user event hub's "conversation" nudge;
	// the client already refreshes its list on that event. Same contract
	// as NotifyMessage: the caller's goroutine, non-blocking,
	// concurrency-safe.
	NotifyConversation func(handle, convID string)

	// NotifyTaskTerminal, if set, is called when a background task
	// settles into a terminal state (done/blocked — after the
	// TransitionTask + completion-summary post). Job-framed: jobID + jobName name the job that spawned the
	// run (the board's deep link: ?job=), falling back to taskTitle
	// when the task has no cron origin (defensive — post-fold every
	// task does). The server wires it to the web-push fan-out (the
	// "Job 'X' is done" notification). summary is the raw report (the
	// advance_task note when given, else the final reply) — framing +
	// truncation happen on the server side. A task the user CANCELED
	// fires nothing (the user initiated it). Same contract as the
	// nudges: the caller's goroutine, non-blocking, concurrency-safe,
	// best-effort.
	NotifyTaskTerminal func(handle, jobID, jobName, taskTitle, convID, state, summary string)

	// CronNotify, if set, is the cron system's `notify` action delivery
	//: the job fired with a title + body
	// (already bound from the hook's context). The server wires it to
	// the push fan-out (the same pattern as NotifyTaskTerminal — the
	// subscription list is the gate; a no-op when the user has no
	// subscribed devices). Same contract: the caller's goroutine,
	// non-blocking, best-effort.
	CronNotify func(handle, jobID, title, body string)

	// NotifyJobChanged, if set, is called after a job's state or run
	// changed (JOBS — the board's live update): a tick
	// evaluated the job (fired/skipped/error — the run state and
	// last-run pill changed), a one-shot consumed itself, or a
	// pause/resume/stop-run/delete landed. The server wires it to the
	// per-user event hub's "job" nudge (the board re-pulls its list on
	// it — nudge-then-pull, like every other event). Same contract as
	// the nudges: the caller's goroutine, non-blocking, concurrency-
	// safe.
	NotifyJobChanged func(handle, jobID string)

	// SendAgentMail, if set, sends one agent-mail message for the user
	// (agent mail stage 2): the server's data plane (the live-config
	// read, the identity lookup, the 1-element Reconcile for a missing
	// mailbox, and the SMTP send). Wired by the server (the notify-hook
	// same pattern); nil in a server that has not installed it (the
	// send_agent_mail tool then reports the wiring gap as a result).
	// bodyMarkdown is the markdown source (the plain part; the server
	// renders the HTML from it); bodyHTML, when non-empty, is a raw-HTML
	// body sent VERBATIM as the HTML part (the plain part is derived
	// from it unless bodyMarkdown is given alongside). attachments are
	// files the executor already read (basename + bytes — presentation
	// is the send path's). (fromAddr, error).
	SendAgentMail func(ctx context.Context, handle, convID, to, subject, bodyMarkdown, bodyHTML string, attachments []MailAttachment) (string, error)

	// Node, if set, is the device-tools bridge (the BEVIN NODE design):
	// the user's paired machines — the remote halves that drive the
	// heavy creative apps on the user's own hardware. The server wires
	// it to the node service + hub (the same seam pattern as
	// SendAgentMail); nil in tests / a server without the node service
	// (the device tools are then not offered, and a stray call gets a
	// structured result — devicetools.go).
	Node *NodeBridge

	cfgMu sync.Mutex // guards reads/writes of cfg.Models (the auto-disable state)
}

// New builds an Agent from a loaded config. It fails if no model is enabled.
// The optional options are applied BEFORE the boot built-ins sync + catch-up
// tick run (the end of New), so anything the boot pass needs (the role
// lookup for the admin curation exclusion) is in place for it.
func New(cfg *config.ServerConfig, dataDir string, opts ...Option) (*Agent, error) {
	// The aux pool ids are a derived relationship (config.AssignAuxPoolIDs
	// normally runs in Validate); re-derive defensively so a config that
	// skipped validation still carries correct pool keys.
	config.AssignAuxPoolIDs(cfg)
	a := &Agent{
		cfg:         cfg,
		dataDir:     dataDir,
		providers:   map[string]provider.Provider{},
		calls:       map[string][]*inflightCall{},
		users:       map[string]*store.UserStore{},
		ptySessions: map[string]map[string]bool{},
		ptySessCmd:  map[string]string{},
	}
	for _, o := range opts {
		o(a)
	}
	a.sched = NewScheduler(a.modelSlots)
	// The RELEASE-save rule's single seam: the conversation is LEAVING its
	// pool (turn end, cancel, or yield — the scheduler fires the hook at
	// every held-slot return, before the freed slot's pool dispatches its
	// next job), so its llama slot's live KV is persisted NOW — while it
	// is still resident, before eviction or a same-server neighbor can
	// clobber it. Llama only (the only provider with explicit cache
	// management); a conversation whose slot was never pinned is a no-op
	// in the save itself. A known-unhealthy pool is skipped: the save
	// could not reach the endpoint, and the file already holds the last
	// healthy turn's state (every healthy exit saved). Own deadline: never
	// the job's context (a canceled job is exactly one way a pool exit
	// happens); best-effort: a failure never blocks the release. The
	// hook's info.ModelID names the pool the slot was held in, so the save
	// lands on the backend that executed the turn — a migrated or
	// re-routed job does not save on its home backend.
	a.sched.SetOnRelease(func(info JobInfo) {
		if h := a.healthState(info.ModelID); h != nil && h.checked && !h.healthy {
			return
		}
		p, ok := a.providerFor(info.ModelID)
		if !ok {
			return
		}
		ll, ok := p.(*provider.Llama)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		ll.SaveConversationCache(ctx, info.ConvID)
	})
	// The cross-pool migration (the 10-second rule, scheduler package doc):
	// a queued job that out-waits its pool becomes eligible for a free slot
	// in any other pool serving the same upstream model (the same model, a
	// different endpoint — the user's other machines running it). The job's
	// model never changes (a conversation stays on its model — the only
	// model switch is the provider-down failover, mid-turn).
	a.sched.SetMigration(a.modelSatisfyingPools, QueueMigrateAfter)
	// The pool route check (initial-schedule routing, scheduler package
	// doc): a job submitted to a KNOWN-DOWN pool is routed at once — the
	// failover's decision at t=0 instead of the 10-second wait + the first
	// call dying on the dead endpoint.
	a.sched.SetRouteInfo(a.routeInfo)
	for _, m := range cfg.Models {
		if !m.Enabled {
			continue
		}
		p, err := provider.New(m.Provider, m.BaseURL, m.APIKey)
		if err != nil {
			return nil, fmt.Errorf("model %s: %w", m.ID, err)
		}
		a.providers[m.ID] = p
		if m.Available() && a.defaultModel == "" {
			a.defaultModel = m.ID
		}
	}
	if len(a.providers) == 0 {
		return nil, fmt.Errorf("no enabled models configured")
	}
	a.vec = a.buildVectorIndex(cfg)
	// The user agent's tools (WS1 registry + WS5 web_browser). The browser
	// manager is created here but launches nothing until a user's first
	// web_browser call (lazy, per user); a host without a desktop browser
	// simply gets the tool's "unavailable" result at use time.
	a.browserMgr = browser.NewManager(dataDir)
	// Egress audit trail:
	// the user's dedicated browser is the only browser they browse
	// through here, so every requestWillBeSent the instance's CDP pump
	// observes is OBSERVED egress for that user (conversation-resolved
	// from the tab's ownership inside the browser package).
	a.browserMgr.SetEgressSink(func(handle string, ev browser.EgressEvent) {
		a.recordEgressConv(handle, ev.ConvID, "browser", store.KindObserved, egressHostFor(ev.URL), ev.Method+" "+ev.URL)
	})
	// The capture-scratch age sweep (a boot pass — the PNGs the
	// web_browser screenshot and device_screen commands write, the
	// per-user .browser-shots / .device-shots roots): a capture older
	// than 7 days is dead weight (a mail attach happened or it didn't).
	// Best effort.
	sweepBrowserShotsOnBoot(dataDir)
	a.flows = map[string]*browserFlow{}
	a.flowByUser = map[string]string{}
	a.vaultFlows = map[string]*vaultFlow{}
	a.vaultByUser = map[string]string{}
	a.tools = NewToolRegistry()
	if err := registerWebBrowser(a.tools, a.browserMgr, a); err != nil {
		return nil, fmt.Errorf("register web_browser: %w", err)
	}
	// request_user_browser: the
	// model's surface over the human-ops gate — the blocking tool that
	// hands the user's browser tab to the USER (card + streaming popup +
	// per-user lockout). Registered unconditionally, like web_browser: a
	// host without a desktop browser gets the tool's "unavailable"
	// result at use time.
	if err := registerBrowserFlow(a.tools, a); err != nil {
		return nil, fmt.Errorf("register request_user_browser: %w", err)
	}
	// The vault tools: vault_list
	// (names/bindings — never values), vault_set (the blocking card —
	// the user types the value, the harness saves it, the model never
	// sees it), vault_delete. No vault_get: the model has no read
	// path to a value. Registered unconditionally, like web_browser: a
	// server without a vault key gets the "unavailable" result at use
	// time.
	if err := registerVaultTools(a.tools, a); err != nil {
		return nil, fmt.Errorf("register vault tools: %w", err)
	}
	// web_search is registered unconditionally, like web_browser: a turn
	// offers it only while the live config has it enabled + configured
	// (wireTools filters the wire list per turn), and a stray call (the
	// model imitating it from its own history after an admin disabled it)
	// gets the structured not-enabled result naming the web_browser
	// fallback.
	if err := registerWebSearch(a.tools, a); err != nil {
		return nil, fmt.Errorf("register web_search: %w", err)
	}
	// The four geo tools (geocode, reverse_geocode, nearby_places,
	// route) register unconditionally, the web_search pattern: the wire
	// offers each only while the live config has geo enabled +
	// configured + the provider capable (wireTools filters per tool, per
	// provider capability), and a stray call gets the structured
	// not-enabled result.
	if err := registerGeo(a.tools, a); err != nil {
		return nil, fmt.Errorf("register geo tools: %w", err)
	}
	// send_agent_mail (agent mail stage 2): the agent sends email
	// autonomously as the user's agent. Registered unconditionally like
	// web_search — a turn offers it only while the live config has an
	// agent-mail provider configured (the wireTools filter), and the
	// actual send rides the server-installed SendAgentMail path.
	if err := registerAgentMailTool(a.tools, a); err != nil {
		return nil, fmt.Errorf("register send_agent_mail: %w", err)
	}
	if err := registerReportProgress(a.tools); err != nil {
		return nil, fmt.Errorf("register report_progress: %w", err)
	}
	// edit_file (WS4): exact-match file edits over the user's workspaces —
	// registered unconditionally like the other tools; a user without
	// workspaces gets the structured "create one first" result at use time.
	if err := registerEditTool(a.tools, a); err != nil {
		return nil, fmt.Errorf("register edit_file: %w", err)
	}
	// The workspace tools: the
	// agent manages workspace STATE on the user's behalf — create/edit/
	// delete/list. Registered unconditionally like edit_file (a user's own
	// workspaces have no admin toggle).
	if err := registerWorkspaceTools(a.tools, a); err != nil {
		return nil, fmt.Errorf("register workspace tools: %w", err)
	}
	// The skill system: the six skill tools + set_workspace. Registered
	// unconditionally — the user's own data, like the workspace tools.
	if err := registerSkillTools(a.tools, a); err != nil {
		return nil, fmt.Errorf("register skill tools: %w", err)
	}
	// exec: the blocking
	// one-shot command in the user's persistent environment (auto-ensured
	// on first use; a non-zero exit is a result, not an error).
	if err := registerExecTool(a.tools, a); err != nil {
		return nil, fmt.Errorf("register exec: %w", err)
	}
	// The pty tools: the interactive half
	// (interactive_exec + env_pty_wait/input/close) — the pty-session
	// conversation on top of the same environment.
	if err := registerPtyTools(a.tools, a); err != nil {
		return nil, fmt.Errorf("register pty tools: %w", err)
	}
	// The memory tools (the memory model's write surface: remember /
	// forget over the user's P5 memories — retrieval is the search tool's
	// memory leg, rankMemories).
	if err := registerMemoryTools(a.tools, a); err != nil {
		return nil, fmt.Errorf("register memory tools: %w", err)
	}
	// The search tool (the user's search page, agent-side): one query over
	// all of the user's data — conversations (semantic), memories (the
	// hybrid blend that recall used to do on its own), profile, workspace
	// files — with optional conversation / workspace scopes.
	if err := registerSearchTool(a.tools, a); err != nil {
		return nil, fmt.Errorf("register search: %w", err)
	}
	// The concurrent-instances tools (layers 2+4): set_purpose (the rolling
	// purpose the roster shows to siblings) + agent_message (the sibling
	// queue — queued, delivered at the recipient's next user turn).
	if err := registerPurposeTool(a.tools, a); err != nil {
		return nil, fmt.Errorf("register set_purpose: %w", err)
	}
	if err := registerAgentMessageTool(a.tools, a); err != nil {
		return nil, fmt.Errorf("register agent_message: %w", err)
	}
	// advance_task (the minimal task system): the model's own report of how
	// its task ended (done/blocked). Registered for every conversation like
	// the others; OFFERED only in a task's owned conversation (the wire
	// filter keys on the conversation's owner_task_id — see wireTools).
	if err := registerAdvanceTaskTool(a.tools, a); err != nil {
		return nil, fmt.Errorf("register the advance task tool: %w", err)
	}
	// The cron tools (JOBS — the agent side of the jobs system): nine granular one-verb tools over the scheduled-work
	// system (the user's board is a subset — monitor + kill only;
	// creation and edits come through here, in chat).
	if err := registerCronTools(a.tools, a); err != nil {
		return nil, fmt.Errorf("register the cron tools: %w", err)
	}
	if err := registerSetProfileTool(a.tools, a); err != nil {
		return nil, fmt.Errorf("register the set profile tool: %w", err)
	}
	// The persona editor (persona_define): the conversational surface
	// for creating/editing personas (disclosure, style, autonomy only).
	if err := registerPersonaTools(a.tools, a); err != nil {
		return nil, fmt.Errorf("register the persona tools: %w", err)
	}
	// facet_propose: the curation task's single-writer facet surface
	// (Stage 3). Offered only in the curation conversation (wireTools).
	if err := registerFacetProposeTool(a.tools, a); err != nil {
		return nil, fmt.Errorf("register the facet propose tool: %w", err)
	}
	// image_analyze (the aux perception loop, stage 1): the vision aux
	// model's chat-attachment surface. Registered unconditionally like the
	// others; OFFERED only while the live config has a vision-capable aux
	// model (the wireTools filter — an admin save applies from the next
	// turn, no restart; see imagetools.go).
	if err := registerImageAnalyzeTool(a.tools, a); err != nil {
		return nil, fmt.Errorf("register image_analyze: %w", err)
	}
	// image_regions (the aux perception loop, stage 2): the crop
	// pipeline's coordinate source — same visionOn offer gate as
	// image_analyze (see imageregions.go).
	if err := registerImageRegionsTool(a.tools, a); err != nil {
		return nil, fmt.Errorf("register image_regions: %w", err)
	}
	// image_generate / image_edit (the aux image surface's write side,
	// see imagegen.go): registered unconditionally; OFFERED only while
	// the live config has a matching image aux (the wireTools filter).
	if err := registerImageGenerateTool(a.tools, a); err != nil {
		return nil, fmt.Errorf("register image_generate: %w", err)
	}
	if err := registerImageEditTool(a.tools, a); err != nil {
		return nil, fmt.Errorf("register image_edit: %w", err)
	}
	// The device tools (the BEVIN NODE design): the user's paired
	// machines. Registered unconditionally like the others; OFFERED only
	// while the user has a paired device (the wireTools filter — devicetools.go).
	if err := registerDeviceTools(a.tools, a); err != nil {
		return nil, fmt.Errorf("register device tools: %w", err)
	}
	// The context tools:
	// the model's own surface over this conversation's context budget —
	// context_usage (query) + compact_context (proactive compaction).
	// Registered unconditionally like the others and appended LAST (the
	// wire order is registration order — appending keeps every existing
	// tool's prompt prefix position stable): every conversation carries
	// its own context, task conversations included.
	if err := registerContextTools(a.tools, a); err != nil {
		return nil, fmt.Errorf("register the context tools: %w", err)
	}
	// The turn-start awareness state (the roster/nudge/queue delivery —
	// in-memory only: a restart re-announces the full roster, which is
	// correct for a cold start).
	a.roster = newRosterState()
	a.turnPending = map[string]map[string]int{}
	a.turnLocks = map[string]map[string]*sync.Mutex{}
	// The minimal task system (tier 2). Its boot reset re-works tasks that
	// were in-progress when the process last died (runtime state is
	// in-memory by design — see tasks.go).
	a.tasks = newTaskSystem(a)
	a.tasks.resetStaleOnBoot()
	// The credential vault's stale-card sweep (the tasks' reset's
	// sibling): a card pending when the process died or restarted can
	// never resolve — settle its row so the UI offers no dead form.
	a.settleStaleVaultCardsOnBoot()
	// The context checkpoint compaction's stale-directive sweep (the
	// sibling): a role=checkpoint row still pending when the process
	// died will never be consumed — settle it so the re-entry guard
	// doesn't wedge every later compaction and a thread fork can't copy
	// it as a dangling directive (the old summary stays; the row is the
	// audit).
	a.settleStaleCheckpointRowsOnBoot()
	// The legacy task-opening sweep (the sweep family's sibling — but
	// background, because the vector sidecar may still be coming up: it
	// backs off on its own, like indexMessage's retry). Deletes the
	// vector points of the pre-roleTask boilerplate openings so the
	// collection converges to the post-role state (see the method).
	go a.sweepLegacyTaskOpeningPoints()
	// The cron system: sync the code-defined built-ins
	// into every user store, run ONE synchronous boot tick (the fire-once
	// catch-up — a job overdue after a downtime gets exactly one
	// evaluation, not a burst; its hook's "since last value" gate absorbs
	// the gap), then start the periodic tick loop. AFTER the task reset,
	// so boot-reset todo tasks are visible to the hook guards.
	a.crons = newCronSystem(a)
	a.crons.syncBuiltins()
	a.crons.tick()
	go a.crons.run()
	// The file-content ingestion sweep:
	// the periodic drift pass (disk ↔ P12 rows ↔ Qdrant points). It runs
	// even without a vector index configured yet — a config save can
	// enable the embedder later (buildVectorIndex is refreshed), and the
	// sweep's passes are no-ops until a.vec exists.
	a.ingestCtx, a.ingestCancel = context.WithCancel(context.Background())
	a.startIngestSweep(a.ingestCtx)
	// The idle reflection-nudge sweep (REFLECTION NUDGE — a stamp whose
	// user never returns within the deadline is delivered anyway).
	// Shares the ingest sweep's lifecycle: both are periodic background
	// passes, and Close's cancel covers both.
	a.startReflectionSweep(a.ingestCtx)
	// The deferred archive KV-cache purge (archiving stamps only; the
	// sweep deletes caches that have stayed archived past the grace
	// period). Same lifecycle as the other sweeps.
	a.startArchiveKVCacheSweep(a.ingestCtx)
	// Pre-emptive prefix-seed pass for llama providers (scheduler jobs
	// per pool, never blocking startup), re-run periodically to catch
	// drift that has no trigger (profile edits, tool-surface changes).
	a.RequestSeedPass()
	a.startSeedPassLoop(a.ingestCtx)
	// The provider health monitor (PROVIDER HEALTH — the periodic Models()
	// probe pass; the live-call marks come from the turn loop). OPT-IN via
	// WithHealthProbe (the server's wiring enables it; hand-built test
	// agents keep their fake endpoints out of the probe). Same lifecycle
	// as the sweeps: Close's cancel stops it.
	if a.healthProbeEnabled {
		a.startHealthProbe(a.ingestCtx)
	}
	return a, nil
}

// WithHealthProbe enables the provider health monitor (PROVIDER HEALTH —
// the periodic Models() probe pass; the passive live-call marks + the
// routing/fallback health gates work without it). The server's wiring
// enables it; tests that build an Agent by hand run without the probe.
func WithHealthProbe() Option {
	return func(a *Agent) { a.healthProbeEnabled = true }
}

// webSearchState returns the live web_search settings (read fresh under
// cfgMu, the npCfg pattern): an admin save applies from the next tool call
// / turn, no restart. The zero value (the flat-v1 default for pre-existing
// configs with no [tools] section) = disabled = the tool is not offered.
func (a *Agent) webSearchState() config.WebSearch {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	return a.cfg.Tools.WebSearch
}

// geoState returns the live geo settings (the npCfg pattern, same as
// webSearchState): an admin save applies from the next tool call / turn,
// no restart. The zero value = disabled = none of the four geo tools is
// offered.
func (a *Agent) geoState() config.Geo {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	return a.cfg.Tools.Geo
}

// quotaCounter returns the persisted quota ledger (nil = not wired — the
// provider then counts in-memory).
func (a *Agent) quotaCounter() geo.QuotaCounter {
	return a.quotaLedger
}

// SetQuotaCounter wires the persisted tool-quota ledger (the server's
// server.db — the S2 rows) into the geo tools: the fail-closed paid-tier
// boundary must survive a restart. Set once at boot, the other server hooks' pattern.
func (a *Agent) SetQuotaCounter(c geo.QuotaCounter) {
	a.quotaLedger = c
}

// wireTools builds ONE turn's wire tool list from the registry: web_search
// is FILTERED OUT while the live config has it disabled/unconfigured (a
// turn never offers a tool it can't use — the model then has no reason to
// call it, and the description note below tells it how to search anyway),
// advance_task is filtered out of every NON-task conversation (it can only
// report the outcome of the task the conversation is working — one offered
// in a chat conversation could only be refused), image_analyze is filtered
// out while the live config has no vision-capable aux model (the same
// live-config pattern as web_search — see imagetools.go), image_generate /
// image_edit while the live config has no matching image aux (see
// imagegen.go), and the
// web_browser description carries a per-turn SEARCH note matching the
// web_search state (prefer web_search when it is on the wire; when it is
// not, search-engine tabs: the agent uses web_browser to
// search). The registry entries are untouched — the wire copies carry the
// note (Wire() returns fresh copies each turn).
func (a *Agent) wireTools(us *store.UserStore, conv *store.Conversation, handle string) []provider.Tool {
	wsOn := a.webSearchState().Configured()
	visionOn := a.HasVisionAux()
	imageGenOn := a.HasImageGenAux()
	imageEditOn := a.HasImageEditAux()
	// devices (the BEVIN NODE design): offered only while the bridge is
	// installed AND the user has a paired device — same live-state
	// pattern as the other filters (pairing/removing a device applies
	// from the next turn).
	nodesOn := a.nodeOffered(handle)
	// geo: the four geo tools are offered PER TOOL, per the live
	// provider's capabilities (a nominatim server offers geocode +
	// reverse_geocode only — no POI search, no routing). The provider is
	// a pure struct (no I/O at construction), so building it here per
	// turn is the live-config discipline of the other filters.
	geoCaps := a.geoCapabilities()
	mailOn := a.agentMailState().Configured()
	list := a.tools.Wire()
	var ownerTaskID *string
	curationConv := false
	reviewConv := false
	if conv != nil {
		ownerTaskID = conv.OwnerTaskID
		// set_profile is the curation task's sole-writer surface: offered
		// ONLY in the curation task's own conversation (one store lookup,
		// and only in task conversations — the common case is one nil).
		// The security review's conversation keys off the SAME lookup
		//: its tool surface is the
		// read-only whitelist below — the hijack-worst-case property
		// (a hijacked reviewer cannot act, cannot exfiltrate).
		if ownerTaskID != nil && us != nil {
			if t, err := us.GetTask(*ownerTaskID); err == nil {
				if t.Title == CurationTaskTitle {
					curationConv = true
				}
				if t.Title == SecurityReviewTaskTitle {
					reviewConv = true
				}
			}
		}
	}
	filtered := make([]provider.Tool, 0, len(list))
	for _, t := range list {
		// The security review: the
		// WHITELIST runs first and is absolute — everything else in
		// the surface is out (the default for a security control is
		// OUT, unlike the one-tool curation addition below).
		if reviewConv && !reviewToolWhitelist[t.Name] {
			continue
		}
		if !wsOn && t.Name == "web_search" {
			continue
		}
		if !visionOn && (t.Name == "image_analyze" || t.Name == "image_regions") {
			continue
		}
		if !imageGenOn && t.Name == "image_generate" {
			continue
		}
		if !imageEditOn && t.Name == "image_edit" {
			continue
		}
		if isGeoToolName(t.Name) && (geoCaps == nil || !geoCaps[t.Name]) {
			continue
		}
		// send_agent_mail (agent mail stage 2): offered only while the
		// live config has an agent-mail provider configured — same
		// live-config pattern as web_search / image_analyze (an admin
		// save applies from the next turn, no restart).
		if !mailOn && t.Name == "send_agent_mail" {
			continue
		}
		// The device tools (devicetools.go): offered only while the user
		// has a paired device (the filter above).
		if !nodesOn && deviceToolNames[t.Name] {
			continue
		}
		if ownerTaskID == nil && t.Name == "advance_task" {
			continue
		}
		if !curationConv && t.Name == "set_profile" {
			continue
		}
		if !curationConv && t.Name == "facet_propose" {
			continue
		}
		// The pty split: interactive_exec
		// is the USER agent's task-spawner — a task conversation must
		// not nest another task (v1). The env_pty_* tools are the TASK
		// agent's session surface — the user's live turn never drives a
		// pty in-turn (that is what interactive_exec's background task is
		// for).
		if ownerTaskID != nil && t.Name == "interactive_exec" {
			continue
		}
		if ownerTaskID == nil && isPtyTool(t.Name) {
			continue
		}
		// The cron tools: the
		// USER agent's scheduling surface. A job's substrate run does
		// WORK (it is a job executing) — it does not manage the
		// schedule (no nesting, the same principle that keeps
		// interactive_exec out of task conversations). Job
		// create/update/run/pause/delete happen in the user's chat.
		// The security review's conversation is the exception for the READ-ONLY cron tools:
		// listing the jobs + their hook sources is audit MATERIAL
		// (the checklist's job review) — and the whitelist carries
		// no cron write tool, so the no-nesting principle holds.
		if ownerTaskID != nil && isCronTool(t.Name) && !(reviewConv && reviewToolWhitelist[t.Name]) {
			continue
		}
		filtered = append(filtered, t)
	}
	list = filtered
	for i := range list {
		if list[i].Name == "web_browser" {
			list[i].Description = webBrowserWireDescription(wsOn)
		}
	}
	return list
}

// isGeoToolName gates the wire filter for the geo tools (the names live
// in internal/geo's constants; the agent mirrors them here the way
// isPtyTool does).
func isGeoToolName(name string) bool {
	switch name {
	case geo.ToolGeocode, geo.ToolReverse, geo.ToolNearbyPlaces, geo.ToolRoute:
		return true
	}
	return false
}

// isCronTool gates the wire filter for the cron tools (the cron_*
// prefix is the naming convention the tools own — see crontools.go).
func isCronTool(name string) bool {
	return strings.HasPrefix(name, "cron_")
}

// geoCapabilities is the live geo provider's capability set — nil when
// geo is off (disabled, unconfigured, or an unknown provider name), in
// which case the wire offers none of the four geo tools.
func (a *Agent) geoCapabilities() map[string]bool {
	cfg := a.geoState()
	if !cfg.Configured() {
		return nil
	}
	p, err := geo.New(cfg.Provider, geo.Config{APIKey: cfg.APIKey, BaseURL: cfg.BaseURL})
	if err != nil {
		return nil
	}
	return p.Capabilities()
}

// buildVectorIndex assembles the conversation vector index from the config
// (the local llama-server embedder + the Qdrant sidecar endpoint). It is nil
// when either is absent — vector search is simply off, not an error.
func (a *Agent) buildVectorIndex(cfg *config.ServerConfig) *vectorIndex {
	if cfg.Embedder.BaseURL == "" || cfg.Embedder.ModelID == "" || cfg.Sidecars.Qdrant == "" {
		return nil
	}
	emb := provider.NewLlama(cfg.Embedder.BaseURL, cfg.Embedder.APIKey)
	return newVectorIndex(emb, cfg.Embedder.ModelID, qdrant.New(cfg.Sidecars.Qdrant))
}

// vectorIndex returns the current index (nil when not configured).
func (a *Agent) vectorIndex() *vectorIndex {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.vec
}

// DefaultModelID returns the default (first available) model ID.
func (a *Agent) DefaultModelID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.defaultModel
}

// modelAPIName maps an internal model ID to the provider-side model name the
// wire request must carry. The internal ID is a derived slug (see
// config.ModelIDSlug) — safe to store and reference, but NOT the name the
// upstream API knows: a model whose upstream name contains /.: _ or
// uppercase (e.g. "unsloth/Qwen3.8-27B-GGUF:UD-IQ3_S") slugifies to something
// the provider rejects with "model not found". Every provider call goes
// through this mapping; an unknown ID maps to itself so the provider error
// still names the unknown model.
func (a *Agent) modelAPIName(internalID string) string {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	for _, m := range a.cfg.Models {
		if m.ID == internalID {
			return m.ModelID
		}
	}
	return internalID
}

// modelBaseURL returns the provider base URL of a catalog entry (the
// endpoint a queue-migrated turn runs on) — "" when the ID is no longer in
// the config (a removed model; the turn runs on its home).
func (a *Agent) modelBaseURL(internalID string) string {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	for _, m := range a.cfg.Models {
		if m.ID == internalID {
			return m.BaseURL
		}
	}
	return ""
}

// providerFor returns the provider for a model ID (admin-enabled; auto-disabled
// models keep their provider so in-flight conversations can still attempt +
// re-enable them).
func (a *Agent) providerFor(modelID string) (provider.Provider, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.providers[modelID]
	return p, ok
}

// profileFor resolves a model's MODEL PROFILE (its harness behavior bundle —
// what it gets back of its own reasoning, how its context is framed and
// compacted, how its prompt size is estimated) from live config: the model's
// assigned profile name -> the registry (internal/profile). A profile
// reassignment applies to the model's NEXT turn without a restart (same
// liveness as slot edits). Config validation guarantees the name is known
// (a blank self-heals to general at load/save; a set unknown name fails the
// config load loudly), so the fallback is defensive only — a turn must not
// crash on a config anomaly.
func (a *Agent) profileFor(modelID string) profile.Profile {
	a.cfgMu.Lock()
	name := ""
	for _, m := range a.cfg.Models {
		if m.ID == modelID {
			name = m.Profile
			break
		}
	}
	a.cfgMu.Unlock()
	if name == "" {
		return profile.Default()
	}
	if p, err := profile.Get(name); err == nil {
		return p
	}
	return profile.Default()
}

// ReasoningEffortsFor returns the model's profile's supported reasoning-effort
// levels — the per-conversation control's option list for that model (the
// chat UI populates its dropdown from it; an EMPTY slice means the model
// takes no explicit effort, and the UI hides the control). The argument is a
// model REFERENCE (a display name or a concrete model ID) — it resolves to
// the concrete provider first (a display name takes the least-loaded; all
// providers of a display name share the model's profile, so the efforts are
// the same regardless of which provider it lands on). The live-config
// resolution is the same as profileFor: a profile reassignment applies from
// the next read, no restart.
func (a *Agent) ReasoningEffortsFor(ref string) []string {
	resolved, ok := a.resolveModelRef(ref)
	if !ok {
		return []string{}
	}
	efforts := a.profileFor(resolved).ReasoningEfforts
	if efforts == nil {
		return []string{}
	}
	return efforts
}

// Reload swaps in a freshly saved config (the admin edit wizard's finalize):
// the model set, slot counts, and provider endpoints update in place — the
// running agent does not need a restart. The per-user stores are untouched,
// and every model pool is poked so queued jobs see the new slot counts
// immediately. It fails (leaving the agent on the old config) when the new
// config has no enabled model.
func (a *Agent) Reload(cfg *config.ServerConfig) error {
	// The aux pool ids track the live model set (a main model added or
	// removed changes which pool an aux joins) — re-derive before the swap
	// so the pokes below reach the right pools.
	config.AssignAuxPoolIDs(cfg)
	providers := map[string]provider.Provider{}
	defaultModel := ""
	for _, m := range cfg.Models {
		if !m.Enabled {
			continue
		}
		p, err := provider.New(m.Provider, m.BaseURL, m.APIKey)
		if err != nil {
			return fmt.Errorf("model %s: %w", m.ID, err)
		}
		providers[m.ID] = p
		if m.Available() && defaultModel == "" {
			defaultModel = m.ID
		}
	}
	if len(providers) == 0 {
		return fmt.Errorf("no enabled models configured")
	}
	a.cfgMu.Lock()
	a.cfg = cfg
	a.cfgMu.Unlock()
	a.mu.Lock()
	a.providers = providers
	a.defaultModel = defaultModel
	a.vec = a.buildVectorIndex(cfg)
	a.mu.Unlock()
	// Every pool that may have changed capacity: the main models' + the aux
	// pools (an aux slot edit, or an aux joining/leaving a main model's pool
	// as the catalog changes, must reach the scheduler live). A pool id only
	// ever gets poked once (a shared aux reuses the main's id).
	poked := map[string]bool{}
	for _, m := range cfg.Models {
		if !poked[m.ID] {
			a.sched.Poke(m.ID)
			poked[m.ID] = true
		}
	}
	for _, x := range cfg.Aux {
		if x.PoolID != "" && !poked[x.PoolID] {
			a.sched.Poke(x.PoolID)
			poked[x.PoolID] = true
		}
	}
	// A config change can alter the llama set or the tool surface:
	// re-run the prefix-seed pass (supersedes any in-flight pass).
	a.RequestSeedPass()
	return nil
}

// SetDiskFrozen wires the disk-cap frozen check into the scheduler: a user
// over their disk cap has their queued work deferred (kept in the queue)
// until they're back under the cap. The host (the server's disk monitor)
// installs this. Nil-safe: passing nil defers no one.
func (a *Agent) SetDiskFrozen(f func(handle string) bool) {
	a.sched.SetFrozen(f)
}

// SetContainerBackend wires a resolver for the LIVE container backend into
// the file tools (edit_file operates INSIDE the user's container — the
// container is the shared medium between the user's parallel
// conversations). The resolver is called on every use: the backend is
// (re)built on config save, and the file tools must always reach the live
// one.
func (a *Agent) SetContainerBackend(resolve func() sandbox.Backend) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	a.containerBk = resolve
}

// Option configures an Agent at construction, BEFORE the boot built-ins sync
// + catch-up tick run (the end of New). Use it for anything the boot pass
// must see (the role lookup for the admin curation exclusion).
type Option func(*Agent)

// WithRoleLookup wires the handle→role resolver before the boot built-ins
// sync: the curation built-ins are per-user, but admin does not participate
// as a regular user, and the exclusion needs the role at sync time — before
// the boot catch-up tick can fire a curation task. The server also keeps
// calling SetUserRoleLookup after New (idempotent — same field) for the live
// env-gate reads.
func WithRoleLookup(f func(handle string) string) Option {
	return func(a *Agent) { a.userRole = f }
}

// WithVault wires the server-side vault surface: the vault tools' service + the exec substitution
// seam's resolver. Nil (the default — a server without a vault key) =
// the tools answer "unavailable" and exec runs commands as-is (an
// unresolved @vault:NAME stays the literal text, loudly).
func WithVault(svc VaultService) Option {
	return func(a *Agent) { a.vaultSvc = svc }
}

// SetUserRoleLookup wires the handle→role resolver (the server's user
// table) into the environment gate — see the userRole field.
func (a *Agent) SetUserRoleLookup(f func(handle string) string) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	a.userRole = f
}

// envDenied reports whether the handle may not have an execution
// environment: the admin does not participate as a regular user (the
// sandbox HTTP API's rule, mirrored into the agent tools — a cron or
// agent turn for the admin must never auto-create the admin container).
func (a *Agent) envDenied(handle string) bool {
	a.cfgMu.Lock()
	f := a.userRole
	a.cfgMu.Unlock()
	return f != nil && f(handle) == "admin"
}

// containerBackend resolves the live container backend (nil = unavailable).
func (a *Agent) containerBackend() sandbox.Backend {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if a.containerBk == nil {
		return nil
	}
	return a.containerBk()
}

// SetDiskRecheck wires the immediate post-delete disk re-check (the
// server's workspace-delete endpoint's hook; the agent's workspace_delete
// tool rides it too). Nil-safe: passing nil defers the re-check to the
// next monitor walk.
func (a *Agent) SetDiskRecheck(f func(handle string)) {
	a.diskRecheck = f
}

// recheckDiskUsage runs the wired post-delete re-check (nil-safe).
func (a *Agent) recheckDiskUsage(handle string) {
	if a.diskRecheck != nil {
		a.diskRecheck(handle)
	}
}

// diskIsFrozen reports whether the user is over their disk cap (the same
// check the scheduler defers on — file writes refuse while frozen).
func (a *Agent) diskIsFrozen(handle string) bool {
	return a.sched.Frozen(handle)
}

// PokeAll re-dispatches every model pool — used when a user unfreezes (their
// deferred queued work can now run in any pool it's queued in).
func (a *Agent) PokeAll() {
	a.sched.PokeAll()
}

// Models returns the available models (admin-enabled and not auto-disabled) for
// the user UI.
func (a *Agent) Models() []config.Model {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	out := make([]config.Model, 0, len(a.cfg.Models))
	for _, m := range a.cfg.Models {
		if m.Available() {
			out = append(out, m)
		}
	}
	return out
}

// AllModels returns a copy of every configured model (with their Enabled +
// AutoDisabled states), for the admin UI.
func (a *Agent) AllModels() []config.Model {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	out := make([]config.Model, len(a.cfg.Models))
	copy(out, a.cfg.Models)
	return out
}

// DisplayModel is one row of the user's model picker: a DISPLAY NAME (the
// stable user-facing model identity — the picker's key) + the POOLED
// execution-slot count (the sum of the slots of every available provider
// serving that display name — adding a provider adds to the display model's
// pool) + the representative context/scores/effort (from the first provider
// in catalog order). The concrete provider a conversation actually lands on
// is chosen at selection time (the least-loaded — see resolveModelRef) and
// is an internal detail; the picker shows the display model, not the
// providers.
type DisplayModel struct {
	ID               string   `json:"id"`
	DisplayName      string   `json:"display_name"`
	MaxContext       int      `json:"max_context"`
	Slots            int      `json:"slots"`
	Reasoning        int      `json:"reasoning"`
	Knowledge        int      `json:"knowledge"`
	Speed            int      `json:"speed"`
	ReasoningEfforts []string `json:"reasoning_efforts"`
}

// DisplayModels returns the user's model-picker rows: one per DISPLAY NAME
// (deduped — a display name maps one-to-many to model providers, and the
// picker surfaces each display name once), with the pooled slot count (the
// sum of the slots of every available provider serving it) + the
// representative context/scores/effort (from the first provider in catalog
// order).
func (a *Agent) DisplayModels() []DisplayModel {
	models := a.Models() // available (concrete) models, catalog order
	type group struct {
		repID string // the representative provider's concrete model ID (first in catalog order)
		slots int    // the pooled slot count
	}
	order := []string{}
	groups := map[string]*group{}
	for _, m := range models {
		g, ok := groups[m.DisplayName]
		if !ok {
			g = &group{repID: m.ID}
			groups[m.DisplayName] = g
			order = append(order, m.DisplayName)
		}
		slots := m.Slots
		if slots < 1 {
			slots = 1
		}
		g.slots += slots
	}
	out := make([]DisplayModel, 0, len(order))
	for _, dn := range order {
		g := groups[dn]
		var rep config.Model
		found := false
		for _, m := range models {
			if m.ID == g.repID {
				rep = m
				found = true
				break
			}
		}
		if !found {
			continue
		}
		out = append(out, DisplayModel{
			ID:               dn,
			DisplayName:      dn,
			MaxContext:       rep.MaxContext,
			Slots:            g.slots,
			Reasoning:        rep.Metadata.Reasoning,
			Knowledge:        rep.Metadata.Knowledge,
			Speed:            rep.Metadata.Speed,
			ReasoningEfforts: a.ReasoningEffortsFor(g.repID),
		})
	}
	return out
}

// isAutoDisabled reports whether the model is currently auto-disabled.
func (a *Agent) isAutoDisabled(modelID string) bool {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	for _, m := range a.cfg.Models {
		if m.ID == modelID {
			return m.AutoDisabled
		}
	}
	return false
}

// SetModelAutoDisabled sets a model's auto-disable state + persists the config.
// It is independent of the admin's Enabled flag, and only rewrites disk when the
// state actually changes.
func (a *Agent) SetModelAutoDisabled(modelID string, disabled bool) {
	a.cfgMu.Lock()
	changed := false
	for i := range a.cfg.Models {
		if a.cfg.Models[i].ID == modelID {
			if a.cfg.Models[i].AutoDisabled != disabled {
				a.cfg.Models[i].AutoDisabled = disabled
				changed = true
			}
			break
		}
	}
	a.cfgMu.Unlock()
	if !changed {
		return
	}
	if err := config.Save(a.dataDir, a.cfg); err != nil {
		log.Printf("auto-disable: failed to persist config for model %s: %v", modelID, err)
	}
	if !disabled {
		// Re-enabled: the pool is routable again for selection —
		// re-dispatch it. AFTER the unlock (the scheduler's closures hold
		// the scheduler lock, then the cfg lock — never the reverse).
		a.sched.Poke(modelID)
	}
}

// isModelUnavailable reports whether a provider error means the requested model
// is not available (deleted/renamed upstream), as opposed to a transient
// failure (rate limit, timeout, network). It inspects the provider's error
// format: "<provider>: <status>: <body>".
func isModelUnavailable(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "does not exist") ||
		strings.Contains(lower, "model not found") ||
		strings.Contains(lower, "unknown model") ||
		strings.Contains(lower, "no such model") ||
		(strings.Contains(lower, "404") && strings.Contains(lower, "model"))
}

// isContextOverflow reports whether a provider error means the prompt exceeded
// the model's context (as opposed to a transient failure or an unavailable
// model). It inspects the provider's error string — "<provider>: <status>:
// <body>" — for the phrases each backend actually emits:
//
// - llama.cpp: "input (N tokens) is larger than the max context size (M
// tokens)" / "request (N tokens) exceeds the available context size (M
// tokens)" (ERROR_TYPE_EXCEED_CONTEXT_SIZE), and "context size exceeded"
// on older builds.
// - OpenAI-compatible: "maximum context length".
// - Anthropic: "prompt is too long" / "too many tokens".
//
// A false positive is harmless (at most one extra forced compaction + one
// retry), so the match is deliberately broad.
func isContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	phrases := []string{
		"larger than the max context size",   // llama.cpp
		"exceeds the available context size", // llama.cpp
		"context size exceeded",              // llama.cpp (older)
		"maximum context length",             // OpenAI-compatible
		"prompt is too long",                 // Anthropic
		"too many tokens",                    // Anthropic / generic
		"context length exceeded",
		"context overflow",
		"n_ctx", // llama.cpp (any message naming the limit)
	}
	for _, p := range phrases {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

// providerStatusRe matches the status line of the providers' shared error
// format ("<provider>: <status>: <body>", the resp.Status — "500 Internal
// Server Error"): the provider name (no spaces — the config's names are
// slugs), a colon, the numeric status.
var providerStatusRe = regexp.MustCompile(`^\S+: (\d{3}) `)

// isServerError reports whether a provider error carries a 5xx status:
// the provider's own failure to process the REQUEST (a malformed
// tool-call payload the template/encoder rejects 500s the whole call),
// as opposed to a 4xx validation answer to a well-formed request or a
// transient network failure (no status at all). It parses the status
// out of the providers' shared error format — "<provider>: <status>:
// <body>" (resp.Status, "500 Internal Server Error") — not a phrase
// search (a body could contain a number that is not a status). A false
// negative degrades to the plain error path (the failure marker + the
// turn's error — today's behavior); a false positive is impossible
// (only the format's status field is read).
func isServerError(err error) bool {
	if err == nil {
		return false
	}
	m := providerStatusRe.FindStringSubmatch(err.Error())
	if m == nil {
		return false
	}
	code, _ := strconv.Atoi(m[1])
	return code >= 500 && code <= 599
}

// Close closes all open per-user stores and kills every launched per-user
// browser (the server-shutdown cleanup trigger — a browser child must not
// outlive the server).
func (a *Agent) Close() {
	if a.ingestCancel != nil {
		a.ingestCancel() // stop the file-ingest sweep BEFORE the stores close
	}
	if a.crons != nil {
		a.crons.stop() // stop the tick loop BEFORE closing the stores
	}
	if a.browserMgr != nil {
		a.closeBrowserFlows(flowStatusClosed) // resolve pending flows (their blocked tools return)
		a.browserMgr.Close()
	}
	a.closeVaultFlows(flowStatusClosed) // resolve pending vault cards (same rule)
	a.waitBackground(30 * time.Second)  // let background work (a turn, a wake, a task run) land before the stores close
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, us := range a.users {
		_ = us.Close()
	}
	a.users = map[string]*store.UserStore{}
}

func (a *Agent) userStore(handle string) (*store.UserStore, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if us, ok := a.users[handle]; ok {
		return us, nil
	}
	us, err := store.OpenUser(filepath.Join(a.dataDir, "users", handle))
	if err != nil {
		return nil, err
	}
	// The multi-device nudge rides on the store's own lifecycle hook: every
	// AppendMessage on this user's store — from ANY layer or future call
	// site — fires NotifyMessage (the server wires it to the event hub).
	// The handle is captured per store, so concurrent turns on different
	// users (and parallel turns on this user) each nudge the right tabs.
	us.AfterAppend = func(convID string, seq int) {
		if a.NotifyMessage != nil {
			a.NotifyMessage(handle, convID, seq)
		}
	}
	us.AfterDelete = func(convID string, seq int) {
		if a.NotifyMessageDeleted != nil {
			a.NotifyMessageDeleted(handle, convID, seq)
		} else if a.NotifyMessage != nil {
			a.NotifyMessage(handle, convID, seq)
		}
	}
	a.users[handle] = us
	// The cron built-ins sync into a store on FIRST open (boot's
	// syncBuiltins covers the users that exist already; this covers a
	// user created mid-session — no restart for the built-ins).
	if a.crons != nil {
		a.crons.syncBuiltinsFor(handle, us)
	}
	return us, nil
}

// UserStoreFor returns the user's per-user store (the same cached
// connection the agent uses — so server handlers that touch the user's
// data see it through one pool).
func (a *Agent) UserStoreFor(handle string) (*store.UserStore, error) {
	return a.userStore(handle)
}

// NewConversationModel resolves the model REFERENCE a brand-new conversation
// for the user takes when the request does not pin one: their per-user
// default from agent.toml (set in first-time onboarding — a DISPLAY NAME,
// since the picker is keyed by display name) while it still resolves to an
// available model, else the server default's display name ("" when no model
// is available at all). It returns a display name so the client's
// new-conversation preview (which mirrors it by matching /api/me's
// default_model_id against the deduped /api/models rows' ids) agrees. The
// create endpoint and the preview MUST agree — this is the single source of
// truth for the resolution; the concrete provider is chosen when the
// reference is resolved (newUserConversation → resolveModelRef).
func (a *Agent) NewConversationModel(handle string) string {
	if ac, err := config.LoadAgent(filepath.Join(a.dataDir, "users", handle)); err == nil && ac.DefaultModelID != "" {
		if resolved, ok := a.resolveModelRef(ac.DefaultModelID); ok {
			return a.displayNameFor(resolved)
		}
	}
	return a.DefaultModelDisplayName()
}

// newUserConversation creates a conversation with modelID + an optional
// reasoning effort, the frozen system prompt set at creation. modelID "" =
// the user's preferred model (NewConversationModel, a display name); a
// pinned modelID is a model reference (a display name OR a concrete model
// ID). The reference is RESOLVED to a concrete model ID (a display name
// takes the least-loaded available provider that serves it — the execution
// pool; a concrete id keeps itself), and the conversation KEEPS that
// concrete id (a stable provider — its KV cache is preserved across the
// conversation's turns). effort "" = the model's profile default; a pinned
// effort must be one of the model's profile levels.
func (a *Agent) newUserConversation(us *store.UserStore, handle, title, modelID, effort string) (*store.Conversation, error) {
	core := store.CoreSnapshot()
	return a.newUserConversationWithPersona(us, handle, title, modelID, effort, &core)
}

func (a *Agent) newUserConversationWithPersona(us *store.UserStore, handle, title, modelID, effort string, snap *store.PersonaSnapshot) (*store.Conversation, error) {
	if modelID == "" {
		modelID = a.NewConversationModel(handle)
	}
	resolved, ok := a.resolveModelRef(modelID)
	if !ok || resolved == "" {
		return nil, fmt.Errorf("model %s is not available", modelID)
	}
	modelID = resolved
	if effort != "" {
		supported := false
		for _, e := range a.ReasoningEffortsFor(modelID) {
			if e == effort {
				supported = true
				break
			}
		}
		if !supported {
			return nil, fmt.Errorf("unsupported reasoning effort %q for this model (supported: %s)", effort, strings.Join(a.ReasoningEffortsFor(modelID), ", "))
		}
	}
	if title == "" {
		title = "New conversation"
	}
	c, err := us.CreateConversationWithPersona(title, modelID, snap)
	if err != nil {
		return nil, err
	}
	// The stored-state invariant: a conversation is born attached —
	// the harness workspace when no pick was made (the caller that
	// carries a pick, server createConversation, overwrites it).
	if def, err := attachHarnessDefault(us, c.ID); err != nil {
		return nil, err
	} else {
		c.WorkspaceID = def
	}
	// Freeze the system prompt at conversation start — the compaction path
	// re-bakes it (summarize.go), so a deployed base-prompt change reaches
	// old conversations at their next compaction.
	if err := bakeFrozenPrompt(us, c); err != nil {
		return nil, err
	}
	if effort != "" {
		if err := us.SetConversationReasoningEffort(c.ID, effort); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// CreateConversation creates a fresh conversation (the chat's "new
// conversation" + first message — the conversation row exists only from the
// first send onward): title + optional model + optional reasoning effort
// ("" = the user's preferred / server default + the profile default).
// Returns the new conversation id.
func (a *Agent) CreateConversation(ctx context.Context, handle, title, modelID, effort string) (string, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return "", err
	}
	c, err := a.newUserConversation(us, handle, title, modelID, effort)
	if err != nil {
		return "", err
	}
	return c.ID, nil
}

// threadTitle derives a thread's list label from its origin row's content
// ("title = the first ~40 chars of the origin"): newlines flattened (the label is one line in the history
// panel), trimmed, and cut at a rune boundary — 40 runes + an ellipsis.
func threadTitle(originContent string) string {
	flat := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '	' {
			return ' '
		}
		return r
	}, originContent)
	flat = strings.TrimSpace(flat)
	if flat == "" {
		return "Thread"
	}
	if len(flat) <= 40 {
		return flat
	}
	return strings.TrimSpace(flat[:40]) + "…"
}

// ForkThread forks a thread off the parent's message row: the copied prefix (ALL of the parent's rows
// up to and including the origin — compaction markers, checkins, tool
// rows), the copied rows' tool calls + attachments, the inherited model /
// effort / workspace / skill set, a FRESH frozen system prompt (the profile
// section may have moved since the parent's last bake — same bake as a new
// conversation), and a fresh context state (no usage, no nudge tracker,
// no KV holder). It returns the forked conversation + the origin row's seq
// (the pane's split point). The fork is ONE transaction — a failure leaves
// the parent untouched and no partial thread.
//
// Refusals (store-layer, mapped by the API): store.ErrNotFound (no parent
// or no such row in it), store.ErrThreadOrigin (the row is not threadable
// — a compaction marker / checkin / card row), store.ErrThreadNesting (the
// parent is itself a thread), store.ErrThreadTaskConversation (the parent
// is a job run's transcript).
//
// The fork runs NO model call: the copied prefix compacts at the thread's
// FIRST USER MESSAGE — the turn's pre-compact gate FORCES the fold for
// that one turn (over or under budget: the thread starts from lean
// context by design), running the context checkpoint before the first
// reply call so the first reply runs from lean (summary + verbatim
// tail) context. The fold runs on the parent's model that holds its
// warm prefix cache (its KV holder pool when the parent was
// re-routed, else its pin), even when the fork pins a different
// selected model; the first reply then starts on the selected
// model. The fold's "nothing older to fold" guard still
// applies: a prefix at or below the profile's verbatim tail
// (KeepLastMessages) is already lean and compacts nothing.
func (a *Agent) ForkThread(ctx context.Context, handle, parentID string, originMessageID int64, modelRef, effort string) (*store.Conversation, int, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, 0, err
	}
	origin, err := us.GetMessage(originMessageID)
	if err != nil {
		return nil, 0, err
	}
	// Persona-filtered bake under the PARENT's frozen snapshot: the
	// thread inherits the parent's persona (ForkConversation copies
	// it), so its fresh prompt must be filtered the same way.
	parent, err := us.GetConversation(parentID)
	if err != nil {
		return nil, 0, err
	}
	snap := parent.Snapshot()
	ptxt, err := us.ProfileTextForSnapshot(snap)
	if err != nil {
		return nil, 0, err
	}
	// The pane's pre-create model pick (a display name or a concrete
	// model ID): resolved to a concrete model ID like every other model
	// write (a display name takes the least-loaded available provider).
	// The thread has no KV-cache holder of its own — the plain rule.
	modelID := ""
	if modelRef != "" {
		resolved, ok := a.resolveModelRefTracked(modelRef, "")
		if !ok {
			return nil, 0, fmt.Errorf("model not available")
		}
		modelID = resolved
	}
	forked, originSeq, err := us.ForkConversation(parentID, originMessageID, threadTitle(origin.Content), prompt.SystemPromptWithPersona(ptxt, snap.Style, snap.Autonomy), modelID, effort)
	if err != nil {
		return nil, 0, err
	}
	// The fork inherits the parent's pointer; a legacy parent still
	// carrying "" would propagate the empty state, so attach the
	// default to the child instead.
	if forked.WorkspaceID == "" {
		if def, aerr := attachHarnessDefault(us, forked.ID); aerr != nil {
			return nil, 0, aerr
		} else {
			forked.WorkspaceID = def
		}
	}
	return forked, originSeq, nil
}

// EnsureConversation returns a conversation id, creating it (with the
// user's default active model) when convID is empty.
func (a *Agent) EnsureConversation(ctx context.Context, handle, convID, title string) (string, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return "", err
	}
	if convID == "" {
		c, err := a.newUserConversation(us, handle, title, "", "")
		if err != nil {
			return "", err
		}
		return c.ID, nil
	}
	if _, err := us.GetConversation(convID); err != nil {
		return "", err
	}
	return convID, nil
}

const onboardingTitle = "Meet Bevin"

// OnboardingState reports the user's explicit onboarding state (the
// user_state rows in their store — the source of truth; the agent.toml flag
// is legacy, backfilled on first read after an upgrade). complete=false:
// never onboarded. convID: the seeded conversation's id — "" when the flow
// is complete but the conversation no longer exists (the user deleted it;
// it is deliberately NOT re-seeded, the state is the truth).
func (a *Agent) OnboardingState(handle string) (complete bool, convID string, err error) {
	us, err := a.userStore(handle)
	if err != nil {
		return false, "", err
	}
	done, ok, err := us.GetUserState(store.UserStateKeyOnboardingDone)
	if err != nil {
		return false, "", err
	}
	if !ok || done != "1" {
		return false, "", nil
	}
	id, _, err := us.GetUserState(store.UserStateKeyOnboardingConv)
	if err != nil {
		return true, "", err
	}
	return true, id, nil
}

// MarkOnboarded records onboarding completion in the user's store (both
// state rows — the conv id first, the done flag last, so a crash between
// the two leaves the user NOT complete: the next attempt recovers via the
// title lookup in Onboard). convID may be "" (a legacy backfill with no
// findable conversation).
func (a *Agent) MarkOnboarded(handle, convID string) error {
	us, err := a.userStore(handle)
	if err != nil {
		return err
	}
	if err := us.SetUserState(store.UserStateKeyOnboardingConv, convID); err != nil {
		return err
	}
	return us.SetUserState(store.UserStateKeyOnboardingDone, "1")
}

// Onboard completes the user's first-time "Meet Bevin" flow — IDEMPOTENT,
// keyed on the explicit user_state row, never on the conversation's
// existence:
//
// - complete → returns the seeded conversation's id ("" when the user
// deleted it — no re-seed; the flow is done).
// - incomplete → seeds the conversation (chosen default model, standard
// frozen system prompt, ONE welcome message) and records completion;
// a crashed prior attempt is ADOPTED (title lookup — best-effort
// recovery, the state row is the idempotency key) and completed
// instead of duplicating.
//
// The onboarding content lives in the message, never the prompt, so the
// conversation stays a normal conversation forever. modelID was validated
// by the caller (a model reference — a display name or a concrete model
// ID); it is resolved to a concrete model ID (a display name takes the
// least-loaded available provider that serves it), falling back to the
// server default.
func (a *Agent) Onboard(ctx context.Context, handle, modelID, welcome string) (string, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return "", err
	}
	if done, ok, err := us.GetUserState(store.UserStateKeyOnboardingDone); err != nil {
		return "", err
	} else if ok && done == "1" {
		// Complete: the stored conv id is the answer. It may be gone (the
		// user deleted the conversation — stay complete, don't re-seed).
		stored, _, err := us.GetUserState(store.UserStateKeyOnboardingConv)
		if err != nil {
			return "", err
		}
		if stored != "" {
			if _, err := us.GetConversation(stored); err == nil {
				return stored, nil
			}
		}
		return "", nil
	}
	// Recovery: a prior attempt may have seeded the conversation and died
	// before recording completion (the title lookup is best-effort
	// recovery here — NOT the idempotency key).
	if conv, err := us.FindConversationByTitle(onboardingTitle); err == nil {
		// A pre-invariant adoption still carrying "" attaches now.
		if conv.WorkspaceID == "" {
			_, _ = attachHarnessDefault(us, conv.ID)
		}
		if has, herr := us.HasMessages(conv.ID); herr == nil && !has && welcome != "" {
			if m, aerr := us.AppendMessage(conv.ID, "assistant", welcome, "", "", nil); aerr == nil {
				a.indexMessage(ctx, handle, m, onboardingTitle)
			}
		}
		if err := a.MarkOnboarded(handle, conv.ID); err != nil {
			return "", err
		}
		return conv.ID, nil
	}
	// Fresh seed: resolve the model, create + freeze + welcome, then record
	// completion (a crash between the seed and the record is recovered on
	// the next call by the adoption path above — never a duplicate).
	if modelID == "" || !a.ModelAvailable(modelID) {
		modelID = a.DefaultModelID()
	}
	resolved, ok := a.resolveModelRef(modelID)
	if !ok || resolved == "" {
		return "", fmt.Errorf("no available models to start a conversation")
	}
	c, err := us.CreateConversation(onboardingTitle, resolved)
	if err != nil {
		return "", err
	}
	// Born attached, like every conversation (see newUserConversation).
	if _, err := attachHarnessDefault(us, c.ID); err != nil {
		return "", err
	}
	// Same freeze as every conversation — the compaction path re-bakes it
	// (summarize.go).
	if err := bakeFrozenPrompt(us, c); err != nil {
		return "", err
	}
	if welcome != "" {
		if m, err := us.AppendMessage(c.ID, "assistant", welcome, "", "", nil); err != nil {
			return "", err
		} else {
			a.indexMessage(ctx, handle, m, onboardingTitle)
		}
	}
	if err := a.MarkOnboarded(handle, c.ID); err != nil {
		return "", err
	}
	return c.ID, nil
}

// OnboardingConversationID returns the id of the user's seeded "Meet Bevin"
// conversation, best-effort ("" when it doesn't exist — e.g. the user
// deleted it). Exact-title lookup: a recovery / backfill convenience, NOT
// an idempotency key (the user_state rows are).
func (a *Agent) OnboardingConversationID(handle string) (string, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return "", err
	}
	c, err := us.FindConversationByTitle(onboardingTitle)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	return c.ID, nil
}

// resolveModelRef resolves a model reference (a display name OR a concrete
// model ID) to a concrete model ID. A concrete model ID (available)
// resolves to itself. A display name resolves to the least-loaded available
// provider that serves it — the many-to-one display-name→provider mapping
// (the execution pool is the union of the providers' slots, and a new
// conversation takes the provider with the most idle capacity, ties broken
// by catalog order via config.ResolveDisplayName). ok=false when the
// reference names no available model.
//
// This is the single entry point for model SELECTION (conversation create +
// switch + the per-user default). The conversation KEEPS the resolved
// concrete model ID (a stable provider — its KV cache is preserved across
// the conversation's turns); it is not re-resolved per turn.
func (a *Agent) resolveModelRef(ref string) (string, bool) {
	a.cfgMu.Lock()
	models := make([]config.Model, len(a.cfg.Models))
	copy(models, a.cfg.Models)
	a.cfgMu.Unlock()
	// 1. A concrete model ID (exact match, available) resolves to itself.
	for _, m := range models {
		if m.ID == ref && m.Available() {
			return m.ID, true
		}
	}
	// 2. A display name resolves to the least-loaded HEALTHY provider (a
	// known-down one is skipped — the provider health check; a conversation
	// that was explicitly pinned to a down concrete ID still resolves, and
	// the turn-loop fallback covers it on the first call).
	healthy := a.healthyModels(models)
	for _, m := range healthy {
		if m.DisplayName == ref {
			if resolved, ok := config.ResolveDisplayName(healthy, ref, a.idleSlotsFor); ok && resolved.ID != "" {
				return resolved.ID, true
			}
		}
	}
	return "", false
}

// healthyModels filters a model slice to the routing-available ones:
// admin-enabled + not auto-disabled + not known-unhealthy (modelHealthyNow,
// PROVIDER HEALTH). The display-name resolvers use it — a NEW selection must
// never point at a known-down provider.
func (a *Agent) healthyModels(models []config.Model) []config.Model {
	out := make([]config.Model, 0, len(models))
	for _, m := range models {
		if a.modelHealthyNow(m) {
			out = append(out, m)
		}
	}
	return out
}

// idleSlotsFor returns a model's idle execution slots (its slot count minus
// how many are busy right now, from the scheduler) — the score
// config.ResolveDisplayName uses to pick the least-loaded provider for a
// display name. Never negative.
func (a *Agent) idleSlotsFor(m config.Model) int {
	slots := a.modelSlots(m.ID)
	busy := 0
	if l, ok := a.sched.Load()[m.ID]; ok {
		busy = l.Busy
	}
	if slots > busy {
		return slots - busy
	}
	return 0
}

// resolveModelRefTracked is resolveModelRef with the bevin-side
// cache-holder preference: when the reference is a display name served
// by several providers, the provider on trackedBackend — the backend
// whose prompt-prefix cache (a llama slot-save file or a hosted
// provider's server-side prefix cache) holds the conversation's last
// call — is preferred over the least-loaded one, so long as it is still
// available: the conversation's next model call then reuses the cached
// prefix and prefills only the delta instead of a full prefill. A stale
// tracking (no provider on that base URL, or the provider no longer
// available) falls back to the normal least-loaded resolution. Concrete
// model IDs resolve to themselves, as in resolveModelRef.
// trackedBackend "" = plain resolveModelRef.
func (a *Agent) resolveModelRefTracked(ref, trackedBackend string) (string, bool) {
	a.cfgMu.Lock()
	models := make([]config.Model, len(a.cfg.Models))
	copy(models, a.cfg.Models)
	a.cfgMu.Unlock()
	// 1. A concrete model ID (exact match, available) resolves to itself.
	for _, m := range models {
		if m.ID == ref && m.Available() {
			return m.ID, true
		}
	}
	// 2. The KV-cache holder preference: a provider on the tracked backend
	// that serves the display name and is available wins over
	// least-loaded (cache locality — the conversation's cache file lives
	// on that backend).
	if trackedBackend != "" {
		for _, m := range models {
			if m.DisplayName == ref && m.BaseURL == trackedBackend && a.modelHealthyNow(m) {
				return m.ID, true
			}
		}
	}
	// 3. Otherwise the least-loaded healthy provider (the plain rule — a
	// known-down one is skipped, as in resolveModelRef).
	healthy := a.healthyModels(models)
	for _, m := range healthy {
		if m.DisplayName == ref {
			if resolved, ok := config.ResolveDisplayName(healthy, ref, a.idleSlotsFor); ok && resolved.ID != "" {
				return resolved.ID, true
			}
		}
	}
	return "", false
}

// cacheHolderFor returns the base URL to record as the holder of a
// conversation's prompt-prefix cache after a model call on modelID
// completes — "" for an unknown model. The holder concept is
// provider-agnostic: llama holds a bevin-managed slot-save file, while
// hosted providers hold a server-side prompt-prefix cache keyed on the
// prompt itself (cheaper on a hit) — either way, routing the next call
// back to the same backend reuses the cached prefix instead of
// recomputing it.
func (a *Agent) cacheHolderFor(modelID string) string {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	for _, m := range a.cfg.Models {
		if m.ID == modelID {
			return m.BaseURL
		}
	}
	return ""
}

// kvHolderPoolFor resolves the conversation's tracked cache holder
// (SetConversationKVBackend — the backend that ran its last
// completed call) to the pool the next turn should queue in: a healthy,
// available entry serving the pin's display name on that base URL, other
// than the pin itself. "" when there is no tracking, the holder's
// server is gone from the config, the pin has no display name (no
// satisfying set to prefer within), or no other entry on the holder
// qualifies. The scheduler queues on the returned pool (JobInfo.
// PreferredModelID) so the next prefill loads the cache file instead of
// recomputing it on the pin's backend.
func (a *Agent) kvHolderPoolFor(handle, convID, pinModelID string) string {
	us, err := a.userStore(handle)
	if err != nil {
		return ""
	}
	tracked, terr := us.GetConversationKVBackend(convID)
	if terr != nil || tracked == "" {
		return ""
	}
	a.cfgMu.Lock()
	models := make([]config.Model, len(a.cfg.Models))
	copy(models, a.cfg.Models)
	a.cfgMu.Unlock()
	var pin *config.Model
	for i := range models {
		if models[i].ID == pinModelID {
			pin = &models[i]
			break
		}
	}
	if pin == nil || pin.DisplayName == "" {
		return ""
	}
	for i := range models {
		m := &models[i]
		if m.ID != pin.ID && m.DisplayName == pin.DisplayName && m.BaseURL == tracked && a.modelHealthyNow(*m) {
			return m.ID
		}
	}
	return ""
}

// backendInConfig reports whether any model in the live config points at the
// base URL (the tracked KV-cache holder's server is still configured —
// possibly temporarily unavailable, in which case the tracking is kept).
func (a *Agent) backendInConfig(baseURL string) bool {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	for _, m := range a.cfg.Models {
		if m.BaseURL == baseURL {
			return true
		}
	}
	return false
}

// displayNameFor returns a concrete model ID's display name (the user-facing
// model identity) — "" when the ID is unknown (a model removed from the
// config). The conversation summary carries it so the picker (keyed by
// display name) can highlight the active model.
func (a *Agent) displayNameFor(concreteModelID string) string {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	for _, m := range a.cfg.Models {
		if m.ID == concreteModelID {
			return m.DisplayName
		}
	}
	return ""
}

// modelUnavailable reports whether a concrete model ID has no enabled
// provider — the turn entry's providerFor lookup fails for it. Providers
// are built exactly for Enabled models (New/Reload), so this is the
// Enabled check, NOT Available(): an auto-disabled model keeps its
// provider and stays usable for its existing pins.
func (a *Agent) modelUnavailable(concreteModelID string) bool {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	for _, m := range a.cfg.Models {
		if m.ID == concreteModelID {
			return !m.Enabled
		}
	}
	return true
}

// DefaultModelDisplayName returns the server default model's display name —
// the /api/models "default" field, the client's new-conversation preview
// fallback when the user has no per-user default (now a display name, to
// match the deduped picker rows).
func (a *Agent) DefaultModelDisplayName() string {
	a.mu.Lock()
	id := a.defaultModel
	a.mu.Unlock()
	return a.displayNameFor(id)
}

// ModelAvailable reports whether the model reference (a display name or a
// concrete model ID) resolves to an available model — usable for new work
// right now. A model that is merely offline can still be referenced by a
// conversation in flight.
func (a *Agent) ModelAvailable(ref string) bool {
	_, ok := a.resolveModelRef(ref)
	return ok
}

// indexMessage embeds + upserts a persisted message into the user's vector
// collection (best-effort — a failure is logged, never fatal to the turn).
// A connection-class failure (the embedder / Qdrant sidecar is not reachable
// yet — the boot race where a turn indexes before the sidecar supervisor has
// brought the loopback sidecars up) is retried in the background with
// backoff, so the message still lands in the index once the sidecar is up
// instead of being silently dropped from it.
func (a *Agent) indexMessage(ctx context.Context, handle string, msg *store.Message, title string) {
	vi := a.vectorIndex()
	if vi == nil {
		return
	}
	if err := vi.IndexMessage(ctx, handle, *msg, title); err != nil {
		if isSidecarDown(err) {
			go a.retryIndex(handle, msg, title)
			return
		}
		logVectorIndexError("index", err)
	}
}

// retryIndex re-attempts one message's index with backoff after a
// connection-class failure — the sidecar is presumably still coming up. It
// uses a fresh context (the turn's context may be canceled by a client
// disconnect, but the index must still land once the sidecar is up). A
// non-connection failure (a real index bug) is logged and not retried.
func (a *Agent) retryIndex(handle string, msg *store.Message, title string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	backoff := 2 * time.Second
	for i := 0; i < 30; i++ {
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		vi := a.vectorIndex()
		if vi == nil {
			return
		}
		if err := vi.IndexMessage(ctx, handle, *msg, title); err != nil {
			if !isSidecarDown(err) {
				logVectorIndexError("index (retry)", err)
				return
			}
			if backoff < 10*time.Second { // still down — double the backoff, capped
				backoff *= 2
			}
			continue
		}
		return // the index landed
	}
	logVectorIndexError("index (retry: gave up)", context.DeadlineExceeded)
}

// sweepLegacyTaskOpeningPoints is the ONE-SHOT convergence sweep for the
// task-opening role change (roleTask — the request.go role block): before
// the task opening had its own role, every task's boilerplate opening was
// persisted as a user row and indexed. Those points are the relevance
// nudge's self-match source (every task's boilerplate 0.95+-matches
// every other task's — the observed pathology: every task run nudged
// from the same few prompt points). The ROWS stay (the task's transcript
// remains searchable); their vector points do not — new task openings are
// roleTask rows that are never indexed, so the sweep converges the
// collection to the post-role state. Idempotent: after the first
// successful pass the query returns nothing. It runs as a boot goroutine
// (the resetStaleOnBoot family) with the sidecar boot race handled by the
// same backoff retry as indexMessage — a process death before the sweep
// lands simply re-runs it on the next boot.
func (a *Agent) sweepLegacyTaskOpeningPoints() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	vi := a.vectorIndex()
	if vi == nil {
		return
	}
	backoff := 2 * time.Second
	for attempt := 0; ; attempt++ {
		pending := a.legacyTaskOpeningSweepPass(ctx, vi)
		if !pending {
			return
		}
		if attempt >= 30 {
			logVectorIndexError("sweep legacy task openings (gave up)", context.DeadlineExceeded)
			return
		}
		select {
		case <-ctx.Done():
			logVectorIndexError("sweep legacy task openings (gave up)", ctx.Err())
			return
		case <-time.After(backoff):
			if backoff < 10*time.Second { // still down — double, capped
				backoff *= 2
			}
		}
	}
}

// legacyTaskOpeningSweepPass makes ONE sweep pass over every user and
// reports whether any user hit a sidecar-down error (the caller backs off
// and re-passes): a pass that deletes nothing AND hits no connection
// error means the collection has converged. A per-user query/delete
// failure that is NOT connection-class is logged and the user skipped
// (best-effort, as always — a sweep blip is a missed cleanup, never a
// bricked boot).
func (a *Agent) legacyTaskOpeningSweepPass(ctx context.Context, vi *vectorIndex) bool {
	entries, err := os.ReadDir(filepath.Join(a.dataDir, "users"))
	if err != nil {
		return false // no users dir (a fresh install) — nothing to sweep
	}
	pending := false
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		handle := e.Name()
		us, err := a.userStore(handle)
		if err != nil {
			continue
		}
		ids, err := us.LegacyTaskOpeningMessageIDs()
		if err != nil {
			logVectorIndexError("sweep legacy task openings (query "+handle+")", err)
			continue
		}
		if len(ids) == 0 {
			continue
		}
		if err := vi.DeleteMessages(ctx, handle, ids); err != nil {
			if isSidecarDown(err) {
				pending = true // the sidecar is still coming up — re-pass
				continue
			}
			logVectorIndexError("sweep legacy task openings (delete "+handle+")", err)
			continue
		}
		log.Printf("bevin: swept the legacy task-opening vector points for %s (%d rows; the roleTask convergence)", handle, len(ids))
	}
	return pending
}

// isSidecarDown reports whether err is a connection-class failure (the
// embedder / Qdrant sidecar is not reachable — the boot race where a turn
// indexes before the sidecar supervisor has brought the loopback sidecars
// up). Connection failures are retried; a real index failure (a bad model
// response, a dimension mismatch) is surfaced immediately.
func isSidecarDown(err error) bool {
	if err == nil {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "connection refused") ||
		strings.Contains(s, "actively refused") ||
		strings.Contains(s, "connectex") ||
		strings.Contains(s, "no connection could be made")
}

// SearchConversations semantically searches the user's conversation history
// (their Qdrant collection). An unconfigured index yields an empty result —
// not an error — so the endpoint stays 200 either way.
func (a *Agent) SearchConversations(ctx context.Context, handle, query string, limit int) ([]SearchHit, int, error) {
	vi := a.vectorIndex()
	if vi == nil {
		return []SearchHit{}, 0, nil
	}
	hits, err := vi.Search(ctx, handle, query, limit)
	if err != nil {
		return nil, 0, err
	}
	hits = a.discardOrphanHits(ctx, handle, hits)
	a.rankConversationLeg(handle, query, hits)
	// The leg's total: the points it ranks (the whole corpus — the explicit
	// search's floor is 0). Display-only: a sidecar blip on the count leaves
	// the hits intact.
	total, terr := vi.Count(ctx, handle, nil, nil)
	if terr != nil {
		total = 0
	}
	return hits, total, nil
}

// SearchConversationsInConversation is SearchConversations restricted to one
// of the user's conversations (the search scope). The restriction happens in
// Qdrant (payload filter on conversation_id). An unconfigured index yields an
// empty result, like SearchConversations.
func (a *Agent) SearchConversationsInConversation(ctx context.Context, handle, conversationID, query string, limit int) ([]SearchHit, int, error) {
	vi := a.vectorIndex()
	if vi == nil {
		return []SearchHit{}, 0, nil
	}
	hits, err := vi.SearchInConversation(ctx, handle, conversationID, query, limit)
	if err != nil {
		return nil, 0, err
	}
	hits = a.discardOrphanHits(ctx, handle, hits)
	a.rankConversationLeg(handle, query, hits)
	// The total counts the same scoped universe (the conversation's points).
	convMust := map[string]string{"conversation_id": conversationID}
	total, terr := vi.Count(ctx, handle, convMust, nil)
	if terr != nil {
		total = 0
	}
	return hits, total, nil
}

// rankConversationLeg runs the conversation leg's hits through the
// unified ranker under the conversation row (the explicit search's
// floor is 0 — the top-N is the recall contract) and carries the
// fused score back onto the hits, in FUSED order (the render's
// contract): the cosine on its KindConversation scale (a percentile
// fit to the measured text reference — see kindCal) + the LEXICAL
// channel (query-token coverage over the message text — the exact-
// term signal: a message carrying the query's verbatim terms outranks
// a semantically warmer message that lacks them).
func (a *Agent) rankConversationLeg(handle, query string, hits []SearchHit) {
	cands := make([]RankCandidate, len(hits))
	for i, h := range hits {
		cands[i] = RankCandidate{
			Kind:    KindConversation,
			Cosine:  h.Score,
			Lexical: lexicalCoverage(query, h.Content),
		}
	}
	// 0 — the explicit search surface's floor (the top-N recall
	// contract; the nudge surface passes its own threshold).
	ranked := a.rankSearchLeg(handle, RankLegConversation, query, 0, cands)
	order := make([]int, len(ranked))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		return ranked[order[i]].Fused > ranked[order[j]].Fused
	})
	sorted := make([]SearchHit, len(hits))
	for i, o := range order {
		sorted[i] = hits[o]
		sorted[i].Score = ranked[o].Fused
	}
	copy(hits, sorted)
}

// discardOrphanHits is the search leg's self-heal: a hit whose
// conversation no longer exists in the store is an ORPHAN — a deletion
// made before the delete-time vector sweep existed, or one lost to a
// crash in the commit→sweep window (the SQLite rows commit first, the
// points follow best-effort). Orphans are discarded from the result AND
// their points swept (a payload delete of the whole conversation, so the
// collection converges with use): a deleted conversation can never
// surface in search, whatever build left its points behind. A hit whose
// conversation still exists is untouched (an archived conversation stays
// searchable — the archive is not a deletion).
func (a *Agent) discardOrphanHits(ctx context.Context, handle string, hits []SearchHit) []SearchHit {
	if len(hits) == 0 {
		return hits
	}
	us, err := a.userStore(handle)
	if err != nil {
		return hits
	}
	vi := a.vectorIndex()
	if vi == nil {
		return hits
	}
	kept := hits[:0]
	exists := map[string]bool{}
	for _, h := range hits {
		ok, seen := exists[h.ConversationID]
		if !seen {
			_, err := us.GetConversation(h.ConversationID)
			ok = err == nil
			exists[h.ConversationID] = ok
			if !ok {
				if err := vi.DeleteConversationPoints(ctx, handle, h.ConversationID); err != nil {
					logVectorIndexError("sweep orphan points", err)
				} else {
					log.Printf("bevin: swept the vector points of deleted conversation %s (orphaned before the delete-time sweep)", h.ConversationID)
				}
			}
		}
		if ok {
			kept = append(kept, h)
		}
	}
	return kept
}

// UserProfileData returns the user's profile-page data: bevin's profile of
// them (the durable profile KVs that are injected into the system prompt —
// what bevin knows about the user), the learned facts (active memories), and
// the persona list (the editor's rows — Stage 2 wires the list to the
// personas table).
func (a *Agent) UserProfileData(handle string) (map[string]string, []store.Memory, []any, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, nil, nil, err
	}
	prof, err := us.GetProfile()
	if err != nil {
		return nil, nil, nil, err
	}
	facts, err := us.ListActiveMemories()
	if err != nil {
		return nil, nil, nil, err
	}
	if facts == nil {
		facts = []store.Memory{}
	}
	personas, err := us.ListPersonas()
	if err != nil {
		return nil, nil, nil, err
	}
	out := make([]any, 0, len(personas))
	for _, p := range personas {
		out = append(out, p)
	}
	return prof, facts, out, nil
}

// ftsQuery sanitizes raw user search text into a safe FTS5 query: each
// whitespace-separated token becomes a quoted phrase, space-joined (the FTS5
// default is AND between terms) — so raw input containing FTS5 operators
// (NOT, AND, *, or unbalanced quotes) cannot break the query or widen its
// scope. "" when there are no tokens.
func ftsQuery(raw string) string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, `"`+strings.ReplaceAll(f, `"`, `""`)+`"`)
	}
	return strings.Join(out, " ")
}

// profileHit is one profile match (a key or value containing the query) —
// shared by SearchAll's JSON output and the search tool's result text.
type profileHit struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// SearchAll backs the dedicated search page + the search tool: it searches
// the user's data across every source at once — conversations (semantic,
// the per-user vector index), memories (recall's hybrid blend — semantic +
// confidence + recency + the lexical floor), the profile (case-insensitive
// substring over keys + values), and, when a workspace is named, that
// workspace's files (name + path match — file CONTENTS are the separate
// file_content leg). limit caps EVERY source (default 10 when <= 0): the
// page's per-category pagination re-requests a leg with a larger top-N and
// the endpoint slices the response (a ranked leg's top-N is a superset of
// its top-N' — no offset). The output map also carries "totals" — each
// leg's ranked universe (the page's "of X") — which the endpoint consumes
// and strips before the JSON.
//
// Two independent, optional scopes: conversationID restricts the
// CONVERSATION leg to that conversation (a Qdrant payload filter) and the
// MEMORY leg to memories whose provenance touches it; workspaceID restricts
// the FILE leg to that workspace. The profile is always searched whole — it
// is the user's global context, with no conversation or workspace
// dimension. Empty scopes = all of the user's data.
//
// Every section is a []any of its typed hit ([]any{} when empty — the
// readers normalize with anySlice). The vector-index leg is best-effort (an
// unconfigured index or a sidecar blip leaves the local sources intact);
// a store failure is a real error.
// SearchAll is the persona-unaware entry point (the search page):
// it runs under the built-in core persona, which sees everything.
// Model-facing callers use SearchAllWithPersona with the active
// conversation's frozen snapshot.
func (a *Agent) SearchAll(ctx context.Context, handle, query, conversationID, workspaceID string, limit int) (map[string]any, error) {
	return a.SearchAllWithPersona(ctx, handle, query, conversationID, workspaceID, limit, nil, "")
}

// SearchAllWithPersona is SearchAll post-filtered by a persona
// snapshot (persona core Stage 1, Section 3): memory, profile,
// history (cross-conversation) and workspace-file legs are filtered
// at return by strict inclusion; nil snapshot = core. A history
// hit is allowed only for the active conversation itself
// (activeConversationID) — every other conversation leg is
// cross-conversation history, gated by the snapshot's history flag.
func (a *Agent) SearchAllWithPersona(ctx context.Context, handle, query, conversationID, workspaceID string, limit int, snap *store.PersonaSnapshot, activeConversationID string) (map[string]any, error) {
	if limit <= 0 {
		limit = 10
	}
	out := map[string]any{
		"conversations": []any{},
		"memories":      []any{},
		"profile":       []any{},
		"workspace":     []any{},
		"file_content":  []any{},
		"workspaces":    []any{},
		"vault":         []any{},
	}
	totals := map[string]int{}
	// Persona gate: the conversation leg is cross-conversation history
	// unless it scopes to the active conversation itself (its own
	// transcript is the conversation). History off = no leg.
	ownHistory := conversationID != "" && conversationID == activeConversationID
	if ownHistory || snap.HistoryOK() {
		if conversationID != "" {
			if hits, total, err := a.SearchConversationsInConversation(ctx, handle, conversationID, query, limit); err == nil {
				out["conversations"] = toAnySection(hits)
				totals["conversations"] = total
			}
		} else if hits, total, err := a.SearchConversations(ctx, handle, query, limit); err == nil {
			out["conversations"] = toAnySection(hits)
			totals["conversations"] = total
		}
	}
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	// Validate the named scopes before any search: a bad id is a 404, not a
	// silent empty result (mirrors the workspace scope's contract).
	if conversationID != "" {
		if _, err := us.GetConversation(conversationID); err != nil {
			return nil, err
		}
	}
	// The MEMORY leg: recall's hybrid blend (semantic + confidence +
	// recency + the lexical floor) — recall was folded into search
	//, so SearchAll is the one memory-retrieval surface.
	// Best-effort like the conversation leg: a store failure here leaves
	// the other sources intact.
	if mems, memTotal, merr := a.rankMemories(ctx, us, query, conversationID, limit); merr == nil && mems != nil {
		// Persona gate at return: strict inclusion on facets.
		kept := make([]store.Memory, 0, len(mems))
		for _, m := range mems {
			if store.FacetsVisible(m.Facets, snap) {
				kept = append(kept, m)
			}
		}
		if snap == nil || snap.IsCore() {
			totals["memories"] = memTotal
		} else {
			totals["memories"] = len(kept)
		}
		out["memories"] = toAnySection(kept)
	}
	entries, err := us.GetProfileEntries()
	if err != nil {
		return nil, err
	}
	var profileHits []profileHit
	for _, kv := range entries {
		if !store.FacetsVisible(kv.Facets, snap) {
			continue
		}
		if strings.Contains(strings.ToLower(kv.Key), strings.ToLower(query)) || strings.Contains(strings.ToLower(kv.Value), strings.ToLower(query)) {
			profileHits = append(profileHits, profileHit{kv.Key, kv.Value})
		}
	}
	// The profile has no ranking: sort by key so the section is
	// DETERMINISTIC (the search page paginates it like every leg — a page
	// must not reshuffle between requests), then cap like the rest.
	totals["profile"] = len(profileHits)
	sort.Slice(profileHits, func(i, j int) bool { return profileHits[i].Key < profileHits[j].Key })
	if len(profileHits) > limit {
		profileHits = profileHits[:limit]
	}
	out["profile"] = toAnySection(profileHits)
	if workspaceID != "" {
		ws, err := us.GetWorkspace(workspaceID)
		if err != nil {
			return nil, err
		}
		// Persona gate: only workspaces whose tags are a subset of
		// the allowed facets (untagged = core only).
		if store.WorkspaceTagsVisible(ws.Tags, snap) {
			files, err := us.SearchWorkspaceFiles(workspaceID, query, limit)
			if err != nil {
				return nil, err
			}
			out["workspace"] = toAnySection(files)
			if n, cerr := us.CountWorkspaceFiles(workspaceID, query); cerr == nil {
				totals["workspace"] = n
			}
		}
	}
	// THE FILE CONTENT leg:
	// ingested doc chunks, semantic — the domain-knowledge corpus (the
	// workspace metadata leg above matches names/paths; this one matches
	// WHAT THE DOCS SAY). Scoped to the workspace when one is named,
	// global otherwise; best-effort like the conversation leg (an
	// unconfigured index or a sidecar blip leaves the other sources
	// intact).
	if vi := a.vectorIndex(); vi != nil {
		if hits, err := vi.SearchFiles(ctx, handle, query, workspaceID, limit); err == nil && len(hits) > 0 {
			a.rankFileLeg(handle, query, hits)
			// Persona gate: each hit's workspace must pass the tag
			// subset rule (a scoped workspaceID already gated above,
			// but the global leg spans every workspace).
			kept := hits[:0]
			wsCache := map[string]*store.Workspace{}
			for _, h := range hits {
				if h.WorkspaceID == "" {
					if snap == nil || snap.IsCore() {
						kept = append(kept, h)
					}
					continue
				}
				w, ok := wsCache[h.WorkspaceID]
				if !ok {
					if gw, gerr := us.GetWorkspace(h.WorkspaceID); gerr == nil {
						w = gw
					}
					wsCache[h.WorkspaceID] = w
				}
				if snap == nil || snap.IsCore() {
					// Core sees everything, including hits whose
					// workspace row is not in this store.
					kept = append(kept, h)
				} else if w != nil && store.WorkspaceTagsVisible(w.Tags, snap) {
					kept = append(kept, h)
				}
			}
			if len(kept) > 0 {
				out["file_content"] = toAnySection(kept)
			}
		}
	}
	// THE WORKSPACES leg: title + description, hybrid (lexical + Go-side
	// semantic over the handful of rows — the memories precedent). Always
	// global, like the profile: "does a workspace already cover this?"
	// has no conversation/workspace scope of its own.
	if wsHits := a.searchWorkspaces(ctx, us, query, limit); len(wsHits) > 0 {
		// Persona gate at return: same tag-subset rule as the
		// workspace-file legs.
		kept := make([]workspaceHit, 0, len(wsHits))
		for _, h := range wsHits {
			if store.WorkspaceTagsVisible(h.Workspace.Tags, snap) {
				kept = append(kept, h)
			}
		}
		if len(kept) > 0 {
			out["workspaces"] = toAnySection(kept)
		}
	}
	// THE VAULT leg: the stored credentials' name + label (the
	// description), hybrid — the workspaces precedent (a handful of
	// rows, scored in Go; the nudge's vault leg rides this same
	// function, re-gated at its own floor). Always global, like the
	// profile: a credential has no conversation/workspace dimension
	// of its own. Names/labels/bindings only — never a value (the
	// leg reads the public shape; the section's reader renders
	// @vault: usage, not secrets).
	if vHits := a.searchVault(ctx, handle, query, limit); len(vHits) > 0 {
		out["vault"] = toAnySection(vHits)
	}
	// totals: each leg's ranked universe (the pre-cap candidate count) —
	// the search page's pager "of X". Conversations = the collection's
	// points (the leg ranks the whole corpus, floor 0); memories = the
	// ranker's candidates; profile + workspace = the matching rows.
	out["totals"] = totals
	return out, nil
}

// toAnySection lifts a typed SearchAll section into the wire's []any shape
// (every section is a []any of its typed hit — see SearchAll's doc).
func toAnySection[T any](s []T) []any {
	out := make([]any, 0, len(s))
	for _, e := range s {
		out = append(out, e)
	}
	return out
}

// DeleteConversation removes the user's conversation — and, with it, the
// THREADS forked from it (deleting a parent deletes its threads, one level — threads can't nest). The message
// rows of every conversation go first (the authoritative step — the FTS
// index follows via its triggers), then the indexed vectors, best-effort (an
// unconfigured vector index or a sidecar blip leaves no SQLite residue; a
// failed point removal is logged, never fatal — an orphaned point just stops
// being reachable, the conversation itself is gone). store.ErrNotFound when
// the conversation is not in the user's store.
func (a *Agent) DeleteConversation(ctx context.Context, handle, convID string) error {
	us, err := a.userStore(handle)
	if err != nil {
		return err
	}
	// The threads forked from this conversation die with it (the cascade
	// above): their message vectors + KV caches are swept alongside the
	// parent's. A thread whose turns ran holds its OWN kv file (its own
	// id — the fork starts holder-less); a thread that never ran has
	// none.
	threadIDs := []string{}
	if threads, terr := us.ListThreads(convID); terr == nil {
		for _, th := range threads {
			threadIDs = append(threadIDs, th.ID)
		}
	}
	ids := []int64{}
	for _, id := range append([]string{convID}, threadIDs...) {
		msgs, err := us.ListMessages(id)
		if err != nil {
			return err
		}
		for _, m := range msgs {
			ids = append(ids, m.ID)
		}
	}
	if err := us.DeleteConversation(convID); err != nil {
		return err
	}
	if vi := a.vectorIndex(); vi != nil {
		if err := vi.DeleteMessages(ctx, handle, ids); err != nil {
			logVectorIndexError("delete points", err)
		}
	}
	// The conversation's attachment files (the disk half of P20): the
	// per-conversation directory is removed whole — best-effort, like the
	// vectors (a failed removal is logged, never fatal; the P20 rows are
	// already gone via the cascade). The threads' copied attachment rows
	// live in this SAME directory (their rel_paths keep the parent's
	// conv-id prefix — the files are shared), so the one removal covers
	// them too.
	if err := os.RemoveAll(a.attachmentDir(handle, convID)); err != nil {
		log.Printf("bevin: remove attachment files: %v", err)
	}
	// Delete the KV cache of the conversation AND its threads across every
	// llama provider: each distinct llama server releases each
	// conversation's slot cache (in memory and on disk — the server's
	// delete action owns the filesystem). Best-effort — a failure never
	// affects the conversation deletion itself.
	for _, id := range append([]string{convID}, threadIDs...) {
		a.deleteLlamaConversationCache(ctx, id)
	}
	return nil
}

// deleteLlamaConversationCache issues a KV-cache delete for a deleted
// conversation on every distinct llama server in the config (the server
// releases the conversation's slot cache — memory and disk). It dedupes by
// base URL (several models may share one llama server; the cache is a
// per-server resource) and attempts every server even if one fails;
// the returned error reports the first failure (the archive purge sweep
// retries on a later tick; delete paths ignore it).
func (a *Agent) deleteLlamaConversationCache(ctx context.Context, convID string) error {
	a.cfgMu.Lock()
	type srv struct{ base, key string }
	seen := map[string]struct{}{}
	var servers []srv
	for _, m := range a.cfg.Models {
		if m.Provider != "llama" {
			continue
		}
		if _, ok := seen[m.BaseURL]; ok {
			continue
		}
		seen[m.BaseURL] = struct{}{}
		servers = append(servers, srv{m.BaseURL, m.APIKey})
	}
	a.cfgMu.Unlock()
	var firstErr error
	for _, s := range servers {
		if err := provider.DeleteLlamaConversationCache(ctx, s.base, convID, s.key); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ConversationSummary is one row of the user's conversation list: the
// identity + scheduling facts the UI needs (no frozen prompt, no messages).
type ConversationSummary struct {
	ID             string `json:"id"`
	Title          string `json:"title"`
	CreatedAt      string `json:"created_at"`
	LastActivityAt string `json:"last_activity_at"`
	ActiveModelID  string `json:"active_model_id"`
	// DisplayName: the active model's display name (the user-facing model
	// identity — the picker row key). A display name maps one-to-many to
	// model providers; active_model_id is the CONCRETE provider the
	// conversation is pinned to (its KV cache is preserved), and this is
	// how the picker (keyed by display name) highlights the active model.
	// "" when the model was removed from the config.
	DisplayName string `json:"display_name"`
	// ModelUnavailable: the pin names no enabled provider (removed from
	// the config, or admin-disabled — providerFor fails, so every turn
	// errors "no enabled provider for active model"). Auto-disabled
	// models are NOT flagged: they keep a provider so in-flight pins
	// can still attempt + re-enable them. The composer uses this to
	// apply the model it is showing instead of displaying a fallback
	// while the stored pin keeps failing.
	ModelUnavailable bool `json:"model_unavailable"`
	// ReasoningEffort: the conversation's stored reasoning-effort choice
	// ("" = the model's own default — the UI's dropdown then shows the
	// default).
	ReasoningEffort string `json:"reasoning_effort"`
	// Purpose: the conversation's rolling self-reported purpose (the
	// set_purpose tool). The UI renders it IN PLACE OF the title as the
	// list label ("a title that has nothing to do with the current state
	// is not useful" — the design decision); the title stays the
	// pre-purpose fallback (the first ~7 turns, before the first purpose
	// check lands).
	Purpose string `json:"purpose"`
	// WorkspaceID: the workspace this conversation is ACTIVE in (the
	// WORKSPACE LOADING section) — the stored pointer (never "":
	// the harness workspace is the default attachment). The UI
	// renders it on the list row + the conversation's workspace
	// picker.
	WorkspaceID string `json:"workspace_id"`
	// ArchivedAt: when the conversation was closed into the list's
	// archived section (the CHAT ARCHIVE section) — "" = active.
	ArchivedAt string `json:"archived_at,omitempty"`
	// MessageCount: the conversation's displayable message rows
	// (user/assistant/summary — what the chat log renders): the list
	// row's metadata.
	MessageCount int `json:"message_count"`
	// MaxDisplaySeq: the newest displayable seq (the client's unread
	// watermark — a row shows its dot while its stored watermark is
	// behind this) — -1 when the conversation has no display rows.
	MaxDisplaySeq int `json:"max_display_seq"`
	// PendingAgentIn: the conversation's undelivered INBOUND agent
	// messages (agent messaging v2, spec §10 — the list row's "N
	// pending" pill; the faded bubbles when the conversation is open
	// ride the detail payload's pending queue). 0 = nothing queued.
	PendingAgentIn int `json:"pending_agent_in,omitempty"`
	// AwaitingReplyOut: this conversation's sent questions with no
	// reply yet (spec §10's list marker — the "awaiting reply" chip on
	// the list row). Resolution is the pair rule (a reply carrying the
	// id, or the no-id oldest-awaiting fallback); bounced questions
	// (expired before delivery) don't count — the recipient never saw
	// them.
	AwaitingReplyOut int `json:"awaiting_reply_out,omitempty"`
	// Thread fields:
	// ParentConversationID: the conversation this row FORKED from ("" =
	// a plain conversation — the client renders threads as indented
	// children under their parent in the history panel, and a deep link
	// to a thread opens the parent + the thread pane).
	ParentConversationID string `json:"parent_conversation_id,omitempty"`
	// OriginMessageID: the PARENT's row id the thread forked from (the
	// thread's pinned-origin header references it; the parent's badge
	// lives on this row).
	OriginMessageID int64 `json:"origin_message_id,omitempty"`
	// OriginSeq: the origin row's seq in the THREAD's own copied space
	// (the pane's split point — rows below hide, the row pins, rows
	// above are thread content). -1/0 = not a thread.
	OriginSeq int `json:"origin_seq,omitempty"`
	// ThreadCount: how many threads forked from this conversation (the
	// list row's affordance + the client's indented-child grouping).
	ThreadCount int `json:"thread_count,omitempty"`
}

// conversationSummary builds a ConversationSummary from a store
// conversation, resolving the display name (the user-facing model
// identity) from the concrete active model ID. activeWS is the
// conversation's ACTIVE workspace (its stored pointer; the
// ActiveWorkspaceID fallback to the default harness workspace is
// defense-in-depth for legacy "" rows), resolved by the caller: the
// list passes one fallback resolution for every default row instead
// of re-querying the seed per row. The row's message stats are
// filled by the callers (Conversations batches them, Conversation
// fetches its one).
func (a *Agent) conversationSummary(c store.Conversation, activeWS string) ConversationSummary {
	archivedAt := ""
	if c.ArchivedAt != nil {
		archivedAt = *c.ArchivedAt
	}
	parentID := ""
	if c.ParentConversationID != nil {
		parentID = *c.ParentConversationID
	}
	originMsgID := int64(0)
	if c.OriginMessageID != nil {
		originMsgID = *c.OriginMessageID
	}
	return ConversationSummary{ID: c.ID, Title: c.Title, CreatedAt: c.CreatedAt, LastActivityAt: c.LastActivityAt, ActiveModelID: c.ActiveModelID, DisplayName: a.displayNameFor(c.ActiveModelID), ModelUnavailable: a.modelUnavailable(c.ActiveModelID), ReasoningEffort: c.ReasoningEffort, Purpose: c.Purpose, WorkspaceID: activeWS, ArchivedAt: archivedAt, ParentConversationID: parentID, OriginMessageID: originMsgID, OriginSeq: c.OriginSeq, MaxDisplaySeq: -1}
}

// Conversations lists the user's conversations, most recently active
// first (the store's order). Task-owned conversations are EXCLUDED: the chat list shows the chats the
// user started; a task's transcript is reached from the Jobs board (the
// row's transcript link), and task conversations still participate in
// global search (SearchAll is unfiltered).
func (a *Agent) Conversations(handle string) ([]ConversationSummary, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	convos, err := us.ListConversations()
	if err != nil {
		return nil, err
	}
	// The rows' message stats in one pass (the list row's metadata: the
	// message count + the unread watermark).
	stats, err := us.ConversationStats()
	if err != nil {
		return nil, err
	}
	// The agent-messaging list markers (spec §10): sweep the lazy
	// expiry once (an expired pending is not the pending the list
	// shows), then the per-row counts.
	_, _ = us.SweepExpiredAgentMessages()
	// The rows' thread counts in one pass (the list's indented thread
	// children + the "N threads" affordance).
	threadCounts, err := us.ThreadCounts()
	if err != nil {
		return nil, err
	}
	// The agent-messaging list markers in two more one-pass reads (the
	// pending-inbound counts and the awaiting-reply-out counts) — the
	// per-row versions re-queried the agent_messages table once per
	// conversation (and per recipient pair). Best-effort, as before:
	// a failure leaves the markers unset rather than failing the list.
	pendingCounts, _ := us.PendingAgentMessageCounts()
	awaiting := awaitingReplyOutByConversation(us)
	out := make([]ConversationSummary, 0, len(convos))
	fallbackWS, fallbackResolved := "", false
	for _, c := range convos {
		if c.OwnerTaskID != nil {
			continue // task substrate — board-only
		}
		activeWS := c.WorkspaceID
		if activeWS == "" {
			if !fallbackResolved {
				fallbackWS = ActiveWorkspaceID(us, "")
				fallbackResolved = true
			}
			activeWS = fallbackWS
		}
		s := a.conversationSummary(c, activeWS)
		if st, ok := stats[c.ID]; ok {
			s.MessageCount = st.MessageCount
			s.MaxDisplaySeq = st.MaxDisplaySeq
		}
		s.PendingAgentIn = pendingCounts[c.ID]
		s.AwaitingReplyOut = awaiting[c.ID]
		s.ThreadCount = threadCounts[c.ID]
		out = append(out, s)
	}
	return out, nil
}

// Conversation returns one of the user's conversations (the slim summary —
// the UI reads it to show + switch the conversation's active model).
// store.ErrNotFound when it is not in the user's store.
func (a *Agent) Conversation(handle, convID string) (*ConversationSummary, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	c, err := us.GetConversation(convID)
	if err != nil {
		return nil, err
	}
	s := a.conversationSummary(*c, ActiveWorkspaceID(us, c.WorkspaceID))
	st, err := us.ConversationStatsFor(convID)
	if err != nil {
		return nil, err
	}
	s.MessageCount = st.MessageCount
	s.MaxDisplaySeq = st.MaxDisplaySeq
	// The agent-messaging list markers (spec §10) — the per-row twin of
	// the list's fill-in (a single-conversation render shows the same
	// pills as its list row).
	_, _ = us.SweepExpiredAgentMessages()
	if n, err := us.CountPendingAgentMessagesTo(convID); err == nil {
		s.PendingAgentIn = n
	}
	s.AwaitingReplyOut = awaitingReplyOut(us, convID)
	return &s, nil
}

// UpdateConversation changes a conversation's active model, title, and/or
// reasoning-effort choice (any of them; at least one is required, enforced by
// the caller). The model must be available right now — also enforced by the
// caller; the effort is validated against the (possibly new) model's profile
// levels by the caller too. The changes apply to the NEXT turn: an in-flight
// turn keeps the model + effort it started on (the scheduler already queued
// it in that model's pool). Archiving (archived=true) ALSO releases the
// conversation's KV cache (the KV-CACHE HYGIENE rule): every llama provider
// deletes its slot cache entry for the conversation (the delete path's
// cleanup — best-effort, a no-op when never pinned on that server this run)
// and the holder tracking is cleared (the cache it points at is gone;
// a restore + next completion re-records a live holder). Returns the
// updated summary. store.ErrNotFound when the conversation is not in the
// user's store.
func (a *Agent) UpdateConversation(ctx context.Context, handle, convID string, modelID, title, reasoningEffort, workspaceID *string, archived *bool) (*ConversationSummary, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	cur, err := us.GetConversation(convID)
	if err != nil {
		return nil, err
	}
	if modelID != nil && *modelID != "" {
		// Resolve the model reference (a display name or a concrete model ID)
		// to a concrete model ID: a display name takes the least-loaded
		// available provider that serves it (the execution pool), a concrete id
		// keeps itself. The conversation KEEPS the resolved concrete id (a
		// stable provider — its KV cache is preserved).
		// KV-cache holder preference: when the reference is a
		// display name with several providers, the provider on the backend
		// that HOLDS this conversation's KV cache file wins over
		// least-loaded (the next model call loads the cache and prefills
		// only the delta). A tracking whose backend is gone from the config
		// is stale — cleared here (the next llama completion re-records a
		// live holder) and the plain least-loaded rule applies.
		tracked, terr := us.GetConversationKVBackend(convID)
		if terr != nil {
			tracked = ""
		}
		if tracked != "" && !a.backendInConfig(tracked) {
			tracked = ""
			if cerr := us.SetConversationKVBackend(convID, ""); cerr != nil {
				log.Printf("bevin: clearing stale kv-cache backend tracking %s: %v", convID, cerr)
			}
		}
		resolved, ok := a.resolveModelRefTracked(*modelID, tracked)
		if !ok || resolved == "" {
			return nil, fmt.Errorf("model %s is not available", *modelID)
		}
		if err := us.SetConversationModel(convID, resolved); err != nil {
			return nil, err
		}
	}
	if title != nil {
		t := strings.TrimSpace(*title)
		if t == "" {
			return nil, fmt.Errorf("title must not be blank")
		}
		if err := us.SetConversationTitle(convID, t); err != nil {
			return nil, err
		}
	}
	if reasoningEffort != nil {
		if err := us.SetConversationReasoningEffort(convID, *reasoningEffort); err != nil {
			return nil, err
		}
	}
	// The workspace pointer (WORKSPACE LOADING section): the caller
	// validated existence. "" is rejected — the stored pointer is
	// never empty; returning to the default means pointing at the
	// harness workspace's id. A change away from a workspace evicts
	// that workspace's loaded skills from this conversation's active
	// set (the skill_set column — the switch rule, the user's
	// decision).
	if workspaceID != nil && *workspaceID == "" {
		return nil, fmt.Errorf("workspace_id must not be empty")
	}
	if workspaceID != nil && *workspaceID != cur.WorkspaceID {
		if err := us.SetConversationWorkspace(convID, *workspaceID); err != nil {
			return nil, err
		}
		if cur.WorkspaceID != "" {
			if _, err := a.evictWorkspaceSkills(us, convID, cur.WorkspaceID); err != nil {
				return nil, err
			}
		}
	}
	// The archive stamp (the CHAT ARCHIVE section): visibility only —
	// the conversation keeps its messages and stays usable. The KV
	// cache is NOT deleted here: archiving returns immediately (the
	// old synchronous per-server delete blocked the PATCH for up to
	// 30s per llama server while busy), and a conversation restored
	// inside the grace period keeps its warm cache. The deferred
	// purge (startArchiveKVCacheSweep) deletes the cache once the
	// conversation has stayed archived past archiveKVCacheGrace.
	if archived != nil {
		if err := us.SetConversationArchived(convID, *archived); err != nil {
			return nil, err
		}
	}
	c, err := us.GetConversation(convID)
	if err != nil {
		return nil, err
	}
	s := a.conversationSummary(*c, ActiveWorkspaceID(us, c.WorkspaceID))
	st, err := us.ConversationStatsFor(convID)
	if err != nil {
		return nil, err
	}
	s.MessageCount = st.MessageCount
	s.MaxDisplaySeq = st.MaxDisplaySeq
	// The agent-messaging list markers (spec §10) — the per-row twin of
	// the list's fill-in (a single-conversation render shows the same
	// pills as its list row).
	_, _ = us.SweepExpiredAgentMessages()
	if n, err := us.CountPendingAgentMessagesTo(convID); err == nil {
		s.PendingAgentIn = n
	}
	s.AwaitingReplyOut = awaitingReplyOut(us, convID)
	return &s, nil
}

// contextUsageStats returns the numbers behind the context bar AND the
// context_usage tool: the prompt size of the NEXT model call — the fresh
// estimate and the conversation's last API-reported usage, whichever is
// LARGER (the same max rule the in-turn compaction trigger uses: the
// estimate undercounts dense content, a real measurement is worth more;
// 0 = the backend never reported usage, the estimate decides alone), the
// active model's total context window (0 = unknown), and the budget at
// which the automatic compaction fires (summarizeBudget — the same number
// the pre-compact trigger compares against, so the model sees how much
// headroom an upcoming large read would consume). The UI's context-window
// usage visualization reads it when a conversation opens, then tracks each
// turn's API-reported usage live (the usage SSE events).
func (a *Agent) contextUsageStats(handle, convID string) (int, int, int, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return 0, 0, 0, err
	}
	c, err := us.GetConversation(convID)
	if err != nil {
		return 0, 0, 0, err
	}
	// The context bar must count the ACTIVE SKILL SET the same way the
	// live turn does (the block floats at the head of the request's
	// messages).
	skillBlock := a.activeSkillBlock(us, handle, convID)
	hist, err := us.ListMessages(convID)
	if err != nil {
		return 0, 0, 0, err
	}
	prof := a.profileFor(c.ActiveModelID)
	// Estimate EXACTLY the way the live turn does: with the P7 tool-call
	// rows. Passing nil here undercounted by the entire tool transcript —
	// the model's tool calls + their results are often the LARGEST part of
	// the context, which is why the context bar looked "wildly off" (too
	// low) once tool loops existed.
	tcMap, err := toolCallsForMessages(us, hist)
	if err != nil {
		return 0, 0, 0, err
	}
	_, tokens := buildRequest(c, hist, prof, tcMap, skillBlock)
	// The same max rule as the in-turn compaction trigger (see the func
	// doc): the estimate undercounts dense content, so the last real
	// API-reported usage decides when it is larger.
	if c.LastUsageTokens > tokens {
		tokens = c.LastUsageTokens
	}
	maxContext := a.modelMaxContext(c.ActiveModelID)
	return tokens, maxContext, summarizeBudget(maxContext, prof), nil
}

// ContextUsage returns the conversation's prompt size + the model's max
// context (the web context bar's numbers).
func (a *Agent) ContextUsage(handle, convID string) (map[string]any, error) {
	tokens, maxContext, _, err := a.contextUsageStats(handle, convID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"tokens": tokens, "max_tokens": maxContext}, nil
}

// AgentsMDStatus reports, for the UI's staleness hint, whether the conversation's AGENTS.md
// section is still fresh: "ok" = the live workspace file's content
// matches the snapshot (the appended copy is current), "stale" = the file
// changed (or vanished) since the last render — the loaded copy is stale
// and a compaction refreshes it, "none" = not comparable (no rendered
// snapshot yet, or no AGENTS.md at render — nothing was appended).
func (a *Agent) AgentsMDStatus(handle, convID string) string {
	us, err := a.userStore(handle)
	if err != nil {
		return "none"
	}
	conv, err := us.GetConversation(convID)
	if err != nil || conv.SkillBlock == nil || conv.SkillBlockAgentsHash == nil || *conv.SkillBlockAgentsHash == "" {
		return "none"
	}
	_, liveHash, _ := a.workspaceAgentsMD(handle, ActiveWorkspaceID(us, conv.WorkspaceID))
	if liveHash != "" && liveHash == *conv.SkillBlockAgentsHash {
		return "ok"
	}
	return "stale"
}

// LoadedSkill — one row of the conversation's skill set in the form the
// chat UI's loaded-skills popover (the context bar's info icon) renders
// it: name + one-line description + which tier it comes from.
type LoadedSkill struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Scope       string `json:"scope"` // "global" | "harness" | "workspace-local"
	// WorkspaceID — workspace-local skills only: the workspace the skill
	// resolves from. The chat popover's row click opens the skill-viewer
	// modal, and the workspace's skills are matched by name AND workspace
	// (the same skill name can exist in two workspaces).
	WorkspaceID string `json:"workspace_id,omitempty"`
}

// LoadedSkills — the conversation's ACTIVE SET (the keys stored in the
// conversation row) resolved against the live sources and sorted by
// name: the same per-key resolution the model's active skill block
// renders, so the popover never lists a row the model does not see. A
// key whose source is gone (a deleted skill, a workspace-local skill
// whose workspace the set no longer points at, a harness skill the
// build no longer ships) is dropped here — the block's render point
// prunes it from the stored set, and the popover simply never shows a
// row it cannot serve.
func (a *Agent) LoadedSkills(handle, convID string) []LoadedSkill {
	us, err := a.userStore(handle)
	if err != nil {
		return nil
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		return nil
	}
	keys := store.ParseSkillSet(conv.SkillSet)
	wsID := ActiveWorkspaceID(us, conv.WorkspaceID) // the ACTIVE workspace (explicit or default)
	out := make([]LoadedSkill, 0, len(keys))
	for _, key := range keys {
		sk, scope, ok := a.skillContentByKey(us, handle, wsID, key)
		if !ok {
			continue
		}
		row := LoadedSkill{Name: sk.Name, Description: sk.Description, Scope: scope}
		if scope == "workspace-local" {
			// A workspace skill only resolves against the conversation's
			// own pointer (the workspace switch evicts the other
			// workspaces' skills from the set) — the pointer IS the
			// row's match key for the popover's viewer.
			row.WorkspaceID = wsID
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ToolCallInfo is the display form of one tool call attached to an
// assistant message (the UI renders one indicator row per call).
type ToolCallInfo struct {
	Name    string `json:"name"`
	Success bool   `json:"success"`
}

// ConversationMessage is one displayable message from a conversation. The
// store also keeps bevin-internal rows (summary context artifacts, and tool
// rows once tools exist); those are never rendered as chat, so
// ConversationMessages filters to user + assistant only. Reasoning is the
// assistant's stored thinking trace (empty for user messages and turns
// before reasoning persistence). ToolCalls are the P7 sidecar calls the
// row's turn issued (the UI renders an indicator row per call).
// Attachments are the row's P20 attachments (user rows only — the stored
// images + shared location the UI restores on history reload; the
// model-facing marker lines ride in Content unchanged).
type ConversationMessage struct {
	// ID: the row's store id — the thread fork's target key (the
	// "reply in thread" affordance POSTs it to /threads) and the badge's
	// join key (the parent row its thread forked from).
	ID          int64          `json:"id"`
	Role        string         `json:"role"`
	ClientToken string         `json:"client_token,omitempty"`
	Content     string         `json:"content"`
	Reasoning   string         `json:"reasoning,omitempty"`
	ToolCalls   []ToolCallInfo `json:"tool_calls,omitempty"`
	// ThreadID / ThreadReplies: on a PARENT conversation's user/assistant
	// row, the threads forked from it: ThreadID = the thread the badge OPENS (the most recently
	// active one — forking the same row again opens it, not a sibling),
	// ThreadReplies = the total displayable replies across ALL its
	// threads (the live count, nudge-refreshed). Absent on rows without
	// threads and in thread conversations themselves (threads can't nest).
	ThreadID      string `json:"thread_id,omitempty"`
	ThreadReplies int    `json:"thread_replies,omitempty"`
	// Attachments: the P20 rows on this message — user rows: the stored
	// images + the shared location; assistant carrier rows: the mid-turn
	// captures that round generated (the storage attribution). The
	// persistent preview the UI restores on history reload (the image
	// grid under the user bubble / the carrier's tool rows); see the
	// displayMessages header.
	Attachments []store.Attachment `json:"attachments,omitempty"`
	CreatedAt   string             `json:"created_at"`
	// Seq: the row's conversation sequence (0-based, monotonic). The client's
	// lazy loading uses the oldest loaded seq as the scroll-up cursor (the
	// ?before= value for the next page of older messages).
	Seq int `json:"seq"`
	// CompactedFrom / CompactedTo: on a summary row (a context-compaction
	// event), the prompt size in tokens before / after the compaction (0 = a
	// pre-existing summary row, no tokens recorded). The UI renders a
	// summary row as the persistent "Context compacted from X to Y tokens"
	// marker — never as a message bubble. The row's Content is the compacted
	// context (the model-facing summary), shown in a default-collapsed block.
	CompactedFrom int `json:"compacted_from,omitempty"`
	CompactedTo   int `json:"compacted_to,omitempty"`
	// — agentmsg rows (agent messaging v2, spec §7) — the delivery row
	// fields: the UI renders the.msg-system bubble from these (the
	// identity line, the kind chip, the reply pointer, the attach
	// reference, the queue-row id the receipt joins on).
	// FromDisplay: the FROZEN "bevin from conversation <…>" identity
	// line (captured at delivery — a later sender rename never changes
	// a row's provenance).
	FromDisplay string `json:"from_display,omitempty"`
	// AMKind: the message's kind (note | question | result | heartbeat).
	AMKind string `json:"am_kind,omitempty"`
	// AMFromConversation: the sender conversation's id (the audit
	// join; the roster title it resolves to is the identity line).
	AMFromConversation string `json:"am_from_conversation,omitempty"`
	// AMReplyTo: the id of the message this one answers (reply-to
	// addressing) — the UI's "re: #N" chip.
	AMReplyTo *int64 `json:"am_reply_to,omitempty"`
	// AgentMessageID: the consuming queue row's id (the audit join to
	// agent_messages — the state the sender's receipt reports).
	AgentMessageID *int64 `json:"agent_message_id,omitempty"`
}

// displayMessages converts raw store messages into displayable
// ConversationMessages: it attaches the assistant rows' tool calls (P7
// sidecar rows, one query) and the rows' attachments (P20 rows — the
// user rows' image grid + location chip, and the assistant CARRIER rows'
// mid-turn captures: the tail pass writes a capture's P20 row under the
// carrier that generated it, so the UI renders it under that round's tool
// rows; one query for both), and surfaces summary rows as compaction
// markers.
// Shared by the full-history and paged-history paths. An empty assistant row
// WITH calls is the tool-call turn (its text lands on the turn's final reply
// row) — it is INCLUDED so the calls have a place in the flow (the UI renders
// only the indicator rows, no bubble). An empty row WITHOUT calls is a
// genuine empty reply (a reasoning-only completion, or the dropped streamed
// tool call before 7174606): it stays in the history so the user's question
// never looks unanswered, and the UI renders it as "(empty reply)".
func displayMessages(us *store.UserStore, msgs []store.Message) []ConversationMessage {
	var assistantIDs []int64
	var userIDs []int64
	for _, m := range msgs {
		if m.Role == roleAssistant {
			assistantIDs = append(assistantIDs, m.ID)
		} else if m.Role == roleUser {
			userIDs = append(userIDs, m.ID)
		}
	}
	callsByMsg := map[int64][]ToolCallInfo{}
	if len(assistantIDs) > 0 {
		if rows, err := us.ToolCallsForMessages(assistantIDs); err == nil {
			for id, list := range rows {
				for _, r := range list {
					callsByMsg[id] = append(callsByMsg[id], ToolCallInfo{Name: r.Tool, Success: r.Success})
				}
			}
		}
	}
	// The P20 rows the display rows carry (one query): the user rows'
	// uploads + locations, and the assistant carrier rows' mid-turn
	// captures (the storage attribution — a capture rides the carrier row
	// that generated it, so the UI can render it under that round's tool
	// rows instead of the user's bubble).
	attIDs := make([]int64, 0, len(userIDs)+len(assistantIDs))
	attIDs = append(attIDs, userIDs...)
	attIDs = append(attIDs, assistantIDs...)
	attsByMsg := map[int64][]store.Attachment{}
	if len(attIDs) > 0 {
		if rows, err := us.AttachmentsForMessages(attIDs); err == nil {
			attsByMsg = rows
		}
	}
	out := make([]ConversationMessage, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case roleUser, roleAssistant:
			out = append(out, ConversationMessage{ID: m.ID, Role: m.Role, ClientToken: m.ClientToken, Content: m.Content, Reasoning: m.Reasoning, ToolCalls: callsByMsg[m.ID], Attachments: attsByMsg[m.ID], CreatedAt: m.CreatedAt, Seq: m.Seq})
		case roleSummary:
			// A context-compaction event: the UI renders it as a persistent
			// "Context compacted from X to Y tokens" marker in the flow,
			// with the compacted context (the summary) in a default-collapsed
			// block. The from/to token sizes + the summary text ride along.
			out = append(out, ConversationMessage{ID: m.ID, Role: m.Role, Content: m.Content, CreatedAt: m.CreatedAt, Seq: m.Seq, CompactedFrom: m.CompactedFrom, CompactedTo: m.CompactedTo})
		case roleBrowserFlow:
			// A browser-flow card:
			// the content is the card's small JSON payload (text only — the
			// relay invariant). The API layer injects the snapshot's served
			// URL into it (getMessages), the same rule as the attachments.
			out = append(out, ConversationMessage{ID: m.ID, Role: m.Role, Content: m.Content, CreatedAt: m.CreatedAt, Seq: m.Seq})
		case roleAgentMsg:
			// An inter-agent DELIVERY row (agent messaging v2, spec §7):
			// the row IS the delivery — the UI renders the.msg-system
			// bubble (identity line + kind chip + "re: #N" + attach)
			// from the delivery fields, and the wire renderer frames it
			// self-describing (request.go). The Content is the message
			// text (the bubble's body — a long one collapses).
			out = append(out, ConversationMessage{Role: m.Role, Content: m.Content, CreatedAt: m.CreatedAt, Seq: m.Seq, FromDisplay: m.FromDisplay, AMKind: m.AMKind, AMFromConversation: m.AMFromConv, AMReplyTo: m.AMReplyTo, AgentMessageID: m.AgentMessageID})
		case roleVaultFlow:
			// A vault card (vault_set): the card's small JSON payload (the
			// prefill — the value
			// never rides it). Displaying it from history is what keeps the
			// card renderable after navigating away / a page reload: the
			// live vault_flow stream event only reaches the tab that was
			// streaming, so the history endpoint must carry the row (the
			// store's displayable filter already counts it — omitting it
			// here hid the card from every re-render, and a pending card
			// the user can no longer see can never be completed).
			out = append(out, ConversationMessage{ID: m.ID, Role: m.Role, Content: m.Content, CreatedAt: m.CreatedAt, Seq: m.Seq})
		case roleHarnessNotice:
			// A HARNESS NOTICE row (the broken-message replacement's
			// "send a message to continue" notice): display-only — the
			// model never sees it (the inclusion list excludes it), the
			// chat renders it as a system-class row (the UI's
			// renderHistoryMessage).
			out = append(out, ConversationMessage{ID: m.ID, Role: m.Role, Content: m.Content, CreatedAt: m.CreatedAt, Seq: m.Seq})
		}
	}
	return out
}

// attachThreadBadges stamps the thread badge data onto a PARENT
// conversation's message rows:
// a row that a thread forked from carries the thread the badge OPENS
// (the most recently active one — the store orders each origin's threads
// by activity) + the total displayable replies across all of its threads
// (the live count the nudge refreshes). A no-op for thread
// conversations (they have no children — nesting is refused) and for
// rows without threads; a store failure degrades to no badges (the
// history itself is never blocked by the badge data).
func attachThreadBadges(us *store.UserStore, conv *store.Conversation, msgs []ConversationMessage) {
	if conv.ParentConversationID != nil {
		return
	}
	byOrigin, err := us.ThreadsByOrigin(conv.ID)
	if err != nil || len(byOrigin) == 0 {
		return
	}
	for i := range msgs {
		m := &msgs[i]
		if m.Role != roleUser && m.Role != roleAssistant {
			continue
		}
		threads := byOrigin[m.ID]
		if len(threads) == 0 {
			continue
		}
		replies := 0
		for _, ti := range threads {
			replies += ti.Replies
		}
		m.ThreadReplies = replies
		m.ThreadID = threads[len(threads)-1].ID
	}
}

// ConversationMessages returns the displayable messages of the user's
// conversation in seq order. store.ErrNotFound when the conversation is not
// in the user's store.
func (a *Agent) ConversationMessages(handle, convID string) ([]ConversationMessage, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		return nil, err
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		return nil, err
	}
	out := displayMessages(us, msgs)
	attachThreadBadges(us, conv, out)
	return out, nil
}

// RawConversationMessages returns EVERY row of the conversation in seq
// order — the display filter bypassed (the audit forensics view):
// checkin, system, tool rows included. The
// chat's ConversationMessages keeps its filter (the client's dedupe/seq
// machinery assumes it — the two-filter drift is the vault-card
// history-hole lesson, so the raw view is a NEW seam, not a loosened
// one). The rows already persist; this only displays them.
func (a *Agent) RawConversationMessages(handle, convID string) ([]store.Message, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	if _, err := us.GetConversation(convID); err != nil {
		return nil, err
	}
	return us.ListMessages(convID)
}

// ConversationToolCalls returns the conversation's tool calls (EVERY
// call + its result, joined to the carrier's seq) — the "all tool
// calls + tool results" half of the raw forensics payload (the calls
// are not message rows). Same store scoping + conversation check as
// RawConversationMessages (a missing conversation is store.ErrNotFound).
func (a *Agent) ConversationToolCalls(handle, convID string) ([]store.ConversationToolCall, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	if _, err := us.GetConversation(convID); err != nil {
		return nil, err
	}
	return us.ToolCallsForConversation(convID)
}

// ConversationMessagesPaged returns one page of the displayable history (the
// lazy-loading path): the most recent limit messages in seq order, optionally
// restricted to seq < beforeSeq (the scroll-up cursor). hasMore reports
// whether older messages exist — since seq starts at 0, a full page whose
// oldest message is seq 0 is the head of the conversation (no more).
// store.ErrNotFound when the conversation is missing.
func (a *Agent) ConversationMessagesPaged(handle, convID string, limit, beforeSeq int) ([]ConversationMessage, bool, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, false, err
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		return nil, false, err
	}
	msgs, err := us.ListMessagesPaged(convID, limit, beforeSeq)
	if err != nil {
		return nil, false, err
	}
	out := displayMessages(us, msgs)
	attachThreadBadges(us, conv, out)
	// A full page means older messages may still exist; a short page (fewer
	// than limit displayable rows) means the head of the conversation. (The
	// store counts only displayable rows, so the page size is in visible
	// messages — the seq-0 head check would misfire once check-in rows occupy
	// the low seqs.)
	hasMore := len(msgs) == limit
	return out, hasMore, nil
}

// interactiveRepeatN is the L0 repeat threshold for interactive_exec
// jobs (vs the admin-configured N for every other turn). A pty session
// legitimately repeats session management — start/wait/close cycles
// around a long-running command — so the repeat bar is higher there.
const interactiveRepeatN = 10

// npCfgFor returns the detector configuration for the turn on ctx.
// Interactive_exec jobs get the raised repeat threshold; everything
// else gets npCfg unchanged.
func (a *Agent) npCfgFor(ctx context.Context) npCfg {
	cfg := a.npCfg()
	if interactiveTaskFromContext(ctx) {
		cfg.N = interactiveRepeatN
		if cfg.W < cfg.N {
			cfg.W = cfg.N // N is clamped to W by newNoProgress; keep L0 reachable
		}
	}
	return cfg
}

// npCfg returns the no-progress detector's configuration for a turn. The
// DETECTION params (N, W, K) come from the admin config (server.toml
// [no_progress] — read fresh each turn, so an admin edit applies on the next
// turn without a restart, like the model slots). The CONFIDENCE params
// (weights, decay, threshold) are the named internal defaults — the harness's
// risk model, a design decision rather than a per-deployment dial. Zero/invalid
// detection values are sanitized to the defaults by newNoProgress (a partial
// config must not disable the detector). The Enabled toggle is read the same
// fresh way, so an admin save applies from the next turn (and from the next
// re-created accumulator mid-turn) without a restart.
func (a *Agent) npCfg() npCfg {
	d := defaultNPCfg()
	a.cfgMu.Lock()
	c := a.cfg.NoProgress
	a.cfgMu.Unlock()
	return npCfg{
		Enabled:   c.IsEnabled(),
		N:         c.RepeatN,
		W:         c.Window,
		K:         c.StateK,
		WL0:       d.WL0,
		WL1:       d.WL1,
		WDecl:     d.WDecl,
		WDecline:  d.WDecline,
		WMiss:     d.WMiss,
		Decay:     d.Decay,
		Threshold: d.Threshold,
	}
}

// checkinText is the neutral, PERSISTENT check-in the harness appends (as a
// roleCheckin row — in the model's request, filtered from the UI) when a
// no-progress layer fires: it REQUIRES the model to call report_progress on
// its next reply. It is phrased neutrally (a status check, not an accusation)
// so it doesn't bias the model, and it is persistent (a stored, tail-appended
// row — prefix-safe, unlike a system-prompt change) so the model sees the
// trigger when it responds and its % declaration doesn't dangle with no cause.
const checkinText = "Check-in: call report_progress before your next action — your honest estimated completion percent and your next step (a low or declining percent is useful information, not a failure)."

// continuationCheckinText is the persistent check-in the harness appends
// (as a roleCheckin row) when a profile with ContinuationRetries > 0
// returns a text-only reply after tool work that is not a trusted done.
// It names the model's own last progress declaration (or its absence)
// so the probe argues from declared state, not from the reply's text:
// make the next tool call, or update report_progress honestly. The next
// call decides.
func continuationCheckinText(np *noProgress) string {
	base := "Continuation check: your last reply carried no tool call, so the turn would have ended. If work remains, make the next tool call now; if you are done, update report_progress to 100% and give the final answer."
	if !np.hasPct {
		return base + " No progress declaration has landed this turn."
	}
	if np.lastNextStep != "" {
		return fmt.Sprintf("%s Your last declaration was %d%% — next step: %s.", base, np.lastPct, np.lastNextStep)
	}
	return fmt.Sprintf("%s Your last declaration was %d%%.", base, np.lastPct)
}

// stoppedNotice is the "stopped, not done" text appended to the reply when the
// turn ends on the no-progress confidence threshold: the user must know the
// trajectory was STOPPED (and the indicators), not silently cut off as if the
// answer were complete. It is appended to the reply text (persisted with the
// assistant row and streamed as part of it) so it reaches both the streaming
// and non-streaming paths.
func stoppedNotice(np *noProgress) string {
	var b strings.Builder
	b.WriteString("\n\n---\n")
	fmt.Fprintf(&b, "Bevin stopped this turn: no observed progress (confidence %d%%). ", int(np.confidence()*100+0.5))
	if s := np.signals(); len(s) > 0 {
		b.WriteString("Indicators: " + strings.Join(s, "; ") + ". ")
	}
	b.WriteString("The work is not finished — you can give more specific direction, or ask bevin to continue from here.")
	return b.String()
}

// persistTurnFailure leaves a visible marker when a turn dies on an
// unrecoverable error (a failed model call, a failed compaction). Without
// it the error only reaches the server console and the (possibly already
// gone) stream — the conversation would show a user message and then
// SILENCE, indistinguishable from "still thinking" (a
// model-stream failure left a turn with no final reply and no trace of
// why). Task-owned conversations are skipped: the task runner settles
// them with its own (job-framed) "The run failed" row.
func (a *Agent) persistTurnFailure(us *store.UserStore, conv *store.Conversation, err error) {
	if conv.OwnerTaskID != nil && *conv.OwnerTaskID != "" {
		return
	}
	_, _ = us.AppendMessage(conv.ID, roleAssistant, "The reply failed: "+err.Error(), "", "", nil)
}

// turnKind is a turn's origin: the user's own message, a wake (an
// agent message arrived, or the idle reflection sweep woke the
// conversation), or a task-work opening. The reflection nudge's
// "real work" bar counts user turns only — harness turns never stamp,
// so reflection work can never re-arm itself.
type turnKind int

const (
	turnKindUser turnKind = iota
	turnKindWake
	turnKindTask
	turnKindReflectionWake
)

// Every conversation row persisted below goes through the user store's
// AppendMessage, which fires the multi-device nudge (UserStore.AfterAppend,
// wired to NotifyMessage in userStore) — a nudge is owed for ANY persisted
// row, and the store-level hook means no persistence site can miss it (the
// client pulls from the store and reconciles, rendering whatever roles it
// renders).
// runTurn is the shared logic for Turn (non-streaming, emit=nil) and
// TurnStream (streaming, emit!=nil). It persists the user message, builds the
// request (frozen system prompt + latest context summary + raw turns since
// that summary), pre-compacts if the prompt is over budget, calls the active
// model (p.Chat when emit is nil, p.Stream otherwise — emitting deltas via
// emit), persists the assistant reply, and post-compacts if the prompt (now
// including the reply) exceeds the budget. Compaction folds the raw turns
// since the latest summary into a new chained summary (stored as
// role=summary); full history is retained. The post-compact prefers the
// API-reported usage (res.Usage — from the final SSE chunk when streaming)
// and falls back to the char/4 estimate. A compaction failure is not fatal
// (the reply is already persisted) — it is logged + the next turn retries.
// Returns the reply text + the conversation id.
// newReplyToken mints a reply row's identity token (the assistant-row
// twin of the user send's client_token): random, unique per reply. The
// UI binds its live bubble by it at ReplyStart and the sync pull adopts
// the persisted row by it — no content or reasoning guessing.
func newReplyToken() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b)
}

func (a *Agent) runTurn(ctx context.Context, handle, convID, userText string, images []TurnImage, loc *TurnLocation, queueID int64, emit func(provider.Chunk) error) (convIDOut string, reply string, err error) {
	// Turn timing (turntiming.go): one structured perf line per model
	// call and one turn.done summary on every exit — the defer reads
	// the named returns, so early returns are covered too. fallbackModel
	// is the pin, used only when no model call ran.
	tt := newTurnTiming()
	fallbackModel := ""
	defer func() {
		status := "ok"
		if err != nil {
			status = "error"
		}
		tt.logDone(handle, convID, fallbackModel, status, err, len(reply))
	}()
	// The conversation id rides the ctx for the memory tools'
	// per-conversation state (remember's provenance) — harness plumbing,
	// see memorytools.go.
	ctx = context.WithValue(ctx, ctxConversationKey, convID)
	// The turn's SSE writer rides the ctx the same way — the
	// compact_context tool's compaction emits the live "Compacting
	// context…" indicator through it (see ctxEmitKey; nil for
	// non-streaming turns, where there is no viewer).
	ctx = context.WithValue(ctx, ctxEmitKey, emit)
	storeStart := time.Now()
	us, err := a.userStore(handle)
	if err != nil {
		return "", "", err
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		return "", "", err
	}
	tt.storeMS = time.Since(storeStart)
	fallbackModel = conv.ActiveModelID
	// The reflection nudge's count (REFLECTION NUDGE): the tool calls
	// the turn issues — when the turn settles after clearing the "real
	// work" bar, it stamps the conversation for the next turn start
	// (or the idle sweep).
	turnToolCalls := 0
	var turnToolNames []string
	var queuedHeadID int64
	var queuedHeadToken string // the delivered row's client token (the ROW-IDENTITY contract)
	if queueID != 0 {
		// The INTERACTIVE turn: the turn's input is the head of the
		// conversation's queue (P27) — strict FIFO (a survivor row from
		// an earlier errored/aborted turn precedes the just-sent row
		// and leads; the just-sent row then rides the first boundary).
		// Resolved NOW (the row is the source of truth — an edit or
		// delete that landed while the turn waited for its slot wins)
		// so the turn's image set and the user-row persistence both
		// see the row's images.
		queueStart := time.Now()
		head, qerr := us.PeekQueuedUserMessage(convID)
		tt.queueMS = time.Since(queueStart)
		if qerr != nil {
			return conv.ID, "", qerr
		}
		if head == nil {
			// Empty queue (the just-sent row was deleted before the
			// turn started) — the turn carries no user message.
			return conv.ID, "", errQueuedCanceled
		}
		queuedHeadID = head.ID
		queuedHeadToken = head.DeliveryToken()
		userText = head.Content
		images = queuedImagesToTurnImages(head.Images)
		loc = queuedLocationToTurnLocation(head.Location)
	}
	// MUTABLE and ALWAYS created (even for a turn with no user images —
	// a device_screen capture must be attachable on any turn): a capture
	// joins mid-turn (addTurnImage), so it is analyzable in the same
	// turn it was taken AND lands in the turn's persisted attachments.
	ctx = context.WithValue(ctx, ctxTurnImagesKey, newTurnImageSet(images))
	// The ACTIVE SKILL SET's block floats at the head of this request's
	// message list (the SKILL SYSTEM section's re-injection — see
	// activeSkillBlock for the placement: after the compaction message,
	// never the prefix-cached system prompt).
	skillStart := time.Now()
	skillBlock := a.activeSkillBlock(us, handle, convID)
	tt.skillMS = time.Since(skillStart)
	p, ok := a.providerFor(conv.ActiveModelID)
	if !ok {
		return conv.ID, "", fmt.Errorf("no enabled provider for active model %q", conv.ActiveModelID)
	}
	// Persist the user message first, so history is always durable/consistent.
	// A turn with attached images persists the attachment marker — as the
	// whole row when the message is image-only, or as a line under the
	// user's text when text and images ride together: the transcript must
	// carry the images on EVERY turn the user attached them (the marker
	// names each by its PATH — the perception tools' addressing argument
	// — or by name for a bytes-only legacy row), or the model has no
	// signal that any image exists to analyze. The image's PERSISTENT
	// record is written a step later (persistTurnAttachments — the
	// pointer row for a chat upload, the disk file + P20 row for a
	// capture, best-effort); the marker stays the model-facing form. A
	// shared
	// location persists as a marker line the same way (it IS text — the
	// coordinates), so it rides the wire to the model exactly as stored,
	// and the geo tools can use the exact coordinates (the CHAT LOCATION
	// SHARING section); its precise record additionally lands as a P20
	// location row (no disk file — the store is the record, in the data dir).
	persistStart := time.Now()
	wakeTrigger, wakeKind, isWake := wakeTriggerFromContext(ctx)
	isTaskTurn := taskWorkFromContext(ctx)
	kind := turnKindUser
	switch {
	case isWake && wakeKind == wakeKindReflection:
		kind = turnKindReflectionWake
	case isWake:
		kind = turnKindWake
	case isTaskTurn:
		kind = turnKindTask
	}
	if isWake {
		// The WAKE turn (agent messaging v2, spec §5): the turn's content
		// is the trigger — a harness injection, appended as a
		// roleCheckin row (user-role on the wire, filtered from the UI;
		// never a user row — the trigger is not user speech, and a fake
		// user bubble would lie about who spoke). No user row is
		// appended, nothing to index or persist: the pending agent
		// messages announceTurnStart delivers (below) are the cargo.
		if _, err := us.AppendMessage(convID, roleCheckin, wakeTrigger, "", "", nil); err != nil {
			return conv.ID, "", err
		}
	} else {
		// The TASK WORK turn (tasks.go, marked via the ctx): the
		// opening is the task's work message — a harness instruction,
		// persisted as a roleTask row (user-role on the wire, the task
		// conversation's audit row — never a user row: a fake user
		// bubble would lie about who spoke, the wake trigger's rule).
		// The own role is also the filter key: it keeps the boilerplate
		// opening OUT of the vector index (IndexMessage indexes user +
		// assistant rows only — the task's real transcript, the model's
		// own replies, stays indexed) and out of the turn-start nudge
		// (announceTurnStart skips it).
		turnRole := roleUser
		if isTaskTurn {
			turnRole = roleTask
		}
		// Row identity (the ROW-IDENTITY contract): the turn's user row
		// is persisted under the name the client gave it — the token
		// the delivered queue row carries (for an idle-queue send, the
		// just-sent row: the head IS the send). The "user" event echoes
		// it and /messages carries it, so every binder (the stream
		// event, the in-stream pull, the sync) matches the on-screen
		// row by KEY — no positional adoption, no snapshot timing.
		var clientToken string
		if queueID != 0 {
			clientToken = queuedHeadToken
		}
		userMsg, err := us.AppendMessageWithClientToken(convID, turnRole, storedUserText(userText, images, loc), "", "", nil, clientToken)
		if err != nil {
			return conv.ID, "", err
		}
		// Row identity (the sync dedupe): the UI's optimistic user row
		// tags itself with the persisted seq the moment it is known —
		// no late/positional mapping, no adoption guesswork.
		if emit != nil {
			chunk := provider.Chunk{UserSeq: &userMsg.Seq}
			if queueID != 0 {
				// The delivered queue row's identity (the client's
				// queued-row dedupe — see provider.Chunk.QueueRowID):
				// the mark pops the row from the queue a moment later,
				// but a client snapshot taken before the mark still
				// lists it.
				qid := queuedHeadID
				chunk.QueueRowID = &qid
				// The client's name for the row (the optimistic row's
				// data-pid) — the binder's key (see provider.Chunk.
				// ClientToken). Absent when the client sent none.
				if tok := queuedHeadToken; tok != "" {
					chunk.ClientToken = &tok
				}
			}
			if err := emit(chunk); err != nil {
				return conv.ID, "", err
			}
		}
		if !isTaskTurn {
			// The task opening is never indexed (see above) — its
			// boilerplate would self-match 0.95+ into every later
			// task's relevance nudge (the observed self-match
			// pathology). IndexMessage's role gate would skip it too;
			// the explicit skip keeps the cost out as well.
			a.indexMessage(ctx, handle, userMsg, conv.Title)
		}
		// IMAGE PERSISTENCE: the turn's attachments commit to the conversation's
		// persistent store (the disk file + P20 row per image, the P20
		// location row for a shared location — best-effort, see
		// persistTurnAttachments). This pass covers the TURN-START SNAPSHOT —
		// the user's uploads + location; the mid-turn captures (a
		// device_screen, a browser screenshot) join the turn image set LATER,
		// during the tool calls, and commit at turn end (the tail pass below —
		// the conversation must replay the whole turn: a capture is part of
		// it, and the turn-start pass ran before any tool call could add one).
		startImgs := turnImagesFromContext(ctx)
		a.persistTurnAttachments(handle, convID, userMsg, startImgs, loc, 0)
		// The TAIL pass (a defer — every exit path, including a turn that
		// errors after a capture, persists the capture): the mid-turn
		// additions the snapshot above could not see.
		defer a.persistMidTurnAttachments(ctx, handle, convID, userMsg, len(startImgs))
		if queueID != 0 {
			// The P23 idiom: the delivered mark follows the persisted
			// row (a store failure here never affects the turn — the row
			// is durable).
			if merr := us.MarkQueuedUserMessageDelivered(queuedHeadID); merr != nil {
				log.Printf("bevin: queue delivered-mark %s %d: %v", convID, queuedHeadID, merr)
			}
			if a.onQueueDelivery != nil {
				a.onQueueDelivery(handle, convID)
			}
		}
	}
	tt.persistMS = time.Since(persistStart)
	// Turn-start awareness (concurrent-instances, layers 2+4): this
	// conversation is in-flight for the turn's duration (its siblings'
	// rosters show it as running), and the roster delta + the queued
	// sibling messages (as first-class agentmsg rows) + the sender
	// receipts + purpose nudge are announced when any is new (see
	// announceTurnStart).
	a.enterInflight(handle, convID)
	// A turn that STARTS now has everything delivered so far in its
	// history — a delivered-at-send message's owed wake is paid by this
	// turn (no redundant wake at its end).
	a.tasks.clearOwedWake(convID)
	defer func() {
		a.leaveInflight(handle, convID)
		// The turn-END wake trigger (spec §5.2): the conversation's
		// in-flight status has just cleared — pending inbound that
		// arrived MID-TURN (a reply to a message delivered at this
		// turn's start; a send that deferred on the in-flight guard)
		// gets its wake NOW. No timers: this is the event. A no-op
		// when nothing is pending or within spacing (maybeWake's
		// checks).
		a.wakeAfterTurn(handle, convID)
	}()
	if err := a.announceTurnStart(ctx, us, handle, convID, userText, conv, emit); err != nil {
		return conv.ID, "", err
	}
	// The conversation's active model's profile drives the request builder
	// (its model-facing decisions — see buildRequest); it is resolved once
	// per turn from live config.
	// The model this turn's calls go out on (starts as the conversation's
	// active model). A provider-down failover (PROVIDER HEALTH) may switch
	// it to a fallback for the rest of the turn — the switch is per-turn
	// and sticky across the tool loop; the conversation's active-model row
	// is UNCHANGED (a recovered provider takes over from the next turn).
	usedModelID := conv.ActiveModelID
	// QUEUE MIGRATION (the 10-second rule, the scheduler side): the job
	// waited more than QueueMigrateAfter behind a full home pool and the
	// scheduler granted it a slot in another endpoint's pool of the SAME
	// upstream model (the grant stamp carries the pool's catalog entry).
	// The turn runs on that endpoint for its duration — per-turn, like the
	// provider-down failover: the conversation's active-model row is
	// UNCHANGED (the home endpoint takes over from the next turn) and the
	// KV cache starts fresh on the other backend (same trade). The model
	// NEVER changes this way — a grant on the home pool (the common path)
	// changes nothing here.
	if g, okg := queueGrantFromContext(ctx); okg && g.model != conv.ActiveModelID {
		if p2, okp := a.providerFor(g.model); okp {
			name := a.displayNameFor(conv.ActiveModelID)
			endpoint := a.modelBaseURL(g.model)
			if endpoint == "" {
				endpoint = g.model
			}
			notice := fmt.Sprintf("The %s queue was full for %s; this reply ran on the %s endpoint.",
				firstNonEmpty(name, conv.ActiveModelID), g.waited, endpoint)
			if g.routed {
				// The job's own pool was not routable (known-down): this is
				// a re-route, not a queue-full migration.
				notice = fmt.Sprintf("The %s endpoint is unavailable; this reply ran on the %s endpoint.",
					firstNonEmpty(name, conv.ActiveModelID), endpoint)
			}
			if _, nerr := us.AppendMessage(convID, roleHarnessNotice, notice, "", "", nil); nerr != nil {
				log.Printf("bevin: queue-migration notice %s: %v", convID, nerr)
			}
			log.Printf("bevin: turn %s queue-migrated %s → %s (queued %v, routed %v)", convID, name, endpoint, g.waited, g.routed)
			usedModelID, p = g.model, p2
		} else {
			log.Printf("bevin: turn %s queue-migration target %s gone from the config — the turn runs on %s", convID, g.model, conv.ActiveModelID)
		}
	}
	prof := a.profileFor(usedModelID)
	apiName := a.modelAPIName(usedModelID)
	modelID := usedModelID
	// poolID tracks the pool the job's slot is in (the initial grant's
	// pool, updated on every yield re-grant): the yield decision checks
	// THIS pool's queue, and a re-grant into a different pool rebinds
	// the turn to that pool's provider below.
	poolID := usedModelID
	// failoverRetried: the provider-down failover retried a call AT MOST
	// ONCE per turn (a second failure surfaces — no failover loops).
	failoverRetried := false
	// The tool loop (WS1): while the model's answer carries tool calls, the
	// harness persists the assistant row + executes each call SEQUENTIALLY
	// (v1: parallel calls are out of scope) + records each outcome on its
	// P7 row, and calls the model again — the tool transcript is just
	// history on the next iteration (re-read from the store, so the request
	// builder's compaction/selection applies to it unchanged). The loop has NO
	// hard count cap: it stops when the no-progress confidence accumulator
	// crosses its threshold (the model is stuck). The request keeps its tools;
	// post-stop tool calls are recorded but not executed (see the np state
	// below). With an empty registry the loop body never fires and the turn is
	// exactly today's single call.
	// wireTools (not tools.Wire) builds the per-turn list: web_search is
	// filtered out while disabled/unconfigured, advance_task out of
	// non-task conversations, and web_browser carries the matching search
	// note (see wireTools).
	wireTools := a.wireTools(us, conv, handle)
	// The security-review conversation:
	// its turn suppresses the no-progress check-in (the reviewer's
	// surface has no report_progress — a check-in demanding it would be
	// a demand the reviewer cannot satisfy) and persists the final
	// reply under the report role (invisible to the model's context and
	// the chat display — zone 2 reads it).
	reviewConv := a.isSecurityReviewConversation(us, conv)
	var res *provider.Result
	// lastUsage: the API-reported TotalTokens of the most recent model
	// call (0 until the backend reports usage) — SEEDED with the
	// conversation's persisted measurement from the PRIOR turn, so the
	// pre-turn trigger gets the same real-measurement floor as the in-loop
	// one. It is a lower bound on the next call's prompt (history only
	// grows) and — unlike the char/4 estimate — a true measurement of the
	// context the model actually consumed. It feeds the compaction trigger
	// so a long context compacts on REAL prompt size, in time, instead of
	// on an estimate that undercounts dense content.
	lastUsage := 0
	if conv.LastUsageTokens > 0 {
		lastUsage = conv.LastUsageTokens
	}
	// compactRetried: the overflow backstop (below) force-compacts + retries
	// a context-overflow call AT MOST ONCE per turn — no retry loops.
	compactRetried := false
	// brokenRetried: the 5xx drop-retry (the broken-message recovery — the
	// provider 500s a request whose payload it cannot encode: a malformed
	// tool call the model emitted, which bricks the conversation, no user
	// message can advance a history the provider rejects). The FIRST 5xx
	// drops the suspect carrier (the newest assistant row carrying tool
	// calls) and retries from the store; a SECOND 5xx in the same turn means
	// the model emitted a broken message again — the harness replaces it
	// with the UI-only notice and ends the turn. No drop loops.
	brokenRetried := false
	// dudRetried: the empty-response recovery (the model answered a
	// successful call with NOTHING — no text, no reasoning, no tool call —
	// which left alone the loop takes for the final answer and the turn
	// ends with an "(empty reply)" row: the work stops). The FIRST dud
	// re-issues the conversation (the dud was never persisted — nothing to
	// drop — and the request goes out again unchanged); a SECOND dud in the
	// same turn ends it with the UI-only notice. No retry loops.
	dudRetried := false
	// lengthRetried: the length-overflow recovery (the model hit the
	// request builder's output-token cap — the completion came back cut
	// off with a length stop reason). The FIRST overflow re-issues the
	// conversation (the truncated completion was never persisted —
	// nothing to drop — and the request goes out again unchanged); a
	// SECOND overflow in the same turn ends it with the UI-only notice.
	// No retry loops.
	lengthRetried := false
	// continuationProbed: how many continuation probes this stall
	// episode has spent (the profile's ContinuationRetries budget). A
	// probe persists the text-only reply as a mid-turn row and appends
	// a declaration-aware check-in; the next call decides. The budget
	// resets when a call executes an action tool (work resumed — a new
	// episode), not when it only re-declares progress.
	continuationProbed := 0
	// lastAcceptedSeq: the newest row in the last SUCCESSFUL model call's
	// request (-1 = no successful call yet this turn) — the 5xx suspect
	// boundary: a carrier persisted after it is the row the provider
	// rejected; a carrier already in an accepted request was not the 5xx's
	// cause (the provider took that payload) and stays put (a transient 5xx
	// must not drop a good row).
	lastAcceptedSeq := -1
	// The no-progress / stuck-detection state: REPLACES the hard maxToolIterations cap. The turn
	// stops when the accumulated no-progress CONFIDENCE crosses a threshold
	// (the model is stuck), not at an arbitrary count (which cut "long but
	// progressing" and "stuck" alike). Fresh each turn.
	np := newNoProgress(a.npCfgFor(ctx))
	stopped := false         // the turn ended on the no-progress confidence threshold
	persistedInLoop := false // the reply row was persisted inside the loop (runaway)
	// replyToken: the current model call's reply-row identity (minted at
	// ReplyStart, stamped on the call's assistant AppendMessage, cleared
	// once consumed). The UI binds its live bubble by it at render time.
	replyToken := ""
	// threadOriginalModelID: the parent conversation's model, resolved
	// once when the thread's first-message force fires. The forced
	// compaction runs on it (see below); "" = no distinct original
	// model (same model, or the parent is gone/unreadable).
	var threadOriginalModelID string
	threadOriginalResolved := false
	tt.markSetup()
	for iter := 0; ; iter++ {
		tools := wireTools
		if np.stopped() {
			// A queued user message RESCINDS the stop (the user's new
			// input can alter the trajectory - it's how the user breaks
			// a no-progress state): deliver it at this boundary, reset
			// the accumulator, and keep the tools. The stop proceeds
			// only when the queue is empty or the head is held.
			if delivered, derr := a.deliverQueuedHead(ctx, us, handle, convID, conv); derr != nil {
				a.persistTurnFailure(us, conv, derr)
				return conv.ID, "", derr
			} else if delivered {
				np = newNoProgress(a.npCfgFor(ctx))
			}
		}
		if np.stopped() {
			stopped = true
		}
		buildStart := time.Now()
		hist, err := us.ListMessages(convID)
		if err != nil {
			return conv.ID, "", err
		}
		tcMap, err := toolCallsForMessages(us, hist)
		if err != nil {
			return conv.ID, "", err
		}
		req, tokens := buildRequest(conv, hist, prof, tcMap, skillBlock)
		req.Tools = tools
		tt.addBuild(time.Since(buildStart))
		// Pre-compact trigger: the LARGER of the char/4 estimate and the
		// previous model call's real API-reported usage (lastUsage). The
		// estimate undercounts dense content — web pages, JSON tool
		// transcripts and replayed reasoning traces tokenize closer to
		// ~3 chars/token than the 4-char rule, so on a long tool loop it can
		// sit well below the real prompt size while the real context runs
		// out; lastUsage is the only true measurement, and it is a lower
		// bound on this call's prompt (history only grows within a turn), so
		// max() never under-triggers. When the backend reports no usage,
		// lastUsage is 0 and the estimate alone decides (the pre-usage
		// fallback).
		trigger := tokens
		if lastUsage > trigger {
			trigger = lastUsage
		}
		// THREAD FIRST-USER-MESSAGE FORCE: the copied prefix's forced
		// fold (the fork runs no model call, so this first turn's
		// compaction is the prefix's only fold — the thread starts from
		// lean context by design, over OR under budget). The condition
		// is position-independent (mid-turn rows — tool results, queued
		// deliveries — can't hide it): the first row after the fork
		// exists (a user row at seq origin+1) and no reply or fold has
		// anchored after the origin yet (an assistant or summary row
		// with a greater seq). It holds across the first turn's
		// iterations until the first reply row lands, and is false from
		// the second message on (a compaction failure ends the turn, and
		// the next message re-triggers the fold — the budget gate + the
		// overflow backstop stand as backstops).
		firstThreadMessage := conv.ParentConversationID != nil && conv.OriginSeq >= 0
		if firstThreadMessage {
			sawFirst, anchored := false, false
			for _, m := range hist {
				if m.Seq == conv.OriginSeq+1 && m.Role == roleUser {
					sawFirst = true
				}
				if m.Seq > conv.OriginSeq && (m.Role == roleAssistant || m.Role == roleSummary) {
					anchored = true
				}
			}
			firstThreadMessage = sawFirst && !anchored
		}
		if trigger > summarizeBudget(a.modelMaxContext(usedModelID), prof) || firstThreadMessage {
			// Pre-compact: the prompt is over budget before the call — or
			// this is the thread's first user message (the forced fold
			// above; force=true below). Fold the older turns (incl. this
			// message) into a summary so the call starts lean.
			// tools = this iteration's wire list (nil on the no-progress
			// stop): the checkpoint request must carry the SAME array —
			// a different one invalidates the cached prefix.
			// THREAD FIRST-MESSAGE MODEL: when the thread was forked
			// with a different model selected, the forced fold runs on
			// the ORIGINAL conversation's model, not the selected
			// one — its prefix cache is warm there, so the checkpoint
			// starts from a cache hit instead of a cold prefill on
			// the new model. The parent's ActiveModelID is only its
			// PIN: a re-route never repins it, it moves the
			// conversation to a twin pool and records that backend
			// as the KV holder. So resolve the parent through the
			// same holder rule runScheduled uses (kvHolderPoolFor:
			// the healthy twin serving the pin's upstream model on
			// the parent's tracked KV backend), falling back to the
			// pin when there is no distinct holder. The reply below
			// still runs on usedModelID (the selected model): only
			// this compaction call borrows the original model's
			// provider/profile/budget, and the summary row records
			// it as the producer. Unresolvable or unavailable
			// original model falls back to the selected model — the
			// fold still runs.
			compactP, compactModelID, compactProf := p, usedModelID, prof
			if firstThreadMessage && !threadOriginalResolved {
				threadOriginalResolved = true
				if conv.ParentConversationID != nil {
					if parent, perr := us.GetConversation(*conv.ParentConversationID); perr == nil && parent.ActiveModelID != "" {
						if holder := a.kvHolderPoolFor(handle, *conv.ParentConversationID, parent.ActiveModelID); holder != "" && holder != usedModelID {
							threadOriginalModelID = holder
						} else if parent.ActiveModelID != usedModelID {
							threadOriginalModelID = parent.ActiveModelID
						}
					}
				}
			}
			if firstThreadMessage && threadOriginalModelID != "" {
				if cp, okp := a.providerFor(threadOriginalModelID); okp {
					compactP, compactModelID, compactProf = cp, threadOriginalModelID, a.profileFor(threadOriginalModelID)
				}
			}
			compactStart := time.Now()
			_, _, _, cerr := a.compactIfNeeded(ctx, us, handle, conv, compactP, compactModelID, trigger, compactProf, firstThreadMessage, tools, emit)
			tt.addCompact(time.Since(compactStart))
			if cerr != nil {
				a.persistTurnFailure(us, conv, cerr)
				return conv.ID, "", cerr
			}
			// The prompt just shrank (or there was nothing to fold) — the
			// previous call's usage is no longer a bound on it; the next
			// iteration's fresh estimate + usage take over.
			lastUsage = 0
			buildStart := time.Now()
			hist, err = us.ListMessages(convID)
			if err != nil {
				return conv.ID, "", err
			}
			tcMap, err = toolCallsForMessages(us, hist)
			if err != nil {
				return conv.ID, "", err
			}
			req, _ = buildRequest(conv, hist, prof, tcMap, skillBlock)
			req.Tools = tools
			tt.addBuild(time.Since(buildStart))
		}
		// Call the model (non-streaming or streaming). The wire request carries
		// the provider-side model name, not the internal ID (they differ
		// whenever the upstream name slugs to something else). The wire
		// request ALWAYS carries the conversation id (the KV-cache key —
		// every conversation's calls are cache-managed, system-owned
		// included: their cache is released when the owning task settles —
		// see the settle-release in tasks.go).
		// The call runs under a per-call context the health monitor can
		// cancel (cancelInflightCalls): the endpoint's death is proven by
		// the probe's own connection, so a turn blocked on a dead
		// connection is cut at the flip and fails over — it does not wait
		// on a read nothing on the call side can break.
		callCtx, callCancel := context.WithCancel(ctx)
		inflight := a.registerInflightCall(usedModelID, callCancel)
		defer func() {
			callCancel()
			a.deregisterInflightCall(usedModelID, inflight)
		}()
		callStart := time.Now()
		var firstDeltaAbs time.Duration
		firstDeltaSet := false
		if emit == nil {
			res, err = p.Chat(callCtx, apiName, req)
			// Non-streaming: the whole response arrives at once, so
			// the first delta is the call's completion.
			firstDeltaAbs, firstDeltaSet = time.Since(tt.start), true
		} else {
			// Row identity: a new reply row begins (the UI's row-boundary
			// signal — a tool-less reply emits no tool event). Mint the
			// row's identity token now, before the call runs: the UI
			// binds its fresh bubble by it, and the persist below
			// stamps it on the row.
			replyToken = newReplyToken()
			if err := emit(provider.Chunk{ReplyStart: true, ReplyToken: replyToken}); err != nil {
				return conv.ID, "", err
			}
			// First-delta probe: stamp the first content chunk
			// (text, reasoning, or a tool fragment) so the perf log
			// can separate prefill/queue time from generation time.
			timedEmit := func(c provider.Chunk) error {
				if !firstDeltaSet && (c.TextDelta != "" || c.ReasoningDelta != "" || len(c.ToolCallDeltas) > 0) {
					firstDeltaAbs, firstDeltaSet = time.Since(tt.start), true
				}
				return emit(c)
			}
			res, err = p.Stream(callCtx, apiName, req, timedEmit)
		}
		if !firstDeltaSet {
			firstDeltaAbs = time.Since(tt.start)
		}
		// Call-relative first delta: the turn-relative stamp minus the
		// call's offset from the turn start (decode_ms = total - this).
		tt.recordModelCall(handle, convID, iter, usedModelID, firstDeltaAbs, firstDeltaAbs-callStart.Sub(tt.start), time.Since(callStart), res, err)
		err = a.reexpressHealthCancel(err, usedModelID, inflight)
		if err != nil {
			if isModelUnavailable(err) {
				// The provider reports the model is unavailable — auto-disable it
				// (independent of the admin's Enabled flag) so new conversations
				// stop routing to it. A later successful attempt re-enables it.
				a.SetModelAutoDisabled(usedModelID, true)
			}
			if !failoverRetried && a.isProviderDown(err, usedModelID) {
				// PROVIDER HEALTH failover: the call died on a provider-level
				// failure (the endpoint, not the payload). Mark the model
				// down FIRST (the re-route's candidates are health-filtered,
				// and the probe confirms or clears within its cycle), then
				// the job gives up its slot and re-enters the queue for the
				// scheduler to re-route (ReRoute): a slot in a satisfying
				// pool (the same upstream model — other than the pool that
				// failed, and, when the ENDPOINT is down, other than pools
				// on the same base URL: a different key hits the same dead
				// server), where the retry runs on THAT pool's model and
				// the job is accounted in the pool it actually runs in (the
				// dashboard cannot desync; the pool-exit save fires on the
				// release). When no same-model pool exists at all — or the
				// turn runs outside a scheduler job — the last resort
				// stands: the inline pickFallbackModel (another healthy
				// main model) takes over the turn. A harness notice
				// (display-only; the model never sees it) is persisted and
				// the loop re-enters: the request is rebuilt from the
				// fallback's profile and the call goes out again. One
				// failover per turn (failoverRetried) — a second failure
				// falls through to the error paths below. A mid-stream
				// death leaves its partial row behind (the notice below
				// explains it; the retry's ReplyStart starts the fresh
				// row — the UI's existing row-boundary signal).
				a.markModelUnhealthy(usedModelID, err)
				exclURL := ""
				if endpointDownError(err, a.endpointUnhealthy(usedModelID)) {
					exclURL = a.modelBaseURL(usedModelID)
				}
				newModelID := ""
				if reroute := ReRouteFromContext(ctx); reroute != nil {
					if pool, rerr := reroute(exclURL); rerr == nil {
						newModelID = pool
					} else if !errors.Is(rerr, errNoReroute) {
						// The turn was canceled (a user abort is not a
						// provider failure — no failover): surface it.
						return conv.ID, "", rerr
					}
				}
				if newModelID == "" {
					newModelID = a.pickFallbackModel(usedModelID, trigger, endpointDownError(err, a.endpointUnhealthy(usedModelID)))
				}
				if newModelID != "" {
					if fp, okp := a.providerFor(newModelID); okp {
						oldName := a.displayNameFor(usedModelID)
						newName := a.displayNameFor(newModelID)
						if _, nerr := us.AppendMessage(convID, roleHarnessNotice,
							fmt.Sprintf("Provider %s is unavailable (%s); this reply was generated by %s.",
								firstNonEmpty(oldName, usedModelID), oneLine(err.Error()), firstNonEmpty(newName, newModelID)),
							"", "", nil); nerr != nil {
							log.Printf("bevin: failover notice %s: %v", convID, nerr)
						}
						usedModelID, p, prof, apiName, modelID = newModelID, fp, a.profileFor(newModelID), a.modelAPIName(newModelID), newModelID
						continuationProbed = 0 // the fallback's profile carries its own probe budget
						failoverRetried = true
						log.Printf("bevin: turn %s failed over %s → %s: %v", convID, oldName, newName, err)
						continue
					}
				}
			}
			if isContextOverflow(err) && !compactRetried {
				// Overflow backstop: the real prompt exceeded the model's
				// context. The trigger above should have compacted first (it
				// runs on the previous call's real usage), but a single large
				// tool result can push the prompt past the context in one
				// step, ahead of both the estimate and the recorded usage.
				// Force-compact the older turns and retry the call once by
				// re-entering the loop — it re-reads the now-shorter history,
				// rebuilds the request, and calls the model again. One retry
				// per turn: if the compaction fails or the retry overflows
				// too, the error surfaces.
				compactRetried = true
				lastUsage = 0
				compactStart := time.Now()
				_, _, _, cerr := a.compactIfNeeded(ctx, us, handle, conv, p, usedModelID, 0, prof, true, tools, emit)
				tt.addCompact(time.Since(compactStart))
				if cerr != nil {
					a.persistTurnFailure(us, conv, err)
					return conv.ID, "", err
				}
				continue
			}
			if isServerError(err) {
				// The provider 5xx'd the REQUEST: its payload is the suspect —
				// a malformed tool call the provider cannot encode (the
				// bricked chat: the model collapsed mid-tool-generation, the
				// row persisted, and every request that carries it 500s, so
				// no user message can advance the conversation). The suspect
				// is the newest assistant row carrying tool calls (a carrier
				// — the only row shape that breaks the encoding; a text-only
				// row cannot), and only one persisted after the last ACCEPTED
				// request (a carrier the provider already took is not the
				// cause — a transient 5xx keeps the good row). Drop it (its
				// P7 rows cascade with it) and retry from the store: the
				// model regenerates the conversation from the last user
				// message ("up to the broken message"). A second 5xx in the
				// same turn: the model emitted a broken message again —
				// replace it with the harness's UI-only notice and end the
				// turn (no drop loops; the user's next message starts a clean
				// request).
				if id, cseq, okc := latestAssistantCarrier(hist, tcMap); okc && (lastAcceptedSeq < 0 || cseq > lastAcceptedSeq) {
					if derr := us.DeleteMessage(id); derr != nil {
						log.Printf("bevin: broken-row drop %s (id %d): %v", convID, id, derr)
					}
					if !brokenRetried {
						brokenRetried = true
						continue
					}
					if conv.OwnerTaskID == nil || *conv.OwnerTaskID == "" {
						if _, nerr := us.AppendMessage(convID, roleHarnessNotice, brokenMessageNotice, "", "", nil); nerr != nil {
							log.Printf("bevin: broken-row notice %s: %v", convID, nerr)
						}
					}
					return conv.ID, "", err
				}
			}
			a.persistTurnFailure(us, conv, err)
			return conv.ID, "", err
		}
		// A successful call proves the model is available again — re-enable it
		// if it had been auto-disabled.
		if a.isAutoDisabled(usedModelID) {
			a.SetModelAutoDisabled(usedModelID, false)
		}
		a.markModelHealthy(usedModelID)
		// The request is accepted: its newest row is the 5xx suspect
		// boundary for the turn's remaining calls (a carrier persisted
		// before this point was in the accepted payload — a later 5xx is
		// not its fault).
		if len(hist) > 0 {
			lastAcceptedSeq = hist[len(hist)-1].Seq
		}
		// Record the real usage for the next iteration's trigger (see
		// lastUsage above). Backends that omit usage leave it at its current
		// (stale-but-lower-bound) value — still safe, since the estimate is
		// always maxed in as well. The same measurement is persisted on the
		// conversation row for the cross-turn surfaces (the context_usage
		// tool, the web bar's seed — both read it the same way as the
		// trigger); best-effort, a write failure never affects the turn.
		if res.Usage != nil {
			lastUsage = res.Usage.TotalTokens
			if res.Usage.TotalTokens > 0 {
				if cerr := us.SetConversationLastUsage(convID, res.Usage.TotalTokens); cerr != nil {
					log.Printf("bevin: last-usage record %s: %v", convID, cerr)
				}
			}
		}
		// Bevin-side cache-holder tracking: a completed model call
		// means the conversation's prompt-prefix cache lives on that
		// backend — a llama slot-save file (the release-save rule
		// keeps it current there, at every slot release) or a hosted
		// provider's server-side prefix cache. Record the holder
		// durably so model resolution and the scheduler can route the
		// conversation back to it (cache locality beats least-loaded).
		// Every conversation records its holder — system-owned ones
		// included (the old exclusion is gone; their cache is
		// released when the owning task settles). Best-effort: a
		// tracking write failure never affects the turn.
		if kb := a.cacheHolderFor(usedModelID); kb != "" {
			if cerr := us.SetConversationKVBackend(convID, kb); cerr != nil {
				log.Printf("bevin: kv-cache backend tracking %s: %v", convID, cerr)
			}
		}
		// The length-overflow recovery: the call succeeded, but the model
		// was cut off by the output-token budget (a length stop reason —
		// the completion is truncated, not final). Re-issue the
		// conversation — the truncated completion was never persisted
		// (the reply row lands post-loop, or on the queue-extended branch
		// below, both after this gate), so there is nothing to drop; the
		// UI's empty untagged reply row is reused for the retry's reply
		// (the reply_start rule). This gate runs BEFORE the empty-response
		// gate: a length-cut completion may also be empty, and it is an
		// overflow, not a dud (the two recoveries share the one-retry
		// discipline, but a dud must not mask an overflow). The no-progress
		// stop is exempt: its answer is
		// final by design and the stopped notice is what the user needs
		// to see. One retry per turn: a second overflow ends the turn
		// with the harness's UI-only notice (the user's next message
		// starts a clean request).
		if exceededOutputBudget(res.StopReason) && !np.stopped() {
			if !lengthRetried {
				lengthRetried = true
				log.Printf("bevin: output length overflow on %s (stop=%s) — re-issuing the conversation (one retry)", convID, res.StopReason)
				continue
			}
			if conv.OwnerTaskID == nil || *conv.OwnerTaskID == "" {
				if _, nerr := us.AppendMessage(convID, roleHarnessNotice, lengthOverflowNotice, "", "", nil); nerr != nil {
					log.Printf("bevin: length-overflow notice %s: %v", convID, nerr)
				}
			}
			return conv.ID, "", errors.New("the model hit the output length limit twice in a row — narrow the request (or lower the reasoning effort) and send a new message to continue")
		}
		// The empty-response recovery: the call succeeded, but the model
		// emitted NOTHING — no text, no reasoning, no tool call. Left alone
		// the loop takes it for the final answer and the turn ends with an
		// "(empty reply)" row: the work stops. Re-issue the conversation —
		// the dud was never persisted (the reply row lands post-loop, or on
		// the queue-extended branch below, both after this gate), so there
		// is nothing to drop; the UI's empty untagged reply row is reused
		// for the retry's reply (the reply_start rule). A reasoning-only
		// completion is NOT a dud — the model produced a completion (the
		// genuine empty-reply class, the restored history renders it as
		// "(empty reply)"). The no-progress stop is exempt: an empty answer
		// there ends the turn with the stopped
		// notice, which is what the user needs to see. One retry per turn
		// (like the 5xx self-heal): a second dud ends the turn with the
		// harness's UI-only notice (the user's next message starts a clean
		// request).
		if len(res.ToolCalls) == 0 && strings.TrimSpace(res.Text) == "" && strings.TrimSpace(res.Reasoning) == "" && !np.stopped() {
			if !dudRetried {
				dudRetried = true
				log.Printf("bevin: empty response on %s — re-issuing the conversation (one retry)", convID)
				continue
			}
			if conv.OwnerTaskID == nil || *conv.OwnerTaskID == "" {
				if _, nerr := us.AppendMessage(convID, roleHarnessNotice, emptyResponseNotice, "", "", nil); nerr != nil {
					log.Printf("bevin: empty-response notice %s: %v", convID, nerr)
				}
			}
			return conv.ID, "", errors.New("the model returned empty responses in a row (no text, no tool call) — send a new message to continue")
		}
		if len(res.ToolCalls) == 0 {
			// A final answer is final ONLY when the queue is empty - a
			// queued user message extends the turn (the loop continues,
			// the model answers it). Held head: the answer is final (the
			// edit finishes before the next boundary or turn start).
			head, herr := deliverableHead(us, convID)
			if herr != nil {
				a.persistTurnFailure(us, conv, herr)
				return conv.ID, "", herr
			}
			if head == nil && iter > 0 && !np.stopped() && !reviewConv && len(tools) > 0 && continuationProbed < prof.ContinuationRetries && (!prof.RequireCompletionDeclaration || !np.trustedDone()) {
				// CONTINUATION PROBE: a profile that opts in (e.g.
				// mistral-5-nano) tends to stop mid-loop with narration
				// and no tool call, which the branch below takes for a
				// finished answer. This is a text-only reply after
				// tool work (iter > 0 — a first-iteration answer to
				// the user's prompt is never probed), the profile's
				// probe budget remains, and — when the profile gates
				// finals on a declaration — the model's last
				// declaration is not a trusted done (a resumed model
				// can still end prematurely, so a bare text-only
				// reply is not proof of completion). Persist the
				// reply as a MID-TURN row (as the queue-extension
				// branch below does — strict prefix extension, KV
				// cache holds) and append the declaration-aware
				// check-in. The next call decides: an action tool
				// resets the budget (a new stall episode), a
				// declaration-only verdict leaves it spent, and
				// another text-only reply is final.
				continuationProbed++
				res.Text = stripLeadingTranscriptTimestamp(res.Text)
				midMsg, err := us.AppendMessageWithClientToken(convID, roleAssistant, res.Text, res.Reasoning, res.ReasoningSignature, &modelID, replyToken)
				if err != nil {
					return conv.ID, "", err
				}
				if emit != nil {
					if err := emit(provider.Chunk{AssistantSeq: &midMsg.Seq, ReplyToken: replyToken}); err != nil {
						return conv.ID, "", err
					}
				}
				replyToken = ""
				if _, err := us.AppendMessage(convID, roleCheckin, continuationCheckinText(np), "", "", nil); err != nil {
					return conv.ID, "", err
				}
				continue
			}
			if head == nil {
				break // the final answer
			}
			// Extended: persist this answer as a MID-TURN row first -
			// the wire order matters (the answer precedes the injected
			// row, so the next request is a strict prefix extension and
			// the KV cache holds) - then deliver the queued row after.
			// No reply_seq: the turn continues; the reply row is
			// persisted after the loop.
			stopped = false // the turn completes - it was not stopped
			res.Text = stripLeadingTranscriptTimestamp(res.Text)
			midMsg, err := us.AppendMessageWithClientToken(convID, roleAssistant, res.Text, res.Reasoning, res.ReasoningSignature, &modelID, replyToken)
			if err != nil {
				return conv.ID, "", err
			}
			// Row identity: this row IS the UI's live row (persisted on a
			// queue-extended final answer) - the UI tags it with the seq so
			// the delivered row that follows lands below it.
			if emit != nil {
				if err := emit(provider.Chunk{AssistantSeq: &midMsg.Seq, ReplyToken: replyToken}); err != nil {
					return conv.ID, "", err
				}
			}
			replyToken = ""
			if err := a.persistDeliveredHead(ctx, us, handle, convID, conv, head); err != nil {
				a.persistTurnFailure(us, conv, err)
				return conv.ID, "", err
			}
			continue // the next request: ... assistant answer, user steer
		}
		// An action tool call means work resumed: a new stall
		// episode starts, so the probe budget resets. A call that
		// only re-declares progress does not reset it.
		for _, tc := range res.ToolCalls {
			if tc.Name != reportProgressTool {
				continuationProbed = 0
				break
			}
		}
		// The reflection nudge's count: from here the iteration's calls
		// belong to the turn (the runaway stop and the normal path
		// both — the len==0 branch above has already taken its way).
		turnToolCalls += len(res.ToolCalls)
		for _, tc := range res.ToolCalls {
			turnToolNames = append(turnToolNames, tc.Name)
		}
		if np.stopped() {
			// The stop: the model returned tool calls after the no-progress
			// threshold. Executing them would defeat the stop — the turn ends
			// here: the narration (plus the "stopped, not done" notice) is
			// persisted as the reply and the calls are recorded as FAILED P7 rows
			// (wire-valid complete pairs — the model sees why they never ran, and
			// the pair can never orphan).
			res.Text = stripLeadingTranscriptTimestamp(res.Text) + stoppedNotice(np)
			assistantMsg, err := us.AppendMessageWithClientToken(convID, roleAssistant, res.Text, res.Reasoning, res.ReasoningSignature, &modelID, replyToken)
			if err != nil {
				return conv.ID, "", err
			}
			// Row identity: this row IS the turn's reply (the runaway
			// stop ends the turn here) — the done payload's reply_seq.
			if emit != nil {
				if err := emit(provider.Chunk{ReplySeq: &assistantMsg.Seq, ReplyToken: replyToken}); err != nil {
					return conv.ID, "", err
				}
			}
			replyToken = ""
			for _, tc := range res.ToolCalls {
				if emit != nil {
					if err := emit(provider.Chunk{ToolName: tc.Name, ToolIndex: &tc.Index, ToolSeq: &assistantMsg.Seq}); err != nil {
						return conv.ID, "", err
					}
				}
				p7id, err := us.AppendToolCall(assistantMsg.ID, tc.Name, tc.Arguments)
				if err != nil {
					return conv.ID, "", err
				}
				if cerr := us.CompleteToolCall(p7id, "not executed: the turn was stopped (no observed progress)", false); cerr != nil {
					return conv.ID, "", cerr
				}
				if emit != nil {
					if err := emit(provider.Chunk{ToolName: tc.Name, ToolDone: true, ToolSuccess: false}); err != nil {
						return conv.ID, "", err
					}
				}
			}
			// The reflection nudge's signal (the runaway stop ends the
			// turn here — the stamp rides the reply row this branch
			// just persisted).
			a.maybeStampReflectionNudge(us, conv, kind, reviewConv, turnToolCalls, assistantMsg.Seq, res.Text, turnToolNames)
			persistedInLoop = true
			break
		}
		// Persist the assistant row that carries the tool calls (its text is
		// the model's narration, possibly empty — the UI skips empty
		// assistant rows), then execute + record each call. A tool error is a
		// RESULT back to the model (the self-healing signal), never a turn
		// failure.
		res.Text = stripLeadingTranscriptTimestamp(res.Text)
		assistantMsg, err := us.AppendMessageWithClientToken(convID, roleAssistant, res.Text, res.Reasoning, res.ReasoningSignature, &modelID, replyToken)
		if err != nil {
			return conv.ID, "", err
		}
		// The carrier's id rides the ctx to the round's tool executors: a
		// mid-turn capture stamps it (addTurnImage → TurnImage.CarrierMsgID),
		// and the turn-end tail pass writes the capture's P20 row under THIS
		// row (the storage attribution — the history render shows the
		// capture under the generating round's tool rows, not the user's
		// bubble). The next round overwrites it with its own carrier.
		ctx = context.WithValue(ctx, ctxCarrierMsgIDKey, assistantMsg.ID)
		// Row identity: the carrier row IS the UI's live row — the UI tags it
		// with the seq (the tool rows below carry it on their own).
		if emit != nil {
			if err := emit(provider.Chunk{AssistantSeq: &assistantMsg.Seq, ReplyToken: replyToken}); err != nil {
				return conv.ID, "", err
			}
		}
		replyToken = ""
		for ci, tc := range res.ToolCalls {
			// The UI sees each issued call as an indicator row in the
			// chat flow (one row per call; the next assistant reply
			// renders below the rows). The cap-excess calls get a row
			// too — the model DID issue them. ToolSeq: the carrier row
			// was persisted just above — the UI tags the live row with
			// it at render time (the sync dedupe identity).
			if emit != nil {
				if err := emit(provider.Chunk{ToolName: tc.Name, ToolIndex: &tc.Index, ToolSeq: &assistantMsg.Seq}); err != nil {
					return conv.ID, "", err
				}
			}
			p7id, err := us.AppendToolCall(assistantMsg.ID, tc.Name, tc.Arguments)
			if err != nil {
				return conv.ID, "", err
			}
			var resultText string
			var ok bool
			if ci >= maxToolCallsPerMessage {
				// Per-message call cap: the excess is recorded, not executed.
				resultText, ok = fmt.Sprintf("not executed: this message requested more than %d tool calls — split the work across fewer calls per reply", maxToolCallsPerMessage), false
			} else {
				toolStart := time.Now()
				resultText, ok = a.executeToolCall(ctx, handle, tc)
				tt.recordTool(handle, convID, tc.Name, time.Since(toolStart), ok)
			}
			if cerr := us.CompleteToolCall(p7id, resultText, ok); cerr != nil {
				return conv.ID, "", cerr
			}
			if emit != nil {
				if err := emit(provider.Chunk{ToolName: tc.Name, ToolDone: true, ToolSuccess: ok}); err != nil {
					return conv.ID, "", err
				}
			}
			// Feed the no-progress accumulator: the executed call (name, args,
			// result) is one observation. A failed / not-executed call (ok=false)
			// is not recorded (it is the model self-healing, not no-progress);
			// report_progress updates the pending declaration, not the action
			// window (it is excluded from L0/L1).
			np.observe(tc.Name, json.RawMessage(tc.Arguments), resultText, ok)
		}
		// Settle the accumulator for this iteration: evaluate the layers,
		// accumulate the confidence, apply decay. A check-in (a persistent,
		// tail-appended, UI-hidden roleCheckin row) is issued when a layer fired
		// and the rate-limit allows — UNLESS the turn is already stopping (then
		// a check-in is moot).
		if stop, checkin := np.settle(iter); checkin && !stop && !reviewConv {
			if _, err := us.AppendMessage(convID, roleCheckin, checkinText, "", "", nil); err != nil {
				return conv.ID, "", err
			}
		}
		// The relevance nudge, model-loop edition: the just-persisted
		// assistant row (the narration) pre-searched at the ASSISTANT
		// floor — higher than the turn-start user-message floor, because
		// the model's own text is already in context and only strong
		// cross-data matches are worth the hint. A tail-appended,
		// UI-hidden roleCheckin row: the next iteration re-reads the
		// history, so it rides the NEXT call in this same turn. Delta-only
		// against the same persisted tracker the turn-start nudge keeps
		// (a hit the user nudge already surfaced is not re-nudged).
		//
		// FIRED ONLY for a row that has BOTH tool calls and a message
		// body: this branch persists only tool-carrying rows, so the
		// gate is the non-empty narration (the model's working text).
		// The FINAL answer (no tool calls) never triggers it — the old
		// final-reply edition nudged on the reply itself, and a strong
		// match in the model's own conclusion text led to duplicate
		// conclusion messages (a hint that re-invited the answer the
		// turn had just finished giving).
		// Best-effort: a search or tracker blip is a missed hint, never a
		// failed turn (the row append is a plain store write, fatal like
		// every other in-loop persist).
		if strings.TrimSpace(assistantMsg.Content) != "" {
			if nudgeLine, nudgeKeys := a.nudgeCheckinLine(ctx, us, handle, convID, assistantMsg.Content, "your last reply", nudgeThresholdAssistant); nudgeLine != "" {
				if _, err := us.AppendMessage(convID, roleCheckin, nudgeLine, "", "", nil); err != nil {
					return conv.ID, "", err
				}
				if len(nudgeKeys) > 0 {
					_ = us.AddConversationNudgeSeen(convID, nudgeKeys)
				}
			}
		}
		// Mid-loop delivery: a queued user message is injected at this
		// boundary (the row lands in history; the next iteration's
		// request carries it - a strict prefix extension, the KV cache
		// holds). Checked before the yield: this conversation's own work
		// precedes the slot handoff.
		if delivered, derr := a.deliverQueuedHead(ctx, us, handle, convID, conv); derr != nil {
			a.persistTurnFailure(us, conv, derr)
			return conv.ID, "", derr
		} else if delivered {
			// The user's new input resets the trajectory (the window is
			// about the model's actions; a new instruction is a new
			// trajectory).
			np = newNoProgress(a.npCfgFor(ctx))
		}
		// Mid-loop agent-message delivery, at the SAME tool-batch
		// boundary (after every P7 row is persisted, before the yield):
		// wakeable pending agent messages land as agentmsg rows and
		// ride the next iteration's re-read history. Best-effort — a
		// delivery hiccup never fails the turn; undelivered messages
		// fall back to turn start / wakeAfterTurn. DELIBERATELY no
		// no-progress reset here (unlike the queued user message
		// above): peer input is not a new user instruction, and the
		// accumulator's stop is the ping-pong guard — mid-loop
		// delivery bypasses wake spacing, so resetting on it would
		// make a peer ping-pong loop immortal.
		if _, derr := a.deliverPendingAgentMessagesMidLoop(us, convID); derr != nil {
			log.Printf("bevin: mid-loop agent-message delivery %s: %v", convID, derr)
		}
		// Tier-2 cooperative yield: the tool batch is done and
		// every P7 row is persisted — the transcript is durable through this
		// step, and nothing in the turn is blocked on the model. If other work
		// is waiting in this pool, release the slot and re-queue at the tail
		// so it runs; the turn resumes when a slot comes back (the loop state
		// is this goroutine's locals — parking preserves them). With an empty
		// queue a yield would just bounce the slot back, so keep going. The
		// final-answer path breaks out of the loop above: no yield after the
		// last message.
		if yield := YieldFromContext(ctx); yield != nil && a.sched.QueueLen(poolID) > 0 {
			// The slot is about to go to another conversation: the yield's
			// slot return fires the pool-exit save (the scheduler's
			// release-save seam, before the freed slot's next dispatch).
			granted, yerr := yield()
			if yerr != nil {
				return conv.ID, "", yerr
			}
			// The re-wait may have migrated the job into a satisfying
			// pool: the turn resumes on THAT pool's provider, not the one
			// it yielded from (the slot and the call must stay in the
			// same pool — the dashboard cannot desync).
			if granted != "" && granted != usedModelID {
				if p2, okp := a.providerFor(granted); okp {
					endpoint := a.modelBaseURL(granted)
					if endpoint == "" {
						endpoint = granted
					}
					if _, nerr := us.AppendMessage(convID, roleHarnessNotice,
						fmt.Sprintf("This reply moved to the %s endpoint.", endpoint),
						"", "", nil); nerr != nil {
						log.Printf("bevin: yield-regrant notice %s: %v", convID, nerr)
					}
					log.Printf("bevin: turn %s yield-regranted %s → %s", convID, usedModelID, granted)
					usedModelID, p, prof, apiName, modelID = granted, p2, a.profileFor(granted), a.modelAPIName(granted), granted
				} else {
					log.Printf("bevin: turn %s yield-regrant target %s gone from the config — the turn stays on %s", convID, granted, usedModelID)
				}
			}
			poolID = granted
		}
	}
	if persistedInLoop {
		// The reply row (narration + the "stopped, not done" notice) was
		// persisted inside the loop (the runaway case); the post-loop path
		// below would double-persist it.
		return conv.ID, res.Text, nil
	}
	// The turn was stopped by the no-progress threshold: append the
	// "stopped, not done" notice so the user knows the trajectory was STOPPED,
	// not finished (a silent cut would look like a completed answer).
	if stopped {
		res.Text += stoppedNotice(np)
	}
	// Deterministic backstop for the no-echo rule: if the model echoed a
	// transcript timestamp marker into the start of its reply, strip it
	// before the reply is persisted (and before it is sent to the client on
	// the streaming "done" event / returned from Turn).
	res.Text = stripLeadingTranscriptTimestamp(res.Text)
	// The security review's report role:
	// the reply persists as role security_review — invisible to the
	// model's context and the chat display, surfaced by the audit
	// page's zone 2 (the reviewer never reads its own prior reports).
	replyRole := roleAssistant
	if reviewConv {
		replyRole = roleSecurityReview
	}
	assistantMsg, err := us.AppendMessageWithClientToken(convID, replyRole, res.Text, res.Reasoning, res.ReasoningSignature, &modelID, replyToken)
	if err != nil {
		return conv.ID, "", err
	}
	// Row identity: the final reply row's seq — the server's done
	// payload carries it (reply_seq) and the UI tags the bubble it was
	// streaming (the view knows that element — no positional mapping).
	if emit != nil {
		if err := emit(provider.Chunk{ReplySeq: &assistantMsg.Seq, ReplyToken: replyToken}); err != nil {
			return conv.ID, "", err
		}
	}
	replyToken = ""
	a.indexMessage(ctx, handle, assistantMsg, conv.Title)
	// The reflection nudge's signal (the normal settle): the turn
	// cleared the "real work" bar — stamp the conversation so the next
	// turn start (or the idle sweep, if the user doesn't return within
	// the deadline) rides the capture check.
	a.maybeStampReflectionNudge(us, conv, kind, reviewConv, turnToolCalls, assistantMsg.Seq, res.Text, turnToolNames)
	// Post-compact: if the prompt (now including the reply) exceeds the
	// budget, compact the older turns so the next call fits. Use the LARGER
	// of the char/4 estimate (of the now-persisted reply) and the real
	// API-reported usage (res.Usage — from the final SSE chunk when
	// streaming; the next call's prompt is ~this call's total). The max keeps
	// the trigger from under-firing on either an undercounting estimate or a
	// backend that omits usage — same rule as the in-loop trigger.
	compHist, herr := us.ListMessages(convID)
	postTokens := 0
	if herr == nil {
		compTC, terr := toolCallsForMessages(us, compHist)
		if terr == nil {
			// The skill block rides the next turn's request too — count it
			// or the post-compaction check undercounts.
			_, postTokens = buildRequest(conv, compHist, prof, compTC, a.activeSkillBlock(us, handle, conv.ID))
		}
	}
	actualTokens := postTokens
	if res.Usage != nil && res.Usage.TotalTokens > actualTokens {
		actualTokens = res.Usage.TotalTokens
	}
	// The live request's wire tool list at the FINAL call (the checkpoint
	// request must carry the SAME array — a different one invalidates the
	// cached prefix).
	postTools := wireTools
	compactStart := time.Now()
	_, _, _, cerr := a.compactIfNeeded(ctx, us, handle, conv, p, usedModelID, actualTokens, prof, false, postTools, emit)
	tt.addCompact(time.Since(compactStart))
	if cerr != nil {
		log.Printf("compact after turn: %v", cerr)
	}
	return conv.ID, res.Text, nil
}

// modelSlots returns a model's current execution-slot count (min 1) from live
// config — the scheduler consults it on every dispatch, so the admin's slot
// edits apply without a restart. It resolves BOTH pool kinds: a main model's
// own id and an aux model's pool id (its own derived pool, or the main model
// it exactly matches — the shared pool, so perception requests and that
// model's conversations draw on the same slot count). A pool removed from the
// config while a job is queued gets 1, so its queued jobs complete quickly
// (with an error) instead of waiting on a pool that no longer exists.
func (a *Agent) modelSlots(modelID string) int {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	for _, m := range a.cfg.Models {
		if m.ID == modelID {
			if m.Slots < 1 {
				return 1
			}
			return m.Slots
		}
	}
	for _, x := range a.cfg.Aux {
		if x.PoolID == modelID {
			if x.Slots < 1 {
				return 1
			}
			return x.Slots
		}
	}
	return 1
}

// sameModelIdentity reports whether m is the same model as ref for routing
// purposes: the DISPLAY NAME is the identity. The same model served by
// different machines and quantizations carries different wire model IDs
// (and possibly different providers), and the user names them all the
// same — routing keys off that name, not the wire identity. An entry
// with no display name falls back to provider + wire model ID (the
// pre-display-name rule), so a catalog that never sets display names
// keeps its old behavior.
func sameModelIdentity(ref, m config.Model) bool {
	if ref.DisplayName != "" {
		return m.DisplayName == ref.DisplayName
	}
	return ref.Provider == m.Provider && ref.ModelID == m.ModelID
}

// modelSatisfyingPools returns the pool IDs whose model satisfies the given
// model's (pool's) model — the SAME model by display name (sameModelIdentity),
// regardless of base URL or wire model ID (the same model served by a
// different endpoint/machine, in a different quantization — the user's
// other machines running it; the API key is an auth detail, not
// identity), so a job's work can run in any of their slots. A satisfying
// candidate must be routable — admin-enabled, not auto-disabled, and not
// known-down (modelHealthyNow; unknown health counts as available —
// selection must not wait on the monitor): a job migrated to a down
// endpoint would just fail. excludeBaseURL ("" = no narrowing) keeps
// candidates off a DEAD ENDPOINT — a different key hits the same dead
// server (the re-route passes the failed endpoint's base URL; the
// migration passes ""). The home pool itself is always included (in
// catalog order), even while it is disabled, known-down, or on the
// excluded URL (a conversation pinned to it keeps its own pool as its
// home — the scheduler's own filter owns excluding it). A divergent
// MaxContext between entries of the same model is the user's config (the
// same model carries the same real context) — the turn's overflow
// backstop covers a misconfigured limit. A pool ID no longer in the
// config (a removed model) satisfies only itself; an aux-OWNED pool
// (aux-…) never matches a main model (an exact match would have reused
// the main's pool), so it satisfies only itself too. The scheduler
// consults it from its migration and re-route paths, under its own lock
// (the same lock order as modelSlots: the scheduler lock, then the cfg
// lock; the health map under its own, never nested).
func (a *Agent) modelSatisfyingPools(modelID, excludeBaseURL string) []string {
	a.cfgMu.Lock()
	models := make([]config.Model, len(a.cfg.Models))
	copy(models, a.cfg.Models)
	a.cfgMu.Unlock()
	var ref *config.Model
	for i := range models {
		if models[i].ID == modelID {
			ref = &models[i]
			break
		}
	}
	if ref == nil {
		return []string{modelID}
	}
	out := make([]string, 0, 1)
	for _, m := range models {
		if excludeBaseURL != "" && m.ID != modelID && m.BaseURL == excludeBaseURL {
			continue // a different key hits the same dead server
		}
		if m.ID == modelID || (sameModelIdentity(*ref, m) && a.modelHealthyNow(m)) {
			out = append(out, m.ID)
		}
	}
	return out
}

// routeInfo is the scheduler's pool route check (SetRouteInfo, initial-
// schedule routing): can the pool serve work right now? The health state
// decides — unknown (never probed) counts as routable (selection must not
// wait on the monitor), a healthy state is routable, and a KNOWN-DOWN state
// is not: a job submitted to a known-down pool is routed at once (the
// failover's decision at t=0 — instead of the 10-second wait + the first
// call dying on the dead endpoint). When the pool's last failure was
// endpoint-LEVEL (the server itself — endpointDownError on the health
// state's last error), the whole base URL is down: the re-route candidates
// must not sit on it (a different key hits the same dead server); an
// entry-level failure (this entry's key or quota) leaves the URL's other
// entries as candidates.
func (a *Agent) routeInfo(modelID string) (bool, string) {
	h := a.healthState(modelID)
	if h == nil || !h.checked || h.healthy {
		return true, ""
	}
	a.cfgMu.Lock()
	var base string
	for i := range a.cfg.Models {
		if a.cfg.Models[i].ID == modelID {
			base = a.cfg.Models[i].BaseURL
			break
		}
	}
	a.cfgMu.Unlock()
	if base == "" {
		return false, ""
	}
	if endpointDownError(errors.New(h.lastErr), true) {
		return false, base
	}
	return false, ""
}

// executeToolCall dispatches one of the model's tool calls into the
// registry and returns the tool result text + success. Every failure mode
// is a RESULT back to the model (never a turn error): an unknown tool name
// (a model imitating a removed/renamed tool from its own history — the
// self-healing path of the tool-evolution invariants) gets an error naming
// the available tools; an executor error gets its message. Either way the
// model sees an actionable signal and can recover within the same turn.
func (a *Agent) executeToolCall(ctx context.Context, handle string, tc provider.ToolCall) (string, bool) {
	t, ok := a.tools.Get(tc.Name)
	if !ok {
		return fmt.Sprintf("unknown tool %q — the available tools are: %s. Use one of those instead.", tc.Name, strings.Join(a.tools.Names(), ", ")), false
	}
	out, err := t.Execute(ctx, handle, json.RawMessage(tc.Arguments))
	// The harness's redaction guard (the CREDENTIAL VAULT design): a
	// vault value in a tool result must never reach the model — it is
	// replaced by the entry's key name ([REDACTED:NAME]) before the
	// result is persisted or sent (the store row, the transcript
	// rebuild, and the UI all read the redacted text).
	out = a.redactForModel(handle, out)
	if err != nil {
		return a.redactForModel(handle, fmt.Sprintf("tool %s failed: %v — check the arguments against the tool's schema and try again, or answer from what you already have.", tc.Name, err)), false
	}
	return out, true
}

// redactForModel removes the user's vault values from a tool result
// (nil-safe: no vault service = nothing to redact; no entries = the
// fast path).
func (a *Agent) redactForModel(handle, text string) string {
	if a.vaultSvc == nil || text == "" {
		return text
	}
	out, _ := a.vaultSvc.Redact(handle, text)
	return out
}

// RunningConv is one conversation currently holding an execution slot in a
// pool (the admin dashboard overview): the raw conversation id + the
// conversation's title and rolling purpose (the roster's labels), resolved
// best-effort — a deleted conversation (or a user store this process has
// not opened yet) leaves both blank and the row falls back to the raw id.
type RunningConv struct {
	Handle  string `json:"handle"`
	ConvID  string `json:"conversation_id"`
	Title   string `json:"title,omitempty"`
	Purpose string `json:"purpose,omitempty"`
}

// convLabelsFor resolves a conversation's title + rolling purpose for the
// pool row (best-effort: the dashboard poll must never OPEN — and thereby
// CREATE — a user's data dir, so it reads the CACHED user store only; a
// miss yields empty labels).
func (a *Agent) convLabelsFor(handle, convID string) (title, purpose string) {
	if convID == "" {
		return "", ""
	}
	a.mu.Lock()
	us, ok := a.users[handle]
	a.mu.Unlock()
	if !ok {
		return "", ""
	}
	c, err := us.GetConversation(convID)
	if err != nil {
		return "", ""
	}
	return c.Title, c.Purpose
}

// runningConvsFor lifts the scheduler's running jobs to the dashboard's
// shape (the title + purpose resolved per conversation), deduped — a pool
// never shows the same conversation twice.
func (a *Agent) runningConvsFor(jobs []RunningJob) []RunningConv {
	out := []RunningConv{}
	seen := map[string]bool{}
	for _, r := range jobs {
		key := r.Handle + "\x00" + r.ConvID
		if seen[key] {
			continue
		}
		seen[key] = true
		title, purpose := a.convLabelsFor(r.Handle, r.ConvID)
		out = append(out, RunningConv{Handle: r.Handle, ConvID: r.ConvID, Title: title, Purpose: purpose})
	}
	return out
}

// PoolStatus is one pool as seen by the admin dashboard: the slot count +
// how many are busy + the conversations running in the busy slots + the
// turns waiting for a slot. Every pool gets a row: each main model's pool,
// and each aux model's OWN pool (Aux=true) — a shared aux adds no row (it
// runs in the main model's pool); that main row then names the aux models
// that share it (Auxes).
type PoolStatus struct {
	ID           string        `json:"id"`
	DisplayName  string        `json:"display_name"`
	Provider     string        `json:"provider"`
	BaseURL      string        `json:"base_url"` // the provider base URL the pool's model calls (the endpoint the health probe hits)
	Slots        int           `json:"slots"`
	Busy         int           `json:"busy"`
	Enabled      bool          `json:"enabled"`
	AutoDisabled bool          `json:"auto_disabled"`
	Aux          bool          `json:"aux"`
	Auxes        []string      `json:"auxes,omitempty"` // main pool: the aux models sharing it (exact match)
	Running      []RunningConv `json:"running"`         // the conversations holding the pool's busy slots
	Waiting      []QueuedJob   `json:"waiting"`
	// Satisfying is the pool's other migration / re-route targets: the
	// other pool IDs serving the same model (display name, health
	// filtered) — where a queued or re-routed job can go. Empty for a
	// pool with no siblings (aux-owned pools satisfy only themselves).
	Satisfying []string `json:"satisfying"`
	// Provider health (PROVIDER HEALTH — the periodic probe pass + the
	// passive live-call marks): "unknown" (never probed) | "healthy" |
	// "unavailable". The main models carry it; aux rows stay "unknown"
	// (v1 probes the main models only).
	Health    string    `json:"health"`
	Note      string    `json:"health_note,omitempty"`
	LastCheck time.Time `json:"last_check"`
}

// Pools returns the live state of every configured pool (for the admin
// dashboard): the main models' execution-slot pools + each aux model's own
// pool. A shared aux (an exact match of a main model) is folded into that
// main model's row (Auxes) — its perception requests and the model's
// conversations draw on the same slots, so it is one pool, not two.
func (a *Agent) Pools() []PoolStatus {
	load := a.sched.Load()
	a.cfgMu.Lock()
	models := make([]config.Model, len(a.cfg.Models))
	copy(models, a.cfg.Models)
	aux := make([]config.AuxModel, len(a.cfg.Aux))
	copy(aux, a.cfg.Aux)
	a.cfgMu.Unlock()
	mainIDs := make(map[string]bool, len(models))
	for _, m := range models {
		mainIDs[m.ID] = true
	}
	// Split the aux models: those sharing a main model's pool (PoolID is a
	// main id) vs. those with their own.
	sharedBy := map[string][]string{}
	var own []config.AuxModel
	for _, x := range aux {
		if x.PoolID == "" {
			continue
		}
		if mainIDs[x.PoolID] {
			sharedBy[x.PoolID] = append(sharedBy[x.PoolID], x.ModelID)
		} else {
			own = append(own, x)
		}
	}
	out := []PoolStatus{}
	for _, m := range models {
		slots := m.Slots
		if slots < 1 {
			slots = 1
		}
		wait := []QueuedJob{}
		busy := 0
		running := []RunningConv{}
		if l, ok := load[m.ID]; ok {
			wait = l.Waiting
			if wait == nil {
				wait = []QueuedJob{}
			}
			busy = l.Busy
			running = a.runningConvsFor(l.Running)
		}
		hs := a.healthSummaryFor(m.ID)
		out = append(out, PoolStatus{ID: m.ID, DisplayName: m.DisplayName, Provider: m.Provider, BaseURL: m.BaseURL, Slots: slots, Busy: busy, Enabled: m.Enabled, AutoDisabled: m.AutoDisabled, Auxes: sharedBy[m.ID], Running: running, Waiting: wait, Health: hs.Health, Note: hs.Note, LastCheck: hs.LastCheck, Satisfying: a.satisfyingOthers(m.ID)})
	}
	for _, x := range own {
		slots := x.Slots
		if slots < 1 {
			slots = 1
		}
		wait := []QueuedJob{}
		busy := 0
		running := []RunningConv{}
		if l, ok := load[x.PoolID]; ok {
			wait = l.Waiting
			if wait == nil {
				wait = []QueuedJob{}
			}
			busy = l.Busy
			running = a.runningConvsFor(l.Running)
		}
		out = append(out, PoolStatus{ID: x.PoolID, DisplayName: x.ModelID, Provider: x.Provider, BaseURL: x.BaseURL, Slots: slots, Busy: busy, Enabled: true, Aux: true, Running: running, Waiting: wait, Satisfying: a.satisfyingOthers(x.PoolID)})
	}
	return out
}

// satisfyingOthers returns the OTHER pool IDs in modelID's satisfying set
// (catalog order) — the migration / re-route targets shown on the admin
// dashboard. Empty when the pool has no siblings.
func (a *Agent) satisfyingOthers(modelID string) []string {
	var others []string
	for _, pid := range a.modelSatisfyingPools(modelID, "") {
		if pid != modelID {
			others = append(others, pid)
		}
	}
	return others
}

// Turn runs one chat turn (non-streaming) through the per-model slot pool:
// it queues on the conversation's active model and holds one slot for the
// duration of the turn. queueID != 0: an interactive turn — its input is
// the head of the conversation's queue (P27, strict FIFO; the
// userText/images/loc params are then ignored and the row is the source
// of truth, so an edit or delete that lands while the turn waited for its
// slot wins). queueID == 0: a non-interactive turn (wake/task) —
// userText/images/loc persist as today and the conversation's queue is
// left untouched (a queued message is delivered by the running turn's
// boundaries or the next interactive turn's start).
func (a *Agent) Turn(ctx context.Context, handle, convID, userText string, images []TurnImage, loc *TurnLocation, queueID int64) (string, string, error) {
	return a.runScheduled(ctx, handle, convID, userText, images, loc, queueID, nil)
}

// TurnStream runs one chat turn (streaming) through the per-model slot pool,
// emitting each delta via emit once the turn holds a slot and the model call
// starts. images are the user's attached images for the turn (nil = a
// text-only message; loc is the shared precise location; queueID as in
// Turn). See runTurn for the full flow.
func (a *Agent) TurnStream(ctx context.Context, handle, convID, userText string, images []TurnImage, loc *TurnLocation, queueID int64, emit func(provider.Chunk) error) (string, string, error) {
	return a.runScheduled(ctx, handle, convID, userText, images, loc, queueID, emit)
}

// runScheduled resolves the conversation (so the scheduler knows which model
// pool to queue on) and runs the turn under that pool's slot limit. A
// conversation that no longer exists fails before anything is queued; a
// canceled context drops the job out of the queue (a direct-send user
// message is not persisted — the turn never ran; a QUEUED message stays in
// the queue — the next turn's start or boundary delivers it).
func (a *Agent) runScheduled(ctx context.Context, handle, convID, userText string, images []TurnImage, loc *TurnLocation, queueID int64, emit func(provider.Chunk) error) (string, string, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return "", "", err
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		return "", "", err
	}
	// The send path's busy signal spans the WHOLE turn lifecycle (the
	// pool queue + the run): a user message sent while the turn waits
	// for its slot enqueues too (the pending turn's start delivers it
	// — strict FIFO behind any survivor).
	a.turnPendingInc(handle, convID)
	defer a.turnPendingDec(handle, convID)
	// One turn of a conversation at a time (see lockTurn): a wake
	// landing mid-turn waits here instead of running its loop
	// concurrently with the running turn.
	schedStart := time.Now()
	unlockTurn := a.lockTurn(handle, convID)
	lockWait := time.Since(schedStart)
	defer unlockTurn()
	var (
		reply  string
		retErr error
	)
	var grantedAt time.Time
	// Queue on the KV-cache holder's pool when the conversation's last
	// completed call ran elsewhere (a reroute/migration): the next
	// prefill then loads the cache file instead of recomputing it on
	// the pin's backend. "" = the pin (the scheduler's default).
	submitStart := time.Now()
	jerr := a.sched.Submit(ctx, JobInfo{Handle: handle, ConvID: convID, ModelID: conv.ActiveModelID, PreferredModelID: a.kvHolderPoolFor(handle, convID, conv.ActiveModelID)}, func(jobCtx context.Context) error {
		grantedAt = time.Now()
		_, reply, retErr = a.runTurn(jobCtx, handle, convID, userText, images, loc, queueID, emit)
		return retErr
	})
	var queueWait, runDur time.Duration
	if !grantedAt.IsZero() {
		queueWait = grantedAt.Sub(submitStart)
		runDur = time.Since(grantedAt)
	}
	status, perr := "ok", error(nil)
	if retErr != nil {
		status, perr = "error", retErr
	} else if jerr != nil {
		status, perr = "error", jerr
	}
	kv := []any{
		"handle", handle, "conv", convID, "model", conv.ActiveModelID,
		"total_ms", time.Since(schedStart).Milliseconds(),
		"lock_wait_ms", lockWait.Milliseconds(), "queue_wait_ms", queueWait.Milliseconds(),
		"run_ms", runDur.Milliseconds(), "status", status,
	}
	if perr != nil {
		kv = append(kv, "err", perr.Error())
	}
	serverlog.Perf("turn.scheduled", kv...)
	if jerr != nil {
		// The context was canceled (queued or running): runTurn may have
		// already returned the cause; prefer the explicit job error.
		if retErr == nil {
			retErr = jerr
		}
		return conv.ID, reply, retErr
	}
	return conv.ID, reply, retErr
}
