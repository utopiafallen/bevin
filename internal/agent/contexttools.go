package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/utopiafallen/bevin/internal/provider"
)

// The context tools: the model's own surface over this conversation's
// context budget — context_usage (how full it is) + compact_context (free
// room proactively). Automatic compaction already fires when the prompt
// crosses the budget, but it is REACTIVE: a model that knows it is about
// to ingest a large file (or that the topic is shifting) would otherwise
// wait until the budget compaction truncates it mid-work. These tools make
// the same machinery agent-driven. All failures are RESULTS back to the model, never a turn error.

// ctxEmitKey carries the running turn's SSE writer (the provider.Chunk
// sink) to the tool executors: compact_context passes it to the compaction
// so the UI sees the same live "Compacting context…" indicator a
// budget-triggered compaction does (the persistent marker comes from the
// stored summary row either way). Harness plumbing, the
// ctxConversationKey pattern (memorytools.go): runTurn sets it, the
// Tool.Execute signature stays unchanged. nil outside a streaming turn —
// there is no viewer for the indicator; the compaction still completes
// and is persisted.
type ctxEmitKeyT struct{}

var ctxEmitKey = ctxEmitKeyT{}

func emitFromContext(ctx context.Context) func(provider.Chunk) error {
	v, _ := ctx.Value(ctxEmitKey).(func(provider.Chunk) error)
	return v
}

func registerContextTools(r *ToolRegistry, a *Agent) error {
	if err := r.Register(Tool{
		Name:        "context_usage",
		Description: "This conversation's context usage: the next model call's prompt size in tokens (the fresh estimate and the provider's last reported usage, whichever is larger), the model's max context, and the point at which the automatic compaction fires.",
		Parameters:  map[string]any{"type": "object"},
		Execute:     a.execContextUsage,
	}); err != nil {
		return err
	}
	return r.Register(Tool{
		Name: "compact_context",
		// The description carries the USAGE guidance: the read trigger is a
		// HEADROOM COMPARISON, not a size label — "large" left to model
		// judgement over-triggers (compaction costs a summarization call,
		// folds lossily, and breaks the prefix), so the rule is "would it
		// fit in what remains" grounded in context_usage, with the
		// asymmetric default: when in doubt, don't compact (the automatic
		// backstop handles it).
		Description: "Compact this conversation's context to free room for upcoming work: the harness folds the older turns into a machine-written digest (the most recent messages stay verbatim); you then lose verbatim access to them — recall fidelity is the cost. " +
			"If a written summary is needed, write it yourself from context, before compacting. " +
			"Trigger it proactively only when upcoming work exceeds the remaining context (a topic shift, ingesting a large file or page) — " +
			"check context_usage first, and compact only when the work won't fit in what remains. Not for tidiness.",
		Parameters: map[string]any{"type": "object"},
		Execute:    a.execCompactContext,
	})
}

// execContextUsage reports the conversation's context-budget state (the
// context bar's numbers, for the model): the prompt size of the NEXT model
// call (the fresh estimate and the last API-reported usage, maxed the way
// the compaction trigger does — the tool transcript included), the model's
// max context, and the budget at which the automatic compaction fires
// (summarizeBudget — the same number the pre-compact trigger compares
// against, so the model can see how much headroom a large upcoming read
// would consume).
func (a *Agent) execContextUsage(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	convID := conversationFromContext(ctx)
	if convID == "" {
		return "context_usage needs a running conversation (this call has no conversation context).", nil
	}
	tokens, maxContext, budget, err := a.contextUsageStats(handle, convID)
	if err != nil {
		return "could not read the context usage (internal error) — try again once.", nil
	}
	if maxContext <= 0 {
		return fmt.Sprintf("context usage: %d tokens in the prompt (the model's max context is unknown; the automatic compaction fires at %d tokens)", tokens, budget), nil
	}
	return fmt.Sprintf("context usage: %d / %d tokens (%.0f%% of max context) — the automatic compaction fires at %d tokens", tokens, maxContext, 100*float64(tokens)/float64(maxContext), budget), nil
}

// execCompactContext force-compacts the running conversation's context.
// Pre-emptive by design: force=true skips the budget gate (the model is
// asking for room — the older turns are folded even while the prompt is
// under budget), but the profile's KeepLastMessages tail is still kept
// verbatim and a context with no older turn to fold is a clear no-op.
// The compaction is the SAME event as a budget-triggered one — same
// summarizer meta-call, same persistent marker on the summary row, same
// live indicator (the turn's emit, via ctxEmitKey). A failure is a RESULT
// to the model (the context is unchanged — continue or retry once), never
// a turn error.
func (a *Agent) execCompactContext(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	convID := conversationFromContext(ctx)
	if convID == "" {
		return "compact_context needs a running conversation (this call has no conversation context).", nil
	}
	us, err := a.userStore(handle)
	if err != nil {
		return "could not compact the context (internal error) — try again once.", nil
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		return "the conversation is gone — there is nothing to compact.", nil
	}
	p, ok := a.providerFor(conv.ActiveModelID)
	if !ok {
		return "no enabled provider for the conversation's active model — the compaction could not run (the context is unchanged).", nil
	}
	prof := a.profileFor(conv.ActiveModelID)
	hist, err := us.ListMessages(conv.ID)
	if err != nil {
		return "could not read the conversation (internal error) — try again once.", nil
	}
	// The nothing-to-fold check, up front: compactIfNeeded would no-op
	// silently here, and the model deserves to know WHY nothing changed
	// (the tail is always kept verbatim — a context at the tail is at its
	// floor).
	if _, messages := latestSummaryAndMessages(hist); len(messages) <= prof.KeepLastMessages {
		return fmt.Sprintf("nothing to compact: %d message(s) sit outside the current summary (a compaction keeps the most recent %d verbatim — there is no older turn to fold).", len(messages), prof.KeepLastMessages), nil
	}
	// The SAME measurement basis as the context_usage tool (max of the
	// fresh estimate and the last API-reported usage — the context bar's
	// rule): the model reads BOTH tools' numbers in the same turn, and a
	// "from" measured by a different rule than context_usage's reading
	// seconds earlier looked like a bug (observed live: 71,894 from the
	// char/4 estimate vs 87,980 from the reported usage, same turn).
	tokens, _, _, uerr := a.contextUsageStats(handle, convID)
	if uerr != nil {
		return "could not compact the context (internal error) — try again once.", nil
	}
	// a.wireTools with the same inputs computes the turn's wire list —
	// the checkpoint request must carry the SAME array (a different one
	// invalidates the cached prefix).
	from, to, compacted, err := a.compactIfNeeded(ctx, us, handle, conv, p, tokens, prof, true, a.wireTools(us, conv, handle), emitFromContext(ctx))
	if err != nil {
		return "compaction failed — the context is unchanged; continue or retry once.", nil
	}
	if !compacted {
		return "the compaction produced no summary (empty reply) — the context is unchanged; try again once.", nil
	}
	// The "to" is a fresh ESTIMATE (no API usage exists yet for the
	// shrunken context — the next turn's usage reports the actual size);
	// say so, or the model re-derives the from/to mismatch as a bug.
	return fmt.Sprintf("context compacted from %d to ~%d tokens (from = the larger of the estimate and the last API-reported usage, same basis as context_usage; to is an estimate until the next call reports usage; the most recent %d messages kept verbatim).", from, to, prof.KeepLastMessages), nil
}
