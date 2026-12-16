package agent

// image_regions: bounding boxes for named regions of a turn image (the
// aux-model perception loop, stage 2: the crop pipeline's coordinate
// source — screenshot -> image_regions -> crop).
//
// A SEPARATE tool, not a regions param on image_analyze (the 2026-12-09
// decision): multi-param tools are where models fumble param passing, and
// web_browser is the standing exception to that grain. Offered only while
// visionOn (a pure vision tool — the same live-config gate as
// image_analyze), and turn-scoped exactly like it: the image resolves
// against the turn's image set + the user environment (the image-path
// standard — a path argument, the same resolver as image_analyze).
// Browser screenshots join mid-turn via addTurnImage (their result text
// names the file), so the natural workflow (screenshot -> image_regions
// in one turn) works; a no-path call on an empty set gets the clear
// no-images refusal.
//
// The perception call gains a REGIONS-MODE prompt (the base
// perceptionSystemPrompt is untouched — additive only): a dimension line
// + an explicit box contract + the containment framing, plus a harness-
// side parse of the output (parseRegionLines — canonical lines, PARSE
// FAILED reports, bounds notes: the v2 the 2026-12-10 field run
// motivated).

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
		Description: `Box named regions of an image by file path: a vision model returns one line per region — the name in ALL CAPS + a JSON box {"x": <int>, "y": <int>, "width": <int>, "height": <int>} in integer pixels of the FILE itself, (0,0) top-left (no translation needed for a same-capture crop) — plus a brief description. Call it without a path to list this turn's images. The harness canonicalizes: an out-of-image box is flagged (never clamped), a malformed one is PARSE FAILED (re-request with a sharper prompt).`,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "the image's file path in the user environment (the user's attachments are named in the message's image marker; a capture's result names its own file); omit to list this turn's images",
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
	Path    string `json:"path"`
	Regions string `json:"regions"`
}

// imageRegions runs one regions-mode perception request (the path
// argument resolves exactly as image_analyze's — the same resolver).
// Every failure mode is a result for the model, never a turn error (the
// executeToolCall contract, same as image_analyze).
func (a *Agent) imageRegions(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ir imageRegionsArgs
	if err := json.Unmarshal(args, &ir); err != nil {
		return "", fmt.Errorf("image_regions arguments: %v — pass {\"path\": \"<file path>\", \"regions\": \"<what to box>\"}", err)
	}
	if strings.TrimSpace(ir.Regions) == "" {
		return "image_regions needs a regions argument — what to box (e.g. 'the main product image').", nil
	}
	if strings.TrimSpace(ir.Path) == "" {
		return imageListing(ctx), nil
	}
	img, reason := a.resolveTurnImage(ctx, handle, ir.Path)
	if reason != "" {
		return reason, nil
	}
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
		label = img.Path
	}
	// The v2 harness-side parse (the field-run fix): canonical lines,
	// PARSE FAILED reports for malformed boxes, bounds notes (flagged,
	// never clamped). w/h from the header (0, 0 = unknown — no bounds
	// check, the model guessed the scale anyway).
	w, h, _ := imageSize(img.Data)
	return fmt.Sprintf("Regions of %s:\n\n%s", label, parseRegionLines(desc, w, h)), nil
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
	b.WriteString(" For each requested region, output ONE line: the region's name in ALL CAPS, a colon, a space, then a SINGLE JSON box object — for example:\n\nMAIN PRODUCT IMAGE: {\"x\": 40, \"y\": 120, \"width\": 900, \"height\": 700}\n\n- the label is the region's ACTUAL name in ALL CAPS (never the literal text \"REGION LABEL\")\n- the box has integer fields x, y, width, height — the region's bounding box in image pixels, (0,0) at the TOP-LEFT corner\n- the box must FULLY CONTAIN the region with margin: over-estimating is acceptable, under-estimating is not\n\nAfter the region lines, add a brief description of the image (what the regions show, and what else is visible).\n\nThe requested regions: " + regions)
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
// MODE: the regions-mode system prompt + the image, one pass. The raw
// output is parsed by the harness (parseRegionLines — canonical lines,
// PARSE FAILED reports, bounds notes) before it reaches the assistant
// model.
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

// parseRegionLines is the v2 harness-side parse of the regions-mode
// perception output. v1 trusted the model: the assistant read the raw
// lines and re-prompted on its own judgment when one was malformed —
// the 2026-12-10 field run (the Amazon product captures) saw both a
// stray "}}" inside a box and the literal text "REGION LABEL" used as a
// label. Now the harness owns the line shapes:
//
//   - a line carrying a balanced JSON object with the four integer
//     fields is a REGION LINE — canonicalized to
//     "LABEL: {"x": X, "y": Y, "width": W, "height": H}" (whitespace
//     normalized; trailing junk after the balanced object — the stray
//     "}}" — falls outside it and is dropped, since the crop reads only
//     the four numbers). A box extending past the image edges, or
//     starting at a negative coordinate, gets an explicit NOTE:
//     flagged, never clamped (the crop clamps; the model judges);
//   - a line with a balanced object carrying at least one region field
//     but not a complete integer box is a MALFORMED region line —
//     reported explicitly (PARSE FAILED + the original line) so the
//     assistant can see what broke and re-request with a sharper prompt;
//   - everything else is prose — passed through unchanged (the brief
//     description the prompt asks for after the region lines; a
//     balanced object lacking all four region fields is prose, not a
//     failed box).
func parseRegionLines(desc string, w, h int) string {
	var out []string
	for _, line := range strings.Split(desc, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			out = append(out, line)
			continue
		}
		obj, start, ok := firstBalancedObject(trimmed)
		if !ok {
			out = append(out, line) // no balanced object — prose
			continue
		}
		var fields map[string]json.Number
		if err := json.Unmarshal([]byte(obj), &fields); err != nil {
			out = append(out, line) // a balanced object that is not JSON — prose with braces
			continue
		}
		if !hasRegionField(fields) {
			out = append(out, line) // prose (no region fields at all)
			continue
		}
		box, ok := regionBoxFromFields(fields)
		if !ok {
			out = append(out, "PARSE FAILED (no complete integer x, y, width, height box): "+trimmed)
			continue
		}
		label := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(trimmed[:start]), ":"))
		if label == "" {
			label = "REGION" // the line started at the object (no label)
		}
		note := ""
		if w > 0 || h > 0 {
			switch {
			case box.x < 0 || box.y < 0:
				note = " NOTE: the box starts at a negative coordinate — outside the image; re-check before cropping"
			case (w > 0 && box.x+box.width > w) || (h > 0 && box.y+box.height > h):
				note = fmt.Sprintf(" NOTE: the box extends past the image edge (the image is %dx%d) — the crop will clamp it", w, h)
			}
		}
		out = append(out, fmt.Sprintf("%s: {\"x\": %d, \"y\": %d, \"width\": %d, \"height\": %d}%s", label, box.x, box.y, box.width, box.height, note))
	}
	return strings.Join(out, "\n")
}

// firstBalancedObject finds the first balanced {...} object in s — from
// the first "{" to its matching "}" (string-aware: braces inside a JSON
// string literal do not count). It returns the object, its start index
// in s (the label is s[:start]), and ok. The remainder of the line after
// the object (a stray "}}" — the 2026-12-10 field-run shape) is what the
// balance scan exists for: it falls outside the object, so the caller
// drops it.
func firstBalancedObject(s string) (obj string, start int, ok bool) {
	open := strings.IndexByte(s, '{')
	if open < 0 {
		return "", 0, false
	}
	depth := 0
	inString := false
	for i := open; i < len(s); i++ {
		c := s[i]
		switch {
		case inString:
			if c == '\\' {
				i++ // skip the escaped character (a \" inside a string)
			} else if c == '"' {
				inString = false
			}
		case c == '"':
			inString = true
		case c == '{':
			depth++
		case c == '}':
			depth--
			if depth == 0 {
				return s[open : i+1], open, true
			}
		}
	}
	return "", 0, false
}

// regionBox is one parsed region box (image pixels, (0,0) top-left).
type regionBox struct {
	x, y, width, height int
}

func hasRegionField(fields map[string]json.Number) bool {
	for _, k := range []string{"x", "y", "width", "height"} {
		if _, present := fields[k]; present {
			return true
		}
	}
	return false
}

// regionBoxFromFields extracts the four integer box fields. ok=false when
// any is missing or non-integer, or when the extent is non-positive (a
// zero-width box is not a box).
func regionBoxFromFields(fields map[string]json.Number) (regionBox, bool) {
	var b regionBox
	vals := []struct {
		key  string
		dest *int
	}{
		{"x", &b.x}, {"y", &b.y}, {"width", &b.width}, {"height", &b.height},
	}
	for _, v := range vals {
		n, present := fields[v.key]
		if !present {
			return b, false
		}
		i, err := n.Int64()
		if err != nil {
			return b, false
		}
		*v.dest = int(i)
	}
	if b.width <= 0 || b.height <= 0 {
		return b, false
	}
	return b, true
}
