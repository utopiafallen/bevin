// The queued-row display under the row-structure rework: three
// scenarios, each pinned to a real report.
//
// A: idle send (the original flicker contract) - the optimistic row
//    lands synchronously, is tagged in place by the "user" event, and
//    never leaves / re-renders (the happy event order).
// B: idle send, the race - the delivery nudge's pull fetch resolves
//    BEFORE the "user" event is processed (a proxy buffering the SSE,
//    or the EventSource channel outrunning the stream socket).
// C: the user's 2026-12-09 report: the reply is still thinking when
//    the message is queued; the delivery happens at the boundary; the
//    swap's fetch resolves AFTER the next reply's row was created -
//    the delivered row must land at the WIRE position (below the
//    settled reply, above the live one), not where the queued row
//    stood (the tail, below the live reply, above its tool chips).
//
// Run: node queuelive.test.mjs
//
// (The flicker contract's race case and the wire-position case need the
// delivery nudge's event channel, so this suite carries the same
// EventSource stand-in as queueextend.)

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

// per-scenario state + fetch mock
function makeEnv(convID) {
  const env = {
    convID,
    messages: [],
    queue: [],
    busy: false,
    stream: null,
    enqueued: []
  };
  const fetchImpl = async (url, opts) => {
    const u = String(url);
    const method = (opts && opts.method) || "GET";
    if (u === "/api/me") return json({ handle: "tester", role: "admin" });
    if (method === "POST" && u === "/api/conversations/" + convID + "/messages/stream") {
      if (env.busy) {
        // the enqueue landed (the server enqueues FIRST) - the busy
        // answer carries the queue state.
        const last = JSON.parse(String((opts && opts.body) || "{}"));
        const row = { id: env.queue.length ? env.queue[env.queue.length - 1].id + 1 : 71, content: last.message, images: [], location: null, held: false, created_at: new Date().toISOString() };
        env.queue.push(row);
        return json({ queued: true, queue: env.queue });
      }
      return { ok: true, status: 200, headers: { get: () => "text/event-stream" }, body: env.stream.stream() };
    }
    const msgMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages\?/);
    if (msgMatch) return json({ messages: env.messages, pending_agent_messages: [] });
    const qMatch = u.match(/^\/api\/conversations\/([^/?]+)\/queue$/);
    if (qMatch) return json({ queue: env.queue });
    const metaMatch = u.match(/^\/api\/conversations\/([^/?]+)$/);
    if (metaMatch) return json({ conversation: { display_name: "M", reasoning_effort: "", workspace_id: "", purpose: "", title: "T" }, context: { tokens: 0, max_tokens: 100 } });
    if (u === "/api/conversations") return json({ conversations: [{ id: convID, title: "T", max_display_seq: 0, last_activity_at: new Date().toISOString() }] });
    if (u === "/api/models") return json({ models: [] });
    return { ok: false, status: 404, headers: { get: () => null }, json: async () => ({}), text: async () => "" };
  };
  function json(v) { return { ok: true, status: 200, headers: { get: () => "application/json" }, json: async () => v, text: async () => JSON.stringify(v) }; }
  return { fetchImpl, env };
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

async function scenarioA() {
  console.log("A: idle send - the flicker contract (happy event order)");
  const { fetchImpl, env } = makeEnv("cA");
  const dom = makeDom(fetchImpl);
  const w = dom.window;
  await sleep(30);
  open(w, "cA");
  await sleep(60);
  w.__openEventChannel();
  await sleep(10);
  const log = w.document.getElementById("chatLog");
  const removed = [];
  const mo = new w.MutationObserver((muts) => {
    for (const m of muts) for (const n of m.removedNodes)
      if (n.nodeType === 1 && String(n.className).indexOf("msg-user") >= 0) removed.push(String(n.className));
  });
  mo.observe(log, { childList: true, subtree: true });
  env.stream = sseStream();
  w.document.getElementById("message").value = "hello A";
  w.document.getElementById("message").dispatchEvent(new w.KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
  await sleep(30);
  check("A: the row + Thinking row are up synchronously", layout(log), ["user*", "assistant*"]);
  // the server order: user event, then the delivery nudge
  env.messages.push({ seq: 1, role: "user", content: "hello A", created_at: "2026-12-09T05:00:00Z" });
  env.stream.push("user", { seq: 1 });
  await sleep(10);
  w.__es().fire("queue", { conversation_id: "cA" });
  env.queue = [];
  await sleep(120);
  check("A: no duplicate, no removal, order kept", layout(log), ["user@1", "assistant*"]);
  check("A: the user row never left the log", removed, []);
  env.stream.push("reply_start", {});
  env.stream.push("message", { delta: "hi A" });
  await sleep(40);
  env.messages.push({ seq: 2, role: "assistant", content: "hi A", created_at: "2026-12-09T05:00:05Z" });
  env.stream.push("done", { reply: "hi A", reply_seq: 2, newest_seq: 2, seqs: [1, 2], usage: { total_tokens: 1 } });
  env.stream.close();
  await sleep(500);
  check("A: final layout (wire order)", layout(log), ["user@1", "assistant@2"]);
  mo.disconnect();
}

async function scenarioB() {
  console.log("B: idle send - the race (the pull beats the user event)");
  const { fetchImpl, env } = makeEnv("cB");
  const dom = makeDom(fetchImpl);
  const w = dom.window;
  await sleep(30);
  open(w, "cB");
  await sleep(60);
  w.__openEventChannel();
  await sleep(10);
  const log = w.document.getElementById("chatLog");
  env.stream = sseStream();
  w.document.getElementById("message").value = "hello B";
  w.document.getElementById("message").dispatchEvent(new w.KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
  await sleep(30);
  // THE RACE: the nudge fires before the "user" event is processed;
  // the pull's fetch resolves while the optimistic row is untagged.
  env.messages.push({ seq: 1, role: "user", content: "hello B", created_at: "2026-12-09T05:10:00Z" });
  w.__es().fire("queue", { conversation_id: "cB" });
  env.queue = [];
  await sleep(150); // the pull settles - the user event still has not been processed
  env.stream.push("user", { seq: 1 }); // ...and arrives late
  await sleep(60);
  const userRows = w.document.querySelectorAll("#chatLog .msg-user").length;
  check("B: exactly one user row (no duplicate)", userRows, 1);
  check("B: layout after the late user event", layout(log), ["user@1", "assistant*"]);
  env.stream.push("reply_start", {});
  env.stream.push("message", { delta: "hi B" });
  await sleep(40);
  env.messages.push({ seq: 2, role: "assistant", content: "hi B", created_at: "2026-12-09T05:10:05Z" });
  env.stream.push("done", { reply: "hi B", reply_seq: 2, newest_seq: 2, seqs: [1, 2], usage: { total_tokens: 1 } });
  env.stream.close();
  await sleep(500);
  check("B: final layout (wire order)", layout(log), ["user@1", "assistant@2"]);
}

async function scenarioC() {
  console.log("C: the delivered row's wire position (the 2026-12-09 report)");
  const { fetchImpl, env } = makeEnv("cC");
  const dom = makeDom(fetchImpl);
  const w = dom.window;
  await sleep(30);
  open(w, "cC");
  await sleep(60);
  w.__openEventChannel();
  await sleep(10);
  const log = w.document.getElementById("chatLog");
  // Turn one: "one" - the reply is still THINKING (call one in flight).
  env.stream = sseStream();
  w.document.getElementById("message").value = "one";
  w.document.getElementById("message").dispatchEvent(new w.KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
  await sleep(30);
  env.messages.push({ seq: 1, role: "user", content: "one", created_at: "2026-12-09T05:20:00Z" });
  env.stream.push("user", { seq: 1 });
  env.stream.push("reply_start", {});
  env.stream.push("message", { delta: "working" });
  await sleep(40);
  // The user enqueues "two" while the reply thinks.
  env.busy = true;
  w.document.getElementById("message").value = "two";
  w.document.getElementById("message").dispatchEvent(new w.KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
  await sleep(60);
  check("C: the log holds only the streaming reply (no queued row in the log)", layout(log), ["user@1", "assistant*"]);
  check("C: the queued row is in the strip", w.document.getElementById("queueStrip").querySelectorAll(".msg-queued").length, 1);
  // The boundary: call one is the TOOL CARRIER - it issued a tool
  // (the chip row lands, tagged with the carrier's seq), then the
  // carrier row persists ("assistant" event), then "two" is
  // delivered (the "user" event + the nudge).
  env.stream.push("tool_start", { name: "exec", index: 0 });
  env.stream.push("tool", { name: "exec", seq: 2, index: 0 });
  env.stream.push("tool_done", { name: "exec", success: true, index: 0 });
  env.stream.push("assistant", { seq: 2 });
  await sleep(20);
  env.messages.push({ seq: 2, role: "assistant", content: "working", created_at: "2026-12-09T05:20:05Z" },
                    { seq: 3, role: "user", content: "two", created_at: "2026-12-09T05:20:20Z" });
  env.stream.push("user", { seq: 3 });
  // THE DELAYED SWAP: the nudge fires; before its pull fetch resolves,
  // call two starts (the extended reply's row is created, and the
  // queued-row wrapper keeps the queued row below it).
  w.__es().fire("queue", { conversation_id: "cC" });
  env.queue = [];
  env.stream.push("reply_start", {}); // call 2
  env.stream.push("message", { delta: "second reply" });
  await sleep(50);
  // R2 is a carrier too: its own tool batch (seq 4), persisted
  // mid-turn - the "assistant" event tags it like call one's carrier.
  env.stream.push("tool", { name: "exec", seq: 4, index: 0 });
  env.stream.push("assistant", { seq: 4 });
  await sleep(150); // the pull settles NOW - the next reply's row exists
  const userTwo = Array.prototype.filter.call(log.children, (el) => String(el.className).indexOf("msg-user") >= 0 && (el.textContent || "").indexOf("two") >= 0);
  check("C: exactly one 'two' row", userTwo.length, 1);
  // The reply two's results land; call three is the tool-less final
  // answer.
  env.stream.push("reply_start", {});
  env.stream.push("message", { delta: "final" });
  await sleep(60);
  check("C: the delivered row is at the WIRE position (below the settled reply + its chip, above reply two + its chip)",
    layout(log), ["user@1", "assistant@2", "tool@2", "user@3", "assistant@4", "tool@4", "assistant*"]);
  env.messages.push({ seq: 4, role: "assistant", content: "second reply", created_at: "2026-12-09T05:20:25Z" },
                    { seq: 5, role: "assistant", content: "final", created_at: "2026-12-09T05:20:30Z" });
  env.stream.push("done", { reply: "final", reply_seq: 5, newest_seq: 5, seqs: [1, 2, 3, 4, 5], usage: { total_tokens: 1 } });
  env.stream.close();
  await sleep(500);
  check("C: final layout = the refresh order (the store order)",
    layout(log), ["user@1", "assistant@2", "tool@2", "user@3", "assistant@4", "tool@4", "assistant@5"]);
}

await scenarioA();
await scenarioB();
await scenarioC();

if (jsdomErrors.length) check("no jsdom errors", jsdomErrors.slice(0, 5), []);
if (failed) { console.log(failed + " CHECK(S) FAILED"); process.exit(1); }
console.log("all checks passed");
process.exit(0); // the open event channels leave a watchdog interval — exit explicitly, like the other suites
