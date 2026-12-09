// The idle-send contract (the 2026-12-08 flicker fix — user: "on a
// non-queued message ... there's a flicker when pressing enter to submit
// the new message"). The send must feel INSTANT: the optimistic user row
// lands synchronously with the send call (pre-fetch — the round-trip
// delay was the blank window before the row popped in), the Send button
// is never disabled for the round trip (the double-send guard is the
// synchronous composer clear), and the "user" stream event tags the row
// (no re-render — a flicker would show up as the row leaving and coming
// back, which the mutation timeline would record).
//
// Run: cd web/test && node sendflicker.test.mjs

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const here = path.dirname(fileURLToPath(import.meta.url));
const staticDir = path.join(here, "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");
html = html.replace(
  "    async function sendChat() {",
  "    window.__sendChat = sendChat;\n    async function sendChat() {"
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
const streamEvents = [
  ["user", { seq: 0 }],
  ["delta", { delta: "Hel" }],
  ["delta", { delta: "lo there" }],
  ["done", { reply: "Hello there", reply_seq: 1, newest_seq: 1, usage: { total_tokens: 10 } }]
];
const sseResponse = () => {
  const chunks = streamEvents.map(([name, data]) => "event: " + name + "\ndata: " + JSON.stringify(data) + "\n\n");
  const body = new ReadableStream({
    start(controller) {
      for (const c of chunks) controller.enqueue(enc.encode(c));
      controller.close();
    }
  });
  return {
    ok: true,
    status: 200,
    headers: { get: (h) => (String(h).toLowerCase() === "content-type" ? "text/event-stream" : null) },
    json: async () => ({}),
    text: async () => "",
    body
  };
};

const state = { messages: {} };
const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  if (method === "POST" && u === "/api/conversations/c2/messages/stream") return sseResponse();
  const msgMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages\?/);
  if (msgMatch) {
    return {
      ok: true, status: 200, headers: { get: () => "application/json" },
      json: async () => ({ messages: state.messages[msgMatch[1]] || [], pending_agent_messages: [] }),
      text: async () => ""
    };
  }
  const metaMatch = u.match(/^\/api\/conversations\/([^/?]+)$/);
  if (metaMatch) {
    return {
      ok: true, status: 200, headers: { get: () => "application/json" },
      json: async () => ({
        conversation: { display_name: "M1", reasoning_effort: "", workspace_id: "", purpose: "", title: "New conversation" },
        context: { tokens: 0, max_tokens: 100 }
      }),
      text: async () => ""
    };
  }
  if (u === "/api/conversations") {
    return { ok: true, status: 200, headers: { get: () => "application/json" }, json: async () => ({ conversations: [] }), text: async () => "" };
  }
  return { ok: false, status: 404, headers: { get: () => null }, json: async () => ({}), text: async () => "" };
};

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:1987/",
  runScripts: "dangerously",
  pretendToBeVisual: true,
  virtualConsole: vc,
  beforeParse(window) {
    window.requestAnimationFrame = (cb) => setTimeout(() => cb(Date.now()), 16);
    window.TextDecoder = TextDecoder;
    window.TextEncoder = TextEncoder;
    window.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} });
    window.fetch = async () => ({ ok: false, status: 404, headers: { get: () => null }, json: async () => ({}), text: async () => "" });
    window.scrollTo = () => {};
    window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  }
});
const { window } = dom;
const { document } = window;
window.fetch = fetchImpl;

if (typeof window.__sendChat !== "function") {
  console.error("FATAL: seam did not land");
  process.exit(2);
}

const log = document.getElementById("chatLog");
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
await sleep(50);
window.mainView.open("c2");
await sleep(80);

console.log("idle-send contract:");

// 1. The row lands SYNCHRONOUSLY with the send call (before the fetch
// resolves) — no blank window between Enter and the row appearing.
document.getElementById("message").value = "hello";
const sendBtn = document.getElementById("sendBtn");
let btnDisabledSeen = false;
const btnObserver = new window.MutationObserver((muts) => {
  for (const m of muts) if (m.target.disabled) btnDisabledSeen = true;
});
btnObserver.observe(sendBtn, { attributes: true, attributeFilter: ["disabled"] });

// 2. The row must not leave and come back (a flicker = a remove + re-add,
// or the bubble's content cleared and refilled): the mutation timeline.
let userRowRemoved = false;
let bubbleCleared = false;
const mo = new window.MutationObserver((muts) => {
  for (const m of muts) {
    if (m.type === "childList") {
      for (const n of m.removedNodes) if (n.nodeType === 1 && String(n.className).indexOf("msg-user") >= 0) userRowRemoved = true;
    } else if (m.type === "characterData") {
      const p = m.target.parentElement;
      if (p && String(p.className).indexOf("md-bubble") >= 0 && m.target.textContent === "") bubbleCleared = true;
    }
  }
});
mo.observe(log, { childList: true, subtree: true, characterData: true });

window.__sendChat();
check("the optimistic row is in the log synchronously (before the fetch)",
  log.querySelectorAll(".msg-user").length, 1);
check("the composer cleared on send (the double-send guard)",
  document.getElementById("message").value, "");

await sleep(400);
mo.disconnect();
btnObserver.disconnect();

// 3. The turn completed: the row is tagged (no adoption re-render needed)
// and the reply streamed in.
check("the send button was never disabled during the send", btnDisabledSeen, false);
check("the user row never left the log (no flicker)", userRowRemoved, false);
check("the user bubble's content was never cleared and refilled", bubbleCleared, false);
check("the user row is tagged with the turn's seq",
  (log.querySelector('[data-seq="0"]') || {}).className, "msg msg-user");
check("the reply landed",
  log.querySelector('[data-seq="1"]') ? log.querySelector('[data-seq="1"]').textContent.indexOf("Hello there") >= 0 : false,
  true);

if (jsdomErrors.length) {
  check("no jsdom errors during the send", jsdomErrors.slice(0, 5), []);
}

if (failed) {
  console.log(failed + " CHECK(S) FAILED");
  process.exit(1);
}
console.log("all checks passed");
