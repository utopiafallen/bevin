package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/qdrant"
)

// TestRankFusesChannels pins the fusion arithmetic: the weighted channels
// + the candidate's extras.
func TestRankFusesChannels(t *testing.T) {
	if got := Rank(RankWeights{Cosine: 1}, RankCandidate{Cosine: 0.8}); got != 0.8 {
		t.Fatalf("Rank(cosine-only) = %v, want the raw cosine (the passthrough)", got)
	}
	want := 0.5*0.8 + 0.25*0.6 + 0.1
	if got := Rank(RankWeights{Cosine: 0.5, Lexical: 0.25}, RankCandidate{Cosine: 0.8, Lexical: 0.6, Extras: 0.1}); got != want {
		t.Fatalf("Rank = %v, want %v", got, want)
	}
}

// TestRankTableDayOneNeutral pins the day-one contract: under the
// initial table every leg's fused score IS its raw cosine — wiring a
// leg changes nothing about the corpus's scores.
func TestRankTableDayOneNeutral(t *testing.T) {
	for leg, w := range rankTable {
		for _, c := range []float64{0, 0.37, 0.75, 1} {
			if got := Rank(w, RankCandidate{Cosine: c}); got != c {
				t.Fatalf("leg %s: Rank = %v, want the raw cosine %v (day-one neutrality)", leg, got, c)
			}
		}
	}
}

// ranklogParsed is the calibration stream's line, as the consumer
// (the calibration pass) reads it.
type ranklogParsed struct {
	TS        string  `json:"ts"`
	Query     string  `json:"query"`
	Leg       string  `json:"leg"`
	Kind      string  `json:"kind"`
	Cosine    float64 `json:"cosine"`
	Lexical   float64 `json:"lexical"`
	Extras    float64 `json:"extras"`
	Fused     float64 `json:"fused"`
	Floor     float64 `json:"floor"`
	FloorPass bool    `json:"floor_pass"`
	Rank      int     `json:"rank"`
}

func readRankLog(t *testing.T, dir string) []ranklogParsed {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "users", "u1", "ranklog.jsonl"))
	if err != nil {
		t.Fatalf("read ranklog: %v", err)
	}
	var out []ranklogParsed
	for _, line := range strings.Split(string(b), "\n") {
		if line == "" {
			continue
		}
		var l ranklogParsed
		if err := json.Unmarshal([]byte(line), &l); err != nil {
			t.Fatalf("ranklog line %q: %v", line, err)
		}
		out = append(out, l)
	}
	return out
}

// TestRankSearchLegLogs pins the instrument: one JSONL line per
// candidate in the user's data dir, the kind tagged, the fused score
// (day-one: the raw cosine), the explicit search's zero floor, the rank.
func TestRankSearchLegLogs(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()
	cands := []RankCandidate{
		{Kind: UnitAudioWindow, Cosine: 0.8},
		{Kind: UnitTextChunk, Cosine: 0.65},
		{Cosine: 0.6},
	}
	a.rankSearchLeg("u1", RankLegFile, "dot product of two vectors", cands)
	if cands[0].Fused != 0.8 || cands[2].Fused != 0.6 {
		t.Fatalf("Fused = %v/%v, want the raw cosines", cands[0].Fused, cands[2].Fused)
	}
	lines := readRankLog(t, dir)
	if len(lines) != 3 {
		t.Fatalf("ranklog lines = %d, want one per candidate", len(lines))
	}
	if lines[0].Leg != RankLegFile || lines[0].Kind != UnitAudioWindow || lines[0].Cosine != 0.8 ||
		lines[0].Fused != 0.8 || lines[0].Floor != 0 || !lines[0].FloorPass || lines[0].Rank != 1 {
		t.Fatalf("line0 = %+v, want leg=file kind=audio-window cosine=fused=0.8 floor=0 pass rank=1", lines[0])
	}
	if lines[1].Kind != UnitTextChunk || lines[1].Rank != 2 {
		t.Fatalf("line1 = %+v, want kind=text-chunk rank=2", lines[1])
	}
	if lines[2].Kind != "" || lines[2].Rank != 3 {
		t.Fatalf("line2 = %+v, want no kind (the axis is absent) rank=3", lines[2])
	}
	if lines[0].Query != "dot product of two vectors" {
		t.Fatalf("query = %q, want the leg's query", lines[0].Query)
	}
}

// TestSearchAllRankWiring pins the wiring end-to-end: the conversation
// and file legs run through the ranker under the initial table — the
// hits keep the index's order + raw scores (behavior-neutral), and the
// calibration stream carries both legs (the file leg's unit kind tagged).
func TestSearchAllRankWiring(t *testing.T) {
	a, _, f, _, convID := nudgeSetup(t)
	ctx := context.Background()

	// The conversation leg.
	f.canned = []qdrant.Hit{
		{ID: 1, Score: 0.8, Payload: map[string]any{"conversation_id": convID, "seq": 1, "role": "user", "content": "the zephyr plan", "created_at": "2026-12-10T00:00:00Z"}},
		{ID: 2, Score: 0.65, Payload: map[string]any{"conversation_id": convID, "seq": 2, "role": "assistant", "content": "a zephyr follow-up", "created_at": "2026-12-10T00:01:00Z"}},
	}
	hits, err := a.SearchConversations(ctx, "u1", "the zephyr plan", 10)
	if err != nil {
		t.Fatalf("SearchConversations: %v", err)
	}
	if len(hits) != 2 || hits[0].Score != 0.8 || hits[1].Score != 0.65 {
		t.Fatalf("hits = %+v, want the index order + the raw scores kept", hits)
	}

	// The file leg: a media unit's kind tag rides its log line.
	f.canned = []qdrant.Hit{
		{ID: 3, Score: 0.7, Payload: map[string]any{"kind": "file", "workspace_id": "ws1", "path": "notes/lecture.mp3", "name": "lecture.mp3", "unit": "audio-window", "t0": float64(0), "t1": float64(300)}},
	}
	out, err := a.SearchAll(ctx, "u1", "lecture topic", "", "", 10)
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	fc := anySlice[FileHit](out["file_content"])
	if len(fc) != 1 || fc[0].Score != 0.7 || fc[0].Unit != UnitAudioWindow {
		t.Fatalf("file_content = %+v, want the single hit with its raw score + unit kind", fc)
	}

	lines := readRankLog(t, a.dataDir)
	convLines, fileLines := 0, 0
	for _, l := range lines {
		switch l.Leg {
		case RankLegConversation:
			convLines++
		case RankLegFile:
			fileLines++
			if l.Kind != UnitAudioWindow {
				t.Fatalf("file line kind = %q, want the unit kind tagged", l.Kind)
			}
		}
	}
	if convLines != 2 || fileLines != 1 {
		t.Fatalf("logged legs: conversation=%d file=%d, want 2/1", convLines, fileLines)
	}
}
