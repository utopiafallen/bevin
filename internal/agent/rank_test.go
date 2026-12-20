package agent

import (
	"context"
	"encoding/json"
	"math"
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
	// The clamp: both live channels at full overshoot — the score
	// space stays [0,1].
	if got := Rank(RankWeights{Cosine: 1, Lexical: 0.10}, RankCandidate{Cosine: 0.99, Lexical: 1.0}); got != 1 {
		t.Fatalf("Rank = %v, want 1 (0.99 + 0.10 overshoots the score space)", got)
	}
}

// TestRankTableDayOneNeutral pins the bare-candidate contract: a
// candidate carrying no kind and no lexical gets its raw cosine under
// EVERY row (the cosine weights are all 1, the channel weights act on
// channel values the bare candidate lacks) — the anchor the per-kind
// calibration is made against (a missing kind is the identity, so the
// other legs are untouched by the file leg's fit).
func TestRankTableDayOneNeutral(t *testing.T) {
	for leg, w := range rankTable {
		for _, c := range []float64{0, 0.37, 0.75, 1} {
			if got := Rank(w, RankCandidate{Cosine: c}); got != c {
				t.Fatalf("leg %s: Rank = %v, want the raw cosine %v (day-one neutrality)", leg, got, c)
			}
		}
	}
}

// TestKindCalibrationAnchors pins the FIT's contract: each unit kind's
// raw cosine maps onto the shared (text) scale by its fitted anchors —
// the negative band stays at the text negative level (0.58), the GT
// band lands on the text operating point (0.75, the floor), the
// conversation row anchors the text reference's percentile pair.
// text-chunk and a missing kind are the identity anchor. The transform
// is monotone (every slope > 0) and clamped to the cosine scale [0,1].
func TestKindCalibrationAnchors(t *testing.T) {
	cases := []struct {
		kind string
		raw  float64
		want float64
	}{
		{UnitAudioWindow, 0.585, 0.58},
		{UnitAudioWindow, 0.6989, 0.75},
		{UnitVideoFrames, 0.5691257, 0.58},  // the measured negative median (2026-12-18)
		{UnitVideoFrames, 0.70435834, 0.75}, // the max frame inside a GT range
		{UnitImage, 0.601, 0.58},
		{UnitImage, 0.793, 0.75},
		{KindConversation, 0.7326058, 0.69459414},  // the text reference's p50
		{KindConversation, 0.76572096, 0.73114336}, // the text reference's p90
		{UnitTextChunk, 0.71, 0.71},                // the anchor: identity
		{"", 0.71, 0.71},                           // a plain-text file point (no unit payload): identity
	}
	for _, c := range cases {
		if got := calibrateKind(c.kind, c.raw); math.Abs(got-c.want) > 1e-9 {
			t.Fatalf("calibrateKind(%q, %v) = %v, want %v", c.kind, c.raw, got, c.want)
		}
	}
	for kind, k := range kindCal {
		if k.a <= 0 {
			t.Fatalf("kind %s: slope %v must be > 0 (the transform is monotone)", kind, k.a)
		}
	}
	if got := calibrateKind(UnitAudioWindow, 0); got != 0 {
		t.Fatalf("calibrateKind(audio, 0) = %v, want the 0 clamp", got)
	}
	if got := calibrateKind(UnitAudioWindow, 2); got != 1 {
		t.Fatalf("calibrateKind(audio, 2) = %v, want the 1 clamp", got)
	}
}

// TestLexicalCoverage pins the LEXICAL channel: the query's distinct
// significant tokens vs the content's — case-folded, stopword-blind on
// the query, EXACT on the term (a compound identifier is one token;
// split spellings are the cosine channel's).
func TestLexicalCoverage(t *testing.T) {
	cases := []struct {
		query, content string
		want           float64
	}{
		{"roleTask convergence", "the roleTask convergence decision", 1.0},                    // verbatim, case-folded
		{"roleTask convergence", "the task role convergence decision", 0.5},                   // "role task" ≠ "roletask" — the exact-term semantics
		{"what is an eigenvector of a matrix", "an eigenvector of a matrix is a vector", 1.0}, // the stopwords carry no signal
		{"eigenvector matrix", "diagonalization of a matrix", 0.5},
		{"lecture topic", "notes/card.png", 0.0},
		{"lecture topic", "the lecture notes on the topic", 1.0},
		{"alpha beta gamma delta", "alpha beta", 0.5}, // the denominator is the query's distinct tokens
		{"Bevin-FS 2", "the bevin-fs build 2", 1.0},   // hyphens + digits tokenize
		{"", "anything", 0.0},         // no query — no signal
		{"the a an", "the a an", 0.0}, // all stopwords — no signal
		{"x", "", 0.0},                // empty content — nothing to cover against
	}
	for _, c := range cases {
		if got := lexicalCoverage(c.query, c.content); got != c.want {
			t.Fatalf("lexicalCoverage(%q, %q) = %v, want %v", c.query, c.content, got, c.want)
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
// candidate in the user's data dir, the kind tagged, the RAW cosine
// (the calibration's re-fit input) alongside the FUSED score (the
// per-kind calibrated scale — day-one: the raw cosine), the explicit
// search's zero floor, the rank.
func TestRankSearchLegLogs(t *testing.T) {
	a, _, dir := newTestAgent(t)
	defer a.Close()
	cands := []RankCandidate{
		{Kind: UnitAudioWindow, Cosine: 0.8},
		{Kind: UnitTextChunk, Cosine: 0.65},
		{Cosine: 0.6},
	}
	wantAudio := calibrateKind(UnitAudioWindow, 0.8)
	a.rankSearchLeg("u1", RankLegFile, "dot product of two vectors", 0, cands)
	if cands[0].Fused != wantAudio || cands[2].Fused != 0.6 {
		t.Fatalf("Fused = %v/%v, want the calibrated audio %v and the raw (no-kind) cosine", cands[0].Fused, cands[2].Fused, wantAudio)
	}
	lines := readRankLog(t, dir)
	if len(lines) != 3 {
		t.Fatalf("ranklog lines = %d, want one per candidate", len(lines))
	}
	if lines[0].Leg != RankLegFile || lines[0].Kind != UnitAudioWindow || lines[0].Cosine != 0.8 ||
		lines[0].Fused != wantAudio || lines[0].Floor != 0 || !lines[0].FloorPass || lines[0].Rank != 1 {
		t.Fatalf("line0 = %+v, want leg=file kind=audio-window cosine=0.8 (raw) fused=%v (calibrated) floor=0 pass rank=1", lines[0], wantAudio)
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
// and file legs run through the ranker — the conversation hits keep the
// index's order, their scores on the CALIBRATED conv scale, the file
// hits carry their CALIBRATED scores (the per-kind shared scale), and
// the calibration stream carries both legs (the kinds tagged).
func TestSearchAllRankWiring(t *testing.T) {
	a, _, f, _, convID := nudgeSetup(t)
	ctx := context.Background()

	// The conversation leg.
	f.canned = []qdrant.Hit{
		{ID: 1, Score: 0.8, Payload: map[string]any{"conversation_id": convID, "seq": 1, "role": "user", "content": "the zephyr plan", "created_at": "2026-12-10T00:00:00Z"}},
		{ID: 2, Score: 0.65, Payload: map[string]any{"conversation_id": convID, "seq": 2, "role": "assistant", "content": "a zephyr follow-up", "created_at": "2026-12-10T00:01:00Z"}},
	}
	hits, _, err := a.SearchConversations(ctx, "u1", "the zephyr plan", 10)
	if err != nil {
		t.Fatalf("SearchConversations: %v", err)
	}
	// FUSED order = index order here (the calibrated cosine and the
	// coverage agree: the first hit carries every query token, the
	// second half — "the zephyr plan" → {zephyr, plan}).
	if len(hits) != 2 ||
		hits[0].Score != calibrateKind(KindConversation, 0.8)+rankLexicalWeight*1.0 ||
		hits[1].Score != calibrateKind(KindConversation, 0.65)+rankLexicalWeight*0.5 {
		t.Fatalf("hits = %+v, want the fused order + the calibrated conv scores + the lexical share", hits)
	}

	// The file leg: the hits come back in FUSED DESC order (the render's
	// contract — the shared scale, the best match first), and a media
	// unit's kind tag rides its log line. The recall order below is
	// deliberately NOT fused order (the image's raw 0.79 leads the recall;
	// its fused 0.7473 sits third), so the sort is doing work.
	f.canned = []qdrant.Hit{
		{ID: 3, Score: 0.79, Payload: map[string]any{"kind": "file", "workspace_id": "ws1", "path": "notes/card.png", "name": "card.png", "unit": "image"}},
		{ID: 4, Score: 0.62, Payload: map[string]any{"kind": "file", "workspace_id": "ws1", "path": "notes/low.mp3", "name": "low.mp3", "unit": "audio-window", "t0": float64(0), "t1": float64(300)}},
		{ID: 5, Score: 0.7, Payload: map[string]any{"kind": "file", "workspace_id": "ws1", "path": "notes/mid.mp3", "name": "mid.mp3", "unit": "audio-window", "t0": float64(0), "t1": float64(300)}},
		{ID: 6, Score: 0.6989, Payload: map[string]any{"kind": "file", "workspace_id": "ws1", "path": "notes/anchor.mp3", "name": "anchor.mp3", "unit": "audio-window", "t0": float64(0), "t1": float64(300)}},
	}
	out, err := a.SearchAll(ctx, "u1", "lecture topic", "", "", 10)
	if err != nil {
		t.Fatalf("SearchAll: %v", err)
	}
	fc := anySlice[FileHit](out["file_content"])
	// fused: mid 0.7516 (0.7 audio) > anchor 0.75 (0.6989 audio, the T_op
	// anchor) > card 0.7473 (0.79 image) > low 0.6322 (0.62 audio) — the
	// audio/image slopes differ, so recall order (raw) and fused order
	// disagree: an ascending sort (the shipped bug, caught live 2026-12-16
	// on the lecture battery) fails this pin.
	wantPaths := []string{"notes/mid.mp3", "notes/anchor.mp3", "notes/card.png", "notes/low.mp3"}
	if len(fc) != 4 {
		t.Fatalf("file_content = %+v, want 4 hits", fc)
	}
	for i, p := range wantPaths {
		if fc[i].Path != p {
			t.Fatalf("file_content[%d].Path = %q (fused %v), want %q — the hits must be in fused DESC order", i, fc[i].Path, fc[i].Score, p)
		}
	}
	if fc[0].Score != calibrateKind(UnitAudioWindow, 0.7) || fc[1].Score != calibrateKind(UnitAudioWindow, 0.6989) || fc[2].Score != calibrateKind(UnitImage, 0.79) || fc[3].Score != calibrateKind(UnitAudioWindow, 0.62) {
		t.Fatalf("file_content fused = %v/%v/%v/%v, want %v/%v/%v/%v", fc[0].Score, fc[1].Score, fc[2].Score, fc[3].Score, calibrateKind(UnitAudioWindow, 0.7), calibrateKind(UnitAudioWindow, 0.6989), calibrateKind(UnitImage, 0.79), calibrateKind(UnitAudioWindow, 0.62))
	}

	lines := readRankLog(t, a.dataDir)
	convLines, fileAudio, fileImage := 0, 0, 0
	for _, l := range lines {
		switch l.Leg {
		case RankLegConversation:
			if l.Kind != KindConversation {
				t.Fatalf("conversation line kind = %q, want the conv scale tag", l.Kind)
			}
			if (l.Cosine == 0.8 && l.Lexical != 1.0) || (l.Cosine == 0.65 && l.Lexical != 0.5) {
				t.Fatalf("conversation line %+v: want the coverage (1.0 on the full match, 0.5 on the half)", l)
			}
			convLines++
		case RankLegFile:
			if l.Lexical != 0 {
				t.Fatalf("file line %+v: the query shares no token with the fixture's paths — want coverage 0", l)
			}
			switch l.Kind {
			case UnitAudioWindow:
				fileAudio++
			case UnitImage:
				fileImage++
			default:
				t.Fatalf("file line kind = %q, want the unit kind tagged", l.Kind)
			}
		}
	}
	if convLines != 2 || fileAudio != 3 || fileImage != 1 {
		t.Fatalf("logged legs: conversation=%d file-audio=%d file-image=%d, want 2/3/1", convLines, fileAudio, fileImage)
	}
}

// TestRelevanceNudgeRankWiring pins the nudge surface's wiring: the
// conversation + file legs run through the ranker at the nudge's floor
// — the above-floor hits in score order (the file leg gated on the
// CALIBRATED fused score — the media leg is nudge-able), and the
// calibration stream carries both legs at BOTH floors (the sub-floor
// candidates logged as floor failures — the 0.75/0.85 operating
// point's data, the FIT's input). The Go-side legs (memory/skill/
// vault) stay outside the ranker for now — the follow-up wires them
// across both surfaces.
func TestRelevanceNudgeRankWiring(t *testing.T) {
	a, us, f, emb, convID := nudgeSetup(t)
	other, err := us.CreateConversation("the earlier thread", "m1")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	ws, err := us.CreateWorkspace("Probe Docs", "", "")
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if err := us.UpsertWorkspaceFile(ws.ID, "lecture.mp3", "lecture.mp3", 1000, "h", "agent", "audio", ""); err != nil {
		t.Fatalf("UpsertWorkspaceFile: %v", err)
	}
	rows, _ := us.ListWorkspaceFiles(ws.ID)
	if len(rows) != 1 {
		t.Fatalf("files = %d, want 1", len(rows))
	}
	if err := us.SetWorkspaceFileIngested(rows[0].ID, true); err != nil {
		t.Fatalf("SetWorkspaceFileIngested: %v", err)
	}
	// 9 words — clears the message-length gate.
	query := "how does the lecture explain the dot product today"
	emb.vecs[query] = unitVec(0)
	f.canned = []qdrant.Hit{
		{ID: 1, Score: 0.8, Payload: map[string]any{"conversation_id": other.ID, "seq": float64(1), "role": "user", "content": "the earlier dot-product discussion", "created_at": "2026-12-10T00:00:00Z"}},
		{ID: 2, Score: 0.6, Payload: map[string]any{"conversation_id": other.ID, "seq": float64(2), "role": "user", "content": "a weaker earlier mention", "created_at": "2026-12-10T00:01:00Z"}},
		{ID: 3, Score: 0.78, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "lecture.mp3", "name": "lecture.mp3", "unit": "audio-window", "t0": float64(0), "t1": float64(300)}},
		{ID: 4, Score: 0.5, Payload: map[string]any{"kind": "file", "workspace_id": ws.ID, "path": "notes.md", "name": "notes.md", "chunk": float64(0), "content": "unrelated notes"}},
	}

	// THE USER floor (0.75): the two above-floor hits — the audio
	// window on its CALIBRATED cosine + lexical share (its name/path
	// carries one significant query token, "lecture") outranking the
	// 0.8 conversation hit's calibrated cosine + lexical share (it
	// carries two — "dot", "product"). The skill pool is empty here —
	// no user skills in the fixture.
	wantAudio := calibrateKind(UnitAudioWindow, 0.78) + rankLexicalWeight*0.2
	wantConv := calibrateKind(KindConversation, 0.8) + rankLexicalWeight*0.4
	hits, _ := a.relevanceNudge(context.Background(), us, "u1", convID, query, nudgeThresholdUser)
	if len(hits) != 2 {
		t.Fatalf("nudge hits = %+v, want the two above-floor hits", hits)
	}
	if hits[0].score != wantAudio || hits[1].score != wantConv {
		t.Fatalf("order/scores = %v/%v, want the calibrated audio %v then the calibrated conversation hit %v", hits[0].score, hits[1].score, wantAudio, wantConv)
	}

	// THE ASSISTANT floor (0.85): only the calibrated audio clears it —
	// the media leg is nudge-able at the strong-hit end (the
	// calibration's intended effect; the conversation hit stays out).
	if hits, _ := a.relevanceNudge(context.Background(), us, "u1", convID, query, nudgeThresholdAssistant); len(hits) != 1 || hits[0].score != wantAudio {
		t.Fatalf("assistant-floor nudge hits = %+v, want the one calibrated audio hit", hits)
	}

	// THE STREAM: both legs at both floors (the canned set is re-read
	// per search call), the sub-floor candidates as floor failures, the
	// unit kind tagged on the audio window.
	lines := readRankLog(t, a.dataDir)
	var conv, file int
	for _, l := range lines {
		if l.Floor != nudgeThresholdUser && l.Floor != nudgeThresholdAssistant {
			t.Fatalf("line %+v: floor %v is not a nudge floor", l, l.Floor)
		}
		switch l.Leg {
		case RankLegConversation:
			if l.Kind != KindConversation {
				t.Fatalf("conversation line kind = %q, want the conv scale tag", l.Kind)
			}
			if l.Cosine == 0.8 && l.Lexical != 0.4 {
				t.Fatalf("conversation line %+v: the 0.8 hit carries dot+product — want coverage 0.4", l)
			}
			if l.Cosine == 0.6 && l.Lexical != 0 {
				t.Fatalf("conversation line %+v: the 0.6 hit carries no query token — want coverage 0", l)
			}
			conv++
		case RankLegFile:
			file++
			if l.Cosine == 0.78 && l.Kind != UnitAudioWindow {
				t.Fatalf("file line %+v: the 0.78 audio window must carry its unit kind", l)
			}
			if l.Cosine == 0.78 && l.Lexical != 0.2 {
				t.Fatalf("file line %+v: the audio window's name/path covers one significant query token — want 0.2", l)
			}
			if l.Cosine == 0.5 && l.Kind != "" {
				t.Fatalf("file line %+v: the text chunk carries no kind (the axis is absent)", l)
			}
			if l.Cosine == 0.5 && l.Lexical != 0 {
				t.Fatalf("file line %+v: the notes chunk carries no query token — want coverage 0", l)
			}
		default:
			t.Fatalf("line %+v: leg %s is not wired (no stream row expected)", l, l.Leg)
		}
	}
	if conv != 4 || file != 4 {
		t.Fatalf("stream lines: conversation=%d file=%d, want 4/4 (2 candidates x 2 floors)", conv, file)
	}
	for _, l := range lines {
		if l.FloorPass != (l.Fused >= l.Floor) {
			t.Fatalf("line %+v: floor_pass = %v, want fused %v vs floor %v", l, l.FloorPass, l.Fused, l.Floor)
		}
		if !l.FloorPass && l.Rank != 0 {
			t.Fatalf("line %+v: a floor-excluded candidate carries rank %d, want 0", l, l.Rank)
		}
	}
}
