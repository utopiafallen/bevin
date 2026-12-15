//go:build linux

package sandbox

import (
	"context"
)

// RecoverScratch on Linux: there is no scratch VHDX / HCS layer registration
// to recover (the Linux rootfs is a plain directory bind).
func RecoverScratch(ctx context.Context, dataDir, handle string) (string, bool, error) {
	return "this platform has no scratch VHDX to recover — the Linux sandbox rootfs is a plain directory under " + dataDir + "/sandboxes and there is no HCS layer registration to stale; if a Linux sandbox fails, check that directory and the container runtime directly", false, nil
}
