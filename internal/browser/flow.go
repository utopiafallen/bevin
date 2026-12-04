package browser

// The browser-flow relay's browser-side half (the design log's BROWSER FLOW
// section): a STATIC snapshot for the card, a live CDP screencast for the
// streaming popup, and the filtered input relay (user pointer/keyboard
// events → CDP Input.* on the tab). The relay is a FILTER, not a pipe —
// screencast frames in, whitelisted input events out, nothing else: no
// Runtime.evaluate, no network domain, no target management (an XSS in the
// web UI must not reach the user's logged-in session). What the user types
// in the popup travels only this relay — never the agent's context, never
// the store, never a tool result.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"log"
	"sync"
	"time"
)

// Snapshot returns the tab's viewport as a JPEG (CDP
// Page.captureScreenshot, viewport only — never captureBeyondViewport):
// the browser-flow card's static preview, taken at flow-request time,
// BEFORE the user interacts, so it can carry no typed credential. The
// decode check rejects a CDP failure shape or a blank target up front
// (the card would render a broken image otherwise).
func (i *Instance) Snapshot(ctx context.Context, tabID string) ([]byte, error) {
	session, err := i.SessionFor(ctx, tabID)
	if err != nil {
		return nil, err
	}
	res, err := i.cdp.Call(ctx, session, "Page.captureScreenshot", map[string]any{
		"format":  "jpeg",
		"quality": 60,
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &out); err != nil || out.Data == "" {
		return nil, fmt.Errorf("Page.captureScreenshot returned no image data")
	}
	raw, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return nil, fmt.Errorf("decoding the screenshot: %w", err)
	}
	if _, err := jpeg.Decode(bytes.NewReader(raw)); err != nil {
		return nil, fmt.Errorf("the screenshot is not a decodable image: %w", err)
	}
	return raw, nil
}

// ScreencastFrame is one Page.screencastFrame event's payload: the
// viewport JPEG + the frame identifier the ack must pass back (the
// event's sessionId PARAM — Chromium's per-cast frame counter, NOT a CDP
// session — see castAcker) + the device dimensions (the popup's canvas
// scales to them).
type ScreencastFrame struct {
	Data      []byte
	SessionID string
	Width     int
	Height    int
}

// frameSlot is a LATEST-WINS frame slot: screencast frames are a stream,
// and a slow consumer must keep the newest frame and drop older ones —
// never queue stale pixels. The signal channel holds at most one token:
// a failed (full) send means a wake is already pending, so no frame can
// be silently lost. The store generation lets the consumer skip STALE
// wakes — a wake can be consumed after a newer store already rode that
// same wake, and without the generation the latest frame would be
// delivered twice.
type frameSlot struct {
	mu    sync.Mutex
	frame ScreencastFrame
	has   bool
	seq   uint64
	sig   chan struct{} // cap 1
}

func (s *frameSlot) store(f ScreencastFrame) {
	s.mu.Lock()
	s.frame = f
	s.has = true
	s.seq++
	s.mu.Unlock()
	select {
	case s.sig <- struct{}{}:
	default:
	}
}

// load returns the latest frame + its store generation (the consumer
// compares generations to skip a stale wake).
func (s *frameSlot) load() (ScreencastFrame, uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frame, s.seq, s.has
}

// castState is the instance's single active screencast (one per instance —
// the flow is the only consumer, and a user has at most one flow at a
// time).
type castState struct {
	session  string
	cancelCh chan struct{}        // closed by StopScreencast
	done     chan struct{}        // closed when the pump exits
	ackCh    chan json.RawMessage // the frame identifiers (the exact JSON
	// tokens the frame events carried)
	slot frameSlot
}

// StartScreencast begins streaming the tab's viewport to onFrame (CDP
// Page.startScreencast — Chromium's native remote-mirroring path: JPEG
// frames at the page's own frame rate, decoupled from any OS window, so it
// works for a visible WSLg window, a Windows browser launched from WSL, or
// a headless display). onFrame is called from the pump goroutine (NEVER
// the CDP read loop — a CDP Call from inside the event sink deadlocks on
// the read loop) and may block briefly. One screencast per instance;
// StopScreencast first.
func (i *Instance) StartScreencast(ctx context.Context, tabID string, onFrame func(ScreencastFrame)) error {
	i.castMu.Lock()
	if i.cast != nil {
		i.castMu.Unlock()
		return fmt.Errorf("a screencast is already running on this browser")
	}
	i.castMu.Unlock()

	session, err := i.SessionFor(ctx, tabID)
	if err != nil {
		return err
	}
	st := &castState{
		session:  session,
		cancelCh: make(chan struct{}),
		done:     make(chan struct{}),
		ackCh:    make(chan json.RawMessage, 16),
	}
	st.slot.sig = make(chan struct{}, 1)

	if _, err := i.cdp.Call(ctx, session, "Page.startScreencast", map[string]any{
		"format":        "jpeg",
		"quality":       50,
		"maxWidth":      1600,
		"maxHeight":     1200,
		"everyNthFrame": 1,
	}); err != nil {
		close(st.cancelCh)
		return err
	}
	i.castMu.Lock()
	if i.cast != nil { // lost a start race — the winner's stream stands
		i.castMu.Unlock()
		close(st.cancelCh)
		i.cdp.Call(ctx, session, "Page.stopScreencast", nil)
		return fmt.Errorf("a screencast is already running on this browser")
	}
	i.cast = st
	i.castMu.Unlock()

	go i.castAcker(st)
	go i.castPump(st, onFrame)
	return nil
}

// castRoute receives a Page.screencastFrame event (called from the CDP
// read loop via the event sink — NON-BLOCKING by contract: it parses the
// frame, stores it in the latest slot, and enqueues the ack; the ack
// itself rides the acker goroutine, because a CDP Call from the read loop
// deadlocks).
func (i *Instance) castRoute(params json.RawMessage) {
	i.castMu.Lock()
	st := i.cast
	i.castMu.Unlock()
	if st == nil {
		return
	}
	var p struct {
		Data string `json:"data"`
		// The frame identifier (the ack's sessionId param) as the RAW
		// JSON token: modern Chrome sends a NUMBER (the per-cast
		// counter), older builds sent a STRING — parsing to one fixed
		// type silently drops every frame on the other (the whole
		// stream died this way). The ack echoes the token back
		// type-exact (castAcker), so both shapes work.
		SessionID json.RawMessage `json:"sessionId"`
		Metadata  struct {
			DeviceWidth  int `json:"deviceWidth"`
			DeviceHeight int `json:"deviceHeight"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	raw, err := base64.StdEncoding.DecodeString(p.Data)
	if err != nil {
		return
	}
	st.slot.store(ScreencastFrame{
		Data:      raw,
		SessionID: identString(p.SessionID),
		Width:     p.Metadata.DeviceWidth,
		Height:    p.Metadata.DeviceHeight,
	})
	select {
	case st.ackCh <- p.SessionID:
	default: // the acker is slow; dropping an ack only paces the stream
	}
}

// identString renders a frame-identifier token in its plain form (a JSON
// string unquoted, anything else — e.g. the numeric form — as-is).
func identString(tok json.RawMessage) string {
	var s string
	if err := json.Unmarshal(tok, &s); err == nil {
		return s
	}
	return string(tok)
}

// castPump forwards new frames to onFrame (the flow's push). It runs until
// StopScreencast cancels it. A stale wake (its slot generation was
// already delivered under an earlier wake) is skipped, never
// re-delivered.
func (i *Instance) castPump(st *castState, onFrame func(ScreencastFrame)) {
	defer close(st.done)
	var lastSeen uint64
	for {
		select {
		case <-st.slot.sig:
			if f, gen, ok := st.slot.load(); ok && gen != lastSeen && onFrame != nil {
				lastSeen = gen
				onFrame(f)
			}
		case <-st.cancelCh:
			return
		}
	}
}

// castAcker acknowledges frames (Page.screencastFrameAck — the browser
// holds back the next frame until its predecessor is acked; an un-acked
// backlog of maxFramesInFlight freezes the stream). The ack rides TWO
// different "sessionIds": the command is sent ON the cast's CDP session
// (the one startScreencast used), and its sessionId PARAM is the frame
// identifier the frame event carried — Chromium's PageHandler keeps a
// per-cast counter and only accepts an ack whose param matches it.
// Sending the command on the identifier's "session" targets a session
// that doesn't exist, Chrome rejects it, the counter never decrements,
// and the stream dies after a handful of frames. The identifier is
// echoed back as the EXACT JSON token the event carried (Chrome 151
// sends a number; a string ack is rejected by its int binding) — and a
// slow or failing ack only PACES the stream; the browser never needs
// more than a bounded backlog to keep a frame rate.
func (i *Instance) castAcker(st *castState) {
	for {
		select {
		case tok := <-st.ackCh:
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, err := i.cdp.Call(cctx, st.session, "Page.screencastFrameAck", map[string]any{"sessionId": json.RawMessage(tok)})
			cancel()
			if err != nil {
				log.Printf("bevin: screencast ack: %v", err)
			}
		case <-st.cancelCh:
			return
		}
	}
}

// StopScreencast ends the active screencast (cancel the pump/acker, then
// Page.stopScreencast — best-effort; a dead connection has already ended
// the stream). Idempotent.
func (i *Instance) StopScreencast(ctx context.Context) error {
	i.castMu.Lock()
	st := i.cast
	i.cast = nil
	i.castMu.Unlock()
	if st == nil {
		return nil
	}
	close(st.cancelCh)
	cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := i.cdp.Call(cctx, st.session, "Page.stopScreencast", nil); err != nil {
		log.Printf("bevin: stopping the screencast: %v", err)
	}
	select {
	case <-st.done:
	case <-cctx.Done():
	}
	return nil
}

// inputMethods is the whitelisted CDP Input.* surface the browser-flow
// relay may dispatch: the popup's pointer/keyboard events, and insertText
// (the popup's paste path — a remote user pasting from their own device's
// password manager is the realistic bank-login path). Anything else is
// refused at the relay.
var inputMethods = map[string]bool{
	"Input.dispatchMouseEvent": true,
	"Input.dispatchKeyEvent":   true,
	"Input.insertText":         true,
}

// DispatchInput relays one user input event to the tab (the filtered half
// of the browser-flow relay — see the file header). The event never
// passes through the agent: no tool result, no context, no store.
func (i *Instance) DispatchInput(ctx context.Context, tabID, method string, params map[string]any) error {
	if !inputMethods[method] {
		return fmt.Errorf("input method %q is not allowed by the relay", method)
	}
	session, err := i.SessionFor(ctx, tabID)
	if err != nil {
		return err
	}
	_, err = i.cdp.Call(ctx, session, method, params)
	return err
}

// PageInputScale returns the factor that turns captured-frame
// (device-pixel) coordinates into CDP Input coordinates (CSS pixels of
// the page's viewport): the page's device-pixel ratio times its visual
// zoom. A host browser at 125%/150% display scaling renders the page in
// more physical pixels per CSS pixel — the screencast frame (and the
// card preview) are physical pixels, Input.* dispatch is CSS — so
// without the division every relayed click lands OFFSET by that factor
// (the user's cursor sits on the button, the page gets a click that
// misses it). A fetch failure yields 1 (the unscaled mapping — the
// correct answer at 100% scaling; a degraded one on a scaled host,
// which is the pre-fix behavior rather than a new failure).
func (i *Instance) PageInputScale(ctx context.Context, tabID string) float64 {
	session, err := i.SessionFor(ctx, tabID)
	if err != nil {
		return 1
	}
	raw, err := i.cdp.Call(ctx, session, "Page.getLayoutMetrics", map[string]any{})
	if err != nil {
		return 1
	}
	var m struct {
		CSSVisualViewport struct {
			DevicePixelRatio float64 `json:"devicePixelRatio"`
			Scale            float64 `json:"scale"`
		} `json:"cssVisualViewport"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return 1
	}
	s := m.CSSVisualViewport.DevicePixelRatio * m.CSSVisualViewport.Scale
	if s <= 0 {
		return 1
	}
	return s
}
