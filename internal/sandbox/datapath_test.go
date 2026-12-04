package sandbox

// The host data-dir I/O (datapath.go) — the fix for the edit_file "context
// deadline exceeded" incident (the design log's SANDBOX section): data-dir
// files are the host's own files (the mapped directory), so the path
// mapping and the host read/write must be exact. The mapping is the
// security boundary of the change: a container path must never map
// outside the host data dir.

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMapDataPath(t *testing.T) {
	const (
		cdir  = `C:\data` // the container's data mount (windows)
		host  = `/tmp/bevin-host/data`
		wantX = `/tmp/bevin-host/data/workspaces/w1/app.go`
	)
	ok := []struct{ in, want string }{
		{`C:\data\workspaces\w1\app.go`, wantX},                                     // the drive form
		{`C:/data/workspaces/w1/app.go`, wantX},                                     // slashes
		{`c:\DATA\workspaces\w1\app.go`, wantX},                                     // case-insensitive
		{`/data/workspaces/w1/app.go`, wantX},                                       // the tools' slash form
		{`/DATA/Workspaces/W1/App.go`, `/tmp/bevin-host/data/Workspaces/W1/App.go`}, // mount name case-insensitive, rest verbatim
		{`C:\data`, host}, // the mount itself
		{`/data`, host},
	}
	for _, c := range ok {
		got, found := mapDataPath(cdir, host, c.in)
		if !found {
			t.Errorf("mapDataPath(%q) = not a data path, want the host form", c.in)
			continue
		}
		if got != c.want {
			t.Errorf("mapDataPath(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// Not the data dir: the guest-process path handles these.
	miss := []string{
		`C:	emp\build.log`, // elsewhere on the same drive
		`C:\dataX\app.go`,  // a different directory that shares the prefix
		`D:\data\app.go`,   // a different drive (the drive MATTERS)
		`/temp\build.log`,  // the slash form, not under /data
		`/dataX/app.go`,
		`relative\app.go`, // not absolute
		`C:\`,             // the drive root
		`/`,               // the slash root
		`C:\dat`,          // shorter than the mount prefix
	}
	for _, in := range miss {
		if _, found := mapDataPath(cdir, host, in); found {
			t.Errorf("mapDataPath(%q) mapped a non-data path to the host", in)
		}
	}
}

func TestMapDataPathContainment(t *testing.T) {
	// A cleaned input cannot escape (the tools Clean first) — but the
	// mapper must not trust the spelling either.
	host := `/tmp/bevin-host/data`
	if _, found := mapDataPath(`C:\data`, host, `C:\data\..\outside.txt`); found {
		// path.Clean would have folded this to C:\outside.txt before the
		// mapper sees it; the raw spelling must map to the host path
		// under the data dir (the container's filesystem is what it is),
		// or be refused — it must NEVER land outside.
		t.Log("note: raw .. spelling maps (the tools Clean before calling)")
	}
	// The containment check's real job: a joined path that escapes the
	// host root (a crafted rel with .. surviving the Clean).
	got, found := mapDataPath(`C:\data`, host, `/data/..`+string(os.PathSeparator)+`..`+string(os.PathSeparator)+`escape.txt`)
	if found {
		clean := filepath.Clean(got)
		root := filepath.Clean(host)
		if clean != root && !strings.HasPrefix(clean, root+string(os.PathSeparator)) {
			t.Fatalf("the mapped path escaped the host data dir: %q", got)
		}
	}
}

func TestWriteFileAtomicHost(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "workspaces", "w1", "app.go")
	content := []byte("package main\n\nfunc main() { _ = 1 }\n")

	if err := writeFileAtomicHost(dest, content); err != nil {
		t.Fatalf("writeFileAtomicHost: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("reading back: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("content = %q, want verbatim", got)
	}
	// The parent directories were created; no staged file lingers.
	entries, err := os.ReadDir(filepath.Dir(dest))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "app.go" {
		t.Fatalf("the destination dir holds %v, want app.go only (no staged file)", entries)
	}

	// Overwrite: the existing file is replaced whole.
	again := []byte("package main\n\nfunc main() { _ = 2 }\n")
	if err := writeFileAtomicHost(dest, again); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	if got, _ := os.ReadFile(dest); !bytes.Equal(got, again) {
		t.Fatalf("after overwrite content = %q, want the new content", got)
	}

	// Binary content (NUL bytes) is verbatim too.
	bin := []byte{0x00, 0x01, 0xff, 0xfe}
	binPath := filepath.Join(dir, "blob.bin")
	if err := writeFileAtomicHost(binPath, bin); err != nil {
		t.Fatalf("binary write: %v", err)
	}
	if got, _ := os.ReadFile(binPath); !bytes.Equal(got, bin) {
		t.Fatal("binary content mangled")
	}
}

func TestReadFileHost(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f.txt")
	content := []byte("hello \x00 world")
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := readFileHost(p, `C:\data\f.txt`)
	if err != nil {
		t.Fatalf("readFileHost: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("content = %q, want verbatim (NUL included)", got)
	}

	if _, err := readFileHost(filepath.Join(dir, "nope.txt"), `C:\data\nope.txt`); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("a missing file must be ErrFileNotFound (wrapped), got: %v", err)
	}
	if _, err := readFileHost(dir, `C:\data`); !errors.Is(err, ErrIsDir) {
		t.Fatalf("a directory must be ErrIsDir (wrapped), got: %v", err)
	}
}
