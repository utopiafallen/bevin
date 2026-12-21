// The profile page's default-model setting (Your settings): the same
// per-user default onboarding writes, changeable after sign-up. The
// select populates from /api/models, preselects the stored
// me.default_model_id (not the server default), and Save PUTs
// /api/default-model + keeps `me` in step so the new-conversation
// preview follows.
//
// Run: cd web/test && node defaultmodel.test.mjs

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const here = path.dirname(fileURLToPath(import.meta.url));
const staticDir = path.join(here, "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

// Test seams: loadProfilePage + `me` live in the page script's closure.
html = html.replace(
  "    async function loadProfilePage() {",
  "    window.__loadProfilePage = loadProfilePage;\n    async function loadProfilePage() {"
);
html = html.replace(
  "    var me = null;",
  "    var me = null;\n    window.__setMe = function (v) { me = v; };\n    window.__getMe = function () { return me; };"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

const state = { savedBody: null };
const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  const json = (body) => ({ ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) });
  if (method === "GET" && u === "/api/me") {
    return json({ handle: "bob", display_name: "Bob", role: "user", default_model_id: "m2" });
  }
  if (method === "GET" && u === "/api/profile") {
    return json({ profile: {}, facts: [], personas: [] });
  }
  if (method === "GET" && u === "/api/email") {
    return json({ configured: true, email: "" });
  }
  if (method === "GET" && u === "/api/models") {
    return json({
      models: [
        { id: "m1", display_name: "GPT-4o" },
        { id: "m2", display_name: "Claude" },
      ],
      default: "m1",
    });
  }
  if (method === "GET" && u === "/api/push/status") {
    return json({ configured: false });
  }
  if (method === "PUT" && u === "/api/default-model") {
    state.savedBody = JSON.parse(opts.body);
    return json({ ok: true, default_model_id: state.savedBody.model_id });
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
      removeListener() {},
    });
    window.fetch = async () => ({ ok: false, status: 404, json: async () => ({}), text: async () => "" });
    window.scrollTo = () => {};
    window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  },
});
const { window } = dom;
const { document } = window;
window.fetch = fetchImpl;

const missing = ["__loadProfilePage", "__setMe", "__getMe"].filter(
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

window.__setMe({ handle: "bob", display_name: "Bob", role: "user", default_model_id: "m2" });
await window.__loadProfilePage();

const sel = document.getElementById("defaultModelSelect");
check("select exists", !!sel, true);
check("option values", [...sel.options].map((o) => o.value), ["", "m1", "m2"]);
check("first option label", sel.options[0].textContent, "Server default");
check("preselected to stored default, not server default", sel.value, "m2");

sel.value = "m1";
document.getElementById("defaultModelSaveBtn").click();
await sleep(50);
check("save PUTs the chosen model", state.savedBody, { model_id: "m1" });
check("me follows the save", window.__getMe().default_model_id, "m1");
check("saved message", document.getElementById("defaultModelMsg").textContent, "saved.");

sel.value = "";
document.getElementById("defaultModelSaveBtn").click();
await sleep(50);
check("blank clears to the server default", state.savedBody, { model_id: "" });
check("me cleared", window.__getMe().default_model_id, "");

if (failures) {
  console.error(failures + " check(s) failed");
  process.exit(1);
}
console.log("all checks passed");
 
