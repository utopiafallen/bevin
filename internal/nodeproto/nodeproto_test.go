package nodeproto

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"reflect"
	"testing"
)

func testKeypair(t *testing.T) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv, pub
}

// TestHandshakeRoundtrip exercises the 4-message handshake in full: the
// node proves its identity over the fresh nonce, the server proves itself
// over the nonce + session id, and each side verifies against the key it
// registered/pinned.
func TestHandshakeRoundtrip(t *testing.T) {
	serverPriv, serverPub := testKeypair(t)
	nodePriv, nodePub := testKeypair(t)
	nodeID, _ := NewID()
	nonce, _ := NewNonce()
	sid, _ := NewSessionID()

	// (2→3) the node's proof, verified by the server (its registered pubkey).
	sig, err := SignClient(nodePriv, nonce, nodeID)
	if err != nil {
		t.Fatalf("SignClient: %v", err)
	}
	if err := VerifyClient(nodePub, sig, nonce, nodeID); err != nil {
		t.Fatalf("VerifyClient: %v", err)
	}
	// (4) the server's proof, verified by the node (its pinned server pubkey).
	sig2, err := SignServer(serverPriv, nonce, sid, nodeID)
	if err != nil {
		t.Fatalf("SignServer: %v", err)
	}
	if err := VerifyServer(serverPub, sig2, nonce, sid, nodeID); err != nil {
		t.Fatalf("VerifyServer: %v", err)
	}
}

// TestHandshakeReplayAcrossSessions is the plan's replay test: a signature
// captured in session A must fail in session B. The server issues a FRESH
// nonce per session, so a replayed auth_resp is bound to a nonce the
// current session never issued — and the server's own proof is bound to
// the session id, so a replayed "authed" frame fails the node's check the
// same way.
func TestHandshakeReplayAcrossSessions(t *testing.T) {
	serverPriv, serverPub := testKeypair(t)
	nodePriv, nodePub := testKeypair(t)
	nodeID, _ := NewID()
	nonceA, _ := NewNonce()
	nonceB, _ := NewNonce()
	sidA, _ := NewSessionID()
	sidB, _ := NewSessionID()

	// Session A's node proof, replayed in session B (new nonce) → rejected.
	sigA, _ := SignClient(nodePriv, nonceA, nodeID)
	if err := VerifyClient(nodePub, sigA, nonceB, nodeID); err == nil {
		t.Fatal("replayed node proof accepted under a different nonce")
	}
	// Session A's server proof, replayed in session B (new session id) → rejected.
	sigA2, _ := SignServer(serverPriv, nonceA, sidA, nodeID)
	if err := VerifyServer(serverPub, sigA2, nonceB, sidB, nodeID); err == nil {
		t.Fatal("replayed server proof accepted under a different session")
	}
	// And the nonce itself is session-bound on the server side too:
	if err := VerifyClient(nodePub, sigA, nonceA, nodeID); err != nil {
		t.Fatalf("the original signature must still verify under its own session: %v", err)
	}
}

// TestHandshakeWrongKey: a signature from an attacker's key fails both
// verification directions (a stolen node id is useless without the key).
func TestHandshakeWrongKey(t *testing.T) {
	_, nodePub := testKeypair(t)
	attackerPriv, _ := testKeypair(t)
	nodeID, _ := NewID()
	nonce, _ := NewNonce()
	sig, _ := SignClient(attackerPriv, nonce, nodeID)
	if err := VerifyClient(nodePub, sig, nonce, nodeID); err == nil {
		t.Fatal("attacker's signature verified against the node's public key")
	}
}

// TestSigInputBinding: each bound component participates in the signed
// bytes (toggling any of nonce / node / session changes the target).
func TestSigInputBinding(t *testing.T) {
	nonce, _ := NewNonce()
	nonce2, _ := NewNonce()
	inA, err := ClientSigInput(nonce, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	inB, _ := ClientSigInput(nonce, "node-b")
	inC, _ := ClientSigInput(nonce2, "node-a")
	if bytes.Equal(inA, inB) || bytes.Equal(inA, inC) {
		t.Fatal("signature input does not bind all components")
	}
	sa, _ := ServerSigInput(nonce, "sess-a", "node-a")
	sb, _ := ServerSigInput(nonce, "sess-b", "node-a")
	if bytes.Equal(sa, sb) {
		t.Fatal("server signature input does not bind the session id")
	}
}

func TestFilterCaps(t *testing.T) {
	got := FilterCaps([]string{CapStatus, "bogus", CapScreen, CapStatus, "", CapApp})
	want := []string{CapStatus, CapScreen, CapApp} // order kept, invalid + dupes dropped
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FilterCaps = %v, want %v", got, want)
	}
	if got := FilterCaps(nil); len(got) != 0 {
		t.Fatalf("FilterCaps(nil) = %v, want empty", got)
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.3.0", "0.2.0", 1},
		{"0.2.0", "0.3.0", -1},
		{"0.3.0", "0.3.0", 0},
		{"1.0.0", "0.9.9", 1},
		{"0.10.0", "0.9.0", 1}, // numeric, not lexical
		{"0.3", "0.3.0", 0},    // missing segment = 0
		{"v0.4.1", "0.4.0", 1},
		{"", "0.1.0", -1}, // blank (pre-0.2 node) is older than anything
		{"0.3.0", "", 1},
		{"", "", 0},
	}
	for _, tc := range cases {
		if got := CompareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
