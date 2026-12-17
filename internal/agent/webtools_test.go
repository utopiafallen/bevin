package agent

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/browser"
)

// TestUnavailableHint pins the failure-wording split (the observed
// car-research failure: a DNS error on a guessed dealer domain came back
// with "If the browser window was closed, the next call relaunches it" —
// a retry of a DNS failure is a wasted call, and the hint pointed the
// model at the wrong cause). Page-level network errors (Chrome's
// net::ERR_* errorText — the browser is fine, the URL/network is not)
// must NOT carry the relaunch hint; transport failures (the browser
// actually died) must.
func TestUnavailableHint(t *testing.T) {
	pageErr := unavailable("navigate", errors.New("net::ERR_NAME_NOT_RESOLVED at https://kia.dealerfire.com"))
	if !strings.Contains(pageErr, "page/network error") {
		t.Errorf("page error must say it is a page/network error: %q", pageErr)
	}
	if strings.Contains(pageErr, "relaunches it") {
		t.Errorf("page error must not carry the relaunch hint: %q", pageErr)
	}
	if !strings.Contains(pageErr, "navigate failed") {
		t.Errorf("the command name and the underlying error must survive: %q", pageErr)
	}
	transportErr := unavailable("read", errors.New("websocket: close 1006 (abnormal closure)"))
	if !strings.Contains(transportErr, "relaunches") {
		t.Errorf("transport error must keep the relaunch hint: %q", transportErr)
	}
	if strings.Contains(transportErr, "page/network error") {
		t.Errorf("transport error must not be mislabeled a page error: %q", transportErr)
	}
}

// TestActionResultNamesTheElement pins the action-result contract (the
// observed Amazon gap: "clicked #223" said nothing about which element a
// re-matched ref resolved to — neither the model nor a human reading the
// transcript could tell): the result carries the resolved element's tag
// + accessible name, falls back to the key echo when the probe saw
// nothing (nameless element, dead probe), and the non-interactive /
// non-field notes ride the same probe.
func TestActionResultNamesTheElement(t *testing.T) {
	probed := elementProbe{tag: "button", name: "Measurements", interactive: true, ok: true}
	if got := targetPhrase("#223", probed); got != `button "Measurements"` {
		t.Errorf("targetPhrase(probed) = %q, want button \"Measurements\"", got)
	}
	if note := actionNote(probed, "click"); note != "" {
		t.Errorf("an interactive button must carry no click note: %q", note)
	}

	fallback := elementProbe{} // probe failed
	if got := targetPhrase("#223", fallback); got != "#223" {
		t.Errorf("targetPhrase(unprobed) = %q, want the key echo #223", got)
	}
	if note := actionNote(fallback, "click"); note != "" {
		t.Errorf("a failed probe must be silent: %q", note)
	}

	nameless := elementProbe{tag: "button", name: "", interactive: true, ok: true}
	if got := targetPhrase("#223", nameless); got != "#223" {
		t.Errorf("a nameless element falls back to the key echo, got %q", got)
	}

	div := elementProbe{tag: "div", name: "See Inventory", interactive: false, ok: true}
	if got := targetPhrase("See Inventory", div); got != `div "See Inventory"` {
		t.Errorf("targetPhrase(div) = %q, want div \"See Inventory\"", got)
	}
	if note := actionNote(div, "click"); !strings.Contains(note, "doesn't look interactive") {
		t.Errorf("a plain div click must carry the interactivity note: %q", note)
	}

	heading := elementProbe{tag: "h1", name: "Heading", textLike: false, ok: true}
	if note := actionNote(heading, "type"); !strings.Contains(note, "doesn't look like a text field") {
		t.Errorf("typing into a heading must carry the text-field note: %q", note)
	}

	if note := actionNote(heading, "click"); !strings.Contains(note, "doesn't look interactive") {
		t.Errorf("clicking a heading must carry the interactivity note: %q", note)
	}

	field := elementProbe{tag: "input", name: "delivery", interactive: true, textLike: true, ok: true}
	if got := targetPhrase("#11", field); got != `input "delivery"` {
		t.Errorf("targetPhrase(field) = %q, want input \"delivery\"", got)
	}
	if note := actionNote(field, "type"); note != "" {
		t.Errorf("a real text field must carry no type note: %q", note)
	}
}

// TestScreenshotResultLine pins the screenshot command's result contract
// (the device_screen shape plus the file path — the path is what a
// SAME-turn send_agent_mail references, so the wording is load-bearing):
// url + dimensions + the viewport frame + the path + the attachment
// number; the frame is omitted when the metrics were unavailable; the
// size note rides only for a >=1 MB capture.
func TestScreenshotResultLine(t *testing.T) {
	sc := &browser.ScreenshotCapture{Width: 1280, Height: 800, ViewportW: 1280, Scale: 1.25}
	got := screenshotResultLine("https://www.amazon.com/dp/B0FFRZSF17", sc, `C:\data\users\h1\.browser-shots\u1\1700000000-1.png`, "", nil)
	want := "Screenshot of https://www.amazon.com/dp/B0FFRZSF17 captured: 1280 x 800 px (viewport 1280 px @ 1.25), saved to C:\\data\\users\\h1\\.browser-shots\\u1\\1700000000-1.png."
	if got != want {
		t.Errorf("screenshotResultLine = %q, want %q", got, want)
	}

	// A whole-DPR scale formats without the .0 (a 2x host must read "2",
	// not "2.0").
	sc2 := &browser.ScreenshotCapture{Width: 2560, Height: 1600, ViewportW: 1280, Scale: 2}
	if got := screenshotResultLine("https://x.test", sc2, "p.png", "", nil); !strings.Contains(got, "(viewport 1280 px @ 2),") {
		t.Errorf("whole scale must format bare: %q", got)
	}

	// Metrics unavailable (a degraded host) — the frame is omitted, the
	// rest of the contract stands.
	noVp := &browser.ScreenshotCapture{Width: 1280, Height: 800}
	if got := screenshotResultLine("https://x.test", noVp, "p.png", "", nil); !strings.Contains(got, "captured: 1280 x 800 px, saved to p.png.") {
		t.Errorf("missing-metrics line must drop only the frame: %q", got)
	}

	// The size note only for a >=1 MB capture.
	big := &browser.ScreenshotCapture{Width: 1440, Height: 10000, ViewportW: 1440, Scale: 2, Data: make([]byte, 2*1024*1024)}
	if got := screenshotResultLine("https://x.test", big, "p.png", "", nil); !strings.Contains(got, ", a 2.0 MB file,") {
		t.Errorf("a 2 MB capture must carry the size note: %q", got)
	}
	if got := screenshotResultLine("https://x.test", sc, "p.png", "", nil); strings.Contains(got, "MB") {
		t.Errorf("a small capture must carry no size note: %q", got)
	}

	// Element scope: the selector + its CSS-px box ride in the line —
	// the model's verification signal (capture dims ≈ box × DPR), which
	// is how a selector that hit a 40x40 icon becomes visible.
	scEl := &browser.ScreenshotCapture{Width: 279, Height: 345, ViewportW: 1176, Scale: 1}
	if got := screenshotResultLine("https://www.amazon.com/dp/B0CSFZ874P", scEl, "p.png", "img#landingImage", &browser.Clip{X: 12, Y: 40, Width: 279, Height: 345}); !strings.Contains(got, "element img#landingImage") || !strings.Contains(got, "box 12, 40, 279 x 345 css px") {
		t.Errorf("the element-scope line must carry the selector + box: %q", got)
	}

	// A capture <64 px on either side gets the small-capture note (the
	// 40x40-icon shape the field run found only by reading the dims).
	scSmall := &browser.ScreenshotCapture{Width: 40, Height: 40, ViewportW: 1176, Scale: 1, Data: []byte("x")}
	if got := screenshotResultLine("https://x.test", scSmall, "p.png", "a.icon", &browser.Clip{X: 5, Y: 5, Width: 40, Height: 40}); !strings.Contains(got, "a very small capture") {
		t.Errorf("a 40x40 capture must carry the small-capture note: %q", got)
	}
}

// TestSaveBrowserShot pins the scratch-path contract (<dataDir>/
// users/<handle>/.browser-shots/<conv-id>/<unix-ts>-<n>.png — the path a
// same-turn send_agent_mail references; plan V2: PER-USER, so the
// container's C:\data (= the user dir) can see it for the PowerShell crop
// pipeline) and the same-second collision: a second save in the same
// second bumps <n> instead of overwriting.
func TestSaveBrowserShot(t *testing.T) {
	dir := t.TempDir()
	p1, err := saveBrowserShot(dir, "h1", "u1", []byte("png-one"))
	if err != nil {
		t.Fatalf("saveBrowserShot: %v", err)
	}
	if !strings.Contains(p1, filepath.Join("users", "h1", ".browser-shots", "u1")) {
		t.Errorf("the path must ride under users/<handle>/.browser-shots/<conv-id>: %q", p1)
	}
	base := filepath.Base(p1)
	if !strings.HasSuffix(base, ".png") {
		t.Errorf("the path must be a .png: %q", p1)
	}
	if m := regexp.MustCompile(`^\d+-\d+\.png$`).FindString(base); m == "" {
		t.Errorf("the file name must be <unix-ts>-<n>.png: %q", base)
	}
	data, err := os.ReadFile(p1)
	if err != nil || string(data) != "png-one" {
		t.Errorf("the written file must carry the bytes: %v %q", err, data)
	}

	p2, err := saveBrowserShot(dir, "h1", "u1", []byte("png-two"))
	if err != nil {
		t.Fatalf("second save: %v", err)
	}
	if p1 == p2 {
		t.Errorf("two same-second saves must not collide: %q", p1)
	}
	if data, _ := os.ReadFile(p2); string(data) != "png-two" {
		t.Errorf("the bumped file must carry the new bytes: %q", data)
	}
}

// TestSweepBrowserShotsOnBoot pins the janitor's age cutoff (7 days) in
// BOTH locations: the legacy shared root (<dataDir>/browser-shots) and
// the current per-user dirs (<dataDir>/users/<handle>/.browser-shots and
// the .device-shots twin). An old capture and its now-empty conv dir go,
// a fresh capture and its dir stay, and missing roots are a no-op (not
// an error).
func TestSweepBrowserShotsOnBoot(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-8 * 24 * time.Hour)

	// The legacy shared root.
	oldDir := filepath.Join(dir, "browser-shots", "u1")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(oldDir, "1000-1.png")
	if err := os.WriteFile(oldFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(oldFile, old, old); err != nil {
		t.Fatal(err)
	}
	freshDir := filepath.Join(dir, "browser-shots", "u2")
	if err := os.MkdirAll(freshDir, 0o755); err != nil {
		t.Fatal(err)
	}
	freshFile := filepath.Join(freshDir, "2000-1.png")
	if err := os.WriteFile(freshFile, []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The current per-user dir (a second user's, to prove the sweep
	// walks every user, not just the first).
	userOldDir := filepath.Join(dir, "users", "h9", ".browser-shots", "u1")
	if err := os.MkdirAll(userOldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userOldFile := filepath.Join(userOldDir, "1000-1.png")
	if err := os.WriteFile(userOldFile, []byte("z"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(userOldFile, old, old); err != nil {
		t.Fatal(err)
	}
	userFreshDir := filepath.Join(dir, "users", "h1", ".browser-shots", "u2")
	if err := os.MkdirAll(userFreshDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userFreshFile := filepath.Join(userFreshDir, "2000-1.png")
	if err := os.WriteFile(userFreshFile, []byte("w"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The .device-shots twin (the device_screen scratch root — the same
	// janitor): an old capture goes.
	deviceOldDir := filepath.Join(dir, "users", "h9", ".device-shots", "u3")
	if err := os.MkdirAll(deviceOldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	deviceOldFile := filepath.Join(deviceOldDir, "1000-1.png")
	if err := os.WriteFile(deviceOldFile, []byte("d"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(deviceOldFile, old, old); err != nil {
		t.Fatal(err)
	}

	sweepBrowserShotsOnBoot(dir)

	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Errorf("an 8-day-old legacy capture must be swept")
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Errorf("an emptied legacy conv dir must be removed")
	}
	if _, err := os.Stat(freshFile); err != nil {
		t.Errorf("a fresh legacy capture must survive: %v", err)
	}
	if _, err := os.Stat(freshDir); err != nil {
		t.Errorf("a populated legacy conv dir must survive: %v", err)
	}
	if _, err := os.Stat(userOldFile); !os.IsNotExist(err) {
		t.Errorf("an 8-day-old per-user capture must be swept")
	}
	if _, err := os.Stat(userOldDir); !os.IsNotExist(err) {
		t.Errorf("an emptied per-user conv dir must be removed")
	}
	if _, err := os.Stat(userFreshFile); err != nil {
		t.Errorf("a fresh per-user capture must survive: %v", err)
	}
	if _, err := os.Stat(userFreshDir); err != nil {
		t.Errorf("a populated per-user conv dir must survive: %v", err)
	}
	if _, err := os.Stat(deviceOldFile); !os.IsNotExist(err) {
		t.Errorf("an 8-day-old .device-shots capture must be swept")
	}
	if _, err := os.Stat(deviceOldDir); !os.IsNotExist(err) {
		t.Errorf("an emptied .device-shots conv dir must be removed")
	}

	// A dataDir with neither root yet (and no users dir): a clean no-op.
	empty := t.TempDir()
	sweepBrowserShotsOnBoot(empty) // must not panic
}
