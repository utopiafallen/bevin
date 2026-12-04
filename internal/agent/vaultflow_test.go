package agent

// The vault flow's coordinator contract (the design log's CREDENTIAL
// VAULT — the BROWSER FLOW's pattern): the card persists as a
// displayable row (role vault_flow), settles IN PLACE on resolve (same
// seq — an append would duplicate the row), the per-user index is
// PENDING cards only (one card per user at a time), the timeout is the
// one clock's no-response arm, and the tool results name the entry and
// never carry a value (the invariant: what the user types never becomes
// agent text — the value's path is form → server endpoint → store).

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/sandbox"
	"github.com/utopiafallen/bevin/internal/store"
	"github.com/utopiafallen/bevin/internal/vault"
)

// fakeVaultSvc is the test's VaultService: in-memory entries, Resolve
// applies the vault package's real Substitute (the binding enforcement
// under test), Redact applies the real RedactText (the result guard
// under test), Save/Delete are the in-memory maps.
type fakeVaultSvc struct {
	mu       sync.Mutex
	entries  map[string]vault.Entry
	values   map[string]string
	audit    []string // "name:conversation" per resolution
	refusals []string // the refusal errors (the test asserts on them)
}

func newFakeVaultSvc() *fakeVaultSvc {
	return &fakeVaultSvc{
		entries: map[string]vault.Entry{},
		values:  map[string]string{},
	}
}

func (f *fakeVaultSvc) ListMeta(handle string) ([]VaultMeta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]VaultMeta, 0, len(f.entries))
	for _, e := range f.entries {
		out = append(out, e)
	}
	return out, nil
}

func (f *fakeVaultSvc) Resolve(handle, conversation, command string) (string, []string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resolve := func(name string) (vault.Entry, string, bool) {
		e, ok := f.entries[name]
		if !ok {
			return vault.Entry{}, "", false
		}
		return e, f.values[name], true
	}
	sub, used, err := vault.Substitute(command, resolve, true)
	if err != nil {
		f.refusals = append(f.refusals, conversation+"/"+command+" → "+err.Error())
		return "", nil, err
	}
	for _, n := range used {
		f.audit = append(f.audit, n+":"+conversation)
	}
	return sub, used, nil
}

// Redact is the real guard's semantics over the fake's entries (the
// agent's chokepoint test asserts the MODEL sees the marker, not the
// value — the shared function is the single source of truth).
func (f *fakeVaultSvc) Redact(handle, text string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if text == "" || len(f.entries) == 0 {
		return text, false
	}
	pairs := make([]vault.RedactPair, 0, len(f.entries))
	for n, e := range f.entries {
		pairs = append(pairs, vault.RedactPair{Name: e.Name, Value: f.values[n]})
	}
	return vault.RedactText(text, pairs)
}

func (f *fakeVaultSvc) Save(handle, name, label string, bindings []vault.Binding, value string) error {
	if !vault.ValidName(name) {
		return errors.New("bad name")
	}
	if len(bindings) == 0 {
		return errors.New("needs at least one binding")
	}
	for _, b := range bindings {
		if err := b.Validate(); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries[name] = vault.Entry{Name: name, Label: label, Bindings: bindings}
	f.values[name] = value
	return nil
}

// ResolveData is the real PTY SEAM input path (the vault package's
// SubstituteData — the raw substitution + the allowlist check against
// the session's launch command).
func (f *fakeVaultSvc) ResolveData(handle, conversation, text, checkText string) (string, []string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resolve := func(name string) (vault.Entry, string, bool) {
		e, ok := f.entries[name]
		if !ok {
			return vault.Entry{}, "", false
		}
		return e, f.values[name], true
	}
	sub, used, err := vault.SubstituteData(text, checkText, resolve)
	if err != nil {
		f.refusals = append(f.refusals, conversation+"/"+text+" → "+err.Error())
		return "", nil, err
	}
	for _, n := range used {
		f.audit = append(f.audit, n+":"+conversation)
	}
	return sub, used, nil
}

func (f *fakeVaultSvc) Delete(handle, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.entries[name]; !ok {
		return errors.New("no such entry")
	}
	delete(f.entries, name)
	delete(f.values, name)
	return nil
}

func (f *fakeVaultSvc) Reveal(handle, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.values[name]
	if !ok {
		return "", errors.New("no such entry")
	}
	return v, nil
}

func vaultTestAgent(t *testing.T, svc VaultService) *Agent {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.ServerConfig{
		Version: config.ConfigVersion,
		Auth:    config.Auth{Mode: "internal", SessionSecret: "test-secret"},
		Models: []config.Model{
			{ID: "m1", Provider: "openai", BaseURL: "http://u", ModelID: "x", DisplayName: "X", MaxContext: 1000, Slots: 1, Enabled: true},
		},
	}
	opts := []Option{}
	if svc != nil {
		opts = append(opts, WithVault(svc))
	}
	a, err := New(cfg, dir, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(a.Close)
	return a
}

// TestVaultFlowLifecycle pins the card's lifecycle: pending → the card
// row persists (role vault_flow, payload text-only — no value field
// exists in the struct), the per-user index is set; Complete → the row
// settles IN PLACE (same id, status completed, resolved_at set), the
// index clears (the user's next card can start), and the tool result
// names the entry and carries no value.
func TestVaultFlowLifecycle(t *testing.T) {
	svc := newFakeVaultSvc()
	a := vaultTestAgent(t, svc)
	a.VaultFlowTimeout = 5 * time.Second
	ctx := context.Background()

	us, err := a.userStore("alice")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("vault-test", "")
	if err != nil {
		t.Fatal(err)
	}

	// The tool's path (the model's surface): vault_set blocks on the
	// card. Start the tool in a goroutine (it blocks up to the
	// timeout), drive the card from the "user" side.
	type toolRes struct {
		text string
		err  error
	}
	resC := make(chan toolRes, 1)
	ctxConv := context.WithValue(ctx, ctxConversationKey, conv.ID)
	go func() {
		args, _ := json.Marshal(map[string]any{
			"name":  "gh_pat",
			"label": "GitHub PAT",
			"bindings": []map[string]any{
				{"kind": "binary", "target": "gh"},
				{"kind": "domain", "target": "api.github.com"},
			},
			"note": "the git token for the gh CLI + the GitHub API",
		})
		text, err := a.execVaultSet(ctxConv, "alice", args)
		resC <- toolRes{text: text, err: err}
	}()

	// Wait for the card to be pending (the coordinator's map).
	var f *vaultFlow
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		a.flowMu.Lock()
		f = nil
		for _, cand := range a.vaultFlows {
			f = cand
		}
		a.flowMu.Unlock()
		if f != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if f == nil {
		t.Fatal("no pending vault card after vault_set (the card was never issued)")
	}

	// The card row persisted (role vault_flow) — and its payload has NO
	// value field (the struct is text-only by construction).
	msgs, err := us.ListMessages(conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	var card *store.Message
	for i := range msgs {
		if msgs[i].Role == roleVaultFlow {
			card = &msgs[i]
		}
	}
	if card == nil {
		t.Fatal("no vault_flow card row persisted")
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(card.Content), &payload); err != nil {
		t.Fatalf("card payload is not JSON: %v", err)
	}
	if payload["name"] != "GH_PAT" || payload["status"] != "pending" {
		t.Fatalf("card payload = %v, want the prefilled fields (uppercased name)", payload)
	}
	bindings, _ := payload["bindings"].([]any)
	if len(bindings) != 2 {
		t.Fatalf("card payload bindings = %v, want the two prefilled entries", payload["bindings"])
	}
	for k := range payload {
		if strings.EqualFold(k, "value") || strings.EqualFold(k, "secret") {
			t.Fatalf("card payload carries a %q field — the invariant is broken", k)
		}
	}

	// The per-user index is PENDING only: a second card fails fast.
	_, err = a.StartVaultFlow(ctxConv, "alice", conv.ID, VaultFlowPrefill{Name: "OTHER", Bindings: []vault.Binding{{Kind: "binary", Target: "git"}}})
	if err == nil {
		t.Fatal("a second vault card for the same user was accepted (one card per user)")
	}

	// Complete (the "user" clicks the card's button — the server
	// endpoint's save step is the fake's Save; here the test resolves
	// the card directly, the endpoint path is the server test's).
	_ = svc.Save("alice", "GH_PAT", "GitHub PAT", []vault.Binding{{Kind: "binary", Target: "gh"}, {Kind: "domain", Target: "api.github.com"}}, "the-secret-value")
	f.Complete()

	select {
	case res := <-resC:
		if res.err != nil {
			t.Fatalf("vault_set tool error: %v", res.err)
		}
		if !strings.Contains(res.text, "saved the vault entry GH_PAT") {
			t.Fatalf("tool result = %q, want the save confirmation naming GH_PAT", res.text)
		}
		if strings.Contains(res.text, "the-secret-value") {
			t.Fatal("the tool result carries the VALUE — the invariant is broken")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("vault_set did not return after Complete")
	}

	// The card settled IN PLACE (same row — one vault_flow row, status
	// completed, resolved_at set).
	msgs, _ = us.ListMessages(conv.ID)
	var card2 *store.Message
	n := 0
	for i := range msgs {
		if msgs[i].Role == roleVaultFlow {
			card2 = &msgs[i]
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d vault_flow rows after resolve, want 1 (the settle is in place)", n)
	}
	if card2 == nil {
		t.Fatal("the card row is gone")
	}
	payload2 := map[string]any{}
	_ = json.Unmarshal([]byte(card2.Content), &payload2)
	if payload2["status"] != "completed" || payload2["resolved_at"] == "" {
		t.Fatalf("settled card = %v, want completed + resolved_at", payload2)
	}

	// The per-user index cleared (the user's next card can start).
	a.flowMu.Lock()
	idx := len(a.vaultByUser)
	a.flowMu.Unlock()
	if idx != 0 {
		t.Fatalf("per-user vault index still has %d entries after resolve", idx)
	}
}

// TestVaultFlowTimeout pins the one clock's no-response arm: with a
// shortened ceiling the card resolves itself and the tool returns the
// timeout result (no entry stored).
func TestVaultFlowTimeout(t *testing.T) {
	svc := newFakeVaultSvc()
	a := vaultTestAgent(t, svc)
	a.VaultFlowTimeout = 100 * time.Millisecond
	ctx := context.Background()

	us, _ := a.userStore("bob")
	conv, _ := us.CreateConversation("vault-timeout", "")
	ctxConv := context.WithValue(ctx, ctxConversationKey, conv.ID)

	type toolRes struct {
		text string
		err  error
	}
	resC := make(chan toolRes, 1)
	go func() {
		args, _ := json.Marshal(map[string]any{
			"name":     "tok_x",
			"bindings": []map[string]any{{"kind": "domain", "target": "api.example.com"}},
		})
		text, err := a.execVaultSet(ctxConv, "bob", args)
		resC <- toolRes{text: text, err: err}
	}()
	select {
	case res := <-resC:
		if res.err != nil {
			t.Fatalf("tool error: %v", res.err)
		}
		if !strings.Contains(res.text, "timed out") {
			t.Fatalf("tool result = %q, want the timeout result", res.text)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the timeout did not resolve the card")
	}
	// No entry was stored (the user never completed the card).
	if _, err := svc.Reveal("bob", "TOK_X"); err == nil {
		t.Fatal("an entry was stored on a timed-out card")
	}
}

// TestVaultFlowInvalidPrefill pins the prefill validation: an invalid
// name or binding is a tool error (no card issued — the user must not
// fill in a form the harness would refuse to enforce).
func TestVaultFlowInvalidPrefill(t *testing.T) {
	svc := newFakeVaultSvc()
	a := vaultTestAgent(t, svc)
	ctx := context.Background()
	us, _ := a.userStore("carol")
	conv, _ := us.CreateConversation("vault-invalid", "")
	ctxConv := context.WithValue(ctx, ctxConversationKey, conv.ID)

	bad := []map[string]any{
		{"name": "lower case", "bindings": []map[string]any{{"kind": "binary", "target": "gh"}}}, // bad name
		{"name": "OK_NAME"}, // no bindings
		{"name": "OK_NAME", "bindings": []map[string]any{{"kind": "binary", "target": ""}}},     // missing target
		{"name": "OK_NAME", "bindings": []map[string]any{{"kind": "service", "target": "exa"}}}, // service without surfaces
		{"name": "OK_NAME", "bindings": []map[string]any{{"kind": "bogus", "target": "x"}}},     // unknown kind
		{"name": "OK_NAME", "kind": "binary", "target": "gh"},                                   // legacy flat fields (use bindings)
	}
	for i, p := range bad {
		args, _ := json.Marshal(p)
		text, err := a.execVaultSet(ctxConv, "carol", args)
		if err != nil {
			t.Fatalf("case %d: tool error %v (want a result, not an error)", i, err)
		}
		if !strings.Contains(text, "could not show the vault card") {
			t.Fatalf("case %d: result = %q, want the card-start refusal", i, text)
		}
	}
}

// TestVaultToolsSurface pins the model's read surface: vault_list names
// the entries + bindings and never a value; vault_delete confirms by
// name; a nil service (no vault key) answers "unavailable" — and the
// exec seam leaves refs unresolved in that state (the command runs
// as-is, loudly).
func TestVaultToolsSurface(t *testing.T) {
	svc := newFakeVaultSvc()
	a := vaultTestAgent(t, svc)
	ctx := context.Background()

	_ = svc.Save("alice", "GH_PAT", "GitHub PAT", []vault.Binding{{Kind: "binary", Target: "gh"}}, "ghp_secretvalue")
	_ = svc.Save("alice", "EXA", "Exa key", []vault.Binding{{Kind: "domain", Target: "api.exa.ai"}}, "exa_secretvalue")

	listText, err := a.execVaultList(ctx, "alice", nil)
	if err != nil {
		t.Fatalf("vault_list error: %v", err)
	}
	for _, want := range []string{"GH_PAT", "GitHub PAT", "binary gh", "EXA", "api.exa.ai"} {
		if !strings.Contains(listText, want) {
			t.Fatalf("vault_list = %q, want it to contain %q", listText, want)
		}
	}
	for _, leak := range []string{"ghp_secretvalue", "exa_secretvalue"} {
		if strings.Contains(listText, leak) {
			t.Fatalf("vault_list carries the value %q — the invariant is broken", leak)
		}
	}

	delText, err := a.execVaultDelete(ctx, "alice", mustJSON(map[string]any{"name": "exa"}))
	if err != nil {
		t.Fatalf("vault_delete error: %v", err)
	}
	if !strings.Contains(delText, "removed EXA") {
		t.Fatalf("vault_delete = %q, want the removal confirmation (uppercased)", delText)
	}
	if _, err := svc.Reveal("alice", "EXA"); err == nil {
		t.Fatal("the entry survived vault_delete")
	}

	// The nil service (no vault key on the server): every tool answers
	// "unavailable" (a result, never an error the turn dies on).
	bare := vaultTestAgent(t, nil)
	for name, fn := range map[string]func() (string, error){
		"list": func() (string, error) { return bare.execVaultList(ctx, "alice", nil) },
		"del": func() (string, error) {
			return bare.execVaultDelete(ctx, "alice", mustJSON(map[string]any{"name": "x"}))
		},
	} {
		text, err := fn()
		if err != nil {
			t.Fatalf("%s: error %v (want a result)", name, err)
		}
		if !strings.Contains(text, "unavailable") {
			t.Fatalf("%s = %q, want the unavailable result", name, text)
		}
	}
}

// TestVaultExecSeam pins the substitution seam in the exec tool: a
// satisfied binding resolves (the command's ref is rewritten to the
// LITERAL secret text — the value rides in the command, the audit line
// names the entry, nothing is injected into the exec env); an
// unsatisfied binding REFUSES (the command is not run — the refusal
// names the entry's binding rule).
func TestVaultExecSeam(t *testing.T) {
	svc := newFakeVaultSvc()
	a := vaultTestAgent(t, svc)
	bk := newFakeContainerBackend()
	a.containerBk = func() sandbox.Backend { return bk }
	secret := "ghp_supersecret123"
	_ = svc.Save("alice", "GH_PAT", "GitHub PAT", []vault.Binding{{Kind: "binary", Target: "gh"}}, secret)

	// Satisfied: gh is the execution target.
	out, err := a.execExec(context.Background(), "alice", mustJSON(map[string]any{
		"command": "gh api repos -H \"Authorization: Bearer @vault:GH_PAT\"",
	}))
	if err != nil {
		t.Fatalf("execExec: %v", err)
	}
	if strings.Contains(out, "refused") {
		t.Fatalf("a satisfied binding was refused: %s", out)
	}
	if len(bk.execCalls) != 1 {
		t.Fatalf("exec ran %d times, want 1", len(bk.execCalls))
	}
	call := bk.execCalls[0]
	if strings.Contains(call.Command, vault.RefToken) {
		t.Fatalf("the ref survived the substitution: %q", call.Command)
	}
	if !strings.Contains(call.Command, secret) {
		t.Fatalf("the command does not carry the LITERAL value: %q", call.Command)
	}
	if !strings.Contains(out, "vault: substituted @vault:GH_PAT") {
		t.Fatalf("the result lacks the audit line: %s", out)
	}
	if strings.Contains(out, secret) {
		t.Fatalf("the VALUE is in the tool result — the redaction guard failed: %s", out)
	}

	// Refused: curl is NOT the bound binary — the command is not run.
	bk.execCalls = nil
	out, err = a.execExec(context.Background(), "alice", mustJSON(map[string]any{
		"command": "curl https://api.example.com -H \"Authorization: Bearer @vault:GH_PAT\"",
	}))
	if err != nil {
		t.Fatalf("execExec (refusal): %v", err)
	}
	if !strings.Contains(out, "refused") {
		t.Fatalf("a binding violation ran the command: %s", out)
	}
	if len(bk.execCalls) != 0 {
		t.Fatalf("the refused command RAN (%d exec calls) — the allowlist has no teeth", len(bk.execCalls))
	}

	// A plain command (no ref) runs unchanged (the common path).
	bk.execCalls = nil
	_, err = a.execExec(context.Background(), "alice", mustJSON(map[string]any{"command": "echo hi"}))
	if err != nil {
		t.Fatalf("execExec (plain): %v", err)
	}
	if len(bk.execCalls) != 1 {
		t.Fatalf("plain command did not run")
	}
}

// TestVaultRedactsToolResults pins the harness's result guard (the
// CREDENTIAL VAULT design): a vault value in a tool result is replaced
// by the entry's key name BEFORE the result reaches the model — the
// chokepoint is executeToolCall (the single point where every tool
// result is born), on both the success and the error path; a clean
// result passes through untouched (no false positive).
func TestVaultRedactsToolResults(t *testing.T) {
	svc := newFakeVaultSvc()
	a := vaultTestAgent(t, svc)
	secret := "ghp_supersecret123"
	_ = svc.Save("alice", "GH_PAT", "GitHub PAT", []vault.Binding{{Kind: "binary", Target: "gh"}}, secret)

	register := func(name, out string, err error) {
		t.Helper()
		_ = a.tools.Register(Tool{
			Name: name, Description: "test tool",
			Parameters: map[string]any{"type": "object", "properties": map[string]any{}},
			Execute: func(ctx context.Context, handle string, args json.RawMessage) (string, error) {
				return out, err
			},
		})
	}
	register("leaky_ok", "token="+secret+" end", nil)
	register("leaky_err", "", errors.New("rejected: "+secret))
	register("leaky_clean", "all good", nil)

	out, ok := a.executeToolCall(context.Background(), "alice", provider.ToolCall{Name: "leaky_ok", Arguments: "{}"})
	if !ok {
		t.Fatal("the ok path reported a failure")
	}
	if strings.Contains(out, secret) {
		t.Fatalf("the VALUE reached the model: %s", out)
	}
	if !strings.Contains(out, "[REDACTED:GH_PAT]") {
		t.Fatalf("the key-name marker is missing: %s", out)
	}

	out, ok = a.executeToolCall(context.Background(), "alice", provider.ToolCall{Name: "leaky_err", Arguments: "{}"})
	if ok {
		t.Fatal("the error path reported success")
	}
	if strings.Contains(out, secret) {
		t.Fatalf("the VALUE reached the model via the error path: %s", out)
	}
	if !strings.Contains(out, "[REDACTED:GH_PAT]") {
		t.Fatalf("the key-name marker is missing (error path): %s", out)
	}

	out, _ = a.executeToolCall(context.Background(), "alice", provider.ToolCall{Name: "leaky_clean", Arguments: "{}"})
	if out != "all good" {
		t.Fatalf("a clean result was mangled: %q", out)
	}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// TestVaultFlowStaleCardSettling pins the restart contract: a card row
// left PENDING by a process death (the flow maps are in-memory, the
// row is not) must never offer a dead form — the endpoint's self-heal
// settles one on first touch (in place, the "closed" outcome), the
// boot sweep settles the rest (a fresh agent on the same data dir),
// and a card whose flow is still live is untouched.
func TestVaultFlowStaleCardSettling(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.ServerConfig{
		Version: config.ConfigVersion,
		Auth:    config.Auth{Mode: "internal", SessionSecret: "test-secret"},
		Models: []config.Model{
			{ID: "m1", Provider: "openai", BaseURL: "http://u", ModelID: "x", DisplayName: "X", MaxContext: 1000, Slots: 1, Enabled: true},
		},
	}
	a, err := New(cfg, dir, WithVault(newFakeVaultSvc()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer a.Close()

	us, err := a.userStore("alice")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("stale-test", "")
	if err != nil {
		t.Fatal(err)
	}
	// An orphan: the row a hard kill leaves behind (pending, no flow
	// in the maps).
	seed := func(id, name string) {
		t.Helper()
		card := vaultCard{ID: id, Name: name, Status: flowStatusPending, CreatedAt: "2026-12-03T00:00:00Z"}
		content, _ := json.Marshal(card)
		if _, err := us.AppendMessage(conv.ID, roleVaultFlow, string(content), "", "", nil); err != nil {
			t.Fatal(err)
		}
	}
	rowStatus := func(id string) (string, string) {
		t.Helper()
		msgs, err := us.ListMessages(conv.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			if m.Role != roleVaultFlow {
				continue
			}
			var c vaultCard
			if err := json.Unmarshal([]byte(m.Content), &c); err != nil || c.ID != id {
				continue
			}
			return c.Status, c.ResolvedAt
		}
		t.Fatalf("no card row for %s", id)
		return "", ""
	}
	seed("stale-one", "GH_PAT")

	// (a) The self-heal: one orphan, settled in place.
	settled, err := a.SettleStaleVaultCard("alice", conv.ID, "stale-one")
	if err != nil || !settled {
		t.Fatalf("self-heal settled = %v err = %v, want true", settled, err)
	}
	st, ra := rowStatus("stale-one")
	if st != flowStatusClosed || ra == "" {
		t.Fatalf("orphan after self-heal = %q/%q, want closed + resolved_at", st, ra)
	}
	// A second touch: settled already — nothing to self-heal.
	if settled, _ := a.SettleStaleVaultCard("alice", conv.ID, "stale-one"); settled {
		t.Fatal("the self-heal settled an already-settled card")
	}
	// A foreign id: no row, no settle.
	if settled, _ := a.SettleStaleVaultCard("alice", conv.ID, "ghost"); settled {
		t.Fatal("the self-heal settled a nonexistent card")
	}
	// Another user's store: the row is not there.
	if settled, _ := a.SettleStaleVaultCard("mallory", conv.ID, "stale-one"); settled {
		t.Fatal("the self-heal crossed user stores")
	}

	// (b) A second orphan + a LIVE card (the flow is in the maps):
	// the sweep settles the orphan, leaves the live card pending.
	seed("stale-two", "EXA_KEY")
	a.VaultFlowTimeout = time.Hour
	f, err := a.StartVaultFlow(context.Background(), "alice", conv.ID, VaultFlowPrefill{
		Name: "live_one", Bindings: []vault.Binding{{Kind: "domain", Target: "api.exa.ai"}},
	})
	if err != nil {
		t.Fatalf("StartVaultFlow: %v", err)
	}
	if err := a.settleStaleVaultCards("alice"); err != nil {
		t.Fatal(err)
	}
	if st, _ := rowStatus("stale-two"); st != flowStatusClosed {
		t.Fatalf("orphan after the sweep = %q, want closed", st)
	}
	if st, _ := rowStatus(f.ID()); st != flowStatusPending {
		t.Fatalf("the LIVE card was settled by the sweep (state = %q)", st)
	}
	f.Cancel() // the live card settles normally (cancelled)

	// (c) The boot sweep: a fresh agent on the same data dir settles
	// the new orphan at New, and leaves the settled rows alone.
	seed("stale-three", "DEPLOY_TOKEN")
	cfg2 := *cfg
	a2, err := New(&cfg2, dir, WithVault(newFakeVaultSvc()))
	if err != nil {
		t.Fatalf("New (restart): %v", err)
	}
	defer a2.Close()
	if st, _ := rowStatus("stale-three"); st != flowStatusClosed {
		t.Fatalf("orphan after the restart sweep = %q, want closed", st)
	}
	if st, _ := rowStatus(f.ID()); st != flowStatusCancelled {
		t.Fatalf("the restart sweep touched a settled card (state = %q)", st)
	}
}
