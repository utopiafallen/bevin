// The queued-row row-structure rework (user decisions 2026-12-09:
// "a) explicit, b) in-place swap, c) re-attach reworked"). The queued
// row's delivery used to be a VANISH (the nudge's queue re-render
// dropped it) + a RE-APPEAR (the pull rendered the persisted row,
// placed by a seq walk-back) + a TAG (the done payload's late seqs) —
// three uncoordinated mechanisms, and the row structure itself was
// client-GUESSED: the "tool" event doubled as the new-reply-row signal
// (a tool-less reply emits none), and the in-progress row's seq only
// arrived at done. The final-answer extension (a queued row delivered
// at the turn's final assistant message — the user's report: "it ends
// up rendering before the assistant message and then the thinking
// block in response to the queued message starts rendering over the
// finished assistant message") broke all three guesses at once.
//
// The fix (the server owns the transcript structure, the event-time-seq
// idiom — tag at event time, no positional mapping):
//   1. "assistant" {seq} event: a mid-turn assistant row was persisted
//      (the tool carrier, or the queue-extended final answer) — the
//      client tags its live row with the seq at that moment.
//   2. "reply_start" event: a new reply row begins — the client starts
//      a fresh row (a row with content/reasoning/a seq belongs to the
//      previous reply).
//   3. In-place swap: the delivery's nudge runs the in-stream pull
//      FIRST — it finds the row's queued row on screen (first match on
//      the queue-state content — delivery is strict FIFO) and turns it
//      into the delivered row in place (tagged, de-queued, position
//      kept) instead of the vanish + re-appear dance.
//   4. Re-attach reworked: the in-flight bubble's boundary now includes
//      the "assistant" event (the server's turnstream bubble resets on
//      it — a re-attaching view's history fetch renders that row, so a
//      bubble that kept it would double-render it in the snapshot);
//      the client's snapshot adopts a dead local stream's untagged
//      row instead of rendering a second live bubble; the live events
//      (reply_start / assistant) flow to the re-attached view as
//      usual, so its row structure is the same as the original's.
//
// Harness: jsdom + a scriptable fetch + a scriptable EventSource (the
// nudge channel) — the real index.html with markdown.js inlined.
//
// Run:
//   cd web/test
//   node queueextend.test.mjs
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

// Test seams (each makeChatView instance re-captures ITS closure; the
// main view is created first and these are captured at page scope for
// the page-level functions).
html = html.replace(
  "    async function sendChat() {",
  "    window.__sendChat = sendChat;\n    async function sendChat() {"
);
html = html.replace(
  "    async function attachInflightTurn(id, depth) {",
  "    window.__attachInflightTurn = attachInflightTurn;\n    async function attachInflightTurn(id, depth) {"
);
html = html.replace(
  "    function openEventChannel() {",
  "    window.__openEventChannel = openEventChannel;\n    function openEventChannel() {"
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
  messages: {}, // id -> rows
  queue: {} // id -> queued rows
};
let streamCtl = null; // the held send stream
let attachCtl = null; // the held re-attach stream
let busySend = false; // a turn is in flight: a new send gets the queue state (JSON)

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
        // The turn is pending/running: the server enqueued the message
        // and answers with the queue state (JSON, not a stream).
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
  const stMatch = u.match(/^\/api\/conversations\/([^/?]+)\/stream$/);
  if (stMatch) {
    if (attachCtl) return sseResp(attachCtl);
    return { ok: false, status: 409, json: async () => ({ error: "no in-flight turn" }) };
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
    return { ok: true, status: 200, json: async () => ({ queue: state.queue[qMatch[1]] || [] }) };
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
    return { ok: true, status: 200, json: async () => ({ conversations: state.list || [] }) };
  }
  if (u === "/api/models" || u === "/api/models/model" || u.startsWith("/api/models?")) {
    return { ok: true, status: 200, json: async () => ({ models: [] }) };
  }
  return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
};

// The nudge channel (the page's EventSource): a scriptable stand-in —
// the test fires the "queue" events through the REAL handler.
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
    fire(type, data) {
      (this._listeners[type] || []).forEach((fn) => fn({ data }));
    }
  };
}

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:1987/",
  runScripts: "dangerously",
  pretendToBeVisual: true,
  virtualConsole: vc,
  beforeParse(window) {
    // Synchronous rAF: the streamed content paints immediately.
    window.requestAnimationFrame = (cb) => {
      cb();
      return 0;
    };
    window.matchMedia = () => ({
      matches: false,
      addEventListener() {},
      removeEventListener() {},
      addListener() {},
      removeListener() {}
    });
    window.TextEncoder = TextEncoder;
    window.TextDecoder = TextDecoder;
    // The REAL mock goes in before parse: the page's async boot (the
    // /api/me login) runs before the JSDOM constructor returns, so a
    // fetch wired after construction is never seen by it.
    window.fetch = fetchImpl;
    window.scrollTo = () => {};
    window.IntersectionObserver = class {
      observe() {}
      unobserve() {}
      disconnect() {}
    };
    window.ResizeObserver = class {
      observe() {}
      unobserve() {}
      disconnect() {}
    };
    installEventSource(window);
  }
});
const { window } = dom;
const { document } = window;
window.fetch = fetchImpl;

for (const seam of ["__sendChat", "__attachInflightTurn", "__openEventChannel"]) {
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
const layout = () =>
  Array.prototype.map.call(mainLog().children, (el) => {
    const cls = Array.prototype.map.call(el.classList, (c) => c.replace("msg-", "")).join(".").replace(/^msg\./, "");
    const seq = el.getAttribute("data-seq");
    return cls + (seq ? "@" + seq : "");
  });
const untaggedAssistant = () =>
  Array.prototype.filter.call(mainLog().querySelectorAll(".msg-assistant"), (el) => !el.getAttribute("data-seq"));

await sleep(50);
// The boot logged in (the /api/me mock): the nudge channel is open.
window.__openEventChannel();
const fireQueue = (convID) => {
  window.__es.fire("queue", JSON.stringify({ conversation_id: convID }));
};

// ---- scenario 1: the reported bug — the queued row delivered at the
// turn's FINAL assistant message (a tool-less final answer that the
// queue extends). The answer's row must be tagged BEFORE the delivery
// (the "assistant" event), the delivered row swaps in place (no vanish
// + re-appear), and the extended reply renders in its OWN row (the
// "reply_start" event) — its thinking block must not open over the
// finished answer.
state.list = [{ id: "c1", title: "conv 1", max_display_seq: 0, last_activity_at: "2026-12-09 04:00:00" }];
state.messages.c1 = [];
state.queue.c1 = [];

console.log("scenario 1: the final-message delivery keeps the row structure");
window.mainView.open("c1");
await sleep(80);

streamCtl = sseStream(null);
document.getElementById("message").value = "one";
pressEnter();
await sleep(60);
busySend = true;
streamCtl.push(sse("user", { seq: 1 }));
streamCtl.push(sse("reply_start", {})); // call 1 (the placeholder row is reused)
streamCtl.push(sse("message", { delta: "first answer" }));
await sleep(40);
const a1Row = untaggedAssistant()[0];
check("call 1 streamed into its row", !!a1Row && a1Row.textContent.indexOf("first answer") >= 0, true);

// The mid-turn send: "two" -> the busy answer renders it as the queue's row.
state.queue.c1 = [{ id: 71, content: "two", images: [], location: null, held: false }];
document.getElementById("message").value = "two";
pressEnter();
await sleep(40);
check("the mid-turn send renders as the queued row", queuedCount(mainLog()), 1);
const queuedNode = document.getElementById("queueStrip").querySelector(".msg-queued");

// The final answer is NOT final (the queue is not empty): the answer's
// row is persisted (seq 2) — the "assistant" event tags it...
streamCtl.push(sse("assistant", { seq: 2 }));
await sleep(40);
check("the answer's row is tagged at persist time", a1Row.getAttribute("data-seq"), "2");

//...and the queued row is delivered (seq 3). The nudge fires the REAL
// handler: the pull goes first (the swap needs the queued row on
// screen — the CLIENT's queue state still carries the row; the mock's
// queue (the server's truth, what the re-render's fetch returns) is
// already cleared), then the queue re-render.
state.queue.c1 = [];
state.messages.c1 = [
  { seq: 1, role: "user", content: "one", created_at: "2026-12-09T04:00:00Z" },
  { seq: 2, role: "assistant", content: "first answer", created_at: "2026-12-09T04:00:05Z" },
  { seq: 3, role: "user", content: "two", created_at: "2026-12-09T04:00:20Z" }
];
fireQueue("c1");
await sleep(80);

check("the strip row left on delivery (the log row renders fresh by seq)", queuedNode.isConnected, false);
const deliveredNode = mainLog().querySelector('[data-seq="3"]');
check("the delivered row is a fresh log row, not the strip node", !!deliveredNode && deliveredNode !== queuedNode, true);
check("...and it is a plain user row (no queued state)", deliveredNode ? deliveredNode.classList.contains("msg-queued") : null, false);
check("no queued rows remain", queuedCount(mainLog()), 0);
check("the row sits at the tail (below the finished answer)", layout(), ["user@1", "assistant@2", "user@3"]);

// The extended reply begins (call 2): its OWN row — the answer's row
// is tagged, so reply_start starts a fresh one below it.
streamCtl.push(sse("reply_start", {})); // call 2
await sleep(40);
check("the extended reply gets its own row", layout(), ["user@1", "assistant@2", "user@3", "assistant"]);
const a2Row = untaggedAssistant()[0];
check("the fresh row is NOT the answer's row", a2Row === a1Row, false);

// The extended reply's thinking must not open over the finished answer.
streamCtl.push(sse("message", { reasoning: "pondering two" }));
await sleep(40);
check("the thinking block renders in the fresh row", a2Row.textContent.indexOf("pondering two") >= 0, true);
check("...and the finished answer is untouched", a1Row.textContent.indexOf("pondering two") >= 0, false);
streamCtl.push(sse("message", { delta: "second answer" }));

// The turn ends: done tags the final row (the seqs mapping is a no-op
// — every row is already tagged).
state.messages.c1.push({ seq: 4, role: "assistant", content: "second answer", created_at: "2026-12-09T04:00:30Z" });
streamCtl.push(sse("done", { reply: "second answer", reply_seq: 4, newest_seq: 4, seqs: [1, 2, 3, 4], usage: { total_tokens: 1 } }));
streamCtl.close();
streamCtl = null;
busySend = false;
await sleep(450); // let the stream settle + the post-stream sync (300 ms debounce) run

check("the final layout (the wire order)", layout(), ["user@1", "assistant@2", "user@3", "assistant@4"]);
check("the finished answer keeps its text", a1Row.textContent.indexOf("first answer") >= 0, true);
check("no queued rows remain after the sync", queuedCount(mainLog()), 0);

// ---- scenario 2: the re-attach — a dead local stream's untagged row
// is ADOPTED (the snapshot renders fresh in its place), not drawn a
// second time.
state.list.push({ id: "c2", title: "conv 2", max_display_seq: 2, last_activity_at: "2026-12-09 04:10:00" });
state.messages.c2 = [
  { seq: 1, role: "user", content: "r one", created_at: "2026-12-09T04:10:00Z" },
  { seq: 2, role: "assistant", content: "first answer", created_at: "2026-12-09T04:10:05Z" }
];
state.queue.c2 = [];

console.log("scenario 2: the re-attach adopts the dead stream's row");
window.mainView.open("c2");
await sleep(80);
check("the history landed (2 rows)", mainLog().children.length, 2);

// The dead local stream's remnant: this tab's earlier stream dropped
// mid-reply, leaving an untagged assistant row with a partial.
const deadRow = document.createElement("div");
deadRow.className = "msg msg-assistant";
deadRow.innerHTML =
  '<div class="msg-head"><span class="who">bevin</span><span class="when"></span></div><details class="reasoning" style="display:none;"><summary>thinking</summary><pre></pre></details><div class="bubble md-bubble"><div class="md-tail"></div></div><div class="msg-stats" hidden></div>';
mainLog().appendChild(deadRow);
deadRow.querySelector(".bubble").textContent = "partia";

// The turn is still in flight (the model is on reply three): the
// re-attach gets the snapshot (the in-flight bubble) first.
attachCtl = sseStream(sse("snapshot", { reasoning: "r3a", text: "" }));
await window.__attachInflightTurn("c2", 0);
await sleep(60);

check("one untagged assistant row (the dead row was retired, not doubled)", untaggedAssistant().length, 1);
check("the snapshot's row carries the in-flight bubble", untaggedAssistant()[0].textContent.indexOf("r3a") >= 0, true);
check("the dead row is gone", !!mainLog().contains(deadRow), false);

// The live events continue into the same row...
attachCtl.push(sse("message", { delta: "third answer" }));
await sleep(40);
check("the live content lands in the snapshot's row", untaggedAssistant()[0].textContent.indexOf("third answer") >= 0, true);
//...and the turn ends (the final row's identity rides the done).
state.messages.c2.push({ seq: 3, role: "assistant", content: "third answer", created_at: "2026-12-09T04:10:30Z" });
attachCtl.push(sse("done", { reply: "third answer", reply_seq: 3, newest_seq: 3, seqs: [1, 2, 3], usage: { total_tokens: 1 } }));
attachCtl.close();
attachCtl = null;
await sleep(450);
check("the re-attached layout (no duplicate bubble)", layout(), ["user@1", "assistant@2", "assistant@3"]);

// ---- scenario 3: the tool batch — the carrier row is tagged by the
// "assistant" event (the bubble, not just the chip), and the next
// reply renders in its own row.
state.list.push({ id: "c3", title: "conv 3", max_display_seq: 0, last_activity_at: "2026-12-09 04:20:00" });
state.messages.c3 = [];
state.queue.c3 = [];

console.log("scenario 3: the tool carrier's bubble is tagged at persist");
window.mainView.open("c3");
await sleep(80);

streamCtl = sseStream(null);
document.getElementById("message").value = "t one";
pressEnter();
await sleep(60);
streamCtl.push(sse("user", { seq: 1 }));
streamCtl.push(sse("reply_start", {})); // call 1
streamCtl.push(sse("message", { delta: "doing it" }));
await sleep(40);
const carrierRow = untaggedAssistant()[0];
// The carrier row is persisted (seq 2) — the "assistant" event tags
// the bubble, then the tool event lands the chip (same seq).
streamCtl.push(sse("tool_start", { name: "exec", index: 0 }));
streamCtl.push(sse("assistant", { seq: 2 }));
streamCtl.push(sse("tool", { name: "exec", seq: 2, index: 0 }));
streamCtl.push(sse("tool_done", { name: "exec", success: true, index: 0 }));
await sleep(40);
check("the carrier row (bubble) is tagged at persist time", carrierRow.getAttribute("data-seq"), "2");
check("the tool row landed as its own row, tagged with the carrier's seq",
  Array.prototype.filter.call(mainLog().children, (el) => el.classList.contains("msg-tool") && el.getAttribute("data-seq") === "2").length, 1);
// The next reply begins in its own row.
streamCtl.push(sse("reply_start", {})); // call 2
streamCtl.push(sse("message", { delta: "result reply" }));
await sleep(40);
const replyRow = untaggedAssistant()[0];
check("the reply is a fresh row (not the carrier)", replyRow === carrierRow, false);
state.messages.c3 = [
  { seq: 1, role: "user", content: "t one", created_at: "2026-12-09T04:20:00Z" },
  { seq: 2, role: "assistant", content: "doing it", created_at: "2026-12-09T04:20:05Z" },
  { seq: 3, role: "assistant", content: "result reply", created_at: "2026-12-09T04:20:20Z" }
];
streamCtl.push(sse("done", { reply: "result reply", reply_seq: 3, newest_seq: 3, seqs: [1, 2, 3], usage: { total_tokens: 1 } }));
streamCtl.close();
streamCtl = null;
await sleep(450);
check("the tool-batch layout", layout(), ["user@1", "assistant@2", "tool@2", "assistant@3"]);

console.log("");
if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);
