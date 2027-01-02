// Chat-log scroll stickiness + overlay ordering (user report 2026-12-31).
//
// Two symptoms, one root family:
//  1. An untagged overlay row from an earlier turn (a thinking-only carrier
//     whose adoption failed) lands at the TAIL of the log after a sync
//     diff, even though its timestamp predates rows already on screen.
//     orderChatLog dumped every untagged overlay after all seq groups.
//  2. New messages drag a scrolled-up reader to the bottom: several stream
//     event paths called scrollChat() unconditionally (tool_start,
//     agentmsg, browser/vault flow cards, error notes, compaction start,
//     re-attach snapshot), unlike the paint/reasoning/tool paths that
//     measure the follow state BEFORE the append and only scroll when
//     the reader was following.
//
// Run: cd web/test && node chatscroll.test.mjs
// Node >= 18. Exit 0 = pass, 1 = a check failed, 2 = seam did not land.

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const staticDir = path.join(__dirname, "..", "static");
let html = fs.readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = fs.readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");
html = html.replace(
  "    function handleStreamEvent(evt, p) {",
  "    window.__hse = handleStreamEvent; window.__chatLog = chatLog; window.__chatScroll = chatScroll; window.__streamAsst = function () { return streamAsst; };\n    function handleStreamEvent(evt, p) {"
);
html = html.replace(
  "    function addErrorMsg(text, streamRow) {",
  "    window.__addErrorMsg = addErrorMsg;\n    function addErrorMsg(text, streamRow) {"
);
html = html.replace(
  "    async function doSync() {",
  "    window.__chatModel = { applyChatSnapshot: applyChatSnapshot, diffChatLog: diffChatLog };\n    async function doSync() {"
);

const vc = new VirtualConsole();
vc.on("jsdomError", () => {});
vc.on("error", () => {});

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:1987/",
  runScripts: "dangerously",
  pretendToBeVisual: true,
  virtualConsole: vc,
  beforeParse(window) {
    window.requestAnimationFrame = (cb) => { cb(); return 0; };
    window.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} });
    window.fetch = async () => ({ ok: false, status: 404, json: async () => ({}), text: async () => "" });
    window.scrollTo = () => {};
    window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  }
});
const { window } = dom;

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
await sleep(80);

if (typeof window.__hse !== "function" || !window.__chatLog || !window.__chatModel) {
  console.error("FATAL: test seam did not land");
  process.exit(2);
}

const log = window.__chatLog;
const scrollEl = window.__chatScroll;
const model = window.__chatModel;
const evt = (name, data) => window.__hse(name, data);

// jsdom has no layout: fake a 100px-per-row log with a 200px viewport.
let scrollTopValue = 0;
Object.defineProperty(scrollEl, "scrollHeight", {
  configurable: true,
  get() { return log.children.length * 100; }
});
Object.defineProperty(scrollEl, "clientHeight", {
  configurable: true,
  get() { return 200; }
});
Object.defineProperty(scrollEl, "scrollTop", {
  configurable: true,
  get() { return scrollTopValue; },
  set(value) { scrollTopValue = Math.max(0, Math.min(value, this.scrollHeight - this.clientHeight)); }
});
const maxTop = () => Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);

let failures = 0;
function check(label, actual, want) {
  const ok = JSON.stringify(actual) === JSON.stringify(want);
  if (!ok) failures++;
  console.log((ok ? "ok   " : "FAIL ") + label + (ok ? "" : "   got=" + JSON.stringify(actual) + " want=" + JSON.stringify(want)));
}
function seedRows(n) {
  log.innerHTML = "";
  for (let i = 1; i <= n; i++) {
    const d = window.document.createElement("div");
    d.className = "msg msg-assistant";
    d.setAttribute("data-seq", String(i));
    d.textContent = "row " + i;
    log.appendChild(d);
  }
}
function order() {
  return Array.prototype.map.call(log.children, (el) => el.getAttribute("data-seq") || ("overlay:" + (el.textContent || "").trim().slice(0, 12)));
}

// ---- 1. stream events must not drag a scrolled-up reader to the bottom ----
seedRows(5); // scrollHeight 500, clientHeight 200 -> maxTop 300
scrollTopValue = 0; // reading older history
evt("tool_start", { name: "web_search", index: 0 });
check("tool_start leaves a scrolled-up reader in place", scrollTopValue, 0);
check("tool_start still renders its row", log.querySelectorAll(".msg-tool").length, 1);

scrollTopValue = 0;
evt("agentmsg", { seq: 50, content: "delivered", created_at: "2026-12-31T03:00:00Z", from_display: "other", kind: "note" });
check("agentmsg leaves a scrolled-up reader in place", scrollTopValue, 0);
check("agentmsg still renders its row", !!log.querySelector('[data-seq="50"]'), true);

scrollTopValue = 0;
window.__addErrorMsg("network error");
check("error note leaves a scrolled-up reader in place", scrollTopValue, 0);

scrollTopValue = 0;
evt("browser_flow", { seq: 51, phase: "pending", id: "f1" });
check("browser_flow card leaves a scrolled-up reader in place", scrollTopValue, 0);

scrollTopValue = 0;
evt("vault_flow", { seq: 52, phase: "pending", id: "v1" });
check("vault_flow card leaves a scrolled-up reader in place", scrollTopValue, 0);

// Positive control: a following reader IS pinned by the same events.
seedRows(5);
scrollTopValue = maxTop(); // 300
evt("tool_start", { name: "web_search", index: 0 }); // appends bubble + tool row
check("tool_start pins a following reader to the new tail", scrollTopValue, maxTop());

// ---- 2. a stranded untagged overlay keeps its position on a sync diff ----
// A thinking-only carrier from an earlier turn (partial trace, no content,
// adoption fails: neither content nor exact reasoning matches) sits between
// seq 1 and seq 2. A diff that adds seq 3 must NOT move it to the tail.
log.innerHTML = "";
const mkTagged = (seq, role, content) => {
  const d = window.document.createElement("div");
  d.className = role === "user" ? "msg msg-user" : "msg msg-assistant";
  d.setAttribute("data-seq", String(seq));
  d._chatMsg = { seq: seq, role: role, content: content };
  log.appendChild(d);
  return d;
};
mkTagged(1, "user", "one");
const overlay = window.document.createElement("div");
overlay.className = "msg msg-assistant";
overlay.innerHTML = '<div class="bubble"><span class="thinking">Thinking</span></div><details class="reasoning"><summary>thinking</summary><pre>partial trace</pre></details>';
overlay.textContent = "OLDTRACE";
log.appendChild(overlay);
mkTagged(2, "assistant", "two");
model.applyChatSnapshot(1, [
  { seq: 1, role: "user", content: "one" },
  { seq: 2, role: "assistant", content: "two" },
  { seq: 3, role: "assistant", content: "three", reasoning: "full stored trace" }
]);
model.diffChatLog();
check("sync diff renders the new seq 3 row", !!log.querySelector('[data-seq="3"]'), true);
check("stranded overlay stays between seq 1 and seq 2, not at the tail",
  Array.prototype.map.call(log.children, (el) => el.getAttribute("data-seq") || "OVERLAY"),
  ["1", "OVERLAY", "2", "3"]);
check("stranded overlay is still untagged (not adopted, not dropped)",
  log.querySelectorAll(".msg.msg-assistant:not([data-seq])").length, 1);

// ---- 3. a queued row in the strip is untouched by a diff ----
log.innerHTML = "";
mkTagged(1, "user", "one");
const tailOverlay = window.document.createElement("div");
tailOverlay.className = "msg msg-assistant";
tailOverlay.textContent = "TAILOVERLAY";
log.appendChild(tailOverlay);
mkTagged(2, "assistant", "two");
const chip = window.document.createElement("div");
chip.className = "msg msg-user msg-queued";
chip.setAttribute("data-qid", "99");
window.document.getElementById("queueStrip").appendChild(chip);
model.applyChatSnapshot(3, [
  { seq: 1, role: "user", content: "one" },
  { seq: 2, role: "assistant", content: "two" },
  { seq: 3, role: "assistant", content: "three" }
]);
model.diffChatLog();
check("the overlay keeps its anchor and the strip row is untouched",
  [Array.prototype.map.call(log.children, (el) => el.getAttribute("data-seq") || "OVERLAY").join(","), chip.parentNode === window.document.getElementById("queueStrip")],
  ["1,OVERLAY,2,3", true]);

// ---- 4. reply tokens bind live bubbles by identity ----
evt("reply_start", { token: "tok-1" });
check("reply_start tags the fresh bubble with its token", window.__streamAsst().m.getAttribute("data-kid"), "tok-1");

// Token-first adoption: a stranded thinking-only bubble (partial trace,
// no content — the heuristic adoption's miss) is adopted by token when
// its persisted row arrives, instead of duplicating.
log.innerHTML = "";
mkTagged(1, "user", "one");
const stranded = window.document.createElement("div");
stranded.className = "msg msg-assistant";
stranded.setAttribute("data-kid", "tok-9");
stranded.innerHTML = '<div class="bubble"><span class="thinking">Thinking</span></div><details class="reasoning"><summary>thinking</summary><pre>partial trace</pre></details>';
log.appendChild(stranded);
model.applyChatSnapshot(4, [
  { seq: 1, role: "user", content: "one" },
  { seq: 2, role: "assistant", content: "full reply", reasoning: "full stored trace", client_token: "tok-9" }
]);
model.diffChatLog();
check("token adoption renders exactly one seq 2 row", log.querySelectorAll('[data-seq="2"]').length, 1);
check("token adoption consumes the stranded bubble (no untagged twin)", log.querySelectorAll(".msg.msg-assistant:not([data-seq])").length, 0);
check("token adoption re-renders the persisted content into the bubble", (log.querySelector('[data-seq="2"]') || {}).textContent.includes("full reply"), true);

// History renders stamp data-kid from client_token.
log.innerHTML = "";
model.applyChatSnapshot(5, [
  { seq: 7, role: "assistant", content: "hist", client_token: "tok-h" }
]);
model.diffChatLog();
check("history render stamps data-kid", !!log.querySelector('.msg.msg-assistant[data-kid="tok-h"][data-seq="7"]'), true);

if (failures) {
  console.error(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);  
