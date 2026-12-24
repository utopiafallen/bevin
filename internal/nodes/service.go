// Package nodes is the server side of the BEVIN NODE design:
// the node registry's control plane — pairing (single-use 10-minute codes,
// the OAuth state pattern), the server's Ed25519 identity, the connection
// hub (one live session per node, per-node command serialization),
// presence, and job→conversation wake routing.
//
// The wire protocol itself is internal/nodeproto (shared with the node
// binary). The S3 rows live in internal/store (migration v5).
package nodes

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/nodeproto"
	"github.com/utopiafallen/bevin/internal/store"

	"nhooyr.io/websocket"
)

// Sentinel errors (the server handlers map them to HTTP codes; the agent
// tools map them to structured results).
var (
	// ErrCodeInvalid: the pairing code is unknown, expired, or already used.
	ErrCodeInvalid = errors.New("pairing code invalid or expired")
	// ErrNodeOffline: the node has no live session.
	ErrNodeOffline = errors.New("node offline")
	// ErrNodeTimeout: the node did not answer within the command timeout.
	ErrNodeTimeout = errors.New("node command timed out")
	// ErrCapabilityNotGranted: the node's mask does not include the cap
	// (the server's half of the defense — the node enforces its own mask
	// too, and the machine is the authority).
	ErrCapabilityNotGranted = errors.New("capability not granted on this device")
)

// CodeTTL is a pairing code's lifetime (single-use within it).
const CodeTTL = 10 * time.Minute

// maxLiveCodes caps the in-memory code table (pruned on every mint).
const maxLiveCodes = 16

// pairCode is an in-memory single-use pairing code (the OAuth state
// pattern — never persisted).
type pairCode struct {
	handle  string
	expires time.Time
}

// Service is the node control plane (one per server).
type Service struct {
	srv     *store.ServerStore
	dataDir string

	keyOnce sync.Once
	keyMu   sync.Mutex
	priv    ed25519.PrivateKey
	keyErr  error

	codeMu sync.Mutex
	codes  map[string]pairCode

	nonceMu sync.Mutex
	nonces  map[string]nodeNonce // download nonces: single-use, 60 s (the self-update download's proof-of-key)

	hub *Hub

	jobMu sync.Mutex
	jobs  map[string]string // nodeID+"\x00"+job → convID

	wakeMu sync.Mutex
	wake   func(handle, convID, wakeText string)
}

// NewService builds the service. The server key is loaded (or generated)
// lazily on first use (Key/PubKey) — pairing and handshakes are the only
// consumers, and a server that never pairs a node never writes the file.
func NewService(dataDir string, srv *store.ServerStore) *Service {
	s := &Service{
		srv:     srv,
		dataDir: dataDir,
		codes:   map[string]pairCode{},
		nonces:  map[string]nodeNonce{},
		jobs:    map[string]string{},
	}
	s.hub = &Hub{svc: s, conns: map[string]*conn{}, presence: map[string]*presence{}}
	return s
}

// SetJobWake wires the job→conversation wake (the server installs a
// detached turn — the agentMailWake seam pattern; nil in tests that don't
// route wakes).
func (s *Service) SetJobWake(f func(handle, convID, wakeText string)) {
	s.wakeMu.Lock()
	s.wake = f
	s.wakeMu.Unlock()
}

// keyFile is the server's node-handshake identity: <data>/node-server-key.json
// (0600). The key stays on the machine (the settled security design) and
// never in the config (no secrets in the toml).
type serverKeyFile struct {
	Seed    string `json:"seed"`
	Created string `json:"created"`
}

// Key returns the server's Ed25519 private key (loaded or generated).
// A corrupt key file is an ERROR, not a silent regeneration: a regenerated
// key would orphan every paired node's pinned public key (the machines
// would stop trusting the server) — the operator fixes or deletes the file
// consciously.
func (s *Service) Key() (ed25519.PrivateKey, error) {
	s.keyOnce.Do(func() {
		s.keyMu.Lock()
		defer s.keyMu.Unlock()
		s.priv, s.keyErr = s.loadOrCreateKey()
	})
	return s.priv, s.keyErr
}

func (s *Service) loadOrCreateKey() (ed25519.PrivateKey, error) {
	p := filepath.Join(s.dataDir, "node-server-key.json")
	if b, err := os.ReadFile(p); err == nil {
		var f serverKeyFile
		if jerr := json.Unmarshal(b, &f); jerr != nil {
			return nil, fmt.Errorf("corrupt node server key file %s: %w (delete it to regenerate — paired nodes will need re-pairing)", p, jerr)
		}
		seed, derr := base64.StdEncoding.DecodeString(f.Seed)
		if derr != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("corrupt node server key file %s (delete it to regenerate — paired nodes will need re-pairing)", p)
		}
		return ed25519.NewKeyFromSeed(seed), nil
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read node server key file: %w", err)
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, fmt.Errorf("generate node server key: %w", err)
	}
	f := serverKeyFile{Seed: base64.StdEncoding.EncodeToString(seed), Created: nowStamp()}
	b, _ := json.MarshalIndent(f, "", "  ")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		return nil, fmt.Errorf("write node server key file: %w", err)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// PubKeyB64 is the server public key the node pins at pairing (base64).
func (s *Service) PubKeyB64() (string, error) {
	priv, err := s.Key()
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)), nil
}

// codeAlphabet has no lookalike characters (the user types the code).
const codeAlphabet = "abcdefghjkmnpqrstvwxyz23456789"

// PairRequest mints a single-use pairing code for the user (bound to their
// session — the code can only pair a node under THIS user).
func (s *Service) PairRequest(handle string) (string, time.Time) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("pairing code: %v", err))
	}
	var code string
	for _, x := range b {
		code += string(codeAlphabet[x%byte(len(codeAlphabet))])
	}
	exp := time.Now().Add(CodeTTL)
	s.codeMu.Lock()
	s.pruneCodesLocked()
	s.codes[code] = pairCode{handle: handle, expires: exp}
	s.codeMu.Unlock()
	return code, exp
}

// Pair exchanges a pairing code for a new node (the node calls it,
// unauthenticated — the code IS the credential). pubB64 is the node's
// Ed25519 PUBLIC key (base64, 32 bytes): the handshake verifies against
// it, so a malformed key is a pairing failure, not a runtime surprise.
func (s *Service) Pair(code, name, osName string, caps []string, pubB64 string) (*store.Node, error) {
	if name = trimName(name); name == "" || len(name) > 32 {
		return nil, errors.New("name must be 1-32 characters")
	}
	pub, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return nil, errors.New("pubkey must be base64 of a 32-byte Ed25519 public key")
	}
	s.codeMu.Lock()
	pc, ok := s.codes[code]
	if ok {
		delete(s.codes, code) // single-use: consumed whether or not pairing succeeds
	}
	s.codeMu.Unlock()
	if !ok {
		return nil, ErrCodeInvalid
	}
	if time.Now().After(pc.expires) {
		return nil, ErrCodeInvalid
	}
	caps = nodeproto.FilterCaps(caps)
	id, err := nodeproto.NewID()
	if err != nil {
		return nil, err
	}
	n := &store.Node{
		ID:        id,
		Handle:    pc.handle,
		Name:      name,
		PubKey:    base64.StdEncoding.EncodeToString(pub),
		OS:        osName,
		Caps:      caps,
		Status:    "paired",
		LastSeen:  nowStamp(),
		CreatedAt: nowStamp(),
	}
	if err := s.srv.CreateNode(n); err != nil {
		return nil, err
	}
	return n, nil
}

// HasNodes reports whether the user has at least one paired (non-revoked)
// node (the device tools' wire filter).
func (s *Service) HasNodes(handle string) bool {
	n, err := s.srv.CountNodes(handle)
	return err == nil && n > 0
}

// RegisterJob binds (node, job) to the conversation that issued it (the
// job-done event wakes that conversation later).
func (s *Service) RegisterJob(nodeID, job, convID string) {
	s.jobMu.Lock()
	s.jobs[nodeID+"\x00"+job] = convID
	s.jobMu.Unlock()
}

// routeJob is the hub's event sink for job events.
func (s *Service) routeJob(nodeID string, e nodeproto.Event) {
	convID, ok := s.jobLookup(nodeID, e.Job)
	if !ok {
		return // the conversation is gone (or the job was never ours) — the
		// node's audit log keeps the record; the wake is best-effort.
	}
	n, err := s.srv.GetNode(nodeID)
	if err != nil {
		return
	}
	s.wakeMu.Lock()
	wake := s.wake
	s.wakeMu.Unlock()
	if wake == nil {
		return
	}
	summary := e.Summary
	if len(summary) > 300 {
		summary = summary[:300] + "…"
	}
	text := fmt.Sprintf("[device job] %s · %s/%s job %s finished: %s", n.Name, e.Connector, e.Capability, e.Job, summary)
	wake(n.Handle, convID, text)
}

func (s *Service) jobLookup(nodeID, job string) (string, bool) {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	v, ok := s.jobs[nodeID+"\x00"+job]
	return v, ok
}

// Send invokes one capability on one node and waits for the result (or
// timeout). ONE in-flight command per node: the per-conn mutex serializes
// (the environment-is-the-queue rule, generalized — different devices in
// parallel, the same device in order). The server-side mask check runs
// before anything goes out (defense in depth; the node re-checks).
func (s *Service) Send(nodeID, cap string, args json.RawMessage, timeout time.Duration) (*nodeproto.Res, error) {
	c := s.hub.Get(nodeID)
	if c == nil {
		return nil, ErrNodeOffline
	}
	if !c.hasCap(cap) {
		return nil, ErrCapabilityNotGranted
	}
	c.cmdMu.Lock()
	defer c.cmdMu.Unlock()
	if timeout <= 0 {
		timeout = defaultCapTimeout(cap)
	}
	id, err := nodeproto.NewID()
	if err != nil {
		return nil, err
	}
	ch := make(chan *nodeproto.Res, 1)
	c.addPending(id, ch)
	defer c.dropPending(id)
	cmd := nodeproto.Cmd{
		T:         nodeproto.TypeCmd,
		ID:        id,
		Cap:       cap,
		Args:      args,
		TimeoutMS: timeout.Milliseconds(),
	}
	if err := c.write(cmd); err != nil {
		return nil, err
	}
	select {
	case res := <-ch:
		capResult(res)
		return res, nil
	case <-time.After(timeout):
		return nil, ErrNodeTimeout
	}
}

// maxNodeResultBytes bounds one node result the server will carry into a
// conversation. SIZED FOR SCREENS: the settled 64 MiB per-image cap is the
// DECODED PNG size; the result carries it base64-encoded (×4/3 → ~85 MiB)
// inside the JSON envelope, so the transport backstop must clear that —
// never downscale to fit a smaller cap (the settled decision). Everything
// else (launch/app/file) is small, so this also bounds untrusted connector
// output.
const maxNodeResultBytes = 96 << 20

// capResult truncates an oversized result (marker kept so the model knows
// it was cut).
func capResult(res *nodeproto.Res) {
	if res == nil || len(res.Result) <= maxNodeResultBytes {
		return
	}
	res.Result = append(append([]byte{}, res.Result[:maxNodeResultBytes]...), []byte(fmt.Sprintf(` … (truncated: result exceeds %d MiB)`, maxNodeResultBytes>>20))...)
}

// GetNode returns the stored row by id (the self-update download's
// proof target — the pubkey lives on the row).
func (s *Service) GetNode(id string) (*store.Node, error) {
	return s.srv.GetNode(id)
}

// ResolveDevice maps a device NAME to its node for a user (the device
// tools' argument is the name). (nil, nil) = the user has no such device.
func (s *Service) ResolveDevice(handle, name string) (*store.Node, error) {
	return s.srv.FindNodeByHandleName(handle, name)
}

// UpdateNodeName renames a node (the devices page; a taken name is
// store.ErrNodeNameTaken).
func (s *Service) UpdateNodeName(id, name string) error {
	return s.srv.UpdateNodeName(id, name)
}

// SetNodeCaps replaces a node's capability mask (the devices page).
func (s *Service) SetNodeCaps(id string, caps []string) error {
	return s.srv.SetNodeCaps(id, caps)
}

// nodeNonce is an in-memory single-use download nonce (the self-update
// path's challenge — the node signs nonce‖node_id with its Ed25519 key,
// proving key possession without a session cookie).
type nodeNonce struct {
	nodeID  string
	expires time.Time
}

// nonceTTL bounds a download nonce's life (long enough for a LAN round
// trip, short enough that a leaked one is worthless).
const nonceTTL = 60 * time.Second

// IssueNonce mints a single-use download nonce for a node (pruning
// expired ones first).
func (s *Service) IssueNonce(nodeID string) (string, error) {
	nonce, err := nodeproto.NewNonce()
	if err != nil {
		return "", err
	}
	s.nonceMu.Lock()
	defer s.nonceMu.Unlock()
	now := time.Now()
	for k, v := range s.nonces {
		if now.After(v.expires) {
			delete(s.nonces, k)
		}
	}
	s.nonces[nonce] = nodeNonce{nodeID: nodeID, expires: now.Add(nonceTTL)}
	return nonce, nil
}

// ConsumeNonce validates + burns a download nonce: it must exist, be
// unexpired, and belong to nodeID. Presentation burns it (a failed
// signature check after this is still one attempt — no replay window).
func (s *Service) ConsumeNonce(nodeID, nonce string) bool {
	s.nonceMu.Lock()
	defer s.nonceMu.Unlock()
	v, ok := s.nonces[nonce]
	if !ok {
		return false
	}
	delete(s.nonces, nonce)
	return v.nodeID == nodeID && time.Now().Before(v.expires)
}

// UpdateNow asks a live node to self-update (the Devices page's "Update
// now"). The frame is a control message, not a capability — it bypasses
// the cap mask. ErrNodeOffline when the node has no live session.
func (s *Service) UpdateNow(nodeID string) error {
	nc := s.hub.Get(nodeID)
	if nc == nil {
		return ErrNodeOffline
	}
	return nc.write(nodeproto.Update{T: nodeproto.TypeUpdate, Version: nodeproto.NodeVersion})
}

// RefreshCaps pushes a new mask to the LIVE session (a devices-page edit
// applies without a reconnect; a no-op when the node is offline — the
// new mask is in the row, read at the next handshake).
func (s *Service) RefreshCaps(nodeID string, caps []string) {
	s.hub.RefreshCaps(nodeID, caps)
}

// Revoke revokes a node (terminal — re-pairing creates a new node, key
// rotation = re-pair) and closes its live session at once (a revoked
// device keeps no channel open).
func (s *Service) Revoke(id string) error {
	if err := s.srv.RevokeNode(id); err != nil {
		return err
	}
	if c := s.hub.Get(id); c != nil {
		s.hub.Unregister(c)
		s.hub.setOnline(id, false)
		c.close(websocket.StatusPolicyViolation, "revoked")
	}
	return nil
}

// PruneCodesLocked drops expired codes (called under codeMu).
func (s *Service) pruneCodesLocked() {
	if len(s.codes) < maxLiveCodes {
		return
	}
	now := time.Now()
	for k, pc := range s.codes {
		if now.After(pc.expires) {
			delete(s.codes, k)
		}
	}
}

func trimName(name string) string {
	out := make([]rune, 0, len(name))
	for _, r := range name {
		if r >= 32 && r != 127 {
			out = append(out, r)
		}
	}
	return string(out)
}

func nowStamp() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
