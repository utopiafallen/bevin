package agent

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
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
// DAY ONE: the initial table reproduces today's scoring exactly — a
// raw-cosine leg under {Cosine:1} IS the raw cosine — so wiring a leg
// is behavior-neutral. The per-kind calibration (the next commit, fit
// from the stream below) changes the ROWS and adds the transforms; the
// mechanism is stable.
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

// rankTable — the initial rows. {Cosine:1} on a cosine leg is today's
// raw-cosine passthrough; the other channels are 0 until a leg computes
// them (the lexical channel lands with the file leg's name/path
// coverage; the memory leg's blend lands with its wiring). The file
// row splits by unit kind at calibration time (the kind tag is logged
// from day one — the data the split is fit on).
var rankTable = map[string]RankWeights{
	RankLegWorkspace:    {Cosine: 1},
	RankLegFile:         {Cosine: 1},
	RankLegConversation: {Cosine: 1},
	RankLegMemory:       {Cosine: 1},
	RankLegVault:        {Cosine: 1},
	RankLegSkill:        {Cosine: 1},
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

// Rank fuses one candidate under a leg's row: the weighted channels +
// the candidate's extras.
func Rank(w RankWeights, c RankCandidate) float64 {
	return w.Cosine*c.Cosine + w.Lexical*c.Lexical + c.Extras
}

// rankSearchLeg fuses one leg's candidates under the leg's table row,
// in the order they were given (the index's cosine order — the fused
// order under every single-channel row; a leg re-sorts on the fused
// score once its second channel lands) and logs the run for the
// calibration pass at the SURFACE's floor: 0 on the explicit search
// surface (the per-leg top-N is the recall contract), the nudge's
// 0.75/0.85 on the nudge surface. Day-one the fused score IS the raw
// cosine, so the logged floor verdict reproduces the surface's own
// gate exactly.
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
// back onto the hits.
func (a *Agent) rankFileLeg(handle, query string, hits []FileHit) {
	cands := make([]RankCandidate, len(hits))
	for i, h := range hits {
		cands[i] = RankCandidate{Cosine: h.Score, Kind: h.Unit}
	}
	// 0 — the explicit search surface's floor (the top-N recall
	// contract; the nudge surface passes its own threshold).
	ranked := a.rankSearchLeg(handle, RankLegFile, query, 0, cands)
	for i := range hits {
		hits[i].Score = ranked[i].Fused
	}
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
