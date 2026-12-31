// The workspace file previewer (the file browser's rows):
//  - The user's ask: supported formats open in the NATIVE renderers —
//    <img>/<video>/<audio> for media, an <iframe> for pdf (the browser
//    PDF viewer) and html (sandboxed, opaque origin), an <iframe> for
//    markdown (the /files/preview endpoint renders the document
//    server-side — goldmark, the approved static surface; BevinMD is
//    the chat's streaming renderer), <pre> for text, and an honest
//    no-preview note + download for the rest. No hand-rolled rendering.
//  - The server half: the raw endpoint's ?inline=1 switches
//    Content-Disposition to inline (pdf/html/markdown through the
//    iframe — attachment would download instead of render), and the
//    /files/preview endpoint renders markdown as a static document.
//    Pinned in Go (internal/server/workspace_preview*_test.go); here
//    the URL construction is pinned (wsPreviewUrl,
//    wsPreviewRenderUrl).
//  - The row affordance: a file's name is the preview target (the
//    download + delete keep their own clicks).
//
// Harness: identical to inspect.test.mjs (jsdom + a scriptable fetch,
// the real index.html with markdown.js inlined).
//
// Run:
//   cd web/test
//   npm install
//   node wspreview.test.mjs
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
// — inlined so the page boots: its chat code references BevinMD. The
// markdown PREVIEWER no longer uses it (the iframe points at the
// server-side render endpoint instead).
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

// Test seams: the pure core (classification + URL + body builder) and
// the open entry point.
for (const [needle, seam] of [
  ["    function wsPreviewKind(name) {", "    window.__wsPreviewKind = wsPreviewKind;"],
  ["    function wsPreviewUrl(wsId, path, inline) {", "    window.__wsPreviewUrl = wsPreviewUrl;"],
  ["    function wsPreviewRenderUrl(wsId, path) {", "    window.__wsPreviewRenderUrl = wsPreviewRenderUrl;"],
  ["    function buildWsPreview(wsId, f, text, note) {", "    window.__buildWsPreview = buildWsPreview;"],
  ["    async function openWsPreview(f) {", "    window.__openWsPreview = openWsPreview;"],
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
  workspaces: [],   // the /api/workspaces rows
  files: [],        // the /api/workspaces/:id/files rows (flat list)
  raw: {},          // path -> the raw endpoint's text body
  rawFetches: [],   // every raw URL fetched (the size-cap discipline)
};
const json = (obj) => ({ ok: true, status: 200, json: async () => obj });
const fetchImpl = async (url) => {
  const u = String(url);
  if (u === "/api/me") return json({ handle: "tester", role: "user" });
  if (u === "/api/onboarding") return json({ complete: true });
  if (u === "/api/conversations") return json({ conversations: [] });
  if (u === "/api/workspaces" || u === "/api/workspaces?meta=1") return json({ workspaces: state.workspaces });
  if (/^\/api\/workspaces\/[^/?]+\/files\/raw\?/.test(u)) {
    const p = new URL(u, "http://127.0.0.1").searchParams.get("path");
    state.rawFetches.push(u);
    const body = state.raw[p];
    if (body === undefined) return { ok: false, status: 404, json: async () => ({}), text: async () => "" };
    return { ok: true, status: 200, json: async () => ({}), text: async () => body };
  }
  const filesMatch = u.match(/^\/api\/workspaces\/[^/?]+\/files$/);
  if (filesMatch) return json({ files: state.files, size: 0 });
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
// after the page scripts execute), so boot took the login path. Set
// the identity directly (the top-level var IS window.me).
window.me = { handle: "tester", role: "user" };

const missing = ["wsPreviewKind", "wsPreviewUrl", "buildWsPreview", "openWsPreview"].filter((k) => typeof window["__" + k] !== "function");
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

// ---- the pure core: classification ----
const K = window.__wsPreviewKind;
check("kind: png -> image", K("photo.png").kind, "image");
check("kind: SVG is an image (safe in <img>)", K("diagram.SVG").kind, "image");
check("kind: mp4 -> video", K("clip.MP4").kind, "video");
check("kind: webm -> video", K("clip.webm").kind, "video");
check("kind: mp3 -> audio", K("song.mp3").kind, "audio");
check("kind: ogg -> audio", K("song.ogg").kind, "audio");
check("kind: pdf", K("doc.pdf").kind, "pdf");
check("kind: html", K("page.html").kind, "html");
check("kind: htm", K("page.htm").kind, "html");
check("kind: md -> markdown", K("notes.md").kind, "markdown");
check("kind: markdown ext", K("notes.markdown").kind, "markdown");
check("kind: txt -> text", K("log.txt").kind, "text");
check("kind: json -> text", K("cfg.json").kind, "text");
check("kind: go -> text", K("main.go").kind, "text");
check("kind: unknown ext -> none", K("archive.zip").kind, "none");
check("kind: unknown ext carries the ext", K("archive.zip").ext, "zip");
check("kind: no ext -> none", K("Makefile").kind, "none");
check("kind: leading dot is not an extension", K(".gitignore").kind, "none");
check("kind: trailing dot is not an extension", K("weird.name.").kind, "none");

// ---- the pure core: URL construction ----
const U = window.__wsPreviewUrl;
check("url: raw endpoint + encoded path",
  U("ws-1", "docs/a b.md", false),
  "/api/workspaces/ws-1/files/raw?path=docs%2Fa%20b.md");
check("url: inline adds ?inline=1",
  U("ws-1", "doc.pdf", true),
  "/api/workspaces/ws-1/files/raw?path=doc.pdf&inline=1");
check("url: inline=false stays a bare attachment URL",
  ends(U("ws-1", "doc.pdf", false), "inline=1"),
  false);
const RU = window.__wsPreviewRenderUrl;
check("url: the render endpoint URL (the markdown iframe's src)",
  RU("ws-1", "docs/a b.md"),
  "/api/workspaces/ws-1/files/preview?path=docs%2Fa%20b.md");

// ---- the pure core: the per-kind body builder ----
const B = window.__buildWsPreview;
const f = (name, size) => ({ name, path: name, size: size || 10 });

let el = B("ws-1", f("photo.png"));
let img = el.querySelector("img");
check("build: image is an <img>", img && img.tagName, "IMG");
check("build: image src is the inline raw URL", ends(img && img.src, "/api/workspaces/ws-1/files/raw?path=photo.png&inline=1"), true);
check("build: image alt is the name", img && img.alt, "photo.png");

el = B("ws-1", f("clip.mp4"));
let vid = el.querySelector("video");
check("build: video is a native <video controls>", vid && vid.hasAttribute("controls") && ends(vid.src, "path=clip.mp4&inline=1"), true);

el = B("ws-1", f("song.mp3"));
let aud = el.querySelector("audio");
check("build: audio is a native <audio controls>", aud && aud.hasAttribute("controls") && ends(aud.src, "path=song.mp3&inline=1"), true);
check("build: audio shows the name (no visual of its own)", !!el.querySelector(".ws-preview-audio-name"), true);

el = B("ws-1", f("doc.pdf"));
let pf = el.querySelector("iframe");
check("build: pdf is an <iframe> on the inline URL", pf && ends(pf.src, "path=doc.pdf&inline=1"), true);
check("build: pdf iframe is NOT sandboxed (same-origin render)", pf && pf.hasAttribute("sandbox"), false);

el = B("ws-1", f("page.html"));
let hf = el.querySelector("iframe");
check("build: html is a sandboxed <iframe>", hf && hf.getAttribute("sandbox"), "allow-scripts allow-popups");
check("build: html sandbox has NO same-origin (opaque origin)", (hf.getAttribute("sandbox") || "").includes("allow-same-origin"), false);

el = B("ws-1", f("notes.md"));
let mdframe = el.querySelector("iframe");
check("build: markdown is an <iframe> on the render endpoint", mdframe && ends(mdframe.src, "/api/workspaces/ws-1/files/preview?path=notes.md"), true);
check("build: markdown iframe carries the name as title", mdframe && mdframe.getAttribute("title"), "notes.md");
check("build: markdown iframe is NOT sandboxed (a same-origin document)", mdframe && mdframe.hasAttribute("sandbox"), false);
check("build: markdown uses no client-side renderer (no md-bubble)", !!el.querySelector(".md-bubble"), false);

el = B("ws-1", f("log.txt"), "line1\nline2\n");
check("build: text is a <pre> with the verbatim content", el.querySelector("pre.ws-preview-pre") && el.querySelector("pre.ws-preview-pre").textContent, "line1\nline2\n");

el = B("ws-1", f("archive.zip"));
check("build: unsupported -> the honest note", (el.querySelector(".ws-preview-note") || {}).textContent || null, "No built-in preview for archive.zip (.zip).");
let dl = el.querySelector("a.ws-preview-dl");
check("build: unsupported -> a download link (bare attachment URL)", dl && ends(dl.getAttribute("href"), "/api/workspaces/ws-1/files/raw?path=archive.zip") && !ends(dl.getAttribute("href"), "inline=1"), true);
check("build: unsupported note offers the download as text", dl && dl.textContent, "download archive.zip");

el = B("ws-1", f("big.txt"), null, "That file is too large to preview (5.0 MB) — download it instead.");
check("build: too-large note + download", (el.querySelector(".ws-preview-note") || {}).textContent || null, "That file is too large to preview (5.0 MB) — download it instead.");
check("build: too-large still offers a download", !!el.querySelector("a.ws-preview-dl"), true);

// ---- the live flow: the row's name opens the modal ----
state.workspaces = [{ id: "ws-1", title: "Preview", description: "", files: 0, size: 0 }];
state.files = [
  { name: "notes.md", path: "notes.md", dir: false, size: 42, modified_at: "2026-12-08T10:00:00Z" },
  { name: "log.txt", path: "log.txt", dir: false, size: 10, modified_at: null },
  { name: "photo.png", path: "photo.png", dir: false, size: 123, modified_at: null },
  { name: "clip.mp4", path: "clip.mp4", dir: false, size: 5000, modified_at: null },
  { name: "song.mp3", path: "song.mp3", dir: false, size: 5000, modified_at: null },
  { name: "doc.pdf", path: "doc.pdf", dir: false, size: 5000, modified_at: null },
  { name: "page.html", path: "page.html", dir: false, size: 20, modified_at: null },
  { name: "big.txt", path: "big.txt", dir: false, size: 5 * 1024 * 1024, modified_at: null },
  { name: "archive.zip", path: "archive.zip", dir: false, size: 99, modified_at: null }
];
state.raw["log.txt"] = "line1\nline2\n";
state.raw["big.txt"] = "x".repeat(5 * 1024 * 1024); // exists, but must never be fetched (the cap)

const modal = document.getElementById("wsPreviewModal");
check("flow: the modal starts hidden", modal && modal.hidden, true);

await window.openWorkspace("ws-1", "Preview");
await sleep(30);
const rows = [...document.querySelectorAll("#wsFiles .ws-file-row.file")];
check("flow: every file row is rendered previewable", rows.length, state.files.length);
check("flow: the name carries the preview affordance (title)", rows.map((r) => r.querySelector(".ws-file-path").title), rows.map((r) => "Preview " + r.querySelector(".ws-file-path").textContent));

const clickRow = async (name) => {
  const row = rows.find((r) => r.querySelector(".ws-file-path").textContent === name);
  if (!row) return null;
  row.querySelector(".ws-file-path").click();
  await sleep(30); // openWsPreview is async (the text fetch)
  return row;
};

// markdown: NO fetch — the iframe loads the render endpoint, the
// server renders the document.
const fetchesBeforeMd = state.rawFetches.length;
await clickRow("notes.md");
check("flow: md opens the modal", modal.hidden, false);
check("flow: md header shows the name", document.getElementById("wsPreviewName").textContent, "notes.md");
check("flow: md is an iframe on the render endpoint", (() => { const i = document.querySelector("#wsPreviewBody iframe"); return i && ends(i.src, "/api/workspaces/ws-1/files/preview?path=notes.md"); })(), true);
check("flow: md fetched nothing (the server renders)", state.rawFetches.length, fetchesBeforeMd);
// Escape closes (the image viewer's contract) and clears the body.
document.dispatchEvent(new window.KeyboardEvent("keydown", { key: "Escape" }));
await sleep(10);
check("flow: Escape closes the modal", modal.hidden, true);
check("flow: the body is cleared on close (the iframe stops loading)", document.getElementById("wsPreviewBody").innerHTML, "");

// text: fetched into the <pre>.
await clickRow("log.txt");
check("flow: text opens the modal with the verbatim <pre>", document.querySelector("#wsPreviewBody pre.ws-preview-pre") && document.querySelector("#wsPreviewBody pre.ws-preview-pre").textContent, "line1\nline2\n");
await clickRow("photo.png"); // closes nothing; reopens over the same modal
check("flow: image reuses the modal", modal.hidden, false);
check("flow: image src is the inline raw URL", ends(document.querySelector("#wsPreviewBody img") && document.querySelector("#wsPreviewBody img").src, "path=photo.png&inline=1"), true);
document.dispatchEvent(new window.KeyboardEvent("keydown", { key: "Escape" }));
await sleep(10);

// media: video + audio (no fetch — the src is the raw URL).
await clickRow("clip.mp4");
check("flow: video renders natively", !!document.querySelector("#wsPreviewBody video[controls]"), true);
document.dispatchEvent(new window.KeyboardEvent("keydown", { key: "Escape" }));
await sleep(10);
await clickRow("song.mp3");
check("flow: audio renders natively", !!document.querySelector("#wsPreviewBody audio[controls]"), true);
document.dispatchEvent(new window.KeyboardEvent("keydown", { key: "Escape" }));
await sleep(10);

// pdf: the inline iframe (the disposition switch matters here).
await clickRow("doc.pdf");
let pframe = document.querySelector("#wsPreviewBody iframe");
check("flow: pdf is an iframe on the inline URL", pframe && ends(pframe.src, "path=doc.pdf&inline=1"), true);
document.dispatchEvent(new window.KeyboardEvent("keydown", { key: "Escape" }));
await sleep(10);

// html: the sandboxed iframe.
await clickRow("page.html");
let hframe = document.querySelector("#wsPreviewBody iframe");
check("flow: html iframe is sandboxed (opaque origin)", hframe && hframe.getAttribute("sandbox"), "allow-scripts allow-popups");
check("flow: html iframe on the inline URL", hframe && ends(hframe.src, "path=page.html&inline=1"), true);
// The header download: every preview (rendered or not) carries it.
let hdrDl = document.getElementById("wsPreviewDownload");
check("flow: the header download is shown for a rendered preview", hdrDl && !hdrDl.hidden, true);
check("flow: the header download is the bare attachment URL", hdrDl && ends(hdrDl.getAttribute("href"), "path=page.html") && !hdrDl.getAttribute("href").includes("inline=1"), true);
document.dispatchEvent(new window.KeyboardEvent("keydown", { key: "Escape" }));
await sleep(10);
check("flow: the header download hides on close", document.getElementById("wsPreviewDownload").hidden, true);

// too large: the cap (no fetch of a 5MB text file).
const fetchesBefore = state.rawFetches.length;
await clickRow("big.txt");
check("flow: too-large note", (document.querySelector("#wsPreviewBody .ws-preview-note") || {}).textContent || null, "That file is too large to preview (5.0 MB) — download it instead.");
check("flow: too-large offers a download", !!document.querySelector("#wsPreviewBody a.ws-preview-dl"), true);
check("flow: the cap fetched nothing for big.txt", state.rawFetches.length, fetchesBefore);
document.dispatchEvent(new window.KeyboardEvent("keydown", { key: "Escape" }));
await sleep(10);

// unsupported: the honest note + the download (no fetch).
const fetchesBefore2 = state.rawFetches.length;
await clickRow("archive.zip");
check("flow: unsupported note", (document.querySelector("#wsPreviewBody .ws-preview-note") || {}).textContent || null, "No built-in preview for archive.zip (.zip).");
let flowDl = document.querySelector("#wsPreviewBody a.ws-preview-dl");
check("flow: unsupported download link (bare attachment URL)", flowDl && ends(flowDl.getAttribute("href"), "path=archive.zip") && !ends(flowDl.getAttribute("href"), "inline=1"), true);
check("flow: unsupported fetched nothing", state.rawFetches.length, fetchesBefore2);

// The size-cap discipline overall: only the small TEXT file was
// fetched (markdown is a server-side render, the media never fetch —
// the raw URL IS the src).
const fetchedPaths = state.rawFetches.map((u) => new URL(u, "http://127.0.0.1").searchParams.get("path")).sort();
check("flow: exactly the small text file was fetched", fetchedPaths, ["log.txt"]);

// Close via the close button (the second documented path).
await clickRow("notes.md");
document.getElementById("wsPreviewClose").click();
await sleep(10);
check("flow: the close button closes", modal.hidden, true);

// The jsdom errors are reported (they are not silent).
if (jsdomErrors.length) {
  console.error("jsdomErrors:");
  jsdomErrors.slice(0, 20).forEach((e) => console.error("  " + e));
}

console.log(failures === 0 ? "\nwspreview: all checks passed" : `\nwspreview: ${failures} check(s) FAILED`);
process.exit(failures === 0 && jsdomErrors.length === 0 ? 0 : 1); 
