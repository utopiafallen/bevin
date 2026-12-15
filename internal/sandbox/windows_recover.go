//go:build windows

package sandbox

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	hcsshim "github.com/Microsoft/hcsshim"
	"github.com/Microsoft/hcsshim/computestorage"
)

// recoverScratchGuidance is the exact remediation pointer the terminal
// setupRootFS failures carry: stop the server (it holds the union mount and
// the stale state), then run the ladder from the CLI. It prints what it
// finds at each step and never touches VHDX content — a step is only "done"
// when the composed rootfs is usable.
func recoverScratchGuidance(handle string) string {
	return "stop the bevin server and run: bevin sandbox-recover-scratch " + handle + " — it walks the recovery steps (CIM filter, scratch VHDX, overlay re-attach, HCS layer re-activation) and prints what it finds at each step; every step leaves the VHDX content untouched"
}

// errText renders an error for a report line (nil → "(none)").
func errText(err error) string {
	if err == nil {
		return "(none)"
	}
	return err.Error()
}

// probeRootfs composes the rootfs read-only: ensure the top CIM is mounted,
// (re)attach the union filter, and stat the marker. No state changes beyond
// attaching what the union needs — safe for a handle the server is not
// currently using.
func (b *windowsBackend) probeRootfs(ctx context.Context, rfs *cimRootfs, top baseLayer) bool {
	if err := b.ensureCIMMounted(rfs, top); err != nil {
		return false
	}
	if err := b.attachUnion(ctx, rfs); err != nil {
		return false
	}
	return rootfsUp(rfs)
}

// recoverScratch walks the scratch-recovery ladder for one handle: probe
// what is actually alive, repair the dead registration in place (detach the
// overlay filter, re-activate the SAME scratch VHDX), and report each step.
// ok=true only when the composed rootfs is usable; err on a hard internal
// failure. Content is never touched — a step is "done" when the composed
// rootfs is usable, not when a call returned nil.
func (b *windowsBackend) recoverScratch(ctx context.Context, handle string) (string, bool, error) {
	say := func(step, detail string) string { return step + "\n    " + detail }
	var report []string
	report = append(report, "recovering the scratch for handle "+handle+" (every step is content-safe — the scratch VHDX is never written)")

	// No container storage at all → nothing to recover (checked first: it is
	// independent of the base image and the most common "no-op" answer).
	rfs, err := b.rootfsFor(handle)
	if err != nil {
		return strings.Join(append(report, say("layer geometry", "cannot derive: "+errText(err))), "\n"), false, nil
	}
	if _, err := os.Stat(rfs.scratchHome); err != nil {
		return strings.Join(append(report, say("container storage", "none found at "+rfs.scratchHome+" — nothing to recover")), "\n"), false, nil
	}
	report = append(report, say("container storage", "present at "+rfs.scratchHome))

	base, err := b.loadBase()
	if err != nil {
		full := append(append([]string{}, report...), say("base image", "cannot load: "+errText(err)+" — the provisioned base image record is missing; run the setup wizard's base-image step first and re-run this command"))
		return strings.Join(full, "\n"), false, nil
	}
	if len(base.Layers) == 0 {
		full := append(append([]string{}, report...), say("base image", "the base image record has no layers — re-provision the base"))
		return strings.Join(full, "\n"), false, nil
	}
	top := base.Layers[len(base.Layers)-1]

	// The CIM side of the base: a broken CIM presents exactly the dead-view
	// symptom, and the ladder cannot fix the image in place — it must be
	// re-provisioned (the data VHDX is safe).
	if err := b.ensureCIMMounted(rfs, top); err != nil {
		report = append(report, say("CIM check", "UNHEALTHY — "+errText(err)+" — the base image may itself be broken; if the steps below fail, re-provision the base image (everything here leaves the data VHDX untouched)"))
	} else {
		report = append(report, say("CIM check", "the base image's top CIM mounts under the container's deterministic GUID"))
	}

	// The data file.
	vhdxPath := filepath.Join(b.scratchLayerDir(handle), scratchVHDName)
	st, err := os.Stat(vhdxPath)
	if err != nil {
		return strings.Join(append(report, say("scratch VHDX", "missing: "+errText(err)+" — nothing to recover")), "\n"), false, nil
	}
	report = append(report, say("scratch VHDX", vhdxPath+" ("+fmt.Sprintf("%.1f MB", float64(st.Size())/(1024*1024))+") present"))

	// Read-only live probe: if the rootfs composes, the stale state is gone.
	if b.probeRootfs(ctx, rfs, top) {
		report = append(report, say("live probe", "the rootfs already composes — the stale state is gone; the next sandbox call for this handle works"))
		return strings.Join(report, "\n"), true, nil
	}
	report = append(report, say("live probe", "the rootfs does NOT compose (the dead-view symptom) — walking the repair ladder"))

	// Level 1: drop the stale overlay-filter mapping; re-attach fresh.
	if derr := computestorage.DetachOverlayFilter(ctx, rfs.scratchVol, "UnionFS"); derr != nil {
		report = append(report, say("overlay filter", "could not detach (ignored, best-effort): "+errText(derr)))
	} else {
		report = append(report, say("overlay filter", "detached the stale overlay-filter mapping (best-effort step)"))
	}
	if b.probeRootfs(ctx, rfs, top) {
		report = append(report, say("re-attach result", "CLEARED — the freshly attached union serves the scratch rootfs"))
		return strings.Join(report, "\n"), true, nil
	}

	// The compute system the host still thinks exists over this scratch: its
	// state IS the scratch VHDX + the mounts, so terminating the orphan frees
	// the registration the re-activation must rewrite.
	cid := b.containerID(handle)
	if c, err := hcsshim.OpenContainer(cid); err == nil {
		c.Terminate()
		_ = c.WaitTimeout(60 * time.Second)
		c.Close()
		report = append(report, say("orphaned compute system", "terminated compute system "+cid+" (best-effort step)"))
	} else {
		report = append(report, say("orphaned compute system", "none registered under "+cid+" (nothing to free)"))
	}

	// The real re-registration: deactivate + re-activate the SAME VHDX.
	di := hcsshim.DriverInfo{HomeDir: rfs.scratchHome}
	if derr := hcsshim.DeactivateLayer(di, rfs.scratchID); derr != nil {
		report = append(report, say("layer deactivation", "could not release the stale registration (ignored, best-effort): "+errText(derr)))
	} else {
		report = append(report, say("layer deactivation", "released the stale layer registration (best-effort step)"))
	}
	if err := hcsshim.ActivateLayer(di, rfs.scratchID); err != nil {
		report = append(report, say("layer re-activation", "FAILED: "+errText(err)))
	} else if vol, err := hcsshim.GetLayerMountPath(di, rfs.scratchID); err != nil || vol == "" {
		report = append(report, say("layer re-activation", "activated, but the mount path did not come back: "+errText(err)))
	} else {
		rfs.scratchVol = vol
		report = append(report, say("layer re-activation", "re-activated the scratch layer over the SAME VHDX (content untouched)"))
	}
	if b.probeRootfs(ctx, rfs, top) {
		report = append(report, say("final probe", "RECOVERED — the scratch rootfs composes; the handle is usable"))
		return strings.Join(report, "\n"), true, nil
	}

	// Still dead: the next options, in order.
	report = append(report, say("final probe", "STILL DOWN — the rootfs does not compose after the in-place steps"))
	report = append(report, "    next options, in order:")
	report = append(report, "    1. reboot the HOST with the bevin server stopped, then run this command again — the stale HCS registration is torn down by the boot")
	report = append(report, "    2. if the CIM check above flagged the base image, re-provision the base (the scratch VHDX and its user data are untouched)")
	report = append(report, "    3. last resort, preserves content: stop the server, back up "+vhdxPath+", delete "+rfs.scratchHome+", restore the backup, re-run this command (a fresh HCS registration around the SAME file)")
	return strings.Join(report, "\n"), false, nil
}
