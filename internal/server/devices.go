// devices.go — the BEVIN NODE control-plane REST surface (the server
// half): the pairing flow (pair-request mints the single-use code under
// the USER's session; pair is the node's public exchange — the code IS
// the credential), the device CRUD (the devices page), the agent's
// NodeBridge wiring (the device tools' data plane), the job→conversation
// wake (the agent-mail detached-turn pattern), and the node's WS upgrade
// (identity proven in-band by the handshake — the upgrade itself is
// unauthenticated).
package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/auth"
	"github.com/utopiafallen/bevin/internal/nodebin"
	"github.com/utopiafallen/bevin/internal/nodeproto"
	"github.com/utopiafallen/bevin/internal/nodes"
	"github.com/utopiafallen/bevin/internal/store"
)

// devicePairRequest mints a single-use pairing code for the signed-in
// user (the user shows/enters it on their machine: bevin-node --pair
// <code>). The code is bound to THIS session's user and expires in
// CodeTTL.
func (a *App) devicePairRequest(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	code, expires := a.nodeSrv.PairRequest(u.Handle)
	log.Printf("node: pairing code minted for %s (expires %s)", u.Handle, expires.Format(time.RFC3339))
	writeJSON(w, http.StatusOK, map[string]any{
		"code":    code,
		"expires": expires.Format(time.RFC3339),
	})
}

// devicePair is the node's pairing exchange (PUBLIC — no session; the
// code is the credential, single-use, 10-minute TTL, minted under the
// user's session). The node's Ed25519 public key registers here (the
// handshake verifies against it forever after).
func (a *App) devicePair(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code   string   `json:"code"`
		Name   string   `json:"name"`
		OS     string   `json:"os"`
		Caps   []string `json:"caps"`
		PubKey string   `json:"pubkey"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	n, err := a.nodeSrv.Pair(req.Code, req.Name, req.OS, req.Caps, req.PubKey)
	if err != nil {
		code := http.StatusBadRequest
		if err == nodes.ErrCodeInvalid {
			code = http.StatusGone // the code is spent/expired — a distinct signal
		}
		if err == store.ErrNodeNameTaken {
			code = http.StatusConflict // a PAIRED node already holds the name
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	pub, err := a.nodeSrv.PubKeyB64()
	if err != nil {
		log.Printf("node pairing: server key: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server key error"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"node_id":       n.ID,
		"server_pubkey": pub,
		"base_uri":      publicBaseURI(r),
	})
	log.Printf("node: paired %q (%s) for %s", n.Name, n.ID, n.Handle)
}

// publicBaseURI derives the server's PUBLIC base URI from the request
// (the reverse-proxy headers first — the node must reach the server the
// way the user's browser does).
func publicBaseURI(r *http.Request) string {
	scheme := "http"
	if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
		scheme = strings.Split(p, ",")[0]
	} else if r.TLS != nil {
		scheme = "https"
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	u := &url.URL{Scheme: scheme, Host: host}
	return u.String()
}

// deviceList is the user's devices (the devices page + the agent's
// devices tool share this shape — nodes.DeviceView).
func (a *App) deviceList(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	devs, err := a.nodeSrv.Devices(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": devs})
}

// deviceUpdate renames a device and/or changes its capability mask (the
// devices page's oversight surface — the mask is the user's grant). A
// live session picks up the new mask without a reconnect (hub refresh).
func (a *App) deviceUpdate(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	name := r.PathValue("name")
	var req struct {
		Name *string   `json:"name"`
		Caps *[]string `json:"caps"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil || (req.Name == nil && req.Caps == nil) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provide name and/or caps"})
		return
	}
	n, err := a.nodeSrv.ResolveDevice(u.Handle, name)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if n == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("no device named %q", name)})
		return
	}
	if req.Name != nil {
		if *req.Name = strings.TrimSpace(*req.Name); *req.Name == "" || len(*req.Name) > 32 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name must be 1-32 characters"})
			return
		}
		if err := a.nodeSrv.UpdateNodeName(n.ID, *req.Name); err != nil {
			if err == store.ErrNodeNameTaken {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "that device name is taken"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	if req.Caps != nil {
		caps := nodeproto.FilterCaps(*req.Caps)
		if err := a.nodeSrv.SetNodeCaps(n.ID, caps); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		a.nodeSrv.RefreshCaps(n.ID, caps) // the live session (if any) takes it at once
	}
	devs, err := a.nodeSrv.Devices(u.Handle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": devs})
}

// deviceRemove revokes a device (terminal: its key is no longer accepted,
// its live session is closed, re-pairing creates a new node — key
// rotation = re-pair, the settled design).
func (a *App) deviceRemove(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	n, err := a.nodeSrv.ResolveDevice(u.Handle, r.PathValue("name"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if n == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such device"})
		return
	}
	if err := a.nodeSrv.Revoke(n.ID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	log.Printf("node: revoked %q (%s) for %s", n.Name, n.ID, u.Handle)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// deviceFiles is the devices page's working-directories editor (files.json on
// the node). GET lists the working directories; POST {op, dir} adds or
// removes one. The node applies edits immediately (capFile re-reads
// files.json per call). A node that was paired before the working
// directories capability existed refuses with "not granted" — re-pair it once.
func (a *App) deviceFiles(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	name := r.PathValue("name")
	if r.Method == http.MethodGet {
		result, err := a.nodeDeviceCall(r.Context(), u.Handle, name, nodeproto.CapWorkingDirs, json.RawMessage(`{"op":"list"}`), 15*time.Second)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]json.RawMessage{"result": result})
		return
	}
	var req struct {
		Op  string `json:"op"`
		Dir string `json:"dir"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil || (req.Op != "add" && req.Op != "remove") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provide op: add or remove, with dir"})
		return
	}
	args, _ := json.Marshal(map[string]any{"op": req.Op, "dir": req.Dir})
	result, err := a.nodeDeviceCall(r.Context(), u.Handle, name, nodeproto.CapWorkingDirs, args, 15*time.Second)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]json.RawMessage{"result": result})
}

// nodeInfo is the embedded node matrix + version (the wizard's OS
// selector is bounded by the matrix, and the page's version compare
// uses the version — one session-gated read).
func (a *App) nodeInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version":   nodebin.Version(),
		"platforms": nodebin.Platforms(),
	})
}

// nodeDownload serves the EMBEDDED node binary for the requested
// platform (the wizard's download — the server is the distribution
// channel, no release pipeline in between). Session-gated: the binary
// is in the public repo, but anonymous multi-MB downloads buy nothing.
func (a *App) nodeDownload(w http.ResponseWriter, r *http.Request) {
	os := r.URL.Query().Get("os")
	arch := r.URL.Query().Get("arch")
	b, err := nodebin.Bytes(os, arch)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	var filename string
	for _, p := range nodebin.Platforms() {
		if p.OS == os && p.Arch == arch {
			filename = p.File
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	// ServeContent: Range support for free (a browser download can
	// resume) + Content-Length. The embed is immutable per build, so no
	// modtime is advertised (the version IS the cache key).
	http.ServeContent(w, r, filename, time.Time{}, bytes.NewReader(b))
}

// nodeVersion is the PUBLIC self-update manifest: the embedded version +
// per-platform SHA-256 digests. No session gate — the version and digests
// are public facts (the binary is in the public repo); the download
// itself is node-authenticated (nodeUpdateDownload). A node polls this to
// decide whether an update exists; the digest is what its download is
// verified against.
func (a *App) nodeVersion(w http.ResponseWriter, r *http.Request) {
	platforms := make([]map[string]string, 0, len(nodebin.Platforms()))
	for _, p := range nodebin.Platforms() {
		sum, err := nodebin.SHA256(p.OS, p.Arch)
		if err != nil {
			continue
		}
		platforms = append(platforms, map[string]string{
			"os": p.OS, "arch": p.Arch, "file": p.File, "sha256": sum,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":   nodebin.Version(),
		"platforms": platforms,
	})
}

// nodeNonce mints a download nonce for a node (PUBLIC — the nonce alone
// is worthless; the download requires a signature over it from the node's
// private key). The node_id must be a real paired node.
func (a *App) nodeNonce(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeID string `json:"node_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil || req.NodeID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provide node_id"})
		return
	}
	n, err := a.nodeSrv.GetNode(req.NodeID)
	if err != nil || n.Status != "paired" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown node"})
		return
	}
	nonce, err := a.nodeSrv.IssueNonce(req.NodeID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"nonce": nonce})
}

// nodeUpdateDownload serves the embedded binary to a PAIRED NODE proving
// key possession: a single-use nonce (nodeNonce) + an Ed25519 signature
// over nonce‖node_id (the same proof as the WS handshake, over HTTP).
// This is the self-update channel — no browser session, no re-pair.
func (a *App) nodeUpdateDownload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	os, arch, nodeID, nonce, sig := q.Get("os"), q.Get("arch"), q.Get("node_id"), q.Get("nonce"), q.Get("sig")
	if os == "" || arch == "" || nodeID == "" || nonce == "" || sig == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provide os, arch, node_id, nonce, sig"})
		return
	}
	if !a.nodeSrv.ConsumeNonce(nodeID, nonce) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "bad, expired, or reused nonce"})
		return
	}
	n, err := a.nodeSrv.GetNode(nodeID)
	if err != nil || n.Status != "paired" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown node"})
		return
	}
	pub, err := base64.StdEncoding.DecodeString(n.PubKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "bad stored key"})
		return
	}
	if err := nodeproto.VerifyClient(ed25519.PublicKey(pub), sig, nonce, nodeID); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "bad proof"})
		return
	}
	b, err := nodebin.Bytes(os, arch)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	sum, err := nodebin.SHA256(os, arch)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var filename string
	for _, p := range nodebin.Platforms() {
		if p.OS == os && p.Arch == arch {
			filename = p.File
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("X-Node-Version", nodebin.Version())
	w.Header().Set("X-Node-SHA256", sum)
	http.ServeContent(w, r, filename, time.Time{}, bytes.NewReader(b))
}

// deviceSelfUpdate asks a device to self-update (the Devices page's "Update
// now" — the node runs its scheduled download/verify/swap path on
// request). 202 when the request was delivered; the page watches the
// reported version for the result.
func (a *App) deviceSelfUpdate(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	name := r.PathValue("name")
	n, err := a.nodeSrv.ResolveDevice(u.Handle, name)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if n == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such device"})
		return
	}
	if err := a.nodeSrv.UpdateNow(n.ID); err != nil {
		if err == nodes.ErrNodeOffline {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "device is offline — it will check for updates on its next start"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "update requested"})
}

// nodeWSHandler is the node session upgrade (GET /api/node/ws — PUBLIC:
// the handshake in-band proves identity; an unauthenticated upgrade is
// how a fresh pairing's first session starts).
func (a *App) nodeWSHandler(w http.ResponseWriter, r *http.Request) {
	a.nodeSrv.WSHandler(w, r)
}

// nodeDeviceList is the agent bridge's List: the user's devices formatted
// for the model (names + online state + caps + the last presence picture).
func (a *App) nodeDeviceList(ctx context.Context, handle string) (string, error) {
	devs, err := a.nodeSrv.Devices(handle)
	if err != nil {
		return "", err
	}
	if len(devs) == 0 {
		return "the user has no paired devices right now.", nil
	}
	var b strings.Builder
	for i, d := range devs {
		state := "offline"
		if d.Online {
			state = "online"
		}
		fmt.Fprintf(&b, "%d. %s (%s, %s)\n", i+1, d.Name, state, d.OS)
		fmt.Fprintf(&b, "   capabilities: %s\n", strings.Join(d.Caps, ", "))
		if d.Online && d.Presence != nil {
			if len(d.Presence.Connectors) > 0 {
				conns := make([]string, 0, len(d.Presence.Connectors))
				for _, c := range d.Presence.Connectors {
					m := c.Name
					if c.App != "" {
						m += " (" + c.App + ")"
					}
					if c.Up {
						conns = append(conns, m+" up")
					} else {
						conns = append(conns, m+" down")
					}
				}
				fmt.Fprintf(&b, "   connectors: %s\n", strings.Join(conns, "; "))
			}
			if len(d.Presence.Shortcuts) > 0 {
				shorts := make([]string, 0, len(d.Presence.Shortcuts))
				for _, s := range d.Presence.Shortcuts {
					shorts = append(shorts, s.Name)
				}
				fmt.Fprintf(&b, "   shortcuts: %s\n", strings.Join(shorts, ", "))
			}
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// nodeDeviceCall is the agent bridge's Call: resolve the device, send the
// capability command, and hand the node's result back (raw JSON — the
// agent's tools format/parse it).
func (a *App) nodeDeviceCall(ctx context.Context, handle, device, cap string, args json.RawMessage, timeout time.Duration) (json.RawMessage, error) {
	n, err := a.nodeSrv.ResolveDevice(handle, device)
	if err != nil {
		return nil, err
	}
	if n == nil {
		return nil, fmt.Errorf("no device named %q (see the devices tool)", device)
	}
	res, err := a.nodeSrv.Send(n.ID, cap, args, timeout)
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, fmt.Errorf("device %s: %s: %s", device, cap, res.Error)
	}
	return res.Result, nil
}

// pushChunkBytes is one device_push chunk's payload (base64 rides
// ~4/3 of it on the wire). Small enough to keep every frame well under
// the hub's comfort zone and the 30 s file-cap timeout; large enough
// that a 400 MB build is a few hundred round trips, not thousands.
const pushChunkBytes = 1 << 20

// nodePushFile is the agent bridge's PushFile: stream one workspace
// file to a device path in offset chunks (the capFile write protocol —
// the node's working-directory containment is the destination's trust story,
// the workspace store + workspaceFileTarget contain the source). The
// bytes never pass through the model: each chunk is a hub "file"
// call. Sources are workspace-relative only — the model has no way of
// knowing the host's data-dir layout, and a workspace id + relative
// path is the address the agent actually has.
func (a *App) nodePushFile(ctx context.Context, handle, device, workspace, srcPath, dstPath string) (int64, error) {
	if n, err := a.nodeSrv.ResolveDevice(handle, device); err != nil {
		return 0, err
	} else if n == nil {
		return 0, fmt.Errorf("no device named %q (see the devices tool)", device)
	}
	if strings.TrimSpace(workspace) == "" {
		return 0, fmt.Errorf("workspace is required (source is a workspace-relative path)")
	}
	us, err := a.ag.UserStoreFor(handle)
	if err != nil {
		return 0, err
	}
	ws, err := us.GetWorkspace(workspace)
	if errors.Is(err, store.ErrNotFound) {
		return 0, fmt.Errorf("workspace %q not found", workspace)
	}
	if err != nil {
		return 0, err
	}
	folder := a.workspaceFolder(&store.User{Handle: handle}, ws)
	abs, err := workspaceFileTarget(folder, srcPath)
	if err != nil {
		return 0, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return 0, err
	}
	if st.IsDir() {
		return 0, fmt.Errorf("source %q is a directory", srcPath)
	}
	return streamFileToDevice(ctx, func(args json.RawMessage) (json.RawMessage, error) {
		return a.nodeDeviceCall(ctx, handle, device, "file", args, 0)
	}, abs, dstPath)
}

// workspaceFileTarget resolves a workspace-relative source or destination to
// an absolute path inside the workspace folder (the file browser's
// safeRelPath/joinSafe/resolveInside discipline — a path can never escape the
// workspace, even through a symlink).
func workspaceFileTarget(folder, targetPath string) (string, error) {
	if strings.TrimSpace(targetPath) == "" {
		return "", errors.New("path is required")
	}
	rel, err := safeRelPath(targetPath)
	if err != nil {
		return "", err
	}
	target, err := joinSafe(folder, rel)
	if err != nil {
		return "", err
	}
	if err := resolveInside(folder, target); err != nil {
		return "", err
	}
	return target, nil
}

// streamFileToDevice sends srcPath to dstPath as sequential offset
// chunks through call (one capFile write per chunk). The first chunk
// (offset 0) truncates/creates; later chunks append at their offset.
// The node's per-chunk result's total is checked against the expected
// position, so a short or misplaced write fails the push instead of
// silently corrupting the file. An empty file sends one zero-byte
// offset-0 write (creates/truncates it).
func streamFileToDevice(ctx context.Context, call func(args json.RawMessage) (json.RawMessage, error), srcPath, dstPath string) (int64, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	buf := make([]byte, pushChunkBytes)
	var offset int64
	sent := false
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			args, _ := json.Marshal(map[string]any{
				"op":      "write",
				"path":    dstPath,
				"offset":  offset,
				"b64":     true,
				"content": base64.StdEncoding.EncodeToString(buf[:n]),
			})
			res, err := call(args)
			if err != nil {
				return offset, fmt.Errorf("push at offset %d: %w", offset, err)
			}
			var wr struct {
				Total int64 `json:"total"`
			}
			if err := json.Unmarshal(res, &wr); err != nil || wr.Total != offset+int64(n) {
				return offset, fmt.Errorf("push at offset %d: node reported total %d, want %d", offset, wr.Total, offset+int64(n))
			}
			offset += int64(n)
			sent = true
		}
		if rerr == io.EOF {
			if !sent {
				// Empty file: one zero-byte offset-0 write
				// creates/truncates the destination.
				args, _ := json.Marshal(map[string]any{"op": "write", "path": dstPath, "offset": int64(0), "b64": true, "content": ""})
				if _, err := call(args); err != nil {
					return offset, fmt.Errorf("push empty file: %w", err)
				}
			}
			break
		}
		if rerr != nil {
			return offset, rerr
		}
	}
	return offset, nil
}

// pullChunkBytes is one device_pull chunk's payload (the node's
// maxReadBytes — the read cap is the node's, the puller stays within
// it). Base64 rides ~4/3 of it on the wire.
const pullChunkBytes = 256 * 1024

// nodePullFile is the agent bridge's PullFile: the reverse of
// nodePushFile — stream one device file (working-directory-contained by the
// node) to a destination in the user's container, in offset chunks through
// the hub "file" call. The bytes never pass through the model.
func (a *App) nodePullFile(ctx context.Context, handle, device, workspace, srcPath, dstPath string) (int64, error) {
	if n, err := a.nodeSrv.ResolveDevice(handle, device); err != nil {
		return 0, err
	} else if n == nil {
		return 0, fmt.Errorf("no device named %q (see the devices tool)", device)
	}
	var abs string
	if strings.TrimSpace(workspace) == "" {
		if !filepath.IsAbs(dstPath) {
			return 0, fmt.Errorf("workspace is required for a relative destination")
		}
		userDir := filepath.Join(a.dataDir, "users", handle)
		var err error
		abs, err = filepath.Abs(dstPath)
		if err != nil {
			return 0, fmt.Errorf("destination path: %w", err)
		}
		rel, err := filepath.Rel(userDir, abs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return 0, fmt.Errorf("destination %q is outside the user's container", dstPath)
		}
		if err := resolveInside(userDir, abs); err != nil {
			return 0, err
		}
	} else {
		us, err := a.ag.UserStoreFor(handle)
		if err != nil {
			return 0, err
		}
		ws, err := us.GetWorkspace(workspace)
		if errors.Is(err, store.ErrNotFound) {
			return 0, fmt.Errorf("workspace %q not found", workspace)
		}
		if err != nil {
			return 0, err
		}
		folder := a.workspaceFolder(&store.User{Handle: handle}, ws)
		abs, err = workspaceFileTarget(folder, dstPath)
		if err != nil {
			return 0, err
		}
	}
	return streamFileFromDevice(ctx, func(args json.RawMessage) (json.RawMessage, error) {
		return a.nodeDeviceCall(ctx, handle, device, "file", args, 0)
	}, srcPath, abs)
}

// streamFileFromDevice downloads srcPath from a device into dstPath as
// sequential offset reads through call (one capFile read per chunk,
// each within the node's read cap). The first chunk reports the
// file's total size; the loop stops at that size and the written
// total is verified against it. A chunk arrives as base64 (binary)
// or text (valid UTF-8) — both decode to the same bytes. An empty
// file is one zero-byte read, which creates/truncates the
// destination.
func streamFileFromDevice(ctx context.Context, call func(args json.RawMessage) (json.RawMessage, error), srcPath, dstPath string) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return 0, err
	}
	f, err := os.Create(dstPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var offset, total int64
	first := true
	for {
		args, _ := json.Marshal(map[string]any{
			"op":     "read",
			"path":   srcPath,
			"offset": offset,
			"limit":  pullChunkBytes,
		})
		res, err := call(args)
		if err != nil {
			return offset, fmt.Errorf("pull at offset %d: %w", offset, err)
		}
		var rd struct {
			Text string `json:"text"`
			B64  string `json:"b64"`
			Size int64  `json:"size"`
		}
		if err := json.Unmarshal(res, &rd); err != nil {
			return offset, fmt.Errorf("pull at offset %d: bad result: %v", offset, err)
		}
		if first {
			total = rd.Size
			first = false
		} else if rd.Size != total {
			return offset, fmt.Errorf("pull: file size changed mid-pull (%d → %d)", total, rd.Size)
		}
		var chunk []byte
		if rd.B64 != "" {
			chunk, err = base64.StdEncoding.DecodeString(rd.B64)
			if err != nil {
				return offset, fmt.Errorf("pull at offset %d: bad base64: %v", offset, err)
			}
		} else {
			chunk = []byte(rd.Text)
		}
		if len(chunk) == 0 {
			break // empty file (or a read at EOF): nothing more to pull
		}
		if _, err := f.Write(chunk); err != nil {
			return offset, err
		}
		offset += int64(len(chunk))
		if offset >= total {
			break
		}
	}
	if offset != total {
		return offset, fmt.Errorf("pull: wrote %d bytes, node reported size %d", offset, total)
	}
	return offset, nil
}

// nodeRegisterJob is the agent bridge's job binding: a device_app result carrying {job} binds (node, job)
// to the conversation that issued it — the connector's job-done push
// (the node's event port → WS → the hub's routeJob) wakes that
// conversation later. Best-effort by contract: an unresolvable device
// is logged and swallowed (the job stays pollable either way), never a
// call failure.
func (a *App) nodeRegisterJob(ctx context.Context, handle, device, job, convID string) error {
	n, err := a.nodeSrv.ResolveDevice(handle, device)
	if err != nil || n == nil {
		if err == nil {
			err = fmt.Errorf("no device named %q", device)
		}
		log.Printf("node: job %s for %s/%s: %v (the registration is best-effort — the job stays pollable)", job, handle, device, err)
		return err
	}
	a.nodeSrv.RegisterJob(n.ID, job, convID)
	return nil
}

// wakeDeviceJobTurn is the node-service job wake (the agent-mail detached
// turn pattern): a device job the user's conversation issued finished —
// the conversation wakes to report it (the poll/session pass must never
// block on a model call, so it's a goroutine).
func (a *App) wakeDeviceJobTurn(handle, convID, wakeText string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		if _, _, err := a.ag.Turn(ctx, handle, convID, wakeText, nil, nil, 0); err != nil {
			log.Printf("node: %s: job wake %s: %v", handle, convID, err)
		}
	}()
}
