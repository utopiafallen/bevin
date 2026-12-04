package browser

// The browser-flow relay's browser side (flow.go) against a fake CDP
// endpoint: the snapshot's payload check (a broken preview is an error,
// not a broken image), the screencast's frame path (event → latest slot →
// pump → onFrame, with the per-frame ack — the fake validates the ack
// the way Chrome does: the command must ride the cast's session and pass
// back the frame identifier, or it's a dead ack), its lifecycle (one per
// instance, stop is idempotent, restart works), and the input relay's
// whitelist (a refused method must not reach the wire — the XSS boundary
// of the design log's BROWSER FLOW section).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

// testJPEG encodes a small real JPEG (the snapshot/frame payload must
// survive a decode — the fake answers with bytes, not vibes).
func testJPEG(t *testing.T, w, h int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 7), G: uint8(y * 3), B: 100, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 60}); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// fakeFlow is the fake CDP's state: the recorded wire (request bodies, in
// order — the tests assert that a refused method never reaches it and
// that a call carries the flattened session), the VALID screencast acks
// (Chrome's rule: the command must ride the real session and pass back
// the frame identifier — anything else is rejected and counted in
// acksBad), the pushed-but-unacked identifiers, and the screenshot
// payload knob.
type fakeFlow struct {
	mu        sync.Mutex
	bodies    []string
	acks      []string
	acksBad   int
	pushed    map[string]bool
	pushedRaw map[string]bool // the exact JSON tokens (type matters to Chrome)
	push      chan []byte     // raw event frames the test pushes to the client
	jpegB64   string          // the Page.captureScreenshot payload
}

// fakeFlowCDP is a CDP endpoint for the flow tests: canned answers for
// the flow's methods + the event-push channel (a frame stream's only
// source in a test). The reader and the writer run in separate
// goroutines with a single writer (a websocket conn is not safe for
// concurrent writes).
func fakeFlowCDP(t *testing.T) (*httptest.Server, *fakeFlow) {
	t.Helper()
	f := &fakeFlow{push: make(chan []byte, 16), pushed: map[string]bool{}, pushedRaw: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		done := make(chan struct{})
		defer close(done)
		reqCh := make(chan []byte, 16)
		go func() {
			for {
				_, data, err := c.Read(r.Context())
				if err != nil {
					return
				}
				select {
				case reqCh <- data:
				case <-done:
					return
				}
			}
		}()
		defer c.Close(websocket.StatusNormalClosure, "")
		for {
			select {
			case <-r.Context().Done():
				return
			case data := <-reqCh:
				var req struct {
					ID        int            `json:"id"`
					Method    string         `json:"method"`
					SessionID string         `json:"sessionId"`
					Params    map[string]any `json:"params"`
				}
				if err := json.Unmarshal(data, &req); err != nil {
					t.Errorf("decode request: %v", err)
					continue
				}
				f.mu.Lock()
				f.bodies = append(f.bodies, string(data))
				if req.Method == "Page.screencastFrameAck" {
					// Chrome's rule: the command must arrive ON
					// the real session (an unknown session is
					// rejected before any handler sees it) and its
					// sessionId param must be the EXACT JSON token
					// a pushed frame carried — same value AND same
					// type (the PageHandler's counter is an int; a
					// string param fails the binding, and a numeric
					// event answered by a string ack fails too).
					var rawReq struct {
						Params struct {
							Token json.RawMessage `json:"sessionId"`
						} `json:"params"`
					}
					tokOK := json.Unmarshal(data, &rawReq) == nil
					sid, _ := tokenString(req.Params["sessionId"])
					rawTok := string(rawReq.Params.Token)
					if req.SessionID == "SESS999" && tokOK && f.pushedRaw[rawTok] {
						delete(f.pushedRaw, rawTok)
						delete(f.pushed, sid)
						f.acks = append(f.acks, sid)
					} else {
						f.acksBad++
					}
				}
				jpeg := f.jpegB64
				f.mu.Unlock()
				var resp string
				switch req.Method {
				case "Page.captureScreenshot":
					resp = fmt.Sprintf(`{"id":%d,"result":{"data":"%s"}}`, req.ID, jpeg)
				case "Target.attachToTarget":
					resp = fmt.Sprintf(`{"id":%d,"result":{"sessionId":"SESS999"}}`, req.ID)
				default:
					resp = fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)
				}
				if err := c.Write(r.Context(), websocket.MessageText, []byte(resp)); err != nil {
					return
				}
			case ev := <-f.push:
				if err := c.Write(r.Context(), websocket.MessageText, ev); err != nil {
					return
				}
			}
		}
	}))
	return srv, f
}

// sendFrame pushes one Page.screencastFrame event in the REAL Chrome
// shape: the top-level sessionId is the CDP session, and the params
// sessionId is the FRAME IDENTIFIER (the PageHandler's per-cast counter)
// — two different things, and the ack must ride the former while passing
// back the latter. Modern Chrome carries the identifier as a JSON NUMBER
// (older builds: a string); the ident arg models both (numeric strings
// go out as numbers, like Chrome 151).
func (f *fakeFlow) sendFrame(t *testing.T, jpegB64 string, w, h int, ident string) {
	t.Helper()
	tok := `"` + ident + `"`
	if n, err := strconv.Atoi(ident); err == nil {
		tok = strconv.Itoa(n)
	}
	ev := fmt.Sprintf(`{"method":"Page.screencastFrame","sessionId":"SESS999","params":{"data":%q,"sessionId":%s,"metadata":{"deviceWidth":%d,"deviceHeight":%d}}}`,
		jpegB64, tok, w, h)
	f.mu.Lock()
	f.pushed[ident] = true
	f.pushedRaw[tok] = true
	f.mu.Unlock()
	f.push <- []byte(ev)
}

// tokenString normalizes a frame-identifier JSON value to its plain
// string form (the fake's pushed-map key) — a number or a string;
// anything else is invalid (ok=false), the way Chrome's int binding
// would reject it.
func tokenString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case float64:
		if x == math.Trunc(x) {
			return strconv.FormatInt(int64(x), 10), true
		}
		return "", false
	}
	return "", false
}

// saw reports whether a method reached the wire.
func (f *fakeFlow) saw(method string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	needle := `"method":"` + method + `"`
	for _, b := range f.bodies {
		if strings.Contains(b, needle) {
			return true
		}
	}
	return false
}

// sawBody reports whether the raw wire traffic contains a substring
// (the type-preservation assertions).
func (f *fakeFlow) sawBody(needle string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.bodies {
		if strings.Contains(b, needle) {
			return true
		}
	}
	return false
}

func (f *fakeFlow) ackCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.acks)
}

func (f *fakeFlow) badAckCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.acksBad
}

// newFlowInstance wires a test Instance over the fake (the tab's session
// is pre-seeded so SessionFor never attaches).
func newFlowInstance(t *testing.T, srv *httptest.Server) *Instance {
	t.Helper()
	ctx := context.Background()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/"
	c, err := Dial(ctx, wsURL)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	inst := &Instance{
		cdp:      c,
		sessions: map[string]string{"tabX": "SESS999"},
		convTab:  map[string]string{},
		convRead: map[string]map[int]elementRef{},
		netState: map[string]*netCounter{},
	}
	c.SetEventSink(inst.handleNetEvent)
	return inst
}

// TestFlowSnapshot pins the card preview's payload rule: the JPEG comes
// back verbatim and decodable; a garbage or empty payload is an ERROR (the
// card must not render a broken image — the preview is the flow's only
// visual, and a broken one reads as a bug, not a missing preview).
func TestFlowSnapshot(t *testing.T) {
	srv, f := fakeFlowCDP(t)
	defer srv.Close()
	i := newFlowInstance(t, srv)
	defer i.cdp.Close()
	ctx := context.Background()

	f.jpegB64 = testJPEG(t, 16, 12)
	raw, err := i.Snapshot(ctx, "tabX")
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if base64.StdEncoding.EncodeToString(raw) != f.jpegB64 {
		t.Fatal("the snapshot bytes must be the CDP payload verbatim")
	}
	if _, err := jpeg.Decode(bytes.NewReader(raw)); err != nil {
		t.Fatalf("the snapshot must be a decodable JPEG: %v", err)
	}

	// A garbage payload: rejected up front.
	f.jpegB64 = base64.StdEncoding.EncodeToString([]byte("not an image"))
	if _, err := i.Snapshot(ctx, "tabX"); err == nil {
		t.Fatal("a non-image payload must be rejected")
	}
	// An empty payload: rejected (the card would render a broken image).
	f.jpegB64 = ""
	if _, err := i.Snapshot(ctx, "tabX"); err == nil {
		t.Fatal("an empty payload must be rejected")
	}

	// The wire: the call carries the tab's flattened session + jpeg.
	f.mu.Lock()
	var shot string
	for _, b := range f.bodies {
		if strings.Contains(b, `"method":"Page.captureScreenshot"`) {
			shot = b
		}
	}
	f.mu.Unlock()
	if !strings.Contains(shot, `"sessionId":"SESS999"`) || !strings.Contains(shot, `"format":"jpeg"`) {
		t.Fatalf("the screenshot call must carry the session + jpeg format: %s", shot)
	}
}

// TestFlowScreencastRelay pins the live half: a pushed
// Page.screencastFrame event reaches onFrame (via the latest-wins slot and
// the pump — never the CDP read loop), each pushed frame gets its ack
// (the browser paces on them — even a frame the slot dropped), one
// screencast per instance, stop is idempotent, and a restart after stop
// works.
func TestFlowScreencastRelay(t *testing.T) {
	srv, f := fakeFlowCDP(t)
	defer srv.Close()
	i := newFlowInstance(t, srv)
	defer i.cdp.Close()
	ctx := context.Background()

	frames := make(chan ScreencastFrame, 8)
	if err := i.StartScreencast(ctx, "tabX", func(fr ScreencastFrame) { frames <- fr }); err != nil {
		t.Fatalf("StartScreencast: %v", err)
	}
	// A second concurrent start: refused (one per instance).
	if err := i.StartScreencast(ctx, "tabX", nil); err == nil {
		t.Fatal("a second concurrent start must be refused")
	}

	// Two frames pushed back-to-back. The slot is LATEST-WINS: a slow
	// consumer keeps the newest frame and drops older ones, so the FIRST
	// frame may be clobbered before the pump drains it (whether that
	// happens is a scheduling race the test must not depend on). What
	// must hold, always: the LATEST frame arrives (a dropped wake would
	// stall the stream), deliveries are in order with no duplicates
	// (got is a contiguous suffix of the pushed frames), and every
	// pushed frame is ACKED — even one the slot dropped (the browser
	// holds back the next frame until its predecessor is acked; a
	// clobbered frame left unacked would stall the stream for good).
	j1 := testJPEG(t, 20, 15)
	f.sendFrame(t, j1, 20, 15, "1")
	j2 := testJPEG(t, 30, 20)
	f.sendFrame(t, j2, 30, 20, "2")

	got := make([]ScreencastFrame, 0, 2)
	deadline := time.Now().Add(3 * time.Second)
	for len(got) < 2 {
		select {
		case fr := <-frames:
			got = append(got, fr)
		case <-time.After(time.Until(deadline)):
			// The latest frame must have arrived by now. Nothing can
			// arrive after it (deliveries are in order), so stop here.
			goto drained
		}
	}
drained:
	if len(got) == 0 {
		t.Fatal("no frame reached onFrame (the latest frame must never be lost)")
	}
	last := got[len(got)-1]
	if base64.StdEncoding.EncodeToString(last.Data) != j2 || last.Width != 30 || last.Height != 20 {
		t.Fatalf("the LATEST frame must reach onFrame verbatim: got %d bytes %dx%d, want the pushed 30x20 JPEG", len(last.Data), last.Width, last.Height)
	}
	if len(got) == 2 {
		first := got[0]
		if base64.StdEncoding.EncodeToString(first.Data) != j1 || first.Width != 20 || first.Height != 15 {
			t.Fatalf("frame 1 = %d bytes %dx%d, want the pushed 20x15 (deliveries are in order, no duplicates)", len(first.Data), first.Width, first.Height)
		}
	}
	// The frame identifiers ride through verbatim (got is a contiguous
	// suffix of the two pushed frames — "1","2" when both survive the
	// latest-wins race, "2" alone when the first was clobbered: a
	// suffix of length L out of N pushed frames starts at N-L+1).
	const pushed = 2 // the two sendFrame calls above
	for k, fr := range got {
		want := fmt.Sprintf("%d", pushed-len(got)+1+k)
		if fr.SessionID != want {
			t.Fatalf("frame %d identifier = %q, want %q", k+1, fr.SessionID, want)
		}
	}

	// The acks: one per PUSHED frame (2) — independent of how many the
	// slot delivered (a dropped frame is routed + acked too) — and every
	// one VALID (the fake rejects an ack the way Chrome does: a command
	// on an unknown session, or an unknown identifier, is a dead ack
	// that strands the stream's in-flight budget).
	ackDeadline := time.Now().Add(3 * time.Second)
	for f.ackCount() < 2 && time.Now().Before(ackDeadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.ackCount() != 2 {
		t.Fatalf("acks = %d, want one per pushed frame (the stream paces on them)", f.ackCount())
	}
	if b := f.badAckCount(); b != 0 {
		t.Fatalf("%d rejected ack(s) (an ack must ride the cast's CDP session and pass back the frame identifier): %s", b, f.bodies)
	}

	// Stop: the wire carries Page.stopScreencast on the session.
	if err := i.StopScreencast(ctx); err != nil {
		t.Fatalf("StopScreencast: %v", err)
	}
	if !f.saw("Page.stopScreencast") {
		t.Fatal("no Page.stopScreencast on the wire")
	}
	// Stop is idempotent (a second stop is a no-op, not an error).
	if err := i.StopScreencast(ctx); err != nil {
		t.Fatalf("second stop: %v", err)
	}
	// A restart after stop: allowed again.
	if err := i.StartScreencast(ctx, "tabX", nil); err != nil {
		t.Fatalf("restart after stop: %v", err)
	}
	if err := i.StopScreencast(ctx); err != nil {
		t.Fatalf("final stop: %v", err)
	}
}

// TestScreencastIdentTokenShapes pins the identifier's TYPE contract:
// the ack must echo the frame identifier with the EXACT JSON type the
// event carried — modern Chrome (151) sends a NUMBER (a hard-typed
// string parse drops every frame on it — the stream died this way),
// older builds sent a STRING (and Chrome's int binding rejects a string
// ack — the stream would die after its in-flight cap). The fake accepts
// both shapes and rejects a type mismatch, so a hard-typed acker fails
// here.
func TestScreencastIdentTokenShapes(t *testing.T) {
	srv, f := fakeFlowCDP(t)
	defer srv.Close()
	i := newFlowInstance(t, srv)
	defer i.cdp.Close()
	ctx := context.Background()

	frames := make(chan ScreencastFrame, 4)
	if err := i.StartScreencast(ctx, "tabX", func(fr ScreencastFrame) { frames <- fr }); err != nil {
		t.Fatalf("StartScreencast: %v", err)
	}
	defer func() { _ = i.StopScreencast(context.Background()) }()

	// Push each shape and wait for its delivery before the next (no
	// latest-wins clobber between the two asserts).
	waitIdent := func(want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			select {
			case fr := <-frames:
				if fr.SessionID == want {
					return
				}
			case <-time.After(time.Until(deadline)):
				t.Fatalf("frame with identifier %q never reached onFrame (the identifier parse is hard-typed)", want)
			}
		}
	}
	f.sendFrame(t, testJPEG(t, 20, 15), 20, 15, "7") // modern: a number
	waitIdent("7")
	f.sendFrame(t, testJPEG(t, 30, 20), 30, 20, "legacy-7") // older: a string
	waitIdent("legacy-7")

	ackDeadline := time.Now().Add(3 * time.Second)
	for f.ackCount() < 2 && time.Now().Before(ackDeadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.ackCount() != 2 {
		t.Fatalf("acks = %d, want 2 (one per pushed frame): %s", f.ackCount(), f.bodies)
	}
	if b := f.badAckCount(); b != 0 {
		t.Fatalf("%d rejected ack(s) (the identifier must ride back with its own JSON type): %s", b, f.bodies)
	}
	if !f.sawBody(`"sessionId":7`) {
		t.Fatalf("the numeric identifier must reach the wire as a number: %s", f.bodies)
	}
	if !f.sawBody(`"sessionId":"legacy-7"`) {
		t.Fatalf("the string identifier must reach the wire as a string: %s", f.bodies)
	}
}

// TestFrameSlotLatestWins pins the slot's contract directly (no goroutines
// — the relay test can only observe it through the pump's scheduling): a
// store always wins the slot (the newest frame is what a slow consumer
// keeps — stale pixels are never wanted), and the wake token coalesces
// (cap 1 — a store while a wake is pending must not queue a second one:
// the pending wake already promises the delivery of the latest frame).
func TestFrameSlotLatestWins(t *testing.T) {
	s := frameSlot{}
	s.sig = make(chan struct{}, 1)

	if _, _, ok := s.load(); ok {
		t.Fatal("an empty slot must report no frame")
	}
	s.store(ScreencastFrame{Data: []byte("one"), Width: 20, Height: 15})
	s.store(ScreencastFrame{Data: []byte("two"), Width: 30, Height: 20}) // clobbers "one"
	f, _, ok := s.load()
	if !ok || string(f.Data) != "two" || f.Width != 30 || f.Height != 20 {
		t.Fatalf("after a clobber the slot holds %q %dx%d, want the LATEST ('two' 30x20)", f.Data, f.Width, f.Height)
	}

	// The wake: after any number of stores there is exactly ONE token —
	// a store while a wake is pending must not queue a second one (the
	// pending wake already promises the delivery of the latest frame).
	select {
	case <-s.sig:
	case <-time.After(time.Second):
		t.Fatal("a store must leave a wake pending")
	}
	select {
	case <-s.sig:
		t.Fatal("a second wake token (cap 1 must coalesce)")
	default:
	}

	// A store after the wake was consumed starts a NEW wake (and the
	// slot now holds the newest frame).
	s.store(ScreencastFrame{Data: []byte("three")})
	select {
	case <-s.sig:
	case <-time.After(time.Second):
		t.Fatal("a store after the wake was consumed must leave a wake pending")
	}
	f, _, _ = s.load()
	if string(f.Data) != "three" {
		t.Fatalf("the slot holds %q, want the newest ('three')", f.Data)
	}
}

// TestFlowInputRelay pins the filtered relay's boundary: the whitelisted
// CDP Input.* methods pass through to the wire (with the tab's session),
// and anything else is REFUSED at the relay — no wire traffic, ever. That
// refusal is the XSS boundary: a malicious web UI must not be able to
// reach the user's logged-in session with a Runtime.evaluate or a target
// change.
func TestFlowInputRelay(t *testing.T) {
	srv, f := fakeFlowCDP(t)
	defer srv.Close()
	i := newFlowInstance(t, srv)
	defer i.cdp.Close()
	ctx := context.Background()

	// The whitelisted methods pass through (the paste path + the pointer).
	if err := i.DispatchInput(ctx, "tabX", "Input.insertText", map[string]any{"text": "from the user's own device"}); err != nil {
		t.Fatalf("insertText: %v", err)
	}
	if !f.saw("Input.insertText") {
		t.Fatal("no Input.insertText on the wire")
	}
	if err := i.DispatchInput(ctx, "tabX", "Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": 1.0, "y": 2.0}); err != nil {
		t.Fatalf("mouse: %v", err)
	}
	if err := i.DispatchInput(ctx, "tabX", "Input.dispatchKeyEvent", map[string]any{"type": "rawKeyDown", "key": "a"}); err != nil {
		t.Fatalf("key: %v", err)
	}

	// The boundary: anything outside the whitelist is refused, and a
	// refused method must not reach the wire.
	for _, bad := range []string{
		"Runtime.evaluate",    // arbitrary JS in the user's session
		"Page.navigate",       // redirect the tab
		"Network.enable",      // sniff the user's traffic
		"Target.createTarget", // spawn tabs
		"Input.dispatchDragEvent",
	} {
		if err := i.DispatchInput(ctx, "tabX", bad, nil); err == nil {
			t.Fatalf("%s must be refused by the relay", bad)
		}
	}
	for _, bad := range []string{"Runtime.evaluate", "Page.navigate", "Network.enable", "Target.createTarget"} {
		if f.saw(bad) {
			t.Fatalf("a refused method reached the wire: %s", bad)
		}
	}
}
