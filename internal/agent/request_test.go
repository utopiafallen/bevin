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
