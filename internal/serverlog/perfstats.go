package serverlog

import (
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// TimingStats aggregates the structured perf lines of the currently
// open startup log file for the admin Overview's timing card. It is a
// read-time aggregation over the file the server already writes — no
// separate metrics store, so the card survives restarts and always
// matches what the Logs page shows. The window is the tail of the
// current file (maxTailBytes); an empty summary means no perf lines
// have landed yet, not an error.
type TimingStats struct {
	File         string       `json:"file"`
	LinesScanned int          `json:"lines_scanned"`
	Turns        int          `json:"turns"` // turn.done lines in the window
	Total        Stat         `json:"total_ms"`
	Setup        Stat         `json:"setup_ms"`
	Store        Stat         `json:"store_ms"`
	Queue        Stat         `json:"queue_ms"`
	Persist      Stat         `json:"persist_ms"`
	Skill        Stat         `json:"skill_ms"`
	LockWait     Stat         `json:"lock_wait_ms"` // turn.scheduled
	QueueWait    Stat         `json:"queue_wait_ms"` // turn.scheduled
	FirstDelta   Stat         `json:"first_delta_ms"`
	Model        Stat         `json:"model_ms"`
	Tool         Stat         `json:"tool_ms"`
	Compact      Stat         `json:"compact_ms"`
	ModelCalls   int          `json:"model_calls"`
	ModelCall    Stat         `json:"model_call_ms"`
	Prefill      Stat         `json:"prefill_ms"` // model.call, call-relative first delta
	Decode       Stat         `json:"decode_ms"`  // model.call
	TokPerSec    Stat         `json:"tok_per_sec"`
	PromptMS     Stat         `json:"prompt_ms"`     // backend prefill (llama.cpp)
	PredictedMS  Stat         `json:"predicted_ms"`  // backend decode (llama.cpp)
	KVChecks     int          `json:"kv_checks"`
	KVCheck      Stat         `json:"kv_check_ms"`
	KVRestores   int          `json:"kv_restores"`
	KVRestore    Stat         `json:"kv_restore_ms"`
	KVHitRate    float64      `json:"kv_hit_rate"` // fraction of kv.check reusing the slot cache
	SlowTools    []SlowTool   `json:"slow_tools"`  // last 5 tool.slow lines, oldest first
	Recent       []RecentTurn `json:"recent"`      // last 8 turn.done lines, newest first
}

type Stat struct {
	Count int   `json:"count"`
	Avg   int64 `json:"avg"`
	P95   int64 `json:"p95"`
	Max   int64 `json:"max"`
}

type SlowTool struct {
	TS      time.Time `json:"ts"`
	Handle  string    `json:"handle"`
	Conv    string    `json:"conv"`
	Name    string    `json:"name"`
	TotalMS int64     `json:"total_ms"`
	OK      bool      `json:"ok"`
}

type RecentTurn struct {
	TS          time.Time `json:"ts"`
	Handle      string    `json:"handle"`
	Conv        string    `json:"conv"`
	Model       string    `json:"model"`
	TotalMS     int64     `json:"total_ms"`
	QueueWaitMS int64     `json:"queue_wait_ms"`
	FirstDelta  int64     `json:"first_delta_ms"`
	Status      string    `json:"status"`
}

func TimingSummary() (TimingStats, error) {
	var sum TimingStats
	h := Current()
	if h == nil {
		return sum, nil
	}
	sum.File = baseNameOf(h.Path)
	f, err := os.Open(h.Path)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return sum, err
	}
	data, err := tailBytes(f, fi.Size())
	if err != nil {
		return sum, err
	}
	raw := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	vals := map[string][]int64{
		"total_ms": {}, "setup_ms": {}, "store_ms": {}, "queue_ms": {},
		"persist_ms": {}, "skill_ms": {}, "first_delta_ms": {},
		"model_ms": {}, "tool_ms": {}, "compact_ms": {},
		"lock_wait_ms": {}, "queue_wait_ms": {},
		"model_call_ms": {}, "prefill_ms": {}, "decode_ms": {},
		"tok_per_sec": {}, "prompt_ms": {}, "predicted_ms": {},
		"kv_check_ms": {}, "kv_restore_ms": {},
	}
	kvHits := 0
	for _, line := range raw {
		if line == "" {
			continue
		}
		sum.LinesScanned++
		ts, msg := splitLogPrefix(line)
		if !strings.HasPrefix(msg, "perf ") {
			continue
		}
		fields := parsePerfFields(msg)
		switch fields["event"] {
		case "turn.scheduled":
			for _, k := range []string{"lock_wait_ms", "queue_wait_ms"} {
				if v, ok := intField(fields, k); ok {
					vals[k] = append(vals[k], v)
				}
			}
		case "turn.done":
			sum.Turns++
			for _, k := range []string{"total_ms", "setup_ms", "store_ms", "queue_ms", "persist_ms", "skill_ms", "first_delta_ms", "model_ms", "tool_ms", "compact_ms"} {
				if v, ok := intField(fields, k); ok {
					vals[k] = append(vals[k], v)
				}
			}
			sum.Recent = append(sum.Recent, RecentTurn{
				TS: ts, Handle: fields["handle"], Conv: fields["conv"], Model: fields["model"],
				TotalMS: intOr(fields, "total_ms"), QueueWaitMS: intOr(fields, "queue_wait_ms"),
				FirstDelta: intOr(fields, "first_delta_ms"), Status: fields["status"],
			})
		case "model.call":
			sum.ModelCalls++
			for _, k := range []string{"prefill_ms", "decode_ms", "tok_per_sec", "prompt_ms", "predicted_ms"} {
				if v, ok := intField(fields, k); ok {
					vals[k] = append(vals[k], v)
				}
			}
			// The call's total aggregates under its own key, not the
			// turn's total_ms.
			if v, ok := intField(fields, "total_ms"); ok {
				vals["model_call_ms"] = append(vals["model_call_ms"], v)
			}
		case "kv.check":
			sum.KVChecks++
			if v, ok := intField(fields, "check_ms"); ok {
				vals["kv_check_ms"] = append(vals["kv_check_ms"], v)
			}
			// A hit reuses the slot's in-memory cache (no restore) —
			// the provider's cacheHitThreshold (0.8).
			if fields["ok"] == "true" {
				if r, err := strconv.ParseFloat(fields["ratio"], 64); err == nil && r > 0.8 {
					kvHits++
				}
			}
		case "kv.restore":
			sum.KVRestores++
			if v, ok := intField(fields, "total_ms"); ok {
				vals["kv_restore_ms"] = append(vals["kv_restore_ms"], v)
			}
		case "tool.slow":
			sum.SlowTools = append(sum.SlowTools, SlowTool{
				TS: ts, Handle: fields["handle"], Conv: fields["conv"], Name: fields["name"],
				TotalMS: intOr(fields, "total_ms"), OK: fields["ok"] == "true",
			})
		}
	}
	sum.Total = summarize(vals["total_ms"])
	sum.Setup = summarize(vals["setup_ms"])
	sum.Store = summarize(vals["store_ms"])
	sum.Queue = summarize(vals["queue_ms"])
	sum.Persist = summarize(vals["persist_ms"])
	sum.Skill = summarize(vals["skill_ms"])
	sum.LockWait = summarize(vals["lock_wait_ms"])
	sum.QueueWait = summarize(vals["queue_wait_ms"])
	sum.FirstDelta = summarize(vals["first_delta_ms"])
	sum.Model = summarize(vals["model_ms"])
	sum.Tool = summarize(vals["tool_ms"])
	sum.Compact = summarize(vals["compact_ms"])
	sum.ModelCall = summarize(vals["model_call_ms"])
	sum.Prefill = summarize(vals["prefill_ms"])
	sum.Decode = summarize(vals["decode_ms"])
	sum.TokPerSec = summarize(vals["tok_per_sec"])
	sum.PromptMS = summarize(vals["prompt_ms"])
	sum.PredictedMS = summarize(vals["predicted_ms"])
	sum.KVCheck = summarize(vals["kv_check_ms"])
	sum.KVRestore = summarize(vals["kv_restore_ms"])
	if sum.KVChecks > 0 {
		sum.KVHitRate = float64(kvHits) / float64(sum.KVChecks)
	}
	if len(sum.SlowTools) > 5 {
		sum.SlowTools = sum.SlowTools[len(sum.SlowTools)-5:]
	}
	if len(sum.Recent) > 8 {
		sum.Recent = sum.Recent[len(sum.Recent)-8:]
	}
	// Newest first for the dashboard table.
	for i, j := 0, len(sum.Recent)-1; i < j; i, j = i+1, j-1 {
		sum.Recent[i], sum.Recent[j] = sum.Recent[j], sum.Recent[i]
	}
	return sum, nil
}

func summarize(xs []int64) Stat {
	if len(xs) == 0 {
		return Stat{}
	}
	sorted := append([]int64(nil), xs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var sum int64
	for _, x := range xs {
		sum += x
	}
	// Nearest-rank p95: the value at ceil(0.95*n), clamped to the max.
	idx := (95*len(sorted) + 99) / 100
	if idx > len(sorted) {
		idx = len(sorted)
	}
	return Stat{Count: len(xs), Avg: sum / int64(len(xs)), P95: sorted[idx-1], Max: sorted[len(sorted)-1]}
}

// parsePerfFields parses a `perf event=... key=value ...` message into
// a field map, honoring strconv.Quote'd values. Malformed tokens are
// skipped; the event field is always present on a well-formed line.
func parsePerfFields(msg string) map[string]string {
	fields := map[string]string{}
	rest := strings.TrimPrefix(msg, "perf ")
	for len(rest) > 0 {
		eq := strings.IndexByte(rest, '=')
		if eq < 0 {
			break
		}
		key := rest[:eq]
		rest = rest[eq+1:]
		var val string
		if strings.HasPrefix(rest, `"`) {
			end := 1
			for end < len(rest) && rest[end] != '"' {
				if rest[end] == '\\' {
					end++
				}
				end++
			}
			if end >= len(rest) {
				break
			}
			if unq, err := strconv.Unquote(rest[:end+1]); err == nil {
				val = unq
			} else {
				val = rest[:end+1]
			}
			rest = rest[end+1:]
		} else {
			if sp := strings.IndexByte(rest, ' '); sp < 0 {
				val, rest = rest, ""
			} else {
				val, rest = rest[:sp], rest[sp:]
			}
		}
		fields[key] = val
		rest = strings.TrimPrefix(rest, " ")
	}
	return fields
}

func intField(fields map[string]string, key string) (int64, bool) {
	v, ok := fields[key]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil
}

func intOr(fields map[string]string, key string) int64 {
	if v, ok := intField(fields, key); ok {
		return v
	}
	return 0
}

func baseNameOf(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' || path[i] == '\\' {
			return path[i+1:]
		}
	}
	return path
}

// tailBytes reads the last maxTailBytes of an open file (the whole
// file when smaller). A partial first line in the window is dropped
// by the caller's split (it is the line straddling the window).
func tailBytes(f *os.File, size int64) ([]byte, error) {
	if size > maxTailBytes {
		if _, err := f.Seek(-maxTailBytes, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(f)
}
