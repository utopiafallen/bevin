//go:build windows

package sandbox

import (
	"context"
)

// RecoverScratch runs the scratch-recovery ladder for one handle OUTSIDE the
// server process (the bevin sandbox-recover-scratch CLI). It returns the
// step-by-step report, whether the rootfs now composes, and an error only on
// a hard internal failure. The VHDX content is never touched.
func RecoverScratch(ctx context.Context, dataDir, handle string) (string, bool, error) {
	b, err := New(dataDir, Config{Enabled: true})
	if err != nil {
		return "cannot open the sandbox backend for " + dataDir + ":\n    " + errText(err), false, nil
	}
	wb, ok := b.(*windowsBackend)
	if !ok {
		return "the scratch-recovery ladder is only available on the Windows backend", false, nil
	}
	return wb.recoverScratch(ctx, handle)
}
