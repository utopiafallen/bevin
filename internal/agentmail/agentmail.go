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
//
// The interface is shaped by the GOAL STATE, not by any provider's API: the
// caller hands Reconcile the full desired set (every mailbox that should
// exist, plus bevin's stored credential hints) and the provider performs
// whatever access pattern is optimal for it — one list + diff, per-address
// checks, its own cache. The cost decision belongs to the provider, because
// only the provider knows what its API makes cheap.
//
// What the abstraction assumes of a provider: (1) an admin API for mailbox
// lifecycle (create / reset / delete, plus enough read access to diff a
// desired set — however the provider finds that cheapest); (2) bevin-chosen
// static credentials that authenticate over standard SMTP and IMAP as the
// mailbox itself. Providers whose mailboxes authenticate by OAuth/app-
// password token are OUT OF SCOPE BY DESIGN (user decision, 2026-11-28):
// token renewal flows are impractical in a long-running service that acts
// autonomously — the agent sends mail unattended, and a token expiry with
// no user present to consent through a browser is a silent failure, not a
// recoverable one. Such a provider would force an Identity + data-plane
// extension anyway (a token source with a refresher), and that extension
// is deliberately not built.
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
// provider can only recover a credential by REGENERATING it (the provider
// API can never read a password back) — and it does so only for a mailbox
// it owns (the bevin tag): an existing mailbox bevin does not own is never
// modified; the user's Outcome carries an error instead.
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

// Desired is one entry of a Reconcile: a user whose agent mailbox should
// exist, plus bevin's stored credential hint (nil = no stored copy).
type Desired struct {
	Ref    UserRef
	Stored *Stored
}

// Outcome is the per-user result of a Reconcile. Outcomes line up 1:1 with
// the desired set (same order). Err is non-nil when this user failed — a
// per-user failure does NOT stop the pass (the provider continues, and the
// caller records the error on that user's identity row). Changed is false
// when the stored copy was returned as-is (no provider write — the caller
// can skip the store upsert).
type Outcome struct {
	Ref      UserRef
	Identity Identity // valid when Err == nil
	Err      error
	Changed  bool
}

// Provider is the agent-mail control plane. Implementations must be safe for
// concurrent use (the reconciler and the send path can call the same
// provider from different goroutines).
type Provider interface {
	// Verify checks the configured connection: the API key is accepted and
	// the domain exists in the provider. Read-only. Called by the admin UI's
	// "test connection" and by the reconciler before a pass.
	Verify(ctx context.Context) error
	// Reconcile makes every desired mailbox exist and returns each user's
	// access bundle. The caller passes the goal state — the full desired
	// set plus the stored credential hints — and the provider performs
	// whatever access pattern is optimal for it (one list + diff, per-
	// address checks, cached state — the cost decision belongs to the
	// provider, not the caller). A non-nil returned error is a PASS-LEVEL
	// failure (the provider could not operate — auth, the initial list):
	// the caller records it on every desired user and retries next pass.
	// A per-user failure lives on the Outcome and does not stop the pass.
	Reconcile(ctx context.Context, desired []Desired) ([]Outcome, error)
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
// substitution is {handle}). A blank template renders the default
// (the config layer supplies it — the runtime's defensive read).
func localPart(template, handle string) string {
	t := template
	if t == "" {
		t = "bevin-{handle}"
	}
	return strings.ReplaceAll(t, "{handle}", handle)
}
