package agent

import (
	"bytes"
	"image"
	"image/png"
	"testing"
)

func solidPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDownscaleImageCapsLongestSide(t *testing.T) {
	// The reported failure: a 4284x5712 input. Downscaled to ≤2048
	// on the longest side, aspect preserved.
	out := downscaleImage(solidPNG(t, 4284, 5712), maxEditSide, maxEditSide)
	w, h, ok := imageDims(out)
	if !ok || w != 1536 || h != 2048 {
		t.Fatalf("downscaled dims = %dx%d ok=%v, want 1536x2048", w, h, ok)
	}
}

func TestDownscaleImageLeavesSmallImagesAlone(t *testing.T) {
	in := solidPNG(t, 1024, 768)
	if out := downscaleImage(in, maxEditSide, maxEditSide); !bytes.Equal(out, in) {
		t.Fatal("small image was re-encoded")
	}
}

func TestDownscaleImagePassesThroughUndecodable(t *testing.T) {
	in := []byte("not an image")
	if out := downscaleImage(in, maxEditSide, maxEditSide); !bytes.Equal(out, in) {
		t.Fatal("undecodable bytes were altered")
	}
}

func TestClampEditSize(t *testing.T) {
	cases := []struct {
		in, want string
		clamped  bool
	}{
		{"1024x1024", "1024x1024", false},
		{"2048x2048", "2048x2048", false},
		{"4284x5712", "1536x2048", true},
		{"4096x4096", "2048x2048", true},
		{"", "", false},
		{"bogus", "bogus", false},
	}
	for _, c := range cases {
		got, clamped := clampEditSize(c.in)
		if got != c.want || clamped != c.clamped {
			t.Errorf("clampEditSize(%q) = %q,%v, want %q,%v", c.in, got, clamped, c.want, c.clamped)
		}
	}
}
