package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/profile"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// seedTurns appends n user/assistant pairs to the conversation (the
// compact_context tests' foldable history — more than KeepLastMessages so a
// forced compaction has older turns to fold).
func seedTurns(t *testing.T, us *store.UserStore, convID, model string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := us.AppendMessage(convID, roleUser, "seeded question", "", "", nil); err != nil {
			t.Fatalf("seed AppendMessage(user) %d: %v", i, err)
		}
		if _, err := us.AppendMessage(convID, roleAssistant, "seeded answer", "", "", &model); err != nil {
			t.Fatalf("seed AppendMessage(assistant) %d: %v", i, err)
		}
	}
}

// TestContextUsageTool verifies the context_usage tool reports the same
// numbers the harness's compaction trigger consumes: the estimated prompt
// size of the NEXT model call (built the way the live turn does — the tool
// transcript included, like the context bar), the model's max context, and
// the auto-compaction budget (summarizeBudget — the number the pre-compact
// trigger compares against).
func TestContextUsageTool(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	if cfg.Models[0].MaxContext != 1000 {
		t.Fatalf("test precondition: m1 MaxContext = %d, want 1000", cfg.Models[0].MaxContext)
	}
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	model := conv.ActiveModelID
	// A tool transcript: the estimate must count the call's arguments +
	// result (the largest part of a tool-using context).
	if _, err := us.AppendMessage(convID, roleUser, "look things up", "", "", nil); err != nil {
		t.Fatal(err)
	}
	asst, err := us.AppendMessage(convID, roleAssistant, "checking", "", "", &model)
	if err != nil {
		t.Fatal(err)
	}
	bigArgs := `{"query": "` + strings.Repeat("search term ", 40) + `"}` // ~500 chars
	tcid, err := us.AppendToolCall(asst.ID, "web_search", bigArgs)
	if err != nil {
		t.Fatal(err)
	}
	if err := us.CompleteToolCall(tcid, strings.Repeat("tool output line. ", 200), true); err != nil {
		t.Fatal(err)
	}
	if _, err := us.AppendMessage(convID, roleAssistant, "here is what I found", "", "", &model); err != nil {
		t.Fatal(err)
	}

	tool, ok := a.tools.Get("context_usage")
	if !ok {
		t.Fatal("context_usage is not registered")
	}
	ctx := context.WithValue(context.Background(), ctxConversationKey, convID)
	out, err := tool.Execute(ctx, "u1", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	// The numbers: the live-turn estimate, over the 1000-token max, with
	// the 800-token budget (80% of 1000, the general profile's fraction).
	tokens, maxContext, budget, err := a.contextUsageStats("u1", convID)
	if err != nil {
		t.Fatalf("contextUsageStats: %v", err)
	}
	if maxContext != 1000 || budget != 800 {
		t.Fatalf("maxContext=%d budget=%d, want 1000/800", maxContext, budget)
	}
	if tokens <= 0 {
		t.Fatalf("tokens = %d, want > 0", tokens)
	}
	if !strings.Contains(out, fmt.Sprintf("%d / %d tokens", tokens, maxContext)) {
		t.Fatalf("result = %q, want the %d / %d prompt/max pair", out, tokens, maxContext)
	}
	if !strings.Contains(out, fmt.Sprintf("automatic compaction fires at %d tokens", budget)) {
		t.Fatalf("result = %q, want the %d-token auto-compaction budget", out, budget)
	}
	// The estimate counted the tool transcript (args + result, ~450
	// tokens over the base prompt alone).
	baseOnly := len(conv.FrozenSystemPrompt) / 4
	if tokens < baseOnly+300 {
		t.Fatalf("estimate = %d tokens (base ~%d) — the tool transcript was not counted", tokens, baseOnly)
	}
}

// TestContextUsageToolMaxesReportedUsage verifies the max rule: the tool
// reports the LARGER of the fresh estimate and the conversation's last
// API-reported usage (the same number the compaction trigger compares
// against — the estimate undercounts dense content), and falls back to
// the estimate alone when no usage was ever reported (0).
func TestContextUsageToolMaxesReportedUsage(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	if cfg.Models[0].MaxContext != 1000 {
		t.Fatalf("test precondition: m1 MaxContext = %d, want 1000", cfg.Models[0].MaxContext)
	}
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	// A larger reported usage decides over the estimate.
	if err := us.SetConversationLastUsage(convID, 5000); err != nil {
		t.Fatal(err)
	}
	tokens, maxContext, _, err := a.contextUsageStats("u1", convID)
	if err != nil {
		t.Fatalf("contextUsageStats: %v", err)
	}
	if tokens != 5000 {
		t.Fatalf("tokens = %d, want 5000 (the reported usage over the estimate)", tokens)
	}
	if maxContext != 1000 {
		t.Fatalf("maxContext = %d, want 1000", maxContext)
	}
	// A smaller reported usage loses to the estimate (the next call is
	// bigger than the last one was).
	if err := us.SetConversationLastUsage(convID, 1); err != nil {
		t.Fatal(err)
	}
	tokens, _, _, err = a.contextUsageStats("u1", convID)
	if err != nil {
		t.Fatalf("contextUsageStats: %v", err)
	}
	if tokens <= 1 || tokens == 5000 {
		t.Fatalf("tokens = %d, want the fresh estimate (> 1, not the stale 5000)", tokens)
	}
	// The tool text carries the same maxed number (what the model reads).
	if err := us.SetConversationLastUsage(convID, 5000); err != nil {
		t.Fatal(err)
	}
	tool, ok := a.tools.Get("context_usage")
	if !ok {
		t.Fatal("context_usage is not registered")
	}
	ctx := context.WithValue(context.Background(), ctxConversationKey, convID)
	out, err := tool.Execute(ctx, "u1", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "5000 / 1000 tokens") {
		t.Fatalf("result = %q, want the 5000 / 1000 prompt/max pair", out)
	}
}

// TestContextUsageToolNoConversation pins the defensive path: a call with
// no running conversation in the ctx gets a result (never an error).
func TestContextUsageToolNoConversation(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	tool, ok := a.tools.Get("context_usage")
	if !ok {
		t.Fatal("context_usage is not registered")
	}
	out, err := tool.Execute(context.Background(), "u1", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Execute: %v (a missing conversation is a result, not an error)", err)
	}
	if !strings.Contains(out, "no conversation context") {
		t.Fatalf("result = %q, want the no-conversation note", out)
	}
}

// TestCompactContextToolMidTurn is the core path: a turn in which the
// model calls compact_context. The compaction must run MID-turn (the
// summarization meta-call, a summary row, the re-baked frozen prompt) and
// the model's NEXT call must already carry the summary — the pre-emptive
// free-up of room the tool exists for. The P7 row records the honest
// from/to result.
func TestCompactContextToolMidTurn(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	// Calibration: the seed's estimate (frozen system prompt + tool
	// schemas + the tiny seeds, ≈1250 — measured 2026-12-10 after the
	// coreUI file-link guidance landed) must stay under the budget
	// (2000), so the pre-turn compaction stays QUIET — only the tool's
	// forced compaction fires in this turn. If the base prompt or the
	// tool set grows past the margin, raise MaxContext.
	cfg.Models[0].MaxContext = 2500
	if got := summarizeBudget(cfg.Models[0].MaxContext, profile.Default()); got != 2000 {
		t.Fatalf("test calibration: budget = %d, want 2000 (recalibrate MaxContext)", got)
	}
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	// > KeepLastMessages (5) turns: the forced compaction has older turns
	// to fold. The seeded content is tiny (the estimate stays under the
	// 800 budget — only the tool's forced compaction fires in this turn).
	seedTurns(t, us, convID, conv.ActiveModelID, 6)
	// A reported usage from a PRIOR turn — under the budget (so the
	// pre-turn check stays quiet: this test is about the TOOL's forced
	// compaction), but set so the mid-turn compaction's clear is
	// observable (the stored value is a lower bound on the CURRENT
	// context's prompt, and the compaction shrinks that context).
	if err := us.SetConversationLastUsage(convID, 900); err != nil {
		t.Fatal(err)
	}

	fp := &fakeProvider{
		toolCalls:      []provider.ToolCall{{Name: "compact_context", Arguments: `{}`}},
		summarizeReply: "the folded summary",
		replies:        []string{"narration", "final"},
	}
	a.providers["m1"] = fp
	_, reply, err := a.Turn(context.Background(), "u1", convID, "go", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "final" {
		t.Fatalf("reply = %q, want %q", reply, "final")
	}
	// A summary row was created by the forced compaction.
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var summaries int
	for _, m := range msgs {
		if m.Role == roleSummary {
			summaries++
		}
	}
	if summaries != 1 {
		t.Fatalf("summaries = %d, want exactly 1 (the tool's forced compaction)", summaries)
	}
	// The compaction cleared the prior turn's stored usage (the context
	// shrank; the fake provider reports no usage to re-record it).
	convAfter, err := us.GetConversation(convID)
	if err != nil {
		t.Fatal(err)
	}
	if convAfter.LastUsageTokens != 0 {
		t.Fatalf("LastUsageTokens after the compaction = %d, want 0 (cleared — the context shrank)", convAfter.LastUsageTokens)
	}
	// The MID-turn discriminator: the final chat call (the one that
	// produced "final") already carried the summary as a second system
	// part. If only the post-turn compact had fired, the final call would
	// have been sent BEFORE the summary existed.
	var lastChat *provider.ChatRequest
	for i := range fp.allCalls() {
		c := fp.allCalls()[i]
		if !isSummarizeRequest(c) && !isCheckpointRequest(c) {
			lastChat = &c
		}
	}
	if lastChat == nil {
		t.Fatal("no chat calls recorded")
	}
	if len(lastChat.System) < 2 {
		t.Fatalf("final chat call System = %d parts, want >= 2 (frozen prompt + summary — the compaction fired mid-turn, before the final answer)", len(lastChat.System))
	}
	if !strings.Contains(lastChat.System[1].Text, "the folded summary") {
		t.Fatalf("final chat call's summary framing = %q, want the tool compaction's summary folded in", lastChat.System[1].Text)
	}
	// The P7 row records the SUCCESS with the honest from/to result.
	var toolRow int64
	for _, m := range msgs {
		if m.Role == roleAssistant && m.Content == "narration" {
			toolRow = m.ID
		}
	}
	if toolRow == 0 {
		t.Fatal("the narration row (carrying the tool call) was not persisted")
	}
	rows, err := us.ToolCallsForMessage(toolRow)
	if err != nil {
		t.Fatalf("ToolCallsForMessage: %v", err)
	}
	if len(rows) != 1 || rows[0].Tool != "compact_context" || !rows[0].Success {
		t.Fatalf("P7 rows = %+v, want compact_context(success)", rows)
	}
	if !strings.Contains(rows[0].Result, "compacted from") {
		t.Fatalf("P7 result = %q, want the from/to report", rows[0].Result)
	}
}

// TestCompactContextToolNothingToFold pins the no-op: a fresh conversation
// (only the current user message outside any summary — at the tail floor)
// gets a clear "nothing to compact" result, no summary row, and no
// summarization provider call (the force path must not burn a model call
// for a context that is already minimal).
func TestCompactContextToolNothingToFold(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	fp := &fakeProvider{
		toolCalls: []provider.ToolCall{{Name: "compact_context", Arguments: `{}`}},
		replies:   []string{"narration", "final"},
	}
	a.providers["m1"] = fp
	_, reply, err := a.Turn(context.Background(), "u1", convID, "go", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "final" {
		t.Fatalf("reply = %q, want %q", reply, "final")
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	for _, m := range msgs {
		if m.Role == roleSummary {
			t.Fatalf("a summary row was created — nothing was foldable: %+v", m)
		}
	}
	// Exactly two provider calls: the tool-call chat call + the final
	// chat call. No summarization meta-call (the force path found no
	// older turn to fold).
	if got := fp.callCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 (no summarization for an at-floor context)", got)
	}
	var toolRow int64
	for _, m := range msgs {
		if m.Role == roleAssistant && m.Content == "narration" {
			toolRow = m.ID
		}
	}
	rows, err := us.ToolCallsForMessage(toolRow)
	if err != nil {
		t.Fatalf("ToolCallsForMessage: %v", err)
	}
	if len(rows) != 1 || rows[0].Tool != "compact_context" || !rows[0].Success {
		t.Fatalf("P7 rows = %+v, want compact_context(success)", rows)
	}
	if !strings.Contains(rows[0].Result, "nothing to compact") {
		t.Fatalf("P7 result = %q, want the nothing-to-fold note", rows[0].Result)
	}
}

// TestCompactContextEmitsCompactionIndicator verifies the emit plumbing:
// a streaming turn's compact_context compaction emits the SAME live
// indicator the budget-triggered path does (the "compaction" start + done
// chunks the server turns into the UI's animated row) — via the turn's
// emit carried on the ctx (ctxEmitKey), not a new event channel.
func TestCompactContextEmitsCompactionIndicator(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	// Calibration: the seed's estimate (frozen system prompt + tool
	// schemas + the tiny seeds, ≈1250 — measured 2026-12-10 after the
	// coreUI file-link guidance landed) must stay under the budget
	// (2000), so the pre-turn compaction stays QUIET — only the tool's
	// forced compaction emits the indicator in this turn. If the base
	// prompt or the tool set grows past the margin, raise MaxContext.
	cfg.Models[0].MaxContext = 2500
	if got := summarizeBudget(cfg.Models[0].MaxContext, profile.Default()); got != 2000 {
		t.Fatalf("test calibration: budget = %d, want 2000 (recalibrate MaxContext)", got)
	}
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	seedTurns(t, us, convID, conv.ActiveModelID, 6)

	fp := &fakeProvider{
		toolCalls:      []provider.ToolCall{{Name: "compact_context", Arguments: `{}`}},
		summarizeReply: "the folded summary",
		replies:        []string{"narration", "final"},
	}
	a.providers["m1"] = fp
	var mu sync.Mutex
	var chunks []provider.Chunk
	_, reply, err := a.TurnStream(context.Background(), "u1", convID, "go", nil, nil, 0, func(c provider.Chunk) error {
		mu.Lock()
		chunks = append(chunks, c)
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("TurnStream: %v", err)
	}
	if reply != "final" {
		t.Fatalf("reply = %q, want %q", reply, "final")
	}
	mu.Lock()
	defer mu.Unlock()
	var sawStart, sawDone bool
	var done provider.Chunk
	for _, c := range chunks {
		switch c.CompactionPhase {
		case "start":
			sawStart = true
		case "done":
			sawDone = true
			done = c
		}
	}
	if !sawStart || !sawDone {
		t.Fatalf("compaction indicator chunks missing (sawStart=%v sawDone=%v) — the tool's compaction must stream the same indicator a budget-triggered one does", sawStart, sawDone)
	}
	if done.CompactedFrom <= 0 {
		t.Fatalf("done chunk CompactedFrom = %d, want > 0 (the pre-compaction prompt size)", done.CompactedFrom)
	}
	if done.CompactedSummary != "the folded summary" {
		t.Fatalf("done chunk CompactedSummary = %q, want the stored summary", done.CompactedSummary)
	}
	// The done chunk carries the summary row's seq (the UI tags the
	// settled marker with it at EVENT TIME — the sync dedupe for the
	// duplicate marker around compactions). Cross-check against the stored
	// row.
	if done.CompactedSeq <= 0 {
		t.Fatalf("done chunk CompactedSeq = %d, want > 0 (the summary row's seq)", done.CompactedSeq)
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var found bool
	for _, m := range msgs {
		if m.Role == roleSummary {
			found = true
			if m.Seq != done.CompactedSeq {
				t.Fatalf("summary row seq = %d, want %d (the done chunk's CompactedSeq)", m.Seq, done.CompactedSeq)
			}
		}
	}
	if !found {
		t.Fatal("no summary row stored (the compaction must persist it)")
	}
	// Ordering: the indicator runs INSIDE the tool execution — after the
	// call was issued, before it settled (the UI sees the compaction while
	// the compact_context chip is still pending).
	var order []int // 1=tool issued, 2=compaction start, 3=compaction done, 4=tool done
	issued, doneIdx := false, false
	for _, c := range chunks {
		switch {
		case c.ToolName == "compact_context" && !c.ToolDone:
			issued = true
			order = append(order, 1)
		case c.CompactionPhase == "start":
			order = append(order, 2)
		case c.CompactionPhase == "done":
			doneIdx = true
			order = append(order, 3)
		case c.ToolName == "compact_context" && c.ToolDone:
			order = append(order, 4)
		}
	}
	if !issued || !doneIdx {
		t.Fatalf("tool indicator chunks missing (issued=%v done=%v)", issued, doneIdx)
	}
	want := []int{1, 2, 3, 4}
	if len(order) != len(want) {
		t.Fatalf("indicator order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("indicator order = %v, want %v (the compaction streams inside the tool execution)", order, want)
		}
	}
}

// TestCompactContextToolFromUsesReportedUsage verifies the "from"
// measurement basis: the compact_context tool reports from = the LARGER of
// the fresh estimate and the conversation's last API-reported usage — the
// SAME basis as context_usage (the model reads both tools' numbers in the
// same turn; a "from" from a different rule than the reading seconds earlier
// looked like a bug: 71,894 estimate vs 87,980 reported, same turn).
func TestCompactContextToolFromUsesReportedUsage(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	// Big enough max context that the reported usage stays under the budget
	// (the pre-turn compaction must stay quiet — only the tool's forced
	// compaction fires in this turn).
	cfg.Models[0].MaxContext = 100000
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	seedTurns(t, us, convID, conv.ActiveModelID, 6)
	// A reported usage from a PRIOR turn, LARGER than the estimate (the
	// char/4 estimate undercounts dense content): the "from" must carry
	// this number, not the estimate.
	if err := us.SetConversationLastUsage(convID, 5000); err != nil {
		t.Fatal(err)
	}
	fp := &fakeProvider{
		toolCalls:      []provider.ToolCall{{Name: "compact_context", Arguments: `{}`}},
		summarizeReply: "the folded summary",
		replies:        []string{"narration", "final"},
	}
	a.providers["m1"] = fp
	_, reply, err := a.Turn(context.Background(), "u1", convID, "go", nil, nil, 0)
	if err != nil {
		t.Fatalf("Turn: %v", err)
	}
	if reply != "final" {
		t.Fatalf("reply = %q, want %q", reply, "final")
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var from, to int
	var toolRow int64
	for _, m := range msgs {
		if m.Role == roleSummary {
			from, to = m.CompactedFrom, m.CompactedTo
		}
		if m.Role == roleAssistant && m.Content == "narration" {
			toolRow = m.ID
		}
	}
	if from != 5000 {
		t.Fatalf("CompactedFrom = %d, want 5000 (the reported usage over the estimate — the context_usage basis)", from)
	}
	if to <= 0 {
		t.Fatalf("CompactedTo = %d, want > 0 (the post-compaction estimate)", to)
	}
	// The result message says the "to" is an estimate (the model must not
	// re-derive the from/to asymmetry as a bug).
	if toolRow == 0 {
		t.Fatal("the narration row (carrying the tool call) was not persisted")
	}
	rows, err := us.ToolCallsForMessage(toolRow)
	if err != nil {
		t.Fatalf("ToolCallsForMessage: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("P7 rows = %+v, want the compact_context row", rows)
	}
	if !strings.Contains(rows[0].Result, "an estimate") {
		t.Fatalf("P7 result = %q, want the estimate disclosure for the 'to' number", rows[0].Result)
	}
	if !strings.Contains(rows[0].Result, "from 5000 to ~") {
		t.Fatalf("P7 result = %q, want 'from 5000 to ~N tokens' (the reported usage as from)", rows[0].Result)
	}
}

// TestCheckpointDirectiveEndsTheRequest pins the CONTEXT CHECKPOINT
// request's shape (the fix for the live compaction failure — the model
// answered an old question because the transcript ended in a user question
// and the only instruction was far away): the request is the
// conversation's live request under its OWN frozen system prompt (D1: no
// meta-call, no foreign system prompt — the KV-cached prefix survives), and
// the LAST message is the complete directive contract (D6) — in the position
// the model attends to.
func TestCheckpointDirectiveEndsTheRequest(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.Models[0].MaxContext = 1500
	if got := summarizeBudget(cfg.Models[0].MaxContext, profile.Default()); got != 1200 {
		t.Fatalf("test calibration: budget = %d, want 1200 (recalibrate MaxContext)", got)
	}
	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	conv, err := us.GetConversation(convID)
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	// The folded transcript ENDS in a user question (the exact incident
	// shape): Q, then exactly KeepLastMessages (5) model-facing messages —
	// x1, x2, x3 + this turn's own go + narration — so the summarization
	// prompt's transcript ends with Q and the model's temptation is to
	// answer it.
	seedTurns(t, us, convID, conv.ActiveModelID, 5)
	if _, err := us.AppendMessage(convID, roleUser, "what is your take on the recall tool?", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := us.AppendMessage(convID, roleAssistant, "taking a quick look", "", "", &conv.ActiveModelID); err != nil {
		t.Fatal(err)
	}
	if _, err := us.AppendMessage(convID, roleUser, "ok, meanwhile test compact_context", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := us.AppendMessage(convID, roleAssistant, "will do", "", "", &conv.ActiveModelID); err != nil {
		t.Fatal(err)
	}
	fp := &fakeProvider{
		toolCalls:      []provider.ToolCall{{Name: "compact_context", Arguments: `{}`}},
		summarizeReply: "the folded summary",
		replies:        []string{"narration", "final"},
	}
	a.providers["m1"] = fp
	if _, _, err := a.Turn(context.Background(), "u1", convID, "go", nil, nil, 0); err != nil {
		t.Fatalf("Turn: %v", err)
	}
	// The FIRST checkpoint call: the loop's first window (later windows
	// chain the transient summary in the summary slot).
	var chkReq *provider.ChatRequest
	for i := range fp.allCalls() {
		c := fp.allCalls()[i]
		if isCheckpointRequest(c) {
			chkReq = &c
			break
		}
	}
	if chkReq == nil {
		t.Fatal("no checkpoint call recorded")
	}
	// D1: the first window rides the conversation's OWN frozen system
	// prompt only (the KV-cached prefix) — no foreign summarization
	// system prompt, no summary slot yet.
	if isSummarizeRequest(*chkReq) || len(chkReq.System) != 1 {
		t.Fatalf("first checkpoint call System = %d part(s) (summarizer=%v) — it must run under the conversation's own frozen prompt (D1)", len(chkReq.System), isSummarizeRequest(*chkReq))
	}
	// The first window folds the OLDEST history (a prefix of the live
	// request), not the tail.
	if len(chkReq.Messages) < 2 || !strings.Contains(chkReq.Messages[0].Text, "seeded question") {
		t.Fatalf("first window starts with %+v, want the oldest seeded question", chkReq.Messages[:1])
	}
	// The LAST message is the complete directive contract (D6) — the "do
	// NOT answer the last question" wording the live failure made mandatory,
	// after the transcript, in the position the model attends to. The input-
	// data framing lives in the directive too (the old meta-call carried it
	// in its system prompt).
	last := chkReq.Messages[len(chkReq.Messages)-1]
	if string(last.Role) != "user" || last.Text != checkpointDirective() {
		t.Fatalf("last message = role %q text %q, want the checkpoint directive (user: %q)", last.Role, last.Text, checkpointDirective())
	}
	if !strings.Contains(last.Text, "Do NOT answer the last user question") || !strings.Contains(last.Text, "INPUT DATA") {
		t.Fatal("the directive lacks the no-answer contract or the input-data framing (D6)")
	}
	// The trailing user question rides the VERBATIM TAIL (the last
	// KeepLastMessages) — it must not appear in ANY checkpoint window;
	// windows fold only the history older than the tail. The directive,
	// not dropping history, is what stops the fold answering it.
	for i := range fp.allCalls() {
		c := fp.allCalls()[i]
		if !isCheckpointRequest(c) {
			continue
		}
		for _, m := range c.Messages[:len(c.Messages)-1] {
			if strings.Contains(m.Text, "what is your take on the recall tool?") {
				t.Fatalf("trailing question rode a checkpoint window — the verbatim tail must stay out of the fold")
			}
		}
	}
	// The fold stored exactly one summary row.
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var summaries int
	for _, m := range msgs {
		if m.Role == roleSummary {
			summaries++
		}
	}
	if summaries != 1 {
		t.Fatalf("summaries = %d, want 1", summaries)
	}
}

// TestCompactContextToolNoConversation pins the defensive path: a call with
// no running conversation in the ctx gets a result (never an error)
// and must not touch any store.
func TestCompactContextToolNoConversation(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	tool, ok := a.tools.Get("compact_context")
	if !ok {
		t.Fatal("compact_context is not registered")
	}
	out, err := tool.Execute(context.Background(), "u1", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Execute: %v (a missing conversation is a result, not an error)", err)
	}
	if !strings.Contains(out, "no conversation context") {
		t.Fatalf("result = %q, want the no-conversation note", out)
	}
}

func TestCompactContextToolDescriptionFunctional(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	tool, ok := a.tools.Get("compact_context")
	if !ok {
		t.Fatal("compact_context is not registered")
	}
	for _, want := range []string{"folds older turns", "most recent messages verbatim", "write it first"} {
		if !strings.Contains(tool.Description, want) {
			t.Errorf("description missing %q", want)
		}
	}
	for _, unwanted := range []string{"topic or task changes", "context_usage", "upcoming work", "when in doubt", "proactively"} {
		if strings.Contains(tool.Description, unwanted) {
			t.Errorf("description must not contain policy text %q", unwanted)
		}
	}
}
