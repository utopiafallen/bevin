// The jobs board's finished-one-shots filter: finished one-shots
// (disabled `at` jobs) are hidden by default — the audit rows stay
// server-side, this is a view filter — and the Show finished toggle
// reveals them (persisted in localStorage). Active jobs (enabled, or
// paused intervals, or pending one-shots) always show.
//
// Run: cd web/test && node jobsfinished.test.mjs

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
  "    async function loadJobs() {",
  "    window.__loadJobs = loadJobs;\n    async function loadJobs() {"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

const now = Math.floor(Date.now() / 1000);
const jobs = [
  { id: "j1", name: "Recurring", schedule_kind: "interval", schedule_value: "1h", action_kind: "notify", enabled: true, owner: "user", next_due_at: now + 3600, action_config: '{"title":"hi"}' },
  { id: "j2", name: "Paused interval", schedule_kind: "interval", schedule_value: "1d", action_kind: "notify", enabled: false, owner: "user", action_config: '{"title":"hi"}' },
  { id: "j3", name: "Pending one-shot", schedule_kind: "at", schedule_value: String(now + 3600), action_kind: "task", enabled: true, owner: "user", next_due_at: now + 3600, action_config: '{"title":"later"}' },
  { id: "j4", name: "Done one-shot", schedule_kind: "at", schedule_value: String(now - 3600), action_kind: "task", enabled: false, owner: "user", last_run_at: now - 3600, last_status: "fired", action_config: '{"title":"done"}' },
];
const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  if (method === "GET" && u === "/api/jobs") {
    return { ok: true, status: 200, json: async () => ({ jobs }), text: async () => "" };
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

if (typeof window.__loadJobs !== "function") {
  console.error("FATAL: the __loadJobs seam did not land");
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
const finishedSection = () => document.getElementById("jobsFinishedSection");
const activeNames = () => [...document.querySelectorAll("#jobsActiveList .job-name")].map((n) => n.textContent).sort();
const finishedNames = () => [...document.querySelectorAll("#jobsFinishedList .job-name")].map((n) => n.textContent).sort();

await window.__loadJobs();
check("active rows: enabled, paused interval, pending one-shot", activeNames(), ["Paused interval", "Pending one-shot", "Recurring"]);
check("finished hidden by default", finishedSection().hidden, true);
check("toggle reads Show finished", document.getElementById("jobsShowFinishedBtn").textContent, "Show finished");

document.getElementById("jobsShowFinishedBtn").click();
await sleep(50);
check("finished visible after toggle", finishedSection().hidden, false);
check("finished rows", finishedNames(), ["Done one-shot"]);
check("toggle reads Hide finished", document.getElementById("jobsShowFinishedBtn").textContent, "Hide finished");
check("preference persisted", window.localStorage.getItem("bevin-jobs-show-finished"), "1");

document.getElementById("jobsShowFinishedBtn").click();
await sleep(50);
check("finished hidden again", finishedSection().hidden, true);
check("preference cleared", window.localStorage.getItem("bevin-jobs-show-finished"), "");

if (failures) {
  console.error(failures + " check(s) failed");
  process.exit(1);
}
console.log("all checks passed");
 
