// Queued-row dedupe at turn start (the 2026-12-15 report: duplicate
// user messages on the first send after a page reload — the solid
// "sent" row and the queued row for the same message, visible until
// the turn settles; a reload during the duplicate shows the solid row
// at its wire position and no queued twin).
//
// The server enqueues every send; a turn starts only from an idle
// conversation. On an idle first send the client renders the
// optimistic row and tags it with the persisted seq from the "user"
// stream event (the moment the turn starts). The enqueue's queue
// nudge (fired before the turn starts) fetches /queue: the snapshot is
// taken at call time (the row still queued) and applied when the
// response resolves — if that lands AFTER the "user" event tagged the
// optimistic row, the skip-head guard (keyed on the CURRENT tag state)
// skips nothing and renders the delivered head as a queued row beside
// its solid twin: the duplicate. A delivered row never re-queues, so
// nothing later re-renders it away (the sync pull is append-only, the
// queue is empty, the done event does not touch queued rows).
//
// The fix: the "user" event carries the delivered queue row's id
// (queue_row). The view (1) retires any queued row already on screen
// for that id (a twin rendered by a pre-headers nudge, the guard's
// streamingConvs condition not yet true) and (2) remembers the id, so
// a stale snapshot's apply filters the delivered head out of the queue
// (a row that has left the queue must never be rendered from a
// snapshot taken before it left).
//
// D: the reported bug — the nudge's /queue snapshot (taken while the
//    row is queued) is applied AFTER the "user" event tagged the row
//    and AFTER the delivery nudge's own (fresh, empty) render: the
//    orphan persists for the rest of the turn.
// E: the pre-headers twin — the nudge's render applies before the POST
//    response (the queued row lands beside the untagged optimistic
//    row); the "user" event retires the twin at delivery.
// F: the reload's order (the report's second observation) — a
//    mid-turn-delivered row (steering) renders at its WIRE position on
//    a fresh load (between the still-running turn's rows), with no
//    queued twin: the store order is the design.
//
// Run: node queuedstale.test.mjs
//
// (Like queuelive, this suite carries the EventSource stand-in for the
// delivery nudge — plus two fetch-mock departures for the straddle:
// the stream POST enqueues the row at REQUEST time and can withhold
// its response (the warm event channel outruns the POST round-trip),
// and the /queue GET snapshots the queue at call time, resolving on
// the test's schedule (the stale-apply window).)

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

let failed = 0;
function check(name, got, want) {
  const ok = JSON.stringify(got) === JSON.stringify(want);
  if (!ok) failed++;
  console.log((ok ? "  ok " : "FAIL ") + name + (ok ? "" : "  got: " + JSON.stringify(got) + "  want: " + JSON.stringify(want)));
}

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
const enc = new TextEncoder();
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function sse() { return "event: " + arguments[0] + "\ndata: " + JSON.stringify(arguments[1]) + "\n\n"; }
function sseStream() {
  const q = [];
  let waiter = null, closed = false;
  return {
    push(name, data) { q.push(sse(name, data)); if (waiter) { const w = waiter; waiter = null; w(); } },
    close() { closed = true; if (waiter) { const w = waiter; waiter = null; w(); } },
    stream() {
      return new ReadableStream({
        pull(controller) {
          return new Promise((res) => {
            if (q.length) { controller.enqueue(enc.encode(q.shift())); res(); }
            else if (closed) { controller.close(); res(); }
            else waiter = () => { waiter = null; res(); };
          });
        }
      });
    }
  };
}

// per-scenario state + fetch mock (the stream POST enqueues at request
// time and can gate its response; the /queue GET snapshots at call
// time and resolves through qCtl).
function makeEnv(convID) {
  const env = {
    convID,
    messages: [],
    queue: [],
    busy: false,
    stream: null,
    streamGate: false
  };
  const qCtl = { manual: false, waiters: [] };
  const streamCtl = { resolve: null };
  function json(v) { return { ok: true, status: 200, headers: { get: () => "application/json" }, json: async () => v, text: async () => JSON.stringify(v) }; }
  const fetchImpl = (url, opts) => {
    const u = String(url);
    const method = (opts && opts.method) || "GET";
    if (u === "/api/me") return Promise.resolve(json({ handle: "tester", role: "admin" }));
    if (method === "POST" && u === "/api/conversations/" + convID + "/messages/stream") {
      const last = JSON.parse(String((opts && opts.body) || "{}"));
      const row = { id: env.queue.length ? env.queue[env.queue.length - 1].id + 1 : 71, content: last.message, images: [], location: null, held: false, created_at: new Date().toISOString() };
      env.queue.push(row); // the enqueue lands when the request does
      const respond = () => {
        if (env.busy) return json({ queued: true, queue: env.queue });
        return { ok: true, status: 200, headers: { get: () => "text/event-stream" }, body: env.stream.stream() };
      };
      if (env.streamGate) return new Promise((res) => { streamCtl.resolve = () => res(respond()); });
      return Promise.resolve(respond());
    }
    const msgMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages\?/);
    if (msgMatch) return Promise.resolve(json({ messages: env.messages, pending_agent_messages: [] }));
    const qMatch = u.match(/^\/api\/conversations\/([^/?]+)\/queue$/);
    if (qMatch) {
      const snap = { queue: JSON.parse(JSON.stringify(env.queue)) }; // at call time
      if (qCtl.manual) return new Promise((res) => qCtl.waiters.push({ snap, res }));
      return new Promise((res) => setTimeout(() => res(json(snap)), 1));
    }
    const metaMatch = u.match(/^\/api\/conversations\/([^/?]+)$/);
    if (metaMatch) return Promise.resolve(json({ conversation: { display_name: "M", reasoning_effort: "", workspace_id: "", purpose: "", title: "T" }, context: { tokens: 0, max_tokens: 100 } }));
    if (u === "/api/conversations") return Promise.resolve(json({ conversations: [{ id: convID, title: "T", max_display_seq: 0, last_activity_at: new Date().toISOString() }] }));
    if (u === "/api/models") return Promise.resolve(json({ models: [] }));
    return Promise.resolve({ ok: false, status: 404, headers: { get: () => null }, json: async () => ({}), text: async () => "" });
  };
  return {
    fetchImpl,
    env,
    qCtl,
    respondQueue() { const w = qCtl.waiters.splice(0, qCtl.waiters.length); w.forEach((x) => x.res(json(x.snap))); },
    releaseStreamPost() { if (streamCtl.resolve) streamCtl.resolve(); }
  };
}

function makeDom(fetchImpl) {
  let esMock = null;
  const dom = new JSDOM(html, {
    url: "http://127.0.0.1:1987/",
    runScripts: "dangerously",
    pretendToBeVisual: true,
    virtualConsole: vc,
    beforeParse(window) {
      window.requestAnimationFrame = (cb) => { cb(); return 0; };
      window.TextEncoder = TextEncoder;
      window.TextDecoder = TextDecoder;
      window.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} });
      window.fetch = fetchImpl; // installed BEFORE parse: the page's async boot (/api/me) runs during construction
      window.scrollTo = () => {};
      window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
      window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
      window.EventSource = class {
        constructor() { this.listeners = {}; esMock = this; setTimeout(() => { this.onopen && this.onopen(); }, 5); }
        addEventListener(type, fn) { (this.listeners[type] = this.listeners[type] || []).push(fn); }
        close() {}
        fire(type, data) { (this.listeners[type] || []).forEach((fn) => fn({ data: JSON.stringify(data) })); }
      };
    }
  });
  dom.window.__es = () => esMock;
  return dom;
}

function layout(log) {
  return Array.prototype.map.call(log.children, (el) => {
    let cls = "row";
    if (el.classList.contains("msg-queued")) cls = "queued";
    else if (el.classList.contains("msg-user")) cls = "user";
    else if (el.classList.contains("msg-assistant")) cls = "assistant";
    else if (el.classList.contains("msg-tool")) cls = "tool";
    const seq = el.getAttribute("data-seq");
    return cls + (seq ? "@" + seq : "*");
  });
}

function open(window, convID) {
  window.mainView.open(convID);
}

async function scenarioD() {
  console.log("D: the stale /queue snapshot, applied after the user event (the report)");
  const { fetchImpl, env, qCtl, respondQueue } = makeEnv("cD");
  const dom = makeDom(fetchImpl);
  const w = dom.window;
  await sleep(30);
  open(w, "cD");
  await sleep(60);
  w.__openEventChannel();
  await sleep(10);
  const log = w.document.getElementById("chatLog");
  const removed = [];
  const mo = new w.MutationObserver((muts) => {
    for (const m of muts) for (const n of m.removedNodes)
      if (n.nodeType === 1 && String(n.className).indexOf("msg-user") >= 0 && String(n.className).indexOf("msg-queued") < 0)
        removed.push(String(n.className));
  });
  mo.observe(log, { childList: true, subtree: true });
  env.stream = sseStream();
  qCtl.manual = true;
  w.document.getElementById("message").value = "hello D";
  w.document.getElementById("message").dispatchEvent(new w.KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
  await sleep(30);
  check("D: the optimistic row + Thinking are up", layout(log), ["user*", "assistant*"]);
  // The enqueue's nudge (the server fired it before the response
  // headers): the streaming nudge pulls, then re-fetches the queue —
  // the fetch's snapshot takes the row while it is still queued.
  w.__es().fire("queue", { conversation_id: "cD" });
  await sleep(40);
  check("D: the nudge's queue fetch is in flight (snapshot: the queued head)", qCtl.waiters.length, 1);
  // The turn starts (the server side): the user row is persisted, the
  // "user" event tags the optimistic row, the delivered mark pops the
  // queue, the delivery nudge fires.
  env.messages.push({ seq: 0, role: "user", content: "hello D", created_at: "2026-12-15T20:00:15Z" });
  env.queue = [];
  env.stream.push("user", { seq: 0, queue_row: 71 });
  await sleep(30);
  // The delivery nudge's cycle runs on a FRESH (post-mark, empty)
  // snapshot and settles first:
  qCtl.manual = false;
  w.__es().fire("queue", { conversation_id: "cD" });
  await sleep(120);
  // ...then the stale response lands (the snapshot taken at the
  // enqueue, the apply after the tag):
  respondQueue();
  await sleep(40);
  check("D: the stale snapshot renders no queued twin (the bug)", layout(log), ["user@0", "assistant*"]);
  env.stream.push("reply_start", {});
  env.stream.push("message", { delta: "hi D" });
  await sleep(40);
  env.messages.push({ seq: 1, role: "assistant", content: "hi D", created_at: "2026-12-15T20:00:20Z" });
  env.stream.push("done", { reply: "hi D", reply_seq: 1, newest_seq: 1, seqs: [0, 1], usage: { total_tokens: 1 } });
  env.stream.close();
  await sleep(500);
  check("D: final layout (wire order)", layout(log), ["user@0", "assistant@1"]);
  check("D: the solid user row never left the log", removed, []);
  mo.disconnect();
}

async function scenarioE() {
  console.log("E: the pre-headers twin (the nudge beats the POST response)");
  const { fetchImpl, env, qCtl, respondQueue, releaseStreamPost } = makeEnv("cE");
  const dom = makeDom(fetchImpl);
  const w = dom.window;
  await sleep(30);
  open(w, "cE");
  await sleep(60);
  w.__openEventChannel();
  await sleep(10);
  const log = w.document.getElementById("chatLog");
  const removed = [];
  const mo = new w.MutationObserver((muts) => {
    for (const m of muts) for (const n of m.removedNodes)
      if (n.nodeType === 1 && String(n.className).indexOf("msg-user") >= 0 && String(n.className).indexOf("msg-queued") < 0)
        removed.push(String(n.className));
  });
  mo.observe(log, { childList: true, subtree: true });
  env.stream = sseStream();
  env.streamGate = true; // the response headers wait (the channel is warmer than the round-trip)
  qCtl.manual = true;
  w.document.getElementById("message").value = "hello E";
  w.document.getElementById("message").dispatchEvent(new w.KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
  await sleep(30);
  check("E: the optimistic row is up (the stream response still in flight)", layout(log), ["user*"]);
  // The nudge arrives before the response: streamingConvs is unset —
  // the direct render, the queue fetch's snapshot takes the head.
  w.__es().fire("queue", { conversation_id: "cE" });
  await sleep(40);
  check("E: the pre-headers nudge's queue fetch is in flight", qCtl.waiters.length, 1);
  respondQueue();
  await sleep(40);
  // The snapshot applies while the optimistic row is untagged and no
  // stream owns the tail: the guard's streamingConvs condition fails —
  // the queued row lands beside the optimistic row (the state the
  // report's screenshot shows; the fix retires it at delivery).
  check("E: the queued twin lands in the strip, beside the untagged log row", [layout(log), w.document.getElementById("queueStrip").querySelectorAll(".msg-queued").length], [["user*"], 1]);
  releaseStreamPost();
  await sleep(30);
  check("E: the Thinking row lands in the log, the queued row stays in the strip", [layout(log), w.document.getElementById("queueStrip").querySelectorAll(".msg-queued").length], [["user*", "assistant*"], 1]);
  // Turn start: persist + tag + mark + the delivery nudge.
  env.messages.push({ seq: 0, role: "user", content: "hello E", created_at: "2026-12-15T20:00:15Z" });
  env.queue = [];
  env.stream.push("user", { seq: 0, queue_row: 71 });
  await sleep(30);
  check("E: the user event retires the queued twin", layout(log), ["user@0", "assistant*"]);
  qCtl.manual = false;
  w.__es().fire("queue", { conversation_id: "cE" });
  await sleep(120);
  check("E: the delivery nudge leaves a single user row", layout(log), ["user@0", "assistant*"]);
  env.stream.push("reply_start", {});
  env.stream.push("message", { delta: "hi E" });
  await sleep(40);
  env.messages.push({ seq: 1, role: "assistant", content: "hi E", created_at: "2026-12-15T20:00:20Z" });
  env.stream.push("done", { reply: "hi E", reply_seq: 1, newest_seq: 1, seqs: [0, 1], usage: { total_tokens: 1 } });
  env.stream.close();
  await sleep(500);
  check("E: final layout (wire order)", layout(log), ["user@0", "assistant@1"]);
  check("E: the solid user row never left the log", removed, []);
  mo.disconnect();
}

async function scenarioF() {
  console.log("F: the reload's order (a mid-turn delivery at its wire position)");
  const { fetchImpl, env } = makeEnv("cF");
  env.messages = [
    { seq: 0, role: "user", content: "one", created_at: "2026-12-15T19:50:00Z" },
    { seq: 1, role: "assistant", content: "working", created_at: "2026-12-15T19:50:05Z" },
    { seq: 2, role: "user", content: "steer", created_at: "2026-12-15T19:50:10Z" },
    { seq: 3, role: "assistant", content: "second half", created_at: "2026-12-15T19:50:15Z" }
  ];
  const dom = makeDom(fetchImpl);
  const w = dom.window;
  await sleep(30);
  open(w, "cF");
  await sleep(120);
  const log = w.document.getElementById("chatLog");
  // The delivery persisted MID-turn (the running turn's final answer
  // outranks it): the fresh load renders the store's wire order as-is
  // — the new user row between the running turn's rows, no queued twin.
  check("F: the fresh load renders the store's wire order", layout(log), ["user@0", "assistant@1", "user@2", "assistant@3"]);
}

await scenarioD();
await scenarioE();
await scenarioF();

if (jsdomErrors.length) check("no jsdom errors", jsdomErrors.slice(0, 5), []);
if (failed) { console.log(failed + " CHECK(S) FAILED"); process.exit(1); }
console.log("all checks passed");
process.exit(0); // the open event channels leave a watchdog interval — exit explicitly, like the other suites
