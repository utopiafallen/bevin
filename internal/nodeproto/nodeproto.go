// Package nodeproto is the shared wire protocol between the bevin server and
// a bevin node: the frame types, the
// handshake signatures, and the capability names. Both binaries import it
// (server: internal/nodes; node: internal/nodedaemon) — it is pure (no I/O)
// and stays that way so the protocol is trivially reviewable.
//
// Every frame is a single JSON object per WebSocket text message; the "t"
// field discriminates. The handshake is mutual Ed25519 with a FRESH server
// nonce per session (the replay defense): the server challenges, the node
// proves key possession over the challenge, and the node verifies the
// server's signature against the key it pinned at pairing.
package nodeproto

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// Version is the protocol version (v1 from day one — the connector store
// needs a stable contract).
const Version = 1

// NodeVersion is the node BINARY's version (distinct from the protocol
// Version above): the daemon reports it in its hello, the server's
// Devices page compares it against the embedded copy's version (the
// update prompt), and cmd/bevin-node's --version prints it. ONE constant
// both binaries share — the embedded copy and the running node can never
// disagree about what "the server's version" is.
const NodeVersion = "0.2.0"

// Frame types (the "t" field).
const (
	TypeHello    = "hello"
	TypeAuth     = "auth"
	TypeAuthResp = "auth_resp"
	TypeAuthed   = "authed"
	TypeCmd      = "cmd"
	TypeRes      = "res"
	TypeEvent    = "event"
	TypeHB       = "hb"
	TypeBye      = "bye"
)

// Event kinds.
const (
	EventJob      = "job"
	EventPresence = "presence"
)

// Capability names (the "cap" field of cmd frames). The node enforces its
// own mask; the server filters its routing too (defense in depth).
const (
	CapStatus     = "status"
	CapLaunch     = "launch"
	CapApp        = "app"
	CapScreen     = "screen"
	CapFile       = "file"
	CapShortcuts  = "shortcuts"
	CapFilePolicy = "filepolicy"
)

// ValidCaps is the full set of grantable capabilities.
var ValidCaps = map[string]bool{
	CapStatus:     true,
	CapLaunch:     true,
	CapApp:        true,
	CapScreen:     true,
	CapFile:       true,
	CapShortcuts:  true,
	CapFilePolicy: true,
}

// AllCaps is every grantable capability (pairing's default when the user
// requests nothing).
var AllCaps = []string{CapStatus, CapLaunch, CapApp, CapScreen, CapFile, CapShortcuts, CapFilePolicy}

// FilterCaps keeps only the grantable caps, preserving order and dropping
// duplicates (pairing intersects the requested set with this).
func FilterCaps(caps []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range caps {
		if ValidCaps[c] && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// NewID returns a random 24-hex id (the conversation-id convention).
func NewID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// NewNonce returns the per-session challenge: 32 random bytes, base64.
func NewNonce() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// NewSessionID returns the per-session id: 16 random bytes, base64.
func NewSessionID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// SigInput builds the exact bytes a handshake signature covers. The nonce
// must decode to its raw bytes first (signing the raw bytes, not the base64
// text — a textual change of the base64 would not change the signature
// target otherwise).
func SigInput(nonce string, more ...string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(nonce)
	if err != nil {
		return nil, fmt.Errorf("malformed nonce: %w", err)
	}
	out := append([]byte(nil), raw...)
	for _, m := range more {
		out = append(out, m...)
	}
	return out, nil
}

// ClientSigInput is the signed string for the node's proof: nonce || nodeID.
func ClientSigInput(nonce, nodeID string) ([]byte, error) {
	return SigInput(nonce, nodeID)
}

// ServerSigInput is the signed string for the server's proof:
// nonce || sessionID || nodeID (the session id binds the proof to THIS
// session).
func ServerSigInput(nonce, sessionID, nodeID string) ([]byte, error) {
	return SigInput(nonce, sessionID, nodeID)
}

// Sign signs input with priv, base64-encoded.
func Sign(priv ed25519.PrivateKey, input []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, input))
}

// Verify checks a base64 signature over input against pub.
func Verify(pub ed25519.PublicKey, sig string, input []byte) error {
	raw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		return errors.New("malformed signature")
	}
	if len(raw) != ed25519.SignatureSize {
		return errors.New("bad signature length")
	}
	if !ed25519.Verify(pub, input, raw) {
		return errors.New("signature mismatch")
	}
	return nil
}

// SignClient / VerifyClient are the node's handshake proof
// (sig over nonce || node_id).
func SignClient(priv ed25519.PrivateKey, nonce, nodeID string) (string, error) {
	in, err := ClientSigInput(nonce, nodeID)
	if err != nil {
		return "", err
	}
	return Sign(priv, in), nil
}

func VerifyClient(pub ed25519.PublicKey, sig, nonce, nodeID string) error {
	in, err := ClientSigInput(nonce, nodeID)
	if err != nil {
		return err
	}
	return Verify(pub, sig, in)
}

// SignServer / VerifyServer are the server's handshake proof
// (sig over nonce || session_id || node_id).
func SignServer(priv ed25519.PrivateKey, nonce, sessionID, nodeID string) (string, error) {
	in, err := ServerSigInput(nonce, sessionID, nodeID)
	if err != nil {
		return "", err
	}
	return Sign(priv, in), nil
}

func VerifyServer(pub ed25519.PublicKey, sig, nonce, sessionID, nodeID string) error {
	in, err := ServerSigInput(nonce, sessionID, nodeID)
	if err != nil {
		return err
	}
	return Verify(pub, sig, in)
}

// --- frames (JSON) ---------------------------------------------------------

// Hello is the node's first frame: an identity claim (no proof yet — the
// proof follows the server's challenge).
type Hello struct {
	T       string `json:"t"`
	V       int    `json:"v"`
	NodeID  string `json:"node_id"`
	OS      string `json:"os"`
	Name    string `json:"name"`
	Version string `json:"version,omitempty"` // the node binary's version (NodeVersion; blank on pre-0.2 nodes)
}

// Auth is the server's challenge (the FRESH per-session nonce).
type Auth struct {
	T     string `json:"t"`
	Nonce string `json:"nonce"`
}

// AuthResp is the node's proof (Ed25519 over nonce || node_id).
type AuthResp struct {
	T   string `json:"t"`
	Sig string `json:"sig"`
}

// Authed is the server's proof + the session id (the node verifies the
// signature against the key it pinned at pairing).
type Authed struct {
	T         string `json:"t"`
	SessionID string `json:"session_id"`
	Sig       string `json:"sig"`
}

// Cmd is a server→node capability invocation. ONE in-flight command per
// node (the hub serializes: one command in flight at a time).
type Cmd struct {
	T         string          `json:"t"`
	ID        string          `json:"id"`
	Cap       string          `json:"cap"`
	Args      json.RawMessage `json:"args"`
	TimeoutMS int64           `json:"timeout_ms"`
}

// Res is the node's reply to a Cmd. The node enforces its own timeout (it
// does not trust server timing) and answers {OK:false, Error:"timeout"}.
type Res struct {
	T      string          `json:"t"`
	ID     string          `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// Event is an unsolicited node→server frame.
type Event struct {
	T string `json:"t"`
	// Kind is EventJob | EventPresence.
	Kind string `json:"kind"`
	// EventJob fields (a connector's long op finished).
	Connector  string `json:"connector,omitempty"`
	Capability string `json:"capability,omitempty"`
	Job        string `json:"job,omitempty"`
	Summary    string `json:"summary,omitempty"`
	// EventPresence fields.
	Presence *Presence `json:"presence,omitempty"`
}

// Presence is the node's self-report (on connect + periodic + on change).
type Presence struct {
	Procs      []Proc      `json:"procs,omitempty"`
	Connectors []Connector `json:"connectors,omitempty"`
	Shortcuts  []Shortcut  `json:"shortcuts,omitempty"`
}

// Proc is one running process (name-bounded; the full list is capped).
type Proc struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
}

// Connector is one loopback app connector's liveness.
type Connector struct {
	Name         string   `json:"name"`
	Up           bool     `json:"up"`
	Port         int      `json:"port,omitempty"`
	App          string   `json:"app,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// Shortcut is one named launch entry.
type Shortcut struct {
	Name    string `json:"name"`
	Command string `json:"command"`
}

// HB is the keepalive (every 20 s, both directions).
type HB struct {
	T  string `json:"t"`
	TS int64  `json:"ts"`
}

// Bye is a clean close (either side).
type Bye struct {
	T      string `json:"t"`
	Reason string `json:"reason,omitempty"`
}
