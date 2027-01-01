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
	Perf("turn.done", "handle", "u1", "conv", "c1", "model", "m1", "total_ms", 1000, "queue_wait_ms", 100, "first_delta_ms", 300, "model_ms", 800, "tool_ms", 50, "compact_ms", 10, "status", "ok")
	Perf("model.call", "handle", "u1", "conv", "c1", "iter", 0, "model", "m1", "first_delta_ms", 300, "total_ms", 800, "status", "ok")
	Perf("tool.slow", "handle", "u1", "conv", "c1", "name", "exec", "total_ms", 6000, "ok", true)
	Perf("turn.done", "handle", "u2", "conv", "c2", "model", "m1", "total_ms", 3000, "queue_wait_ms", 2000, "first_delta_ms", 900, "model_ms", 2500, "tool_ms", 400, "compact_ms", 0, "status", "error", "err", "boom")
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
	if sum.ModelCall.Avg != 800 || sum.ModelFirst.Avg != 300 {
		t.Fatalf("model call stats = %+v / %+v", sum.ModelCall, sum.ModelFirst)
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
