package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/auth"
	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/store"
)

// ---- The fan-out itself (no HTTP) ----

// drain reads every event left in the channel (it is never closed — the
// viewer's handler returns on the terminal and the channel is GC'd).
func drain(ch <-chan turnEvent) []string {
	var names []string
	for {
		select {
		case e := <-ch:
			names = append(names, e.name)
		default:
			return names
		}
	}
}

// TestTurnStreamerLifecycle pins the in-flight-turn fan-out contract:
// start → viewers attach (late ones get the accumulated bubble
// snapshot) → a tool call resets the bubble → the terminal reaches
// every viewer in order → after end the turn is gone (a new attach is
// refused, a new publish is a no-op).
func TestTurnStreamerLifecycle(t *testing.T) {
	ts := newTurnStreamer()
	const conv = "conv-1"

	if _, _, _, _, ok := ts.attach(conv); ok {
		t.Fatal("attach before start: ok = true, want false")
	}
	ts.start(conv)

	// The first viewer (the originating stream) sees the whole turn.
	ch1, cancel1, r, x, ok := ts.attach(conv)
	if !ok || r != "" || x != "" {
		t.Fatalf("first attach = (ok=%v, %q, %q), want (true, \"\", \"\")", ok, r, x)
	}
	defer cancel1()

	// The bubble fills with reasoning (no content yet)...
	ts.publish(conv, "message", map[string]any{"reasoning": "let me", "delta": ""})
	ts.publish(conv, "message", map[string]any{"reasoning": " think", "delta": ""})
	// ...and a late viewer attaches: its snapshot carries exactly what
	// the store does NOT have yet (the in-flight bubble).
	ch2, cancel2, r2, x2, ok2 := ts.attach(conv)
	if !ok2 || r2 != "let me think" || x2 != "" {
		t.Fatalf("late attach snapshot = (ok=%v, %q, %q), want (true, \"let me think\", \"\")", ok2, r2, x2)
	}
	defer cancel2()

	// A tool call starts a fresh bubble: the snapshot is empty again.
	ts.publish(conv, "tool", map[string]string{"name": "exec"})
	if _, _, r3, x3, _ := ts.attach(conv); r3 != "" || x3 != "" {
		t.Fatalf("snapshot after tool = (%q, %q), want empty (a fresh bubble)", r3, x3)
	}

	// Content for the fresh bubble, then the turn ends.
	ts.publish(conv, "message", map[string]any{"delta": "hello"})
	ts.end(conv, "done", map[string]any{"conversation_id": conv})

	if got := drain(ch1); !strings.EqualFold(strings.Join(got, ","), "message,message,tool,message,done") {
		t.Fatalf("viewer 1 events = %v, want [message message tool message done]", got)
	}
	if got := drain(ch2); !strings.EqualFold(strings.Join(got, ","), "tool,message,done") {
		t.Fatalf("viewer 2 events = %v, want [tool message done] (it attached after the reasoning)", got)
	}

	// The turn is gone: attach refused, publish a no-op.
	if _, _, _, _, ok := ts.attach(conv); ok {
		t.Fatal("attach after end: ok = true, want false")
	}
	ts.publish(conv, "message", map[string]any{"delta": "x"}) // must not panic
}

// TestTurnStreamerPreempt pins the degenerate same-conversation race
// (two racing tabs): a second start() for a conversation that already
// has an in-flight turn PREEMPTS it — the old viewers get a terminal
// (their stream must end, never hang), and the old entry is dead
// (post-preempt events never reach the old viewers).
func TestTurnStreamerPreempt(t *testing.T) {
	ts := newTurnStreamer()
	const conv = "conv-1"

	ts.start(conv)
	ch, cancel, _, _, ok := ts.attach(conv)
	if !ok {
		t.Fatal("attach: ok = false")
	}
	defer cancel()

	ts.start(conv) // the racing send preempts

	e, more := <-ch, true
	if !more || e.name != "error" {
		t.Fatalf("preempted viewer first event = (%v, %v), want (error, true)", e.name, more)
	}

	// The old entry is dead: a post-preempt publish does not reach the
	// old viewer (it has no more events — its handler returned on the
	// terminal).
	ts.publish(conv, "message", map[string]any{"delta": "x"})
	select {
	case e2 := <-ch:
		t.Fatalf("old viewer got a post-preempt event: %q (the old entry is not dead)", e2.name)
	default:
	}
	ts.end(conv, "done", nil)
}

// TestTurnStreamerDropOldest pins the slow-viewer discipline: an
// un-drained viewer's buffer fills and drops the OLDEST event (the
// viewer must never stall the turn), while the terminal (done) always
// lands — it is the last thing enqueued, so the drop-oldest policy
// keeps it.
func TestTurnStreamerDropOldest(t *testing.T) {
	ts := newTurnStreamer()
	const conv = "conv-1"

	ts.start(conv)
	ch, cancel, _, _, _ := ts.attach(conv)
	defer cancel()

	for i := 0; i < 40; i++ {
		ts.publish(conv, "message", map[string]any{"delta": "x"})
	}
	ts.end(conv, "done", map[string]any{})

	got := drain(ch)
	if len(got) != turnStreamBuf {
		t.Fatalf("buffered events = %d, want %d (the buffer's capacity — the rest were dropped oldest-first)", len(got), turnStreamBuf)
	}
	if got[len(got)-1] != "done" {
		t.Fatalf("last buffered event = %q, want done (the terminal must always land)", got[len(got)-1])
	}
}

// ---- The re-attach endpoint (full server) ----

// TestAttachTurnStream is the bug's scenario end-to-end: a turn is in
// flight (the model is still reasoning), the viewer that started it is
// gone (its POST stream aborted), and a NEW viewer opens GET /stream —
// it must get the SNAPSHOT (the in-flight bubble the store does not
// have yet) and then the live events through the done. Before the
// turn and after the done the endpoint is a 409 (no in-flight turn),
// and a foreign conversation is a 404 (ownership).
func TestAttachTurnStream(t *testing.T) {
	dir := t.TempDir()
	srv, err := store.OpenServer(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	if _, err := srv.CreateUser("admin", "Admin", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.CreateUser("bob", "Bob", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.CreateUser("alice", "Alice", "user"); err != nil {
		t.Fatal(err)
	}
	if err := srv.CreateSession("tok-bob", "bob", time.Hour, "test"); err != nil {
		t.Fatal(err)
	}
	if err := srv.CreateSession("tok-alice", "alice", time.Hour, "test"); err != nil {
		t.Fatal(err)
	}
	prov := auth.NewInternalProvider(srv, time.Hour)

	// A model that reasons (r0), then PARKS until released (the turn is
	// in flight for the whole of the test's middle act), then finishes
	// (r1 + content + stop). The park is the determinism: the attach
	// always lands mid-turn, with r0 — and only r0 — in the bubble.
	ready := make(chan struct{})
	release := make(chan struct{})
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		emit := func(data string) {
			fmt.Fprint(w, "data: "+data+"\n\n")
			fl.Flush()
		}
		emit(`{"choices":[{"index":0,"delta":{"reasoning_content":"r0 "}}]}`)
		close(ready)
		<-release
		emit(`{"choices":[{"index":0,"delta":{"reasoning_content":"r1 "}}]}`)
		emit(`{"choices":[{"index":0,"delta":{"content":"hello world"},"finish_reason":"stop"}]}`)
		emit("[DONE]")
	}))
	t.Cleanup(model.Close)

	cfg := &config.ServerConfig{
		DataDir: dir,
		Auth:    config.Auth{SessionTTLSeconds: 3600},
		Models: []config.Model{{
			ID: "m1", Provider: "openai", BaseURL: model.URL + "/v1",
			APIKey: strings.Repeat("k", 1), ModelID: "gpt-4o",
			MaxContext: 128000, Slots: 1, Enabled: true,
		}},
	}
	ag, err := newAgentForTest(cfg, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ag.Close)

	a := &App{cfg: cfg, prov: prov, ag: ag, srv: srv, ttl: time.Hour, dataDir: dir}
	a.routes()

	// A conversation to stream into (bob — the chat gate rejects admins).
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodPost, "/api/conversations", "tok-bob", map[string]string{"title": "t"}))
	if w.Code != http.StatusOK {
		t.Fatalf("create code = %d body=%s", w.Code, w.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	convID := created["id"].(string)

	ts := httptest.NewServer(a)
	t.Cleanup(ts.Close)
	client := &http.Client{Timeout: 15 * time.Second}
	streamReq := func(method, target, token string) (*http.Response, error) {
		req, err := http.NewRequest(method, ts.URL+target, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(&http.Cookie{Name: "bevin_session", Value: token})
		return client.Do(req)
	}

	// The no-turn state: the attach is a 409 for the user who owns the
	// conversation (no in-flight turn yet)...
	r0, err := streamReq(http.MethodGet, "/api/conversations/"+convID+"/stream", "tok-bob")
	if err != nil {
		t.Fatal(err)
	}
	if r0.StatusCode != http.StatusConflict {
		t.Fatalf("attach before the turn: status = %d, want 409", r0.StatusCode)
	}
	r0.Body.Close()
	// ...and a foreign conversation is a 404 (the store is per-user —
	// bob's conversation is invisible to alice).
	rx, err := streamReq(http.MethodGet, "/api/conversations/"+convID+"/stream", "tok-alice")
	if err != nil {
		t.Fatal(err)
	}
	if rx.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-user attach: status = %d, want 404", rx.StatusCode)
	}
	rx.Body.Close()

	// The originating viewer starts the turn and LEAVES (its request
	// aborts — the turn keeps running server-side).
	post, err := http.NewRequest(http.MethodPost, ts.URL+"/api/conversations/"+convID+"/messages/stream", strings.NewReader(`{"message":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	post.AddCookie(&http.Cookie{Name: "bevin_session", Value: "tok-bob"})
	postCtx, postCancel := context.WithCancel(context.Background())
	post = post.WithContext(postCtx)
	postResp, err := client.Do(post)
	if err != nil {
		// The viewer's request died before its headers (it left fast) —
		// the scenario under test; the attach below proves the server is
		// fine.
		t.Logf("POST request aborted before headers (the scenario): %v", err)
		postResp = nil
	}
	postCancel() // the viewer navigates away mid-turn (the bug's trigger)

	// Wait for the model to have emitted r0 (the turn is in flight, the
	// bubble has exactly r0)...
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the model never started reasoning")
	}
	time.Sleep(200 * time.Millisecond) // the chunk's propagation: model → agent → emit → fan-out

	// The RETURNING viewer re-attaches: 200 + the snapshot (the
	// in-flight bubble — r0, the reasoning the store does not have
	// yet) + the live events from here on.
	ra, err := streamReq(http.MethodGet, "/api/conversations/"+convID+"/stream", "tok-bob")
	if err != nil {
		t.Fatal(err)
	}
	defer ra.Body.Close()
	if ra.StatusCode != http.StatusOK {
		t.Fatalf("mid-turn attach: status = %d, want 200", ra.StatusCode)
	}
	if ct := ra.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}
	// Let the turn finish (release the model), then read the attach's
	// whole body: snapshot → the live r1 + content → done.
	close(release)
	body, err := io.ReadAll(ra.Body)
	if err != nil {
		t.Fatal(err)
	}
	s := string(body)
	if !strings.Contains(s, "event: snapshot") {
		t.Fatalf("attach body has no snapshot event:\n%s", s)
	}
	var snap map[string]any
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"reasoning"`) {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &snap); err == nil {
				break
			}
		}
	}
	if snap == nil || !strings.Contains(snap["reasoning"].(string), "r0") {
		t.Fatalf("snapshot reasoning = %v, want to carry the in-flight bubble (r0)", snap)
	}
	if strings.Contains(snap["reasoning"].(string), "r1") {
		t.Fatalf("snapshot reasoning = %q, must NOT carry r1 (it streamed after the attach — it belongs to the live events)", snap["reasoning"])
	}
	// The live events after the snapshot: r1 + the content + the
	// terminal (the re-attached view is a live view, not a dead one).
	if !strings.Contains(s, "r1") || !strings.Contains(s, "hello world") {
		t.Fatalf("attach body missed the post-attach live events:\n%s", s)
	}
	if !strings.Contains(s, "event: done") {
		t.Fatalf("attach body has no done terminal (the re-attached stream never ends):\n%s", s)
	}

	// After the turn: the attach is a 409 again (the turn is over —
	// the persisted history is the whole story). Poll: the turn's
	// finalization (persist + done) takes a moment.
	if postResp != nil {
		postResp.Body.Close()
	}
	var rb *http.Response
	for i := 0; i < 40; i++ {
		var err error
		rb, err = streamReq(http.MethodGet, "/api/conversations/"+convID+"/stream", "tok-bob")
		if err != nil {
			t.Fatal(err)
		}
		if rb.StatusCode == http.StatusConflict {
			break
		}
		rb.Body.Close()
		time.Sleep(50 * time.Millisecond)
	}
	rb.Body.Close()
	if rb.StatusCode != http.StatusConflict {
		t.Fatalf("attach after the turn: status = %d, want 409 (the turn never ended?)", rb.StatusCode)
	}
}
