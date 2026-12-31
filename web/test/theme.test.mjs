// The chat UI follows the system theme by default (user report):
// with no light/dark pinned, data-theme tracks prefers-color-scheme
// live; the rail toggle cycles system -> the opposite of the effective
// theme -> the other explicit theme -> system, so a pinned choice is
// never a dead end and there is always a click back to the system
// default. A stored "system" (or an invalid value) also follows.
//
// jsdom has no OS theme: matchMedia is stubbed with a controllable
// dark flag whose "change" listeners the test fires on OS flips.
//
// Run: cd web/test && node theme.test.mjs
// Exit code 0 = pass, 1 = a check failed.

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const here = path.dirname(fileURLToPath(import.meta.url));
const staticDir = path.join(here, "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

let failures = 0;
function check(label, actual, want) {
  const ok = JSON.stringify(actual) === JSON.stringify(want);
  if (!ok) failures++;
  console.log((ok ? "ok   " : "FAIL ") + label + (ok ? "" : "   got=" + JSON.stringify(actual) + " want=" + JSON.stringify(want)));
}
const themeOf = (window) => window.document.documentElement.getAttribute("data-theme");
const stored = (window) => {
  try { return window.localStorage.getItem("bevin-theme"); } catch (e) { return null; }
};
const clickToggle = (window) => window.document.getElementById("themeToggle").click();

function stubFetch(window) {
  window.fetch = async (url) => {
    const u = String(url);
    const json = (body) => ({ ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) });
    if (u === "/api/models") return json({ models: [], default: "", vision: false });
    if (u === "/api/conversations") return json({ conversations: [] });
    if (u === "/api/workspaces" || u === "/api/workspaces?meta=1") return json({ workspaces: [] });
    return json({});
  };
}

function boot({ dark, preset }) {
  // The controllable prefers-color-scheme stub: `dark` flips with the
  // OS, and the listeners registered by the theme IIFE fire on flip.
  const mq = {
    matches: dark,
    media: "(prefers-color-scheme: dark)",
    listeners: [],
    addEventListener(type, cb) { if (type === "change") this.listeners.push(cb); },
    addListener(cb) { this.listeners.push(cb); },
    removeEventListener() {}, removeListener() {},
    dispatch() { this.listeners.slice().forEach((cb) => cb({ matches: this.matches })); },
  };
  const vc = new VirtualConsole();
  const errs = [];
  vc.on("jsdomError", (e) => errs.push(String((e && e.message) || e)));
  const dom = new JSDOM(html, {
    url: "http://127.0.0.1:1987/",
    runScripts: "dangerously",
    pretendToBeVisual: true,
    virtualConsole: vc,
    beforeParse(window) {
      stubFetch(window);
      window.requestAnimationFrame = (cb) => { cb(); return 0; };
      window.scrollTo = () => {};
      window.matchMedia = (q) => {
        if (q.indexOf("prefers-color-scheme") >= 0) return mq;
        return { matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent() { return true; } };
      };
      window.TextEncoder = TextEncoder;
      window.TextDecoder = TextDecoder;
      window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
      window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
      window.EventSource = class {
        constructor() { this.readyState = 0; }
        addEventListener() {}
        close() {}
      };
      if (preset !== undefined && preset !== null) {
        window.localStorage.setItem("bevin-theme", preset);
      }
    },
  });
  return { window: dom.window, mq, errs };
}
const settle = () => new Promise((r) => setTimeout(r, 60));

// ---- system dark, no pin: follow by default, live ----
{
  const { window, mq, errs } = boot({ dark: true });
  await settle();
  check("no pin + dark system renders dark", themeOf(window), "dark");
  check("no pin stores nothing", stored(window), null);
  mq.matches = false; mq.dispatch();
  check("OS flip to light follows live", themeOf(window), "light");
  mq.matches = true; mq.dispatch();
  check("OS flip back to dark follows live", themeOf(window), "dark");
  for (const e of errs) if (e.indexOf("Uncaught") >= 0) { failures++; console.log("FAIL an uncaught page error: " + e); }
}

// ---- toggle cycle from a dark system: light -> dark -> system ----
{
  const { window, mq } = boot({ dark: true });
  await settle();
  clickToggle(window);
  check("first click pins the opposite of the effective theme", themeOf(window), "light");
  check("first click stores light", stored(window), "light");
  mq.matches = false; mq.dispatch();
  check("a pinned choice ignores OS flips", themeOf(window), "light");
  clickToggle(window);
  check("second click flips to dark", themeOf(window), "dark");
  check("second click stores dark", stored(window), "dark");
  clickToggle(window);
  check("third click returns to following the system", stored(window), null);
  check("returning to system applies the current OS theme", themeOf(window), "light");
  mq.matches = true; mq.dispatch();
  check("following again, OS flips track live", themeOf(window), "dark");
}

// ---- system light, no pin: first click goes dark, not a no-op ----
{
  const { window } = boot({ dark: false });
  await settle();
  check("no pin + light system renders light", themeOf(window), "light");
  clickToggle(window);
  check("first click from a light system pins dark", themeOf(window), "dark");
  check("first click from a light system stores dark", stored(window), "dark");
}

// ---- a pin set before load wins over the system, and stays put ----
{
  const { window, mq } = boot({ dark: true, preset: "light" });
  await settle();
  check("pinned light renders light under a dark system", themeOf(window), "light");
  mq.matches = false; mq.dispatch();
  check("pinned light ignores OS flips", themeOf(window), "light");
}

// ---- stored "system" and invalid values both follow the system ----
{
  const a = boot({ dark: true, preset: "system" });
  await settle();
  check('stored "system" follows a dark OS', themeOf(a.window), "dark");
  const b = boot({ dark: false, preset: "sepia" });
  await settle();
  check("an invalid stored value falls back to the system", themeOf(b.window), "light");
}

console.log(failures ? failures + " check(s) failed" : "all checks passed");
process.exit(failures ? 1 : 0);  
