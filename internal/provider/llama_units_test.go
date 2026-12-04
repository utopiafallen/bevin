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
// /v1/embeddings input-item form): one item per unit, {text,
// content:[base64]} with content omitted for text-only units, and the
// response's index mapping the vectors back into unit order.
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
	img := []byte{0x89, 'P', 'N', 'G'}
	units := []EmbedUnit{
		{Text: "plain text unit"},
		{Text: "a figure caption", Content: img},
	}
	vecs, err := l.EmbedUnits(context.Background(), "emb-model", units)
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != 2 {
		t.Fatalf("vecs = %d, want one per unit", len(vecs))
	}
	if gotBody["model"] != "emb-model" {
		t.Fatalf("model = %v", gotBody["model"])
	}
	input := gotBody["input"].([]any)
	if len(input) != 2 {
		t.Fatalf("input items = %d, want one per unit", len(input))
	}
	it0 := input[0].(map[string]any)
	if it0["text"] != "plain text unit" {
		t.Fatalf("item0 text = %v", it0["text"])
	}
	if _, has := it0["content"]; has {
		t.Fatalf("text-only unit carries content (want omitted): %v", it0)
	}
	it1 := input[1].(map[string]any)
	if it1["text"] != "a figure caption" {
		t.Fatalf("item1 text = %v", it1["text"])
	}
	b64, _ := it1["content"].([]any)
	if len(b64) != 1 || b64[0].(string) != base64.StdEncoding.EncodeToString(img) {
		t.Fatalf("item1 content = %v, want the base64 payload", b64)
	}
	// The response's index maps the vectors into unit order.
	if vecs[0][2] != 0 || vecs[1][2] != 1 {
		t.Fatalf("index mapping broken: %v", vecs)
	}
}
