// The composer model heal (user report, 2026-12-30): opening a
// conversation pinned to a model with no enabled provider (removed
// from the config, or admin-disabled) showed the new-chat default in
// the chip — buildModelSelect falls back when display_name is empty
// — but the stored pin was unchanged, so every send still tried the
// dead model ("no enabled provider for active model ...") until the
// user toggled the picker. loadConvMeta now applies the shown
// fallback via the same PATCH a toggle makes when the server flags
// the pin model_unavailable.
//
// Harness: jsdom + a scriptable fetch, the real index.html with
// markdown.js inlined (the uifixes.test.mjs pattern).
//
// Run: cd web/test && node modelheal.test.mjs
// Node >= 18. Exit code 0 = pass, 1 = a check failed, 2 = the page
// script did not load.

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const here = path.dirname(fileURLToPath(import.meta.url));
const staticDir = path.join(here, "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// state.meta: the single-conversation GET's conversation row.
// state.patches: every PATCH /api/conversations/{id} body, in order.
const state = {
  meta: { display_name: "", active_model_id: "unsloth-qwen3-8-27b-ggufq6-k", model_unavailable: true, reasoning_effort: "", workspace_id: "", purpose: "", title: "Old chat" },
  patches: []
};
const MODELS = [
  { id: "Glimmer 1.5", display_name: "Glimmer 1.5", max_context: 1048576, slots: 2, reasoning: 8, knowledge: 8, speed: 7, reasoning_efforts: [] },
  { id: "Other", display_name: "Other", max_context: 100000, slots: 1, reasoning: 5, knowledge: 5, speed: 5, reasoning_efforts: [] }
];
const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  if (u === "/api/me") {
    return { ok: true, status: 200, json: async () => ({ handle: "xin", role: "user", default_model_id: "" }) };
  }
  if (u === "/api/onboarding") {
    return { ok: true, status: 200, json: async () => ({ complete: true }) };
  }
  if (u === "/api/models") {
    return { ok: true, status: 200, json: async () => ({ models: MODELS, default: "Glimmer 1.5", vision: false }) };
  }
  if (u === "/api/conversations") {
    return { ok: true, status: 200, json: async () => ({ conversations: [] }) };
  }
  if (u === "/api/workspaces" || u === "/api/workspaces?meta=1") {
    return { ok: true, status: 200, json: async () => ({ workspaces: [] }) };
  }
  const metaMatch = u.match(/^\/api\/conversations\/([^/?]+)$/);
  if (method === "PATCH" && metaMatch) {
    const body = JSON.parse(opts.body);
    state.patches.push({ id: metaMatch[1], body });
    if (body.model_id) {
      // The server resolves + pins the pick; the next GET reports it
      // as available.
      state.meta = { ...state.meta, display_name: body.model_id, active_model_id: body.model_id, model_unavailable: false };
    }
    return { ok: true, status: 200, json: async () => ({ conversation: state.meta }) };
  }
  if (method === "GET" && metaMatch) {
    return { ok: true, status: 200, json: async () => ({ conversation: state.meta, context: { tokens: 0, max_tokens: 100 } }) };
  }
  if (u.indexOf("/messages?") >= 0) {
    return { ok: true, status: 200, json: async () => ({ messages: [], pending_agent_messages: [] }) };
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
    window.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {} });
    window.fetch = fetchImpl; // beforeParse: the boot's /api/me must see the stub
    window.scrollTo = () => {};
    window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.EventSource = class { addEventListener() {} removeEventListener() {} close() {} };
  }
});
const { window } = dom;
const { document } = window;

if (typeof window.mainView !== "object" || typeof window.mainView.loadConvMeta !== "function") {
  console.error("FATAL: mainView.loadConvMeta did not land");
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
const chipText = () => {
  const el = document.querySelector("#chatCard .model-chip-btn .m-name");
  return el ? el.textContent : null;
};

await sleep(60); // boot: /api/me -> showChat -> loadModels lands

// ---- scenario 1: a removed model's pin is healed on open ----
console.log("scenario 1: removed model — the shown default is applied");
state.meta = { display_name: "", active_model_id: "unsloth-qwen3-8-27b-ggufq6-k", model_unavailable: true, reasoning_effort: "", workspace_id: "", purpose: "", title: "Old chat" };
state.patches = [];
window.mainView.setConvId("c-dead");
await window.mainView.loadConvMeta();
await sleep(30); // selectModel's unawaited re-pull settles
check("heal: one PATCH, to the shown default", state.patches, [{ id: "c-dead", body: { model_id: "Glimmer 1.5" } }]);
check("heal: the chip shows the applied model", chipText(), "Glimmer 1.5");

// ---- scenario 2: a healthy pin is left alone ----
console.log("scenario 2: available pin — no PATCH");
state.meta = { display_name: "Other", active_model_id: "other-concrete", model_unavailable: false, reasoning_effort: "", workspace_id: "", purpose: "", title: "Live chat" };
state.patches = [];
window.mainView.setConvId("c-live");
await window.mainView.loadConvMeta();
await sleep(30);
check("healthy: no PATCH issued", state.patches, []);
check("healthy: the chip shows the pin", chipText(), "Other");

// ---- scenario 3: a disabled model's pin (display name resolves,
// no provider) is healed to an available model ----
console.log("scenario 3: disabled model — healed off the dead display name");
state.meta = { display_name: "DeadModel", active_model_id: "dead-concrete", model_unavailable: true, reasoning_effort: "", workspace_id: "", purpose: "", title: "Disabled chat" };
state.patches = [];
window.mainView.setConvId("c-disabled");
await window.mainView.loadConvMeta();
await sleep(30);
check("disabled: one PATCH, to the default", state.patches, [{ id: "c-disabled", body: { model_id: "Glimmer 1.5" } }]);
check("disabled: the chip shows the applied model", chipText(), "Glimmer 1.5");

console.log(failures ? failures + " check(s) failed" : "all checks passed");
process.exit(failures ? 1 : 0); 
