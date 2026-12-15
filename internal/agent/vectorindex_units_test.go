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

// batchProbeEmbedder records the per-call BATCHES of both embed paths
// (the payload-cap batching — the sidecar-413 fix): each call is one
// batch, the concatenation must be the full unit list in order.
type batchProbeEmbedder struct {
	embedFake    // Name/Chat/Stream/Models (unused here); Embed is shadowed
	textBatches  [][]string
	mediaBatches [][]provider.EmbedUnit
}

func (e *batchProbeEmbedder) Embed(_ context.Context, _ string, inputs []string) ([][]float32, error) {
	e.textBatches = append(e.textBatches, inputs)
	out := make([][]float32, len(inputs))
	for i := range inputs {
		out[i] = e.vec
	}
	return out, nil
}

func (e *batchProbeEmbedder) EmbedUnits(_ context.Context, _ string, units []provider.EmbedUnit) ([][]float32, error) {
	e.mediaBatches = append(e.mediaBatches, units)
	out := make([][]float32, len(units))
	for i := range units {
		out[i] = e.vec
	}
	return out, nil
}

// TestIndexUnitsBatchesByPayload pins the 413 fix: the units' embed
// calls are batched under the payload cap — the concatenation of the
// batches is the full unit list in order, no batch exceeds the cap
// (a unit over the cap rides alone), and the points land intact.
func TestIndexUnitsBatchesByPayload(t *testing.T) {
	oldCap := embedBatchMaxBytes
	embedBatchMaxBytes = 500 // tiny cap: forces many small batches
	defer func() { embedBatchMaxBytes = oldCap }()

	emb := &batchProbeEmbedder{embedFake: embedFake{vec: []float32{1}}}
	qd := &qdrantFake{t: t}
	srv := httptest.NewServer(qd.handler())
	defer srv.Close()
	vi := newVectorIndex(emb, "emb-model", newQdrantForTest(srv.URL))

	wf := store.WorkspaceFile{ID: 11, WorkspaceID: "ws1", Name: "big.mp4", RelativePath: "big.mp4"}
	// 6 text units + 2 media units (150 B each -> ~200 B base64).
	var units []IndexedUnit
	for i := 0; i < 6; i++ {
		units = append(units, IndexedUnit{Text: "some lecture text chunk", Kind: UnitTextChunk})
	}
	units = append(units, IndexedUnit{Media: [][]byte{make([]byte, 150)}, Kind: UnitAudioWindow, MediaMIME: "audio/wav"})
	units = append(units, IndexedUnit{Media: [][]byte{make([]byte, 150)}, Kind: UnitVideoFrames, MediaMIME: "image/jpeg"})
	if err := vi.IndexUnits(context.Background(), "alice", wf, units, "Research"); err != nil {
		t.Fatal(err)
	}
	// The batches concatenate to the full unit list, in order.
	var got int
	var sawMediaBatch bool
	for _, b := range emb.mediaBatches {
		got += len(b)
		if len(b) > 0 && len(b[0].Content) > 0 {
			sawMediaBatch = true
		}
	}
	if got != len(units) {
		t.Fatalf("batched units = %d across %d calls, want %d", got, len(emb.mediaBatches), len(units))
	}
	if !sawMediaBatch {
		t.Fatalf("no batch carried the media units")
	}
	// No batch exceeds the cap unless it is a lone over-cap unit.
	for _, b := range emb.mediaBatches {
		n := 0
		for _, u := range b {
			n += unitWireBytes(u.Text, u.Content)
		}
		if n > embedBatchMaxBytes && len(b) > 1 {
			t.Fatalf("batch of %d units at %d bytes exceeds the cap %d", len(b), n, embedBatchMaxBytes)
		}
	}
	if len(emb.mediaBatches) < 2 {
		t.Fatalf("batches = %d, want the cap to split the units across calls", len(emb.mediaBatches))
	}
	// The points land intact, one per unit.
	if len(qd.upserts) != len(units) {
		t.Fatalf("upserts = %d, want one point per unit", len(qd.upserts))
	}
}

// TestIndexUnitsOversizedUnitRidesAlone: a unit larger than the cap is
// a batch of one (a unit is one embedding — unsplittable); its neighbors
// do not ride with it.
func TestIndexUnitsOversizedUnitRidesAlone(t *testing.T) {
	oldCap := embedBatchMaxBytes
	embedBatchMaxBytes = 400
	defer func() { embedBatchMaxBytes = oldCap }()

	emb := &batchProbeEmbedder{embedFake: embedFake{vec: []float32{1}}}
	qd := &qdrantFake{t: t}
	srv := httptest.NewServer(qd.handler())
	defer srv.Close()
	vi := newVectorIndex(emb, "emb-model", newQdrantForTest(srv.URL))

	wf := store.WorkspaceFile{ID: 12, WorkspaceID: "ws1", Name: "long.mp4", RelativePath: "long.mp4"}
	units := []IndexedUnit{
		{Text: "small", Kind: UnitTextChunk},
		{Media: [][]byte{make([]byte, 900)}, Kind: UnitAudioWindow, MediaMIME: "audio/wav"}, // ~1.2 KB base64 > 400
		{Text: "smaller", Kind: UnitTextChunk},
	}
	if err := vi.IndexUnits(context.Background(), "alice", wf, units, "Research"); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, b := range emb.mediaBatches {
		if len(b) == 1 && len(b[0].Content) > 0 {
			found = true
		}
		if len(b[0].Content) > 0 && len(b) > 1 {
			t.Fatalf("the over-cap media unit rode with %d others", len(b)-1)
		}
	}
	if !found {
		t.Fatalf("the over-cap unit never got its own batch: %d batches", len(emb.mediaBatches))
	}
	if len(qd.upserts) != 3 {
		t.Fatalf("upserts = %d, want 3", len(qd.upserts))
	}
}

// TestIndexFileBatchesText pins the text-document half of the 413 fix:
// a many-chunk file embeds in cap-sized batches, points intact.
func TestIndexFileBatchesText(t *testing.T) {
	oldCap := embedBatchMaxBytes
	embedBatchMaxBytes = 200
	defer func() { embedBatchMaxBytes = oldCap }()

	emb := &batchProbeEmbedder{embedFake: embedFake{vec: []float32{1}}}
	qd := &qdrantFake{t: t}
	srv := httptest.NewServer(qd.handler())
	defer srv.Close()
	vi := newVectorIndex(emb, "emb-model", newQdrantForTest(srv.URL))

	var b strings.Builder
	for i := 0; i < 30; i++ {
		b.WriteString(strings.Repeat("a line of document text to chunk across the batches. ", 16))
	}
	wf := store.WorkspaceFile{ID: 13, WorkspaceID: "ws1", Name: "doc.txt", RelativePath: "doc.txt"}
	if err := vi.IndexFile(context.Background(), "alice", wf, b.String(), "Research"); err != nil {
		t.Fatal(err)
	}
	var got int
	for _, batch := range emb.textBatches {
		got += len(batch)
		if len(batch) > 1 {
			n := 0
			for _, s := range batch {
				n += len(s)
			}
			if n > embedBatchMaxBytes {
				t.Fatalf("batch of %d inputs at %d bytes exceeds the cap %d", len(batch), n, embedBatchMaxBytes)
			}
		}
	}
	if got == 0 {
		t.Fatalf("no text batches recorded")
	}
	if len(emb.textBatches) < 2 {
		t.Fatalf("batches = %d, want the cap to split the chunks", len(emb.textBatches))
	}
	if len(qd.upserts) != got {
		t.Fatalf("upserts = %d, want one per chunk (%d)", len(qd.upserts), got)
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
