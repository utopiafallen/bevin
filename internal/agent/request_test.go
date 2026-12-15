package agent

import (
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/profile"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

func TestStripLeadingTranscriptTimestamp(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"strips echoed marker", "[2026-11-14T05:33:56Z] 1. Farmer takes the chicken", "1. Farmer takes the chicken"},
		{"strips marker with trailing space", "[2026-11-14T05:33:56Z] Paris", "Paris"},
		{"plain reply untouched", "Paris", "Paris"},
		{"empty untouched", "", ""},
		{"mid-text marker kept", "Paris. (sent at [2026-11-14T05:33:56Z])", "Paris. (sent at [2026-11-14T05:33:56Z])"},
		{"leading stripped, mid kept", "[2026-11-14T05:33:56Z] Paris, and [2026-11-14T05:34:00Z] Rome", "Paris, and [2026-11-14T05:34:00Z] Rome"},
		{"offset timezone not a transcript marker", "[2026-11-14T05:33:56+00:00] Paris", "[2026-11-14T05:33:56+00:00] Paris"},
		{"date-only bracket untouched", "[2026-11-14] Paris", "[2026-11-14] Paris"},
		{"millisecond precision untouched", "[2026-11-14T05:33:56.123Z] Paris", "[2026-11-14T05:33:56.123Z] Paris"},
		{"multi-line reply, marker on first line", "[2026-11-14T05:33:56Z] line one\nline two", "line one\nline two"},
	}
	for _, c := range cases {
		if got := stripLeadingTranscriptTimestamp(c.in); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// TestBuildRequestExcludesDisplayCardRows pins the model-facing role
// filter: the display-only card rows (browser_flow, vault_flow) must
// NEVER reach a model request — a template-strict model server (the
// llama.cpp Jinja chat template) raises "Unexpected message role" on an
// unknown role and bricks the conversation from that row on. The
// check-in maps to a USER message on the wire; system and summary ride
// the System part, not Messages.
func TestBuildRequestExcludesDisplayCardRows(t *testing.T) {
	conv := &store.Conversation{ID: "c1", FrozenSystemPrompt: "You are Bevin."}
	cardJSON := `{"id":"f1","name":"GH_PAT","status":"pending"}`
	msgs := []store.Message{
		{Role: roleUser, Content: "save me a token", Seq: 0},
		{Role: roleAssistant, Content: "I'll issue the card.", Seq: 1},
		{Role: roleVaultFlow, Content: cardJSON, Seq: 2},
		{Role: roleTool, Content: "the request timed out (no input).", Seq: 3},
		{Role: roleCheckin, Content: "no progress reported", Seq: 4},
		{Role: roleAssistant, Content: "the request timed out — please try again.", Seq: 5},
		{Role: roleBrowserFlow, Content: `{"id":"b1","status":"pending"}`, Seq: 6},
		{Role: roleSummary, Content: "a folded summary", Seq: 7},
	}
	req, _ := buildRequest(conv, msgs, profile.Default(), nil, "")
	for i, m := range req.Messages {
		switch m.Role {
		case provider.RoleUser, provider.RoleAssistant, provider.RoleTool:
		default:
			t.Fatalf("message %d carries role %q — only provider roles may reach a model", i, m.Role)
		}
		if strings.Contains(m.Text, "GH_PAT") || strings.Contains(m.Text, `"id":"b1"`) {
			t.Fatalf("message %d carries a card row's content: %q", i, m.Text)
		}
	}
	// The check-in is IN the request, mapped to a USER message (the tail).
	var sawCheckin bool
	for _, m := range req.Messages {
		if m.Role == provider.RoleUser && m.Text == "no progress reported" {
			sawCheckin = true
		}
	}
	if !sawCheckin {
		t.Fatal("the check-in row is missing from the request (it must map to a user message)")
	}
	// The summary is NOT in Messages (it rides the System part).
	for _, m := range req.Messages {
		if strings.Contains(m.Text, "a folded summary") {
			t.Fatal("the summary row leaked into Messages (it rides the system part)")
		}
	}
}

// TestBuildRequestTaskOpeningRow pins the task opening's (roleTask) wire
// mapping: the row IS model-facing (it is the task's instruction — the
// model must receive it), it maps to a USER message on the wire (the
// check-in pattern), and it carries NO user timestamp (it is not the user
// speaking — a stamp would present a harness instruction as user speech).
func TestBuildRequestTaskOpeningRow(t *testing.T) {
	conv := &store.Conversation{ID: "c1", FrozenSystemPrompt: "You are Bevin."}
	content := "You are working a background task to completion.\n\nTask: t"
	msgs := []store.Message{
		{Role: roleTask, Content: content, Seq: 0, CreatedAt: "2026-12-15T10:00:00Z"},
		{Role: roleAssistant, Content: "the task's reply", Seq: 1},
	}
	req, _ := buildRequest(conv, msgs, profile.Default(), nil, "")
	var sawTask bool
	for _, m := range req.Messages {
		switch m.Role {
		case provider.RoleUser, provider.RoleAssistant, provider.RoleTool:
		default:
			t.Fatalf("message carries role %q — only provider roles may reach a model", m.Role)
		}
		// The stored content verbatim, as a user-role message: the
		// timestamp marker stamps roleUser rows only.
		if m.Role == provider.RoleUser && m.Text == content {
			sawTask = true
		}
	}
	if !sawTask {
		t.Fatal("the task opening row is missing from the request, or not a plain user-role message with its stored content verbatim (no timestamp marker)")
	}
}

// TestLatestSummaryAndMessagesExcludesCardRows pins the same filter on the
// compaction side: the summarizer's input is built from the same
// model-facing rows (a card row in it would hit the model server's
// template with an unknown role too).
func TestLatestSummaryAndMessagesExcludesCardRows(t *testing.T) {
	msgs := []store.Message{
		{Role: roleUser, Content: "hello", Seq: 0},
		{Role: roleVaultFlow, Content: `{"id":"f1"}`, Seq: 1},
		{Role: roleBrowserFlow, Content: `{"id":"b1"}`, Seq: 2},
		{Role: roleAssistant, Content: "hi", Seq: 3},
	}
	_, messages := latestSummaryAndMessages(msgs)
	if len(messages) != 2 {
		t.Fatalf("%d model-facing messages, want 2 (the card rows are excluded)", len(messages))
	}
	for _, m := range messages {
		if !modelFacingRole(m.Role) {
			t.Fatalf("message with role %q survived the filter", m.Role)
		}
	}
}

// TestBuildRequestCheckpointDirective pins the checkpoint row's lifecycle
// on the request side: a PENDING directive renders as the LAST wire message
// (USER role, the complete D6 contract text) and its cost counts in the
// estimate (it is in the request). A SETTLED row (consumed or failed)
// renders NOTHING — it drops out of every later request (no dangling
// instruction, no leak into the verbatim tail).
func TestBuildRequestCheckpointDirective(t *testing.T) {
	conv := &store.Conversation{ID: "c1", FrozenSystemPrompt: "You are Bevin."}
	base := []store.Message{
		{Role: roleUser, Content: "hello", Seq: 0},
		{Role: roleAssistant, Content: "hi", Seq: 1},
	}
	// PENDING: the directive is the LAST wire message, exact text, USER role.
	hist := append(append([]store.Message{}, base...),
		store.Message{Role: roleCheckpoint, Content: checkpointDirective(), CheckpointState: store.CheckpointPending, Seq: 2})
	req, est := buildRequest(conv, hist, profile.Default(), nil, "")
	last := req.Messages[len(req.Messages)-1]
	if last.Role != provider.RoleUser || last.Text != checkpointDirective() {
		t.Fatalf("last wire message = role %q text %q, want the pending directive verbatim (user: %q)", last.Role, last.Text, checkpointDirective()[:60])
	}
	// The estimate counts the directive (it is in the request).
	_, estNoDir := buildRequest(conv, base, profile.Default(), nil, "")
	if est <= estNoDir {
		t.Fatalf("estimate with the pending directive = %d, without = %d — the directive is in the request, the estimate must count it", est, estNoDir)
	}
	// CONSUMED: renders nothing (not as the directive, not as content).
	hist = append(append([]store.Message{}, base...),
		store.Message{Role: roleCheckpoint, Content: checkpointDirective(), CheckpointState: store.CheckpointConsumed, Seq: 2})
	req, _ = buildRequest(conv, hist, profile.Default(), nil, "")
	if len(req.Messages) != 2 {
		t.Fatalf("consumed directive: %d wire messages, want 2 (the settled row renders nothing)", len(req.Messages))
	}
	for _, m := range req.Messages {
		if strings.Contains(m.Text, "CONTEXT CHECKPOINT") {
			t.Fatalf("the settled directive leaked into the request: %q", m.Text)
		}
	}
	// FAILED: the same (the audit row stays in the store, out of the request).
	hist = append(append([]store.Message{}, base...),
		store.Message{Role: roleCheckpoint, Content: checkpointDirective(), CheckpointState: store.CheckpointFailed, Seq: 2})
	req, _ = buildRequest(conv, hist, profile.Default(), nil, "")
	if len(req.Messages) != 2 {
		t.Fatalf("failed directive: %d wire messages, want 2 (the settled row renders nothing)", len(req.Messages))
	}
}

// TestCheckpointTailWindowFallback pins the settled-directive exclusion in
// the TAIL window: a consumed directive row among the last KeepLastMessages
// rows must not be sent verbatim as a tail message — the builder's
// selection skips ALL checkpoint rows (machinery, not history).
func TestCheckpointTailWindowFallback(t *testing.T) {
	conv := &store.Conversation{ID: "c1", FrozenSystemPrompt: "You are Bevin."}
	// A summary, then four turns (eight model-facing rows) + a consumed
	// directive as the newest row (a compaction that just settled; the
	// next request is built from this history).
	var msgs []store.Message
	seq := 0
	msgs = append(msgs, store.Message{Role: roleSummary, Content: "the folded summary", Seq: seq})
	seq++
	for i := 0; i < 4; i++ {
		msgs = append(msgs, store.Message{Role: roleUser, Content: "turn " + string(rune('a'+i)), Seq: seq})
		seq++
		msgs = append(msgs, store.Message{Role: roleAssistant, Content: "answer " + string(rune('a'+i)), Seq: seq})
		seq++
	}
	msgs = append(msgs, store.Message{Role: roleCheckpoint, Content: checkpointDirective(), CheckpointState: store.CheckpointConsumed, Seq: seq})
	req, _ := buildRequest(conv, msgs, profile.Default(), nil, "")
	for i, m := range req.Messages {
		if strings.Contains(m.Text, "CONTEXT CHECKPOINT") {
			t.Fatalf("wire message %d carries the settled directive (the tail window must skip checkpoint rows): %q", i, m.Text)
		}
	}
	// The four turns (eight model-facing rows) are the whole request.
	if len(req.Messages) != 8 {
		t.Fatalf("wire messages = %d, want 8 (the eight turn rows — the settled directive is not a message)", len(req.Messages))
	}
}

// TestParseCheckpointBlock pins the response parser: the first
// ```checkpoint fence anywhere (preamble and trailing prose around it are
// ignored — a stray line of commentary must not defeat a valid summary),
// up to the next fence, trimmed. "" is the parse failure the retry path
// handles: no fence or an empty block (no size cap — owner direction
// 2026-12-09).
func TestParseCheckpointBlock(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"clean block", "```checkpoint\nthe checkpoint text\n```", "the checkpoint text"},
		{"preamble and trailing prose ignored", "Sure, here is the checkpoint.\n```checkpoint\nkey facts\ndecisions\n```\n(hope that helps)", "key facts\ndecisions"},
		{"surrounding whitespace trimmed", "```checkpoint\n  \n  inner  \n  \n```", "inner"},
		{"no fence is a failure", "just a summary, no fence", ""},
		{"empty block is a failure", "```checkpoint\n\n```", ""},
		{"unclosed fence is a failure", "```checkpoint\nnever closed", ""},
	}
	for _, c := range cases {
		if got := parseCheckpointBlock(c.in); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// sameWireMessage compares two wire messages field by field (Message holds
// slice fields — Parts, ToolCalls — so the struct is not ==-comparable).
func sameWireMessage(a, b provider.Message) bool {
	if a.Role != b.Role || a.Text != b.Text || a.Reasoning != b.Reasoning ||
		a.ReasoningSignature != b.ReasoningSignature || a.ToolCallID != b.ToolCallID {
		return false
	}
	if len(a.Parts) != len(b.Parts) || len(a.ToolCalls) != len(b.ToolCalls) {
		return false
	}
	for i := range a.Parts {
		if a.Parts[i] != b.Parts[i] {
			return false
		}
	}
	for i := range a.ToolCalls {
		if a.ToolCalls[i] != b.ToolCalls[i] {
			return false
		}
	}
	return true
}

// TestCheckpointTailCutIsStrictPrefix pins the force-path cache invariant:
// the tail-cut request is the live request MINUS the last N model-facing
// messages — element-identical up to the cut (a KV proxy keyed on the token
// prefix hits on everything up to the cut), and with a PENDING directive it
// still ends in the SAME directive (the directive is outside the cut — the
// instruction must ride the force-path request too).
func TestCheckpointTailCutIsStrictPrefix(t *testing.T) {
	conv := &store.Conversation{ID: "c1", FrozenSystemPrompt: "You are Bevin."}
	var msgs []store.Message
	for i := 0; i < 8; i++ {
		msgs = append(msgs, store.Message{Role: roleUser, Content: "question " + string(rune('a'+i)), Seq: i * 2})
		msgs = append(msgs, store.Message{Role: roleAssistant, Content: "answer " + string(rune('a'+i)), Seq: i*2 + 1})
	}
	const keep = 4
	full, _ := buildRequest(conv, msgs, profile.Default(), nil, "")
	cut, _ := buildRequestTailCut(conv, msgs, profile.Default(), nil, "", keep)
	if len(cut.Messages) != len(full.Messages)-keep {
		t.Fatalf("cut sent %d messages, want %d (the live request minus the last %d)", len(cut.Messages), len(full.Messages)-keep, keep)
	}
	for i, m := range cut.Messages {
		if !sameWireMessage(m, full.Messages[i]) {
			t.Fatalf("cut message %d diverges from the live request's (the cut must be a strict prefix): %+v vs %+v", i, m, full.Messages[i])
		}
	}
	if len(cut.System) != len(full.System) {
		t.Fatalf("cut System = %d part(s), live = %d (identical — only the tail drops)", len(cut.System), len(full.System))
	}
	// With a PENDING directive: the cut drops the tail, ends in the SAME
	// directive.
	hist := append(append([]store.Message{}, msgs...),
		store.Message{Role: roleCheckpoint, Content: checkpointDirective(), CheckpointState: store.CheckpointPending, Seq: 16})
	full2, _ := buildRequest(conv, hist, profile.Default(), nil, "")
	cut2, _ := buildRequestTailCut(conv, hist, profile.Default(), nil, "", keep)
	if len(cut2.Messages) != len(full2.Messages)-keep {
		t.Fatalf("cut (directive) sent %d messages, want %d", len(cut2.Messages), len(full2.Messages)-keep)
	}
	for i := 0; i < len(cut2.Messages)-1; i++ {
		if !sameWireMessage(cut2.Messages[i], full2.Messages[i]) {
			t.Fatalf("cut (directive) message %d diverges from the live request's (the cut must be a strict prefix): %+v vs %+v", i, cut2.Messages[i], full2.Messages[i])
		}
	}
	lastC := cut2.Messages[len(cut2.Messages)-1]
	lastF := full2.Messages[len(full2.Messages)-1]
	if !sameWireMessage(lastC, lastF) {
		t.Fatalf("the cut request does not end in the live request's directive (the instruction must ride the force-path request too): %+v vs %+v", lastC, lastF)
	}
}
