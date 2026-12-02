package browser

// The browser-flow relay's browser side (flow.go) against a fake CDP
// endpoint: the snapshot's payload check (a broken preview is an error,
// not a broken image), the screencast's frame path (event → latest slot →
// pump → onFrame, with the per-frame ack) and its lifecycle (one per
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
	"net/http"
	"net/http/httptest"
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
// that a call carries the flattened session), the acked screencast
// frames, and the screenshot payload knob.
type fakeFlow struct {
	mu      sync.Mutex
	bodies  []string
	acks    []string
	push    chan []byte // raw event frames the test pushes to the client
	jpegB64 string      // the Page.captureScreenshot payload
}

// fakeFlowCDP is a CDP endpoint for the flow tests: canned answers for
// the flow's methods + the event-push channel (a frame stream's only
// source in a test). The reader and the writer run in separate
// goroutines with a single writer (a websocket conn is not safe for
// concurrent writes).
func fakeFlowCDP(t *testing.T) (*httptest.Server, *fakeFlow) {
	t.Helper()
	f := &fakeFlow{push: make(chan []byte, 16)}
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
					ID     int            `json:"id"`
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				if err := json.Unmarshal(data, &req); err != nil {
					t.Errorf("decode request: %v", err)
					continue
				}
				f.mu.Lock()
				f.bodies = append(f.bodies, string(data))
				if req.Method == "Page.screencastFrameAck" {
					if sid, _ := req.Params["sessionId"].(string); sid != "" {
						f.acks = append(f.acks, sid)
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

// sendFrame pushes one Page.screencastFrame event (the flat event shape:
// the top-level sessionId is the session the frame belongs to — the same
// one the ack must name).
func (f *fakeFlow) sendFrame(t *testing.T, session, jpegB64 string, w, h int) {
	t.Helper()
	ev := fmt.Sprintf(`{"method":"Page.screencastFrame","sessionId":%q,"params":{"data":%q,"sessionId":%q,"metadata":{"deviceWidth":%d,"deviceHeight":%d}}}`,
		session, jpegB64, session, w, h)
	f.push <- []byte(ev)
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

func (f *fakeFlow) ackCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.acks)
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
// the pump — never the CDP read loop), each frame gets its ack (the
// browser paces on them), one screencast per instance, stop is idempotent,
// and a restart after stop works.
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

	// Two frames: both reach onFrame in order (the consumer here is fast —
	// the latest-wins DROPPING is the agent-level slot's job, not the
	// browser's).
	j1 := testJPEG(t, 20, 15)
	f.sendFrame(t, "SESS999", j1, 20, 15)
	j2 := testJPEG(t, 30, 20)
	f.sendFrame(t, "SESS999", j2, 30, 20)

	var got1, got2 ScreencastFrame
	select {
	case got1 = <-frames:
	case <-time.After(3 * time.Second):
		t.Fatal("no first frame reached onFrame")
	}
	select {
	case got2 = <-frames:
	case <-time.After(3 * time.Second):
		t.Fatal("no second frame reached onFrame")
	}
	if base64.StdEncoding.EncodeToString(got1.Data) != j1 || got1.Width != 20 || got1.Height != 15 {
		t.Fatalf("frame 1 = %d bytes %dx%d, want the pushed 20x15 JPEG verbatim", len(got1.Data), got1.Width, got1.Height)
	}
	if base64.StdEncoding.EncodeToString(got2.Data) != j2 || got2.Width != 30 || got2.Height != 20 {
		t.Fatalf("frame 2 = %d bytes %dx%d, want the pushed 30x20 JPEG verbatim", len(got2.Data), got2.Width, got2.Height)
	}
	if got1.SessionID != "SESS999" {
		t.Fatalf("frame 1 session = %q, want SESS999 (the ack must name it)", got1.SessionID)
	}

	// The acks: one per frame, each naming the session (the browser holds
	// the next frame back until its predecessor is acked).
	deadline := time.Now().Add(3 * time.Second)
	for f.ackCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.ackCount() != 2 {
		t.Fatalf("acks = %d, want one per frame (the stream paces on them)", f.ackCount())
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
