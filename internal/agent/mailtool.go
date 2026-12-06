// send_agent_mail — the agent-mail SEND tool (agent mail stage 2).
//
// The agent sends email autonomously as the user's agent: the recipient
// sees "<user>'s bevin" as the sender, from the user's agent mailbox
// (provisioned by the stage-1 reconciler), and the user is not cc'd or
// otherwise in the loop (the user asked the agent to send it — the reply
// comes back to the agent's mailbox and routes to this conversation via
// the Message-ID stamp; stage 3 picks it up).
//
// Like web_search / image_analyze: registered unconditionally, OFFERED on
// the wire only while the live config has an agent-mail provider
// configured (the wireTools filter — an admin save applies from the next
// turn, no restart), and a stray call that still lands (the model
// imitating it from its own history after an admin disabled the section)
// gets the structured not-enabled result, not a crash.
//
// The executor stays thin on purpose: it validates the model's arguments
// and delegates to the server-installed send path (a — the server's
// AgentMailSendFunc), which owns the live-config read, the identity
// lookup, the 1-element Reconcile for a missing mailbox, and the SMTP
// send (internal/agentmail's data plane). The agent package does not know
// about the server store or the provider.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/store"
)

// agentMailDescription is the model-facing wire description (the brevity
// contract: stands alone, no padding — arg details live in the parameter
// descriptions).
const agentMailDescription = `Send an email as the user's bevin agent: the recipient sees "<user>'s bevin" as the sender, and the user is NOT in the loop (no cc — the user asked you to send it, and replies land in this conversation). Use it when the user asks you to email someone, or when an action you took should notify an outside party by email. The body is markdown; the recipient gets plain text and HTML.`

// agentMailArgs is one send_agent_mail call's arguments (the model's JSON).
type agentMailArgs struct {
	To      string `json:"to"`
	Subject string `json:"subject"`
	Body    string `json:"body"`
}

// registerAgentMailTool wires send_agent_mail into the registry (called
// from New; the per-turn offer is the wireTools filter).
func registerAgentMailTool(r *ToolRegistry, a *Agent) error {
	return r.Register(Tool{
		Name:        "send_agent_mail",
		Description: agentMailDescription,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"to": map[string]any{
					"type":        "string",
					"description": "the recipient's email address (a single address per call)",
				},
				"subject": map[string]any{
					"type":        "string",
					"description": "the email subject (one line)",
				},
				"body": map[string]any{
					"type":        "string",
					"description": "the email body, in markdown",
				},
			},
			"required": []string{"to", "subject", "body"},
		},
		Execute: executeAgentMail(a),
	})
}

// executeAgentMail is the send_agent_mail executor. Every failure mode is a
// RESULT back to the model (the self-healing signal), never a turn error —
// the same contract as web_search. The conversation id rides the context
// (the ctxConversationKey plumbing, the memory tools' same harness
// pattern): it stamps the sent message so stage 3 can route the reply back
// to this conversation.
func executeAgentMail(a *Agent) func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	return func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
		var p agentMailArgs
		if err := json.Unmarshal(args, &p); err != nil {
			return fmt.Sprintf("invalid arguments: %v — send_agent_mail needs \"to\" (the recipient address), \"subject\", and \"body\" (markdown).", err), nil
		}
		p.To = strings.TrimSpace(p.To)
		if p.To == "" || strings.TrimSpace(p.Subject) == "" || strings.TrimSpace(p.Body) == "" {
			return "send_agent_mail needs all three fields: \"to\" (the recipient address), \"subject\", and \"body\" (markdown).", nil
		}
		// Live config (the npCfg pattern): an admin save applies from the
		// next call, no restart.
		if !a.agentMailState().Configured() {
			return "agent mail is not enabled on this server (no agent-mail provider configured).", nil
		}
		convID := conversationFromContext(ctx)
		// Egress audit (the design log's AUDIT step 2, mail lane): the
		// OBSERVED row is the SEND ATTEMPT (a later cooldown/budget
		// refusal still shows the intent) — recipient + subject,
		// metadata only (the body never reaches the trail).
		a.recordEgress(ctx, handle, "mail", store.KindObserved, mailHostFor(p.To), "to: "+p.To+" — subject: "+p.Subject)
		fromAddr, err := a.sendAgentMail(ctx, handle, convID, p.To, p.Subject, p.Body)
		if err != nil {
			// The error text is model-facing and self-contained (the send
			// gate's rejections — cooldown, budget — carry their own
			// "do not resend / stop and report" guidance).
			return fmt.Sprintf("send_agent_mail: %v", err), nil
		}
		return fmt.Sprintf("sent an email to %s from %s (subject: %q).", p.To, fromAddr, p.Subject), nil
	}
}

// agentMailState returns the live agent-mail section (read under cfgMu, the
// npCfg pattern — the same accessor wireTools uses for the per-turn offer,
// so the wire and the executor never disagree).
func (a *Agent) agentMailState() config.AgentMail {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	return a.cfg.AgentMail
}

// sendAgentMail runs the server-installed send path (nil-safe — a server
// that never installed it reports the wiring gap instead of crashing).
func (a *Agent) sendAgentMail(ctx context.Context, handle, convID, to, subject, body string) (string, error) {
	a.cfgMu.Lock()
	f := a.SendAgentMail
	a.cfgMu.Unlock()
	if f == nil {
		return "", fmt.Errorf("agent mail sending is not wired on this server")
	}
	return f(ctx, handle, convID, to, subject, body)
}
