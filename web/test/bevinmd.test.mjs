// The BevinMD chat renderer's line-ending contract: CRLF input (a
// Windows paste, a CRLF model echo) renders IDENTICALLY to LF — render()
// normalizes at the entry, because the end-anchored block regexes
// (heading/list/quote/hr/fence all end (.*)$) cannot match a line with a
// trailing CR and the text collapses into one flat paragraph (the
// email-branding skill's 2026-12-10 viewer bug, the CRLF JSON era).
//
// Run: cd web/test && node bevinmd.test.mjs

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const here = path.dirname(fileURLToPath(import.meta.url));
const staticDir = path.join(here, "..", "static");
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
const dom = new JSDOM("<!doctype html><html><body></body></html>", {
  url: "http://127.0.0.1:1987/",
  runScripts: "dangerously",
  virtualConsole: vc,
});
const { window } = dom;
window.eval(md); // the UMD falls back to the window global (no module here)
if (typeof window.BevinMD !== "object" || typeof window.BevinMD.render !== "function") {
  console.error("FATAL: BevinMD did not load");
  process.exit(2);
}

let failed = 0;
function check(name, got, want) {
  const ok = JSON.stringify(got) === JSON.stringify(want);
  if (!ok) failed++;
  console.log((ok ? "  ok " : "FAIL ") + name + (ok ? "" : "  got: " + JSON.stringify(got) + "  want: " + JSON.stringify(want)));
}

const crlf = "# Heading\r\n\r\nA paragraph line one\r\nline two.\r\n\r\n- item one\r\n- item two\r\n\r\n> a quote\r\n";
const lf = crlf.replace(/\r\n/g, "\n");

function renderTo(text) {
  const box = window.document.createElement("div");
  window.BevinMD.render(text, box);
  return box.innerHTML;
}

check("CRLF renders exactly like LF (headings, lists, quotes survive)", renderTo(crlf), renderTo(lf));
check("the CRLF heading is a real heading element", renderTo(crlf).indexOf("<h1") === 0, true);
check("the CRLF list is a real list", renderTo(crlf).indexOf("<ul>") >= 0, true);
check("a lone CR is a line break, not part of the line", renderTo("head\ronly\rbody"), renderTo("head\nonly\nbody"));

if (jsdomErrors.length) check("no jsdom errors", jsdomErrors.slice(0, 5), []);

if (failed) {
  console.log(failed + " CHECK(S) FAILED");
  process.exit(1);
}
console.log("all checks passed");
