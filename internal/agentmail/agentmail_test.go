package agentmail

import (
	"context"
	"encoding/json"
	"fmt"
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
}

type fakeMailcow struct {
	mu         sync.Mutex
	key        string
	domain     string
	boxes      map[string]*fakeBox
	hidden     map[string]bool  // boxes that EXIST (edit/delete succeed) but are absent from get/mailbox/all — the create-race state
	adds       []map[string]any // recorded add/mailbox bodies
	resetAddrs []string         // edit/mailbox password resets
	deletes    []string
	lists      int  // get/mailbox/all calls (the per-pass snapshot cost)
	failAdd    bool // one-shot: the next add/mailbox answers object_exists
}

func newFakeMailcow() *fakeMailcow {
	return &fakeMailcow{key: "test-key", domain: "bevin.test", boxes: map[string]*fakeBox{}, hidden: map[string]bool{}}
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
			list = append(list, map[string]any{"username": addr, "domain": f.domain, "name": b.name, "quota": b.quota, "active": b.active})
		}
		f.mu.Unlock()
		if len(list) == 0 {
			fmt.Fprint(w, `{}`) // mailcow answers "{}" when nothing is listed
			return
		}
		json.NewEncoder(w).Encode(list)

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/get/domain/"):
		name := strings.TrimPrefix(r.URL.Path, "/api/v1/get/domain/")
		if name == f.domain {
			fmt.Fprintf(w, `{"address":%q,"active":1}`, f.domain)
		} else {
			fmt.Fprint(w, `{}`)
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
			fmt.Fprint(w, `{"type":"error","msg":"object_exists"}`)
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
		fmt.Fprint(w, `{"type":"success","msg":"mailbox_added"}`)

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
			fmt.Fprint(w, `{"type":"error","msg":"object_not_found"}`)
			return
		}
		if pw, ok := body.Attr["password"].(string); ok && pw != "" {
			b.password = pw
			f.resetAddrs = append(f.resetAddrs, addr)
		}
		f.mu.Unlock()
		fmt.Fprint(w, `{"type":"success","msg":"mailbox_edited"}`)

	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/delete/mailbox":
		var body struct {
			Items []string `json:"items"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		addr := ""
		if len(body.Items) > 0 {
			addr = body.Items[0]
		}
		_, exists := f.boxes[addr]
		if exists {
			delete(f.boxes, addr)
		}
		if exists {
			f.deletes = append(f.deletes, addr)
		}
		f.mu.Unlock()
		if !exists {
			fmt.Fprint(w, `{"type":"error","msg":"object_not_found"}`)
			return
		}
		fmt.Fprint(w, `{"type":"success","msg":"mailbox_deleted"}`)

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

// ---- EnsureIdentity ----

func TestEnsureIdentityCreate(t *testing.T) {
	f := newFakeMailcow()
	p := testProvider(t, f)
	ctx := context.Background()

	id, err := p.EnsureIdentity(ctx, UserRef{Handle: "xinli", DisplayName: "Bevin"}, nil, nil)
	if err != nil {
		t.Fatalf("EnsureIdentity (create): %v", err)
	}
	if id.Address != "xinli@bevin.test" {
		t.Errorf("address = %q, want xinli@bevin.test", id.Address)
	}
	if id.Handle != "xinli" || id.SmtpUser != id.Address || id.ImapUser != id.Address {
		t.Errorf("identity wiring wrong: %+v", id)
	}
	if id.SmtpHost != "127.0.0.1" && !strings.Contains(id.SmtpHost, ":") {
		t.Errorf("SmtpHost should default to the base URL host: %q", id.SmtpHost)
	}
	if id.SmtpPort != 465 || id.ImapPort != 993 {
		t.Errorf("ports = %d/%d, want 465/993", id.SmtpPort, id.ImapPort)
	}
	if id.SmtpPass == "" || id.ImapPass != id.SmtpPass {
		t.Errorf("passwords missing or split: %q / %q", id.SmtpPass, id.ImapPass)
	}
	if len(f.adds) != 1 {
		t.Fatalf("add/mailbox calls = %d, want 1", len(f.adds))
	}
	add := f.adds[0]
	if add["local_part"] != "xinli" || add["domain"] != "bevin.test" {
		t.Errorf("add body local_part/domain = %v/%v", add["local_part"], add["domain"])
	}
	if add["password"] != add["password2"] || mustString(add["password"]) != id.SmtpPass {
		t.Error("add body password mismatch")
	}
	if add["quota"] != float64(1024) {
		t.Errorf("add body quota = %v, want 1024", add["quota"])
	}
	tags, _ := add["tags"].([]any)
	if len(tags) != 1 || tags[0] != "bevin" {
		t.Errorf("add body tags = %v, want [bevin]", tags)
	}

	// Second call with the stored copy: no provider write (no reset churn).
	stored := &Stored{Address: id.Address, SmtpPass: id.SmtpPass, ImapPass: id.ImapPass}
	id2, err := p.EnsureIdentity(ctx, UserRef{Handle: "xinli", DisplayName: "Bevin"}, stored, nil)
	if err != nil {
		t.Fatalf("EnsureIdentity (stored): %v", err)
	}
	if id2.SmtpPass != id.SmtpPass || len(f.resetAddrs) != 0 {
		t.Errorf("stored path must return the stored password without a reset: %+v, resets=%v", id2, f.resetAddrs)
	}
}

func TestEnsureIdentityReset(t *testing.T) {
	f := newFakeMailcow()
	f.boxes["xinli@bevin.test"] = &fakeBox{password: "old", name: "Bevin", quota: 1024, active: 1}
	p := testProvider(t, f)
	ctx := context.Background()

	// The mailbox exists on the provider side but bevin has no stored copy:
	// the password must be regenerated through edit/mailbox.
	id, err := p.EnsureIdentity(ctx, UserRef{Handle: "xinli"}, nil, nil)
	if err != nil {
		t.Fatalf("EnsureIdentity (reset): %v", err)
	}
	if len(f.resetAddrs) != 1 || f.resetAddrs[0] != "xinli@bevin.test" {
		t.Fatalf("reset calls = %v, want one for xinli@bevin.test", f.resetAddrs)
	}
	if f.boxes["xinli@bevin.test"].password != id.SmtpPass || id.SmtpPass == "old" {
		t.Errorf("reset did not land: store=%q id=%q", f.boxes["xinli@bevin.test"].password, id.SmtpPass)
	}
}

// TestEnsureIdentityCreateRace covers the check/create race: the box is
// absent from get/mailbox/all (the existence check says "create"), but
// add/mailbox answers object_exists because a concurrent pass created it
// between the check and the create. The provider must recover with a
// password reset, not fail.
func TestEnsureIdentityCreateRace(t *testing.T) {
	f := newFakeMailcow()
	// The race state: the box EXISTS (so edit/mailbox can reset it) but is
	// absent from the list (so the existence check says "create").
	f.boxes["ghost@bevin.test"] = &fakeBox{password: "racer", name: "Bevin"}
	f.hidden["ghost@bevin.test"] = true
	f.failAdd = true // force the add/mailbox object_exists answer
	p := testProvider(t, f)
	ctx := context.Background()

	id, err := p.EnsureIdentity(ctx, UserRef{Handle: "ghost"}, nil, nil)
	if err != nil {
		t.Fatalf("EnsureIdentity (create-race): %v", err)
	}
	if id.SmtpPass == "racer" || id.SmtpPass == "" {
		t.Errorf("race recovery must regenerate the password, got %q", id.SmtpPass)
	}
	if len(f.resetAddrs) != 1 || f.resetAddrs[0] != "ghost@bevin.test" {
		t.Errorf("recovery resets = %v, want one for ghost@bevin.test", f.resetAddrs)
	}
	if f.boxes["ghost@bevin.test"].password != id.SmtpPass {
		t.Error("the reset did not land on the provider side")
	}
}

func TestEnsureIdentityProviderError(t *testing.T) {
	f := newFakeMailcow()
	srv := f.serve(t)
	defer srv.Close()
	c := testCfg(srv.URL)
	c.APIKey = "wrong"
	p, _ := NewMailcow(c)
	if _, err := p.EnsureIdentity(context.Background(), UserRef{Handle: "xinli"}, nil, nil); err == nil {
		t.Fatal("EnsureIdentity with a rejected key must fail")
	}
}

// TestEnsureIdentitySnapshot covers the reconciler's per-pass snapshot:
// one ListMailboxes call replaces the per-user live existence checks —
// hit/reset/create paths all run on the set with zero additional list
// calls, and a nil snapshot still takes a live list (the one-shot path).
func TestEnsureIdentitySnapshot(t *testing.T) {
	f := newFakeMailcow()
	f.boxes["xinli@bevin.test"] = &fakeBox{password: "storedpw", name: "Bevin", quota: 1024, active: 1}
	f.boxes["other@bevin.test"] = &fakeBox{password: "someoneelse", name: "Other", quota: 1024, active: 1}
	p := testProvider(t, f)
	ctx := context.Background()

	snap, err := p.ListMailboxes(ctx)
	if err != nil {
		t.Fatalf("ListMailboxes: %v", err)
	}
	if !snap["xinli@bevin.test"] || !snap["other@bevin.test"] || len(snap) != 2 {
		t.Fatalf("snapshot = %v, want both addresses", snap)
	}
	if f.lists != 1 {
		t.Fatalf("ListMailboxes cost = %d list calls, want 1", f.lists)
	}

	// Snapshot hit + stored copy → stored returned, ZERO provider calls.
	stored := &Stored{Address: "xinli@bevin.test", SmtpPass: "storedpw", ImapPass: "storedpw"}
	id, err := p.EnsureIdentity(ctx, UserRef{Handle: "xinli"}, stored, snap)
	if err != nil {
		t.Fatalf("EnsureIdentity (snapshot hit, stored): %v", err)
	}
	if id.SmtpPass != "storedpw" {
		t.Errorf("stored path must return the stored password: %q", id.SmtpPass)
	}
	if f.lists != 1 || len(f.resetAddrs) != 0 || len(f.adds) != 0 {
		t.Errorf("snapshot hit must be call-free: lists=%d resets=%v adds=%v", f.lists, f.resetAddrs, f.adds)
	}

	// Snapshot hit + no stored copy → reset (one edit call, no list call).
	id2, err := p.EnsureIdentity(ctx, UserRef{Handle: "other"}, nil, snap)
	if err != nil {
		t.Fatalf("EnsureIdentity (snapshot hit, reset): %v", err)
	}
	if len(f.resetAddrs) != 1 || f.resetAddrs[0] != "other@bevin.test" || f.lists != 1 {
		t.Errorf("reset path = resets %v lists %d, want one reset and still one list", f.resetAddrs, f.lists)
	}
	if id2.SmtpPass == "someoneelse" || id2.SmtpPass == "" {
		t.Errorf("reset must regenerate the password: %q", id2.SmtpPass)
	}

	// Snapshot miss → create (one add call, no list call).
	id3, err := p.EnsureIdentity(ctx, UserRef{Handle: "newbie"}, nil, snap)
	if err != nil {
		t.Fatalf("EnsureIdentity (snapshot miss, create): %v", err)
	}
	if len(f.adds) != 1 || f.lists != 1 {
		t.Errorf("create path = adds %d lists %d, want one add and still one list", len(f.adds), f.lists)
	}
	if id3.Address != "newbie@bevin.test" {
		t.Errorf("address = %q", id3.Address)
	}

	// A nil snapshot still takes a live list (the one-shot path).
	if _, err := p.EnsureIdentity(ctx, UserRef{Handle: "xinli"}, stored, nil); err != nil {
		t.Fatalf("EnsureIdentity (nil snapshot): %v", err)
	}
	if f.lists != 2 {
		t.Errorf("nil snapshot must take a live list: lists=%d, want 2", f.lists)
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
	// Idempotent: a second revoke of the gone mailbox is a no-op.
	if err := p.Revoke(ctx, UserRef{Handle: "xinli"}); err != nil {
		t.Fatalf("Revoke (already gone): %v", err)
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
		{"", "xinli", "xinli"},
	}
	for _, c := range cases {
		if got := localPart(c.template, c.handle); got != c.want {
			t.Errorf("localPart(%q, %q) = %q, want %q", c.template, c.handle, got, c.want)
		}
	}
}
