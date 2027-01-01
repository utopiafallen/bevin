// devicetools.go — the device tools:
// the agent's surface over the user's paired machines. The machine is the
// remote half — it drives creative apps (Blender, a game engine) the bevin
// host would overload — and the agent reaches it through six tools:
//
//	devices the user's devices (names, online, caps, presence)
//	device_launch launch a saved shortcut on a device
//	device_app invoke an app connector's capability on a device
//	device_screen capture a device's display (native resolution — no
//	 downscaling; the capture is saved to the per-user
//	 .device-shots scratch root, and the result names its
//	 user-environment path — the address image_analyze takes)
//	device_file read/write/list files on a device (working directories)
//	device_push stream a local file to a device in chunks (large files)
//	device_pull stream a device file to the local environment (large files)
//	device_shortcuts list/add/remove launch shortcuts on a device
//
// The agent package stays store-free (the SendAgentMail seam pattern): the
// server installs a NodeBridge (the node service + hub behind it); the
// tools are OFFERED only while the user has a paired device (the wireTools
// filter), and a stray call gets a structured result, never a crash. The
// machine's own capability mask is the final authority (the node re-checks
// every command — the server's mask check is defense in depth).
package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// NodeBridge is the server-installed node path (the seam; nil fields are
// treated as "not wired").
type NodeBridge struct {
	// Has reports whether the user has any paired, non-revoked device
	// (the wire filter's key — a cheap count, no live-session touch).
	Has func(handle string) bool
	// List formats the user's devices for the model (names, online
	// state, OS, granted caps, the last presence snapshot).
	List func(ctx context.Context, handle string) (string, error)
	// Call invokes one capability on one device and returns the node's
	// result JSON (raw — the tool formats it; device_screen parses the
	// image fields itself).
	Call func(ctx context.Context, handle, device, cap string, args json.RawMessage, timeout time.Duration) (json.RawMessage, error)
	// RegisterJob binds a connector job to the conversation that issued
	// it (a device_app result carrying {job}: the connector pushes job-done
	// to the node, and the
	// server wakes this conversation by (node, job)). Optional: nil =
	// no wake, the job stays pollable.
	RegisterJob func(ctx context.Context, handle, device, job, convID string) error
	// PushFile streams one file from a workspace to a device path
	// (dstPath — working-directory-contained by the node) in chunks, returning
	// the total bytes written. srcPath is workspace-relative inside
	// the named workspace (the server resolves it through the
	// workspace store). The agent never sees the bytes: a large file
	// (a build artifact) moves server→device directly. Optional:
	// nil = the device_push tool reports it as not wired.
	PushFile func(ctx context.Context, handle, device, workspace, srcPath, dstPath string) (int64, error)
	// PullFile is the reverse of PushFile: stream one device file
	// (srcPath — working-directory-contained by the node) to a destination
	// inside the named workspace when workspace is provided (dstPath is
	// workspace-relative); otherwise dstPath is a server-side path mapped from
	// a container-local absolute destination. Returns the total bytes written.
	// Optional: nil = the device_pull tool reports it as not wired.
	PullFile func(ctx context.Context, handle, device, workspace, srcPath, dstPath string) (int64, error)
}

// deviceToolNames are the eight device tools (the wire filter + the
// registration share this list so the two can't drift).
var deviceToolNames = map[string]bool{
	"devices":          true,
	"device_launch":    true,
	"device_app":       true,
	"device_screen":    true,
	"device_file":      true,
	"device_push":      true,
	"device_pull":      true,
	"device_shortcuts": true,
}

// deviceResultCap bounds the model-facing rendering of a capability's
// result JSON (a result is information for the model, not a payload).
const deviceResultCap = 8000

// deviceCallTimeout is the command timeout the agent passes (0 = the
// server's per-capability default: the server owns the policy, the agent
// just says "no preference").
const deviceCallTimeout = 0

// nodeBridge returns the installed bridge (nil-safe).
func (a *Agent) nodeBridge() *NodeBridge { return a.Node }

// nodeOffered reports whether the device tools are offered this turn: the
// bridge is installed AND the user has at least one paired device (the
// wireTools filter — the tools are dead weight for a node-less user).
func (a *Agent) nodeOffered(handle string) bool {
	b := a.nodeBridge()
	return b != nil && b.Has != nil && b.Has(handle)
}

// deviceResultText renders a capability's result JSON into model-facing
// text (compact, capped).
func deviceResultText(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return "(no result data)"
	}
	if len(s) > deviceResultCap {
		s = s[:deviceResultCap] + "… (truncated)"
	}
	return s
}

// registerDeviceTools wires the six device tools into the registry
// (called from New; the per-turn offer is the wireTools filter).
func registerDeviceTools(r *ToolRegistry, a *Agent) error {
	tools := []Tool{
		{
			Name:        "devices",
			Description: "List the user's paired devices: the machines bevin can reach.",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			Execute:     a.toolDevices,
		},
		{
			Name:        "device_launch",
			Description: "Launch a saved shortcut on a paired device (the command runs DETACHED on the machine — the call returns once the process has started, e.g. starting Blender). device = the device's name (see devices), shortcut = a saved shortcut's name (see device_shortcuts), args = optional text substituted for {args} in the shortcut command.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"device":   map[string]any{"type": "string", "description": "the device's name"},
					"shortcut": map[string]any{"type": "string", "description": "the saved shortcut's name"},
					"args":     map[string]any{"type": "string", "description": "optional: substituted for {args} in the shortcut command"},
				},
				"required": []string{"device", "shortcut"},
			},
			Execute: a.toolDeviceLaunch,
		},
		{
			Name:        "device_app",
			Description: "Invoke an app connector's capability on a paired device (the bridge that drives an app ON that machine — e.g. Blender's connector running a bpy action). device = the device's name, connector = the connector's name (see the devices listing's connectors), capability = the connector's capability name (from its info), args = the capability's JSON arguments (an object).",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"device":     map[string]any{"type": "string", "description": "the device's name"},
					"connector":  map[string]any{"type": "string", "description": "the app connector's name"},
					"capability": map[string]any{"type": "string", "description": "the connector capability to invoke"},
					"args":       map[string]any{"type": "object", "description": "the capability's JSON arguments"},
				},
				"required": []string{"device", "connector", "capability"},
			},
			Execute: a.toolDeviceApp,
		},
		{
			Name:        "device_screen",
			Description: "Capture a paired device's display at NATIVE resolution (never downscaled — the capture is as large as the display is) and attach it to this conversation's turn: the result names the scratch file's path (pass it to image_analyze for the text description). device = the device's name.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"device": map[string]any{"type": "string", "description": "the device's name"},
				},
				"required": []string{"device"},
			},
			Execute: a.toolDeviceScreen,
		},
		{
			Name:        "device_file",
			Description: "Read, write, or list files on a paired device (restricted to the device's working directories). device = the device's name, op = 'read' | 'write' | 'list', path = the file or directory path, offset/limit = byte range for a read (a full read is capped at 256 KiB — narrow with offset/limit), content = the text for a write.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"device":  map[string]any{"type": "string", "description": "the device's name"},
					"op":      map[string]any{"type": "string", "enum": []string{"read", "write", "list"}, "description": "the file operation"},
					"path":    map[string]any{"type": "string", "description": "the file or directory path (must be inside a working directory)"},
					"offset":  map[string]any{"type": "integer", "description": "read: the start byte offset (default 0)"},
					"limit":   map[string]any{"type": "integer", "description": "read: max bytes (default + cap 256 KiB)"},
					"content": map[string]any{"type": "string", "description": "write: the file content (text)"},
				},
				"required": []string{"device", "op", "path"},
			},
			Execute: a.toolDeviceFile,
		},
		{
			Name:        "device_push",
			Description: "Push a file from a workspace to a paired device: streams source (a workspace-relative path inside workspace) to destination on the device (restricted to the device's working directories) in chunks — the large-file path (a build artifact, a model file); the bytes never pass through the conversation. device = the device's name, workspace = the workspace id, source = the workspace-relative file path (e.g. 'sycl-bin.zip'), destination = the device path. Returns the total bytes written.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"device":      map[string]any{"type": "string", "description": "the device's name"},
					"workspace":   map[string]any{"type": "string", "description": "the workspace id — source is a workspace-relative path inside it"},
					"source":      map[string]any{"type": "string", "description": "the workspace-relative file path to push"},
					"destination": map[string]any{"type": "string", "description": "the device path to write to (must be inside a working directory)"},
				},
				"required": []string{"device", "workspace", "source", "destination"},
			},
			Execute: a.toolDevicePush,
		},
		{
			Name:        "device_pull",
			Description: "Pull a file from a paired device into the user's container: streams source on the device (restricted to the device's working directories) to destination in chunks — the large-file path (a build log, a screenshot, a model file); the bytes never pass through the conversation. device = the device's name, source = the device file path, destination = a container-local absolute path or a workspace-relative path (relative destinations land in the selected workspace), workspace = optional workspace id for relative destinations (defaults to the conversation's current workspace). Returns the total bytes written.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"device":      map[string]any{"type": "string", "description": "the device's name"},
					"source":      map[string]any{"type": "string", "description": "the device file path to pull (must be inside a working directory)"},
					"destination": map[string]any{"type": "string", "description": "a container-local absolute path or a workspace-relative path"},
					"workspace":   map[string]any{"type": "string", "description": "optional workspace id for relative destinations; defaults to the conversation's current workspace"},
				},
				"required": []string{"device", "source", "destination"},
			},
			Execute: a.toolDevicePull,
		},
		{
			Name:        "device_shortcuts",
			Description: "List, add, or remove launch shortcuts on a paired device (named commands device_launch can start — e.g. a 'blender' shortcut for the Blender executable; you MAY add new ones when the user names an app they want bevin to launch). device = the device's name, op = 'list' | 'add' | 'remove', name = the shortcut's name (add/remove), command = the command line for an add (may contain {args}).",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"device":  map[string]any{"type": "string", "description": "the device's name"},
					"op":      map[string]any{"type": "string", "enum": []string{"list", "add", "remove"}, "description": "the shortcut operation"},
					"name":    map[string]any{"type": "string", "description": "the shortcut's name (add/remove)"},
					"command": map[string]any{"type": "string", "description": "add: the command line (may contain {args})"},
				},
				"required": []string{"device", "op"},
			},
			Execute: a.toolDeviceShortcuts,
		},
	}
	for i := range tools {
		if err := r.Register(tools[i]); err != nil {
			return err
		}
	}
	return nil
}

// deviceCallArgs is the shared envelope the device_* tools send to the
// node (the node's dispatch validates its own per-capability args).
func deviceCallArgs(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// bridgeOnly validates the NodeBridge installation BEFORE argument
// parsing (the per-executor pre-check). The device name is validated
// AFTER the parse — via requireNode — because the name only exists in
// the parsed args (the old pre-parse requireNode("",...) failed every
// call with "device name is required" before the args were ever read).
func (a *Agent) bridgeOnly() (*NodeBridge, error) {
	b := a.nodeBridge()
	if b == nil || b.Call == nil {
		return nil, fmt.Errorf("device tools are not available on this server (no node service installed)")
	}
	return b, nil
}

// requireNode validates the bridge wiring + device name resolution AFTER
// a capability tool's args are parsed (a structured failure for the
// model, never a panic).
func (a *Agent) requireNode(handle, device string) (*NodeBridge, error) {
	b := a.nodeBridge()
	if b == nil || b.Call == nil {
		return nil, fmt.Errorf("device tools are not available on this server (no node service installed)")
	}
	if strings.TrimSpace(device) == "" {
		return nil, fmt.Errorf("device name is required (see the devices tool)")
	}
	return b, nil
}

func (a *Agent) toolDevices(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	b := a.nodeBridge()
	if b == nil || b.List == nil {
		return "device tools are not available on this server (no node service installed).", nil
	}
	return b.List(ctx, handle)
}

func (a *Agent) toolDeviceLaunch(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	b, err := a.bridgeOnly()
	if err != nil {
		return "", err
	}
	var v struct {
		Device   string `json:"device"`
		Shortcut string `json:"shortcut"`
		Args     string `json:"args"`
	}
	if err := json.Unmarshal(args, &v); err != nil {
		return "", fmt.Errorf("device_launch arguments: %v", err)
	}
	if b, err = a.requireNode(handle, v.Device); err != nil {
		return "", err
	}
	raw, err := b.Call(ctx, handle, v.Device, "launch", deviceCallArgs(v), deviceCallTimeout)
	if err != nil {
		return "", err
	}
	return deviceResultText(raw), nil
}

func (a *Agent) toolDeviceApp(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	b, err := a.bridgeOnly()
	if err != nil {
		return "", err
	}
	var v struct {
		Device     string          `json:"device"`
		Connector  string          `json:"connector"`
		Capability string          `json:"capability"`
		Args       json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal(args, &v); err != nil {
		return "", fmt.Errorf("device_app arguments: %v", err)
	}
	if b, err = a.requireNode(handle, v.Device); err != nil {
		return "", err
	}
	raw, err := b.Call(ctx, handle, v.Device, "app", deviceCallArgs(v), deviceCallTimeout)
	if err != nil {
		return "", err
	}
	a.registerDeviceJob(ctx, handle, v.Device, raw)
	return deviceResultText(raw), nil
}

// registerDeviceJob binds a connector job to the running conversation
//: the connector pushes job-done to the
// node's event port, and the server wakes this conversation by (node,
// job). Best-effort by contract — no bridge binder, no conversation in
// the ctx, no {job} in the result, or a registration failure: the job
// stays pollable (job_status/job_result), and the call never fails on
// it.
func (a *Agent) registerDeviceJob(ctx context.Context, handle, device string, raw json.RawMessage) {
	b := a.nodeBridge()
	if b == nil || b.RegisterJob == nil {
		return
	}
	convID := conversationFromContext(ctx)
	if convID == "" {
		return
	}
	var r struct {
		Job string `json:"job"`
	}
	if json.Unmarshal(raw, &r) != nil || r.Job == "" {
		return
	}
	_ = b.RegisterJob(ctx, handle, device, r.Job, convID)
}

// saveDeviceShot writes a device_screen capture to <dataDir>/users/
// <handle>/.device-shots/<conv-id>/<unix-ts>-<n>.<ext> and returns the
// path. The .browser-shots twin (saveBrowserShot): PER-USER, not the
// shared dataDir root — the user dir is the only location the
// user-environment view can address; the dot prefix keeps the scratch
// dir out of the file-search ingestion; the per-conv subdir is the
// attribution; <n> bumps while the name is taken (two same-second
// captures — no counter state needed). sweepBrowserShotsOnBoot sweeps
// both roots.
func saveDeviceShot(dataDir, handle, convID, ext string, data []byte) (string, error) {
	dir := filepath.Join(dataDir, "users", handle, ".device-shots", convID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	ts := time.Now().Unix()
	var path string
	for n := 1; ; n++ {
		path = filepath.Join(dir, fmt.Sprintf("%d-%d.%s", ts, n, ext))
		if _, err := os.Stat(path); err != nil { // a stat error (absent) is a free name
			break
		}
		if n >= 999 {
			return "", fmt.Errorf("no free screenshot name in %s", dir)
		}
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

func (a *Agent) toolDeviceScreen(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	b, err := a.bridgeOnly()
	if err != nil {
		return "", err
	}
	var v struct {
		Device string `json:"device"`
	}
	if err := json.Unmarshal(args, &v); err != nil {
		return "", fmt.Errorf("device_screen arguments: %v", err)
	}
	if b, err = a.requireNode(handle, v.Device); err != nil {
		return "", err
	}
	raw, err := b.Call(ctx, handle, v.Device, "screen", json.RawMessage(`{}`), deviceCallTimeout)
	if err != nil {
		return "", err
	}
	var scr struct {
		Mime string `json:"mime"`
		W    int    `json:"w"`
		H    int    `json:"h"`
		B64  string `json:"b64"`
	}
	if err := json.Unmarshal(raw, &scr); err != nil {
		return "", fmt.Errorf("bad screen result from the device: %v", err)
	}
	data, err := base64.StdEncoding.DecodeString(scr.B64)
	if err != nil {
		return "", fmt.Errorf("bad screen image data from the device: %v", err)
	}
	if scr.Mime == "" {
		scr.Mime = "image/png"
	}
	// The capture is saved to the per-user scratch root at CAPTURE time
	// (the .browser-shots twin — the same boot sweep): the file is the
	// durable form (the turn-end pass's P20 row points at it — row-only,
	// no byte copy), and the result names the user-environment path the
	// perception tools address. A save failure keeps the bytes on the
	// turn (the copied-row fallback at turn end) and reports the missing
	// path honestly — no invented address.
	path, serr := saveDeviceShot(a.dataDir, handle, conversationFromContext(ctx), imageExt(scr.Mime), data)
	if serr != nil {
		_, _ = addTurnImage(ctx, TurnImage{
			Name:     "screenshot-" + v.Device,
			MimeType: scr.Mime,
			Data:     data,
			Source:   "device", // the P20 row's provenance (the device name rides in Name)
		})
		return fmt.Sprintf("Screenshot of %s captured at %dx%d (%s, %d bytes), but saving the scratch file FAILED (%v) — no path, so image_analyze cannot reach the capture.", v.Device, scr.W, scr.H, scr.Mime, len(data), serr), nil
	}
	reported := a.userPathForServerPath(handle, path)
	_, ok := addTurnImage(ctx, TurnImage{
		Name:     "screenshot-" + v.Device,
		MimeType: scr.Mime,
		Data:     data,
		Path:     reported,
		Source:   "device", // the P20 row's provenance (the device name rides in Name)
	})
	if !ok {
		return "", fmt.Errorf("the screen capture could not be attached to this turn (no turn context)")
	}
	return fmt.Sprintf("Screenshot of %s captured at %dx%d (%s, %d bytes), saved to %s.", v.Device, scr.W, scr.H, scr.Mime, len(data), reported), nil
}

func (a *Agent) toolDeviceFile(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	b, err := a.bridgeOnly()
	if err != nil {
		return "", err
	}
	var v struct {
		Device  string `json:"device"`
		Op      string `json:"op"`
		Path    string `json:"path"`
		Offset  int    `json:"offset"`
		Limit   int    `json:"limit"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(args, &v); err != nil {
		return "", fmt.Errorf("device_file arguments: %v", err)
	}
	if b, err = a.requireNode(handle, v.Device); err != nil {
		return "", err
	}
	raw, err := b.Call(ctx, handle, v.Device, "file", deviceCallArgs(v), deviceCallTimeout)
	if err != nil {
		return "", err
	}
	return deviceResultText(raw), nil
}

func (a *Agent) toolDevicePush(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	b, err := a.bridgeOnly()
	if err != nil {
		return "", err
	}
	var v struct {
		Device      string `json:"device"`
		Workspace   string `json:"workspace"`
		Source      string `json:"source"`
		Destination string `json:"destination"`
	}
	if err := json.Unmarshal(args, &v); err != nil {
		return "", fmt.Errorf("device_push arguments: %v", err)
	}
	if b, err = a.requireNode(handle, v.Device); err != nil {
		return "", err
	}
	if strings.TrimSpace(v.Workspace) == "" {
		return "", fmt.Errorf("workspace is required (source is a workspace-relative path)")
	}
	if b.PushFile == nil {
		return "", fmt.Errorf("device_push is not wired on this server")
	}
	n, err := b.PushFile(ctx, handle, v.Device, v.Workspace, v.Source, v.Destination)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Pushed %d bytes from %s to %s on %s.", n, v.Source, v.Destination, v.Device), nil
}

func devicePullAbsolutePath(p string) bool {
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	return len(p) >= 2 && isASCIILetter(p[0]) && p[1] == ':'
}

func (a *Agent) toolDevicePull(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	b, err := a.bridgeOnly()
	if err != nil {
		return "", err
	}
	var v struct {
		Device      string `json:"device"`
		Workspace   string `json:"workspace"`
		Source      string `json:"source"`
		Destination string `json:"destination"`
	}
	if err := json.Unmarshal(args, &v); err != nil {
		return "", fmt.Errorf("device_pull arguments: %v", err)
	}
	if b, err = a.requireNode(handle, v.Device); err != nil {
		return "", err
	}
	if b.PullFile == nil {
		return "", fmt.Errorf("device_pull is not wired on this server")
	}
	destination := strings.TrimSpace(v.Destination)
	if destination == "" {
		return "", fmt.Errorf("destination is required")
	}
	workspaceID := strings.TrimSpace(v.Workspace)
	if devicePullAbsolutePath(destination) {
		cdd := a.containerDataDir()
		if cdd == "" {
			return "", fmt.Errorf("device_pull requires a container backend for an absolute destination")
		}
		if _, ok := relativeUnder(cdd, destination); !ok {
			return "", fmt.Errorf("destination must be a container-local path or a workspace-relative path")
		}
		destination = a.serverPathForUserPath(handle, destination)
		workspaceID = ""
	} else if workspaceID == "" {
		convID := conversationFromContext(ctx)
		if convID == "" {
			return "", fmt.Errorf("device_pull needs a workspace (no conversation context)")
		}
		us, err := a.userStore(handle)
		if err != nil {
			return "", err
		}
		conv, err := us.GetConversation(convID)
		if err != nil {
			return "", fmt.Errorf("device_pull could not read the current conversation: %w", err)
		}
		workspaceID = ActiveWorkspaceID(us, conv.WorkspaceID)
		if workspaceID == "" {
			return "", fmt.Errorf("device_pull has no active workspace; specify workspace")
		}
	}
	n, err := b.PullFile(ctx, handle, v.Device, workspaceID, v.Source, destination)
	if err != nil {
		return "", err
	}
	if workspaceID != "" {
		return fmt.Sprintf("Pulled %d bytes from %s on %s to workspace %s/%s.", n, v.Source, v.Device, workspaceID, destination), nil
	}
	return fmt.Sprintf("Pulled %d bytes from %s on %s to %s.", n, v.Source, v.Device, destination), nil
}

func (a *Agent) toolDeviceShortcuts(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	b, err := a.bridgeOnly()
	if err != nil {
		return "", err
	}
	var v struct {
		Device  string `json:"device"`
		Op      string `json:"op"`
		Name    string `json:"name"`
		Command string `json:"command"`
	}
	if err := json.Unmarshal(args, &v); err != nil {
		return "", fmt.Errorf("device_shortcuts arguments: %v", err)
	}
	if b, err = a.requireNode(handle, v.Device); err != nil {
		return "", err
	}
	raw, err := b.Call(ctx, handle, v.Device, "shortcuts", deviceCallArgs(v), deviceCallTimeout)
	if err != nil {
		return "", err
	}
	return deviceResultText(raw), nil
}
