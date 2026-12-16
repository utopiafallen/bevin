package setup

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
)

// TestLlamaServerArgsCoversEmbedderMaxInput pins the embedder launch flags:
// -c/-b/-ub must all equal the embedder's max input — llama.cpp's embedding
// path needs the whole input in one physical batch (ubatch), so the default
// ubatch of 512 500s on any longer input ("input (N tokens) is too large to
// process. increase the physical batch size").
func TestLlamaServerArgsCoversEmbedderMaxInput(t *testing.T) {
	args := llamaServerArgs("/models/e.gguf", "/models/m.gguf", 5999)
	want := strconv.Itoa(config.EmbeddingMaxTokens)
	for _, flag := range []string{"-c", "-b", "-ub"} {
		if got := flagValue(args, flag); got != want {
			t.Errorf("%s = %q, want %s (embeddinggemma-2's max input)", flag, got, want)
		}
	}
}

// flagValue returns the value that follows flag in args ("" if absent).
func flagValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// TestPickFreePort verifies pickFreePort returns a bindable loopback port and
// moves past a busy one.
func TestPickFreePort(t *testing.T) {
	// Occupy a port so pickFreePort has to move past it.
	busyL, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busyL.Close()
	busy := busyL.Addr().(*net.TCPAddr).Port

	p, err := pickFreePort(busy)
	if err != nil {
		t.Fatal(err)
	}
	if p == busy {
		t.Fatalf("pickFreePort(%d) returned the busy port", busy)
	}
	if l2, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p)); err != nil {
		t.Fatalf("returned port %d not bindable: %v", p, err)
	} else {
		l2.Close()
	}

	// A free start port is preferred (no drift).
	freeL, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	free := freeL.Addr().(*net.TCPAddr).Port
	freeL.Close()
	got, err := pickFreePort(free)
	if err != nil {
		t.Fatal(err)
	}
	if got != free {
		t.Fatalf("pickFreePort(%d) = %d, want the free port preferred", free, got)
	}
}

// TestLoopbackPort verifies the port is extracted from loopback endpoints only.
func TestLoopbackPort(t *testing.T) {
	cases := []struct {
		endpoint string
		want     int
	}{
		{"http://127.0.0.1:8081", 8081},
		{"http://127.0.0.1:8081/v1", 8081},
		{"http://localhost:6333", 6333},
		{"http://[::1]:8081", 8081},
		{"http://127.0.0.1", 0},        // no port
		{"http://example.com:8081", 0}, // not loopback
		{"http://remote:1234/v1", 0},   // not loopback
		{"", 0},
	}
	for _, c := range cases {
		if got := loopbackPort(c.endpoint); got != c.want {
			t.Errorf("loopbackPort(%q) = %d, want %d", c.endpoint, got, c.want)
		}
	}
}

// TestEnsurePrefersRecordedPort verifies a down sidecar is (re-)installed with
// its recorded loopback port (so a re-launch stays on its port, no drift).
func TestEnsurePrefersRecordedPort(t *testing.T) {
	fs := &fakeSidecars{} // probeInstalled=false → probe fails → install runs
	var gotPort int
	sm := NewSidecarManager(fs.probe, func(ctx context.Context, dataDir, kind string, preferredPort int) (string, error) {
		gotPort = preferredPort
		return "http://127.0.0.1:8123", nil
	})
	if _, err := sm.Ensure(context.Background(), t.TempDir(), KindLlamaServer, "http://127.0.0.1:8123"); err != nil {
		t.Fatal(err)
	}
	if gotPort != 8123 {
		t.Fatalf("install preferred port = %d, want the recorded port 8123", gotPort)
	}
}

// TestEnsurePrefersZeroForRemoteEndpoint verifies a non-loopback (remote)
// endpoint installs with no preferred port (the install uses its default).
func TestEnsurePrefersZeroForRemoteEndpoint(t *testing.T) {
	fs := &fakeSidecars{}
	var gotPort int
	sm := NewSidecarManager(fs.probe, func(ctx context.Context, dataDir, kind string, preferredPort int) (string, error) {
		gotPort = preferredPort
		return "http://127.0.0.1:8081", nil
	})
	if _, err := sm.Ensure(context.Background(), t.TempDir(), KindLlamaServer, "http://remote.lan:9000"); err != nil {
		t.Fatal(err)
	}
	if gotPort != 0 {
		t.Fatalf("install preferred port = %d, want 0 for a remote endpoint", gotPort)
	}
}

// TestSuperviseRespawnsAndStops verifies the supervisor (re-)provisions a down
// sidecar at boot and stops cleanly when the context is canceled.
func TestSuperviseRespawnsAndStops(t *testing.T) {
	old := superviseInterval
	superviseInterval = 20 * time.Millisecond
	defer func() { superviseInterval = old }()

	// The probe always reports "down" so every Ensure re-installs; the install
	// signals once via a channel (no shared counter → no race).
	installed := make(chan struct{}, 1)
	sm := NewSidecarManager(
		func(ctx context.Context, dataDir, kind, endpoint string) (bool, error) { return false, nil },
		func(ctx context.Context, dataDir, kind string, preferredPort int) (string, error) {
			select {
			case installed <- struct{}{}:
			default:
			}
			return "http://127.0.0.1:1", nil
		},
	)
	// A configured (recorded) sidecar: the supervisor must (re-)provision it.
	cfg := &config.ServerConfig{
		DataDir:  t.TempDir(),
		Sidecars: config.Sidecars{LlamaServer: "http://127.0.0.1:8081"},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		sm.Supervise(ctx, cfg)
		close(done)
	}()
	select {
	case <-installed:
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor should have (re-)provisioned a down sidecar")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor should stop when the context is canceled")
	}
}

// TestSuperviseAutoProvisionsFilesystemSidecars verifies the supervisor's
// retroactive provisioning: a sidecar-free config gets the FILESYSTEM kinds
// (ffmpeg, poppler) installed (the upgrade path — a server set up before the
// kind existed), while the PROCESS kinds (qdrant, the llama-server embedder)
// stay sidecar-free — a data store + a multi-GB model are never auto-installed
// on a running server. The landed endpoints are recorded in cfg AND persisted
// back to server.toml (the on-disk config the admin panel reads).
func TestSuperviseAutoProvisionsFilesystemSidecars(t *testing.T) {
	old := superviseInterval
	superviseInterval = 10 * time.Millisecond
	defer func() { superviseInterval = old }()

	var mu sync.Mutex
	installs := map[string]int{}
	sm := NewSidecarManager(
		func(ctx context.Context, dataDir, kind, endpoint string) (bool, error) { return false, nil },
		func(ctx context.Context, dataDir, kind string, preferredPort int) (string, error) {
			mu.Lock()
			installs[kind]++
			mu.Unlock()
			return "http://127.0.0.1:1", nil
		},
	)
	dir := t.TempDir()
	// One model entry: config.Load (the persist's re-read) requires at least
	// one [[models]] row.
	cfg := &config.ServerConfig{
		DataDir: dir, // no sidecar endpoints
		Auth:    config.Auth{SessionSecret: "seed"},
		Models:  []config.Model{{ID: "m1", Provider: "openai", BaseURL: "http://127.0.0.1:1", ModelID: "m1", DisplayName: "M1", MaxContext: 4096, Slots: 1, Enabled: true}},
	}
	if err := config.Save(dir, cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		sm.Supervise(ctx, cfg)
		close(done)
	}()
	time.Sleep(100 * time.Millisecond) // several supervise ticks
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor should stop when the context is canceled")
	}
	mu.Lock()
	got := map[string]int{}
	for k, v := range installs {
		got[k] = v
	}
	mu.Unlock()
	if got[KindQdrant] != 0 || got[KindLlamaServer] != 0 {
		t.Fatalf("supervisor installed a process sidecar for an unconfigured config: %+v (want qdrant=0 llama-server=0)", got)
	}
	if got[KindFFmpeg] < 1 || got[KindPoppler] < 1 {
		t.Fatalf("supervisor did not auto-provision the filesystem sidecars: %+v (want ffmpeg>=1 poppler>=1)", got)
	}
	if cfg.Sidecars.FFmpeg == "" || cfg.Sidecars.Poppler == "" {
		t.Fatalf("auto-provisioned endpoints not recorded in cfg: %+v", cfg.Sidecars)
	}
	onDisk, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if onDisk.Sidecars.FFmpeg == "" || onDisk.Sidecars.Poppler == "" {
		t.Fatalf("auto-provisioned endpoints not persisted to server.toml: %+v", onDisk.Sidecars)
	}
}

// TestSuperviseUpgradesUnconfiguredPoppler pins the reported upgrade case: a
// live server set up BEFORE the poppler kind existed (qdrant + llama-server +
// ffmpeg recorded, poppler blank — the admin panel shows "not configured").
// The first tick installs ONLY poppler (the healthy recorded sidecars are
// probe no-ops) and persists the endpoint to server.toml without touching the
// other recorded endpoints.
func TestSuperviseUpgradesUnconfiguredPoppler(t *testing.T) {
	old := superviseInterval
	superviseInterval = 10 * time.Millisecond
	defer func() { superviseInterval = old }()

	var mu sync.Mutex
	installs := map[string]int{}
	sm := NewSidecarManager(
		func(ctx context.Context, dataDir, kind, endpoint string) (bool, error) {
			return kind != KindPoppler, nil // the pre-configured kinds are healthy
		},
		func(ctx context.Context, dataDir, kind string, preferredPort int) (string, error) {
			mu.Lock()
			installs[kind]++
			mu.Unlock()
			return "C:/sidecars/poppler/Library/bin/pdftotext.exe", nil
		},
	)
	dir := t.TempDir()
	cfg := &config.ServerConfig{
		DataDir: dir,
		Auth:    config.Auth{SessionSecret: "seed"},
		Models:  []config.Model{{ID: "m1", Provider: "openai", BaseURL: "http://127.0.0.1:1", ModelID: "m1", DisplayName: "M1", MaxContext: 4096, Slots: 1, Enabled: true}},
		Sidecars: config.Sidecars{
			Qdrant:      "http://127.0.0.1:6333",
			LlamaServer: "http://127.0.0.1:8080",
			FFmpeg:      "C:/sidecars/ffmpeg/ffmpeg.exe",
		},
	}
	if err := config.Save(dir, cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		sm.Supervise(ctx, cfg)
		close(done)
	}()
	time.Sleep(100 * time.Millisecond) // several supervise ticks
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor should stop when the context is canceled")
	}
	mu.Lock()
	got := map[string]int{}
	for k, v := range installs {
		got[k] = v
	}
	mu.Unlock()
	if got[KindPoppler] < 1 {
		t.Fatalf("supervisor did not install the unconfigured poppler: %+v (want >=1)", got)
	}
	if got[KindQdrant] != 0 || got[KindLlamaServer] != 0 || got[KindFFmpeg] != 0 {
		t.Fatalf("healthy recorded sidecars were re-provisioned: %+v (want 0)", got)
	}
	onDisk, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if onDisk.Sidecars.Poppler != "C:/sidecars/poppler/Library/bin/pdftotext.exe" {
		t.Fatalf("poppler endpoint not persisted to server.toml: %+v", onDisk.Sidecars)
	}
	if onDisk.Sidecars.Qdrant != "http://127.0.0.1:6333" || onDisk.Sidecars.LlamaServer != "http://127.0.0.1:8080" || onDisk.Sidecars.FFmpeg != "C:/sidecars/ffmpeg/ffmpeg.exe" {
		t.Fatalf("persist clobbered the pre-configured endpoints: %+v", onDisk.Sidecars)
	}
}

// TestPersistRecordedSidecarsPreservesOnDiskEdits pins the persist's
// lost-update rule: it re-loads the on-disk config and swaps ONLY the
// Sidecars section — an admin edit (a non-sidecar field) that landed on disk
// after the boot-time load survives the write (the boot-time snapshot is
// never written back whole).
func TestPersistRecordedSidecarsPreservesOnDiskEdits(t *testing.T) {
	dir := t.TempDir()
	boot := &config.ServerConfig{
		DataDir:  dir,
		Auth:     config.Auth{SessionSecret: "seed"},
		Models:   []config.Model{{ID: "m1", Provider: "openai", BaseURL: "http://127.0.0.1:1", ModelID: "m1", DisplayName: "M1", MaxContext: 4096, Slots: 1, Enabled: true}},
		Sidecars: config.Sidecars{Poppler: "C:/p/pdftotext.exe"},
	}
	if err := config.Save(dir, boot); err != nil {
		t.Fatal(err)
	}
	// An admin edit lands on disk after the boot-time load (the in-memory
	// cfg still holds the boot snapshot).
	disk, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	disk.Logging.Level = "debug"
	if err := config.Save(dir, disk); err != nil {
		t.Fatal(err)
	}
	if err := persistRecordedSidecars(boot); err != nil {
		t.Fatal(err)
	}
	after, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if after.Logging.Level != "debug" {
		t.Fatalf("persist clobbered the on-disk admin edit: level %q (want debug)", after.Logging.Level)
	}
	if after.Sidecars.Poppler != "C:/p/pdftotext.exe" {
		t.Fatalf("persist did not record the poppler endpoint: %+v", after.Sidecars)
	}
}
