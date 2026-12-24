package nodebin

import (
	"bytes"
	"testing"

	"github.com/utopiafallen/bevin/internal/nodeproto"
)

// TestEmbedded is a sanity guard on the embeds (the fsbin precedent):
// each matrix entry must be a real executable (a plausible size + the
// platform's executable magic), not an empty or stub file left behind
// when the build step that produces them (make embed-node) is skipped.
func TestEmbedded(t *testing.T) {
	for _, p := range Platforms() {
		b, err := Bytes(p.OS, p.Arch)
		if err != nil {
			t.Fatalf("Bytes(%s/%s): %v", p.OS, p.Arch, err)
		}
		if len(b) < 5<<20 {
			t.Fatalf("embedded bevin-node %s/%s is %d bytes — too small to be the node (did embed-node run?)", p.OS, p.Arch, len(b))
		}
		switch p.OS {
		case "windows":
			if b[0] != 'M' || b[1] != 'Z' {
				t.Fatalf("embedded bevin-node.exe has no PE magic: % x", b[:4])
			}
		case "linux":
			if b[0] != 0x7f || b[1] != 'E' || b[2] != 'L' || b[3] != 'F' {
				t.Fatalf("embedded bevin-node has no ELF magic: % x", b[:4])
			}
		}
		// Staleness guard: the version constant is compiled verbatim into
		// the binary, so a checkout whose embeds predate a NodeVersion
		// bump (a merge refreshes source only — the embeds are gitignored)
		// fails here instead of silently serving the old node.
		if !bytes.Contains(b, []byte(nodeproto.NodeVersion)) {
			t.Fatalf("embedded bevin-node %s/%s does not contain NodeVersion %q — stale embed (rerun scripts\\build.ps1 without -SkipEmbeds)", p.OS, p.Arch, nodeproto.NodeVersion)
		}
	}
}

// TestVersionTracked: the embedded copy's version IS the node's version
// constant (the Devices page's update prompt compares the node's hello
// claim against Version() — a drift here would flag every node for an
// update that changes nothing).
func TestVersionTracked(t *testing.T) {
	// The node binary's --version and hello report nodeproto.NodeVersion
	// (cmd/bevin-node/main.go + the daemon's hello), so pinning the
	// non-empty shape here is the guard against a silent empty constant.
	if v := Version(); v == "" {
		t.Fatal("embedded node version is empty")
	}
}
