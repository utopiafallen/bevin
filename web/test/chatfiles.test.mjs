// General-file composer contract: the File picker stages any allowlisted
// type, uploads it to the active workspace, and puts the returned user_path
// in the message marker. Images can also ride this path without vision.
// Run: cd web/test && node chatfiles.test.mjs

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const here = path.dirname(fileURLToPath(import.meta.url));
const staticDir = path.join(here, "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
const appCss = readFileSync(path.join(staticDir, "app.css"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");
html = html.replace(
  "    async function sendChat() {",
  "    window.__sendChat = sendChat;\n    async function sendChat() {"
);
html = html.replace(
  "    async function loadModels() {",
  "    window.__loadModels = loadModels;\n    async function loadModels() {"
);
html = html.replace(
  "    function addFiles(list) {",
  "    window.__addFiles = addFiles;\n    window.__setGeneralFileMax = function (v) { chatGeneralFileMaxBytes = v; };\n    function addFiles(list) {"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

const state = { vision: false, messages: { c: [] }, uploads: [], sends: [] };
const enc = new TextEncoder();
function sseResponse() {
  const events = [
    ["user", { seq: 1 }],
    ["message", { delta: "ok" }],
    ["done", { reply: "ok", reply_seq: 1, newest_seq: 1, usage: { total_tokens: 1 } }]
  ];
  const chunks = events.map(([name, data]) => "event: " + name + "\ndata: " + JSON.stringify(data) + "\n\n");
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
}

const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  if (method === "POST" && /\/attachments$/.test(u)) {
    state.uploads.push(u);
    let name = "notes.txt";
    if (opts && opts.body && typeof opts.body.get === "function") {
      const f = opts.body.get("file");
      if (f && f.name) name = f.name;
    }
    return {
      ok: true,
      status: 201,
      headers: { get: () => "application/json" },
      json: async () => ({ file: { name, path: "attachments/" + name, user_path: "C:/data/" + name, size: 5, mime: "text/plain" } }),
      text: async () => ""
    };
  }
  if (method === "POST" && /\/messages\/stream$/.test(u)) {
    state.sends.push(JSON.parse(opts.body));
    return sseResponse();
  }
  if (method === "POST" && u === "/api/conversations") {
    return { ok: true, status: 200, headers: { get: () => "application/json" }, json: async () => ({ id: "newc" }), text: async () => "" };
  }
  const msgMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages\?/);
  if (msgMatch) {
    return {
      ok: true,
      status: 200,
      headers: { get: () => "application/json" },
      json: async () => ({ messages: state.messages[msgMatch[1]] || [], pending_agent_messages: [] }),
      text: async () => ""
    };
  }
  const qMatch = u.match(/^\/api\/conversations\/([^/?]+)\/queue$/);
  if (qMatch) return { ok: true, status: 200, headers: { get: () => "application/json" }, json: async () => ({ queue: [] }), text: async () => "" };
  const metaMatch = u.match(/^\/api\/conversations\/([^/?]+)$/);
  if (metaMatch) {
    return {
      ok: true,
      status: 200,
      headers: { get: () => "application/json" },
      json: async () => ({
        conversation: { display_name: "M1", reasoning_effort: "", workspace_id: "", purpose: "", title: "Files" },
        context: { tokens: 0, max_tokens: 100 }
      }),
      text: async () => ""
    };
  }
  if (u === "/api/conversations") {
    return { ok: true, status: 200, headers: { get: () => "application/json" }, json: async () => ({ conversations: [{ id: "c", title: "Files" }] }), text: async () => "" };
  }
  if (u === "/api/models" || u.startsWith("/api/models?")) {
    return { ok: true, status: 200, headers: { get: () => "application/json" }, json: async () => ({ models: [], default: "", vision: state.vision }), text: async () => "" };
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

for (const seam of ["__sendChat", "__addFiles", "__setGeneralFileMax", "__loadModels"]) {
  if (typeof window[seam] !== "function") {
    console.error("FATAL: the " + seam + " seam did not land");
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

await sleep(50);
window.mainView.open("c");
await sleep(80);

console.log("general-file staging and send");
const accept = document.getElementById("attachFileInput").getAttribute("accept") || "";
check("the file input accepts documents and media", accept.indexOf(".pdf") >= 0 && accept.indexOf(".mp4") >= 0, true);
check("the picker has one Files action and no separate Image action", document.querySelectorAll(".attach-pick-file").length === 1 && !document.querySelector(".attach-pick-image"), true);
check("the picker uses SVG icons", document.querySelectorAll("#attachPicker .attach-icon svg").length === 2 && document.getElementById("attachPicker").textContent.indexOf("📎") < 0, true);
check("attachment icons use the brand text token", appCss.indexOf(".attach-icon") >= 0 && appCss.indexOf("var(--brand-strong)") >= 0, true);

window.__addFiles([new window.File(["hello"], "notes.txt", { type: "text/plain" })]);
await sleep(60);
check("the general file uploaded", state.uploads.length, 1);
check("the ready file chip names the upload", document.getElementById("attachPreview").textContent.indexOf("notes.txt") >= 0, true);
check("the file chip uses the shared SVG icon", !!document.querySelector("#attachPreview .attach-file-chip .attach-icon svg"), true);

document.getElementById("message").value = "read this";
const sendP = window.__sendChat();
await sleep(30);
check("the optimistic row carries the file marker", document.getElementById("chatLog").textContent.indexOf("(1 file: C:/data/notes.txt)") >= 0, true);
await sendP;
await sleep(80);
check("the send payload carries the file marker", state.sends.length === 1 && state.sends[0].message, "read this\n(1 file: C:/data/notes.txt)");
check("the general file is not sent as a vision image", typeof state.sends[0].images, "undefined");

console.log("validation and vision-independent image files");
window.__addFiles([new window.File(["x"], "notes.bin", { type: "application/octet-stream" })]);
await sleep(30);
check("an unsupported extension does not upload", state.uploads.length, 1);
window.__addFiles([new window.File([new Uint8Array([137, 80, 78, 71])], "photo.png", { type: "image/png" })]);
await sleep(60);
check("an image can ride the general-file path without vision", state.uploads.length, 2);
window.__setGeneralFileMax(4);
window.__addFiles([new window.File(["12345"], "big.txt", { type: "text/plain" })]);
await sleep(30);
check("an over-limit general file does not upload", state.uploads.length, 2);
window.__setGeneralFileMax(2 * 1024 * 1024 * 1024);

console.log("deferred pick in a new chat");
window.mainView.newChat();
await sleep(50);
window.__addFiles([new window.File(["deferred"], "deferred.txt", { type: "text/plain" })]);
check("a pre-create pick waits for its destination", state.uploads.length, 2);
document.getElementById("message").value = "deferred";
await window.__sendChat();
await sleep(80);
check("the deferred upload lands after the conversation is created", state.uploads.length, 3);
check("the deferred send payload carries the returned path", state.sends.length === 2 && state.sends[1].message, "deferred\n(1 file: C:/data/deferred.txt)");

console.log("mixed files with vision");
state.vision = true;
await window.__loadModels();
window.mainView.open("c");
await sleep(80);
window.__addFiles([
  new window.File(["mixed text"], "notes2.txt", { type: "text/plain" }),
  new window.File([new Uint8Array([137, 80, 78, 71])], "photo2.png", { type: "image/png" })
]);
await sleep(80);
check("a mixed pick uploads both file kinds", state.uploads.length, 5);
document.getElementById("message").value = "mixed";
await window.__sendChat();
await sleep(80);
check("the mixed send carries the general-file marker", state.sends.length === 3 && state.sends[2].message, "mixed\n(1 file: C:/data/notes2.txt)");
check("the mixed send carries the image path", JSON.stringify(state.sends[2].images), JSON.stringify([{ path: "C:/data/photo2.png" }]));

console.log("");
if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0); 
