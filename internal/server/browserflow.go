package server

// The browser flow's HTTP surface (the design log's BROWSER FLOW): the
// card's static preview (snapshot), the streaming popup (the frame
// stream + the input relay), and the card's buttons (complete/cancel).
// Auth = chatGate (the owner's own conversations); the endpoints re-check
// the flow's user + conversation on top (a flow is only reachable from
// the conversation that asked for it). The relay stays a FILTER, not a
// pipe: frames in, whitelisted input out — the server adds no new CDP
// surface (the browser's DispatchInput whitelist refuses anything else:
// no Runtime.evaluate, no network domain, no target management). What the
// user types never passes through the agent: no tool result, no context,
// no store row.

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/agent"
	"github.com/utopiafallen/bevin/internal/auth"
)

// flowEndpoint resolves a flow route's target: the flow must exist,
// belong to the session user, and be the flow of the named conversation.
func (a *App) flowEndpoint(r *http.Request) (agent.Flow, bool) {
	u := auth.UserFromContext(r.Context())
	f, ok := a.ag.FlowByID(r.PathValue("flow"))
	if !ok {
		return nil, false
	}
	if f.Handle() != u.Handle || f.ConvID() != r.PathValue("id") {
		return nil, false
	}
	return f, true
}

// getBrowserFlowSnapshot serves the card's static preview (the JPEG taken
// at flow-request time — BEFORE the user types anything, so it carries no
// credential; the complete result carries no pixels at all).
func (a *App) getBrowserFlowSnapshot(w http.ResponseWriter, r *http.Request) {
	f, ok := a.flowEndpoint(r)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "flow not found"})
		return
	}
	data, err := a.ag.FlowSnapshot(f.ID())
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "snapshot not available"})
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// streamBrowserFlow streams the popup's frames (SSE): one "frame" event
// per screencast frame (base64 JPEG + the device dimensions the canvas
// scales to), and a final "status" event when the flow resolves (the
// client settles the card and closes the popup). The screencast is
// EVENT-DRIVEN — frames flow only while the page changes — so a quiet
// page gets keepalive comments (the stream idiom) instead of silence.
func (a *App) streamBrowserFlow(w http.ResponseWriter, r *http.Request) {
	f, ok := a.flowEndpoint(r)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "flow not found"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}
	// The screencast runs while a popup is open (refcounted — a second
	// popup of the same flow reuses the stream).
	if err := f.EnsureScreencast(); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	defer f.ReleaseScreencast()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// The stream's write lock: the frame loop writes from this goroutine,
	// the keepalive from its own (the ResponseWriter is not safe for
	// concurrent use).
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
				_, err := w.Write([]byte(": keepalive\n\n"))
				if err == nil {
					flusher.Flush()
				}
				streamMu.Unlock()
				if err != nil {
					return // the client is gone
				}
			}
		}
	}()

	var lastSeq int64
	// The stream's FIRST frame: the page's current state (a fresh capture
	// — CurrentSnapshot), sent before the live loop. The screencast is
	// damage-driven, so a static page (the common case — the agent loaded
	// and read it before the handoff) would emit no frame at all and the
	// popup would open black. Best-effort: a failed capture falls through
	// to the live frames (the client says "waiting" meanwhile).
	if snap, sw, sh, serr := f.CurrentSnapshot(r.Context()); serr == nil {
		if werr := writeEvent("frame", map[string]any{
			"data": base64.StdEncoding.EncodeToString(snap),
			"w":    sw,
			"h":    sh,
		}); werr != nil {
			return // the client is gone; the screencast stops (deferred)
		}
	}
	for {
		fr, err := f.NextFrame(r.Context(), lastSeq)
		if err != nil {
			if errors.Is(err, agent.ErrFlowResolved) {
				_ = writeEvent("status", map[string]string{"state": f.State()})
			}
			return
		}
		lastSeq = fr.Seq
		if werr := writeEvent("frame", map[string]any{
			"data": base64.StdEncoding.EncodeToString(fr.Data),
			"w":    fr.Width,
			"h":    fr.Height,
		}); werr != nil {
			return // the client is gone; the screencast stops (deferred)
		}
	}
}

// postBrowserFlowInput relays one of the popup's input events to the tab
// (the filtered half of the relay). The body is the popup's captured
// event: {kind: "mouse"|"key"|"text", …} → one of the whitelisted CDP
// Input.* methods (Input.insertText is the popup's paste path — a remote
// user pasting from their own device's password manager is the realistic
// bank-login path; the value transits only this relay). The event never
// passes through the agent: no tool result, no context, no store.
func (a *App) postBrowserFlowInput(w http.ResponseWriter, r *http.Request) {
	f, ok := a.flowEndpoint(r)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "flow not found"})
		return
	}
	var req struct {
		Kind string `json:"kind"` // mouse | key | text
		// mouse — Input.dispatchMouseEvent:
		Type       string  `json:"type"` // mousePressed | mouseReleased | mouseMoved | mouseWheel
		X          float64 `json:"x"`
		Y          float64 `json:"y"`
		Button     string  `json:"button"`
		ClickCount int     `json:"click_count"`
		DeltaX     float64 `json:"delta_x"`
		DeltaY     float64 `json:"delta_y"`
		// key — Input.dispatchKeyEvent:
		Key                   string `json:"key"`
		Code                  string `json:"code"`
		Text                  string `json:"text"`
		WindowsVirtualKeyCode int    `json:"windows_virtual_key_code"`
		// text — Input.insertText (the paste path):
		Body string `json:"body"`
		// mouse + key: the CDP modifier bitmask (Alt=1, Ctrl=2, Meta/Command=4, Shift=8)
		Modifiers int `json:"modifiers"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var method string
	var params map[string]any
	switch req.Kind {
	case "mouse":
		method = "Input.dispatchMouseEvent"
		params = map[string]any{"type": req.Type, "x": req.X, "y": req.Y, "modifiers": req.Modifiers}
		if req.Button != "" {
			params["button"] = req.Button
		}
		if req.ClickCount > 0 {
			params["clickCount"] = req.ClickCount
		}
		if req.Type == "mouseWheel" {
			params["deltaX"] = req.DeltaX
			params["deltaY"] = req.DeltaY
		}
	case "key":
		method = "Input.dispatchKeyEvent"
		params = map[string]any{"type": req.Type, "modifiers": req.Modifiers}
		if req.Key != "" {
			params["key"] = req.Key
		}
		if req.Code != "" {
			params["code"] = req.Code
		}
		if req.Text != "" {
			params["text"] = req.Text
		}
		if req.WindowsVirtualKeyCode != 0 {
			params["windowsVirtualKeyCode"] = req.WindowsVirtualKeyCode
		}
	case "text":
		method = "Input.insertText"
		params = map[string]any{"text": req.Body}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind must be mouse, key, or text"})
		return
	}
	if err := f.Input(r.Context(), method, params); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// postBrowserFlowFinish is the card's buttons: {action: "complete"} → the
// tool returns the success result (the agent then verifies with a TEXT
// read and re-invokes the tool if a gate remains); {action: "cancel"} →
// the cancelled result. Both resolve the flow (the lockout lifts, the
// blocked tool unblocks, the card settles in place on every device).
func (a *App) postBrowserFlowFinish(w http.ResponseWriter, r *http.Request) {
	f, ok := a.flowEndpoint(r)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "flow not found"})
		return
	}
	var req struct {
		Action string `json:"action"` // complete | cancel
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	switch req.Action {
	case "complete":
		f.Complete()
	case "cancel":
		f.Cancel()
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "action must be complete or cancel"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
