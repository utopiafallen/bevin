// The chat file-reference auto-linking (the user's ask: a workspace
// file referenced in a reply becomes a link that opens the preview —
// no navigation to the file browser):
//  - The candidate core (wsFileRefCandidates, pinned here as the pure
//    function): container paths carrying their own workspace id
//    ("abs"), workspace-relative paths ("rel"), bare file names
//    ("bare"). URL fragments, dotted names (my.file.txt) and version
//    strings (plan.md-v2) are not candidates; the DISK is the final
//    filter — a candidate that does not resolve stays plain text.
//  - The render pass (linkifyWsFileRefs): idempotent (the settled DOM
//    is never re-scanned), bare names resolve through the batched
//    /files/by-name endpoint (a UNIQUE basename match — an ambiguous
//    name stays plain), paths against the /files/resolve stat endpoint.
//  - The click: a document-delegated handler opens the SAME preview
//    modal via openWsPreviewAt (which works with the workspace panel
//    closed — no file-browser navigation).
//
// Harness: identical to wspreview.test.mjs (jsdom + a scriptable
// fetch, the real index.html with markdown.js inlined).
//
// Run:
//   cd web/test
//   npm install
//   node wsfileref.test.mjs
// Node >= 18. Exit code 0 = pass, 1 = a check failed, 2 = the page
// script did not load.

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const here = path.dirname(fileURLToPath(import.meta.url));
const staticDir = path.join(here, "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
// The chat's streaming renderer (the page loads it from /markdown.js)
// — inlined so the page boots: its chat code references BevinMD.
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

// Test seams: the candidate core, the render pass, the cache reset,
// the locator, and the explicit-workspace preview entry.
for (const [needle, seam] of [
  ["    var wsRefMetaReady = false;", "    window.__setWsRefMetaReady = function (v) { wsRefMetaReady = v; };"],
  ["    function wsFileRefCandidates(text) {", "    window.__wsFileRefCandidates = wsFileRefCandidates;"],
  ["    function wsFileRefLocate(bubble, start, len) {", "    window.__wsFileRefLocate = wsFileRefLocate;"],
  ["    function linkifyWsFileRefs(bubble, wsId) {", "    window.__linkifyWsFileRefs = linkifyWsFileRefs;"],
  ["    function wsRefFlushDeferred(wsId) {", "    window.__wsRefFlushDeferred = wsRefFlushDeferred;"],
  ["    function wsRefInvalidate() {", "    window.__wsRefInvalidate = wsRefInvalidate;"],
  ["    async function openWsPreviewAt(wsId, f) {", "    window.__openWsPreviewAt = openWsPreviewAt;"],
]) {
  if (!html.includes(needle)) {
    console.error("FATAL: seam anchor missing from index.html: " + needle);
    process.exit(2);
  }
  html = html.replace(needle, seam + "\n" + needle);
}

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

// ---- the scriptable network ----
const state = {
  wsId: "aaaaaaaaaaaaaaaaaaaaaaaa", // a 24-hex workspace id
  files: [
    { name: "docs", path: "docs", dir: true },
    { name: "plan.md", path: "docs/plan.md", dir: false, size: 100 },
    { name: "notes.md", path: "notes.md", dir: false, size: 42 },
    { name: "a.md", path: "x/a.md", dir: false, size: 5 },
    { name: "a.md", path: "y/a.md", dir: false, size: 6 }, // the ambiguous pair
    { name: "log.txt", path: "log.txt", dir: false, size: 10 },
    { name: "thing.md", path: "thing.md", dir: true }, // a directory with an extension: never a bare match
    { name: "multi-party-chat-design.md", path: "multi-party-chat-design.md", dir: false, size: 45581 },
    { name: "persona-design-core.md", path: "persona-design-core.md", dir: false, size: 13131 }
  ],
  resolveFetches: [], // every /files/resolve URL (the disk is the filter)
  byNameFetches: [], // every /files/by-name batch ({ wsId, names })
  rawFetches: [] // every raw URL (markdown must not fetch — the server renders)
};
const json = (obj) => ({ ok: true, status: 200, json: async () => obj });
const fetchImpl = async (url, init) => {
  const u = String(url);
  if (u === "/api/me") return json({ handle: "tester", role: "user" });
  if (u === "/api/onboarding") return json({ complete: true });
  if (u === "/api/conversations") return json({ conversations: [] });
  if (u === "/api/workspaces" || u === "/api/workspaces?meta=1") return json({ workspaces: [] });
  const resolve = u.match(/^\/api\/workspaces\/([^/?]+)\/files\/resolve\?/);
  if (resolve) {
    const p = new URL(u, "http://127.0.0.1").searchParams.get("path");
    state.resolveFetches.push(u);
    const hit = resolve[1] === state.wsId && state.files.find((f) => !f.dir && f.path === p);
    if (!hit) return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
    return json(hit);
  }
  if (/^\/api\/workspaces\/[^/?]+\/files\/raw\?/.test(u)) {
    state.rawFetches.push(u);
    return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
  }
  const byName = u.match(/^\/api\/workspaces\/([^/?]+)\/files\/by-name$/);
  if (byName && init && init.method === "POST") {
    let names = [];
    try { names = JSON.parse(String(init.body || "{}")).names || []; } catch (e) { /* malformed: no matches */ }
    state.byNameFetches.push({ wsId: byName[1], names: names.slice() });
    const matches = {};
    for (const name of names) {
      const hits = state.files.filter((f) => !f.dir && f.name === name);
      if (hits.length === 1) matches[name] = hits[0]; // unique, non-dir only
    }
    return json({ files: matches });
  }
  return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
};

const dom = new JSDOM(html, {
  url: "http://127.0.0.1:1987/", // a real origin: localStorage works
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
// after the page scripts execute), so boot took the login path. Set
// the identity directly (the top-level var IS window.me).
window.me = { handle: "tester", role: "user" };

const missing = ["wsFileRefCandidates", "wsFileRefLocate", "linkifyWsFileRefs", "wsRefInvalidate", "wsRefFlushDeferred", "openWsPreviewAt"].filter((k) => typeof window["__" + k] !== "function")
  .concat(["__setWsRefMetaReady"].filter((k) => typeof window[k] !== "function"));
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
const ends = (s, suffix) => String(s).endsWith(suffix);

// Let the boot's own fetches settle against the stub before the scenarios.
await sleep(50);

const C = window.__wsFileRefCandidates;
const ID = state.wsId;
const cands = (text) => C(text).map((c) => [c.kind, c.path, c.wsId]);

// ---- the pure core: the candidate grammar ----
check("cands: an absolute windows container path is self-resolving",
  cands("see C:\\data\\workspaces\\" + ID + "\\docs\\plan.md now"),
  [["abs", "docs/plan.md", ID]]);
check("cands: an absolute windows path with a hidden dir",
  cands("C:\\data\\workspaces\\" + ID + "\\.dni\\bevin\\main.go"),
  [["abs", ".dni/bevin/main.go", ID]]);
check("cands: an absolute posix container path",
  cands("see /data/workspaces/" + ID + "/.SKILLS/notes.md now"),
  [["abs", ".SKILLS/notes.md", ID]]);
check("cands: a 23-hex id is NOT a container path (no abs candidate)",
  cands("C:\\data\\workspaces\\aaaaaaaaaaaaaaaaaaaaaaa\\plan.md").filter((c) => c.kind === "abs").length,
  0);
check("cands: a bare workspaces/<id>/ path (no data prefix) is self-resolving",
  cands("see workspaces/" + ID + "/generated/room-ux-mockup.html now"),
  [["abs", "generated/room-ux-mockup.html", ID]]);
check("cands: a bare workspaces\\<id>\\ path with backslashes",
  cands("workspaces\\" + ID + "\\generated\\room-ux-mockup.png"),
  [["abs", "generated/room-ux-mockup.png", ID]]);
check("cands: a bare workspaces/<id> with no file is not a candidate",
  cands("workspaces/" + ID).filter((c) => c.kind === "abs").length, 0);
check("cands: a 23-hex id in the bare workspaces form is not abs",
  cands("workspaces/aaaaaaaaaaaaaaaaaaaaaaa/plan.md").filter((c) => c.kind === "abs").length, 0);
check("cands: a drive path without a workspace id is not abs",
  cands("C:\\Users\\me\\plan.md").filter((c) => c.kind === "abs").length,
  0);
check("cands: a workspace-relative path",
  cands("the plan is in docs/plan.md"),
  [["rel", "docs/plan.md", null]]);
check("cands: a relative path with backslashes normalizes to slashes",
  cands("docs\\plan.md"),
  [["rel", "docs/plan.md", null]]);
check("cands: a bare file name",
  cands("see notes.md"),
  [["bare", "notes.md", null]]);
check("cands: a bare name with surrounding punctuation",
  cands("(see notes.md) and a.md plus missing.md"),
  [["bare", "notes.md", null], ["bare", "a.md", null], ["bare", "missing.md", null]]);
check("cands: a dotted-name fragment is never a candidate",
  cands("my.file.txt"),
  []);
check("cands: a version string is never a candidate",
  cands("plan.md-v2"),
  []);
check("cands: the terminal punctuation is not part of the candidate",
  C("see plan.md. done").map((c) => [c.raw, c.len]),
  [["plan.md", 7]]);
check("cands: a URL host is never a candidate (the disk filters the tail)",
  C("https://example.com/a/plan.md").map((c) => [c.kind, c.path]),
  [["rel", "a/plan.md"]]);
check("cands: a repeated reference dedupes to the first occurrence",
  C("notes.md and notes.md").length,
  1);
check("cands: the 20-link cap per bubble",
  C("f01.md f02.md f03.md f04.md f05.md f06.md f07.md f08.md f09.md f10.md f11.md f12.md f13.md f14.md f15.md f16.md f17.md f18.md f19.md f20.md f21.md f22.md f23.md f24.md f25.md").length,
  20);

// ---- the pure core: the locator (one text node, else null) ----
const L = window.__wsFileRefLocate;
const lb = document.createElement("div");
lb.textContent = "see docs/plan.md now";
let loc = L(lb, 4, 12);
check("locate: a range in one text node", [loc && loc.s, loc && loc.e, loc && loc.node === lb.firstChild], [4, 16, true]);
const lb2 = document.createElement("div");
lb2.innerHTML = "see <b>plan</b>.md now";
check("locate: a range split across markup is null (stays plain)", L(lb2, 4, 7), null);
check("locate: a range beyond the text is null", L(lb, 1, 24), null);

// ---- the live flow: the render pass ----
const linkify = async (text, wsId) => {
  const b = document.createElement("div");
  b.className = "bubble";
  b.textContent = text;
  document.body.appendChild(b);
  window.__linkifyWsFileRefs(b, wsId);
  await sleep(40); // the resolve fetches settle
  return b;
};
const spans = (b) => [...b.querySelectorAll(".ws-file-ref")];

// The meta for the open conversation has landed (loadConvMeta sets
// wsRefMetaReady) — the live flow below renders against a ready frame.
window.__setWsRefMetaReady(true);

const byNameBefore = state.byNameFetches.length;
let b1 = await linkify("the plan is in docs/plan.md (see notes.md) and a.md plus missing.md", ID);
let s1 = spans(b1);
check("flow: the bare names ride in ONE by-name batch", state.byNameFetches.length - byNameBefore, 1);
check("flow: the batch carries every bare name (and no rel path)", state.byNameFetches[state.byNameFetches.length - 1].names.slice().sort(), ["a.md", "missing.md", "notes.md"]);
check("flow: the rel + the unique bare reference link", s1.length, 2);
check("flow: the linked spans carry the resolved path",
  s1.map((s) => s.getAttribute("data-path")).sort(),
  ["docs/plan.md", "notes.md"]);
check("flow: the spans carry the workspace id + the file name",
  s1.map((s) => [s.getAttribute("data-wsid"), s.getAttribute("data-name")]).sort(),
  [[ID, "notes.md"], [ID, "plan.md"]]);
check("flow: the span text is the reference as written",
  s1.map((s) => s.textContent).sort(),
  ["docs/plan.md", "notes.md"]);
check("flow: the ambiguous bare name (two a.md) stays plain (no span)",
  s1.some((s) => s.textContent === "a.md"),
  false);

// Idempotency: the settled bubble is never re-scanned.
const fetches1 = state.resolveFetches.length;
window.__linkifyWsFileRefs(b1, ID);
await sleep(20);
check("flow: re-scanning a settled bubble is a no-op", [spans(b1).length, state.resolveFetches.length], [2, fetches1]);

// The bare workspaces/<id>/ form (the path shape a reply writes when
// it names a file in another workspace) resolves against ITS OWN id,
// not the conversation's workspace.
b1 = await linkify("the mockup is at workspaces/" + ID + "/docs/plan.md", ID);
check("flow: a bare workspaces/<id>/ path links", spans(b1).length, 1);
check("flow: the bare-workspaces span carries the workspace-relative path",
  spans(b1)[0] && spans(b1)[0].getAttribute("data-path"), "docs/plan.md");

// The disk is the final filter (a URL tail that does not exist stays plain).
b1 = await linkify("see https://example.com/a/plan.md here", ID);
check("flow: a URL tail that is not a workspace file stays plain", spans(b1).length, 0);

// A directory whose name looks like a file never links.
b1 = await linkify("see thing.md here", ID);
check("flow: a directory with a file extension stays plain", spans(b1).length, 0);

// Cache invalidation: the next pass re-asks the disk.
const fetches2 = state.resolveFetches.length;
window.__wsRefInvalidate();
b1 = await linkify("docs/plan.md again", ID);
check("flow: after invalidation the reference links again", spans(b1).length, 1);
check("flow: after invalidation the disk is asked again", state.resolveFetches.length > fetches2, true);

// Bare-name answers are cached too — invalidation re-asks the batch.
const byName2 = state.byNameFetches.length;
window.__wsRefInvalidate();
b1 = await linkify("notes.md again", ID);
check("flow: after invalidation a bare reference links again", spans(b1).length, 1);
check("flow: after invalidation the bare batch is asked again", state.byNameFetches.length > byName2, true);

// Meta deferral: the history render outruns loadConvMeta, so a bubble
// rendered before the meta lands must NOT resolve against the previous
// conversation's workspace (or "" on first open) — it queues, unmarked,
// and the meta flush runs it against the right frame.
window.__setWsRefMetaReady(false);
const deferBefore = state.byNameFetches.length;
const db = document.createElement("div");
db.className = "bubble";
db.textContent = "see log.txt"; // uncached: the flush must fetch it
document.body.appendChild(db);
window.__linkifyWsFileRefs(db, ID);
await sleep(30);
check("defer: rendered before meta, no batch fires", state.byNameFetches.length, deferBefore);
check("defer: the bubble is not marked scanned yet", db.getAttribute("data-wsref-scanned"), null);
window.__setWsRefMetaReady(true);
window.__wsRefFlushDeferred(ID);
await sleep(40);
check("defer: the meta flush links the queued bubble", spans(db).length, 1);
check("defer: exactly one batch fired on flush", state.byNameFetches.length - deferBefore, 1);

// Cache persistence: answers are keyed by workspace, not conversation —
// a repeat bare name in a new bubble links from cache, no second batch.
const cacheBefore = state.byNameFetches.length;
const cb = document.createElement("div");
cb.className = "bubble";
cb.textContent = "notes.md once more";
document.body.appendChild(cb);
window.__linkifyWsFileRefs(cb, ID);
await sleep(40);
check("cache: a repeat bare name links from cache", spans(cb).length, 1);
check("cache: no second batch for a cached name", state.byNameFetches.length, cacheBefore);
window.__setWsRefMetaReady(true);

// Block-start references: a filename that opens a list item (or any
// block) is preceded in the bubble's joined text by the PREVIOUS
// block's last character — usually a period — which must not read as
// a token continuation. The live bubble is BevinMD-rendered (several
// text nodes across blocks), not one textContent blob.
const renderedLinkify = async (mdText, wsId) => {
  const b = document.createElement("div");
  b.className = "bubble";
  window.BevinMD.render(mdText, b, null, false);
  document.body.appendChild(b);
  window.__linkifyWsFileRefs(b, wsId);
  await sleep(40); // the resolve fetches settle
  return b;
};
const blockStartText =
  "Agreed — updated both docs, not an automatic pick.\n\n" +
  "- `multi-party-chat-design.md` §7.1 is now explicit.\n" +
  "- I also updated `persona-design-core.md` §7 to match.\n\n" +
  "The one open question is the Core confirmation default.";
let rb = await renderedLinkify(blockStartText, ID);
check("block-start: a filename opening a list item links (previous block ended in a period)",
  spans(rb).map((s) => s.textContent).sort(),
  ["multi-party-chat-design.md", "persona-design-core.md"]);
rb = await renderedLinkify("see `multi-party-chat-design.md` and `persona-design-core.md` here", ID);
check("block-start control: the same names mid-sentence link",
  spans(rb).map((s) => s.textContent).sort(),
  ["multi-party-chat-design.md", "persona-design-core.md"]);

// The click: the document-delegated handler opens the preview modal
// (the workspace panel is CLOSED — no file-browser navigation).
const modal = document.getElementById("wsPreviewModal");
check("flow: the modal starts hidden", modal && modal.hidden, true);
b1 = await linkify("notes.md", ID);
const span = spans(b1)[0];
check("flow: a bare markdown reference links", !!span, true);
span.click();
await sleep(20);
check("click: the span opens the preview modal", modal.hidden, false);
check("click: the modal header shows the file name", document.getElementById("wsPreviewName").textContent, "notes.md");
check("click: markdown renders server-side (an iframe on the render endpoint)",
  (() => { const i = document.querySelector("#wsPreviewBody iframe"); return i && ends(i.src, "/api/workspaces/" + ID + "/files/preview?path=notes.md"); })(), true);
check("click: the markdown fetch fetched nothing raw", state.rawFetches.length, 0);
document.dispatchEvent(new window.KeyboardEvent("keydown", { key: "Escape" }));
await sleep(10);
check("click: Escape closes the modal", modal.hidden, true);

// The explicit-workspace entry directly (the file browser's wrapper is
// pinned in wspreview.test.mjs).
await window.__openWsPreviewAt(ID, { name: "plan.md", path: "docs/plan.md", size: 100 });
await sleep(20);
check("entry: openWsPreviewAt works for a KNOWN workspace (the panel may be closed)",
  [modal.hidden, document.getElementById("wsPreviewName").textContent],
  [false, "plan.md"]);
check("entry: the nested markdown reference renders server-side (the encoded path)",
  (() => { const i = document.querySelector("#wsPreviewBody iframe"); return i && ends(i.src, "/api/workspaces/" + ID + "/files/preview?path=docs%2Fplan.md"); })(),
  true);
document.getElementById("wsPreviewClose").click();
await sleep(10);

// The jsdom errors are reported (they are not silent).
if (jsdomErrors.length) {
  console.error("jsdomErrors:");
  jsdomErrors.slice(0, 20).forEach((e) => console.error("  " + e));
}

console.log(failures === 0 ? "\nwsfileref: all checks passed" : `\nwsfileref: ${failures} check(s) FAILED`);
process.exit(failures === 0 && jsdomErrors.length === 0 ? 0 : 1);
