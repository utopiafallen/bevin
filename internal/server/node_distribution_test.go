package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/nodebin"
	"github.com/utopiafallen/bevin/internal/nodeproto"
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

// TestNodeDownloadRequiresSession: the distribution channel is session-
// gated (anonymous multi-MB downloads buy nothing).
func TestNodeDownloadRequiresSession(t *testing.T) {
	a, _ := testApp(t, config.Email{})
	r := httptest.NewRequest(http.MethodGet, "/api/node/download?os=linux&arch=amd64", nil)
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no session: code = %d, want 401", w.Code)
	}
}
