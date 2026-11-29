// Package agentmail provisions per-user mailboxes for the agent: each user's
// bevin gets its own mailbox on the admin's mail provider, so the agent can
// send and receive email autonomously as the user's agent — a different
// identity from the user's own address, and different from the server's
// [email] notifier (which sends bevin's system notices through one shared
// relay).
//
// The split is CONTROL PLANE (this package) vs DATA PLANE (later stages): a
// Provider creates, resets, and deletes mailboxes through the provider's
// admin API; sending and polling use plain SMTP/IMAP against the hosts the
// returned Identity names, so the data plane is provider-agnostic. The admin
// provides a domain that is already DNS-configured in the provider — bevin
// never manages domains.
package agentmail

import (
	"context"
	"fmt"
	"strings"

	"github.com/utopiafallen/bevin/internal/config"
)

// UserRef names the user a mailbox is provisioned for. Handle is the bevin
// handle (the local-part source); DisplayName feeds the mailbox's full name
// (the GAL/SOGo display) and the sender's From name.
type UserRef struct {
	Handle      string
	DisplayName string
}

// Stored is bevin's cached copy of a previously provisioned mailbox (from
// the identity store). The provider treats it as a HINT: when the mailbox
// exists on the provider side and the stored copy is present and matching,
// it is returned as-is (no password churn — a reset would invalidate every
// in-flight session for no reason). When it is missing or mismatched, the
// provider regenerates the credentials (the provider API can never read a
// password back, so regeneration is the only recovery).
type Stored struct {
	Address  string
	SmtpPass string
	ImapPass string
}

// Identity is the full access bundle for one user's agent mailbox: the
// address plus one credential set per protocol. SmtpUser/ImapUser equal the
// address (submission + IMAP authenticate as the mailbox itself).
type Identity struct {
	Handle   string
	Address  string
	SmtpHost string
	SmtpPort int
	SmtpUser string
	SmtpPass string
	ImapHost string
	ImapPort int
	ImapUser string
	ImapPass string
}

// Provider is the agent-mail control plane. Implementations must be safe for
// concurrent use (the reconciler and the send path can call the same
// provider from different goroutines).
type Provider interface {
	// Verify checks the configured connection: the API key is accepted and
	// the domain exists in the provider. Read-only. Called by the admin UI's
	// "test connection" and by the reconciler before a pass.
	Verify(ctx context.Context) error
	// ListMailboxes returns the set of mailbox addresses the caller manages
	// (one provider list call). The reconciler takes ONE snapshot per pass
	// and threads it into every EnsureIdentity, so a pass costs one list
	// call instead of one per user (and one payload parse instead of N).
	ListMailboxes(ctx context.Context) (map[string]bool, error)
	// EnsureIdentity makes the user's mailbox exist and returns its full
	// access bundle. Idempotent: existing mailbox + matching stored copy =
	// the stored credentials returned; existing mailbox without a stored
	// copy = the password is regenerated; missing mailbox = created.
	//
	// snapshot is the pass's ListMailboxes view (see the interface method).
	// A nil snapshot takes a live existence check — one list call per call,
	// right for one-shot operations. A non-nil snapshot is a point-in-time
	// view: a hit is trusted as "existed at snapshot time" (drift — an
	// out-of-band delete — is caught by the NEXT pass's fresh snapshot),
	// and a miss goes straight to create; the object_exists recovery
	// already handles a mailbox created after the snapshot.
	EnsureIdentity(ctx context.Context, ref UserRef, stored *Stored, snapshot map[string]bool) (Identity, error)
	// Revoke deletes the user's mailbox (all data — provider-side).
	Revoke(ctx context.Context, ref UserRef) error
}

// New builds the provider named by the config. A blank or unknown provider
// is an error (the config layer already rejects unknown names when enabled —
// this is the runtime's defensive read).
func New(cfg config.AgentMail) (Provider, error) {
	switch cfg.Provider {
	case config.AgentMailProviderMailcow:
		return NewMailcow(cfg)
	case "":
		return nil, fmt.Errorf("agent mail: no provider configured")
	default:
		return nil, fmt.Errorf("agent mail: unknown provider %q (v1 supports %q)", cfg.Provider, config.AgentMailProviderMailcow)
	}
}

// localPart renders the mailbox's local part from the template (the only
// substitution is {handle}).
func localPart(template, handle string) string {
	t := template
	if t == "" {
		t = "{handle}"
	}
	return strings.ReplaceAll(t, "{handle}", handle)
}
