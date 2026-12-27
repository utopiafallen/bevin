// state.go — the node's on-disk state (the BEVIN NODE design, settled
// layout): the keypair + pinned server key (state.json), the launch
// shortcuts, the connector list, the working directories, the audit log, and the
// connector-facing descriptor (node.json, rewritten on every start).
//
// Everything lives in ONE directory, 0600: %LOCALAPPDATA%\bevin (windows)
// or $XDG_CONFIG_HOME/bevin | ~/.config/bevin (linux). The machine is the
// source of truth for its own state (the disk-is-truth philosophy) — the
// server never stores node-local state.
package nodedaemon

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// State is state.json: the node's identity (the private key never leaves
// this file — the server stores only the public key).
type State struct {
	NodeID     string `json:"node_id"`
	KeySeed    string `json:"key_seed"`   // base64, 32 bytes
	ServerPub  string `json:"server_pub"` // base64, 32 bytes — PINNED at pairing
	BaseURI    string `json:"base_uri"`
	EventToken string `json:"event_token"` // base64, 32 bytes — the local event port's bearer token (stable; generated at pairing)
	// Caps is the node's OWN capability mask (the settled design: the
	// machine is the authority on its grants). It is FilterCaps(requested)
	// — the same set the server stored at pairing — and the dispatch path
	// refuses anything outside it.
	Caps []string `json:"caps"`
}

// Keypair derives the Ed25519 keys from the stored seed.
func (s *State) Keypair() (ed25519.PrivateKey, ed25519.PublicKey, error) {
	seed, err := base64.StdEncoding.DecodeString(s.KeySeed)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, nil, errors.New("corrupt node state: bad key seed")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	return priv, priv.Public().(ed25519.PublicKey), nil
}

// ServerPubKey decodes the pinned server public key.
func (s *State) ServerPubKey() (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(s.ServerPub)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("corrupt node state: bad server public key")
	}
	return ed25519.PublicKey(b), nil
}

// Dir resolves the node's state dir (the --data override wins).
func Dir(override string) (string, error) {
	if override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", err
		}
		return abs, nil
	}
	switch runtime.GOOS {
	case "windows":
		if l, ok := os.LookupEnv("LOCALAPPDATA"); ok && l != "" {
			return filepath.Join(l, "bevin"), nil
		}
		return "", errors.New("LOCALAPPDATA is not set")
	default:
		if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
			return filepath.Join(x, "bevin"), nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".config", "bevin"), nil
	}
}

// LoadState reads state.json (pairing must have run first).
func LoadState(dir string) (*State, error) {
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if os.IsNotExist(err) {
		return nil, errors.New("not paired — run: bevin-node --server <url> --pair <code> --name <name>")
	}
	if err != nil {
		return nil, err
	}
	st := &State{}
	if err := json.Unmarshal(b, st); err != nil {
		return nil, fmt.Errorf("corrupt state.json: %w", err)
	}
	if st.NodeID == "" || st.KeySeed == "" || st.ServerPub == "" || st.BaseURI == "" {
		return nil, errors.New("corrupt state.json: missing fields")
	}
	return st, nil
}

// SaveState writes state.json (0600).
func SaveState(dir string, st *State) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "state.json"), b, 0o600)
}

// --- the node's local configuration ---------------------------------------

// Shortcut is one named launch entry (the agent may add them — the settled
// design; the oversight surface is the devices page + the local files).
type Shortcut struct {
	Name     string `json:"name"`
	Command  string `json:"command"`
	Template string `json:"template,omitempty"` // the command line with an {args} placeholder (launch's args fill it)
}

// Shortcuts live in shortcuts.json as a plain list (loaded + saved under
// the daemon's config mutex — see daemon.go).

// loadShortcuts reads shortcuts.json (missing = empty).
func loadShortcuts(dir string) ([]Shortcut, error) {
	b, err := os.ReadFile(filepath.Join(dir, "shortcuts.json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Shortcut
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("corrupt shortcuts.json: %w", err)
	}
	return out, nil
}

// saveShortcuts writes shortcuts.json (0600).
func saveShortcuts(dir string, list []Shortcut) error {
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "shortcuts.json"), b, 0o600)
}

// Connector is one loopback app connector (the standardized interface:
// GET /bevin/info + POST /bevin/invoke on 127.0.0.1:<port>).
type Connector struct {
	Name    string `json:"name"`
	Port    int    `json:"port"`
	Process string `json:"process,omitempty"` // optional presence hint (a process name)
}

func loadConnectors(dir string) ([]Connector, error) {
	b, err := os.ReadFile(filepath.Join(dir, "connectors.json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Connector
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("corrupt connectors.json: %w", err)
	}
	return out, nil
}

// WorkingDirs is files.json: the directories the file capability may work
// in (containment is enforced per call). The node state directory is
// always one of them — see ensureStateWorkingDir — so connector setup
// never needs a manual first step. This is a working-directory guard
// against the agent straying, not a sandbox: launch shortcuts and
// connectors run as the user with full access.
type WorkingDirs struct {
	Dirs []string `json:"dirs"`
}

func loadWorkingDirs(dir string) (*WorkingDirs, error) {
	b, err := os.ReadFile(filepath.Join(dir, "files.json"))
	if os.IsNotExist(err) {
		return &WorkingDirs{}, nil
	}
	if err != nil {
		return nil, err
	}
	wd := &WorkingDirs{}
	if err := json.Unmarshal(b, &wd); err != nil {
		return nil, fmt.Errorf("corrupt files.json: %w", err)
	}
	return wd, nil
}

// saveWorkingDirs writes files.json (0600).
func saveWorkingDirs(dir string, wd *WorkingDirs) error {
	if wd.Dirs == nil {
		wd.Dirs = []string{}
	}
	b, err := json.MarshalIndent(wd, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "files.json"), b, 0o600)
}

// ensureStateWorkingDir adds the node state directory itself to the
// working directories (idempotent, preserves existing entries). Called
// on daemon startup so a fresh or re-paired node is usable immediately.
func ensureStateWorkingDir(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	abs = filepath.Clean(abs)
	wd, err := loadWorkingDirs(dir)
	if err != nil {
		return err
	}
	for _, existing := range wd.Dirs {
		if filepath.Clean(existing) == abs {
			return nil
		}
	}
	wd.Dirs = append(wd.Dirs, abs)
	return saveWorkingDirs(dir, wd)
}

// Descriptor is node.json: what a locally-installed connector needs to
// reach this node's loopback event port. Rewritten on EVERY start (the
// event port is random per start — the DevToolsActivePort precedent); the
// token is stable (from state.json).
type Descriptor struct {
	NodeID    string `json:"node_id"`
	EventPort int    `json:"event_port"`
	Token     string `json:"token"`
	Server    string `json:"server"`
}

func writeDescriptor(dir string, d *Descriptor) error {
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "node.json"), b, 0o600)
}

// NewEventToken generates the stable local event-port token (pairing time).
func NewEventToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// NewKeySeed generates an Ed25519 seed (pairing time).
func NewKeySeed() (string, error) {
	b := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// wsURL converts the server base URI to its WS URL (http→ws, https→wss).
func wsURL(baseURI string) (string, error) {
	u := strings.TrimSuffix(baseURI, "/")
	switch {
	case strings.HasPrefix(u, "https://"):
		return "wss://" + strings.TrimPrefix(u, "https://") + "/api/node/ws", nil
	case strings.HasPrefix(u, "http://"):
		return "ws://" + strings.TrimPrefix(u, "http://") + "/api/node/ws", nil
	default:
		return "", errors.New("server base URI must start with http:// or https://")
	}
}
