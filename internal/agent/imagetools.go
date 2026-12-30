// Image perception via the vision aux model (the aux-model perception loop,
// stage 1: chat attachments, the image-path standard).
//
// Chat images are EXPLICIT WORKSPACE UPLOADS: the web UI uploads each
// picked image to the conversation's active workspace's attachments/ dir
// BEFORE the message can be sent (the upload response is the name
// authority), and the message body carries the resulting file PATHS, not
// bytes. The paths ride the turn request as pointer TurnImages (Path set,
// Data empty); the transcript marker names them, and image_analyze /
// image_regions take the same path as their addressing argument. The bytes
// are read on demand, at perception time (resolveTurnImage) — from the
// file, always: the path names the file's current state. The persistent
// artifacts: the POINTER P20 row (the file is a workspace file — see
// attachments.go), the model-facing marker line in the stored user row,
// and the description text the vision model produces, which rides back on
// the tool result's P7 row like any other tool result (the P3/P7 model is
// unchanged).
//
// The unadvertised BASE64 message form survives as a fallback for older
// clients: the server lands its bytes through the same workspace path at
// build time and normalizes them to the same pointer form, so the agent
// (and the marker composition) sees one shape. Mid-turn CAPTURES keep
// riding their bytes (TurnImage Data) for the turn's perception, and the
// capture's result text names its file path for the perception tools:
// device_screen saves the file to the per-user .device-shots scratch
// root at capture time (its P20 row is a row-only pointer at turn end);
// a browser screenshot's scratch file is saved the same way, its P20 row
// the byte-copy form.
//
// The image_analyze tool is registered unconditionally like the other
// tools, but wireTools OFFERS it only while the live config has a
// vision-capable aux model (the npCfg pattern: an admin save applies from
// the next turn, no restart). A stray call that still lands (the model
// imitating it from its own history after an admin removed the aux) gets a
// structured "no vision model" result, not a crash.
//
// Execution: a perception request is the same unit of work in the
// scheduler's per-model pools (the aux pool-slots decision) — it submits to
// the aux's pool id. ONE exception: when the aux EXACTLY matches the
// conversation's active model, that pool is the one the turn itself holds a
// slot in, and on a 1-slot pool the perception would queue behind the
// turn's own held slot forever (a self-deadlock). In that case the
// perception runs INLINE in the turn: the turn's slot already accounts
// this user's work against the pool's budget, so running inside it is the
// liveness-preserving reading of the shared bound.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/provider"
)

// TurnImage is one image attached to the user's current message, for the
// duration of the turn (the turn image set — the ctx-carried mutable set
// the perception tools resolve against). Two shapes: the POINTER form
// (a chat upload under the image-path standard: Path set, Data empty —
// the file is in the workspace, the bytes are read on demand) and the
// BYTES form (a mid-turn capture, or a legacy row: Data set — the bytes
// are the image). Path (user-environment spelling) is the ADDRESSING
// argument of the perception tools and the marker's reference; Name +
// MimeType ride the result text, the UI's optimistic render, and the
// stored row. Source/Node mark the P20 row's provenance: the user's
// uploads are the default (""); a device_screen capture is "device" (the
// P20 row's source upload|device — the capturing device's name rides in
// Name, "screenshot-<device>").
type TurnImage struct {
	Name     string
	MimeType string
	Data     []byte
	Path     string // user-environment spelling ("" for a bytes-only legacy image)
	Source   string // "" = upload | "device"
	Node     int    // capturing device ordinal (the P20 row's v1 value: 0)
	// CarrierMsgID: the assistant carrier row that GENERATED this capture
	// (mid-turn captures only — a user upload is 0, its P20 row rides the
	// turn's user row). runTurn puts the current round's carrier row id in
	// the ctx (ctxCarrierMsgIDKey) before the round's calls run, and
	// addTurnImage stamps it: the turn-end tail pass then writes the
	// capture's P20 row under that row (the storage attribution — the UI
	// renders the capture under the generating round's tool rows, not the
	// user's bubble).
	CarrierMsgID int64
}

// turnImageSet is one turn's image set: the user's attachments at turn
// start + mid-turn additions (a device_screen capture). It is a MUTABLE
// reference under a mutex (the turn's ctx carries the pointer; tool
// executors read snapshots, so a capture added mid-turn is visible to a
// later image_analyze in the same turn — the design's "raw images into
// the conversation" path).
type turnImageSet struct {
	mu   sync.Mutex
	imgs []TurnImage
}

// newTurnImageSet builds the set from the turn-start attachments.
func newTurnImageSet(imgs []TurnImage) *turnImageSet {
	return &turnImageSet{imgs: append([]TurnImage(nil), imgs...)}
}

// list returns a snapshot of the set (safe to hold).
func (s *turnImageSet) list() []TurnImage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]TurnImage(nil), s.imgs...)
}

// add appends one image and returns its 1-based position in the set (the
// PERSISTENCE ordinal — the turn-end pass names its P20 row/file by it;
// the perception tools address images by PATH, not by this number).
func (s *turnImageSet) add(img TurnImage) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.imgs = append(s.imgs, img)
	return len(s.imgs)
}

// ctxTurnImagesKey carries the turn's image set to the tool executors
// (harness plumbing, the ctxConversationKey pattern — memorytools.go).
type ctxTurnImagesKeyT struct{}

var ctxTurnImagesKey = ctxTurnImagesKeyT{}

// ctxCarrierMsgIDKey carries the CURRENT round's assistant carrier row id
// (runTurn sets it after the carrier is persisted, before the round's
// calls execute). addTurnImage stamps it onto a mid-turn capture
// (TurnImage.CarrierMsgID) so the turn-end tail pass writes the capture's
// P20 row under the round that generated it (the storage attribution).
type ctxCarrierMsgIDKeyT struct{}

var ctxCarrierMsgIDKey = ctxCarrierMsgIDKeyT{}

// turnImageSetFromContext returns the turn's image set (nil = none). It
// unwraps the legacy raw-slice ctx value too (test fixtures + any
// pre-set ctx): a slice is read-only (addTurnImage reports false on it).
func turnImageSetFromContext(ctx context.Context) *turnImageSet {
	switch v := ctx.Value(ctxTurnImagesKey).(type) {
	case *turnImageSet:
		return v
	case []TurnImage:
		return &turnImageSet{imgs: v}
	default:
		return nil
	}
}

// addTurnImage registers a mid-turn image (a device_screen capture, a
// browser screenshot) in the turn's image set and returns its 1-based
// position (the persistence ordinal — the perception tools resolve by
// PATH, which the capture's result text names). ok=false when this ctx
// has no turn image set (not running inside a turn). A mid-turn capture
// stamps the round's carrier row from the ctx (TurnImage.CarrierMsgID —
// the P20 row's attribution target at turn end; an explicit CarrierMsgID
// set by the caller wins, a missing ctx value leaves it 0 = the
// user-row fallback).
func addTurnImage(ctx context.Context, img TurnImage) (int, bool) {
	s := turnImageSetFromContext(ctx)
	if s == nil {
		return 0, false
	}
	if img.CarrierMsgID == 0 {
		if v, ok := ctx.Value(ctxCarrierMsgIDKey).(int64); ok && v > 0 {
			img.CarrierMsgID = v
		}
	}
	return s.add(img), true
}

// turnImagesFromContext returns the turn's attached images (nil = none).
func turnImagesFromContext(ctx context.Context) []TurnImage {
	s := turnImageSetFromContext(ctx)
	if s == nil {
		return nil
	}
	return s.list()
}

// attachedImagesMarker is the transcript text of a turn's attached images
// (the BYTES are never persisted — the perception tool result is the
// record): the whole user row when the message is image-only, a line under
// the user's text when text and images ride together. Each image is named
// by its PATH when it has one (the image-path standard: the model passes
// it straight back to image_analyze / image_regions), falling back to the
// file name (a bytes-only legacy row): "(1 image: <path>)" /
// "(N images: <p1>, <p2>, <p3>)". The web UI's optimistic bubble composes
// the SAME string (the attachedMarker mirror in web/static/index.html —
// from the upload responses, which carry the same paths).
func attachedImagesMarker(images []TurnImage) string {
	if len(images) == 1 {
		return "(1 image: " + attachmentRef(images[0]) + ")"
	}
	refs := make([]string, len(images))
	for i, im := range images {
		refs[i] = attachmentRef(im)
	}
	return fmt.Sprintf("(%d images: %s)", len(images), strings.Join(refs, ", "))
}

// attachmentRef is one image's marker/listing reference: its path (the
// addressable form), else its name.
func attachmentRef(im TurnImage) string {
	if im.Path != "" {
		return im.Path
	}
	return im.Name
}

// visionAux returns the first aux model configured to perceive images,
// read from LIVE config (the npCfg pattern: an admin save applies from the
// next turn, no restart). The first configured vision aux wins — the model
// sees one perception surface (v1).
func (a *Agent) visionAux() (config.AuxModel, bool) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	for _, x := range a.cfg.Aux {
		for _, k := range x.Kinds {
			if k == "vision" {
				return x, true
			}
		}
	}
	return config.AuxModel{}, false
}

// HasVisionAux reports whether the live config has a vision-capable aux
// model. The /api/models "vision" flag (and with it the web UI's attachment
// controls) renders from it, and wireTools offers image_analyze while it is
// true.
func (a *Agent) HasVisionAux() bool {
	_, ok := a.visionAux()
	return ok
}

// perceptionSystemPrompt is the vision aux's job: turn one image into the
// complete text record the assistant model will have of it.
const perceptionSystemPrompt = `You are the perception model behind Bevin, a personal assistant. Describe this image in precise, factual detail: the main subjects and what they are doing, ALL visible text (transcribe it verbatim, in its original language), UI elements with their values and states, and layout where it matters. Do not speculate about anything that is not visible. Your description is shown to the assistant model as the only record of this image, so make it complete enough to answer questions about the image without seeing it.`

// registerImageAnalyzeTool wires the image_analyze tool into the registry
// (called from New; the per-turn offer is the wireTools filter).
func registerImageAnalyzeTool(r *ToolRegistry, a *Agent) error {
	return r.Register(Tool{
		Name:        "image_analyze",
		Description: "Analyze an image by file path: a vision model reads the file, and the text description it returns is your complete record of what the image shows. Call it without a path to list this turn's images.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "the image's file path in the user environment (the user's attachments are named in the message's image marker; a capture's result names its own file); omit to list this turn's images",
				},
				"focus": map[string]any{
					"type":        "string",
					"description": "optional: what to pay special attention to (e.g. 'the error message text')",
				},
			},
		},
		Execute: a.imageAnalyze,
	})
}

// imageAnalyzeArgs is one image_analyze call's arguments (the model's JSON).
type imageAnalyzeArgs struct {
	Path  string `json:"path"`
	Focus string `json:"focus"`
}

// imageAnalyze runs one perception request: it resolves the path argument
// to an image (the turn's set first — an attachment or capture this turn
// already carries — then the user environment's file) and sends it to the
// vision aux model, returning the model's description as the tool result
// (the P7 row). A call WITHOUT a path is a structured listing of the
// turn's images (each named by the reference the marker uses). Every
// failure mode is a result for the model, never a turn error (the
// executeToolCall contract).
func (a *Agent) imageAnalyze(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ia imageAnalyzeArgs
	if err := json.Unmarshal(args, &ia); err != nil {
		return "", fmt.Errorf("image_analyze arguments: %v — pass {\"path\": \"<file path>\", \"focus\": \"<optional>\"}", err)
	}
	if strings.TrimSpace(ia.Path) == "" {
		return imageListing(ctx), nil
	}
	img, reason := a.resolveTurnImage(ctx, handle, ia.Path)
	if reason != "" {
		return reason, nil
	}
	aux, ok := a.visionAux()
	if !ok {
		return "no vision model is configured right now — the image cannot be analyzed.", nil
	}
	// Pool choice: see perceptionRun (the self-deadlock case runs inline).
	desc, err := a.perceptionRun(ctx, handle, aux, func(ctx context.Context) (string, error) {
		return a.perceiveImage(ctx, aux, img, ia.Focus)
	})
	if err != nil {
		return "", fmt.Errorf("the vision model call failed: %v", err)
	}
	desc = strings.TrimSpace(desc)
	if desc == "" {
		return "", fmt.Errorf("the vision model returned an empty description")
	}
	label := img.Name
	if label == "" {
		label = img.Path
	}
	return fmt.Sprintf("Description of %s:\n\n%s", label, desc), nil
}

// imageListing is the no-path call's structured result: the turn's
// images, each named by the reference the marker uses (the path when it
// has one, the file name otherwise) — the model picks one and calls back
// with it. An empty set keeps the text-only line (a wake turn, a
// text-only message).
func imageListing(ctx context.Context) string {
	images := turnImagesFromContext(ctx)
	if len(images) == 0 {
		return "no images are attached to this message (text only)."
	}
	var b strings.Builder
	b.WriteString("images attached to this message — pass one of these in the path argument:\n")
	for _, im := range images {
		fmt.Fprintf(&b, "- %s\n", attachmentRef(im))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// resolveTurnImage resolves a path argument to the image it names: a
// turn-set entry first (a chat upload or a capture this turn already
// carries — a pointer entry's bytes are read from the file, a bytes
// entry's are used as-is), then the user environment's file (a fresh
// read — the path names the file's CURRENT state). A file outside the
// turn's set joins the set (addTurnImage — a mid-turn addition, so the
// turn-end tail persists it with the other captures). reason names the
// failure for the model (a result, never a turn error).
func (a *Agent) resolveTurnImage(ctx context.Context, handle, p string) (TurnImage, string) {
	for _, im := range turnImagesFromContext(ctx) {
		if im.Path != "" && sameUserPath(im.Path, p) {
			if len(im.Data) == 0 {
				data, mime, reason := a.ReadImageFile(handle, im.Path)
				if reason != "" {
					return TurnImage{}, reason
				}
				im.Data, im.MimeType = data, mime
			}
			return im, ""
		}
	}
	data, mime, reason := a.ReadImageFile(handle, p)
	if reason != "" {
		return TurnImage{}, reason
	}
	img := TurnImage{Name: path.Base(filepath.ToSlash(p)), MimeType: mime, Data: data, Path: p}
	_, _ = addTurnImage(ctx, img) // no set (a bare ctx) is fine — resolved either way
	return img, ""
}

// sameUserPath compares two user-environment paths (the model may
// re-spell the marker's path — backslashes vs slashes, a drive-letter
// case flip on windows): both sides normalized to slash form, compared
// case-insensitively on windows (the filesystem does not distinguish).
func sameUserPath(x, y string) bool {
	x = strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(x), `\`, "/"), "/")
	y = strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(y), `\`, "/"), "/")
	if x == "" || y == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(x, y)
	}
	return x == y
}

// ReadImageFile reads a user-environment image file and reports its mime
// (the content is the authority — SniffImageMime): stat (missing or a
// directory is a reason), read, sniff. The server-side path is the
// user-environment path mapped through the container's data dir (a
// platform without the mapping reads where the path points). The
// perception tools' disk read and the server's path-form message
// validation share it (the content check is one point).
func (a *Agent) ReadImageFile(handle, p string) (data []byte, mime string, reason string) {
	serverPath := a.serverPathForUserPath(handle, p)
	if fi, err := os.Stat(serverPath); err != nil || fi.IsDir() {
		return nil, "", p + " does not exist in the user environment (file not found)."
	}
	data, err := os.ReadFile(serverPath)
	if err != nil {
		return nil, "", p + " could not be read: " + err.Error()
	}
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	m := SniffImageMime(path.Base(serverPath), head)
	if m == "" {
		return nil, "", p + " is not an image file."
	}
	return data, m, ""
}

// SniffImageMime reports the image mime of a file's head: the sniffed
// type when the content sniffs as an image, else the extension's type for
// the two image formats with no magic bytes (svg, ico — XML and a legacy
// container the sniffer does not cover), else "" (not an image). The
// content is the authority (a .png of text is not an image); the
// extension is the fallback only where the sniffer is blind. The chat
// upload, the base64 message fallback, and the perception tools' disk
// read share it: what goes in must come back out.
func SniffImageMime(name string, head []byte) string {
	m := http.DetectContentType(head)
	if strings.HasPrefix(m, "image/") {
		return m
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".svg":
		return "image/svg+xml"
	case ".ico":
		return "image/x-icon"
	}
	return ""
}

// perceiveImage sends one image to the vision aux model — a plain
// non-streaming Chat call with the perception system prompt + the image —
// and returns the model's description. The aux's profile is not consumed
// here (v1: perception is a plain description call — no tools, no
// reasoning-effort).
func (a *Agent) perceiveImage(ctx context.Context, aux config.AuxModel, img TurnImage, focus string) (string, error) {
	p, err := provider.New(aux.Provider, aux.BaseURL, aux.APIKey)
	if err != nil {
		return "", fmt.Errorf("building the vision provider: %w", err)
	}
	system := perceptionSystemPrompt
	if f := strings.TrimSpace(focus); f != "" {
		system += "\n\nThe assistant is especially interested in: " + f
	}
	req := provider.ChatRequest{
		System: []provider.ContentPart{{Text: system}},
		Messages: []provider.Message{{
			Role:  provider.RoleUser,
			Parts: []provider.ContentPart{{Text: "Analyze this image."}, {Media: &provider.Media{Kind: provider.MediaImage, MimeType: img.MimeType, Data: img.Data}}},
		}},
	}
	res, err := p.Chat(ctx, aux.ModelID, req)
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

// perceptionRun runs one perception request (image_analyze's description
// pass or image_regions' box pass) under the aux pool's scheduling —
// see auxRun for the pool choice.
func (a *Agent) perceptionRun(ctx context.Context, handle string, aux config.AuxModel, run func(ctx context.Context) (string, error)) (string, error) {
	var desc string
	err := a.auxRun(ctx, handle, aux, func(jobCtx context.Context) error {
		var runErr error
		desc, runErr = run(jobCtx)
		return runErr
	})
	return desc, err
}

// auxRun runs one aux-model call under the aux's own pool scheduling —
// the pool choice is the file header's rule: submit to the aux's pool
// id, EXCEPT the self-deadlock case (the aux exactly matches the
// conversation's active model and that pool has 1 slot: the turn holds
// the pool's only slot, so the call runs inline in the turn instead).
// Each aux keeps its own pool (AssignAuxPoolIDs); generation never
// shares a perception aux's pool.
func (a *Agent) auxRun(ctx context.Context, handle string, aux config.AuxModel, run func(ctx context.Context) error) error {
	convID := conversationFromContext(ctx)
	inline := convID == ""
	if !inline {
		us, uerr := a.userStore(handle)
		if uerr != nil {
			inline = true
		} else if conv, cerr := us.GetConversation(convID); cerr != nil {
			inline = true
		} else if aux.PoolID == conv.ActiveModelID && a.modelSlots(aux.PoolID) == 1 {
			inline = true // the turn holds the pool's only slot (see above)
		} else {
			return a.sched.Submit(ctx, JobInfo{Handle: handle, ConvID: convID, ModelID: aux.PoolID}, run)
		}
	}
	if inline {
		return run(ctx)
	}
	return nil
}
