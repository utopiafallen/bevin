// The thread-pane UI bugs (user reports, 2026-12-09):
//  1. The unread dot: a thread opened in the pane never loses its "new"
//     dot in the chat list. The dot is `max_display_seq > bevin-seen-<id>`
//     (a per-device watermark in localStorage), and markConvSeen — the
//     ONLY writer of those keys — advanced just mainView.getConvId().
//     The pane is view #2 (threadView), built from the same makeChatView
//     factory, and its history load / sync pull / turn-done handler all
//     call markConvSeen, so the thread's key was never written and the
//     comparison stayed true on every list render.
//  2. The open highlight: a thread row kept its .open highlight after
//     the pane was closed. Two layers: (a) buildConvRow marks a thread
//     row open while threadView.getConvId() matches, and closeThreadPane
//     used to reset the view's conversation id only partially — a stale
//     id re-marked the row open on every render; and (b) closing the
//     pane triggers NO list re-render of its own, so even with the id
//     cleared, the .open class of the last rendered row sat in the DOM
//     until an unrelated event re-rendered the list. Both must hold:
//     the id reset AND closeThreadPane's own re-render.
//
// Harness: identical to uifixes.test.mjs (jsdom + a scriptable fetch,
// the real index.html with markdown.js inlined).
//
// Run:
//   cd web/test
//   npm install
//   node threadpane.test.mjs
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

// Test seam: the list re-fetch + render (the history panel's driver).
html = html.replace(
  "    async function refreshHistory() {",
  "    window.__refreshHistory = refreshHistory;\n    async function refreshHistory() {"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// ---- the scriptable network ----
// state.list: the /api/conversations list rows (the history panel).
// state.messages: the per-conversation history pages.
const state = { list: [], messages: {} };

const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  if (method === "POST") {
    return { ok: false, status: 405, json: async () => ({}), text: async () => "" };
  }
  const msgMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages\?/);
  if (msgMatch) {
    const id = msgMatch[1];
    return {
      ok: true,
      status: 200,
      json: async () => ({ messages: state.messages[id] || [], pending_agent_messages: [] })
    };
  }
  const metaMatch = u.match(/^\/api\/conversations\/([^/?]+)$/);
  if (metaMatch) {
    return {
      ok: true,
      status: 200,
      json: async () => ({
        conversation: {
          display_name: "M1",
          reasoning_effort: "",
          workspace_id: "",
          purpose: "",
          title: "New conversation"
        },
        context: { tokens: 0, max_tokens: 100 }
      })
    };
  }
  if (u === "/api/conversations") {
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
    // The assertions read state + row structure, not paint: never run
    // the rAF-deferred painters.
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
const row = (id) => document.querySelector('#historyList .conv-row[data-conv="' + id + '"]');
const hasDot = (id) => {
  const r = row(id);
  return !!r && !!r.querySelector(".conv-unread");
};
const rowOpen = (id) => {
  const r = row(id);
  return !!r && r.classList.contains("open");
};
// The block's header (the parent "p"'s collapsed one-row thread surface).
const threadHead = () => document.querySelector('#historyList .conv-row-threadhead[data-threadhead="p"]');
const headHasDot = () => {
  const h = threadHead();
  return !!h && !!h.querySelector(".conv-unread");
};

// Let the boot's own fetches settle against the stub before the scenarios.
await sleep(50);

// ---- the fixture: a parent + its thread, both unread (2 displayable
// messages each, the device has never read either).
state.list = [
  { id: "p", title: "parent", max_display_seq: 2, last_activity_at: "2026-12-09 02:00:00" },
  { id: "t", title: "thread", parent_conversation_id: "p", origin_seq: 1, max_display_seq: 2, last_activity_at: "2026-12-09 02:05:00" }
];
state.messages = {
  p: [
    { seq: 1, role: "user", content: "hello", created_at: "2026-12-09T01:59:00Z" },
    { seq: 2, role: "assistant", content: "hi there", created_at: "2026-12-09T01:59:30Z" }
  ],
  t: [
    { seq: 1, role: "user", content: "hello", created_at: "2026-12-09T01:59:00Z" },
    { seq: 2, role: "assistant", content: "thread reply", created_at: "2026-12-09T02:00:30Z" }
  ]
};
window.localStorage.removeItem("bevin-seen-p");
window.localStorage.removeItem("bevin-seen-t");

console.log("scenario 1: baseline — parent and thread unread, the block collapsed");
await window.__refreshHistory();
check("the parent row carries the dot", hasDot("p"), true);
check("the thread block is collapsed (no individual row)", !!row("t"), false);
check("the block's header carries the dot (the thread is unread)", headHasDot(), true);

console.log("scenario 2: opening the parent in the main view clears ITS dot (control)");
window.mainView.open("p");
await sleep(80);
await window.__refreshHistory();
check("the parent dot cleared after its history landed", hasDot("p"), false);
check("the header dot is still up (the thread is untouched)", headHasDot(), true);

console.log("scenario 3: opening the thread in the pane clears the THREAD's dot");
window.openThreadPane("t", "p", 1, "thread");
await sleep(80);
await window.__refreshHistory();
check("the pane's watermark advanced (bevin-seen-t)", window.localStorage.getItem("bevin-seen-t"), "2");
check("the header dot cleared after the pane's history landed", headHasDot(), false);

console.log("scenario 4: the open highlight follows the pane (open -> close)");
// The block must be expanded for the thread row to carry the highlight:
threadHead().click();
// The event-driven list render that happens live while the pane is open
// gives the thread row its .open class:
await window.__refreshHistory();
check("while the pane is open, the thread row reads open", rowOpen("t"), true);
// Closing the pane triggers no list re-render of its own — live, nothing
// else re-renders the list here, so the row must shed the class from
// closeThreadPane's own refresh (no manual refresh in this scenario):
window.closeThreadPane();
await sleep(80);
check("closing the pane drops the thread row's open highlight (no external refresh)", rowOpen("t"), false);
check("the pane element itself is closed", document.getElementById("threadPane").classList.contains("open"), false);

console.log("scenario 5: re-opening the pane re-highlights the row");
window.openThreadPane("t", "p", 1, "thread");
await sleep(80);
await window.__refreshHistory();
check("re-open: the thread row reads open again", rowOpen("t"), true);

console.log("");
if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);