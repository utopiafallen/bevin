//go:build !windows

package nodedaemon

import (
	"context"
	"fmt"
	"os/exec"
	"syscall"
)

// spawnDetached starts the command line under a NEW SESSION (setsid) via
// the user's shell (shortcut templates may carry shell syntax): the
// launched app survives the node's restart or a WS drop.
func spawnDetached(ctx context.Context, cmdline string) (int, error) {
	_ = ctx // a launch either starts or fails; the app outlives the command
	cmd := exec.Command("/bin/sh", "-c", cmdline)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("launch: %w", err)
	}
	return cmd.Process.Pid, nil
}
