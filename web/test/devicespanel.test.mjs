// The devices page's file-access panel must survive the 3s presence
// poller. devRefresh re-renders the whole device list (innerHTML reset),
// which used to wipe the open panel — and any typed-but-unsaved path —
// within one poll. The render must defer while a panel (or a rename
// input) is open; the panel's own load() keeps its data fresh.
//
// The harness loads web/static/index.html in jsdom (no network, no
// paint — rAF is stubbed) with a SCRIPTABLE fetch: /api/node/info,
// /api/devices, and /api/devices/{name}/files are under the test's
// control; everything else 404s.
//
// Run:
//   cd web/test
//   npm install
//   node devicespanel.test.mjs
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

// Test seams: the devices functions live in the page script's closure
// (not on window) — capture them at their declaration sites.
html = html.replace(
  "    async function devRefresh() {",
  "    window.__devRefresh = devRefresh;\n    async function devRefresh() {"
);
html = html.replace(
  "    async function openDevicesPage() {",
  "    window.__openDevicesPage = openDevicesPage;\n    async function openDevicesPage() {"
);
html = html.replace(
  "    function devClosePage() {",
  "    window.__devClosePage = devClosePage;\n    function devClosePage() {"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// ---- the scriptable network ----
// state.dirs: the allowlisted directories the node reports (the file
// panel's list). state.filePosts: every POST to .../files, parsed.
const state = { dirs: ["C:\\Users\\LocalAdmin\\Desktop\\llama-cpp-sycl16"], filePosts: [], updatePosts: [], patches: [] };
const device = {
  name: "battlematrix",
  id: "n1",
  os: "windows",
  caps: ["status", "file"],
  reported_caps: ["status", "file", "screen"], // screen: implemented, not yet granted
  version: "0.2.0", // behind the stub's server copy (9.9.9)
  online: true,
  last_seen: "2026-12-23T00:00:00Z",
  created_at: "2026-12-23T00:00:00Z"
};
const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  if (method === "GET" && u === "/api/node/info") {
    return { ok: true, status: 200, json: async () => ({ version: "9.9.9", platforms: [{ os: "windows", arch: "amd64", file: "bevin-node-windows-amd64.exe" }] }) };
  }
  if (method === "GET" && u === "/api/devices") {
    return { ok: true, status: 200, json: async () => ({ devices: [device] }) };
  }
  const filesMatch = u.match(/^\/api\/devices\/[^/]+\/files$/);
  if (filesMatch && method === "GET") {
    return { ok: true, status: 200, json: async () => ({ result: { dirs: state.dirs.slice() } }) };
  }
  if (filesMatch && method === "POST") {
    state.filePosts.push(JSON.parse(opts.body));
    return { ok: true, status: 200, json: async () => ({ result: { dirs: state.dirs.slice() } }) };
  }
  const updateMatch = u.match(/^\/api\/devices\/[^/]+\/update$/);
  if (updateMatch && method === "POST") {
    state.updatePosts.push(u);
    return { ok: true, status: 202, json: async () => ({ status: "update requested" }) };
  }
  const patchMatch = u.match(/^\/api\/devices\/[^/]+$/);
  if (patchMatch && method === "PATCH") {
    state.patches.push(JSON.parse(opts.body));
    return { ok: true, status: 200, json: async () => ({ devices: [device] }) };
  }
  return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
};

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:1987/",
  runScripts: "dangerously",
  pretendToBeVisual: true,
  virtualConsole: vc,
  beforeParse(window) {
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
window.fetch = fetchImpl;

const missing = ["__devRefresh", "__openDevicesPage", "__devClosePage"].filter(
  (k) => typeof window[k] !== "function"
);
if (missing.length) {
  console.error("FATAL: the test seams did not land: " + missing.join(", "));
  jsdomErrors.slice(0, 20).forEach((e) => console.error("  jsdomError: " + e));
  process.exit(2);
}

let failures = 0;
function check(label, actual, want) {
  const ok = JSON.stringify(actual) === JSON.stringify(want);
  if (!ok) failures++;
  console.log((ok ? "ok   " : "FAIL ") + label + (ok ? "" : "   got=" + JSON.stringify(actual) + " want=" + JSON.stringify(want)));
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const panel = () => document.querySelector("#devList .dev-files-panel");
const fileBtn = () => Array.from(document.querySelectorAll("#devList .dev-row-actions .btn")).find((b) => b.textContent === "Working directories");
const renameInput = () => document.querySelector("#devList .dev-rename");
const flush = () => sleep(20);

// Let the boot's own fetches settle against the stub before the scenarios.
await sleep(50);

try {
  await window.__openDevicesPage();
  check("open: one device row rendered", document.querySelectorAll("#devList .dev-row").length, 1);

  // ---- the file-access panel survives a poll ----
  console.log("scenario 1: the file-access panel survives the presence poll");
  fileBtn().click();
  await flush(); // the panel's load() settles
  check("panel: open after File access", !!panel(), true);
  check("panel: shows the allowlisted dir", panel().querySelector(".dev-files-dir span").textContent, "C:\\Users\\LocalAdmin\\Desktop\\llama-cpp-sycl16");
  const addInput = panel().querySelector(".dev-files-add input");
  addInput.value = "C:\\new\\dir";
  await window.__devRefresh(); // the 3s poller, simulated
  check("poll: panel still open", !!panel(), true);
  check("poll: typed path preserved", (document.querySelector("#devList .dev-files-add input") || {}).value || null, "C:\\new\\dir");
  check("poll: dir list intact", document.querySelectorAll("#devList .dev-files-dir").length, 1);

  // Add goes through, the panel stays, and the input clears.
  document.querySelector("#devList .dev-files-add input").dispatchEvent(new window.KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
  await flush();
  check("add: POST recorded", state.filePosts, [{ op: "add", dir: "C:\\new\\dir" }]);
  check("add: panel still open", !!panel(), true);
  check("add: input cleared", document.querySelector("#devList .dev-files-add input") ? document.querySelector("#devList .dev-files-add input").value : null, "");

  // Closing the panel lets the next poll re-render normally.
  fileBtn().click();
  check("toggle: panel closed", !!panel(), false);
  await window.__devRefresh();
  check("toggle: row re-rendered", document.querySelectorAll("#devList .dev-row").length, 1);

  // ---- a rename in progress survives a poll ----
  console.log("scenario 2: a rename in progress survives the presence poll");
  Array.from(document.querySelectorAll("#devList .dev-row-actions .btn")).find((b) => b.textContent === "Rename").click();
  renameInput().value = "battlematrix-2";
  await window.__devRefresh();
  check("poll: rename input still present", !!renameInput(), true);
  check("poll: rename text preserved", (renameInput() || {}).value || null, "battlematrix-2");
  const ri = renameInput();
  if (ri) ri.dispatchEvent(new window.KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
  await flush();
  check("escape: rename input gone", !!renameInput(), false);

  // ---- self-update + capability grant ----
  console.log("scenario 3: an outdated node offers Update now; new caps offer Grant");
  const updBtn = Array.from(document.querySelectorAll("#devList .dev-row-actions .btn")).find((b) => b.textContent.startsWith("Update now"));
  check("update: button shows both versions", updBtn ? updBtn.textContent : null, "Update now (v0.2.0 → v9.9.9)");
  const grantBtn = Array.from(document.querySelectorAll("#devList .dev-row-actions .btn")).find((b) => b.textContent.startsWith("New capabilities:"));
  check("grant: button names only the ungranted cap", grantBtn ? grantBtn.textContent : null, "New capabilities: screen — Grant");
  if (updBtn) updBtn.click();
  await flush();
  check("update: POST to the device update endpoint", state.updatePosts, ["/api/devices/battlematrix/update"]);
  if (grantBtn) grantBtn.click();
  await flush();
  check("grant: PATCH carries the union mask", state.patches, [{ caps: ["status", "file", "screen"] }]);
} finally {
  window.__devClosePage(); // stop the real 3s interval so the process exits
}

if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");