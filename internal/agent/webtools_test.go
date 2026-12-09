package agent

import (
	"errors"
	"strings"
	"testing"
)

// TestUnavailableHint pins the failure-wording split (the observed
// car-research failure: a DNS error on a guessed dealer domain came back
// with "If the browser window was closed, the next call relaunches it" —
// a retry of a DNS failure is a wasted call, and the hint pointed the
// model at the wrong cause). Page-level network errors (Chrome's
// net::ERR_* errorText — the browser is fine, the URL/network is not)
// must NOT carry the relaunch hint; transport failures (the browser
// actually died) must.
func TestUnavailableHint(t *testing.T) {
	pageErr := unavailable("navigate", errors.New("net::ERR_NAME_NOT_RESOLVED at https://kia.dealerfire.com"))
	if !strings.Contains(pageErr, "page/network error") {
		t.Errorf("page error must say it is a page/network error: %q", pageErr)
	}
	if strings.Contains(pageErr, "relaunches it") {
		t.Errorf("page error must not carry the relaunch hint: %q", pageErr)
	}
	if !strings.Contains(pageErr, "navigate failed") {
		t.Errorf("the command name and the underlying error must survive: %q", pageErr)
	}
	transportErr := unavailable("read", errors.New("websocket: close 1006 (abnormal closure)"))
	if !strings.Contains(transportErr, "relaunches") {
		t.Errorf("transport error must keep the relaunch hint: %q", transportErr)
	}
	if strings.Contains(transportErr, "page/network error") {
		t.Errorf("transport error must not be mislabeled a page error: %q", transportErr)
	}
}

// TestActionResultNamesTheElement pins the action-result contract (the
// observed Amazon gap: "clicked #223" said nothing about which element a
// re-matched ref resolved to — neither the model nor a human reading the
// transcript could tell): the result carries the resolved element's tag
// + accessible name, falls back to the key echo when the probe saw
// nothing (nameless element, dead probe), and the non-interactive /
// non-field notes ride the same probe.
func TestActionResultNamesTheElement(t *testing.T) {
	probed := elementProbe{tag: "button", name: "Measurements", interactive: true, ok: true}
	if got := targetPhrase("#223", probed); got != `button "Measurements"` {
		t.Errorf("targetPhrase(probed) = %q, want button \"Measurements\"", got)
	}
	if note := actionNote(probed, "click"); note != "" {
		t.Errorf("an interactive button must carry no click note: %q", note)
	}

	fallback := elementProbe{} // probe failed
	if got := targetPhrase("#223", fallback); got != "#223" {
		t.Errorf("targetPhrase(unprobed) = %q, want the key echo #223", got)
	}
	if note := actionNote(fallback, "click"); note != "" {
		t.Errorf("a failed probe must be silent: %q", note)
	}

	nameless := elementProbe{tag: "button", name: "", interactive: true, ok: true}
	if got := targetPhrase("#223", nameless); got != "#223" {
		t.Errorf("a nameless element falls back to the key echo, got %q", got)
	}

	div := elementProbe{tag: "div", name: "See Inventory", interactive: false, ok: true}
	if got := targetPhrase("See Inventory", div); got != `div "See Inventory"` {
		t.Errorf("targetPhrase(div) = %q, want div \"See Inventory\"", got)
	}
	if note := actionNote(div, "click"); !strings.Contains(note, "doesn't look interactive") {
		t.Errorf("a plain div click must carry the interactivity note: %q", note)
	}

	heading := elementProbe{tag: "h1", name: "Heading", textLike: false, ok: true}
	if note := actionNote(heading, "type"); !strings.Contains(note, "doesn't look like a text field") {
		t.Errorf("typing into a heading must carry the text-field note: %q", note)
	}

	if note := actionNote(heading, "click"); !strings.Contains(note, "doesn't look interactive") {
		t.Errorf("clicking a heading must carry the interactivity note: %q", note)
	}

	field := elementProbe{tag: "input", name: "delivery", interactive: true, textLike: true, ok: true}
	if got := targetPhrase("#11", field); got != `input "delivery"` {
		t.Errorf("targetPhrase(field) = %q, want input \"delivery\"", got)
	}
	if note := actionNote(field, "type"); note != "" {
		t.Errorf("a real text field must carry no type note: %q", note)
	}
}
