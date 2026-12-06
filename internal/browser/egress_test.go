package browser

import (
	"encoding/json"
	"testing"
)

// TestHandleNetEventEmitsEgress drives the CDP event sink directly (the
// flat client's callback — no real browser): a requestWillBeSent on a
// known tab's session is reported to the egress sink with the
// conversation resolved from the tab's ownership; non-http URLs and the
// settle counter's behavior are untouched by the report (the audit must
// not disturb the settle logic).
func TestHandleNetEventEmitsEgress(t *testing.T) {
	var got []EgressEvent
	inst := NewTestInstance(nil, 0, "", map[string]string{"c1": "tab1"})
	inst.egress = func(ev EgressEvent) { got = append(got, ev) }
	inst.mu.Lock()
	inst.sessions["tab1"] = "sess1"
	inst.mu.Unlock()

	// The http request: reported, conversation-attributed.
	inst.handleNetEvent("sess1", "Network.requestWillBeSent", json.RawMessage(`{"request":{"url":"https://api.example.com/v1","method":"GET"}}`))
	// A non-http URL (a data: URI): NOT egress.
	inst.handleNetEvent("sess1", "Network.requestWillBeSent", json.RawMessage(`{"request":{"url":"data:text/html,hi","method":"GET"}}`))
	// A session no conversation owns (a tab the user drove directly):
	// still reported — it is the user's dedicated browser — but
	// unattributed (conv "").
	inst.handleNetEvent("sess2", "Network.requestWillBeSent", json.RawMessage(`{"request":{"url":"https://other.example/","method":"POST"}}`))
	// loadingFinished: no report, but the counter still decrements
	// (the settle logic is undisturbed).
	inst.handleNetEvent("sess1", "Network.loadingFinished", json.RawMessage(`{}`))

	if len(got) != 2 {
		t.Fatalf("want 2 egress events, got %d: %+v", len(got), got)
	}
	if got[0].ConvID != "c1" || got[0].URL != "https://api.example.com/v1" || got[0].Method != "GET" {
		t.Fatalf("event 0 = %+v", got[0])
	}
	if got[1].ConvID != "" || got[1].URL != "https://other.example/" || got[1].Method != "POST" {
		t.Fatalf("event 1 = %+v", got[1])
	}
}

// TestEgressWithoutSinkIsInert: a test instance with no egress sink
// (NewTestInstance leaves it nil) runs the event path without panicking —
// the sink is optional by contract (the settle counter is the primary
// consumer).
func TestEgressWithoutSinkIsInert(t *testing.T) {
	inst := NewTestInstance(nil, 0, "", map[string]string{})
	inst.mu.Lock()
	inst.sessions["t"] = "s"
	inst.mu.Unlock()
	inst.handleNetEvent("s", "Network.requestWillBeSent", json.RawMessage(`{"request":{"url":"https://x.example/","method":"GET"}}`))
	inst.handleNetEvent("s", "Network.loadingFinished", json.RawMessage(`{}`))
}
