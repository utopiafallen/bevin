// The profile page's pending curation approvals (Stage 3): GET
// /api/profile's proposals render as a pending-approval batch;
// Approve/Reject POST to the proposal endpoints and reload.
//
// Run: cd web/test && node personaproposals.test.mjs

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

const state = {
  proposals: [
    { id: 7, kind: "facet_assignment", target: "memory:3", widening: true, status: "pending", payload: { memory_id: 3, from_facets: ["work"], to_facets: ["work", "family"], reason: "family fact" } },
    { id: 8, kind: "facet_merge", target: "facet:job->work", widening: true, status: "pending", payload: { from_facet: "job", to_facet: "work", reason: "synonym" } },
  ],
  decided: [],
};
const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  const json = (body) => ({ ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) });
  if (method === "GET" && u === "/api/me") {
    return json({ handle: "bob", display_name: "Bob", role: "user", default_model_id: "m2" });
  }
  if (method === "GET" && u === "/api/profile") {
    return json({ profile: {}, facts: [], personas: [], proposals: state.proposals });
  }
  if (method === "POST" && u.startsWith("/api/persona-proposals/")) {
    state.decided.push(u);
    const id = Number(u.split("/")[3]);
    state.proposals = state.proposals.filter((p) => p.id !== id);
    return json({ proposal: { id, status: u.endsWith("/approve") ? "applied" : "rejected" } });
  }
  if (method === "GET" && u === "/api/email") {
    return json({ configured: true, email: "" });
  }
  if (method === "GET" && u === "/api/models") {
    return json({ models: [{ id: "m1", display_name: "GPT-4o" }, { id: "m2", display_name: "Claude" }], default: "m1" });
  }
  if (method === "GET" && u === "/api/push/status") {
    return json({ configured: false });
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
    window.fetch = async () => ({ ok: false, status: 404, json: async () => ({}), text: async () => "" });
    window.scrollTo = () => {};
    window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  },
});
const { window } = dom;
const { document } = window;
window.fetch = fetchImpl;

const missing = ["__loadProfilePage", "__setMe", "__getMe"].filter((k) => typeof window[k] !== "function");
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

const box = document.getElementById("personaProposals");
check("pending batch heading renders", box.textContent.includes("Pending approvals — 2 need your OK"), true);
check("assignment description renders", box.textContent.includes("memory #3 facets work → work, family"), true);
check("merge description renders", box.textContent.includes("merge facet job → work"), true);

document.querySelector('[data-proposal-approve="7"]').click();
await sleep(50);
check("approve POSTs to the proposal endpoint", state.decided, ["/api/persona-proposals/7/approve"]);
check("approved proposal leaves the batch after reload", document.getElementById("personaProposals").textContent.includes("memory #3"), false);

document.querySelector('[data-proposal-reject="8"]').click();
await sleep(50);
check("reject POSTs to the proposal endpoint", state.decided, ["/api/persona-proposals/7/approve", "/api/persona-proposals/8/reject"]);
check("empty batch renders nothing", document.getElementById("personaProposals").textContent, "");

if (failures) {
  console.error(failures + " check(s) failed");
  process.exit(1);
}
console.log("all checks passed");

