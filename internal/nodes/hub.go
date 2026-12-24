// hub.go — the node connection hub + the WS endpoint (GET /api/node/ws).
//
// The upgrade itself is unauthenticated (the proxy routes it); identity is
// proven in-band by the 4-message handshake (internal/nodeproto): the
// server challenges with a FRESH nonce per session (the replay defense),
// the node proves key possession, and the server proves itself with the
// key the node pinned at pairing.
//
// Reconnect semantics: a new authenticated session SUPERSEDES any stale
// one (self-healing reconnect — the old socket of a restarted node is
// usually already dead, and closing it costs nothing).
package nodes

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/nodeproto"
	"github.com/utopiafallen/bevin/internal/store"

	"nhooyr.io/websocket"
)

// Application close codes (the 4000-4999 range).
const (
	closeUnknownNode = websocket.StatusCode(4404)
	closeBadProof    = websocket.StatusCode(4401)
)

// hbInterval is the keepalive cadence (both directions).
const hbInterval = 20 * time.Second

// idleTimeout marks a session dead: no frame for 75 s (3 missed hbs).
const idleTimeout = 75 * time.Second

// handshakeTimeout bounds each handshake read.
const handshakeTimeout = 5 * time.Second

// presence is the hub's per-node view (the devices page + the devices tool).
type presence struct {
	Online   bool                `json:"online"`
	At       *nodeproto.Presence `json:"presence,omitempty"`
	LastSeen string              `json:"last_seen"`
	Version  string              `json:"version,omitempty"` // the node binary's reported version (live claim — blank offline)
	Arch     string              `json:"arch,omitempty"`    // the node's reported GOARCH (blank on pre-0.3 nodes)
	Caps     []string            `json:"caps,omitempty"`    // caps the running binary reports implementing (hello claim — reported, not granted)
}

// conn is one live node session.
type conn struct {
	svc    *Service
	c      *websocket.Conn
	nodeID string
	handle string
	caps   map[string]bool

	writeMu sync.Mutex // nhooyr conns are not safe for concurrent writes

	cmdMu sync.Mutex // ONE in-flight command (the environment-is-queue rule)

	pendMu sync.Mutex
	pend   map[string]chan *nodeproto.Res

	events    chan nodeproto.Event
	done      chan struct{}
	closeOnce sync.Once
}

func newConn(s *Service, c *websocket.Conn, n *store.Node) *conn {
	caps := map[string]bool{}
	for _, k := range n.Caps {
		caps[k] = true
	}
	return &conn{
		svc:    s,
		c:      c,
		nodeID: n.ID,
		handle: n.Handle,
		caps:   caps,
		pend:   map[string]chan *nodeproto.Res{},
		events: make(chan nodeproto.Event, 256),
		done:   make(chan struct{}),
	}
}

// Hub owns the live sessions + presence snapshots.
type Hub struct {
	mu       sync.Mutex
	conns    map[string]*conn
	presence map[string]*presence
	svc      *Service
}

// Register installs a session; a stale session for the same node is
// superseded (closed). The close runs ASYNC: nhooyr's Close waits for the
// peer's close frame, and a stale path (a half-dead NAT/CGNAT socket —
// the classic reconnect case) never answers, so a synchronous close would
// stall the NEW session's establishment (its presence stamp) behind the
// old peer's unresponsiveness (the full close-timeout, measured 5 s).
func (h *Hub) Register(nc *conn) {
	h.mu.Lock()
	old := h.conns[nc.nodeID]
	h.conns[nc.nodeID] = nc
	h.mu.Unlock()
	if old != nil && old != nc {
		log.Printf("node: %s: superseding a stale session (reconnect)", nc.nodeID)
		go old.close(websocket.StatusPolicyViolation, "superseded")
	}
}

// Unregister removes a session if it is still the registered one. It
// reports whether it removed it: a superseded session's teardown must NOT
// stomp the new session's presence (the stale path can outlive the
// reconnect — its handler exits after the new one is already stamped
// online).
func (h *Hub) Unregister(nc *conn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns[nc.nodeID] == nc {
		delete(h.conns, nc.nodeID)
		return true
	}
	return false
}

// Get returns the live session for a node, or nil.
func (h *Hub) Get(nodeID string) *conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.conns[nodeID]
}

// RefreshCaps updates the live session's mask (a devices-page PATCH must
// apply without a reconnect).
func (h *Hub) RefreshCaps(nodeID string, caps []string) {
	nc := h.Get(nodeID)
	if nc == nil {
		return
	}
	m := map[string]bool{}
	for _, k := range caps {
		m[k] = true
	}
	nc.writeMu.Lock()
	nc.caps = m
	nc.writeMu.Unlock()
}

func (h *Hub) setOnline(nodeID string, online bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.presence[nodeID]
	if p == nil {
		p = &presence{}
		h.presence[nodeID] = p
	}
	p.Online = online
	p.LastSeen = nowStamp()
}

func (h *Hub) setPresence(nodeID string, p *nodeproto.Presence) {
	h.mu.Lock()
	defer h.mu.Unlock()
	v := h.presence[nodeID]
	if v == nil {
		v = &presence{}
		h.presence[nodeID] = v
	}
	v.At = p
	v.LastSeen = nowStamp()
}

// setHello records the hello claims (version, arch, reported caps — the
// Devices page's update prompt compares the version against the embedded
// copy's, and the caps delta against the stored mask).
func (h *Hub) setHello(nodeID, version, arch string, caps []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	v := h.presence[nodeID]
	if v == nil {
		v = &presence{}
		h.presence[nodeID] = v
	}
	v.Version = version
	v.Arch = arch
	v.Caps = caps
}

// Snapshot returns the hub's view of one node (nil-safe: unknown node =
// offline, never seen).
func (h *Hub) Snapshot(nodeID string) *presence {
	h.mu.Lock()
	defer h.mu.Unlock()
	v := h.presence[nodeID]
	if v == nil {
		return &presence{Online: false}
	}
	cp := *v
	return &cp
}

func (nc *conn) hasCap(cap string) bool {
	nc.writeMu.Lock()
	defer nc.writeMu.Unlock()
	return nc.caps[cap]
}

// write sends one frame (serialized; a 10 s write bound — a stuck peer
// surfaces as a session drop, not a wedge).
func (nc *conn) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	nc.writeMu.Lock()
	defer nc.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return nc.c.Write(ctx, websocket.MessageText, b)
}

// writeRaw sends one handshake frame on the not-yet-registered conn
// (before the session's conn exists; single writer, no mutex needed).
func writeRaw(c *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.Write(ctx, websocket.MessageText, b)
}

func (nc *conn) addPending(id string, ch chan *nodeproto.Res) {
	nc.pendMu.Lock()
	nc.pend[id] = ch
	nc.pendMu.Unlock()
}

func (nc *conn) dropPending(id string) {
	nc.pendMu.Lock()
	delete(nc.pend, id)
	nc.pendMu.Unlock()
}

func (nc *conn) completePending(res *nodeproto.Res) {
	nc.pendMu.Lock()
	ch, ok := nc.pend[res.ID]
	if ok {
		delete(nc.pend, res.ID)
	}
	nc.pendMu.Unlock()
	if ok {
		select {
		case ch <- res:
		default:
		}
	}
}

func (nc *conn) close(code websocket.StatusCode, reason string) {
	nc.closeOnce.Do(func() {
		close(nc.done)
		_ = nc.c.Close(code, reason)
	})
}

// readFrame reads + decodes one text frame within the timeout.
func readFrame[T any](c *websocket.Conn, timeout time.Duration) (T, error) {
	var out T
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	typ, b, err := c.Read(ctx)
	if err != nil {
		return out, err
	}
	if typ != websocket.MessageText {
		return out, errors.New("unexpected frame type")
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return out, err
	}
	return out, nil
}

// WSHandler serves GET /api/node/ws (the unauthenticated upgrade; identity
// is proven in-band).
func (s *Service) WSHandler(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return // Accept already wrote the error response
	}
	defer c.Close(websocket.StatusInternalError, "bye")
	c.SetReadLimit(-1) // 64 MiB captures → ~85 MiB JSON frames (the one-shot cost, the plan)

	// 1. hello — an identity claim.
	hello, err := readFrame[nodeproto.Hello](c, handshakeTimeout)
	if err != nil || hello.T != nodeproto.TypeHello || hello.V != nodeproto.Version {
		c.Close(closeUnknownNode, "bad hello")
		return
	}
	n, err := s.srv.GetNode(hello.NodeID)
	if err != nil || n.Status != "paired" {
		c.Close(closeUnknownNode, "unknown node")
		return
	}
	pub, err := base64.StdEncoding.DecodeString(n.PubKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		c.Close(closeUnknownNode, "bad stored key")
		return
	}

	// 2. challenge — the FRESH per-session nonce (the replay defense).
	nonce, err := nodeproto.NewNonce()
	if err != nil {
		return
	}
	if err := writeRaw(c, nodeproto.Auth{T: nodeproto.TypeAuth, Nonce: nonce}); err != nil {
		return
	}

	// 3. the node's proof (over nonce || node_id).
	ar, err := readFrame[nodeproto.AuthResp](c, handshakeTimeout)
	if err != nil || ar.T != nodeproto.TypeAuthResp ||
		nodeproto.VerifyClient(ed25519.PublicKey(pub), ar.Sig, nonce, hello.NodeID) != nil {
		c.Close(closeBadProof, "bad proof")
		return
	}

	// 4. the server's proof (over nonce || session_id || node_id).
	sid, err := nodeproto.NewSessionID()
	if err != nil {
		return
	}
	priv, err := s.Key()
	if err != nil {
		c.Close(websocket.StatusInternalError, err.Error())
		return
	}
	sig, err := nodeproto.SignServer(priv, nonce, sid, hello.NodeID)
	if err != nil {
		return
	}
	if err := writeRaw(c, nodeproto.Authed{T: nodeproto.TypeAuthed, SessionID: sid, Sig: sig, Caps: n.Caps}); err != nil {
		return
	}

	// Session established: register (superseding any stale session), stamp
	// last_seen, and run the session until the wire dies.
	nc := newConn(s, c, n)
	s.hub.Register(nc)
	s.hub.setOnline(n.ID, true)
	s.hub.setHello(n.ID, hello.Version, hello.Arch, hello.Caps)
	_ = s.srv.SetNodeLastSeen(n.ID, nowStamp())

	// The event pump: node→server events (job → the wake routing; presence
	// → the snapshot).
	go func() {
		for {
			select {
			case e := <-nc.events:
				switch e.Kind {
				case nodeproto.EventJob:
					s.routeJob(n.ID, e)
				case nodeproto.EventPresence:
					s.hub.setPresence(n.ID, e.Presence)
				case nodeproto.EventUpdate:
					// A self-update outcome (the node's next hello stamps
					// the new version into presence); the Devices page
					// polls presence, so this is audit, not state.
					log.Printf("node: %s: update: %s", n.ID, e.Summary)
				}
			case <-nc.done:
				return
			}
		}
	}()
	// The keepalive sender.
	go func() {
		t := time.NewTicker(hbInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if nc.write(nodeproto.HB{T: nodeproto.TypeHB, TS: time.Now().Unix()}) != nil {
					return
				}
			case <-nc.done:
				return
			}
		}
	}()

outer:
	for {
		ctx, cancel := context.WithTimeout(context.Background(), idleTimeout)
		typ, b, rerr := c.Read(ctx)
		cancel()
		if rerr != nil {
			break
		}
		if typ != websocket.MessageText {
			continue
		}
		var env struct {
			T string `json:"t"`
		}
		if json.Unmarshal(b, &env) != nil {
			continue
		}
		switch env.T {
		case nodeproto.TypeHB:
			_ = nc.write(nodeproto.HB{T: nodeproto.TypeHB, TS: time.Now().Unix()})
		case nodeproto.TypeRes:
			var res nodeproto.Res
			if json.Unmarshal(b, &res) == nil {
				nc.completePending(&res)
			}
		case nodeproto.TypeEvent:
			var e nodeproto.Event
			if json.Unmarshal(b, &e) == nil {
				select {
				case nc.events <- e:
				default:
					log.Printf("node: %s: event queue full — dropping %s event", n.ID, e.Kind)
				}
			}
		case nodeproto.TypeBye:
			break outer
		default:
			log.Printf("node: %s: unknown frame type %q", n.ID, env.T)
		}
	}

	// Only a session that was STILL the registered one marks the node
	// offline (a superseded teardown must not stomp the new session's
	// presence — the stale path can exit after the reconnect stamped
	// online).
	if s.hub.Unregister(nc) {
		s.hub.setOnline(n.ID, false)
	}
	nc.close(websocket.StatusNormalClosure, "bye")
}
