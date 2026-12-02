//go:build windows

package setup

// The windows base image: a Windows servercore image pulled from the
// Microsoft Container Registry (mcr.microsoft.com) — the same images
// docker pulls for Windows containers. Microsoft RE-CUT the current
// servercore tags to the new FILE-BASED (CIM) image format, so a
// container's rootfs is no longer composed by HCS from extracted layer
// dirs: each layer is IMPORTED to a CIM (a CimFS layer, FORKED from its
// parent at import time — the fork chain is what makes the TOP CIM
// present the whole rootfs stack), and a container runs
// PROCESS-ISOLATED: the top CIM mounted read-only, a per-container
// VHDX scratch (the blank.vhdx diff copy) overlaid on it by the UnionFS
// minifilter. The provisioned base is therefore:
//
//	<base>/cim-layers/<id>.cim    each layer's CIM + region/objectid
//	<base>/<id>/                  each layer's non-CIM files
//	                               (Hives/, UtilityVM/, layout)
//	<base>/scratch-template/      blank-base.vhdx + blank.vhdx
//	<base>/base.json              identity + the layer/cim paths
//
// Registry protocol notes (verified against live MCR 2026-11-18):
//   - MCR serves the public image ANONYMOUSLY (manifest + blob 200
//     without auth). The client still follows a 401 +
//     WWW-Authenticate: Bearer challenge by fetching an anonymous token
//     from the named realm — the standard registry v2 flow — in case the
//     registry (or a future image source) requires it.
//   - The old eager token URL (/oauth2/token?service=...) is DEAD: MCR's
//     edge now answers it with the registry's HTML discovery portal
//     (HTTP 200, content-type text/html), which made the token parse
//     fail with "invalid character '<' looking for beginning of value".
//     Never hardcode a token URL — only follow the 401 challenge.
//   - The layers are GZIP-COMPRESSED (mediaType
//     ...rootfs.diff.tar.gzip; MCR used to serve them uncompressed).
//     importCimLayer detects gzip by magic.
//
// NOTE: this path is type-checked by cross-compilation + the shared
// pieces are unit-tested on linux, but the CIM import + scratch VHD
// steps need the elevated (or admin-equivalent) privileges a Windows
// setup has — the live host's setup is the integration test.

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Microsoft/go-winio/vhd"
	"github.com/Microsoft/hcsshim"
	"github.com/Microsoft/hcsshim/computestorage"
	cimlayer "github.com/Microsoft/hcsshim/pkg/ociwclayer/cim"
	"golang.org/x/sys/windows"

	"github.com/utopiafallen/bevin/internal/sandbox"
)

const (
	winBaseRegistry = "https://mcr.microsoft.com"
	winBaseImage    = "windows/servercore"
	// winBaseTag is a Windows Server LTSC line (user directive: track the
	// latest LTSC; a new bevin release bumps this when Microsoft cuts a
	// new one).
	//
	// NOTE (2026-11-29, live-host investigation): Microsoft has re-cut ALL
	// current servercore tags (ltsc2025, ltsc2022, ltsc2019/1809, 20H2,
	// per-build tags) to the NEW file-based image format (layer top =
	// Files/ + UtilityVM/Files + Hives/ registry deltas; the UVM is built
	// as a CIMFS block-CIM VHD from the layer tar — hcsshim pkg/extractuvm).
	// The classic format (OS root at layer top, UVM as a plain VHDX) is
	// gone from MCR (its blobs were deleted — BLOB_UNKNOWN). The new
	// format requires block-CIM OS support that is NOT present on client
	// Windows 11 25H2 (26200) — hcsshim IsBlockCimWriteSupported() is
	// false there ("no official build with block CIM support yet"). So NO
	// current servercore tag can boot on such hosts by any software; the
	// tag cannot work around an OS capability gap — keep tracking the
	// latest LTSC here.
	winBaseTag = "ltsc2025"

	// winBaseUserAgent identifies the client (registries see it; a
	// default Go UA draws no attention but some network filters treat
	// it specially).
	winBaseUserAgent = "bevin (github.com/utopiafallen/bevin)"
)

var manifestAccepts = []string{
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
}

// sandboxBaseImage is base.json — the base image (in image order,
// read-only) for the HCS config. Image + ManifestDigest identify WHICH
// image was provisioned: a base left over from a different image (e.g.
// after winBaseTag is bumped) must be re-provisioned, so
// sandboxBaseReady compares the image reference. Format names the layer
// representation on disk: "cim" = the CIM layers (the new file-based
// Windows container image format) + the scratch VHD template.
const baseFormatCIM = "cim"

type sandboxBaseImage struct {
	Image          string             `json:"image"`          // <name>:<tag>, as resolved
	ManifestDigest string             `json:"manifestDigest"` // the amd64/windows manifest's content digest
	Format         string             `json:"format"`         // baseFormatCIM
	Layers         []sandboxBaseLayer `json:"layers"`
}

type sandboxBaseLayer struct {
	ID   string `json:"id"`
	Path string `json:"path"` // the layer's dir (non-CIM files: Hives/, UtilityVM/, layout)
	Cim  string `json:"cim"`  // the layer's .cim file (in the shared cim-layers dir)
}

// sandboxBaseReady reports whether the windows base image is provisioned
// for the CURRENT image reference in the CURRENT format — a base.json
// from a different image (an older bevin, a tag bump) or from a
// different format (the pre-CIM bevin that extracted layers to plain
// dirs) is not ready and triggers a re-provision.
func sandboxBaseReady(dataDir string) bool {
	body, err := os.ReadFile(filepath.Join(sandbox.BaseDir(dataDir), "base.json"))
	if err != nil {
		return false
	}
	var bi sandboxBaseImage
	if json.Unmarshal(body, &bi) != nil {
		return false
	}
	if bi.Image != winBaseImage+":"+winBaseTag || len(bi.Layers) == 0 {
		return false
	}
	if bi.Format != baseFormatCIM {
		return false
	}
	for _, l := range bi.Layers {
		if _, err := os.Stat(l.Cim); err != nil {
			return false
		}
	}
	return scratchTemplateReady(sandbox.BaseDir(dataDir))
}

// provisionSandboxBase pulls the servercore image (manifest → layers —
// a token is fetched only if the registry challenges with 401) and
// extracts every layer under <data>/sandboxes/base/<layer>/, then writes
// base.json. It is resumable: an existing, non-empty layer dir is
// skipped (a re-run after a failed download continues where it left
// off).
func provisionSandboxBase(ctx context.Context, dataDir string, progress func(frac float64, detail string)) error {
	baseDir := sandbox.BaseDir(dataDir)
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return err
	}
	// One-time cleanup: a 2026-11-29 path bug wrote the scratch template
	// into a doubly-nested sandboxes/sandboxes/base/scratch-template the
	// readers never saw. The correct-path template replaces it — drop the
	// stray tree (a 10 GiB base VHD + its diff) so it doesn't linger.
	os.RemoveAll(filepath.Join(filepath.Dir(baseDir), "sandboxes", "base", scratchTemplateDirName))

	manifestDigest, err := resolveManifestDigest(ctx)
	if err != nil {
		return fmt.Errorf("resolving the base image manifest: %w", err)
	}
	body, err := registryGet(ctx, "/v2/"+winBaseImage+"/manifests/"+manifestDigest, manifestAccepts...)
	if err != nil {
		return fmt.Errorf("fetching the image manifest: %w", err)
	}
	var manifest struct {
		Layers []struct {
			Digest string `json:"digest"`
			Size   int64  `json:"size"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		return fmt.Errorf("parsing the image manifest: %w", err)
	}
	if len(manifest.Layers) == 0 {
		return fmt.Errorf("the base image manifest has no layers")
	}

	// A base left over from the PRE-CIM bevin (layers extracted to
	// plain dirs, no format field in base.json) is stale in a deeper
	// sense: the extracted dirs are useless to the CIM flow, so the
	// WHOLE legacy base is removed before the re-provision (a fresh
	// download + import).
	if data, err := os.ReadFile(filepath.Join(baseDir, "base.json")); err == nil {
		var old sandboxBaseImage
		if json.Unmarshal(data, &old) == nil && old.Format != baseFormatCIM {
			for _, l := range old.Layers {
				id := l.ID
				os.RemoveAll(filepath.Join(baseDir, id))
				os.Remove(filepath.Join(baseDir, id+".complete"))
				os.Remove(filepath.Join(baseDir, id+".blob"))
			}
			if progress != nil {
				progress(0, "a base image in the old (pre-CIM) format was found — re-provisioning to the CIM format")
			}
		}
	}

	// A base left over from a DIFFERENT image (an older bevin, a tag
	// bump) is stale: its fully-provisioned layers are removed so
	// they don't sit around consuming disk (and so base.json never mixes
	// layers from two images). Only complete-marked layers not in the new
	// manifest are touched — partial state of THIS image is resume state.
	newIDs := map[string]bool{}
	for _, l := range manifest.Layers {
		newIDs[strings.TrimPrefix(l.Digest, "sha256:")] = true
	}
	if ents, err := os.ReadDir(baseDir); err == nil {
		for _, e := range ents {
			if !e.IsDir() {
				continue
			}
			id := e.Name()
			if newIDs[id] {
				continue
			}
			if _, err := os.Stat(filepath.Join(baseDir, id+".complete")); err == nil {
				os.RemoveAll(filepath.Join(baseDir, id))
				os.Remove(filepath.Join(baseDir, id+".complete"))
				os.Remove(filepath.Join(baseDir, id+".blob"))
			}
		}
	}

	var total int64
	for _, l := range manifest.Layers {
		total += l.Size
	}

	var bi sandboxBaseImage
	bi.Image = winBaseImage + ":" + winBaseTag
	bi.ManifestDigest = manifestDigest
	bi.Format = baseFormatCIM
	cimDir := filepath.Join(baseDir, "cim-layers")
	if err := os.MkdirAll(cimDir, 0o755); err != nil {
		return err
	}
	var got int64
	for i, l := range manifest.Layers {
		id := strings.TrimPrefix(l.Digest, "sha256:")
		dest := filepath.Join(baseDir, id)
		cimPath := filepath.Join(cimDir, id+".cim")
		if layerImported(baseDir, id, cimPath) {
			// Already fully imported (a resume) — record + keep going.
			bi.Layers = append(bi.Layers, sandboxBaseLayer{ID: id, Path: dest, Cim: cimPath})
			got += l.Size
			continue
		}
		blob := filepath.Join(baseDir, id+".blob")
		// A blob left behind by a run that died between download and
		// import (crash/reboot) is reused when its content matches
		// the registry digest — that skips re-downloading an already
		// fetched layer; anything that doesn't verify is re-downloaded.
		haveBlob := false
		if fi, err := os.Stat(blob); err == nil && fi.Size() > 0 {
			if progress != nil {
				progress(float64(got)/float64(total),
					fmt.Sprintf("layer %d of %d: verifying existing %s", i+1, len(manifest.Layers), humanBytes(fi.Size())))
			}
			if blobMatchesDigest(blob, l.Digest) {
				haveBlob = true
			} else {
				os.Remove(blob) // corrupted / truncated / stale
			}
		}
		if !haveBlob {
			if progress != nil {
				progress(float64(got)/float64(total),
					fmt.Sprintf("layer %d of %d: %s", i+1, len(manifest.Layers), humanBytes(l.Size)))
			}
			if err := registryDownload(ctx, "/v2/"+winBaseImage+"/blobs/"+l.Digest, blob, func(frac float64, detail string) {
				if progress != nil {
					progress((float64(got)+frac*float64(l.Size))/float64(total),
						fmt.Sprintf("layer %d of %d: %s", i+1, len(manifest.Layers), detail))
				}
			}); err != nil {
				return fmt.Errorf("downloading layer %d (%s): %w", i+1, id, err)
			}
		}
		// Import the layer to a CIM (the runhcs flow: each layer becomes
		// a CIM FORKED from its parent — the fork chain is what presents
		// the whole rootfs stack when the TOP CIM is mounted). The layer
		// dir keeps the non-CIM files (Hives/, UtilityVM/, the layout
		// marker); the .cim + its region/objectid files live in the
		// shared cim-layers dir (a CimFS requirement: all of a layer's
		// CIM files sit together). The parent lists are highest-first
		// (the immediate parent first), the API's order.
		parentDirs := make([]string, 0, i)
		parentCims := make([]string, 0, i)
		for j := i - 1; j >= 0; j-- {
			parentDirs = append(parentDirs, bi.Layers[j].Path)
			parentCims = append(parentCims, bi.Layers[j].Cim)
		}
		if progress != nil {
			progress(float64(got)/float64(total),
				fmt.Sprintf("layer %d of %d: importing to CIM", i+1, len(manifest.Layers)))
		}
		if err := importCimLayer(ctx, blob, dest, cimPath, parentDirs, parentCims); err != nil {
			os.Remove(blob)
			os.RemoveAll(dest) // a PARTIAL import must not masquerade as "done" on resume
			return fmt.Errorf("importing layer %d (%s) to CIM: %w", i+1, id, err)
		}
		if err := markLayerComplete(baseDir, id); err != nil {
			return err
		}
		os.Remove(blob)
		bi.Layers = append(bi.Layers, sandboxBaseLayer{ID: id, Path: dest, Cim: cimPath})
		got += l.Size
	}

	data, err := json.MarshalIndent(bi, "", "  ")
	if err != nil {
		return err
	}
	// The scratch VHD template (one empty NTFS base VHD + a
	// differencing VHD copied per container) — created last: a failed
	// template run (it needs the privileges the elevated setup has)
	// must not clobber a fully-imported base that a retry would reuse.
	if progress != nil {
		progress(0.98, "creating the scratch VHD template (10 GiB)")
	}
	if err := ensureScratchTemplate(ctx, baseDir); err != nil {
		return fmt.Errorf("creating the scratch VHD template: %w", err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "base.json"), data, 0o644); err != nil {
		return err
	}
	if progress != nil {
		progress(1, "base image ready")
	}
	return nil
}

// scratch VHD template: one empty NTFS base VHD + a differencing VHD
// on top of it. Every container's scratch is a COPY of the diff VHD
// (small, fast) named sandbox.vhdx in its wclayer layer folder;
// activating that folder attaches the VHDX and the layer's mount path
// is a \\?\Volume{GUID} — the shape the UnionFS overlay filter and the
// HCS VolumePath field require. The containerd cimfs snapshotter uses
// the identical design (blank-base.vhdx + blank.vhdx).
const (
	scratchTemplateDirName  = "scratch-template"
	scratchBaseVHDName      = "blank-base.vhdx"
	scratchDiffVHDName      = "blank.vhdx"
	scratchVHDSizeInBytes   = 10 * 1024 * 1024 * 1024 // 10 GiB
	scratchVHDBlockSizeInMB = 1                       // 1 MB (containerd's choice)
)

// ScratchTemplateDir is where the scratch VHD template lives (under the
// base image — the backend copies the diff VHD from it per container).
func ScratchTemplateDir(dataDir string) string {
	return filepath.Join(sandbox.BaseDir(dataDir), scratchTemplateDirName)
}

// scratchTemplateReady reports whether the template is present (the diff
// VHD is the artifact; the base is only needed to create it).
func scratchTemplateReady(baseDir string) bool {
	_, err := os.Stat(filepath.Join(baseDir, scratchTemplateDirName, scratchDiffVHDName))
	return err == nil
}

// ensureScratchTemplate creates the template when missing (idempotent).
func ensureScratchTemplate(ctx context.Context, baseDir string) error {
	// Same path the readiness check and the backend read:
	// <base>/scratch-template. (The old call passed
	// filepath.Dir(baseDir) to ScratchTemplateDir, which re-joins
	// sandboxes/base and wrote the template into a doubly-nested
	// sandboxes/sandboxes/base/scratch-template the readers never saw —
	// the 'base image missing or stale' loop that could never end,
	// live host 2026-12-02.)
	tplDir := filepath.Join(baseDir, "scratch-template")
	if scratchTemplateReady(baseDir) {
		// A present template can still be BROKEN: the diff VHD bakes
		// in the base VHD's path at creation (go-winio's CreateDiffVhd
		// stores it as the parent location hint), so a template built
		// at a different path — the 2026-12-02 nested-path bug wrote
		// it under sandboxes/sandboxes/base/ and the manual recovery
		// moved it — has a dangling hint and copies of it cannot
		// activate. A marker recording where the pair was built
		// catches a move; a missing marker (an older build or a manual
		// repair) is verified with an activation probe before
		// accepting the template.
		if err := templateAt(tplDir); err != nil {
			// Rebuild in place: the broken pair is replaced by a fresh
			// one built at the current (reader-aligned) path.
			_ = os.RemoveAll(filepath.Join(tplDir, scratchBaseVHDName))
			_ = os.RemoveAll(filepath.Join(tplDir, scratchDiffVHDName))
			_ = os.RemoveAll(templateMarkerPath(tplDir))
		} else {
			return nil
		}
	}
	if err := os.MkdirAll(tplDir, 0o755); err != nil {
		return err
	}
	baseVHD := filepath.Join(tplDir, scratchBaseVHDName)
	diffVHD := filepath.Join(tplDir, scratchDiffVHDName)
	if _, err := os.Stat(diffVHD); err == nil {
		return nil // concurrent run finished it
	}
	// A failed run leaves no partial template behind — cleanup on the
	// error paths ONLY: a defer would run on the success return too and
	// delete the template the run just created (which is exactly what
	// the live host hit 2026-12-02: every re-provisioner pass created
	// the 10 GiB base + diff, deleted both, and SandboxBaseReady could
	// never return true — the "base image missing or stale" loop that
	// never ended).
	fail := func(err error) error {
		os.RemoveAll(baseVHD)
		os.RemoveAll(diffVHD)
		return err
	}
	// 1. The base: an empty VHD, formatted NTFS (the format step needs
	// a write access to the disk — the elevated setup provides it).
	params := &vhd.CreateVirtualDiskParameters{
		Version: 2,
		Version2: vhd.CreateVersion2{
			MaximumSize:      scratchVHDSizeInBytes,
			BlockSizeInBytes: scratchVHDBlockSizeInMB * 1024 * 1024,
		},
	}
	h, err := vhd.CreateVirtualDisk(baseVHD, vhd.VirtualDiskAccessNone, vhd.CreateVirtualDiskFlagNone, params)
	if err != nil {
		return fail(fmt.Errorf("creating the base VHD: %w", err))
	}
	ferr := computestorage.FormatWritableLayerVhd(ctx, windows.Handle(h))
	cerr := syscall.CloseHandle(syscall.Handle(h))
	if ferr != nil {
		return fail(fmt.Errorf("formatting the base VHD (NTFS): %w", ferr))
	}
	if cerr != nil {
		return fail(fmt.Errorf("closing the base VHD: %w", cerr))
	}
	// 2. The diff VHD copied per container.
	if err := vhd.CreateDiffVhd(diffVHD, baseVHD, scratchVHDBlockSizeInMB); err != nil {
		return fail(fmt.Errorf("creating the differencing VHD: %w", err))
	}
	// 3. The location marker: the diff's parent hint is frozen to this
	// path, so a future run verifies the template was built here before
	// trusting it (a moved template is rebuilt instead of poisoning
	// every scratch copy).
	return writeTemplateMarker(tplDir)
}

const templateMarkerName = "template.json"

// templateMarkerPath is the template's build-location marker.
func templateMarkerPath(tplDir string) string {
	return filepath.Join(tplDir, templateMarkerName)
}

// writeTemplateMarker records where the template pair was built.
func writeTemplateMarker(tplDir string) error {
	data, err := json.Marshal(struct{ Path string }{Path: tplDir})
	if err != nil {
		return err
	}
	return os.WriteFile(templateMarkerPath(tplDir), data, 0o644)
}

// templateAt verifies a PRESENT template is usable at tplDir: the
// marker must name this path, or (no marker — an older build or a
// manual repair) an activation probe must confirm the diff's parent
// hint still resolves. A verified marker-less template gets its marker
// written.
func templateAt(tplDir string) error {
	marker := templateMarkerPath(tplDir)
	if data, err := os.ReadFile(marker); err == nil {
		var m struct{ Path string }
		if err := json.Unmarshal(data, &m); err == nil && m.Path == tplDir {
			return nil // built here — good
		}
		return fmt.Errorf("the scratch template was built at %q, not %q", m.Path, tplDir)
	}
	if templateProbeable(tplDir) {
		if err := writeTemplateMarker(tplDir); err != nil {
			return err
		}
		return nil
	}
	return errors.New("the scratch template cannot be activated (its parent VHD is missing or moved)")
}

// copyFile copies src to dst (a full byte copy — the template diff is
// a few MB).
func copyFile(dst, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	return out.Close()
}

// templateProbeable copies the template diff into a throwaway layer at
// the same relative depth as a real user scratch (<base>/../_tplprobe/
// scratch-home/scratch — the diff's relative parent layout) and
// activates it. Always cleans up.
func templateProbeable(tplDir string) bool {
	// tplDir = <data>/sandboxes/base/scratch-template — a user scratch
	// home sits at <data>/sandboxes/<handle>/scratch-home, so the probe
	// home goes under <data>/sandboxes too.
	probeHome := filepath.Join(filepath.Dir(filepath.Dir(tplDir)), "_tplprobe", "scratch-home")
	layerDir := filepath.Join(probeHome, "scratch")
	defer os.RemoveAll(filepath.Dir(probeHome))
	if err := os.MkdirAll(layerDir, 0o755); err != nil {
		return false
	}
	if err := copyFile(filepath.Join(layerDir, "sandbox.vhdx"), filepath.Join(tplDir, scratchDiffVHDName)); err != nil {
		return false
	}
	di := hcsshim.DriverInfo{HomeDir: probeHome}
	if err := hcsshim.ActivateLayer(di, "scratch"); err != nil {
		return false
	}
	_ = hcsshim.DeactivateLayer(di, "scratch")
	return true
}

// layerImported reports whether a layer's CIM import is COMPLETE (the
// resume check: the completion marker AND the .cim file on disk — a
// marker without the CIM is a crashed/legacy state).
func layerImported(baseDir, id, cimPath string) bool {
	if !hasLayerComplete(baseDir, id) {
		return false
	}
	_, err := os.Stat(cimPath)
	return err == nil
}

// importCimLayer imports a (possibly gzip-compressed) layer blob to a
// CIM via the public hcsshim import (the same one the containerd cimfs
// differ uses). layerPath receives the non-CIM files (Hives/,
// UtilityVM/, layout); cimPath is the .cim file — its region + objectid
// files land beside it (the shared cim-layers dir).
func importCimLayer(ctx context.Context, blob, layerPath, cimPath string, parentLayerPaths, parentLayerCimPaths []string) error {
	f, err := os.Open(blob)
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
	_, err = cimlayer.ImportCimLayerFromTar(ctx, r, layerPath, cimPath, parentLayerPaths, parentLayerCimPaths)
	return err
}

// registryDo performs a GET against the registry API, following the
// registry's own auth challenge: on a 401 with a Bearer
// WWW-Authenticate header it fetches an anonymous token from the realm
// the header names and retries once. Registries may also serve public
// content anonymously (MCR does today) — in that case no token is ever
// fetched.
func registryDo(ctx context.Context, path string, accepts []string) (*http.Response, error) {
	doOnce := func(token string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, winBaseRegistry+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", winBaseUserAgent)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for _, a := range accepts {
			req.Header.Add("Accept", a)
		}
		return http.DefaultClient.Do(req)
	}
	resp, err := doOnce("")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		header := resp.Header.Get("WWW-Authenticate")
		resp.Body.Close()
		token, terr := registryAuth(ctx, header)
		if terr != nil {
			return nil, terr
		}
		resp, err = doOnce(token)
		if err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// registryAuth fetches an anonymous pull token from the realm named by a
// 401's WWW-Authenticate header (Bearer realm="…",service="…",scope="…" —
// the registry is the authority on where its token endpoint is; never
// hardcode the URL — MCR's old /oauth2/token URL now 200s an HTML
// portal page).
func registryAuth(ctx context.Context, header string) (string, error) {
	params := map[string]string{}
	for _, part := range strings.Split(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(header), "Bearer")), ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 {
			params[kv[0]] = strings.Trim(kv[1], `"`)
		}
	}
	realm := params["realm"]
	if realm == "" {
		return "", fmt.Errorf("the registry's 401 challenge names no token realm (WWW-Authenticate: %q)", header)
	}
	u, err := url.Parse(realm)
	if err != nil {
		return "", err
	}
	q := u.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	if s := params["scope"]; s != "" {
		q.Set("scope", s)
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", winBaseUserAgent)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d from the registry's token endpoint (%s)", resp.StatusCode, u.Host)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if isHTMLBody(body, resp.Header.Get("Content-Type")) {
		return "", fmt.Errorf("the registry's token endpoint (%s) returned an HTML page instead of a JSON token — a network filter, proxy, or captive portal is probably intercepting the connection; the request must reach %s unfiltered", u.Host, u.Host)
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &t); err != nil {
		return "", fmt.Errorf("parsing the token response from %s: %w", u.Host, err)
	}
	if t.Token != "" {
		return t.Token, nil
	}
	if t.AccessToken != "" {
		return t.AccessToken, nil
	}
	return "", fmt.Errorf("the registry's token endpoint (%s) returned no token", u.Host)
}

// resolveManifestDigest resolves the tag to a concrete amd64 windows
// manifest digest: the tag may be an image INDEX (multi-arch) — find the
// amd64/windows entry — or a single manifest (use the content digest,
// computed as the sha256 of the manifest content — its definition).
func resolveManifestDigest(ctx context.Context) (string, error) {
	body, err := registryGet(ctx, "/v2/"+winBaseImage+"/manifests/"+winBaseTag, manifestAccepts...)
	if err != nil {
		return "", err
	}
	// An index: pick the amd64/windows entry.
	var index struct {
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				Architecture string `json:"architecture"`
				OS           string `json:"os"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(body, &index); err == nil && len(index.Manifests) > 0 {
		for _, m := range index.Manifests {
			if m.Platform.OS == "windows" && m.Platform.Architecture == "amd64" {
				return m.Digest, nil
			}
		}
		return "", fmt.Errorf("the image index has no amd64/windows entry")
	}
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// registryGet performs an authenticated registry GET (see registryDo)
// and returns the JSON body. A 200 with an HTML body is the signature
// of network interception and is reported as such, not as a JSON parse
// error.
func registryGet(ctx context.Context, path string, accepts ...string) ([]byte, error) {
	resp, err := registryDo(ctx, path, accepts)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d for %s", resp.StatusCode, path)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if isHTMLBody(body, resp.Header.Get("Content-Type")) {
		return nil, fmt.Errorf("the registry returned an HTML page for %s instead of JSON — a network filter, proxy, or captive portal is probably intercepting the connection to %s; the request must reach the registry unfiltered", path, winBaseRegistry)
	}
	return body, nil
}

// registryDownload streams a registry blob to dest (the same
// .part-then-rename atomicity as the plain downloader).
func registryDownload(ctx context.Context, path, dest string, progress func(frac float64, detail string)) error {
	resp, err := registryDo(ctx, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d for the blob", resp.StatusCode)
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
		return fmt.Errorf("incomplete blob download (%d of %d bytes)", written, resp.ContentLength)
	}
	return os.Rename(part, dest)
}

// dirIsNonEmpty and the layer completion marker are in
// sandbox_base_common.go (shared with the resume-check tests).
