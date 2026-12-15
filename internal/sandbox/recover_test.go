//go:build windows

package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecoverScratchNoStorage(t *testing.T) {
	data := t.TempDir()
	b, err := New(data, Config{Enabled: true})
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	wb, ok := b.(*windowsBackend)
	if !ok {
		t.Skip("windows backend only")
	}
	report, okNow, err := wb.recoverScratch(context.Background(), "recovertest")
	if err != nil {
		t.Fatalf("recoverScratch: %v", err)
	}
	if okNow {
		t.Fatalf("a handle with no storage must not report recovered")
	}
	if !strings.Contains(report, "nothing to recover") {
		t.Fatalf("report:\n%s", report)
	}
}

// TestRecoverScratchWalksTheLadder pins the command's contract in a
// container without live HCS layer services: the report must show the ladder
// in order — CIM check, scratch VHDX, dead live probe, repair steps, STILL
// DOWN with the next options — and report ok=false. Every HCS failure lands
// in the report, not in err. The base record's top CIM points at a file that
// does not exist, so the CIM check deterministically flags UNHEALTHY.
func TestRecoverScratchWalksTheLadder(t *testing.T) {
	data := t.TempDir()
	home := filepath.Join(data, "sandboxes", "recovertest", "scratch-home")
	if err := os.MkdirAll(filepath.Join(home, scratchLayerID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, scratchLayerID, scratchVHDName), []byte("vhdx"), 0o644); err != nil {
		t.Fatal(err)
	}
	baseDir := filepath.Join(data, "sandboxes", "base")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cimPath := filepath.Join(baseDir, "top.cim")
	// A placeholder, not a real CIM: loadBase only stats it; the mount will
	// fail, which is exactly the UNHEALTHY CIM-check path the test pins.
	if err := os.WriteFile(cimPath, []byte("not-a-real-cim"), 0o644); err != nil {
		t.Fatal(err)
	}
	baseJSON := `{"format":"cim","layers":[{"id":"top","path":"` + filepath.ToSlash(filepath.Join(baseDir, "top")) + `","cim":"` + filepath.ToSlash(cimPath) + `"}]}`
	if err := os.WriteFile(filepath.Join(baseDir, "base.json"), []byte(baseJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := New(data, Config{Enabled: true})
	if err != nil {
		t.Fatalf("new backend: %v", err)
	}
	wb, ok := b.(*windowsBackend)
	if !ok {
		t.Skip("windows backend only")
	}
	report, okNow, err := wb.recoverScratch(context.Background(), "recovertest")
	if err != nil {
		t.Fatalf("recoverScratch must report into the report, not error: %v\n%s", err, report)
	}
	if okNow {
		t.Fatalf("no live HCS here — the rootfs cannot compose; ok must be false\n%s", report)
	}
	for _, want := range []string{
		"recovering the scratch for handle",
		"CIM check",
		"scratch VHDX",
		"live probe",
		"STILL DOWN",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("report missing %q:\n%s", want, report)
		}
	}
}

func TestRecoverScratchGuidance(t *testing.T) {
	got := recoverScratchGuidance("u1")
	if !strings.Contains(got, "bevin sandbox-recover-scratch u1") {
		t.Fatalf("guidance must name the CLI command: %q", got)
	}
}
