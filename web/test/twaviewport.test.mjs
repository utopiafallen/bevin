// The shell's height pin (user report, 2026-12-22): on mobile the composer
// can end up below the fold after closing and reopening the TWA - dvh goes
// stale when the window is measured before Android finishes sizing it and
// no resize fires. The head script pins --app-h to the REAL visible
// viewport (visualViewport.height, falling back to innerHeight) and
// re-pins on resize / orientationchange / pageshow (bfcache restore) /
// visualViewport resize. The CSS reads .app's height from the variable.
//
// jsdom has no layout - these checks pin the mechanism: the variable is
// set from the stubbed visualViewport, tracks its resize, re-pins on
// pageshow, and falls back to innerHeight without a visualViewport.
//
// Run: cd web/test && node twaviewport.test.mjs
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
const appH = (window) => window.document.documentElement.style.getPropertyValue("--app-h");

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

function boot(withVisualViewport) {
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
      // The jsdom seams the other suites use (the app script reads these
      // at init; jsdom does not implement them).
      window.matchMedia = (q) => ({
        matches: false, media: q,
        addEventListener() {}, removeEventListener() {},
        addListener() {}, removeListener() {},
        dispatchEvent() { return true; },
      });
      window.TextEncoder = TextEncoder;
      window.TextDecoder = TextDecoder;
      window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
      window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
      window.EventSource = class {
        constructor() { this.readyState = 0; }
        addEventListener() {}
        close() {}
      };
      if (withVisualViewport) {
        const listeners = {};
        const vv = {
          height: 600,
          addEventListener(type, cb) { (listeners[type] = listeners[type] || []).push(cb); },
          removeEventListener() {},
          dispatch(type) { (listeners[type] || []).forEach((cb) => cb()); },
        };
        window.__vv = vv;
        Object.defineProperty(window, "visualViewport", { value: vv, configurable: true });
      } else {
        Object.defineProperty(window, "visualViewport", { value: undefined, configurable: true });
        Object.defineProperty(window, "innerHeight", { value: 700, configurable: true, writable: true });
      }
    },
  });
  return { window: dom.window, errs };
}

// ---- visualViewport present (a real mobile browser / TWA) ----
const a = boot(true);
await new Promise((r) => setTimeout(r, 60));
check("the shell height is pinned from visualViewport.height", appH(a.window), "600px");
a.window.__vv.height = 500;
a.window.__vv.dispatch("resize");
check("a visualViewport resize re-pins the height", appH(a.window), "500px");
a.window.__vv.height = 450;
a.window.dispatchEvent(new a.window.Event("pageshow"));
check("pageshow (bfcache restore) re-pins the height", appH(a.window), "450px");
a.window.__vv.height = 480;
a.window.dispatchEvent(new a.window.Event("resize"));
check("a window resize re-pins the height", appH(a.window), "480px");

// ---- no visualViewport (fallback to innerHeight) ----
const b = boot(false);
await new Promise((r) => setTimeout(r, 60));
check("without visualViewport the height falls back to innerHeight", appH(b.window), "700px");
b.window.innerHeight = 650;
b.window.dispatchEvent(new b.window.Event("resize"));
check("a window resize re-pins the fallback", appH(b.window), "650px");

for (const e of a.errs.concat(b.errs)) {
  if (e.indexOf("Uncaught") >= 0) {
    failures++;
    console.log("FAIL an uncaught page error: " + e);
  }
}

console.log(failures ? failures + " FAILURES" : "all checks passed");
process.exit(failures ? 1 : 0);

