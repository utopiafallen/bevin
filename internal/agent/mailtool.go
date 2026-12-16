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
// and delegates to the server-installed send path (the Agent's
// SendAgentMail seam), which owns the live-config read, the identity
// lookup, the 1-element Reconcile for a missing mailbox, and the SMTP
// send (internal/agentmail's data plane). The agent package does not know
// about the server store or the provider. Attachments are the one
// exception to "arguments pass through verbatim": the model hands file
// PATHS and the executor reads them (the seam carries bytes + basename —
// presentation is the send path's).
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/store"
)

// agentMailDescription is the model-facing wire description (the brevity
// contract: stands alone, no padding — arg details live in the parameter
// descriptions).
const agentMailDescription = `Send an email as the user's bevin agent: the recipient sees "<user>'s bevin" as the sender, and the user is NOT in the loop (no cc — the user asked you to send it, and replies land in this conversation). Use it when the user asks you to email someone, or when an action you took should notify an outside party by email. The body is markdown in "body"; for a layout markdown cannot express (styled tables, controlled image widths) pass raw HTML in "body_html" instead — it goes out verbatim as the HTML part and its text/plain part is derived automatically (pass "body" too to supply a better plain version). Attach files by listing absolute paths in "attachments" (each goes out as a mail attachment — e.g. a screenshot you captured). Image attachments (png/jpg/jpeg/gif/webp) can ALSO be embedded in the body: reference one with a cid: URI — markdown ![label](cid:NAME@bevin.local), raw HTML <img src="cid:NAME@bevin.local"> — where NAME is the attachment's filename without its extension, lower-cased, non-alphanumerics as hyphens (C:\shots\GAGAKU.png → cid:gagaku@bevin.local). Referenced images render in the HTML (a table with a photo per row works); every image also arrives as a named file.`

// agentMailArgs is one send_agent_mail call's arguments (the model's JSON).
// Body is the markdown source (the default mode); BodyHTML, when
// non-empty, selects the raw-HTML mode (the HTML part goes out verbatim;
// the plain part is derived from it unless Body is given alongside as
// the better plain version).
type agentMailArgs struct {
	To          string   `json:"to"`
	Subject     string   `json:"subject"`
	Body        string   `json:"body"`
	BodyHTML    string   `json:"body_html"`
	Attachments []string `json:"attachments"`
}

// MailAttachment is one file attached to a send_agent_mail message: the
// name the recipient sees (the file's basename) + the content the
// executor read. The agent package stays presentation-free (the seam
// pattern — like the send path itself): the MIME type and the transfer
// encoding are the server's send path to decide (the data plane's
// OutboundAttachment is its wire-side twin).
type MailAttachment struct {
	Name string
	Data []byte
}

// The egress envelope's budget: attachments go out base64 (~33%
// inflation), so the caps keep a maxed send under the ~25 MB envelope of
// common relays.
const (
	maxMailAttachments      = 5
	maxMailAttachmentBytes  = 10 << 20
	maxMailAttachmentsBytes = 15 << 20
)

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
					"description": "the email body, in markdown (omit when using body_html)",
				},
				"body_html": map[string]any{
					"type":        "string",
					"description": "optional — the email body as raw HTML, sent verbatim as the HTML part (its text/plain part is derived automatically; pass \"body\" too to supply a better plain version). Use it for layouts markdown cannot express — styled tables, controlled image widths. Inline images: <img src=\"cid:NAME@bevin.local\">.",
				},
				"attachments": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "optional — absolute paths of files to send as mail attachments (e.g. a screenshot you captured; at most 5 files, each at most 10 MB; images can be embedded in the body — see the tool description)",
				},
			},
			"required": []string{"to", "subject"},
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
			return fmt.Sprintf("invalid arguments: %v — send_agent_mail needs \"to\" (the recipient address), \"subject\", and a body — markdown in \"body\" or raw HTML in \"body_html\".", err), nil
		}
		p.To = strings.TrimSpace(p.To)
		if p.To == "" || strings.TrimSpace(p.Subject) == "" || (strings.TrimSpace(p.Body) == "" && strings.TrimSpace(p.BodyHTML) == "") {
			return "send_agent_mail needs \"to\" (the recipient address), \"subject\", and a body — markdown in \"body\" or raw HTML in \"body_html\".", nil
		}
		// Live config (the npCfg pattern): an admin save applies from the
		// next call, no restart.
		if !a.agentMailState().Configured() {
			return "agent mail is not enabled on this server (no agent-mail provider configured).", nil
		}
		// Attachments are read HERE — the thin-executor boundary: the
		// model hands paths, and the executor validates + reads before
		// anything is sent (a missing or over-cap file is a result,
		// never a partial send). Presentation (MIME, encoding) is the
		// send path's.
		if len(p.Attachments) > maxMailAttachments {
			return fmt.Sprintf("send_agent_mail: %d attachments — at most %d per message.", len(p.Attachments), maxMailAttachments), nil
		}
		var atts []MailAttachment
		names := make([]string, 0, len(p.Attachments))
		total := 0
		for _, path := range p.Attachments {
			path = strings.TrimSpace(path)
			if !filepath.IsAbs(path) {
				return fmt.Sprintf("send_agent_mail: attachment %q is not an absolute path — attachments take absolute paths in the user's environment.", path), nil
			}
			// The path is the USER-ENVIRONMENT view (what the browser
			// screenshot reports and the model copies back). This executor
			// reads from the SERVER filesystem, where that same file lives
			// under the user dir — map it back. A path outside the data
			// dir (a server-local file) is left where it is.
			readPath := a.serverPathForUserPath(handle, path)
			fi, err := os.Stat(readPath)
			if err != nil {
				return fmt.Sprintf("send_agent_mail: cannot read attachment %s: %v — the file must exist and be readable in the user's environment.", path, err), nil
			}
			if fi.IsDir() {
				return fmt.Sprintf("send_agent_mail: attachment %s is a directory, not a file.", path), nil
			}
			if fi.Size() > maxMailAttachmentBytes {
				return fmt.Sprintf("send_agent_mail: attachment %s is %d bytes — over the %d-byte per-file cap.", path, fi.Size(), maxMailAttachmentBytes), nil
			}
			total += int(fi.Size())
			if total > maxMailAttachmentsBytes {
				return fmt.Sprintf("send_agent_mail: the attachments total more than the %d-byte cap.", maxMailAttachmentsBytes), nil
			}
			data, err := os.ReadFile(readPath)
			if err != nil {
				return fmt.Sprintf("send_agent_mail: reading attachment %s: %v", path, err), nil
			}
			name := filepath.Base(path)
			atts = append(atts, MailAttachment{Name: name, Data: data})
			names = append(names, name)
		}
		convID := conversationFromContext(ctx)
		// Egress audit: the
		// OBSERVED row is the SEND ATTEMPT (a later cooldown/budget
		// refusal still shows the intent) — recipient + subject + the
		// attached file names, metadata only (the body never reaches
		// the trail).
		meta := "to: " + p.To + " — subject: " + p.Subject
		if len(names) > 0 {
			meta += " — files: " + strings.Join(names, ", ")
		}
		a.recordEgress(ctx, handle, "mail", store.KindObserved, mailHostFor(p.To), meta)
		fromAddr, err := a.sendAgentMail(ctx, handle, convID, p.To, p.Subject, p.Body, p.BodyHTML, atts)
		if err != nil {
			// The error text is model-facing and self-contained (the send
			// gate's rejections — cooldown, budget — carry their own
			// "do not resend / stop and report" guidance).
			return fmt.Sprintf("send_agent_mail: %v", err), nil
		}
		if len(atts) > 0 {
			return fmt.Sprintf("sent an email to %s from %s (subject: %q, attachments: %s).", p.To, fromAddr, p.Subject, strings.Join(names, ", ")), nil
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
func (a *Agent) sendAgentMail(ctx context.Context, handle, convID, to, subject, body, bodyHTML string, atts []MailAttachment) (string, error) {
	a.cfgMu.Lock()
	f := a.SendAgentMail
	a.cfgMu.Unlock()
	if f == nil {
		return "", fmt.Errorf("agent mail sending is not wired on this server")
	}
	return f(ctx, handle, convID, to, subject, body, bodyHTML, atts)
}
