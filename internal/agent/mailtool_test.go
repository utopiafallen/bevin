package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
)

// configuredAgentMail is a live-configured agent-mail section (the test
// never dials a provider — the send path is the server's; here it is the
// CONFIG state the wire filter + executor read).
func configuredAgentMail() config.AgentMail {
	return config.AgentMail{
		Enabled: true, Provider: "mailcow", BaseURL: "https://mail.example.com",
		APIKey: "k", Domain: "example.com", SmtpPort: 465,
	}
}

// TestAgentMailNotEnabled — with no agent-mail provider configured (the
// default), send_agent_mail is NOT offered on the wire (wireTools filters
// it), it stays REGISTERED (the dispatch invariant), and a stray call that
// still lands gets the structured not-enabled result (not a crash).
func TestAgentMailNotEnabled(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()

	names, _ := wireToolNames(a.wireTools(nil, nil, ""))
	if names["send_agent_mail"] {
		t.Fatal("send_agent_mail must not be offered while the admin has no agent-mail provider configured")
	}
	tl, ok := a.tools.Get("send_agent_mail")
	if !ok {
		t.Fatal("send_agent_mail must stay REGISTERED (only the wire hides it)")
	}
	res, err := tl.Execute(context.Background(), "alice", json.RawMessage(`{"to":"x@example.com","subject":"s","body":"b"}`))
	if err != nil {
		t.Fatalf("a stray call must be a RESULT, not an error: %v", err)
	}
	if !strings.Contains(res, "not enabled") {
		t.Errorf("the stray-call result should say the feature is not enabled: %.200s", res)
	}
}

// TestAgentMailEnabled — with a provider configured: the wire offers
// send_agent_mail, and the executor runs the server-installed send path
// with the turn's arguments + the conversation id from the context.
func TestAgentMailEnabled(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Lock()
	a.cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Unlock()

	names, _ := wireToolNames(a.wireTools(nil, nil, ""))
	if !names["send_agent_mail"] {
		t.Fatal("send_agent_mail must be offered while the admin has a provider configured")
	}

	// The server-installed send path (a fake standing in for the server's
	// data plane — the executor must pass through verbatim).
	var gotHandle, gotConv, gotTo, gotSubject, gotBody string
	a.SendAgentMail = func(ctx context.Context, handle, convID, to, subject, body string) (string, error) {
		gotHandle, gotConv, gotTo, gotSubject, gotBody = handle, convID, to, subject, body
		return "alice@example.com", nil
	}
	tl, _ := a.tools.Get("send_agent_mail")
	conv := "0123456789abcdef01234567"
	res, err := tl.Execute(context.WithValue(context.Background(), ctxConversationKey, conv), "alice",
		json.RawMessage(`{"to":"x@example.com","subject":"Hello","body":"Hi **there**"}`))
	if err != nil {
		t.Fatalf("the send must be a result, not an error: %v", err)
	}
	if gotHandle != "alice" || gotConv != conv || gotTo != "x@example.com" || gotSubject != "Hello" || gotBody != "Hi **there**" {
		t.Errorf("the send path got handle=%q conv=%q to=%q subject=%q body=%q", gotHandle, gotConv, gotTo, gotSubject, gotBody)
	}
	if !strings.Contains(res, "x@example.com") || !strings.Contains(res, "alice@example.com") {
		t.Errorf("the success result should name the recipient + the from address: %.200s", res)
	}
	if !strings.Contains(res, "this conversation") {
		t.Errorf("a conversation-stamped send should tell the model where replies land: %.200s", res)
	}

	// A send failure is a RESULT (the model's self-healing signal), never
	// a turn error.
	a.SendAgentMail = func(ctx context.Context, handle, convID, to, subject, body string) (string, error) {
		return "", context.DeadlineExceeded
	}
	res, err = tl.Execute(context.Background(), "alice", json.RawMessage(`{"to":"x@example.com","subject":"s","body":"b"}`))
	if err != nil {
		t.Fatalf("a failed send must be a result, not an error: %v", err)
	}
	if !strings.Contains(res, "send_agent_mail") {
		t.Errorf("the failure result should say the send failed: %.200s", res)
	}
}

// TestAgentMailBadArgs — malformed/missing arguments are structured
// results (a bad argument is a tool result back to the model, never a
// crash — the registry's contract).
func TestAgentMailBadArgs(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.cfgMu.Lock()
	a.cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Unlock()
	tl, _ := a.tools.Get("send_agent_mail")

	for _, args := range []string{
		`{not json`,
		`{}`,
		`{"to":"","subject":"s","body":"b"}`,
		`{"to":"x@example.com","subject":"","body":"b"}`,
		`{"to":"x@example.com","subject":"s","body":"  "}`,
	} {
		res, err := tl.Execute(context.Background(), "alice", json.RawMessage(args))
		if err != nil {
			t.Fatalf("args %s: must be a result, not an error: %v", args, err)
		}
		if res == "" {
			t.Errorf("args %s: empty result", args)
		}
	}
}

// TestAgentMailDisabledAtCallTime — configured when the turn started,
// disabled by the time the call lands (the npCfg race): the executor reads
// live and reports not-enabled.
func TestAgentMailDisabledAtCallTime(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.cfgMu.Lock()
	a.cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Unlock()
	tl, _ := a.tools.Get("send_agent_mail")
	a.cfgMu.Lock()
	a.cfg.AgentMail = config.AgentMail{} // admin disabled it mid-turn
	a.cfgMu.Unlock()
	res, err := tl.Execute(context.Background(), "alice", json.RawMessage(`{"to":"x@example.com","subject":"s","body":"b"}`))
	if err != nil {
		t.Fatalf("must be a result, not an error: %v", err)
	}
	if !strings.Contains(res, "not enabled") {
		t.Errorf("the result should say agent mail is not enabled: %.200s", res)
	}
}
