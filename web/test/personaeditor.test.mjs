// The profile page's persona editor (Stage 2): the formerly disabled
// + Add persona button opens a form asking only disclosure (facets +
// history, default off), style, and autonomy; Save POSTs a new
// persona, Edit PUTs it back.
//
// Run: cd web/test && node personaeditor.test.mjs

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

const state = { savedBody: null, savedMethod: null, savedUrl: null, personas: [{ id: "p1", name: "Work", allowed_facets: ["work"], history_allowed: false, style: "formal", autonomy: "ask first" }] };
const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  const json = (body) => ({ ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) });
  if (method === "GET" && u === "/api/me") {
    return json({ handle: "bob", display_name: "Bob", role: "user", default_model_id: "m2" });
  }
  if (method === "GET" && u === "/api/profile") {
    return json({ profile: {}, facts: [], personas: state.personas });
  }
  if ((method === "POST" && u === "/api/personas") || (method === "PUT" && u.startsWith("/api/personas/"))) {
    state.savedMethod = method;
    state.savedUrl = u;
    state.savedBody = JSON.parse(opts.body);
    return json({ persona: { id: "p2", ...state.savedBody } });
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

check("add button enabled", document.getElementById("addPersonaBtn").disabled, false);
check("persona list renders the persona", document.getElementById("personaList").textContent.includes("Work (facets: work · history: off · style: formal)"), true);
check("editor hidden initially", document.getElementById("personaEditor").hidden, true);

document.getElementById("addPersonaBtn").click();
check("editor opens", document.getElementById("personaEditor").hidden, false);
check("history defaults off", document.getElementById("personaHistoryInput").checked, false);
document.getElementById("personaNameInput").value = "Family";
document.getElementById("personaFacetsInput").value = "family, home";
document.getElementById("personaStyleInput").value = "warm";
document.getElementById("personaAutonomyInput").value = "decide alone on reversible things";
document.getElementById("personaSaveBtn").click();
await sleep(50);
check("create POSTs to /api/personas", [state.savedMethod, state.savedUrl], ["POST", "/api/personas"]);
check("create body asks only disclosure/style/autonomy", state.savedBody, { name: "Family", allowed_facets: ["family", "home"], history_allowed: false, style: "warm", autonomy: "decide alone on reversible things" });

// Edit the existing Work persona: the form prefills and PUTs.
document.querySelector("#personaList button").click();
check("edit prefills name", document.getElementById("personaNameInput").value, "Work");
check("edit prefills facets", document.getElementById("personaFacetsInput").value, "work");
document.getElementById("personaHistoryInput").checked = true;
document.getElementById("personaSaveBtn").click();
await sleep(50);
check("edit PUTs to the persona id", [state.savedMethod, state.savedUrl], ["PUT", "/api/personas/p1"]);
check("edit body carries history on", state.savedBody.history_allowed, true);

if (failures) {
  console.error(failures + " check(s) failed");
  process.exit(1);
}
console.log("all checks passed");
 
