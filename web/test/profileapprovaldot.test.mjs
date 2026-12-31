// The profile button's pending-approval dot + the profile page's
// pending-approvals indicator: GET /api/persona-proposals/count
// drives a dot on #profileBtn (shown only when pending > 0, with
// the count in title/aria-label, hidden on 0 or fetch failure),
// and renderPersonaProposals wraps pending rows in a distinct
// accent container with a count badge — nothing when empty.
//
// Run: cd web/test && node profileapprovaldot.test.mjs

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
  "    async function refreshPendingDot() {",
  "    window.__refreshPendingDot = refreshPendingDot;\n    async function refreshPendingDot() {"
);
html = html.replace(
  "    function setRailAuth(in_) {",
  "    window.__setRailAuth = setRailAuth;\n    function setRailAuth(in_) {"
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
  pendingCount: 2,
  countFail: false,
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
  if (method === "GET" && u === "/api/persona-proposals/count") {
    if (state.countFail) return { ok: false, status: 500, json: async () => ({ error: "boom" }), text: async () => "boom" };
    return json({ pending: state.pendingCount });
  }
  if (method === "POST" && u.startsWith("/api/persona-proposals/")) {
    const id = Number(u.split("/")[3]);
    state.proposals = state.proposals.filter((p) => p.id !== id);
    state.pendingCount = state.proposals.length;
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

const missing = ["__loadProfilePage", "__refreshPendingDot", "__setRailAuth", "__setMe", "__getMe"].filter((k) => typeof window[k] !== "function");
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
const btn = document.getElementById("profileBtn");
const dot = document.getElementById("profilePendingDot");
check("dot lives on the profile button", dot.parentElement.id, "profileBtn");
check("dot starts hidden", dot.hidden, true);

// --- the dot: appears with a count, carries it in title/aria-label
state.pendingCount = 2;
await window.__refreshPendingDot();
check("dot shows when pending > 0", dot.hidden, false);
check("aria-label carries the count", btn.getAttribute("aria-label"), "Your profile — 2 pending approvals");
check("title carries the count", btn.title, "Your profile — 2 pending approvals");

state.pendingCount = 0;
await window.__refreshPendingDot();
check("dot hides when pending is 0", dot.hidden, true);
check("aria-label resets at 0", btn.getAttribute("aria-label"), "Your profile");
check("title resets at 0", btn.title, "Your profile");

state.pendingCount = 3;
await window.__refreshPendingDot();
check("dot shows again for a new count", dot.hidden, false);
check("aria-label tracks the new count", btn.getAttribute("aria-label"), "Your profile — 3 pending approvals");

// --- a failed count fetch hides the dot (best-effort)
state.countFail = true;
await window.__refreshPendingDot();
check("dot hides when the count fetch fails", dot.hidden, true);
check("aria-label resets on fetch failure", btn.getAttribute("aria-label"), "Your profile");
state.countFail = false;

// --- auth establishment refreshes the dot; sign-out clears it
state.pendingCount = 1;
window.__setRailAuth(true);
await sleep(50);
check("sign-in refreshes the dot", dot.hidden, false);
check("sign-in aria-label carries the count", btn.getAttribute("aria-label"), "Your profile — 1 pending approvals");
window.__setRailAuth(false);
check("sign-out hides the dot", dot.hidden, true);
check("sign-out resets the aria-label", btn.getAttribute("aria-label"), "Your profile");

// --- the approvals indicator: distinct container + badge + rows
state.proposals = [
  { id: 7, kind: "facet_assignment", target: "memory:3", widening: true, status: "pending", payload: { memory_id: 3, from_facets: ["work"], to_facets: ["work", "family"], reason: "family fact" } },
  { id: 8, kind: "facet_merge", target: "facet:job->work", widening: true, status: "pending", payload: { from_facet: "job", to_facet: "work", reason: "synonym" } },
];
await window.__loadProfilePage();
const box = document.getElementById("personaProposals");
const container = box.querySelector(".persona-proposals-pending");
check("pending rows render in a distinct container", !!container, true);
check("container is the box's child", container && container.parentElement.id, "personaProposals");
const badge = box.querySelector(".persona-proposals-badge");
check("badge carries the pending count", badge && badge.textContent, "2");
check("heading reads count + need your OK", box.textContent.includes("Pending approvals — 2 need your OK"), true);
check("heading sits inside the container", container && !!container.querySelector(".persona-proposals-heading"), true);
check("assignment row present with reason", box.textContent.includes("memory #3 facets work → work, family — family fact"), true);
check("merge row present with reason", box.textContent.includes("merge facet job → work — synonym"), true);
check("one approve button per pending row", box.querySelectorAll("[data-proposal-approve]").length, 2);
check("one reject button per pending row", box.querySelectorAll("[data-proposal-reject]").length, 2);

// --- empty: no container, no badge, no rows (no empty-state box)
state.proposals = [];
await window.__loadProfilePage();
check("empty batch renders nothing", document.getElementById("personaProposals").textContent, "");
check("empty batch renders no distinct container", document.getElementById("personaProposals").querySelector(".persona-proposals-pending"), null);
check("empty batch renders no badge", document.getElementById("personaProposals").querySelector(".persona-proposals-badge"), null);
check("empty batch renders no approve buttons", document.getElementById("personaProposals").querySelectorAll("[data-proposal-approve]").length, 0);

if (failures) {
  console.error(failures + " check(s) failed");
  process.exit(1);
}
console.log("all checks passed");

