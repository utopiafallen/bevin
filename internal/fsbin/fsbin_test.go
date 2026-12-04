package fsbin

import "testing"

// TestEmbedded is a sanity guard on the embed: the helper must be a real
// executable (a plausible size + an executable magic), not an empty or
// stub file left behind when the build step that produces
// internal/fsbin/bevin-fs is skipped.
func TestEmbedded(t *testing.T) {
	b := Bytes()
	if len(b) < 1<<20 {
		t.Fatalf("embedded bevin-fs is %d bytes — too small to be the helper (did the embed-fs build step run?)", len(b))
	}
	switch {
	case b[0] == 0x7f && b[1] == 'E' && b[2] == 'L' && b[3] == 'F': // ELF (linux)
	case b[0] == 'M' && b[1] == 'Z': // PE (windows)
	default:
		t.Fatalf("embedded bevin-fs has no executable magic: % x", b[:4])
	}
}
