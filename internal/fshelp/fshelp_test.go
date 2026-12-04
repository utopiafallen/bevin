package fshelp

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// roundTrip checks Encode/Decode symmetry (all fields, including empty
// ones and a large binary payload with every byte value).
func TestFrameRoundTrip(t *testing.T) {
	payload := make([]byte, 1<<20)
	for i := range payload {
		payload[i] = byte(i)
	}
	cases := []Frame{
		{Tag: StOK},
		{Tag: OpRead, Path: "/etc/hostname"},
		{Tag: OpWrite, Path: "C:\\data\\x y\\z", Data: payload, Msg: "m"},
		{Tag: StNotFound, Msg: "the path is not there"},
		{Tag: OpPing, Data: []byte{1, 0, 0, 0}},
	}
	for i, f := range cases {
		var buf bytes.Buffer
		if err := f.Encode(&buf); err != nil {
			t.Fatalf("case %d encode: %v", i, err)
		}
		got, err := Decode(&buf)
		if err != nil {
			t.Fatalf("case %d decode: %v", i, err)
		}
		if got.Tag != f.Tag || got.Path != f.Path || got.Msg != f.Msg || !bytes.Equal(got.Data, f.Data) {
			t.Fatalf("case %d: round trip mismatch: got %+v want %+v", i, got, f)
		}
		if buf.Len() != 0 {
			t.Fatalf("case %d: %d trailing bytes", i, buf.Len())
		}
	}
}

// TestFrameBounds rejects absurd lengths (a corrupted header must not
// reserve memory) and a truncated stream.
func TestFrameBounds(t *testing.T) {
	// A header claiming a 2 GiB path must be refused before any
	// allocation.
	var buf bytes.Buffer
	var hdr [17]byte
	hdr[0] = OpRead
	binaryPut(hdr[1:5], 1<<31)
	binaryPut(hdr[13:17], 0)
	if _, err := buf.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(&buf); err == nil {
		t.Fatal("a 2 GiB path length decoded, want a bounds error")
	}
	// A truncated header is an io error, not a panic / huge read.
	if _, err := Decode(bytes.NewReader([]byte{1, 2, 3})); err == nil {
		t.Fatal("a 3-byte stream decoded, want an error")
	}
}

func binaryPut(b []byte, v uint32) {
	b[0] = byte(v >> 24)
	b[1] = byte(v >> 16)
	b[2] = byte(v >> 8)
	b[3] = byte(v)
}

// TestServeE2E runs the full loop over a real (in-memory) pipe pair:
// ping (both versions), read (present / missing / directory), write
// (new / overwrite / nested parent creation) and the staged cleanup.
func TestServeE2E(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	go Serve(server, root) // the Serve loop owns the server end
	defer client.Close()
	defer server.Close()

	op := func(f Frame) (Frame, error) {
		if err := f.Encode(client); err != nil {
			return Frame{}, err
		}
		return Decode(client)
	}

	// The version handshake: matching version ok, mismatch a loud error.
	if resp, err := op(Frame{Tag: OpPing, Data: []byte{byte(Version), 0, 0, 0}}); err != nil || resp.Tag != StOK {
		t.Fatalf("ping: %v %+v", err, resp)
	}
	resp, _ := op(Frame{Tag: OpPing, Data: []byte{99, 0, 0, 0}})
	if resp.Tag != StError || !strings.Contains(resp.Msg, "version mismatch") {
		t.Fatalf("ping mismatch: %+v", resp)
	}

	// A missing file / a directory are classified.
	if resp, _ := op(Frame{Tag: OpRead, Path: "/nope"}); resp.Tag != StNotFound {
		t.Fatalf("missing: %+v", resp)
	}
	if resp, _ := op(Frame{Tag: OpRead, Path: "/etc"}); resp.Tag != StIsDir {
		t.Fatalf("dir: %+v", resp)
	}

	// Write (creates the parent), read back (binary round trip),
	// overwrite, no staged leftovers.
	payload := bytes.Repeat([]byte{0xde, 0xad, 0xbe, 0xef}, 100000)
	resp, err := op(Frame{Tag: OpWrite, Path: "/data/workspaces/w1/src/app.go", Data: payload})
	if err != nil || resp.Tag != StOK {
		t.Fatalf("write: %v %+v", err, resp)
	}
	resp, err = op(Frame{Tag: OpRead, Path: "/data/workspaces/w1/src/app.go"})
	if err != nil || resp.Tag != StOK || !bytes.Equal(resp.Data, payload) {
		t.Fatalf("read back: %v tag=%d len=%d", err, resp.Tag, len(resp.Data))
	}
	resp, _ = op(Frame{Tag: OpWrite, Path: "/data/workspaces/w1/src/app.go", Data: []byte("v2")})
	if resp.Tag != StOK {
		t.Fatalf("overwrite: %+v", resp)
	}
	if data, err := os.ReadFile(filepath.Join(root, "data/workspaces/w1/src/app.go")); err != nil || string(data) != "v2" {
		t.Fatalf("overwrite on disk: %q %v", data, err)
	}
	// No staged artifacts.
	entries, _ := os.ReadDir(filepath.Join(root, "data/workspaces/w1/src"))
	for _, e := range entries {
		if strings.Contains(e.Name(), ".bevin-") {
			t.Fatalf("staged leftover: %s", e.Name())
		}
	}
}

// TestServeStopsOnClose: a closed channel ends the loop quietly.
func TestServeStopsOnClose(t *testing.T) {
	c1, c2 := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- Serve(c2, "") }()
	c1.Close()
	select {
	case err := <-done:
		if err != ErrClosed {
			t.Fatalf("Serve exited with %v, want ErrClosed", err)
		}
	}
}
