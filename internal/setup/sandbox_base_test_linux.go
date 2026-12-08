//go:build linux

package setup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/utopiafallen/bevin/internal/sandbox"
)

// fakeBaseImage writes the linux fake base markers (the real one is a
// multi-hundred-MB download — the linux sandboxBaseReady stats the
// rootfs's /etc/os-release).
func fakeBaseImage(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(sandbox.BaseRoot(dir), "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sandbox.BaseRoot(dir), "etc", "os-release"), []byte("ID=fake\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sandbox.BaseDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sandbox.BaseDir(dir), "base.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}  
