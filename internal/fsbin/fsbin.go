// Package fsbin carries the bevin-fs helper binary INSIDE the bevin
// server (the design log's FILE HELPER section): the server is a
// single-binary deploy — the helper (cmd/bevin-fs, a separate static
// no-cgo program) is embedded at build time and materialized into each
// container at helper start, never shipped as a second file.
package fsbin

import _ "embed"

// bevinFS is the embedded helper. The build MUST produce this file first
// (make embed-fs: `go build -o internal/fsbin/bevin-fs ./cmd/bevin-fs`,
// for the SERVER's GOOS/GOARCH) — a server build without it does not
// compile. That is deliberate: a server that could not materialize its
// helper into a container is useless, so the dependency is a hard one.
//
//go:embed bevin-fs
var bevinFS []byte

// Bytes returns the embedded helper's raw bytes. The server writes them
// to disk inside the container at helper start (windows: a host temp dir
// the container sees through process isolation; linux: the container's
// tmpfs via machinectl copy-to).
func Bytes() []byte { return bevinFS }
