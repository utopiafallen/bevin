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
	"unicode/utf8"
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

// fakeReadSource simulates the node's capFile read over an in-memory
// file: offset/limit chunks, b64 when the chunk is not valid UTF-8,
// text otherwise, size always reported.
type fakeReadSource struct {
	data  []byte
	calls int
}

func (s *fakeReadSource) call(args json.RawMessage) (json.RawMessage, error) {
	var a struct {
		Op     string `json:"op"`
		Offset int64  `json:"offset"`
		Limit  int64  `json:"limit"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, err
	}
	if a.Op != "read" {
		return nil, fmt.Errorf("source: unexpected op %q", a.Op)
	}
	s.calls++
	end := int(a.Offset) + int(a.Limit)
	if end > len(s.data) {
		end = len(s.data)
	}
	chunk := s.data[a.Offset:end]
	if utf8.Valid(chunk) {
		return json.Marshal(map[string]any{"text": string(chunk), "size": int64(len(s.data)), "offset": a.Offset, "truncated": end < len(s.data)})
	}
	return json.Marshal(map[string]any{"b64": base64.StdEncoding.EncodeToString(chunk), "size": int64(len(s.data)), "offset": a.Offset, "truncated": end < len(s.data)})
}

func TestStreamFileFromDeviceChunks(t *testing.T) {
	// 2.5 chunks: binary first (b64), then a chunk of valid UTF-8
	// (text), then a short tail.
	want := make([]byte, 2*pullChunkBytes+123)
	for i := range want {
		if i >= pullChunkBytes && i < 2*pullChunkBytes {
			want[i] = byte('a' + i%26) // text chunk
		} else {
			want[i] = byte(0x80 + i%0x80) // binary (invalid UTF-8)
		}
	}
	src := &fakeReadSource{data: want}
	dst := filepath.Join(t.TempDir(), "pulled.bin")
	n, err := streamFileFromDevice(context.Background(), src.call, `C:\dest\big.bin`, dst)
	if err != nil {
		t.Fatalf("streamFileFromDevice: %v", err)
	}
	if n != int64(len(want)) || src.calls != 3 {
		t.Fatalf("n=%d calls=%d, want n=%d calls=3", n, src.calls, len(want))
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != string(want) {
		t.Fatalf("pulled file differs (%v, %d bytes)", err, len(got))
	}
}

func TestWorkspacePushTarget(t *testing.T) {
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "bin.zip"), []byte("zip"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := workspacePushTarget(folder, "bin.zip")
	if err != nil {
		t.Fatalf("workspacePushTarget: %v", err)
	}
	if got != filepath.Join(folder, "bin.zip") {
		t.Fatalf("target = %q, want %q", got, filepath.Join(folder, "bin.zip"))
	}
	// Nested relative paths resolve inside the folder.
	if _, err := workspacePushTarget(folder, "sub/dir/file.bin"); err != nil {
		t.Fatalf("nested relative path: %v", err)
	}
	// Escapes, absolutes, and drive-relative forms are refused.
	for _, bad := range []string{"../escape", "/abs/path", `C:\abs`, "", "a/../../escape"} {
		if _, err := workspacePushTarget(folder, bad); err == nil {
			t.Fatalf("workspacePushTarget(%q) accepted, want refusal", bad)
		}
	}
}

func TestStreamFileFromDeviceEmpty(t *testing.T) {
	src := &fakeReadSource{data: nil}
	dst := filepath.Join(t.TempDir(), "empty.bin")
	n, err := streamFileFromDevice(context.Background(), src.call, `C:\dest\empty.bin`, dst)
	if err != nil {
		t.Fatalf("streamFileFromDevice: %v", err)
	}
	if n != 0 || src.calls != 1 {
		t.Fatalf("empty pull = n=%d calls=%d, want n=0 calls=1", n, src.calls)
	}
	if st, err := os.Stat(dst); err != nil || st.Size() != 0 {
		t.Fatalf("empty destination: %v", err)
	}
}
