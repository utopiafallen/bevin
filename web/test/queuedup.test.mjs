// The sent-row double-render contract.
//
// The reported bug (user, 2026-12-16): the sent user message appears
// TWICE — two identical settled rows, ~1 s apart — when the model
// selector is opened (its scroll pin applies the deferred doSync).
//
// The real root cause is a two-connection race the model selector only
// coincides with (it is clicked while the user waits at turn start):
// the delivery "queue" nudge (the event channel) and the "user" stream
// event (the turn's stream socket) tag the optimistic row at different
// instants. pullNewUserRows takes its onScreen snapshot SYNCHRONOUSLY
// when the nudge is processed — if the "user" event has not been
// processed yet (it is a microtask on the other connection), the
// snapshot PREDATES the tag; the pull's .then runs AFTER the tag:
// the untagged-row adoption is skipped (the row is tagged now), the
// stale snapshot misses it, and the persisted row is rendered a SECOND
// time. The post-turn doSync never merged the pair: its seqEx dedupe
// finds the first tagged row and stops (no same-seq twin pruning for
// user rows), so the duplicate persists.
//
// This file pins the three fixes:
//   1. pullNewUserRows: a LIVE same-seq re-check right before a row
//      would be rendered (the snapshot is a fast path, the live log is
//      the truth) — scenarios A and B (both FAIL without the fix).
//   2. solidifyQueuedRow: the in-place swap creates the .when the chip
//      never had — a delivered row shows its persisted time like a
//      fresh load would render it — scenario C (the ts check FAILS
//      without the fix).
//   3. doSync: a same-seq user row already on screen prunes its twins
//      — the self-heal that repairs an already-duplicated pair (the
//      shape of the reported screenshot) on the next sync —
//      scenario D (FAILS without the fix).
//   E is the control (nudge processed after the tag): clean on both
//   sides — a regression guard.
//
// Run: cd web/test && node queuedup.test.mjs

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const staticDir = path.join(path.dirname(fileURLToPath(import.meta.url)), "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

html = html.replace(
  "    function openEventChannel() {",
  "    window.__openEventChannel = openEventChannel;\n    function openEventChannel() {"
);
html = html.replace(
  "    function closeEventChannel() {",
  "    window.__closeEventChannel = closeEventChannel;\n    function closeEventChannel() {"
);
html = html.replace(
  "    async function sendChat() {",
  "    window.__sendChat = sendChat;\n    async function sendChat() {"
);
html = html.replace(
  "    var streamingConvs = {};",
  "    var streamingConvs = {}; window.__streamingConvs = streamingConvs;"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// ---- the scriptable network ----
const state = {
  list: [],
  messages: {}, // id -> rows (/messages)
  queue: {} // id -> queued rows
};
let streamCtl = null;
let busySend = false;
let msgDelay = 0; // ms — held /messages responses (the in-flight window)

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

const delay = (ms) =>
  ms > 0 ? new Promise((r) => setTimeout(r, ms)) : Promise.resolve();

const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  if (method === "POST") {
    const sendMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages\/stream$/);
    if (sendMatch) {
      if (busySend) {
        return {
          ok: true,
          status: 200,
          headers: { get: () => "application/json" },
          json: async () => ({ queued: true, queue: state.queue[sendMatch[1]] || [] })
        };
      }
      if (streamCtl) return sseResp(streamCtl);
      return { ok: false, status: 409, json: async () => ({ error: "busy" }), text: async () => "" };
    }
    return { ok: false, status: 405, json: async () => ({}), text: async () => "" };
  }
  if (u === "/api/me") {
    return { ok: true, status: 200, json: async () => ({ handle: "tester", role: "admin" }) };
  }
  const msgMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages\?/);
  if (msgMatch) {
    const rows = state.messages[msgMatch[1]] || [];
    await delay(msgDelay);
    return {
      ok: true,
      status: 200,
      json: async () => ({ messages: rows, pending_agent_messages: [] })
    };
  }
  const qMatch = u.match(/^\/api\/conversations\/([^/?]+)\/queue$/);
  if (qMatch) {
    const rows = state.queue[qMatch[1]] || [];
    return { ok: true, status: 200, json: async () => ({ queue: rows }) };
  }
  const metaMatch = u.match(/^\/api\/conversations\/([^/?]+)$/);
  if (metaMatch) {
    return {
      ok: true,
      status: 200,
      json: async () => ({
        conversation: { display_name: "M1", reasoning_effort: "", workspace_id: "", purpose: "", title: "New conversation" },
        context: { tokens: 0, max_tokens: 100 }
      })
    };
  }
  if (u === "/api/conversations") {
    return { ok: true, status: 200, json: async () => ({ conversations: state.list || [] }) };
  }
  if (u === "/api/models" || u === "/api/models/model" || u.startsWith("/api/models?")) {
    return { ok: true, status: 200, json: async () => ({ models: [] }) };
  }
  return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
};

function installEventSource(window) {
  window.EventSource = class {
    constructor(url) {
      this.url = url;
      this._listeners = {};
      window.__es = this;
    }
    addEventListener(type, fn) {
      (this._listeners[type] = this._listeners[type] || []).push(fn);
    }
    removeEventListener() {}
    close() {
      this._closed = true;
    }
    fire(type, payload) {
      (this._listeners[type] || []).forEach((fn) => fn({ data: JSON.stringify(payload) }));
    }
  };
}

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:1987/",
  runScripts: "dangerously",
  pretendToBeVisual: true,
  virtualConsole: vc,
  beforeParse(window) {
    window.requestAnimationFrame = (cb) => {
      cb();
      return 0;
    };
    window.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} });
    window.TextEncoder = TextEncoder;
    window.TextDecoder = TextDecoder;
    window.fetch = fetchImpl;
    window.scrollTo = () => {};
    window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
    installEventSource(window);
  }
});
const { window } = dom;
const { document } = window;
window.fetch = fetchImpl;

let failures = 0;
function check(label, actual, want) {
  const ok = JSON.stringify(actual) === JSON.stringify(want);
  if (!ok) failures++;
  console.log((ok ? "ok   " : "FAIL ") + label + (ok ? "" : "   got=" + JSON.stringify(actual) + " want=" + JSON.stringify(want)));
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const mainLog = () => document.getElementById("chatLog");
// Queued rows live in the composer strip, never the log.
const queuedCount = () => document.getElementById("queueStrip").querySelectorAll(".msg-queued").length;
const pressEnter = () =>
  document.getElementById("message").dispatchEvent(
    new window.KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true })
  );
// class@seq[.when text] per row — the double-bubble shape check.
const detail = (log) =>
  Array.prototype.map.call((log || mainLog()).children, (el) => {
    const cls = Array.prototype.map.call(el.classList, (c) => c.replace("msg-", "")).join(".").replace(/^msg\./, "");
    const seq = el.getAttribute("data-seq");
    const w = el.querySelector(".when");
    return cls + (seq ? "@" + seq : "") + (w ? "[" + w.textContent + "]" : "[--]");
  });
// Plain (settled) user rows with the text.
const plainUser = (log, needle) =>
  Array.prototype.slice
    .call((log || mainLog()).querySelectorAll(".msg-user"))
    .filter((el) => !el.classList.contains("msg-queued"))
    .filter((el) => el.textContent.indexOf(needle) >= 0).length;
// The .when text of the first plain user row with the text ("" when the
// row has no timestamp element — the chip shape).
const plainUserTs = (log, needle) => {
  const row = Array.prototype.slice
    .call((log || mainLog()).querySelectorAll(".msg-user"))
    .filter((el) => !el.classList.contains("msg-queued"))
    .filter((el) => el.textContent.indexOf(needle) >= 0)[0];
  const w = row && row.querySelector(".when");
  return w ? w.textContent : "";
};

await sleep(50);
window.__closeEventChannel();
window.nudgeWatchdogMs = 20;
window.nudgeLivenessMs = 400;
window.__openEventChannel();
const es = () => window.__es;
const ping = () => es().fire("ping", {});
const liveSleep = async (ms) => {
  for (let t = 0; t < ms; t += 15) {
    ping();
    await sleep(15);
  }
};

const openConv = async (id) => {
  window.mainView.open(id);
  await liveSleep(80);
};
const startTurn = async (text) => {
  streamCtl = sseStream(null);
  document.getElementById("message").value = text;
  pressEnter();
};
const endTurn = async (payload) => {
  streamCtl.push(sse("done", payload));
  streamCtl.close();
  streamCtl = null;
  await liveSleep(450);
};

// ---- A: the pin — turn-start send, the delivery "queue" nudge
// processed BEFORE the "user" stream event (the snapshot predates the
// tag; the pull's .then runs after it). Pre-fix: the optimistic row
// (tagged) + a second rendered row (same seq) — the reported shape.
state.list.push({ id: "c1", title: "c1", max_display_seq: 0, last_activity_at: "2026-12-16 00:00:00" });
state.messages.c1 = [];
state.queue.c1 = [];
console.log("A: turn-start send, nudge snapshot pre-tag (the race)");
await openConv("c1");
await startTurn("report");
await liveSleep(40);
// enqueue nudge (the pull sees no row yet)
es().fire("queue", { conversation_id: "c1" });
// the turn starts: the user row persists; the "message" nudge queues a
// sync; the DELIVERY "queue" nudge fires — processed NOW (synchronous
// snapshot, the "user" event's microtask has not run yet)...
state.messages.c1 = [{ seq: 1, role: "user", content: "report", created_at: "2026-12-16T00:05:11Z" }];
es().fire("message", { conversation_id: "c1", seq: 1 });
es().fire("queue", { conversation_id: "c1" });
// ...and the "user" stream event lands (microtask) — tags the row.
streamCtl.push(sse("user", { seq: 1, queue_row: 51 }));
streamCtl.push(sse("reply_start", {}));
streamCtl.push(sse("message", { delta: "working" }));
await liveSleep(120);
console.log("A detail: " + JSON.stringify(detail()));
check("A: exactly one settled row", plainUser(mainLog(), "report"), 1);
check("A: no queued rows", queuedCount(mainLog()), 0);
check("A: the row carries its seq", mainLog().querySelector('[data-seq="1"]') !== null, true);
check("A: the row carries a timestamp", plainUserTs(mainLog(), "report") !== "", true);
await endTurn({ reply: "working", reply_seq: 2, newest_seq: 2, seqs: [1, 2], usage: { total_tokens: 1 } });
check("A: the turn-end sync leaves exactly one row", plainUser(mainLog(), "report"), 1);
console.log("A settled: " + JSON.stringify(detail()));

// ---- B: the same race with an explicit in-flight window — the
// "user" event lands while the nudge's pull is still fetching.
state.list.push({ id: "c2", title: "c2", max_display_seq: 0, last_activity_at: "2026-12-16 00:01:00" });
state.messages.c2 = [];
state.queue.c2 = [];
console.log("B: turn-start send, user event mid-pull");
await openConv("c2");
await startTurn("report");
await liveSleep(40);
msgDelay = 80; // the nudge's pull stays in flight...
es().fire("queue", { conversation_id: "c2" });
await sleep(20);
state.messages.c2 = [{ seq: 1, role: "user", content: "report", created_at: "2026-12-16T00:05:11Z" }];
es().fire("message", { conversation_id: "c2", seq: 1 });
streamCtl.push(sse("user", { seq: 1, queue_row: 51 })); // ...while this tags the row
es().fire("queue", { conversation_id: "c2" }); // the delivery nudge's own pull, too
streamCtl.push(sse("reply_start", {}));
streamCtl.push(sse("message", { delta: "working" }));
await liveSleep(200);
msgDelay = 0;
console.log("B detail: " + JSON.stringify(detail()));
check("B: exactly one settled row", plainUser(mainLog(), "report"), 1);
check("B: no queued rows", queuedCount(mainLog()), 0);
await endTurn({ reply: "working", reply_seq: 2, newest_seq: 2, seqs: [1, 2], usage: { total_tokens: 1 } });
check("B: the turn-end sync leaves exactly one row", plainUser(mainLog(), "report"), 1);
console.log("B settled: " + JSON.stringify(detail()));

// ---- C: the mid-turn steering delivery (the tool-batch tail) — the
// chip solidifies IN PLACE into the delivered row, and that row must
// carry a timestamp (the chip never had a .when; a fresh load would
// render the persisted time — the swap cannot drop it).
state.list.push({ id: "c3", title: "c3", max_display_seq: 0, last_activity_at: "2026-12-16 00:02:00" });
state.messages.c3 = [
  { seq: 1, role: "user", content: "one", created_at: "2026-12-16T00:02:00Z" },
  { seq: 2, role: "assistant", content: "answering one", created_at: "2026-12-16T00:02:05Z" }
];
state.queue.c3 = [];
console.log("C: mid-turn steering delivery — the swap keeps the timestamp");
await openConv("c3");
busySend = true;
streamCtl = sseStream(sse("user", { seq: 1 }) + sse("reply_start", {}) + sse("message", { delta: "answering one" }));
document.getElementById("message").value = "one";
pressEnter();
await liveSleep(60);
streamCtl.push(sse("message", { delta: "answering one" }));
await liveSleep(40);
// the steering send: busy -> queued row (seq 3 = checkin, 4 = the row)
state.queue.c3 = [{ id: 71, content: "steer", images: [], location: null, held: false }];
document.getElementById("message").value = "steer";
pressEnter();
await liveSleep(40);
check("C: the mid-turn send renders as the queued row", queuedCount(mainLog()), 1);
// the tool-batch tail delivers it
state.messages.c3 = [
  { seq: 1, role: "user", content: "one", created_at: "2026-12-16T00:02:00Z" },
  { seq: 2, role: "assistant", content: "answering one", created_at: "2026-12-16T00:02:05Z" },
  { seq: 3, role: "user", content: "steer", created_at: "2026-12-16T00:02:30Z" },
  { seq: 4, role: "user", content: "steer", created_at: "2026-12-16T00:02:31Z" }
];
es().fire("message", { conversation_id: "c3", seq: 3 });
es().fire("message", { conversation_id: "c3", seq: 4 });
es().fire("queue", { conversation_id: "c3" });
await liveSleep(120);
state.queue.c3 = [];
// the turn continues to its reply
state.messages.c3.push({ seq: 5, role: "assistant", content: "answer to steer", created_at: "2026-12-16T00:02:40Z" });
streamCtl.push(sse("reply_start", {}));
streamCtl.push(sse("message", { delta: "answer to steer" }));
await endTurn({ reply: "answer to steer", reply_seq: 5, newest_seq: 5, seqs: [1, 2, 3, 4, 5], usage: { total_tokens: 1 } });
busySend = false;
console.log("C settled: " + JSON.stringify(detail()));
check("C: exactly one settled steering row", plainUser(mainLog(), "steer"), 2); // checkin (3) + delivered (4)
check("C: the delivered row (seq 4) has a timestamp", plainUserTs(mainLog(), "steer") !== "", true);
const row4 = mainLog().querySelector('[data-seq="4"]');
check("C: the seq-4 row is settled (not a chip)", row4 !== null && !row4.classList.contains("msg-queued"), true);
check("C: the seq-4 row carries a .when", row4 !== null && row4.querySelector(".when") !== null, true);
check("C: no queued rows remain", queuedCount(mainLog()), 0);

// ---- D: the self-heal — a pair already duplicated (the shape of the
// reported screenshot: an older build rendered the twin) is pruned to
// one row by the next doSync.
state.list.push({ id: "c4", title: "c4", max_display_seq: 0, last_activity_at: "2026-12-16 00:03:00" });
state.messages.c4 = [];
state.queue.c4 = [];
console.log("D: the already-duplicated pair self-heals on the next sync");
await openConv("c4");
await startTurn("report");
await liveSleep(40);
state.messages.c4 = [{ seq: 1, role: "user", content: "report", created_at: "2026-12-16T00:05:11Z" }];
es().fire("message", { conversation_id: "c4", seq: 1 });
streamCtl.push(sse("user", { seq: 1, queue_row: 61 }));
streamCtl.push(sse("reply_start", {}));
streamCtl.push(sse("message", { delta: "working" }));
await liveSleep(60);
await endTurn({ reply: "working", reply_seq: 2, newest_seq: 2, seqs: [1, 2], usage: { total_tokens: 1 } });
check("D: pre-state — one row", plainUser(mainLog(), "report"), 1);
// simulate the stuck twin an older build left behind: a second
// settled row with the same seq below the tagged one.
const survivor = mainLog().querySelector('[data-seq="1"]');
const twin = document.createElement("div");
twin.className = "msg msg-user";
twin.setAttribute("data-seq", "1");
twin.innerHTML =
  '<div class="msg-head"><span class="who">bevin</span><span class="when">12/15/2026, 4:05:11 PM</span></div>' +
  '<div class="bubble md-bubble">report</div>';
survivor.parentNode.insertBefore(twin, survivor.nextSibling);
check("D: the twin is on screen (the stuck state)", plainUser(mainLog(), "report"), 2);
// the next "message" nudge -> doSync. Its seq must beat the view's
// watermark (seq 2 from the done payload) or the handler drops it as
// "already rendered" — the real-world trigger is the NEXT turn's rows
// persisting (any seq newer than the last one this tab saw).
es().fire("message", { conversation_id: "c4", seq: 3 });
await liveSleep(450);
check("D: the sync prunes the twin", plainUser(mainLog(), "report"), 1);
check("D: the surviving row keeps its seq", mainLog().querySelector('[data-seq="1"]') !== null, true);
check("D: the surviving row has a timestamp", plainUserTs(mainLog(), "report") !== "", true);
console.log("D settled: " + JSON.stringify(detail()));

// ---- E: the control — the nudge processed AFTER the tag (the
// snapshot sees the tagged row): clean on both sides of the fix.
state.list.push({ id: "c5", title: "c5", max_display_seq: 0, last_activity_at: "2026-12-16 00:04:00" });
state.messages.c5 = [];
state.queue.c5 = [];
console.log("E: control — nudge snapshot post-tag");
await openConv("c5");
await startTurn("report");
await liveSleep(40);
es().fire("queue", { conversation_id: "c5" }); // the enqueue nudge (no row yet)
await sleep(20);
state.messages.c5 = [{ seq: 1, role: "user", content: "report", created_at: "2026-12-16T00:05:11Z" }];
es().fire("message", { conversation_id: "c5", seq: 1 });
streamCtl.push(sse("user", { seq: 1, queue_row: 71 })); // tag FIRST...
await liveSleep(40); // ...so the next snapshot post-dates it
es().fire("queue", { conversation_id: "c5" }); // the delivery nudge
streamCtl.push(sse("reply_start", {}));
streamCtl.push(sse("message", { delta: "working" }));
await liveSleep(120);
console.log("E detail: " + JSON.stringify(detail()));
check("E: exactly one settled row", plainUser(mainLog(), "report"), 1);
check("E: no queued rows", queuedCount(mainLog()), 0);
await endTurn({ reply: "working", reply_seq: 2, newest_seq: 2, seqs: [1, 2], usage: { total_tokens: 1 } });
check("E: the turn-end sync leaves exactly one row", plainUser(mainLog(), "report"), 1);

console.log("");
if (jsdomErrors.length) {
  console.log("jsdom errors: " + jsdomErrors.length);
  jsdomErrors.slice(0, 10).forEach((e) => console.log("  " + e));
}
console.log(failures ? failures + " check(s) failed" : "all checks passed");
process.exit(failures ? 1 : 0);

