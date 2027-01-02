// The thread-pane send bugs (user reports, 2026-12-09):
//  1. "The first chat message in a thread chat pane shows as both sent
//     and queued." The send enqueues its row server-side (the nudge
//     fires), but the "user" stream event that tags the optimistic row
//     only fires at DELIVERY — when the turn starts. While the turn
//     waits for a model slot, the queue's HEAD is this send's own
//     message, and the queued-rows render drew it a second time (the
//     untagged optimistic row on screen IS its live render). The render
//     now skips the head while a local stream owns the conversation's
//     tail and the row is still untagged; at delivery the "user" event
//     tags the row and the nudge re-render finds an empty queue.
//  2. "The model selector in the thread chat pane does not respect the
//     active selection." The fork inherited the parent's model (the
//     draft commit sent no model), so the pane's pick (pendingModelID,
//     set while convID is null) was silently discarded and the meta
//     reload snapped the chip back to the parent's model. The commit
//     now carries the pane's pick (model_id + reasoning_effort, the
//     same way a new chat rides its pick on the create) and the server
//     pins it on the thread (display-name or concrete id, pre-checked
//     the way the create is).
//  3. (Found while testing 1.) A conversation opened with a
//     non-empty queue lost its WHOLE history: open() renders the
//     queued rows, and loadHistory's "chat started meanwhile" guard
//     (chatLog.children.length > 0) read the queued rows as chat rows
//     and skipped the render. The guard now ignores .msg-queued rows
//     (the history lands above them; the append wrapper keeps the
//     tail invariant).
//  4. User report (2026-12-09): "the queued user message renders in
//     between the assistant response and tool call chips whereas i
//     would expect the user message to render before the assistant
//     response." A send enqueued mid-turn is delivered at the batch
//     tail; the in-stream pull renders it and places it with
//     placeRowGroup (before the first on-screen row with a HIGHER
//     seq). When the pull's fetch resolves after the NEXT reply has
//     started streaming, that reply's row is still UNTAGGED (the seq
//     is unknown until done) and invisible to the rule, while its
//     tool chip IS tagged (the carrier's seq, stamped at render) and
//     outranks the delivered row — the row wedges between the live
//     reply and its chips. The in-stream pull now uses
//     placePulledUserRow: the delivered row is newer than every
//     tagged on-screen row, so it belongs above the live tail —
//     insert before the head of the contiguous run of rows that are
//     untagged (live) or carry a higher seq (the live message's
//     chips). doSync keeps placeRowGroup (it runs only with no local
//     stream — no untagged live tail to reason about).
//
// Harness: jsdom + a scriptable fetch, the real index.html with
// markdown.js inlined (the threadpane.test.mjs pattern).
//
// Run:
//   cd web/test
//   node threadsend.test.mjs
// Node >= 18. Exit code 0 = pass, 1 = a check failed, 2 = a seam
// did not land.

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const staticDir = path.join(path.dirname(fileURLToPath(import.meta.url)), "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

// Test seams. Each makeChatView instance re-captures ITS closure on
// creation, so after the thread view exists these point at the thread
// view (the main view's captures are replaced).
html = html.replace(
  "    async function refreshHistory() {",
  "    window.__refreshHistory = refreshHistory;\n    async function refreshHistory() {"
);
html = html.replace(
  "    async function sendChat() {",
  "    window.__sendChat = sendChat;\n    async function sendChat() {"
);
html = html.replace(
  "    async function selectModel(next) {",
  "    window.__selectModel = selectModel;\n    async function selectModel(next) {"
);
html = html.replace(
  "    function renderQueuedRows(rows, version, optimisticRow) {",
  "    window.__renderQueuedRows = renderQueuedRows;\n    function renderQueuedRows(rows, version, optimisticRow) {"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// ---- the scriptable network ----
const state = {
  list: [],
  messages: {}, // id -> rows
  queue: {}, // id -> queued rows (the undelivered tail)
  meta: {} // id -> {display_name, reasoning_effort}
};
const forkBodies = []; // the draft commits' POST bodies
let streamCtl = null; // the held send stream (scenario 1)
let busySend = false; // a turn is in flight: a new send gets the queue state (JSON)
let msgHold = null; // when set, /messages fetches wait on it (scenario 4's delayed pull)

const enc = new TextEncoder();
function sse(name, payload) {
  return "event: " + name + "\ndata: " + JSON.stringify(payload) + "\n\n";
}
function sseStream(initial) {
  const chunks = [];
  let resolveRead = null;
  let closed = false;
  const wake = () => {
    if (resolveRead) {
      const r = resolveRead;
      resolveRead = null;
      r();
    }
  };
  const push = (text) => {
    chunks.push(enc.encode(text));
    wake();
  };
  const close = () => {
    closed = true;
    wake();
  };
  const reader = {
    read: async () => {
      while (!chunks.length) {
        if (closed) return { done: true, value: undefined };
        await new Promise((r) => {
          resolveRead = r;
        });
      }
      return { done: false, value: chunks.shift() };
    }
  };
  if (initial) push(initial);
  return { reader, push, close };
}
const sseResp = (s) => ({
  ok: true,
  status: 200,
  headers: { get: () => "text/event-stream" },
  body: { getReader: () => s.reader }
});

const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  if (method === "POST") {
    const forkMatch = u.match(/^\/api\/conversations\/([^/?]+)\/threads$/);
    if (forkMatch) {
      forkBodies.push(JSON.parse(opts.body));
      const s = sseStream(
        sse("created", { id: "t9", origin_seq: 1, title: "thread" }) + sse("done", {})
      );
      s.close();
      return sseResp(s);
    }
    const sendMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages\/stream$/);
    if (sendMatch) {
      if (busySend) {
        // The turn is pending/running: the server enqueued the message
        // and answers with the queue state (JSON, not a stream).
        return {
          ok: true,
          status: 200,
          headers: { get: () => "application/json" },
          json: async () => ({ queued: true, queue: state.queue[sendMatch[1]] || [] })
        };
      }
      if (streamCtl) return sseResp(streamCtl); // the held stream (scenario 1)
      const s = sseStream(
        sse("user", { seq: 1 }) + sse("message", { delta: "in thread" }) +
          sse("done", { reply: "in thread", reply_seq: 1, newest_seq: 1, usage: { total_tokens: 1 } })
      );
      s.close();
      return sseResp(s);
    }
    return { ok: false, status: 405, json: async () => ({}), text: async () => "" };
  }
  if (msgHold) await msgHold.promise;
  const msgMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages\?/);
  if (msgMatch) {
    return {
      ok: true,
      status: 200,
      json: async () => ({ messages: state.messages[msgMatch[1]] || [], pending_agent_messages: [] })
    };
  }
  const qMatch = u.match(/^\/api\/conversations\/([^/?]+)\/queue$/);
  if (qMatch) {
    return { ok: true, status: 200, json: async () => ({ queue: state.queue[qMatch[1]] || [] }) };
  }
  const metaMatch = u.match(/^\/api\/conversations\/([^/?]+)$/);
  if (metaMatch) {
    const id = metaMatch[1];
    const m = state.meta[id] || { display_name: "M1", reasoning_effort: "" };
    return {
      ok: true,
      status: 200,
      json: async () => ({
        conversation: {
          display_name: m.display_name,
          reasoning_effort: m.reasoning_effort,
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
  if (u === "/api/models" || u === "/api/models/model" || u.startsWith("/api/models?")) {
    return { ok: true, status: 200, json: async () => ({ models: [] }) };
  }
  return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
};

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:1987/",
  runScripts: "dangerously",
  pretendToBeVisual: true,
  virtualConsole: vc,
  beforeParse(window) {
    // Synchronous rAF: the streamed content paints immediately (the
    // real browser's 16 ms throttle is invisible to the scenario's
    // waits) — a multi-batch carrier carries its content into the
    // post-stream sync, like in the browser.
    window.requestAnimationFrame = (cb) => { cb(); return 0; };
    window.matchMedia = () => ({
      matches: false,
      addEventListener() {},
      removeEventListener() {},
      addListener() {},
      removeListener() {}
    });
    // The SSE readers decode with TextDecoder (jsdom lacks it).
    window.TextEncoder = TextEncoder;
    window.TextDecoder = TextDecoder;
    window.fetch = async () => ({ ok: false, status: 404, json: async () => ({}), text: async () => "" });
    window.scrollTo = () => {};
    window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  }
});
const { window } = dom;
const { document } = window;
window.fetch = fetchImpl;

for (const seam of ["__refreshHistory", "__sendChat", "__selectModel", "__renderQueuedRows"]) {
  if (typeof window[seam] !== "function") {
    console.error("FATAL: the " + seam + " seam did not land");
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
const mainLog = () => document.getElementById("chatLog");
const paneLog = () => document.getElementById("threadPane").querySelector(".chat-log");
// Queued rows live in the composer strip, never the log.
const queuedCount = () => document.getElementById("queueStrip").querySelectorAll(".msg-queued").length;
const userRows = (log) => Array.prototype.slice.call(log.querySelectorAll(".msg-user"));
const paneChip = () => {
  const l = document.getElementById("threadPane").querySelector(".model-chip-btn .m-name");
  return l ? l.textContent : null;
};

await sleep(50);

// ---- scenario 1: the send's own row is not drawn twice while the
// turn waits (the queue nudge must skip the in-flight head).
state.list = [{ id: "c", title: "conv", max_display_seq: 2, last_activity_at: "2026-12-09 03:00:00" }];
state.messages.c = [
  { seq: 1, role: "user", content: "one", created_at: "2026-12-09T03:00:00Z" },
  { seq: 2, role: "assistant", content: "two", created_at: "2026-12-09T03:00:30Z" }
];
// The queue is EMPTY until the send's row lands in it (the server
// enqueues before answering, then nudges).
state.queue.c = [];

window.mainView.open("c");
await sleep(80);

console.log("scenario 1: the send's own row is not drawn twice");
check("the history landed (2 rows)", mainLog().children.length, 2);
// Control: a queued row (e.g. from another device) renders with no
// stream active (the normal case).
state.queue.c = [{ id: 91, content: "elsewhere", images: [], location: null, held: false }];
await window.__renderQueuedRows();
check("no stream: the queued row renders", queuedCount(mainLog()), 1);
check("...in the strip, with the history untouched in the log", document.getElementById("queueStrip").querySelector(".msg-queued") !== null && !mainLog().querySelector(".msg-queued"), true);
// Back to the real flow: the queue is empty until THIS send's row
// lands in it (the server enqueues before answering, then nudges).
state.queue.c = [];
await window.__renderQueuedRows([]);
check("the clear re-render drops it", queuedCount(mainLog()), 0);

// The held stream: the send's POST is accepted (row enqueued, nudge
// fired) but the turn has not started — no "user" event yet.
streamCtl = sseStream(null);
document.getElementById("message").value = "steer me";
const sendP = window.__sendChat();
await sleep(60);

check("the optimistic row rendered pre-fetch (queue was empty)", userRows(mainLog()).length, 2);
state.queue.c = [{ id: 91, content: "steer me", images: [], location: null, held: false }];
await window.__renderQueuedRows(); // the enqueue nudge
check("stream active + row untagged: the head is NOT drawn as a queued row", queuedCount(mainLog()), 0);
check("...and the message appears exactly once (the sent row)", userRows(mainLog()).length, 2);
const sentText = userRows(mainLog()).map((r) => (r.querySelector(".msg-content") || r).textContent).join("|");
check("the on-screen row carries the sent text", sentText.indexOf("steer me") >= 0, true);

// Delivery: the turn starts (the "user" event tags the row, the head
// is popped) and the turn completes.
state.queue.c = [];
state.messages.c.push({ seq: 3, role: "user", content: "steer me", created_at: "2026-12-09T03:01:00Z" });
streamCtl.push(sse("user", { seq: 3 }));
streamCtl.push(sse("message", { delta: "steered" }));
streamCtl.push(sse("done", { reply: "steered", reply_seq: 3, newest_seq: 3, usage: { total_tokens: 1 } }));
streamCtl.close();
streamCtl = null;
await sendP;
await sleep(80);

check("after delivery: no queued rows remain", queuedCount(mainLog()), 0);
check("the delivered row is tagged seq 3", !!mainLog().querySelector('[data-seq="3"]'), true);
check("the transcript holds both user rows, no duplicate", userRows(mainLog()).length, 2);
check("the reply landed", mainLog().textContent.indexOf("steered") >= 0, true);

// ---- scenario 2: opening with a non-empty queue keeps the history
// (loadHistory's "chat started meanwhile" guard used to read the
// queued rows as chat rows and skip the whole render).
state.list.push({ id: "d", title: "conv d", max_display_seq: 1, last_activity_at: "2026-12-09 03:20:00" });
state.messages.d = [{ seq: 1, role: "user", content: "d one", created_at: "2026-12-09T03:19:00Z" }];
state.queue.d = [{ id: 95, content: "d queued", images: [], location: null, held: false }];

console.log("scenario 2: opening with a non-empty queue keeps the history");
window.mainView.open("d");
await sleep(80);
check("the history rendered alongside the queued row", userRows(mainLog()).length, 1);
check("the queued row sits in the strip", queuedCount(), 1);
check("the history row keeps its tag", !!mainLog().querySelector('[data-seq="1"]'), true);

// ---- scenario 3: the draft commit pins the pane's model pick.
state.list.push({ id: "p", title: "parent", max_display_seq: 1, last_activity_at: "2026-12-09 03:10:00" });
state.messages.p = [{ seq: 1, role: "user", content: "orig", created_at: "2026-12-09T03:09:00Z" }];
state.messages.t9 = [{ seq: 1, role: "user", content: "orig", created_at: "2026-12-09T03:09:00Z" }];
state.queue.t9 = [];
state.meta.t9 = { display_name: "M2", reasoning_effort: "" }; // the pin took

window.mainView.open("p");
await sleep(80);
const originRow = mainLog().querySelector('[data-seq="1"]');
originRow.setAttribute("data-mid", "77"); // the affordance pass would set this live

console.log("scenario 3: the draft commit pins the pane's pick");
window.openThreadPaneDraft({ parentId: "p", msgId: "77", originSeq: 1, title: "thread" }, originRow);
await sleep(30);

// The pane's pick, made while the draft has no conversation (the new
// chat's pendingModelID path — no PATCH possible yet).
await window.__selectModel("M2");
check("the pane's chip shows the pick while drafting", paneChip(), "M2");

document.getElementById("threadPane").querySelector(".msg-input").value = "first in thread";
await window.__sendChat();
await sleep(80);

check("the commit carried the pick (model_id on the fork POST)", forkBodies.length && forkBodies[0].model_id, "M2");
check("the commit carried the message_id", forkBodies.length && String(forkBodies[0].message_id), "77");
check("after the commit + meta reload the chip KEEPS the pick (no snap-back)", paneChip(), "M2");
check("the pane remembered the thread", JSON.parse(window.localStorage.getItem("bevin-threads") || "{}").p, "t9");
check("the send landed in the thread (the origin row + the sent row)", userRows(paneLog()).length, 2);

// ---- scenario 4: a mid-turn send's delivered row lands above the
// live reply, not wedged between the reply and its chips (the pull's
// fetch resolves after the next reply has started streaming).
state.list.push({ id: "c2", title: "conv 2", max_display_seq: 0, last_activity_at: "2026-12-09 03:30:00" });
state.messages.c2 = [];
state.queue.c2 = [];

console.log("scenario 4: the delivered row belongs above the live tail");
// The pane's send/queue captures point at the thread view (per-view
// seam); drive the main view through its own form (Enter) and its
// own view API.
const pressEnter = () => document.getElementById("message").dispatchEvent(
  new window.KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
window.mainView.open("c2");
await sleep(80);

// Turn one: "one" -> reply "first reply" + a tool batch (carrier seq 2).
streamCtl = sseStream(null); // the held stream for this turn
document.getElementById("message").value = "one";
pressEnter();
await sleep(60);
busySend = true; // from here on this conversation's sends enqueue
streamCtl.push(sse("user", { seq: 1 }));
streamCtl.push(sse("message", { delta: "first reply" }));
streamCtl.push(sse("tool_start", { name: "exec", index: 0 }));
streamCtl.push(sse("tool", { name: "exec", seq: 2, index: 0 }));
streamCtl.push(sse("tool_done", { name: "exec", success: true, index: 0 }));
await sleep(40);
check("batch one settled (user, reply, chip, fresh bubble)",
  Array.prototype.map.call(mainLog().children, (el) => Array.prototype.map.call(el.classList, (c) => c.replace("msg-", "")).join(".").replace(/^msg\./, "")),
  ["user", "assistant", "tool", "assistant"]);

// The mid-turn send: "two" -> the busy answer renders it as the queue's row.
state.queue.c2 = [{ id: 51, content: "two", images: [], location: null, held: false }];
document.getElementById("message").value = "two";
pressEnter();
await sleep(40);
check("the mid-turn send renders as the queued row", queuedCount(mainLog()), 1);
check("...in the strip", document.getElementById("queueStrip").querySelector(".msg-queued") !== null, true);

// The batch tail delivers it (seq 3). HOLD the messages fetch: the
// pull's placement runs only when the fetch resolves, and the turn
// keeps streaming in the meantime.
state.queue.c2 = [];
state.messages.c2 = [
  { seq: 1, role: "user", content: "one", created_at: "2026-12-09T03:30:00Z" },
  { seq: 2, role: "assistant", content: "first reply", created_at: "2026-12-09T03:30:05Z" },
  { seq: 3, role: "user", content: "two", created_at: "2026-12-09T03:30:20Z" }
];
let resolveMsgs;
msgHold = { promise: new Promise((r) => { resolveMsgs = r; }) };
streamCtl.push(sse("user", { seq: 3 }));
// The delivery nudge: the queue re-render AND the in-stream pull
// (both fetches are held until the live tail has grown).
window.mainView.renderQueuedRows();
window.mainView.pullNewUserRows();
await sleep(40);

// The turn continues: reply two streams (carrier seq 4 at its tool issue).
streamCtl.push(sse("message", { delta: "second reply" }));
streamCtl.push(sse("tool_start", { name: "exec", index: 1 }));
streamCtl.push(sse("tool", { name: "exec", seq: 4, index: 1 }));
await sleep(40);

// Now the pull's fetch lands: the delivered row must go ABOVE the
// live tail (reply two + its chip), not between the reply and chip.
resolveMsgs();
msgHold = null;
await sleep(60);

const layout = Array.prototype.map.call(mainLog().children, (el) => {
  const cls = Array.prototype.map.call(el.classList, (c) => c.replace("msg-", "")).join(".").replace(/^msg\./, "");
  const seq = el.getAttribute("data-seq");
  return cls + (seq ? "@" + seq : "");
});
check("the delivered row sits above the live reply (no wedge)",
  layout,
  ["user@1", "assistant", "tool@2", "user@3", "assistant", "tool@4", "assistant"]);
check("the row above reply two is the delivered user row",
  mainLog().querySelectorAll(".msg-user")[1].getAttribute("data-seq"), "3");

// The turn ends; the final sync must not move the row.
state.messages.c2.push(
  { seq: 4, role: "assistant", content: "second reply", created_at: "2026-12-09T03:30:30Z" },
  { seq: 5, role: "assistant", content: "second reply and done.", created_at: "2026-12-09T03:30:40Z" }
);
streamCtl.push(sse("tool_done", { name: "exec", success: true, index: 1 }));
streamCtl.push(sse("message", { delta: " and done." }));
streamCtl.push(sse("done", { reply: "second reply and done.", reply_seq: 5, newest_seq: 5, seqs: [1, 2, 3, 4, 5], usage: { total_tokens: 9 } }));
streamCtl.close();
streamCtl = null;
busySend = false;
await sleep(450); // let the stream settle + the post-stream sync (300 ms debounce) run
const layout2 = Array.prototype.map.call(mainLog().children, (el) => {
  const cls = Array.prototype.map.call(el.classList, (c) => c.replace("msg-", "")).join(".").replace(/^msg\./, "");
  const seq = el.getAttribute("data-seq");
  return cls + (seq ? "@" + seq : "");
});
check("the post-stream sync keeps the placement (and the turn's own reply bubbles — the prune no longer deletes untagged carriers)",
  layout2,
  ["user@1", "assistant", "tool@2", "user@3", "assistant", "tool@4", "assistant@5"]);
check("no queued rows remain", queuedCount(mainLog()), 0);

console.log("");
if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);
