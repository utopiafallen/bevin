// Thread collapse: a conversation with threads shows them as a simple
// ONE-ROW header nested under the parent — the thread COUNT + a
// notification dot when ANY thread has unread updates. Clicking the
// header expands the block into the individual thread rows (and back);
// the expanded state is per parent, persisted across list re-renders
// (this device's choice, like the read watermarks), and a new parent
// starts collapsed.
//
// Harness: the same jsdom + scriptable-fetch rig as uifixes.test.mjs —
// web/static/index.html with no network, no paint (rAF stubbed); the
// list endpoint is under the test's control.
//
// Run:
//   cd web/test
//   npm install
//   node threadcollapse.test.mjs
// Node >= 18. Exit code 0 = pass, 1 = a check failed, 2 = the page
// script did not load.

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const here = path.dirname(fileURLToPath(import.meta.url));
const staticDir = path.join(here, "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
// The real markdown renderer (the page loads it from /markdown.js):
// inline it so paint() has the genuine BevinMD.
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

// The list re-fetch + render (the history panel's driver).
html = html.replace(
  "    async function refreshHistory() {",
  "    window.__refreshHistory = refreshHistory;\n    async function refreshHistory() {"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// ---- the scriptable network: the list endpoint, nothing else ----
const state = { list: [] };
const fetchImpl = async (url) => {
  const u = String(url);
  if (u === "/api/conversations" || u.startsWith("/api/conversations?")) {
    return { ok: true, status: 200, json: async () => ({ conversations: state.list }) };
  }
  return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
};

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:1987/", // a real origin: localStorage works
  runScripts: "dangerously",
  pretendToBeVisual: true,
  virtualConsole: vc,
  beforeParse(window) {
    // The assertions read row structure, not paint: never run the
    // rAF-deferred painters.
    window.requestAnimationFrame = () => 0;
    window.matchMedia = () => ({
      matches: false,
      addEventListener() {},
      removeEventListener() {},
      addListener() {},
      removeListener() {}
    });
    window.fetch = async () => ({ ok: false, status: 404, json: async () => ({}), text: async () => "" });
    window.scrollTo = () => {};
    window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  }
});
const { window } = dom;
const { document } = window;
window.fetch = fetchImpl;

if (typeof window.__refreshHistory !== "function") {
  console.error("FATAL: the test seam did not land");
  jsdomErrors.slice(0, 20).forEach((e) => console.error("  jsdomError: " + e));
  process.exit(2);
}

let failures = 0;
function check(label, actual, want) {
  const ok = JSON.stringify(actual) === JSON.stringify(want);
  if (!ok) failures++;
  console.log((ok ? "ok   " : "FAIL ") + label + (ok ? "" : "   got=" + JSON.stringify(actual) + " want=" + JSON.stringify(want)));
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// The block's header row (the collapsed one-row surface for a parent's
// threads in a section).
const head = (box, parentId) =>
  document.querySelector(box + ' .conv-row-threadhead[data-threadhead="' + parentId + '"]');
// A conversation row by its id (the header is NOT a conversation row: it
// carries data-threadhead, never data-conv — the archive/restore flash
// and the row actions target conversation rows only).
const row = (box, id) => document.querySelector(box + ' .conv-row[data-conv="' + id + '"]');
const headDot = (box, parentId) => {
  const h = head(box, parentId);
  return !!h && !!h.querySelector(".conv-unread");
};
const rowDot = (box, id) => {
  const r = row(box, id);
  return !!r && !!r.querySelector(".conv-unread");
};
// Click the block's header (the toggle). In the pre-toggle build the
// header does not exist: report the missing precondition and skip the
// dependent checks.
function clickHead(box, parentId) {
  const h = head(box, parentId);
  if (h) {
    h.click();
    return true;
  }
  check("the " + box + " header for " + parentId + " exists to click", false, true);
  return false;
}

// Let the boot's own fetches settle against the stub before the scenarios.
await sleep(50);

// ---- the fixture: parent "p" with two threads (t1 UNREAD, t2 read),
// plus a plain conversation "x". The threads have NEWER activity than
// the parent (the sort would surface them above it — the block anchors
// them at the parent's position instead).
//
// Read watermarks (this device): the parent and t2 are fully read,
// t1 has displayable messages beyond its watermark (15 > 5).
state.list = [
  { id: "p", title: "Parent", last_activity_at: "2026-12-09 08:00:00", max_display_seq: 10 },
  { id: "t1", title: "Thread one", parent_conversation_id: "p", last_activity_at: "2026-12-09 09:00:00", max_display_seq: 15 },
  { id: "t2", title: "Thread two", parent_conversation_id: "p", last_activity_at: "2026-12-09 10:00:00", max_display_seq: 15 },
  { id: "x", title: "Plain", last_activity_at: "2026-12-09 07:00:00", max_display_seq: 5 }
];
window.localStorage.setItem("bevin-seen-p", "10");
window.localStorage.setItem("bevin-seen-t1", "5");
window.localStorage.setItem("bevin-seen-t2", "15");
window.localStorage.removeItem("bevin-threadcollapse"); // the default: everything collapsed

console.log("scenario 1: the collapsed header (the default state)");
await window.__refreshHistory();
check("the parent row renders", !!row("#historyList", "p"), true);
check("the plain row renders", !!row("#historyList", "x"), true);
check("the thread block collapses to ONE header row", !!head("#historyList", "p"), true);
check("the header reports the thread count (\"2 threads\")", !!head("#historyList", "p") && head("#historyList", "p").textContent.indexOf("2 threads") >= 0, true);
check("the header carries the unread dot (t1 is unread)", headDot("#historyList", "p"), true);
check("the individual thread rows are NOT rendered while collapsed", !!row("#historyList", "t1") || !!row("#historyList", "t2"), false);
check("the header sits directly under the parent row", !!row("#historyList", "p") && row("#historyList", "p").nextElementSibling === head("#historyList", "p"), true);
check("the header is not a conversation row (no data-conv)", head("#historyList", "p") ? head("#historyList", "p").dataset.conv === undefined : false, true);

console.log("scenario 2: clicking the header expands the block");
if (clickHead("#historyList", "p")) {
  await sleep(20);
  check(
    "the individual thread rows render, indented under the header",
    !!row("#historyList", "t1") && !!row("#historyList", "t2") &&
      row("#historyList", "t1").classList.contains("conv-row-indented") &&
      row("#historyList", "t2").classList.contains("conv-row-indented"),
    true
  );
  check("the per-thread dots are back (t1 only)", rowDot("#historyList", "t1") && !rowDot("#historyList", "t2"), true);
  // Relative thread order is the sorted order (t2, the newer, first).
  check("the header stays between the parent and its rows", row("#historyList", "p") && row("#historyList", "p").nextElementSibling === head("#historyList", "p") && head("#historyList", "p") && head("#historyList", "p").nextElementSibling && head("#historyList", "p").nextElementSibling.dataset.conv === "t2", true);
  check("the header still shows the count + dot while expanded", headDot("#historyList", "p") && !!head("#historyList", "p").textContent.indexOf("2 threads") >= 0, true);
}

console.log("scenario 3: the expanded state survives a list re-render");
await window.__refreshHistory();
check("the rows are still expanded after the re-render", !!row("#historyList", "t1") && !!row("#historyList", "t2"), true);
check("the header is still there", !!head("#historyList", "p"), true);

console.log("scenario 4: a NEW parent starts collapsed (the state is per parent)");
state.list.push(
  { id: "q", title: "Second parent", last_activity_at: "2026-12-09 06:00:00", max_display_seq: 1 },
  { id: "tq", title: "Thread q", parent_conversation_id: "q", last_activity_at: "2026-12-09 06:30:00", max_display_seq: 1 }
);
await window.__refreshHistory();
check("the new parent's block is collapsed by default", !!head("#historyList", "q") && !row("#historyList", "tq"), true);
check("the new header reports the singular count (\"1 thread\")", !!head("#historyList", "q") && head("#historyList", "q").textContent.indexOf("1 thread") >= 0, true);
check("the new header's dot is up (tq unread)", headDot("#historyList", "q"), true);
check("p stays expanded (its state was persisted)", !!row("#historyList", "t1") && !!row("#historyList", "t2"), true);

console.log("scenario 5: clicking the header again collapses the block");
if (clickHead("#historyList", "p")) {
  await sleep(20);
  check("the rows are hidden again", !row("#historyList", "t1") && !row("#historyList", "t2"), true);
  check("the header remains", !!head("#historyList", "p"), true);
}

console.log("scenario 6: a parent with ZERO threads shows no header");
state.list = [
  { id: "p", title: "Parent", last_activity_at: "2026-12-09 08:00:00", max_display_seq: 10 },
  { id: "x", title: "Plain", last_activity_at: "2026-12-09 07:00:00", max_display_seq: 5 }
];
await window.__refreshHistory();
check("no threads → no header row", !!head("#historyList", "p"), false);
check("the parent row is plain again (the next row is x, no block)", !!row("#historyList", "p") && row("#historyList", "p").nextElementSibling === row("#historyList", "x"), true);

console.log("scenario 7: the archived section renders the same block");
state.list.push(
  { id: "a", title: "Archived parent", archived_at: "2026-12-09T05:00:00Z", last_activity_at: "2026-12-05 08:00:00", max_display_seq: 3 },
  { id: "ta", title: "Archived thread", parent_conversation_id: "a", archived_at: "2026-12-09T05:00:00Z", last_activity_at: "2026-12-05 09:00:00", max_display_seq: 4 }
);
await window.__refreshHistory();
check("the archived section has the collapsed header", !!head("#archivedList", "a"), true);
check("...collapsed by default (no individual rows)", !row("#archivedList", "ta"), true);
check("...and its dot is up (ta unread)", headDot("#archivedList", "a"), true);

console.log("");
if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);
 
