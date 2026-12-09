package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// The page model the web_browser tool returns (the plan's WS5 contract):
// a CLEAN rendering of the page — never raw HTML (raw HTML is 10-50x the
// tokens of its readable content).
//
// - default read = DETERMINISTIC clean (no LLM): readability-style main
// content → markdown, boilerplate stripped, PLUS a numbered
// interactive-elements list (a11y role + name + a server-side
// resolvable selector) so the agent can still act;
// - UNBOUNDED (the old 32,000-char budget made real pages unusable): read
// returns the WHOLE cleaned page, no
// truncation, no element cap. The only guard is the cleaner's MAX_NODES
// walk ceiling for pathological pages, and hitting it is REPORTED (a
// partial clean says so instead of silently truncating);
// - aux-model extraction (goal/oversize) is the follow-up tier: v1
// covers subtree scoping with the selector + slice pagination instead.

// PageRead is one read's result.
type PageRead struct {
	// Error is set by the cleaner when the drill-in selector matched
	// nothing (the elements list is still the full page's).
	Error    string       `json:"error,omitempty"`
	Title    string       `json:"title"`
	URL      string       `json:"url"`
	Markdown string       `json:"markdown"`
	Elements []elementRef `json:"elements"`
	// Aborted is set when the cleaner's MAX_NODES walk ceiling was hit
	// (a pathological page size): the clean is PARTIAL — the result says
	// so, it never silently truncates.
	Aborted bool `json:"aborted"`
	// ScopeEmpty (scoped reads only): the selector matched an element
	// but the extraction was empty — FormatRead says so instead of
	// printing a bare `content:` (the observed silent-empty scoped read
	// on an existing container).
	ScopeEmpty bool `json:"scopeEmpty"`
	// Scoped (scoped reads only): the read carried a selector — its
	// settle state is the REGION's (the page around it may still be
	// churning), so FormatRead renders the scoped settle note even for
	// a settled state instead of claiming a page-wide settle that did
	// not happen.
	Scoped bool `json:"scoped"`
	// The settle state (the read waits for readiness before extracting —
	// the mid-render fix: a page still progressing is never cut off mid-load;
	// the state says exactly what the wait found).
	Settle SettleState `json:"settle"`
	Took   time.Duration
}

// pageCleanerJS is the deterministic cleaner, run in the page via
// Runtime.evaluate. It reads the LIVE DOM (read-only — it never mutates the
// page): main content → markdown (boilerplate tags + invisible subtrees
// skipped, node-bounded so a pathological page can't wedge the read) and
// the numbered interactive elements with unique selectors. The optional
// selector argument (a JSON string, injected by the caller) confines the
// clean to a subtree (the drill-in path).
var pageCleanerJS = `(() => {
  const REMOVE = new Set(['SCRIPT','STYLE','NOSCRIPT','TEMPLATE','SVG','CANVAS','IFRAME','OBJECT','EMBED','VIDEO','AUDIO','NAV','FOOTER','HEADER','ASIDE','DIALOG','MAP','SEARCH']);
  const MAX_NODES = 60000;
  let nodeCount = 0, aborted = false;
  function visible(el) {
    if (!el) return false;
    const s = getComputedStyle(el);
    return s.display !== 'none' && s.visibility !== 'hidden';
  }
  // Consent/cookie dialogs (the industry-standard vendors: OneTrust,
  // Didomi, Cookiebot, Quantcast, Iubenda, StackPath) + any role=dialog/
  // alert box: their controls (Accept / Close / Manage Preferences) are
  // not page content — they padded the element table to 300+ entries on
  // real dealer pages and distracted the reader. Heuristic by design:
  // a site about cookies loses
  // its cookie buttons from the table, an acceptable price.
  const CONSENT = /onetrust|didomi|cookiebot|quantcast|iubenda|sp_message|consent/i;
  function inConsentBox(el) {
    let n = el, depth = 0;
    while (n && n.nodeType === 1 && depth < 30) {
      const role = n.getAttribute && n.getAttribute('role');
      if (role === 'dialog' || role === 'alert') return true;
      const id = n.id || '';
      const cls = typeof n.className === 'string' ? n.className : '';
      if (CONSENT.test(id) || CONSENT.test(cls)) return true;
      n = n.parentElement;
      depth++;
    }
    return false;
  }
  // Sponsored ad widgets (the observed dp-page noise: about half the
  // tokens were sponsored-product links with multi-KB tracking URLs and
  // repeated "Leave feedback on Sponsored ad" entries). The UNSCOPED
  // view filters them, like consent boxes; a scope that IS an ad widget
  // (or sits inside one) is honored — a deliberate query sees what it
  // asks for. Heuristic by design: a page ABOUT ads loses its widgets
  // from the default view, the same accepted cost as the consent-box
  // filter. \baax\b (word-bounded) catches the aax-view / aax-123 ad
  // slots without eating unrelated classes.
  const AD = /sponsor|sspa|\baax\b|csm-ads|ad-widget|advertor/i;
  function inAdBox(el) {
    let n = el, depth = 0;
    while (n && n.nodeType === 1 && depth < 30) {
      const id = n.id || '';
      const cls = typeof n.className === 'string' ? n.className : '';
      if (AD.test(id) || AD.test(cls)) return true;
      n = n.parentElement;
      depth++;
    }
    return false;
  }
  // hiddenOK (scoped reads only): descend hidden (display:none /
  // visibility:hidden) nodes too — the collapsed content IS the content
  // there (the observed Amazon gap: the spec tables sit in display:none
  // expander containers, in the DOM but invisible to every read).
  // Unscoped reads keep skipping hidden subtrees (a full page carries
  // hidden A/B duplicates — including them would bloat the unbounded
  // read).
  function inlineText(node, hiddenOK) {
    let out = '';
    for (const n of node.childNodes) {
      if (nodeCount++ > MAX_NODES) { aborted = true; return out; }
      if (n.nodeType === 3) { out += n.nodeValue; continue; }
      if (n.nodeType !== 1) continue;
      if (REMOVE.has(n.tagName) || (!hiddenOK && !visible(n))) continue;
      if (n.tagName === 'BR') { out += '\n'; continue; }
      if (n.tagName === 'A' && n.href) {
        const t = inlineText(n, hiddenOK).replace(/\s+/g, ' ').trim();
        if (t) out += '[' + t + '](' + n.href + ')';
        continue;
      }
      out += inlineText(n, hiddenOK);
    }
    return out;
  }
  // An input's VALUE must never reach the element table (a typed password
  // would become agent text — the browser-flow invariant): password inputs
  // surface the literal "password",
  // hidden/file inputs their type, other inputs (username, search boxes)
  // keep the value.
  function inputValue(el) {
    const t = (el.type || 'text').toLowerCase();
    if (t === 'password') return 'password';
    if (t === 'hidden' || t === 'file') return t;
    return el.value;
  }
  function roleFor(tag, el) {
    switch (tag) {
      case 'a': return 'link';
      case 'button': case 'summary': return 'button';
      case 'input': {
        const t = (el.type || 'text').toLowerCase();
        if (t === 'checkbox') return 'checkbox';
        if (t === 'radio') return 'radio';
        if (t === 'submit' || t === 'button' || t === 'reset') return 'button';
        if (t === 'range') return 'slider';
        return 'textbox';
      }
      case 'select': return el.multiple ? 'listbox' : 'combobox';
      case 'textarea': return 'textbox';
      case 'label': return 'label';
      default: return 'generic';
    }
  }
  function pathOf(el) {
    const parts = [];
    let n = el;
    // No depth cap: a capped path ('body > ' + 8 parts) stops BELOW body
    // and the top part is no longer body's child — the selector matches
    // nothing, and a JS-tree depth of 9+ (the norm on framework pages)
    // silently produces a dead selector (the observed deep-select
    // failure: select #N 'not found' while fill/type/click on the same
    // #N worked — they used only the geometry).
    while (n && n.nodeType === 1 && n.tagName.toLowerCase() !== 'body') {
      // The id shortcut is safe only for a UNIQUE id (a duplicate id at
      // an ancestor resolves the path into the wrong subtree):
      if (n.id) {
        try { if (document.querySelectorAll('#' + CSS.escape(n.id)).length === 1) { parts.unshift('#' + CSS.escape(n.id)); break; } } catch (e) {}
      }
      let part = n.tagName.toLowerCase();
      const parent = n.parentElement;
      if (parent) {
        const sibs = Array.from(parent.children).filter(c => c.tagName === n.tagName);
        if (sibs.length > 1) part += ':nth-of-type(' + (sibs.indexOf(n) + 1) + ')';
      }
      parts.unshift(part);
      n = parent;
    }
    return 'body > ' + parts.join(' > ');
  }
  const elements = [];
  const seen = new Set();
  const candidates = Array.from(document.querySelectorAll(
    'a[href],button,[role="button"],[role="link"],input,select,textarea,summary,[onclick],label[for]'));
  for (const el of candidates) {
    if (!visible(el)) continue;
    const r = el.getBoundingClientRect();
    if (r.width < 2 || r.height < 2) continue;
    if (inConsentBox(el)) continue;
    if (inAdBox(el)) continue;
    const tag = el.tagName.toLowerCase();
    let name = (el.getAttribute('aria-label') || '').trim();
    if (!name) name = (el.getAttribute('title') || '').trim();
    if (!name && tag !== 'input') name = (el.textContent || '').replace(/\s+/g, ' ').trim();
    if (!name && tag === 'input') name = el.placeholder || inputValue(el) || el.name || el.type || 'input';
    if (!name && tag === 'label' && el.htmlFor) {
      const t = document.getElementById(el.htmlFor);
      if (t && (t.placeholder || inputValue(t))) name = t.placeholder || inputValue(t);
    }
    name = String(name).slice(0, 80);
    let selector;
    if (el.id) {
      try { if (document.querySelectorAll('#' + CSS.escape(el.id)).length === 1) selector = '#' + CSS.escape(el.id); } catch (e) {}
    }
    if (!selector) selector = pathOf(el);
    if (seen.has(selector)) continue;
    seen.add(selector);
    elements.push({ n: elements.length + 1, role: (el.getAttribute('role') || roleFor(tag, el)), name, selector, tag });
  }
  const md = [];
  function directTextOf(el) {
    // The element's OWN text (text nodes that are its direct children) —
    // the text of a generic container with raw text (a div/span is content
    // too; walking only element children would drop it).
    let out = '';
    for (const n of el.childNodes) {
      if (n.nodeType === 3) out += n.nodeValue;
    }
    return out.replace(/\s+/g, ' ').trim();
  }
  function walk(el, depth, hiddenOK, inHidden, skipAds) {
    if (aborted || depth > 50) return;
    for (const child of el.children) {
      if (nodeCount++ > MAX_NODES) { aborted = true; return; }
      const tag = child.tagName;
      if (REMOVE.has(tag)) continue;
      // Ad widgets: filtered from the default view (the dp-page noise —
      // see inAdBox); a scope that IS an ad widget is honored (skipAds
      // false for it — a deliberate query sees what it asks for).
      if (skipAds && inAdBox(child)) continue;
      // Hidden subtrees: skipped in the unscoped view; included in the
      // scoped view, with each maximal collapsed block marked ONCE
      // (a hidden child inside a hidden block is the same block — no
      // repeated marker; visibility:hidden under an explicit
      // visibility:visible child resolves per-element, so the walk
      // marks only where the page actually hides the content).
      const hid = !visible(child);
      if (hid) {
        if (!hiddenOK) continue;
        if (!inHidden) md.push('\n\n[collapsed section]');
      }
      const h = /^H([1-6])$/.exec(tag);
      if (h) {
        const t = inlineText(child, hiddenOK).replace(/\s+/g, ' ').trim();
        if (t) md.push('\n\n' + '#'.repeat(+h[1]) + ' ' + t);
      } else if (tag === 'P') {
        const t = inlineText(child, hiddenOK).replace(/\s+/g, ' ').trim();
        if (t) md.push('\n\n' + t);
      } else if (tag === 'UL' || tag === 'OL') {
        let i = 1;
        for (const li of child.children) {
          if (li.tagName !== 'LI') continue;
          const t = inlineText(li, hiddenOK).replace(/\s+/g, ' ').trim();
          if (t) md.push((tag === 'OL' ? '\n' + (i++) + '. ' : '\n- ') + t);
        }
      } else if (tag === 'PRE') {
        const fence = String.fromCharCode(96).repeat(3);
        md.push('\n\n' + fence + '\n' + (child.textContent || '').trim() + '\n' + fence);
      } else if (tag === 'TABLE') {
        const rows = [];
        for (const tr of child.querySelectorAll('tr')) {
          const cells = Array.from(tr.children).map(td => inlineText(td, hiddenOK).replace(/\s+/g, ' ').trim());
          if (cells.length) rows.push(cells);
        }
        if (rows.length) md.push('\n\n' + rows.map(r => '| ' + r.join(' | ') + ' |').join('\n'));
      } else if (tag === 'HR') {
        md.push('\n\n---');
      } else {
        const t = directTextOf(child);
        if (t) md.push('\n\n' + t);
        walk(child, depth + 1, hiddenOK, inHidden || hid, skipAds);
      }
    }
  }
  // The injected value is a JSON string literal ("" when absent) — a valid
  // JS string as-is (NOT wrapped in a template literal — that would leave
  // the JSON's quote characters in the value).
  const sel = %s;
  // hiddenOK: a SCOPED read includes collapsed (display:none /
  // visibility:hidden) sub-containers — the content is in the DOM, just
  // hidden (the observed Amazon gap: spec tables in expander sections
  // were unreachable by every read). Unscoped reads stay visible-only
  // (a full page carries hidden A/B duplicates — including them would
  // bloat the unbounded read).
  const hiddenOK = sel !== '';
  // The guard must test sel BEFORE calling querySelector (an empty string
  // is a SELECTOR SYNTAX ERROR, not a no-match). A comma list is a UNION
  // of roots (the model writes comma lists by habit — the old
  // querySelector silently cleaned only the FIRST match): each part is
  // resolved on its own, an invalid part is rejected immediately naming
  // the part (no 5s wait, no raw SyntaxError), a root contained in
  // another root is dropped (the union must not clean a nesting twice),
  // and identical elements are deduped.
  let roots;
  if (sel) {
    roots = [];
    for (const part of sel.split(',').map(s => s.trim()).filter(s => s)) {
      let els;
      try { els = Array.from(document.querySelectorAll(part)); }
      catch (e) { return JSON.stringify({ error: 'bad selector part: ' + part + ' — a comma list unions valid CSS selector parts; this one does not parse', title: document.title, url: location.href, markdown: '', elements: elements }); }
      for (const el of els) roots.push(el);
    }
    const seen = new Set();
    roots = roots.filter(el => seen.has(el) ? false : (seen.add(el), true));
    roots = roots.filter(el => !roots.some(o => o !== el && o.contains(el)));
  } else {
    roots = [document.body];
  }
  if (roots.length === 0) return JSON.stringify({ error: 'selector not found: ' + sel, title: document.title, url: location.href, markdown: '', elements: elements });
  for (const root of roots) {
    // The ROOT'S OWN direct text: a drill-in to a heading/paragraph (the
    // element's text is a direct text node — walk() below only sees
    // ELEMENT children, so without this a read of an h1/p selector comes
    // back EMPTY). A no-op for the default root (body's text lives in
    // its element children).
    const t = directTextOf(root);
    if (t) {
      const h = /^H([1-6])$/.exec(root.tagName);
      if (h) md.push('\n\n' + '#'.repeat(+h[1]) + ' ' + t);
      else md.push('\n\n' + t);
    }
    // A scope that IS an ad widget is honored (the ad filter stays off
    // for that root — a deliberate query sees what it asks for).
    walk(root, 0, hiddenOK, false, !inAdBox(root));
  }
  const markdown = md.join('').replace(/\n{3,}/g, '\n\n').trim();
  return JSON.stringify({
    title: document.title,
    url: location.href,
    markdown,
    elements: elements,
    aborted: aborted,
    // scopeEmpty (scoped reads only): the selector matched an element
    // but the extraction came back empty — the read says so instead of
    // printing a bare content: line (the observed silent-empty scoped
    // read on an existing container).
    scopeEmpty: hiddenOK && markdown === ''
  });
})()`

// Read returns the clean page model for the tab: it settles the page
// FIRST (the mid-render fix — the content extracted is what the page
// actually delivered), then the deterministic
// markdown (confined to selector when given — the drill-in path) + the
// numbered interactive elements. The element table is remembered on the
// instance keyed by the CALLING conversation (the #N ids of the
// conversation's LATEST read are what that conversation's click/type/select
// resolve — one conversation's table never leaks into another's).
func (i *Instance) Read(ctx context.Context, convID, tabID, selector string) (*PageRead, error) {
	// A scoped read settles on ITS region (the observed Amazon gap:
	// page-level ad churn kept every read churning, so a stable region
	// read as "the page never went quiet"); an unscoped read keeps the
	// page-wide rule.
	settled, took, err := i.Settle(ctx, tabID, selector)
	if err != nil {
		return nil, err
	}
	session, err := i.SessionFor(ctx, tabID)
	if err != nil {
		return nil, err
	}
	sel, _ := json.Marshal(selector) // JSON string literal ("" when absent)
	extract := func() (PageRead, error) {
		body, err := i.evaluateString(ctx, session, fmt.Sprintf(pageCleanerJS, sel))
		if err != nil {
			return PageRead{}, err
		}
		var pr PageRead
		if err := json.Unmarshal([]byte(body), &pr); err != nil {
			return PageRead{}, fmt.Errorf("parsing the page clean: %w", err)
		}
		return pr, nil
	}
	pr, err := extract()
	if err != nil {
		return nil, err
	}
	if pr.Error != "" {
		// A FRESH SPA may still be rendering: the settle saw the chrome
		// go quiet, the content arrives async (the observed car-research
		// failure: read with "h1, h2, h3" three seconds after a navigate
		// — "selector not found" — the page rendered its content a
		// moment later, and the model paid a second call to find out).
		// Wait for the selector (bounded, the Wait contract) and re-extract
		// ONCE before reporting not-found; the error that survives says
		// what it means and what the model should do instead.
		if strings.HasPrefix(pr.Error, "selector not found:") && selector != "" {
			ok, _, werr := i.Wait(ctx, tabID, selector, 5*time.Second)
			if werr != nil {
				return nil, werr
			}
			if ok {
				if pr2, e2 := extract(); e2 == nil && pr2.Error == "" {
					pr = pr2
				}
			}
		}
		if pr.Error != "" {
			if strings.HasPrefix(pr.Error, "selector not found:") {
				return nil, fmt.Errorf("%s (waited 5s for the page to render — it still doesn't use this; read without a selector to see what IS there)", pr.Error)
			}
			return nil, fmt.Errorf("%s", pr.Error)
		}
	}
	pr.Settle = settled
	pr.Took = took
	pr.Scoped = selector != ""
	if pr.Elements == nil {
		pr.Elements = []elementRef{}
	}
	i.mu.Lock()
	table := make(map[int]elementRef, len(pr.Elements))
	for _, e := range pr.Elements {
		table[e.N] = e
	}
	i.convRead[convID] = table
	i.mu.Unlock()
	return &pr, nil
}

// FormatRead renders a read result for the model: the title/url header,
// the FULL cleaned markdown (unbounded — see the file header; the only
// notice is the partial-clean flag when the cleaner's node ceiling was
// hit), and the numbered interactive-element table.
func FormatRead(pr *PageRead) string {
	md := pr.Markdown
	els := ""
	for _, e := range pr.Elements {
		els += fmt.Sprintf("#%d %s %q <%s>\n", e.N, e.Role, e.Name, e.Tag)
	}
	out := fmt.Sprintf("title: %s\nurl: %s\n", pr.Title, pr.URL)
	// A scoped read always carries its settle note — even when settled,
	// the wording says the REGION settled (the page around it may still
	// be churning); an unscoped settled read carries none (settled is
	// the expected state — the note is for the surprises).
	if pr.Settle != SettleSettled || pr.Scoped {
		out += "(" + settleNote(pr.Settle, pr.Took, pr.Scoped) + ")\n"
	}
	if pr.Aborted {
		out += "(the clean hit its node ceiling — content may be PARTIAL; read with a selector for a subtree)\n"
	}
	out += "content:\n"
	if pr.ScopeEmpty {
		out += "(the selector matched an element, but it has no extractable text — try a broader scope, or read without a selector)\n"
	}
	out += md
	if els != "" {
		out += "\n\ninteractive elements:\n" + els
	}
	return out
}

// ElementByN resolves a "#N" id from the CALLING conversation's latest read
// (the server-side resolution of the plan's element model).
func (i *Instance) ElementByN(convID string, n int) (elementRef, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	e, ok := i.convRead[convID][n]
	return e, ok
}
