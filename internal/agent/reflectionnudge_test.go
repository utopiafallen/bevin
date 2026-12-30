package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/store"
)

// The REFLECTION NUDGE: the signal (a settled turn that cleared the
// "real work" bar stamps the conversation), the two delivery paths
// (the next turn start — the preferred one — and the idle sweep at
// the deadline), and the gate's exclusions.

const reflToolCallBody = `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"refltool","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`

func reflFinalBody(reply string) []byte {
	return []byte(`{"choices":[{"message":{"role":"assistant","content":"` + reply + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":10,"total_tokens":15}}`)
}

// reflNewAgent — the kvNewAgent shape (a real llama provider against a
// fake server), with the "real work" bar shortened to 2 (a two-call
// turn clears it) — the Agent field's test-override pattern.
func reflNewAgent(t *testing.T, srvURL string) *Agent {
	t.Helper()
	a := kvNewAgent(t, srvURL)
	a.ReflectionNudgeMinToolCalls = 2
	if err := a.tools.Register(Tool{
		Name:        "refltool",
		Description: "test tool",
		Parameters:  map[string]any{},
		Execute: func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
			return "ok", nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	return a
}

func reflCheckins(t *testing.T, us *store.UserStore, convID string) []string {
	t.Helper()
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range msgs {
		if m.Role == roleCheckin && strings.Contains(m.Content, "REFLECTION NUDGE") {
			out = append(out, m.Content)
		}
	}
	return out
}

// TestReflectionNudgeStampAndTurnStartDelivery — the full preferred
// path: a turn that cleared the bar settles with the stamp (seq,
// call count, reply head), and the NEXT turn's start takes it — the
// checkin row carries the nudge (the work is still verbatim in
// context) and the flag is consumed.
func TestReflectionNudgeStampAndTurnStartDelivery(t *testing.T) {
	toolCall := []byte(reflToolCallBody)
	srv, _ := recordedKVServer(t, func(n int) []byte {
		if n == 1 || n == 2 { // turn 1's two tool calls
			return toolCall
		}
		return reflFinalBody("shipped the popover")
	})
	a := reflNewAgent(t, srv.URL)
	ctx := context.Background()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("refl conv", "m1")
	if err != nil {
		t.Fatal(err)
	}

	// Turn 1: two tool calls (the bar = 2) → settles with the stamp.
	if _, _, err := a.Turn(ctx, "u1", conv.ID, "do the work", nil, nil, 0); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	row, err := us.GetConversation(conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.ReflectionNudge == "" {
		t.Fatal("turn 1 cleared the bar (2 tool calls) but the stamp is missing")
	}
	var p reflectionNudgePayload
	if err := json.Unmarshal([]byte(row.ReflectionNudge), &p); err != nil {
		t.Fatalf("stamp payload: %v", err)
	}
	if p.Calls != 2 || p.Seq <= 0 || !strings.Contains(p.Reply, "shipped the popover") {
		t.Fatalf("stamp = %+v, want calls=2, seq>0, the reply head", p)
	}

	// Turn 2 (0 tool calls): the start takes the stamp — the checkin
	// row carries the nudge, the flag is consumed.
	if _, _, err := a.Turn(ctx, "u1", conv.ID, "what now", nil, nil, 0); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	lines := reflCheckins(t, us, conv.ID)
	if len(lines) != 1 {
		t.Fatalf("turn 2's REFLECTION NUDGE rows = %d, want exactly 1 (delivery A)", len(lines))
	}
	if !strings.Contains(lines[0], "2 tool calls") || !strings.Contains(lines[0], "shipped the popover") {
		t.Fatalf("nudge line = %q, want the call count + the reply head", lines[0])
	}
	if row, _ := us.GetConversation(conv.ID); row.ReflectionNudge != "" {
		t.Fatalf("the flag survived the delivery: %q", row.ReflectionNudge)
	}
}

// TestReflectionNudgeBelowThresholdNotStamped — a turn UNDER the bar
// settles clean (no stamp, no later nudge): the threshold keeps small
// talk from nagging.
func TestReflectionNudgeBelowThresholdNotStamped(t *testing.T) {
	toolCall := []byte(reflToolCallBody)
	srv, _ := recordedKVServer(t, func(n int) []byte {
		if n == 1 {
			return toolCall
		}
		return reflFinalBody("done")
	})
	a := reflNewAgent(t, srv.URL)
	ctx := context.Background()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("small conv", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Turn(ctx, "u1", conv.ID, "quick question", nil, nil, 0); err != nil {
		t.Fatalf("turn: %v", err)
	}
	row, err := us.GetConversation(conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.ReflectionNudge != "" {
		t.Fatalf("a 1-call turn (bar 2) stamped: %q", row.ReflectionNudge)
	}
	if _, _, err := a.Turn(ctx, "u1", conv.ID, "another", nil, nil, 0); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if lines := reflCheckins(t, us, conv.ID); len(lines) != 0 {
		t.Fatalf("nudge rows after small turns = %d, want 0", len(lines))
	}
}

// TestReflectionNudgeHarnessTurnsDoNotStamp — the "real work" bar
// counts user turns only: a wake turn (agent message) or a reflection
// wake that clears the tool-call bar stamps nothing, so reflection
// work can never re-arm the nudge.
func TestReflectionNudgeHarnessTurnsDoNotStamp(t *testing.T) {
	toolCall := []byte(reflToolCallBody)
	srv, _ := recordedKVServer(t, func(n int) []byte {
		if n <= 2 { // the wake turn's two tool calls
			return toolCall
		}
		return reflFinalBody("wake work done")
	})
	a := reflNewAgent(t, srv.URL)
	ctx := context.Background()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("wake conv", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Turn(withWakeTrigger(ctx, wakeKindAgentMsg, "agent message arrived"), "u1", conv.ID, "", nil, nil, 0); err != nil {
		t.Fatalf("wake turn: %v", err)
	}
	if row, _ := us.GetConversation(conv.ID); row.ReflectionNudge != "" {
		t.Fatalf("a wake turn (2 tool calls) stamped: %q", row.ReflectionNudge)
	}
	// Direct gate: a reflection-wake kind stamps nothing either.
	a.maybeStampReflectionNudge(us, conv, turnKindReflectionWake, false, 9, 1, "done", []string{"exec"})
	if row, _ := us.GetConversation(conv.ID); row.ReflectionNudge != "" {
		t.Fatalf("a reflection-wake stamp attempt stuck: %q", row.ReflectionNudge)
	}
}

// TestReflectionNudgeIdleSweepWakesConversation — delivery B: the user
// never returns within the deadline, so the sweep wakes the
// conversation with a reflection turn whose start takes the stamp
// (the delayed form, with the re-read hint) — exactly one nudge per
// stamp, and the wake turn itself stamps nothing.
func TestReflectionNudgeIdleSweepWakesConversation(t *testing.T) {
	srv, _ := recordedKVServer(t, func(n int) []byte {
		return reflFinalBody("reflected")
	})
	a := reflNewAgent(t, srv.URL)
	defer a.Close()
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("idle conv", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.AppendMessage(conv.ID, "user", "work", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := us.AppendMessage(conv.ID, "assistant", "done the work", "", "", nil); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(reflectionNudgePayload{
		Seq:   1,
		At:    time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339), // over the 1h deadline
		Calls: 9,
		Reply: "done the work",
	})
	if err := us.SetConversationReflectionNudge(conv.ID, string(payload)); err != nil {
		t.Fatal(err)
	}
	a.sweepReflectionNudges(context.Background())
	waitFor(t, func() bool { return len(reflCheckins(t, us, conv.ID)) == 1 }, "the reflection wake to deliver the nudge")
	lines := reflCheckins(t, us, conv.ID)
	if !strings.Contains(lines[0], "re-read it from the conversation's history") {
		t.Fatalf("nudge line lacks the delayed re-read hint: %q", lines[0])
	}
	if row, _ := us.GetConversation(conv.ID); row.ReflectionNudge != "" {
		t.Fatalf("the wake left a stamp behind: %q", row.ReflectionNudge)
	}
	// A second pass finds nothing (the stamp is consumed) and the wake
	// turn stamped nothing itself.
	a.sweepReflectionNudges(context.Background())
	time.Sleep(300 * time.Millisecond)
	if lines := reflCheckins(t, us, conv.ID); len(lines) != 1 {
		t.Fatalf("second sweep duplicated the nudge: %d rows", len(lines))
	}
}

// TestReflectionNudgePersonaCheckOnlyForOutwardTurns pins Section
// 10: the persona check rides only turns that created a job,
// contacted externally, or opened a new audience — ordinary private
// 1:1 work stays silent on personas, and the check never
// self-activates.
func TestReflectionNudgePersonaCheckOnlyForOutwardTurns(t *testing.T) {
	if personaCheckNeeded([]string{"remember", "user_data_search", "exec"}) {
		t.Fatal("ordinary private 1:1 tools must not trigger the persona check")
	}
	for _, tools := range [][]string{{"cron_define"}, {"send_agent_mail"}, {"agent_message"}, {"interactive_exec"}} {
		if !personaCheckNeeded(tools) {
			t.Fatalf("%v must trigger the persona check", tools)
		}
	}
	plain := renderReflectionNudge(reflectionNudgePayload{Calls: 9, Reply: "done"}, false)
	if strings.Contains(strings.ToLower(plain), "persona") {
		t.Fatalf("ordinary nudge must stay silent on personas: %q", plain)
	}
	flagged := renderReflectionNudge(reflectionNudgePayload{Calls: 9, Reply: "done", PersonaCheck: true}, false)
	if !strings.Contains(flagged, "Persona check") || !strings.Contains(flagged, "never self-activate") {
		t.Fatalf("flagged nudge missing the draft-only persona check: %q", flagged)
	}
	// Stamp-level: a private turn's payload carries no persona_check.
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.ReflectionNudgeMinToolCalls = 2
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("private", "m1")
	if err != nil {
		t.Fatal(err)
	}
	a.maybeStampReflectionNudge(us, conv, turnKindUser, false, 5, 1, "done", []string{"remember", "exec"})
	row, err := us.GetConversation(conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	var p reflectionNudgePayload
	if err := json.Unmarshal([]byte(row.ReflectionNudge), &p); err != nil {
		t.Fatal(err)
	}
	if p.PersonaCheck {
		t.Fatalf("private turn stamped with persona_check: %+v", p)
	}
	a.maybeStampReflectionNudge(us, conv, turnKindUser, false, 5, 1, "done", []string{"cron_define"})
	row, _ = us.GetConversation(conv.ID)
	if err := json.Unmarshal([]byte(row.ReflectionNudge), &p); err != nil || !p.PersonaCheck {
		t.Fatalf("job-creation turn must stamp persona_check: %+v err=%v", p, err)
	}
}
