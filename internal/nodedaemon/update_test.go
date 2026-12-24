package nodedaemon

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/nodeproto"
)

// updateTestDaemon builds a daemon pointed at baseURI (http —
// insecure=true, the LAN-test posture). The pubkey is derivable from
// d.priv for fake-server proof checks.
func updateTestDaemon(t *testing.T, baseURI string) *Daemon {
	t.Helper()
	seed, err := NewKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	priv, _, err := stKeypair(seed)
	if err != nil {
		t.Fatal(err)
	}
	return &Daemon{
		dir:      t.TempDir(),
		st:       &State{NodeID: "node-1", KeySeed: seed, BaseURI: baseURI, Caps: []string{nodeproto.CapStatus}},
		priv:     priv,
		insecure: true,
		events:   make(chan nodeproto.Event, 8),
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// fakeUpdateServer serves the version manifest + the nonce-authenticated
// download, verifying the node's proof against pub. payload is the
// "new binary"; manifestVersion and manifestSHA shape the check.
func fakeUpdateServer(t *testing.T, pub ed25519.PublicKey, manifestVersion, manifestSHA string, payload []byte) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	lastNonce := ""
	mux := http.NewServeMux()
	mux.HandleFunc("/api/node/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": manifestVersion,
			"platforms": []map[string]string{
				{"os": runtime.GOOS, "arch": runtime.GOARCH, "file": "bevin-node", "sha256": manifestSHA},
			},
		})
	})
	mux.HandleFunc("/api/node/nonce", func(w http.ResponseWriter, r *http.Request) {
		nonce, _ := nodeproto.NewNonce()
		mu.Lock()
		lastNonce = nonce
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"nonce": nonce})
	})
	mux.HandleFunc("/api/node/update", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		want := lastNonce
		mu.Unlock()
		if q.Get("node_id") != "node-1" || q.Get("nonce") != want ||
			nodeproto.VerifyClient(pub, q.Get("sig"), q.Get("nonce"), q.Get("node_id")) != nil {
			http.Error(w, "bad proof", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Node-Version", manifestVersion)
		w.Header().Set("X-Node-SHA256", manifestSHA)
		_, _ = w.Write(payload)
	})
	return httptest.NewServer(mux)
}

func TestCheckUpdateDecisions(t *testing.T) {
	payload := []byte("fake new binary")
	sum := sha256Hex(payload)
	for _, tc := range []struct {
		name        string
		manifestVer string
		wantOK      bool
	}{
		{"newer", "99.0.0", true},
		{"current", nodeproto.NodeVersion, false},
		{"older (no downgrade)", "0.0.1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := updateTestDaemon(t, "")
			srv := fakeUpdateServer(t, probe.priv.Public().(ed25519.PublicKey), tc.manifestVer, sum, payload)
			defer srv.Close()
			probe.st.BaseURI = srv.URL
			target, gotSHA, ok, err := probe.checkUpdate(context.Background())
			if err != nil {
				t.Fatalf("checkUpdate: %v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if tc.wantOK && (target != tc.manifestVer || gotSHA != sum) {
				t.Fatalf("target=%q sha=%q, want %q/%q", target, gotSHA, tc.manifestVer, sum)
			}
		})
	}
}

func TestDownloadUpdateStagesAndVerifies(t *testing.T) {
	payload := []byte("fake new binary bytes")
	sum := sha256Hex(payload)
	d := updateTestDaemon(t, "")
	srv := fakeUpdateServer(t, d.priv.Public().(ed25519.PublicKey), "99.0.0", sum, payload)
	defer srv.Close()
	d.st.BaseURI = srv.URL
	staged, err := d.downloadUpdate(context.Background(), "99.0.0", sum)
	if err != nil {
		t.Fatalf("downloadUpdate: %v", err)
	}
	defer os.Remove(staged)
	got, err := os.ReadFile(staged)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("staged %d bytes, want %d", len(got), len(payload))
	}
	// A wrong expected digest refuses the install and cleans up.
	if _, err := d.downloadUpdate(context.Background(), "99.0.0", strings.Repeat("0", 64)); err == nil {
		t.Fatal("want SHA mismatch error, got none")
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatal("staged file must be removed on digest mismatch")
	}
}

func TestSwapBinary(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "bevin-node.exe")
	staged := exe + ".update"
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := swapBinary(exe, staged); err != nil {
		t.Fatalf("swapBinary: %v", err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new" {
		t.Fatalf("exe = %q, want new", b)
	}
	if b, _ := os.ReadFile(exe + ".prev"); string(b) != "old" {
		t.Fatalf(".prev = %q, want old", b)
	}
	// A missing staged file restores the current binary.
	if err := os.WriteFile(exe, []byte("current"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(exe + ".prev")
	if err := swapBinary(exe, filepath.Join(dir, "missing")); err == nil {
		t.Fatal("want error for missing staged file")
	}
	if b, _ := os.ReadFile(exe); string(b) != "current" {
		t.Fatalf("exe = %q after failed swap, want current", b)
	}
}

func TestUpdateMarkerAndOnAuthed(t *testing.T) {
	d := updateTestDaemon(t, "")
	if err := d.writeUpdateMarker("0.2.0", "0.3.0"); err != nil {
		t.Fatal(err)
	}
	m, err := d.readUpdateMarker()
	if err != nil || m.FromVersion != "0.2.0" || m.ToVersion != "0.3.0" {
		t.Fatalf("marker = %+v, err = %v", m, err)
	}
	d.onAuthed()
	if !d.authed.Load() {
		t.Fatal("onAuthed must mark the session")
	}
	if _, err := d.readUpdateMarker(); err == nil {
		t.Fatal("onAuthed must clear the pending marker")
	}
}
