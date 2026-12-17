// The ROW-IDENTITY contract (the systemic fix for the sent-row race
// class): the client generates a token (pid) at send, the optimistic
// row is born with data-pid=token, the POST carries client_token, the
// server echoes the token on the "user" stream event and in the pulled
// rows — every binder (the stream event, the in-stream pull, the sync)
// adopts by token BEFORE the positional fallback. A send whose "user"
// event never arrives (a flaky network) becomes UNCONFIRMED — a
// visible "sending…"/"send failed" chip with a ✕ that removes the row
// and deletes the queued row by token.
//
// Scenarios:
//   A. token bind beats the positional bind (the mis-bind race): a
//      failed send leaves an untagged row; a late "user" event for the
//      FAILED send must tag THAT row (by token) — the positional bind
//      would tag the newer optimistic row with the wrong seq. A late
//      confirmation also strips the stale "send failed" chip
//      (clearUnconfirmed).
//   B. the in-stream pull adopts by token (no duplicate render when the
//      persisted row arrives before the "user" event).
//   C. the UNCONFIRMED state: a hanging send gets the visible
//      "sending…" + ✕ after 5 s; a failed send is marked "send failed"
//      immediately; the ✕ removes the row and fires the by-token
//      DELETE (best-effort).
//   D. the old-server fallback: a "user" event WITHOUT client_token
//      still binds (positional — the only untagged user row).
//
// Run: cd web/test && node rowid.test.mjs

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
let failNextSend = false;
const deleteCalls = [];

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
      if (failNextSend) {
        failNextSend = false;
        return { ok: false, status: 503, json: async () => ({ error: "network down" }), text: async () => "" };
      }
      if (streamCtl) return sseResp(streamCtl);
      return { ok: false, status: 409, json: async () => ({ error: "busy" }), text: async () => "" };
    }
    return { ok: false, status: 405, json: async () => ({}), text: async () => "" };
  }
  if (method === "DELETE") {
    const delMatch = u.match(/^\/api\/conversations\/([^/?]+)\/queue\/token\/(.+)$/);
    if (delMatch) {
      deleteCalls.push(u);
      return { ok: true, status: 200, json: async () => ({ ok: true, queue: [] }) };
    }
  }
  if (u === "/api/me") {
    return { ok: true, status: 200, json: async () => ({ handle: "tester", role: "admin" }) };
  }
  const msgMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages\?/);
  if (msgMatch) {
    const rows = state.messages[msgMatch[1]] || [];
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
const pressEnter = () =>
  document.getElementById("message").dispatchEvent(
    new window.KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true })
  );
const userRows = () =>
  Array.prototype.slice.call(mainLog().querySelectorAll(".msg-user"));
const rowByPid = (pid) => mainLog().querySelector('[data-pid="' + pid + '"]');
const plainUser = (needle) =>
  userRows().filter((el) => !el.classList.contains("msg-queued")).filter((el) => el.textContent.indexOf(needle) >= 0).length;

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
const send = (text) => {
  document.getElementById("message").value = text;
  pressEnter();
};
const endTurn = async (payload) => {
  streamCtl.push(sse("done", payload));
  streamCtl.close();
  streamCtl = null;
  await liveSleep(450);
};

// ---- A: the token bind beats the positional bind (the mis-bind race)
// Send A FAILS (the row is left UNCONFIRMED, untagged). Send B is the
// last untagged user row. The LATE "user" event for send A arrives: the
// token must tag A's row — the positional bind would tag B's row with
// the wrong seq (the mis-bind the token exists to prevent). A late
// confirmation also strips A's stale "send failed" chip.
state.list.push({ id: "c1", title: "c1", max_display_seq: 0, last_activity_at: "2026-12-16 00:00:00" });
state.messages.c1 = [];
await openConv("c1");

failNextSend = true;
send("first A");
await liveSleep(60);
const rowA = userRows().filter((r) => r.textContent.indexOf("first A") >= 0)[0];
check("A: the failed send's row stands (not dropped)", !!rowA, true);
const TOKA = rowA && rowA.getAttribute("data-pid");
check("A: the row carries its send token", typeof TOKA === "string" && TOKA.length > 0, true);
check("A: the failed row is marked unconfirmed", rowA && rowA.getAttribute("data-unconfirmed"), "failed");

streamCtl = sseStream(null);
send("second B");
await liveSleep(60);
const rowB = userRows().filter((r) => r.textContent.indexOf("second B") >= 0)[0];
const TOKB = rowB && rowB.getAttribute("data-pid");
check("A: the resend's row is optimistic", !!rowB && !rowB.getAttribute("data-seq"), true);

// The server DID receive send A (it was persisted, seq 0) — its "user"
// event arrives now, late. The token must tag rowA, NOT rowB (the last
// untagged row — the positional bind's mistake).
state.messages.c1 = [{ seq: 0, role: "user", content: "first A", client_token: TOKA, created_at: "2026-12-16T00:00:01Z" }];
streamCtl.push(sse("user", { seq: 0, client_token: TOKA }));
await liveSleep(60);
check("A: the late event tagged A's row (by token)", rowA.getAttribute("data-seq"), "0");
check("A: the late event did NOT tag B's row", rowB.getAttribute("data-seq"), null);
check("A: the late confirmation stripped the failed chip", !!rowA.querySelector(".unconf-chip"), false);
check("A: the late confirmation cleared the mark", rowA.getAttribute("data-unconfirmed"), null);

// Send B's own event (seq 1) tags B.
state.messages.c1.push({ seq: 1, role: "user", content: "second B", client_token: TOKB, created_at: "2026-12-16T00:00:02Z" });
streamCtl.push(sse("user", { seq: 1, client_token: TOKB }));
await liveSleep(60);
check("A: B's event tagged B's row", rowB.getAttribute("data-seq"), "1");
await endTurn({ reply: "ok", reply_seq: 2, newest_seq: 1, seqs: [0, 1], usage: { total_tokens: 1 } });
check("A: one settled row per send", plainUser("first A"), 1);
check("A: one settled row for B", plainUser("second B"), 1);

// ---- B: the in-stream pull adopts by token (no duplicate render)
state.list.push({ id: "c2", title: "c2", max_display_seq: 0, last_activity_at: "2026-12-16 00:00:00" });
state.messages.c2 = [];
await openConv("c2");
streamCtl = sseStream(null);
send("hello B");
await liveSleep(60);
const rowB2 = userRows().filter((r) => r.textContent.indexOf("hello B") >= 0)[0];
const TOKB2 = rowB2.getAttribute("data-pid");
// The persisted row is visible to the pull, but the "user" stream event
// has not been processed yet (it is a microtask on the other
// connection): the pull's token adoption must tag the optimistic row,
// not render a second one.
state.messages.c2 = [{ seq: 0, role: "user", content: "hello B", client_token: TOKB2, created_at: "2026-12-16T00:01:01Z" }];
es().fire("queue", { conversation_id: "c2" });
await liveSleep(120);
check("B: the pull tagged the optimistic row", rowB2.getAttribute("data-seq"), "0");
check("B: no duplicate render", plainUser("hello B"), 1);
// The "user" event arrives late — a no-op (the row is tagged).
streamCtl.push(sse("user", { seq: 0, client_token: TOKB2 }));
await liveSleep(60);
check("B: the late event is a no-op", plainUser("hello B"), 1);
await endTurn({ reply: "hi", reply_seq: 1, newest_seq: 0, seqs: [0], usage: { total_tokens: 1 } });
check("B: the turn-end sync leaves one row", plainUser("hello B"), 1);

// ---- C: the UNCONFIRMED state (the flaky-network feedback)
state.list.push({ id: "c3", title: "c3", max_display_seq: 0, last_activity_at: "2026-12-16 00:00:00" });
state.messages.c3 = [];
await openConv("c3");
streamCtl = sseStream(null); // opens, then hangs (the "user" event never arrives)
send("slow C");
await liveSleep(60);
const rowC = userRows().filter((r) => r.textContent.indexOf("slow C") >= 0)[0];
const TOKC = rowC.getAttribute("data-pid");
check("C: before the timeout there is no mark", rowC.getAttribute("data-unconfirmed"), null);
await liveSleep(5300); // the 5 s unconfirmed timer
check("C: the hanging send is marked pending", rowC.getAttribute("data-unconfirmed"), "pending");
const chip = rowC.querySelector(".unconf-chip");
check("C: the visible sending chip", chip && chip.textContent, "sending…");
check("C: the cancel button", !!rowC.querySelector(".unconf-x"), true);
rowC.querySelector(".unconf-x").click();
await sleep(30);
check("C: the ✕ removed the row", rowByPid(TOKC), null);
check(
  "C: the ✕ fired the by-token DELETE",
  deleteCalls.filter((u) => u.indexOf("/api/conversations/c3/queue/token/" + TOKC) === 0).length,
  1
);
streamCtl = null; // the hung stream is abandoned (the page's view moved on)

// The failed-send half: marked immediately (no 5 s wait), the ✕ works.
failNextSend = true;
send("dead C2");
await liveSleep(60);
const rowC2 = userRows().filter((r) => r.textContent.indexOf("dead C2") >= 0)[0];
check("C: a failed send is marked immediately", rowC2 && rowC2.getAttribute("data-unconfirmed"), "failed");
const chip2 = rowC2 && rowC2.querySelector(".unconf-chip");
check("C: the failed chip", chip2 && chip2.textContent, "send failed");
if (rowC2) rowC2.querySelector(".unconf-x").click();
await sleep(30);
check("C: the ✕ removed the failed row", userRows().filter((r) => r.textContent.indexOf("dead C2") >= 0).length, 0);
check("C: the by-token DELETE fired again", deleteCalls.length, 2);

// ---- D: the old-server fallback (no client_token in the event)
state.list.push({ id: "c4", title: "c4", max_display_seq: 0, last_activity_at: "2026-12-16 00:00:00" });
state.messages.c4 = [];
await openConv("c4");
streamCtl = sseStream(null);
send("old D");
await liveSleep(60);
const rowD = userRows().filter((r) => r.textContent.indexOf("old D") >= 0)[0];
const TOKD = rowD.getAttribute("data-pid");
// The event carries NO client_token (an old server): the positional
// bind must still tag the (only) untagged user row.
streamCtl.push(sse("user", { seq: 0 }));
await liveSleep(60);
check("D: the token-less event bound positionally", rowD.getAttribute("data-seq"), "0");
check("D: the row kept its token (for the future)", rowD.getAttribute("data-pid"), TOKD);
state.messages.c4 = [{ seq: 0, role: "user", content: "old D", client_token: TOKD, created_at: "2026-12-16T00:03:01Z" }];
await endTurn({ reply: "ok", reply_seq: 1, newest_seq: 0, seqs: [0], usage: { total_tokens: 1 } });
check("D: one settled row", plainUser("old D"), 1);

console.log("");
if (jsdomErrors.length) {
  console.log("jsdom errors: " + jsdomErrors.length);
  jsdomErrors.slice(0, 10).forEach((e) => console.log("  " + e));
}
console.log(failures ? failures + " check(s) failed" : "all checks passed");
process.exit(failures ? 1 : 0);

