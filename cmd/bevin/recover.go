package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/sandbox"
)

// runRecoverScratch runs `bevin sandbox-recover-scratch <handle>`: the
// content-safe scratch-recovery ladder, walked step by step with what is
// found at each step printed. Run it from a HOST shell (NOT a sandbox shell)
// with the bevin server stopped — the server holds the union mount and the
// stale state it would otherwise re-create. Exit codes: 0 rootfs composes, 1
// still down / error, 2 usage.
func runRecoverScratch(args []string) int {
	fs := flag.NewFlagSet("sandbox-recover-scratch", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	data := fs.String("data", "", "data dir (default: the directory containing this binary)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 || strings.TrimSpace(fs.Arg(0)) == "" {
		fmt.Fprintln(os.Stderr, "usage: bevin sandbox-recover-scratch <handle>")
		return 2
	}
	if !privilegeOK() {
		fmt.Fprintln(os.Stderr, privilegeMessage())
		return 1
	}
	dataDir := *data
	var derr error
	if dataDir == "" {
		dataDir, derr = config.DefaultDataDir()
	} else {
		dataDir, derr = config.CleanPath(dataDir)
	}
	if derr != nil {
		fmt.Fprintf(os.Stderr, "bevin: bad -data: %v\n", derr)
		return 2
	}
	report, okNow, err := sandbox.RecoverScratch(context.Background(), dataDir, fs.Arg(0))
	fmt.Print(report)
	if err != nil {
		fmt.Fprintf(os.Stderr, "\nbevin: recover-scratch: %v\n", err)
		return 1
	}
	if okNow {
		fmt.Println("\nOK — the scratch rootfs composes; start the bevin server and the handle is usable.")
		return 0
	}
	fmt.Println("\nSTILL DOWN — see the next options above.")
	return 1
}
