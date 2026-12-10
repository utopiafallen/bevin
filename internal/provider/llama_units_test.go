package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestLlamaEmbedUnitsWire pins the multimodal embeddings wire shape
// (the design log's MULTIMODAL INGEST — the llama.cpp server's
// /v1/embeddings wrapped-content form): one item per unit, a typed
// content array (a text part plus one part per media blob — image_url
// data URIs and raw-base64 input_audio), and the response's index
// mapping the vectors back into unit order.
func TestLlamaEmbedUnitsWire(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			t.Errorf("path = %s, want /embeddings", r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &gotBody); err != nil {
			t.Fatalf("body: %v", err)
		}
		items := gotBody["input"].([]any)
		data := make([]map[string]any, 0, len(items))
		for i := range items {
			data = append(data, map[string]any{"index": i, "embedding": []float32{1, 2, float32(i)}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	l := NewLlama(srv.URL, "")
	png := []byte{0x89, 'P', 'N', 'G'}
	frameA := []byte{0xFF, 0xD8, 0xFF}
	frameB := []byte{0xFF, 0xD8, 0xFF, 0xC0}
	wav := []byte{0x52, 0x49, 0x46, 0x46} // RIFF magic (the wire is MIME-driven)
	units := []EmbedUnit{
		{Text: "plain text unit"},
		{Text: "a figure caption", Content: [][]byte{png}, MIME: "image/png"},
		// An audio window: one WAV payload (the wire carries raw base64).
		{Text: "an audio window", Content: [][]byte{wav}, MIME: "audio/wav"},
		// A video frame window: N payloads in one unit (N≤29) — one
		// unified embedding per unit, the wire's content list carries
		// them all.
		{Text: "a frame window", Content: [][]byte{frameA, frameB}, MIME: "image/jpeg"},
	}
	vecs, err := l.EmbedUnits(context.Background(), "emb-model", units)
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != 4 {
		t.Fatalf("vecs = %d, want one per unit", len(vecs))
	}
	if gotBody["model"] != "emb-model" {
		t.Fatalf("model = %v", gotBody["model"])
	}
	input := gotBody["input"].([]any)
	if len(input) != 4 {
		t.Fatalf("input items = %d, want one per unit", len(input))
	}
	// Item 0: a text-only unit — a content array with a single text part.
	it0 := input[0].(map[string]any)
	c0, _ := it0["content"].([]any)
	if len(c0) != 1 || c0[0].(map[string]any)["type"] != "text" || c0[0].(map[string]any)["text"] != "plain text unit" {
		t.Fatalf("item0 = %v, want one text part", it0)
	}
	// Item 1: the text part + the image part (a base64 data URI).
	it1 := input[1].(map[string]any)
	c1, _ := it1["content"].([]any)
	if len(c1) != 2 || c1[0].(map[string]any)["type"] != "text" || c1[0].(map[string]any)["text"] != "a figure caption" {
		t.Fatalf("item1 content = %v, want the text part first", it1)
	}
	if p := c1[1].(map[string]any); p["type"] != "image_url" ||
		p["image_url"].(map[string]any)["url"] != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(png) {
		t.Fatalf("item1 image part = %v, want the data URI", p)
	}
	// Item 2: the text part + the audio part (a raw base64 payload).
	it2 := input[2].(map[string]any)
	c2, _ := it2["content"].([]any)
	if len(c2) != 2 || c2[0].(map[string]any)["type"] != "text" {
		t.Fatalf("item2 content = %v, want the text part first", it2)
	}
	if p := c2[1].(map[string]any); p["type"] != "input_audio" ||
		p["input_audio"].(map[string]any)["data"] != base64.StdEncoding.EncodeToString(wav) {
		t.Fatalf("item2 audio part = %v, want the raw base64 payload", p)
	}
	// Item 3: the frame window — both frame parts, in order.
	it3 := input[3].(map[string]any)
	c3, _ := it3["content"].([]any)
	if len(c3) != 3 || c3[0].(map[string]any)["type"] != "text" {
		t.Fatalf("item3 content = %v, want text + two frame parts", it3)
	}
	if p := c3[1].(map[string]any); p["type"] != "image_url" ||
		p["image_url"].(map[string]any)["url"] != "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(frameA) {
		t.Fatalf("item3 frame1 = %v, want the first frame data URI", p)
	}
	if p := c3[2].(map[string]any); p["type"] != "image_url" ||
		p["image_url"].(map[string]any)["url"] != "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(frameB) {
		t.Fatalf("item3 frame2 = %v, want the second frame data URI", p)
	}
	// The response's index maps the vectors into unit order.
	if vecs[0][2] != 0 || vecs[1][2] != 1 || vecs[2][2] != 2 || vecs[3][2] != 3 {
		t.Fatalf("index mapping broken: %v", vecs)
	}
	// Media the wire cannot express is a builder bug — a loud error.
	if _, err := l.EmbedUnits(context.Background(), "emb-model", []EmbedUnit{{Text: "x", Content: [][]byte{png}, MIME: "video/mp4"}}); err == nil {
		t.Fatal("media with a video MIME: want an error")
	}
}
