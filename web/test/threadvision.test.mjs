// The thread-pane vision gate (user report, 2026-12-31): images could
// not be attached in the thread composer even though the main composer
// offered them. Root cause: loadModels propagated the /api/models
// `vision` flag only to mainView; the thread pane is a second
// makeChatView instance, built lazily by ensureThreadView, whose own
// visionAvailable stayed at its `false` default forever. The picker
// hid its image row, and paste / drag-and-drop / addImageFiles all
// early-returned on that flag. Location was unaffected (it is not
// vision-gated). The fix caches the flag and applies it to both views,
// in either order: loadModels before the pane exists, and a pane
// built after loadModels already ran.
//
// Harness: identical to threadpane.test.mjs (jsdom + a scriptable
// fetch, the real index.html with markdown.js inlined).
//
// Run:
//   cd web/test
//   npm install
//   node threadvision.test.mjs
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

// Test seam: re-run the model list (the boot run hit the beforeParse
// 404 stub, so vision is still unknown when the scenarios start).
html = html.replace(
  "    async function loadModels() {",
  "    window.__loadModels = loadModels;\n    async function loadModels() {"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// ---- the scriptable network ----
// state.vision: what /api/models reports (true here — a vision aux
// model is configured, so both composers must offer images).
const state = { vision: true, list: [], messages: {} };

const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  if (method === "POST") {
    return { ok: false, status: 405, json: async () => ({}), text: async () => "" };
  }
  if (u === "/api/models") {
    return { ok: true, status: 200, json: async () => ({ models: [], default: "", vision: state.vision }) };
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

if (typeof window.__loadModels !== "function") {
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

// Click a composer's attach button and report whether its picker
// offers the image row (display !== "none" — the handler sets it
// from the view's own visionAvailable).
function imageRowOffered(root) {
  const btn = root.querySelector(".attach-btn");
  const img = root.querySelector(".attach-pick-image");
  if (!btn || !img) return "missing";
  btn.click();
  const offered = img.style.display !== "none";
  btn.click(); // close the picker again
  return offered;
}

state.list = [
  { id: "p", title: "parent", max_display_seq: 2, last_activity_at: "2026-12-31 00:00:00" },
  { id: "t", title: "thread", parent_conversation_id: "p", origin_seq: 1, max_display_seq: 2, last_activity_at: "2026-12-31 00:05:00" }
];
state.messages = {
  p: [
    { seq: 1, role: "user", content: "hello", created_at: "2026-12-31T00:00:00Z" },
    { seq: 2, role: "assistant", content: "hi there", created_at: "2026-12-31T00:00:30Z" }
  ],
  t: [
    { seq: 1, role: "user", content: "hello", created_at: "2026-12-31T00:00:00Z" },
    { seq: 2, role: "assistant", content: "thread reply", created_at: "2026-12-31T00:00:30Z" }
  ]
};

await sleep(50);

console.log("scenario 1: loadModels first, then open the thread (the normal boot order)");
await window.__loadModels();
window.openThreadPane("t", "p", 1, "thread");
await sleep(80);
check("main composer offers the image row", imageRowOffered(document.getElementById("chatCard")), true);
check("thread composer offers the image row", imageRowOffered(document.getElementById("threadPaneBody")), true);

console.log("scenario 2: pane built before loadModels lands (a fast first open)");
window.closeThreadPane();
await sleep(50);
// Force a fresh pane instance? The view is cached on first build, so
// this re-opens the same instance — the loadModels propagation to an
// already-built threadView is what scenario 2 pins: drop vision, open,
// then re-land loadModels with vision back on.
state.vision = false;
await window.__loadModels();
window.openThreadPane("t", "p", 1, "thread");
await sleep(80);
check("with vision off, the thread composer hides the image row", imageRowOffered(document.getElementById("threadPaneBody")), false);
state.vision = true;
await window.__loadModels();
check("a later loadModels with vision on re-offers images in the open thread", imageRowOffered(document.getElementById("threadPaneBody")), true);

console.log("");
if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);
