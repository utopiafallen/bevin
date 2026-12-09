package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// The settle parameters (named constants — the harness's stability model,
// not a per-deployment dial). The READY INDICATOR is page-derived, not
// time-derived: a page is stable when nothing is in flight (the
// Network-domain counter) AND no DOM mutation has landed for the quiet
// window. The two ABANDON conditions replace the old 5s-from-start hard
// cap (removed — it cut off pages still mid-load, which is why
// 17 of 21 reads in the first research session were partial snapshots):
// neither fires while the page is still progressing.
//
//	settleStallQuiet: the DOM has been completely quiet this long while
//		the network is still busy (a stalled/slow request, an
//		SSE/WebSocket) — the content is what it's going to be; waiting
//		longer cannot render more of it.
//	settleChurnCap: the absolute backstop, only reachable by a page that
//		NEVER stops mutating (live dashboards, rotating ad creatives) —
//		it reports a snapshot and says so.
const (
	settleQuiet      = 300 * time.Millisecond
	settleStallQuiet = 10 * time.Second
	settleChurnCap   = 15 * time.Second
	settlePoll       = 100 * time.Millisecond
)

// SettleState is the outcome of a settle wait. Three final states, three
// wordings — the tool never leaves the model guessing what it got:
//
//	SettleSettled the ready indicator fired (network idle + DOM quiet) —
//	 the content is what the page delivered;
//	SettleStalled the DOM is stable but the network is still busy — the
//	 content is what it's going to be (more may only arrive
//	 on interaction);
//	SettleChurning the page never went quiet — the content is a
//	 SNAPSHOT; a later read may differ.
type SettleState int

const (
	SettleWaiting SettleState = iota // keep waiting (not a final state)
	SettleSettled
	SettleStalled
	SettleChurning
)

// settleProbeJS builds the mutation probe for one settle wait. It
// installs the observer ONCE PER DOCUMENT (a fresh document has no
// window.__bevinSettle and reinstalls it — no document-identity
// plumbing needed) and reports {t: the last mutation's performance.now,
// st: the last mutation INSIDE the scope element (null when no scope,
// or the scope is not in the DOM), now: the current performance.now}.
// The window global carries INSTRUMENTATION ONLY (timestamps) — never
// page content (the stateless boundary). The observer watches
// childList + characterData (true content): attribute-only churn (class
// toggles, style updates) deliberately does NOT restart the quiet window
// — attribute animation would keep a settling page unsettled forever.
//
// scopeSel ("" = page-wide, the read/readItems/collect/scroll
// contract) is the SELECTOR of a scoped read: the region it settles on.
// The observed Amazon gap: constant page-level ad churn kept every read
// churning for the full cap, so a stable buybox region read as "the
// page never went quiet" — a scoped read settles on ITS region going
// quiet (the network counter stays page-wide: a stalled request stalls
// the region as much as the page). The scope element is re-resolved
// when the selector changes and refreshed when a re-render replaces it
// (a detached node would otherwise go quiet forever).
// %s = the scope selector (a JSON string literal, "" when absent).
func settleProbeJS(scopeSel string) string {
	sel, _ := json.Marshal(scopeSel)
	return fmt.Sprintf(`(() => {
  const sel = %s;
  if (!window.__bevinSettle) {
    window.__bevinSettle = { t: performance.now(), sel: null, el: null, st: null };
    new MutationObserver((recs) => {
      const s = window.__bevinSettle;
      s.t = performance.now();
      if (s.el) {
        for (const r of recs) {
          if (r.target === s.el || s.el.contains(r.target)) { s.st = performance.now(); break; }
        }
      }
    }).observe(
      document.documentElement,
      { subtree: true, childList: true, characterData: true }
    );
  }
  const s = window.__bevinSettle;
  if (s.sel !== sel) {
    s.sel = sel;
    s.el = null;
    if (sel !== "") { try { s.el = document.querySelector(sel); } catch (e) {} }
    s.st = s.el ? s.t : null;
  } else if (s.sel && s.el && !s.el.isConnected) {
    try { s.el = document.querySelector(s.sel); } catch (e) { s.el = null; }
    s.st = s.el ? s.t : null;
  }
  return JSON.stringify({ t: s.t, st: s.st, now: performance.now() });
})()`, sel)
}

// netCounter is one session's in-flight request count (CDP Network
// events: requestWillBeSent +1, loadingFinished/loadingFailed -1 — each
// start gets exactly one end; a request that never ends keeps its slot
// until the tab closes, which bounds the damage to the settle cap).
type netCounter struct {
	mu sync.Mutex
	in int
}

func (n *netCounter) inc() {
	n.mu.Lock()
	n.in++
	n.mu.Unlock()
}

func (n *netCounter) dec() {
	n.mu.Lock()
	if n.in > 0 {
		n.in--
	}
	n.mu.Unlock()
}

func (n *netCounter) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.in
}

// netCounterFor returns the session's counter, creating it on first use.
func (i *Instance) netCounterFor(session string) *netCounter {
	i.mu.Lock()
	defer i.mu.Unlock()
	c, ok := i.netState[session]
	if !ok {
		c = &netCounter{}
		i.netState[session] = c
	}
	return c
}

// EgressEvent is one OBSERVED outbound request from the user's dedicated
// browser (the audit trail's browser lane): the CDP
// Network.requestWillBeSent event, as this package's flat CDP client
// already reads it (the settle counter is the same stream's first
// consumer; the egress sink is the second — the AUDIT spec's "the CDP
// pump is already consuming requestWillBeSent" seam).
type EgressEvent struct {
	// ConvID is the conversation that owns the working tab the request
	// came from ("" when the tab is no working tab of any conversation —
	// a tab the user drove directly, or a test tab).
	ConvID string
	URL    string
	Method string
}

// handleNetEvent is the instance's CDP event sink (the flat client's
// first event consumer — see the cdp.go note): it routes the
// Network-domain events to the per-session counters. Events for unknown
// sessions (a tab closed mid-flight) and browser-level events are
// dropped.
func (i *Instance) handleNetEvent(sessionID, method string, params json.RawMessage) {
	// The screencast frame (the browser-flow relay, flow.go): routed
	// BEFORE the session gate — it carries its own session id and the
	// active cast decides. Non-blocking by contract (the read loop must
	// never block or issue a CDP Call from the sink).
	if method == "Page.screencastFrame" {
		i.castRoute(params)
		return
	}
	if sessionID == "" {
		return
	}
	// The egress report (the audit trail's browser lane): BEFORE the
	// counter gate — a session may have requests before any counter
	// exists for it (the counter is created on the first settle), and
	// the trail must not depend on the settle machinery.
	if method == "Network.requestWillBeSent" {
		i.emitEgress(sessionID, params)
	}
	i.mu.Lock()
	c, ok := i.netState[sessionID]
	i.mu.Unlock()
	if !ok {
		return
	}
	switch method {
	case "Network.requestWillBeSent":
		c.inc()
	case "Network.loadingFinished", "Network.loadingFailed":
		c.dec()
	}
}

// emitEgress reports one observed request to the egress sink (the audit
// trail's browser lane). Only http(s) requests are reported (data: URIs,
// chrome: pages, and devtools traffic are not egress); parse failures are
// silent (the audit must never disturb the settle logic). The sink runs
// on the CDP read loop — it must stay fast (the lane's append is a single
// local insert, best-effort by contract).
func (i *Instance) emitEgress(sessionID string, params json.RawMessage) {
	i.mu.Lock()
	sink := i.egress
	conv := i.convForSessionLocked(sessionID)
	i.mu.Unlock()
	if sink == nil {
		return
	}
	var p struct {
		Request struct {
			URL    string `json:"url"`
			Method string `json:"method"`
		} `json:"request"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	u := p.Request.URL
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return
	}
	sink(EgressEvent{ConvID: conv, URL: u, Method: p.Request.Method})
}

// convForSessionLocked resolves a CDP session id to the conversation that
// owns the tab behind it ("" when none — see EgressEvent.ConvID). Callers
// hold i.mu (sessions: target → session; convTab: conversation → working
// target; a tab is at most one conversation's working tab).
func (i *Instance) convForSessionLocked(sessionID string) string {
	for target, sess := range i.sessions {
		if sess != sessionID {
			continue
		}
		for conv, tab := range i.convTab {
			if tab == target {
				return conv
			}
		}
		return ""
	}
	return ""
}

// settleDecision is the pure ready-indicator rule (unit-tested): stable
// when nothing is in flight AND the last DOM mutation is at least quietMs
// old in PAGE time (now and lastMut are both performance.now readings —
// no cross-clock comparison).
func settleDecision(now, lastMut, quietMs float64, inFlight int) bool {
	return inFlight == 0 && (now-lastMut) >= quietMs
}

// settleOutcome decides one poll of the settle wait (a pure function of the
// polled values — unit-tested without a browser). The ready indicator
// first, then the two abandonment conditions. now/lastMut are PAGE time
// (ms, from the injected observer); inFlight is the session's in-flight
// request count; elapsed is wall time since the wait began. The order
// matters: a stalled page (quiet DOM, busy network) past the churn cap is
// reported as content-stable — that is the truer claim than "snapshot".
func settleOutcome(now, lastMut float64, inFlight int, elapsed time.Duration) SettleState {
	if settleDecision(now, lastMut, float64(settleQuiet.Milliseconds()), inFlight) {
		return SettleSettled
	}
	if inFlight > 0 && now-lastMut >= float64(settleStallQuiet.Milliseconds()) {
		return SettleStalled
	}
	if elapsed >= settleChurnCap {
		return SettleChurning
	}
	return SettleWaiting
}

// Settle waits for the tab's page to be ready (the ready indicator — see
// the settle* constants; a page that is still progressing is never cut
// off mid-load). It installs the mutation observer (once per document)
// and polls the probe + the Network counter. Returns (state, took); an
// abandoned wait is a STATE, not an error (a churning or stalled page is
// a condition the report speaks to, not a failure).
//
// scope ("" = page-wide): the selector of a SCOPED read — the ready
// indicator is measured on mutations inside that region, not the whole
// document (see settleProbeJS; the observed Amazon gap: page-level ad
// churn kept every read churning, so a stable region read as unsettled).
// A scope that is not in the DOM falls back to the page-wide rule.
func (i *Instance) Settle(ctx context.Context, tabID, scope string) (SettleState, time.Duration, error) {
	session, err := i.SessionFor(ctx, tabID)
	if err != nil {
		return SettleWaiting, 0, err
	}
	c := i.netCounterFor(session)
	start := time.Now()
	probe := settleProbeJS(scope)
	for {
		body, err := i.evaluateString(ctx, session, probe)
		if err != nil {
			return SettleWaiting, time.Since(start), err
		}
		var p struct {
			T   float64  `json:"t"`
			St  *float64 `json:"st"` // the scope's last mutation (null = no scope / scope not in the DOM)
			Now float64  `json:"now"`
		}
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			return SettleWaiting, time.Since(start), fmt.Errorf("parsing the settle probe: %w", err)
		}
		var out SettleState
		if scope == "" || p.St == nil {
			out = settleOutcome(p.Now, p.T, c.count(), time.Since(start))
		} else {
			out = settleOutcomeScoped(p.Now, *p.St, p.T, c.count(), time.Since(start))
		}
		if out != SettleWaiting {
			return out, time.Since(start), nil
		}
		select {
		case <-ctx.Done():
			return SettleWaiting, time.Since(start), ctx.Err()
		case <-time.After(settlePoll):
		}
	}
}

// settleOutcomeScoped is the ready-indicator rule for a SCOPED read (a
// selector was given): the QUIET WINDOW is measured on mutations inside
// the scope element (region), not the whole document — the observed
// Amazon gap: constant page-level ad churn kept every read churning, so
// a stable buybox region read as "the page never went quiet". The
// network counter stays page-wide (a stalled request stalls the region
// as much as the page). The order mirrors settleOutcome: the ready
// indicator first, then the two abandonment conditions.
func settleOutcomeScoped(now, region, pageMut float64, inFlight int, elapsed time.Duration) SettleState {
	if inFlight == 0 && now-region >= float64(settleQuiet.Milliseconds()) {
		return SettleSettled
	}
	if inFlight > 0 && now-region >= float64(settleStallQuiet.Milliseconds()) {
		return SettleStalled
	}
	if elapsed >= settleChurnCap {
		return SettleChurning
	}
	return SettleWaiting
}

// settleNote is the settle state's wording for the read/item/scroll
// reports (shared by FormatRead, BoundItems, and ScrollReport) — three
// states, three wordings, and the settled state says only how long it
// took. scoped (a selector read) wordings say the REGION settled — the
// page around it may still be moving, and the report says so instead
// of claiming a page-wide settle that did not happen.
func settleNote(state SettleState, took time.Duration, scoped bool) string {
	switch state {
	case SettleSettled:
		if scoped {
			return fmt.Sprintf("region settled in %s; page-level churn ignored", took.Round(time.Millisecond))
		}
		return fmt.Sprintf("settled in %s", took.Round(time.Millisecond))
	case SettleStalled:
		if scoped {
			return "the region stopped changing but the page's network is still busy — treat the content as complete unless it loads more on interaction"
		}
		return "content stopped changing but the page's network is still busy — treat the content as complete unless it loads more on interaction"
	default: // SettleChurning (and SettleWaiting, defensive)
		if scoped {
			return "the region never went quiet — content is a snapshot; a later read may differ"
		}
		return "the page never went quiet — content is a snapshot; a later read may differ"
	}
}
