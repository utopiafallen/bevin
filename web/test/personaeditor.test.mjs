// The profile page's persona editor (Section 8a): the formerly
// disabled + Add persona button opens a confirm-overlay modal
// (explicit close only) asking only disclosure (facet combobox over
// the approved vocabulary, any number; history segmented On/Off, default
// Off), optional style, and optional autonomy; Save POSTs a new
// persona, Edit PUTs it back, a failed save keeps the modal open,
// and Draft with Bevin prefills a new chat without sending.
//
// Run: cd web/test && node personaeditor.test.mjs

import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { JSDOM, VirtualConsole } from "jsdom";

const here = path.dirname(fileURLToPath(import.meta.url));
const staticDir = path.join(here, "..", "static");
let html = readFileSync(path.join(staticDir, "index.html"), "utf8");
const md = readFileSync(path.join(staticDir, "markdown.js"), "utf8");
html = html.replace('<script src="/markdown.js"></script>', "<script>" + md + "</script>");

// Test seams: loadProfilePage + `me` live in the page script's closure.
html = html.replace(
  "    async function loadProfilePage() {",
  "    window.__loadProfilePage = loadProfilePage;\n    async function loadProfilePage() {"
);
html = html.replace(
  "    var me = null;",
  "    var me = null;\n    window.__setMe = function (v) { me = v; };\n    window.__getMe = function () { return me; };"
);

const jsdomErrors = [];
const vc = new VirtualConsole();
vc.on("jsdomError", (e) => jsdomErrors.push(String((e && e.message) || e)));
vc.on("error", (...a) => jsdomErrors.push(a.join(" ")));

const state = { savedBody: null, savedMethod: null, savedUrl: null, saveFail: false, conversationPosts: 0, messagePosts: 0, personas: [{ id: "p1", name: "Work", allowed_facets: ["work"], history_allowed: false, style: "formal", autonomy: "ask first" }] };
const fetchImpl = async (url, opts) => {
  const u = String(url);
  const method = (opts && opts.method) || "GET";
  const json = (body) => ({ ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) });
  if (method === "POST" && u === "/api/conversations") state.conversationPosts++;
  if (method === "POST" && u.includes("/messages")) state.messagePosts++;
  if (method === "GET" && u === "/api/facets") {
    // Full vocabulary, approved + pending (Section 8a): the editor
    // lists pending facets and saving approves them server-side.
    return json({ facets: [{ name: "calendar", approved: true }, { name: "family", approved: true }, { name: "home", approved: true }, { name: "work", approved: true }, { name: "travel", approved: false }] });
  }
  if (method === "GET" && u === "/api/me") {
    return json({ handle: "bob", display_name: "Bob", role: "user", default_model_id: "m2" });
  }
  if (method === "GET" && u === "/api/profile") {
    return json({ profile: {}, facts: [], personas: state.personas });
  }
  if ((method === "POST" && u === "/api/personas") || (method === "PUT" && u.startsWith("/api/personas/"))) {
    if (state.saveFail) {
      return { ok: false, status: 400, json: async () => ({ error: "unapproved facets (not in the approved vocabulary): \"bogus\"" }), text: async () => "unapproved" };
    }
    state.savedMethod = method;
    state.savedUrl = u;
    state.savedBody = JSON.parse(opts.body);
    return json({ persona: { id: "p2", ...state.savedBody } });
  }
  if (method === "GET" && u === "/api/email") {
    return json({ configured: true, email: "" });
  }
  if (method === "GET" && u === "/api/models") {
    return json({
      models: [
        { id: "m1", display_name: "GPT-4o" },
        { id: "m2", display_name: "Claude" },
      ],
      default: "m1",
    });
  }
  if (method === "GET" && u === "/api/push/status") {
    return json({ configured: false });
  }
  if (method === "PUT" && u === "/api/default-model") {
    state.savedBody = JSON.parse(opts.body);
    return json({ ok: true, default_model_id: state.savedBody.model_id });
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

const missing = ["__loadProfilePage", "__setMe", "__getMe"].filter(
  (k) => typeof window[k] !== "function"
);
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

window.__setMe({ handle: "bob", display_name: "Bob", role: "user", default_model_id: "m2" });
await window.__loadProfilePage();

const facetsInput = () => document.getElementById("personaFacetsInput");
const facetList = () => document.getElementById("personaFacetsList");
const facetChips = () => document.getElementById("personaFacetsChips");
const setFilter = (v) => { facetsInput().value = v; facetsInput().dispatchEvent(new window.Event("input", { bubbles: true })); };
const pressEnter = () => facetsInput().dispatchEvent(new window.KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
// [Off, On] .sel state — exactly one button is selected at a time.
const historySel = () => ["personaHistoryOffBtn", "personaHistoryOnBtn"].map((id) => document.getElementById(id).classList.contains("sel"));
const chipNames = () => [...facetChips().children].map((c) => c.textContent.replace("×", "").trim());

check("add button enabled", document.getElementById("addPersonaBtn").disabled, false);
check("persona list renders the persona", document.getElementById("personaList").textContent.includes("Work (facets: work · history: off · style: formal)"), true);
check("editor hidden initially", document.getElementById("personaEditor").hidden, true);
check("editor is a confirm-overlay modal", document.getElementById("personaEditor").className.includes("confirm-overlay"), true);
check("no history checkbox", document.getElementById("personaHistoryInput"), null);

document.getElementById("addPersonaBtn").click();
check("editor opens", document.getElementById("personaEditor").hidden, false);
check("focus lands on the Name input", document.activeElement.id, "personaNameInput");
check("history defaults off (Off pressed)", document.getElementById("personaHistoryOffBtn").getAttribute("aria-pressed"), "true");
check("history defaults off (On unpressed)", document.getElementById("personaHistoryOnBtn").getAttribute("aria-pressed"), "false");
check("history defaults off (only Off selected)", historySel(), [true, false]);
check("history control is a .persona-history segmented group", document.querySelector(".persona-history").contains(document.getElementById("personaHistoryOnBtn")) && document.querySelector(".persona-history").contains(document.getElementById("personaHistoryOffBtn")), true);
check("style is marked optional with default-voice helper", document.getElementById("personaEditor").textContent.includes("leave empty for bevin's default voice"), true);
await sleep(30);
check("combobox lists approved facets", facetList().textContent.includes("work") && facetList().textContent.includes("family") && facetList().textContent.includes("calendar"), true);
check("combobox lists pending facets with a pending marker", facetList().textContent.includes("travel (pending)"), true);
check("approved facets carry no pending marker", facetList().textContent.includes("work (pending)"), false);
setFilter("trav");
check("pending facet filter shows the marker", [...facetList().children].map((li) => li.textContent), ["travel (pending)"]);
setFilter("fam");
check("input filters the dropdown", [...facetList().children].map((li) => li.textContent), ["family"]);
setFilter("");
// Enter on unlisted text invents nothing.
setFilter("invented");
pressEnter();
check("Enter on unlisted text adds no chip", chipNames(), []);
// Click selection renders a chip.
setFilter("");
[...facetList().children].find((li) => li.textContent === "family")?.click();
check("click selection renders a chip", chipNames(), ["family"]);
check("selection clears the input", facetsInput().value, "");
// Enter on an exact vocabulary match selects it.
setFilter("home");
pressEnter();
check("Enter on a listed facet selects it", chipNames(), ["family", "home"]);
setFilter("work");
pressEnter();
check("third facet selects", chipNames(), ["family", "home", "work"]);
setFilter("calendar");
pressEnter();
check("no max-3 on a persona: fourth facet selects", chipNames(), ["family", "home", "work", "calendar"]);
document.querySelector('[aria-label="Remove facet work"]')?.click();
check("chip removal drops the facet", chipNames(), ["family", "home", "calendar"]);
setFilter("work");
pressEnter();
check("removed facet can be re-selected", chipNames(), ["family", "home", "calendar", "work"]);
// Pending facets are selectable too (saving approves them server-side).
setFilter("trav");
[...facetList().children].find((li) => li.textContent === "travel (pending)")?.click();
check("clicking a pending facet renders a chip", chipNames(), ["family", "home", "calendar", "work", "travel"]);
// Segmented control is keyboard-operable (native buttons).
document.getElementById("personaHistoryOnBtn").click();
check("On button presses On", [document.getElementById("personaHistoryOnBtn").getAttribute("aria-pressed"), document.getElementById("personaHistoryOffBtn").getAttribute("aria-pressed")], ["true", "false"]);
check("On button selects only On", historySel(), [false, true]);
document.getElementById("personaHistoryOffBtn").click();
check("Off button selects only Off", historySel(), [true, false]);
document.getElementById("personaHistoryOnBtn").click();
check("re-pressing On selects only On again", historySel(), [false, true]);
document.getElementById("personaNameInput").value = "Family";
document.getElementById("personaStyleInput").value = "warm";
document.getElementById("personaAutonomyInput").value = "decide alone on reversible things";
document.getElementById("personaSaveBtn").click();
await sleep(50);
check("create POSTs to /api/personas", [state.savedMethod, state.savedUrl], ["POST", "/api/personas"]);
check("create body asks only disclosure/style/autonomy", state.savedBody, { name: "Family", allowed_facets: ["family", "home", "calendar", "work", "travel"], history_allowed: true, style: "warm", autonomy: "decide alone on reversible things" });
check("successful save closes the modal", document.getElementById("personaEditor").hidden, true);

// A failed save keeps the modal open with the error.
document.getElementById("addPersonaBtn").click();
await sleep(30);
document.getElementById("personaNameInput").value = "Bad";
setFilter("work");
pressEnter();
state.saveFail = true;
document.getElementById("personaSaveBtn").click();
await sleep(50);
check("failed save keeps the modal open", document.getElementById("personaEditor").hidden, false);
check("failed save shows the error", document.getElementById("personaMsg").textContent.includes("could not save"), true);
state.saveFail = false;
document.getElementById("personaSaveBtn").click();
await sleep(50);
check("retry closes the modal", document.getElementById("personaEditor").hidden, true);

// Edit the existing Work persona: the form prefills and PUTs.
document.querySelector("#personaList button").click();
check("edit prefills name", document.getElementById("personaNameInput").value, "Work");
check("edit prefills facets as chips", chipNames(), ["work"]);
check("edit prefills history off", document.getElementById("personaHistoryOffBtn").getAttribute("aria-pressed"), "true");
check("edit prefills only Off selected", historySel(), [true, false]);
document.getElementById("personaHistoryOnBtn").click();
check("edit On click selects only On", historySel(), [false, true]);
document.getElementById("personaSaveBtn").click();
await sleep(50);
check("edit PUTs to the persona id", [state.savedMethod, state.savedUrl], ["PUT", "/api/personas/p1"]);
check("edit body carries history on", state.savedBody.history_allowed, true);
check("edit body carries the chip facets", state.savedBody.allowed_facets, ["work"]);

// Draft with Bevin: new chat, composer prefilled, not auto-sent.
document.getElementById("addPersonaBtn").click();
await sleep(30);
document.getElementById("personaNameInput").value = "Car hunting";
setFilter("home");
pressEnter();
document.getElementById("personaHistoryOnBtn").click();
document.getElementById("personaStyleInput").value = "plain, concise";
document.getElementById("personaDraftBtn").click();
await sleep(80);
check("draft handoff closes the modal", document.getElementById("personaEditor").hidden, true);
const composer = document.querySelector("#chatCard .msg-input");
check("draft prefills the composer with the draft", composer.value.includes("Car hunting") && composer.value.includes("home") && composer.value.includes("plain, concise"), true);
check("draft carries history", composer.value.includes("cross-conversation history: on"), true);
check("draft asks for an autonomy stakes descriptor", composer.value.includes("autonomy stakes descriptor"), true);
check("draft gates persona_define on confirmation", composer.value.includes("persona_define") && composer.value.includes("only call persona_define after I confirm"), true);
check("draft does not auto-send", [state.conversationPosts, state.messagePosts], [0, 0]);

// Enter on an exact pending vocabulary match selects it, as with
// approved facets (the pending suffix is display-only).
document.getElementById("addPersonaBtn").click();
await sleep(30);
setFilter("travel");
pressEnter();
check("Enter on a pending facet selects it", chipNames(), ["travel"]);

if (failures) {
  console.error(failures + " check(s) failed");
  process.exit(1);
}
console.log("all checks passed");
 
