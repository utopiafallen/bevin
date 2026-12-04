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
	switch {
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF: // JPEG
	case len(data) >= 8 &&
		data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G' &&
		data[4] == 0x0D && data[5] == 0x0A && data[6] == 0x1A && data[7] == 0x0A: // PNG
	default:
		return nil, false
	}
	return []IndexedUnit{{Media: [][]byte{data}, Kind: UnitImage}}, true
}
