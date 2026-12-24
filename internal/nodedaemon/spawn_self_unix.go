//go:build !windows

package nodedaemon

import (
	"fmt"
	"os/exec"
	"syscall"
)

// spawnSelf re-execs the node binary under a NEW SESSION (setsid) with
// the original arguments — the self-update restart: the new binary must
// outlive the exiting updater.
func spawnSelf(exe string, args []string) error {
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("re-exec: %w", err)
	}
	return nil
}
