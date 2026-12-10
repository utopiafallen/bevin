package agent

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// mediaEmbedFake is an embedFake that also implements the
// MediaEmbedder seam (it records the units so the (text, media) pairing
// is assertable — the design log's MULTIMODAL INGEST).
type mediaEmbedFake struct {
	embedFake
	units []provider.EmbedUnit
}

func (e *mediaEmbedFake) EmbedUnits(_ context.Context, _ string, units []provider.EmbedUnit) ([][]float32, error) {
	e.units = append(e.units, units...)
	out := make([][]float32, len(units))
	for i := range units {
		out[i] = e.vec
	}
	return out, nil
}

// TestIndexUnitsMedia pins the multimodal unit path: one point per unit,
// the MediaEmbedder seam takes the (text, media) pairs, a media-only
// unit carries the document prefix as its whole text, and the payload
// rides the unit's kind + coordinates.
func TestIndexUnitsMedia(t *testing.T) {
	vec := make([]float32, 768)
	for i := range vec {
		vec[i] = 0.25
	}
	emb := &mediaEmbedFake{embedFake: embedFake{vec: vec}}
	qd := &qdrantFake{t: t}
	srv := httptest.NewServer(qd.handler())
	defer srv.Close()
	vi := newVectorIndex(emb, "emb-model", newQdrantForTest(srv.URL))
	ctx := context.Background()

	wf := store.WorkspaceFile{ID: 7, WorkspaceID: "ws1", Name: "podcast.mp3", RelativePath: "notes/podcast.mp3"}
	units := []IndexedUnit{
		{Text: "intro with the host", Kind: UnitAudioWindow, StartSec: 0, EndSec: 300},
		{Text: "", Media: [][]byte{[]byte("fake-audio-bytes")}, Kind: UnitAudioWindow, MediaMIME: "audio/wav", StartSec: 300, EndSec: 600},
	}
	if err := vi.IndexUnits(ctx, "alice", wf, units, "Research"); err != nil {
		t.Fatal(err)
	}
	if len(emb.units) != 2 {
		t.Fatalf("seam units = %d, want one per unit", len(emb.units))
	}
	// Unit 0: the document prefix rides the text.
	const prefix = "title: Research | path: notes/podcast.mp3 | text: "
	if emb.units[0].Text != prefix+"intro with the host" {
		t.Fatalf("unit0 text = %q, want the document prefix", emb.units[0].Text)
	}
	if len(emb.units[0].Content) != 0 {
		t.Fatalf("unit0 media = %v, want none", emb.units[0].Content)
	}
	// Unit 1: media-only — the prefix IS the text, the media rides through.
	if emb.units[1].Text != "title: Research | path: notes/podcast.mp3 | " {
		t.Fatalf("unit1 text = %q, want the bare document prefix", emb.units[1].Text)
	}
	if len(emb.units[1].Content) != 1 || string(emb.units[1].Content[0]) != "fake-audio-bytes" {
		t.Fatalf("unit1 media = %q, want the raw bytes", emb.units[1].Content)
	}
	if emb.units[1].MIME != "audio/wav" {
		t.Fatalf("unit1 MIME = %q, want the media MIME carried to the seam", emb.units[1].MIME)
	}
	if emb.units[0].MIME != "" {
		t.Fatalf("unit0 MIME = %q, want empty (a text-only unit)", emb.units[0].MIME)
	}
	// One point per unit; the payload carries kind + window coordinates.
	if len(qd.upserts) != 2 {
		t.Fatalf("upserts = %d, want one point per unit", len(qd.upserts))
	}
	pl0 := qd.upserts[0]["payload"].(map[string]any)
	if pl0["unit"] != "audio-window" || pl0["t0"] != float64(0) || pl0["t1"] != float64(300) || pl0["content"] != "intro with the host" {
		t.Fatalf("payload0 = %v", pl0)
	}
	pl1 := qd.upserts[1]["payload"].(map[string]any)
	if pl1["unit"] != "audio-window" || pl1["t0"] != float64(300) || pl1["t1"] != float64(600) {
		t.Fatalf("payload1 = %v", pl1)
	}
	if _, has := pl1["page"]; has {
		t.Fatalf("payload1 carries a page on an audio unit: %v", pl1)
	}
	if _, has := pl1["content"]; has {
		t.Fatalf("payload1 carries content on a media-only unit: %v", pl1)
	}
	v := qd.upserts[0]["vector"].([]any)
	if len(v) != 768 {
		t.Fatalf("vector dim = %d, want the full native 768", len(v))
	}
}

// TestIndexUnitsTextOnly pins the fallback: units without media take the
// plain text Embed (the seam is for media only).
func TestIndexUnitsTextOnly(t *testing.T) {
	emb := &embedFake{vec: []float32{1, 0}}
	qd := &qdrantFake{t: t}
	srv := httptest.NewServer(qd.handler())
	defer srv.Close()
	vi := newVectorIndex(emb, "emb-model", newQdrantForTest(srv.URL))

	wf := store.WorkspaceFile{ID: 9, WorkspaceID: "ws1", Name: "a.md", RelativePath: "a.md"}
	units := []IndexedUnit{
		{Text: "some text", Kind: UnitTextChunk},
		{Text: "more text", Kind: UnitTextChunk},
	}
	if err := vi.IndexUnits(context.Background(), "alice", wf, units, "Research"); err != nil {
		t.Fatal(err)
	}
	if len(emb.inputs) != 2 || emb.inputs[0] != "title: Research | path: a.md | text: some text" || emb.inputs[1] != "title: Research | path: a.md | text: more text" {
		t.Fatalf("text inputs = %v, want the prefixed unit texts", emb.inputs)
	}
	if len(qd.upserts) != 2 {
		t.Fatalf("upserts = %d, want one per unit", len(qd.upserts))
	}
	pl := qd.upserts[0]["payload"].(map[string]any)
	if pl["unit"] != "text-chunk" {
		t.Fatalf("payload unit = %v, want text-chunk", pl["unit"])
	}
	if _, has := pl["t0"]; has {
		t.Fatalf("text chunk carries a time window: %v", pl)
	}
}

// TestIndexUnitsMediaWithoutSeam pins the hard error: a media unit
// against a text-only embedder must fail (a silent degrade to text-only
// would index the file as if its media never existed).
func TestIndexUnitsMediaWithoutSeam(t *testing.T) {
	emb := &embedFake{vec: []float32{1}}
	qd := &qdrantFake{t: t}
	srv := httptest.NewServer(qd.handler())
	defer srv.Close()
	vi := newVectorIndex(emb, "emb-model", newQdrantForTest(srv.URL))

	wf := store.WorkspaceFile{ID: 11, WorkspaceID: "ws1", Name: "fig.png", RelativePath: "fig.png"}
	err := vi.IndexUnits(context.Background(), "alice", wf, []IndexedUnit{
		{Text: "", Media: [][]byte{[]byte("x")}, Kind: UnitImage},
	}, "Research")
	if err == nil || !strings.Contains(err.Error(), "no multimodal path") {
		t.Fatalf("err = %v, want the no-multimodal-path error", err)
	}
	if len(qd.upserts) != 0 {
		t.Fatalf("upserts = %d, want none (nothing was embedded)", len(qd.upserts))
	}
}
