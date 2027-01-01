package agent

import (
	"bytes"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg"
	"image/png"
	"strconv"
	"strings"

	xdraw "golang.org/x/image/draw"
)

// maxEditSide caps the longest side of any image sent to an image-edit
// provider (reference inputs and the requested output size). A 12GB
// card cannot process a 24.5MP input (4284x5712): the residency
// manager's device precheck needs ~18GB and rejects the job before any
// sampling. Editing at up to 2048px on the longest side keeps VAE
// encode + vision-token cost inside the budget; inputs are never
// upscaled, only downscaled.
const maxEditSide = 2048

// imageDims returns the pixel dimensions of an encoded image (header
// only — no pixel decode). ok=false for an unsupported or undecodable
// format; callers pass such bytes through unchanged.
func imageDims(data []byte) (w, h int, ok bool) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

// downscaleImage returns data re-encoded as PNG at most maxW x maxH
// (preserving aspect ratio), or the original bytes unchanged when the
// image already fits or cannot be decoded. Masks are downscaled with
// the same target as their primary image so they stay aligned.
func downscaleImage(data []byte, maxW, maxH int) []byte {
	w, h, ok := imageDims(data)
	if !ok || (w <= maxW && h <= maxH) {
		return data
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return data
	}
	scale := float64(maxW) / float64(w)
	if sh := float64(maxH) / float64(h); sh < scale {
		scale = sh
	}
	nw := int(float64(w) * scale)
	nh := int(float64(h) * scale)
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return data
	}
	return buf.Bytes()
}

// clampEditSize clamps a WIDTHxHEIGHT request so its longest side is at
// most maxEditSide, preserving aspect ratio. Returns the (possibly
// unchanged) size and whether it was clamped.
func clampEditSize(size string) (string, bool) {
	parts := strings.Split(size, "x")
	if len(parts) != 2 {
		return size, false
	}
	w, err1 := strconv.Atoi(parts[0])
	h, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return size, false
	}
	longest := w
	if h > longest {
		longest = h
	}
	if longest <= maxEditSide {
		return size, false
	}
	scale := float64(maxEditSide) / float64(longest)
	return fmt.Sprintf("%dx%d", int(float64(w)*scale+0.5), int(float64(h)*scale+0.5)), true
}
