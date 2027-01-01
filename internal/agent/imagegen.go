package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// Image generation + editing via an image aux model (the aux-model
// surface's write side, sibling to the perception loop in
// imagetools.go). The aux is admin-configured (kinds
// "image-generation" / "image-edit", provider "openai" — the
// /v1/images/* surface, which local stable-diffusion.cpp servers also
// expose). The tools are registered unconditionally and OFFERED only
// while a matching aux is configured (the wireTools filter, the
// npCfg pattern); a stray call gets a structured "no model configured"
// result. Outputs are workspace files under generated/ joined to the
// turn as pointer-form turn images, so the turn-end tail pass writes
// their P20 rows and the UI renders them under the carrier tool row.
// This is a working-directory guard, not a sandbox: generation runs
// through the provider's HTTP API only.

const imageGenTimeout = 20 * time.Minute

var imageSizeRE = regexp.MustCompile(`^\d+x\d+$`)

// imageGenAux returns the first aux configured with the given image
// kind, read from LIVE config (an admin save applies next turn). The
// first configured aux wins — one generation surface, one edit
// surface.
func (a *Agent) imageGenAux(kind string) (config.AuxModel, bool) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	for _, x := range a.cfg.Aux {
		for _, k := range x.Kinds {
			if k == kind {
				return x, true
			}
		}
	}
	return config.AuxModel{}, false
}

// HasImageGenAux / HasImageEditAux report whether the live config has
// an aux for the matching tool (the wireTools offer gates).
func (a *Agent) HasImageGenAux() bool  { _, ok := a.imageGenAux("image-generation"); return ok }
func (a *Agent) HasImageEditAux() bool { _, ok := a.imageGenAux("image-edit"); return ok }

func registerImageGenerateTool(r *ToolRegistry, a *Agent) error {
	return r.Register(Tool{
		Name:        "image_generate",
		Description: "Generate one or more images from a text prompt with a configured image model. Returns the saved file path(s) in the conversation's workspace under generated/. The images are also attached to this turn, so you can describe them with image_analyze.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompt":        map[string]any{"type": "string", "description": "what to generate"},
				"size":          map[string]any{"type": "string", "description": "optional: WIDTHxHEIGHT, e.g. \"1024x1024\" (omit for the model's default)"},
				"n":             map[string]any{"type": "integer", "description": "optional: number of images (default 1, max 10)"},
				"output_format": map[string]any{"type": "string", "enum": []string{"png", "jpeg", "webp"}, "description": "optional: png, jpeg, or webp"},
				"seed":          map[string]any{"type": "integer", "description": "optional: reproducibility seed"},
			},
			"required": []string{"prompt"},
		},
		Execute: a.imageGenerate,
	})
}

func registerImageEditTool(r *ToolRegistry, a *Agent) error {
	return r.Register(Tool{
		Name:        "image_edit",
		Description: "Edit one or more reference images with an instruction (change, add, remove, recolor, restyle). Inputs are file paths resolved like image_analyze's path argument; inputs are never modified. Returns the saved file path(s) in the conversation's workspace under generated/.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompt":        map[string]any{"type": "string", "description": "what to change"},
				"image":         map[string]any{"type": "string", "description": "the primary reference image's file path"},
				"images":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "optional: additional reference image paths, in order"},
				"mask":          map[string]any{"type": "string", "description": "optional: mask image path (the primary image becomes the inpainting base)"},
				"size":          map[string]any{"type": "string", "description": "optional: WIDTHxHEIGHT (omit for the model's default)"},
				"n":             map[string]any{"type": "integer", "description": "optional: number of images (default 1, max 10)"},
				"output_format": map[string]any{"type": "string", "enum": []string{"png", "jpeg", "webp"}, "description": "optional: png, jpeg, or webp"},
			},
			"required": []string{"prompt", "image"},
		},
		Execute: a.imageEdit,
	})
}

type imageGenArgs struct {
	Prompt       string `json:"prompt"`
	Size         string `json:"size"`
	N            int    `json:"n"`
	OutputFormat string `json:"output_format"`
	Seed         *int   `json:"seed"`
}

type imageEditArgs struct {
	Prompt       string   `json:"prompt"`
	Image        string   `json:"image"`
	Images       []string `json:"images"`
	Mask         string   `json:"mask"`
	Size         string   `json:"size"`
	N            int      `json:"n"`
	OutputFormat string   `json:"output_format"`
}

// validateImageGenArgs applies the shared prompt/size/n/format rules.
// Failures are structured results (a result, never a turn error).
func validateImageGenArgs(prompt, size string, n int, format string) (string, bool) {
	if strings.TrimSpace(prompt) == "" {
		return "image generation needs a prompt.", false
	}
	if size != "" && !imageSizeRE.MatchString(size) {
		return fmt.Sprintf("size %q must be WIDTHxHEIGHT, e.g. \"1024x1024\".", size), false
	}
	if n < 0 || n > 10 {
		return "n must be between 1 and 10.", false
	}
	switch format {
	case "", "png", "jpeg", "webp":
	default:
		return fmt.Sprintf("output_format %q must be png, jpeg, or webp.", format), false
	}
	return "", true
}

func (a *Agent) imageGenerate(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var g imageGenArgs
	if err := json.Unmarshal(args, &g); err != nil {
		return "", fmt.Errorf("image_generate arguments: %v — pass {\"prompt\": \"...\"}", err)
	}
	if msg, ok := validateImageGenArgs(g.Prompt, g.Size, g.N, g.OutputFormat); !ok {
		return msg, nil
	}
	aux, ok := a.imageGenAux("image-generation")
	if !ok {
		return "no image generation model is configured right now — the image cannot be generated.", nil
	}
	paths, err := a.runImageGeneration(ctx, handle, aux, provider.ImageGenRequest{
		Prompt: g.Prompt, Size: g.Size, N: g.N, OutputFormat: g.OutputFormat, Seed: g.Seed,
	})
	if err != nil {
		return "", err
	}
	return a.imageGenResultText(aux, paths, g.Size), nil
}

func (a *Agent) imageEdit(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var e imageEditArgs
	if err := json.Unmarshal(args, &e); err != nil {
		return "", fmt.Errorf("image_edit arguments: %v — pass {\"prompt\": \"...\", \"image\": \"<file path>\"}", err)
	}
	if msg, ok := validateImageGenArgs(e.Prompt, e.Size, e.N, e.OutputFormat); !ok {
		return msg, nil
	}
	aux, ok := a.imageGenAux("image-edit")
	if !ok {
		return "no image editing model is configured right now — the image cannot be edited.", nil
	}
	paths := []string{e.Image}
	paths = append(paths, e.Images...)
	var imgs [][]byte
	downscaled := false
	primaryW, primaryH := 0, 0
	for i, p := range paths {
		img, reason := a.resolveTurnImage(ctx, handle, p)
		if reason != "" {
			return reason, nil
		}
		data := img.Data
		if w, h, ok := imageDims(data); ok && (w > maxEditSide || h > maxEditSide) {
			data = downscaleImage(data, maxEditSide, maxEditSide)
			downscaled = true
		}
		if i == 0 {
			if w, h, ok := imageDims(data); ok {
				primaryW, primaryH = w, h
			}
		}
		imgs = append(imgs, data)
	}
	effSize, clamped := clampEditSize(e.Size)
	req := provider.ImageGenRequest{
		Prompt: e.Prompt, Size: effSize, N: e.N, OutputFormat: e.OutputFormat, Images: imgs,
	}
	if strings.TrimSpace(e.Mask) != "" {
		mask, reason := a.resolveTurnImage(ctx, handle, e.Mask)
		if reason != "" {
			return reason, nil
		}
		mdata := mask.Data
		if primaryW > 0 && primaryH > 0 {
			// The mask must align with the primary image as sent, so it
			// is downscaled to the primary's post-cap dimensions.
			if w, h, ok := imageDims(mdata); ok && (w != primaryW || h != primaryH) {
				mdata = downscaleImage(mdata, primaryW, primaryH)
			}
		}
		req.Mask = mdata
	}
	out, err := a.runImageGeneration(ctx, handle, aux, req)
	if err != nil {
		return "", err
	}
	note := ""
	if downscaled {
		note += " (inputs downscaled to ≤2048px on the longest side)"
	}
	if clamped {
		note += fmt.Sprintf(" (output size clamped from %s to %s)", e.Size, effSize)
	}
	return a.imageGenResultText(aux, out, effSize) + note, nil
}

func (a *Agent) imageGenResultText(aux config.AuxModel, paths []string, size string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Generated %d image(s) with %s", len(paths), aux.ModelID)
	if aux.License != "" {
		fmt.Fprintf(&b, " (%s)", aux.License)
	}
	if size != "" {
		fmt.Fprintf(&b, " at %s", size)
	}
	b.WriteString(" and saved to:\n")
	for _, p := range paths {
		b.WriteString("- " + p + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// runImageGeneration resolves the active workspace, runs the provider
// call under the aux's own pool with a generous timeout, and writes
// one file per returned image under generated/. Failures are errors
// (the executeToolCall contract surfaces them as tool errors).
func (a *Agent) runImageGeneration(ctx context.Context, handle string, aux config.AuxModel, req provider.ImageGenRequest) ([]string, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	convID := conversationFromContext(ctx)
	var conv *store.Conversation
	if convID != "" {
		var cerr error
		conv, cerr = us.GetConversation(convID)
		if cerr != nil {
			return nil, fmt.Errorf("could not load the conversation: %w", cerr)
		}
	}
	wsID := ""
	if conv != nil {
		wsID = ActiveWorkspaceID(us, conv.WorkspaceID)
	}
	if wsID == "" {
		return nil, fmt.Errorf("no active workspace — attach a workspace to this conversation and retry")
	}
	ws, err := us.GetWorkspace(wsID)
	if err != nil {
		return nil, fmt.Errorf("active workspace is unavailable: %w", err)
	}
	p, err := provider.New(aux.Provider, aux.BaseURL, aux.APIKey)
	if err != nil {
		return nil, fmt.Errorf("building the image provider: %w", err)
	}
	gen, ok := p.(provider.ImageGenerator)
	if !ok {
		return nil, fmt.Errorf("provider %q cannot generate images", aux.Provider)
	}
	var result *provider.ImageGenResult
	genCtx, cancel := context.WithTimeout(ctx, imageGenTimeout)
	defer cancel()
	if err := a.auxRun(genCtx, handle, aux, func(jobCtx context.Context) error {
		res, gerr := gen.GenerateImage(jobCtx, aux.ModelID, req)
		if gerr != nil {
			return gerr
		}
		if res == nil || len(res.Images) == 0 {
			return fmt.Errorf("the image model returned no images")
		}
		result = res
		return nil
	}); err != nil {
		return nil, fmt.Errorf("the image model call failed: %w", err)
	}
	return a.writeGeneratedImages(ctx, handle, ws, result)
}

// writeGeneratedImages saves each image under the workspace's
// generated/ directory (one file per image), records its P12
// metadata row (best-effort, like the edit_file metadata pass), and
// joins it to the turn as a pointer-form image so the turn-end pass
// writes its P20 row. Returns the user-environment paths.
func (a *Agent) writeGeneratedImages(ctx context.Context, handle string, ws *store.Workspace, result *provider.ImageGenResult) ([]string, error) {
	dir := filepath.Join(ws.FolderPath, "generated")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating generated/: %w", err)
	}
	stamp := time.Now().UTC().UnixNano()
	ext := imageExt(result.MimeType)
	us, _ := a.userStore(handle)
	var paths []string
	for i, data := range result.Images {
		name := fmt.Sprintf("gen-%d-%d.%s", stamp, i+1, ext)
		serverPath := filepath.Join(dir, name)
		if err := os.WriteFile(serverPath, data, 0o644); err != nil {
			return nil, fmt.Errorf("writing generated image: %w", err)
		}
		if us != nil {
			sum := sha256.Sum256(data)
			_ = us.UpsertWorkspaceFile(ws.ID, name, "generated/"+name, int64(len(data)), hex.EncodeToString(sum[:]), "agent", ClassifyFileType(name).RowKind(), nowUTC())
		}
		userPath := a.userPathForServerPath(handle, serverPath)
		_, _ = addTurnImage(ctx, TurnImage{Name: name, MimeType: result.MimeType, Path: userPath})
		paths = append(paths, userPath)
	}
	return paths, nil
}
