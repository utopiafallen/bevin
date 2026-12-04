//go:build windows

package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio/pkg/guid"
	hcsshim "github.com/Microsoft/hcsshim"
	"github.com/Microsoft/hcsshim/computestorage"
	"github.com/Microsoft/hcsshim/pkg/cimfs"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// The windows backend drives the Host Compute Service (HCS) — the OS's
// native container API — via hcsshim (Microsoft's Go interface, the same
// library Moby and containerd use). Each user's environment is a
// PROCESS-ISOLATED CIM container (no utility VM): Microsoft re-cut the
// current servercore images to the file-based (CIM) format, and the
// containers that run on hosts without block-CIM support are the
// process-isolated ones — the top CIM layer mounted read-only, a
// per-container VHDX scratch overlaid on it by the UnionFS minifilter:
//
//   - the read-only base: each image layer imported to a CIM at setup
//     (provisioned under <data>/sandboxes/base/, recorded in base.json);
//     the layers are FORKED from their parents at import, so the TOP CIM
//     presents the whole rootfs stack on its own
//   - the per-container RW scratch (<data>/sandboxes/<handle>/scratch):
//     a copy of the provisioned blank.vhdx diff VHD — apps the user
//     installs land in it and survive container + bevin restarts
//   - a mapped directory: the user's data dir → C:\data in the container
//
// NOTE: process isolation means no virtual-machine kernel boundary
// between the container and the host (unlike the older Hyper-V isolated
// mode) — the isolation is the container's own (no /dev/mem, the
// Windows kernel enforces process isolation), not a separate kernel.
const (
	// hcsServiceName is the Windows service NAME (not the localized display
	// name, not the hcsshim Go library) of the Hyper-V Host Compute
	// Service — the service that actually creates the containers.
	// Its binary is C:\Windows\System32\vmcompute.exe; it is registered
	// under the name "vmcompute" on every locale (display name "Hyper-V
	// Host Compute Service" is localized, the service name is not).
	hcsServiceName = "vmcompute"
	hcsOwner       = "bevin"   // the Owner field used to find our containers
	dataMount      = `C:\data` // where the user's data dir is mapped in

	// containerFileOpTimeout is the guest-process deadline for the file
	// reads/writes (a healthy write is milliseconds; 60s is the wedge
	// detector — and the deadline path then verifies the artifact).
	containerFileOpTimeout = 60 * time.Second

	// scratchLayerID is the wclayer layer name for a container's scratch
	// (its layer folder holds the sandbox.vhdx copy).
	scratchLayerID = "scratch"
	scratchVHDName = "sandbox.vhdx"
)

// bevinGUIDNamespace is the RFC 4122 DNS namespace — the V5 base for the
// per-container GUIDs (the CIM volume, the HCS layer ID). Deterministic
// per container name: a recreate (bevin restart, Restart) derives the
// SAME GUIDs and reattaches the same on-host mounts instead of leaking
// new ones.
var bevinGUIDNamespace = guid.GUID{
	Data1: 0x6ba7b810, Data2: 0x9dad, Data3: 0x11d1,
	Data4: [8]byte{0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8},
}

// cimVolumePath is where a CIM mounted under a given GUID appears
// (the CimFS mount point format — \\?\Volume{<guid>}).
func cimVolumePath(g guid.GUID) string {
	return `\\?\Volume{` + strings.ToLower(g.String()) + `}\`
}

// baseImage is base.json — the base image (in order, read-only). Format
// must be the CIM format the current provisioner writes; the top layer's
// CIM is the one the backend mounts.
type baseImage struct {
	Format string      `json:"format"`
	Layers []baseLayer `json:"layers"`
}

type baseLayer struct {
	ID   string `json:"id"`
	Path string `json:"path"` // the layer's dir (non-CIM files)
	Cim  string `json:"cim"`  // the layer's .cim file
}

type windowsBackend struct {
	dataDir string
	cfg     Config
	// ptyMu/ptySessions: the live console-session registry (in-memory —
	// a bevin restart loses it, like the linux registry; the container's
	// teardown orphans any surviving console process); envMu serializes
	// environment-use operations per user (the WS2 concurrency rule).
	// keepalives: the live keepalive process handles, per container
	// handle (in-memory — see startKeepalive for the lifetime rule).
	kaMu        sync.Mutex
	ptyMu       sync.Mutex
	ptySessions map[string]*winPtySession
	keepalives  map[string]hcsshim.Process
	envMu       *envLocks
}

func newWindows(dataDir string, cfg Config) *windowsBackend {
	return &windowsBackend{dataDir: dataDir, cfg: cfg, ptySessions: map[string]*winPtySession{}, keepalives: map[string]hcsshim.Process{}, envMu: newEnvLocks()}
}

// windowsState is the per-user bookkeeping kept in state.json (next to the
// scratch, mirroring the linux backend). It records the container-storage
// baseline so the disk-usage cap counts GROWTH over it.
type windowsState struct {
	// BaseBytes is the scratch size captured at first creation — the
	// baseline for the disk cap's growth-over-baseline. The scratch VHDX
	// starts as a small sparse diff (the base OS lives in the read-only
	// CIM), so the baseline is small at creation and the cap effectively
	// counts everything the container writes.
	BaseBytes int64 `json:"base_bytes"`
	// The container's HCN networking ids (the NAT network, the NAT
	// endpoint, and the host namespace — see windows_network.go).
	// Persisted so a bevin restart reuses them (no HCN leak) and Remove
	// can delete them. "" when the networking has not been created yet
	// (a pre-networking container — setupNetwork creates it on the next
	// (re)create).
	NetNetworkID   string `json:"net_network_id,omitempty"`
	NetEndpointID  string `json:"net_endpoint_id,omitempty"`
	NetNamespaceID string `json:"net_namespace_id,omitempty"`
}

func (b *windowsBackend) statePath(handle string) string {
	return filepath.Join(UserSandboxDir(b.dataDir, handle), "state.json")
}

// captureBaseline records the scratch size in state.json, once, at first
// creation — the baseline for the disk cap's growth-over-baseline.
// Idempotency is by state.json EXISTENCE, NOT base_bytes != 0: the
// scratch starts small, so the baseline is legitimately ~0 and a
// "!= 0" guard would re-capture on every re-creation and reset the
// counter to the current (grown) size. Remove deletes the whole per-user
// sandbox dir (state.json included), so a Remove+re-create re-captures
// from scratch (correct).
func (b *windowsBackend) captureBaseline(handle string) {
	if _, err := os.Stat(b.statePath(handle)); err == nil {
		return // already captured
	}
	st := windowsState{BaseBytes: DirSize(b.scratchHomeDir(handle))}
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	_ = os.WriteFile(b.statePath(handle), data, 0o600)
}

// Runtime reports whether the windows container runtime is ready: bevin
// elevated (HCS requires admin), the Host Compute Service running, the
// CimFS image format supported by this Windows build (the process-
// isolated CIM containers). The base container image is a SEPARATE gate
// (the setup's base provisioning + the server's background re-provisioner
// — setup/sandbox.go): folding it into Runtime().OK deadlocks setup,
// because the base download only starts once the runtime reports ready,
// and the runtime was never ready until the download had finished. Must
// be cheap (no container is created or started by it).
func (b *windowsBackend) Runtime(_ context.Context) Runtime {
	if !isElevated() {
		return Runtime{false, "bevin must run as Administrator: the Host Compute Service (which creates the containers) requires it"}
	}
	if ok, detail := hcsServiceState(); !ok {
		return Runtime{false, "the Windows Host Compute Service (vmcompute) is not " + detail + " — enable it (services.msc → “Hyper-V Host Compute Service” → Start, set to Automatic)"}
	}
	if !cimfs.IsCimFSSupported() {
		return Runtime{false, "the CimFS container image format is not supported on this Windows build — update Windows to a build that ships CimFS"}
	}
	return Runtime{true, "Host Compute Service running; CimFS (process-isolated containers) supported"}
}

// hcsServiceState queries the Host Compute Service through the service
// control manager (pure Go, no WMI/PowerShell).
func hcsServiceState() (bool, string) {
	m, err := mgr.Connect()
	if err != nil {
		return false, "reachable (cannot open the service control manager: " + err.Error() + ")"
	}
	defer m.Disconnect()
	s, err := m.OpenService(hcsServiceName)
	if err != nil {
		return false, "installed (cannot open the service: " + err.Error() + ")"
	}
	defer s.Close()
	st, err := s.Query()
	if err != nil {
		return false, "queryable (cannot query the service: " + err.Error() + ")"
	}
	if st.State == svc.Running {
		return true, "running"
	}
	return false, serviceNameState(st.State)
}

func serviceNameState(st svc.State) string {
	switch st {
	case svc.Stopped:
		return "stopped — start it"
	case svc.StartPending:
		return "starting"
	case svc.StopPending:
		return "stopping"
	default:
		return fmt.Sprintf("in state %d", int(st))
	}
}

// isElevated reports whether the bevin process holds an elevated
// (administrator) token — required for HCS.
func isElevated() bool {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token); err != nil {
		return false
	}
	defer windows.CloseHandle(windows.Handle(token))
	return token.IsElevated()
}

func (b *windowsBackend) containerID(handle string) string { return "bevin-" + handle }

// scratchHomeDir is the wclayer HomeDir for the container's scratch
// (the scratch is the layer "scratch" inside it — its folder holds the
// sandbox.vhdx copy).
func (b *windowsBackend) scratchHomeDir(handle string) string {
	return filepath.Join(UserSandboxDir(b.dataDir, handle), "scratch-home")
}

// scratchLayerDir is the scratch's layer folder (the wclayer path).
func (b *windowsBackend) scratchLayerDir(handle string) string {
	return filepath.Join(b.scratchHomeDir(handle), scratchLayerID)
}

// scratchTemplateVHD is the provisioned differencing VHD every container's
// scratch is a copy of.
func (b *windowsBackend) scratchTemplateVHD() string {
	return filepath.Join(BaseDir(b.dataDir), "scratch-template", "blank.vhdx")
}
func (b *windowsBackend) baseJSONPath() string {
	return filepath.Join(BaseDir(b.dataDir), "base.json")
}

func (b *windowsBackend) loadBase() (*baseImage, error) {
	data, err := os.ReadFile(b.baseJSONPath())
	if err != nil {
		return nil, fmt.Errorf("base image not provisioned: %w", err)
	}
	var bi baseImage
	if err := json.Unmarshal(data, &bi); err != nil {
		return nil, fmt.Errorf("corrupt base image record: %w", err)
	}
	if bi.Format != "cim" {
		return nil, errors.New("the base image is in the old (pre-CIM) format — it must be re-provisioned (the setup's base step, or the server's automatic re-provision, does that)")
	}
	if len(bi.Layers) == 0 {
		return nil, errors.New("the base image record lists no layers")
	}
	top := bi.Layers[len(bi.Layers)-1]
	if _, err := os.Stat(top.Cim); err != nil {
		return nil, fmt.Errorf("the base image's top CIM is missing: %w", err)
	}
	return &bi, nil
}

// diskState is the state when HCS reports no such compute system:
// storage on disk = stopped, otherwise absent.
func (b *windowsBackend) diskState(handle string) State {
	if _, err := os.Stat(b.scratchHomeDir(handle)); err == nil {
		return StateStopped
	}
	return StateAbsent
}

// Status reports the current state of the user's container.
func (b *windowsBackend) Status(_ context.Context, handle string) (Info, error) {
	props, err := hcsshim.GetContainers(hcsshim.ComputeSystemQuery{Owners: []string{hcsOwner}})
	if err != nil {
		// HCS itself is unreachable — report the on-disk state rather
		// than failing the status call.
		return Info{handle, b.diskState(handle)}, nil
	}
	for _, p := range props {
		if p.ID == b.containerID(handle) {
			if p.State == "Running" && !p.Stopped {
				return Info{handle, StateRunning}, nil
			}
			return Info{handle, StateStopped}, nil
		}
	}
	return Info{handle, b.diskState(handle)}, nil
}

// containerState reports HCS's view of the named compute system (the
// same owner-scoped query the Status dashboard uses). found=false when
// the query cannot see the system — HCS unreachable, or the system
// carries no Owner field — and the caller must NOT act on the running
// bit in that case (a running system it cannot see must not be
// terminated "for being a zombie").
func (b *windowsBackend) containerState(id string) (found, running bool) {
	props, err := hcsshim.GetContainers(hcsshim.ComputeSystemQuery{Owners: []string{hcsOwner}})
	if err != nil {
		return false, false
	}
	for _, p := range props {
		if p.ID == id {
			return true, p.State == "Running" && !p.Stopped
		}
	}
	return false, false
}

// Stats reports the container's current usage (CPU-seconds + resident
// memory) from HCS's container statistics. Only a RUNNING container has
// live usage — a stopped/absent one reports zero.
func (b *windowsBackend) Stats(ctx context.Context, handle string) (Stats, error) {
	info, err := b.Status(ctx, handle)
	if err != nil {
		return Stats{}, err
	}
	if info.State != StateRunning {
		return Stats{}, nil // stopped or absent: no live usage
	}
	c, err := hcsshim.OpenContainer(b.containerID(handle))
	if err != nil {
		if notFound(err) {
			return Stats{}, nil
		}
		return Stats{}, err
	}
	defer c.Close()
	stats, err := c.Statistics()
	if err != nil {
		return Stats{Running: true}, nil // running, but the stats are unavailable
	}
	return Stats{
		Running:     true,
		CPUSec:      float64(stats.Processor.TotalRuntime100ns) / 1e7,
		MemoryBytes: stats.Memory.UsageCommitBytes,
	}, nil
}

// Ensure creates (when needed) and starts the user's container. The
// compute system is reattached when it still exists (its state — the
// scratch VHDX, the CIM mount, the UnionFS filter — lives on the host,
// so a bevin restart loses nothing).
func (b *windowsBackend) Ensure(ctx context.Context, handle string) (Info, error) {
	id := b.containerID(handle)

	// Reattach path: the compute system still exists (a bevin restart,
	// or the container was left running/stopped on the host). A truly
	// RUNNING system is a no-op success (its keepalive lives in the
	// container and survived the bevin restart — no second one). A Start
	// that is refused (INVALID_STATE) on a NON-running system is the
	// zombie signature: the system is terminated but not yet garbage-
	// collected, the object still opens, and only HCS's own GC would
	// ever destroy it. Terminate the zombie NOW and recreate below
	// instead of misreporting "running": waiting for the GC is what
	// leaves the on-host rootfs stale (the CIM mount dropped, the
	// UnionFS filter still attached — the dead union view the create
	// path then finds; setupRootFS self-heals that state on the
	// recreate too).
	if c, err := hcsshim.OpenContainer(id); err == nil {
		found, running := b.containerState(id)
		if found && running {
			c.Close()
			return Info{handle, StateRunning}, nil
		}
		if serr := c.Start(); serr == nil {
			if kerr := b.startKeepalive(ctx, c, handle); kerr != nil {
				c.Close()
				return Info{}, kerr
			}
			c.Close()
			return Info{handle, StateRunning}, nil
		} else if !alreadyRunning(serr) {
			c.Close()
			return Info{}, fmt.Errorf("starting the existing container failed: %w", serr)
		} else if found && !running {
			// The state query PROVES the system is not running, yet
			// Start was refused as invalid-state — the zombie.
			if terr := c.Terminate(); terr != nil && !alreadyStopped(terr) && !operationPending(terr) {
				c.Close()
				return Info{}, fmt.Errorf("starting the existing container failed: %w", serr)
			}
			_ = c.WaitTimeout(60 * time.Second)
			c.Close()
			// Zombie terminated — fall through to the create path.
		} else {
			// The classifier says "already running" and the state
			// query cannot prove otherwise (HCS unreachable, or the
			// system carries no Owner field) — the no-op path.
			c.Close()
			return Info{handle, StateRunning}, nil
		}
	} else if !notFound(err) {
		return Info{}, fmt.Errorf("looking up the container failed: %w", err)
	}

	// Create path: assemble the rootfs + build the HCS create document
	// (CIM + UnionFS scratch + the data dir mapping) and create + start.
	doc, err := b.buildConfig(ctx, handle)
	if err != nil {
		return Info{}, err
	}
	if err := hcsCreateV2(id, doc); err != nil {
		return Info{}, fmt.Errorf("creating the container failed: %w", err)
	}
	c, err := hcsshim.OpenContainer(id)
	if err != nil {
		return Info{}, fmt.Errorf("opening the new container failed: %w", err)
	}
	if err := c.Start(); err != nil {
		_ = c.Terminate()
		c.Close()
		return Info{}, fmt.Errorf("starting the new container failed: %w", err)
	}
	if err := b.startKeepalive(ctx, c, handle); err != nil {
		c.Close()
		return Info{}, err
	}
	c.Close()
	return Info{handle, StateRunning}, nil
}

// startKeepalive launches the infinite-keepalive process that keeps the
// container alive (a container with no guest processes can be reaped).
//
// The process handle is HELD (in b.keepalives), never dropped: dropping
// it (the old fire-and-forget p.Close()) unregisters hcsshim's exit
// callback, so the keepalive's eventual exit — at every container
// stop/teardown — surfaces as two hcsshim ERROR lines ("callbackNumber
// does not exist in callbackMap" + "the handle generating this
// notification has been closed"). Holding the handle until the process
// actually exits lets the exit notification be consumed cleanly. The
// handle is released (a) when a newer keepalive replaces it — the
// previous process is dead by then, and a bounded WaitTimeout lets its
// exit notification be consumed BEFORE the close (a close that wins the
// race re-logs the hcsshim noise) — and (b) on Remove. A bevin restart
// orphans the in-memory handle; the OS reclaims it with the process, and
// the reattach path never creates a second keepalive for a running
// container.
func (b *windowsBackend) startKeepalive(ctx context.Context, c hcsshim.Container, handle string) error {
	pc := &hcsshim.ProcessConfig{
		CommandLine:      `C:\Windows\System32\cmd.exe /d /c ping 127.0.0.1 -t`,
		WorkingDirectory: dataMount,
	}
	p, err := c.CreateProcess(pc)
	if err != nil {
		return fmt.Errorf("starting the container keepalive failed: %w", err)
	}
	var old hcsshim.Process
	b.kaMu.Lock()
	if op, ok := b.keepalives[handle]; ok {
		old = op
	}
	b.keepalives[handle] = p
	b.kaMu.Unlock()
	if old != nil {
		// The replaced keepalive died with its (stopped) container — give
		// its exit notification a bounded time to be consumed before the
		// handle closes (closing first unregisters the callback mid-
		// notification: an hcsshim "failed wait" ERROR line).
		_ = old.WaitTimeout(3 * time.Second)
		_ = old.Close()
	}
	_ = ctx
	return nil
}

// closeKeepalive releases the container's keepalive handle (Remove —
// the storage is deleted; a Stop/Restart leaves the entry, its process
// is dead with the container and the handle is released on replacement).
func (b *windowsBackend) closeKeepalive(handle string) {
	b.kaMu.Lock()
	p, ok := b.keepalives[handle]
	if ok {
		delete(b.keepalives, handle)
	}
	b.kaMu.Unlock()
	if ok {
		_ = p.Close()
	}
}

// cimRootfs is the assembled root filesystem of one container (the
// on-host mounts backing its HCS config). Every field is derivable from
// the handle (the GUIDs are deterministic), so a teardown after a bevin
// restart can find the same mounts.
type cimRootfs struct {
	scratchHome string    // the scratch's wclayer HomeDir
	scratchID   string    // the scratch layer's name inside it
	scratchVol  string    // the activated scratch's \\?\Volume{GUID} ("" = unknown)
	cimVol      string    // the mounted top CIM's \\?\Volume{GUID}\
	cimGUID     guid.GUID // the top CIM's mount GUID
	layerID     string    // the HCS Layers entry ID — the CIM volume's own GUID
}

// rootfsFor derives the container's rootfs handles WITHOUT side effects
// (the teardown path — after a bevin restart the scratchVol is unknown
// until re-activation, which teardown does not need). guid.NewV5 errors
// only for a bad namespace; the namespace is a compile-time constant, so
// the error is unreachable in practice.
func (b *windowsBackend) rootfsFor(handle string) (*cimRootfs, error) {
	cimG, err := guid.NewV5(bevinGUIDNamespace, []byte(b.containerID(handle)))
	if err != nil {
		return nil, err
	}
	return &cimRootfs{
		scratchHome: b.scratchHomeDir(handle),
		scratchID:   scratchLayerID,
		cimVol:      cimVolumePath(cimG),
		cimGUID:     cimG,
		// The HCS layer ID MUST be the CIM volume's own GUID — HCS
		// derives it from the volume (hcsshim's cimlayer.LayerID:
		// "since each mounted volume has a unique GUID, just return
		// the same GUID as ID"); a foreign GUID = "The parameter is
		// incorrect."
		layerID: strings.Trim(cimG.String(), "{}"),
	}, nil
}

// setupRootFS assembles the container's root filesystem (IDEMPOTENT — a
// bevin restart or a Restart re-finds the live on-host mounts instead of
// recreating them, because every artifact is keyed by the container's
// deterministic GUID):
//
//  1. the per-container scratch: a copy of the provisioned blank.vhdx
//     diff VHD, in its wclayer layer folder;
//  2. activating it attaches the VHDX — the layer's mount path is a
//     \\?\Volume{GUID} (the UnionFS filter and the HCS VolumePath both
//     require that shape — a folder is not enough);
//  3. the TOP CIM mounted read-only (its fork chain presents the whole
//     rootfs stack — no runtime layer merge);
//  4. the UnionFS minifilter over the scratch volume, composing the CIM's
//     Files tree (RO) under the scratch (RW);
//  5. a sanity check that the composed rootfs actually came up.
func (b *windowsBackend) setupRootFS(ctx context.Context, handle string) (*cimRootfs, error) {
	base, err := b.loadBase()
	if err != nil {
		return nil, err
	}
	top := base.Layers[len(base.Layers)-1]
	rfs, err := b.rootfsFor(handle)
	if err != nil {
		return nil, err
	}

	// 1. The scratch VHDX copy (first creation only — a copy of the
	// template diff is a few MB until the container writes to it).
	layerDir := b.scratchLayerDir(handle)
	if err := os.MkdirAll(layerDir, 0o755); err != nil {
		return nil, err
	}
	sandboxVHD := filepath.Join(layerDir, scratchVHDName)
	if _, err := os.Stat(sandboxVHD); err != nil {
		if err := copyFile(sandboxVHD, b.scratchTemplateVHD()); err != nil {
			return nil, fmt.Errorf("preparing the container's writable scratch failed (the provisioned scratch template is missing or unreadable): %w", err)
		}
	}

	// 2. Activate the scratch (idempotent: an already-activated layer
	// answers GetLayerMountPath; ActivateLayer is the cold path).
	di := hcsshim.DriverInfo{HomeDir: rfs.scratchHome}
	scratchVol, err := hcsshim.GetLayerMountPath(di, rfs.scratchID)
	if err != nil {
		if aerr := hcsshim.ActivateLayer(di, rfs.scratchID); aerr != nil {
			return nil, fmt.Errorf("mounting the container's writable scratch failed: %w", aerr)
		}
		if scratchVol, err = hcsshim.GetLayerMountPath(di, rfs.scratchID); err != nil {
			return nil, fmt.Errorf("mounting the container's writable scratch failed: %w", err)
		}
	}
	rfs.scratchVol = scratchVol

	// 3. The top CIM volume (idempotent: a live mount under the same
	// deterministic GUID is reused).
	if err := b.ensureCIMMounted(rfs, top); err != nil {
		return nil, err
	}

	// 4. The UnionFS overlay: the top CIM's Files tree (RO) under the
	// scratch volume (RW). A re-assembly (a Restart) finds the filter
	// already attached — that error is then tolerated, and the sanity
	// check below is what actually decides whether the rootfs is up.
	attachErr := b.attachUnion(ctx, rfs)

	// 5. The composed rootfs must present the OS (the CIM's Files carry
	// the whole Windows tree through the fork chain). A failure means
	// the union view is dead — the usual culprit is a STALE filter
	// attachment: HCS's garbage collection of a destroyed compute
	// system drops the CIM mount but leaves the UnionFS filter
	// attached to the scratch volume, and a re-attach then answers
	// already-exists over a view that composes nothing. Re-attaching
	// never heals that — detach the filter, re-mount the CIM if the
	// mount went too, attach FRESH, and re-check once.
	if !rootfsUp(rfs) {
		_ = computestorage.DetachOverlayFilter(ctx, rfs.scratchVol, "UnionFS")
		if err := b.ensureCIMMounted(rfs, top); err != nil {
			return nil, err
		}
		attachErr = b.attachUnion(ctx, rfs)
	}
	if !rootfsUp(rfs) {
		// Second-level heal: the stale state is tied to the SCRATCH
		// VOLUME ITSELF — re-attaching to it keeps answering
		// already-exists under any CIM identity and any rotated
		// volume GUID, while a FRESH scratch volume from the same
		// template attaches cleanly (live host 2026-12-02: the
		// volume's content/registration survived HCS's GC of a
		// destroyed compute system — a state the reference flow
		// (containerd) never reaches, because it attaches a fresh
		// scratch volume every time). Replace the scratch VHDX with a
		// fresh template copy; the old one is preserved in place as a
		// timestamped backup (the user's persistent environment —
		// their real data is the separate C:\data bind mount,
		// untouched).
		if rerr := b.resetScratch(ctx, handle, rfs); rerr != nil {
			return nil, fmt.Errorf("the container's root filesystem did not come up (the UnionFS attach: %v; scratch reset: %v)", attachErr, rerr)
		}
		attachErr = b.attachUnion(ctx, rfs)
		if !rootfsUp(rfs) {
			return nil, fmt.Errorf("the container's root filesystem did not come up (the UnionFS attach: %v, unchanged after a fresh scratch install)", attachErr)
		}
	}
	return rfs, nil
}

// resetScratch replaces the container's scratch VHDX with a fresh copy
// of the provisioned template (releasing the stale layer first). The
// stale VHDX is preserved in place as sandbox.vhdx.stale-<unix> (the
// user's persistent environment — installed packages, HOME — survives
// in the backup; an admin can restore it by renaming it back). A guard
// marker (scratch-home/.scratch-reset) stops a reset storm: if a fresh
// scratch was installed within the last day and the attach STILL
// fails, the failure is not the stale-scratch condition — fail loudly
// instead of looping.
func (b *windowsBackend) resetScratch(ctx context.Context, handle string, rfs *cimRootfs) error {
	home := b.scratchHomeDir(handle)
	layerDir := b.scratchLayerDir(handle)
	sandboxVHD := filepath.Join(layerDir, scratchVHDName)
	marker := filepath.Join(home, ".scratch-reset")
	if fi, err := os.Stat(marker); err == nil && time.Since(fi.ModTime()) < 24*time.Hour {
		return errors.New("a fresh scratch was already installed in the last day and still fails — this is not the stale-scratch condition; needs manual inspection")
	}
	// Release the stale layer: detach any filter the failed attach
	// left behind, then deactivate so the VHD file can be replaced.
	if rfs.scratchVol != "" {
		_ = computestorage.DetachOverlayFilter(ctx, rfs.scratchVol, "UnionFS")
	}
	di := hcsshim.DriverInfo{HomeDir: home}
	if err := hcsshim.DeactivateLayer(di, rfs.scratchID); err != nil {
		return fmt.Errorf("releasing the stale scratch: %w", err)
	}
	// Preserve the stale VHDX in place (a rename — no copy of a
	// potentially multi-GB file).
	if _, err := os.Stat(sandboxVHD); err == nil {
		backup := fmt.Sprintf("%s.stale-%d", sandboxVHD, time.Now().Unix())
		if rerr := os.Rename(sandboxVHD, backup); rerr != nil {
			return fmt.Errorf("backing up the stale scratch: %w", rerr)
		}
		_ = os.WriteFile(marker, []byte(time.Now().Format(time.RFC3339)), 0o644)
	}
	if err := copyFile(sandboxVHD, b.scratchTemplateVHD()); err != nil {
		return fmt.Errorf("installing a fresh scratch from the template: %w", err)
	}
	if err := os.WriteFile(marker, []byte(time.Now().Format(time.RFC3339)), 0o644); err != nil {
		return err
	}
	// Reactivate: the fresh layer comes up as a NEW volume identity.
	if err := hcsshim.ActivateLayer(di, rfs.scratchID); err != nil {
		return fmt.Errorf("mounting the fresh scratch: %w", err)
	}
	vol, err := hcsshim.GetLayerMountPath(di, rfs.scratchID)
	if err != nil {
		return fmt.Errorf("mounting the fresh scratch: %w", err)
	}
	rfs.scratchVol = vol
	return nil
}

// ensureCIMMounted mounts the top CIM under the container's deterministic
// GUID when the mount is missing (no-op when the volume is already there).
func (b *windowsBackend) ensureCIMMounted(rfs *cimRootfs, top baseLayer) error {
	if _, err := os.Stat(rfs.cimVol); err == nil {
		return nil
	}
	vol, err := cimfs.Mount(top.Cim, rfs.cimGUID, 0)
	if err != nil {
		return fmt.Errorf("mounting the base image's CIM failed: %w", err)
	}
	rfs.cimVol = vol
	return nil
}

// attachUnion attaches the container's UnionFS overlay (the top CIM's
// Files tree, RO, under the scratch volume, RW). A filter that is
// already attached answers ALREADY_EXISTS — the caller's sanity check
// (rootfsUp) is the arbiter of whether the attached view is usable.
func (b *windowsBackend) attachUnion(ctx context.Context, rfs *cimRootfs) error {
	return computestorage.AttachOverlayFilter(ctx, rfs.scratchVol, computestorage.LayerData{
		FilterType: "UnionFS",
		Layers:     []computestorage.Layer{{Id: rfs.layerID, Path: filepath.Join(rfs.cimVol, "Files")}},
	})
}

// rootfsUp is the composed-rootfs sanity check: the CIM's Files carry the
// whole Windows tree, so the OS must be present through the union view.
func rootfsUp(rfs *cimRootfs) bool {
	fi, err := os.Stat(filepath.Join(rfs.scratchVol, "Windows", "System32", "cmd.exe"))
	return err == nil && fi.Mode().IsRegular()
}

// teardownRootFS releases the container's on-host mounts (Remove — the
// per-user sandbox dir is deleted afterwards). Tolerant: every step can
// already be gone (a crashed bevin, a host reboot).
func (b *windowsBackend) teardownRootFS(rfs *cimRootfs) {
	bg := context.WithoutCancel(context.Background())
	if rfs.scratchVol != "" {
		_ = computestorage.DetachOverlayFilter(bg, rfs.scratchVol, "UnionFS")
	}
	if rfs.cimVol != "" {
		_ = cimfs.Unmount(rfs.cimVol)
	}
	_ = hcsshim.DeactivateLayer(hcsshim.DriverInfo{HomeDir: rfs.scratchHome}, rfs.scratchID)
}

// buildConfig assembles the container's rootfs and builds the HCS
// CREATE document for a PROCESS-ISOLATED CIM container — the v2 (2.1)
// schema shape the runhcs shim sends on RS5+ (the only implementation
// proven to run CIM containers on this build — the v1 schema's Layers
// field rejects a CIM volume there):
//
//   - Storage.Path   = the scratch volume (the UnionFS view: the top
//     CIM read-only + the per-container VHDX writable) — the container
//     root;
//   - Storage.Layers = the mounted top CIM volume (layer ID = the
//     volume's own GUID);
//   - no HvPartition / HvRuntime / UtilityVM — there is no virtual
//     machine (that is what "process-isolated" means).
func (b *windowsBackend) buildConfig(ctx context.Context, handle string) (string, error) {
	rfs, err := b.setupRootFS(ctx, handle)
	if err != nil {
		return "", err
	}
	// Capture the container-storage baseline (the scratch home) for the
	// disk cap's growth-over-baseline. Best-effort (a failure leaves the
	// baseline 0 → the cap counts the whole storage, a safe over-estimate).
	b.captureBaseline(handle)
	dataDir := UserDataDir(b.dataDir, handle)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return "", err
	}
	// The container's networking (the HCN NAT endpoint's namespace —
	// without it a process-isolated container is offline: zero network
	// adapters). Created once + persisted, so a recreate reuses it.
	_, _, namespaceID, err := b.setupNetwork(handle)
	if err != nil {
		return "", fmt.Errorf("setting up the container's networking failed: %w", err)
	}
	processor := &hcsv2Processor{}
	if b.cfg.Cores > 0 {
		processor.Count = int32(b.cfg.Cores)
	}
	var mem *hcsv2Memory
	if b.cfg.MemoryMB > 0 {
		mem = &hcsv2Memory{SizeInMB: uint64(b.cfg.MemoryMB)}
	}
	doc := &hcsv2ComputeSystem{
		Owner:                             hcsOwner,
		SchemaVersion:                     &hcsv2Version{Major: 2, Minor: 1},
		ShouldTerminateOnLastHandleClosed: true,
		Container: &hcsv2Container{
			GuestOs:   &hcsv2GuestOs{HostName: "bevin"},
			Processor: processor,
			Memory:    mem,
			Storage: &hcsv2Storage{
				// The v2 Storage.Path keeps the trailing backslash
				// (hcsdoc_wcow assembles it that way).
				Path: withTrailingSlash(rfs.scratchVol),
				// The layer ID is the CIM volume's own GUID (HCS
				// derives it from the volume — see rootfsFor).
				Layers: []hcsv2Layer{{Id: rfs.layerID, Path: rfs.cimVol}},
			},
			MappedDirectories: []hcsv2MappedDirectory{
				{HostPath: dataDir, ContainerPath: dataMount},
			},
			// The runhcs shim always ships this (hcsdoc_wcow.go).
			RegistryChanges: &hcsv2RegistryChanges{
				AddValues: []hcsv2RegistryValue{{
					Key:         &hcsv2RegistryKey{Hive: "System", Name: `ControlSet001\Control`},
					Name:        "WaitToKillServiceTimeout",
					Type:        "String",
					StringValue: "2147483647",
				}},
			},
			// The HCN namespace the container's processes join (the NAT
			// endpoint's namespace — see windows_network.go): the
			// container's internet path.
			Networking: &hcsv2Networking{Namespace: namespaceID},
		},
	}
	docJSON, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("building the container's HCS document failed: %w", err)
	}
	return string(docJSON), nil
}

// hcsv2 is the HCS v2 (schema 2.1) document subset — the exact JSON tags
// of hcsshim's internal hcschema types (compute_system.go, container.go,
// storage.go, layer.go, guest_os.go, processor.go, memory.go,
// mapped_directory.go, registry_*.go), which an external module cannot
// import. hcsCreateV2 sends the document to vmcompute.dll's
// HcsCreateComputeSystem — the same entry point hcsshim uses for v1; the
// schema is chosen by the document's SchemaVersion field (the public
// hcsshim API has no v2 create).
type hcsv2Version struct {
	Major int32 `json:"Major,omitempty"`
	Minor int32 `json:"Minor,omitempty"`
}

type hcsv2Layer struct {
	Id   string `json:"Id,omitempty"`
	Path string `json:"Path,omitempty"`
}

type hcsv2Storage struct {
	Path   string       `json:"Path,omitempty"`
	Layers []hcsv2Layer `json:"Layers,omitempty"`
}

type hcsv2GuestOs struct {
	HostName string `json:"HostName,omitempty"`
}

type hcsv2Processor struct {
	Count   int32 `json:"Count,omitempty"`
	Maximum int32 `json:"Maximum,omitempty"`
	Weight  int32 `json:"Weight,omitempty"`
}

type hcsv2Memory struct {
	SizeInMB uint64 `json:"SizeInMB,omitempty"`
}

type hcsv2MappedDirectory struct {
	HostPath      string `json:"HostPath,omitempty"`
	ContainerPath string `json:"ContainerPath,omitempty"`
	ReadOnly      bool   `json:"ReadOnly,omitempty"`
}

type hcsv2RegistryKey struct {
	Hive string `json:"Hive,omitempty"`
	Name string `json:"Name,omitempty"`
}

type hcsv2RegistryValue struct {
	Key         *hcsv2RegistryKey `json:"Key,omitempty"`
	Name        string            `json:"Name,omitempty"`
	Type        string            `json:"Type,omitempty"`
	StringValue string            `json:"StringValue,omitempty"`
}

type hcsv2RegistryChanges struct {
	AddValues []hcsv2RegistryValue `json:"AddValues,omitempty"`
}

type hcsv2Container struct {
	GuestOs           *hcsv2GuestOs          `json:"GuestOs,omitempty"`
	Storage           *hcsv2Storage          `json:"Storage,omitempty"`
	Processor         *hcsv2Processor        `json:"Processor,omitempty"`
	Memory            *hcsv2Memory           `json:"Memory,omitempty"`
	MappedDirectories []hcsv2MappedDirectory `json:"MappedDirectories,omitempty"`
	RegistryChanges   *hcsv2RegistryChanges  `json:"RegistryChanges,omitempty"`
	// Networking attaches the container's processes to an HCN namespace
	// (the NAT endpoint's namespace — see windows_network.go). Without
	// it a process-isolated container has NO network (zero adapters).
	Networking *hcsv2Networking `json:"Networking,omitempty"`
}

// hcsv2Networking is the v2 (2.1) networking block — the HCN namespace
// GUID the container's processes join (hcsschema's schema2 Networking).
type hcsv2Networking struct {
	Namespace string `json:"Namespace,omitempty"`
}

type hcsv2ComputeSystem struct {
	Owner                             string          `json:"Owner,omitempty"`
	SchemaVersion                     *hcsv2Version   `json:"SchemaVersion,omitempty"`
	Container                         *hcsv2Container `json:"Container,omitempty"`
	ShouldTerminateOnLastHandleClosed bool            `json:"ShouldTerminateOnLastHandleClosed,omitempty"`
}

// hcsCreateV2 sends a schema-2.1 document to computecore.dll's
// HcsCreateComputeSystem — the NEW (unified) HCS client API the runhcs
// shim uses; the schema is chosen by the document's SchemaVersion
// field. The old vmcompute.dll variant of the same export name takes a
// different parameter list and only parses v1 documents — a v2 doc sent
// there "succeeds" but creates an unstartable system.
//
// The 5-arg API REQUIRES a real operation handle (hcsshim v0.15.0's
// runOperation pattern, internal/hcs/v2/operation.go — verified against
// the live host: NULL is rejected with E_INVALIDARG):
//
//	op := HcsCreateOperation(0, 0)
//	HcsCreateComputeSystem(id, doc, op, nil, &system)
//	  sync failure  -> HcsGetOperationResult(op) carries the detailed
//	                    HCS error document
//	  sync success  -> HcsWaitForOperationResult(op, timeout) blocks
//	                   until the operation completes (and reports
//	                   asynchronous failures)
//	HcsCloseOperation(op)
//
// The returned system handle is not needed: the container is opened by
// ID afterwards (HcsOpenComputeSystem is schema-agnostic).
func hcsCreateV2(id, doc string) error {
	hcsDLL := windows.NewLazySystemDLL(`computecore.dll`)

	op, err := hcsNewOperation(hcsDLL)
	if err != nil {
		return err
	}
	defer hcsCloseOperation(hcsDLL, op)

	id16, err := windows.UTF16PtrFromString(id)
	if err != nil {
		return err
	}
	doc16, err := windows.UTF16PtrFromString(doc)
	if err != nil {
		return err
	}
	var h syscall.Handle
	r0, _, _ := hcsDLL.NewProc("HcsCreateComputeSystem").Call(
		uintptr(unsafe.Pointer(id16)),
		uintptr(unsafe.Pointer(doc16)),
		uintptr(op), // operation handle — required, never NULL
		0,           // securityDescriptor: NULL
		uintptr(unsafe.Pointer(&h)),
	)
	if r0 != 0 {
		return fmt.Errorf("HcsCreateComputeSystem (computecore) failed (hr=0x%X): %s", uint32(r0), hcsOperationResult(hcsDLL, op))
	}
	if resDoc, werr := hcsWaitOperationResult(hcsDLL, op, 120000); werr != nil {
		// The system may exist in a broken state — tear it down.
		killSystemByID(id)
		return fmt.Errorf("container creation failed while waiting (%v): %s", werr, resDoc)
	}
	return nil
}

func hcsNewOperation(dll *windows.LazyDLL) (syscall.Handle, error) {
	r0, _, e1 := dll.NewProc("HcsCreateOperation").Call(0, 0)
	if r0 == 0 {
		return 0, fmt.Errorf("HcsCreateOperation failed: %v", e1)
	}
	return syscall.Handle(r0), nil
}

func hcsCloseOperation(dll *windows.LazyDLL, op syscall.Handle) {
	_, _, _ = dll.NewProc("HcsCloseOperation").Call(uintptr(op))
}

// hcsOperationResult fetches the detailed HCS error document for a
// failed operation (best-effort; empty string when there is none).
func hcsOperationResult(dll *windows.LazyDLL, op syscall.Handle) string {
	var res *uint16
	_, _, _ = dll.NewProc("HcsGetOperationResult").Call(uintptr(op), uintptr(unsafe.Pointer(&res)))
	if res == nil {
		return ""
	}
	s := windows.UTF16PtrToString(res)
	hcsFreeCoTaskMem(res)
	return s
}

// hcsWaitOperationResult blocks until the operation completes (up to
// timeoutMs); returns the operation's result document.
func hcsWaitOperationResult(dll *windows.LazyDLL, op syscall.Handle, timeoutMs uint32) (string, error) {
	var res *uint16
	r0, _, _ := dll.NewProc("HcsWaitForOperationResult").Call(uintptr(op), uintptr(timeoutMs), uintptr(unsafe.Pointer(&res)))
	var s string
	if res != nil {
		s = windows.UTF16PtrToString(res)
		hcsFreeCoTaskMem(res)
	}
	if r0 != 0 {
		return s, fmt.Errorf("hr=0x%X", uint32(r0))
	}
	return s, nil
}

func hcsFreeCoTaskMem(p *uint16) {
	_, _, _ = windows.NewLazySystemDLL(`ole32.dll`).NewProc("CoTaskMemFree").Call(uintptr(unsafe.Pointer(p)))
}

// killSystemByID terminates a (possibly broken) compute system by ID
// (best-effort cleanup after a failed create).
func killSystemByID(id string) {
	c, err := hcsshim.OpenContainer(id)
	if err != nil {
		return
	}
	defer c.Close()
	_ = c.Terminate()
}

func withTrailingSlash(p string) string {
	if p[len(p)-1] == '\\' {
		return p
	}
	return p + `\`
}

// copyFile copies src to dst (a fresh file — used for the scratch VHD
// copy at first container creation).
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

// ContainerDataDir is where the user's data dir is mapped in.
func (b *windowsBackend) ContainerDataDir() string { return dataMount }

// Exec runs a command string in the user's container, with the working
// directory at the mapped user data dir.
func (b *windowsBackend) Exec(ctx context.Context, handle, command string, timeout time.Duration) (Result, error) {
	return b.ExecIn(ctx, handle, command, "", timeout)
}

// ExecIn runs a command string in the user's container with an explicit
// working directory (an empty cwd = the data dir). The command is
// interpreted by cmd.exe (arbitrary code is the point — bevin does not
// sanitize it).
func (b *windowsBackend) ExecIn(ctx context.Context, handle, command, cwd string, timeout time.Duration) (Result, error) {
	if strings.TrimSpace(command) == "" {
		return Result{}, errors.New("empty command")
	}
	if cwd == "" {
		cwd = dataMount
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if timeout > 5*time.Minute {
		timeout = 5 * time.Minute
	}
	// The environment-use lock (the WS2 rule: an exec must not start
	// mid-console-session).
	lk := b.envMu.lock(handle)
	lk.Lock()
	defer lk.Unlock()
	c, err := hcsshim.OpenContainer(b.containerID(handle))
	if err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrNotRunning, err)
	}
	defer c.Close()
	// One deadline for the WHOLE operation (create + run) — CreateProcess
	// is a synchronous vmcompute call with no ctx parameter, so the create
	// races it too (createProcessBounded).
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// cmd /d /c passes the command to the shell with cmd's OWN quote
	// parsing — the command is written FOR cmd.exe (arbitrary code is
	// the point), so its embedded quotes pair naturally. NO /s and NO
	// wrapper quotes: the classic `cmd /s /c "<command>"` wrapper only
	// strips its outer pair when the command has no embedded quotes of
	// its own (cmd's "exactly two quote characters" rule); with
	// embedded quotes the wrapper quotes survive and the whole command
	// is re-parsed mangled (observed live, 2026-11-30, the meal-tracking
	// chat: `echo "hello from environment"; python3 --version ...`
	// echoed the entire line instead of running the second command).
	// A command that is a quoted program path ("C:\Program Files\x.exe"
	// arg) still works: cmd's built-in rule strips that pair itself.
	pc := &hcsshim.ProcessConfig{
		CommandLine:      `C:\Windows\System32\cmd.exe /d /c ` + command,
		WorkingDirectory: cwd,
		CreateStdOutPipe: true,
		CreateStdErrPipe: true,
	}
	p, err := createProcessBounded(execCtx, c, pc, "exec")
	if err != nil {
		return Result{}, fmt.Errorf("launching the process in the container failed: %w", err)
	}
	defer p.Close()

	stdin, stdout, stderr, err := p.Stdio()
	if err != nil {
		return Result{}, fmt.Errorf("attaching to the process failed: %w", err)
	}
	_ = stdin
	var outBuf, errBuf bytes.Buffer
	copiesDone := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(&outBuf, stdout); copiesDone <- struct{}{} }()
	go func() { _, _ = io.Copy(&errBuf, stderr); copiesDone <- struct{}{} }()

	type waitResult struct {
		err error
	}
	waitCh := make(chan waitResult, 1)
	go func() {
		waitCh <- waitResult{p.Wait()}
	}()

	select {
	case <-execCtx.Done():
		_ = p.Kill()
		wr := <-waitCh
		drainCopies(copiesDone, 2*time.Second)
		if ctx.Err() != nil {
			log.Printf("bevin: exec cancelled (pid %d, wait: %v, command: %s): %v", p.Pid(), wr.err, command, ctx.Err())
			return Result{}, fmt.Errorf("exec cancelled: %w", ctx.Err())
		}
		// Forensics (the hcsshim "failed wait" lines carry these pids):
		// without this a wedged exec only shows up as the model-facing
		// deadline error with nothing to correlate.
		log.Printf("bevin: exec timed out after %s (pid %d, wait: %v, command: %s)", timeout, p.Pid(), wr.err, command)
		return Result{}, fmt.Errorf("exec timed out after %s", timeout)
	case wr := <-waitCh:
		// Wait returns an error for a non-zero exit code — the exit
		// code itself is the RESULT, not an error (unless the wait
		// itself failed, in which case ExitCode says the same).
		drainCopies(copiesDone, 5*time.Second)
		code, err := p.ExitCode()
		if err != nil && wr.err != nil {
			return Result{}, fmt.Errorf("the process could not be waited on: %w", wr.err)
		}
		return Result{Stdout: string(outBuf.Bytes()), Stderr: string(errBuf.Bytes()), ExitCode: code}, nil
	}
}

func drainCopies(done <-chan struct{}, timeout time.Duration) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-t.C:
			return
		}
	}
}

// psQuote escapes a value for a PowerShell SINGLE-quoted string (an embedded
// single quote is doubled — the value can never break out of its argument).
func psQuote(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

// powershellCommandLine returns the full guest command line running script
// under the container's Windows PowerShell (the same CreateProcess path
// ExecIn uses). The script must not contain a double-quote character
// (single-quoted strings only) — the -Command argument is double-quoted.
func powershellCommandLine(script string) string {
	return `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe -NoProfile -NonInteractive -Command "` + script + `"`
}

// ReadFile reads a file from inside the user's container
// (container-absolute path, e.g. C:\data\workspaces\<id>\app.go).
//
// Mechanism: a PowerShell process in the container (HCS CreateProcess)
// base64-encodes the file's bytes and writes them to stdout — base64 keeps
// the byte stream ASCII-safe over the process pipe (no console-encoding
// mangling). A missing file is ErrFileNotFound, a directory ErrIsDir (both
// wrapped, with the path).
//
// The whole operation is bounded by the deadline, phase by phase
// (create / read / wait) — each phase's duration is logged (a slow op is
// diagnosable from the console, see the WRITE PHASES note on
// WriteFileAtomic).
func (b *windowsBackend) ReadFile(ctx context.Context, handle, path string) ([]byte, error) {
	c, err := hcsshim.OpenContainer(b.containerID(handle))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotRunning, err)
	}
	defer c.Close()
	execCtx, cancel := context.WithTimeout(ctx, containerFileOpTimeout)
	defer cancel()
	script := fmt.Sprintf(
		"try { [Console]::Write([Convert]::ToBase64String([IO.File]::ReadAllBytes('%s'))); exit 0 } catch { [Console]::Error.Write($_.Exception.Message); exit 1 }",
		psQuote(path))
	pc := &hcsshim.ProcessConfig{
		CommandLine:      powershellCommandLine(script),
		WorkingDirectory: dataMount,
		CreateStdOutPipe: true,
		CreateStdErrPipe: true,
	}
	t0 := time.Now()
	p, err := createProcessBounded(execCtx, c, pc, path)
	if err != nil {
		return nil, fmt.Errorf("reading %s failed (launching the process): %v", path, err)
	}
	defer p.Close()
	tCreateEnd := time.Now()
	tCreate := time.Since(t0)
	_, stdout, stderr, err := p.Stdio()
	if err != nil {
		return nil, fmt.Errorf("reading %s failed (attaching to the process): %v", path, err)
	}
	var outBuf, errBuf bytes.Buffer
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(&outBuf, stdout); done <- struct{}{} }()
	go func() { _, _ = io.Copy(&errBuf, stderr); done <- struct{}{} }()
	waitCh := make(chan error, 1)
	go func() { waitCh <- p.Wait() }()
	tMid := time.Now()
	var waitErr error
	select {
	case <-execCtx.Done():
		_ = p.Kill()
		we := <-waitCh
		drainCopies(done, 2*time.Second)
		log.Printf("bevin: reading %s timed out after %s (pid %d, wait: %v; phases: create %s, mid %s, wait %s)", path, containerFileOpTimeout, p.Pid(), we, tCreate, tMid.Sub(tCreateEnd), time.Since(tMid))
		return nil, fmt.Errorf("reading %s failed: %w", path, execCtx.Err())
	case waitErr = <-waitCh:
		drainCopies(done, 5*time.Second)
	}
	if waitErr != nil {
		log.Printf("bevin: reading %s: wait returned an error (pid %d): %v (phases: create %s, wait %s)", path, p.Pid(), waitErr, tCreate, time.Since(tMid))
		return nil, fmt.Errorf("reading %s failed: %w", path, waitErr)
	}
	if code, err := p.ExitCode(); err != nil || code != 0 {
		msg := strings.TrimSpace(errBuf.String())
		switch {
		case strings.Contains(msg, "Could not find file"):
			return nil, fmt.Errorf("%w: %s", ErrFileNotFound, path)
		case strings.Contains(msg, "directory"):
			return nil, fmt.Errorf("%w: %s", ErrIsDir, path)
		default:
			return nil, fmt.Errorf("reading %s failed (exit %d): %s", path, code, msg)
		}
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(outBuf.String()))
	if err != nil {
		return nil, fmt.Errorf("reading %s failed (decoding): %v", path, err)
	}
	log.Printf("bevin: read %s (%d bytes) in %s (phases: create %s, mid %s, wait %s, pid %d)", path, len(data), time.Since(t0), tCreate, tMid.Sub(tCreateEnd), time.Since(tMid), p.Pid())
	return data, nil
}

// WriteFileAtomic atomically writes content to a container-absolute path
// (stage next to the destination + Move-Item rename — a concurrent reader
// never observes a half-written file; the parent directory is created when
// missing).
//
// Mechanism: the content goes over the process's STDIN as base64 (byte-safe
// over the pipe); PowerShell in the container decodes it, writes the staged
// file, and renames it into place (same volume = an atomic rename, over an
// existing file when there is one). The script's finally cleans the staged
// file when the write fails (a killed process can leave one behind —
// harmless, the next write stages under a fresh suffix).
//
// ROOT CAUSE OF THE >60 s WRITE (2026-12-04, measured in the host's running
// container): the HCS stdin pipe does not reliably deliver the
// end-of-stream after the host closes its write end, so a guest
// ReadToEnd() blocks forever — the process never exits, every phase around
// it is healthy (create ~5ms, feed ~0.8s, exit notification ~0.1s once the
// process actually exits). The guest therefore reads EXACTLY len(base64)
// characters (no EOF dependency), and the feed loops (writeAll) because a
// single pipe Write can return a short count with no error — the remainder
// would be silently dropped and the base64 truncated. Do not "simplify"
// the read back to ReadToEnd.
//
// WRITE PHASES: the operation has three phases, each of which can wedge on
// its own and was once UNBOUNDED:
//
//	create — a synchronous vmcompute call with no ctx parameter.
//	stdin  — a blocking write into a pipe whose peer is the GUEST process;
//	         it blocks until the guest reads, so a slow PowerShell start (or
//	         a wedged guest) blocks the writer. The old inline write ran
//	         BEFORE the deadline select even existed — a hung feed meant the
//	         whole operation ran past the 60 s with no log and no error.
//	wait   — the 60 s deadline. A lost exit notification (hcsshim's "failed
//	         wait") makes p.Wait() return an ERROR, not hang.
//
// Every phase races the same deadline (createProcessBounded, the feed
// goroutine, the wait select) and every completion — success or failure —
// logs the per-phase durations, so the next slow write on the host says
// WHICH phase ate the time (guest script slowness = wait phase; a wedged
// HCS service = create phase; a slow guest read = stdin phase).
//
// The artifact, not the notification, is the truth: on the deadline AND on
// a wait error the destination is read back and compared — a matching file
// is a SUCCESS (the write landed; only its completion signal was lost).
func (b *windowsBackend) WriteFileAtomic(ctx context.Context, handle, path string, content []byte) error {
	c, err := hcsshim.OpenContainer(b.containerID(handle))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNotRunning, err)
	}
	defer c.Close()
	execCtx, cancel := context.WithTimeout(ctx, containerFileOpTimeout)
	defer cancel()
	suffix, err := randomHex(8)
	if err != nil {
		return err
	}
	staged := path + ".bevin-" + suffix
	b64 := base64.StdEncoding.EncodeToString(content)
	script := fmt.Sprintf(
		"try { $p='%s'; $s='%s'; $d=Split-Path -Parent $p; if (!(Test-Path -LiteralPath $d)) { New-Item -ItemType Directory -Path $d -Force | Out-Null }; $x=$($n=%d; $b=New-Object char[] $n; $g=0; while ($g -lt $n) { $r=[Console]::In.Read($b, $g, $n - $g); if ($r -le 0) { break }; $g += $r }; if ($g -lt $n) { throw (\"SHORTREAD got=\" + $g + \" want=\" + $n) }; -join $b); [IO.File]::WriteAllBytes($s, [Convert]::FromBase64String($x)); Move-Item -LiteralPath $s -Destination $p -Force; exit 0 } catch { [Console]::Error.Write($_.Exception.Message); exit 1 } finally { if (Test-Path -LiteralPath $s) { Remove-Item -LiteralPath $s -Force -ErrorAction SilentlyContinue } }",
		psQuote(path), psQuote(staged), len(b64))
	pc := &hcsshim.ProcessConfig{
		CommandLine:      powershellCommandLine(script),
		WorkingDirectory: dataMount,
		CreateStdInPipe:  true,
		CreateStdErrPipe: true,
	}
	t0 := time.Now()
	p, err := createProcessBounded(execCtx, c, pc, path)
	if err != nil {
		return fmt.Errorf("writing %s failed (launching the process): %v", path, err)
	}
	defer p.Close()
	tCreateEnd := time.Now()
	tCreate := time.Since(t0)
	stdin, _, stderr, err := p.Stdio()
	if err != nil {
		return fmt.Errorf("writing %s failed (attaching to the process): %v", path, err)
	}
	// The feed runs in a goroutine: a blocking write must not be able to
	// outrun the deadline (the old inline write was the unbounded phase).
	feedCh := make(chan error, 1)
	go func() {
		ferr := writeAll(stdin, b64)
		cerr := stdin.Close() // the script does not wait for EOF, but close it
		if ferr != nil {
			feedCh <- ferr
		} else {
			feedCh <- cerr
		}
	}()
	var errBuf bytes.Buffer
	done := make(chan struct{}, 1)
	go func() { _, _ = io.Copy(&errBuf, stderr); done <- struct{}{} }()
	waitCh := make(chan error, 1)
	go func() { waitCh <- p.Wait() }()
	tMid := time.Now()
	var waitErr error
	select {
	case ferr := <-feedCh:
		if ferr != nil {
			// The guest died mid-feed (broken pipe): the wait settles it
			// (non-zero exit, stderr carries the guest's view).
			log.Printf("bevin: writing %s: stdin feed failed early (pid %d): %v", path, p.Pid(), ferr)
		}
	case <-execCtx.Done():
		// The feed is still blocked: the kill breaks the pipe, so the
		// feed goroutine exits (its result is buffered — no leak).
		_ = p.Kill()
		we := <-waitCh
		drainCopies(done, 2*time.Second)
		log.Printf("bevin: writing %s timed out after %s (pid %d, wait: %v; phases: create %s, stdin %s, wait %s)", path, containerFileOpTimeout, p.Pid(), we, tCreate, tMid.Sub(tCreateEnd), time.Since(tMid))
		if ok, verr := b.verifyWritten(handle, path, content); ok {
			return nil // the write landed — only the exit notification was lost
		} else if verr != nil {
			log.Printf("bevin: write verification of %s inconclusive: %v", path, verr)
		}
		return fmt.Errorf("writing %s failed: %w", path, execCtx.Err())
	}
	select {
	case waitErr = <-waitCh:
		drainCopies(done, 5*time.Second)
	case <-execCtx.Done():
		_ = p.Kill()
		we := <-waitCh
		drainCopies(done, 2*time.Second)
		log.Printf("bevin: writing %s timed out after %s (pid %d, wait: %v; phases: create %s, stdin %s, wait %s)", path, containerFileOpTimeout, p.Pid(), we, tCreate, tMid.Sub(tCreateEnd), time.Since(tMid))
		if ok, verr := b.verifyWritten(handle, path, content); ok {
			return nil // the write landed — only the exit notification was lost
		} else if verr != nil {
			log.Printf("bevin: write verification of %s inconclusive: %v", path, verr)
		}
		return fmt.Errorf("writing %s failed: %w", path, execCtx.Err())
	}
	if waitErr != nil {
		// A LOST exit notification (hcsshim's "failed wait") is not proof
		// the write failed — the guest may have finished: verify.
		log.Printf("bevin: writing %s: wait returned an error (pid %d): %v (phases: create %s, stdin %s, wait %s) — verifying the destination", path, p.Pid(), waitErr, tCreate, tMid.Sub(tCreateEnd), time.Since(tMid))
		if ok, verr := b.verifyWritten(handle, path, content); ok {
			return nil
		} else if verr != nil {
			log.Printf("bevin: write verification of %s inconclusive: %v", path, verr)
		}
		return fmt.Errorf("writing %s failed: %w", path, waitErr)
	}
	if code, err := p.ExitCode(); err != nil || code != 0 {
		return fmt.Errorf("writing %s failed (exit %d): %s", path, code, strings.TrimSpace(errBuf.String()))
	}
	log.Printf("bevin: wrote %s (%d bytes) in %s (phases: create %s, stdin %s, wait %s, pid %d)", path, len(content), time.Since(t0), tCreate, tMid.Sub(tCreateEnd), time.Since(tMid), p.Pid())
	return nil
}

// writeAll feeds s completely: a single Write to a pipe can return a SHORT
// count with no error (the remainder is silently lost), so loop until all
// of s is in the pipe.
func writeAll(w io.Writer, s string) error {
	for len(s) > 0 {
		n, err := w.Write([]byte(s))
		if n > 0 {
			s = s[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("stdin feed: write stall (no progress)")
		}
	}
	return nil
}

// createProcessBounded races the container's CreateProcess against the
// operation deadline. CreateProcess is a synchronous vmcompute call with no
// ctx parameter — a wedged HCS service blocks it indefinitely, and nothing
// downstream can time out a call it has not returned from. When the deadline
// wins, the call is allowed to SETTLE for a bounded moment so the created
// process (if it completes) is tracked and killed rather than leaked into
// the guest.
func createProcessBounded(ctx context.Context, c hcsshim.Container, pc *hcsshim.ProcessConfig, what string) (hcsshim.Process, error) {
	ch := make(chan struct {
		p   hcsshim.Process
		err error
	}, 1)
	go func() {
		p, err := c.CreateProcess(pc)
		ch <- struct {
			p   hcsshim.Process
			err error
		}{p, err}
	}()
	select {
	case r := <-ch:
		return r.p, r.err
	case <-ctx.Done():
		select {
		case r := <-ch:
			if r.p != nil {
				_ = r.p.Kill()
				_ = r.p.Close()
			}
		case <-time.After(5 * time.Second):
			log.Printf("bevin: %s: CreateProcess still pending after the deadline — the HCS service is wedged (a created process, if any, lives until container teardown)", what)
		}
		return nil, ctx.Err()
	}
}

// verifyWritten reads the destination back (a bounded, DETACHED context —
// the caller's deadline is already spent) and compares it byte-for-byte:
// true when the write demonstrably landed. A read-back failure is
// inconclusive (it is reported as err, not as proof of failure).
func (b *windowsBackend) verifyWritten(handle, path string, content []byte) (bool, error) {
	vctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	got, err := b.ReadFile(vctx, handle, path)
	if err != nil {
		return false, err
	}
	return bytes.Equal(got, content), nil
}

// ptySessionsGone tears the handle's sessions down with the container's
// teardown (stop/remove): kill + bounded exit wait + handle close per
// session (closeWin). Dropping the registry entry WITHOUT closing the
// handle (the old behavior) orphaned each session's hcsshim
// waitBackground — the container's teardown then logged a "failed wait"
// ERROR line per orphaned process (the exit notification dies with the
// compute system), and the session's wait goroutine leaked until then.
func (b *windowsBackend) ptySessionsGone(handle string) {
	b.ptyMu.Lock()
	var sessions []*winPtySession
	for id, s := range b.ptySessions {
		if s.handle != handle {
			continue
		}
		delete(b.ptySessions, id)
		sessions = append(sessions, s)
	}
	b.ptyMu.Unlock()
	for _, s := range sessions {
		b.closeWin(s)
	}
}

// Stop stops the user's container (the storage is preserved).
func (b *windowsBackend) Stop(_ context.Context, handle string) (Info, error) {
	// The interactive sessions go with the machine — closed properly
	// (kill + bounded wait + handle) so their exit notifications are
	// consumed instead of orphaned.
	b.ptySessionsGone(handle)
	c, err := hcsshim.OpenContainer(b.containerID(handle))
	if err != nil {
		// No compute system — only disk state to report.
		return Info{handle, b.diskState(handle)}, nil
	}
	if err := c.Shutdown(); err != nil && !alreadyStopped(err) && !operationPending(err) {
		c.Close()
		return Info{}, fmt.Errorf("shutting down the container failed: %w", err)
	}
	// Bounded wait; a slow shutdown is not a failure (the storage is
	// durable either way).
	_ = c.WaitTimeout(60 * time.Second)
	c.Close()
	return Info{handle, b.diskState(handle)}, nil
}

// Restart recreates the container so it picks up the backend's current
// CPU/RAM limits. On HCS those are fixed at container creation (a plain
// stop+start reattaches the existing compute system and keeps its original
// vCPU/memory), so a limit change requires recreating the compute system.
// The on-host scratch VHDX + the user data dir are REUSED (not deleted),
// so the user's installed apps + data survive — only in-flight processes are
// killed (an accepted consequence of a limit change).
func (b *windowsBackend) Restart(ctx context.Context, handle string) (Info, error) {
	id := b.containerID(handle)
	// Destroy the existing compute system (keeping the on-host scratch +
	// data dir intact; the CIM mount + UnionFS filter are host state too
	// and are re-found by setupRootFS's idempotent steps).
	if c, err := hcsshim.OpenContainer(id); err == nil {
		if err := c.Terminate(); err != nil && !alreadyStopped(err) && !operationPending(err) {
			c.Close()
			return Info{}, fmt.Errorf("terminating the container for restart failed: %w", err)
		}
		_ = c.WaitTimeout(60 * time.Second)
		c.Close()
	} else if !notFound(err) {
		return Info{}, fmt.Errorf("looking up the container for restart failed: %w", err)
	}
	// Recreate + start with the backend's current limits. The scratch is
	// reused (setupRootFS re-activates the same on-host layer, so the
	// user's installed apps survive the recreate).
	doc, err := b.buildConfig(ctx, handle)
	if err != nil {
		return Info{}, err
	}
	if err := hcsCreateV2(id, doc); err != nil {
		return Info{}, fmt.Errorf("recreating the container failed: %w", err)
	}
	c, err := hcsshim.OpenContainer(id)
	if err != nil {
		return Info{}, fmt.Errorf("opening the recreated container failed: %w", err)
	}
	if err := c.Start(); err != nil {
		_ = c.Terminate()
		c.Close()
		return Info{}, fmt.Errorf("starting the restarted container failed: %w", err)
	}
	if err := b.startKeepalive(ctx, c, handle); err != nil {
		c.Close()
		return Info{}, err
	}
	c.Close()
	return Info{handle, StateRunning}, nil
}

// Remove stops the user's container and deletes its persistent storage
// (the user's data directory is untouched).
func (b *windowsBackend) Remove(ctx context.Context, handle string) error {
	// The interactive sessions go with the machine — closed properly
	// (kill + bounded wait + handle) so their exit notifications are
	// consumed instead of orphaned.
	b.ptySessionsGone(handle)
	c, err := hcsshim.OpenContainer(b.containerID(handle))
	if err == nil {
		if err := c.Terminate(); err != nil && !alreadyStopped(err) && !operationPending(err) {
			c.Close()
			return fmt.Errorf("terminating the container failed: %w", err)
		}
		_ = c.WaitTimeout(60 * time.Second)
		c.Close()
	} else if !notFound(err) {
		return fmt.Errorf("looking up the container failed: %w", err)
	}
	// Release the keepalive handle AFTER the termination above: the
	// process is dead with the container, its exit notification was
	// consumed by its (still-registered) callback, so the close is
	// silent. (Closing it BEFORE the terminate would re-create the
	// hcsshim callback noise the held handle exists to avoid.)
	b.closeKeepalive(handle)
	// Release the on-host mounts FIRST — an active UnionFS filter, a
	// mounted CIM volume, or an activated scratch VHD all lock files
	// inside the per-user dir and would make RemoveAll fail.
	if rfs, rerr := b.rootfsFor(handle); rerr == nil {
		b.teardownRootFS(rfs)
	}
	// Release the container's HCN networking (the NAT network + endpoint +
	// namespace) — otherwise RemoveAll would leave them orphaned on the
	// host. Tolerant of already-gone resources.
	b.teardownNetwork(handle)
	if err := os.RemoveAll(UserSandboxDir(b.dataDir, handle)); err != nil {
		return fmt.Errorf("removing the container storage failed: %w", err)
	}
	return nil
}
