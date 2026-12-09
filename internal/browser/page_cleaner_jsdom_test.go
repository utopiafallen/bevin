package browser

// The deterministic page cleaner (pageCleanerJS) exercised against a real
// DOM — jsdom, the same hermetic-DOM tier the web package's markdown
// parser suite uses (markdown_test.js). The cleaner's scoping rules are
// exactly what the Amazon field notes demanded and a fake CDP cannot
// model: hidden (display:none / visibility:hidden) subtrees are excluded
// from the UNSCOPED read (a full page carries hidden A/B duplicates) but
// INCLUDED in a SCOPED read, marked [collapsed section] (the spec tables
// live in collapsed expander containers — in the DOM, unreachable by
// every read); a scoped read whose selector matched but extracted
// nothing says so (scopeEmpty) instead of printing a bare content: line;
// a comma list is a UNION of roots (nested roots cleaned once, no
// duplicates); invalid selector parts are rejected immediately with the
// bad part named (no 5s wait, no raw SyntaxError); sponsored ad widgets
// are filtered from the unscoped view but honored when explicitly
// scoped. Gated like the node --check tests: skipped where node or jsdom
// are unavailable (BEVIN_NODE / BEVIN_JSDOM_DIR point at them).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// jsdomCleanerDriver runs the cleaner INSIDE a jsdom window: argv =
// <jsdom node_modules dir> <fixture html> <cleaner js>. The cleaner's
// result (a JSON string) is written to stdout.
const jsdomCleanerDriver = `const fs = require("fs");
const { JSDOM } = require(process.argv[2] + "/jsdom");
const html = fs.readFileSync(process.argv[3], "utf8");
// runScripts: "outside-only" — window.eval evaluates in the WINDOW's
// global scope (document, getComputedStyle available); without it the
// eval runs bare and the cleaner's DOM globals are undefined.
const dom = new JSDOM(html, { url: "https://fixture.test/page", runScripts: "outside-only" });
const cleaner = fs.readFileSync(process.argv[4], "utf8");
process.stdout.write(String(dom.window.eval(cleaner)));
`

// jsdomCleanerHTML is the fixture: one page carrying every case the
// cleaner's scoping rules must handle (see the file header).
const jsdomCleanerHTML = `<!DOCTYPE html>
<html>
<head><title>Fixture</title></head>
<body>
  <h1>Visible heading</h1>
  <p>Visible paragraph.</p>
  <div id="sp-carousel" class="s-sponsored-container">
    <a href="https://ad.example/track?utm=1&amp;refid=2">Sponsored product link</a>
    <span class="a-color-secondary">Leave feedback on Sponsored ad</span>
  </div>
  <p>Real content after ads.</p>
  <div id="details">
    <p>Details visible intro.</p>
    <div id="collapsed-spec" style="display:none">
      <h3>Measurements</h3>
      <table>
        <tr><th>Dimension</th><th>Value</th></tr>
        <tr><td>Height</td><td>12 cm</td></tr>
        <tr><td>Width</td><td>8 cm</td></tr>
      </table>
      <p>Hidden tail note.</p>
    </div>
    <div id="nested">
      <span>Outer visible span.</span>
      <span id="inner-hidden" style="display:none">Inner hidden text.</span>
    </div>
    <div id="hidden-vis" style="visibility:hidden">Visibility hidden block.</div>
  </div>
  <div id="empty-section2"></div>
  <div id="sec-a"><p>Alpha content.</p></div>
  <div id="sec-b"><p>Bravo content.</p></div>
  <div id="union-nest"><div id="union-inner"><p>Nested inner.</p></div><p>Outer after.</p></div>
</body>
</html>
`

// findNode locates the node binary for the jsdom tests: BEVIN_NODE wins
// (this container keeps node off PATH), then PATH (the repo convention
// the web package's node --check tests use).
func findNode(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("BEVIN_NODE"); p != "" {
		return p
	}
	p, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available (set BEVIN_NODE to run the cleaner jsdom tests)")
	}
	return p
}

// cleanerOut is one cleaner run's result (the JSON the IIFE returns).
type cleanerOut struct {
	Error      string          `json:"error"`
	Title      string          `json:"title"`
	URL        string          `json:"url"`
	Markdown   string          `json:"markdown"`
	Elements   json.RawMessage `json:"elements"`
	Aborted    bool            `json:"aborted"`
	ScopeEmpty bool            `json:"scopeEmpty"`
}

// runCleaner runs pageCleanerJS (selector injected, "" = unscoped)
// against the fixture in a fresh jsdom window.
func runCleaner(t *testing.T, node, jsdomDir, selector string) cleanerOut {
	t.Helper()
	dir := t.TempDir()
	fix := filepath.Join(dir, "fixture.html")
	cls := filepath.Join(dir, "cleaner.js")
	drv := filepath.Join(dir, "driver.js")
	if err := os.WriteFile(fix, []byte(jsdomCleanerHTML), 0o644); err != nil {
		t.Fatalf("writing fixture: %v", err)
	}
	sel, _ := json.Marshal(selector)
	body, err := os.ReadFile("page.go")
	if err != nil {
		t.Fatalf("reading page.go: %v", err)
	}
	// pageCleanerJS is the backtick-delimited var in page.go — extract
	// it (the IIFE has no backticks of its own by convention — the
	// fence builder uses String.fromCharCode(96) for exactly this).
	start := strings.Index(string(body), "var pageCleanerJS = `")
	if start < 0 {
		t.Fatal("pageCleanerJS not found in page.go")
	}
	start += len("var pageCleanerJS = `")
	end := strings.Index(string(body[start:]), "`")
	if end < 0 {
		t.Fatal("pageCleanerJS terminator not found")
	}
	cleaner := fmt.Sprintf(string(body[start:start+end]), sel)
	if err := os.WriteFile(cls, []byte(cleaner), 0o644); err != nil {
		t.Fatalf("writing cleaner: %v", err)
	}
	if err := os.WriteFile(drv, []byte(jsdomCleanerDriver), 0o644); err != nil {
		t.Fatalf("writing driver: %v", err)
	}
	// A stuck node/jsdom must not hang the gate: bounded run.
	cctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, node, drv, jsdomDir, fix, cls)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("cleaner run failed: %v\nstderr:\n%s", err, ee.Stderr)
		}
		t.Fatalf("running the cleaner in jsdom: %v", err)
	}
	var co cleanerOut
	if err := json.Unmarshal(out, &co); err != nil {
		t.Fatalf("parsing the cleaner output: %v\nraw: %s", err, out)
	}
	return co
}

func jsdomCleaner(t *testing.T) (node, jsdomDir string) {
	t.Helper()
	node = findNode(t)
	jsdomDir = os.Getenv("BEVIN_JSDOM_DIR")
	if jsdomDir == "" {
		t.Skip("set BEVIN_JSDOM_DIR to a node_modules dir containing jsdom (the cleaner jsdom tests)")
	}
	if _, err := os.Stat(filepath.Join(jsdomDir, "jsdom")); err != nil {
		t.Skip("no jsdom package in BEVIN_JSDOM_DIR=" + jsdomDir)
	}
	return node, jsdomDir
}

// TestPageCleanerUnscopedKeepsVisibleOnly pins the baseline: an unscoped
// read carries the visible content and NONE of the hidden subtrees (the
// bloat rule — a full page's hidden A/B duplicates stay out), and the
// sponsored ad widget is filtered (the dp-page noise rule).
func TestPageCleanerUnscopedKeepsVisibleOnly(t *testing.T) {
	node, dir := jsdomCleaner(t)
	co := runCleaner(t, node, dir, "")
	if co.Error != "" {
		t.Fatalf("unscoped read error: %q", co.Error)
	}
	if co.ScopeEmpty {
		t.Fatal("unscoped read must never be scopeEmpty")
	}
	for _, want := range []string{"Visible heading", "Visible paragraph", "Details visible intro.", "Real content after ads.", "Alpha content.", "Bravo content."} {
		if !strings.Contains(co.Markdown, want) {
			t.Errorf("unscoped markdown missing %q:\n%s", want, co.Markdown)
		}
	}
	for _, absent := range []string{"12 cm", "Hidden tail note.", "Inner hidden text.", "Visibility hidden block.", "Sponsored product link", "Leave feedback on Sponsored ad"} {
		if strings.Contains(co.Markdown, absent) {
			t.Errorf("unscoped markdown must not carry %q (hidden subtree or ad widget):\n%s", absent, co.Markdown)
		}
	}
	if strings.Contains(co.Markdown, "[collapsed section]") {
		t.Errorf("unscoped read must not mark collapsed sections:\n%s", co.Markdown)
	}
}

// TestPageCleanerScopedIncludesCollapsed is the Amazon case: a scoped
// read of the details section carries the collapsed spec table (marked
// [collapsed section], rendered as a markdown table) plus the
// visibility:hidden block, and marks each maximal hidden block ONCE.
func TestPageCleanerScopedIncludesCollapsed(t *testing.T) {
	node, dir := jsdomCleaner(t)
	co := runCleaner(t, node, dir, "#details")
	if co.Error != "" {
		t.Fatalf("scoped read error: %q", co.Error)
	}
	if co.ScopeEmpty {
		t.Fatal("scoped read of #details must not be scopeEmpty")
	}
	for _, want := range []string{
		"Details visible intro.",
		"[collapsed section]",
		"Measurements",
		"| Dimension | Value |",
		"| Height | 12 cm |",
		"| Width | 8 cm |",
		"Hidden tail note.",
		"Outer visible span.",
		"Inner hidden text.",
		"Visibility hidden block.",
	} {
		if !strings.Contains(co.Markdown, want) {
			t.Errorf("scoped markdown missing %q:\n%s", want, co.Markdown)
		}
	}
	// Three maximal hidden blocks (collapsed-spec, inner-hidden,
	// hidden-vis) — each marked once, no more.
	if n := strings.Count(co.Markdown, "[collapsed section]"); n != 3 {
		t.Errorf("scoped markdown carries %d [collapsed section] markers, want 3:\n%s", n, co.Markdown)
	}
	// The scope must not leak content outside #details.
	for _, absent := range []string{"Visible heading", "Alpha content.", "Sponsored product link"} {
		if strings.Contains(co.Markdown, absent) {
			t.Errorf("scoped markdown must not carry %q (outside the scope):\n%s", absent, co.Markdown)
		}
	}
}

// TestPageCleanerScopedEmptySaysSo: the selector matched an element
// with no extractable text — the read says so (scopeEmpty) instead of
// printing a bare content: line (the observed silent-empty scoped read).
func TestPageCleanerScopedEmptySaysSo(t *testing.T) {
	node, dir := jsdomCleaner(t)
	co := runCleaner(t, node, dir, "#empty-section2")
	if co.Error != "" {
		t.Fatalf("scoped read error: %q", co.Error)
	}
	if !co.ScopeEmpty {
		t.Fatalf("empty scope must set scopeEmpty; got markdown %q", co.Markdown)
	}
	if co.Markdown != "" {
		t.Errorf("empty scope must extract no markdown, got %q", co.Markdown)
	}
}

// TestPageCleanerScopedNotFound: a selector that matches nothing keeps
// the not-found error (the Go side waits 5s for a fresh SPA, then
// reports it).
func TestPageCleanerScopedNotFound(t *testing.T) {
	node, dir := jsdomCleaner(t)
	co := runCleaner(t, node, dir, "#missing")
	if !strings.HasPrefix(co.Error, "selector not found:") {
		t.Fatalf("want the selector-not-found error, got %q (markdown %q)", co.Error, co.Markdown)
	}
}

// TestPageCleanerCommaUnion: a comma list unions the roots — both
// regions extracted; a nested root is cleaned ONCE (no duplicated
// content); an invalid part is rejected immediately naming the part.
func TestPageCleanerCommaUnion(t *testing.T) {
	node, dir := jsdomCleaner(t)
	co := runCleaner(t, node, dir, "#sec-a, #sec-b")
	if co.Error != "" {
		t.Fatalf("union read error: %q", co.Error)
	}
	for _, want := range []string{"Alpha content.", "Bravo content."} {
		if !strings.Contains(co.Markdown, want) {
			t.Errorf("union markdown missing %q:\n%s", want, co.Markdown)
		}
	}
	if strings.Contains(co.Markdown, "Visible heading") {
		t.Errorf("union must not carry content outside the listed roots:\n%s", co.Markdown)
	}
	// Containment: the inner root inside the outer — once, not twice.
	co = runCleaner(t, node, dir, "#union-nest, #union-inner")
	if n := strings.Count(co.Markdown, "Nested inner."); n != 1 {
		t.Errorf("nested union root cleaned %d times, want 1:\n%s", n, co.Markdown)
	}
	if n := strings.Count(co.Markdown, "Outer after."); n != 1 {
		t.Errorf("union outer content cleaned %d times, want 1:\n%s", n, co.Markdown)
	}
	// Invalid part: immediate, names the part. A bare "]" does not
	// parse — a space-separated type chain ("bad part here") WOULD be
	// valid CSS that matches nothing, so the unparseable shape is what
	// is rejected here.
	co = runCleaner(t, node, dir, "#sec-a, ]")
	if !strings.Contains(co.Error, "bad selector part") || !strings.Contains(co.Error, "]") {
		t.Errorf("invalid part must be rejected naming the part, got error %q", co.Error)
	}
}

// TestPageCleanerScopedAdFilterHonored: the ad filter is the UNSCOPED
// view's default; an explicit scope for the ad widget is honored
// (readItems-style explicit queries see what they ask for).
func TestPageCleanerScopedAdFilterHonored(t *testing.T) {
	node, dir := jsdomCleaner(t)
	co := runCleaner(t, node, dir, "#sp-carousel")
	if co.Error != "" {
		t.Fatalf("scoped ad-widget read error: %q", co.Error)
	}
	for _, want := range []string{"Sponsored product link", "Leave feedback on Sponsored ad"} {
		if !strings.Contains(co.Markdown, want) {
			t.Errorf("explicit scope for the ad widget must carry %q:\n%s", want, co.Markdown)
		}
	}
}
