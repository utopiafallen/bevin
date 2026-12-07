package browser

// task_test.go — the task-shaped commands' DECISION logic (pure) + the
// two observed-failure fixes end-to-end against a SCRIPTED CDP endpoint
// (a fake page the test controls): collect on a non-scrollable page
// returns the first pass's items (stop: bottom) instead of failing, and
// fill reads each field back (a mismatch is a failed field, a gone or
// non-text control is reported as unverified, never silent).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"nhooyr.io/websocket"
	"strings"
	"sync"
	"testing"
)

// TestFillVerify — fill's read-back decision (pure): the typed text is
// verified when the field's value — or, for a select, the selected
// option's visible text — equals it; a different value is a MISMATCH
// (a failed field — a known-incomplete form is never submitted); a
// read-back that is impossible (gone / not a text control) is
// UNVERIFIED, not a failure.
func TestFillVerify(t *testing.T) {
	cases := []struct {
		name       string
		typed      string
		readBack   string
		readBackTx string
		ok         bool
		want       string
	}{
		{"exact value", "Delaware", "Delaware", "", true, fillVerified},
		{"select by option text", "Delaware", "DE", "Delaware", true, fillVerified},
		{"select by value", "DE", "DE", "Delaware", true, fillVerified},
		{"empty field", "Delaware", "", "", true, fillMismatch},
		{"partial value", "Delaware", "Del", "", true, fillMismatch},
		{"element gone", "Delaware", "", "", false, fillUnverified},
		{"unreadable control", "x", "", "", false, fillUnverified},
		{"empty into empty", "", "", "", true, fillVerified},
	}
	for _, tc := range cases {
		status, detail := fillVerify(tc.typed, tc.readBack, tc.readBackTx, tc.ok)
		if status != tc.want {
			t.Errorf("%s: status = %q, want %q", tc.name, status, tc.want)
		}
		if status == fillMismatch && detail != tc.readBack {
			t.Errorf("%s: mismatch detail = %q, want the read-back %q", tc.name, detail, tc.readBack)
		}
		if status == fillMismatch && tc.readBack == "" && detail != "" {
			t.Errorf("%s: mismatch detail must be the (empty) read-back, got %q", tc.name, detail)
		}
	}
	// The mismatch wording quotes BOTH sides (the model fixes the field
	// from the report — neither side may be missing).
	if s := fmt.Sprintf("%q %q", shortFieldText("Delaware"), shortFieldText("")); !strings.Contains(s, `"Delaware"`) || !strings.Contains(s, `""`) {
		t.Errorf("the report's quoting lost a side: %s", s)
	}
	if got := shortFieldText(strings.Repeat("a", 80)); len([]rune(got)) != 61 {
		t.Errorf("shortFieldText(80 runes) = %d runes, want 61 (60 + ellipsis)", len([]rune(got)))
	}
}

// TestCollectStopOnScrollErr — inside the collect loop, the ONLY scroll
// error that is a stop condition (not a failure) is "nothing
// scrollable": the page fits the viewport, so the pass that just
// extracted saw everything. Any other scroll error stands (it is the
// connection or the tab).
func TestCollectStopOnScrollErr(t *testing.T) {
	if stop, ok := collectStopOnScrollErr(ErrNothingScrollable); !ok || stop != "bottom" {
		t.Errorf("sentinel: got (%q, %v), want (bottom, true)", stop, ok)
	}
	// Wrapped (the Scroll path formats errors as it returns them):
	// errors.Is must still find it.
	wrapped := fmt.Errorf("scroll: %w", ErrNothingScrollable)
	if stop, ok := collectStopOnScrollErr(wrapped); !ok || stop != "bottom" {
		t.Errorf("wrapped sentinel: got (%q, %v), want (bottom, true)", stop, ok)
	}
	if _, ok := collectStopOnScrollErr(errors.New("the tab is gone")); ok {
		t.Error("a real scroll error must not be a stop condition")
	}
}

// scriptedCDP: a CDP endpoint that answers Runtime.evaluate from an
// ORDERED script (first expression-substring match wins — the page
// "reads" exactly what the test says it holds) and gives the Instance
// plumbing everything else it needs (attach → a session id, the rest →
// {}). Unlike fakeCDP it emits NO per-response events: the settle
// counter stays at 0 (a quiet page), and every page read is the
// test's to control. It RECORDS every method it receives (dispatch
// events carry their key) so a test can assert which protocol path ran.
func scriptedCDP(t *testing.T, script [][2]string) (*httptest.Server, *[]string) {
	t.Helper()
	var calls []string
	var mu sync.Mutex
	record := func(s string) {
		mu.Lock()
		calls = append(calls, s)
		mu.Unlock()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")
		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID     int            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(data, &req); err != nil {
				t.Errorf("decode request: %v", err)
				return
			}
			rec := req.Method
			if k, ok := req.Params["key"].(string); ok {
				rec += "=" + k
			}
			record(rec)
			var resp string
			switch req.Method {
			case "Target.attachToTarget":
				resp = fmt.Sprintf(`{"id":%d,"result":{"sessionId":"SESSX"}}`, req.ID)
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				matched := false
				for _, kv := range script {
					if strings.Contains(expr, kv[0]) {
						v, _ := json.Marshal(kv[1])
						resp = fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"string","value":%s}}}`, req.ID, string(v))
						matched = true
						break
					}
				}
				if !matched {
					resp = fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"string","value":"{}"}}}`, req.ID)
				}
			default:
				resp = fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)
			}
			if err := c.Write(r.Context(), websocket.MessageText, []byte(resp)); err != nil {
				return
			}
		}
	}))
	return srv, &calls
}

// newScriptedInstance is an Instance over the scripted endpoint with one
// tab ("tab1") — the Instance plumbing (NewTestInstance) is real; only
// the page is fake.
func newScriptedInstance(t *testing.T, script [][2]string) (*Instance, *httptest.Server) {
	t.Helper()
	srv, _ := scriptedCDP(t, script)
	c, err := Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/")
	if err != nil {
		srv.Close()
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return NewTestInstance(c, 0, t.TempDir(), map[string]string{}), srv
}

// The settle probe reads a page that has been quiet since t=0 (the
// 100000 ms delta beats the 300 ms quiet window; the scripted endpoint
// emits no network events, so the counter is 0) — every settle settles
// on its first poll.
var settleScript = [][2]string{{`__bevinSettle`, `{"t":0,"now":100000}`}}

// TestCollectOnNonScrollablePage — the observed failure, end-to-end: a
// SHORT page (the items all visible, nothing scrollable — neither the
// document nor an inner container) used to fail collect with "nothing
// scrollable (the page fits the viewport)", discarding the first pass's
// items. Now the page state is a stop condition: the report carries the
// items and says "bottom reached — the complete list".
func TestCollectOnNonScrollablePage(t *testing.T) {
	script := append(append([][2]string{}, settleScript...),
		[2]string{`inBoilerplate`, `{"items":[{"n":1,"text":"one","full":"one","url":""},{"n":2,"text":"two","full":"two","url":""}],"dups":0}`},
		[2]string{`scrollHeight > de.clientHeight`, `{"error":"nothing scrollable (the page fits the viewport)"}`},
	)
	inst, srv := newScriptedInstance(t, script)
	defer srv.Close()

	rep, err := inst.Collect(context.Background(), "tab1", ".item")
	if err != nil {
		t.Fatalf("Collect on a non-scrollable page: %v — the first pass's items must be returned, not discarded", err)
	}
	if len(rep.Items) != 2 {
		t.Fatalf("items = %d, want the 2 the first pass extracted", len(rep.Items))
	}
	if rep.Stop != "bottom" {
		t.Errorf("stop = %q, want bottom (the page fits the viewport — the complete list)", rep.Stop)
	}
	if !strings.Contains(FormatCollect(rep), "bottom reached") {
		t.Errorf("the report must say the list is complete: %s", FormatCollect(rep))
	}
}

// TestFillVerifiesFieldValues — the observed fill loss, end-to-end:
// "filled 3 field(s)" meant the TypeAt CDP calls went out, not that the
// page holds the text. Now each field is read back after a settle (a
// framework that REJECTS the value re-renders the DOM — a mutation only
// a settled read catches), and the report says what the fields actually
// hold: a mismatch is a failed field (submit NOT clicked), a gone or
// non-text control is reported as unverified (never silent).
func TestFillVerifiesFieldValues(t *testing.T) {
	run := func(t *testing.T, readBack string) (out string) {
		script := append(append(append([][2]string{}, settleScript...),
			[2]string{`scrollIntoView({ block: "center" })`, `{"x":10,"y":20}`},
		), [2]string{`gone: true`, readBack})
		inst, srv := newScriptedInstance(t, script)
		defer srv.Close()
		out, err := inst.Fill(context.Background(), "c1", "tab1", map[string]string{"d11": "Delaware"}, "")
		if err != nil {
			t.Fatalf("Fill: %v", err)
		}
		return out
	}
	t.Run("verified", func(t *testing.T) {
		if out := run(t, `{"value":"Delaware"}`); out != "filled 1 field(s)" {
			t.Errorf("verified report = %q, want the plain wording (the verified case must not change)", out)
		}
	})
	t.Run("select by option text", func(t *testing.T) {
		if out := run(t, `{"value":"DE","text":"Delaware"}`); out != "filled 1 field(s)" {
			t.Errorf("select-by-text report = %q, want verified (typing the option's text DID land)", out)
		}
	})
	t.Run("mismatch", func(t *testing.T) {
		want := "filled 0 of 1 field(s); failed: d11: the text did not land (expected \"Delaware\", the field holds \"\") — submit NOT clicked (fix the field, then retry with submit)."
		if out := run(t, `{"value":""}`); out != want {
			t.Errorf("mismatch report =\n%s\nwant\n%s", out, want)
		}
	})
	t.Run("gone", func(t *testing.T) {
		out := run(t, `{"gone":true}`)
		if !strings.HasPrefix(out, "filled 1 field(s)") || !strings.Contains(out, "1 not read back: d11") {
			t.Errorf("gone report = %q, want the filled wording + the unverified note naming d11", out)
		}
	})
}

// TestTypeAtSpecialInputs — the observed time-input gap at the protocol
// level: the date/time family edits through segment editors that reject
// synthetic text insertion (Input.insertText "succeeds", the field keeps
// ""). TypeAt must set the value DIRECTLY when its click focused one of
// those (the page's answer comes from the focused element), fall through
// to insertText for everything else, and FAIL — not report "typed N
// characters" — when the editor rejects the value.
func TestTypeAtSpecialInputs(t *testing.T) {
	run := func(t *testing.T, specialResp, text string) (calls []string, err error) {
		script := [][2]string{{`__bevinSpecial`, specialResp}}
		srv, callsp := scriptedCDP(t, script)
		defer srv.Close()
		c, err := Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/")
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		t.Cleanup(func() { c.Close() })
		inst := NewTestInstance(c, 0, t.TempDir(), map[string]string{})
		err = inst.TypeAt(context.Background(), "SESSX", 10, 20, text)
		return *callsp, err
	}
	has := func(calls []string, m string) bool {
		for _, c := range calls {
			if c == m {
				return true
			}
		}
		return false
	}
	t.Run("special input accepted — no text insertion", func(t *testing.T) {
		calls, err := run(t, `{"special":true,"value":"19:00","type":"time"}`, "19:00")
		if err != nil {
			t.Fatalf("TypeAt: %v", err)
		}
		if has(calls, "Input.insertText") {
			t.Error("Input.insertText ran on a special input — the value must be set directly (insertion does not land)")
		}
	})
	t.Run("special input accepted with submit — enter sent", func(t *testing.T) {
		calls, err := run(t, `{"special":true,"value":"19:00","type":"time"}`, "19:00\n")
		if err != nil {
			t.Fatalf("TypeAt: %v", err)
		}
		if !has(calls, "Input.dispatchKeyEvent=Enter") {
			t.Error("the trailing newline (the submit contract) must send a real Enter after the value is set")
		}
	})
	t.Run("not special — the text-insertion path stands", func(t *testing.T) {
		calls, err := run(t, `{"special":false}`, "hello")
		if err != nil {
			t.Fatalf("TypeAt: %v", err)
		}
		if !has(calls, "Input.insertText") {
			t.Error("a normal input must still take the text-insertion path")
		}
	})
	t.Run("rejected value — a failure, not 'typed N characters'", func(t *testing.T) {
		_, err := run(t, `{"special":true,"value":"","type":"time"}`, "9am")
		if err == nil {
			t.Fatal("TypeAt on a rejected value succeeded — the field silently holds nothing")
		}
		if !strings.Contains(err.Error(), "time") || !strings.Contains(err.Error(), "9am") {
			t.Errorf("the error must name the type and the rejected value: %v", err)
		}
	})
}
