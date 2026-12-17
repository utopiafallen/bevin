// The search page's UI contract (per-category pagination + deep links +
// the scope surface):
//
//   A. The CONVERSATION SCOPE is gone from the page: no #convScopeSelect
//      in the DOM, and no search request carries a conversation= param
//      (the server keeps the param for the agent's surface — the page
//      just no longer exposes it).
//   B. PAGINATION is PER CATEGORY: the base page is 10 per leg; a section
//      that comes back FULL (a full page may have more) offers "Load
//      more", a SHORT page is the end (no button). The button raises
//      ONLY that leg's top-N by a page and re-requests the whole search
//      (a top-N is a superset of a top-N' — no offsets; the other legs
//      re-render as-is).
//   C. CONVERSATION hits deep-link: the click opens the conversation and
//      scrolls its history to the hit's row (the .msg-focus flash) —
//      paging backward when the row sits above the initial page (the
//      newest 25).
//   D. FILE hits deep-link: the click opens the file's workspace and
//      previews the file (the hit's relative_path is the browser's path
//      field).
//
// Run: cd web/test && node searchpage.test.mjs

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const staticDir = path.join(path.dirname(fileURLToPath(import.meta.url)), "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

html = html.replace(
  "    function openEventChannel() {",
  "    window.__openEventChannel = openEventChannel;\n    function openEventChannel() {"
);
html = html.replace(
  "    function closeEventChannel() {",
  "    window.__closeEventChannel = closeEventChannel;\n    function closeEventChannel() {"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// ---- the scriptable network ----

// The deep-link conversation's full history: seq 0..39 (the initial page
// is the newest 25 — seq 15..39; a hit at seq 2 must page backward).
const CS1 = "cs1";
const cs1Rows = [];
for (let s = 0; s < 40; s++) {
  cs1Rows.push({
    seq: s,
    role: s % 2 === 0 ? "assistant" : "user",
    content: "row " + s,
    created_at: "2026-12-16T00:00:00Z"
  });
}
// The conversation hits: 15 (more than one base page — the load-more
// fixture), all from cs1, the even seqs.
const convHits = [];
for (let s = 2; s <= 30; s += 2) {
  convHits.push({
    conversation_id: CS1,
    seq: s,
    role: s % 2 === 0 ? "assistant" : "user",
    content: "hit " + s,
    created_at: "2026-12-16T00:00:00Z",
    score: 0.9
  });
}
const mems = [
  { id: 1, facet: "work", statement: "memory one" },
  { id: 2, facet: "home", statement: "memory two" },
  { id: 3, facet: "", statement: "memory three" }
];
const profs = [];
for (let i = 0; i < 10; i++) profs.push({ key: "key" + i, value: "value " + i });
const fileHits = [
  { workspace_id: "ws1", name: "runbook.md", relative_path: "docs/runbook.md", size: 123 }
];

const searchCalls = [];
const messagesCalls = {};

function parseQuery(u) {
  const q = {};
  const qs = u.split("?")[1] || "";
  qs.split("&").forEach((kv) => {
    const i = kv.indexOf("=");
    if (i >= 0) q[decodeURIComponent(kv.slice(0, i))] = decodeURIComponent(kv.slice(i + 1));
  });
  return q;
}

// searchResponse: mirrors the endpoint's per-leg pagination — each leg is
// its source sliced to the requested top-N (the param, else the global
// limit); the file leg exists only with a workspace scope (the server's
// gating).
function searchResponse(u) {
  const q = parseQuery(u);
  const base = parseInt(q.limit || "10", 10);
  const leg = (name) => (q[name] ? parseInt(q[name], 10) : base);
  return {
    conversations: convHits.slice(0, Math.min(convHits.length, leg("conversations"))),
    memories: mems.slice(0, Math.min(mems.length, leg("memories"))),
    profile: profs.slice(0, Math.min(profs.length, leg("profile"))),
    workspace: q.workspace ? fileHits.slice(0, Math.min(fileHits.length, leg("files"))) : [],
    file_content: [],
    workspaces: [],
    vault: []
  };
}

const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  const json404 = () => ({ ok: false, status: 404, json: async () => ({}), text: async () => "" });
  if (method !== "GET") return json404();
  if (u.startsWith("/api/search")) {
    searchCalls.push(u);
    return { ok: true, status: 200, json: async () => searchResponse(u) };
  }
  const msgMatch = u.match(/^\/api\/conversations\/([^/?]+)\/messages\?/);
  if (msgMatch) {
    const q = parseQuery(u);
    const limit = parseInt(q.limit || "25", 10);
    const before = q.before ? parseInt(q.before, 10) : null;
    (messagesCalls[msgMatch[1]] = messagesCalls[msgMatch[1]] || []).push(q.before ? "before=" + before : "base");
    const filtered = cs1Rows.filter((r) => (before === null ? true : r.seq < before)).sort((a, b) => a.seq - b.seq);
    const taken = filtered.slice(-limit);
    return {
      ok: true,
      status: 200,
      json: async () => ({
        messages: taken,
        has_more: filtered.length > taken.length,
        pending_agent_messages: []
      })
    };
  }
  if (u === "/api/me") return { ok: true, status: 200, json: async () => ({ handle: "tester", role: "user" }) };
  if (u === "/api/conversations") return { ok: true, status: 200, json: async () => ({ conversations: [] }) };
  if (u === "/api/workspaces") {
    return {
      ok: true,
      status: 200,
      json: async () => ({
        workspaces: [{ id: "ws1", title: "Runbook", description: "", files: 1, size: 123 }]
      })
    };
  }
  if (u === "/api/workspaces/ws1/files") {
    return {
      ok: true,
      status: 200,
      json: async () => ({ files: [{ name: "runbook.md", path: "docs/runbook.md", size: 123 }] })
    };
  }
  const metaMatch = u.match(/^\/api\/conversations\/([^/?]+)$/);
  if (metaMatch) {
    return {
      ok: true,
      status: 200,
      json: async () => ({
        conversation: {
          display_name: "M1",
          reasoning_effort: "",
          workspace_id: "",
          purpose: "",
          title: "Runbook deploy"
        },
        context: { tokens: 0, max_tokens: 100 }
      })
    };
  }
  if (u.startsWith("/api/models")) return { ok: true, status: 200, json: async () => ({ models: [] }) };
  return json404();
};

function installEventSource(window) {
  window.EventSource = class {
    constructor(url) {
      this.url = url;
      this._listeners = {};
      window.__es = this;
    }
    addEventListener(type, fn) {
      (this._listeners[type] = this._listeners[type] || []).push(fn);
    }
    removeEventListener() {}
    close() {
      this._closed = true;
    }
    fire(type, payload) {
      (this._listeners[type] || []).forEach((fn) => fn({ data: JSON.stringify(payload) }));
    }
  };
}

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:1987/",
  runScripts: "dangerously",
  pretendToBeVisual: true,
  virtualConsole: vc,
  beforeParse(window) {
    window.requestAnimationFrame = (cb) => {
      cb();
      return 0;
    };
    window.matchMedia = () => ({
      matches: false,
      addEventListener() {},
      removeEventListener() {},
      addListener() {},
      removeListener() {}
    });
    window.TextEncoder = TextEncoder;
    window.TextDecoder = TextDecoder;
    window.fetch = fetchImpl;
    window.scrollTo = () => {};
    window.HTMLElement.prototype.scrollIntoView = function () {};
    window.IntersectionObserver = class {
      observe() {}
      unobserve() {}
      disconnect() {}
    };
    window.ResizeObserver = class {
      observe() {}
      unobserve() {}
      disconnect() {}
    };
    installEventSource(window);
  }
});
const { window } = dom;
const { document } = window;
window.fetch = fetchImpl;

let failures = 0;
function check(label, actual, want) {
  const ok = JSON.stringify(actual) === JSON.stringify(want);
  if (!ok) failures++;
  console.log(
    (ok ? "ok   " : "FAIL ") + label + (ok ? "" : "   got=" + JSON.stringify(actual) + " want=" + JSON.stringify(want))
  );
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const results = () => document.getElementById("searchResults");
const sections = () => Array.prototype.slice.call(results().querySelectorAll(".search-sec"));
const sectionByName = (name) =>
  sections().find((s) => s.querySelector(".search-sec-head").textContent.indexOf(name) === 0);
const hitsIn = (sec) => Array.prototype.slice.call(sec.querySelectorAll(".search-hit"));
const moreBtn = (sec) => sec.querySelector("button.search-more");
const pageVisible = (id) => {
  const el = document.getElementById(id);
  return !!el && el.style.display !== "none";
};

await sleep(50);
window.__closeEventChannel(); // the test drives everything directly
// The boot list (sanctioned sources) — fills the `workspaces` global the
// scope dropdown (and the file hits' title lookup) read.
await window.refreshHistory();
await sleep(50);

// ---- A: the conversation scope surface is gone
check("A: no conversation scope selector in the DOM", !!document.getElementById("convScopeSelect"), false);
check("A: the workspace scope selector remains", !!document.getElementById("scopeSelect"), true);

window.showPage("search");
await sleep(50);
document.getElementById("scopeSelect").value = "ws1";
document.getElementById("searchInput").value = "runbook deploy";
window.runSearch();
await sleep(120);

check("A: one search request", searchCalls.length, 1);
check("A: the request carries no conversation= param", searchCalls[0].indexOf("conversation=") >= 0, false);
check("A: the base request shape", searchCalls[0], "/api/search?q=runbook%20deploy&limit=10&workspace=ws1");

// ---- B: per-category pagination
const convSec = sectionByName("Conversations");
const memSec = sectionByName("Memories");
const profSec = sectionByName("Profile");
const fileSec = sectionByName("Workspace files");
check("B: four sections render", [!!convSec, !!memSec, !!profSec, !!fileSec], [true, true, true, true]);
check("B: the base page is 10 conversation hits", hitsIn(convSec).length, 10);
check("B: the full page offers Load more", !!moreBtn(convSec), true);
check("B: the short memories page renders its 3", hitsIn(memSec).length, 3);
check("B: no Load more on a short page", !!moreBtn(memSec), false);
check("B: the full profile page offers Load more", !!moreBtn(profSec), true);
check("B: the single file hit, no Load more", [hitsIn(fileSec).length, !!moreBtn(fileSec)], [1, false]);

moreBtn(convSec).click();
await sleep(120);
check("B: the Load more re-requests", searchCalls.length, 2);
check("B: the raised param is conversations=20", searchCalls[1].indexOf("conversations=20") >= 0, true);
check("B: no other leg is raised", /&(memories|profile|files)=\d+/.test(searchCalls[1]), false);
const convSec2 = sectionByName("Conversations");
check("B: the refetch renders all 15 (a superset)", hitsIn(convSec2).length, 15);
check("B: the partial page drops the button", !!moreBtn(convSec2), false);
check("B: the other legs re-render as-is", [
  sectionByName("Memories") ? hitsIn(sectionByName("Memories")).length : -1,
  sectionByName("Profile") ? hitsIn(sectionByName("Profile")).length : -1
], [3, 10]);

// ---- C: the conversation hit deep link (the target row sits ABOVE the
// initial page — seq 2 vs the newest-25 page — so the focus must page
// backward)
hitsIn(convSec2)[0].click();
await sleep(200);
check("C: the search page hid, the chat page shows", [pageVisible("searchPage"), pageVisible("chatCard")], [
  false,
  true
]);
const target = document.querySelector('[data-seq="2"]');
check("C: the target row is on screen", !!target, true);
check("C: the landing row flashes (.msg-focus)", target && target.classList.contains("msg-focus"), true);
check(
  "C: the history paged backward for the old row",
  (messagesCalls[CS1] || []).join(","),
  "base,before=15"
);

// ---- D: the file hit deep link (back on the search page — the results
// survive the trip)
window.showPage("search");
await sleep(30);
hitsIn(sectionByName("Workspace files"))[0].click();
await sleep(200);
check("D: the workspace page shows", pageVisible("workspacePage"), true);
check("D: the preview modal opens", document.getElementById("wsPreviewModal").hidden, false);
check("D: the preview names the file", document.getElementById("wsPreviewName").textContent, "runbook.md");

console.log("");
if (jsdomErrors.length) {
  console.log("jsdom errors: " + jsdomErrors.length);
  jsdomErrors.slice(0, 10).forEach((e) => console.log("  " + e));
}
console.log(failures ? failures + " check(s) failed" : "all checks passed");
process.exit(failures ? 1 : 0);
 
