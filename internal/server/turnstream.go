package server

import (
	"net/http"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/auth"
)

// turnStreamer is the in-memory in-flight-turn fan-out for a single-process
// server (the same deployment constraint as the eventHub — the hub is the
// seam; a multi-instance deployment would need a shared transport here too).
// The turn started by POST /messages/stream is the publisher; its live
// events go to every attached VIEWER: the originating tab plus any number
// of re-attaching ones — a tab that left mid-turn and came back (the POST
// stream was aborted with it), or a second tab / device that never had
// the turn.
//
// The persisted conversation stays the source of truth: the fan-out carries only what the store does not have
// yet — the in-flight BUBBLE (the reasoning + text accumulated since the
// last tool call) and the live events from the attach point on. A viewer
// that attaches late reconciles the rest from the store (the usual
// history pull + nudge sync), exactly like the multi-tab case — a dropped
// event can only DELAY a viewer by one nudge, never lose or duplicate
// content.
type turnStreamer struct {
	mu    sync.Mutex
	turns map[string]*inflightTurn // conversation id -> turn
}

// inflightTurn is one running turn: the viewer set (each a buffered
// channel drained by the viewer's own handler goroutine) + the current
// bubble. The bubble resets on every tool event — the same boundary the
// client uses when it starts a fresh assistant row (the model's next
// reply lands BELOW the tool rows).
type inflightTurn struct {
	mu        sync.Mutex
	subs      map[chan turnEvent]struct{}
	reasoning string // current bubble: accumulated reasoning
	text      string // current bubble: accumulated content
	token     string // current bubble: the ReplyStart-minted identity key
}

// turnEvent is one event on the fan-out (the same name/payload pairs the
// POST stream has always spoken: message, tool, tool_done, usage,
// compaction, browser_flow, vault_flow, agentmsg, done, error).
type turnEvent struct {
	name    string
	payload any
}

// turnStreamBuf is a viewer's event buffer (the eventHub's 16): it
// absorbs brief reader pauses; a full buffer drops the oldest (see
// burst).
const turnStreamBuf = 16

func newTurnStreamer() *turnStreamer {
	return &turnStreamer{turns: map[string]*inflightTurn{}}
}

// start registers the turn as the conversation's in-flight live view. A
// stale entry (a crash between its last end and now, or a same-
// conversation turn from a racing tab) is PREEMPTED: its viewers get the
// terminal "error" event and the new turn owns the view — an orphaned
// viewer (no terminal) would sit on a silent stream forever.
func (t *turnStreamer) start(convID string) {
	t.mu.Lock()
	old := t.turns[convID]
	t.turns[convID] = &inflightTurn{subs: map[chan turnEvent]struct{}{}}
	t.mu.Unlock()
	if old != nil {
		old.burst(turnEvent{
			name:    "error",
			payload: map[string]string{"error": "the turn was interrupted by a new one in the same conversation"},
		})
	}
}

// attach returns a viewer channel + cancel + the current bubble snapshot
// (the late joiner's catch-up). ok=false when no turn is in flight (the
// endpoint answers 409 — the common case: the persisted history IS the
// whole story).
func (t *turnStreamer) attach(convID string) (<-chan turnEvent, func(), string, string, string, bool) {
	t.mu.Lock()
	it, ok := t.turns[convID]
	t.mu.Unlock()
	if !ok {
		return nil, nil, "", "", "", false
	}
	ch := make(chan turnEvent, turnStreamBuf)
	it.mu.Lock()
	it.subs[ch] = struct{}{}
	reasoning, text, token := it.reasoning, it.text, it.token
	it.mu.Unlock()
	// The turn can END between the lookup and the subscribe: the terminal
	// would then never reach this viewer (it was broadcast before we
	// joined). Re-check; if the turn is gone the caller 409s and the
	// client reconciles from the store — the turn is finished by then.
	t.mu.Lock()
	still := t.turns[convID] == it
	t.mu.Unlock()
	if !still {
		it.mu.Lock()
		delete(it.subs, ch)
		it.mu.Unlock()
		return nil, nil, "", "", "", false
	}
	cancel := func() {
		it.mu.Lock()
		delete(it.subs, ch)
		it.mu.Unlock()
	}
	return ch, cancel, reasoning, text, token, true
}

// publish fans one event out to every attached viewer (the originating
// stream included) and tracks the in-flight bubble. Non-blocking with the
// eventHub's discipline: a slow or dead viewer must NEVER stall the turn
// — a full buffer drops the OLDEST event (the viewer that fell out of
// pace reconciles from the store on its next nudge). Safe to call with
// no subscribers (a turn whose viewers all left keeps running; its
// events simply have no audience until someone attaches).
func (t *turnStreamer) publish(convID, name string, payload any) {
	t.mu.Lock()
	it := t.turns[convID]
	t.mu.Unlock()
	if it == nil {
		return
	}
	// The bubble tracks the CURRENT assistant row (a late joiner's
	// snapshot): text/reasoning deltas accumulate into it, and a row
	// boundary starts a fresh one — the "tool" event (the tool-call
	// carrier row was persisted) or the "assistant" event (a tool-less
	// mid-turn row was persisted). The client's rendering uses the same
	// boundaries (the tool rows land, the model's next reply below them).
	if name == "message" || name == "tool" || name == "assistant" || name == "reply_start" {
		it.mu.Lock()
		switch name {
		case "message":
			if p, ok := payload.(map[string]any); ok {
				if r, ok := p["reasoning"].(string); ok {
					it.reasoning += r
				}
				if d, ok := p["delta"].(string); ok {
					it.text += d
				}
			}
		case "reply_start":
			// The fresh bubble's identity key (the next reply's row).
			if p, ok := payload.(map[string]any); ok {
				if tok, ok := p["token"].(string); ok {
					it.token = tok
				}
			}
		case "tool", "assistant":
			it.reasoning, it.text, it.token = "", "", ""
		}
		it.mu.Unlock()
	}
	it.burst(turnEvent{name: name, payload: payload})
}

// end sends the terminal event (done | error) to every viewer and removes
// the turn. Subsequent attach calls 409 (the turn is over — the store
// has the whole story).
func (t *turnStreamer) end(convID, name string, payload any) {
	t.mu.Lock()
	it := t.turns[convID]
	delete(t.turns, convID)
	t.mu.Unlock()
	if it == nil {
		return
	}
	it.burst(turnEvent{name: name, payload: payload})
}

// burst delivers e to every viewer without blocking the publisher (the
// drop-oldest policy, the eventHub's). The terminal events ride the same
// buffer: a viewer whose 16-deep buffer is full of live events misses at
// most the oldest of them — its connection then goes quiet and it
// reconciles from the store.
func (it *inflightTurn) burst(e turnEvent) {
	it.mu.Lock()
	ks := make([]chan turnEvent, 0, len(it.subs))
	for k := range it.subs {
		ks = append(ks, k)
	}
	it.mu.Unlock()
	for _, k := range ks {
		select {
		case k <- e:
		default:
			select {
			case <-k:
			default:
			}
			select {
			case k <- e:
			default:
			}
		}
	}
}

// attachTurnStream is the re-attach point for an in-flight turn: the
// streaming connection a client that LEFT a mid-turn conversation loses
// (the POST stream was aborted with it; the turn kept running server-side
// and is persisted, but the in-flight bubble — the reasoning + text the
// store does not have yet — was only ever on that stream). The client
// fetches the persisted history the usual way (openConversation's
// loadHistory) and attaches HERE: a "snapshot" event carries the
// in-flight bubble — ALWAYS, even an empty one (the thinking phase,
// before the first reasoning token: an attach that sent no snapshot
// would leave the re-entering view with nothing to show until the first
// live event) — then the live events continue until the turn ends
// (done | error closes the stream). The snapshot is the attach
// handshake: the client keys its thinking placeholder off it. No
// in-flight turn: 409 (the common case — nothing to attach to).
func (a *App) attachTurnStream(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	id := r.PathValue("id")
	// Ownership: the conversation must be the user's (the store is
	// per-user — a foreign id is a 404, exactly like getMessages).
	if _, err := a.ag.Conversation(u.Handle, id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found"})
		return
	}
	ch, cancel, reasoning, text, token, ok := a.turns.attach(id)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "no in-flight turn"})
		return
	}
	defer cancel()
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

	// The stream's write lock: the main loop writes events (from the
	// caller goroutine) while the keepalive writes from its own — the
	// ResponseWriter is not safe for concurrent use, so every write +
	// flush takes the lock (the send stream's streamMu pattern).
	var streamMu sync.Mutex
	writeEvent := func(name string, payload any) error {
		streamMu.Lock()
		defer streamMu.Unlock()
		return sseEventWriter(w, flusher)(name, payload)
	}
	// The snapshot ALWAYS goes (see the doc: the attach handshake — the
	// client creates its thinking placeholder off it, even for an empty
	// bubble).
	snap := map[string]any{"reasoning": reasoning, "text": text}
	if token != "" {
		snap["token"] = token // the in-flight bubble's identity key
	}
	if err := writeEvent("snapshot", snap); err != nil {
		return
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
				_, err := w.Write([]byte(": keepalive\n\n"))
				if err == nil {
					flusher.Flush()
				}
				streamMu.Unlock()
				if err != nil {
					return
				}
			}
		}
	}()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			if err := writeEvent(ev.name, ev.payload); err != nil {
				return
			}
			if ev.name == "done" || ev.name == "error" {
				return // the turn is over — the store has the whole story
			}
		}
	}
}
