package server

// The browser-flow's HTTP surface (the design log's BROWSER FLOW): the
// history contract (the browser_flow card row is a displayable role, and
// the snapshot's SERVED URL is injected by the API layer — the agent/store
// stay URL-free, the same rule as the attachments) and the dead-flow
// contract (no live flow — a restart settled it — the endpoints 404, and
// the terminal card carries the story).

import (
	"bufio"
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
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/agent"
	"github.com/utopiafallen/bevin/internal/browser"
	"github.com/utopiafallen/bevin/internal/config"
	"nhooyr.io/websocket"
)

// flowTestApp wires the flow test's app: a regular user (bob) + a session
// + the agent (the flow coordinator's store access).
func flowTestApp(t *testing.T) (*App, string, *agent.Agent) {
	t.Helper()
	a, srv := testApp(t, config.Email{})
	if _, err := srv.CreateUser("bob", "Bob", "user"); err != nil {
		t.Fatal(err)
	}
	if err := srv.CreateSession("tok-bob", "bob", time.Hour, "test"); err != nil {
		t.Fatal(err)
	}
	cfg := &config.ServerConfig{
		Version: config.ConfigVersion,
		Auth:    config.Auth{Mode: "internal", SessionSecret: "test-secret"},
		DataDir: a.dataDir,
		Models: []config.Model{
			{ID: "m1", Provider: "openai", BaseURL: "http://127.0.0.1:1/v1", ModelID: "m1", DisplayName: "X", MaxContext: 1000, Slots: 1, Enabled: true},
		},
	}
	ag, err := agent.New(cfg, a.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ag.Close() })
	a.ag = ag
	return a, "tok-bob", ag
}

// flowTestConversation creates a conversation for bob (the flow's home).
func flowTestConversation(t *testing.T, a *App, token string) string {
	t.Helper()
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/conversations", token, map[string]string{"title": "bank"}))
	if w.Code != http.StatusOK {
		t.Fatalf("create code = %d body=%s", w.Code, w.Body.String())
	}
	var res map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	return res["id"].(string)
}

// TestBrowserFlowHistoryCard pins the history contract: the browser_flow
// card row (a NEW displayable role) comes back on the messages page, and
// the snapshot's SERVED URL is injected into its payload by the API layer
// (the row stores the flow id, never the URL — the same API-layer rule as
// the attachments).
func TestBrowserFlowHistoryCard(t *testing.T) {
	a, tok, ag := flowTestApp(t)
	convID := flowTestConversation(t, a, tok)

	// The harness persists the card row (the test writes it the same way —
	// through the user store, the card payload text-only).
	us, err := ag.UserStoreFor("bob")
	if err != nil {
		t.Fatal(err)
	}
	card := map[string]string{
		"id": "flow123", "snapshot": "flow123",
		"url": "https://bank.example/login", "title": "Sign in",
		"note":   "the bank login expired — please sign in again",
		"status": "pending", "created_at": "2026-12-02T12:00:00Z",
	}
	content, _ := json.Marshal(card)
	if _, err := us.AppendMessage(convID, "browser_flow", string(content), "", "", nil); err != nil {
		t.Fatal(err)
	}

	// The messages page: the card row is there (a displayable role) and
	// its payload carries the injected snapshot_url.
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+convID+"/messages", tok, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("messages code = %d body=%s", w.Code, w.Body.String())
	}
	var hist struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &hist); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range hist.Messages {
		if m.Role != "browser_flow" {
			continue
		}
		found = true
		var payload map[string]any
		if err := json.Unmarshal([]byte(m.Content), &payload); err != nil {
			t.Fatalf("the card content must be JSON: %v (%s)", err, m.Content)
		}
		want := "/api/conversations/" + convID + "/browser-flows/flow123/snapshot"
		if payload["snapshot_url"] != want {
			t.Fatalf("snapshot_url = %v, want %q (the API layer injects it)", payload["snapshot_url"], want)
		}
		// The payload stays text-only: no pixels, no typed value.
		if payload["url"] != "https://bank.example/login" || payload["status"] != "pending" {
			t.Fatalf("the card payload must keep its text fields: %v", payload)
		}
	}
	if !found {
		t.Fatal("the browser_flow card row is not a displayable role on the messages page")
	}

	// Another user's pull of THIS conversation: 404 (the per-user store
	// scopes it — cross-user isolation, on top of chatGate).
	tokCarol, err := srv2User(t, a, "carol")
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+convID+"/messages", tokCarol, nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("cross-user pull = %d, want 404: %s", w.Code, w.Body.String())
	}
}

// srv2User creates a second regular user (carol) for the cross-user check.
func srv2User(t *testing.T, a *App, handle string) (string, error) {
	t.Helper()
	if _, err := a.srv.CreateUser(handle, handle, "user"); err != nil {
		return "", err
	}
	tok := "tok-" + handle
	if err := a.srv.CreateSession(tok, handle, time.Hour, "test"); err != nil {
		return "", err
	}
	return tok, nil
}

// TestBrowserFlowDeadEndpoints pins the dead-flow contract: with no live
// flow (a restart settled it — the flow's in-memory object is gone), all
// four flow endpoints 404 cleanly. The terminal card (its persisted row)
// carries the story; the client hides the unserveable preview.
func TestBrowserFlowDeadEndpoints(t *testing.T) {
	a, tok, _ := flowTestApp(t)
	convID := flowTestConversation(t, a, tok)

	for _, tc := range []struct {
		method, target string
	}{
		{http.MethodGet, "/api/conversations/" + convID + "/browser-flows/gone/snapshot"},
		{http.MethodGet, "/api/conversations/" + convID + "/browser-flows/gone/stream"},
		{http.MethodPost, "/api/conversations/" + convID + "/browser-flows/gone/input"},
		{http.MethodPost, "/api/conversations/" + convID + "/browser-flows/gone/finish"},
	} {
		body := ""
		if tc.method == http.MethodPost {
			body = `{"action":"complete"}`
		}
		var req *http.Request
		if body != "" {
			req = httptest.NewRequest(tc.method, tc.target, strings.NewReader(body))
		} else {
			req = httptest.NewRequest(tc.method, tc.target, nil)
		}
		req.AddCookie(&http.Cookie{Name: "bevin_session", Value: tok})
		w := httptest.NewRecorder()
		a.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s %s = %d, want 404 (dead flow): %s", tc.method, tc.target, w.Code, w.Body.String())
		}
	}
}

// testFlowJPEG encodes a small real JPEG (the stream's frame payload must
// survive a decode — the fake answers with bytes, not vibes).
func testFlowJPEG(t *testing.T, w, h int) string {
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

// fakeStreamCDP is the stream test's fake CDP endpoint: the /json target
// list (ListTabs is an HTTP call, and ResolveTab's pinned path verifies
// against it) + canned websocket answers (attach, screenshot) + the
// method log. It NEVER pushes a Page.screencastFrame event — that is the
// point: the page is static, so the only frame the popup can get is the
// stream's initial capture.
type fakeStreamCDP struct {
	mu      sync.Mutex
	methods []string
	jpegB64 string
	// Page.getLayoutMetrics' canned answer (the input-scale source —
	// zero values = an unscaled page, the pre-fix mapping).
	devicePixelRatio float64
	pageScale        float64
	// The last Input.dispatchMouseEvent's params (the scale test
	// asserts on the coordinates CDP actually received).
	lastMouse map[string]any
}

func (f *fakeStreamCDP) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/json" {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":"tab-bank","title":"Sign in","url":"https://bank.example/login","type":"page"}]`)
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close(websocket.StatusNormalClosure, "")
	for {
		_, data, err := c.Read(r.Context())
		if err != nil {
			return
		}
		var req struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(data, &req); err != nil {
			continue
		}
		f.mu.Lock()
		f.methods = append(f.methods, req.Method)
		if req.Method == "Input.dispatchMouseEvent" {
			f.lastMouse = req.Params
		}
		var resp string
		switch req.Method {
		case "Page.captureScreenshot":
			resp = fmt.Sprintf(`{"id":%d,"result":{"data":"%s"}}`, req.ID, f.jpegB64)
		case "Target.attachToTarget":
			resp = fmt.Sprintf(`{"id":%d,"result":{"sessionId":"SESS-BANK"}}`, req.ID)
		case "Page.getLayoutMetrics":
			resp = fmt.Sprintf(`{"id":%d,"result":{"cssVisualViewport":{"devicePixelRatio":%v,"scale":%v}}}`, req.ID, f.devicePixelRatio, f.pageScale)
		default:
			resp = fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)
		}
		f.mu.Unlock()
		if err := c.Write(r.Context(), websocket.MessageText, []byte(resp)); err != nil {
			return
		}
	}
}

func (f *fakeStreamCDP) saw(method string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.methods {
		if m == method {
			return true
		}
	}
	return false
}

// TestBrowserFlowStreamFirstFrame pins the popup's first-frame contract
// (the black screen): a screencast frame is damage-driven — Chromium
// emits Page.screencastFrame when the page repaints, and the page the
// agent read before the handoff is static by the time the user opens the
// popup — so the stream endpoint must deliver the page's CURRENT state
// (a fresh capture) as its first frame. Without it the stream is silent
// (keepalives only) and the popup opens on a black canvas waiting for a
// repaint that may never come.
func TestBrowserFlowStreamFirstFrame(t *testing.T) {
	a, tok, ag := flowTestApp(t)
	convID := flowTestConversation(t, a, tok)

	fake := &fakeStreamCDP{jpegB64: testFlowJPEG(t, 320, 200)}
	cdpSrv := httptest.NewServer(http.HandlerFunc(fake.handle))
	defer cdpSrv.Close()
	u, err := url.Parse(cdpSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	cdp, err := browser.Dial(context.Background(), "ws"+strings.TrimPrefix(cdpSrv.URL, "http")+"/")
	if err != nil {
		t.Fatal(err)
	}
	defer cdp.Close()
	inst := browser.NewTestInstance(cdp, port, a.dataDir, map[string]string{convID: "tab-bank"})
	browser.ForUserOverride = func(dataDir, handle string) (*browser.Instance, error) { return inst, nil }
	defer func() { browser.ForUserOverride = nil }()

	f, err := ag.StartBrowserFlow(context.Background(), "bob", convID, "login")
	if err != nil {
		t.Fatalf("StartBrowserFlow: %v", err)
	}
	defer f.Complete()

	hsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.ServeHTTP(w, r)
	}))
	defer hsrv.Close()
	req, _ := http.NewRequest(http.MethodGet, hsrv.URL+"/api/conversations/"+convID+"/browser-flows/"+f.ID()+"/stream", nil)
	req.AddCookie(&http.Cookie{Name: "bevin_session", Value: tok})
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req) // the stream is long-lived; the timeout bounds a MISSING first frame
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream code = %d", resp.StatusCode)
	}

	// The FIRST event must be a frame (the fresh capture) — although no
	// Page.screencastFrame event was ever pushed.
	br := bufio.NewReader(resp.Body)
	var frameData string
	for frameData == "" {
		line, rerr := br.ReadString('\n')
		if rerr != nil {
			t.Fatalf("no frame event (stream ended: %v — the static page emitted nothing, the popup would open black)", rerr)
		}
		if strings.HasPrefix(line, "event: frame") {
			next, nerr := br.ReadString('\n')
			if nerr != nil || !strings.HasPrefix(next, "data: ") {
				t.Fatalf("frame event without a data line: %q", next)
			}
			frameData = next
			break
		}
		if strings.HasPrefix(line, "event: status") {
			t.Fatal("the stream resolved before sending a frame")
		}
	}
	var p struct {
		Data string `json:"data"`
		W    int    `json:"w"`
		H    int    `json:"h"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(frameData, "data: "))), &p); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(p.Data)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("the first frame is not a decodable JPEG: %v", err)
	}
	if cfg.Width != 320 || cfg.Height != 200 {
		t.Fatalf("the first frame is %dx%d, want the captured 320x200", cfg.Width, cfg.Height)
	}
	if p.W != 320 || p.H != 200 {
		t.Fatalf("the frame's dimensions = %dx%d, want 320x200 (the canvas mapping depends on them)", p.W, p.H)
	}
	// The live half is up too (the screencast started on connect).
	if !fake.saw("Page.startScreencast") {
		t.Fatal("Page.startScreencast was never issued (the live half is not up)")
	}
}

// TestBrowserFlowInputScale pins the coordinate contract: the popup sends
// CAPTURED-FRAME (device) pixels (the canvas shows device pixels), CDP
// Input wants CSS pixels. A page rendered at devicePixelRatio 1.5 (a host
// browser at 150% display scaling) must have every relayed coordinate
// divided by 1.5 — without the division the click lands at 1.5× the
// intended position (the user's cursor sits on the button, the page gets
// a click that misses it — the "the cursor doesn't work" symptom).
func TestBrowserFlowInputScale(t *testing.T) {
	a, tok, ag := flowTestApp(t)
	convID := flowTestConversation(t, a, tok)

	fake := &fakeStreamCDP{jpegB64: testFlowJPEG(t, 320, 200), devicePixelRatio: 1.5, pageScale: 1}
	cdpSrv := httptest.NewServer(http.HandlerFunc(fake.handle))
	defer cdpSrv.Close()
	u, err := url.Parse(cdpSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	cdp, err := browser.Dial(context.Background(), "ws"+strings.TrimPrefix(cdpSrv.URL, "http")+"/")
	if err != nil {
		t.Fatal(err)
	}
	defer cdp.Close()
	inst := browser.NewTestInstance(cdp, port, a.dataDir, map[string]string{convID: "tab-bank"})
	browser.ForUserOverride = func(dataDir, handle string) (*browser.Instance, error) { return inst, nil }
	defer func() { browser.ForUserOverride = nil }()

	f, err := ag.StartBrowserFlow(context.Background(), "bob", convID, "login")
	if err != nil {
		t.Fatalf("StartBrowserFlow: %v", err)
	}
	defer f.Complete()

	// A click at DEVICE pixels (300, 150) — the canvas's coordinate space.
	body := `{"kind":"mouse","type":"mousePressed","x":300,"y":150,"button":"left","click_count":1}`
	req := httptest.NewRequest(http.MethodPost, "/api/conversations/"+convID+"/browser-flows/"+f.ID()+"/input", strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: "bevin_session", Value: tok})
	w := httptest.NewRecorder()
	a.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("input code = %d, want 200: %s", w.Code, w.Body.String())
	}

	if !fake.saw("Page.getLayoutMetrics") {
		t.Fatal("the flow never fetched the page's layout metrics (the scale division cannot happen)")
	}
	fake.mu.Lock()
	mouse := fake.lastMouse
	fake.mu.Unlock()
	if mouse == nil {
		t.Fatal("Input.dispatchMouseEvent never reached CDP")
	}
	// 300/1.5 = 200, 150/1.5 = 100 — the CSS-pixel coordinates.
	if x, _ := mouse["x"].(float64); x != 200 {
		t.Fatalf("CDP got x = %v, want 200 (device 300 divided by the page's 1.5 scale)", mouse["x"])
	}
	if y, _ := mouse["y"].(float64); y != 100 {
		t.Fatalf("CDP got y = %v, want 100 (device 150 divided by the page's 1.5 scale)", mouse["y"])
	}
}
