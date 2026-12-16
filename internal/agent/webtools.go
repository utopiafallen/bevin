package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/browser"
)

// webBrowserDescriptionBase is the web_browser tool's base description (the
// registry entry, and the wire copy's base). The per-turn WIRE copy carries
// a SEARCH note appended on top (webBrowserWireDescription — the model is
// pointed at web_search for a plain search when it is enabled, and at
// search-engine tabs when it is not). The registry entry itself never
// carries the note (it is per-instance state, not part of the tool).
//
// BREVITY CONTRACT: the whole wire tool surface
// must stay small (the descriptions ride every system prompt). The
// description must still stand ALONE (the WS4 test — the model uses the
// tool from the description alone): trim padding, never the behavior. Arg
// details live in the parameter descriptions, not the body.
const webBrowserDescriptionBase = `Browse the web in a real desktop browser the bevin server runs in a dedicated profile (logins made in it persist). #N = an interactive element id from the last read.
Commands:
- openTab (url?) — open a tab (becomes the current one); the result carries the page title (a 404 title is visible without a read)
- navigate (url) — load url in the current tab (waits for load); the result carries the page title
- read (selector?) — the page as clean markdown + numbered interactive elements (#N: role "name"). How you see content (the whole page, untruncated); selector scopes the read to a subtree (a comma list unions the parts — a part that does not parse is rejected naming it; a scoped read includes hidden subtrees, each maximal hidden block marked [collapsed section]); the unscoped view carries visible content only — ad widgets are filtered (an explicit scope for one is honored). A settle note under the url says whether the content is final, stable, or a snapshot (for a scoped read it tracks the region, not the page).
- readItems (selector) — the items matching selector, in VISUAL order (not DOM order), deduped, text + first link, after the page settles (boilerplate — nav/header/footer/dialogs — is excluded).
- collect (selector) — EVERY item matching selector on the page, lazy-loaded ones included: scrolls + settles + dedupes until the bottom or nothing new; ONE call, and the result says exactly how it stopped.
- scroll (direction?, viewports?) — move whole viewports (direction down|up|top|bottom, default: down 1) and wait for settle; reports position + bottom reached.
- screenshot (selector?, full_page?) — capture the settled page (or the element at selector) as a lossless PNG; the result carries the scratch file's path in the user's environment (C:\data\... on windows, /data/... on linux — the same path a send_agent_mail attachment takes) + the capture attached as image N (for image_analyze, image_regions)
- click (element|selector) — click #N, a CSS selector, or the element's visible text (when it is not in the table)
- type (element|selector, text) — click + type (a trailing newline = Enter)
- select (element|selector, value) — pick a <select> option (value or visible text)
- fill (fields, submit?) — type text into SEVERAL fields in one call (fields: a map, each key = #N or selector), then click submit; if a field fails, submit is NOT clicked
- waitFor (selector, timeout_ms?) — wait until a selector is present+visible (default 10 s)
- listTabs / closeTab (tab?)
Workflow: openTab/navigate → read → act with #N → read again after each action (the page changes; #N ids that fail are re-matched by their text, so a re-rendered page usually still works). List pages: collect (the item's selector) gets the whole list in one call; the manual loop (read → find the selector → scroll + readItems) still works when you need per-batch control.`

// webBrowserWireDescription is the web_browser description for ONE turn's
// wire request: the base + the search note matching this instance's
// web_search state ( when web_search is off, the agent
// searches the web by opening a search-engine tab here — the model needs
// the pointer to act on it).
func webBrowserWireDescription(wsEnabled bool) string {
	if wsEnabled {
		return webBrowserDescriptionBase + "\nSearching: prefer web_search for plain searches; use this browser to read or interact with a specific page."
	}
	return webBrowserDescriptionBase + "\nSearching: web_search is not configured — openTab a search-engine results page (e.g. https://www.bing.com/search?q=your+query), read the results, then openTab the pages that look useful."
}

// registerWebBrowser registers the web_browser tool (the plan's WS5): ONE
// tool, a single `command` arg over a fixed surface (the command list is
// webBrowserDescriptionBase — the enum and the dispatch switch are its
// implementation). NO model-controlled JS execution (the evaluate
// command and waitFor's expression mode were removed — a prompt-injected
// page could route attacker code into the user's logged-in profile). It is
// registered
// unconditionally — a host without a desktop browser reports the tool as
// UNAVAILABLE at use time (the neutral wording; the user is the one who
// installs a browser), which the model relays to the user.
//
// The agent (a) carries the browser-FLOW lockout: while the user's
// browser is handed to them (a pending request_user_browser flow, ANY of
// the user's conversations), every web_browser call — reads INCLUDED —
// is refused at the harness, so the model has zero observation of the
// login page (the check sits in the executor, not the description — the model cannot route around it).
func registerWebBrowser(r *ToolRegistry, bm *browser.Manager, a *Agent) error {
	return r.Register(Tool{
		Name:        "web_browser",
		Description: webBrowserDescriptionBase,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{
					"type": "string",
					"enum": []string{"openTab", "navigate", "read", "readItems", "collect", "scroll", "screenshot", "click", "type", "select", "fill", "waitFor", "listTabs", "closeTab"},
				},
				"url":        map[string]any{"type": "string", "description": "openTab / navigate (http/https only)"},
				"element":    map[string]any{"type": "string", "description": "click/type/select and each key of fill: #N id from the last read (click: also a CSS selector or the element's visible text)"},
				"selector":   map[string]any{"type": "string", "description": "a CSS selector — fallback for click/type/select, scope for read, item selector for readItems/collect (ONE item in the list), wait target for waitFor, element scope for screenshot"},
				"full_page":  map[string]any{"type": "boolean", "description": "screenshot: the whole scrollable page (default false = the current viewport; long pages are multi-MB)"},
				"text":       map[string]any{"type": "string", "description": "type: text to type (trailing newline = Enter)"},
				"value":      map[string]any{"type": "string", "description": "select: option value or visible text"},
				"fields":     map[string]any{"type": "object", "description": "fill: a map of field (a #N id or selector) → text to type"},
				"submit":     map[string]any{"type": "string", "description": "fill: the #N id or selector of the submit control to click after the fields (optional)"},
				"direction":  map[string]any{"type": "string", "description": "scroll: down|up|top|bottom (default down)"},
				"viewports":  map[string]any{"type": "number", "description": "scroll: viewport heights to move (default 1)"},
				"tab":        map[string]any{"type": "string", "description": "tab id from listTabs (default: this conversation's current tab — the last one it opened or used)"},
				"timeout_ms": map[string]any{"type": "number", "description": "waitFor: ceiling (default 10000, max 120000)"},
			},
			"required": []string{"command"},
		},
		Execute: executeWebBrowser(bm, a),
	})
}

// webBrowserArgs is one web_browser call's arguments (the model's JSON).
// There is deliberately NO expression/JS field: model-controlled JS
// execution in the page was removed (security — see registerWebBrowser).
type webBrowserArgs struct {
	Command   string            `json:"command"`
	URL       string            `json:"url"`
	Element   string            `json:"element"`
	Selector  string            `json:"selector"`
	Text      string            `json:"text"`
	Value     string            `json:"value"`
	Fields    map[string]string `json:"fields"`
	Submit    string            `json:"submit"`
	Direction string            `json:"direction"`
	Viewports int               `json:"viewports"`
	FullPage  bool              `json:"full_page"`
	Tab       string            `json:"tab"`
	TimeoutMS int               `json:"timeout_ms"`
}

// executeWebBrowser is the web_browser executor bound to the browser
// manager (+ the agent, for the browser-flow lockout — see
// registerWebBrowser).
func executeWebBrowser(bm *browser.Manager, ag *Agent) func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	return func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
		var a webBrowserArgs
		if err := json.Unmarshal(args, &a); err != nil {
			return fmt.Sprintf("invalid arguments: %v — the only required field is \"command\" (one of openTab, navigate, read, readItems, collect, scroll, screenshot, click, type, select, fill, waitFor, listTabs, closeTab).", err), nil
		}
		// The browser-flow lockout: while
		// the user's browser is handed to the USER (a pending flow from
		// ANY of the user's conversations), every web_browser call —
		// reads INCLUDED — is refused at the harness: the model has zero
		// observation of the login page, and cannot route around the
		// check (it is here, not in the description).
		if ag != nil {
			if conv, locked := ag.ActiveFlowFor(handle); locked {
				return fmt.Sprintf("the browser is locked: a login flow with the user is in progress (conversation %s) — web_browser, including reads, is unavailable until it completes or is cancelled.", conv), nil
			}
		}
		// The per-user browser (lazy launch on first use). A host without a
		// desktop browser lands here with the neutral unavailable report.
		inst, err := bm.ForUser(ctx, handle)
		if err != nil {
			return fmt.Sprintf("web_browser is not available on this host: %v.", err), nil
		}
		// The conversation this call belongs to (harness plumbing — runTurn
		// sets it; see conversationFromContext in filetools.go). The browser
		// INSTANCE is shared by all of the user's conversations, so the
		// browser's conversation-scoped state (working tab + #N table) is
		// keyed on it: one conversation never inherits another's tab or
		// element table.
		convID := conversationFromContext(ctx)
		switch a.Command {
		case "openTab":
			t, err := inst.OpenTab(ctx, convID, a.URL)
			if err != nil {
				if t.ID != "" {
					// The tab exists (at about:blank) — the navigation failed
					// (DNS, TLS, a bad url): the model can see it and retry.
					return fmt.Sprintf("opened tab %s, but navigation to %s failed: %v. The tab is open — fix the url and navigate again.", t.ID, a.URL, err), nil
				}
				return unavailable("openTab", err), nil
			}
			if t.Title != "" {
				return fmt.Sprintf("opened tab %s at %s (title: %q).", t.ID, t.URL, t.Title), nil
			}
			return fmt.Sprintf("opened tab %s at %s.", t.ID, t.URL), nil
		case "navigate":
			if a.URL == "" {
				return "navigate needs a url.", nil
			}
			tab, err := inst.ResolveTab(ctx, convID, a.Tab)
			if err != nil {
				return unavailable("navigate", err), nil
			}
			if err := inst.Navigate(ctx, tab, a.URL); err != nil {
				return unavailable("navigate", err), nil
			}
			if title := inst.Title(ctx, tab); title != "" {
				return fmt.Sprintf("navigated to %s (title: %q).", a.URL, title), nil
			}
			return fmt.Sprintf("navigated to %s.", a.URL), nil
		case "read":
			tab, err := inst.ResolveTab(ctx, convID, a.Tab)
			if err != nil {
				return unavailable("read", err), nil
			}
			pr, err := inst.Read(ctx, convID, tab, a.Selector)
			if err != nil {
				return unavailable("read", err), nil
			}
			return browser.FormatRead(pr), nil
		case "readItems":
			tab, err := inst.ResolveTab(ctx, convID, a.Tab)
			if err != nil {
				return unavailable("readItems", err), nil
			}
			pi, err := inst.ReadItems(ctx, tab, a.Selector)
			if err != nil {
				return unavailable("readItems", err), nil
			}
			return browser.BoundItems(pi), nil
		case "collect":
			tab, err := inst.ResolveTab(ctx, convID, a.Tab)
			if err != nil {
				return unavailable("collect", err), nil
			}
			rep, err := inst.Collect(ctx, tab, a.Selector)
			if err != nil {
				return unavailable("collect", err), nil
			}
			return browser.FormatCollect(rep), nil
		case "fill":
			tab, err := inst.ResolveTab(ctx, convID, a.Tab)
			if err != nil {
				return unavailable("fill", err), nil
			}
			out, err := inst.Fill(ctx, convID, tab, a.Fields, a.Submit)
			if err != nil {
				return unavailable("fill", err), nil
			}
			return out, nil
		case "scroll":
			dir := strings.ToLower(a.Direction)
			if dir == "" {
				dir = "down"
			}
			switch dir {
			case "down", "up", "top", "bottom":
			default:
				return fmt.Sprintf("scroll direction must be down, up, top, or bottom (got %q).", a.Direction), nil
			}
			n := a.Viewports
			if n < 1 {
				n = 1
			}
			if n > 10 {
				n = 10
			}
			tab, err := inst.ResolveTab(ctx, convID, a.Tab)
			if err != nil {
				return unavailable("scroll", err), nil
			}
			sr, err := inst.Scroll(ctx, tab, dir, n)
			if err != nil {
				return unavailable("scroll", err), nil
			}
			return browser.ScrollReport(sr), nil
		case "screenshot":
			tab, err := inst.ResolveTab(ctx, convID, a.Tab)
			if err != nil {
				return unavailable("screenshot", err), nil
			}
			opts := browser.ScreenshotOptions{FullPage: a.FullPage}
			if a.Selector != "" {
				// Element scope: the fixed-snippet box (a selector that is
				// not found or has no visible box is a PAGE answer, not
				// infrastructure — no relaunch hint).
				box, err := inst.ElementBox(ctx, tab, a.Selector)
				if err != nil {
					return fmt.Sprintf("screenshot: %v (selector %q).", err, a.Selector), nil
				}
				opts = browser.ScreenshotOptions{Clip: box}
			}
			sc, err := inst.Screenshot(ctx, tab, opts)
			if err != nil {
				return unavailable("screenshot", err), nil
			}
			pageURL := inst.TabURL(ctx, tab)
			if pageURL == "" {
				pageURL = "the current tab" // a tab gone mid-call or an unreadable target list — the capture itself succeeded
			}
			n, ok := addTurnImage(ctx, TurnImage{
				Name:     "screenshot-" + shotName(pageURL),
				MimeType: "image/png",
				Data:     sc.Data,
				Source:   "browser", // provenance for the turn's image record; the host rides in Name
			})
			if !ok {
				return "", fmt.Errorf("the screenshot could not be attached to this turn (no turn context)")
			}
			// The scratch file is load-bearing, not belt-and-suspenders: a
			// SAME-turn send_agent_mail references the FILE (the turn-start
			// persist cannot cover a mid-turn capture). A write failure is
			// reported honestly — no invented path.
			path, err := saveBrowserShot(ag.dataDir, handle, convID, sc.Data)
			if err != nil {
				return fmt.Sprintf("Screenshot of %s captured: %s, but saving the scratch file FAILED (%v) — no path, so no mail attachment; the capture is attached as image %d.", pageURL, screenshotDims(sc), err, n), nil
			}
			// The REPORTED path is the user-environment view: the user dir
			// is mapped into the container at the backend's data dir, so
			// what the server wrote at <userDir>/... is C:\data\... (or
			// /data/...) where the model's exec and the user's files live.
			// The server-side spelling was unreachable from the container
			// (the 2026-12-16 field run: copy from the reported G:\...
			// path failed with "cannot find the drive"); send_agent_mail
			// maps the user path back for its server-side read.
			reported := ag.userPathForServerPath(handle, path)
			var box *browser.Clip
			if a.Selector != "" {
				box = opts.Clip
			}
			return screenshotResultLine(pageURL, sc, reported, n, a.Selector, box), nil
		case "click", "type", "select":
			return doElementAction(ctx, inst, convID, a)
		case "waitFor":
			if a.Selector == "" {
				return "waitFor needs a selector (a CSS selector that should become present and visible).", nil
			}
			timeout := 10 * time.Second
			if a.TimeoutMS > 0 {
				timeout = time.Duration(a.TimeoutMS) * time.Millisecond
			}
			if timeout > 120*time.Second {
				timeout = 120 * time.Second
			}
			tab, err := inst.ResolveTab(ctx, convID, a.Tab)
			if err != nil {
				return unavailable("waitFor", err), nil
			}
			ok, took, err := inst.Wait(ctx, tab, a.Selector, timeout)
			if err != nil {
				return unavailable("waitFor", err), nil
			}
			if ok {
				return fmt.Sprintf("selector present and visible after %s.", took.Round(time.Millisecond)), nil
			}
			return fmt.Sprintf("the selector was not present and visible within %s.", timeout), nil
		case "listTabs":
			tabs, err := inst.ListTabs(ctx)
			if err != nil {
				return unavailable("listTabs", err), nil
			}
			if len(tabs) == 0 {
				return "no tabs are open — openTab first.", nil
			}
			out := "tabs:\n"
			for _, t := range tabs {
				out += fmt.Sprintf("- %s: %s — %s\n", t.ID, t.Title, t.URL)
			}
			return strings.TrimRight(out, "\n"), nil
		case "closeTab":
			id, err := inst.CloseTab(ctx, convID, a.Tab)
			if err != nil {
				return unavailable("closeTab", err), nil
			}
			return fmt.Sprintf("closed tab %s.", id), nil
		default:
			return fmt.Sprintf("unknown command %q — the commands are: openTab, navigate, read, readItems, collect, scroll, screenshot, click, type, select, fill, waitFor, listTabs, closeTab.", a.Command), nil
		}
	}
}

// doElementAction runs click/type/select: resolve the target (#N re-matched
// when the page re-rendered — the browser's ElementTarget; a raw selector
// used exactly as given), and drive it with real input events (click) or
// click + insert (type) or a value set + events (select).
func doElementAction(ctx context.Context, inst *browser.Instance, convID string, a webBrowserArgs) (string, error) {
	key := a.Element
	if key == "" {
		key = a.Selector
	}
	if key == "" {
		return "needs an element (#N from the last read) or a selector.", nil
	}
	tab, err := inst.ResolveTab(ctx, convID, a.Tab)
	if err != nil {
		return unavailable(a.Command, err), nil
	}
	session, err := inst.SessionFor(ctx, tab)
	if err != nil {
		return unavailable(a.Command, err), nil
	}
	// textRescue (click only): when the key is the element's visible
	// text (not a selector), a miss among the interactive names retries
	// against ALL visible elements — the div-rendered controls.
	x, y, selector, rematched, err := inst.ElementTarget(ctx, session, convID, key, a.Command == "click")
	if err != nil {
		return err.Error(), nil
	}
	// Probe the RESOLVED element BEFORE the action: the result names
	// what was actually hit (tag + the accessible name the read's own
	// derivation produced — what the model knows from the element
	// table). The observed Amazon gap: "clicked #223" said nothing
	// about where a re-matched ref landed, so neither the model nor a
	// human reading the transcript could tell whether the click hit the
	// intended element. A probe failure is silent: the key echo stands
	// (the probe is an aid, never a blocker).
	p := probeElement(ctx, inst, session, selector)
	switch a.Command {
	case "click":
		if err := inst.ClickAt(ctx, session, x, y); err != nil {
			return unavailable("click", err), nil
		}
		out := "clicked " + targetPhrase(key, p) + "."
		if rematched {
			out += fmt.Sprintf(" (the %s ref re-matched by name — the page changed since the last read)", key)
		}
		if note := actionNote(p, "click"); note != "" {
			out += " " + note
		}
		return out, nil
	case "type":
		if a.Text == "" {
			return "type needs a text.", nil
		}
		if err := inst.TypeAt(ctx, session, x, y, a.Text); err != nil {
			return unavailable("type", err), nil
		}
		out := fmt.Sprintf("typed %d characters into %s.", len(a.Text), targetPhrase(key, p))
		if note := actionNote(p, "type"); note != "" {
			out += " " + note
		}
		return out, nil
	case "select":
		if a.Value == "" {
			return "select needs a value.", nil
		}
		out, err := inst.SelectValue(ctx, session, selector, a.Value)
		if err != nil {
			return err.Error(), nil
		}
		return out + " (" + targetPhrase(key, p) + ")", nil
	}
	return "internal: unknown element action " + a.Command, nil
}

// elementProbe is the pre-action probe of a resolved element (see
// probeElement).
type elementProbe struct {
	tag         string
	name        string
	interactive bool
	textLike    bool
	ok          bool
}

// probeElement probes the resolved element (tag + accessible name +
// interactivity) BEFORE the action. A probe failure returns !ok — the
// result falls back to the key echo (the probe is an aid, never a
// blocker: the target already resolved).
func probeElement(ctx context.Context, inst *browser.Instance, session, selector string) elementProbe {
	tag, name, interactive, textLike, err := inst.ElementInteractivity(ctx, session, selector)
	if err != nil {
		return elementProbe{}
	}
	return elementProbe{tag: tag, name: name, interactive: interactive, textLike: textLike, ok: true}
}

// targetPhrase renders the resolved element for an action result:
// <tag> "name" when the probe saw it, the key echo when it didn't.
func targetPhrase(key string, p elementProbe) string {
	if p.ok && p.name != "" {
		return fmt.Sprintf("%s %q", p.tag, p.name)
	}
	return key
}

// actionNote reports — when the probed element is not the kind the
// action applies to (a click on a plain div, a type into a non-field) —
// so the model does not pay re-reads to discover the page didn't react
// (the observed car-research failure: the model clicked a "See
// Inventory" control the page rendered as a div, then read the
// unchanged page twice before trying the form submit). A failed probe
// is silent (see probeElement).
func actionNote(p elementProbe, action string) string {
	if !p.ok {
		return ""
	}
	switch action {
	case "click":
		if !p.interactive {
			return fmt.Sprintf("(note: <%s> doesn't look interactive — the page may not have reacted; if nothing changed, use a real button/link from the element table)", p.tag)
		}
	case "type":
		if !p.textLike {
			return fmt.Sprintf("(note: the <%s> doesn't look like a text field — the typed text may not have landed; type into an input or textarea from the element table.)", p.tag)
		}
	}
	return ""
}

// unavailable renders a command's infrastructure failure (the browser died
// mid-call, a CDP error) as a RESULT the model can relay — with the hint
// that a retry may relaunch the browser (the manager relaunches a dead
// instance on the next call). A PAGE-LEVEL network error (DNS, TLS — the
// browser is fine, the URL or the network is not) gets the honest hint
// instead: retrying the same call fails the same way (the observed
// car-research failure: a DNS error on a guessed dealer domain came back
// with the relaunch hint — a "retry" was a wasted call).
func unavailable(command string, err error) string {
	msg := fmt.Sprintf("%s failed: %v.", command, err)
	if strings.Contains(err.Error(), "net::ERR_") {
		return msg + " (page/network error — the URL or network is the problem; retrying the same call fails the same way)"
	}
	return msg + " (a dead browser relaunches on the next call — retry the command)"
}

// shotName is the URL's host (screenshot-amazon.com) — the turn image's
// human-facing name (the Tab ID is a CDP target id, opaque).
func shotName(pageURL string) string {
	u, err := url.Parse(pageURL)
	if err != nil || u.Host == "" {
		return "tab"
	}
	return u.Host
}

// saveBrowserShot writes a capture to <dataDir>/users/<handle>/
// .browser-shots/<conv-id>/<unix-ts>-<n>.png and returns the path.
// PER-USER, not the shared dataDir root: the container's C:\data IS the
// user dir, so this is the only location the PowerShell crop pipeline
// (screenshot -> image_regions -> crop -> attach) can reach — the legacy
// dataDir/browser-shots was server-side only and invisible from the
// container (the 2026-12-10 field run hit exactly that). The dot prefix
// keeps the scratch dir out of the file-search ingestion. <n> bumps
// while the name is taken — two same-second captures across a restart —
// no counter state needed (a stat is cheaper than a map to keep in sync).
func saveBrowserShot(dataDir, handle, convID string, data []byte) (string, error) {
	dir := filepath.Join(dataDir, "users", handle, ".browser-shots", convID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	ts := time.Now().Unix()
	var path string
	for n := 1; ; n++ {
		path = filepath.Join(dir, fmt.Sprintf("%d-%d.png", ts, n))
		if _, err := os.Stat(path); err != nil { // a stat error (absent) is a free name
			break
		}
		if n >= 999 {
			return "", fmt.Errorf("no free screenshot name in %s", dir)
		}
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// sweepBrowserShotsOnBoot deletes browser-shots captures older than 7 days
// (the files, then the conv dirs left empty, then the roots left empty).
// A boot pass, not a loop — the scratch PNGs are 0.1-1 MB hygiene, not
// pressure. Both locations are swept: the LEGACY shared root
// (<dataDir>/browser-shots — pre-2026-12-10 captures) and each user's
// PER-USER dir (<dataDir>/users/<handle>/.browser-shots — the current
// saveBrowserShot location). Best effort: a failure is logged and
// skipped, never a boot failure (the dirs are hygiene, not state).
func sweepBrowserShotsOnBoot(dataDir string) {
	sweepShotRoot(filepath.Join(dataDir, "browser-shots")) // the legacy location
	entries, err := os.ReadDir(filepath.Join(dataDir, "users"))
	if err != nil {
		return // no users dir yet (or an unreadable host) — nothing more to sweep
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		sweepShotRoot(filepath.Join(dataDir, "users", e.Name(), ".browser-shots"))
	}
}

// sweepShotRoot is one scratch root's age cutoff: the old files go, then
// the conv dirs left empty, then the root left empty (Remove on a
// non-empty dir is a silent no-op — the guard; a still-populated dir is
// a normal state, not an error to log).
func sweepShotRoot(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return // no dir yet (or an unreadable host) — nothing to sweep
	}
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		convDir := filepath.Join(root, e.Name())
		files, err := os.ReadDir(convDir)
		if err != nil {
			log.Printf("bevin: browser-shots sweep: %v", err)
			continue
		}
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			info, err := f.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Before(cutoff) {
				if err := os.Remove(filepath.Join(convDir, f.Name())); err != nil {
					log.Printf("bevin: browser-shots sweep: %v", err)
				}
			}
		}
		// The conv dir goes only when it is now empty — Remove on a
		// non-empty dir is a silent no-op (the guard; a still-populated
		// dir is a normal state, not an error to log).
		_ = os.Remove(convDir)
	}
	_ = os.Remove(root)
}

// screenshotDims is the dimensions half of the screenshot result line
// ("W x H px (viewport VW px @ DPR)"); the frame is omitted when the
// layout metrics were unavailable (a degraded host).
func screenshotDims(sc *browser.ScreenshotCapture) string {
	s := fmt.Sprintf("%d x %d px", sc.Width, sc.Height)
	if sc.ViewportW > 0 {
		s += fmt.Sprintf(" (viewport %d px @ %s)", int(sc.ViewportW), strconv.FormatFloat(sc.Scale, 'f', -1, 64))
	}
	return s
}

// screenshotResultLine is the screenshot command's result contract (the
// device_screen shape plus the file path):
//
//	Screenshot of <url> captured: W x H px (viewport VW px @ DPR), saved to PATH, attached as image N.
//
// The path is the load-bearing half — the USER-ENVIRONMENT view of the
// scratch file (the call site maps the server-side path through
// userPathForServerPath), and the same-turn send_agent_mail references
// exactly this spelling (its executor maps it back server-side). The large-file note rides only for ≥1 MB captures (the
// full_page-on-a-long-page risk). Element scope adds a clause — the
// selector + its box in CSS px, the model's verification signal: capture
// dims ≈ box × DPR, so a 40x40 capture of "the product image" means the
// selector hit an icon (the 2026-12-10 field run found that shape only
// by reading the dims). A capture <64 px on either side gets the
// small-capture note (the same icon shape, seen from the other side —
// with or without a selector).
func screenshotResultLine(pageURL string, sc *browser.ScreenshotCapture, path string, n int, selector string, box *browser.Clip) string {
	dims := screenshotDims(sc)
	if mb := float64(len(sc.Data)) / (1024 * 1024); mb >= 1 {
		dims += fmt.Sprintf(", a %.1f MB file", mb)
	}
	line := fmt.Sprintf("Screenshot of %s captured: %s, saved to %s, attached as image %d", pageURL, dims, path, n)
	if selector != "" {
		if box != nil {
			line += fmt.Sprintf("; element %s (box %s, %s, %s x %s css px)", selector,
				strconv.FormatFloat(box.X, 'f', -1, 64), strconv.FormatFloat(box.Y, 'f', -1, 64),
				strconv.FormatFloat(box.Width, 'f', -1, 64), strconv.FormatFloat(box.Height, 'f', -1, 64))
		} else {
			line += "; element " + selector
		}
	}
	if sc.Width < 64 || sc.Height < 64 {
		line += " (a very small capture — if an element was targeted, the selector likely matched an icon rather than the intended region)"
	}
	return line + "."
}
