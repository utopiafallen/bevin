package server

import (
	"encoding/json"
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

// TestStreamKeepalive pins the chat stream's keepalive: while the turn
// waits on a stalled model (no first token — a long prefill), the stream
// must not sit silent. A silent stream looks dead to the middle boxes,
// so a reverse-proxy idle timeout drops it mid-"Thinking…" and the
// browser shows "the stream ended before the reply completed" (the reply
// then lands late via the sync pull). A keepalive comment every
// streamKeepalive (15s in production, shortened here) keeps the
// connection breathing. The interval is the package var so the test does
// not wait 15 real seconds.
func TestStreamKeepalive(t *testing.T) {
	old := streamKeepalive
	streamKeepalive = 200 * time.Millisecond
	t.Cleanup(func() { streamKeepalive = old })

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
	if err := srv.CreateSession("tok-bob", "bob", time.Hour, "test"); err != nil {
		t.Fatal(err)
	}
	prov := auth.NewInternalProvider(srv, time.Hour)

	// A model that accepts the request and NEVER answers (a stalled
	// prefill): the turn blocks in the model call, the stream has no
	// events to send — only the keepalive may write. The handler parks
	// on `stop`, not on the request context: at teardown the closer
	// (registered LAST, so it runs FIRST) closes the channel — the
	// handler returns, main.Close() completes, and the provider's
	// in-flight call errors out, which is what lets the bevin test
	// server's Close (it waits for the in-flight stream request) finish.
	stop := make(chan struct{})
	main := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-stop
	}))

	cfg := &config.ServerConfig{
		DataDir: dir,
		Auth:    config.Auth{SessionTTLSeconds: 3600},
		Models: []config.Model{{
			ID: "m1", Provider: "openai", BaseURL: main.URL + "/v1",
			APIKey: "test-key", ModelID: "gpt-4o",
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

	// Stream through a REAL server (the recorder can't stream): read the
	// body live. The client's 2s timeout bounds the read (the stalled
	// model never produces the done event); by then several keepalives
	// must have arrived.
	ts := httptest.NewServer(a)
	t.Cleanup(ts.Close)
	// Runs FIRST at teardown (see the model's comment above): let the
	// stalled model handler return so main.Close() completes and the
	// in-flight stream request can finish — that's what unblocks ts.Close.
	t.Cleanup(func() {
		close(stop)
		main.Close()
	})
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/conversations/"+convID+"/messages/stream", strings.NewReader(`{"message":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "bevin_session", Value: "tok-bob"})

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}
	body, _ := io.ReadAll(resp.Body) // returns on the client's timeout
	if !strings.Contains(string(body), ": keepalive") {
		t.Fatalf("stream stayed silent while the model stalled — no keepalive comment; got %q", string(body))
	}
}
