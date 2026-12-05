package agent

// The browser flow (design log BROWSER FLOW): when the page the agent is
// on is behind a HUMAN-ONLY gate (a login form, a 2FA / one-time code, a
// CAPTCHA, an account-verification challenge), the model calls
// request_user_browser — a BLOCKING tool that hands the conversation's
// browser tab to the USER:
//
//   - the web UI renders a special chat CARD (a persisted browser_flow
//     message row) with a STATIC preview snapshot of the tab, taken at
//     request time — before the user types anything, so it carries no
//     credential;
//   - the user opens the card's streaming popup (a live CDP screencast of
//     the tab + input relay) and operates the page directly;
//   - Complete / Cancel on the card (or the 10-minute timeout) resolve
//     the flow: the tool returns a TEXT result, the browser unlocks.
//
// The invariants the whole design is shaped around:
//
//  1. WHAT THE USER TYPES NEVER BECOMES AGENT TEXT. The popup's input
//     travels only the browser package's filtered relay (screencast
//     frames in, whitelisted Input.* out — no Runtime.evaluate, no
//     network domain, no target management). No tool result, no context,
//     no store row, no summary ever carries a typed value.
//  2. PER-USER LOCKOUT, HARNESS-ENFORCED: while a flow is pending, the
//     user's browser is locked for the agent ACROSS ALL CONVERSATIONS —
//     every web_browser call (input AND reads) is refused. The agent has
//     zero observation of the login. One flow per user at a time; a
//     second request fails fast.
//  3. ONE CLOCK: popup lifetime == tool-call lifetime == lockout
//     lifetime. No take/give-control gestures.
//  4. NO PIXELS ON COMPLETE: the completion result is text only
//     ("the user completed the flow") — never a screenshot (a post-login
//     page may expose a show-password field). The agent verifies with a
//     text read and re-invokes the tool if a gate remains.
//
// All failures are RESULTS back to the model, never a turn error.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/browser"
	"github.com/utopiafallen/bevin/internal/provider"
)

// roleBrowserFlow is the persisted card row's message role (a NEW
// displayable role — the store's display queries count it; the web UI
// renders it as the flow card, nothing else).
const roleBrowserFlow = "browser_flow"

// The flow's states. "pending" is the live state (the card shows the
// action buttons); the terminal states settle the card in place.
const (
	flowStatusPending   = "pending"
	flowStatusCompleted = "completed"
	flowStatusCancelled = "cancelled"
	flowStatusTimeout   = "timeout"
	flowStatusClosed    = "closed" // server shutdown / turn teardown
)

// browserFlowTimeout is the default no-response ceiling: the flow
// resolves on its own, the browser unlocks, and the tool tells the model
// the user did not respond (it can re-invoke later).
const browserFlowTimeout = 10 * time.Minute

// flowCard is the JSON a card row persists as its content (and the live
// event's payload). TEXT ONLY by construction — url/title/note/status:
// the pixels ride the snapshot JPEG behind its own route, and a typed
// credential never reaches this struct (the relay invariant).
type flowCard struct {
	ID         string `json:"id"`
	Snapshot   string `json:"snapshot"` // the flow id (the server maps it to the snapshot URL)
	URL        string `json:"url"`
	Title      string `json:"title,omitempty"`
	Note       string `json:"note,omitempty"`
	Status     string `json:"status"`
	CreatedAt  string `json:"created_at"`
	ResolvedAt string `json:"resolved_at,omitempty"`
}

// FlowFrame is one screencast frame handed to the stream endpoint
// (the popup's canvas redraws on a new seq — latest-wins, no queue).
type FlowFrame struct {
	Data   []byte
	Width  int
	Height int
	Seq    int64
}

// ErrFlowResolved ends a frame stream when the flow resolves (the stream
// handler closes with a status event).
var ErrFlowResolved = errors.New("browser flow resolved")

// Flow is the server-facing surface of a pending browser flow (the
// design log's BROWSER FLOW section): the HTTP endpoints (snapshot, the
// streaming popup, the input relay, the card's buttons) drive the flow
// through this. The concrete type stays in the agent package; the server
// never touches a flow's internals.
type Flow interface {
	ID() string
	Handle() string
	ConvID() string
	State() string
	Done() <-chan struct{}
	// Complete / Cancel are the card's buttons: the tool returns the
	// success / cancelled result (the agent verifies a completion with a
	// text read and re-invokes the tool if a gate remains).
	Complete()
	Cancel()
	// EnsureScreencast / ReleaseScreencast bracket the streaming popup's
	// lifetime (refcounted — the screencast runs while a popup is open).
	EnsureScreencast() error
	ReleaseScreencast()
	// CurrentSnapshot is the popup's first frame (the page's current
	// state — a fresh capture; the screencast is damage-driven, so a
	// static page would otherwise emit nothing).
	CurrentSnapshot(ctx context.Context) ([]byte, int, int, error)
	// Input relays one user input event (the filtered relay — see
	// browser.DispatchInput's whitelist).
	Input(ctx context.Context, method string, params map[string]any) error
	// NextFrame waits for a frame newer than lastSeq (or ErrFlowResolved
	// / the request's end).
	NextFrame(ctx context.Context, lastSeq int64) (FlowFrame, error)
}

// browserFlow is one pending "the user operates the browser" flow: the
// card (persisted + live), the tab being handed over, the one clock
// (popup == tool call == lockout), and the frame stream.
type browserFlow struct {
	id     string
	handle string
	convID string
	TabID  string
	MsgID  int64 // the persisted card row
	Seq    int
	inst   *browser.Instance
	emit   func(provider.Chunk) error // the turn's SSE writer (nil = no live viewer)
	a      *Agent

	mu         sync.Mutex
	card       flowCard
	state      string  // pending → one terminal state
	castRefs   int     // stream clients with the screencast running
	inputScale float64 // page device px per CDP CSS px (0 = not fetched yet; browser.PageInputScale, cached for the flow's life)
	frame      FlowFrame
	haveFrame  bool
	frameSig   chan struct{} // cap 1 (a failed send = a wake is already pending)

	doneOnce sync.Once
	done     chan struct{} // closed when the flow resolves
}

// StartBrowserFlow begins a flow on the conversation's working tab and
// returns the pending flow (the caller blocks on Wait). One flow per
// user at a time (a second call is a structured error); a browser that
// cannot be reached is an error the tool relays to the model.
func (a *Agent) StartBrowserFlow(ctx context.Context, handle, convID, note string) (*browserFlow, error) {
	a.flowMu.Lock()
	if id, ok := a.flowByUser[handle]; ok {
		if f := a.flows[id]; f != nil {
			a.flowMu.Unlock()
			return nil, fmt.Errorf("a browser flow is already in progress for this user (conversation %s) — wait for it to complete or be cancelled", f.convID)
		}
	}
	a.flowMu.Unlock()

	if a.browserMgr == nil {
		return nil, errors.New("the server has no browser manager (internal misconfiguration)")
	}
	inst, err := a.browserMgr.ForUser(ctx, handle)
	if err != nil {
		return nil, err
	}
	tabID, err := inst.ResolveTab(ctx, convID, "")
	if err != nil {
		return nil, err
	}
	// The tab's url + title (best-effort — an empty title still renders).
	var url string
	if tabs, terr := inst.ListTabs(ctx); terr == nil {
		for _, t := range tabs {
			if t.ID == tabID {
				url = t.URL
				break
			}
		}
	}
	title := inst.Title(ctx, tabID)

	// The card's STATIC preview: a snapshot at request time — the user
	// has not typed anything yet, so no credential is in it (the complete
	// result carries no pixels at all).
	snap, err := inst.Snapshot(ctx, tabID)
	if err != nil {
		return nil, fmt.Errorf("could not preview the page: %w", err)
	}
	flowID := newFlowID()
	if err := os.MkdirAll(filepath.Join(a.browserMgr.FlowsDir(handle), flowID), 0o700); err != nil {
		return nil, fmt.Errorf("could not store the preview: %w", err)
	}
	if err := os.WriteFile(filepath.Join(a.browserMgr.FlowsDir(handle), flowID, "snapshot.jpg"), snap, 0o600); err != nil {
		return nil, fmt.Errorf("could not store the preview: %w", err)
	}

	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	card := flowCard{
		ID:        flowID,
		Snapshot:  flowID,
		URL:       url,
		Title:     title,
		Note:      note,
		Status:    flowStatusPending,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	content, err := json.Marshal(card)
	if err != nil {
		return nil, err
	}
	msg, err := us.AppendMessage(convID, roleBrowserFlow, string(content), "", "", nil)
	if err != nil {
		return nil, err
	}

	f := &browserFlow{
		id:       flowID,
		handle:   handle,
		convID:   convID,
		TabID:    tabID,
		MsgID:    msg.ID,
		Seq:      msg.Seq,
		inst:     inst,
		emit:     emitFromContext(ctx),
		a:        a,
		card:     card,
		state:    flowStatusPending,
		frameSig: make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
	a.flowMu.Lock()
	a.flows[f.id] = f
	a.flowByUser[handle] = f.id
	a.flowMu.Unlock()

	// The timeout — the one clock's no-response arm: it resolves the
	// flow, which lifts the lockout and unblocks the waiting tool.
	timeout := a.BrowserFlowTimeout
	if timeout <= 0 {
		timeout = browserFlowTimeout
	}
	go func() {
		select {
		case <-time.After(timeout):
			f.Finish(flowStatusTimeout)
		case <-f.done:
		}
	}()

	// The live card: the streaming tab renders it the moment the tool is
	// issued; the other tabs get it the usual way (the AppendMessage
	// nudge + a sync pull — the row is already persisted).
	f.emitFlowChunk()
	return f, nil
}

// ActiveFlowFor reports the user's active browser flow (the harness
// lockout: while a flow is pending, the user's browser is THEIRS — the
// agent's web_browser calls from ANY of the user's conversations are
// refused until it resolves).
func (a *Agent) ActiveFlowFor(handle string) (convID string, locked bool) {
	a.flowMu.Lock()
	defer a.flowMu.Unlock()
	if id, ok := a.flowByUser[handle]; ok {
		if f := a.flows[id]; f != nil {
			return f.convID, true
		}
	}
	return "", false
}

// FlowByID resolves a flow (the server's flow endpoints use it).
func (a *Agent) FlowByID(id string) (Flow, bool) {
	a.flowMu.Lock()
	defer a.flowMu.Unlock()
	f, ok := a.flows[id]
	if !ok {
		// A typed nil wrapped in the interface is NOT a nil interface
		// (the classic Go trap) — callers doing `if v != nil` would see
		// a phantom flow. An absent flow is a proper nil.
		return nil, false
	}
	return f, ok
}

// FlowSnapshot serves a flow's static preview (the card's image — the
// request-time snapshot; the server's snapshot route streams it).
func (a *Agent) FlowSnapshot(id string) ([]byte, error) {
	a.flowMu.Lock()
	f, ok := a.flows[id]
	a.flowMu.Unlock()
	if !ok {
		return nil, errors.New("no such flow")
	}
	return os.ReadFile(filepath.Join(a.browserMgr.FlowsDir(f.handle), f.id, "snapshot.jpg"))
}

// flowWaitChunk: the flow wait's chunk (the slot is offered up at each
// chunk boundary while the pool's queue is busy — see waitYielding).
const flowWaitChunk = 15 * time.Second

// Wait blocks until the flow resolves (or the turn's context ends — the
// flow CONTINUES: the user can still complete it while the agent works
// elsewhere or the turn was interrupted). Returns the state.
func (f *browserFlow) Wait(ctx context.Context) string {
	return f.waitYielding(ctx, flowWaitChunk, nil)
}

// waitYielding is the Wait with the slot-yield seam. The flow's wait is up
// to ten minutes, and a turn holds its model slot for its WHOLE lifetime —
// the tier-2 cooperative yield fires only at a batch boundary (AFTER the
// tool batch runs), so a blocking tool inside the batch would otherwise pin
// the slot for the entire wait and starve every other queued turn of the
// pool (a single-slot model = the whole user's agent). So the wait is
// chunked: at each chunk boundary, yieldIfBusy may park the turn (tier 2:
// release the slot, re-queue at the pool's FIFO tail, re-acquire). Parking
// costs the turn nothing — the flow's state lives in the coordinator, not
// in this goroutine: resolution is observed at the next wake, and the wait
// adds NO latency to the resolution (done is checked first, at every
// wake). yieldIfBusy is nil = a plain wait (a direct call, no scheduler).
func (f *browserFlow) waitYielding(ctx context.Context, chunk time.Duration, yieldIfBusy func() error) string {
	for {
		select {
		case <-f.done:
			return f.State()
		case <-ctx.Done():
			return f.State() // the flow continues (the user can still resolve it)
		case <-time.After(chunk):
		}
		if yieldIfBusy != nil {
			// A yield error means the turn's context was canceled while
			// parked — the same semantics as ctx.Done above (the flow
			// continues).
			if yerr := yieldIfBusy(); yerr != nil {
				return f.State()
			}
		}
	}
}

// State is the flow's current state.
func (f *browserFlow) State() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

// Done is the flow's resolution channel (the stream endpoint closes on
// it with a status event).
func (f *browserFlow) Done() <-chan struct{} { return f.done }

// The Flow interface's identity + card-button methods.
func (f *browserFlow) ID() string     { return f.id }
func (f *browserFlow) Handle() string { return f.handle }
func (f *browserFlow) ConvID() string { return f.convID }

// Complete is the card's Complete button: the tool returns the success
// result (the agent verifies with a text read and re-invokes the tool
// when a gate remains — a multi-step flow the user finished only part of).
func (f *browserFlow) Complete() { f.Finish(flowStatusCompleted) }

// Cancel is the card's Cancel button: the tool returns the cancelled
// result (the user changed their mind — the work can proceed another way
// or be abandoned).
func (f *browserFlow) Cancel() { f.Finish(flowStatusCancelled) }

// Finish resolves the flow — idempotent, first writer wins: the card row
// is stamped in place (same seq — the nudge-then-pull sync updates every
// device's card in place), the screencast ends, the lockout lifts, and
// the blocked tool unblocks.
func (f *browserFlow) Finish(state string) {
	f.doneOnce.Do(func() {
		f.mu.Lock()
		if f.state != flowStatusPending {
			f.mu.Unlock()
			return
		}
		f.state = state
		f.card.Status = state
		f.card.ResolvedAt = time.Now().UTC().Format(time.RFC3339)
		content, _ := json.Marshal(f.card)
		url, title, note := f.card.URL, f.card.Title, f.card.Note
		f.mu.Unlock()

		// The browser goes back to the agent: the live screencast ends
		// (a stream client that lingers gets the status event and goes).
		if f.inst != nil {
			_ = f.inst.StopScreencast(context.Background())
		}

		// The card settles in place.
		if us, err := f.a.userStore(f.handle); err == nil {
			_ = us.UpdateMessageContent(f.MsgID, string(content))
		}
		// The multi-device nudge for the IN-PLACE update (an append
		// would duplicate the row — the seq is unchanged).
		if f.a.NotifyMessage != nil {
			f.a.NotifyMessage(f.handle, f.convID, f.Seq)
		}
		// The live event for the streaming tab (same seq → in place).
		f.mu.Lock()
		f.emitChunkLocked(url, title, note)
		f.mu.Unlock()

		// The flow leaves the coordinator's maps (the lockout index is
		// PENDING flows only — a resolved flow must not keep its user's
		// browser locked; the maps stay small across a long session).
		f.a.flowMu.Lock()
		if f.a.flows[f.id] == f {
			delete(f.a.flows, f.id)
		}
		if f.a.flowByUser[f.handle] == f.id {
			delete(f.a.flowByUser, f.handle)
		}
		f.a.flowMu.Unlock()

		close(f.done)
	})
}

// emitFlowChunk emits the flow's card event on the turn's SSE stream
// (nil-safe: a turn with no live viewer simply skips it — the persisted
// row + nudge cover the rest).
func (f *browserFlow) emitFlowChunk() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.emitChunkLocked(f.card.URL, f.card.Title, f.card.Note)
}

func (f *browserFlow) emitChunkLocked(url, title, note string) {
	if f.emit == nil {
		return
	}
	_ = f.emit(provider.Chunk{
		FlowID:       f.id,
		FlowPhase:    f.state,
		FlowSeq:      f.Seq,
		FlowURL:      url,
		FlowTitle:    title,
		FlowNote:     note,
		FlowSnapshot: f.id,
	})
}

// EnsureScreencast starts the instance's screencast on the first stream
// connect (refcounted — ReleaseScreencast stops it when the last popup
// closes; the stream exists only while a popup is open).
func (f *browserFlow) EnsureScreencast() error {
	f.mu.Lock()
	if f.state != flowStatusPending {
		f.mu.Unlock()
		return errors.New("the flow is no longer pending")
	}
	f.castRefs++
	first := f.castRefs == 1
	f.mu.Unlock()
	if !first {
		return nil
	}
	err := f.inst.StartScreencast(context.Background(), f.TabID, f.pushFrame)
	if err != nil {
		f.mu.Lock()
		f.castRefs--
		f.mu.Unlock()
		return err
	}
	return nil
}

// ReleaseScreencast drops one stream client (stops the screencast when
// the last one leaves).
func (f *browserFlow) ReleaseScreencast() {
	f.mu.Lock()
	shouldStop := false
	if f.castRefs > 0 {
		f.castRefs--
		shouldStop = f.castRefs == 0
	}
	f.mu.Unlock()
	if shouldStop {
		_ = f.inst.StopScreencast(context.Background())
	}
}

// CurrentSnapshot is a FRESH capture of the flow's tab (the same CDP path
// as the card's request-time preview, plus the image dimensions for the
// canvas mapping). The stream endpoint sends it as the popup's first
// frame: a screencast frame is damage-driven — Chromium emits
// Page.screencastFrame when the page repaints, so a page that finished
// rendering before the handoff (the agent read it, so it is static by
// then) would emit nothing, and the popup would open on a black canvas
// waiting for a repaint that may never come. Pending only (a resolved
// flow's stream 409s at EnsureScreencast before this runs).
func (f *browserFlow) CurrentSnapshot(ctx context.Context) ([]byte, int, int, error) {
	f.mu.Lock()
	pending := f.state == flowStatusPending
	inst, tabID := f.inst, f.TabID
	f.mu.Unlock()
	if !pending || inst == nil {
		return nil, 0, 0, errors.New("the flow is no longer pending")
	}
	data, err := inst.Snapshot(ctx, tabID)
	if err != nil {
		return nil, 0, 0, err
	}
	cfg, cerr := jpeg.DecodeConfig(bytes.NewReader(data))
	if cerr != nil {
		return data, 0, 0, nil // the dimensions are optional — the client falls back to the image's own size
	}
	return data, cfg.Width, cfg.Height, nil
}

// Input relays one user input event to the tab (the filtered half of the
// the relay — see browser.DispatchInput's whitelist). Pending only.
//
// The coordinates the client sends are in CAPTURED-FRAME (device) pixels
// (the canvas shows device pixels); CDP Input wants CSS pixels. The page's
// devicePixelRatio × zoom bridges the two — fetched once (PageInputScale,
// cached; a zoom change mid-flow degrades the mapping until the flow
// ends, which is the pre-fix behavior for a scaled host anyway) and
// applied to every coordinate the relay carries.
func (f *browserFlow) Input(ctx context.Context, method string, params map[string]any) error {
	f.mu.Lock()
	pending := f.state == flowStatusPending
	scale := f.inputScale
	if pending && scale == 0 {
		scale = f.inst.PageInputScale(ctx, f.TabID)
		if scale > 0 {
			f.inputScale = scale
		}
	}
	f.mu.Unlock()
	if !pending {
		return errors.New("the flow is no longer pending")
	}
	if scale > 0 && scale != 1 {
		for _, k := range []string{"x", "y", "deltaX", "deltaY"} {
			if v, ok := params[k].(float64); ok {
				params[k] = v / scale
			}
		}
	}
	return f.inst.DispatchInput(ctx, f.TabID, method, params)
}

// pushFrame is the screencast pump's sink (the browser's pump goroutine —
// latest-wins: a slow stream keeps the newest frame, never a queue of
// stale pixels).
func (f *browserFlow) pushFrame(fr browser.ScreencastFrame) {
	f.mu.Lock()
	f.frame = FlowFrame{Data: fr.Data, Width: fr.Width, Height: fr.Height, Seq: f.frame.Seq + 1}
	f.haveFrame = true
	f.mu.Unlock()
	select {
	case f.frameSig <- struct{}{}:
	default:
	}
}

// NextFrame waits for a frame newer than lastSeq (or the flow's
// resolution — ErrFlowResolved — or the request's end).
func (f *browserFlow) NextFrame(ctx context.Context, lastSeq int64) (FlowFrame, error) {
	for {
		f.mu.Lock()
		if f.state != flowStatusPending {
			f.mu.Unlock()
			return FlowFrame{}, ErrFlowResolved
		}
		if f.haveFrame && f.frame.Seq > lastSeq {
			fr := f.frame
			f.mu.Unlock()
			return fr, nil
		}
		f.mu.Unlock()
		select {
		case <-f.done:
			return FlowFrame{}, ErrFlowResolved
		case <-ctx.Done():
			return FlowFrame{}, ctx.Err()
		case <-f.frameSig: // possibly stale — re-check and loop
		}
	}
}

// registerBrowserFlow registers the request_user_browser tool (the
// model's surface over the browser flow — see the file header). It is
// registered unconditionally, like web_browser: a host without a desktop
// browser gets the tool's "unavailable" result at use time.
func registerBrowserFlow(r *ToolRegistry, a *Agent) error {
	return r.Register(Tool{
		Name: "request_user_browser",
		Description: "Hand this conversation's browser tab to the USER so they operate it directly — use it when the page is behind a human-only gate: " +
			"a login form, a 2FA / one-time code, a CAPTCHA, an account-verification challenge. " +
			"It shows the user a card with a preview of the current tab and blocks until they complete the flow (they were at the keyboard in the browser window), cancel it, or stop responding (10-minute timeout). " +
			"While it is pending the browser is locked for this user across every conversation — every web_browser call, read included, is refused until it resolves. " +
			"When it completes, read the page (text) to see the state — if a gate remains (a multi-step flow the user finished only part of), call this tool again to hand the browser back to them. " +
			"What the user types (passwords, codes) never reaches you, and the result carries no page data. " +
			"Do not call it for pages you can operate yourself — only when the page explicitly requires a human.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"note": map[string]any{"type": "string", "description": "one line shown on the card: what the user is being asked to do (e.g. \"the bank login expired — please sign in again\")"},
			},
		},
		Execute: a.execRequestUserBrowser,
	})
}

// execRequestUserBrowser is the tool's executor: start the flow, BLOCK
// (like interactive_exec — the model's call is done, nothing accrues
// while the user works), and return the state as a text result. The
// result names the tab and the next move — the model never sees what the
// user typed (the relay invariant).
func (a *Agent) execRequestUserBrowser(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	convID := conversationFromContext(ctx)
	if convID == "" {
		return "request_user_browser needs a running conversation (this call has no conversation context).", nil
	}
	var p struct {
		Note string
	}
	_ = json.Unmarshal(args, &p)
	p.Note = trimNote(p.Note)
	f, err := a.StartBrowserFlow(ctx, handle, convID, p.Note)
	if err != nil {
		return fmt.Sprintf("could not start the browser flow: %v", err), nil
	}
	// The wait must not pin the pool (the tier-2 yield only fires at a
	// batch boundary, AFTER this blocking call returns — see waitYielding):
	// at the wait's chunk boundaries, the turn yields its slot while other
	// work is queued for the conversation's model.
	state := f.waitYielding(ctx, flowWaitChunk, a.flowYieldIfBusy(ctx, handle, convID))
	f.mu.Lock()
	url := f.card.URL
	f.mu.Unlock()
	where := url
	if where == "" {
		where = "the current page"
	}
	switch state {
	case flowStatusCompleted:
		return fmt.Sprintf("the user completed the browser flow for %s. Read the page to see the state; if a gate is still up, call request_user_browser again.", where), nil
	case flowStatusCancelled:
		return fmt.Sprintf("the user cancelled the browser flow for %s — the browser is available again.", where), nil
	case flowStatusTimeout:
		return fmt.Sprintf("the browser flow for %s timed out — the flow can be requested again.", where), nil
	case flowStatusClosed:
		return fmt.Sprintf("the browser flow for %s was interrupted by a server restart.", where), nil
	default: // the turn's context ended while pending — the flow continues
		return "the turn was interrupted while the browser flow was pending — the flow continues (the user can still complete it).", nil
	}
}

// flowYieldIfBusy builds the flow wait's yielder: it yields the turn's
// slot (tier 2: re-queued at the pool's FIFO tail) ONLY while other work
// is waiting in the pool — with an empty queue a yield would just hand the
// slot straight back (the same empty-queue rule as the batch-boundary
// yield). Nil = a plain wait: the context is not a scheduler job (direct
// calls, tests) or the conversation's model cannot be resolved (the wait
// blocking is then the safe default — nothing can be queued behind a
// model the scheduler has no pool for).
func (a *Agent) flowYieldIfBusy(ctx context.Context, handle, convID string) func() error {
	yield := YieldFromContext(ctx)
	if yield == nil || a.sched == nil {
		return nil
	}
	us, err := a.userStore(handle)
	if err != nil {
		return nil
	}
	conv, err := us.GetConversation(convID)
	if err != nil || conv.ActiveModelID == "" {
		return nil
	}
	modelID := conv.ActiveModelID // the pool this turn's job runs in
	// The yield-save target: the provider this turn's model calls run on
	// (resolved at construction — the conversation's model cannot change
	// mid-turn, and the slot's KV is what THIS provider wrote).
	p, _ := a.providerFor(modelID)
	return func() error {
		if a.sched.QueueLen(modelID) > 0 {
			// The slot is about to go to another conversation — persist
			// this conversation's KV cache first (the yield-save rule).
			a.saveKVBeforeYield(ctx, p, convID)
			return yield()
		}
		return nil
	}
}

// newFlowID is the flow's id (time-ordered + random — the card row's
// payload and the artifact dir's name).
func newFlowID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + hex.EncodeToString(b)
}

// closeBrowserFlows resolves every pending flow (server shutdown — the
// blocked tools return the "interrupted" result and release).
func (a *Agent) closeBrowserFlows(state string) {
	a.flowMu.Lock()
	flows := make([]*browserFlow, 0, len(a.flows))
	for _, f := range a.flows {
		flows = append(flows, f)
	}
	a.flowMu.Unlock()
	for _, f := range flows {
		f.Finish(state)
	}
}

// trimNote keeps a card note short (it renders on the card).
func trimNote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
