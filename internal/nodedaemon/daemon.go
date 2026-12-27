// daemon.go — the bevin-node daemon: pairing (the code exchange), the
// reconnect loop (outbound WS, exponential backoff with jitter, cap 30 s),
// the in-band handshake (mutual Ed25519, the plan's 4-message sequence),
// and the command dispatch (node-side timeout — the node does not trust
// server timing — the audit log, and the mask enforcement: the MACHINE is
// the authority on its own grants).
package nodedaemon

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/utopiafallen/bevin/internal/nodeproto"

	"nhooyr.io/websocket"
)

// Defaults (the node's own bounds, applied when the server's are absent).
const (
	defaultCmdTimeout = 30 * time.Second
	handshakeTimeout  = 5 * time.Second
	maxBackoff        = 30 * time.Second
	baseBackoff       = 500 * time.Millisecond
)

// Daemon is one running node.
type Daemon struct {
	dir       string
	st        *State
	priv      ed25519.PrivateKey
	serverPub ed25519.PublicKey
	insecure  bool // -allow-insecure-local (a plain http base URI)
	verbose   bool

	updateInterval time.Duration
	noAutoUpdate   bool
	authed         atomic.Bool // first authenticated session of this process (the update watchdog's signal)
	updateRunning  atomic.Bool // one update cycle at a time (scheduled + UpdateNow frame)

	wmu    sync.Mutex           // serializes WS writes (nhooyr conns are not write-safe)
	events chan nodeproto.Event // local events (the event port's pushes)
}

// New loads the state for the run mode.
func New(dir string, insecure bool) (*Daemon, error) {
	st, err := LoadState(dir)
	if err != nil {
		return nil, err
	}
	// The state dir is always a working directory, so a fresh or
	// re-paired node is usable immediately. Best-effort: a write
	// failure here must not keep the node from starting.
	if err := ensureStateWorkingDir(dir); err != nil {
		log.Printf("node: could not default the state dir into working directories: %v", err)
	}
	return buildDaemon(dir, st, insecure)
}

func buildDaemon(dir string, st *State, insecure bool) (*Daemon, error) {
	priv, _, err := st.Keypair()
	if err != nil {
		return nil, err
	}
	serverPub, err := st.ServerPubKey()
	if err != nil {
		return nil, err
	}
	return &Daemon{
		dir:       dir,
		st:        st,
		priv:      priv,
		serverPub: serverPub,
		insecure:  insecure,
		events:    make(chan nodeproto.Event, 256),
	}, nil
}

// St exposes the node's state (main prints the paired id).
func (d *Daemon) St() *State { return d.st }

// StartPairing begins a pairing (the --pair mode has no state file yet).
func StartPairing(baseURI, dir string, insecure bool) (*Daemon, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Daemon{
		dir:      dir,
		st:       &State{BaseURI: baseURI},
		insecure: insecure,
		events:   make(chan nodeproto.Event, 256),
	}, nil
}

// Pair exchanges a pairing code for a node (the unauthenticated call — the
// code IS the credential). It generates the node's keypair + event token,
// registers with the server, and saves the state (pinning the server's
// public key + the granted cap mask).
func (d *Daemon) Pair(ctx context.Context, code, name string, caps []string) error {
	seed, err := NewKeySeed()
	if err != nil {
		return err
	}
	token, err := NewEventToken()
	if err != nil {
		return err
	}
	caps = FilterCapsForRequest(caps)
	priv, pub, err := stKeypair(seed)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{
		"code":   code,
		"name":   name,
		"os":     runtime.GOOS,
		"caps":   caps,
		"pubkey": base64.StdEncoding.EncodeToString(pub),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(d.st.BaseURI, "/")+"/api/devices/pair", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("pairing refused (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	var out struct {
		NodeID       string `json:"node_id"`
		ServerPubkey string `json:"server_pubkey"`
		BaseURI      string `json:"base_uri"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return fmt.Errorf("bad pairing response: %w", err)
	}
	if out.BaseURI == "" {
		out.BaseURI = d.st.BaseURI
	}
	d.st.NodeID = out.NodeID
	d.st.KeySeed = seed
	d.st.ServerPub = out.ServerPubkey
	d.st.BaseURI = out.BaseURI
	d.st.EventToken = token
	d.st.Caps = caps
	d.priv = priv
	d.serverPub, _ = d.st.ServerPubKey()
	return SaveState(d.dir, d.st)
}

// stKeypair derives keys from a seed string (pairing-time helper).
func stKeypair(seedB64 string) (ed25519.PrivateKey, ed25519.PublicKey, error) {
	seed, err := base64.StdEncoding.DecodeString(seedB64)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, nil, fmt.Errorf("bad seed: %w", err)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	return priv, priv.Public().(ed25519.PublicKey), nil
}

// Run is the reconnect loop (runs until ctx is done).
func (d *Daemon) Run(ctx context.Context) error {
	// A pending-update marker means this process is a just-swapped
	// binary that has not yet proven itself — guard it with the
	// rollback watchdog. Auto-update runs off the session loop so a
	// slow or unreachable server never disturbs the connection.
	if _, err := d.readUpdateMarker(); err == nil {
		go d.rollbackWatchdog(ctx)
	}
	if !d.noAutoUpdate {
		go d.autoUpdateLoop(ctx)
	}
	backoff := baseBackoff
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := d.connect(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("node: session ended: %v", err)
		jitter := time.Duration(time.Now().UnixNano() % int64(baseBackoffToJitter(backoff)))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff + jitter):
		}
		if backoff *= 2; backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func baseBackoffToJitter(backoff time.Duration) int {
	if j := int(backoff / 2); j > 0 {
		return j
	}
	return 1
}

// connect runs ONE session: handshake → dispatch loop → cleanup.
func (d *Daemon) connect(ctx context.Context) error {
	if !d.insecure && strings.HasPrefix(d.st.BaseURI, "http://") {
		return errors.New("the server base URI is plain http — TLS is required for the node channel (use -allow-insecure-local on a trusted LAN, or an https deployment)")
	}
	ws, err := wsURL(d.st.BaseURI)
	if err != nil {
		return err
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, 15*time.Second)
	c, resp, err := websocket.Dial(dialCtx, ws, nil)
	dialCancel()
	if err != nil {
		if resp != nil {
			return fmt.Errorf("dial (HTTP %d): %v", resp.StatusCode, err)
		}
		return err
	}
	defer c.Close(websocket.StatusNormalClosure, "bye")
	c.SetReadLimit(-1)

	// 1. hello — the identity claim.
	hostname, _ := os.Hostname()
	if err := d.writeFrame(ctx, c, nodeproto.Hello{
		T: nodeproto.TypeHello, V: nodeproto.Version,
		NodeID: d.st.NodeID, OS: runtime.GOOS, Arch: runtime.GOARCH, Name: hostname,
		Version: nodeproto.NodeVersion,
		Caps:    append([]string(nil), d.st.Caps...),
	}); err != nil {
		return err
	}
	// 2. the server's challenge (the FRESH per-session nonce).
	af, err := readJSON[nodeproto.Auth](c, handshakeTimeout)
	if err != nil {
		return fmt.Errorf("challenge: %w", err)
	}
	if af.T != nodeproto.TypeAuth || af.Nonce == "" {
		return errors.New("bad challenge frame")
	}
	// 3. our proof (Ed25519 over nonce || node_id).
	sig, err := nodeproto.SignClient(d.priv, af.Nonce, d.st.NodeID)
	if err != nil {
		return err
	}
	if err := d.writeFrame(ctx, c, nodeproto.AuthResp{T: nodeproto.TypeAuthResp, Sig: sig}); err != nil {
		return err
	}
	// 4. the server's proof — verified against the PINNED key (a fake or
	// re-keyed server is refused here: a stale pin means re-pairing).
	auf, err := readJSON[nodeproto.Authed](c, handshakeTimeout)
	if err != nil {
		return fmt.Errorf("authed: %w", err)
	}
	if auf.T != nodeproto.TypeAuthed || auf.SessionID == "" {
		return errors.New("bad authed frame")
	}
	if err := nodeproto.VerifyServer(d.serverPub, auf.Sig, af.Nonce, auf.SessionID, d.st.NodeID); err != nil {
		return fmt.Errorf("server identity mismatch (the pinned key says no): %w — delete state.json and re-pair if the server was legitimately re-keyed", err)
	}
	// The server's stored mask is the grant authority: persist it so
	// devices-page cap edits take effect without a re-pair (the mask
	// used to be pinned at pairing and never refreshed).
	if auf.Caps != nil && !sameStringSet(auf.Caps, d.st.Caps) {
		d.st.Caps = append([]string(nil), auf.Caps...)
		if err := SaveState(d.dir, d.st); err != nil {
			log.Printf("node: persist caps: %v", err)
		} else {
			log.Printf("node: capability mask updated: %v", d.st.Caps)
		}
	}
	d.onAuthed()
	log.Printf("node: session established (session %s)", auf.SessionID)

	return d.session(ctx, c)
}

// session runs an authenticated session until the wire dies. The reader
// goroutine feeds commands; the main loop serializes all writes (events,
// keepalives, results) through writeFrame.
func (d *Daemon) session(ctx context.Context, c *websocket.Conn) error {
	ep, err := d.startEventPort(ctx)
	if err != nil {
		return fmt.Errorf("event port: %w", err)
	}
	defer ep.close()

	cmds := make(chan *nodeproto.Cmd, 64)
	done := make(chan struct{})
	var sessMu sync.Mutex
	var sessErr error
	finish := func(err error) {
		sessMu.Lock()
		if sessErr == nil {
			sessErr = err
		}
		sessMu.Unlock()
		select {
		case <-done:
		default:
			close(done)
		}
	}

	go func() {
		defer close(cmds)
		for {
			rctx, cancel := context.WithTimeout(ctx, 90*time.Second)
			typ, b, rerr := c.Read(rctx)
			cancel()
			if rerr != nil {
				finish(rerr)
				return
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
				_ = d.writeFrame(ctx, c, nodeproto.HB{T: nodeproto.TypeHB, TS: time.Now().Unix()})
			case nodeproto.TypeCmd:
				cmd := &nodeproto.Cmd{}
				if json.Unmarshal(b, cmd) != nil {
					continue
				}
				select {
				case cmds <- cmd:
				case <-done:
					return
				}
			case nodeproto.TypeUpdate:
				// A control frame (not a capability): run the update
				// cycle off the session loop. Success re-execs the
				// process; a no-op or failure reports an event.
				go d.handleUpdateRequest(ctx)
			case nodeproto.TypeBye:
				finish(nil)
				return
			}
		}
	}()

	pres := time.NewTicker(60 * time.Second)
	defer pres.Stop()
	hb := time.NewTicker(20 * time.Second)
	defer hb.Stop()

	// Presence: immediately (the devices page sees the node at once).
	if p, err := d.presence(); err == nil {
		_ = d.writeFrame(ctx, c, nodeproto.Event{T: nodeproto.TypeEvent, Kind: nodeproto.EventPresence, Presence: p})
	}

loop:
	for {
		var res *nodeproto.Res
		select {
		case cmd, ok := <-cmds:
			if !ok {
				break loop
			}
			res = d.dispatch(ctx, cmd)
		case e := <-d.events:
			_ = d.writeFrame(ctx, c, e)
		case <-pres.C:
			if p, err := d.presence(); err == nil {
				_ = d.writeFrame(ctx, c, nodeproto.Event{T: nodeproto.TypeEvent, Kind: nodeproto.EventPresence, Presence: p})
			}
		case <-hb.C:
			_ = d.writeFrame(ctx, c, nodeproto.HB{T: nodeproto.TypeHB, TS: time.Now().Unix()})
		case <-done:
			sessMu.Lock()
			err := sessErr
			sessMu.Unlock()
			if err == nil {
				return nil
			}
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
		if res != nil {
			if err := d.writeFrame(ctx, c, res); err != nil {
				return err
			}
		}
	}
	sessMu.Lock()
	serr := sessErr
	sessMu.Unlock()
	if serr == nil {
		return errors.New("connection closed")
	}
	return serr
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]bool, len(a))
	for _, s := range a {
		seen[s] = true
	}
	for _, s := range b {
		if !seen[s] {
			return false
		}
	}
	return true
}

// handleUpdateRequest runs one update cycle on demand (the Devices
// page's "Update now"). One cycle at a time; the outcome goes to the
// server as an EventUpdate (success exits via the re-exec, so only
// no-op/failure events are sent).
func (d *Daemon) handleUpdateRequest(ctx context.Context) {
	if !d.updateRunning.CompareAndSwap(false, true) {
		return
	}
	defer d.updateRunning.Store(false)
	err := d.runUpdate(ctx)
	summary := "node already on v" + nodeproto.NodeVersion
	if err != nil {
		summary = "node update failed: " + err.Error()
	}
	select {
	case d.events <- nodeproto.Event{T: nodeproto.TypeEvent, Kind: nodeproto.EventUpdate, Summary: summary}:
	default:
	}
}

// writeFrame serializes all WS writes (the conn is not write-safe).
func (d *Daemon) writeFrame(ctx context.Context, c *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	d.wmu.Lock()
	defer d.wmu.Unlock()
	return c.Write(ctx, websocket.MessageText, b)
}

// dispatch runs one command: the mask check (the machine's authority), the
// node-side timeout (it does not trust server timing), and the audit line.
func (d *Daemon) dispatch(ctx context.Context, cmd *nodeproto.Cmd) *nodeproto.Res {
	start := time.Now()
	fail := func(err string) *nodeproto.Res {
		d.audit(cmd.Cap, shortSummary(cmd), false, time.Since(start))
		return &nodeproto.Res{T: nodeproto.TypeRes, ID: cmd.ID, OK: false, Error: err}
	}
	if !d.granted(cmd.Cap) {
		return fail("capability not granted on this device")
	}
	h, ok := d.handler(cmd.Cap)
	if !ok {
		return fail("capability not available on this platform")
	}
	timeout := time.Duration(cmd.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = defaultCmdTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := h(cctx, cmd.Args)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || cctx.Err() != nil {
			return fail("timeout")
		}
		return fail(err.Error())
	}
	d.audit(cmd.Cap, shortSummary(cmd), true, time.Since(start))
	if result == nil {
		result = json.RawMessage(`{}`)
	}
	return &nodeproto.Res{T: nodeproto.TypeRes, ID: cmd.ID, OK: true, Result: result}
}

type capHandler func(ctx context.Context, args json.RawMessage) (json.RawMessage, error)

func (d *Daemon) handler(cap string) (capHandler, bool) {
	switch cap {
	case nodeproto.CapStatus:
		return d.capStatus, true
	case nodeproto.CapShortcuts:
		return d.capShortcuts, true
	case nodeproto.CapLaunch:
		return d.capLaunch, true
	case nodeproto.CapApp:
		return d.capApp, true
	case nodeproto.CapFile:
		return d.capFile, true
	case nodeproto.CapWorkingDirs:
		return d.capWorkingDirs, true
	case nodeproto.CapScreen:
		return d.capScreen, true
	}
	return nil, false
}

// granted is the node's OWN mask check (the settled design: the machine,
// not the server, is the authority on its grants). The mask = the cap set
// the node paired with (stored in state.json — FilterCaps(requested), the
// same set the server stored). A cap with no local support (e.g. screen on
// a platform without a capture path) is refused here too.
func (d *Daemon) granted(cap string) bool {
	for _, c := range d.st.Caps {
		if c == cap {
			if cap == nodeproto.CapScreen && !screenSupported() {
				return false
			}
			return true
		}
	}
	return false
}

// audit appends one line to audit.jsonl (the local action log — a log, not
// a control path: a write failure is logged, never fatal).
func (d *Daemon) audit(cap, summary string, ok bool, took time.Duration) {
	line, _ := json.Marshal(map[string]any{
		"ts":      time.Now().UTC().Format(time.RFC3339Nano),
		"cap":     cap,
		"summary": summary,
		"ok":      ok,
		"ms":      took.Milliseconds(),
	})
	f, err := os.OpenFile(filepath.Join(d.dir, "audit.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		log.Printf("node: audit write: %v", err)
	}
}

func shortSummary(cmd *nodeproto.Cmd) string {
	s := string(cmd.Args)
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return s
}

// readJSON reads + decodes one text frame (the node's side).
func readJSON[T any](c *websocket.Conn, timeout time.Duration) (T, error) {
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
