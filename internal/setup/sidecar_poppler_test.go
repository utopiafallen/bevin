package setup

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// writeFakePoppler drops a fake pdftotext (a shell stub that prints a
// version banner) into a scratch dir and returns the dir (the PATH
// injection target for the system-detection tests).
func writeFakePoppler(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	name := "pdftotext"
	if runtime.GOOS == "windows" {
		// The Windows stub is a .bat (exec.LookPath finds it on PATH);
		// these tests run on the dev box (linux) — skip there.
		t.Skip("fake poppler stub is a unix shell script")
	}
	stub := "#!/bin/sh\necho \"pdftotext version 26.09.0 (fake)\"\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestPopplerProbeSystem pins the poppler sidecar probe: a pdftotext on
// PATH (the recorded path or the system search) that answers -v is
// healthy; nothing found is not installed.
func TestPopplerProbeSystem(t *testing.T) {
	ctx := t.Context()
	// No endpoint: the system search (PATH injection).
	fakeDir := writeFakePoppler(t)
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ok, err := defaultProbe(ctx, t.TempDir(), KindPoppler, "")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("probe = false, want the fake pdftotext on PATH to be healthy")
	}
	// An empty PATH: nothing found → not installed (no error).
	t.Setenv("PATH", t.TempDir())
	ok, err = defaultProbe(ctx, t.TempDir(), KindPoppler, "")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("probe = true with no poppler on PATH, want false")
	}
	// A recorded path that exists: probed directly.
	ok, err = defaultProbe(ctx, t.TempDir(), KindPoppler, filepath.Join(fakeDir, "pdftotext"))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("probe = false for the recorded fake pdftotext path")
	}
	// A recorded path that is missing: not installed.
	ok, err = defaultProbe(ctx, t.TempDir(), KindPoppler, filepath.Join(t.TempDir(), "nope"))
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("probe = true for a missing pdftotext path")
	}
}

// TestFindSystemPoppler pins the system detection (exec.LookPath of
// pdftotext) — the install's fast path on a dev box with poppler-utils.
func TestFindSystemPoppler(t *testing.T) {
	fakeDir := writeFakePoppler(t)
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if p := findSystemPoppler(); p == "" {
		t.Fatal("findSystemPoppler = \"\", want the fake pdftotext")
	}
	t.Setenv("PATH", t.TempDir())
	if p := findSystemPoppler(); p != "" {
		t.Fatalf("findSystemPoppler = %q with an empty PATH, want \"\"", p)
	}
}

// TestInstallPopplerSystem pins the install's system-detection fast path
// (a system pdftotext → no download, the path straight back).
func TestInstallPopplerSystem(t *testing.T) {
	fakeDir := writeFakePoppler(t)
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	p, err := installPoppler(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if p != filepath.Join(fakeDir, "pdftotext") {
		t.Fatalf("installPoppler = %q, want the system pdftotext", p)
	}
}
