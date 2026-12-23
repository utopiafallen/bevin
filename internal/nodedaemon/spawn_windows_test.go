//go:build windows

package nodedaemon

import (
	"context"
	"os"
	"testing"
)

// TestSpawnDetachedWindows exercises the real CreateProcess path (the
// launch capability's whole mechanism). A NULL STARTUPINFO fails every
// launch with ERROR_INVALID_PARAMETER — this test pins the valid one.
func TestSpawnDetachedWindows(t *testing.T) {
	pid, err := spawnDetached(context.Background(), `cmd /c exit 0`)
	if err != nil {
		t.Fatalf("spawnDetached: %v", err)
	}
	if pid <= 0 {
		t.Fatalf("pid = %d, want > 0", pid)
	}
	// The child exits at once; reap it if it is still around (a leaked
	// cmd is harmless, but don't leave one).
	proc, err := os.FindProcess(pid)
	if err == nil {
		_ = proc.Kill()
		_, _ = proc.Wait()
	}
	// And a quoted absolute path (the shape device_launch shortcuts use)
	// starts too.
	pid2, err := spawnDetached(context.Background(), `"C:\Windows\System32\cmd.exe" /c exit 0`)
	if err != nil {
		t.Fatalf("spawnDetached quoted: %v", err)
	}
	if pid2 <= 0 {
		t.Fatalf("pid2 = %d, want > 0", pid2)
	}
}