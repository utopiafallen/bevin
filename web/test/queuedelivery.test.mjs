// The queued row's LIVE commit (the user report, reproduced in BOTH the
// main chat and the thread pane — not pane-specific): a send made while a
// turn is busy renders as a queued row; when the turn delivers it, the
// row must commit to a plain user row IN THE SESSION. Before the fix it
// stayed a queued row until the conversation was reopened (the reload's
// loadHistory rendered the persisted plain row and the now-empty queue
// dropped the queued row — so only a reopen "fixed" it).
//
// The server's delivery sequence (the source of truth this harness
// mirrors): a mid-turn delivery (persistDeliveredHead) persists the
// UI-hidden checkin row, then the delivered user row, then marks the
// queue row delivered — and each persisted row fires a "message" nudge
// (AfterAppend) plus a final "queue" nudge (the delivery hook). A
// turn-START delivery (the queued row IS the next turn's input) persists
// the user row + fires the "user" stream event (queue_row) + marks +
// fires the "queue" nudge; when THIS tab's send got the busy JSON
// answer there is no stream socket for that turn, so the row must
// arrive via the "message" nudge's sync.
//
// The in-stream pull (pullNewUserRows, run by the "queue" nudge while a
// local stream owns the tail) is the ONLY live-commit path during a
// stream; the "message" nudge's sync is the no-stream path. Both must
// land the plain row WITHOUT a reopen.
//
// Scenarios: A = a mid-turn delivery whose nudges land (the normal
// path — pins the in-stream pull); B = a turn-start delivery (pins the
// nudge sync); C = a mid-turn delivery whose nudges are LOST (the
// reported repro — the fix: re-render the queue, pulling its state, at
// EVERY stream end); D = a SILENT channel death (dead-but-not-errored
// socket — onopen/onerror never fire) — the liveness watchdog (the
// server's 20s "ping" heartbeat) reconciles the list + rows + queue;
// E = the heartbeat keeps the watchdog quiet on a healthy channel.
//
// Harness: jsdom + a scriptable fetch + a scriptable EventSource (the
// REAL nudge handlers, fired with the server's exact event order).
//
// Run:
//   cd web/test
//   node queuedelivery.test.mjs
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

html = html.replace(
  "    async function sendChat() {",
  "    window.__sendChat = sendChat;\n    async function sendChat() {"
);
html = html.replace(
  "    function openEventChannel() {",
  "    window.__openEventChannel = openEventChannel;\n    function openEventChannel() {"
);
html = html.replace(
  "    function closeEventChannel() {",
  "    window.__closeEventChannel = closeEventChannel;\n    function closeEventChannel() {"
);
html = html.replace(
  "    var streamingConvs = {};",
  "    var streamingConvs = {}; window.__streamingConvs = streamingConvs;"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// ---- the scriptable network (per-conversation messages + queue) ----
const state = {
  list: [],
  messages: {}, // id -> rows (what /messages returns: displayable roles only)
  queue: {} // id -> queued rows
};
let streamCtl = null; // the held send stream
let busySend = false; // a turn is in flight: a new send gets the queue state (JSON)
let queueFetches = 0; // /queue pulls (scenario E counts the watchdog's catch-ups)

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
  const msgMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages(?:\?|$)/);
  if (msgMatch) {
    return {
      ok: true,
      status: 200,
      json: async () => ({ messages: state.messages[msgMatch[1]] || [], pending_agent_messages: [] })
    };
  }
  const qMatch = u.match(/^\/api\/conversations\/([^/?]+)\/queue$/);
  if (qMatch) {
    queueFetches++;
    return { ok: true, status: 200, json: async () => ({ queue: state.queue[qMatch[1]] || [] }) };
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

// The nudge channel: a scriptable EventSource. fire() invokes the REAL
// page handlers with the server's exact event name + payload shape.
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
    // The server's SSE wire: "event: <name>\ndata: <json>".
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

for (const seam of ["__sendChat", "__openEventChannel", "__closeEventChannel"]) {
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
// Queued rows live in the composer strip, never the log.
const queuedCount = () => document.getElementById("queueStrip").querySelectorAll(".msg-queued").length;
const pressEnter = () =>
  document.getElementById("message").dispatchEvent(
    new window.KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true })
  );
const layout = (log) =>
  Array.prototype.map.call((log || mainLog()).children, (el) => {
    const cls = Array.prototype.map.call(el.classList, (c) => c.replace("msg-", "")).join(".").replace(/^msg\./, "");
    const seq = el.getAttribute("data-seq");
    return cls + (seq ? "@" + seq : "");
  });
const userRowTexts = (log, needle) =>
  Array.prototype.slice
    .call((log || mainLog()).querySelectorAll(".msg-user"))
    .filter((el) => !el.classList.contains("msg-queued"))
    .filter((el) => el.textContent.indexOf(needle) >= 0).length;

await sleep(50);
// The page's boot (showChat → openEventChannel) has already opened the
// nudge channel with the PRODUCTION watchdog constants. Close it,
// shrink the liveness window, and re-open so scenario D's watchdog
// fires in milliseconds (production defaults: a 10s tick, 55s silence).
// close→open is the real sign-out/sign-in lifecycle.
window.__closeEventChannel();
// The liveness window must outlive doSync's 300ms debounce: every
// catch-up re-arms the sync debounce, so a shorter window would starve
// it (each catch-up keeps postponing the pull the previous one owed).
window.nudgeWatchdogMs = 20;
window.nudgeLivenessMs = 400;
window.__openEventChannel();
const es = () => window.__es;
// The server's keep-alive heartbeat (a 20s ping, scaled to the shrunken
// window): a live channel is one that still pings.
const ping = () => es().fire("ping", {});
// Sleep while keeping the channel LIVE (a ping well inside the liveness
// window) — the production shape, where the heartbeat re-arms the
// watchdog between the real nudges.
const liveSleep = async (ms) => {
  for (let t = 0; t < ms; t += 15) {
    ping();
    await sleep(15);
  }
};
// The server's delivery nudge order: a persisted row's "message" nudge
// (AfterAppend) fires per row, then the delivery's "queue" nudge.
const fireDeliveryNudges = (convID, seqs) => {
  seqs.forEach((s) => es().fire("message", { conversation_id: convID, seq: s }));
  es().fire("queue", { conversation_id: convID });
};

// ---- scenario A: a mid-turn steering delivery at the tool-batch tail
// commits the queued row in place (the in-stream pull path), no reopen.
state.list = [{ id: "cA", title: "conv A", max_display_seq: 0, last_activity_at: "2026-12-16 00:00:00" }];
state.messages.cA = [];
state.queue.cA = [];

console.log("scenario A: the mid-turn delivery commits the queued row in place");
window.mainView.open("cA");
await liveSleep(80);

streamCtl = sseStream(null);
document.getElementById("message").value = "one";
pressEnter();
await liveSleep(60);
busySend = true;
streamCtl.push(sse("user", { seq: 1 }));
streamCtl.push(sse("reply_start", {}));
streamCtl.push(sse("message", { delta: "answering one" }));
await liveSleep(40);
streamCtl.push(sse("tool_start", { name: "exec", index: 0 }));
streamCtl.push(sse("assistant", { seq: 2 })); // the tool carrier persists (tag)
streamCtl.push(sse("tool", { name: "exec", seq: 2, index: 0 }));
streamCtl.push(sse("tool_done", { name: "exec", success: true, index: 0 }));
await liveSleep(40);
// (tool_done opens the next call's bubble — the untagged tail row.)
check("the carrier + tool landed", layout(), ["user@1", "assistant@2", "tool@2", "assistant"]);

// The mid-turn send: "two" -> the busy answer renders it as the queued row.
state.queue.cA = [{ id: 71, content: "two", images: [], location: null, held: false }];
document.getElementById("message").value = "two";
pressEnter();
await liveSleep(40);
check("the mid-turn send renders as the queued row", queuedCount(mainLog()), 1);

// The tool-batch tail delivers it: the server persists the (UI-hidden)
// checkin row (seq 3) + the delivered user row (seq 4), marks the queue
// row delivered, and fires the "message" nudges + the "queue" nudge.
state.messages.cA = [
  { seq: 1, role: "user", content: "one", created_at: "2026-12-16T00:00:00Z" },
  { seq: 2, role: "assistant", content: "answering one", created_at: "2026-12-16T00:00:05Z" },
  { seq: 4, role: "user", content: "two", created_at: "2026-12-16T00:00:20Z" }
  // (seq 3 is the UI-hidden checkin row — /messages omits it.)
];
state.queue.cA = [];
fireDeliveryNudges("cA", [3, 4]);
await liveSleep(80);

check("A: the queued row committed to a plain user row (no reopen)", queuedCount(mainLog()), 0);
check("A: the plain row is tagged seq 4", !!mainLog().querySelector('[data-seq="4"]'), true);
check("A: exactly one plain row carries the sent text", userRowTexts(mainLog(), "two"), 1);

// The turn continues (call 2 answers the steer) and ends.
state.messages.cA.push({ seq: 5, role: "assistant", content: "answer to two", created_at: "2026-12-16T00:00:30Z" });
streamCtl.push(sse("reply_start", {}));
streamCtl.push(sse("message", { delta: "answer to two" }));
streamCtl.push(sse("done", { reply: "answer to two", reply_seq: 5, newest_seq: 5, seqs: [1, 2, 3, 4, 5], usage: { total_tokens: 1 } }));
streamCtl.close();
streamCtl = null;
busySend = false;
await liveSleep(450); // the post-stream sync settles

check("A: the final layout is wire order (the delivered row above the live reply)",
  layout(), ["user@1", "assistant@2", "tool@2", "user@4", "assistant@5"]);
check("A: no queued rows remain after the sync", queuedCount(mainLog()), 0);

// ---- scenario B: a turn-START delivery (the queued row IS the next
// turn's input). This tab's send got the busy JSON answer, so there is
// NO stream socket for the next turn — the row must arrive via the
// "message" nudge's sync, and the queued row must drop via the "queue"
// nudge's re-render. No reopen.
state.list.push({ id: "cB", title: "conv B", max_display_seq: 0, last_activity_at: "2026-12-16 00:10:00" });
state.messages.cB = [];
state.queue.cB = [];

console.log("scenario B: the turn-start delivery lands the row via the nudge sync");
window.mainView.open("cB");
await liveSleep(80);

// Turn one: "one" -> reply.
streamCtl = sseStream(null);
document.getElementById("message").value = "one";
pressEnter();
await liveSleep(60);
busySend = true;
streamCtl.push(sse("user", { seq: 1 }));
streamCtl.push(sse("reply_start", {}));
streamCtl.push(sse("message", { delta: "answering one" }));
await liveSleep(40);
// The mid-turn send: "two" -> queued.
state.queue.cB = [{ id: 81, content: "two", images: [], location: null, held: false }];
document.getElementById("message").value = "two";
pressEnter();
await liveSleep(40);
check("B: the mid-turn send renders as the queued row", queuedCount(mainLog()), 1);

// Turn one completes. The queue is not empty, so the server starts turn
// two with "two" as its input (the turn-START delivery).
state.messages.cB = [
  { seq: 1, role: "user", content: "one", created_at: "2026-12-16T00:10:00Z" },
  { seq: 2, role: "assistant", content: "answering one", created_at: "2026-12-16T00:10:05Z" }
];
streamCtl.push(sse("done", { reply: "answering one", reply_seq: 2, newest_seq: 2, seqs: [1, 2], usage: { total_tokens: 1 } }));
streamCtl.close();
streamCtl = null;
busySend = false;
await liveSleep(450); // turn one settles + its post-stream sync runs

// Turn two starts with "two": the server persists the user row (seq 3),
// fires the "user" stream event (queue_row 81 — no socket here), marks
// the queue row delivered, and fires the "message" + "queue" nudges.
state.messages.cB.push({ seq: 3, role: "user", content: "two", created_at: "2026-12-16T00:10:20Z" });
state.queue.cB = [];
fireDeliveryNudges("cB", [3]);
await liveSleep(450); // the "message" nudge's sync (300 ms debounce) lands

check("B: the queued row dropped (the queue's re-render)", queuedCount(mainLog()), 0);
check("B: the plain row landed via the nudge sync (no reopen)", !!mainLog().querySelector('[data-seq="3"]'), true);
check("B: exactly one plain row carries the sent text", userRowTexts(mainLog(), "two"), 1);

// ---- scenario C: the reported repro — a mid-turn delivery whose
// nudges are LOST (a channel blip) while the user reads the turn's
// output SCROLLED UP. The server DID deliver (the assistant saw the
// steer; the row is persisted); the stream socket was alive the whole
// time. With the nudges lost there is no in-stream pull, and with the
// user scrolled up the turn-end doSync is gated (its at-bottom check
// defers the pull) — so pre-fix NOTHING at the turn end touched the
// queue: the chip survived until a conversation reopen. The fix
// re-renders the queue (pulling its state) at EVERY stream end —
// ungated, like the in-stream pull.
state.list.push({ id: "cC", title: "conv C", max_display_seq: 0, last_activity_at: "2026-12-16 00:20:00" });
state.messages.cC = [];
state.queue.cC = [];

console.log("scenario C: the lost-nudge delivery, the user scrolled up — commit at the turn end (no reopen)");
window.mainView.open("cC");
await liveSleep(80);
// The user scrolls up to read the turn's output (jsdom's scroll metrics
// are all zero — "at the bottom"; fake a long log): doSync's
// at-bottom gate will defer every pull while this holds.
const cs = window.mainView.root.querySelector(".chat-scroll");
Object.defineProperty(cs, "scrollHeight", { configurable: true, get: () => 100000 });
Object.defineProperty(cs, "scrollTop", { configurable: true, get: () => 0, set() {} });
Object.defineProperty(cs, "clientHeight", { configurable: true, get: () => 600 });

streamCtl = sseStream(null);
document.getElementById("message").value = "one";
pressEnter();
await liveSleep(60);
busySend = true;
streamCtl.push(sse("user", { seq: 1 }));
streamCtl.push(sse("reply_start", {}));
streamCtl.push(sse("message", { delta: "answering one" }));
await liveSleep(40);
streamCtl.push(sse("tool_start", { name: "exec", index: 0 }));
streamCtl.push(sse("assistant", { seq: 2 })); // the tool carrier persists (tag)
streamCtl.push(sse("tool", { name: "exec", seq: 2, index: 0 }));
streamCtl.push(sse("tool_done", { name: "exec", success: true, index: 0 }));
await liveSleep(40);
check("C: the carrier + tool landed", layout(), ["user@1", "assistant@2", "tool@2", "assistant"]);

// The mid-turn send: "two" -> the queued row.
state.queue.cC = [{ id: 91, content: "two", images: [], location: null, held: false }];
document.getElementById("message").value = "two";
pressEnter();
await liveSleep(40);
check("C: the mid-turn send renders as the queued row", queuedCount(mainLog()), 1);

// The tool-batch tail delivers "two" — but the delivery's "message" +
// "queue" nudges are LOST in the channel blip: the persisted row + the
// emptied queue exist on the server, and the tab's channel sees
// nothing of them.
state.messages.cC = [
  { seq: 1, role: "user", content: "one", created_at: "2026-12-16T00:20:00Z" },
  { seq: 2, role: "assistant", content: "answering one", created_at: "2026-12-16T00:20:05Z" },
  { seq: 4, role: "user", content: "two", created_at: "2026-12-16T00:20:20Z" }
  // (seq 3 is the UI-hidden checkin row — /messages omits it.)
];
state.queue.cC = [];
// The turn continues (call 2 answers the steer) and ends. The heartbeat
// keeps flowing — the channel itself is alive; what was lost is the
// nudges, not the connection.
state.messages.cC.push({ seq: 5, role: "assistant", content: "answer to two", created_at: "2026-12-16T00:20:30Z" });
streamCtl.push(sse("reply_start", {}));
streamCtl.push(sse("message", { delta: "answer to two" }));
streamCtl.push(sse("done", { reply: "answer to two", reply_seq: 5, newest_seq: 5, seqs: [1, 2, 3, 4, 5], usage: { total_tokens: 1 } }));
streamCtl.close();
streamCtl = null;
busySend = false;
await liveSleep(450); // the turn-end doSync ran but is DEFERRED (not at the bottom)

check("C: the queued row committed at the turn end (no reopen, no nudges)", queuedCount(mainLog()), 0);

// The user returns to the bottom: the scroll handler applies the
// deferred sync and lands the persisted rows.
Object.defineProperty(cs, "scrollHeight", { configurable: true, value: 0 });
Object.defineProperty(cs, "scrollTop", { configurable: true, value: 0 });
Object.defineProperty(cs, "clientHeight", { configurable: true, value: 0 });
cs.dispatchEvent(new window.Event("scroll"));
await liveSleep(400); // the deferred doSync lands

check("C: the plain row is tagged seq 4 (the deferred sync, on the way back)", !!mainLog().querySelector('[data-seq="4"]'), true);
check("C: exactly one plain row carries the sent text", userRowTexts(mainLog(), "two"), 1);
check("C: the final layout is wire order", layout(), ["user@1", "assistant@2", "tool@2", "user@4", "assistant@5"]);

// ---- scenario D: a SILENT channel death (a dead-but-not-errored
// socket — onopen/onerror never fire): the delivery's nudges AND the
// pings fall into the dark. The liveness watchdog notices the silence
// and runs the reconnect catch-up: the list + the open view's rows +
// queue all reconcile. Without the watchdog this tab would believe it
// is synced forever (a full reopen was the only self-heal).
state.list.push({ id: "cD", title: "conv D", max_display_seq: 0, last_activity_at: "2026-12-16 00:30:00" });
state.messages.cD = [];
state.queue.cD = [{ id: 92, content: "queued in the dark", images: [], location: null, held: false }];

console.log("scenario D: the liveness watchdog reconciles a silent channel death");
window.mainView.open("cD");
await liveSleep(80);
check("D: the queued row is on screen", queuedCount(mainLog()), 1);

// The channel dies silently. A sibling tab's turn delivers the queued
// row: the user row (seq 1) + reply (seq 2) persist, the queue
// empties — the "message"/"queue" nudges and the pings all fall into
// the dark (nothing fires from here until scenario E).
state.messages.cD = [
  { seq: 1, role: "user", content: "queued in the dark", created_at: "2026-12-16T00:30:10Z" },
  { seq: 2, role: "assistant", content: "answered", created_at: "2026-12-16T00:30:15Z" }
];
state.queue.cD = [];
await sleep(500); // past liveness + a tick: the catch-up fires (list + sync + queue pull)
check("D: the queued row dropped (the watchdog's queue re-render)", queuedCount(mainLog()), 0);
await sleep(350); // the catch-up's doSync (300 ms debounce) lands the rows
check("D: the delivered row landed without a nudge (no reopen)", !!mainLog().querySelector('[data-seq="1"]'), true);
check("D: exactly one plain row carries the sent text", userRowTexts(mainLog(), "queued in the dark"), 1);

// ---- scenario E: a LIVE channel (pings flowing) never triggers the
// watchdog's catch-up: the heartbeat re-arms the liveness timer, so no
// spurious queue pulls pile up on a healthy connection.
console.log("scenario E: the ping heartbeat keeps the watchdog quiet");
const qBefore = queueFetches;
for (let t = 0; t < 180; t += 20) {
  ping();
  await sleep(20);
}
check("E: no catch-up queue pull while the heartbeat flows", queueFetches - qBefore, 0);

console.log("");
if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);
