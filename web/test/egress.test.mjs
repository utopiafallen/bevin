// The security page's egress trail (audit zone 1), reworked (user
// request, 2026-12-09): the trail dumps directly into the page
// container, so a long history makes the WHOLE page a massive
// scrolling list — the log now lives in its own scrollable surface
// (CSS: app.css, pinned in web_test.go), and IDENTICAL CONSECUTIVE
// egress events (same lane/kind/host/detail — the visible identity;
// the timestamp and the conversation are per-event metadata) fold
// into ONE row carrying the count (×N):
//   * the row's timestamp is the NEWEST event of the run (the list is
//     newest-first); the title carries the oldest..newest span.
//   * a click EXPANDS the row into a sub-list with one entry per
//     event — each with its own timestamp and its own conversation
//     reference (click-through to the forensics view for that
//     conversation; the sub-entry click stops propagation so it does
//     not also collapse the group).
//   * a NON-consecutive identical event does NOT fold into an earlier
//     run (consecutive dedupe, not global dedupe) — it renders its
//     own single row, exactly like today's single-event rows
//     (unchanged markup + click-through).
// The header count stays the TOTAL event count (honest), not the row
// count.
//
// The harness loads web/static/index.html in jsdom (no network, no
// paint — rAF is stubbed) with a SCRIPTABLE fetch: the egress trail
// (global + per-conversation) and the audit review are under the
// test's control; everything else 404s.
//
// Run:
//   cd web/test
//   npm install
//   node egress.test.mjs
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
// inline it so the display roles render with the genuine BevinMD.
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// ---- the scriptable network ----
const state = {
  list: [],          // the /api/conversations rows (the conv zone)
  workspaces: [],
  egressGlobal: [],  // /api/audit/egress (no conversation param)
  egressByConv: {}   // convId -> /api/audit/egress?conversation= rows
};
const json = (obj) => ({ ok: true, status: 200, json: async () => obj });
const fetchImpl = async (url) => {
  const u = String(url);
  if (u === "/api/me") return json({ handle: "tester", role: "user" });
  if (u === "/api/onboarding") return json({ complete: true });
  if (u === "/api/conversations") return json({ conversations: state.list });
  if (u === "/api/workspaces" || u === "/api/workspaces?meta=1") return json({ workspaces: state.workspaces });
  if (u.indexOf("/api/audit/egress") === 0) {
    const m = u.match(/conversation=([^&]+)/);
    if (m) return json({ events: state.egressByConv[decodeURIComponent(m[1])] || [] });
    return json({ events: state.egressGlobal });
  }
  if (u === "/api/audit/review") return json({}); // no review yet
  return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
};

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:1987/", // a real origin: localStorage works
  runScripts: "dangerously",
  pretendToBeVisual: true,
  virtualConsole: vc,
  beforeParse(window) {
    // The assertions read state + row structure, not paint: never run
    // the rAF-deferred painters.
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
    window.HTMLElement.prototype.scrollIntoView = () => {};
    window.EventSource = class { addEventListener() {} removeEventListener() {} close() {} };
    window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  }
});
const { window } = dom;
const { document } = window;
window.fetch = fetchImpl;
// Boot's own /api/me ran against the 404 placeholder (fetchImpl lands
// after the page scripts execute), so boot took the login path. The
// openForensics guard needs `me` — set it directly (the top-level var
// IS window.me).
window.me = { handle: "tester", role: "user" };

const missing = ["showPage", "openForensics", "fmtWhen"].filter((k) => typeof window[k] !== "function");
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
const visible = (id) => document.getElementById(id).style.display !== "none";

// ---- fixture data (newest first — the endpoint's order) ----
// e1..e3: IDENTICAL consecutive events (same lane/kind/host/detail),
// differing only in timestamp + conversation (c-a, c-b, c-b) — they
// must fold into ONE row (×3). e4: a different identity (exec/declared
// / different host) — a single row. e5: identical to e1..e3 but
// NON-consecutive (separated by e4) — it must NOT fold into the run:
// its own single row. e6: no conversation — the "no conversation"
// single row.
state.egressGlobal = [
  { id: 1, conv_id: "c-a", lane: "web", kind: "observed", host: "api.example.com", detail: "GET /v1", created_at: "2026-12-09T02:00:00Z" },
  { id: 2, conv_id: "c-b", lane: "web", kind: "observed", host: "api.example.com", detail: "GET /v1", created_at: "2026-12-09T01:59:00Z" },
  { id: 3, conv_id: "c-b", lane: "web", kind: "observed", host: "api.example.com", detail: "GET /v1", created_at: "2026-12-09T01:58:00Z" },
  { id: 4, conv_id: "c-a", lane: "exec", kind: "declared", host: "api.github.com", detail: "push", created_at: "2026-12-09T01:57:00Z" },
  { id: 5, conv_id: "c-c", lane: "web", kind: "observed", host: "api.example.com", detail: "GET /v1", created_at: "2026-12-09T01:56:00Z" },
  { id: 6, conv_id: "", lane: "mail", kind: "observed", host: "smtp.example.com", detail: "", created_at: "2026-12-09T01:55:00Z" }
];

// Let the boot's own fetches settle against the stub before the scenarios.
await sleep(50);

// ---- scenario 1: the trail renders — the folded run + the singles ----
console.log("scenario 1: the egress trail — deduped runs + singles");
window.showPage("audit");
await sleep(80);
check("the audit page is visible", visible("auditPage"), true);
const rows = Array.from(document.querySelectorAll("#auditEgressLog > .audit-egress-row"));
check("the trail renders 4 top-level rows (1 run + 3 singles, not 6)", rows.length, 4);
const groups = Array.from(document.querySelectorAll("#auditEgressLog > .audit-egress-row.audit-egress-group"));
check("exactly one dedupe group row (the consecutive run)", groups.length, 1);
const g = groups[0];
check("the group is the FIRST row (the run is newest-first)", rows[0] === g, true);
check("the group carries the run count", g && g.getAttribute("data-count"), "3");
check("the group keeps the lane chip", g && g.querySelector('.aer-chip.aer-lane') && g.querySelector('.aer-chip.aer-lane').textContent, "web");
check("the group keeps the kind chip", g && g.querySelector(".aer-kind-observed") && g.querySelector(".aer-kind-observed").textContent, "observed");
check("the group keeps the host", g && g.querySelector(".aer-host") && g.querySelector(".aer-host").textContent, "api.example.com");
check("the group keeps the shared detail", g && g.querySelector(".aer-detail") && g.querySelector(".aer-detail").textContent, "GET /v1");
check("the group shows the ×N count chip", g && g.querySelector(".aer-count") && g.querySelector(".aer-count").textContent, "×3");
check("the group's timestamp is the NEWEST event", g && g.querySelector(".aer-when") && g.querySelector(".aer-when").textContent, window.fmtWhen(new Date("2026-12-09T02:00:00Z")));
check("the group's title spans oldest..newest", g && /2026-12-09T01:58:00/.test(g.querySelector(".aer-when").title) && /2026-12-09T02:00:00/.test(g.querySelector(".aer-when").title), true);
check("the group's foot names the DISTINCT conversations", g && /2 conversations/.test(g.querySelector(".aer-foot").textContent), true);
check("the collapsed foot offers the expand", g && /click to expand/.test(g.querySelector(".aer-foot").textContent), true);
check("the sub-list is present but collapsed", !!g.querySelector(".aer-sublist") && g.querySelector(".aer-sublist").hidden, true);
check("the header count stays the TOTAL events", document.getElementById("auditEgressCount").textContent, "6 events");

// The non-consecutive identical event (e5) is its OWN single row —
// not folded into the run (consecutive dedupe, not global).
const singleRows = rows.filter((r) => !r.classList.contains("audit-egress-group"));
const e5 = singleRows.find((r) => r.querySelector(".aer-host") && r.querySelector(".aer-host").textContent === "api.example.com");
check("the non-consecutive identical event renders its own single row", !!e5, true);
check("the single row carries no count chip", e5 && !!e5.querySelector(".aer-count"), false);

// ---- scenario 2: the expand — the sub-list, one entry per event ----
console.log("scenario 2: the expand — the per-event sub-list");
g.click();
await sleep(30);
const sub = g.querySelector(".aer-sublist");
check("the click expands the group (the sub-list is visible)", sub && sub.hidden, false);
check("the foot flips to the collapse affordance", /click to collapse/.test(g.querySelector(".aer-foot").textContent), true);
const subs = Array.from(g.querySelectorAll(".aer-sublist .aer-sub"));
check("the sub-list has one entry PER event (3)", subs.length, 3);
// Each entry: its own timestamp + its own conversation reference —
// in the run's order (newest first).
check("entry 1: the newest event's own timestamp", subs[0] && subs[0].querySelector(".aer-sub-when").textContent, window.fmtWhen(new Date("2026-12-09T02:00:00Z")));
check("entry 1: its conversation reference (c-a)", subs[0] && /conversation c-a/.test(subs[0].textContent), true);
check("entry 2: its own timestamp (01:59)", subs[1] && subs[1].querySelector(".aer-sub-when").textContent, window.fmtWhen(new Date("2026-12-09T01:59:00Z")));
check("entry 2: its conversation reference (c-b)", subs[1] && /conversation c-b/.test(subs[1].textContent), true);
check("entry 3: its conversation reference (c-b)", subs[2] && /conversation c-b/.test(subs[2].textContent), true);

// ---- scenario 3: a sub-entry click — forensics, no toggle ----
console.log("scenario 3: the sub-entry's conversation click-through");
let captured = null;
const realOpen = window.openForensics;
window.openForensics = function (convId) { captured = convId; };
subs[0].click();
check("the sub-entry's click targets ITS OWN conversation (c-a)", captured, "c-a");
check("the sub-entry's click does NOT toggle the group (stopPropagation)", sub.hidden, false);
window.openForensics = realOpen;

// ---- scenario 4: the collapse toggle ----
console.log("scenario 4: the collapse");
g.click();
await sleep(30);
check("the second click collapses the group", g.querySelector(".aer-sublist").hidden, true);
check("the foot offers the expand again", /click to expand/.test(g.querySelector(".aer-foot").textContent), true);

// ---- scenario 5: single rows keep today's behavior ----
console.log("scenario 5: the single rows are unchanged");
const e4 = singleRows.find((r) => r.querySelector(".aer-host") && r.querySelector(".aer-host").textContent === "api.github.com");
check("the declared row keeps its DECLARED label", e4 && /DECLARED/.test(e4.textContent), true);
check("the declared row keeps its conversation click-through foot", e4 && /conversation c-a/.test(e4.querySelector(".aer-foot").textContent), true);
e4.click();
await sleep(80);
check("the single row's click opens the forensics view", visible("forensicsPage"), true);
check("…for that row's conversation (c-a)", window.forensicsConvId, "c-a");
document.getElementById("forensicsBackBtn").click();
await sleep(60);
const e6 = Array.from(document.querySelectorAll("#auditEgressLog > .audit-egress-row")).find((r) => r.querySelector(".aer-host") && r.querySelector(".aer-host").textContent === "smtp.example.com");
check("the no-conversation row keeps its honest foot", e6 && /no conversation/.test(e6.querySelector(".aer-foot").textContent), true);
check("the no-conversation row is not a click-through", e6 && e6.classList.contains("audit-egress-link"), false);

console.log("");
if (jsdomErrors.length) {
  console.log("jsdom errors (may be benign):");
  jsdomErrors.slice(0, 10).forEach((e) => console.error("  " + e));
}
if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);
 
