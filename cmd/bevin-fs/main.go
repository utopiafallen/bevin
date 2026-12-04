// bevin-fs is the in-container file I/O helper (the design log's FILE
// HELPER section). It runs INSIDE the user's container and serves the
// fshelp protocol on one of two channels:
//
//	windows: stdin/stdout (the bevin server holds the HCS process's
//	        pipes; EOF on stdin ends the helper — the server's death is
//	        its cleanup, so a bevin restart orphans nothing)
//	linux:   a unix socket in the bind-mounted data dir
//	        (--sock /data/.bevin-fs.sock — the host sees the same socket
//	        file via the bind and dials it directly)
//
// It is EMBEDDED in the bevin server binary (internal/fsbin — the
// single-binary deploy: nothing is shipped next to the server) and
// materialized into the container at (re)start by the bevin server —
// the container rootfs is never modified. The file operations are
// native (stage + atomic rename) — no PowerShell, no base64, no EOF
// dependency: the per-write interpreter cold start (~530 ms on windows)
// and the multi-hop systemd-run dance on linux are both gone.
package main

import (
	"flag"
	"io"
	"log"
	"net"
	"os"
	"os/signal"

	"github.com/utopiafallen/bevin/internal/fshelp"
)

// stdioRWC adapts the fixed stdio handles to io.ReadWriteCloser (Close
// exits the process — the server holds the write end for the helper's
// lifetime, so a Close request is a teardown).
type stdioRWC struct{}

func (stdioRWC) Read(p []byte) (int, error)  { return os.Stdin.Read(p) }
func (stdioRWC) Write(p []byte) (int, error) { return os.Stdout.Write(p) }
func (stdioRWC) Close() error {
	os.Exit(0)
	return nil // unreachable
}

func main() {
	log.SetOutput(os.Stderr)
	log.SetFlags(0)
	sock := flag.String("sock", "", "listen on this unix socket path (empty = serve stdin/stdout)")
	flag.Parse()

	// A bevin signal (Stop/Remove kill) is a clean exit either way.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() {
		<-sig
		log.Print("bevin-fs: interrupted, exiting")
		os.Exit(0)
	}()

	if *sock != "" {
		// Remove a stale socket file (a dead listener left one); a
		// live one fails the bind and the server's restart logic
		// replaces the unit.
		os.Remove(*sock)
		ln, err := net.Listen("unix", *sock)
		if err != nil {
			log.Fatal("bevin-fs: listen: ", err)
		}
		defer ln.Close()
		log.Print("bevin-fs: serving the protocol version ", fshelp.Version, " on ", *sock)
		for {
			conn, err := ln.Accept()
			if err != nil {
				log.Fatal("bevin-fs: accept: ", err)
			}
			go serveConn(conn)
		}
	}
	// Stdin/stdout mode: one client (the bevin server) drives the
	// stream. EOF on stdin = the server went away = exit.
	log.Print("bevin-fs: serving the protocol version ", fshelp.Version, " on stdin/stdout")
	if err := fshelp.Serve(stdioRWC{}, ""); err != nil && err != fshelp.ErrClosed {
		log.Print("bevin-fs: serve ended: ", err)
	}
	log.Print("bevin-fs: stdin closed, exiting")
}

func serveConn(c net.Conn) {
	defer c.Close()
	if err := fshelp.Serve(c, ""); err != nil && err != fshelp.ErrClosed {
		log.Print("bevin-fs: connection ended: ", err)
	}
}

var _ io.Closer = stdioRWC{}
