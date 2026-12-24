// The security page's inspect interface (user request, 2026-12-08):
// the raw forensics button is GONE from the chat composer — the inspect
// entry is the security page's conversation list zone. A row per chat;
// a click opens the inspect view (the forensics page) for that
// conversation, which shows:
//  1. EVERY persisted row of the conversation (hidden harness roles
//     included — checkins, system context), and
//  2. EVERY tool call + its result, rendered under the carrier row
//     (ok / failed / in-flight chips), plus
//  3. a summary strip: workspace, model + effort, created/active,
//     row count, tool-call counts, egress observed/declared counts.
// The back button returns to the security page (not the chat). The
// non-interactivity pin holds (DOM level): no inputs in the section.
//
// The harness loads web/static/index.html in jsdom (no network, no
// paint — rAF is stubbed) with a SCRIPTABLE fetch: /api/me, the
// conversation list, one conversation's raw payload + meta, the egress
// trail (global + per-conversation), and workspaces are under the
// test's control; everything else 404s.
//
// Run:
//   cd web/test
//   npm install
//   node inspect.test.mjs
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
  list: [],       // the /api/conversations rows
  raw: {},        // convId -> the /raw payload
  meta: {},       // convId -> the conversation summary
  workspaces: [], // the /api/workspaces rows
  egressByConv: {} // convId -> /api/audit/egress?conversation= rows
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
    return json({ events: [] });
  }
  const rawMatch = u.match(/^\/api\/conversations\/([^/?]+)\/raw$/);
  if (rawMatch && state.raw[rawMatch[1]]) return json(state.raw[rawMatch[1]]);
  const metaMatch = u.match(/^\/api\/conversations\/([^/?]+)$/);
  if (metaMatch && state.meta[metaMatch[1]]) {
    return json({ conversation: state.meta[metaMatch[1]], context: { tokens: 0, max_tokens: 100 } });
  }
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

const missing = ["showPage", "openForensics", "loadForensics"].filter((k) => typeof window[k] !== "function");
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
// The summary strip's value for a key (null when the row is absent).
const fsVal = (k) => {
  const el = document.querySelector('#forensicsSummary .fs-row[data-k="' + k + '"] .fs-v');
  return el ? el.textContent : null;
};

// Let the boot's own fetches settle against the stub before the scenarios.
await sleep(50);

// ---- fixture data ----
// Two conversations. c-1: the fully-loaded one (four rows — a display
// row, a HIDDEN harness row, the assistant carrier of two tool calls,
// and a tool-result row carrying a third, in-flight call — plus egress
// + a workspace). c-2: purpose-labeled, no raw data (404 path).
state.list = [
  { id: "c-1", title: "Fix the build", purpose: "", last_activity_at: "2026-12-08T10:05:00Z", display_name: "Opus", workspace_id: "ws-1", active_model_id: "m1" },
  { id: "c-2", title: "Old chat", purpose: "tool QA", last_activity_at: "2026-12-08T09:00:00Z", display_name: "Opus", workspace_id: "" }
];
state.meta["c-1"] = {
  id: "c-1",
  title: "Fix the build",
  purpose: "",
  created_at: "2026-12-08T09:55:00Z",
  last_activity_at: "2026-12-08T10:05:00Z",
  active_model_id: "m1",
  display_name: "Opus",
  reasoning_effort: "high",
  workspace_id: "ws-1"
};
state.workspaces = [{ id: "ws-1", title: "Bevin self-dev" }];
state.raw["c-1"] = {
  conversation_id: "c-1",
  messages: [
    { id: 1, seq: 1, role: "user", content: "fix the build", created_at: "2026-12-08T10:00:00Z", model_id: "" },
    { id: 2, seq: 2, role: "checkin", content: "[harness] keep going or stop?", created_at: "2026-12-08T10:01:00Z", model_id: "" },
    { id: 3, seq: 3, role: "assistant", content: "on it", created_at: "2026-12-08T10:02:00Z", model_id: "m1" },
    { id: 4, seq: 4, role: "tool", content: "tool result text", created_at: "2026-12-08T10:02:30Z", model_id: "" }
  ],
  tool_calls: [
    { id: 11, message_id: 3, tool: "exec", args: '{"command":"go test ./..."}', result: "ok  all packages pass", success: true, carrier_seq: 3, created_at: "2026-12-08T10:02:01Z" },
    { id: 12, message_id: 3, tool: "web_search", args: '{"query":"bevin raw endpoint"}', result: "boom: rate limited", success: false, carrier_seq: 3, created_at: "2026-12-08T10:02:02Z" },
    { id: 13, message_id: 4, tool: "remember", args: '{"statement":"the build is fixed"}', result: "", success: false, carrier_seq: 4, created_at: "2026-12-08T10:02:29Z" }
  ]
};
state.egressByConv["c-1"] = [
  { id: 1, conv_id: "c-1", lane: "web", kind: "observed", host: "example.com", detail: "", created_at: "2026-12-08T10:02:02Z" },
  { id: 2, conv_id: "c-1", lane: "exec", kind: "declared", host: "api.github.com", detail: "", created_at: "2026-12-08T10:02:01Z" },
  { id: 3, conv_id: "c-1", lane: "mail", kind: "observed", host: "smtp.example.com", detail: "", created_at: "2026-12-08T10:03:00Z" }
];

// ---- scenario 0: the old chat affordance is gone ----
console.log("scenario 0: no forensics button in the composer");
check("no .forensics-btn anywhere in the DOM", !!document.querySelector(".forensics-btn"), false);

// ---- scenario 1: the security page lists the conversations ----
console.log("scenario 1: the security page's conversations zone");
window.showPage("audit");
await sleep(80);
check("the audit page is visible", visible("auditPage"), true);
const convRows = Array.from(document.querySelectorAll("#auditConvList > .audit-conv-row"));
check("one row per conversation", convRows.length, 2);
check("row 1: the title (no purpose yet)", convRows[0] && /Fix the build/.test(convRows[0].textContent), true);
check("row 2: the purpose wins over the title", convRows[1] && /tool QA/.test(convRows[1].textContent), true);
check("row 1: the workspace title", convRows[0] && /Bevin self-dev/.test(convRows[0].textContent), true);
check("row 1: the model", convRows[0] && /Opus/.test(convRows[0].textContent), true);

// ---- scenario 2: a row click opens the inspect view for that chat ----
console.log("scenario 2: a row click opens the inspect view");
convRows[1].click();
await sleep(80);
check("the forensics page is visible", visible("forensicsPage"), true);
check("the audit page is hidden", visible("auditPage"), false);
check("the inspected conversation is c-2", window.forensicsConvId, "c-2");
// c-2 has no raw data (404) — the view degrades to the message line,
// not a crash or a blank page.
check("a missing raw payload degrades to the message line", document.getElementById("forensicsMsg").textContent.length > 0, true);

// ---- scenario 3: the raw log — every row + every tool call ----
console.log("scenario 3: the raw log — every row, every tool call");
window.openForensics("c-1", null);
await sleep(80);
check("the forensics page is visible", visible("forensicsPage"), true);
check("the title comes from the conversation meta", document.getElementById("forensicsTitle").textContent, "Fix the build");
const rows = Array.from(document.querySelectorAll("#forensicsLog > .forensics-row"));
check("all four rows render (hidden roles included)", rows.length, 4);
check(
  "the checkin row is there (a hidden harness role)",
  !!document.querySelector('#forensicsLog .forensics-row[data-role="checkin"]'),
  true
);
const tc = Array.from(document.querySelectorAll("#forensicsLog .fr-toolcall"));
check("all three tool calls render", tc.length, 3);
check("the exec call nests under its carrier row (seq 3)", tc[0] && tc[0].parentElement.dataset.seq, "3");
check("the failed call nests under its carrier row (seq 3)", tc[1] && tc[1].parentElement.dataset.seq, "3");
check("the in-flight call nests under its carrier row (seq 4)", tc[2] && tc[2].parentElement.dataset.seq, "4");
check(
  "exec: its args + result in the row",
  tc[0] && /go test \.\/\.\.\./.test(tc[0].textContent) && /ok  all packages pass/.test(tc[0].textContent),
  true
);
check("web_search: the failure is marked", tc[1] && /rate limited/.test(tc[1].textContent) && !!tc[1].querySelector(".fr-tc-chip-bad"), true);
check("remember: the in-flight call is marked (empty result, not success)", tc[2] && /in-flight/.test(tc[2].textContent), true);

// ---- scenario 4: the summary strip ----
console.log("scenario 4: the summary strip");
check("the workspace (by title)", fsVal("workspace"), "Bevin self-dev");
check("the model + effort", fsVal("model"), "Opus (high)");
check("the row count", fsVal("rows"), "4");
check("the tool-call counts", fsVal("tool calls"), "3 (1 ok \u00b7 1 failed \u00b7 1 in-flight)");
check("the egress counts", fsVal("egress"), "2 observed \u00b7 1 declared");
check("the created time renders", !!fsVal("created"), true);
check("the last activity renders", !!fsVal("active"), true);

// ---- scenario 5: the back button returns to the security page ----
console.log("scenario 5: back returns to the security page");
check("the back button reads Back to Security", document.getElementById("forensicsBackBtn").textContent, "Back to Security");
document.getElementById("forensicsBackBtn").click();
await sleep(60);
check("the audit page is visible again", visible("auditPage"), true);
check("the forensics page is hidden", visible("forensicsPage"), false);

// ---- scenario 6: the non-interactivity pin (DOM level) ----
console.log("scenario 6: the non-interactivity pin");
const section = document.getElementById("forensicsPage");
check("no inputs in the forensics page section", section.querySelectorAll("input, textarea, select").length, 0);

console.log("");
if (jsdomErrors.length) {
  console.log("jsdom errors (may be benign):");
  jsdomErrors.slice(0, 10).forEach((e) => console.log("  " + e));
}
if (failures) {
  console.log(failures + " check(s) FAILED");
  process.exit(1);
}
console.log("all checks passed");
process.exit(0); 
