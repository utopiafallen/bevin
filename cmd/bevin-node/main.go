// bevin-node is the node half of the BEVIN NODE design: the
// per-machine daemon that pairs with a bevin server (one-time code),
// maintains the outbound WS session (mutual Ed25519, replay-immune), and
// serves the machine's capabilities (status, launch, app connectors,
// screen, files, shortcuts) to the user's agent.
//
// It is a SEPARATE binary from bevin server (the settled design — totally
// unrelated functionalities): cmd/bevin is the server, this is the node.
// Pure Go, no cgo (the single platform helper exception is future linux
// screen capture — the bevin-pty precedent).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/utopiafallen/bevin/internal/nodedaemon"
	"github.com/utopiafallen/bevin/internal/nodeproto"
)

func main() {
	var (
		server   = flag.String("server", "", "the bevin server base URI (https://...)")
		pair     = flag.String("pair", "", "pairing code (the --pair mode; then run without --pair)")
		name     = flag.String("name", "", "the device's display name (the --pair mode)")
		caps     = flag.String("caps", "", "comma-separated capabilities to request (default: all)")
		data     = flag.String("data", "", "state dir override (default: %LOCALAPPDATA%\\bevin | ~/.config/bevin)")
		insecure = flag.Bool("allow-insecure-local", false, "allow a plain http server base URI (trusted LAN only — the LAN sees commands + screens)")
		showVer  = flag.Bool("version", false, "print the version and exit")
		updOnce  = flag.Bool("update", false, "check for a newer binary and install it now, then exit")
		updInt   = flag.Duration("update-interval", 6*time.Hour, "how often to auto-check for updates (0 disables the schedule)")
		noAuto   = flag.Bool("no-auto-update", false, "disable scheduled self-updates (manual --update still works)")
	)
	flag.Parse()

	if *showVer {
		fmt.Printf("bevin-node %s (%s/%s)\n", nodeproto.NodeVersion, runtime.GOOS, runtime.GOARCH)
		return
	}
	if *server == "" {
		usage("the --server flag is required")
		return
	}

	dir, err := nodedaemon.Dir(*data)
	if err != nil {
		fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var d *nodedaemon.Daemon
	if *pair != "" {
		// PAIRING MODE: exchange the code for a node, save the state.
		if *name == "" {
			usage("the --pair mode needs --name")
			return
		}
		var capList []string
		if *caps != "" {
			capList = splitCSV(*caps)
		}
		d, err = nodedaemon.StartPairing(*server, dir, *insecure)
		if err != nil {
			fatal(err)
		}
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := d.Pair(pctx, *pair, *name, capList); err != nil {
			fatal(err)
		}
		fmt.Printf("paired: device %q (node %s)\n", *name, d.St().NodeID)
		fmt.Printf("run it: bevin-node --server %s\n", *server)
		return
	}
	// RUN MODE: load the state, connect, and stay connected.
	d, err = nodedaemon.New(dir, *insecure)
	if err != nil {
		fatal(err)
	}
	d.ConfigureUpdate(*updInt, *noAuto)
	fmt.Printf("bevin-node %s: node %s → %s (ctrl-c to stop)\n", nodeproto.NodeVersion, d.St().NodeID, d.St().BaseURI)
	if *updOnce {
		uctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		if err := d.RunUpdate(uctx); err != nil {
			fatal(err)
		}
		fmt.Printf("bevin-node %s: already current\n", nodeproto.NodeVersion)
		return
	}
	fatal(d.Run(ctx))
}

func usage(why string) {
	fmt.Fprintf(os.Stderr, "%s\n\n", why)
	flag.Usage()
	os.Exit(2)
}

func fatal(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "bevin-node: %v\n", err)
		os.Exit(1)
	}
}

func splitCSV(s string) []string {
	out := []string{}
	cur := ""
	for _, r := range s {
		if r == ',' {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}
