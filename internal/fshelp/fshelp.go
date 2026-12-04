// Package fshelp is the bevin-fs helper's protocol and server logic —
// the contract between the bevin server (host) and the in-container file
// I/O helper (the design log's FILE HELPER section). One frame shape for
// both directions:
//
//	[tag u8][pathLen u32 BE][path][dataLen u64 BE][data][msgLen u32 BE][msg]
//
// A request carries tag = an op code, path = the container-absolute path,
// data = the write content; a response carries tag = a status, data = the
// read content, msg = the error text. Big-endian throughout.
//
// The channel is a plain byte stream (the helper's stdin/stdout on
// windows, a unix socket on linux); framing keeps arbitrary binary
// content intact — no base64, no line splitting, no EOF dependency.
package fshelp

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Version is the protocol version the helper and the server must agree
// on (the ping handshake carries it; a mismatch is a loud error — the
// server replaces the helper with the current version).
const Version = 1

// The op codes (request tags).
const (
	OpPing  byte = 1 // data = the caller's version (u32 LE); a mismatch is an error response
	OpRead  byte = 2 // data ignored; the response carries the file content
	OpWrite byte = 3 // data = the content (raw bytes — the channel is trusted)
)

// The status codes (response tags).
const (
	StOK       byte = 0
	StNotFound byte = 1
	StIsDir    byte = 2
	StError    byte = 3
)

// maxFrame bounds a single frame (a corrupted length must not reserve
// terabytes; real file ops are far below this — the disk cap applies
// upstream of the helper).
const maxFrame int64 = 1 << 30 // 1 GiB

// Frame is one message in either direction (tag semantics per direction).
type Frame struct {
	Tag  byte
	Path string
	Data []byte
	Msg  string
}

// Encode writes the frame. Every field goes through writeAll: a single
// Write to a pipe can return a short count with no error, and a
// partially-written frame would corrupt the stream (the probe's
// feed-truncation bug, at the codec level).
func (f Frame) Encode(w io.Writer) error {
	// header: tag(1) + pathLen(4) + dataLen(8) + msgLen(4) = 17 bytes
	var hdr [17]byte
	hdr[0] = f.Tag
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(f.Path)))
	binary.BigEndian.PutUint64(hdr[5:13], uint64(len(f.Data)))
	binary.BigEndian.PutUint32(hdr[13:17], uint32(len(f.Msg)))
	if err := writeAll(w, hdr[:]); err != nil {
		return err
	}
	if len(f.Path) > 0 {
		if err := writeAll(w, []byte(f.Path)); err != nil {
			return err
		}
	}
	if len(f.Data) > 0 {
		if err := writeAll(w, f.Data); err != nil {
			return err
		}
	}
	if len(f.Msg) > 0 {
		if err := writeAll(w, []byte(f.Msg)); err != nil {
			return err
		}
	}
	return nil
}

// writeAll writes ALL of b (a single Write can return a short count
// with no error on pipes).
func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if n > 0 {
			b = b[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("write stall (no progress)")
		}
	}
	return nil
}

// Decode reads one frame (bounded by maxFrame per field).
func Decode(r io.Reader) (Frame, error) {
	var hdr [17]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Frame{}, err
	}
	tag := hdr[0]
	pathLen := binary.BigEndian.Uint32(hdr[1:5])
	dataLen := binary.BigEndian.Uint64(hdr[5:13])
	msgLen := binary.BigEndian.Uint32(hdr[13:17])
	if int64(pathLen) > maxFrame || int64(dataLen) > maxFrame || int64(msgLen) > maxFrame {
		return Frame{}, fmt.Errorf("frame too large (path %d, data %d, msg %d)", pathLen, dataLen, msgLen)
	}
	f := Frame{Tag: tag}
	if pathLen > 0 {
		buf := make([]byte, pathLen)
		if _, err := io.ReadFull(r, buf); err != nil {
			return Frame{}, err
		}
		f.Path = string(buf)
	}
	if dataLen > 0 {
		buf := make([]byte, dataLen)
		if _, err := io.ReadFull(r, buf); err != nil {
			return Frame{}, err
		}
		f.Data = buf
	}
	if msgLen > 0 {
		buf := make([]byte, msgLen)
		if _, err := io.ReadFull(r, buf); err != nil {
			return Frame{}, err
		}
		f.Msg = string(buf)
	}
	return f, nil
}

// ErrClosed is the response-carrying error for a closed channel (the
// server's loop exits on it quietly).
var ErrClosed = errors.New("fshelp: channel closed")

// Serve runs the server loop on rw: read a request, answer it, repeat.
// It exits (quietly) when the channel closes or a frame is malformed.
// root constrains every path ("" = no constraint — production; a test
// root keeps the in-process server off the real filesystem).
func Serve(rw io.ReadWriteCloser, root string) error {
	for {
		req, err := Decode(rw)
		if err != nil {
			return ErrClosed
		}
		resp := Handle(req, root)
		if err := resp.Encode(rw); err != nil {
			return ErrClosed
		}
	}
}

// Handle answers one request (the pure operation logic — the tests drive
// it directly and the server loop wraps it).
func Handle(req Frame, root string) Frame {
	switch req.Tag {
	case OpPing:
		v := 0
		if len(req.Data) >= 4 {
			v = int(binary.LittleEndian.Uint32(req.Data))
		}
		if v != Version {
			return Frame{Tag: StError, Msg: fmt.Sprintf("version mismatch: the helper speaks %d, the server speaks %v", Version, v)}
		}
		return Frame{Tag: StOK}
	case OpRead:
		return doRead(resolve(root, req.Path))
	case OpWrite:
		return doWrite(resolve(root, req.Path), req.Data)
	default:
		return Frame{Tag: StError, Msg: fmt.Sprintf("unknown op %d", req.Tag)}
	}
}

// resolve constrains a container-absolute path under root (a test seam —
// production passes "").
func resolve(root, path string) string {
	if root == "" {
		return path
	}
	return filepath.Join(root, strings.TrimPrefix(path, "/"))
}

func doRead(path string) Frame {
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Frame{Tag: StNotFound}
		}
		return Frame{Tag: StError, Msg: err.Error()}
	}
	if st.IsDir() {
		return Frame{Tag: StIsDir}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Frame{Tag: StError, Msg: err.Error()}
	}
	return Frame{Tag: StOK, Data: data}
}

// doWrite stages next to the destination and renames it into place
// (same volume = an atomic rename, over an existing file when there is
// one); the parent directory is created when missing. The staged file is
// removed when anything fails.
func doWrite(path string, data []byte) Frame {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Frame{Tag: StError, Msg: "creating the parent directory failed: " + err.Error()}
	}
	staged := path + ".bevin-" + randHex(8)
	defer os.Remove(staged) // a no-op after a successful rename
	if err := os.WriteFile(staged, data, 0o644); err != nil {
		return Frame{Tag: StError, Msg: "staging the content failed: " + err.Error()}
	}
	if err := os.Rename(staged, path); err != nil {
		return Frame{Tag: StError, Msg: "renaming into place failed: " + err.Error()}
	}
	return Frame{Tag: StOK}
}

var randBuf [32]byte

func randHex(n int) string {
	var b []byte
	for len(b) < n {
		if _, err := rand.Read(randBuf[:]); err != nil {
			panic("fshelp: reading random bytes failed: " + err.Error())
		}
		b = append(b, randBuf[:]...)
	}
	const hexdigits = "0123456789abcdef"
	out := make([]byte, n*2)
	for i := 0; i < n; i++ {
		v := b[i]
		out[i*2] = hexdigits[v>>4]
		out[i*2+1] = hexdigits[v&0xf]
	}
	return string(out)
}
