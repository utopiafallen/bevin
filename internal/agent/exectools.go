package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/utopiafallen/bevin/internal/sandbox"
	"github.com/utopiafallen/bevin/internal/vault"
)

// exec (the design log's AGENT SANDBOX TOOL section): the blocking one-shot
// command in the user's persistent per-user environment. The environment's
// shell interprets the command (arbitrary code is the point — bevin does
// not sanitize it); the environment is AUTO-ENSURED on first use (isolation
// + persistence come from the runtime). A non-zero exit is a RESULT, not an
// error; everything that errors is infrastructure (no backend, the
// environment could not be started, a timeout) and gets a structured
// model-facing result with the recovery path:
//
//	timeout → the two-branch hint (it was waiting on input → re-run via
//	interactive_exec; it was genuinely long → raise timeout_seconds).
//
// Output budget: the LAST 64 KB of the combined result + an "N bytes of
// earlier output omitted" notice — exec output is re-derivable (the model
// re-runs with a narrower command or head/tail), unlike a web page read.

const (
	execDefaultTimeoutSec = 60
	execMaxTimeoutSec     = 300
	execOutputTailBytes   = 64 << 10
)

type execArgs struct {
	Command        string `json:"command"`
	Cwd            string `json:"cwd"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

func registerExecTool(r *ToolRegistry, a *Agent) error {
	return r.Register(Tool{
		Name:        "exec",
		Description: "Run a NON-INTERACTIVE command in the user's persistent environment (a full OS — install what you need; it persists across restarts). Pass non-interactive flags where they exist; if the command may prompt, use interactive_exec instead. Returns the exit code, stdout and stderr — a non-zero exit is a result, not an error.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{
					"type":        "string",
					"description": "the command line (the environment's shell interprets it)",
				},
				"cwd": map[string]any{
					"type":        "string",
					"description": "working directory inside the environment (absolute path; default: the mapped data dir)",
				},
				"timeout_seconds": map[string]any{
					"type":        "integer",
					"description": fmt.Sprintf("max run time in seconds (default %d, max %d)", execDefaultTimeoutSec, execMaxTimeoutSec),
				},
			},
			"required": []string{"command"},
		},
		Execute: a.execExec,
	})
}

// execExec — exec.
func (a *Agent) execExec(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	var ea execArgs
	if err := json.Unmarshal(args, &ea); err != nil {
		return fmt.Sprintf("invalid arguments: %v — \"command\" is required.", err), nil
	}
	ea.Command = strings.TrimSpace(ea.Command)
	if ea.Command == "" {
		return "exec needs a non-empty \"command\".", nil
	}
	cwd := strings.TrimSpace(ea.Cwd)
	if cwd != "" {
		p, err := containerPath(cwd)
		if err != nil {
			return err.Error(), nil
		}
		cwd = p
	}
	timeout := execDefaultTimeoutSec
	if ea.TimeoutSeconds > 0 {
		timeout = ea.TimeoutSeconds
	}
	if timeout > execMaxTimeoutSec {
		timeout = execMaxTimeoutSec
	}
	bk := a.containerBackend()
	if bk == nil {
		return "command execution is unavailable on this server (no execution environment).", nil
	}
	// Auto-ensure on first use: the target is the user's OWN persistent
	// per-user environment (the scoping that makes it "the user's
	// environment" — isolation + persistence from the runtime).
	if a.envDenied(handle) {
		return "the admin account has no user environment — this tool is unavailable.", nil
	}
	if _, err := bk.Ensure(ctx, handle); err != nil {
		return "the user's environment could not be started: " + err.Error(), nil
	}
	// Egress audit (the design log's AUDIT step 2, exec lane): the
	// DECLARED hosts of the command text — the environment's socket
	// layer is not observable in v1, so the trail records what the
	// command names, labeled declared. PRE-substitution by construction
	// (this runs before the vault block rewrites ea.Command; after that
	// the text holds secret VALUES, which the trail must never see).
	a.recordDeclaredEgress(ctx, handle, "exec", ea.Command)
	// Harness-driven vault substitution (the CREDENTIAL VAULT design):
	// the @vault:NAME references in the command text are resolved HERE,
	// by the server's vault service — not by the model (the model
	// writes the reference; the harness resolves it, enforces the
	// entry's binding allowlist against THIS command, and substitutes
	// the secret into the command text in place — the command runs as
	// if the value had been typed there). A REFUSAL = the command is
	// NOT run: a secret whose binding the command doesn't satisfy is a
	// secret the command doesn't get.
	var audit string
	if a.vaultSvc != nil && strings.Contains(ea.Command, vault.RefToken) {
		sub, used, err := a.vaultSvc.Resolve(handle, conversationFromContext(ctx), ea.Command)
		if err != nil {
			return "vault substitution refused — the command was NOT run: " + err.Error() + ". Check vault_list for the entry's binding.", nil
		}
		// Egress audit (vault lane): which entries resolved into which
		// target — entry NAMES + the target's first word, never the
		// command body (the original text, pre-substitution).
		a.recordVaultEgress(ctx, handle, ea.Command, used)
		ea.Command = sub
		audit = vaultAuditLine(used)
	}
	res, err := bk.ExecIn(ctx, handle, ea.Command, cwd, time.Duration(timeout)*time.Second)
	if err != nil {
		switch {
		case sandbox.IsExecTimeout(err):
			return fmt.Sprintf("the command timed out after %d s. If it was waiting for interactive input (a prompt or a confirmation), run it via interactive_exec instead; if it was genuinely long, raise timeout_seconds (max %d).", timeout, execMaxTimeoutSec), nil
		case errors.Is(err, sandbox.ErrNotRunning):
			return "the user's environment is not running and could not be started: " + err.Error(), nil
		default:
			return "the command could not run in the user's environment: " + err.Error(), nil
		}
	}
	return audit + formatExecResult(res), nil
}

// vaultAuditLine renders the result's audit prefix (NAMES ONLY — the
// invariant): the model learns WHICH entries were substituted, never
// the values (they are in the command text that ran, not in this
// result).
func vaultAuditLine(used []string) string {
	if len(used) == 0 {
		return ""
	}
	names := make([]string, 0, len(used))
	for _, n := range used {
		names = append(names, "@vault:"+n)
	}
	return "vault: substituted " + strings.Join(names, ", ") + " (output values redacted to their names)\n"
}

// formatExecResult renders the model-facing exec result: the exit code +
// stdout + stderr, with the combined text capped at the last 64 KB (the
// output budget — re-derivable, so the tail + the omitted count is the
// contract).
func formatExecResult(res sandbox.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit code: %d\n", res.ExitCode)
	switch {
	case res.Stdout == "" && res.Stderr == "":
		b.WriteString("(no output)\n")
	default:
		if res.Stdout != "" {
			b.WriteString("stdout:\n")
			b.WriteString(res.Stdout)
			if !strings.HasSuffix(res.Stdout, "\n") {
				b.WriteString("\n")
			}
		}
		if res.Stderr != "" {
			if res.Stdout != "" {
				b.WriteString("\n")
			}
			b.WriteString("stderr:\n")
			b.WriteString(res.Stderr)
			if !strings.HasSuffix(res.Stderr, "\n") {
				b.WriteString("\n")
			}
		}
	}
	out := b.String()
	if len(out) > execOutputTailBytes {
		omitted := len(out) - execOutputTailBytes
		out = fmt.Sprintf("[%d bytes of earlier output omitted]\n%s",
			omitted, out[len(out)-execOutputTailBytes:])
	}
	return out
}
