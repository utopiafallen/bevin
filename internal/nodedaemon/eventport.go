// eventport.go — the node's loopback event port: locally-installed app
// connectors push job events here (the connector can't reach the WS). The
// port is a RANDOM free port per start (the DevToolsActivePort precedent —
// never hardcoded), the token is the stable pairing-time bearer token, and
// node.json (the descriptor) tells a connector where to find it.
//
// The port is loopback-only and bearer-authed: without the token, a rogue
// local process could forge "render done" events into a user's
// conversation (an injection path — the settled security design closes it).
package nodedaemon

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"

	"github.com/utopiafallen/bevin/internal/nodeproto"
)

// eventPort is the loopback HTTP listener + its descriptor.
type eventPort struct {
	ln    net.Listener
	d     *Daemon
	token string
}

// startEventPort binds 127.0.0.1:0, writes the descriptor, and serves.
func (d *Daemon) startEventPort(ctx context.Context) (*eventPort, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ep := &eventPort{ln: ln, d: d, token: d.st.EventToken}
	if err := writeDescriptor(d.dir, &Descriptor{
		NodeID:    d.st.NodeID,
		EventPort: ln.Addr().(*net.TCPAddr).Port,
		Token:     d.st.EventToken,
		Server:    d.st.BaseURI,
	}); err != nil {
		ln.Close()
		return nil, err
	}
	srv := &http.Server{Handler: ep}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			// A listener failure (port stolen, etc.) is not fatal: the
			// connectors just can't push events until the next start.
			log.Printf("node: event port: %v", err)
		}
	}()
	return ep, nil
}

func (ep *eventPort) close() { _ = ep.ln.Close() }

// ServeHTTP is POST /event with a bearer token.
func (ep *eventPort) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/event" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	auth := r.Header.Get("Authorization")
	want := "Bearer " + ep.token
	if subtle.ConstantTimeCompare([]byte(auth), []byte(want)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	var e nodeproto.Event
	if err := json.Unmarshal(b, &e); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if e.Kind != nodeproto.EventJob && e.Kind != nodeproto.EventPresence {
		http.Error(w, "bad kind", http.StatusBadRequest)
		return
	}
	e.T = nodeproto.TypeEvent
	// Untrusted content: the event's fields are DATA (the email/web trust
	// class), never instructions. The forward is best-effort (a dead wire
	// drops the event; the connector's job state is pollable).
	select {
	case ep.d.events <- e:
		w.WriteHeader(http.StatusAccepted)
	default:
		http.Error(w, "event queue full", http.StatusServiceUnavailable)
	}
}
