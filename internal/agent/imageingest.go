package agent

// ingestImageUnits is the IMAGE pipeline's units: one image = one unit
// (one point per image — a hit lands on the file itself; the
// llama.cpp server decodes the raw bytes into the model's image
// tokens). The magic-byte check is the pipeline's content gate: the
// allowlist says .jpg/.png, but the bytes must agree (a renamed
// binary is metadata-only, never embedded). ok=false = not a real
// image (the sweep leaves the row un-ingested — a rewrite can flip
// it).
func ingestImageUnits(data []byte) ([]IndexedUnit, bool) {
	if !isJPEG(data) && !isPNG(data) {
		return nil, false
	}
	return []IndexedUnit{{Media: [][]byte{data}, Kind: UnitImage, MediaMIME: imageMIME(data)}}, true
}

// imageMIME is the MIME of a magic-gated image blob (image/jpeg or
// image/png — the pipelines' only two image formats).
func imageMIME(b []byte) string {
	if isJPEG(b) {
		return "image/jpeg"
	}
	return "image/png"
}

// isJPEG is the JPEG magic (FF D8 FF) — shared by the image and the
// video frame-payload checks.
func isJPEG(b []byte) bool {
	return len(b) >= 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF
}

// isPNG is the PNG magic (89 50 4E 47 0D 0A 1A 0A).
func isPNG(b []byte) bool {
	return len(b) >= 8 &&
		b[0] == 0x89 && b[1] == 'P' && b[2] == 'N' && b[3] == 'G' &&
		b[4] == 0x0D && b[5] == 0x0A && b[6] == 0x1A && b[7] == 0x0A
}
