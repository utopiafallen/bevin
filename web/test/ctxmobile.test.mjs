// The mobile composer's context surface (user report, 2026-12-17):
// "the composer is wasting a ton of space because a bunch of items are
// flowing into new rows." On a narrow screen the ctx row stacked the
// model chip (name + R/K/S micro-bars), the workspace chip, a full-width
// effort select and a full-width context-usage bar (4-5 rows), and the
// composer added its own two (the textarea row, the actions row).
// Reworked: the mobile ctx row is ONE line — the model chip (name +
// chevron; the micro-bars are gone from it on mobile, the picker card
// keeps them) + the flexing usage bar + the skills button — and the chip
// becomes the context menu: the model card gains a mobile-only context
// section (a Workspace row that expands its list in place + the
// reasoning-effort select, whose NODE itself relocates into the card
// while mobile and back into the ctx row on desktop). The input row puts
// the textarea and the actions side by side (bottom-aligned), and the
// staged-attachment strip is its own row above the input (the same DOM
// order serves desktop now, too).
//
// Harness: jsdom + a scriptable fetch (the threadsend.test.mjs pattern),
// TWO instances: the 839px breakpoint stubbed to "matches" (mobile) and
// the default (desktop). jsdom has no layout — the assertions are
// DOM-level (the node's home, the hidden states, the rendered rows, the
// PATCH body); the pixels are the static CSS harness's screenshots.
//
// Run:
//   cd web/test
//   node ctxmobile.test.mjs
// Node >= 18. Exit code 0 = pass, 1 = a check failed, 2 = a seam
// did not land.

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const staticDir = path.join(path.dirname(fileURLToPath(import.meta.url)), "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

// The fixture: one model (with reasoning efforts — the card's effort
// row only exists for such models) and two workspaces.
const MODEL = {
  id: "TestModel",
  display_name: "TestModel",
  max_context: 100000,
  reasoning: 8,
  knowledge: 7,
  speed: 9,
  reasoning_efforts: ["low", "high"]
};
const WORKSPACES = [
  { id: "ws1", title: "Alpha" },
  { id: "ws2", title: "Beta" }
];
// The conversation's meta: the model above, workspace ws1 loaded.
const META = {
  conversation: {
    display_name: MODEL.display_name,
    reasoning_effort: "",
    workspace_id: "ws1",
    purpose: "",
    title: "conv"
  },
  context: { tokens: 10, max_tokens: 100000 }
};

function makeFetch(patchBodies) {
  return async (url, opts) => {
    const u = String(url);
    const method = (opts && opts.method) || "GET";
    if (method === "PATCH") {
      const m = u.match(/^\/api\/conversations\/([^/?]+)$/);
      if (m) {
        const body = JSON.parse(opts.body);
        patchBodies.push(body);
        return {
          ok: true,
          status: 200,
          json: async () => ({
            conversation: {
              display_name: MODEL.display_name,
              reasoning_effort: body.reasoning_effort || "",
              workspace_id: body.workspace_id || "ws1",
              purpose: "",
              title: "conv"
            }
          })
        };
      }
    }
    if (u === "/api/models") {
      return { ok: true, status: 200, json: async () => ({ models: [MODEL], default: MODEL.id, vision: false }) };
    }
    if (u === "/api/workspaces" || u === "/api/workspaces?meta=1") {
      return { ok: true, status: 200, json: async () => ({ workspaces: WORKSPACES }) };
    }
    if (u === "/api/conversations") {
      return { ok: true, status: 200, json: async () => ({ conversations: [{ id: "c", title: "conv" }] }) };
    }
    const meta = u.match(/^\/api\/conversations\/([^/?]+)$/);
    if (meta) {
      return { ok: true, status: 200, json: async () => (META) };
    }
    const msgs = u.match(/^\/api\/conversations\/([^/?]+)\/messages\?/);
    if (msgs) {
      return { ok: true, status: 200, json: async () => ({ messages: [], pending_agent_messages: [] }) };
    }
    const q = u.match(/^\/api\/conversations\/([^/?]+)\/queue$/);
    if (q) {
      return { ok: true, status: 200, json: async () => ({ queue: [] }) };
    }
    return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
  };
}

function boot(mobile, patchBodies) {
  const errs = [];
  const vc = new VirtualConsole();
  vc.on("jsdomError", (e) => errs.push(String((e && e.message) || e)));
  const dom = new JSDOM(html, {
    url: "http://127.0.0.1:1987/",
    runScripts: "dangerously",
    pretendToBeVisual: true,
    virtualConsole: vc,
    beforeParse(window) {
      // Synchronous rAF (the threadsend pattern).
      window.requestAnimationFrame = (cb) => { cb(); return 0; };
      // The breakpoint: the mobile instance matches the app's 839px
      // query (isMobileNav + the view's placeEffortSelect both read it).
      window.matchMedia = (q) => ({
        matches: mobile && q === "(max-width: 839px)",
        media: q,
        addEventListener() {},
        removeEventListener() {},
        addListener() {},
        removeListener() {},
        dispatchEvent() { return true; }
      });
      // The SSE readers decode with TextDecoder (jsdom lacks it).
      window.TextEncoder = TextEncoder;
      window.TextDecoder = TextDecoder;
      window.fetch = makeFetch(patchBodies);
      window.scrollTo = () => {};
      window.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
      window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
    }
  });
  return { window: dom.window, errs };
}

let failures = 0;
function check(label, actual, want) {
  const ok = JSON.stringify(actual) === JSON.stringify(want);
  if (!ok) failures++;
  console.log((ok ? "ok   " : "FAIL ") + label + (ok ? "" : "   got=" + JSON.stringify(actual) + " want=" + JSON.stringify(want)));
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// ---- the mobile instance ----
const mPatches = [];
const { window: mw, errs: mErrs } = boot(true, mPatches);
const doc = mw.document;
if (typeof mw.mainView !== "object" || typeof mw.mainView.open !== "function") {
  console.error("FATAL: mainView is not usable (a seam did not land?)");
  process.exit(2);
}
await sleep(80);
mw.mainView.open("c");
await sleep(150);
check("opening a conversation does not focus the composer on mobile (no keyboard pop over the log)",
  doc.activeElement !== doc.getElementById("message"), true);

console.log("mobile: the context row collapses onto the model chip (the context menu)");
const mCard = doc.getElementById("modelCard");
const mEffort = doc.getElementById("effortSelect");
check("the effort select's node is relocated into the card's slot", mEffort && mEffort.parentElement && mEffort.parentElement.className, "model-effort-slot");
check("...the model supports efforts, so the card's effort row shows", doc.querySelector(".model-x-effort").hidden, false);
check("the ctx row's chip row keeps only chip + bar + skills (the workspace chip is hidden there by CSS class only — its DOM twin is the card's row)", doc.getElementById("workspaceChip") && doc.getElementById("workspaceChip").className, "model-chip workspace-chip");

// The chip opens the card (the context menu's door).
doc.getElementById("modelChip").click();
await sleep(20);
check("the chip opens the model card", mCard.hidden, false);

// The card's context section: the workspace row shows the loaded pick.
const mWsRow = mCard.querySelector(".model-ws-toggle");
const mWsList = mCard.querySelector(".model-ws-list");
check("the workspace row shows the loaded workspace's title", mCard.querySelector(".model-ws-current").textContent, "Alpha");
check("the in-card list starts collapsed", mWsList.hidden, true);
mWsRow.click();
await sleep(20);
check("the in-card list expands: No workspace + one row per workspace",
  Array.prototype.map.call(mWsList.children, (r) => r.textContent),
  ["No workspace", "Alpha  (ws1)", "Beta  (ws2)"]);
check("the toggle reports expanded", mWsRow.getAttribute("aria-expanded"), "true");

// A pick PATCHes the conversation, the row shows the new pick, the list collapses.
const betaRow = Array.prototype.find.call(mWsList.children, (r) => r.textContent.indexOf("Beta") >= 0);
betaRow.click();
await sleep(50);
check("the pick PATCHes the conversation", JSON.stringify(mPatches[mPatches.length - 1]), JSON.stringify({ workspace_id: "ws2" }));
check("the row shows the new pick", mCard.querySelector(".model-ws-current").textContent, "Beta");
check("the list collapses after the pick", mWsList.hidden, true);
check("...and the desktop card's chip follows too (one value, two homes)", doc.getElementById("workspaceChip").textContent, "Beta");

// Closing the card resets the expansion.
mWsRow.click();
check("the row re-expands", mWsList.hidden, false);
doc.getElementById("modelChip").click();
await sleep(20);
check("closing the card hides it and resets the expansion", [mCard.hidden, mWsList.hidden], [true, true]);

// The composer's DOM shape (shared with desktop): the preview row, then
// the input row (textarea + actions as the row's two children).
const mForm = doc.getElementById("chat");
check("the form's children: the queue strip, the preview, then the input row",
  Array.prototype.map.call(mForm.children, (c) => c.id || c.className),
  ["queueStrip", "attachPreview", "chat-input"]);
const mInput = mForm.querySelector(".chat-input");
check("the input row carries the textarea + the actions",
  [mInput.children[0].tagName, mInput.children[1].className],
  ["TEXTAREA", "chat-actions"]);

// A new chat on mobile does not raise the keyboard either.
mw.mainView.newChat();
await sleep(50);
check("starting a new chat does not focus the composer on mobile",
  doc.activeElement !== doc.getElementById("message"), true);

// ---- the desktop instance: the old layout stands ----
const dPatches = [];
const { window: dw, errs: dErrs } = boot(false, dPatches);
const ddoc = dw.document;
await sleep(80);
dw.mainView.open("c");
await sleep(150);
console.log("desktop: the ctx row keeps its own controls");
const dEffort = ddoc.getElementById("effortSelect");
check("the effort select stays in the ctx row", dEffort && dEffort.parentElement.className, "chat-ctx");
check("the in-card list is never rendered on desktop", ddoc.querySelector(".model-ws-list").children.length, 0);
check("the desktop workspace chip is untouched", ddoc.getElementById("workspaceChip").textContent, "Alpha");

// Desktop keeps the new-chat focus (the type-immediately flow).
dw.mainView.newChat();
await sleep(50);
check("starting a new chat still focuses the composer on desktop",
  ddoc.activeElement === ddoc.getElementById("message"), true);

// An uncaught page error in either instance is a failure.
for (const e of mErrs.concat(dErrs)) {
  if (e.indexOf("Uncaught") >= 0) {
    failures++;
    console.log("FAIL an uncaught page error: " + e);
  }
}

console.log(failures ? failures + " FAILURES" : "all checks passed");
process.exit(failures ? 1 : 0);

