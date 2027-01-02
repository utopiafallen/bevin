// Queued-ROW COMMIT POSITION (the "stuck in the queue" report,
// 2026-12-18): when the server delivers a queued user row mid-turn,
// the optimistic queued row must commit IN PLACE — at the wire
// position — instead of the sent message sitting in the queue area
// until the reply to it completes (or a page switch away and back
// re-renders it into position).
//
// The reported state was specific to IMAGE and LOCATION sends (plain
// text always committed correctly): the delivered row's PERSISTED
// content carries the attachment marker line
// ("two\n(1 image: uploads/shot.png)" / "[location shared: ...]"), the
// chip carries the raw text, and the /messages wire's images ride P20
// attachments (no `images` field) — so the content-match swap in
// findQueuedRowFor could never bind the chip, the row took the FRESH
// render path, and the tag pass + the pulled-group collection (both
// blind "from `before` to the end" ranges) ran into the appendChild
// TAIL INVARIANT (chatLog.appendChild re-appends every queued row
// after the new node, so the chip is the log's last child when a real
// row lands) — they tagged and moved the CHIP, leaving the real row
// untagged at the queue area's tail.
//
// The fix under test (client + server):
//   1. the delivered row now CARRIES the send's client_token
//      (server: the mid-turn persist binds it via
//      AppendMessageWithClientToken, matching the turn-start path),
//      and findQueuedRowFor matches the chip by that identity before
//      any content compare (queuedRowEl stamps data-pid on the chip);
//   2. the tag pass and the pulled-group collection honor the tail
//      invariant (they skip the trailing queued rows), so the fresh
//      render path (an untokenized delivery — an old client's send —
//      or a row whose token the server did not persist) commits the
//      REAL row, in place, at the wire position.
//
// Scenarios:
//   A  mid-turn delivery, IMAGE send, delivered row carries the token
//      (the reported bug; the identity path commits the chip in place)
//   B  mid-turn delivery, IMAGE send, delivered row has NO token
//      (the tail-invariant-aware tag + collect path commits the fresh
//      render's real row)
//   C  mid-turn delivery, LOCATION send, delivered row carries the token
//   D  turn-start delivery, IMAGE send (control — the row arrives via
//      the nudge's doSync after the chip has already dropped)
//   E  mid-turn delivery, plain text (control — the content-match
//      swap that always worked must keep working)

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const staticDir = path.join(__dirname, "..", "static");
let html = fs.readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = fs.readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

// Test seams: closure functions the scenarios must drive. Each
// injection site is the function's DECLARATION (the functions are not
// on window).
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
vc.on("jsdomError", (e) => {
  jsdomErrors.push(String((e && e.message) || e));
});

// Scriptable server state: per-conversation persisted messages +
// pending queue.
const state = { list: [], messages: {}, queue: {} };
let busySend = false; // a /messages/stream POST returns the busy JSON
let streamCtl = null; // the active stream (sseStream handle)
let queueFetches = 0;

function sse(name, payload) {
  return "event: " + name + "\ndata: " + JSON.stringify(payload) + "\n\n";
}
const enc = new TextEncoder();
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
// shrink the liveness window, and re-open so the watchdog cannot
// interfere within the scenario time frames (production defaults: a
// 10s tick, 55s silence). close→open is the real sign-out/sign-in
// lifecycle.
window.__closeEventChannel();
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

// The queue row (the server's stored form — what the busy answer and
// /queue return) and the PERSISTED row (what /messages returns after
// delivery: the stored content carries the attachment marker line;
// images ride P20 attachments, there is no `images` field on the wire).
const imgQueueRow = (id, tok) => ({
  id: id,
  content: "two",
  images: [{ name: "shot.png", url: "/uploads/shot.png", mime_type: "image/png" }],
  location: null,
  held: false,
  client_token: tok
});
const locQueueRow = (id, tok) => ({
  id: id,
  content: "two",
  images: [],
  location: { lat: 47.60621, lon: -122.33214, accuracy_m: 12 },
  held: false,
  client_token: tok
});
const imgPersisted = (seq, tok) => ({
  seq: seq,
  role: "user",
  content: "two\n(1 image: uploads/shot.png)",
  created_at: "2026-12-18T00:00:20Z",
  client_token: tok || undefined,
  attachments: [
    {
      id: "att" + seq,
      message_id: "m" + seq,
      kind: "image",
      ord: 0,
      name: "shot.png",
      mime: "image/png",
      size: 100,
      sha256: "x",
      rel_path: "uploads/shot.png",
      url: "/uploads/shot.png",
      created_at: "2026-12-18T00:00:20Z"
    }
  ]
});
const locPersisted = (seq, tok) => ({
  seq: seq,
  role: "user",
  content: "two\n[location shared: 47.60621, -122.33214 (accuracy \u00b112 m)]",
  created_at: "2026-12-18T00:00:20Z",
  client_token: tok || undefined,
  attachments: [
    {
      id: "att" + seq,
      message_id: "m" + seq,
      kind: "location",
      ord: 0,
      name: "location",
      payload: JSON.stringify({ lat: 47.60621, lon: -122.33214, accuracy_m: 12 })
    }
  ]
});
const openConv = async (id, label) => {
  state.list.push({ id: id, title: label, max_display_seq: 0, last_activity_at: "2026-12-18 00:00:00" });
  state.messages[id] = [];
  state.queue[id] = [];
  window.mainView.open(id);
  await liveSleep(80);
};
// Turn one: "one" sent + streamed to the tool batch (the busy turn).
// Leaves the stream OPEN mid-turn; the caller decides what happens
// next (a queued send, the delivery, the reply).
const startBusyTurn = async (convID) => {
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
};
// The mid-turn send: composer text "two"; the queue row (the server's
// stored form) is what the busy answer + /queue return.
const queuedSend = async (convID, qRow) => {
  state.queue[convID] = [qRow];
  document.getElementById("message").value = "two";
  pressEnter();
  await liveSleep(40);
};
// The delivered row lands (the server's mid-turn path: the UI-hidden
// checkin row seq 3 + the user row seq 4, the queue row marked
// delivered, the nudges).
const deliver = async (convID, persisted) => {
  state.messages[convID] = [
    { seq: 1, role: "user", content: "one", created_at: "2026-12-18T00:00:00Z" },
    { seq: 2, role: "assistant", content: "answering one", created_at: "2026-12-18T00:00:05Z" }
  ];
  state.messages[convID].push(persisted);
  state.queue[convID] = [];
  fireDeliveryNudges(convID, [3, 4]);
  await liveSleep(80);
};
// The reply to the delivered row completes the turn (the post-stream
// sync runs as it settles).
const completeReply = async (convID) => {
  state.messages[convID].push({ seq: 5, role: "assistant", content: "answer to two", created_at: "2026-12-18T00:00:30Z" });
  streamCtl.push(sse("reply_start", {}));
  streamCtl.push(sse("message", { delta: "answer to two" }));
  streamCtl.push(sse("done", { reply: "answer to two", reply_seq: 5, newest_seq: 5, seqs: [1, 2, 3, 4, 5], usage: { total_tokens: 1 } }));
  streamCtl.close();
  streamCtl = null;
  busySend = false;
  await liveSleep(450); // the turn settles + its post-stream sync runs
};
const midChecks = (label) => {
  check(label + " MID: no queued rows (committed live)", queuedCount(mainLog()), 0);
  check(label + " MID: the committed row wears its seq (not the chip's)", !!mainLog().querySelector(".msg-user:not(.msg-queued)[data-seq=\"4\"]"), true);
  check(label + " MID: exactly one row carries the sent text", userRowTexts(mainLog(), "two"), 1);
  check(label + " MID: the row sits above the live tail", layout(mainLog()), ["user@1", "assistant@2", "tool@2", "user@4", "assistant"]);
};

// ---- scenario A: the reported bug — a mid-turn delivery of an IMAGE
// send, the delivered row carrying the send's client_token (the
// server's mid-turn persist now binds it). The identity match commits
// the chip in place; no reopen.
console.log("scenario A: the mid-turn IMAGE delivery commits the queued row in place (token)");
await openConv("cA", "A");
await startBusyTurn("cA");
await queuedSend("cA", imgQueueRow(71, "tok-a"));
check("A: the mid-turn send renders as the queued row (with the image)", queuedCount(mainLog()), 1);
await deliver("cA", imgPersisted(4, "tok-a"));
midChecks("A");
await completeReply("cA");
check("A FINAL: wire order (the delivered row above the live reply)", layout(), ["user@1", "assistant@2", "tool@2", "user@4", "assistant@5"]);
check("A FINAL: no queued rows remain after the sync", queuedCount(mainLog()), 0);

// ---- scenario B: a mid-turn delivery of an IMAGE send whose delivered
// row carries NO client_token (an old client's send — or any row the
// server did not persist with its token). No identity to bind on: the
// fresh render path must still commit the REAL row (the tail-invariant
// tag pass + group collection), chip included.
console.log("scenario B: the mid-turn IMAGE delivery without a token commits the real row in place");
await openConv("cB", "B");
await startBusyTurn("cB");
await queuedSend("cB", imgQueueRow(72, ""));
check("B: the mid-turn send renders as the queued row (with the image)", queuedCount(mainLog()), 1);
await deliver("cB", imgPersisted(4, ""));
midChecks("B");
await completeReply("cB");
check("B FINAL: wire order (the delivered row above the live reply)", layout(), ["user@1", "assistant@2", "tool@2", "user@4", "assistant@5"]);
check("B FINAL: no queued rows remain after the sync", queuedCount(mainLog()), 0);

// ---- scenario C: a mid-turn delivery of a LOCATION send, the delivered
// row carrying the token (same class as A — the location marker line in
// the persisted content defeats the content match).
console.log("scenario C: the mid-turn LOCATION delivery commits the queued row in place (token)");
await openConv("cC", "C");
await startBusyTurn("cC");
await queuedSend("cC", locQueueRow(73, "tok-c"));
check("C: the mid-turn send renders as the queued row (with the location)", queuedCount(mainLog()), 1);
await deliver("cC", locPersisted(4, "tok-c"));
midChecks("C");
await completeReply("cC");
check("C FINAL: wire order (the delivered row above the live reply)", layout(), ["user@1", "assistant@2", "tool@2", "user@4", "assistant@5"]);
check("C FINAL: no queued rows remain after the sync", queuedCount(mainLog()), 0);

// ---- scenario D (control): a turn-START delivery of an IMAGE send.
// This tab's send got the busy JSON answer, so there is NO stream
// socket for the next turn — the row arrives via the "message" nudge's
// doSync, after the "queue" nudge has already dropped the chip. Passes
// before the fix too (no chip on screen for the ranges to walk past) —
// it pins that the fix does not regress the sync path.
console.log("scenario D: the turn-start IMAGE delivery lands the row via the nudge sync (control)");
await openConv("cD", "D");
streamCtl = sseStream(null);
document.getElementById("message").value = "one";
pressEnter();
await liveSleep(60);
busySend = true;
streamCtl.push(sse("user", { seq: 1 }));
streamCtl.push(sse("reply_start", {}));
streamCtl.push(sse("message", { delta: "answering one" }));
await liveSleep(40);
await queuedSend("cD", imgQueueRow(74, "tok-d"));
check("D: the mid-turn send renders as the queued row (with the image)", queuedCount(mainLog()), 1);
// Turn one completes; the queue is not empty, so the server starts turn
// two with "two" as its input (the turn-START delivery).
state.messages.cD = [
  { seq: 1, role: "user", content: "one", created_at: "2026-12-18T00:00:00Z" },
  { seq: 2, role: "assistant", content: "answering one", created_at: "2026-12-18T00:00:05Z" }
];
streamCtl.push(sse("done", { reply: "answering one", reply_seq: 2, newest_seq: 2, seqs: [1, 2], usage: { total_tokens: 1 } }));
streamCtl.close();
streamCtl = null;
busySend = false;
state.messages.cD.push(imgPersisted(3, "tok-d"));
state.queue.cD = [];
fireDeliveryNudges("cD", [3]);
await liveSleep(450); // doSync's 300ms gate + the sync settle
check("D MID: no queued rows (committed live)", queuedCount(mainLog()), 0);
check("D MID: the row is on screen before the reply completes", !!mainLog().querySelector('[data-seq="3"]'), true);
check("D MID: exactly one row carries the sent text", userRowTexts(mainLog(), "two"), 1);
state.messages.cD.push({ seq: 4, role: "assistant", content: "answer to two", created_at: "2026-12-18T00:00:30Z" });
es().fire("message", { conversation_id: "cD", seq: 4 });
await liveSleep(450);
check("D FINAL: wire order", layout(), ["user@1", "assistant@2", "user@3", "assistant@4"]);

// ---- scenario E (control): a mid-turn delivery of a plain TEXT send —
// the content-match swap that always worked must keep working.
console.log("scenario E: the mid-turn TEXT delivery commits the queued row in place (control)");
await openConv("cE", "E");
await startBusyTurn("cE");
await queuedSend("cE", { id: 75, content: "two", images: [], location: null, held: false, client_token: "tok-e" });
check("E: the mid-turn send renders as the queued row", queuedCount(mainLog()), 1);
await deliver("cE", { seq: 4, role: "user", content: "two", created_at: "2026-12-18T00:00:20Z", client_token: "tok-e" });
midChecks("E");
await completeReply("cE");
check("E FINAL: wire order (the delivered row above the live reply)", layout(), ["user@1", "assistant@2", "tool@2", "user@4", "assistant@5"]);
check("E FINAL: no queued rows remain after the sync", queuedCount(mainLog()), 0);

if (failures) {
  console.error(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
// The page's nudge watchdog interval (shrunken for the scenarios) keeps
// the loop alive after the last check; exit explicitly (the sibling
// queued tests hang here and are kill-run).
process.exit(0);
