// Package nodebin carries the bevin-node binaries INSIDE the bevin
// server: the
// server is a single-binary deploy, and it is also the distribution
// channel for the node — the Devices page serves the user's platform
// copy to download, and compares the node's reported version against
// this embedded copy's version (the update prompt).
//
// The one twist versus the fsbin helper: bevin-fs runs on the SERVER'S
// host (embedded for the server's own GOOS), but bevin-node runs on the
// USER'S desktop — usually a different platform than the server (a
// Linux/WSL server + a Windows desktop is the canonical case). So this
// package embeds the node's PLATFORM MATRIX (windows-amd64 +
// linux-amd64 today; darwin/arm64 are one line each when the matrix
// grows), not the server's platform. The cost is ~23 MB of static node
// binaries in the server image — accepted: the wizard's point is a
// self-contained setup with no release pipeline in between.
//
// The build MUST produce both files first (make embed-node) — a server
// build without them does not compile. That is deliberate: a server
// that could not hand its user a node binary is a server with a broken
// Devices page, so the dependency is a hard one (the fsbin precedent).
package nodebin

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"sync"

	"github.com/utopiafallen/bevin/internal/nodeproto"
)

// ErrPlatform is the not-embedded error (the endpoint maps it to 404).
var ErrPlatform = errors.New("no embedded bevin-node for this platform (embedded matrix: windows/amd64, linux/amd64)")

//go:embed bevin-node-windows-amd64.exe
var windowsAMD64 []byte

//go:embed bevin-node-linux-amd64
var linuxAMD64 []byte

// Platform is one embeddable node build.
type Platform struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
	File string `json:"file"` // the download filename (the .exe stays .exe)
}

// Platforms lists the embedded node matrix (the wizard's OS selector is
// bounded by this — "macOS: not yet supported" is a fact, not a promise).
func Platforms() []Platform {
	return []Platform{
		{OS: "windows", Arch: "amd64", File: "bevin-node.exe"},
		{OS: "linux", Arch: "amd64", File: "bevin-node"},
	}
}

// Bytes returns the embedded node binary for the platform (unsupported =
// ErrPlatform — the endpoint maps it to 404, the wizard says
// "not yet supported", no 404-mystery).
func Bytes(os, arch string) ([]byte, error) {
	switch {
	case os == "windows" && arch == "amd64":
		return windowsAMD64, nil
	case os == "linux" && arch == "amd64":
		return linuxAMD64, nil
	}
	return nil, ErrPlatform
}

// Version is the EMBEDDED copy's version — the same constant the node
// binary reports in its hello (nodeproto.NodeVersion), so the comparison
// on the Devices page ("your node is older than the server's copy")
// compares like with like by construction.
func Version() string { return nodeproto.NodeVersion }

// SHA256 returns the hex digest of the embedded binary for the platform
// (ErrPlatform when unembedded). The node self-update verifies a download
// against the digest the public version endpoint advertises — computed
// once per platform (hashing ~12 MB per request is not free).
var sha256Cache sync.Map // "os/arch" -> hex digest

func SHA256(os, arch string) (string, error) {
	key := os + "/" + arch
	if v, ok := sha256Cache.Load(key); ok {
		return v.(string), nil
	}
	b, err := Bytes(os, arch)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	d := hex.EncodeToString(sum[:])
	sha256Cache.Store(key, d)
	return d, nil
}
