package agent

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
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
// Two channels are live: the per-kind cosine calibration (kindCal,
// below) maps each kind's raw cosine onto the shared text-calibrated
// scale, and the lexical channel (query-token coverage — the file and
// conversation rows carry rankLexicalWeight) carries the exact-term
// signal the cosine cannot. The mechanism is stable; the table rows
// and the fits are what the stream below keeps re-fitting.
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
// passthrough on the calibrated scale; the file and conversation rows
// carry the LEXICAL channel (rankLexicalWeight — query-token coverage,
// the exact-term signal); the other rows' channels stay 0 until those
// legs compute them (the memory leg's blend lands with its wiring).
// The file leg's per-kind split is the kindCal table below (a
// transform of the cosine channel, not a row weight — an affine has an
// offset a weight can't carry).
var rankTable = map[string]RankWeights{
	RankLegWorkspace:    {Cosine: 1},
	RankLegFile:         {Cosine: 1, Lexical: rankLexicalWeight},
	RankLegConversation: {Cosine: 1, Lexical: rankLexicalWeight},
	RankLegMemory:       {Cosine: 1},
	RankLegVault:        {Cosine: 1},
	RankLegSkill:        {Cosine: 1},
}

// rankLexicalWeight — the lexical channel's day-one weight (the
// search-scoring doc's "query-token coverage in the chunk"). 0.10 =
// the memory ranker's established lexical magnitude (memWfts — the
// +0.10 FTS bonus in its blend): a FULL-coverage match (every
// significant query token in the content) adds what a word match adds
// there. The shift is bounded (+0.10 ceiling; most content covers a
// fraction of a multi-token query, so typically far less) and the
// floors it touches are re-fittable from the stream — the instrument
// logs the raw channel alongside the fused score, the calibration pass
// re-fits the weight and floors the way it re-fits the kindCal rows.
const rankLexicalWeight = 0.10

// kindCal — the per-unit-kind cosine calibration (the calibration
// pass's FIT — the search-scoring doc's LIVE-lecture-probe fit): the
// monotone affine a·c+b that maps each unit kind's raw cosine onto the
// shared (text-chunk-calibrated) scale. text-chunk (docx/pdf text
// units) and "" (plain-text files — the IndexFile path writes no unit
// payload) are the ANCHOR: identity, deliberately absent.
//
// Fit anchors (2026-12-15; the video-frames row re-fitted 2026-12-18
// when frame units first appeared in negative-query log lines — the
// instrument keeps logging the raw cosine, so the fit is re-runnable
// as the stream grows):
//
//	audio-window  raw 0.585  (a negative-query median)      -> 0.58
//	             raw 0.6989 (the Q1 top on-topic window —
//	             the eigenvector-computation segment; the GT
//	             definition window is 0.6969, one slot below) -> 0.75
//	video-frames  raw 0.5691 (the measured negative median —
//	             the limit-25 negative probe, n=13, band
//	             0.5652-0.5754; the 12-15 anchor was an audio
//	             proxy, the negative recall carried no frames) -> 0.58
//	             raw 0.7044 (the max frame inside a GT range —
//	             the characteristic-polynomial segment, pure
//	             content)                                   -> 0.75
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
	UnitVideoFrames:  {a: 1.257092962172446, b: -0.1354439120614669},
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

// The LEXICAL channel — the search-scoring doc's "query-token coverage
// in the chunk": the fraction of the query's distinct SIGNIFICANT
// tokens that the content carries. It is the exact-term signal the
// cosine channel cannot give — a rare verbatim identifier (a function
// name, a code tag like roleTask) matches itself and nothing else —
// the designed fix for the rare-term query shape (the conv-leg case
// study, the search-scoring doc).
//
// Tokenization is [a-z0-9]+ runs, case-folded: identifiers match their
// verbatim spelling and nothing else ("roleTask" ≠ "role task" — the
// compound is the identifier; split-spelling coverage is the cosine
// channel's). Significance drops the STOPWORDS — the function words
// that appear in nearly every text (a query of pure function words
// carries no lexical signal). The list is conservative: function
// words, pronouns, interrogatives, modals. Extend, never trim, as the
// stream shows a word earning its keep.
var lexStopwords = func() map[string]bool {
	m := map[string]bool{}
	for _, t := range strings.Fields(`a after above also am an and are as at be because been before below being between both but by can cannot could did do does doing down during each few for from further had has have having he her here hers him his how i if in into is it its itself just me may might more most my must myself no nor none not now of off on once only or other our ours out over own same she shall should so some such than that the their theirs them themselves then there these they this those through to too under until up upon us very was we were what when where which while who whom whose why will with would you your yours`) {
		m[t] = true
	}
	return m
}()

// lexTokens — the text's [a-z0-9]+ runs, case-folded, deduped in
// first-seen order (the coverage's denominator wants distinct tokens;
// the order keeps the function deterministic).
func lexTokens(s string) []string {
	var out []string
	seen := map[string]bool{}
	start := -1
	flush := func(end int) {
		t := strings.ToLower(s[start:end])
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for i := range s {
		r := rune(s[i])
		isTok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if isTok {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			flush(i)
			start = -1
		}
	}
	if start >= 0 {
		flush(len(s))
	}
	return out
}

// lexicalCoverage — the LEXICAL channel value for one (query, content)
// pair: |significant query tokens ∩ content tokens| / |significant
// query tokens| — [0,1]. 0 when the query carries no significant
// tokens (an all-stopword query has no lexical signal) or the content
// is empty (nothing to cover against).
func lexicalCoverage(query, content string) float64 {
	q := make([]string, 0, 8)
	for _, t := range lexTokens(query) {
		if !lexStopwords[t] {
			q = append(q, t)
		}
	}
	if len(q) == 0 || content == "" {
		return 0
	}
	cs := make(map[string]bool, len(q)*2)
	for _, t := range lexTokens(content) {
		cs[t] = true
	}
	hit := 0
	for _, t := range q {
		if cs[t] {
			hit++
		}
	}
	return float64(hit) / float64(len(q))
}

// RankCandidate is one candidate of a leg run: its raw channels (the
// cosine — every leg's native score; the lexical coverage — query-
// token coverage, computed by the file and conversation legs, 0
// elsewhere) and the leg's scalar extras (0 on day one). Kind is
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
// affine, identity for a kind without a row; the lexical coverage, 0
// on a leg without the channel) + the candidate's extras, clamped to
// the score space [0,1] (a candidate carrying both live channels at
// full can overshoot once the table weights sum past one). The
// candidate's Cosine and Lexical fields stay RAW: the instrument logs
// them as the calibration's re-fit input.
func Rank(w RankWeights, c RankCandidate) float64 {
	v := w.Cosine*calibrateKind(c.Kind, c.Cosine) + w.Lexical*c.Lexical + c.Extras
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// rankSearchLeg fuses one leg's candidates under the leg's table row,
// in the order they were given (the index's cosine order — the fused
// order only where the channels preserve it; the explicit-search legs
// re-sort on the fused score where the order is consumed: the file
// leg mixes kinds, and the conv leg's lexical channel reorders within
// its kind) and logs the run for the
// calibration pass at the SURFACE's floor: 0 on the explicit search
// surface (the per-leg top-N is the recall contract), the nudge's
// 0.75/0.85 on the nudge surface. The logged floor verdict is the
// surface's own gate — the nudge gates on the FUSED score: a fitted
// row moves that leg's gate onto the shared scale (the conv leg gates
// at fused 0.75/0.85); a candidate's fused is its (calibrated) cosine
// + its lexical share — the gate is the fused score, whatever
// channels the leg carries.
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
// scale (the per-kind calibrated cosine + the lexical coverage), and
// the render orders by it (a media hit the calibration lifted onto
// the text scale ranks where a text hit of the same fused strength
// would; a name/path that covers the query's verbatim terms outranks
// a warmer cosine that lacks them — stable, so the index's cosine
// order breaks ties).
func (a *Agent) rankFileLeg(handle, query string, hits []FileHit) {
	cands := make([]RankCandidate, len(hits))
	for i, h := range hits {
		cands[i] = RankCandidate{
			Cosine:  h.Score,
			Kind:    h.Unit,
			Lexical: lexicalCoverage(query, fileLexText(h)),
		}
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

// fileLexText — the file leg's lexical content: the unit's text + the
// file's name + path (the design's "lexical coverage over the unit's
// text + name/path token terms"). A media unit carries no content
// text (its payload's content is empty — the unit embeds only the
// title|path prefix), so for a media unit this IS the name/path-only
// coverage the design specifies.
func fileLexText(h FileHit) string {
	return h.Content + " " + h.Name + " " + h.Path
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
