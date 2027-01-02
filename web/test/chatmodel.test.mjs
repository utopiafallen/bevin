// Part C core: chat base model + versioned snapshot application.
// Loads the real index.html with the standard jsdom stubs and a seam that
// exposes applyChatSnapshot and the model state. DOM diffing is the next
// increment; this test pins the model/version semantics.
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const staticDir = path.join(__dirname, "..", "static");
let html = fs.readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = fs.readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");
// Seam: expose the new model functions/state for the test.
html = html.replace(
  "    function openEventChannel() {",
  "    window.__openEventChannel = openEventChannel;\n    function openEventChannel() {"
);
html = html.replace(
  "    async function doSync() {",
  "    window.__chatModel = { applyChatSnapshot: applyChatSnapshot, diffChatLog: diffChatLog, loadHistory: loadHistory, loadOlderMessages: loadOlderMessages, doSync: doSync, pullNewUserRows: pullNewUserRows, renderQueuedRows: renderQueuedRows, placePulledUserRow: placePulledUserRow, base: function () { return chatBaseRows; }, version: function () { return chatAppliedVersion; }, startAssistantMsg: startAssistantMsg, startNewChat: startNewChat, pumpOlderMessages: pumpOlderMessages, maybeShowThreadCoach: maybeShowThreadCoach, historyState: function () { return { convID: convID, loading: historyLoading, oldestSeq: historyOldestSeq, hasMore: historyHasMore }; } };\n    async function doSync() {"
);

const vc = new VirtualConsole();
vc.on("jsdomError", () => {});

const historyResponses = {};
const queueResponses = {};
const messageFetchURLs = [];
const fetchImpl = async (url) => {
  const u = String(url);
  if (u === "/api/me") return { ok: true, status: 200, json: async () => ({ handle: "tester", role: "admin" }) };
  if (u === "/api/conversations") return { ok: true, status: 200, json: async () => ({ conversations: [] }) };
  if (u.startsWith("/api/models")) return { ok: true, status: 200, json: async () => ({ models: [] }) };
  if (/^\/api\/conversations\/[^/?]+\/stream$/.test(u)) return { ok: false, status: 409, json: async () => ({}) };
  const msgMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages(?:\?|$)/);
  if (msgMatch) {
    messageFetchURLs.push(u);
    const configured = historyResponses[msgMatch[1]];
    const response = (await (typeof configured === "function" ? configured(u) : configured)) || { messages: [], has_more: false, pending_agent_messages: [] };
    return { ok: true, status: 200, json: async () => response };
  }
  if (u.includes("/queue")) {
    const queueMatch = u.match(/^\/api\/conversations\/([^/?]+)\/queue$/);
    const configured = queueMatch ? queueResponses[queueMatch[1]] : null;
    const response = (typeof configured === "function" ? configured(u) : configured) || { queue: [] };
    return { ok: true, status: 200, json: async () => response };
  }
  return { ok: true, status: 200, json: async () => ({}) };
};

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:1987/",
  runScripts: "dangerously",
  pretendToBeVisual: true,
  virtualConsole: vc,
  beforeParse(window) {
    window.requestAnimationFrame = (cb) => { cb(); return 0; };
    window.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} });
    window.TextEncoder = TextEncoder;
    window.TextDecoder = TextDecoder;
    window.fetch = fetchImpl;
    window.scrollTo = () => {};
    window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.EventSource = class {
      constructor(url) { this.url = url; this._listeners = {}; window.__es = this; }
      addEventListener(type, fn) { (this._listeners[type] = this._listeners[type] || []).push(fn); }
      removeEventListener() {}
      close() {}
      fire(type, payload) { (this._listeners[type] || []).forEach((fn) => fn({ data: JSON.stringify(payload) })); }
    };
  }
});
const { window } = dom;

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
await sleep(80); // let boot settle

let failures = 0;
function check(label, actual, want) {
  const ok = JSON.stringify(actual) === JSON.stringify(want);
  if (!ok) failures++;
  console.log((ok ? "ok   " : "FAIL ") + label + (ok ? "" : "   got=" + JSON.stringify(actual) + " want=" + JSON.stringify(want)));
}

const model = window.__chatModel;
if (!model || typeof model.applyChatSnapshot !== "function") {
  console.error("FATAL: chat model seam did not land");
  process.exit(2);
}

check("initial version is -1", model.version(), -1);
check("initial base is empty", model.base(), {});

const applied1 = model.applyChatSnapshot(5, [
  { seq: 1, role: "user", content: "a" },
  { seq: 2, role: "assistant", content: "b" }
]);
check("newer snapshot applies", applied1, true);
check("version advances to 5", model.version(), 5);
check("base holds both rows by seq", model.base(), {
  "1": { seq: 1, role: "user", content: "a" },
  "2": { seq: 2, role: "assistant", content: "b" }
});

check("same version is stale", model.applyChatSnapshot(5, [{ seq: 9, role: "user", content: "x" }]), false);
check("base unchanged after stale", model.base()["1"].content, "a");
check("older version is stale", model.applyChatSnapshot(4, [{ seq: 9, role: "user", content: "x" }]), false);

const applied2 = model.applyChatSnapshot(6, [{ seq: 2, role: "assistant", content: "b2" }]);
check("newest snapshot applies", applied2, true);
check("version advances to 6", model.version(), 6);
check("whole replacement drops seq 1 from the model", model.base(), {
  "2": { seq: 2, role: "assistant", content: "b2" }
});

check("non-numeric version is rejected", model.applyChatSnapshot("x", []), false);
check("null messages yields empty base", model.applyChatSnapshot(7, null), true);
check("base empty after null snapshot", model.base(), {});
check("version advances to 7", model.version(), 7);

// ---- diff engine: insert missing base rows, remove deleted ones, preserve overlay ----
const log = window.document.getElementById("chatLog");
log.innerHTML = "";
const chip = window.document.createElement("div");
chip.className = "msg msg-user msg-queued";
chip.setAttribute("data-qid", "99");
log.appendChild(chip);
const live = window.document.createElement("div");
live.className = "msg msg-assistant";
log.appendChild(live);

model.applyChatSnapshot(8, [
  { seq: 1, role: "user", content: "base one" },
  { seq: 2, role: "assistant", content: "base two" }
]);
model.diffChatLog();
check("diff inserts missing base row seq 1", !!log.querySelector('[data-seq="1"]'), true);
check("diff inserts missing base row seq 2", !!log.querySelector('[data-seq="2"]'), true);
check("diff preserves the overlay chip", log.querySelectorAll(".msg-queued").length, 1);
check("diff preserves the untagged live bubble", !!log.querySelector(".msg.msg-assistant:not([data-seq])"), true);

model.applyChatSnapshot(9, [{ seq: 2, role: "assistant", content: "base two" }]);
model.diffChatLog();
check("diff removes the deleted base row seq 1", !!log.querySelector('[data-seq="1"]'), false);
check("diff keeps base row seq 2", !!log.querySelector('[data-seq="2"]'), true);
check("diff still preserves the overlay chip", log.querySelectorAll(".msg-queued").length, 1);
check("diff still preserves the live bubble", !!log.querySelector(".msg.msg-assistant:not([data-seq])"), true);

// ---- delivery: a strip row retires and the log row renders fresh ----
const stripEl = window.document.getElementById("queueStrip");
log.innerHTML = "";
stripEl.innerHTML = "";
const chip2 = window.document.createElement("div");
chip2.className = "msg msg-user msg-queued";
chip2.setAttribute("data-qid", "55");
chip2.setAttribute("data-pid", "tok1");
stripEl.appendChild(chip2);

model.applyChatSnapshot(10, [{ seq: 5, role: "user", content: "promoted", client_token: "tok1" }]);
model.diffChatLog();
check("delivery retires the strip row", chip2.isConnected, false);
check("delivery renders exactly one log row with the base seq", log.querySelectorAll('[data-seq="5"]').length, 1);
check("the delivered row is a plain user row (no queued class)", log.querySelector('[data-seq="5"]').classList.contains("msg-queued"), false);

const opt = window.document.createElement("div");
opt.className = "msg msg-user";
opt.setAttribute("data-pid", "tok2");
log.appendChild(opt);
model.applyChatSnapshot(11, [{ seq: 6, role: "user", content: "optimistic", client_token: "tok2" }]);
model.diffChatLog();
check("promotion tags the optimistic row with the base seq", opt.getAttribute("data-seq"), "6");
check("promotion does not duplicate the optimistic base row", log.querySelectorAll('[data-seq="6"]').length, 1);

// ---- update: content change re-renders the row; open details preserved ----
log.innerHTML = "";
model.applyChatSnapshot(12, [{ seq: 1, role: "user", content: "v1" }]);
model.diffChatLog();
var row1 = log.querySelector('[data-seq="1"]');
check("update setup renders seq 1", !!row1, true);
check("update setup content v1", row1.textContent.indexOf("v1") >= 0, true);

model.applyChatSnapshot(13, [{ seq: 1, role: "user", content: "v2" }]);
model.diffChatLog();
var row1b = log.querySelector('[data-seq="1"]');
check("update re-renders changed content", row1b.textContent.indexOf("v2") >= 0, true);
check("update keeps a single row for the seq", log.querySelectorAll('[data-seq="1"]').length, 1);

log.innerHTML = "";
model.applyChatSnapshot(14, [{ seq: 1, role: "assistant", content: "reply", reasoning: "think" }]);
model.diffChatLog();
var det = log.querySelector('[data-seq="1"] details');
check("update setup renders a details element", !!det, true);
if (det) det.open = true;
model.applyChatSnapshot(15, [{ seq: 1, role: "assistant", content: "reply2", reasoning: "think" }]);
model.diffChatLog();
var det2 = log.querySelector('[data-seq="1"] details');
check("update preserves open details", !!det2 && det2.open, true);

// ---- assistant adoption: adopt the untagged live bubble instead of duplicating ----
log.innerHTML = "";
const liveAsst = model.startAssistantMsg();
if (liveAsst.bubble) liveAsst.bubble.textContent = "streamed partial";
model.applyChatSnapshot(16, [{ seq: 1, role: "assistant", content: "authoritative reply", reasoning: "think" }]);
model.diffChatLog();
const asstRows = log.querySelectorAll(".msg.msg-assistant[data-seq='1']");
check("assistant adoption tags the live bubble with the base seq", asstRows.length, 1);
check("assistant adoption re-renders authoritative content", asstRows.length === 1 && asstRows[0].textContent.indexOf("authoritative reply") >= 0, true);
check("assistant adoption does not insert a duplicate", log.querySelectorAll(".msg.msg-assistant").length, 1);

// ---- paged vs full snapshots: paged merges, full replaces ----
log.innerHTML = "";
model.applyChatSnapshot(20, [{ seq: 1, role: "user", content: "full one" }, { seq: 2, role: "assistant", content: "full two" }]);
check("full snapshot replaces base", Object.keys(model.base()).length, 2);
model.applyChatSnapshot(21, [{ seq: 3, role: "user", content: "paged three" }], true);
check("paged snapshot merges and preserves older rows", Object.keys(model.base()).length, 3);
check("paged snapshot keeps seq 1", !!model.base()["1"], true);
model.applyChatSnapshot(22, [{ seq: 3, role: "user", content: "full three" }]);
check("full snapshot replaces and drops rows outside it", Object.keys(model.base()).length, 1);
check("full snapshot keeps only seq 3", !!model.base()["3"] && !model.base()["1"], true);

// ---- ordering: multiple inserts land in seq order; promotion lands at wire position ----
log.innerHTML = "";
model.applyChatSnapshot(30, [
  { seq: 3, role: "assistant", content: "three" },
  { seq: 1, role: "user", content: "one" },
  { seq: 2, role: "assistant", content: "two" }
]);
model.diffChatLog();
const seqs = Array.prototype.map.call(log.querySelectorAll("[data-seq]"), function (el) { return el.getAttribute("data-seq"); });
check("diff inserts multiple rows in seq order", seqs.join(","), "1,2,3");

log.innerHTML = "";
model.applyChatSnapshot(31, [{ seq: 1, role: "user", content: "existing" }]);
model.diffChatLog();
const chip3 = window.document.createElement("div");
chip3.className = "msg msg-user msg-queued";
chip3.setAttribute("data-qid", "77");
chip3.setAttribute("data-pid", "tok-77");
stripEl.appendChild(chip3);
model.applyChatSnapshot(32, [
  { seq: 1, role: "user", content: "existing" },
  { seq: 5, role: "user", content: "promoted five", client_token: "tok-77" }
]);
model.diffChatLog();
check("delivery retires the strip row (no in-place promotion)", chip3.isConnected, false);
const promoted = log.querySelector('[data-seq="5"]');
check("delivery renders the log row with the wire seq", !!promoted, true);
const orderAfterPromotion = Array.prototype.map.call(log.querySelectorAll("[data-seq]"), function (el) { return el.getAttribute("data-seq"); });
check("promotion lands in seq order", orderAfterPromotion.join(","), "1,5");

// ---- selection preservation on update ----
log.innerHTML = "";
model.applyChatSnapshot(40, [{ seq: 1, role: "user", content: "hello world" }]);
model.diffChatLog();
var selRow = log.querySelector('[data-seq="1"]');
function findTextNode(root, needle) {
  var w = window.document.createTreeWalker(root, window.NodeFilter.SHOW_TEXT);
  var n;
  while ((n = w.nextNode())) { if (n.textContent.indexOf(needle) >= 0) return n; }
  return null;
}
var tn = findTextNode(selRow, "hello world");
check("selection setup finds the text node", !!tn, true);
if (tn) {
  var off = tn.textContent.indexOf("world");
  var rng = window.document.createRange();
  rng.setStart(tn, off);
  rng.setEnd(tn, off + "world".length);
  var sel = window.getSelection();
  sel.removeAllRanges();
  sel.addRange(rng);
  check("selection set before update", sel.toString(), "world");
}
model.applyChatSnapshot(41, [{ seq: 1, role: "user", content: "hello world updated" }]);
model.diffChatLog();
check("selection preserved after update", window.getSelection().toString(), "world");

// ---- edge case: empty full snapshot removes base rows but preserves overlay ----
log.innerHTML = "";
const keepChip = window.document.createElement("div");
keepChip.className = "msg msg-user msg-queued";
keepChip.setAttribute("data-qid", "88");
log.appendChild(keepChip);
const baseRow = window.document.createElement("div");
baseRow.className = "msg msg-user";
baseRow.setAttribute("data-seq", "1");
log.appendChild(baseRow);
model.applyChatSnapshot(50, []);
model.diffChatLog();
check("empty full snapshot removes the base row", !!log.querySelector('[data-seq="1"]'), false);
check("empty full snapshot preserves the overlay chip", log.querySelectorAll(".msg-queued").length, 1);

// ---- paged snapshot in the diff: rows outside the page are preserved ----
log.innerHTML = "";
const keepChip2 = window.document.createElement("div");
keepChip2.className = "msg msg-user msg-queued";
keepChip2.setAttribute("data-qid", "99");
log.appendChild(keepChip2);
model.applyChatSnapshot(60, [{ seq: 1, role: "user", content: "keep me" }]);
model.diffChatLog();
check("paged diff setup renders seq 1", !!log.querySelector('[data-seq="1"]'), true);
model.applyChatSnapshot(61, [{ seq: 2, role: "assistant", content: "new page row" }], true);
model.diffChatLog(true);
check("paged diff keeps seq 1 outside the page", !!log.querySelector('[data-seq="1"]'), true);
check("paged diff inserts seq 2 from the page", !!log.querySelector('[data-seq="2"]'), true);
check("paged diff preserves the overlay chip", log.querySelectorAll(".msg-queued").length, 1);

// ---- conversation identity: a view-global model must reset on switch ----
window.mainView.setConvId("c2");
const appliedAcrossConversation = model.applyChatSnapshot(1, [
  { seq: 99, role: "user", content: "c2 row" }
]);
check("conversation switch resets the version gate", appliedAcrossConversation, true);
check("conversation switch drops the previous conversation's base", model.base(), {
  "99": { seq: 99, role: "user", content: "c2 row" }
});
window.mainView.setConvId(null);

// ---- initial history: the versioned response must populate the base ----
const c3Initial = {
  messages: [{ seq: 7, role: "user", content: "from c3 history", created_at: "2026-12-23T00:00:00Z" }],
  has_more: true,
  pending_agent_messages: [],
  state_version: 100
};
const c3Older = {
  messages: [{ seq: 6, role: "assistant", content: "older c3 row", created_at: "2026-12-22T00:00:00Z" }],
  has_more: false,
  pending_agent_messages: [],
  state_version: 100
};
historyResponses.c3 = (u) => u.includes("before=") ? c3Older : c3Initial;
log.innerHTML = "";
window.mainView.setConvId("c3");
await model.loadHistory();
check("loadHistory applies the versioned snapshot to the base", model.base()["7"] && model.base()["7"].content, "from c3 history");
check("loadHistory renders the versioned row", !!log.querySelector('[data-seq="7"]'), true);
await model.loadOlderMessages();
check("loadOlderMessages applies the paged snapshot to the base", model.base()["6"] && model.base()["6"].content, "older c3 row");
check("loadOlderMessages renders the older row", !!log.querySelector('[data-seq="6"]'), true);
model.applyChatSnapshot(102, [{ seq: 7, role: "user", content: "from c3 history" }], true);
model.diffChatLog(true);
check("a later paged diff keeps the older row", !!log.querySelector('[data-seq="6"]'), true);
window.mainView.setConvId(null);

// ---- async conversation identity: an old sync must not land in a new view ----
window.mainView.setConvId("c4");
await sleep(20);
log.innerHTML = "";
historyResponses.c4 = () => new Promise((resolve) => setTimeout(() => resolve({
  messages: [{ seq: 40, role: "user", content: "late c4 row" }],
  has_more: false,
  pending_agent_messages: [],
  state_version: 200
}), 40));
const lateSync = model.doSync();
window.mainView.setConvId("c5");
await lateSync;
await sleep(80);
check("an in-flight sync does not render after a conversation switch", !!log.querySelector('[data-seq="40"]'), false);
check("an in-flight sync does not populate the new conversation's base", !!model.base()["40"], false);
window.mainView.setConvId(null);

// ---- the in-stream pull has the same captured-conversation requirement ----
window.mainView.setConvId("c6");
historyResponses.c6 = () => new Promise((resolve) => setTimeout(() => resolve({
  messages: [{ seq: 50, role: "user", content: "late c6 row" }],
  has_more: false,
  pending_agent_messages: [],
  state_version: 300
}), 40));
const latePull = model.pullNewUserRows();
window.mainView.setConvId("c7");
await latePull;
await sleep(80);
check("an in-flight user pull does not render after a conversation switch", !!log.querySelector('[data-seq="50"]'), false);
check("an in-flight user pull does not populate the new conversation's base", !!model.base()["50"], false);
window.mainView.setConvId(null);

// ---- queue snapshots: discard stale versions and reset on conversation switch ----
window.mainView.setConvId("c8");
log.innerHTML = "";
model.renderQueuedRows([{ id: 1, content: "new queue row", images: [], location: null, held: false }], 10);
check("a versioned queue snapshot renders", stripEl.querySelectorAll(".msg-queued").length === 1 && stripEl.querySelector(".msg-queued").textContent.includes("new queue row"), true);
model.renderQueuedRows([{ id: 2, content: "stale queue row", images: [], location: null, held: false }], 9);
check("an older queue snapshot is discarded", stripEl.querySelectorAll(".msg-queued").length === 1 && stripEl.querySelector(".msg-queued").textContent.includes("new queue row"), true);
window.mainView.setConvId("c9");
model.renderQueuedRows([{ id: 3, content: "c9 queue row", images: [], location: null, held: false }], 1);
check("the queue version gate resets across conversations", stripEl.querySelectorAll(".msg-queued").length === 1 && stripEl.querySelector(".msg-queued").textContent.includes("c9 queue row"), true);
window.mainView.setConvId(null);

// ---- paged diffs preserve rows the page does not own ----
log.innerHTML = "";
const untrackedLive = window.document.createElement("div");
untrackedLive.className = "msg msg-user";
untrackedLive.setAttribute("data-seq", "999");
log.appendChild(untrackedLive);
model.applyChatSnapshot(1000, [{ seq: 1, role: "user", content: "paged base" }], true);
model.diffChatLog(true);
check("a paged diff preserves an untracked live-tagged row", !!log.querySelector('[data-seq="999"]'), true);
model.diffChatLog();
check("a full diff removes a row absent from the base", !!log.querySelector('[data-seq="999"]'), false);

// ---- deletion: an on-screen row's nudge must force a full reconciliation ----
window.__openEventChannel();
window.mainView.setConvId("c10");
log.innerHTML = "";
model.applyChatSnapshot(1, [{ seq: 1, role: "user", content: "delete me" }], false);
model.diffChatLog();
check("delete setup renders the row", !!log.querySelector('[data-seq="1"]'), true);
historyResponses.c10 = { messages: [], has_more: false, pending_agent_messages: [], state_version: 2 };
window.__es.fire("message", { conversation_id: "c10", seq: 1 });
await sleep(500);
check("an on-screen delete nudge removes the row after full sync", !!log.querySelector('[data-seq="1"]'), false);
window.mainView.setConvId(null);

// ---- final reply: the post-done full sync must not duplicate the first row ----
window.mainView.setConvId("final");
log.innerHTML = "";
model.applyChatSnapshot(1, [
  { seq: 1, role: "user", content: "first message" },
  { seq: 2, role: "assistant", content: "earlier reply" }
], false);
model.diffChatLog();
const finalLive = model.startAssistantMsg();
finalLive.bubble.textContent = "final reply";
finalLive.m.setAttribute("data-seq", "3");
historyResponses.final = {
  messages: [
    { seq: 1, role: "user", content: "first message", reasoning: null },
    { seq: 2, role: "assistant", content: "earlier reply", reasoning: null },
    { seq: 3, role: "assistant", content: "final reply" }
  ],
  has_more: false,
  pending_agent_messages: [],
  state_version: 2
};
await model.doSync();
check("final sync keeps exactly one first user row", log.querySelectorAll(".msg-user").length, 1);
check("final sync keeps the first user row's content", log.querySelector(".msg-user").textContent.includes("first message"), true);
check("final sync keeps the final assistant row", log.querySelectorAll('[data-seq="3"]').length, 1);
check("final sync preserves wire order", Array.prototype.map.call(log.children, (el) => el.getAttribute("data-seq")).join(","), "1,2,3");
window.mainView.setConvId(null);

// ---- zero-based first seq: placement must not treat seq 0 as missing ----
window.mainView.setConvId("zero");
log.innerHTML = "";
model.applyChatSnapshot(1, [
  { seq: 0, role: "user", content: "zero first message" },
  { seq: 1, role: "assistant", content: "earlier reply" }
], false);
model.diffChatLog();
log.querySelector('[data-seq="0"]').remove();
historyResponses.zero = {
  messages: [
    { seq: 0, role: "user", content: "zero first message" },
    { seq: 1, role: "assistant", content: "earlier reply" },
    { seq: 2, role: "user", content: "new user message" }
  ],
  has_more: false,
  pending_agent_messages: [],
  state_version: 2
};
await model.doSync();
check("seq zero first row returns in wire order", Array.prototype.map.call(log.children, (el) => el.getAttribute("data-seq")).join(","), "0,1,2");
window.mainView.setConvId(null);

// ---- pulled-row placement also accepts seq zero and its anchor ----
log.innerHTML = "";
const higher1 = window.document.createElement("div");
higher1.className = "msg msg-user";
higher1.setAttribute("data-seq", "1");
log.appendChild(higher1);
const higher2 = window.document.createElement("div");
higher2.className = "msg msg-assistant";
higher2.setAttribute("data-seq", "2");
log.appendChild(higher2);
const zeroRow = window.document.createElement("div");
zeroRow.className = "msg msg-user";
zeroRow.setAttribute("data-seq", "0");
log.appendChild(zeroRow);
model.placePulledUserRow(0, [zeroRow]);
check("pulled seq zero moves before higher rows", Array.prototype.map.call(log.children, (el) => el.getAttribute("data-seq")).join(","), "0,1,2");
const zeroRow2 = window.document.createElement("div");
zeroRow2.className = "msg msg-user";
zeroRow2.setAttribute("data-seq", "0");
log.appendChild(zeroRow2);
model.placePulledUserRow(0, [zeroRow2]);
check("pulled seq zero stays below an existing zero row", Array.prototype.map.call(log.children, (el) => el.getAttribute("data-seq")).join(","), "0,0,1,2");

// ---- token-less mid-turn steering: the delivered user row must precede the live reply ----
window.mainView.setConvId("steer");
log.innerHTML = "";
model.applyChatSnapshot(1, [
  { seq: 1, role: "user", content: "first message" },
  { seq: 2, role: "assistant", content: "earlier reply" }
], false);
model.diffChatLog();
const steeringLive = model.startAssistantMsg();
steeringLive.bubble.textContent = "answering steering";
model.renderQueuedRows([{ id: 91, content: "steering message", images: [], location: null, held: false }]);
const steeringMessages = [
  { seq: 1, role: "user", content: "first message" },
  { seq: 2, role: "assistant", content: "earlier reply" },
  { seq: 3, role: "user", content: "steering message" },
  { seq: 4, role: "assistant", content: "answering steering" }
];
model.applyChatSnapshot(2, steeringMessages, false);
model.diffChatLog();
model.renderQueuedRows([]);
check("token-less steering stays above the live reply", Array.prototype.map.call(log.children, (el) => el.getAttribute("data-seq")).join(","), "1,2,3,4");
check("token-less steering has no duplicate live assistant bubble", log.querySelectorAll(".msg.msg-assistant:not([data-seq])").length, 0);
window.mainView.setConvId(null);

// ---- systemic identity + ordering: token-less steering on the first user row ----
window.mainView.setConvId("steerFirst");
log.innerHTML = "";
const firstSteeringLive = model.startAssistantMsg();
firstSteeringLive.bubble.textContent = "answering first steering";
model.renderQueuedRows([{ id: 92, content: "first steering", images: [], location: null, held: false }]);
model.applyChatSnapshot(1, [
  { seq: 0, role: "user", content: "first steering" },
  { seq: 1, role: "assistant", content: "answering first steering" }
], false);
model.diffChatLog();
model.renderQueuedRows([]);
check("first token-less steering row is adopted in wire order", Array.prototype.map.call(log.children, (el) => el.getAttribute("data-seq")).join(","), "0,1");
check("first token-less steering has no duplicate live assistant bubble", log.querySelectorAll(".msg.msg-assistant:not([data-seq])").length, 0);
window.mainView.setConvId(null);

// ---- scroll anchoring: tail appends must not pull a reader away ----
window.mainView.setConvId("scroll");
log.innerHTML = "";
const scrollEl = window.document.getElementById("chatScroll");
const rowHeight = 100;
let scrollTopValue = 0;
Object.defineProperty(scrollEl, "scrollHeight", {
  configurable: true,
  get() { return log.children.length * rowHeight; }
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
historyResponses.scroll = (u) => u.includes("before=") ? {
  messages: [{ seq: 0, role: "user", content: "older" }],
  has_more: false,
  pending_agent_messages: [],
  state_version: 3
} : {
  messages: [
    { seq: 1, role: "user", content: "one" },
    { seq: 2, role: "assistant", content: "two" },
    { seq: 3, role: "user", content: "three" }
  ],
  has_more: true,
  pending_agent_messages: [],
  state_version: 1
};
await model.loadHistory();
scrollTopValue = 0; // reading older history: not within 80px of the bottom
model.applyChatSnapshot(2, [{ seq: 4, role: "assistant", content: "tail" }], true);
model.diffChatLog(true);
check("tail append leaves a scrolled-up reader in place", scrollTopValue, 0);
scrollTopValue = 0;
await model.loadOlderMessages();
check("prepend preserves the reader's anchor", scrollTopValue, 100);
scrollTopValue = 300; // following the tail: 500 - 300 - 200 = 0
model.applyChatSnapshot(4, [{ seq: 5, role: "user", content: "new tail" }], true);
model.diffChatLog(true);
check("tail append keeps a following reader pinned", scrollTopValue, 400);

const scrollRows = [1, 2, 3, 4, 5].map(function (seq) {
  return { seq: seq, role: seq % 2 ? "user" : "assistant", content: "row " + seq };
});
window.mainView.setConvId("scrollSync");
log.innerHTML = "";
model.applyChatSnapshot(10, scrollRows, false);
model.diffChatLog();
scrollTopValue = 300;
historyResponses.scrollSync = () => new Promise((resolve) => setTimeout(() => resolve({
  messages: scrollRows.concat([{ seq: 6, role: "user", content: "late tail" }]),
  has_more: false,
  pending_agent_messages: [],
  state_version: 2
}), 40));
const scrollSync = model.doSync();
scrollTopValue = 0; // the reader moves up while the sync is in flight
await scrollSync;
check("sync finishing after scroll-up does not pull the reader", scrollTopValue, 0);

window.mainView.setConvId("scrollPull");
log.innerHTML = "";
model.applyChatSnapshot(10, scrollRows, false);
model.diffChatLog();
scrollTopValue = 300;
historyResponses.scrollPull = () => new Promise((resolve) => setTimeout(() => resolve({
  messages: scrollRows.concat([{ seq: 6, role: "user", content: "late user row" }]),
  has_more: false,
  pending_agent_messages: [],
  state_version: 2
}), 40));
const scrollPull = model.pullNewUserRows();
scrollTopValue = 0;
await scrollPull;
check("user-row pull finishing after scroll-up does not pull the reader", scrollTopValue, 0);
window.mainView.setConvId(null);

// ---- short history fills older pages ----
window.mainView.setConvId("fill");
window.mainView.resetCursors();
log.innerHTML = "";
scrollTopValue = 0;
let fillBeforeCalls = 0;
historyResponses.fill = (u) => {
  if (u.includes("before=")) {
    fillBeforeCalls++;
    return { messages: [{ seq: 0, role: "user", content: "older fill", created_at: "2026-12-25T00:00:00Z" }], has_more: false, pending_agent_messages: [], state_version: 2 };
  }
  return { messages: [{ seq: 1, role: "user", content: "initial fill", created_at: "2026-12-25T00:00:00Z" }], has_more: true, pending_agent_messages: [], state_version: 1 };
};
await model.loadHistory();
await sleep(50);
check("a short initial page loads older history", fillBeforeCalls, 1);
check("the older row is rendered", !!log.querySelector('[data-seq="0"]'), true);

window.mainView.setConvId("noFill");
window.mainView.resetCursors();
log.innerHTML = "";
let noFillBeforeCalls = 0;
historyResponses.noFill = (u) => {
  if (u.includes("before=")) {
    noFillBeforeCalls++;
    return { messages: [{ seq: 0, role: "user", content: "unexpected older", created_at: "2026-12-25T00:00:00Z" }], has_more: false, pending_agent_messages: [], state_version: 2 };
  }
  return { messages: [
    { seq: 1, role: "user", content: "one", created_at: "2026-12-25T00:00:00Z" },
    { seq: 2, role: "assistant", content: "two", created_at: "2026-12-25T00:00:00Z" },
    { seq: 3, role: "user", content: "three", created_at: "2026-12-25T00:00:00Z" }
  ], has_more: true, pending_agent_messages: [], state_version: 1 };
};
await model.loadHistory();
await sleep(50);
check("a scrollable initial page does not auto-fetch", noFillBeforeCalls, 0);

// ---- notes do not block history or linger after New chat ----
window.__chatModel.startNewChat();
check("New chat leaves no note in the log", log.children.length, 0);
const note = window.document.createElement("p");
note.className = "muted";
note.textContent = "note";
log.appendChild(note);
window.mainView.setConvId("noteGuard");
window.mainView.resetCursors();
historyResponses.noteGuard = { messages: [{ seq: 1, role: "user", content: "from note guard", created_at: "2026-12-25T00:00:00Z" }], has_more: false, pending_agent_messages: [], state_version: 1 };
await model.loadHistory();
check("a note does not block history initialization", !!log.querySelector('[data-seq="1"]'), true);

window.mainView.setConvId("realRowGuard");
window.mainView.resetCursors();
log.innerHTML = "";
const realRow = window.document.createElement("div");
realRow.className = "msg msg-user";
log.appendChild(realRow);
historyResponses.realRowGuard = { messages: [{ seq: 1, role: "user", content: "duplicate", created_at: "2026-12-25T00:00:00Z" }], has_more: false, pending_agent_messages: [], state_version: 1 };
await model.loadHistory();
check("a real row still suppresses duplicate history", !!log.querySelector('[data-seq="1"]'), false);
window.mainView.setConvId(null);

// ---- a conversation switch during an older-page fill ----
function deferredRace() {
  let resolve;
  const promise = new Promise((r) => { resolve = r; });
  return { promise, resolve };
}
const raceAOlder = deferredRace();
const raceBOlder = deferredRace();
const raceInitial = (prefix) => ({
  messages: [
    { seq: 1, id: 101, role: "user", content: prefix + " question", created_at: "2026-12-25T00:00:00Z" },
    { seq: 2, id: 102, role: "assistant", content: prefix + " answer", created_at: "2026-12-25T00:00:01Z" }
  ],
  has_more: true,
  pending_agent_messages: [],
  state_version: 1
});
historyResponses.raceA = (u) => u.includes("before=") ? raceAOlder.promise : raceInitial("A");
historyResponses.raceB = (u) => u.includes("before=") ? raceBOlder.promise : raceInitial("B");
window.document.querySelectorAll(".thread-coach-toast").forEach((el) => el.remove());
window.__threadCoachOffered = false;
try { window.localStorage.removeItem("bevin.threadCoachV1"); } catch (e) {}
window.mainView.setConvId("raceA");
window.mainView.resetCursors();
log.innerHTML = "";
const raceALoad = model.loadHistory();
await sleep(60);
check("race setup starts A older page", model.historyState().loading, true);
window.mainView.setConvId("raceB");
window.mainView.resetCursors();
log.innerHTML = "";
const raceBLoad = model.loadHistory();
await sleep(60);
check("race setup starts B older page", model.historyState().loading, true);
raceAOlder.resolve({
  messages: [{ seq: 0, id: 100, role: "user", content: "stale A older", created_at: "2026-12-24T00:00:00Z" }],
  has_more: false,
  pending_agent_messages: [],
  state_version: 2
});
await raceALoad;
await sleep(60);
check("stale A completion preserves B loading", model.historyState().loading, true);
check("stale A row is not rendered", !!log.querySelector('[data-seq="0"]'), false);
check("stale A completion does not show coach", !!window.document.querySelector(".thread-coach-toast"), false);
raceBOlder.resolve({
  messages: [{ seq: 0, id: 200, role: "user", content: "B older", created_at: "2026-12-24T00:00:00Z" }],
  has_more: false,
  pending_agent_messages: [],
  state_version: 2
});
await raceBLoad;
await sleep(60);
check("current B coach still appears", !!window.document.querySelector(".thread-coach-toast"), true);
window.mainView.setConvId(null);
window.mainView.resetCursors();
window.document.querySelectorAll(".thread-coach-toast").forEach((el) => el.remove());

// ---- reopening a conversation must also invalidate its older generation ----
const generationFirstOlder = deferredRace();
const generationSecondOlder = deferredRace();
let generationAOlderCalls = 0;
const generationInitial = {
  messages: [
    { seq: 11, id: 111, role: "user", content: "current A question", created_at: "2026-12-25T00:00:00Z" },
    { seq: 12, id: 112, role: "assistant", content: "current A answer", created_at: "2026-12-25T00:00:01Z" }
  ],
  has_more: true,
  pending_agent_messages: [],
  state_version: 1
};
historyResponses.generationA = (u) => {
  if (!u.includes("before=")) return generationInitial;
  generationAOlderCalls++;
  return generationAOlderCalls === 1 ? generationFirstOlder.promise : generationSecondOlder.promise;
};
historyResponses.generationB = { messages: [], has_more: false, pending_agent_messages: [], state_version: 1 };
window.mainView.setConvId("generationA");
window.mainView.resetCursors();
log.innerHTML = "";
const generationFirstLoad = model.loadHistory();
await sleep(60);
check("generation setup starts first A older page", model.historyState().loading, true);
window.mainView.setConvId("generationB");
window.mainView.resetCursors();
log.innerHTML = "";
const generationBLoad = model.loadHistory();
await generationBLoad;
window.mainView.setConvId("generationA");
window.mainView.resetCursors();
log.innerHTML = "";
const generationSecondLoad = model.loadHistory();
await sleep(60);
check("generation setup starts reopened A older page", model.historyState().loading, true);
generationFirstOlder.resolve({
  messages: [{ seq: 10, id: 110, role: "user", content: "stale first A older", created_at: "2026-12-24T00:00:00Z" }],
  has_more: false,
  pending_agent_messages: [],
  state_version: 2
});
await generationFirstLoad;
await sleep(60);
check("reopened A preserves new loading", model.historyState().loading, true);
check("reopened A rejects old row", !!log.querySelector('[data-seq="10"]'), false);
generationSecondOlder.resolve({
  messages: [{ seq: 10, id: 110, role: "user", content: "current A older", created_at: "2026-12-24T00:00:00Z" }],
  has_more: false,
  pending_agent_messages: [],
  state_version: 2
});
await generationSecondLoad;
await sleep(60);
check("reopened A current older row renders", !!log.querySelector('[data-seq="10"]'), true);
window.mainView.setConvId(null);
window.mainView.resetCursors();
window.document.querySelectorAll(".thread-coach-toast").forEach((el) => el.remove());

// ---- queue ordering regressions ----
window.mainView.setConvId("orderLegacy");
window.mainView.resetCursors();
log.innerHTML = "";
model.renderQueuedRows([{ id: 42, content: "queued image", client_token: "", images: [{ name: "x.png", url: "/x.png" }], location: null, held: false }], 1);
model.applyChatSnapshot(1, [
  { seq: 1, role: "user", content: "old user" },
  { seq: 2, role: "assistant", content: "old answer" },
  { seq: 3, role: "user", content: "queued image\n(1 image: uploads/x.png)", client_token: "queue-42", attachments: [{ kind: "image", name: "x.png", url: "/x.png" }] },
  { seq: 4, role: "assistant", content: "new answer" }
], false);
model.diffChatLog();
check("tokenless mismatch does not leave a duplicate queued row", stripEl.querySelectorAll(".msg-queued").length, 0);
check("tokenless mismatch preserves seq order", Array.from(log.querySelectorAll("[data-seq]")).map((el) => el.getAttribute("data-seq")).join(","), "1,2,3,4");

window.mainView.setConvId("orderMissingPid");
window.mainView.resetCursors();
log.innerHTML = "";
model.renderQueuedRows([{ id: 43, content: "queued image", client_token: "", images: [{ name: "x.png", url: "/x.png" }], location: null, held: false }], 1);
stripEl.querySelector('[data-qid="43"]').removeAttribute("data-pid");
model.applyChatSnapshot(1, [
  { seq: 1, role: "user", content: "old user" },
  { seq: 2, role: "assistant", content: "old answer" },
  { seq: 3, role: "user", content: "queued image\n(1 image: uploads/x.png)", client_token: "queue-43", attachments: [{ kind: "image", name: "x.png", url: "/x.png" }] },
  { seq: 4, role: "assistant", content: "new answer" }
], false);
model.diffChatLog();
check("missing chip token does not leave a duplicate queued row", stripEl.querySelectorAll(".msg-queued").length, 0);
check("missing chip token preserves seq order", Array.from(log.querySelectorAll("[data-seq]")).map((el) => el.getAttribute("data-seq")).join(","), "1,2,3,4");
window.mainView.setConvId(null);
window.mainView.resetCursors();

window.mainView.setConvId("orderVersions");
window.mainView.resetCursors();
log.innerHTML = "";
model.renderQueuedRows([{ id: 51, content: "new queue row", client_token: "tok51", images: [], location: null, held: false }], 2);
model.renderQueuedRows([{ id: 52, content: "stale queue row", client_token: "tok52", images: [], location: null, held: false }], 1);
check("older queue snapshot is ignored", stripEl.querySelectorAll(".msg-queued").length, 1);
check("newer queue row remains", !!stripEl.querySelector('[data-qid="51"]'), true);
check("older queue row is absent", !stripEl.querySelector('[data-qid="52"]'), true);

window.mainView.setConvId("orderOverlays");
window.mainView.resetCursors();
log.innerHTML = "";
model.renderQueuedRows([
  { id: 61, content: "first queued", client_token: "tok61", images: [], location: null, held: false },
  { id: 62, content: "second queued", client_token: "tok62", images: [], location: null, held: false }
], 1);
const liveOverlay = window.document.createElement("div");
liveOverlay.className = "msg msg-assistant";
liveOverlay.textContent = "unmatched live overlay";
log.appendChild(liveOverlay);
model.applyChatSnapshot(1, [
  { seq: 1, role: "user", content: "old user" },
  { seq: 2, role: "assistant", content: "old answer" },
  { seq: 3, role: "user", content: "first queued", client_token: "tok61" },
  { seq: 4, role: "user", content: "second queued", client_token: "tok62" },
  { seq: 5, role: "assistant", content: "new answer" }
], false);
model.diffChatLog();
check("multiple queued rows adopt by token", stripEl.querySelectorAll(".msg-queued").length, 0);
check("multiple queued rows preserve seq order", Array.from(log.querySelectorAll("[data-seq]")).map((el) => el.getAttribute("data-seq")).join(","), "1,2,3,4,5");
check("unmatched live overlay remains after base rows", log.lastElementChild === liveOverlay, true);

const staleFetch = deferredRace();
const freshFetch = deferredRace();
let orderFetchCalls = 0;
queueResponses.orderFetch = () => {
  orderFetchCalls++;
  return orderFetchCalls === 1 ? staleFetch.promise : freshFetch.promise;
};
window.mainView.setConvId("orderFetch");
window.mainView.resetCursors();
log.innerHTML = "";
const staleLoad = model.renderQueuedRows();
const freshLoad = model.renderQueuedRows();
freshFetch.resolve({ queue: [{ id: 52, content: "fresh queue row", client_token: "tok52", images: [], location: null, held: false }], state_version: 2 });
await freshLoad;
await sleep(20);
staleFetch.resolve({ queue: [{ id: 51, content: "stale queue row", client_token: "tok51", images: [], location: null, held: false }], state_version: 1 });
await staleLoad;
await sleep(20);
check("out-of-order queue fetch keeps fresh row", !!stripEl.querySelector('[data-qid="52"]'), true);
check("out-of-order queue fetch rejects stale row", !stripEl.querySelector('[data-qid="51"]'), true);
check("out-of-order queue fetch leaves one chip", stripEl.querySelectorAll(".msg-queued").length, 1);
window.mainView.setConvId(null);
window.mainView.resetCursors();

// ---- compaction adoption and stale-snapshot handling ----
function makeCompactionMarker(label) {
  const marker = window.document.createElement("div");
  marker.className = "msg-compaction";
  marker.innerHTML = '<div class="cp-line"><span class="cp-label"></span></div>';
  marker.querySelector(".cp-label").textContent = label;
  log.appendChild(marker);
  return marker;
}
window.marks = [];
window.mainView.setConvId("compactionStale");
window.mainView.resetCursors();
log.innerHTML = "";
const staleMarker = makeCompactionMarker("Context compacted from 100 to 50 tokens");
model.applyChatSnapshot(2, [{ seq: 99, role: "assistant", content: "newer" }], false);
historyResponses.compactionStale = {
  messages: [{ seq: 1, role: "summary", content: "summary", compacted_from: 100, compacted_to: 50 }],
  has_more: false,
  pending_agent_messages: [],
  state_version: 1
};
await model.doSync();
check("stale compaction does not duplicate marker", log.querySelectorAll(".msg-compaction").length, 1);
check("stale marker remains untagged", staleMarker.getAttribute("data-seq"), null);

window.mainView.setConvId("compactionCurrent");
window.mainView.resetCursors();
log.innerHTML = "";
const currentMarker = makeCompactionMarker("Context compacted from 100 to 50 tokens");
historyResponses.compactionCurrent = {
  messages: [{ seq: 1, role: "summary", content: "summary", compacted_from: 100, compacted_to: 50 }],
  has_more: false,
  pending_agent_messages: [],
  state_version: 1
};
await model.doSync();
check("current compaction adopts existing marker", log.querySelectorAll(".msg-compaction").length, 1);
check("current marker receives sequence", currentMarker.getAttribute("data-seq"), "1");
delete window.marks;
window.mainView.setConvId(null);
window.mainView.resetCursors();

// ---- same-version responses can still require a DOM rebuild ----
window.mainView.setConvId("sameVersion");
window.mainView.resetCursors();
log.innerHTML = "";
const sameVersionMessages = [{ seq: 1, role: "user", content: "same version" }];
model.applyChatSnapshot(1, sameVersionMessages, false);
model.diffChatLog(false);
log.innerHTML = "";
historyResponses.sameVersion = {
  messages: sameVersionMessages,
  has_more: false,
  pending_agent_messages: [],
  state_version: 1
};
await model.doSync();
check("same-version sync rebuilds cleared log", !!log.querySelector('[data-seq="1"]'), true);
check("same-version sync does not duplicate row", log.querySelectorAll('[data-seq="1"]').length, 1);
window.mainView.setConvId(null);
window.mainView.resetCursors();

// ---- lazy-load cursor: a sync/stream that renders first must not strand it ----
window.mainView.setConvId("pgPre");
window.mainView.resetCursors();
log.innerHTML = "";
historyResponses.pgPre = {
  messages: [
    { seq: 30, role: "user", content: "pgPre newest page", created_at: "2026-12-24T00:00:00Z" },
    { seq: 31, role: "assistant", content: "pgPre newest page reply", created_at: "2026-12-24T00:00:00Z" }
  ],
  has_more: true,
  pending_agent_messages: [],
  state_version: 1
};
const preRendered = window.document.createElement("div");
preRendered.className = "msg msg-user";
preRendered.setAttribute("data-seq", "31");
log.appendChild(preRendered);
await model.loadHistory();
check("loadHistory adopts the cursor when rows rendered first", model.historyState().oldestSeq, 30);
check("loadHistory adopts hasMore when rows rendered first", model.historyState().hasMore, true);
window.mainView.setConvId(null);
window.mainView.resetCursors();

// ---- lazy-load cursor: a full reconnect sync covers the whole history ----
window.mainView.setConvId("pgFull");
window.mainView.resetCursors();
log.innerHTML = "";
historyResponses.pgFull = (u) => {
  if (u.includes("before=")) return {
    messages: [{ seq: 29, role: "user", content: "pgFull older", created_at: "2026-12-24T00:00:00Z" }],
    has_more: false, pending_agent_messages: [], state_version: 5
  };
  if (u.includes("limit=")) return {
    messages: [
      { seq: 30, role: "user", content: "pgFull newest page", created_at: "2026-12-24T00:00:00Z" },
      { seq: 31, role: "assistant", content: "pgFull newest page reply", created_at: "2026-12-24T00:00:00Z" }
    ],
    has_more: true, pending_agent_messages: [], state_version: 5
  };
  return {
    messages: [
      { seq: 28, role: "user", content: "pgFull head", created_at: "2026-12-24T00:00:00Z" },
      { seq: 29, role: "user", content: "pgFull older", created_at: "2026-12-24T00:00:00Z" },
      { seq: 30, role: "user", content: "pgFull newest page", created_at: "2026-12-24T00:00:00Z" },
      { seq: 31, role: "assistant", content: "pgFull newest page reply", created_at: "2026-12-24T00:00:00Z" }
    ],
    has_more: false, pending_agent_messages: [], state_version: 5
  };
};
await model.loadHistory(); // the short jsdom viewport pumps one older page too
check("pgFull initial load reaches the older page", model.historyState().oldestSeq, 29);
check("pgFull initial load exhausts the older page", model.historyState().hasMore, false);
window.mainView.scheduleSync(true); // the reconnect catch-up: a full sync
await sleep(450);
check("full sync renders the head row", !!log.querySelector('[data-seq="28"]'), true);
check("full sync moves the cursor to the head", model.historyState().oldestSeq, 28);
check("full sync reports no more pages", model.historyState().hasMore, false);
await model.loadOlderMessages();
check("no older page is fetched after a full sync", model.historyState().oldestSeq, 28);
window.mainView.setConvId(null);
window.mainView.resetCursors();

// ---- lazy-load pump: a reader already at the top gets the next page ----
window.mainView.setConvId("pgPump");
window.mainView.resetCursors();
log.innerHTML = "";
historyResponses.pgPump = (u) => u.includes("before=") ? {
  messages: [{ seq: 29, role: "user", content: "pgPump older", created_at: "2026-12-24T00:00:00Z" }],
  has_more: false, pending_agent_messages: [], state_version: 7
} : {
  messages: [
    { seq: 30, role: "user", content: "pgPump newest page", created_at: "2026-12-24T00:00:00Z" },
    { seq: 31, role: "assistant", content: "pgPump newest page reply", created_at: "2026-12-24T00:00:00Z" }
  ],
  has_more: true, pending_agent_messages: [], state_version: 7
};
const pumpScroll = window.document.querySelector(".chat-scroll");
Object.defineProperty(pumpScroll, "scrollHeight", { value: 1000, configurable: true });
Object.defineProperty(pumpScroll, "clientHeight", { value: 200, configurable: true });
await model.loadHistory();
pumpScroll.scrollTop = 0; // the reader is at the top of an overflowing log
await model.pumpOlderMessages();
check("pump loads the next page when the reader is at the top", !!log.querySelector('[data-seq="29"]'), true);
delete pumpScroll.scrollHeight;
delete pumpScroll.clientHeight;
window.mainView.setConvId(null);
window.mainView.resetCursors();

// ---- switch: a full sync armed before the switch must not fire on the new conversation ----
// A deletion nudge / reconnect catch-up can arm a full (unbounded) sync for
// the conversation being left; opening the next one must drop that pending
// sync and render only the paged initial history (the full pull is what
// hitches on long conversations).
historyResponses.swSwitch = (u) => u.includes("limit=") ? {
  messages: [
    { seq: 30, role: "user", content: "swSwitch newest page", created_at: "2026-12-24T00:00:00Z" },
    { seq: 31, role: "assistant", content: "swSwitch newest page reply", created_at: "2026-12-24T00:00:00Z" }
  ],
  has_more: true, pending_agent_messages: [], state_version: 5
} : {
  messages: [
    { seq: 28, role: "user", content: "swSwitch head", created_at: "2026-12-24T00:00:00Z" },
    { seq: 29, role: "user", content: "swSwitch older", created_at: "2026-12-24T00:00:00Z" },
    { seq: 30, role: "user", content: "swSwitch newest page", created_at: "2026-12-24T00:00:00Z" },
    { seq: 31, role: "assistant", content: "swSwitch newest page reply", created_at: "2026-12-24T00:00:00Z" }
  ],
  has_more: false, pending_agent_messages: [], state_version: 5
};
messageFetchURLs.length = 0;
window.mainView.setConvId("swSwitch");
window.mainView.resetCursors();
log.innerHTML = "";
window.mainView.scheduleSync(true); // full sync armed for the conversation being left
window.mainView.open("swSwitch"); // the switch itself
await sleep(600);
check("switch drops the pending full sync (no unbounded fetch)", messageFetchURLs.filter((u) => !u.includes("limit=")).length, 0);
check("switch renders the newest page", !!log.querySelector('[data-seq="30"]'), true);
check("switch does not render the full history head", !!log.querySelector('[data-seq="28"]'), false);
check("switch keeps older pages available", model.historyState().hasMore, true);
window.mainView.setConvId(null);
window.mainView.resetCursors();

// ---- full sync arriving while the initial history load is in flight ----
// The full (unbounded) fetch must degrade to a paged one while loadHistory
// owns the initial render; once the page lands, the newest page is on screen
// and older pages stay lazy.
let releaseSwRace;
const swRaceGate = new Promise((resolve) => { releaseSwRace = resolve; });
historyResponses.swRace = async (u) => {
  if (u.includes("limit=")) {
    await swRaceGate;
    return {
      messages: [
        { seq: 30, role: "user", content: "swRace newest page", created_at: "2026-12-24T00:00:00Z" },
        { seq: 31, role: "assistant", content: "swRace newest page reply", created_at: "2026-12-24T00:00:00Z" }
      ],
      has_more: true, pending_agent_messages: [], state_version: 9
    };
  }
  return {
    messages: [
      { seq: 28, role: "user", content: "swRace head", created_at: "2026-12-24T00:00:00Z" },
      { seq: 29, role: "user", content: "swRace older", created_at: "2026-12-24T00:00:00Z" },
      { seq: 30, role: "user", content: "swRace newest page", created_at: "2026-12-24T00:00:00Z" },
      { seq: 31, role: "assistant", content: "swRace newest page reply", created_at: "2026-12-24T00:00:00Z" }
    ],
    has_more: false, pending_agent_messages: [], state_version: 9
  };
};
messageFetchURLs.length = 0;
window.mainView.setConvId("swRace");
window.mainView.resetCursors();
log.innerHTML = "";
const swRaceLoading = model.loadHistory();
await sleep(50);
window.mainView.scheduleSync(true); // a deletion / reconnect full sync lands mid-load
await sleep(450);
check("full sync degrades while loadHistory is in flight", messageFetchURLs.filter((u) => !u.includes("limit=")).length, 0);
releaseSwRace();
await swRaceLoading;
await sleep(100);
check("mid-load sync still renders the newest page", !!log.querySelector('[data-seq="30"]'), true);
check("mid-load sync does not render the full history head", !!log.querySelector('[data-seq="28"]'), false);
check("mid-load sync keeps older pages available", model.historyState().hasMore, true);
window.mainView.setConvId(null);
window.mainView.resetCursors();

if (failures) {
  console.error(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);

