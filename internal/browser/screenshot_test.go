package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// TestScreenshotRealChrome pins the capture contract against a real Chrome
// (the fake cannot: Page.captureScreenshot returns DEVICE pixels — DPR,
// clip clamping, and captureBeyondViewport are protocol behaviors the fake
// does not model). Same gate as the screencast real test: skips unless
// BEVIN_CDP_URL is set to a running browser's DevTools endpoint. Point it
// at a DISCARDABLE browser — the test navigates the first page target.
func TestScreenshotRealChrome(t *testing.T) {
	raw := os.Getenv("BEVIN_CDP_URL")
	if raw == "" {
		t.Skip("set BEVIN_CDP_URL to the browser's DevTools endpoint (http://127.0.0.1:PORT)")
	}
	base := strings.TrimSuffix(raw, "/")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	ver, err := http.Get(base + "/json/version")
	if err != nil {
		t.Fatalf("GET %s: %v", base+"/json/version", err)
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
		t.Fatalf("GET %s: %v", base+"/json", err)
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

	// A page with a known red box: 200x100 at (50, 80) in CSS pixels, on a
	// white body — enough structure to assert on, no network to settle.
	page := "data:text/html," +
		`<html><body style="margin:0;background:white"><div id="box" style="position:absolute;left:50px;top:80px;width:200px;height:100px;background:red"></div></body></html>`
	sess, err := inst.SessionFor(ctx, tabID)
	if err != nil {
		t.Fatalf("SessionFor: %v", err)
	}
	if _, err := c.Call(ctx, sess, "Page.navigate", map[string]any{"url": page}); err != nil {
		t.Fatalf("navigate: %v", err)
	}

	full, err := inst.Screenshot(ctx, tabID, ScreenshotOptions{})
	if err != nil {
		t.Fatalf("viewport Screenshot: %v", err)
	}
	if _, err := png.Decode(bytes.NewReader(full.Data)); err != nil {
		t.Fatalf("viewport capture is not a valid PNG: %v", err)
	}
	if full.Width <= 0 || full.Height <= 0 {
		t.Fatalf("viewport capture has no size: %dx%d", full.Width, full.Height)
	}

	// Element scope: the clip must come from the div's measured box, and the
	// capture must be the div's size in device pixels — a SMALL fraction of
	// the viewport (the div is 200x100 CSS px on a ~1200x900 window), not
	// the viewport itself (the clip was ignored if it is).
	clip, err := inst.ElementBox(ctx, tabID, "#box")
	if err != nil {
		t.Fatalf("ElementBox: %v", err)
	}
	if clip.Width <= 0 || clip.Height <= 0 {
		t.Fatalf("ElementBox returned an empty clip: %+v", clip)
	}
	sc, err := inst.Screenshot(ctx, tabID, ScreenshotOptions{Clip: clip})
	if err != nil {
		t.Fatalf("clip Screenshot: %v", err)
	}
	if sc.Width >= full.Width {
		t.Fatalf("clip capture %dx%d is not smaller than the viewport capture %dx%d (the clip was ignored)", sc.Width, sc.Height, full.Width, full.Height)
	}
	if float64(sc.Height) > 0.25*float64(full.Height) {
		t.Fatalf("clip capture height %d looks like a viewport capture (%d total) — the clip was not honored", sc.Height, full.Height)
	}

	// Full page: the data page's scrollable content is one viewport, so the
	// capture must succeed and be at least the viewport size (V2 — the
	// captureBeyondViewport support on this Chromium).
	fp, err := inst.Screenshot(ctx, tabID, ScreenshotOptions{FullPage: true})
	if err != nil {
		t.Fatalf("full-page Screenshot: %v", err)
	}
	if fp.Width < full.Width || fp.Height < full.Height {
		t.Fatalf("full-page capture %dx%d is smaller than the viewport capture %dx%d", fp.Width, fp.Height, full.Width, full.Height)
	}
}
