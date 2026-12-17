package agent

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// The unified ranker (the design's SHARED RANKER — the search-scoring
// doc): ONE fusion over every search leg. Each leg's candidates carry
// their raw channels — the cosine, [0,1] (every leg already computes
// raw cosines, so the legs share one score space); the leg's table row
// (RankWeights) sets how the channels count; the candidate's extras add
// the leg's per-candidate scalars (the memory confidence/staleness, the
// vault keyword-first, …). The fused score is what a floor gates and
// the render orders by.
//
// The table is still day-one ({Cosine:1} everywhere — the lexical
// channel lands when a leg computes it), but the per-kind calibration
// is IN: the file leg's unit kinds carry a fitted monotone affine
// (kindCal, below) that maps each kind's raw cosine onto the shared
// text-calibrated scale. The mechanism is stable; the table rows and
// the fit are what the stream below keeps re-fitting.
//
// The ranker carries the calibration INSTRUMENT with it: every leg run
// logs one JSONL line per candidate (ranklog.jsonl in the user's data
// dir) — the raw channels, the kind tag, the leg, the query, the fused
// score, the floor verdict, the rank. That stream is the calibration
// pass's input (the COLLECT phase).

// Rank legs — the rows of the per-leg weight table (the six search
// legs; the profile and workspace-name legs are lexical-only and stay
// outside the ranker until they earn a score).
const (
	RankLegWorkspace    = "workspace"
	RankLegFile         = "file"
	RankLegConversation = "conversation"
	RankLegMemory       = "memory"
	RankLegVault        = "vault"
	RankLegSkill        = "skill"
)

// RankWeights is one leg's table row: the per-channel weights (the
// channels are [0,1] — the raw cosine, the lexical coverage; the
// extras ride on top, unweighted).
type RankWeights struct {
	Cosine  float64
	Lexical float64
}

// rankTable — the rows. {Cosine:1} on a cosine leg is the raw-cosine
// passthrough; the other channels are 0 until a leg computes them (the
// lexical channel lands with the file leg's name/path coverage; the
// memory leg's blend lands with its wiring). The file leg's per-kind
// split is the kindCal table below (a transform of the cosine channel,
// not a row weight — an affine has an offset a weight can't carry).
var rankTable = map[string]RankWeights{
	RankLegWorkspace:    {Cosine: 1},
	RankLegFile:         {Cosine: 1},
	RankLegConversation: {Cosine: 1},
	RankLegMemory:       {Cosine: 1},
	RankLegVault:        {Cosine: 1},
	RankLegSkill:        {Cosine: 1},
}

// kindCal — the per-unit-kind cosine calibration (the calibration
// pass's FIT — the search-scoring doc's LIVE-lecture-probe fit): the
// monotone affine a·c+b that maps each unit kind's raw cosine onto the
// shared (text-chunk-calibrated) scale. text-chunk and "" (a pre-unit
// legacy point) are the ANCHOR: identity, deliberately absent.
//
// Fit anchors (2026-12-15; the instrument keeps logging the raw
// cosine, so the fit is re-runnable as the stream grows):
//
//	audio-window  raw 0.585  (a negative-query median)      -> 0.58
//	             raw 0.6989 (the GT-window medians' median) -> 0.75
//	video-frames  raw 0.585  (the audio proxy — the negative
//	             query's recall carried no frame units)     -> 0.58
//	             raw 0.7018 (the GT-window medians' median) -> 0.75
//	image         raw 0.601  (a negative-query max)         -> 0.58
//	             raw 0.793  (the GT hit)                    -> 0.75
//	conversation  percentile alignment to the measured text
//	             reference (no clean negative baseline exists —
//	             the negative query recalled no conversation
//	             points), 2026-12-17 clean stream:
//	             raw p50 0.73260580 -> text p50 0.69459414
//	             raw p90 0.76572096 -> text p90 0.73114336
//
// 0.58 = the text-chunk negative level, 0.75 = the text operating
// point (the nudge's user floor passes ~1 hit per typical query). The
// fitted slopes are all > 0 — the transform is monotone: it reorders
// nothing WITHIN a kind, it only aligns the kinds' scales.
// KindConversation is the conversation leg's calibration scale tag. A
// conversation's message points are a distinct cosine distribution
// (short messages run hotter than file chunks — the measured conv p50
// 0.7326 vs text 0.6946), so the leg carries its own fitted affine onto
// the shared text scale (a kindCal row, below). The file leg's
// text-chunk points stay the identity anchor.
const KindConversation = "conversation"

type kindCalRow struct{ a, b float64 }

var kindCal = map[string]kindCalRow{
	UnitAudioWindow:  {a: 1.4925373134328361, b: -0.2931343283582091},
	UnitVideoFrames:  {a: 1.4554794520547947, b: -0.27145547945205484},
	UnitImage:        {a: 0.8854166666666666, b: 0.04786458333333332},
	KindConversation: {a: 1.1037005407795104, b: -0.11398327763820582},
}

// calibrateKind maps one unit kind's raw cosine onto the shared scale
// (the fitted monotone affine, clamped to the cosine scale [0,1]);
// identity for text-chunk and a missing kind (the anchor the fit is
// made against).
func calibrateKind(kind string, c float64) float64 {
	k, ok := kindCal[kind]
	if !ok {
		return c
	}
	v := k.a*c + k.b
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// RankCandidate is one candidate of a leg run: its raw channels (the
// cosine — every leg's native score; the lexical coverage, 0 until the
// leg computes it) and the leg's scalar extras (0 on day one). Kind is
// the file leg's unit kind (the Unit* constants) — the axis the
// per-kind calibration splits on; "" for a leg without the axis.
type RankCandidate struct {
	Kind    string
	Cosine  float64
	Lexical float64
	Extras  float64
	Fused   float64 // Rank()'s output — filled by rankSearchLeg
}

// Rank fuses one candidate under a leg's row: the weighted channels
// (the cosine channel on its CALIBRATED scale — the per-unit-kind
// affine, identity for a kind without a row) + the candidate's extras.
// The candidate's Cosine field stays RAW: the instrument logs it as
// the calibration's re-fit input.
func Rank(w RankWeights, c RankCandidate) float64 {
	return w.Cosine*calibrateKind(c.Kind, c.Cosine) + w.Lexical*c.Lexical + c.Extras
}

// rankSearchLeg fuses one leg's candidates under the leg's table row,
// in the order they were given (the index's cosine order — a
// single-kind leg's fused order is the same order under its fitted
// affine; the file leg, which mixes kinds, re-sorts on the fused
// score in rankFileLeg, where the order is consumed) and logs the run
// for the
// calibration pass at the SURFACE's floor: 0 on the explicit search
// surface (the per-leg top-N is the recall contract), the nudge's
// 0.75/0.85 on the nudge surface. The logged floor verdict is the
// surface's own gate — the nudge gates on the FUSED score: a fitted
// row moves that leg's gate onto the shared scale (the conv leg gates
// at fused 0.75/0.85), a kind-less candidate's fused is its raw, so a
// leg without a row is gated unchanged.
func (a *Agent) rankSearchLeg(handle, leg, query string, floor float64, cands []RankCandidate) []RankCandidate {
	w := rankTable[leg]
	for i := range cands {
		cands[i].Fused = Rank(w, cands[i])
	}
	a.logRank(handle, leg, query, floor, cands)
	return cands
}

// rankFileLeg runs the file-content leg's hits through the ranker
// under the file row — the leg whose candidates carry the unit-kind
// axis (the payload's unit: text-chunk / image / audio-window /
// video-frames; "" on a pre-unit point) — and carries the fused score
// back onto the hits, in FUSED order: the fused score is the shared
// scale (the per-kind calibrated cosine), and the render orders by it
// (a media hit the calibration lifted onto the text scale ranks where
// a text hit of the same fused strength would — stable, so the index's
// cosine order breaks ties).
func (a *Agent) rankFileLeg(handle, query string, hits []FileHit) {
	cands := make([]RankCandidate, len(hits))
	for i, h := range hits {
		cands[i] = RankCandidate{Cosine: h.Score, Kind: h.Unit}
	}
	// 0 — the explicit search surface's floor (the top-N recall
	// contract; the nudge surface passes its own threshold).
	ranked := a.rankSearchLeg(handle, RankLegFile, query, 0, cands)
	order := make([]int, len(ranked))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		return ranked[order[i]].Fused > ranked[order[j]].Fused
	})
	sorted := make([]FileHit, len(hits))
	for i, o := range order {
		sorted[i] = hits[o]
		sorted[i].Score = ranked[o].Fused
	}
	copy(hits, sorted)
}

// rankLogLine — one candidate's row in the calibration stream (the raw
// channels + the kind tag + the leg + the query + the fused score +
// the floor verdict + the rank).
type rankLogLine struct {
	TS        string  `json:"ts"`
	Query     string  `json:"query"`
	Leg       string  `json:"leg"`
	Kind      string  `json:"kind,omitempty"`
	Cosine    float64 `json:"cosine"`
	Lexical   float64 `json:"lexical"`
	Extras    float64 `json:"extras"`
	Fused     float64 `json:"fused"`
	Floor     float64 `json:"floor"`
	FloorPass bool    `json:"floor_pass"`
	Rank      int     `json:"rank"` // 1-based among the floor passers; 0 = the floor excluded it
}

// logRank appends the leg run's lines to the user's ranklog.jsonl
// (best-effort — a log failure is a logged line, never a search error).
func (a *Agent) logRank(handle, leg, query string, floor float64, cands []RankCandidate) {
	if len(cands) == 0 {
		return
	}
	var b bytes.Buffer
	pass := 0
	now := time.Now().UTC().Format(time.RFC3339)
	for _, c := range cands {
		ok := c.Fused >= floor
		if ok {
			pass++
		}
		line := rankLogLine{
			TS:      now,
			Query:   query,
			Leg:     leg,
			Kind:    c.Kind,
			Cosine:  c.Cosine,
			Lexical: c.Lexical,
			Extras:  c.Extras,
			Fused:   c.Fused,
			Floor:   floor,
		}
		if ok {
			line.FloorPass = true
			line.Rank = pass
		}
		_ = json.NewEncoder(&b).Encode(line)
	}
	p := a.rankLogPath(handle)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		log.Printf("rank log: mkdir: %v", err)
		return
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Printf("rank log: open: %v", err)
		return
	}
	defer f.Close()
	if _, err := f.Write(b.Bytes()); err != nil {
		log.Printf("rank log: write: %v", err)
	}
}

// rankLogPath — the calibration stream's file: ranklog.jsonl in the
// user's data dir (the users/<handle> root — the same root the
// workspaces live under, so the calibration pass reads it where the
// user's data is).
func (a *Agent) rankLogPath(handle string) string {
	return filepath.Join(a.dataDir, "users", handle, "ranklog.jsonl")
}
