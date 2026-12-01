//go:build !windows

package nodedaemon

import (
	"context"
	"fmt"
	"runtime"
)

// v1 capture platform is windows (the creative-workstation target). The
// linux X11 helper (the bevin-pty precedent) is the next step; until then
// the screen capability is simply not granted-servable here — the node
// reports it as unavailable (a structured result, never a crash).
func screenSupported() bool { return false }

func captureScreen(ctx context.Context) ([]byte, int, int, error) {
	return nil, 0, 0, fmt.Errorf("screen capture is not available on %s yet (v1 capture platform: windows; the linux X11 helper is the next step)", runtime.GOOS)
}
