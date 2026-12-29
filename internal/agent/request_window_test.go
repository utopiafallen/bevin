package agent

import (
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/profile"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// TestBuildRequestWindowOverrideAndDirective pins the compaction-loop
// window shape: an explicit window renders as given (no after-summary
// selection), the summary override replaces the stored summary in the
// summary slot, and the harness directive renders last — transiently,
// with no directive row in msgs.
func TestBuildRequestWindowOverrideAndDirective(t *testing.T) {
	conv := &store.Conversation{ID: "c1", FrozenSystemPrompt: "You are Bevin."}
	msgs := []store.Message{
		{Role: roleSummary, Content: "STORED-SUMMARY", Seq: 0},
		{Role: roleUser, Content: "question one", Seq: 1},
		{Role: roleAssistant, Content: "answer one", Seq: 2},
		{Role: roleUser, Content: "question two", Seq: 3},
		{Role: roleAssistant, Content: "answer two", Seq: 4},
	}
	override := "TRANSIENT-SUMMARY"
	req, est := buildRequestWindow(conv, msgs, profile.Default(), nil, "", &override, msgs[1:3])
	if est <= 0 {
		t.Fatalf("est = %d, want > 0", est)
	}
	if len(req.System) != 2 {
		t.Fatalf("System = %d part(s), want 2 (prompt + summary slot)", len(req.System))
	}
	if !strings.Contains(req.System[1].Text, "TRANSIENT-SUMMARY") {
		t.Fatalf("summary slot = %q, want the override", req.System[1].Text)
	}
	if strings.Contains(req.System[1].Text, "STORED-SUMMARY") {
		t.Fatalf("summary slot = %q, want the override, not the stored summary", req.System[1].Text)
	}
	if len(req.Messages) != 3 {
		t.Fatalf("Messages = %d, want 3 (2 window messages + directive)", len(req.Messages))
	}
	if req.Messages[0].Text != "question one" || req.Messages[1].Text != "answer one" {
		t.Fatalf("window messages = %+v, want question one + answer one", req.Messages[:2])
	}
	last := req.Messages[2]
	if last.Role != provider.RoleUser || !strings.Contains(last.Text, "CONTEXT CHECKPOINT") {
		t.Fatalf("last message = %+v, want the harness directive as a user message", last)
	}
	// A nil override falls back to the latest stored summary.
	req2, _ := buildRequestWindow(conv, msgs, profile.Default(), nil, "", nil, msgs[1:3])
	if len(req2.System) != 2 || !strings.Contains(req2.System[1].Text, "STORED-SUMMARY") {
		t.Fatalf("nil override: System = %+v, want the stored summary in the slot", req2.System)
	}
}

// TestBuildRequestWindowIsStrictPrefixOfLive pins the loop's cache
// invariant: a window that is a prefix of the live selection renders as
// a strict prefix of the live request (element-identical), with only
// the directive appended.
func TestBuildRequestWindowIsStrictPrefixOfLive(t *testing.T) {
	conv := &store.Conversation{ID: "c1", FrozenSystemPrompt: "You are Bevin."}
	var msgs []store.Message
	for i := 0; i < 8; i++ {
		msgs = append(msgs, store.Message{Role: roleUser, Content: "question " + string(rune('a'+i)), Seq: i * 2})
		msgs = append(msgs, store.Message{Role: roleAssistant, Content: "answer " + string(rune('a'+i)), Seq: i*2 + 1})
	}
	full, _ := buildRequest(conv, msgs, profile.Default(), nil, "")
	req, _ := buildRequestWindow(conv, msgs, profile.Default(), nil, "", nil, msgs[:12])
	if len(req.Messages) != len(full.Messages)-len(msgs)+12+1 {
		t.Fatalf("window sent %d messages, want %d (12 window + directive)", len(req.Messages), 13)
	}
	for i := 0; i < 12; i++ {
		if !sameWireMessage(req.Messages[i], full.Messages[i]) {
			t.Fatalf("window message %d diverges from the live request (must be a strict prefix): %+v vs %+v", i, req.Messages[i], full.Messages[i])
		}
	}
	if len(req.System) != len(full.System) {
		t.Fatalf("window System = %d part(s), live = %d (identical)", len(req.System), len(full.System))
	}
	if last := req.Messages[len(req.Messages)-1]; last.Role != provider.RoleUser || !strings.Contains(last.Text, "CONTEXT CHECKPOINT") {
		t.Fatalf("last message = %+v, want the directive", last)
	}
}
