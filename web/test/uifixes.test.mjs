// The three conversation-composer / history-panel fixes (user report,
// 2026-12-08):
//  1. The workspace picker is usable BEFORE the first message — a
//     brand-new chat has no conversation to PATCH, so the pick rides on
//     the create (the same pending pattern as the model chip's
//     pendingModelID).
//  2. The workspace chip re-syncs AFTER a turn — the assistant's
//     set_workspace must not leave the chip stale (the turn-end meta
//     re-pull).
//  3. A thread row ALWAYS nests under its parent in the history list,
//     even when the thread's own (newer) activity would sort it above
//     the parent — the repro for the "thread renders like a normal
//     conversation" report.
//
// The harness loads web/static/index.html in jsdom (no network, no
// paint — rAF is stubbed) with a SCRIPTABLE fetch: the create endpoint,
// the single-conversation meta, the turn stream (SSE), and the list
// endpoint are all under the test's control; everything else 404s.
//
// Run:
//   cd web/test
//   npm install
//   node uifixes.test.mjs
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

// Test seams: the composer functions live in the makeChatView factory's
// closure (not on window) — capture them at their declaration sites.
html = html.replace(
  "    async function sendChat() {",
  "    window.__sendChat = sendChat;\n    async function sendChat() {"
);
html = html.replace(
  "    async function pickWorkspace(id) {",
  "    window.__pickWorkspace = pickWorkspace;\n    async function pickWorkspace(id) {"
);
// The workspace chip's state (the closure's vars, read live): the shown
// pick, the pre-create pick, the chip label, its disabled state.
html = html.replace(
  '    var currentWorkspaceID = "";',
  '    var currentWorkspaceID = "";' +
    '\n    window.__wsState = function () { return { current: currentWorkspaceID, pending: pendingWorkspaceID, chipText: workspaceChipEl.textContent, chipDisabled: workspaceChipEl.disabled }; };'
);
// The list re-fetch + render (the history panel's driver).
html = html.replace(
  "    async function refreshHistory() {",
  "    window.__refreshHistory = refreshHistory;\n    async function refreshHistory() {"
);
html = html.replace(
  "    function handleStreamEvent(evt, p) {",
  "    window.__handleStreamEvent = handleStreamEvent;\n    function handleStreamEvent(evt, p) {"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// ---- the scriptable network ----
// state.createBody: the LAST POST /api/conversations body (the create).
// state.metaWorkspace: the workspace_id the single-conversation GET
// reports (the test moves it mid-scenario: the assistant's set_workspace
// is a server-side pointer change the client only sees by re-fetching).
// state.list: the /api/conversations list rows (the history panel).
// state.streamEvents: the SSE events of the turn stream.
const state = { createBody: null, metaWorkspace: "", list: [], streamEvents: [], workspaces: [] };
const enc = new TextEncoder();
const sseResponse = () => {
  const chunks = state.streamEvents.map(
    ([name, data]) => "event: " + name + "\ndata: " + JSON.stringify(data) + "\n\n"
  );
  let i = 0;
  return {
    ok: true,
    status: 200,
    // P27's send branches on the content type (a BUSY conversation
    // answers with the queue state JSON, not a stream): this one is the
    // stream.
    headers: { get: (k) => (String(k).toLowerCase() === "content-type" ? "text/event-stream" : null) },
    body: {
      getReader() {
        return {
          read() {
            if (i < chunks.length) return Promise.resolve({ done: false, value: enc.encode(chunks[i++]) });
            return Promise.resolve({ done: true, value: undefined });
          }
        };
      }
    }
  };
};
const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  if (method === "POST" && u === "/api/conversations") {
    state.createBody = JSON.parse(opts.body);
    return { ok: true, status: 200, json: async () => ({ id: "c-new" }) };
  }
  const metaMatch = u.match(/^\/api\/conversations\/([^/?]+)$/);
  if (method === "GET" && metaMatch) {
    return {
      ok: true,
      status: 200,
      json: async () => ({
        conversation: {
          display_name: "M1",
          reasoning_effort: "",
          workspace_id: state.metaWorkspace,
          purpose: "",
          title: "New conversation"
        },
        context: { tokens: 0, max_tokens: 100 }
      })
    };
  }
  if (method === "POST" && u.indexOf("/messages/stream") >= 0) {
    return sseResponse();
  }
  if (method === "GET" && u === "/api/conversations") {
    return { ok: true, status: 200, json: async () => ({ conversations: state.list }) };
  }
  if (method === "GET" && (u === "/api/workspaces" || u === "/api/workspaces?meta=1")) {
    return { ok: true, status: 200, json: async () => ({ workspaces: state.workspaces }) };
  }
  if (u.indexOf("/messages?") >= 0) {
    return { ok: true, status: 200, json: async () => ({ messages: [], pending_agent_messages: [] }) };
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

const missing = ["__sendChat", "__pickWorkspace", "__wsState", "__refreshHistory", "__handleStreamEvent"].filter(
  (k) => typeof window[k] !== "function"
);
if (missing.length) {
  console.error("FATAL: the test seams did not land: " + missing.join(", "));
  jsdomErrors.slice(0, 20).forEach((e) => console.error("  jsdomError: " + e));
  process.exit(2);
}

let failures = 0;
function check(label, actual, want) {
  const ok = JSON.stringify(actual) === JSON.stringify(want);
  if (!ok) failures++;
  console.log((ok ? "ok   " : "FAIL ") + label + (ok ? "" : "   got=" + JSON.stringify(actual) + " want=" + JSON.stringify(want)));
}
const wsState = () => {
  try {
    return window.__wsState();
  } catch (e) {
    return { current: null, pending: "MISSING(" + e.name + ")", chipText: null, chipDisabled: null };
  }
};
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const setInput = (text) => { document.querySelector("#message").value = text; };
const sendBtnEl = () => document.querySelector("#chatCard .send-btn");
// The history panel's active rows, in DOM order: a conversation row
// (id + the nested flag) or a thread-block header (head: the parent
// id the block belongs to).
const activeRows = () =>
  Array.from(document.querySelectorAll("#historyList > .conv-row")).map((r) =>
    r.classList.contains("conv-row-threadhead")
      ? { head: r.dataset.threadhead }
      : { id: r.dataset.conv, indented: r.classList.contains("conv-row-indented") }
  );
// Expand the parent's thread block (the collapsed header's toggle).
const expandHead = (parentId) =>
  document.querySelector('#historyList .conv-row-threadhead[data-threadhead="' + parentId + '"]').click();

// Let the boot's own fetches settle against the stub before the scenarios.
await sleep(50);

// ---- scenario 1 (bug 1): the pre-create workspace pick ----
// A fresh chat (no conversation): the picker is LIVE, the pick is
// remembered, and it rides on the create when the first message is sent.
console.log("scenario 1: the workspace picker works before the first message");
state.metaWorkspace = "ws-1"; // the server echoes the pick on the created row
await window.__pickWorkspace("ws-1");
check("pre-create: the pick is remembered (pending)", wsState().pending, "ws-1");
check("pre-create: the chip shows the pick", wsState().chipText, "ws-1");
check("pre-create: the chip is enabled", wsState().chipDisabled, false);
setInput("first message");
await window.__sendChat();
await sleep(30); // the post-create meta sync (not awaited by the send) settles
check("create: the POST body carries the pick", state.createBody && state.createBody.workspace_id, "ws-1");
check("create: the body keeps the title from the first line", state.createBody && state.createBody.title, "first message");
check("after create: the chip shows the server's pointer", wsState().chipText, "ws-1");
check("after create: the Send button is free again", sendBtnEl().disabled, false);

// ---- scenario 2 (bug 2): the chip re-syncs after the assistant's
// set_workspace. The pointer moves server-side mid-turn (the tool call);
// the client only sees it by re-fetching the conversation's meta row.
console.log("scenario 2: the chip re-syncs after a turn (assistant set_workspace)");
window.mainView.setConvId("c-1");
state.metaWorkspace = "ws-a";
await window.mainView.loadConvMeta();
check("pre-turn: the chip shows the open conversation's workspace", wsState().chipText, "ws-a");
state.metaWorkspace = "ws-b"; // the assistant loaded a different workspace during the turn
state.streamEvents = [
  ["done", { reply_seq: 901, newest_seq: 901, reply: "ok", elapsed_ms: 100, ttft_ms: 50, usage: { total_tokens: 50 } }]
];
setInput("hi");
await window.__sendChat();
await sleep(30); // the turn-end meta re-pull (the fix) is fire-and-forget
check("post-turn: the chip shows the workspace the assistant loaded", wsState().chipText, "ws-b");
check("post-turn: the Send button is free again", sendBtnEl().disabled, false);
state.streamEvents = [];

// ---- scenario 6 (bug 4): a workspace the model CREATES + loads
// mid-turn shows its friendly title, not its uuid. The pointer moves
// server-side, but the title only exists in a fresh /api/workspaces —
// the chip must not keep the id cached from before the create.
console.log("scenario 6: a newly created + loaded workspace shows its title");
window.mainView.setConvId("c-1");
state.workspaces = [];
state.metaWorkspace = "";
await window.mainView.loadConvMeta();
check("pre-turn: no workspace", wsState().chipText, "no workspace");
state.workspaces = [{ id: "ws-new", title: "Brand New" }];
state.metaWorkspace = "ws-new";
await window.mainView.loadConvMeta(); // the turn-end meta re-pull
check("meta re-pull: the chip shows the friendly title, not the id", wsState().chipText, "Brand New");

// The live path: a "usage" event mid-turn already carries the new
// pointer (the server resolves it per model call, like the skills set).
// A workspace the cache has never seen must resolve its title too.
state.workspaces = [{ id: "ws-new-2", title: "Second New" }];
state.metaWorkspace = "ws-new-2";
window.__handleStreamEvent("usage", { total_tokens: 42, skills: [], workspace_id: "ws-new-2" });
await sleep(30); // the title refresh is a fetch — let it land
check("usage event: the chip follows the pointer live", wsState().current, "ws-new-2");
check("usage event: the chip shows the friendly title, not the id", wsState().chipText, "Second New");

// ---- scenario 3 (bug 3): threads always stay with their parent ----
// The repro: the thread has NEWER activity than its parent — the updated
// sort places it first. The old render gave it its own top-level slot
// (with the 🧵 marker); the block keeps it at the parent's position
// (collapsed to the header by default, nested + indented when the
// block is expanded).
console.log("scenario 3: a thread with newer activity than its parent");
window.localStorage.removeItem("bevin-threadcollapse");
state.list = [
  { id: "p", title: "parent", last_activity_at: "2026-12-08 10:00:00" },
  { id: "t", title: "thread", parent_conversation_id: "p", last_activity_at: "2026-12-08 12:00:00" },
  { id: "r", title: "other", last_activity_at: "2026-12-08 09:00:00" }
];
await window.__refreshHistory();
check(
  "the thread stays with the parent (the collapsed block, at the parent's position)",
  activeRows(),
  [
    { id: "p", indented: false },
    { head: "p" },
    { id: "r", indented: false }
  ]
);
expandHead("p");
check(
  "expanded: the thread nests directly under the block's header",
  activeRows(),
  [
    { id: "p", indented: false },
    { head: "p" },
    { id: "t", indented: true },
    { id: "r", indented: false }
  ]
);

console.log("scenario 4: the usual order (parent newer) still stays with the parent");
window.localStorage.removeItem("bevin-threadcollapse");
state.list = [
  { id: "p", title: "parent", last_activity_at: "2026-12-08 12:00:00" },
  { id: "t", title: "thread", parent_conversation_id: "p", last_activity_at: "2026-12-08 10:00:00" },
  { id: "r", title: "other", last_activity_at: "2026-12-08 09:00:00" }
];
await window.__refreshHistory();
check(
  "parent first, the block below it",
  activeRows(),
  [
    { id: "p", indented: false },
    { head: "p" },
    { id: "r", indented: false }
  ]
);
expandHead("p");
check(
  "expanded: parent first, thread nested below the header",
  activeRows(),
  [
    { id: "p", indented: false },
    { head: "p" },
    { id: "t", indented: true },
    { id: "r", indented: false }
  ]
);

console.log("scenario 5: a thread whose parent is ABSENT keeps its own slot");
state.list = [
  { id: "t2", title: "orphan-thread", parent_conversation_id: "ghost", last_activity_at: "2026-12-08 11:00:00" },
  { id: "r2", title: "other2", last_activity_at: "2026-12-08 09:00:00" }
];
await window.__refreshHistory();
check(
  "the orphan thread renders at its own sorted position (no indent, no parent slot)",
  activeRows(),
  [
    { id: "t2", indented: false },
    { id: "r2", indented: false }
  ]
);

console.log("");
if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);
