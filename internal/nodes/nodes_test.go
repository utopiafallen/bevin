package nodes

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"

	"github.com/utopiafallen/bevin/internal/nodeproto"
	"github.com/utopiafallen/bevin/internal/store"
)

func testService(t *testing.T) (*Service, *store.ServerStore) {
	t.Helper()
	dir := t.TempDir()
	srv, err := store.OpenServer(dir)
	if err != nil {
		t.Fatalf("OpenServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return NewService(dir, srv), srv
}

// testUser creates the test user (the nodes table is FK-bound to users —
// the DSN enforces foreign keys).
func testUser(t *testing.T, srv *store.ServerStore) {
	t.Helper()
	if _, err := srv.CreateUser("alice", "Alice", "user"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
}

func testPubKey(t *testing.T) (ed25519.PrivateKey, ed25519.PublicKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv, pub, base64.StdEncoding.EncodeToString(pub)
}

// TestPairingCodeSingleUse: the code is consumed whether or not the second
// attempt is well-formed (the OAuth-state property).
func TestPairingCodeSingleUse(t *testing.T) {
	svc, srv := testService(t)
	testUser(t, srv)
	_, _, pub := testPubKey(t)
	code, _ := svc.PairRequest("alice")

	n, err := svc.Pair(code, "studio", "windows", []string{nodeproto.CapStatus, "bogus"}, pub)
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if len(n.Caps) != 1 || n.Caps[0] != nodeproto.CapStatus {
		t.Fatalf("caps = %v, want [status] (bogus filtered)", n.Caps)
	}
	if n.Handle != "alice" {
		t.Fatalf("handle = %q, want alice", n.Handle)
	}
	if _, err := svc.Pair(code, "studio-2", "windows", []string{nodeproto.CapStatus}, pub); !errors.Is(err, ErrCodeInvalid) {
		t.Fatalf("reused code: err = %v, want ErrCodeInvalid", err)
	}
}

// TestPairingPubkeyValidation: a malformed node public key fails pairing
// (a handshake-time surprise is worse than a pairing-time rejection).
func TestPairingPubkeyValidation(t *testing.T) {
	svc, _ := testService(t)
	for _, bad := range []string{"", "not-base64!!", base64.StdEncoding.EncodeToString(make([]byte, 16))} {
		code, _ := svc.PairRequest("alice")
		if _, err := svc.Pair(code, "studio", "windows", []string{nodeproto.CapStatus}, bad); err == nil {
			t.Fatalf("pairing accepted a bad pubkey (%q)", bad)
		}
	}
}

// TestHasNodesAndDevices: the wire-filter count + the device list track
// pairing, rename, and mask edits.
func TestHasNodesAndDevices(t *testing.T) {
	svc, srv := testService(t)
	testUser(t, srv)
	_, _, pub := testPubKey(t)
	if svc.HasNodes("alice") {
		t.Fatal("HasNodes before pairing")
	}
	code, _ := svc.PairRequest("alice")
	n, err := svc.Pair(code, "studio", "windows", []string{nodeproto.CapStatus, nodeproto.CapScreen}, pub)
	if err != nil {
		t.Fatal(err)
	}
	if !svc.HasNodes("alice") {
		t.Fatal("HasNodes after pairing")
	}
	devs, err := svc.Devices("alice")
	if err != nil || len(devs) != 1 {
		t.Fatalf("Devices = %v, %v", devs, err)
	}
	if devs[0].Online {
		t.Fatal("a fresh pair is offline")
	}
	if err := svc.UpdateNodeName(n.ID, "render-box"); err != nil {
		t.Fatal(err)
	}
	devs, _ = svc.Devices("alice")
	if devs[0].Name != "render-box" {
		t.Fatalf("rename not reflected: %q", devs[0].Name)
	}
	// A revoked device leaves the list + the count (terminal).
	if err := svc.Revoke(n.ID); err != nil {
		t.Fatal(err)
	}
	if svc.HasNodes("alice") {
		t.Fatal("HasNodes after revoke")
	}
	if n2, _ := svc.ResolveDevice("alice", "render-box"); n2 != nil {
		t.Fatal("a revoked device resolves by name")
	}
}

// TestRePairSameNameAfterRevoke: revoking is terminal for the node, not
// for its name — the key-rotation flow (revoke, then run the setup again)
// re-pairs the same machine under the same name. A PAIRED node still
// blocks its name (the uniqueness that remains).
func TestRePairSameNameAfterRevoke(t *testing.T) {
	svc, srv := testService(t)
	testUser(t, srv)
	_, _, pub := testPubKey(t)

	code, _ := svc.PairRequest("alice")
	first, err := svc.Pair(code, "battlematrix", "windows", []string{nodeproto.CapStatus}, pub)
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	// The name is held while the node is paired.
	_, _, pub2 := testPubKey(t)
	code, _ = svc.PairRequest("alice")
	if _, err := svc.Pair(code, "battlematrix", "windows", []string{nodeproto.CapStatus}, pub2); !errors.Is(err, store.ErrNodeNameTaken) {
		t.Fatalf("pair over a paired node: err = %v, want ErrNodeNameTaken", err)
	}
	if err := svc.Revoke(first.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	// Re-pairing under the revoked name succeeds: a NEW node (new id,
	// new key), the revoked row kept as history.
	code, _ = svc.PairRequest("alice")
	second, err := svc.Pair(code, "battlematrix", "windows", []string{nodeproto.CapStatus}, pub2)
	if err != nil {
		t.Fatalf("re-pair after revoke: %v", err)
	}
	if second.ID == first.ID {
		t.Fatal("re-pair reused the revoked node's id")
	}
	if second.Status != "paired" {
		t.Fatalf("re-paired node status = %q, want paired", second.Status)
	}
	if got, _ := svc.ResolveDevice("alice", "battlematrix"); got == nil || got.ID != second.ID {
		t.Fatalf("ResolveDevice after re-pair = %v, want the new node", got)
	}
	devs, err := svc.Devices("alice")
	if err != nil || len(devs) != 1 || devs[0].ID != second.ID {
		t.Fatalf("Devices after re-pair = %v, %v; want exactly the new node", devs, err)
	}
}

// TestSendOffline: no live session → the structured offline error (the
// agent tool renders it; the user sees "device is offline").
func TestSendOffline(t *testing.T) {
	svc, srv := testService(t)
	testUser(t, srv)
	_, _, pub := testPubKey(t)
	code, _ := svc.PairRequest("alice")
	n, _ := svc.Pair(code, "studio", "windows", []string{nodeproto.CapStatus}, pub)
	if _, err := svc.Send(n.ID, nodeproto.CapStatus, json.RawMessage(`{}`), 2*time.Second); !errors.Is(err, ErrNodeOffline) {
		t.Fatalf("Send = %v, want ErrNodeOffline", err)
	}
}

// TestJobWake: a registered job's done event wakes its conversation (the
// detached-turn seam gets the composed text).
func TestJobWake(t *testing.T) {
	svc, srv := testService(t)
	testUser(t, srv)
	_, _, pub := testPubKey(t)
	code, _ := svc.PairRequest("alice")
	n, _ := svc.Pair(code, "studio", "windows", []string{nodeproto.CapApp}, pub)

	var handle, convID, text string
	svc.SetJobWake(func(h, c, txt string) { handle, convID, text = h, c, txt })
	svc.RegisterJob(n.ID, "job-1", "conv-1")
	svc.routeJob(n.ID, nodeproto.Event{Kind: nodeproto.EventJob, Connector: "blender", Capability: "render", Job: "job-1", Summary: "finished frame 12"})
	if handle != "alice" || convID != "conv-1" {
		t.Fatalf("wake = (%q, %q), want (alice, conv-1)", handle, convID)
	}
	if !strings.Contains(text, "blender") || !strings.Contains(text, "job-1") {
		t.Fatalf("wake text missing the job detail: %q", text)
	}
	// An unregistered job is a no-op (the conversation is gone).
	svc.routeJob(n.ID, nodeproto.Event{Kind: nodeproto.EventJob, Job: "job-2", Summary: "x"})
}

// --- the WS handshake end-to-end -------------------------------------------

// wsTest pairs a node and returns the httptest server + the node's real
// keypair (the client plays the node's role).
func wsTest(t *testing.T) (*Service, *store.Node, ed25519.PrivateKey, ed25519.PublicKey, *httptest.Server) {
	t.Helper()
	svc, srv := testService(t)
	testUser(t, srv)
	priv, pub, pubB64 := testPubKey(t)
	code, _ := svc.PairRequest("alice")
	n, err := svc.Pair(code, "studio", "windows", []string{nodeproto.CapStatus, nodeproto.CapScreen}, pubB64)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svc.WSHandler(w, r)
	}))
	t.Cleanup(ts.Close)
	return svc, n, priv, pub, ts
}

// nodeHandshake plays the node side of the 4-message handshake against the
// real WSHandler and returns the verified server session id. version = the
// binary version claim in the hello ("" = a pre-0.2 node, no field).
func nodeHandshake(t *testing.T, c *websocket.Conn, svc *Service, n *store.Node, priv ed25519.PrivateKey, nodeID, version string) string {
	t.Helper()
	ctx := context.Background()
	hello := nodeproto.Hello{T: nodeproto.TypeHello, V: nodeproto.Version, NodeID: nodeID, OS: "windows", Name: "studio"}
	hello.Version = version
	if err := c.Write(ctx, websocket.MessageText, mustJSON(hello)); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	var auth nodeproto.Auth
	if err := readJSON(t, c, &auth); err != nil {
		t.Fatalf("read auth: %v", err)
	}
	if auth.T != nodeproto.TypeAuth || auth.Nonce == "" {
		t.Fatalf("bad auth frame: %+v", auth)
	}
	sig, err := nodeproto.SignClient(priv, auth.Nonce, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Write(ctx, websocket.MessageText, mustJSON(nodeproto.AuthResp{T: nodeproto.TypeAuthResp, Sig: sig})); err != nil {
		t.Fatalf("write auth_resp: %v", err)
	}
	var authed nodeproto.Authed
	if err := readJSON(t, c, &authed); err != nil {
		t.Fatalf("read authed: %v", err)
	}
	if authed.T != nodeproto.TypeAuthed || authed.SessionID == "" {
		t.Fatalf("bad authed frame: %+v", authed)
	}
	// The node's pinning check (against the server key from pairing).
	pubB64, err := svc.PubKeyB64()
	if err != nil {
		t.Fatal(err)
	}
	serverPub, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodeproto.VerifyServer(ed25519.PublicKey(serverPub), authed.Sig, auth.Nonce, authed.SessionID, nodeID); err != nil {
		t.Fatalf("server proof failed verification: %v", err)
	}
	return authed.SessionID
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func readJSON(t *testing.T, c *websocket.Conn, out any) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, b, err := c.Read(ctx)
	if err != nil {
		return err
	}
	if typ != websocket.MessageText {
		return errors.New("non-text frame in handshake")
	}
	return json.Unmarshal(b, out)
}

// TestWSHandshakeAndCommand is the full path: pairing → upgrade → mutual
// handshake (with the node's pinning check) → a live command round-trip
// with the node answering, plus the server-side mask check.
func TestWSHandshakeAndCommand(t *testing.T) {
	svc, n, priv, _, ts := wsTest(t)
	ctx := context.Background()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/node/ws", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close(websocket.StatusNormalClosure, "test done")
	nodeHandshake(t, c, svc, n, priv, n.ID, "")

	// The node's side: answer the incoming command (the test's stand-in for
	// the daemon's dispatch loop).
	go func() {
		for {
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			typ, b, rerr := c.Read(rctx)
			cancel()
			if rerr != nil {
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			var cmd nodeproto.Cmd
			if json.Unmarshal(b, &cmd) != nil || cmd.T != nodeproto.TypeCmd {
				continue
			}
			res := nodeproto.Res{T: nodeproto.TypeRes, ID: cmd.ID, OK: true, Result: json.RawMessage(`{"pong":true}`)}
			_ = c.Write(ctx, websocket.MessageText, mustJSON(res))
		}
	}()

	res, err := svc.Send(n.ID, nodeproto.CapStatus, json.RawMessage(`{}`), 5*time.Second)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if !res.OK || !strings.Contains(string(res.Result), `"pong"`) {
		t.Fatalf("res = %+v, %s", res.OK, res.Result)
	}
	// The mask: "app" was not granted on this node (status + screen only).
	if _, err := svc.Send(n.ID, nodeproto.CapApp, json.RawMessage(`{}`), 2*time.Second); !errors.Is(err, ErrCapabilityNotGranted) {
		t.Fatalf("ungranted cap: err = %v, want ErrCapabilityNotGranted", err)
	}
}

// TestWSBadProof is the security core: a client that cannot sign the node's
// registered key (attacker, or a replayed proof bound to a different
// nonce) is rejected with the structured close code.
func TestWSBadProof(t *testing.T) {
	_, n, _, _, ts := wsTest(t)
	attackerPriv, _, _ := testPubKey(t)
	ctx := context.Background()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/node/ws", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close(websocket.StatusNormalClosure, "test done")
	_ = c.Write(ctx, websocket.MessageText, mustJSON(nodeproto.Hello{T: nodeproto.TypeHello, V: nodeproto.Version, NodeID: n.ID, OS: "windows", Name: "studio"}))
	var auth nodeproto.Auth
	if err := readJSON(t, c, &auth); err != nil {
		t.Fatalf("read auth: %v", err)
	}
	// The attacker's key (not the node's registered key).
	sig, _ := nodeproto.SignClient(attackerPriv, auth.Nonce, n.ID)
	_ = c.Write(ctx, websocket.MessageText, mustJSON(nodeproto.AuthResp{T: nodeproto.TypeAuthResp, Sig: sig}))
	_, _, err = c.Read(ctx)
	if err == nil {
		t.Fatal("the server accepted a bad proof")
	}
	if code := websocket.CloseStatus(err); code != 4401 {
		t.Fatalf("close code = %d, want 4401 (bad proof)", code)
	}
}

// TestWSUnknownNode: an identity claim for a node that was never paired
// (or is revoked) closes before the challenge.
func TestWSUnknownNode(t *testing.T) {
	_, _, _, _, ts := wsTest(t)
	ctx := context.Background()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/node/ws", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close(websocket.StatusNormalClosure, "test done")
	fakeID, _ := nodeproto.NewID()
	_ = c.Write(ctx, websocket.MessageText, mustJSON(nodeproto.Hello{T: nodeproto.TypeHello, V: nodeproto.Version, NodeID: fakeID, OS: "windows", Name: "ghost"}))
	_, _, err = c.Read(ctx)
	if err == nil {
		t.Fatal("the server accepted an unknown node")
	}
	if code := websocket.CloseStatus(err); code != 4404 {
		t.Fatalf("close code = %d, want 4404 (unknown node)", code)
	}
}

// TestWSDuplicateSupersede: a second session for the same node replaces
// the first (the reconnect self-heal — the stale session is closed).
func TestWSDuplicateSupersede(t *testing.T) {
	svc, n, priv, _, ts := wsTest(t)
	ctx := context.Background()
	c1, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/node/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	nodeHandshake(t, c1, svc, n, priv, n.ID, "")
	c2, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/node/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	nodeHandshake(t, c2, svc, n, priv, n.ID, "")
	// The old session must be dead (the new one wins).
	_, _, err = c1.Read(ctx)
	if err == nil {
		t.Fatal("the superseded session is still alive")
	}
	// The live one is the new session: a command round-trip works.
	go func() {
		for {
			typ, b, rerr := c2.Read(ctx)
			if rerr != nil {
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			var cmd nodeproto.Cmd
			if json.Unmarshal(b, &cmd) == nil && cmd.T == nodeproto.TypeCmd {
				_ = c2.Write(ctx, websocket.MessageText, mustJSON(nodeproto.Res{T: nodeproto.TypeRes, ID: cmd.ID, OK: true, Result: json.RawMessage(`{}`)}))
			}
		}
	}()
	if _, err := svc.Send(n.ID, nodeproto.CapStatus, json.RawMessage(`{}`), 5*time.Second); err != nil {
		t.Fatalf("Send on the superseding session: %v", err)
	}
	// The superseded session's teardown must not stomp the new session's
	// presence (the stale path exits AFTER the reconnect stamped online —
	// the node stays online). Poll: the client saw "authed" before the
	// server's presence stamp (a microsecond window).
	deadline := time.Now().Add(2 * time.Second)
	for {
		devs, err := svc.Devices("alice")
		if err == nil && len(devs) == 1 && devs[0].Online {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("node not online after supersede (stale teardown stomp?): %+v %v", devs, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestWSHelloVersionInDeviceView: the hello's version claim reaches the
// device list (the Devices page's update-prompt input) and a pre-0.2 node
// (no field in the hello) stays blank, not zero-shaped. The client sees
// "authed" before the server's post-handshake presence stamp runs (a
// microsecond window), so each read POLLS the list instead of reading
// once (a single read races the stamp — it is not a server bug, nothing
// in production reads that fast).
func TestWSHelloVersionInDeviceView(t *testing.T) {
	svc, n, priv, _, ts := wsTest(t)
	ctx := context.Background()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/node/ws", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close(websocket.StatusNormalClosure, "test done")
	nodeHandshake(t, c, svc, n, priv, n.ID, "9.9.9")
	if v := waitDeviceVersion(t, svc, "9.9.9"); v != "9.9.9" {
		t.Fatalf("version = %q, want 9.9.9 (the hello claim)", v)
	}
	if devs, _ := svc.Devices("alice"); !devs[0].Online {
		t.Fatal("the handshake session should be online")
	}
	// A pre-0.2 node (no version field) reconnects: the claim clears.
	c2, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/node/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close(websocket.StatusNormalClosure, "test done")
	nodeHandshake(t, c2, svc, n, priv, n.ID, "")
	if v := waitDeviceVersion(t, svc, ""); v != "" {
		t.Fatalf("version = %q, want blank for a pre-0.2 node", v)
	}
}

// waitDeviceVersion polls the device list until the single test device's
// reported version equals want (the post-handshake presence-stamp race,
// bounded at 2 s).
func waitDeviceVersion(t *testing.T, svc *Service, want string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		devs, err := svc.Devices("alice")
		if err == nil && len(devs) == 1 && devs[0].Version == want {
			return devs[0].Version
		}
		if time.Now().After(deadline) {
			if err == nil && len(devs) == 1 {
				return devs[0].Version
			}
			t.Fatalf("timed out waiting for device version %q: %v", want, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
