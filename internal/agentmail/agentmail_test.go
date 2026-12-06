package agentmail

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
)

// ---- fake mailcow (httptest, in-memory) ----

type fakeBox struct {
	password string
	name     string
	quota    int
	active   int
	tags     []string // the tags_mailbox rows (the ownership-mark source)
}

type fakeMailcow struct {
	mu            sync.Mutex
	key           string
	domain        string
	boxes         map[string]*fakeBox
	hidden        map[string]bool  // boxes that EXIST (edit/delete succeed) but are absent from get/mailbox/all — the create-race state
	adds          []map[string]any // recorded add/mailbox bodies
	resetAddrs    []string         // edit/mailbox password resets
	deletes       []string
	wrappedDelete []string        // delete/mailbox bodies sent as a {"items":[...]} wrapper object (the misparsed shape)
	lists         int             // get/mailbox/all calls (the per-pass snapshot cost)
	refuse        map[string]bool // addresses whose add/mailbox the provider refuses (a per-user failure)
	failAdd       bool            // one-shot: the next add/mailbox answers object_exists
}

func newFakeMailcow() *fakeMailcow {
	return &fakeMailcow{key: "test-key", domain: "bevin.test", boxes: map[string]*fakeBox{}, hidden: map[string]bool{}, refuse: map[string]bool{}}
}

func (f *fakeMailcow) serve(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handle(w, r)
	}))
}

func (f *fakeMailcow) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-API-Key") != f.key {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"message":"unauthorized"}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/get/mailbox/all":
		f.mu.Lock()
		f.lists++
		list := make([]map[string]any, 0, len(f.boxes))
		for addr, b := range f.boxes {
			if f.hidden[addr] {
				continue // hidden boxes are absent from the list (the race state)
			}
			// The real list entries are FULL mailbox-details objects
			// (the API loops mailbox_details per box): the tags array
			// rides along — the key is ABSENT when the box has none.
			entry := map[string]any{"username": addr, "domain": f.domain, "name": b.name, "quota": b.quota, "active": b.active}
			if len(b.tags) > 0 {
				tags := make([]any, 0, len(b.tags))
				for _, tg := range b.tags {
					tags = append(tags, tg)
				}
				entry["tags"] = tags
			}
			list = append(list, entry)
		}
		f.mu.Unlock()
		if len(list) == 0 {
			fmt.Fprint(w, `{}`) // mailcow answers "{}" when nothing is listed
			return
		}
		json.NewEncoder(w).Encode(list)

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/get/mailbox/"):
		// get/mailbox/{address}: the FULL local@domain is the route
		// argument; the answer is the single mailbox-details object.
		// A missing box answers an object WITHOUT a tags field.
		addr := strings.TrimPrefix(r.URL.Path, "/api/v1/get/mailbox/")
		f.mu.Lock()
		b, exists := f.boxes[addr]
		f.mu.Unlock()
		if !exists {
			fmt.Fprint(w, `{"type":"error","msg":"not_found"}`)
			return
		}
		obj := map[string]any{"username": addr, "domain": f.domain, "name": b.name, "active": b.active}
		if len(b.tags) > 0 {
			tags := make([]any, 0, len(b.tags))
			for _, tg := range b.tags {
				tags = append(tags, tg)
			}
			obj["tags"] = tags
		}
		json.NewEncoder(w).Encode(obj)

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/get/domain/"):
		name := strings.TrimPrefix(r.URL.Path, "/api/v1/get/domain/")
		if name == f.domain {
			// The real domain object: the name lives in "domain_name"
			// (NOT "address") — the live instance's actual shape.
			fmt.Fprintf(w, `{"domain_name":%q,"active":1}`, f.domain)
		} else {
			fmt.Fprint(w, `{}`) // unknown domain: HTTP 200, empty object
		}

	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/add/mailbox":
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		local, _ := body["local_part"].(string)
		addr := local + "@" + f.domain
		_, exists := f.boxes[addr]
		fail := f.failAdd
		if fail {
			f.failAdd = false
		}
		f.mu.Unlock()
		if exists || fail {
			// The real answer is a VERDICT LIST (one object per
			// addressed item), not a bare object.
			fmt.Fprint(w, `[{"type":"error","msg":"object_exists"}]`)
			return
		}
		f.mu.Lock()
		_, refused := f.refuse[addr]
		f.mu.Unlock()
		if refused {
			fmt.Fprint(w, `[{"type":"error","msg":"quota_exceeded"}]`)
			return
		}
		f.mu.Lock()
		f.adds = append(f.adds, body)
		f.boxes[addr] = &fakeBox{
			password: mustString(body["password"]),
			name:     mustString(body["name"]),
			quota:    mustInt(body["quota"]),
			active:   mustInt(body["active"]),
		}
		f.mu.Unlock()
		fmt.Fprintf(w, `[{"type":"success","msg":["mailbox_added",%q]}]`, addr)

	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/edit/mailbox":
		var body struct {
			Items []string       `json:"items"`
			Attr  map[string]any `json:"attr"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		addr := ""
		if len(body.Items) > 0 {
			addr = body.Items[0]
		}
		b, exists := f.boxes[addr]
		if !exists {
			f.mu.Unlock()
			// The real handler trips the object-access check on a
			// non-existent address: one danger verdict, no not_found
			// key anywhere.
			fmt.Fprint(w, `[{"type":"danger","msg":"access_denied"}]`)
			return
		}
		if pw, ok := body.Attr["password"].(string); ok && pw != "" {
			b.password = pw
			f.resetAddrs = append(f.resetAddrs, addr)
		}
		f.mu.Unlock()
		fmt.Fprintf(w, `[{"type":"success","msg":["mailbox_modified",%q]}]`, addr)

	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/delete/mailbox":
		// The real API json-decodes the WHOLE body into the username
		// list: a bare JSON array of addresses. A {"items":[...]}
		// wrapper object misparses — each "address" becomes an array,
		// fails the email validation, and answers access_denied.
		raw := mustReadBody(r)
		var addrs []string
		if err := json.Unmarshal([]byte(raw), &addrs); err != nil {
			f.mu.Lock()
			f.wrappedDelete = append(f.wrappedDelete, raw)
			f.mu.Unlock()
			fmt.Fprint(w, `[{"type":"danger","msg":"access_denied"}]`)
			return
		}
		f.mu.Lock()
		deleted := ""
		if len(addrs) > 0 {
			addr := addrs[0]
			if _, exists := f.boxes[addr]; exists {
				delete(f.boxes, addr)
				f.deletes = append(f.deletes, addr)
				deleted = addr
			}
		}
		f.mu.Unlock()
		if deleted == "" {
			// Deleting a MISSING mailbox: the object-access check
			// fails — danger access_denied, exactly like a real
			// permission denial.
			fmt.Fprint(w, `[{"type":"danger","msg":"access_denied"}]`)
			return
		}
		fmt.Fprintf(w, `[{"type":"success","msg":["mailbox_removed",%q]}]`, deleted)

	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"type":"error","msg":"unknown route"}`)
	}
}

func mustString(v any) string {
	s, _ := v.(string)
	return s
}

func mustInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}

func mustReadBody(r *http.Request) string {
	b, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(b))
	return string(b)
}

// ---- config + provider helpers ----

func testCfg(baseURL string) config.AgentMail {
	return config.AgentMail{
		Enabled:             true,
		Provider:            config.AgentMailProviderMailcow,
		BaseURL:             baseURL,
		APIKey:              "test-key",
		Domain:              "bevin.test",
		LocalPartTemplate:   "{handle}",
		ImapPort:            993,
		SmtpPort:            465,
		PollIntervalSeconds: 120,
		MailboxQuotaMiB:     1024,
	}
}

func testProvider(t *testing.T, f *fakeMailcow) *Mailcow {
	t.Helper()
	srv := f.serve(t)
	t.Cleanup(srv.Close)
	p, err := NewMailcow(testCfg(srv.URL))
	if err != nil {
		t.Fatalf("NewMailcow: %v", err)
	}
	return p
}

// ---- Verify ----

func TestVerify(t *testing.T) {
	ctx := context.Background()

	// Good key + known domain.
	f := newFakeMailcow()
	p := testProvider(t, f)
	if err := p.Verify(ctx); err != nil {
		t.Fatalf("Verify (good): %v", err)
	}

	// Rejected API key → 401.
	f2 := newFakeMailcow()
	f2.key = "other"
	srv2 := f2.serve(t)
	defer srv2.Close()
	c2 := testCfg(srv2.URL)
	c2.APIKey = "test-key"
	p2, _ := NewMailcow(c2)
	if err := p2.Verify(ctx); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("Verify (rejected key): got %v, want a 401 error", err)
	}

	// Unknown domain.
	f3 := newFakeMailcow()
	srv3 := f3.serve(t)
	defer srv3.Close()
	c3 := testCfg(srv3.URL)
	c3.Domain = "other.example"
	p3, _ := NewMailcow(c3)
	if err := p3.Verify(ctx); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("Verify (unknown domain): got %v, want not-found", err)
	}
}

// ---- Reconcile ----

func TestReconcileCreate(t *testing.T) {
	f := newFakeMailcow()
	p := testProvider(t, f)
	ctx := context.Background()

	// Two users, no stored copies: both created, ONE list call total (the
	// pass's diff — not one per user), both Changed.
	outcomes, err := p.Reconcile(ctx, []Desired{
		{Ref: UserRef{Handle: "xinli", DisplayName: "Bevin"}},
		{Ref: UserRef{Handle: "alice", DisplayName: "Alice"}},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(outcomes) != 2 {
		t.Fatalf("outcomes = %d, want 2 (1:1 with the desired set)", len(outcomes))
	}
	if f.lists != 1 {
		t.Fatalf("list calls = %d, want 1 (one list + diff, not one per user)", f.lists)
	}
	for i, wantAddr := range []string{"xinli@bevin.test", "alice@bevin.test"} {
		o := outcomes[i]
		if o.Err != nil {
			t.Fatalf("outcome %d: %v", i, o.Err)
		}
		if o.Identity.Address != wantAddr {
			t.Errorf("address = %q, want %q", o.Identity.Address, wantAddr)
		}
		if !o.Changed {
			t.Errorf("outcome %d: Changed = false, want true (a create)", i)
		}
		if o.Identity.SmtpPass == "" || o.Identity.ImapPass != o.Identity.SmtpPass {
			t.Errorf("passwords missing or split: %+v", o.Identity)
		}
		if o.Identity.SmtpUser != o.Identity.Address || o.Identity.ImapUser != o.Identity.Address {
			t.Errorf("users should equal the address: %+v", o.Identity)
		}
	}
	if len(f.adds) != 2 {
		t.Fatalf("add/mailbox calls = %d, want 2", len(f.adds))
	}
	add := f.adds[0]
	if add["local_part"] != "xinli" || add["domain"] != "bevin.test" {
		t.Errorf("add body local_part/domain = %v/%v", add["local_part"], add["domain"])
	}
	if add["password"] != add["password2"] || mustString(add["password"]) != outcomes[0].Identity.SmtpPass {
		t.Error("add body password mismatch")
	}
	if add["quota"] != float64(1024) {
		t.Errorf("add body quota = %v, want 1024", add["quota"])
	}
	tags, _ := add["tags"].([]any)
	if len(tags) != 1 || tags[0] != "bevin" {
		t.Errorf("add body tags = %v, want [bevin]", tags)
	}

	// A second pass with the stored copies: NO-CHURN — zero provider
	// writes, the stored passwords returned as-is, one list per pass.
	outcomes2, err := p.Reconcile(ctx, []Desired{
		{Ref: UserRef{Handle: "xinli", DisplayName: "Bevin"}, Stored: &Stored{
			Address: outcomes[0].Identity.Address, SmtpPass: outcomes[0].Identity.SmtpPass, ImapPass: outcomes[0].Identity.ImapPass}},
		{Ref: UserRef{Handle: "alice", DisplayName: "Alice"}, Stored: &Stored{
			Address: outcomes[1].Identity.Address, SmtpPass: outcomes[1].Identity.SmtpPass, ImapPass: outcomes[1].Identity.ImapPass}},
	})
	if err != nil {
		t.Fatalf("Reconcile (stored): %v", err)
	}
	for i, o := range outcomes2 {
		if o.Err != nil {
			t.Fatalf("stored outcome %d: %v", i, o.Err)
		}
		if o.Changed || len(f.resetAddrs) != 0 || len(f.adds) != 2 {
			t.Errorf("stored path must be churn-free: Changed=%v resets=%v adds=%d", o.Changed, f.resetAddrs, len(f.adds))
		}
		if o.Identity.SmtpPass != outcomes[i].Identity.SmtpPass {
			t.Errorf("stored path must return the stored password: %q", o.Identity.SmtpPass)
		}
	}
	if f.lists != 2 {
		t.Errorf("two passes = %d list calls, want 2 (one per pass)", f.lists)
	}
}

func TestReconcileReset(t *testing.T) {
	f := newFakeMailcow()
	// The pre-existing box carries the bevin tag (bevin created it in a
	// previous life — the identity row was wiped, the mailbox survived):
	// the adoption (credential regeneration) is allowed.
	f.boxes["xinli@bevin.test"] = &fakeBox{password: "old", name: "Bevin", quota: 1024, active: 1, tags: []string{"bevin"}}
	p := testProvider(t, f)
	ctx := context.Background()

	// The mailbox exists on the provider side but bevin has no stored copy:
	// the password must be regenerated through edit/mailbox.
	outcomes, err := p.Reconcile(ctx, []Desired{{Ref: UserRef{Handle: "xinli"}}})
	if err != nil {
		t.Fatalf("Reconcile (reset): %v", err)
	}
	o := outcomes[0]
	if o.Err != nil {
		t.Fatalf("reset outcome: %v", o.Err)
	}
	if len(f.resetAddrs) != 1 || f.resetAddrs[0] != "xinli@bevin.test" {
		t.Fatalf("reset calls = %v, want one for xinli@bevin.test", f.resetAddrs)
	}
	if f.boxes["xinli@bevin.test"].password != o.Identity.SmtpPass || o.Identity.SmtpPass == "old" {
		t.Errorf("reset did not land: store=%q id=%q", f.boxes["xinli@bevin.test"].password, o.Identity.SmtpPass)
	}
}

// TestReconcileCreateRace covers the list/create race: the box is absent
// from the list (the diff says "create"), but add/mailbox answers
// object_exists because a concurrent pass created it between the list and
// the create. The provider must recover with a password reset, not fail.
func TestReconcileCreateRace(t *testing.T) {
	f := newFakeMailcow()
	// The race state: the box EXISTS (so edit/mailbox can reset it) but is
	// absent from the list (so the diff says "create"). It carries the
	// bevin tag — the racer was a concurrent bevin pass, so the recovery
	// reset is allowed.
	f.boxes["ghost@bevin.test"] = &fakeBox{password: "racer", name: "Bevin", tags: []string{"bevin"}}
	f.hidden["ghost@bevin.test"] = true
	f.failAdd = true // force the add/mailbox object_exists answer
	p := testProvider(t, f)
	ctx := context.Background()

	outcomes, err := p.Reconcile(ctx, []Desired{{Ref: UserRef{Handle: "ghost"}}})
	if err != nil {
		t.Fatalf("Reconcile (create-race): %v", err)
	}
	o := outcomes[0]
	if o.Err != nil {
		t.Fatalf("race outcome: %v", o.Err)
	}
	if o.Identity.SmtpPass == "racer" || o.Identity.SmtpPass == "" {
		t.Errorf("race recovery must regenerate the password, got %q", o.Identity.SmtpPass)
	}
	if len(f.resetAddrs) != 1 || f.resetAddrs[0] != "ghost@bevin.test" {
		t.Errorf("recovery resets = %v, want one for ghost@bevin.test", f.resetAddrs)
	}
	if f.boxes["ghost@bevin.test"].password != o.Identity.SmtpPass {
		t.Error("the reset did not land on the provider side")
	}
}

// TestReconcileForeignMailbox — an EXISTING mailbox bevin does not own
// (no bevin tag) and no stored credentials: bevin REFUSES — the Outcome
// carries an error, the mailbox is never modified (no reset, no add, the
// foreign password stays), and the rest of the pass is unaffected.
func TestReconcileForeignMailbox(t *testing.T) {
	f := newFakeMailcow()
	// A mailbox the admin made by hand: it exists on the provider, no
	// bevin tag, and bevin has no stored copy.
	f.boxes["xinli@bevin.test"] = &fakeBox{password: "foreign", name: "Hand-made", quota: 1024, active: 1}
	p := testProvider(t, f)
	ctx := context.Background()

	outcomes, err := p.Reconcile(ctx, []Desired{
		{Ref: UserRef{Handle: "xinli"}},
		{Ref: UserRef{Handle: "fine"}},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	o := outcomes[0]
	if o.Err == nil {
		t.Fatalf("foreign mailbox must be refused, got success: %+v", o.Identity)
	}
	if o.Changed {
		t.Error("a refusal must not be marked Changed")
	}
	if !strings.Contains(o.Err.Error(), "never modifies existing mailboxes") {
		t.Errorf("the refusal must say why: %v", o.Err)
	}
	// The foreign mailbox is untouched: no reset, its password stands.
	if len(f.resetAddrs) != 0 {
		t.Errorf("refusal must not reset the foreign mailbox: %v", f.resetAddrs)
	}
	if f.boxes["xinli@bevin.test"].password != "foreign" {
		t.Errorf("the foreign mailbox's password was modified: %q", f.boxes["xinli@bevin.test"].password)
	}
	// The rest of the pass is unaffected (one create for "fine").
	if outcomes[1].Err != nil || outcomes[1].Identity.Address != "fine@bevin.test" {
		t.Errorf("the other user must be unaffected: %+v", outcomes[1])
	}
	if len(f.adds) != 1 || f.adds[0]["local_part"] != "fine" {
		t.Errorf("adds = %v, want exactly the foreign user's sibling", f.adds)
	}
}

// TestReconcileForeignMailboxRace — the object_exists race where the
// racing box is FOREIGN (an out-of-band create at the same moment, no
// bevin tag): the recovery reads the box's tags from the single
// endpoint, finds no mark, and refuses — never a blind reset.
func TestReconcileForeignMailboxRace(t *testing.T) {
	f := newFakeMailcow()
	// The race state: the box EXISTS but is absent from the list (the
	// diff says "create"), and it has NO bevin tag (out-of-band).
	f.boxes["ghost@bevin.test"] = &fakeBox{password: "foreign", name: "Hand-made"}
	f.hidden["ghost@bevin.test"] = true
	f.failAdd = true // force the add/mailbox object_exists answer
	p := testProvider(t, f)
	ctx := context.Background()

	outcomes, err := p.Reconcile(ctx, []Desired{{Ref: UserRef{Handle: "ghost"}}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	o := outcomes[0]
	if o.Err == nil {
		t.Fatalf("a foreign racing box must be refused, got success: %+v", o.Identity)
	}
	if !strings.Contains(o.Err.Error(), "never modifies existing mailboxes") {
		t.Errorf("the refusal must say why: %v", o.Err)
	}
	if len(f.resetAddrs) != 0 {
		t.Errorf("the race recovery must not reset a foreign box: %v", f.resetAddrs)
	}
	if f.boxes["ghost@bevin.test"].password != "foreign" {
		t.Errorf("the foreign mailbox's password was modified: %q", f.boxes["ghost@bevin.test"].password)
	}
}

// TestReconcileForeignMailboxStored — a usable stored copy still wins
// over the tag check: the no-churn contract trusts bevin's own
// credentials (the box may have been re-tagged or the list read may be
// stale) — no provider write of any kind.
func TestReconcileForeignMailboxStored(t *testing.T) {
	f := newFakeMailcow()
	f.boxes["xinli@bevin.test"] = &fakeBox{password: "secret", name: "Hand-made", quota: 1024, active: 1}
	p := testProvider(t, f)
	ctx := context.Background()

	outcomes, err := p.Reconcile(ctx, []Desired{{
		Ref:    UserRef{Handle: "xinli"},
		Stored: &Stored{Address: "xinli@bevin.test", SmtpPass: "secret", ImapPass: "secret"},
	}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	o := outcomes[0]
	if o.Err != nil {
		t.Fatalf("a usable stored copy must not be refused: %v", o.Err)
	}
	if o.Changed {
		t.Error("the stored path must be churn-free")
	}
	if o.Identity.SmtpPass != "secret" {
		t.Errorf("the stored password must come back as-is: %q", o.Identity.SmtpPass)
	}
	if len(f.resetAddrs) != 0 || len(f.adds) != 0 {
		t.Errorf("the stored path must not write: resets=%v adds=%v", f.resetAddrs, f.adds)
	}
}

// TestReconcilePerUserError: one user's mailbox cannot be created → that
// Outcome carries the error, the pass itself succeeds, and the other
// users are unaffected (the reconciler records the error per user).
func TestReconcilePerUserError(t *testing.T) {
	f := newFakeMailcow()
	f.refuse["broken@bevin.test"] = true // add/mailbox fails for this address
	p := testProvider(t, f)
	ctx := context.Background()

	outcomes, err := p.Reconcile(ctx, []Desired{
		{Ref: UserRef{Handle: "broken"}},
		{Ref: UserRef{Handle: "fine"}},
	})
	if err != nil {
		t.Fatalf("a per-user failure must not fail the pass: %v", err)
	}
	if len(outcomes) != 2 {
		t.Fatalf("outcomes = %d, want 2", len(outcomes))
	}
	if outcomes[0].Err == nil {
		t.Fatal("the broken user's Outcome must carry the error")
	}
	if outcomes[1].Err != nil || !outcomes[1].Changed || outcomes[1].Identity.Address != "fine@bevin.test" {
		t.Fatalf("the other user must be unaffected: %+v", outcomes[1])
	}
}

// TestReconcilePassError: a dead provider (rejected key) is a PASS-level
// failure — Reconcile returns the error (no outcomes to apply).
func TestReconcilePassError(t *testing.T) {
	f := newFakeMailcow()
	srv := f.serve(t)
	defer srv.Close()
	c := testCfg(srv.URL)
	c.APIKey = "wrong"
	p, _ := NewMailcow(c)
	if _, err := p.Reconcile(context.Background(), []Desired{{Ref: UserRef{Handle: "xinli"}}}); err == nil {
		t.Fatal("Reconcile with a rejected key must fail at pass level")
	}
}

// ---- Revoke ----

func TestRevoke(t *testing.T) {
	f := newFakeMailcow()
	f.boxes["xinli@bevin.test"] = &fakeBox{password: "x"}
	p := testProvider(t, f)
	ctx := context.Background()

	if err := p.Revoke(ctx, UserRef{Handle: "xinli"}); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if len(f.deletes) != 1 || f.deletes[0] != "xinli@bevin.test" {
		t.Errorf("deletes = %v", f.deletes)
	}
	if len(f.wrappedDelete) != 0 {
		t.Errorf("delete body was a wrapper object %v — the real API misparses it; want a bare address array", f.wrappedDelete)
	}
	// Idempotent: a second revoke of the gone mailbox is a no-op — the
	// list says it is gone, so no delete is even attempted (the real
	// API answers a missing delete with access_denied, indistinguishable
	// from a permission denial).
	if err := p.Revoke(ctx, UserRef{Handle: "xinli"}); err != nil {
		t.Fatalf("Revoke (already gone): %v", err)
	}
	if len(f.deletes) != 1 {
		t.Errorf("second revoke issued a delete anyway: %v", f.deletes)
	}
}

// ---- the live API contract (verdict list, verdict object) ----

// TestWriteVerdictShapes pins the response contract the client was
// originally written against the WRONG shape for: the live API wraps every
// write answer in an array (one verdict per addressed object), while some
// builds answer a single object. Both must decode; a missing verdict is a
// loud failure, not a silent success.
func TestWriteVerdictShapes(t *testing.T) {
	ctx := context.Background()

	shapes := map[string]struct {
		body    string
		wantErr bool
	}{
		"array success":       {`[{"type":"success","msg":["mailbox_added","a@x"]}]`, false},
		"array danger exists": {`[{"type":"error","msg":"object_exists"}]`, true},
		"array danger other":  {`[{"type":"danger","msg":"access_denied"}]`, true},
		"bare object success": {`{"type":"success","msg":"mailbox_added"}`, false},
		"empty array":         {`[]`, true},
		"non-verdict array":   {`["stray"]`, true},
		"bare string":         {`"hi"`, true},
	}
	for name, tc := range shapes {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, tc.body)
		}))
		cfg := testCfg(srv.URL)
		p, err := NewMailcow(cfg)
		if err != nil {
			srv.Close()
			t.Fatalf("%s: NewMailcow: %v", name, err)
		}
		err = p.callWrite(ctx, http.MethodPost, "/probe", map[string]any{})
		got := err != nil
		if got != tc.wantErr {
			t.Errorf("%s: error = %v, want error=%v", name, err, tc.wantErr)
		}
		srv.Close()
	}
}

// ---- password + localPart ----

func TestGeneratePassword(t *testing.T) {
	pw, err := generatePassword()
	if err != nil {
		t.Fatalf("generatePassword: %v", err)
	}
	if len(pw) != 20 {
		t.Fatalf("length = %d, want 20", len(pw))
	}
	var hasUpper, hasLower, hasDigit, hasSpecial bool
	for _, r := range pw {
		switch {
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= '0' && r <= '9':
			hasDigit = true
		default:
			hasSpecial = true
		}
	}
	if !hasUpper || !hasLower || !hasDigit || !hasSpecial {
		t.Errorf("password %q lacks a class (upper=%v lower=%v digit=%v special=%v)", pw, hasUpper, hasLower, hasDigit, hasSpecial)
	}
	// Two draws differ.
	pw2, _ := generatePassword()
	if pw == pw2 {
		t.Error("two consecutive passwords are identical")
	}
}

func TestLocalPart(t *testing.T) {
	cases := []struct{ template, handle, want string }{
		{"{handle}", "xinli", "xinli"},
		{"bevin-{handle}", "xinli", "bevin-xinli"},
		// A blank template renders the default (the config layer supplies
		// it; the runtime's defensive read agrees).
		{"", "xinli", "bevin-xinli"},
	}
	for _, c := range cases {
		if got := localPart(c.template, c.handle); got != c.want {
			t.Errorf("localPart(%q, %q) = %q, want %q", c.template, c.handle, got, c.want)
		}
	}
}

// TestParseTags — the tags field's shapes (the API's decoded string
// array — the key absent when the box has none; the tolerated inline
// JSON string and bare name).
func TestParseTags(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want []string
	}{
		{"decoded array", []any{"bevin", "ops"}, []string{"bevin", "ops"}},
		{"decoded array without mark", []any{"ops"}, []string{"ops"}},
		{"empty array", []any{}, []string{}},
		{"inline json string", `["bevin","ops"]`, []string{"bevin", "ops"}},
		{"inline json string without mark", `["ops"]`, []string{"ops"}},
		{"bare tag name", "bevin", []string{"bevin"}},
		{"bare other name", "  ops ", []string{"ops"}},
		{"absent (nil)", nil, nil},
		{"wrong element type", []any{42}, []string{}},
		{"blank string", "   ", nil},
	}
	for _, c := range cases {
		if got := parseTags(c.in); !equalTags(got, c.want) {
			t.Errorf("parseTags(%s) = %v, want %v", c.name, got, c.want)
		}
	}
}

func equalTags(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestHasBevinTag — the ownership-mark check.
func TestHasBevinTag(t *testing.T) {
	if !hasBevinTag([]string{"ops", "bevin", "x"}) {
		t.Error("the mark mid-list must be found")
	}
	if hasBevinTag([]string{"ops", "x"}) {
		t.Error("a foreign tag set must not match")
	}
	if hasBevinTag(nil) {
		t.Error("an absent tag set must not match (fail closed)")
	}
}
