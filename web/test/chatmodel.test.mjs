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
  "    async function doSync() {",
  "    window.__chatModel = { applyChatSnapshot: applyChatSnapshot, diffChatLog: diffChatLog, base: function () { return chatBaseRows; }, version: function () { return chatAppliedVersion; } };\n    async function doSync() {"
);

const vc = new VirtualConsole();
vc.on("jsdomError", () => {});

const fetchImpl = async (url) => {
  const u = String(url);
  if (u === "/api/me") return { ok: true, status: 200, json: async () => ({ handle: "tester", role: "admin" }) };
  if (u === "/api/conversations") return { ok: true, status: 200, json: async () => ({ conversations: [] }) };
  if (u.startsWith("/api/models")) return { ok: true, status: 200, json: async () => ({ models: [] }) };
  if (u.includes("/messages")) return { ok: true, status: 200, json: async () => ({ messages: [], has_more: false, pending_agent_messages: [] }) };
  if (u.includes("/queue")) return { ok: true, status: 200, json: async () => ({ queue: [] }) };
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
      constructor(url) { this.url = url; this._listeners = {}; }
      addEventListener(type, fn) { (this._listeners[type] = this._listeners[type] || []).push(fn); }
      removeEventListener() {}
      close() {}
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

if (failures) {
  console.error(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);

