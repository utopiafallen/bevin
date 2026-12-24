// The early tool-call indicator's row identity (the "tool_start" row,
// web 8159d5b) — the regression test for the duplicate-chip / stuck-
// pending class.
//
// The symptom (user report, since the eager indicator landed): when a
// turn's second model reply issues a tool call, the UI shows two chips
// for that call, and one of them stays in the "executing" state (the
// animated pending dot). The wire's call index is per MODEL REPLY
// (0..n per response — it restarts every reply), so an untagged early
// row must be adopted from the live stream's own rows: a
// conversation-log-wide index match re-hits the previous reply's
// (already tagged) row, a second row is rendered for the same call,
// and the tool_done settles the STRANDED early row (the oldest
// pending), leaving the adopted twin pulsing.
//
// The harness loads web/static/index.html in jsdom (no network, no
// paint — rAF is stubbed) and drives handleStreamEvent with the
// scripted turn.
//
// Run:
//   cd web/test
//   npm install
//   node toolpills.test.mjs
// Node >= 18. Exit code 0 = pass, 1 = a check failed, 2 = the page
// script did not load.

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const here = path.dirname(fileURLToPath(import.meta.url));
const staticDir = path.join(here, "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
// The real markdown renderer (the page loads it from /markdown.js):
// inline it so paint() has the genuine BevinMD.
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");
// The chat engine is the makeChatView factory's closure — handleStreamEvent
// is not on window. Test seam: capture the main view's handler + log at
// the declaration site (the function is hoisted, so the binding exists
// there). The thread pane (a second factory call) is never opened by the
// test, so the seam keeps the main view's.
html = html.replace(
  "    function handleStreamEvent(evt, p) {",
  "    window.__hse = handleStreamEvent; window.__chatLog = chatLog;\n    function handleStreamEvent(evt, p) {"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// The network: everything fails by default (the page's init fetches die
// silently); the history endpoint is scriptable for the doSync scenarios.
let messagesPayload = null;
const fetchImpl = async (url) => {
  if (String(url).indexOf("/messages?") >= 0) {
    return {
      ok: true,
      status: 200,
      json: async () => (messagesPayload || { messages: [], pending_agent_messages: [] }),
      text: async () => ""
    };
  }
  return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
};

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:1987/", // a real origin: localStorage works
  runScripts: "dangerously",
  pretendToBeVisual: true,
  virtualConsole: vc,
  beforeParse(window) {
    // The assertions read row structure, not paint: never run the
    // rAF-deferred painters.
    window.requestAnimationFrame = () => 0;
    window.matchMedia = () => ({
      matches: false,
      addEventListener() {},
      removeEventListener() {},
      addListener() {},
      removeListener() {}
    });
    window.fetch = async () => ({ ok: false, status: 404, json: async () => ({}), text: async () => "" });
    window.scrollTo = () => {};
    window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  }
});
const { window } = dom;
const { document } = window;
// The boot's own fetches ran against the all-404 stub (the page is
// "logged out" — fine for this test); the pull scenarios swap in the
// scriptable endpoint.
window.fetch = fetchImpl;

if (typeof window.__hse !== "function" || !window.__chatLog) {
  console.error("FATAL: the test seam did not land (the page script aborted before makeChatView)");
  console.error("  mainView:", typeof window.mainView);
  jsdomErrors.slice(0, 20).forEach((e) => console.error("  jsdomError: " + e));
  process.exit(2);
}

const log = window.__chatLog;
const evt = (name, data) => window.__hse(name, data);

let failures = 0;
function check(label, actual, want) {
  const ok = JSON.stringify(actual) === JSON.stringify(want);
  if (!ok) failures++;
  console.log((ok ? "ok   " : "FAIL ") + label + (ok ? "" : "   got=" + JSON.stringify(actual) + " want=" + JSON.stringify(want)));
}
function toolRows() {
  return Array.from(log.querySelectorAll(".msg-tool")).map((r) => {
    const chip = r.querySelector(".tool-chip");
    const dot = r.querySelector(".tool-dot");
    return {
      name: chip ? chip.getAttribute("data-tool") : "?",
      seq: r.getAttribute("data-seq"),
      pending: !!(chip && chip.classList.contains("pending")),
      dot: dot ? dot.className : "?"
    };
  });
}
const dump = () => console.log("  rows: " + JSON.stringify(toolRows()));

// ---- scenario 1: two replies, each issuing a call (wire index 0 in
// both — the index restarts per reply). The repro.
console.log("scenario 1: sequential replies, one call each (index 0 both)");
evt("user", { seq: 100 });
evt("tool_start", { name: "workspace_list", index: 0 });
evt("tool", { name: "workspace_list", index: 0, seq: 101 });
evt("tool_done", { name: "workspace_list", success: true });
evt("tool_start", { name: "workspace_list", index: 0 });
evt("tool", { name: "workspace_list", index: 0, seq: 102 });
// mid-turn: the window in which the user sees the symptom
check("mid-turn: one tool row per call (2)", toolRows().length, 2);
check("mid-turn: the pending row is the second call's", toolRows().filter((r) => r.pending).map((r) => r.seq), ["102"]);
check("mid-turn: no untagged tool row", toolRows().filter((r) => r.seq === null).length, 0);
dump();
evt("tool_done", { name: "workspace_list", success: true });
evt("done", { reply_seq: 103, newest_seq: 103, elapsed_ms: 1000, ttft_ms: 100, usage: { completion_tokens: 10, total_tokens: 50 } });
check("end: no chip left pending", toolRows().filter((r) => r.pending).length, 0);
check("end: every tool row carries its carrier's seq", toolRows().filter((r) => r.seq === null).length, 0);
check("end: one row per seq", ["101", "102"].map((s) => toolRows().filter((r) => r.seq === s).length), [1, 1]);
check("end: settled chips show the outcome", toolRows().map((r) => r.dot), ["tool-dot ok", "tool-dot ok"]);
dump();

// ---- scenario 2: one reply, two PARALLEL calls (wire indices 0 + 1),
// a second reply after it. The parallel path must keep adopting
// in place; the later reply's index 0 must not re-hit scenario 1/2's
// tagged rows.
console.log("scenario 2: parallel calls (indices 0 + 1), then a third call");
evt("tool_start", { name: "web_search", index: 0 });
evt("tool_start", { name: "web_search", index: 1 });
evt("tool", { name: "web_search", index: 0, seq: 201 });
evt("tool", { name: "web_search", index: 1, seq: 202 });
check("parallel: one row per seq", [201, 202].map((s) => toolRows().filter((r) => r.seq === String(s)).length), [1, 1]);
check("parallel: both rows pending (executing)", toolRows().filter((r) => r.pending && (r.seq === "201" || r.seq === "202")).length, 2);
check("parallel: no untagged tool row", toolRows().filter((r) => r.seq === null).length, 0);
dump();
evt("tool_done", { name: "web_search", success: true });
evt("tool_done", { name: "web_search", success: false });
check("parallel: settled in issue order (first ok, second bad)", toolRows().filter((r) => r.seq === "201" || r.seq === "202").map((r) => r.dot), ["tool-dot ok", "tool-dot bad"]);
evt("tool_start", { name: "web_search", index: 0 });
evt("tool", { name: "web_search", index: 0, seq: 301 });
check("later reply: the third call's row is tagged, not duplicated", toolRows().filter((r) => r.seq === "301").length, 1);
check("later reply: no untagged tool row", toolRows().filter((r) => r.seq === null).length, 0);
evt("tool_done", { name: "web_search", success: true });
check("later reply: settled", toolRows().filter((r) => r.seq === "301").map((r) => r.dot), ["tool-dot ok"]);
dump();

// ---- scenarios 3+4: the sync pull's orphan adoption (the safety net for a
// DROPPED "tool" event — the re-attach duplicate class). The pull needs an
// open conversation: setConvId + clearLog (not open() — its meta fetch
// 404s in the stub and the page clears the conv on 404). The live events
// simulate the in-flight turn (no local stream, so doSync's syncReady
// passes); the scripted fetch serves the pull.
console.log("scenario 3: the pull adopts the stranded early row in place");
messagesPayload = { messages: [], pending_agent_messages: [] };
window.mainView.setConvId("test-conv");
window.mainView.clearLog();
evt("user", { seq: 500 });
evt("tool_start", { name: "skill_search", index: 0 });
var tEls3 = log.querySelectorAll(".msg-tool");
var orphan3 = tEls3[tEls3.length - 1]; // the row that was just appended
check("pre-pull: the early row is untagged + pending",
  orphan3 ? { seq: orphan3.getAttribute("data-seq"), pending: orphan3.querySelector(".tool-chip").classList.contains("pending") } : null,
  { seq: null, pending: true });
messagesPayload = {
  messages: [{ seq: 501, role: "assistant", tool_calls: [{ name: "skill_search", success: true }] }],
  pending_agent_messages: []
};
await window.mainView.doSync();
check("pull: the stranded row is adopted in place (tagged with ITS carrier)",
  orphan3.getAttribute("data-seq"), "501");
check("pull: settled with the stored outcome — no twin",
  toolRows().filter((r) => r.name === "skill_search").map((r) => ({ seq: r.seq, pending: r.pending, dot: r.dot })),
  [{ seq: "501", pending: false, dot: "tool-dot ok" }]);
await window.mainView.doSync();
check("second pull: the tag dedupes — no twin rendered",
  toolRows().filter((r) => r.name === "skill_search").length, 1);

console.log("scenario 4: an OLDER carrier in the same pull can't steal the in-flight orphan");
// Two tool-only carriers in one batch: 601 (an earlier reply of this turn
// — settled) and 602 (the in-flight reply that owns the orphan). Without
// the pullLastCarrierSeq gate, 601's render would adopt the untagged
// orphan (same tool name, newest untagged row) — tagging it with the
// wrong seq + outcome while 602 renders its twin.
evt("user", { seq: 600 });
evt("tool_start", { name: "workspace_list", index: 0 });
var tEls4 = log.querySelectorAll(".msg-tool");
var orphan4 = tEls4[tEls4.length - 1];
check("pre-pull: the in-flight orphan is the untagged pending row",
  orphan4 ? { name: orphan4.querySelector(".tool-chip").getAttribute("data-tool"), seq: orphan4.getAttribute("data-seq"), pending: orphan4.querySelector(".tool-chip").classList.contains("pending") } : null,
  { name: "workspace_list", seq: null, pending: true });
messagesPayload = {
  messages: [
    { seq: 601, role: "assistant", tool_calls: [{ name: "workspace_list", success: false }] },
    { seq: 602, role: "assistant", tool_calls: [{ name: "workspace_list", success: true }] }
  ],
  pending_agent_messages: []
};
await window.mainView.doSync();
check("gate: the orphan is adopted by ITS carrier (602, ok)",
  { seq: orphan4.getAttribute("data-seq"), dot: orphan4.querySelector(".tool-dot").className, pending: orphan4.querySelector(".tool-chip").classList.contains("pending") },
  { seq: "602", dot: "tool-dot ok", pending: false });
check("gate: the older carrier renders its OWN settled row (601, bad)",
  toolRows().filter((r) => r.seq === "601").map((r) => ({ pending: r.pending, dot: r.dot })),
  [{ pending: false, dot: "tool-dot bad" }]);
check("gate: one row per carrier, no untagged row",
  toolRows().filter((r) => r.name === "workspace_list" && (r.seq === "601" || r.seq === "602")).length === 2 &&
  toolRows().filter((r) => r.name === "workspace_list" && r.seq === null).length === 0,
  true);

console.log("scenario 5: a versioned pull sets the carrier gate before diffChatLog");
window.mainView.clearLog();
evt("user", { seq: 700 });
evt("tool_start", { name: "workspace_list", index: 0 });
var tEls5 = log.querySelectorAll(".msg-tool");
var orphan5 = tEls5[tEls5.length - 1];
messagesPayload = {
  messages: [
    { seq: 701, role: "assistant", tool_calls: [{ name: "workspace_list", success: false }] },
    { seq: 702, role: "assistant", tool_calls: [{ name: "workspace_list", success: true }] }
  ],
  pending_agent_messages: [],
  state_version: 500
};
await window.mainView.doSync();
check("versioned diff: the orphan is adopted by the newest carrier", orphan5.getAttribute("data-seq"), "702");
check("versioned diff: the adopted row carries the newest outcome", orphan5.querySelector(".tool-dot").className, "tool-dot ok");
check("versioned diff: the older carrier renders its own row", toolRows().filter((r) => r.seq === "701").map((r) => r.dot), ["tool-dot bad"]);
check("versioned diff: no untagged tool row remains", toolRows().filter((r) => r.seq === null).length, 0);

console.log("scenario 6: the in-stream user pull sets the gate before its diff");
window.mainView.clearLog();
evt("user", { seq: 800 });
evt("tool_start", { name: "skill_search", index: 0 });
var tEls6 = log.querySelectorAll(".msg-tool");
var orphan6 = tEls6[tEls6.length - 1];
messagesPayload = {
  messages: [
    { seq: 801, role: "assistant", tool_calls: [{ name: "skill_search", success: false }] },
    { seq: 802, role: "assistant", tool_calls: [{ name: "skill_search", success: true }] }
  ],
  pending_agent_messages: [],
  state_version: 600
};
await window.mainView.pullNewUserRows();
check("user pull: the orphan is adopted by the newest carrier", orphan6.getAttribute("data-seq"), "802");
check("user pull: the adopted row carries the newest outcome", orphan6.querySelector(".tool-dot").className, "tool-dot ok");
check("user pull: the older carrier renders its own row", toolRows().filter((r) => r.seq === "801").map((r) => r.dot), ["tool-dot bad"]);
check("user pull: no untagged tool row remains", toolRows().filter((r) => r.seq === null).length, 0);

console.log("");
if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);
  
