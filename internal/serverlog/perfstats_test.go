package serverlog

import (
	"testing"
)

// TestTimingSummaryReadsCurrentFile writes a mix of perf lines
// through the real logger and asserts the dashboard aggregates:
// phase stats over turn.done, model.call stats, the slow-tool tail,
// and the recent turns newest-first. TimingSummary reads the current
// file, so it is called while the handle is still open.
func TestTimingSummaryReadsCurrentFile(t *testing.T) {
	dir := t.TempDir()
	h, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()
	Perf("turn.scheduled", "handle", "u1", "conv", "c1", "model", "m1", "total_ms", 1000, "lock_wait_ms", 0, "queue_wait_ms", 100, "run_ms", 900, "status", "ok")
	Perf("turn.done", "handle", "u1", "conv", "c1", "model", "m1", "total_ms", 1000, "setup_ms", 20, "store_ms", 5, "queue_ms", 2, "persist_ms", 10, "skill_ms", 3, "first_delta_ms", 300, "model_ms", 800, "tool_ms", 50, "compact_ms", 10, "status", "ok")
	Perf("model.call", "handle", "u1", "conv", "c1", "iter", 0, "model", "m1", "first_delta_ms", 300, "prefill_ms", 300, "total_ms", 800, "decode_ms", 500, "status", "ok", "prompt_tokens", 10, "completion_tokens", 25, "tok_per_sec", 50, "prompt_ms", 280, "predicted_ms", 480, "prompt_n", 10, "predicted_n", 25)
	Perf("kv.check", "conv", "c1", "slot", 0, "ratio", 0.95, "ok", true, "check_ms", 12)
	Perf("kv.check", "conv", "c1", "slot", 0, "ratio", 0.4, "ok", true, "check_ms", 9)
	Perf("kv.restore", "conv", "c1", "slot", 0, "kind", "conversation", "reason", "ratio_below_threshold", "total_ms", 1400, "ok", true)
	Perf("tool.slow", "handle", "u1", "conv", "c1", "name", "exec", "total_ms", 6000, "ok", true)
	Perf("turn.scheduled", "handle", "u2", "conv", "c2", "model", "m1", "total_ms", 3000, "lock_wait_ms", 0, "queue_wait_ms", 2000, "run_ms", 1000, "status", "error", "err", "boom")
	Perf("turn.done", "handle", "u2", "conv", "c2", "model", "m1", "total_ms", 3000, "setup_ms", 40, "store_ms", 10, "queue_ms", 4, "persist_ms", 20, "skill_ms", 6, "first_delta_ms", 900, "model_ms", 2500, "tool_ms", 400, "compact_ms", 0, "status", "error", "err", "boom")
	sum, err := TimingSummary()
	if err != nil {
		t.Fatalf("TimingSummary: %v", err)
	}
	if sum.Turns != 2 || sum.ModelCalls != 1 {
		t.Fatalf("turns=%d model_calls=%d, want 2/1", sum.Turns, sum.ModelCalls)
	}
	if sum.Total.Count != 2 || sum.Total.Avg != 2000 || sum.Total.P95 != 3000 || sum.Total.Max != 3000 {
		t.Fatalf("total stat = %+v, want count 2 avg 2000 p95/max 3000", sum.Total)
	}
	if sum.QueueWait.Avg != 1050 || sum.FirstDelta.Avg != 600 {
		t.Fatalf("queue_wait avg=%d first_delta avg=%d, want 1050/600", sum.QueueWait.Avg, sum.FirstDelta.Avg)
	}
	if sum.ModelCall.Avg != 800 || sum.Prefill.Avg != 300 || sum.Decode.Avg != 500 {
		t.Fatalf("model call stats = %+v / %+v / %+v", sum.ModelCall, sum.Prefill, sum.Decode)
	}
	if sum.TokPerSec.Avg != 50 || sum.PromptMS.Avg != 280 || sum.PredictedMS.Avg != 480 {
		t.Fatalf("tok/prompt/predicted = %+v / %+v / %+v", sum.TokPerSec, sum.PromptMS, sum.PredictedMS)
	}
	if sum.Setup.Avg != 30 || sum.Store.Avg != 7 || sum.Persist.Avg != 15 || sum.Skill.Avg != 4 {
		t.Fatalf("setup sub-phases = %+v / %+v / %+v / %+v", sum.Setup, sum.Store, sum.Persist, sum.Skill)
	}
	if sum.QueueWait.Avg != 1050 || sum.LockWait.Count != 2 {
		t.Fatalf("scheduled waits = %+v / %+v, want queue avg 1050, 2 lock waits", sum.QueueWait, sum.LockWait)
	}
	if sum.KVChecks != 2 || sum.KVRestores != 1 || sum.KVRestore.Avg != 1400 || sum.KVHitRate != 0.5 {
		t.Fatalf("kv = checks %d restores %d restore avg %d hit rate %v, want 2/1/1400/0.5",
			sum.KVChecks, sum.KVRestores, sum.KVRestore.Avg, sum.KVHitRate)
	}
	if len(sum.SlowTools) != 1 || sum.SlowTools[0].Name != "exec" || sum.SlowTools[0].TotalMS != 6000 {
		t.Fatalf("slow_tools = %+v", sum.SlowTools)
	}
	if len(sum.Recent) != 2 || sum.Recent[0].Conv != "c2" || sum.Recent[1].Conv != "c1" {
		t.Fatalf("recent = %+v, want c2 then c1 (newest first)", sum.Recent)
	}
	if sum.Recent[0].Status != "error" {
		t.Fatalf("recent[0].status = %q, want error", sum.Recent[0].Status)
	}
}

func TestTimingSummaryNoLogOpen(t *testing.T) {
	// No Current() handle (tests that never Open): an empty summary,
	// not an error — the dashboard shows "no timing recorded yet".
	sum, err := TimingSummary()
	if err != nil {
		t.Fatalf("TimingSummary: %v", err)
	}
	if sum.Turns != 0 || sum.File != "" {
		t.Fatalf("summary = %+v, want empty", sum)
	}
}

func TestParsePerfFieldsQuoted(t *testing.T) {
	f := parsePerfFields(`perf event=turn.done handle=u1 conv=c1 model="a b" err="say \"hi\"" total_ms=42 status=error`)
	if f["model"] != "a b" || f["err"] != `say "hi"` || f["total_ms"] != "42" {
		t.Fatalf("fields = %v", f)
	}
}
