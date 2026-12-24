// The in-log queued rows (the user message queue, P27 — the 2026-12-08
// rework of the first build's chip strip; user: "the queued message list
// should be the same width as the composer input ... queued messages
// should be rendered in the chat UI, not a hidden user steering message"):
//  1. A send made while a turn is pending/running renders the row in the
//     log's tail as a user-message row in its queued state (dashed
//     bubble, the "queued" state in the head) — NOT an optimistic
//     .msg-user row (the message is not a message yet) — and the send
//     button stays usable (the finally re-enables it).
//  2. The TAIL INVARIANT: the queued rows are the log's last children.
//     The view's appendChild/insertBefore wrappers re-append them after
//     every top-level append, so a mid-turn tool row (or any row) lands
//     ABOVE them, never below.
//  3. The delivery swap: a "queue" nudge re-renders the rows (the
//     delivered row drops), and the in-stream pull (doSync is gated while
//     a local stream owns the tail) renders the persisted row now — the
//     delivery is not invisible until the turn ends.
//
// Harness: identical to uifixes.test.mjs (jsdom + a scriptable fetch,
// the real index.html with markdown.js inlined). The nudge channel is an
// EventSource (never opened unsigned in jsdom) — the scenarios call the
// nudge handler's own body through the renderQueuedRows /
// pullNewUserRows seams.
//
// Run:
//   cd web/test
//   npm install
//   node queuedrows.test.mjs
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

// Test seams: the composer + the queued-row renderers live in the
// makeChatView factory's closure (not on window) — capture them at
// their declaration sites (the main view binds first; the thread pane's
// clone is built lazily and never in this test).
html = html.replace(
  "    async function sendChat() {",
  "    window.__sendChat = sendChat;\n    async function sendChat() {"
);
html = html.replace(
  "    function renderQueuedRows(rows, version, optimisticRow) {",
  "    window.__renderQueuedRows = renderQueuedRows;\n    function renderQueuedRows(rows, version, optimisticRow) {"
);
html = html.replace(
  "    function pullNewUserRows() {",
  "    window.__pullNewUserRows = pullNewUserRows;\n    function pullNewUserRows() {"
);
html = html.replace(
  "    function startQueueEdit(row, el, bubble) {",
  "    window.__startQueueEdit = startQueueEdit;\n    function startQueueEdit(row, el, bubble) {"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// ---- the scriptable network ----
// state.busy: the turn is pending/running (the send answers with the
// queue state, JSON, not a stream).
// state.queue: the conversation's queue (GET .../queue + the busy reply).
// state.messages: the per-conversation history pages.
const state = { busy: false, queue: [], queueC2: [], messages: {}, lastHold: null, lastHoldConv: null, busyResponse: null };

const jsonResp = (obj, ctype) => ({
  ok: true,
  status: 200,
  headers: { get: (h) => (String(h).toLowerCase() === "content-type" ? ctype || "application/json" : null) },
  json: async () => obj,
  text: async () => JSON.stringify(obj)
});

const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  const msgMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages\?/);
  if (msgMatch) {
    const id = msgMatch[1];
    return jsonResp({ messages: state.messages[id] || [], pending_agent_messages: [] });
  }
  const streamMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages\/stream$/);
  if (method === "POST" && streamMatch) {
    // The busy reply (the design: 200 JSON {queued, queue}, no stream).
    // Any conversation id — scenario 11 switches the view to "c2" and
    // the stub must serve it (the orphaned-hold repro).
    const sid = streamMatch[1];
    if (state.busyResponse) return state.busyResponse(sid);
    return jsonResp({ queued: state.busy, queue: sid === "c2" ? state.queueC2 : state.queue });
  }
  const queueMatch = u.match(/^\/api\/conversations\/([^/?]+)\/queue(\/\d+)?(\/hold)?$/);
  if (queueMatch) {
    if (method === "POST") {
      state.lastHold = JSON.parse((opts && opts.body) || "{}").held;
      state.lastHoldConv = queueMatch[1]; // which conversation the hold went to
    }
    return jsonResp({ queue: queueMatch[1] === "c2" ? state.queueC2 : state.queue });
  }
  const metaMatch = u.match(/^\/api\/conversations\/([^/?]+)$/);
  if (metaMatch) {
    return jsonResp({
      conversation: {
        display_name: "M1",
        reasoning_effort: "",
        workspace_id: "",
        purpose: "",
        title: "New conversation"
      },
      context: { tokens: 0, max_tokens: 100 }
    });
  }
  if (u === "/api/conversations") {
    return jsonResp({ conversations: [] });
  }
  return { ok: false, status: 404, headers: { get: () => null }, json: async () => ({}), text: async () => "" };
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
    window.fetch = async () => ({ ok: false, status: 404, headers: { get: () => null }, json: async () => ({}), text: async () => "" });
    window.scrollTo = () => {};
    window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  }
});
const { window } = dom;
const { document } = window;
window.fetch = fetchImpl;

for (const seam of ["__sendChat", "__renderQueuedRows", "__pullNewUserRows", "__startQueueEdit"]) {
  if (typeof window[seam] !== "function") {
    console.error("FATAL: the test seam did not land: " + seam);
    jsdomErrors.slice(0, 20).forEach((e) => console.error("  jsdomError: " + e));
    process.exit(2);
  }
}

let failures = 0;
function check(label, actual, want) {
  const ok = JSON.stringify(actual) === JSON.stringify(want);
  if (!ok) failures++;
  console.log((ok ? "ok   " : "FAIL ") + label + (ok ? "" : "   got=" + JSON.stringify(actual) + " want=" + JSON.stringify(want)));
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const log = document.getElementById("chatLog");
const queuedRows = () => [...log.querySelectorAll(".msg-queued")];
const lastChildIs = (el) => log.lastElementChild === el;

// Let the boot's own fetches settle against the stub before the scenarios.
await sleep(50);

// ---- the fixture: one conversation, two history rows.
state.messages = {
  c: [
    { seq: 1, role: "user", content: "hello", created_at: "2026-12-09T01:59:00Z" },
    { seq: 2, role: "assistant", content: "hi there", created_at: "2026-12-09T01:59:30Z" }
  ]
};

console.log("scenario 0: baseline — the conversation opens with its history");
window.mainView.open("c");
await sleep(80);
check("the history rows landed", log.querySelectorAll(".msg").length, 2);
check("nothing is queued yet", queuedRows().length, 0);

console.log("scenario 1: a send while the turn is busy renders the queued row in the log's tail");
state.busy = true;
state.queue = [{ id: 11, content: "steer left", images: [], location: null, held: false }];
document.getElementById("message").value = "steer left";
await window.__sendChat();
await sleep(30);
const q1 = queuedRows();
check("one queued row rendered", q1.length, 1);
check("the queued row carries the sent text", q1.length ? q1[0].textContent.includes("steer left") : null, true);
check("the queued row is at the log's tail", q1.length ? lastChildIs(q1[0]) : null, true);
check("no optimistic .msg-user row (the message is not a message yet)",
  [...log.querySelectorAll(".msg-user")].filter((el) => !el.classList.contains("msg-queued") && !el.getAttribute("data-seq")).length, 0);
check("the send button is usable again (the queue absorbs mid-turn sends)",
  document.getElementById("sendBtn").disabled, false);
check("the composer was consumed", document.getElementById("message").value, "");

console.log("scenario 2: the tail invariant — mid-turn appends land ABOVE the queued rows");
const toolRow = document.createElement("div");
toolRow.className = "msg msg-tool";
log.appendChild(toolRow); // e.g. a tool indicator row landing while the turn runs
check("an appended tool row goes above the queued row", lastChildIs(q1[0]), true);
const midRow = document.createElement("div");
midRow.className = "msg msg-assistant";
log.insertBefore(midRow, log.children[1]); // an insert mid-log
check("a mid-log insert keeps the queued row at the tail", lastChildIs(q1[0]), true);
check("the log order is history, mid row, history, tool row, queued row",
  [log.children[1].className, log.children[2].className, log.children[3].className, log.children[4].className],
  ["msg msg-assistant", "msg msg-assistant", "msg msg-tool", "msg msg-user msg-queued"]);

console.log("scenario 3: the delivery swap — the nudge re-render drops the row, the in-stream pull renders the persisted one");
// The turn's boundary delivers the head: the queue empties (the nudge
// re-render) and the persisted user row is newer than everything on
// screen (the in-stream pull).
state.queue = [];
state.messages.c = state.messages.c.concat([
  { seq: 3, role: "user", content: "steer left", created_at: "2026-12-09T02:01:00Z" }
]);
await window.__renderQueuedRows(); // the "queue" nudge's body
check("the queued row dropped on delivery", queuedRows().length, 0);
window.__pullNewUserRows(); // the nudge handler's in-stream pull (fire-and-forget)
await sleep(30);
const delivered = log.querySelector('[data-seq="3"]');
check("the persisted row rendered mid-turn (it is not invisible until the turn ends)", !!delivered, true);
check("the delivered row carries the text", delivered ? delivered.textContent.includes("steer left") : null, true);
check("the delivered row is a plain user row (no queued state)", delivered ? delivered.classList.contains("msg-queued") : null, false);
// The delivery's persisted row is newer than every TAGGED on-screen
// row but OLDER than the live tail (the untagged tool row — the
// current message's in-flight call, issued after the delivery): it
// lands above the live tail, not at the tail and not below the live
// row (the wedge the thread-pane send hit: the old tail placement
// left the row between the live reply and its chips once the pull
// resolved late).
check("the delivered row lands above the live tool row",
  delivered ? log.children[log.children.length - 1] === toolRow && log.children[log.children.length - 2] === delivered : null,
  true);

console.log("scenario 4: the nudge re-render tracks the queue's state (an enqueue from any client)");
state.queue = [{ id: 12, content: "next up", images: [], location: null, held: false }];
await window.__renderQueuedRows();
const q2 = queuedRows();
check("the newly enqueued row rendered", q2.length, 1);
check("it carries the new text", q2.length ? q2[0].textContent.includes("next up") : null, true);
check("it is at the tail (after the delivered row)", q2.length ? lastChildIs(q2[0]) : null, true);

console.log("scenario 5: the inline edit — the row becomes the composer");
// The full-width contract (user: "the composer should stretch the full
// width of the user message"): the editor's ROW carries
// msg-queued-editing, whose CSS (.msg-queued-editing .bubble) stretches
// the bubble to the row's width — a content-hugging bubble would resolve
// the textarea's 100% against its ~20ch intrinsic size and render a tiny
// box (the pre-fix state). The DOM pin is the class; the width is the
// browser's.
const row12 = state.queue[0];
const el5 = queuedRows()[0];
const bubble5 = el5.querySelector(".bubble");
window.__startQueueEdit(row12, el5, bubble5);
await sleep(30);
check("the held state marked the row", el5.classList.contains("msg-queued-held"), true);
check("the editor marker is on the row (the full-width composer contract)", el5.classList.contains("msg-queued-editing"), true);
check("the hold was set on open (a held HEAD blocks delivery)", state.lastHold, true);
check("the bubble's markdown was replaced by the textarea", !!bubble5.querySelector("textarea.msg-queued-edit"), true);
check("the textarea is prefilled with the queued content", bubble5.querySelector("textarea.msg-queued-edit").value, "next up");
check("the Save/Cancel action row is in the bubble", !!bubble5.querySelector(".msg-queued-acts"), true);

console.log("scenario 6: the held STATE (another client's editor) does not carry the editor marker");
// A re-render ends the in-progress edit first (the abandoned hold is
// released), then renders the queue — including a row HELD by someone
// else: the solid-bordered held state, but WITHOUT the editor marker
// (the stretch is the local composer's alone, not a render-side effect).
state.queue = [{ id: 13, content: "held elsewhere", images: [], location: null, held: true }];
await window.__renderQueuedRows();
const q6 = queuedRows();
check("the abandoned editor's hold was released", state.lastHold, false);
check("the server-held row renders with the held state", q6.length ? q6[0].classList.contains("msg-queued-held") : null, true);
check("...but WITHOUT the editor marker", q6.length ? q6[0].classList.contains("msg-queued-editing") : null, false);

console.log("scenario 7: Escape abandons the edit — the marker drops, the hold releases");
const row13 = state.queue[0];
const el7 = queuedRows()[0];
window.__startQueueEdit(row13, el7, el7.querySelector(".bubble"));
await sleep(20);
check("the editor is open again (marker + hold)", el7.classList.contains("msg-queued-editing") && state.lastHold === true, true);
el7.querySelector("textarea.msg-queued-edit").dispatchEvent(
  new window.KeyboardEvent("keydown", { key: "Escape", bubbles: true })
);
await sleep(50);
check("the old editor element left the log (the re-render rebuilt the rows)", el7.isConnected, false);
check("the re-rendered row has no editor marker", queuedRows()[0].classList.contains("msg-queued-editing"), false);
check("the hold was released on abandon", state.lastHold, false);

console.log("scenario 8: the hold's own echo re-render must not tear down the editor");
// The repro (user report: "the composer immediately flashes back to the
// unedited state"): the server broadcasts the hold's own nudge to ALL
// clients — including the one that sent the hold — and the "queue" nudge
// handler re-renders the queue one round-trip after the editor opens.
// The pre-fix renderQueuedRows tore the editor down there (released the
// hold). The fix: an in-progress editor is repainted in place on a
// re-render that still shows its row — value, caret, focus, hold.
state.queue = [{ id: 21, content: "echo me", images: [], location: null, held: false }];
await window.__renderQueuedRows();
const el8 = queuedRows()[0];
window.__startQueueEdit(state.queue[0], el8, el8.querySelector(".bubble"));
await sleep(20);
check("the editor is open (marker + hold)", el8.classList.contains("msg-queued-editing") && state.lastHold === true, true);
state.queue[0].held = true; // the server marked the row held
await window.__renderQueuedRows(); // the hold-echo nudge's body
const q8 = queuedRows();
const el8b = q8[0];
const ta8 = el8b ? el8b.querySelector("textarea.msg-queued-edit") : null;
check("the editor survived the hold-echo re-render", !!ta8, true);
check("the editor marker survived", el8b ? el8b.classList.contains("msg-queued-editing") : null, true);
check("the hold was NOT released (the editor still owns the row)", state.lastHold, true);
check("exactly one queued row (rebuilt in place, no stray duplicate)", q8.length, 1);

console.log("scenario 9: typed text + the caret survive the re-render");
if (ta8) {
  ta8.value = "echo me, with an edit";
  ta8.focus();
  ta8.setSelectionRange(11, 11);
}
await window.__renderQueuedRows(); // any nudge (any client) while typing
const q9 = queuedRows();
const ta9 = q9[0] ? q9[0].querySelector("textarea.msg-queued-edit") : null;
check("the typed value survived", ta9 ? ta9.value : null, "echo me, with an edit");
check("the caret position survived", ta9 ? [ta9.selectionStart, ta9.selectionEnd] : null, [11, 11]);

console.log("scenario 10: the row leaving the queue releases the hold (delivery)");
state.queue = []; // the head was delivered
await window.__renderQueuedRows();
check("the editor is gone with its row", !!document.querySelector("textarea.msg-queued-edit"), false);
check("the hold was released on delivery", state.lastHold, false);
check("no queued rows", queuedRows().length, 0);

console.log("scenario 11: leaving the conversation releases the hold on the OLD conversation");
// The secondary bug: the editor's hold belongs to the conversation being
// LEFT — openConversation flips convID before the async re-render lands,
// so the pre-fix release went to the NEW conversation (a 404, swallowed)
// and the held head stayed held on every device. abandonQueueEdit
// releases it directly against the old id, synchronously, on the way out.
state.messages.c2 = [];
state.queueC2 = [];
state.queue = [{ id: 31, content: "conv one row", images: [], location: null, held: false }];
await window.__renderQueuedRows();
const el11 = queuedRows()[0];
window.__startQueueEdit(state.queue[0], el11, el11.querySelector(".bubble"));
await sleep(20);
check("the editor is open on c", el11.classList.contains("msg-queued-editing") && state.lastHold === true, true);
window.mainView.open("c2");
await sleep(50);
check("the hold was released against the OLD conversation", [state.lastHoldConv, state.lastHold], ["c", false]);
check("no editor survived into the new conversation", !!document.querySelector(".msg-queued-edit"), false);

console.log("scenario 12: multiple queued rows keep queue order in the log");
// The tail-invariant wrapper (chatLog.appendChild) re-appends the queued
// elements after every append. With SEVERAL rows the pre-fix re-append
// order scrambled them: the new node was appended BEFORE the re-appends,
// and each re-append moves to the end — 3 rows landed 3,1,2 (functionally
// latent: the in-stream pull disambiguates rows by content, so delivery
// still worked — but the rows visibly rendered out of order). The fix:
// re-append ALL queued elements unconditionally in array order (stable),
// so the log's tail is always queue order.
state.queueC2 = [
  { id: 41, content: "first", images: [], location: null, held: false },
  { id: 42, content: "second", images: [], location: null, held: false },
  { id: 43, content: "third", images: [], location: null, held: false }
];
await window.__renderQueuedRows();
const q12 = queuedRows();
check("three queued rows rendered", q12.length, 3);
check("the DOM order is queue order (41,42,43)",
  q12.map((el) => el.getAttribute("data-qid")),
  ["41", "42", "43"]);
// An interposed append (a mid-turn tool row) keeps them in order below it.
const toolRow12 = document.createElement("div");
toolRow12.className = "msg msg-tool";
log.appendChild(toolRow12);
check("after an interposed append the rows are still 41,42,43 below it",
  queuedRows().map((el) => el.getAttribute("data-qid")),
  ["41", "42", "43"]);

console.log("scenario 13: a busy send response cannot render into another conversation");
state.queue = [];
state.queueC2 = [];
state.messages.c1 = [];
state.messages.c2 = [{ seq: 1, role: "user", content: "right chat history", created_at: "2026-12-24T00:00:00Z" }];
window.mainView.open("c1");
await sleep(80);
const wrongQueue = [{ id: 91, content: "wrong chat user row", images: [], location: null, held: false }];
state.queue = wrongQueue;
state.busy = true;
state.busyResponse = () => new Promise((resolve) => setTimeout(() => resolve(jsonResp({ queued: true, queue: wrongQueue })), 60));
document.getElementById("message").value = "wrong chat user row";
const pendingSend = window.__sendChat();
await sleep(10);
window.mainView.open("c2");
await sleep(80);
await pendingSend;
await sleep(50);
check("the old conversation's queued row does not render in the new conversation", queuedRows().some((el) => el.textContent.includes("wrong chat user row")), false);
check("the new conversation's history remains", log.textContent.includes("right chat history"), true);
state.busyResponse = null;
state.busy = false;

console.log("");
if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);
