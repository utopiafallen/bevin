// device_push's chunk streamer: the server reads a local file and
// sends sequential offset writes (capFile's chunk protocol) — the fake
// call below simulates the node's offset semantics (offset 0 truncates,
// a positive offset seeks + writes) so the assembly is checked end to
// end without a node.
package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeChunkSink simulates the node's capFile write: a byte buffer with
// offset-0 truncate / seek+write semantics, reporting the new total.
type fakeChunkSink struct {
	buf    []byte
	calls  int
	badTot bool // report a wrong total (the streamer must reject it)
}

func (s *fakeChunkSink) call(args json.RawMessage) (json.RawMessage, error) {
	var a struct {
		Op      string `json:"op"`
		Offset  int64  `json:"offset"`
		B64     bool   `json:"b64"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, err
	}
	if a.Op != "write" || !a.B64 {
		return nil, fmt.Errorf("sink: unexpected args %s", args)
	}
	data, err := base64.StdEncoding.DecodeString(a.Content)
	if err != nil {
		return nil, err
	}
	s.calls++
	if a.Offset == 0 {
		s.buf = append([]byte(nil), data...)
	} else {
		for int64(len(s.buf)) < a.Offset {
			s.buf = append(s.buf, 0)
		}
		end := int(a.Offset) + len(data)
		if end > len(s.buf) {
			s.buf = append(s.buf, make([]byte, end-len(s.buf))...)
		}
		copy(s.buf[a.Offset:], data)
	}
	total := int64(len(s.buf))
	if s.badTot {
		total++
	}
	return json.Marshal(map[string]any{"bytes": len(data), "offset": a.Offset, "total": total})
}

func TestStreamFileToDeviceChunks(t *testing.T) {
	// 2.5 chunks: the first two full, the last a short tail.
	size := 2*pushChunkBytes + 123
	want := make([]byte, size)
	for i := range want {
		want[i] = byte(i * 7)
	}
	src := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(src, want, 0o600); err != nil {
		t.Fatal(err)
	}
	sink := &fakeChunkSink{}
	n, err := streamFileToDevice(context.Background(), sink.call, src, `C:\dest\big.bin`)
	if err != nil {
		t.Fatalf("streamFileToDevice: %v", err)
	}
	if n != int64(size) {
		t.Fatalf("bytes = %d, want %d", n, size)
	}
	if sink.calls != 3 {
		t.Fatalf("calls = %d, want 3 chunks", sink.calls)
	}
	if string(sink.buf) != string(want) {
		t.Fatalf("assembled file differs (%d bytes)", len(sink.buf))
	}
}

func TestStreamFileToDeviceEmpty(t *testing.T) {
	src := filepath.Join(t.TempDir(), "empty.bin")
	if err := os.WriteFile(src, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sink := &fakeChunkSink{}
	n, err := streamFileToDevice(context.Background(), sink.call, src, `C:\dest\empty.bin`)
	if err != nil {
		t.Fatalf("streamFileToDevice: %v", err)
	}
	if n != 0 || sink.calls != 1 || len(sink.buf) != 0 {
		t.Fatalf("empty push = n=%d calls=%d buf=%d, want n=0 calls=1 buf=0", n, sink.calls, len(sink.buf))
	}
}

func TestStreamFileToDeviceBadTotal(t *testing.T) {
	src := filepath.Join(t.TempDir(), "x.bin")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	sink := &fakeChunkSink{badTot: true}
	if _, err := streamFileToDevice(context.Background(), sink.call, src, `C:\dest\x.bin`); err == nil || !strings.Contains(err.Error(), "node reported total") {
		t.Fatalf("err = %v, want a node-reported-total rejection", err)
	}
}

func TestStreamFileToDeviceMissing(t *testing.T) {
	sink := &fakeChunkSink{}
	if _, err := streamFileToDevice(context.Background(), sink.call, filepath.Join(t.TempDir(), "nope.bin"), `C:\dest\x.bin`); err == nil {
		t.Fatal("missing source accepted")
	}
}