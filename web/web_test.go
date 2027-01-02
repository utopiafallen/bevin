package web

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestBrandAssetsEmbedded ensures the branding assets are compiled into the
// binary via embed.FS, so they serve with no on-disk path dependency.
func TestBrandAssetsEmbedded(t *testing.T) {
	want := []string{
		"index.html",
		"brand.css",
		"app.css",
		"config-forms.css",
		"config-forms.js",
		"markdown.js",
		"logo-mark.svg",
		"favicon.svg",
		"fonts/nunito-variable.woff2",
		"admin.html",
		"disk.html",
		// PWA (stage 1): the installable app shell — manifest, service
		// worker, and the icon set (any + maskable + iOS touch icon).
		"manifest.webmanifest",
		"sw.js",
		"icon-192.png",
		"icon-512.png",
		"icon-maskable-512.png",
		"apple-touch-icon.png",
	}
	for _, p := range want {
		f, err := FS.Open("static/" + p)
		if err != nil {
			t.Fatalf("missing embedded asset static/%s: %v", p, err)
		}
		st, err := f.Stat()
		if err != nil {
			t.Fatalf("stat static/%s: %v", p, err)
		}
		if !st.Mode().IsRegular() || st.Size() == 0 {
			t.Errorf("static/%s is empty or not a regular file", p)
		}
		f.Close()
	}
}

// TestModelProfileUISurface pins the model-profile wiring in the shared form
// components (regression guard, same style as the email-port coercion test):
// the profile is a first-class field on both model kinds, its select renders
// from the build's registry (fetched — never hardcoded), and it joins the
// display-name lock (same model, same behavior).
func TestModelProfileUISurface(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		// Line endings are not part of the wiring these tests pin: a
		// windows checkout (autocrlf) materializes the embedded asset as
		// CRLF while git stores it LF.
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	forms := read("config-forms.js")
	// Both model kinds carry the profile, defaulting to general.
	for _, want := range []string{
		`profile:"general"`,
		`"Model profile"`,
		`loadProfiles()`,
		`profileField(`,
		// The model list (card) shows each model's profile in its meta grid.
		`metaItem("Profile", m.profile || "general")`,
		// The display-name lock inherits the profile (same model, same
		// behavior — a locked decision, not a form detail).
		`m.profile=match.profile`,
	} {
		if !bytes.Contains(forms, []byte(want)) {
			t.Errorf("config-forms.js missing the profile surface: %s", want)
		}
	}
	// The dashboard's Models page points the catalog at its own gated
	// endpoint + loads it on init (the model editor is inlined there — the
	// dedicated /admin/models page is gone, it redirects to /admin#models).
	page := read("admin.html")
	for _, want := range []string{
		`const PROFILES_URL = "/admin/api/profiles"`,
		`loadProfiles().then(render)`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("admin.html missing: %s", want)
		}
	}
}

// TestAutoDisabledNoticeStylesUnavailable pins the auto-disabled notice in
// the model form: el() appends string kids as text nodes, so emphasis must
// be a real <strong> element kid, not markup inside a string (which renders
// as the literal characters "<strong>unavailable</strong>").
func TestAutoDisabledNoticeStylesUnavailable(t *testing.T) {
	f, err := FS.Open("static/config-forms.js")
	if err != nil {
		t.Fatalf("open config-forms.js: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read config-forms.js: %v", err)
	}
	forms := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	if !bytes.Contains(forms, []byte(`el("strong",{},"unavailable")`)) {
		t.Errorf("config-forms.js: auto-disabled notice does not style %q with a real strong element", "unavailable")
	}
	if bytes.Contains(forms, []byte("<strong>")) {
		t.Errorf("config-forms.js: literal <strong> markup in a string kid renders as text, not emphasis")
	}
}

// TestPwaShellWiring pins the PWA stage-1 wiring in the user page: the
// manifest link + iOS meta tags, the secure-context service-worker
// registration, and the install-prompt hook in the signed-in funnel
// (the prompt must never show a signed-out visitor).
func TestPwaShellWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		// Line endings are not part of the wiring these tests pin: a
		// windows checkout (autocrlf) materializes the embedded asset as
		// CRLF while git stores it LF.
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	page := read("index.html")
	for _, want := range []string{
		`<link rel="manifest" href="/manifest.webmanifest">`,
		`<meta name="apple-mobile-web-app-capable" content="yes">`,
		`<link rel="apple-touch-icon" href="/apple-touch-icon.png">`,
		`navigator.serviceWorker.register("/sw.js")`,
		`refreshPwaPrompt();`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the PWA wiring: %s", want)
		}
	}
	// The SW must keep all API traffic (chat + SSE) out of the cache.
	if !bytes.Contains(read("sw.js"), []byte(`url.pathname.startsWith("/api/")`)) {
		t.Error("sw.js missing the /api/ exclusion")
	}
	// The manifest must parse and be standalone-installable.
	var man map[string]any
	if err := json.Unmarshal(read("manifest.webmanifest"), &man); err != nil {
		t.Fatalf("manifest.webmanifest is not valid JSON: %v", err)
	}
	if man["display"] != "standalone" || man["start_url"] == nil || man["scope"] == nil || man["icons"] == nil {
		t.Errorf("manifest.webmanifest missing installability fields: %v", man)
	}
}

// TestProfileDefaultModelWiring pins the profile page's default-model
// setting (Your settings): the same per-user default onboarding writes,
// changeable after sign-up. The select populates from /api/models,
// preselects me.default_model_id, and saves via PUT /api/default-model.
func TestProfileDefaultModelWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	for _, want := range []string{
		`id="defaultModelSelect"`,
		`id="defaultModelSaveBtn"`,
		`$("defaultModelSaveBtn").addEventListener("click"`,
		`fetch("/api/default-model"`,
		`method: "PUT"`,
		`me.default_model_id = modelID`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the profile default-model wiring: %s", want)
		}
	}
}

// TestPersonaEditorWiring pins the profile page's persona editor
// (Section 8a): the formerly disabled + Add persona button is
// enabled, the editor is a confirm-overlay modal (explicit close
// only), history is a segmented On/Off control, facets are a
// combobox over GET /api/facets, style is optional, and the draft
// handoff prefills a new chat. Saves go via POST/PUT /api/personas.
func TestPersonaEditorWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	for _, want := range []string{
		`id="addPersonaBtn" type="button">+ Add persona</button>`,
		`<div class="confirm-overlay" id="personaEditor" hidden>`,
		`id="personaFacetsInput"`,
		`id="personaFacetsList"`,
		`id="personaFacetsChips"`,
		`id="personaHistoryOnBtn"`,
		`id="personaHistoryOffBtn"`,
		`aria-pressed="true"`,
		`id="personaStyleInput"`,
		`id="personaAutonomyInput"`,
		`id="personaDraftBtn"`,
		`$("addPersonaBtn").addEventListener("click", function () { openPersonaEditor(null); });`,
		`function renderPersonaList(ps)`,
		`function renderPersonaFacetList()`,
		`function draftPersonaWithBevin()`,
		`"/api/facets"`,
		`mainView.newChat();`,
		`"/api/personas/" + encodeURIComponent(editingPersonaID) : "/api/personas"`,
		`editingPersonaID ? "PUT" : "POST"`,
		// Pending vocabulary facets are listed and selectable:
		// unapproved entries get a "(pending)" suffix in the dropdown.
		`entry.approved ? entry.name : entry.name + " (pending)"`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the persona editor wiring: %s", want)
		}
	}
	// The editor modal is twice as wide as the generic confirm card.
	cf, err := FS.Open("static/app.css")
	if err != nil {
		t.Fatalf("open app.css: %v", err)
	}
	defer cf.Close()
	var cb bytes.Buffer
	if _, err := io.Copy(&cb, cf); err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	if !bytes.Contains(cb.Bytes(), []byte(`#personaEditor .confirm-card { max-width: 60rem; }`)) {
		t.Error("app.css missing the 60rem #personaEditor .confirm-card width")
	}
	if bytes.Contains(page, []byte(`id="addPersonaBtn" type="button" disabled`)) {
		t.Error("the + Add persona button must not be disabled")
	}
	if bytes.Contains(page, []byte(`id="personaHistoryInput"`)) {
		t.Error("the history checkbox is gone: history is a segmented On/Off control")
	}
	if bytes.Contains(page, []byte(`$("personaEditor").addEventListener`)) {
		t.Error("the persona modal must not close on backdrop/overlay click")
	}
}

// TestPersonaProposalWiring pins Stage 3's profile-page pending
// curation-approval batch: the proposals container, its render,
// and the approve/reject POSTs.
func TestPersonaProposalWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	for _, want := range []string{
		`id="personaProposals"`,
		`function renderPersonaProposals(list)`,
		`function decideProposal(id, verb)`,
		`"/api/persona-proposals/" + encodeURIComponent(id) + "/" + verb`,
		`renderPersonaProposals(d.proposals || []);`,
		// The pending-work indicator: a distinct accent container
		// with a count badge, not a plain list.
		`container.className = "persona-proposals-pending";`,
		`badge.className = "persona-proposals-badge";`,
		`"Pending approvals — "`,
		`" need your OK"`,
		`await refreshPendingDot(); // the decision changed the pending count`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the curation proposal wiring: %s", want)
		}
	}
}

// TestProfilePendingDotWiring pins the rail notification dot for
// pending persona approvals: the dot element on the profile
// button, the count fetch, and every refresh trigger (auth via
// setRailAuth, every showPage, the 60s poll, sign-out clearing).
func TestProfilePendingDotWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	for _, want := range []string{
		`id="profilePendingDot"`,
		`class="rail-user-dot"`,
		`async function refreshPendingDot()`,
		`fetch("/api/persona-proposals/count")`,
		`btn.title = "Your profile — " + pending + " pending approvals";`,
		`btn.setAttribute("aria-label", "Your profile — " + pending + " pending approvals");`,
		`dot.hidden = pending === 0;`,
		`if (in_) startPendingDotPolling();`,
		`else { stopPendingDotPolling(); updatePendingDot(0); }`,
		`pendingDotTimer = setInterval(function () { if (me) refreshPendingDot(); }, 60000);`,
		`refreshPendingDot(); // the pending-approval dot tracks every page`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the pending-approval dot wiring: %s", want)
		}
	}
	// The dot's CSS: a small circle at the button's top-right corner.
	cf, err := FS.Open("static/app.css")
	if err != nil {
		t.Fatalf("open app.css: %v", err)
	}
	defer cf.Close()
	var cb bytes.Buffer
	if _, err := io.Copy(&cb, cf); err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	for _, want := range []string{
		`.rail-user-dot {`,
		`position: absolute; top: 3px; right: 3px;`,
		`background: var(--danger);`,
		`.rail-user-dot[hidden] { display: none; }`,
		`.persona-proposals-pending {`,
		`border: 2px solid var(--accent-strong);`,
		`background: var(--accent-soft);`,
		`.persona-proposals-badge {`,
	} {
		if !bytes.Contains(cb.Bytes(), []byte(want)) {
			t.Errorf("app.css missing the pending-approval dot styling: %s", want)
		}
	}
}

// TestJobsFinishedFilterWiring pins the jobs board's finished-one-shots
// filter: completed one-shots are hidden by default behind the Show
// finished toggle (a view filter only — the audit rows stay server-side).
func TestJobsFinishedFilterWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	for _, want := range []string{
		`id="jobsShowFinishedBtn"`,
		`$("jobsShowFinishedBtn").addEventListener("click"`,
		`$("jobsFinishedSection").hidden = finished.length === 0 || !jobsShowFinished`,
		`localStorage.getItem("bevin-jobs-show-finished")`,
		`localStorage.setItem("bevin-jobs-show-finished"`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the finished-one-shots filter wiring: %s", want)
		}
	}
}

// TestJobTranscriptEscapeWiring pins the job-transcript keydown handler:
// only Escape may close the transcript (or the job-detail modal beneath
// it). The handler previously ran `if (transcriptConv) closeJobTranscript();`
// unconditionally, so ANY key pressed while the transcript was open —
// including typing in the moved-in chat composer — closed it instead of
// reaching the composer.
func TestJobTranscriptEscapeWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	for _, want := range []string{
		`if (e.key === "Escape" && transcriptConv) closeJobTranscript();`,
		`else if (e.key === "Escape" && !$("jobDetailModal").hidden) closeJobDetail();`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the Escape-gated transcript/detail close: %s", want)
		}
	}
	if bytes.Contains(page, []byte(`if (transcriptConv) closeJobTranscript();`)) {
		t.Errorf("index.html still closes the job transcript on any key: unconditional `if (transcriptConv) closeJobTranscript();` present")
	}
}

// TestIndexInlineJSValid syntax-checks every inline <script> block in the
// main user page with `node --check` (the page is the only UI with
// hand-maintained shell logic — the sidebar/drawer wiring — so a typo there
// would break the whole page silently). Skipped where node is unavailable.
// TestThemeFollowsSystemByDefault pins the system-theme default: every
// brand.css page applies the system preference (prefers-color-scheme)
// before first paint when no light/dark is pinned, and the chat UI and
// the setup wizard follow it live while unpinned. The chat toggle is a
// three-state cycle (system -> explicit -> explicit -> system) with a
// click back to the default; admin.html must not hardcode a theme.
// The jsdom suite (web/test/theme.test.mjs) proves the behavior.
func TestThemeFollowsSystemByDefault(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	for _, name := range []string{"index.html", "admin.html", "disk.html"} {
		page := read(name)
		for _, want := range []string{
			`localStorage.getItem("bevin-theme")`,
			`matchMedia("(prefers-color-scheme: dark)")`,
			`document.documentElement.setAttribute("data-theme", t)`,
		} {
			if !bytes.Contains(page, []byte(want)) {
				t.Errorf("%s missing the system-theme pre-paint default: %s", name, want)
			}
		}
	}
	if bytes.Contains(read("admin.html"), []byte(`data-theme="light"`)) {
		t.Error("admin.html hardcodes data-theme=\"light\" — it must follow the system theme by default")
	}
	// The chat UI and the disk page follow OS flips while unpinned.
	for _, name := range []string{"index.html", "disk.html"} {
		if !bytes.Contains(read(name), []byte(`mql.addEventListener("change", followSystem)`)) {
			t.Errorf("%s missing the live system-theme listener", name)
		}
	}
	chat := read("index.html")
	for _, want := range []string{
		`function storedMode()`,
		`function nextMode()`,
		`localStorage.removeItem("bevin-theme")`,
	} {
		if !bytes.Contains(chat, []byte(want)) {
			t.Errorf("index.html missing the system-theme toggle cycle: %s", want)
		}
	}
}

func TestIndexInlineJSValid(t *testing.T) {
	checkInlineJSValid(t, "index.html")
}

// TestAdminInlineJSValid — same guard for the admin dashboard (its Models
// page inlines the model editor: state, per-action commits, and the shared
// form wiring, so a typo there breaks model management silently).
func TestAdminInlineJSValid(t *testing.T) {
	checkInlineJSValid(t, "admin.html")
}

// TestAdminPoolVisibility pins the overview's per-pool visibility: the
// provider base URL line, the health chip (the probe verdict with its
// note + last-check tooltip), and the running-conversations list (handle +
// the rolling purpose with title fallback + the raw id).
func TestAdminPoolVisibility(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		// Line endings are not part of the wiring these tests pin: a
		// windows checkout (autocrlf) materializes the embedded asset as
		// CRLF while git stores it LF.
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	page := read("admin.html")
	for _, want := range []string{
		// The provider base URL line (mono + wrapping via .kv):
		`<div class='pool-url kv'>`,
		// The health chip: verdict → badge class, tooltip = note + last check.
		`const cls = p.health === "healthy" ? "ok" : p.health === "unavailable" ? "bad" : "na";`,
		`p.last_check && p.last_check >= "1970-01-01T00:00:00Z" ? "checked " + locTime(p.last_check) : "";`,
		`title='" + attr(tip)`,
		// The running conversations: handle + purpose (title fallback — the
		// conversation-list convention) + the raw id.
		`<div class='pool-running'>`,
		`<span class='run-title'>" + esc(r.purpose || r.title)`,
		`<span class='kv run-id'>" + esc(r.conversation_id)`,
		// The attribute escaper (the tooltip sits in a single-quoted attr).
		`function attr(s) { return esc(s).replace(/'/g, "&#39;"); }`,
		// The chip's neutral state (never probed).
		`.badge.na { background:var(--surface-2); color:var(--text-muted); }`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("admin.html missing the pool visibility wiring: %s", want)
		}
	}
}

// TestAdminLogsWiring pins the Logs page: the nav entry, the render
// dispatch, the file/category/text filters, and the two admin API
// endpoints the page reads. The server side is pinned in
// internal/server (TestAdminLogsEndpoints) and internal/serverlog.
func TestAdminLogsWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	page := read("admin.html")
	for _, want := range []string{
		`<a href="#logs" data-page="logs">`,
		`case "logs": renderLogs(); startPoll(loadLogs, 5000); break;`,
		`function renderLogs() {`,
		`function loadLogs(force) {`,
		`j("/admin/api/logs")`,
		`"/admin/api/logs/" + encodeURIComponent(LOG_FILE) + "?lines=" + LOG_N`,
		`const LOG_CATS = ["", "perf", "turn", "queue", "health", "auth", "admin", "node", "compact", "seed", "server", "error", "other"];`,
		`(!LOG_CAT || l.category === LOG_CAT)`,
		// Copy stability: unchanged polls never redraw the <pre>, and
		// Pause freezes auto-refresh for copying.
		`if (LOG_PAUSED && !force) return;`,
		`if (key === lastLogKey && !force) return;`,
		`pauseBtn.id = "log_pause";`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("admin.html missing the Logs page wiring: %s", want)
		}
	}
}

// TestAdminTimingWiring pins the Overview's turn-timing card: the
// card slot in renderOverview, the poll-driven loadTiming, and the
// phase/recent tables built from /admin/api/timing. The server side
// is pinned in internal/server (TestAdminTimingEndpoint) and
// internal/serverlog (TestTimingSummaryReadsCurrentFile).
func TestAdminTimingWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	page := read("admin.html")
	for _, want := range []string{
		`timing.className = "card"; timing.id = "timingCard";`,
		`if (page() === "overview") { renderOverview(); loadTiming(); }`,
		`TIMING = await j("/admin/api/timing");`,
		`function renderTiming() {`,
		// Flicker fix: render from the cache on the poll rebuild, and
		// skip the DOM update when the aggregates are unchanged.
		`if (TIMING) renderTimingInto(timing);`,
		`function renderTimingInto(card) {`,
		`const key = JSON.stringify(TIMING);`,
		`if (key === lastTimingKey) return;`,
		`TIMING.queue_wait_ms`, `TIMING.first_delta_ms`, `TIMING.model_ms`,
		`TIMING.prefill_ms`, `TIMING.decode_ms`, `TIMING.tok_per_sec`,
		`TIMING.store_ms`, `TIMING.kv_hit_rate`, `TIMING.kv_restore_ms`,
		`TIMING.recent.map(r =>`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("admin.html missing the Overview timing wiring: %s", want)
		}
	}
}

// TestStreamRetryWiring pins the auto-retry for a DEAD turn stream (the
// ERR_QUIC_PROTOCOL_ERROR class — the network kills the connection, not
// the turn; the turn keeps running server-side and is persisted): when a
// stream dies mid-turn and the user is still viewing the conversation, the
// send path (both the read-error and the clean-EOF-without-done shapes)
// re-enters attachInflightTurn (snapshot + live tail), and the re-attach
// pump itself retries once (the depth) before the interrupted-mark
// fallback. The fallbacks stay: a 409 (the turn ended meanwhile) or a
// blip falls through to the interrupted-mark + the sync pull's self-heal.
func TestStreamRetryWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := b.Bytes()
	for _, want := range []string{
		// The attach is now awaitable-with-a-verdict + bounded-retry:
		`async function attachInflightTurn(id, depth) {`,
		`async function pumpInflightTurn(id, ac, resp, depth) {`,
		// The pump's bounded re-attach (once — depth < 1):
		`if (depth < 1 && convID === id) {`,
		`if (await attachInflightTurn(id, depth + 1)) return;`,
		// The send path's retry on BOTH dead-stream shapes (the read
		// error and the clean EOF without a terminal event):
		`reopened = await attachInflightTurn(sid);`,
		`reopened2 = await attachInflightTurn(sid2);`,
		// The THINKING-PHASE attach: the snapshot event ALWAYS comes
		// first on an attach (the server sends it even for an empty
		// bubble — the thinking phase), and applyTurnSnapshot starts
		// the animated "Thinking..." placeholder off it: it retires
		// the trailing untagged assistant rows (the dead local
		// stream's remnant(s) on a re-attach after a drop) and starts
		// fresh — a second live row never exists.
		`if (k.getAttribute("data-seq")) break; // a settled row: the run ends`,
		`if (!k.classList.contains("msg-assistant")) break;`,
		// The fallback-path cleanup: no recorded owner → clean + re-enable.
		`if (streamAborts[id] === ac || !streamAborts[id]) {`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the stream retry wiring: %s", want)
		}
	}
	// The OLD client-side compensation is GONE: the attach no longer
	// seeds a speculative placeholder (the always-sent snapshot is the
	// handshake — the row is created off the EVENT, not guessed at
	// attach time), and the empty-snapshot early-return is gone (the
	// empty snapshot IS the thinking-phase case).
	for _, gone := range []string{
		"streamAsst = startAssistantMsg(); // the attach's thinking-phase placeholder",
		"if (!p.reasoning && !p.text) return",
	} {
		if bytes.Contains(page, []byte(gone)) {
			t.Errorf("index.html still carries the old attach compensation: %s", gone)
		}
	}
}

// TestCompactionDedupeWiring pins the duplicate-compaction-marker fix: the
// done event carries the summary row's seq, the client tags the settled
// marker with it at event time, and the sync pull adopts an untagged marker
// instead of rendering the summary row a second time (the "duplicate
// message around compaction" report — the marker had no data-seq, so the
// post-turn sync re-rendered the stored summary row beside the live one).
// Since the row-identity architecture the marker's seq comes
// ONLY from the event (or the pull's adoption) — the done-time positional
// tagger is gone, and this test pins its absence so the skip-class
// regression cannot sneak back.
func TestCompactionDedupeWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := b.Bytes()
	for _, want := range []string{
		// The done handler passes the seq through (event-time tagging).
		`settleCompactionRow(p.from, p.to, p.summary, p.seq);`,
		// settleCompactionRow takes the seq and tags the settled marker
		// (the flow/vault pattern: seq at event time).
		`function settleCompactionRow(from, to, contextText, seq) {`,
		`if (seq && !row.getAttribute("data-seq")) row.setAttribute("data-seq", String(seq));`,
		// A settled marker already on screen (history rendered the summary
		// row mid-compaction) is settled IN PLACE, not duplicated.
		`if (ex && ex.classList.contains("msg-compaction") && !ex.classList.contains("compacting")) existing = ex;`,
		// The sync pull's adoption branch: an untagged marker is TAGGED,
		// not re-rendered.
		`if (m.role === "summary") {`,
		`if (hit) { hit.setAttribute("data-seq", String(m.seq)); return; }`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the compaction dedupe wiring: %s", want)
		}
	}
	// The done-time positional tagger is GONE (the row-identity
	// architecture): markers learn their seq at event time (above) or by
	// the pull's adoption — there is no positional re-mapping left that
	// could skip an already-tagged or mid-stream marker.
	if bytes.Contains(page, []byte("syncTagOwnTurn")) {
		t.Errorf("index.html still carries the positional tagger syncTagOwnTurn — the row-identity architecture removed it (markers tag at event time + the pull's adoption)")
	}
}

// TestMarkdownNodeTests runs the parser suite (markdown_test.js — block
// cut points, settle-then-render consistency, and the inline marker
// branches against a minimal fake DOM) under node, so the streaming
// renderer's core is gated like the inline UI scripts. Skipped where node
// is unavailable.
func TestMarkdownNodeTests(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}
	out, err := exec.Command(node, "markdown_test.js").CombinedOutput()
	if err != nil {
		t.Fatalf("markdown_test.js: %v\n%s", err, out)
	}
	if !bytes.Contains(out, []byte("ALL PASS")) {
		t.Fatalf("markdown_test.js:\n%s", out)
	}
}

// checkInlineJSValid syntax-checks every inline <script> block of an embedded
// page with `node --check`. Skipped where node is unavailable.
func checkInlineJSValid(t *testing.T, pageName string) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	f, err := FS.Open("static/" + pageName)
	if err != nil {
		t.Fatalf("open %s: %v", pageName, err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read %s: %v", pageName, err)
	}
	page := b.String()

	// Inline script bodies: <script> … </script> (the src= scripts are
	// external files and match "<script src=", not "<script>").
	var bodies []string
	for i := 0; ; {
		s := strings.Index(page[i:], "<script>")
		if s < 0 {
			break
		}
		s += i
		e := strings.Index(page[s:], "</script>")
		if e < 0 {
			break
		}
		bodies = append(bodies, page[s+len("<script>"):s+e])
		i = s + e
	}
	if len(bodies) == 0 {
		t.Fatal("no inline script blocks found in " + pageName)
	}
	for i, body := range bodies {
		tmp := filepath.Join(t.TempDir(), "inline.js")
		if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
			t.Fatalf("write temp script: %v", err)
		}
		out, err := exec.Command("node", "--check", tmp).CombinedOutput()
		if err != nil {
			t.Errorf("%s: inline script %d failed node --check: %v\n%s", pageName, i, err, out)
		} else {
			t.Logf("%s: inline script %d: OK", pageName, i)
		}
	}
}

// TestPwaPushWiring — the web-push (stage 2) wiring is pinned to the
// embedded bytes: the SW's push + click handlers (with the visibility
// gate), the client's subscription/auto-subscribe/deep-link paths, and
// the admin keygen endpoint.
func TestPwaPushWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		// Line endings are not part of the wiring these tests pin: a
		// windows checkout (autocrlf) materializes the embedded asset as
		// CRLF while git stores it LF.
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	sw := read("sw.js")
	for _, want := range []string{
		`self.addEventListener("push"`,
		`self.addEventListener("notificationclick"`,
		`visibilityState === "visible"`, // the double-notify gate
		`e.data.json()`,                 // the UA-decrypted payload
		`"/?conv="`,                     // the deep-link data
		// The background subscription lifecycle: the OS rotates the
		// device's endpoint (FCM token refresh) and fires
		// pushsubscriptionchange ONCE — with the app usually closed.
		// Without this handler a rotated device is pruned by the server
		// and never re-registers (the phone loses push permanently).
		`self.addEventListener("pushsubscriptionchange"`,
		`bevin-push-off`, // the intent gate: a manual disable is never re-enabled
	} {
		if !bytes.Contains(sw, []byte(want)) {
			t.Errorf("sw.js missing the push wiring: %s", want)
		}
	}
	page := read("index.html")
	for _, want := range []string{
		`/api/push/status`,
		`/api/push/subscribe`,
		`maybeAutoSubscribe()`,
		`bevin-push-auto`,
		`get("conv")`,
		`applicationServerKey`,
		`pushStatus`,
		// The launch self-heal (the pruned-row repair — the server's
		// row list is the fan-out's gate) + the page-side rotation
		// watch + the intent marker the manual Disable sets.
		`startPushLifecycle()`,
		`reassertPushSub`,
		`pushsubscriptionchange`,
		`bevin-push-off`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the push wiring: %s", want)
		}
	}
	admin := read("admin.html")
	for _, want := range []string{`/admin/api/push/keys`, `Generate VAPID keys`} {
		if !bytes.Contains(admin, []byte(want)) {
			t.Errorf("admin.html missing the push wiring: %s", want)
		}
	}
}

// TestForensicsWiring pins the audit forensics view's wiring: the page section, the showPage case, the
// raw endpoint fetch, the deep link, the chat affordance, and the
// NON-INTERACTIVITY pin (the view's section carries no inputs — a
// security property: a view of the record, not a control surface).
func TestForensicsWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		// Line endings are not part of the wiring these tests pin: a
		// windows checkout (autocrlf) materializes the embedded asset as
		// CRLF while git stores it LF.
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	page := read("index.html")
	for _, want := range []string{
		`id="forensicsPage"`,
		`id="forensicsLog"`,
		`$("forensicsPage").style.display = name === "forensics"`,
		`function openForensics(convId, seq)`,
		`function loadForensics(convId, focusSeq)`,
		`fetch("/api/conversations/" + convId + "/raw")`,
		`.get("forensics")`,
		// The inspect interface (2026-12-08): the forensics view is the
		// security page's inspect surface — the conversation summary strip
		// (workspace/model/effort/egress counts), the per-carrier tool-call
		// rows (every call + result, incl. the in-flight), and the back
		// button returning to the security page.
		`id="forensicsSummary"`,
		`Back to Security`,
		`/api/audit/egress?conversation=`,
		`fr-toolcall`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the forensics wiring: %s", want)
		}
	}
	// The button is GONE from the chat composer: the inspect entry is the
	// security page's conversation list (the forensics view is zone 3 of
	// the audit page, not a chat affordance). Negative pin: no trace of
	// the old button in the page.
	for _, gone := range []string{`forensics-btn`, `forensicsBtnEl`} {
		if bytes.Contains(page, []byte(gone)) {
			t.Errorf("index.html still carries the chat's forensics button wiring: %s", gone)
		}
	}
	// The non-interactivity pin: the forensics PAGE SECTION carries no
	// inputs. The back button is navigation (allowed) — inputs are not.
	start := bytes.Index(page, []byte(`id="forensicsPage"`))
	if start < 0 {
		t.Fatal("index.html missing the forensicsPage section")
	}
	rest := page[start:]
	end := bytes.Index(rest, []byte("</section>"))
	if end < 0 {
		t.Fatal("the forensicsPage section has no closing tag")
	}
	section := rest[:end]
	for _, forbidden := range []string{"<input", "<textarea", "<select"} {
		if bytes.Contains(section, []byte(forbidden)) {
			t.Errorf("the forensics page section contains %s (the non-interactivity pin)", forbidden)
		}
	}
	css := read("app.css")
	for _, want := range []string{".forensics-row", ".fr-chip", ".fr-pre", ".fr-focus"} {
		if !bytes.Contains(css, []byte(want)) {
			t.Errorf("app.css missing the forensics style: %s", want)
		}
	}
}

// TestAuditPageWiring pins the audit page's wiring: the rail entry, the page section, the zone 1
// filters, the egress endpoint fetch, the DECLARED label (the kind is
// load-bearing), the row-to-forensics click-through, and the zone 2
// review rendering (the marked-opinion meta line + the report
// endpoint + the evidence link).
func TestAuditPageWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := b.Bytes()
	read := func(name string) []byte {
		t.Helper()
		ff, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer ff.Close()
		var bb bytes.Buffer
		if _, err := io.Copy(&bb, ff); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return bb.Bytes()
	}
	for _, want := range []string{
		`id="auditBtn"`,
		`id="auditPage"`,
		`id="auditLaneSel"`,
		`id="auditKindSel"`,
		`id="auditWindowSel"`,
		`function loadAuditPage()`,
		`function loadAuditEgress()`,
		`/api/audit/egress`,
		`"DECLARED"`,
		`openForensics(ev.conv_id, null)`,
		`$("auditPage").style.display = name === "audit"`,
		// Zone 2 (step 5): the review's report + its marked-opinion
		// framing (advisory, never a verdict) + the evidence link.
		`id="auditReviewZone"`,
		`function loadAuditReview()`,
		`/api/audit/review`,
		"AI review — advisory, verify before acting",
		`openForensics(rev.conv_id, null)`,
		// Zone 2 actions (step 6): the findings' target tags → the
		// EXISTING endpoints (no new write API), destructive ones
		// through the confirm dialog.
		`/\[(skill|job|vault|conv):([^\]]+)\]/g`,
		`/api/skills?name=`,
		`/pause", { method: "POST" }`,
		`/api/vault/`,
		`JSON.stringify({ archived: true })`,
		`confirmDialog({ title: label`,
		`audit-review-action`,
		// The conversations zone (2026-12-08): the list of conversations
		// to inspect — a row per chat, a click opens the forensics view
		// (the raw forensics button moved here out of the chat composer).
		`id="auditConvZone"`,
		`id="auditConvList"`,
		`function loadAuditConversations()`,
		// The egress trail's rework (2026-12-09): the trail lives in
		// its own scrollable surface (the unbounded list made the whole
		// page a massive scrolling list), and CONSECUTIVE identical
		// events (lane+kind+host+detail) fold into one row with the ×N
		// count — expandable into the per-event sub-list, each entry
		// with its own timestamp + its own conversation reference (the
		// entry's click stops propagation so it does not also collapse
		// the group).
		`function buildEgressRow(ev)`,
		`function egressEventKey(ev)`,
		`function buildEgressGroup(evts)`,
		`"\u00d7" + evts.length`,
		`aer-sublist`,
		`e.stopPropagation(); // don't toggle the group`,
		`"click to expand"`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the audit page wiring: %s", want)
		}
	}
	// The scrollable surface (app.css): the trail's own contained
	// scroll area — the same pattern as the review's markdown block —
	// plus the dedupe group's count chip + sub-list styles.
	for _, want := range []string{
		`max-height: 60vh; overflow-y: auto;`,
		`.aer-count {`,
		`.aer-sublist {`,
		`.aer-sub {`,
	} {
		if !bytes.Contains(read("app.css"), []byte(want)) {
			t.Errorf("app.css missing the egress surface style: %s", want)
		}
	}
	// The vault's RECENT-USE list is GONE (the user: superseded by
	// this page's egress trail — the vault lane rows carry the
	// substitutions): the section, the fetch, the renderer, the
	// styles. The server-side access record + endpoint stay (the
	// record is the server's audit data, not the page's list).
	for _, gone := range []string{`vaultAccess`, `renderVaultAccess`, `/api/vault/access`, `Recent use`} {
		if bytes.Contains(page, []byte(gone)) {
			t.Errorf("index.html still carries the vault's recent-use list: %s", gone)
		}
	}
	if bytes.Contains(read("brand.css"), []byte(`vault-access-list`)) {
		t.Error("brand.css still carries the vault-access list style")
	}
}

// TestWorkspacePageWiring pins the master-detail workspace browser
// (the rework — the user found the old single-page layout
// confusing: the workspace list and the selected workspace's contents
// sat on one page with no clear relationship, and uploading to a
// subfolder meant TYPING a path next to the Upload button). The new
// shape: the left pane is the list, the right pane is the selected
// workspace's navigable file browser (breadcrumb + clickable folders +
// per-folder filter), the upload destination is the folder you are in
// (button label + drag-drop, NO path field), "New folder" creates the
// folders you navigate, and nothing is auto-selected (the "pick a
// workspace" empty state).
func TestWorkspacePageWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		// Line endings are not part of the wiring these tests pin: a
		// windows checkout (autocrlf) materializes the embedded asset as
		// CRLF while git stores it LF.
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	page := read("index.html")
	for _, want := range []string{
		// The master-detail container + the two panes.
		`id="wsSplit"`,
		`class="ws-pane ws-pane-list"`,
		`class="ws-pane ws-pane-detail" id="wsDetailPane"`,
		// The no-auto-select empty state (decision: "pick a workspace").
		`id="wsEmpty"`,
		`Pick a workspace from the list to see and manage its files.`,
		`syncWsDetailVisibility();`,
		`$("wsSplit").classList.toggle("detail-open", !!ws.current);`,
		// "New workspace" stays a button; the create form lives in a
		// MODAL (the user: the inline form cluttered the list pane —
		// the form belongs in a modal; the app's modal language:
		// overlay + card, Escape / overlay-click cancel, the error
		// reads in the modal).
		`id="wsNewBtn"`,
		`id="wsCreateModal"`,
		`role="dialog" aria-modal="true"`,
		`id="wsCreateCancelBtn"`,
		`id="wsCreateErr"`,
		`function openWsCreateModal()`,
		`$("wsNewBtn").addEventListener("click", openWsCreateModal);`,
		`if (e.key === "Escape" && !$("wsCreateModal").hidden) closeWsCreateModal();`,
		`$("wsCreateModal").addEventListener("click", function (e) {`,
		// The breadcrumb (the permanent "where am I").
		`id="wsBreadcrumb"`,
		`renderWsBreadcrumb()`,
		// Navigable folders: the tree is derived client-side from the
		// server's flat recursive list (no server change for browsing).
		`function wsDirEntries()`,
		`function wsOpenDir(path)`,
		// The per-folder filter (decision: filter the current directory).
		`Filter this folder`,
		// Upload to HERE: the button names its destination, the file
		// input is multi, and drag-drop lands in the current folder.
		`"Upload to "`,
		`id="wsUploadFile" multiple hidden`,
		`uploadWsFiles(Array.prototype.slice.call(this.files || []))`,
		// the chunked session: the init body carries the file's name,
		// the WORKSPACE folder root (not the cwd — the model sees a
		// root-scoped path and the server validates the same way), and
		// its size; the parts + finalize ride the session's path query.
		`body: JSON.stringify({ name: f.name, path: ws.dir, size: f.size })`,
		`wsFilesEl.addEventListener("drop"`,
		// New folder (decision: ship it now) — the small server
		// endpoint the row posts to.
		`id="wsNewFolderBtn"`,
		`"/folders", {`,
		// Folder DELETE (the user: "the workspace browser needs a way
		// to delete a folder"): the × on folder rows stops propagation
		// (the row's own click descends into the folder) and runs the
		// same dir-aware deleteWsFile the files use (the confirm
		// names the contents; deleting the folder you're in walks up).
		`Delete ' + wsEsc(f.name) + ' and everything in it`,
		"e.stopPropagation();\n          deleteWsFile(f.path);",
		// The mobile back button (app.css shows it only at the narrow
		// breakpoint).
		`id="wsBackBtn"`,
		`$("wsBackBtn").addEventListener("click", closeWorkspace);`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the workspace browser wiring: %s", want)
		}
	}
	// THE regression pin: the old "Subfolder (e.g. docs)" text field —
	// the way to upload to a specific directory that the user reported
	// as confusing — must be GONE (the destination is the folder you
	// are in).
	if bytes.Contains(page, []byte(`wsUploadPath`)) {
		t.Error("index.html still carries the wsUploadPath field — the upload destination must be the current folder, not a typed path")
	}
	// The client-side tree + upload-to-here logic must be real (not
	// dead strings): the folder click handler descends, and the
	// breadcrumb's destination label comes from ws.dir.
	if !bytes.Contains(page, []byte(`row.addEventListener("click", function () { wsOpenDir(f.path); });`)) {
		t.Error("index.html missing the folder-row click-to-descend handler")
	}
	// app.css: the two-pane grid + the mobile list/detail swap.
	css := read("app.css")
	for _, want := range []string{
		`.ws-split {`,
		`grid-template-columns: 260px minmax(0, 1fr);`,
		`.ws-crumb.current`,
		`.ws-files.dropping`,
		`.ws-split.detail-open .ws-pane-list { display: none; }`,
		// The list reads as a LIST (the user: the stack of cards
		// didn't): one bordered container, hairline row dividers,
		// active row = the accent left-bar.
		`border-bottom: 1px solid var(--border);`,
		`border-left-color: var(--accent);`,
		// The modal's [hidden] override:.confirm-overlay sets
		// display:flex, which beats the UA's [hidden] rule (author
		// over UA) — without this explicit override the modal would
		// never actually hide.
		`#wsCreateModal[hidden] { display: none; }`,
	} {
		if !bytes.Contains(css, []byte(want)) {
			t.Errorf("app.css missing the workspace browser styling: %s", want)
		}
	}
}

// TestChatListBusyLock pins the chat-pane lock for in-flight list ops
// (the user: "archiving and deleting chats both seem to take a second,
// so while they're active, input to the chat list pane should be
// blocked so the user doesn't accidentally trigger a bunch of
// operations"). The shape: a JS convListLocked flag (the same-frame
// guard — CSS only takes effect on the next paint) + the.panel-busy
// class on #panel, which app.css renders inert AND dimmed (the dim is
// the "wait a second" feedback) with the panel head kept live. The
// lock must wrap the slow ops: archive, restore, and delete — and be
// RELEASED on every exit path (success AND the error catches), or one
// failed op wedges the pane forever.
func TestChatListBusyLock(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		// Line endings are not part of the wiring these tests pin: a
		// windows checkout (autocrlf) materializes the embedded asset as
		// CRLF while git stores it LF.
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	page := read("index.html")
	for _, want := range []string{
		// The flag + the class toggle.
		"var convListLocked = false;",
		`$("panel").classList.toggle("panel-busy", on);`,
		// The archive (active rows' ×) locks, guards, and releases on
		// every path (patchConv resolves true/false — its.then always
		// fires, so the unlock is unconditional there).
		"if (convListLocked) return; // an op is already in flight",
		`patchConv(c.id, { archived: true }).then(function (ok) {
            setConvListLocked(false);`,
		// The restore (archived rows' ↩) — same wrap.
		`patchConv(c.id, { archived: false }).then(function (ok) {
            setConvListLocked(false);`,
		// The delete: the lock starts BEFORE the fetch, releases after
		// the re-render on success…
		"return refreshHistory().then(function () { setConvListLocked(false); });",
		// …and on the error path (a failed op must not wedge the pane).
		"}).catch(function (err) {\n        setConvListLocked(false);\n        alert(\"Could not delete: \" + err.message);",
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the chat list busy-lock wiring: %s", want)
		}
	}
	css := read("app.css")
	for _, want := range []string{
		`#panel.panel-busy .panel-newchat,`,
		`#panel.panel-busy .panel-search,`,
		`#panel.panel-busy .panel-scroll {`,
		"pointer-events: none; opacity: 0.55;",
	} {
		if !bytes.Contains(css, []byte(want)) {
			t.Errorf("app.css missing the panel-busy lock styling: %s", want)
		}
	}
}

// TestStreamDropRepairWiring pins the hanging-message fix: a stream that
// dies in the THINKING phase (before any content delta reaches the tab)
// used to leave the row half-alive — the last trace + the animated
// "Thinking…" placeholder, no interrupted-mark, and the sync pull only
// TAGGED the row (tagging alone leaves the bubble empty or mid-think).
// The fix: the dead-stream fallback marks the thinking-only drop like a
// mid-reply drop (the shared markStreamInterrupted), and the sync pull's
// adoption re-renders the persisted full reply into the dead live remnant
// — the dropped message eventually looks complete, the reloaded-history
// look (full text, collapsed thinking block, retired stats).
func TestStreamDropRepairWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := b.Bytes()
	for _, want := range []string{
		// ONE interrupted-mark for both dead-stream fallbacks (the
		// send path and the re-attach pump) — the thinking-only drop
		// is marked too, not only the mid-reply drop (t0).
		`function markStreamInterrupted() {`,
		`markStreamInterrupted();`,
		// The thinking-only drop (t0 = 0) estimates from the trace —
		// the same 4-chars/token basis as liveStats.
		`Math.round(streamReasoning.length / 4)`,
		// The animated placeholder is a lie once the stream is dead:
		// paint retires it when content lands; a thinking-only drop
		// never paints, so retire it here.
		`var th = streamAsst.bubble.querySelector(".thinking");`,
		// The sync pull's adoption re-renders the persisted reply INTO
		// the dead live remnant — every adopt path (exact, prefix,
		// positional) goes through it; tagging alone left the "hanging
		// message".
		`function adoptReplyRow(ael, m) {`,
		`adoptReplyRow(ael, m); adoptedEl = ael; adopted = true; break;`,
		`adoptReplyRow(lastUntagged, m);`,
		// The dead stream's "⚠ network error" note carries a back-link to
		// the stream's row and RETIRES when the turn heals — a note beside
		// a complete reply contradicts itself.
		`function addErrorMsg(text, streamRow) {`,
		`if (streamRow) streamRow._streamErrEl = m;`,
		`function retireStreamErr(row) {`,
		`try { addErrorMsg("\u26a0 " + err.message, streamAsst && streamAsst.m); } catch (e) {}`,
		`retireStreamErr(adoptedEl);`,
		`retireStreamErr(seqEx);`,
		// The remnant prune drops only the EMPTY untagged rows — a
		// multi-batch turn's settled carriers are untagged WITH content
		// (the done payload tags only the final bubble, the tool chips
		// tag at render) and must survive the post-turn sync.
		`function rowHasSettledContent(oe) {`,
		`if (rowHasSettledContent(oe)) continue; // a carrier, not a remnant`,
		// The row-structure rework (the server owns the transcript
		// structure, event-time seq): the "assistant" event tags a
		// mid-turn row at persist, "reply_start" starts the next reply
		// row (a tool-less reply has no other boundary signal), and the
		// delivery's nudge runs the pull BEFORE the queue re-render (the
		// in-place swap needs the row's queued row on screen).
		`} else if (evt === "assistant") {`,
		`} else if (evt === "reply_start") {`,
		`function findQueuedRowFor(m) {`,
		`function retireQueuedEl(el) {`,
		`view.pullNewUserRows().then(function () { view.renderQueuedRows(); });`,
		// The thinking block syncs to the persisted trace — COLLAPSED
		// (the row is done, not thinking) — the history-row look.
		`det.open = false;`,
		// Sibling dead remnants of the same turn (a re-attach after the
		// drop rendered a second live bubble) are removed — the adopted
		// row is the record.
		`if (orphanEls === null) orphanEls = Array.prototype.slice.call(log.querySelectorAll(".msg.msg-assistant"));`,
		// The hang's SECOND form: the re-attach SUCCEEDED (this tab saw
		// the done live, the reply is already on screen) but the
		// original send bubble still hangs untagged below the user row.
		// The "already on screen" early-return must prune it too —
		// without that the user keeps a permanent "Thinking…" row above
		// the complete reply.
		`var seqList = seqEls[String(m.seq)];`,
		`return; // already on screen`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the stream-drop repair wiring: %s", want)
		}
	}
}

// TestQueueSelfHealWiring pins the queue state's self-heal contract:
// a queued chip commits when its delivery nudge arrives in-stream or
// when doSync's user-row swap finds the queue's first item — but the
// nudge can be LOST (a channel blip while the turn ran) and the
// turn-end doSync can be GATED (the user scrolled up), and when both
// happen nothing else touches the queue: the chip survives until a
// conversation reopen (the old code's only other self-heal). The
// contract: (1) every stream end (the sendChat / pumpInflightTurn
// finallys) re-renders the queue from the server — the no-arg form
// PULLS the queue state, so a committed row (gone from the queue
// server-side) drops its chip even when its nudge never arrived;
// ungated, no at-bottom check. (2) the event channel is
// liveness-watched: the server's named "ping" (every 20 s) is the
// heartbeat a dead WebSocket cannot fake — it fires no event — and
// silence beyond nudgeLivenessMs, or a reconnect's onopen, runs the
// full catch-up (the conversation list + each open view's rows and
// queue re-pull).
func TestQueueSelfHealWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return b.Bytes()
	}
	page := read("index.html")
	for _, want := range []string{
		// The liveness constant (window-overridable for the tests).
		`var nudgeLivenessMs = 55000; // silence before the channel is stale`,
		// The catch-up helper and its two entry points: the
		// watchdog's stale tick and the reconnect's onopen.
		`function channelCatchUp() {`,
		`if (Date.now() - nudgeLastAt > nudgeLivenessMs) channelCatchUp();`,
		`es.onopen = function () { channelCatchUp(); };`,
		// The named ping IS the heartbeat: re-arming on it is what
		// makes a silent channel death detectable at all.
		`es.addEventListener("ping", function () { nudgeLastAt = Date.now(); });`,
		// The turn-boundary queue re-render: the no-arg form (it pulls
		// the queue state), ungated in BOTH stream ends — the send
		// path and the re-attach pump.
		`if (convID === streamConvID) renderQueuedRows();`,
		`if (convID === id) renderQueuedRows();`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the queue self-heal wiring: %s", want)
		}
	}
}

// TestQueueDupWiring pins the sent-row double-render contract (the
// reported bug: the sent user message appears TWICE — two identical
// settled rows a second apart — when the model selector is opened;
// the selector is a timing red herring, the user is clicking it while
// waiting at turn start). The delivery "queue" nudge (event channel)
// and the "user" stream event (the turn's socket) tag the optimistic
// row at different instants, and the nudge's pull takes its onScreen
// snapshot when it is processed — a snapshot that can PREDATE the
// tag: the pull's .then then runs after the tag, the untagged-row
// adoption is skipped, the stale snapshot misses the row, and the
// persisted row renders a second time. doSync's seqEx dedupe finds
// the first tagged row and stops — no same-seq twin pruning — so the
// pair persists. The contract: (1) pullNewUserRows re-checks the
// LIVE log for the row's seq before rendering it (the snapshot is a
// fast path, the live log is the truth); (2) solidifyQueuedRow
// creates the .when the chip never had — a swapped-in delivered row
// shows its persisted time the way a fresh load would render it;
// (3) doSync prunes the same-seq twins of an on-screen user row —
// the self-heal that repairs a pair an older build already stuck.
func TestQueueDupWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return b.Bytes()
	}
	page := read("index.html")
	for _, want := range []string{
		// The pull's live re-check (the race fix itself).
		`if (chatLog.querySelector('[data-seq="' + m.seq + '"]')) return;`,
		// Delivery retires the strip row; the log row renders fresh by
		// seq (no in-place promotion of the queued row).
		`var stripEl = findQueuedRowFor(m);`,
		`function retireQueuedEl(el) {`,
		// doSync's same-seq user-row prune (the self-heal).
		`// FIRST row carrying the seq is the record, its same-seq`,
		`for (var ti = 0; ti < seqList.length; ti++) {`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the queue-dup wiring: %s", want)
		}
	}
}

// TestRowIdentityWiring pins the row-identity contract: the client
// generates a token (pid) at send, the optimistic row is born with
// data-pid=token, the POST carries client_token, and every binder
// (the "user" stream event, the in-stream pull, the sync) adopts by
// token BEFORE the positional fallback. A send whose "user" event
// never arrives (a flaky network) becomes UNCONFIRMED — a visible
// "sending…"/"send failed" chip with a ✕ that removes the row and
// deletes the queued row by token (DELETE /queue/token/{token}).
func TestRowIdentityWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return b.Bytes()
	}
	page := read("index.html")
	for _, want := range []string{
		// The optimistic row's identity (the send's data-pid).
		`if (pid) m.setAttribute("data-pid", pid);`,
		// The send's token generation + the POST body.
		`var sendToken = (window.crypto && crypto.randomUUID)`,
		`var payload = { message: baseText, client_token: sendToken };`,
		// The "user" stream event's token-first binding (the positional
		// lastUserRow is the fallback for a token-less server).
		`if (p.client_token) uRow = chatLog.querySelector('[data-pid="' + p.client_token + '"]');`,
		// The in-stream pull's token adoption (before the positional).
		`var pidRow = m.client_token ? chatLog.querySelector('[data-pid="' + m.client_token + '"]') : null;`,
		// The sync's token adoption (before the positional).
		`var pidRow2 = m.client_token ? log.querySelector('[data-pid="' + m.client_token + '"]') : null;`,
		// The UNCONFIRMED state (the flaky-network feedback) and its
		// undo (a late confirmation strips the stale chip).
		`function markUnconfirmed(row, token, failed) {`,
		`function clearUnconfirmed(row) {`,
		`clearUnconfirmed(uRow); // a late confirmation undoes the "send failed" mark`,
		`if (unconfRow.isConnected && !unconfRow.getAttribute("data-seq")) markUnconfirmed(unconfRow, sendToken, false);`,
		`markUnconfirmed(optimisticRow, sendToken, true);`,
		// The ✕'s server-side remove (best-effort, by token).
		`fetch("/api/conversations/" + convID + "/queue/token/" + encodeURIComponent(token), { method: "DELETE" })`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the row-identity wiring: %s", want)
		}
	}
	css := read("app.css")
	for _, want := range []string{".unconf-chip {", ".unconf-x {"} {
		if !bytes.Contains(css, []byte(want)) {
			t.Errorf("app.css missing the unconfirmed-state styles: %s", want)
		}
	}
}

// TestSkillsPopoverWiring pins the loaded-skills info popover: the
// context bar's info icon (right of the context usage bar) opens a
// popover listing the conversation's ACTIVE SKILL SET (name + one-line
// description + tier) — the data the server resolves with the
// conversation meta (the same per-key resolution the model's active
// skill block uses; unresolvable keys pruned). The button is disabled
// until a conversation's meta has loaded (new chat / vanished
// conversation reset it); the popover closes on outside click /
// Escape. The rows also refresh LIVE: every "usage" stream event
// carries the server's per-model-call resolution of the set (the bar's
// own carrier), so a mid-turn skill_load / skill_unload / set_workspace
// shows on the next call's event — the render is an in-place rebuild
// (an open popover stays open) with a JSON-signature guard against
// identical per-call churn (it would reset the scroll in an open
// popover). Each row is a real button: clicking it opens the
// skill-viewer modal (the skills page's "View" target) — the rows
// carry name + scope only, so the content is fetched on click from
// the skills page's own sources (name + workspace match for
// workspace-local skills). The open box is viewport-clamped on every
// open (in the thread pane the wrap sits close to the screen's right
// edge and the 22rem width used to run off-screen). The thread pane
// is a clone of the chat card, so every binding is by CLASS (per
// instance), never by id — the pins below are the class-based
// bindings.
func TestSkillsPopoverWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		// Line endings are not part of the wiring these tests pin: a
		// windows checkout (autocrlf) materializes the embedded asset as
		// CRLF while git stores it LF.
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	page := read("index.html")
	for _, want := range []string{
		// The markup: the wrap + the info icon button + the hidden
		// popover, a sibling right of the ctx usage bar.
		`class="skills-pop-wrap"`,
		`class="icon-btn skills-btn" type="button" disabled aria-haspopup="true"`,
		`aria-label="Loaded skills"`,
		`class="skills-popover" hidden`,
		// The per-instance bindings (the thread pane clone has no ids —
		// these are classes).
		`var skillsBtnEl = root.querySelector(".skills-btn");`,
		`var skillsPopEl = root.querySelector(".skills-popover");`,
		// The render + lifecycle functions.
		`function openSkillsPop()`,
		`function closeSkillsPop()`,
		`function resetSkillsPop()`,
		`function renderSkillsPop(skills)`,
		`head.textContent = n ? ("Loaded skills (" + n + ")") : "Loaded skills";`,
		`empty.textContent = "No skills loaded for this conversation.";`,
		// The click toggle (the stopPropagation keeps the document-level
		// outside-click handler from closing it in the same event).
		`skillsBtnEl.addEventListener("click", function (e) {`,
		`e.stopPropagation(); // the document handler below must not close it`,
		`document.addEventListener("keydown", function (e) {`,
		`if (e.key === "Escape") closeSkillsPop();`,
		// The data: the server's resolved set with the conversation meta.
		`renderSkillsPop(j.context.skills || []);`,
		// The live update: the set rides the "usage" stream event (the
		// bar's own carrier — the server resolves it per model call),
		// and a missing field keeps the last good rows.
		`if (Array.isArray(p.skills)) renderSkillsPop(p.skills);`,
		`var skillsPopSig = null; // JSON of the last rendered set (per view instance)`,
		// The in-place rebuild + the signature guard (identical per-call
		// sets skip the DOM churn); the reset clears the sig so a new
		// conversation with the same set still renders.
		`var sig = JSON.stringify(skills || []);`,
		`if (sig === skillsPopSig) { skillsBtnEl.disabled = false; return; } // a sig hit means an earlier render enabled the button`,
		`skillsPopSig = sig;`,
		`skillsPopSig = null; // else a new conversation with the SAME set skips its render`,
		// The row click → the skill-viewer modal (the skills page's
		// "View" target): real buttons, the content fetched on click
		// (name + workspace match for workspace-local skills), the
		// popover closed only once the modal is up.
		`var row = document.createElement("button");`,
		`row.title = "View " + (s.name || "");`,
		`row.addEventListener("click", skillRowClick(s));`,
		`function skillRowClick(s) {`,
		`fetchSkillByScope(s.scope, s).then(function (full) {`,
		`if (!full) return; // the skill vanished since the popover rendered`,
		`function fetchSkillByScope(scope, s) {`,
		`if (list[i].name === s.name && list[i].workspace_id === s.workspace_id) return list[i];`,
		`var list = (scope === "harness" ? d.harness : d.skills) || [];`,
		// The viewport clamp (the pane's off-screen fix): re-measured
		// per open, shifted left until it fits, height capped to the
		// space above.
		`skillsPopEl.style.left = "";`,
		`var overR = r.right - (window.innerWidth - 8);`,
		`if (dx !== 0) skillsPopEl.style.left = dx + "px";`,
		`skillsPopEl.style.maxHeight = Math.max(60, wrapTop - 12) + "px";`,
		// The lifecycle: new chat + vanished conversation disable the
		// icon; opening a conversation clears the previous list until
		// the meta load lands.
		`buildWorkspaceChip(); resetSkillsPop(); return;`,
		`buildWorkspaceChip();
          resetSkillsPop();`,
		`resetSkillsPop(); // the previous conversation's list is stale until the meta load lands`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the skills popover wiring: %s", want)
		}
	}
}

// TestWsPreviewWiring pins the workspace file previewer (the user's ask:
// the file browser opens supported formats in the NATIVE renderers —
// <img>/<video>/<audio> for media, <iframe> for pdf (the browser PDF
// viewer) and html (sandboxed, opaque origin) and markdown (the
// /files/preview endpoint renders the document server-side — goldmark,
// the approved static surface), <pre> for text, an honest no-preview
// note + download for the rest).
// Pinned: the modal markup, the classification/URL/body builders, the
// row affordance (the file's name is the preview target), the
// disposition switch (?inline=1 — attachment would download instead of
// render in the iframe), the render endpoint's URL, and the sandbox
// WITHOUT allow-same-origin.
func TestWsPreviewWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		// Line endings are not part of the wiring these tests pin: a
		// windows checkout (autocrlf) materializes the embedded asset as
		// CRLF while git stores it LF.
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	page := read("index.html")
	for _, want := range []string{
		// The modal (OUTSIDE #chatCard, like the image viewer).
		`id="wsPreviewModal"`,
		`id="wsPreviewName"`,
		`id="wsPreviewBody"`,
		`id="wsPreviewDownload"`,
		`id="wsPreviewClose"`,
		// The classification + URL + body builders.
		`function wsPreviewKind(name) {`,
		`function wsPreviewUrl(wsId, path, inline) {`,
		`function buildWsPreview(wsId, f, text, note) {`,
		`async function openWsPreview(f) {`,
		`function closeWsPreview() {`,
		// The native renderers (no hand-rolled media rendering).
		`v.setAttribute("controls", "");`,
		`au.setAttribute("controls", "");`,
		`hf.setAttribute("sandbox", "allow-scripts allow-popups");`,
		// markdown: an iframe on the render endpoint (the server-side
		// goldmark document) — no client-side markdown on this surface.
		`function wsPreviewRenderUrl(wsId, path) {`,
		`mf.src = wsPreviewRenderUrl(wsId, f.path);`,
		`pre.className = "ws-preview-pre";`,
		// The disposition switch: ?inline=1 (the preview's iframe kinds
		// render in place; the row's download anchor stays attachment).
		`url + "&inline=1"`,
		// The header download: the open file's bare attachment URL.
		`dl.href = wsPreviewUrl(wsId, f.path, false);`,
		`dl.hidden = false;`,
		// The row affordance: the name is the preview target.
		`row.className = "ws-file-row file";`,
		`pEl.title = "Preview " + f.name;`,
		`pEl.addEventListener("click", function () { openWsPreview(f); });`,
		// The 1MB text cap + the honest no-preview note.
		`var wsPreviewMaxTextBytes = 1024 * 1024;`,
		`"No built-in preview for " + f.name`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the ws preview wiring: %s", want)
		}
	}
	// The .btn pitfall: the Download anchor's author display rule
	// beats the UA [hidden] rule, so the explicit guard is what
	// makes the header download actually show and hide.
	css := read("app.css")
	if !bytes.Contains(css, []byte(`#wsPreviewDownload[hidden] { display: none; }`)) {
		t.Errorf("app.css missing the #wsPreviewDownload[hidden] guard")
	}
}

// TestWsFileRefLinksWiring pins the chat file-reference auto-links
// (the user's ask: a workspace file referenced in a reply becomes a
// link that opens the preview modal — no navigation to the file
// browser). Pinned: the candidate core + the render-time pass (the
// link is a SPAN — BevinMD's http(s)-only link contract stands and
// the stored text is never rewritten), the disk-verified resolution
// (the /files/resolve stat + the listing's unique-basename rule for
// bare names), the idempotent scan guard, the document-delegated
// click, the openWsPreviewAt entry (the modal works with the
// workspace panel closed), and the cache invalidation. The behavior
// is pinned in web/test/wsfileref.test.mjs (the pure candidate core
// + the live pass); the resolve endpoint itself is pinned in
// internal/server/workspace_resolve_test.go.
func TestWsFileRefLinksWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	page := read("index.html")
	for _, want := range []string{
		// The candidate core + the pass (the pure core's behavior is
		// pinned in web/test/wsfileref.test.mjs).
		`function wsFileRefCandidates(text) {`,
		`function wsFileRefLocate(bubble, start, len) {`,
		`function linkifyWsFileRefs(bubble, wsId) {`,
		`function wsRefInvalidate() {`,
		// The bare workspaces/<24-hex>/<rel> form (no data prefix)
		// is self-resolving, like the container paths.
		`/workspaces[\\\/][a-f0-9]{24}`,
		// The resolution: the stat endpoint for paths + the batched
		// /files/by-name lookup for bare names (a candidate that
		// misses stays plain text — a renamed/deleted file never 404s
		// behind a stale link).
		`/files/resolve?path=`,
		`/files/by-name`,
		`JSON.stringify({ names: names })`,
		// The link is a SPAN (not an <a>) — the settled DOM is scanned
		// once, and a BevinMD http link's text is never a candidate.
		`span.className = "ws-file-ref";`,
		`data-wsref-scanned`,
		`pa.closest("a")) continue;`,
		// The click: ONE document-delegated listener (the thread pane
		// clones the card — a per-element handler would not survive
		// the clone), opening the SAME preview modal via the
		// explicit-workspace entry (the file browser's rows keep
		// calling it with the open workspace).
		`openWsPreviewAt(span.getAttribute("data-wsid"), {`,
		`async function openWsPreviewAt(wsId, f) {`,
		`return openWsPreviewAt(ws.current, f);`,
		// The render hooks: the history render, the done event, the
		// sync adoption — and the cache invalidation.
		`linkifyWsFileRefs(a.bubble, currentWorkspaceID)`,
		`linkifyWsFileRefs(ab, currentWorkspaceID)`,
		`linkifyWsFileRefs(ss.asst.bubble, currentWorkspaceID)`,
		`wsRefInvalidate();`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the ws file-ref wiring: %s", want)
		}
	}
	// The three render hooks + the function declaration itself.
	if got := bytes.Count(page, []byte("linkifyWsFileRefs(")); got < 4 {
		t.Errorf("expected the 3 render hooks + the function, got %d linkifyWsFileRefs( occurrences", got)
	}
	// The link reads like the bubble's markdown links (the .md-bubble
	// a vocabulary in brand.css: the same color + underline).
	css := read("app.css")
	for _, want := range []string{
		`.ws-file-ref {`,
		`color: var(--brand-strong);`,
		`cursor: pointer;`,
		`text-decoration: underline;`,
	} {
		if !bytes.Contains(css, []byte(want)) {
			t.Errorf("app.css missing the ws file-ref styling: %s", want)
		}
	}
}

// TestNewChatWorkspaceChipWiring pins the new-chat reset of the
// workspace selector: a draft chat has no workspace pointer, so the
// chip must show "no workspace" — not the previous conversation's
// workspace (the reported bug: switching from a chat WITH a workspace
// to a new chat left the old workspace chip shown over the fresh
// draft). The reset mirrors loadConvMeta's no-conv path (clear the
// pointer, rebuild the chip).
func TestNewChatWorkspaceChipWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	// CRLF normalization: a windows checkout (autocrlf) materializes
	// the embedded asset as CRLF while git stores it LF.
	page := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	for _, want := range []string{
		// The draft clears BOTH picks — the pre-create one and the
		// previous conversation's pointer — then rebuilds the chip.
		`pendingWorkspaceID = ""; // the pre-create picks belong to the abandoned draft`,
		"currentWorkspaceID = \"\"; // a draft chat has no pointer — the chip must not keep showing the previous conversation's workspace\n      buildWorkspaceChip();",
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the new-chat workspace reset: %s", want)
		}
	}
}

// TestHarnessNoticeRowWiring pins the harness-notice row's render path
// in the history renderer (the broken-message replacement's UI-only
// notice): the role branch is in renderHistoryMessage and renders a
// system-class row (the .msg-system pattern — the harness is speaking,
// not the model or the user).
func TestHarnessNoticeRowWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	for _, want := range []string{
		// The role branch in the history renderer.
		`m.role === "harness_notice"`,
		// The system-class render (the agentmsg row's pattern).
		`hn.className = "msg msg-system"`,
		`hnChip.textContent = "notice"`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the harness-notice row wiring: %s", want)
		}
	}
}

// TestTaskRowWiring pins the task-opening row's render path in the
// history renderer (the task work turn's instruction, role "task"): the
// role branch is in renderHistoryMessage and renders a system-class row
// (the harness is speaking — never a user bubble), so a task
// conversation is self-explanatory from its first row.
func TestTaskRowWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	for _, want := range []string{
		// The role branch in the history renderer.
		`m.role === "task"`,
		// The system-class render (the harness_notice row's pattern).
		`tk.className = "msg msg-system"`,
		`tkChip.textContent = "task"`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the task row wiring: %s", want)
		}
	}
}

// TestCaptureAttributionRowWiring pins the storage attribution's render
// path in the history renderer: a mid-turn capture (a browser
// screenshot, a device_screen) has its P20 rows under the assistant
// CARRIER row that generated it, and the assistant branch of
// renderHistoryMessage renders them as a .msg-attach thumb grid under
// the round's tool rows (the same grid as the user bubble's uploads —
// clicking opens the chat's image viewer). The grid row is appended to
// the log inside the row render, so the row-added pass tags it with the
// carrier's seq (the sync dedupe + thread masking treat it as this
// row's).
func TestCaptureAttributionRowWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	for _, want := range []string{
		// The assistant branch reads the row's P20 rows (the user
		// branch's attImgs block above it is a different variable set —
		// these are the capture grid's).
		`var capGrid = document.createElement("div");`,
		`capGrid.className = "msg-attach";`,
		`log.appendChild(capGrid);`,
		// The thumbs open the chat's image viewer, like the user's
		// uploads.
		`openImageViewer(im.src, im.name || "image")`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the capture-attribution grid wiring: %s", want)
		}
	}
}

// TestSkillViewerServerRender pins the skill viewer's render path: the
// server's goldmark render (content_html — raw HTML omitted, unsafe URLs
// sanitized) is inserted into the modal, the tables get the chat's
// scroll wrapper, and the modal body carries the md-bubble class (the
// chat's markdown styles). The BevinMD chat renderer stays the fallback
// for a server that predates the field.
func TestSkillViewerServerRender(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	for _, want := range []string{
		// The modal body gets the chat's markdown styles.
		`id="skillModalBody" class="md-bubble"`,
		// The server-rendered fragment is inserted; tables get the
		// chat's scroll wrapper (wide ones scroll in place).
		`body.innerHTML = s.content_html;`,
		`wrap.className = "md-table";`,
		// The older-server fallback keeps the chat renderer.
		`BevinMD.render(s.content, body)`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the skill-viewer render wiring: %s", want)
		}
	}
}

// TestBevinMDLineEndingNormalization pins the CRLF fix: BevinMD's
// end-anchored block regexes ((.*)$) cannot match a line with a trailing
// CR, so CRLF content (a Windows paste, a CRLF model echo) collapsed into
// one flat paragraph. The app normalizes line endings at the two entry
// points — render() in markdown.js (every black-box caller) and the
// stream-buffer read in paint() (a.cut stays in the normalized coordinate
// space).
func TestBevinMDLineEndingNormalization(t *testing.T) {
	pins := []struct {
		file  string
		wants []string
	}{
		{
			"static/markdown.js",
			[]string{`text = text.replace(/\r\n?/g, "\n");`},
		},
		{
			"static/index.html",
			[]string{`a.buf.replace(/\r\n?/g, "\n")`},
		},
	}
	for _, p := range pins {
		f, err := FS.Open(p.file)
		if err != nil {
			t.Fatalf("open %s: %v", p.file, err)
		}
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", p.file, err)
		}
		f.Close()
		page := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
		for _, want := range p.wants {
			if !bytes.Contains(page, []byte(want)) {
				t.Errorf("%s missing the CRLF normalization: %s", p.file, want)
			}
		}
	}
}

// TestChatImageUploadWiring pins the UI half of the IMAGE-PATH STANDARD
// (the image-path-standard's Part D): a picked image uploads to the
// conversation's active workspace BEFORE the message can carry it (the
// server owns the landing + the final name — the response is the name
// authority), the send is gated until every upload lands (an in-flight
// or failed upload blocks the send; a failure is a retryable composer
// state, never a degraded send), the message carries the upload's
// user_path (not base64), and the optimistic marker is composed from
// the same paths the server bakes into the persisted row (byte-identical
// to internal/agent's attachedImagesMarker).
func TestChatImageUploadWiring(t *testing.T) {
	f, err := FS.Open("static/index.html")
	if err != nil {
		t.Fatalf("open index.html: %v", err)
	}
	defer f.Close()
	var b bytes.Buffer
	if _, err := io.Copy(&b, f); err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	page := bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	for _, want := range []string{
		// The explicit upload (multipart; the response's user_path is
		// the name authority the message's marker composes from).
		`function addFiles(list) {`,
		`addFiles(this.files);`,
		`function makeAttachIcon(kind) {`,
		`function uploadAttachmentFile(im) {`,
		`fd.append("file", im.file, im.name);`,
		`fetch("/api/conversations/" + convID + "/attachments", { method: "POST", body: fd })`,
		`im.userPath = f.user_path || "";`,
		// A pick starts the upload when a conversation exists; a
		// new-chat pick stays deferred until the send's create.
		`if (convID) uploadAttachmentFile(im).catch(function () {});`,
		// The send gate: an in-flight or failed upload blocks the send
		// (the deferred pick does not — the send awaits it after the
		// create).
		`if (gs === "failed" || gs === "uploading") { gateState = gs; break; }`,
		`var pendingUploads = sentImages.filter(function (im) { return (im.state || "ready") === "deferred"; })`,
		`.concat(sentFiles.filter(function (f) { return (f.state || "ready") === "deferred"; }));`,
		// A failed deferred upload restores the composer's staging (the
		// failed state rides along — retry or remove, then send).
		`ue.upload = true;`,
		`if (err && err.upload) {`,
		`pendingImages = sentImages;`,
		// The payload carries the paths, never the bytes.
		`payload.images = sentImages.map(function (im) {`,
		`return { path: im.userPath };`,
		// The optimistic marker names each image by its path (the
		// server's attachedImagesMarker, byte-for-byte).
		`refs.push(imgs[i].userPath || imgs[i].name);`,
		`"(1 image: " + refs[0] + ")"`,
		// The queued row's grid renders the server-composed URL (the
		// pointer row's served address; base64 is the legacy fallback).
		`var src = im.url || (im.data ? "data:" + (im.mime_type || "image/*") + ";base64," + im.data : null);`,
		// The failed upload's retry lives in the composer's preview.
		`ry.addEventListener("click", function () { uploadAttachmentFile(im).catch(function () {}); });`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the image-upload wiring: %s", want)
		}
	}
	// The old wire form is gone: no base64 in the message payload, no
	// count-only marker (the marker names the paths).
	for _, gone := range []string{
		`data: im.dataURL.slice(im.dataURL.indexOf(",") + 1)`,
		`"(1 image attached)"`,
	} {
		if bytes.Contains(page, []byte(gone)) {
			t.Errorf("index.html still carries the old image wire form: %s", gone)
		}
	}
}

// TestComposerMobileContextWiring pins the mobile composer rework: the
// context row collapses to ONE row (the model chip is the context menu —
// name + chevron, its R/K/S micro-bars hidden on mobile), the workspace
// pick + reasoning effort fold into the model card's context section
// (the effort select's node itself relocates, per breakpoint), and the
// input row puts the textarea + actions side by side. Desktop keeps the
// old layout (the wrapper is a column there).
func TestComposerMobileContextWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		// Line endings are not part of the wiring these tests pin.
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	page := read("index.html")
	css := read("app.css")
	for _, want := range []string{
		// The model card's context section (the mobile context menu's
		// body): the workspace row + its in-place list + the effort row
		// that the select's node moves into.
		`class="model-card-x"`,
		`class="model-row model-ws-toggle"`,
		`class="m-name model-ws-current"`,
		`class="model-ws-list"`,
		`class="model-x-effort"`,
		`class="model-effort-slot"`,
		// The input row wrapper (textarea + actions as one form child).
		`class="chat-input"`,
		// The per-view wiring: the breakpoint-driven node relocation, the
		// card's workspace row (expand + pick refresh), and the pick's
		// collapse of the in-card list.
		`function placeEffortSelect() {`,
		`ctxRowEl.insertBefore(effortSelectEl, ctxVizEl)`,
		`var list = isMobileNav() ? modelWsListEl : workspaceListEl;`,
		`modelWsToggleEl.addEventListener("click", function () {`,
		`modelWsListCollapse();`,
		// No auto-focus on mobile open (the keyboard covers the log):
		// the open path keeps only closeNav, and a new chat focuses
		// only off the breakpoint.
		`// No composer focus on mobile: it raises the system keyboard`,
		`if (!isMobileNav()) messageEl.focus();`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the mobile context wiring: %s", want)
		}
	}
	// DOM order inside the form: the attachment preview (its own row)
	// ABOVE the input row, the textarea before the actions.
	form := bytes.Index(page, []byte(`<form id="chat" class="chat-form">`))
	if form < 0 {
		t.Fatalf("index.html: the chat form is missing")
	}
	preview := bytes.Index(page, []byte(`<div id="attachPreview"`))
	inputRow := bytes.Index(page, []byte(`<div class="chat-input">`))
	textarea := bytes.Index(page, []byte(`<textarea id="message"`))
	actions := bytes.Index(page, []byte(`<div class="chat-actions">`))
	if !(form < preview && preview < inputRow && inputRow < textarea && textarea < actions) {
		t.Errorf("index.html: the composer DOM order moved (form=%d preview=%d inputRow=%d textarea=%d actions=%d)",
			form, preview, inputRow, textarea, actions)
	}
	// Desktop: the wrapper is a column (the pre-wrapper layout).
	// (Double-quoted: the pin is multi-line, and a backtick literal in
	// a CRLF checkout would carry CRs the normalized page does not.)
	if !bytes.Contains(css, []byte(".chat-input {\n  display: flex; flex-direction: column; gap: 0.45rem;\n}")) {
		t.Errorf("app.css missing the desktop input-row rule")
	}
	for _, want := range []string{
		// The context section is hidden outside the mobile breakpoint.
		`.model-card-x { display: none; }`,
		`.model-x-effort[hidden] { display: none; }`,
		// Mobile: one context row (the chips' old rows are gone), the
		// chip keeps only name + chevron, the input row is a row.
		`.chat-ctx { flex-wrap: nowrap; gap: 0.4rem; padding: 0.4rem 0.1rem 0.5rem; }`,
		`.chat-ctx .workspace-chip { display: none; }`,
		`.chat-ctx .effort-select { display: none; }`,
		`.model-chip-btn .metric { display: none; }`,
		`.model-card-x { display: block; }`,
		`.chat-input { flex-direction: row; align-items: flex-end; }`,
		// The skills info popover anchors to the button's right edge
		// (the button sits at the row's right end — left:0 ran off-screen).
		`.skills-popover { left: auto; right: 0; }`,
		// The in-bar score value is scoped to .mscore: the unscoped
		// .model-row .mval also matched .m-ctx .mval and floated the
		// context-window size off to the viewport's right edge.
		`.model-row .mscore .mval {`,
	} {
		if !bytes.Contains(css, []byte(want)) {
			t.Errorf("app.css missing the mobile composer rule: %s", want)
		}
	}
}

// TestAppViewportHeightWiring pins the shell's visible-viewport height
// pin: the head script sets --app-h from visualViewport (fallback
// innerHeight) and re-pins on resize / pageshow, and .app reads the
// variable (a TWA reopen can leave dvh stale and push the composer below
// the fold).
func TestAppViewportHeightWiring(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := FS.Open("static/" + name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var b bytes.Buffer
		if _, err := io.Copy(&b, f); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return bytes.ReplaceAll(b.Bytes(), []byte("\r\n"), []byte("\n"))
	}
	page := read("index.html")
	css := read("app.css")
	for _, want := range []string{
		`function syncAppHeight() {`,
		`document.documentElement.style.setProperty("--app-h", h + "px");`,
		`window.visualViewport.addEventListener("resize", syncAppHeight);`,
		`window.addEventListener("pageshow", syncAppHeight);`,
	} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("index.html missing the viewport height pin: %s", want)
		}
	}
	if !bytes.Contains(css, []byte(`.app { display: flex; height: var(--app-h, 100dvh); }`)) {
		t.Errorf("app.css missing the --app-h shell height rule")
	}
}
