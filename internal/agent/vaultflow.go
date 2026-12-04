// The credential vault (design log CREDENTIAL VAULT — the BROWSER FLOW's
// open item, strengthened into the v2 design): the user's programmatic
// credentials (git PATs, API keys, deploy tokens) live in a SERVER-SIDE
// vault (server.db v6, AES-256-GCM under a 0o600 key — the store and key
// plumbing are the server package's; this file is the AGENT's surface).
//
// The model's surface is WRITE-ONLY and value-free:
//
//   - vault_list — the entries' NAMES/LABELS/BOUNDINGS (never values);
//   - vault_set  — the BLOCKING card (the pattern below): the model
//     prefills name/label/kind/target/targets and the user types the
//     value into the card's form. The harness saves it on Complete —
//     the value NEVER enters chat, never becomes a tool result, never
//     reaches the model. Cancel / 10-minute timeout = graceful failure
//     results;
//   - vault_delete — removes an entry (the user's delete button too).
//
// There is no vault_get: the model has no read path to a value at all.
// A value reaches a command only by the model writing an `@vault:NAME`
// reference in the command text and the harness substituting it at exec
// time (the substitution seam — exectools/croncommand — calling the
// injected VaultService, which enforces the entry's BINDING: a binary
// must be the command's execution target, a domain must be reached, a
// service through its surface. The allowlist is what the vault design
// is: a secret can only flow where it was bound.)
//
// The write path (vault_set) is the browser flow's PATTERN, not its
// mechanism: a blocking tool that renders a chat card (a persisted
// vault_flow message row), the card carries an INPUT FORM (the
// prefill + the value field), and Complete / Cancel / the 10-minute
// timeout resolve it: the tool returns a text result that names the
// entry — never the value.

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/vault"
)

// roleVaultFlow is the persisted card row's message role (a NEW
// displayable role — the store's display queries count it; the web UI
// renders it as the vault card).
const roleVaultFlow = "vault_flow"

// vaultFlowTimeout is the no-response ceiling: the card resolves on its
// own and the tool tells the model the user did not respond (it can
// re-invoke later, or the user can add the entry from the vault section).
const vaultFlowTimeout = 10 * time.Minute

// VaultMeta is one vault entry's PUBLIC shape (the vault_list result +
// the card's prefill metadata): the name, the label, the binding, the
// usage counters. NEVER a value (the invariant). It is the vault
// package's Entry (one canonical model-facing shape).
type VaultMeta = vault.Entry

// VaultService is the server-side vault surface the agent's tools + the
// exec substitution seam use (injected via WithVault; nil = the vault
// is unavailable — the tools answer "the vault is unavailable on this
// server" and the exec path runs the command UNCHANGED, no refs
// resolved: a secret the harness cannot resolve is a secret the harness
// refuses to guess about — an unresolved ref is left as the literal
// @vault:NAME and the command sees it as-is, loudly).
type VaultService interface {
	// ListMeta returns the user's entries' public shapes (names/labels/
	// allowlists — never values).
	ListMeta(handle string) ([]VaultMeta, error)
	// Resolve substitutes the command's @vault:NAME references with the
	// entries' LITERAL VALUES, in place (the harness-driven
	// substitution — the CREDENTIAL VAULT design): the command runs as
	// if the value had been typed there, and the secret reaches an
	// environment variable only if the command itself assigns one. It
	// returns the substituted command + the resolved names (for the
	// result's audit line). A REFUSAL (the entry's allowlist — ANY ONE
	// of its bindings — is not satisfied by the command) is an error —
	// the caller must not run the command.
	Resolve(handle, conversation, command string) (substituted string, used []string, err error)
	// ResolveData is the PTY SEAM's input path (the CREDENTIAL VAULT —
	// PTY SEAM design): the substitution for a pty's INPUT (the bytes
	// that go to the session's stdin — a prompt answer, not a command
	// line: the value is inserted RAW, no shell quoting). It enforces
	// each entry's allowlist against checkText — the session's LAUNCH
	// COMMAND, the program that owns the terminal. A refusal is an
	// error — the caller must send the input NOTHING.
	ResolveData(handle, conversation, text, checkText string) (substituted string, used []string, err error)
	// Redact removes the user's vault values from text before it
	// reaches the model (the harness's result guard — the CREDENTIAL
	// VAULT design): every occurrence of a known value is replaced by
	// "[REDACTED:NAME]" (the entry's key name — the model knows the
	// names from vault_list, it must not see the values). changed is
	// true when anything was replaced. A no-op (fast path) when the
	// user has no entries.
	Redact(handle, text string) (string, bool)
	// Save stores/rotates the user's entry (the card's Complete button
	// + the vault section's add form — both are USER actions, never
	// agent actions). bindings is the entry's allowlist (one or more;
	// use requires any one to be satisfied).
	Save(handle, name, label string, bindings []vault.Binding, value string) error
	// Delete removes the user's entry (the agent's vault_delete + the
	// user's delete button).
	Delete(handle, name string) error
	// Reveal returns one entry's plaintext value for the OWNER (the
	// vault section's mask→show — the server endpoint is auth-gated;
	// the agent never calls this).
	Reveal(handle, name string) (string, error)
}

// vaultCard is the JSON a card row persists as its content (and the
// live event's payload). TEXT ONLY by construction: the prefill fields
// are the model's own tool args (already in chat), and the value — what
// the user types — is never in this struct (the invariant: it goes the
// user's form → the server endpoint → the vault store, and nowhere else).
type vaultCard struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Label      string          `json:"label,omitempty"`
	Bindings   []vault.Binding `json:"bindings"`
	Note       string          `json:"note,omitempty"`
	Status     string          `json:"status"`
	CreatedAt  string          `json:"created_at"`
	ResolvedAt string          `json:"resolved_at,omitempty"`
}

// Vault is the server-facing surface of a pending vault card (the
// server's card endpoints — complete/cancel — drive it through this).
// The concrete type stays in the agent package.
type Vault interface {
	ID() string
	Handle() string
	ConvID() string
	State() string
	Done() <-chan struct{}
	// Complete resolves the card as "the user saved the entry". The
	// SAVE ITSELF is the endpoint's job (it holds the value + the
	// vault store); it calls Complete only after the save succeeded.
	Complete()
	// CompleteNoted is Complete + a note appended to the tool result
	// (the PLAINTEXT-PASTE FLOW: the endpoint's rewrite count, so the
	// model knows the conversation history changed underneath it).
	CompleteNoted(note string)
	// Cancel resolves the card as "the user declined" (the tool returns
	// the graceful-failure result).
	Cancel()
}

// vaultFlow is one pending "the user saves a vault entry" card: the
// persisted row, the live event, the one clock (card == tool call), and
// the resolution.
type vaultFlow struct {
	id     string
	handle string
	convID string
	MsgID  int64 // the persisted card row
	Seq    int
	emit   func(provider.Chunk) error // the turn's SSE writer (nil = no live viewer)
	a      *Agent

	mu    sync.Mutex
	card  vaultCard
	state string // pending → one terminal state
	// completeNote: the endpoint's note for the tool result (the
	// paste flow's rewrite count) — set under mu before Complete,
	// read by the tool AFTER the wait (the done close orders it).
	completeNote string
	doneOnce     sync.Once
	done         chan struct{}
}

// VaultFlowPrefill is the card's prefill (the model's vault_set args —
// everything EXCEPT the value, which is precisely the point).
type VaultFlowPrefill struct {
	Name     string
	Label    string
	Bindings []vault.Binding
	Note     string
}

// StartVaultFlow begins a vault card on the conversation: persists the
// card row (pending), emits the live event, arms the 10-minute
// timeout, and returns the pending card (the caller blocks on Wait).
// One card per user at a time (a second is a structured error — the
// same rule as the browser flow).
func (a *Agent) StartVaultFlow(ctx context.Context, handle, convID string, p VaultFlowPrefill) (*vaultFlow, error) {
	if a.vaultSvc == nil {
		return nil, errors.New("the vault is unavailable on this server (no vault key — the server cannot store secrets)")
	}
	a.flowMu.Lock()
	if id, ok := a.vaultByUser[handle]; ok {
		if f := a.vaultFlows[id]; f != nil {
			a.flowMu.Unlock()
			return nil, fmt.Errorf("a vault card is already pending for this user (conversation %s) — wait for it to be completed or cancelled first", f.convID)
		}
	}
	a.flowMu.Unlock()

	// The prefill is the model's own text (already in chat) — but the
	// ALLOWLIST is validated here, so a card can never be issued for a
	// binding the harness would refuse to enforce (an invalid name or a
	// missing/invalid binding is a tool error, not a card the user
	// fills in vain). The name is uppercased HERE (the reference
	// syntax is uppercase — the single canonical spot; the tool's own
	// uppercase is redundant by design).
	p.Name = strings.ToUpper(strings.TrimSpace(p.Name))
	if !vault.ValidName(p.Name) {
		return nil, fmt.Errorf("entry name %q is not a valid vault name (uppercase letters, digits, underscore; starts with a letter)", p.Name)
	}
	if len(p.Bindings) == 0 {
		return nil, fmt.Errorf("the entry needs at least one allowlist binding (where the secret may reach)")
	}
	for i, b := range p.Bindings {
		if err := b.Validate(); err != nil {
			return nil, fmt.Errorf("binding %d is invalid: %w", i+1, err)
		}
	}

	us, err := a.userStore(handle)
	if err != nil {
		return nil, err
	}
	card := vaultCard{
		ID:        newFlowID(),
		Name:      p.Name,
		Label:     p.Label,
		Bindings:  p.Bindings,
		Note:      p.Note,
		Status:    flowStatusPending,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	content, err := json.Marshal(card)
	if err != nil {
		return nil, err
	}
	msg, err := us.AppendMessage(convID, roleVaultFlow, string(content), "", "", nil)
	if err != nil {
		return nil, err
	}

	f := &vaultFlow{
		id:     card.ID,
		handle: handle,
		convID: convID,
		MsgID:  msg.ID,
		Seq:    msg.Seq,
		emit:   emitFromContext(ctx),
		a:      a,
		card:   card,
		state:  flowStatusPending,
		done:   make(chan struct{}),
	}
	a.flowMu.Lock()
	a.vaultFlows[f.id] = f
	a.vaultByUser[handle] = f.id
	a.flowMu.Unlock()

	// The timeout — the one clock's no-response arm: it resolves the
	// card, which unblocks the waiting tool with the timeout result.
	timeout := a.VaultFlowTimeout
	if timeout <= 0 {
		timeout = vaultFlowTimeout
	}
	go func() {
		select {
		case <-time.After(timeout):
			f.Finish(flowStatusTimeout)
		case <-f.done:
		}
	}()

	// The live card (the streaming tab renders it the moment the tool
	// is issued; the other tabs get it the AppendMessage nudge + a
	// sync pull — the row is already persisted).
	f.emitVaultChunk()
	return f, nil
}

// VaultFlowByID resolves a vault card (the server's card endpoints use
// it).
func (a *Agent) VaultFlowByID(id string) (Vault, bool) {
	a.flowMu.Lock()
	defer a.flowMu.Unlock()
	f, ok := a.vaultFlows[id]
	if !ok {
		// A typed nil wrapped in the interface is NOT a nil interface
		// (the classic Go trap) — callers doing `if v != nil` would see
		// a phantom card. An absent card is a proper nil.
		return nil, false
	}
	return f, ok
}

// Wait blocks until the card resolves (or the turn's context ends — the
// card CONTINUES: the user can still complete it while the agent works
// elsewhere or the turn was interrupted). Returns the state.
func (f *vaultFlow) Wait(ctx context.Context) string {
	return f.waitYielding(ctx, flowWaitChunk, nil)
}

func (f *vaultFlow) waitYielding(ctx context.Context, chunk time.Duration, yieldIfBusy func() error) string {
	for {
		select {
		case <-f.done:
			return f.State()
		case <-ctx.Done():
			return f.State() // the card continues (the user can still resolve it)
		case <-time.After(chunk):
		}
		if yieldIfBusy != nil {
			// A yield error means the turn's context was canceled while
			// parked — the same semantics as ctx.Done above (the card
			// continues).
			if yerr := yieldIfBusy(); yerr != nil {
				return f.State()
			}
		}
	}
}

// State is the card's current state.
func (f *vaultFlow) State() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

// Done is the card's resolution channel.
func (f *vaultFlow) Done() <-chan struct{} { return f.done }

func (f *vaultFlow) ID() string     { return f.id }
func (f *vaultFlow) Handle() string { return f.handle }
func (f *vaultFlow) ConvID() string { return f.convID }

// Complete resolves the card as "the user saved the entry" (the server
// endpoint calls it AFTER the save succeeded — see Vault.Complete).
func (f *vaultFlow) Complete() { f.Finish(flowStatusCompleted) }

// CompleteNoted is Complete + the tool result's note (the paste flow's
// rewrite count — the endpoint sets it right before resolving, so the
// done close orders the write ahead of the tool's read).
func (f *vaultFlow) CompleteNoted(note string) {
	f.mu.Lock()
	f.completeNote = note
	f.mu.Unlock()
	f.Complete()
}

// Cancel resolves the card as "the user declined" (the tool returns the
// graceful-failure result).
func (f *vaultFlow) Cancel() { f.Finish(flowStatusCancelled) }

// Finish resolves the card — idempotent, first writer wins: the card
// row is stamped in place (same seq — the nudge-then-pull sync updates
// every device's card in place) and the blocked tool unblocks.
func (f *vaultFlow) Finish(state string) {
	f.doneOnce.Do(func() {
		f.mu.Lock()
		if f.state != flowStatusPending {
			f.mu.Unlock()
			return
		}
		f.state = state
		f.card.Status = state
		f.card.ResolvedAt = time.Now().UTC().Format(time.RFC3339)
		content, _ := json.Marshal(f.card)
		f.mu.Unlock()

		// The card settles in place.
		if us, err := f.a.userStore(f.handle); err == nil {
			_ = us.UpdateMessageContent(f.MsgID, string(content))
		}
		// The multi-device nudge for the IN-PLACE update (an append
		// would duplicate the row — the seq is unchanged).
		if f.a.NotifyMessage != nil {
			f.a.NotifyMessage(f.handle, f.convID, f.Seq)
		}
		// The live event for the streaming tab (same seq → in place).
		f.emitVaultChunk()

		// The card leaves the coordinator's maps (the per-user index is
		// PENDING cards only — a resolved card must not block the
		// user's next vault_set; the maps stay small across a session).
		f.a.flowMu.Lock()
		if f.a.vaultFlows[f.id] == f {
			delete(f.a.vaultFlows, f.id)
		}
		if f.a.vaultByUser[f.handle] == f.id {
			delete(f.a.vaultByUser, f.handle)
		}
		f.a.flowMu.Unlock()

		close(f.done)
	})
}

// emitVaultChunk emits the card event on the turn's SSE stream
// (nil-safe: a turn with no live viewer simply skips it — the persisted
// row + nudge cover the rest).
func (f *vaultFlow) emitVaultChunk() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.emit == nil {
		return
	}
	pb := make([]provider.VaultBinding, 0, len(f.card.Bindings))
	for _, b := range f.card.Bindings {
		pb = append(pb, provider.VaultBinding{Kind: b.Kind, Target: b.Target, Targets: b.Targets})
	}
	_ = f.emit(provider.Chunk{
		VaultID:       f.id,
		VaultPhase:    f.state,
		VaultSeq:      f.Seq,
		VaultName:     f.card.Name,
		VaultLabel:    f.card.Label,
		VaultBindings: pb,
		VaultNote:     f.card.Note,
	})
}

// closeVaultFlows resolves every pending card (server shutdown — the
// blocked tools return the "interrupted" result and release).
func (a *Agent) closeVaultFlows(state string) {
	a.flowMu.Lock()
	flows := make([]*vaultFlow, 0, len(a.vaultFlows))
	for _, f := range a.vaultFlows {
		flows = append(flows, f)
	}
	a.flowMu.Unlock()
	for _, f := range flows {
		f.Finish(state)
	}
}

// stampClosed is a card's "closed" (interrupted) outcome, as the row's
// new content (the stale-card settling paths share it).
func stampClosed(c vaultCard) string {
	c.Status = flowStatusClosed
	c.ResolvedAt = time.Now().UTC().Format(time.RFC3339)
	b, _ := json.Marshal(c)
	return string(b)
}

// settleStaleVaultCardsOnBoot (called from New, the tasks'
// resetStaleOnBoot's sibling): a card still pending when the process
// died or restarted can never resolve — the flow maps are in-memory by
// design and the blocked tool call is gone — so its persisted row is
// stamped with the "closed" outcome (interrupted): the UI must never
// offer a form for a card the harness can no longer save. A graceful
// shutdown already settles its cards (closeVaultFlows); this covers the
// hard kill.
func (a *Agent) settleStaleVaultCardsOnBoot() {
	entries, err := os.ReadDir(filepath.Join(a.dataDir, "users"))
	if err != nil {
		return // no users dir yet (a fresh install)
	}
	for _, e := range entries {
		if e.IsDir() {
			_ = a.settleStaleVaultCards(e.Name())
		}
	}
}

// settleStaleVaultCards stamps every PENDING vault card row the user
// has (and whose flow is not live in memory) with the "closed" outcome
// (the boot sweep — see settleStaleVaultCardsOnBoot).
func (a *Agent) settleStaleVaultCards(handle string) error {
	us, err := a.userStore(handle)
	if err != nil {
		return err
	}
	rows, err := us.VaultFlowRows()
	if err != nil {
		return err
	}
	for _, m := range rows {
		var c vaultCard
		if err := json.Unmarshal([]byte(m.Content), &c); err != nil || c.Status != flowStatusPending {
			continue
		}
		a.flowMu.Lock()
		alive := a.vaultFlows[c.ID] != nil
		a.flowMu.Unlock()
		if alive {
			continue
		}
		if err := us.UpdateMessageContent(m.ID, stampClosed(c)); err != nil {
			_ = err // best effort per row (a failed stamp retries next boot)
		}
	}
	return nil
}

// SettleStaleVaultCard is the card endpoints' self-heal (complete/cancel
// call it when their in-memory lookup misses): if the named conversation
// carries a PENDING card row for this flow id, the row is stamped closed
// in place (the "interrupted" outcome) and the tab is nudged — a card
// that expired (a restart while it waited) settles on first touch, and
// the UI never offers a dead form. Returns true when it settled one.
func (a *Agent) SettleStaleVaultCard(handle, convID, flowID string) (bool, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return false, err
	}
	msgs, err := us.ListMessages(convID)
	if err != nil {
		return false, err
	}
	for _, m := range msgs {
		if m.Role != roleVaultFlow {
			continue
		}
		var c vaultCard
		if err := json.Unmarshal([]byte(m.Content), &c); err != nil || c.ID != flowID || c.Status != flowStatusPending {
			continue
		}
		if err := us.UpdateMessageContent(m.ID, stampClosed(c)); err != nil {
			return false, err
		}
		if a.NotifyMessage != nil {
			a.NotifyMessage(handle, convID, m.Seq)
		}
		return true, nil
	}
	return false, nil
}

// registerVaultTools registers the model's vault surface (the file
// header): vault_list (names/labels/bindings — never values), vault_set
// (the blocking card), vault_delete. There is deliberately NO vault_get.
func registerVaultTools(r *ToolRegistry, a *Agent) error {
	if err := r.Register(Tool{
		Name: "vault_list",
		Description: "List this user's vault entries: names, labels, allowlists (the targets each secret may reach — one or more per entry). Values are never shown. " +
			"To use a secret, write @vault:NAME in the command text — the harness substitutes the secret in place at run time (it becomes an env var only if the command itself assigns one, e.g. FOO=@vault:NAME cmd); the command must satisfy at least one of the entry's allowlist targets (any one suffices), or the run is refused. " +
			"If the user pastes a credential into chat, do not use or repeat it — save it via vault_set; on completion the harness removes the plaintext from the conversation.",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
		Execute: a.execVaultList,
	}); err != nil {
		return fmt.Errorf("vault_list: %w", err)
	}
	if err := r.Register(Tool{
		Name: "vault_set",
		Description: "Blocking card: the USER saves a credential to the vault. The form prefills from your args (name, label, allowlist); the user types the value, which goes form → vault and never enters chat or any tool result. " +
			"Use it when a command needs a user-supplied secret, or when the user pasted one into chat — then do not use or repeat the pasted value; on completion the harness replaces it in the conversation with the @vault:NAME reference. " +
			"Blocks until the card completes (the result names the entry), is cancelled (a graceful failure), or times out at 10 minutes (the user can add it later from the vault section). " +
			"bindings = the secret's allowlist, one or more entries; the harness enforces them on every use — ANY ONE satisfied lets the secret through: {kind binary, target: the command's program must be the target (e.g. gh)}; {kind domain, target: the command must reach the host (e.g. api.exa.ai)}; {kind service, target + targets: the command reaches the service through one of its surfaces}. " +
			"Prefill everything you can determine; the user can adjust on the card. Re-saving a name rotates the value.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":  map[string]any{"type": "string", "description": "the entry's name — also how the secret is referenced in commands (@vault:NAME): uppercase letters, digits, underscore, starting with a letter (e.g. GH_PAT, EXA_API_KEY)"},
				"label": map[string]any{"type": "string", "description": "a short human label for the vault UI (e.g. \"GitHub PAT — fine-grained, repo read\")"},
				"bindings": map[string]any{
					"type":        "array",
					"description": "the secret's allowlist — where it may reach. One or more; use requires ANY ONE to be satisfied (e.g. bind to the gh binary AND the api.github.com host to cover both the CLI and the API)",
					"minItems":    1,
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"kind":    map[string]any{"type": "string", "enum": []string{"binary", "domain", "service"}, "description": "what this entry binds to: the command's program (binary), the host reached (domain), or a service (service)"},
							"target":  map[string]any{"type": "string", "description": "the binding's target: the program name (binary), the host (domain), the service name (service)"},
							"targets": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "service only: the service's surfaces — the hosts and binaries it is reached through"},
						},
						"required": []string{"kind", "target"},
					},
				},
				"note": map[string]any{"type": "string", "description": "one line shown on the card: what the secret is for and how it will be used (e.g. \"the Exa API key for web search — bound to api.exa.ai\")"},
			},
			"required": []string{"name", "bindings"},
		},
		Execute: a.execVaultSet,
	}); err != nil {
		return fmt.Errorf("vault_set: %w", err)
	}
	if err := r.Register(Tool{
		Name:        "vault_delete",
		Description: "Remove an entry from this user's credential vault (the user's delete button does the same). The entry's value is destroyed with it — any @vault:NAME reference to it will stop resolving. Use it when a credential is retired or the user asks to drop it.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "description": "the entry's name (see vault_list)"},
			},
			"required": []string{"name"},
		},
		Execute: a.execVaultDelete,
	}); err != nil {
		return fmt.Errorf("vault_delete: %w", err)
	}
	return nil
}

// execVaultList is the vault_list executor: the entries' public shapes
// (names/labels/bindings/counters) as a text result. Never a value.
func (a *Agent) execVaultList(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	if a.vaultSvc == nil {
		return "the vault is unavailable on this server (no vault key — the server cannot store secrets). Tell the user their server has no vault configured.", nil
	}
	metas, err := a.vaultSvc.ListMeta(handle)
	if err != nil {
		return "the vault could not be read: " + err.Error(), nil
	}
	if len(metas) == 0 {
		return "the vault is empty — no credentials stored yet. To add one, call vault_set (the user types the value into the card; you never see it).", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d vault entr%s:\n", len(metas), pluralY(len(metas)))
	for _, m := range metas {
		fmt.Fprintf(&b, "- %s", m.Name)
		if m.Label != "" {
			fmt.Fprintf(&b, " — %s", m.Label)
		}
		if bl := m.BindingList(); len(bl) > 0 {
			descs := make([]string, 0, len(bl))
			for _, bb := range bl {
				switch bb.Kind {
				case vault.KindBinary:
					descs = append(descs, "binary "+bb.Target)
				case vault.KindDomain:
					descs = append(descs, "host "+bb.Target)
				case vault.KindService:
					descs = append(descs, "service "+bb.Target+" ("+strings.Join(bb.Targets, ", ")+")")
				}
			}
			fmt.Fprintf(&b, " [allowlist: %s]", strings.Join(descs, " · "))
		}
		if m.UsedCount > 0 {
			fmt.Fprintf(&b, " (used %d time%s)", m.UsedCount, pluralS(m.UsedCount))
		}
		b.WriteString("\n")
	}
	b.WriteString("Values are never shown. To use one in a command, write @vault:NAME in the command text — the harness substitutes it at run time (the command must satisfy at least one allowlist entry, or the run is refused).")
	return b.String(), nil
}

// execVaultSet is the vault_set executor: validate the prefill (the
// card's StartVaultFlow re-validates), start the card, BLOCK (the model
// is done — nothing accrues while the user works), and return the state
// as a text result that names the entry and never the value.
func (a *Agent) execVaultSet(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	convID := conversationFromContext(ctx)
	if convID == "" {
		return "vault_set needs a running conversation (this call has no conversation context).", nil
	}
	var p struct {
		Name     string
		Label    string
		Bindings []vault.Binding
		Note     string
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "could not parse the vault_set arguments: " + err.Error(), nil
	}
	f, err := a.StartVaultFlow(ctx, handle, convID, VaultFlowPrefill{
		Name: strings.ToUpper(strings.TrimSpace(p.Name)), Label: strings.TrimSpace(p.Label),
		Bindings: p.Bindings, Note: trimNote(p.Note),
	})
	if err != nil {
		return fmt.Sprintf("could not show the vault card: %v", err), nil
	}
	// The wait must not pin the pool (the tier-2 yield only fires at a
	// batch boundary, AFTER this blocking call returns — the browser
	// flow's rule, see waitYielding): at the wait's chunk boundaries,
	// the turn yields its slot while other work is queued.
	state := f.waitYielding(ctx, flowWaitChunk, a.flowYieldIfBusy(ctx, handle, convID))
	name := f.card.Name
	switch state {
	case flowStatusCompleted:
		descs := make([]string, 0, len(f.card.Bindings))
		for _, bb := range f.card.Bindings {
			descs = append(descs, bb.Kind+" "+bb.Target)
		}
		res := fmt.Sprintf("the user saved the vault entry %s (allowlist: %s — any one of them suffices). It is available now — reference it as @vault:%s in a command that satisfies at least one of its allowlist entries. The value was never shown to you and will never be.", name, strings.Join(descs, " · "), name)
		if f.completeNote != "" {
			res += " " + f.completeNote
		}
		return res, nil
	case flowStatusCancelled:
		return fmt.Sprintf("the user declined to save the vault entry %s — they chose not to proceed. No entry was stored. Proceed without the secret (or find another way); the user can still add it later from the vault section.", name), nil
	case flowStatusTimeout:
		return fmt.Sprintf("the vault card for %s timed out — the user did not respond within 10 minutes. No entry was stored; the user can add it later from the vault section. Proceed without the secret for now.", name), nil
	case flowStatusClosed:
		return fmt.Sprintf("the vault card for %s was interrupted by a server restart. No entry was stored.", name), nil
	default: // the turn's context ended while pending — the card continues
		return "the turn was interrupted while the vault card was pending — the card continues (the user can still complete it). When work resumes, check vault_list to see whether the entry was saved.", nil
	}
}

// execVaultDelete is the vault_delete executor: remove the entry; the
// result confirms by NAME only.
func (a *Agent) execVaultDelete(ctx context.Context, handle string, args json.RawMessage) (string, error) {
	if a.vaultSvc == nil {
		return "the vault is unavailable on this server (no vault key — the server cannot store secrets).", nil
	}
	var p struct {
		Name string
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return "could not parse the vault_delete arguments: " + err.Error(), nil
	}
	name := strings.ToUpper(strings.TrimSpace(p.Name))
	if !vault.ValidName(name) {
		return fmt.Sprintf("not a valid vault entry name: %s (see vault_list for the existing names)", name), nil
	}
	if err := a.vaultSvc.Delete(handle, name); err != nil {
		return fmt.Sprintf("could not remove %s from the vault: %v", name, err), nil
	}
	return fmt.Sprintf("removed %s from the vault — the entry and its value are gone; @vault:%s no longer resolves.", name, name), nil
}

// pluralY is "y/ies" for the list header (1 entrY → "entry", 2 → "entries").
func pluralY(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}

// pluralS is "s" for counts (1 time, 2 times).
func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
