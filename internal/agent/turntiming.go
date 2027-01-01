package agent

import (
	"time"

	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/serverlog"
)

// turnTiming accumulates the phase durations of one runTurn so a chat
// message that "gets stuck in the server" can be located after the
// fact: was it waiting for a slot (runScheduled's queue_wait), the
// pre-call build (history + request), the model's first delta, tool
// execution, or compaction? Every model call and every slow tool
// call emits its own structured perf line as it finishes; the turn's
// deferred summary (logDone) emits one turn.done line with the full
// phase breakdown. Durations are integer milliseconds in the log —
// stable, sortable, and unit-explicit for analytics.
type turnTiming struct {
	start time.Time

	setup         time.Duration // entry → the tool loop's first iteration
	build         time.Duration // history loads + request builds
	model         time.Duration // model calls, summed
	tool          time.Duration // tool execution, summed
	compact       time.Duration // pre/post-turn compaction, summed
	iterations    int
	modelCalls    int
	toolCalls     int
	modelName     string        // the last model that actually ran a call ("" if none)
	firstDelta    time.Duration // turn-relative, first model call's first delta
	firstDeltaSet bool
}

func newTurnTiming() *turnTiming {
	return &turnTiming{start: time.Now()}
}

// markSetup closes the setup phase (user-row persistence, provider
// resolution, queue-head delivery) at the loop's first iteration.
func (t *turnTiming) markSetup() {
	if t.setup == 0 {
		t.setup = time.Since(t.start)
	}
}

func (t *turnTiming) addBuild(d time.Duration)   { t.build += d }
func (t *turnTiming) addCompact(d time.Duration) { t.compact += d }
func (t *turnTiming) addTool(d time.Duration)    { t.tool += d; t.toolCalls++ }

// recordModelCall logs one model call (perf event=model.call) and
// folds it into the turn totals. firstDeltaAbs is the turn-relative
// time of the call's first content delta (text, reasoning, or tool
// fragment); for a non-streaming call it is the call's completion
// time, since the whole response arrives at once. res may be nil on
// error.
func (t *turnTiming) recordModelCall(handle, convID string, iter int, model string, firstDeltaAbs, total time.Duration, res *provider.Result, err error) {
	t.iterations = iter + 1
	t.modelCalls++
	t.modelName = model
	t.model += total
	if !t.firstDeltaSet {
		t.firstDelta, t.firstDeltaSet = firstDeltaAbs, true
	}
	status := "ok"
	var perr any
	if err != nil {
		status = "error"
		perr = err.Error()
	}
	kv := []any{
		"handle", handle, "conv", convID, "iter", iter, "model", model,
		"first_delta_ms", firstDeltaAbs.Milliseconds(), "total_ms", total.Milliseconds(),
		"status", status,
	}
	if res != nil && res.Usage != nil {
		kv = append(kv, "prompt_tokens", res.Usage.PromptTokens, "completion_tokens", res.Usage.CompletionTokens)
	}
	if perr != nil {
		kv = append(kv, "err", perr)
	}
	serverlog.Perf("model.call", kv...)
}

// recordTool folds one tool execution into the turn totals and logs a
// perf line only when it ran long (>5s) — routine tools are visible in
// the turn summary's tool_ms/tool_calls, slow ones get their own line
// naming the tool. Cap-excess calls that never executed do not reach
// here.
func (t *turnTiming) recordTool(handle, convID, name string, d time.Duration, ok bool) {
	t.addTool(d)
	if d > 5*time.Second {
		serverlog.Perf("tool.slow", "handle", handle, "conv", convID, "name", name, "total_ms", d.Milliseconds(), "ok", ok)
	}
}

// logDone emits the turn's one summary line (perf event=turn.done)
// with the full phase breakdown. model names the model that actually
// ran (the last call's), falling back to fallbackModel (the pin) when
// no call ran. status is "ok" or "error"; err is non-nil exactly when
// status is "error".
func (t *turnTiming) logDone(handle, convID, fallbackModel, status string, err error, replyChars int) {
	model := t.modelName
	if model == "" {
		model = fallbackModel
	}
	firstDelta := int64(0)
	if t.firstDeltaSet {
		firstDelta = t.firstDelta.Milliseconds()
	}
	kv := []any{
		"handle", handle, "conv", convID, "model", model,
		"total_ms", time.Since(t.start).Milliseconds(),
		"setup_ms", t.setup.Milliseconds(), "build_ms", t.build.Milliseconds(),
		"model_ms", t.model.Milliseconds(), "tool_ms", t.tool.Milliseconds(),
		"compact_ms", t.compact.Milliseconds(), "first_delta_ms", firstDelta,
		"iterations", t.iterations, "model_calls", t.modelCalls, "tool_calls", t.toolCalls,
		"reply_chars", replyChars, "status", status,
	}
	if err != nil {
		kv = append(kv, "err", err.Error())
	}
	serverlog.Perf("turn.done", kv...)
}
