package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/nodebin"
	"github.com/utopiafallen/bevin/internal/nodeproto"
	"github.com/utopiafallen/bevin/internal/nodes"
)

// nodeTestApp builds a test App + a REGULAR user session (the node
// distribution routes are chatGate'd, and the admin does not participate
// as a regular user — the devices surface is a user page).
func nodeTestApp(t *testing.T) *App {
	t.Helper()
	a, srv := testApp(t, config.Email{})
	if _, err := srv.CreateUser("bob", "Bob", "user"); err != nil {
		t.Fatal(err)
	}
	if err := srv.CreateSession("tok-bob", "bob", time.Hour, "test"); err != nil {
		t.Fatal(err)
	}
	return a
}

// TestNodeInfo: the wizard's one read — the embedded matrix + version
// (the OS selector is bounded by the matrix; the version is the
// update-prompt's "server's copy" side).
func TestNodeInfo(t *testing.T) {
	a := nodeTestApp(t)
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/node/info", "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body=%s", w.Code, w.Body.String())
	}
	var info struct {
		Version   string             `json:"version"`
		Platforms []nodebin.Platform `json:"platforms"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info.Version != nodeproto.NodeVersion {
		t.Fatalf("version = %q, want the node's own constant %q", info.Version, nodeproto.NodeVersion)
	}
	seen := map[string]bool{}
	for _, p := range info.Platforms {
		if p.OS == "" || p.Arch == "" || p.File == "" {
			t.Fatalf("malformed platform: %+v", p)
		}
		seen[p.OS+"/"+p.Arch] = true
	}
	if !seen["windows/amd64"] || !seen["linux/amd64"] {
		t.Fatalf("matrix = %v, want windows/amd64 + linux/amd64", seen)
	}
}

// TestNodeDownload: the served bytes are the embedded copy, byte-exact
// (with the platform's executable magic + the download filename), and an
// unembedded platform is a clean 404 (the wizard says "not yet
// supported", not a 500-mystery).
func TestNodeDownload(t *testing.T) {
	a := nodeTestApp(t)
	for _, tc := range []struct {
		os, arch, file string
	}{
		{"windows", "amd64", "bevin-node.exe"},
		{"linux", "amd64", "bevin-node"},
	} {
		w := httptest.NewRecorder()
		a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/node/download?os="+tc.os+"&arch="+tc.arch, "tok-bob", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s/%s: code = %d body=%s", tc.os, tc.arch, w.Code, w.Body.String())
		}
		if got := w.Header().Get("Content-Disposition"); !strings.Contains(got, tc.file) {
			t.Fatalf("%s/%s: Content-Disposition = %q, want %q", tc.os, tc.arch, got, tc.file)
		}
		got, err := io.ReadAll(w.Body)
		if err != nil {
			t.Fatal(err)
		}
		want, err := nodebin.Bytes(tc.os, tc.arch)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s/%s: served %d bytes, embedded %d (the bytes must be the embedded copy)", tc.os, tc.arch, len(got), len(want))
		}
	}
	// An unembedded platform: 404 with the structured error.
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/node/download?os=darwin&arch=amd64", "tok-bob", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("darwin: code = %d body=%s, want 404", w.Code, w.Body.String())
	}
}

// TestNodeVersionManifest: the public self-update manifest — version +
// per-platform digests, no session (a node polls it unauthenticated; the
// digest is what its download is verified against).
func TestNodeVersionManifest(t *testing.T) {
	a, _ := testApp(t, config.Email{})
	r := httptest.NewRequest(http.MethodGet, "/api/node/version", nil)
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body=%s", w.Code, w.Body.String())
	}
	var m struct {
		Version   string `json:"version"`
		Platforms []struct {
			OS, Arch, File, SHA256 string
		} `json:"platforms"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m.Version != nodeproto.NodeVersion {
		t.Fatalf("version = %q, want %q", m.Version, nodeproto.NodeVersion)
	}
	if len(m.Platforms) == 0 {
		t.Fatal("no platforms in manifest")
	}
	for _, p := range m.Platforms {
		want, err := nodebin.SHA256(p.OS, p.Arch)
		if err != nil {
			t.Fatal(err)
		}
		if p.SHA256 != want {
			t.Fatalf("%s/%s: sha256 = %q, want %q", p.OS, p.Arch, p.SHA256, want)
		}
	}
}

// TestNodeUpdateDownloadAuth: the self-update download is node-key
// authenticated — a single-use nonce + Ed25519 proof, no session. The
// happy path serves the embedded bytes; a reused nonce, a bad proof,
// and an unknown node are refused.
func TestNodeUpdateDownloadAuth(t *testing.T) {
	a, srv := testApp(t, config.Email{})
	// testApp builds the App struct directly; wire the node control plane
	// the real constructor installs (handlers read it per request).
	a.nodeSrv = nodes.NewService(a.dataDir, srv)
	if _, err := srv.CreateUser("bob", "Bob", "user"); err != nil {
		t.Fatal(err)
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	pairCode, _ := a.nodeSrv.PairRequest("bob")
	n, err := a.nodeSrv.Pair(pairCode, "desk", "windows", nodeproto.AllCaps, base64.StdEncoding.EncodeToString(pub))
	if err != nil {
		t.Fatalf("pair: %v", err)
	}

	nonce := func(nodeID string) (string, int) {
		body, _ := json.Marshal(map[string]string{"node_id": nodeID})
		r := httptest.NewRequest(http.MethodPost, "/api/node/nonce", bytes.NewReader(body))
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			return "", w.Code
		}
		var out struct {
			Nonce string `json:"nonce"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out.Nonce, w.Code
	}
	download := func(nodeID, nonce, sig, os, arch string) *httptest.ResponseRecorder {
		q := url.Values{
			"os": {os}, "arch": {arch}, "node_id": {nodeID}, "nonce": {nonce}, "sig": {sig},
		}
		r := httptest.NewRequest(http.MethodGet, "/api/node/update?"+q.Encode(), nil)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return w
	}

	// Happy path: valid proof serves the embedded bytes + headers.
	nc, code := nonce(n.ID)
	if code != http.StatusOK || nc == "" {
		t.Fatalf("nonce: code=%d nonce=%q", code, nc)
	}
	sig, err := nodeproto.SignClient(priv, nc, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	w := download(n.ID, nc, sig, "windows", "amd64")
	if w.Code != http.StatusOK {
		t.Fatalf("download: code = %d body=%s", w.Code, w.Body.String())
	}
	want, _ := nodebin.Bytes("windows", "amd64")
	if got, _ := io.ReadAll(w.Body); !bytes.Equal(got, want) {
		t.Fatalf("downloaded %d bytes, want the embedded %d", len(got), len(want))
	}
	if got := w.Header().Get("X-Node-Version"); got != nodeproto.NodeVersion {
		t.Fatalf("X-Node-Version = %q, want %q", got, nodeproto.NodeVersion)
	}
	// Reused nonce: burned on first presentation.
	if w := download(n.ID, nc, sig, "windows", "amd64"); w.Code != http.StatusUnauthorized {
		t.Fatalf("reused nonce: code = %d, want 401", w.Code)
	}
	// Bad proof with a fresh nonce: 403.
	nc2, _ := nonce(n.ID)
	bad, _ := nodeproto.SignClient(priv, nc2, "some-other-node")
	if w := download(n.ID, nc2, bad, "windows", "amd64"); w.Code != http.StatusForbidden {
		t.Fatalf("bad proof: code = %d, want 403", w.Code)
	}
	// Unknown node: nonce issue is 404.
	if _, code := nonce("no-such-node"); code != http.StatusNotFound {
		t.Fatalf("unknown node nonce: code = %d, want 404", code)
	}
}
