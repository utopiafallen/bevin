// The archived-section behavior (user tweak, 2026-12-09): archiving a
// conversation must NOT expand the Archived section when it was
// collapsed — the row leaving the active list + the count bump are the
// feedback, and the section's open state is the user's. The search
// auto-expand (a search matching archived chats SHOWS the section) is
// the one other driver of the section's visibility, and it must keep
// working.
//
// Harness: jsdom + a scriptable fetch, the real index.html with
// markdown.js inlined (the threadsend.test.mjs pattern).
//
// Run:
//   cd web/test
//   node archiveui.test.mjs
// Exit code 0 = pass, 1 = a check failed, 2 = the harness failed.

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const staticDir = path.join(path.dirname(fileURLToPath(import.meta.url)), "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// ---- the scriptable network ----
const state = { list: [] };

const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  if (u === "/api/conversations" && method === "GET") {
    return { ok: true, status: 200, json: async () => ({ conversations: state.list }) };
  }
  const convMatch = u.match(/^\/api\/conversations\/([^/?]+)$/);
  if (convMatch) {
    if (method === "PATCH") {
      const body = JSON.parse(opts.body);
      const c = state.list.filter((x) => x.id === convMatch[1])[0];
      if (!c) return { ok: false, status: 404, json: async () => ({}) };
      if (body.archived) c.archived_at = "2026-12-09T12:00:00Z";
      else delete c.archived_at;
      return { ok: true, status: 200, json: async () => ({}) };
    }
    return {
      ok: true,
      status: 200,
      json: async () => ({
        conversation: { display_name: "M1", reasoning_effort: "", workspace_id: "", purpose: "", title: "New conversation" },
        context: { tokens: 0, max_tokens: 100 }
      })
    };
  }
  if (u === "/api/workspaces" || u === "/api/workspaces?meta=1") {
    return { ok: true, status: 200, json: async () => ({ workspaces: [] }) };
  }
  if (u === "/api/models" || u.startsWith("/api/models")) {
    return { ok: true, status: 200, json: async () => ({ models: [] }) };
  }
  return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
};

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:1987/",
  runScripts: "dangerously",
  pretendToBeVisual: true,
  virtualConsole: vc,
  beforeParse(window) {
    // Synchronous rAF (the threadsend pattern).
    window.requestAnimationFrame = (cb) => { cb(); return 0; };
    window.matchMedia = () => ({
      matches: false,
      addEventListener() {},
      removeEventListener() {},
      addListener() {},
      removeListener() {}
    });
    // The SSE readers decode with TextDecoder (jsdom lacks it).
    window.TextEncoder = TextEncoder;
    window.TextDecoder = TextDecoder;
    window.fetch = async () => ({ ok: false, status: 404, json: async () => ({}), text: async () => "" });
    window.scrollTo = () => {};
    // jsdom has no scrollIntoView (flashConvRow's row highlight calls it).
    window.HTMLElement.prototype.scrollIntoView = () => {};
    window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
    window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  }
});
const { window } = dom;
const { document } = window;
window.fetch = fetchImpl;

if (typeof window.refreshHistory !== "function") {
  console.error("FATAL: refreshHistory is not a global (the page script failed to run)");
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
const archOpen = () => document.getElementById("archivedSec").classList.contains("panel-sec-open");
const archHidden = () => document.getElementById("archivedList").hidden;
const archCount = () => document.getElementById("archivedCount").textContent;
const activeConvIds = () =>
  Array.prototype.map.call(document.getElementById("historyList").querySelectorAll(".conv-row"), (r) => r.getAttribute("data-conv"));

await sleep(80); // let the boot render settle (an empty list)

// One active + one already-archived conversation (the count starts at 1).
state.list = [
  { id: "c1", title: "live one", max_display_seq: 1, last_activity_at: "2026-12-09 11:00:00", message_count: 3 },
  { id: "c0", title: "old archived", max_display_seq: 5, last_activity_at: "2026-12-08 09:00:00", message_count: 9, archived_at: "2026-12-08T10:00:00Z" }
];
await window.refreshHistory();

console.log("the archived section is collapsed by default");
check("the section starts collapsed", archOpen(), false);
check("...and its list is hidden", archHidden(), true);
check("the count shows the one archived chat", archCount(), "1");
check("the active list holds c1", activeConvIds(), ["c1"]);

console.log("archiving keeps a collapsed section collapsed");
const c1row = document.querySelector('.conv-row[data-conv="c1"]');
const archBtn = Array.prototype.slice
  .call(c1row.querySelectorAll(".conv-act"))
  .find((b) => b.title.indexOf("archive") >= 0);
check("the row carries the archive action", !!archBtn, true);
archBtn.click();
await sleep(80); // the patch + the refresh re-render

check("the section is STILL collapsed (the tweak)", archOpen(), false);
check("...and its list is still hidden", archHidden(), true);
check("the count bumped to 2", archCount(), "2");
check("c1 left the active list", activeConvIds(), []);

console.log("the search auto-expand still works (and returns to the user's state)");
const search = document.getElementById("convSearchInput");
search.value = "old archived";
search.dispatchEvent(new window.Event("input", { bubbles: true }));
await sleep(20);
check("a search matching the archived chat SHOWS the section", archOpen(), true);
check("...with the match rendered",
  Array.prototype.map.call(document.getElementById("archivedList").querySelectorAll(".conv-row"), (r) => r.getAttribute("data-conv")),
  ["c0"]);
search.value = "";
search.dispatchEvent(new window.Event("input", { bubbles: true }));
await sleep(20);
check("clearing the search returns to the user's (collapsed) state", archOpen(), false);

console.log("");
if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0);
