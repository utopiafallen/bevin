// update.go — the node's self-update: poll the public version manifest,
// download a newer embedded binary over the node-key-authenticated
// channel, verify its SHA-256, swap it in atomically, and re-exec —
// with identity (keypair, node id, caps) untouched, so an update never
// needs a re-pair. A boot watchdog rolls back to the previous binary
// if a new one never authenticates.
package nodedaemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/nodeproto"
)

const (
	defaultUpdateInterval = 6 * time.Hour
	updateBootTimeout     = 90 * time.Second // a new binary must authenticate within this or it is rolled back
	updateMarkerName      = "update-pending.json"
)

// updateManifest is the public /api/node/version response.
type updateManifest struct {
	Version   string `json:"version"`
	Platforms []struct {
		OS     string `json:"os"`
		Arch   string `json:"arch"`
		File   string `json:"file"`
		SHA256 string `json:"sha256"`
	} `json:"platforms"`
}

// updateMarker records a completed swap awaiting boot verification: the
// new binary clears it on its first authed session; the watchdog
// restores the previous binary if no session lands within
// updateBootTimeout.
type updateMarker struct {
	FromVersion string `json:"from_version"`
	ToVersion   string `json:"to_version"`
	TS          string `json:"ts"`
}

// ConfigureUpdate sets the auto-update policy (main's --update-interval
// / --no-auto-update flags; defaults apply when unset).
func (d *Daemon) ConfigureUpdate(interval time.Duration, noAuto bool) {
	d.updateInterval = interval
	d.noAutoUpdate = noAuto
}

// updateAllowed mirrors connect()'s TLS rule for the HTTP update calls.
func (d *Daemon) updateAllowed() error {
	if !d.insecure && strings.HasPrefix(d.st.BaseURI, "http://") {
		return errors.New("the server base URI is plain http — TLS is required for the update channel")
	}
	return nil
}

func (d *Daemon) updateClient() *http.Client { return http.DefaultClient }

// checkUpdate fetches the manifest and decides whether a strictly-newer
// binary exists for this platform. ok=false means "current" (or the
// platform is not in the matrix — nothing to do).
func (d *Daemon) checkUpdate(ctx context.Context) (targetVersion, wantSHA string, ok bool, err error) {
	if err := d.updateAllowed(); err != nil {
		return "", "", false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(d.st.BaseURI, "/")+"/api/node/version", nil)
	if err != nil {
		return "", "", false, err
	}
	resp, err := d.updateClient().Do(req)
	if err != nil {
		return "", "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", false, fmt.Errorf("version check: HTTP %d", resp.StatusCode)
	}
	var m updateManifest
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&m); err != nil {
		return "", "", false, fmt.Errorf("version check: bad response: %w", err)
	}
	if nodeproto.CompareVersions(m.Version, nodeproto.NodeVersion) <= 0 {
		return "", "", false, nil // current or newer (never downgrade)
	}
	for _, p := range m.Platforms {
		if p.OS == runtime.GOOS && p.Arch == runtime.GOARCH {
			if p.SHA256 == "" {
				return "", "", false, fmt.Errorf("version check: no digest for %s/%s", p.OS, p.Arch)
			}
			return m.Version, p.SHA256, true, nil
		}
	}
	return "", "", false, fmt.Errorf("no embedded node binary for %s/%s", runtime.GOOS, runtime.GOARCH)
}

// downloadUpdate fetches the binary for targetVersion over the
// node-key-authenticated channel and stages it next to the running
// executable (exe + ".update"), verifying the digest while streaming.
// Returns the staged path.
func (d *Daemon) downloadUpdate(ctx context.Context, targetVersion, wantSHA string) (string, error) {
	if err := d.updateAllowed(); err != nil {
		return "", err
	}
	base := strings.TrimSuffix(d.st.BaseURI, "/")
	// 1. a single-use nonce.
	body, _ := json.Marshal(map[string]string{"node_id": d.st.NodeID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/node/nonce", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.updateClient().Do(req)
	if err != nil {
		return "", err
	}
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("update nonce: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	var nonceOut struct {
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal(rb, &nonceOut); err != nil || nonceOut.Nonce == "" {
		return "", fmt.Errorf("update nonce: bad response")
	}
	// 2. the proof (the same Ed25519 primitive as the WS handshake).
	sig, err := nodeproto.SignClient(d.priv, nonceOut.Nonce, d.st.NodeID)
	if err != nil {
		return "", err
	}
	// url.Values: the nonce and signature are base64 (+, /, =) — raw
	// concatenation would corrupt them in the query string.
	q := url.Values{
		"os":      {runtime.GOOS},
		"arch":    {runtime.GOARCH},
		"node_id": {d.st.NodeID},
		"nonce":   {nonceOut.Nonce},
		"sig":     {sig},
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/node/update?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	resp, err = d.updateClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("update download: HTTP %d", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Node-Version"); got != "" && got != targetVersion {
		return "", fmt.Errorf("update download: server offered v%s, expected v%s", got, targetVersion)
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	staged := exe + ".update"
	f, err := os.OpenFile(staged, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(f, h), resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(staged)
		return "", fmt.Errorf("update download: %w", copyErr)
	}
	if closeErr != nil {
		os.Remove(staged)
		return "", fmt.Errorf("update download: %w", closeErr)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA {
		os.Remove(staged)
		return "", fmt.Errorf("update download: SHA-256 mismatch (got %s, want %s) — refusing to install", got, wantSHA)
	}
	return staged, nil
}

// swapBinary atomically replaces exePath with the staged binary: the
// running binary becomes exePath + ".prev" first (a rename is allowed
// even while the process runs — an overwrite is not, on Windows), then
// the staged file takes the live name.
func swapBinary(exePath, stagedPath string) error {
	if err := os.Rename(exePath, exePath+".prev"); err != nil {
		return fmt.Errorf("retire current binary: %w", err)
	}
	if err := os.Rename(stagedPath, exePath); err != nil {
		// Best-effort restore so the node is still launchable.
		_ = os.Rename(exePath+".prev", exePath)
		return fmt.Errorf("install new binary: %w", err)
	}
	return nil
}

// writeUpdateMarker records a completed swap (called only after
// swapBinary succeeds — the marker's existence means "a new binary
// should now boot").
func (d *Daemon) writeUpdateMarker(from, to string) error {
	m := updateMarker{FromVersion: from, ToVersion: to, TS: time.Now().UTC().Format(time.RFC3339)}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(d.dir, updateMarkerName), b, 0o600)
}

func (d *Daemon) readUpdateMarker() (*updateMarker, error) {
	b, err := os.ReadFile(filepath.Join(d.dir, updateMarkerName))
	if err != nil {
		return nil, err
	}
	var m updateMarker
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("bad update marker: %w", err)
	}
	return &m, nil
}

func (d *Daemon) clearUpdateMarker() { os.Remove(filepath.Join(d.dir, updateMarkerName)) }

// applyStagedUpdate swaps the staged binary in, marks it pending, and
// re-execs the new binary with the original arguments — this process
// exits immediately after the spawn. It does not return on success.
func (d *Daemon) applyStagedUpdate(stagedPath, toVersion string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := swapBinary(exe, stagedPath); err != nil {
		return err
	}
	if err := d.writeUpdateMarker(nodeproto.NodeVersion, toVersion); err != nil {
		return fmt.Errorf("mark pending update: %w", err)
	}
	log.Printf("node: updated v%s → v%s; restarting", nodeproto.NodeVersion, toVersion)
	if err := spawnSelf(exe, os.Args[1:]); err != nil {
		return fmt.Errorf("restart into v%s: %w", toVersion, err)
	}
	os.Exit(0)
	return nil // unreachable
}

// RunUpdate is the exported one-shot check → download → swap (--update
// mode). On success it does not return (the process re-execs).
func (d *Daemon) RunUpdate(ctx context.Context) error { return d.runUpdate(ctx) }

// runUpdate performs one check → download → swap cycle. A no-op when
// already current. On success it does not return (applyStagedUpdate
// re-execs); on failure it returns the error for logging/reporting.
func (d *Daemon) runUpdate(ctx context.Context) error {
	target, wantSHA, ok, err := d.checkUpdate(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	staged, err := d.downloadUpdate(ctx, target, wantSHA)
	if err != nil {
		return err
	}
	return d.applyStagedUpdate(staged, target)
}

// autoUpdateLoop checks for updates on a cadence (first check 30 s in,
// then every updateInterval). Errors are logged and retried next tick —
// an unreachable server must never disturb the session loop.
func (d *Daemon) autoUpdateLoop(ctx context.Context) {
	interval := d.updateInterval
	if interval <= 0 {
		interval = defaultUpdateInterval
	}
	time.Sleep(30 * time.Second)
	for {
		if ctx.Err() != nil {
			return
		}
		if err := d.runUpdate(ctx); err != nil {
			log.Printf("node: auto-update: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// onAuthed marks the first authenticated session of this process. When a
// pending-update marker exists, this process IS the new binary (the
// marker is written only after the swap) — the update is proven, so the
// marker and the previous binary are retired.
func (d *Daemon) onAuthed() {
	d.authed.Store(true)
	if _, err := d.readUpdateMarker(); err != nil {
		return
	}
	d.clearUpdateMarker()
	if exe, err := os.Executable(); err == nil {
		os.Remove(exe + ".prev")
	}
}

// rollbackWatchdog guards a just-swapped binary: if no authed session
// lands within updateBootTimeout, restore the previous binary and
// re-exec into it. Started from Run only when a marker is present.
func (d *Daemon) rollbackWatchdog(ctx context.Context) {
	deadline := time.Now().Add(updateBootTimeout)
	for time.Now().Before(deadline) {
		if d.authed.Load() || ctx.Err() != nil {
			return // onAuthed retires the marker + .prev
		}
		time.Sleep(2 * time.Second)
	}
	if d.authed.Load() {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if _, err := os.Stat(exe + ".prev"); err != nil {
		d.clearUpdateMarker() // no previous binary to restore to
		return
	}
	log.Printf("node: new binary did not authenticate within %s — rolling back", updateBootTimeout)
	_ = os.Rename(exe, exe+".failed")
	if err := os.Rename(exe+".prev", exe); err != nil {
		log.Printf("node: rollback failed: %v", err)
		return
	}
	d.clearUpdateMarker()
	if err := spawnSelf(exe, os.Args[1:]); err == nil {
		os.Exit(0)
	}
}
