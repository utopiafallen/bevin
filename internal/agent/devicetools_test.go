// devicetools_test.go — pins the agent-side contract of the six device
// tools: the wire gate (offered
// only while the user has a paired device — the web_search live-state
// pattern), the stray-call contract (a structured result, never a panic
// or a turn error), the argument pass-through (the node receives the
// tool's arguments), and device_screen (the capture is saved to the
// .device-shots scratch root and joins the turn's image set, and the
// result names its user-environment path). The
// NodeBridge is the seam — the server side (pairing, the hub, routing)
// is tested in internal/nodes.
package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// deviceBridge builds a NodeBridge over in-memory fakes (the seam
// contract: the agent only ever sees Has/List/Call). The fake's Call
// resolves device names the way the server does — an unknown device is
// an error (the structured-failure path the tools must pass through).
func deviceBridge(has bool, call func(device, cap string, args json.RawMessage) (json.RawMessage, error)) *NodeBridge {
	return &NodeBridge{
		Has: func(string) bool { return has },
		List: func(context.Context, string) (string, error) {
			return "1. studio (online, linux)\n   capabilities: status, launch, app, screen, file, shortcuts", nil
		},
		Call: func(ctx context.Context, handle, device, cap string, args json.RawMessage, timeout time.Duration) (json.RawMessage, error) {
			if device != "studio" {
				return nil, fmt.Errorf("no device named %q (see the devices tool)", device)
			}
			if call == nil {
				return json.RawMessage(`{}`), nil
			}
			return call(device, cap, args)
		},
	}
}

// deviceWireNames returns the turn's offered tool names for a fixture
// user (the wireTools filter the gate lives in).
func deviceWireNames(t *testing.T, a *Agent) map[string]bool {
	t.Helper()
	names, _ := wireToolNames(a.wireTools(nil, nil, "u1"))
	return names
}

// TestDeviceToolsWireOffer pins the gate: the six tools are registered
// ALWAYS (a slipped-through call must not 404) but offered ONLY while
// the user has a paired device — unpairing hides them from the next
// turn (no restart), and a server with no node service (the bridge is
// never installed) offers none.
func TestDeviceToolsWireOffer(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()

	for n := range deviceToolNames {
		if _, ok := a.tools.Get(n); !ok {
			t.Fatalf("%s must be registered by default", n)
		}
	}

	// A paired user: all six offered.
	a.Node = deviceBridge(true, nil)
	names := deviceWireNames(t, a)
	for n := range deviceToolNames {
		if !names[n] {
			t.Fatalf("%s must be offered for a paired user", n)
		}
	}

	// Unpaired (the live state flipped — unpair/removal applies from the
	// next turn): none offered.
	a.Node = deviceBridge(false, nil)
	names = deviceWireNames(t, a)
	for n := range deviceToolNames {
		if names[n] {
			t.Fatalf("%s must not be offered for a user with no paired devices", n)
		}
	}

	// No node service at all (the bridge was never installed): none offered.
	a.Node = nil
	names = deviceWireNames(t, a)
	for n := range deviceToolNames {
		if names[n] {
			t.Fatalf("%s must not be offered with no node bridge installed", n)
		}
	}
}

// TestDeviceToolsStrayCallStructured pins the failure contract: with no
// bridge, a missing device name, or an unknown device, the executors
// answer with a STRUCTURED failure (the tool loop turns it into a result
// row for the model) — never a panic, never a turn error. devices is the
// one executor that reports a bridge-less server as an informational
// result (it has no device argument to fail on).
func TestDeviceToolsStrayCallStructured(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	ctx := context.Background()

	a.Node = nil
	out, err := a.toolDevices(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("toolDevices with no bridge: err = %v, want the informational result", err)
	}
	if !strings.Contains(out, "not available") {
		t.Fatalf("toolDevices = %q, want the not-available note", out)
	}

	a.Node = deviceBridge(true, nil)
	if _, err := a.toolDeviceLaunch(ctx, "u1", json.RawMessage(`{}`)); err == nil {
		t.Fatal("device_launch without a device name must be a structured failure")
	}
	if _, err := a.toolDeviceLaunch(ctx, "u1", json.RawMessage(`{"device":"ghost","shortcut":"blender"}`)); err == nil {
		t.Fatal("device_launch to an unknown device must be a structured failure")
	}
	if _, err := a.toolDeviceApp(ctx, "u1", json.RawMessage(`{"device":"ghost","connector":"c","capability":"x"}`)); err == nil {
		t.Fatal("device_app to an unknown device must be a structured failure")
	}
	if _, err := a.toolDeviceScreen(ctx, "u1", json.RawMessage(`{"device":"ghost"}`)); err == nil {
		t.Fatal("device_screen to an unknown device must be a structured failure")
	}
	if _, err := a.toolDeviceFile(ctx, "u1", json.RawMessage(`{"device":"ghost","op":"list","path":"/"}`)); err == nil {
		t.Fatal("device_file to an unknown device must be a structured failure")
	}
	if _, err := a.toolDeviceShortcuts(ctx, "u1", json.RawMessage(`{"device":"ghost","op":"list"}`)); err == nil {
		t.Fatal("device_shortcuts to an unknown device must be a structured failure")
	}
}

// TestDeviceLaunchPassThrough pins the envelope: the tool's arguments
// reach the node's launch capability with the shortcut intact, and the
// node's result JSON is the model-facing text (compact, as-is).
func TestDeviceLaunchPassThrough(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()

	var gotArgs json.RawMessage
	var gotCap string
	a.Node = deviceBridge(true, func(device, cap string, args json.RawMessage) (json.RawMessage, error) {
		gotCap = cap
		gotArgs = args
		return json.RawMessage(`{"pid":4242,"shortcut":"blender"}`), nil
	})

	out, err := a.toolDeviceLaunch(context.Background(), "u1", json.RawMessage(`{"device":"studio","shortcut":"blender","args":"C:\\proj.blend"}`))
	if err != nil {
		t.Fatal(err)
	}
	if gotCap != "launch" {
		t.Fatalf("cap = %q, want launch", gotCap)
	}
	var sent struct {
		Shortcut string `json:"shortcut"`
		Args     string `json:"args"`
	}
	if err := json.Unmarshal(gotArgs, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Shortcut != "blender" || sent.Args != `C:\proj.blend` {
		t.Fatalf("node args = %+v, want the shortcut + args intact", sent)
	}
	if !strings.Contains(out, "4242") || !strings.Contains(out, "blender") {
		t.Fatalf("result = %q, want the node's result data", out)
	}
}

// TestDeviceScreenJoinsTheTurn pins the capture path: the node's PNG is
// saved to the per-user .device-shots scratch root at capture time,
// joins the turn's image set (source "device", named for the device, the
// user-environment path set), and the result names that path so
// image_analyze can reach the pixels. The P20 persistence of a
// device-sourced capture is pinned separately
// (TestPersistTurnAttachmentsDeviceCapture).
func TestDeviceScreenJoinsTheTurn(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()

	png := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 1, 2, 3, 4}
	capture, _ := json.Marshal(map[string]any{
		"mime": "image/png", "w": 100, "h": 50,
		"b64": base64.StdEncoding.EncodeToString(png),
	})
	a.Node = deviceBridge(true, func(device, cap string, args json.RawMessage) (json.RawMessage, error) {
		if cap != "screen" {
			return nil, fmt.Errorf("unexpected cap %q", cap)
		}
		return capture, nil
	})

	// The turn's image set the way runTurn builds it (no uploads this
	// turn — a zero-image turn can still take a capture) + the
	// conversation key (the capture's scratch subdir is per-conversation).
	ctx := context.WithValue(context.Background(), ctxTurnImagesKey, newTurnImageSet(nil))
	ctx = context.WithValue(ctx, ctxConversationKey, "conv1")
	out, err := a.toolDeviceScreen(ctx, "u1", json.RawMessage(`{"device":"studio"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "saved to") || !strings.Contains(out, "studio") {
		t.Fatalf("result = %q, want the saved path + the device name", out)
	}
	images := turnImagesFromContext(ctx)
	if len(images) != 1 || images[0].Source != "device" || images[0].Name != "screenshot-studio" {
		t.Fatalf("turn set = %+v, want one device-sourced capture named screenshot-studio", images)
	}
	if len(images[0].Data) != len(png) {
		t.Fatalf("capture bytes = %d, want %d (the node's PNG intact)", len(images[0].Data), len(png))
	}
	if images[0].Path == "" || !strings.Contains(images[0].Path, filepath.Join(".device-shots", "conv1")) {
		t.Fatalf("capture Path = %q, want the per-conversation .device-shots path", images[0].Path)
	}
	if _, err := os.Stat(images[0].Path); err != nil {
		t.Fatalf("the capture must exist on disk at its reported path: %v", err)
	}
}

// TestDeviceScreenOutsideATurn pins the no-turn-context path: a capture
// that cannot join a turn (the executor reached outside a runTurn ctx)
// is a structured failure — the bytes are dropped, never persisted as
// an orphan.
func TestDeviceScreenOutsideATurn(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()

	capture, _ := json.Marshal(map[string]any{
		"mime": "image/png", "w": 1, "h": 1,
		"b64": base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G'}),
	})
	a.Node = deviceBridge(true, func(string, string, json.RawMessage) (json.RawMessage, error) {
		return capture, nil
	})

	if _, err := a.toolDeviceScreen(context.Background(), "u1", json.RawMessage(`{"device":"studio"}`)); err == nil {
		t.Fatal("a capture outside a turn must be a structured failure")
	}
}

// TestDeviceAppJobRegistration pins the job protocol's binding half
// (the server half — event → wake — is pinned by nodes.TestJobWake): a device_app result carrying {job} is
// bound to the RUNNING conversation, so the connector's job-done push
// wakes it. Best-effort by contract: no binder, no conversation in the
// ctx, or no {job} in the result — none of these fails the call, none
// panics, none binds.
func TestDeviceAppJobRegistration(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()

	var calls []struct{ handle, device, job, convID string }
	b := deviceBridge(true, func(string, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"job":"job-1"}`), nil
	})
	b.RegisterJob = func(ctx context.Context, handle, device, job, convID string) error {
		calls = append(calls, struct{ handle, device, job, convID string }{handle, device, job, convID})
		return nil
	}
	a.Node = b
	ctx := context.WithValue(context.Background(), ctxConversationKey, "conv-9")
	appArgs := json.RawMessage(`{"device":"studio","connector":"blender","capability":"render","args":{}}`)

	// In a turn: the (node, job) → conversation binding happens.
	if _, err := a.toolDeviceApp(ctx, "u1", appArgs); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].handle != "u1" || calls[0].device != "studio" ||
		calls[0].job != "job-1" || calls[0].convID != "conv-9" {
		t.Fatalf("bindings = %+v, want exactly the (u1, studio, job-1, conv-9) binding", calls)
	}

	// No conversation in the ctx (a stray executor call): no binding,
	// no failure.
	if _, err := a.toolDeviceApp(context.Background(), "u1", appArgs); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Fatalf("bindings = %+v, want the stray call unbound", calls)
	}

	// No {job} in the result: nothing to bind.
	a.Node.Call = func(ctx context.Context, handle, device, cap string, args json.RawMessage, timeout time.Duration) (json.RawMessage, error) {
		return json.RawMessage(`{"pid":4242}`), nil
	}
	if _, err := a.toolDeviceApp(ctx, "u1", appArgs); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Fatalf("bindings = %+v, want a job-less result unbound", calls)
	}

	// No binder installed (the pre-fix bridge shape): no panic, no failure.
	a.Node.RegisterJob = nil
	if _, err := a.toolDeviceApp(ctx, "u1", appArgs); err != nil {
		t.Fatal(err)
	}
}

// TestDevicePush pins the large-file push tool: the bridge's PushFile
// gets the tool's source/destination intact, the byte count is the
// model-facing result, and a nil PushFile (a server without the push
// wiring) is a structured failure, not a panic.
func TestDevicePush(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	ctx := context.Background()

	var got struct {
		handle, device, workspace, src, dst string
	}
	a.Node = deviceBridge(true, nil)
	a.Node.PushFile = func(_ context.Context, handle, device, workspace, srcPath, dstPath string) (int64, error) {
		if device != "studio" { // the server's ResolveDevice check
			return 0, fmt.Errorf("no device named %q (see the devices tool)", device)
		}
		got = struct {
			handle, device, workspace, src, dst string
		}{handle, device, workspace, srcPath, dstPath}
		return 394_000_000, nil
	}
	// No workspace: the data-dir mode is gone — a structured failure,
	// never a guess at a host path.
	if _, err := a.toolDevicePush(ctx, "u1", json.RawMessage(`{"device":"studio","source":"C:\\data\\build\\llama-server.exe","destination":"C:\\dest\\llama-server.exe"}`)); err == nil || !strings.Contains(err.Error(), "workspace is required") {
		t.Fatalf("workspace-less push: err = %v, want a workspace-required failure", err)
	}
	out, err := a.toolDevicePush(ctx, "u1", json.RawMessage(`{"device":"studio","workspace":"47a406a4a01f5fd71468f9bf","source":"sycl-bin-13637.zip","destination":"C:\\dest\\sycl-bin-13637.zip"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.handle != "u1" || got.device != "studio" || got.workspace != "47a406a4a01f5fd71468f9bf" || got.src != "sycl-bin-13637.zip" || got.dst != `C:\dest\sycl-bin-13637.zip` {
		t.Fatalf("PushFile args = %+v, want the workspace + relative source intact", got)
	}
	if !strings.Contains(out, "394000000") || !strings.Contains(out, "studio") {
		t.Fatalf("result = %q, want the byte count + device", out)
	}
	if _, err := a.toolDevicePush(ctx, "u1", json.RawMessage(`{"device":"ghost","source":"x","destination":"y"}`)); err == nil {
		t.Fatal("device_push to an unknown device must be a structured failure")
	}
	a.Node.PushFile = nil
	if _, err := a.toolDevicePush(ctx, "u1", json.RawMessage(`{"device":"studio","source":"x","destination":"y"}`)); err == nil {
		t.Fatal("device_push without PushFile wired must be a structured failure")
	}
}

// TestDevicePull mirrors TestDevicePush for the reverse direction.
func TestDevicePull(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	ctx := context.Background()

	var got struct {
		handle, device, workspace, src, dst string
	}
	a.Node = deviceBridge(true, nil)
	a.Node.PullFile = func(_ context.Context, handle, device, workspace, srcPath, dstPath string) (int64, error) {
		if device != "studio" {
			return 0, fmt.Errorf("no device named %q (see the devices tool)", device)
		}
		got = struct {
			handle, device, workspace, src, dst string
		}{handle, device, workspace, srcPath, dstPath}
		return 12345, nil
	}
	out, err := a.toolDevicePull(ctx, "u1", json.RawMessage(`{"device":"studio","workspace":"ws1","source":"x","destination":"log.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.handle != "u1" || got.device != "studio" || got.workspace != "ws1" || got.src != "x" || got.dst != "log.txt" {
		t.Fatalf("PullFile args = %+v, want the workspace + relative destination intact", got)
	}
	if !strings.Contains(out, "12345") || !strings.Contains(out, "studio") {
		t.Fatalf("result = %q, want the byte count + device", out)
	}
	if _, err := a.toolDevicePull(ctx, "u1", json.RawMessage(`{"device":"ghost","source":"x","destination":"y"}`)); err == nil {
		t.Fatal("device_pull to an unknown device must be a structured failure")
	}
	a.Node.PullFile = nil
	if _, err := a.toolDevicePull(ctx, "u1", json.RawMessage(`{"device":"studio","source":"x","destination":"y"}`)); err == nil {
		t.Fatal("device_pull without PullFile wired must be a structured failure")
	}
}

func TestDevicePullRequiresWorkspaceOrConversation(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.Node = deviceBridge(true, nil)
	a.Node.PullFile = func(_ context.Context, handle, device, workspace, srcPath, dstPath string) (int64, error) {
		return 1, nil
	}
	_, err := a.toolDevicePull(context.Background(), "u1", json.RawMessage(`{"device":"studio","source":"x","destination":"log.txt"}`))
	if err == nil {
		t.Fatal("device_pull without a workspace or conversation must fail")
	}
}

func TestDevicePullRejectsHostAbsoluteDestination(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.Node = deviceBridge(true, nil)
	a.Node.PullFile = func(_ context.Context, handle, device, workspace, srcPath, dstPath string) (int64, error) {
		return 1, nil
	}
	for _, dst := range []string{`C:\host\log.txt`, "/srv/log.txt"} {
		args := fmt.Sprintf(`{"device":"studio","workspace":"ws1","source":"x","destination":%q}`, dst)
		if _, err := a.toolDevicePull(context.Background(), "u1", json.RawMessage(args)); err == nil {
			t.Fatalf("device_pull accepted non-container absolute destination %q", dst)
		}
	}
}

func TestDevicePullDefaultsToCurrentWorkspace(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, us := newTestConversation(t, a, "u1")
	ws, err := us.CreateWorkspace("Pull WS", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetConversationWorkspace(convID, ws.ID); err != nil {
		t.Fatal(err)
	}
	var gotWorkspace, gotDst string
	a.Node = deviceBridge(true, nil)
	a.Node.PullFile = func(_ context.Context, handle, device, workspace, srcPath, dstPath string) (int64, error) {
		gotWorkspace, gotDst = workspace, dstPath
		return 1, nil
	}
	ctx := context.WithValue(context.Background(), ctxConversationKey, convID)
	_, err = a.toolDevicePull(ctx, "u1", json.RawMessage(`{"device":"studio","source":"x","destination":"nested/log.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	if gotWorkspace != ws.ID || gotDst != "nested/log.txt" {
		t.Fatalf("PullFile workspace/destination = %q/%q, want %q/nested/log.txt", gotWorkspace, gotDst, ws.ID)
	}
}

func TestDevicePullMapsContainerPath(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	_, us := newTestConversation(t, a, "u1")
	ws, err := us.CreateWorkspace("Pull WS", "", "")
	if err != nil {
		t.Fatal(err)
	}
	wireContainerBackend(t, a)
	var gotWorkspace, gotDst string
	a.Node = deviceBridge(true, nil)
	a.Node.PullFile = func(_ context.Context, handle, device, workspace, srcPath, dstPath string) (int64, error) {
		gotWorkspace, gotDst = workspace, dstPath
		return 1, nil
	}
	destination := cpath("/data/workspaces/" + ws.ID + "/nested/log.txt")
	args := fmt.Sprintf(`{"device":"studio","source":"x","destination":%q}`, destination)
	if _, err := a.toolDevicePull(context.Background(), "u1", json.RawMessage(args)); err != nil {
		t.Fatal(err)
	}
	wantDst := a.serverPathForUserPath("u1", destination)
	if gotWorkspace != "" || gotDst != wantDst {
		t.Fatalf("PullFile workspace/destination = %q/%q, want empty/%q", gotWorkspace, gotDst, wantDst)
	}
	outside := cpath("/data/scratch/log.txt")
	args = fmt.Sprintf(`{"device":"studio","source":"x","destination":%q}`, outside)
	if _, err := a.toolDevicePull(context.Background(), "u1", json.RawMessage(args)); err != nil {
		t.Fatal(err)
	}
	wantDst = a.serverPathForUserPath("u1", outside)
	if gotWorkspace != "" || gotDst != wantDst {
		t.Fatalf("PullFile workspace/destination = %q/%q, want empty/%q", gotWorkspace, gotDst, wantDst)
	}
}
