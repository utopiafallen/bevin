package setup

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// sandboxProgressWriter counts bytes and reports throttled progress
// (250 ms — the same cadence as the sidecar downloads).
type sandboxProgressWriter struct {
	w        io.Writer
	total    int64
	written  int64
	last     time.Time
	progress func(frac float64, detail string)
}

func (p *sandboxProgressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.written += int64(n)
	now := time.Now()
	if p.last.IsZero() || now.Sub(p.last) >= 250*time.Millisecond {
		p.last = now
		frac := 0.0
		if p.total > 0 {
			frac = float64(p.written) / float64(p.total)
			if frac > 1 {
				frac = 1
			}
		}
		if p.progress != nil {
			detail := "downloading (" + humanBytes(p.written)
			if p.total > 0 {
				detail += " of " + humanBytes(p.total)
			}
			detail += ")"
			p.progress(frac, detail)
		}
	}
	return n, err
}

// isHTMLBody reports whether a response body that was expected to be
// JSON is actually an HTML page. A 200 HTML body is the signature of a
// network filter / proxy / captive portal serving its own page (a
// challenge or block page) for the registry's URL — without the check
// the failure surfaces deep in the code as
// "invalid character '<' looking for beginning of value" (json.Unmarshal
// on a "<!doctype html>..." body), which points at nothing.
func isHTMLBody(body []byte, contentType string) bool {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "text/html") {
		return true
	}
	b := bytes.TrimLeft(body, " \t\r\n\xef\xbb\xbf")
	if len(b) == 0 {
		return false
	}
	head := b
	if len(head) > 64 {
		head = head[:64]
	}
	return strings.HasPrefix(strings.ToLower(string(head)), "<")
}

// extractTarLayer extracts a registry image layer into destDir. A layer
// is a tar, optionally gzip-compressed — detected by the gzip magic
// bytes (0x1f 0x8b): MCR historically served windows layers UNCOMPRESSED
// (tar), and now serves them as .tar.gzip (verified against the live
// ltsc2025 image 2026-11-18), so both must work — the mediaType in the
// manifest agrees, but the magic check is the robust signal.
// fallbackDirs: previously extracted lower layer directories for
// cross-layer hard links (see writeRootfsTarEntry).
func extractTarLayer(archive, destDir string, fallbackDirs ...string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 1<<20)
	var r io.Reader = br
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if err := writeRootfsTarEntry(destDir, hdr, tr, fallbackDirs...); err != nil {
			return err
		}
	}
	return nil
}

// dirIsNonEmpty reports whether dir exists and holds at least one entry.
func dirIsNonEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) > 0
}

// hasLayerComplete reports whether a layer's completion marker exists.
// The marker is written only after a layer has been FULLY extracted —
// it is what makes the resume check trustworthy: a bare non-empty layer
// dir can be a PARTIAL extraction from a failed run (or from an older
// bevin without the marker) and must not count as done.
func hasLayerComplete(baseDir, id string) bool {
	_, err := os.Stat(filepath.Join(baseDir, id+".complete"))
	return err == nil
}

// markLayerComplete writes the layer's completion marker (a sibling of
// the layer dir, inside the base dir — never inside the layer dir
// itself, which is passed to HCS as a layer path).
func markLayerComplete(baseDir, id string) error {
	return os.WriteFile(filepath.Join(baseDir, id+".complete"), []byte("complete\n"), 0o644)
}

// layerExtracted reports whether a layer dir holds a COMPLETE
// extraction (the provisioner's resume check).
func layerExtracted(baseDir, id string) bool {
	return dirIsNonEmpty(filepath.Join(baseDir, id)) && hasLayerComplete(baseDir, id)
}

// SandboxBaseReady is the exported form of the platform's
// sandboxBaseReady — normal-mode callers (the server's background
// re-provisioner) use it to decide whether the base image needs (re)
// provisioning.
func SandboxBaseReady(dataDir string) bool { return sandboxBaseReady(dataDir) }

// ProvisionSandboxBase runs ONE (re)provisioning pass — the exported
// entry for normal mode, where the wizard doesn't drive it: the server
// calls it from its background re-provisioner when the base image is
// missing, stale (a bevin upgrade bumped the pin), or in an older on-disk
// format. It is resumable: a crashed pass continues where it left off.
func ProvisionSandboxBase(ctx context.Context, dataDir string, progress func(frac float64, detail string)) error {
	return provisionSandboxBase(ctx, dataDir, progress)
}

// fileSHA256Hex streams a local file through sha256 (a GB-size blob never
// loads into memory).
func fileSHA256Hex(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// blobMatchesDigest reports whether a local file's content matches a
// registry digest ("sha256:<hex>"). It is the skip-the-download predicate
// for an already-fetched artifact left behind by a run that died between
// download and extraction (crash/reboot): verify first, then reuse.
func blobMatchesDigest(path, digest string) bool {
	got, err := fileSHA256Hex(path)
	return err == nil && got == strings.ToLower(strings.TrimPrefix(digest, "sha256:"))
}

// publishedSHA256 fetches a published SHA256SUMS file and returns the
// hex digest of the named entry. The checksums file is a few KB on the
// same host as the artifact itself.
func publishedSHA256(ctx context.Context, url, filename string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d fetching %s", resp.StatusCode, url)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == filename {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("%s has no entry for %s", url, filename)
}

// writeRootfsTarEntry extracts one tar entry, for a real OS image
// (shared by both platforms' base provisioners): it handles symlinks +
// hard links (a rootfs has them — /bin/sh → dash, /lib → /usr/lib; the
// Windows layers have them too) and preserves the entries' modes (setuid
// bits, exec bits). The sidecar installer's writeTarEntry is not reused
// here on purpose (its blanket 0755 + no-symlink behavior is right for
// release artifacts, wrong for an OS).
//
// fallbackDirs: previously extracted lower layer directories (windows
// layered images, in image order) — a layer's hard link may target a
// file created by a LOWER layer (cross-layer hard link, e.g. a GAC
// assembly linked from a role layer); when the target is not in this
// layer, the topmost lower layer that has it supplies the content
// (materialized as a regular file copy — unambiguous for the union file
// system, no inode coupling across the layer dirs).
func writeRootfsTarEntry(destDir string, hdr *tar.Header, r io.Reader, fallbackDirs ...string) error {
	target := filepath.Join(destDir, filepath.FromSlash(hdr.Name))
	if target != filepath.Clean(destDir) && !strings.HasPrefix(target, filepath.Clean(destDir)+string(os.PathSeparator)) {
		return fmt.Errorf("unsafe tar path: %s", hdr.Name) // path traversal guard
	}
	mode := os.FileMode(hdr.Mode).Perm()
	switch hdr.Typeflag {
	case tar.TypeDir:
		if mode == 0 {
			mode = 0o755
		}
		return os.MkdirAll(target, mode)
	case tar.TypeReg:
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, r)
		return err
	case tar.TypeSymlink:
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		os.Remove(target)
		return os.Symlink(hdr.Linkname, target)
	case tar.TypeLink: // hard link
		linkTarget := filepath.Join(destDir, filepath.FromSlash(hdr.Linkname))
		if !strings.HasPrefix(linkTarget, filepath.Clean(destDir)+string(os.PathSeparator)) {
			return fmt.Errorf("unsafe hardlink target: %s", hdr.Linkname)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		src := linkTarget
		if _, err := os.Stat(src); err != nil {
			for _, fb := range fallbackDirs {
				p := filepath.Join(fb, filepath.FromSlash(hdr.Linkname))
				if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
					src = p
					break
				}
			}
			if src == linkTarget {
				return fmt.Errorf("hard link target %q not found in this layer or any lower layer", hdr.Linkname)
			}
		}
		os.Remove(target)
		if src == linkTarget {
			return os.Link(src, target)
		}
		// Cross-layer: materialize a copy.
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		defer in.Close()
		fi, err := in.Stat()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode().Perm())
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		cerr := out.Close()
		if err != nil {
			return err
		}
		return cerr
	}
	return nil
}

// sandboxDownload streams url to dest (a partial <dest>.part is renamed
// into place only when the full body arrived — a canceled download never
// leaves a broken final file). progress is nil-safe.
func sandboxDownload(ctx context.Context, url, dest string, progress func(frac float64, detail string)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d fetching %s", resp.StatusCode, url)
	}
	part := dest + ".part"
	out, err := os.Create(part)
	if err != nil {
		return err
	}
	pw := &sandboxProgressWriter{w: out, total: resp.ContentLength, progress: progress}
	written, err := io.Copy(pw, resp.Body)
	cerr := out.Close()
	if err != nil {
		os.Remove(part)
		return err
	}
	if cerr != nil {
		os.Remove(part)
		return cerr
	}
	if resp.ContentLength > 0 && written != resp.ContentLength {
		os.Remove(part)
		return fmt.Errorf("incomplete download (%d of %d bytes)", written, resp.ContentLength)
	}
	if err := os.Rename(part, dest); err != nil {
		os.Remove(part)
		return err
	}
	return nil
}
