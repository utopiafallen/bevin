package agent

// image_regions: bounding boxes for named regions of a turn image (the
// aux-model perception loop, stage 2: the crop pipeline's coordinate
// source — screenshot -> image_regions -> crop).
//
// A SEPARATE tool, not a regions param on image_analyze (the 2026-12-09
// decision): multi-param tools are where models fumble param passing, and
// web_browser is the standing exception to that grain. Offered only while
// visionOn (a pure vision tool — the same live-config gate as
// image_analyze), and turn-scoped exactly like it: the image must ride the
// CURRENT message. Browser screenshots join mid-turn via addTurnImage, so
// the natural workflow (screenshot -> image_regions in one turn) works; a
// cross-turn attempt gets the clear no-images refusal.
//
// The perception call gains a REGIONS-MODE prompt (the base
// perceptionSystemPrompt is untouched — additive only): a dimension line
// + an explicit box contract + the containment framing, all prompt-level.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"strings"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/provider"
)

// registerImageRegionsTool wires the image_regions tool into the registry
// (called from New; the per-turn offer is the wireTools filter — the
// visionOn gate, same as image_analyze).
func registerImageRegionsTool(r *ToolRegistry, a *Agent) error {
	return r.Register(Tool{
		Name:        "image_regions",
		Description: `Box named regions of an image attached to the user's current message: a vision model returns one line per region, "REGION LABEL: {"x": <int>, "y": <int>, "width": <int>, "height": <int>}" — integer pixels of the FILE itself, (0,0) top-left (no coordinate translation needed for a same-capture crop) — plus a brief description. image = the attachment number (1 = the first), regions = what to box.`,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"image": map[string]any{
					"type":        "integer",
					"description": "which attachment to box (1 = the first attached image); default 1",
				},
				"regions": map[string]any{
					"type":        "string",
					"description": "what to box — one name per region, e.g. 'the main product image' or 'the price; the measurement table'",
				},
			},
			"required": []string{"regions"},
		},
		Execute: a.imageRegions,
	})
}

// imageRegionsArgs is one image_regions call's arguments (the model's JSON).
type imageRegionsArgs struct {
	Image   *int   `json:"image"`
	Regions string `json:"regions"`
}

// imageRegions runs one regions-mode perception request. Every failure
// mode is a result for the model, never a turn error (the
// executeToolCall contract, same as image_analyze).
func (a *Agent) imageRegions(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ir imageRegionsArgs
	if err := json.Unmarshal(args, &ir); err != nil {
		return "", fmt.Errorf("image_regions arguments: %v — pass {\"image\": <attachment number>, \"regions\": \"<what to box>\"}", err)
	}
	if strings.TrimSpace(ir.Regions) == "" {
		return "image_regions needs a regions argument — what to box (e.g. 'the main product image').", nil
	}
	images := turnImagesFromContext(ctx)
	if len(images) == 0 {
		return "no images are attached to this message (text only).", nil
	}
	n := 1
	if ir.Image != nil {
		n = *ir.Image
	}
	if n < 1 || n > len(images) {
		return fmt.Sprintf("attachment %d does not exist — this message has %d image(s). Use one of 1..%d.", n, len(images), len(images)), nil
	}
	img := images[n-1]
	aux, ok := a.visionAux()
	if !ok {
		return "no vision model is configured right now — the image cannot be analyzed.", nil
	}
	desc, err := a.perceptionRun(ctx, handle, aux, func(ctx context.Context) (string, error) {
		return a.perceiveRegions(ctx, aux, img, ir.Regions)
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
		label = "the attached image"
	}
	return fmt.Sprintf("Regions of %s:\n\n%s", label, desc), nil
}

// regionsPerceptionPrompt is the regions-mode perception job. The three
// pieces the 2026-12-09 real-capture test (the CAMTOP screenshot) proved
// load-bearing:
//
//   - the dimension line — the model never sees the file's true size
//     (the bytes ride the wire with no size metadata), so a box in guessed
//     units is useless for the crop;
//   - the box contract — the unlabeled "[x, y, w, h]" array the model
//     emits by default is unusable (which region is which?); one labeled
//     line per region, a single JSON object, integer file pixels, (0,0)
//     top-left;
//   - the containment framing — a plain box UNDER-covers (content touched
//     the box top and right edges) and a fixed percentage pad OVER-covers
//     (page chrome stretched the box); "fully contain with margin" is the
//     property that is robust across vision models (exact edges are not).
func regionsPerceptionPrompt(img TurnImage, regions string) string {
	var b strings.Builder
	b.WriteString("You are the perception model behind Bevin, a personal assistant. The assistant needs bounding boxes for specific regions of this image.")
	if w, h, ok := imageSize(img.Data); ok {
		fmt.Fprintf(&b, " This image is exactly %d x %d pixels.", w, h)
	}
	b.WriteString(" For each requested region, output ONE line in this exact form:\n\nREGION LABEL: {\"x\": <int>, \"y\": <int>, \"width\": <int>, \"height\": <int>}\n\n- the region label is the region's name, in ALL CAPS\n- the box is a SINGLE JSON object with integer fields x, y, width, height — the region's bounding box in image pixels, (0,0) at the TOP-LEFT corner\n- the box must FULLY CONTAIN the region with margin: over-estimating is acceptable, under-estimating is not\n\nAfter the region lines, add a brief description of the image (what the regions show, and what else is visible).\n\nThe requested regions: " + regions)
	return b.String()
}

// imageSize is the header-only dimensions of the image bytes
// (image.DecodeConfig — no pixel decode). ok=false for an unsupported
// format (e.g. a webp without a registered decoder): the prompt omits the
// dimension line and the model guesses (a fallback, not a failure). The
// blank imports register the decoders AT THIS CONSUMER — the dimension
// line's coverage must not depend on the rest of the binary importing
// them.
func imageSize(data []byte) (int, int, bool) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

// perceiveRegions sends one image to the vision aux model in REGIONS
// MODE: the regions-mode system prompt + the image, one pass. v1: no
// harness-side JSON validation — the assistant model reads the lines and
// retries with a sharper prompt when one is malformed (the v2 candidate
// is a harness parse + box-parse-failed report).
func (a *Agent) perceiveRegions(ctx context.Context, aux config.AuxModel, img TurnImage, regions string) (string, error) {
	p, err := provider.New(aux.Provider, aux.BaseURL, aux.APIKey)
	if err != nil {
		return "", fmt.Errorf("building the vision provider: %w", err)
	}
	req := provider.ChatRequest{
		System: []provider.ContentPart{{Text: regionsPerceptionPrompt(img, regions)}},
		Messages: []provider.Message{{
			Role:  provider.RoleUser,
			Parts: []provider.ContentPart{{Text: "Box the requested regions of this image."}, {Media: &provider.Media{Kind: provider.MediaImage, MimeType: img.MimeType, Data: img.Data}}},
		}},
	}
	res, err := p.Chat(ctx, aux.ModelID, req)
	if err != nil {
		return "", err
	}
	return res.Text, nil
}
