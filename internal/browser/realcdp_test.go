package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"image/jpeg"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestScreencastRealChrome is the protocol regression net the FAKE cannot
// be: it runs the whole screencast chain (start → frame events → the acks
// → more frames) against a REAL Chrome, which the frozen-stream incident
// proved necessary — the fake modeled the frame event with the frame
// identifier and the CDP session conflated (one string in both slots), so
// the wrong-session acks counted as perfect ones, and a LATER Chrome
// change (the identifier went from a JSON string to a NUMBER) would have
// been invisible to it. The test skips unless BEVIN_CDP_URL is set to a
// running Chrome's DevTools endpoint (the http://127.0.0.1:PORT form —
// the port from DevToolsActivePort — is the documented input), so the CI
// gate stays hermetic.
func TestScreencastRealChrome(t *testing.T) {
	raw := os.Getenv("BEVIN_CDP_URL")
	if raw == "" {
		t.Skip("set BEVIN_CDP_URL to the browser's DevTools endpoint (http://127.0.0.1:PORT)")
	}
	if strings.HasPrefix(raw, "ws") {
		t.Skip("use the http:// form (the /json endpoint is how the test finds the ws URL and the page target)")
	}
	base := strings.TrimSuffix(raw, "/")
	ctx := context.Background()

	ver, err := http.Get(base + "/json/version")
	if err != nil {
		t.Fatalf("GET %s: %v", base, err)
	}
	var vres struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(ver.Body).Decode(&vres); err != nil {
		t.Fatal(err)
	}
	ver.Body.Close()

	tres, err := http.Get(base + "/json")
	if err != nil {
		t.Fatalf("GET %s: %v", base, err)
	}
	var targets []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.NewDecoder(tres.Body).Decode(&targets); err != nil {
		t.Fatal(err)
	}
	tres.Body.Close()
	tabID := ""
	for _, tg := range targets {
		if tg.Type == "page" {
			tabID = tg.ID
			break
		}
	}
	if tabID == "" {
		t.Skip("no page target found on the browser")
	}

	c, err := Dial(ctx, vres.WebSocketDebuggerURL)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()
	inst := &Instance{
		cdp:      c,
		sessions: map[string]string{},
		convTab:  map[string]string{},
		convRead: map[string]map[int]elementRef{},
		netState: map[string]*netCounter{},
	}
	c.SetEventSink(inst.handleNetEvent)

	var mu sync.Mutex
	seen := 0
	var last ScreencastFrame
	if err := inst.StartScreencast(ctx, tabID, func(fr ScreencastFrame) {
		mu.Lock()
		seen++
		last = fr
		mu.Unlock()
	}); err != nil {
		t.Fatalf("StartScreencast: %v", err)
	}
	defer func() { _ = inst.StopScreencast(context.Background()) }()

	// The stream must flow AFTER DAMAGE: a static page emits no frames
	// (damage-driven — the design decision the no-frames watchdog NO-GO
	// rests on), so the test navigates to force repaints instead of
	// waiting for an initial frame.
	sess, err := inst.SessionFor(ctx, tabID)
	if err != nil {
		t.Fatalf("SessionFor: %v", err)
	}

	// Three navigations (each a full document). The page animates (a JS
	// tick every 40 ms — continuous damage), so a WORKING stream yields
	// many frames per navigation. After EACH one the frame count must
	// grow — the property the frozen-stream bug broke: with a broken
	// ack the stream dies after its in-flight budget (1-3 frames total)
	// and later repaints produce no frames at all.
	for i, label := range []string{"alpha", "beta", "gamma"} {
		mu.Lock()
		before := seen
		mu.Unlock()
		navCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := c.Call(navCtx, sess, "Page.navigate", map[string]any{
			"url": "data:text/html," + `<html><body style="margin:0"><h1>` + label + `</h1><script>var n=0;setInterval(function(){n++;document.title=` + `"` + label + ` "` + `+n;document.body.insertAdjacentHTML("beforeend","x");},40);</` + `script></body></html>`,
		})
		cancel()
		if err != nil {
			t.Fatalf("navigation %d: %v", i+1, err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			mu.Lock()
			after := seen
			mu.Unlock()
			if after > before {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("navigation %d produced NO new frame (the stream died after %d frames — the acks are not landing on the browser)", i+1, seen)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// The last page is still animating: a working stream KEEPS yielding
	// frames (a one-shot-per-damage stream means the ack loop is broken).
	streamDeadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		total := seen
		mu.Unlock()
		if total >= 5 {
			break
		}
		if time.Now().After(streamDeadline) {
			t.Fatalf("the stream produced only %d frames total (it should keep flowing while the page animates)", seen)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Continuity: the whole session must have outlived the in-flight cap
	// (a broken-ack stream caps at ~3 frames total).
	mu.Lock()
	total, w, h := seen, last.Width, last.Height
	mu.Unlock()
	if total < 5 {
		t.Fatalf("only %d frames across three repaints (a broken-ack stream caps near the in-flight limit of 3)", total)
	}
	if _, err := jpeg.Decode(bytes.NewReader(last.Data)); err != nil {
		t.Fatalf("the last frame is not a decodable JPEG: %v", err)
	}
	if w <= 0 || h <= 0 {
		t.Fatalf("frame dimensions %dx%d (the metadata must carry the viewport)", w, h)
	}
	t.Logf("real-chrome screencast: %d frames, last %dx%d — the chain (events, acks, pacing) works end to end", total, w, h)
}
