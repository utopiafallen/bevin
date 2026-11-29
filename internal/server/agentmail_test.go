package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/store"
)

// fakeProviderMailcow is a minimal mailcow REST fake for the SERVER-level
// reconciler tests (the provider-level behavior — create/reset/race — is
// covered in internal/agentmail against a fuller fake).
type fakeProviderMailcow struct {
	mu     sync.Mutex
	key    string
	domain string
	boxes  map[string]string // address -> password
	adds   int
	lists  int
}

func newFakeProviderMailcow() *fakeProviderMailcow {
	return &fakeProviderMailcow{key: "k1", domain: "agentmail.test", boxes: map[string]string{}}
}

func (f *fakeProviderMailcow) serve(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != f.key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/get/mailbox/all":
			f.mu.Lock()
			f.lists++
			list := make([]map[string]any, 0, len(f.boxes))
			for addr, pass := range f.boxes {
				_ = pass
				list = append(list, map[string]any{"username": addr, "domain": f.domain})
			}
			f.mu.Unlock()
			if len(list) == 0 {
				fmt.Fprint(w, `{}`)
				return
			}
			json.NewEncoder(w).Encode(list)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/get/domain/"):
			if strings.TrimPrefix(r.URL.Path, "/api/v1/get/domain/") == f.domain {
				fmt.Fprintf(w, `{"address":%q,"status":1}`, f.domain)
			} else {
				fmt.Fprint(w, `{}`)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/add/mailbox":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			addr := fmt.Sprintf("%v@%s", body["local_part"], f.domain)
			if _, exists := f.boxes[addr]; exists {
				f.mu.Unlock()
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"type":"danger","msg":"object_exists"}`)
				return
			}
			f.boxes[addr] = fmt.Sprintf("%v", body["password"])
			f.adds++
			f.mu.Unlock()
			fmt.Fprint(w, `{"type":"success"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/edit/mailbox":
			var body struct {
				Items []string       `json:"items"`
				Attr  map[string]any `json:"attr"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			ok := false
			for _, addr := range body.Items {
				if _, exists := f.boxes[addr]; exists {
					f.boxes[addr] = fmt.Sprintf("%v", body.Attr["password"])
					ok = true
				}
			}
			f.mu.Unlock()
			if !ok {
				fmt.Fprint(w, `{"type":"danger","msg":"object_not_found"}`)
				return
			}
			fmt.Fprint(w, `{"type":"success"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"type":"danger","msg":"unknown"}`)
		}
	}))
}

func testAppWithAgentMail(t *testing.T, am config.AgentMail) (*App, *store.ServerStore) {
	t.Helper()
	a, srv := testApp(t, config.Email{})
	a.cfg.AgentMail = am
	return a, srv
}

func TestAgentMailReconcile(t *testing.T) {
	f := newFakeProviderMailcow()
	srv := f.serve(t)
	defer srv.Close()
	am := config.AgentMail{
		Enabled: true, Provider: "mailcow", BaseURL: srv.URL, APIKey: "k1",
		Domain: "agentmail.test", LocalPartTemplate: "{handle}",
		ImapPort: 993, SmtpPort: 465, PollIntervalSeconds: 120, MailboxQuotaMiB: 1024,
	}
	a, srvStore := testAppWithAgentMail(t, am)
	if _, err := srvStore.CreateUser("alice", "Alice", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := srvStore.CreateUser("bob", "Bob", "user"); err != nil {
		t.Fatal(err)
	}

	a.reconcileAgentMail()

	// The pass costs exactly ONE provider list call (the pass snapshot) —
	// not one per user.
	f.mu.Lock()
	listsPass1 := f.lists
	f.mu.Unlock()
	if listsPass1 != 1 {
		t.Fatalf("first pass made %d list calls, want exactly 1 (the snapshot, not one per user)", listsPass1)
	}

	// Every user gets a mailbox — EXCEPT the admin: the admin is not a
	// user, and per-user functionality does not extend to it. testApp
	// creates "admin", plus alice + bob here.
	f.mu.Lock()
	boxes := len(f.boxes)
	f.mu.Unlock()
	if boxes != 2 {
		t.Fatalf("fake provider has %d mailboxes, want 2 (alice + bob — no admin)", boxes)
	}
	if adm, err := srvStore.GetAgentMailIdentity("admin"); err != nil {
		t.Fatal(err)
	} else if adm != nil {
		t.Fatalf("the admin must not get an agent mailbox: %+v", adm)
	}
	id, err := srvStore.GetAgentMailIdentity("alice")
	if err != nil {
		t.Fatal(err)
	}
	if id == nil {
		t.Fatal("no identity row for alice")
	}
	if id.Address != "alice@agentmail.test" {
		t.Errorf("address = %q", id.Address)
	}
	f.mu.Lock()
	match := f.boxes[id.Address] == id.SmtpPass
	f.mu.Unlock()
	if !match {
		t.Error("the store's password does not match the provider's")
	}

	// A second pass is a no-op (stored credentials win — no provider write),
	// and costs exactly one more list call (the fresh snapshot).
	f.mu.Lock()
	addsBefore := f.adds
	f.mu.Unlock()
	a.reconcileAgentMail()
	f.mu.Lock()
	addsAfter := f.adds
	listsPass2 := f.lists
	f.mu.Unlock()
	if addsAfter != addsBefore {
		t.Errorf("second pass created mailboxes (adds %d -> %d)", addsBefore, addsAfter)
	}
	if listsPass2 != 2 {
		t.Errorf("two passes made %d list calls, want 2 (one per pass)", listsPass2)
	}
}

func TestAgentMailReconcileNotConfigured(t *testing.T) {
	f := newFakeProviderMailcow()
	srv := f.serve(t)
	defer srv.Close()
	am := config.AgentMail{Provider: "mailcow", BaseURL: srv.URL, APIKey: "k1", Domain: "agentmail.test"} // Enabled=false
	a, _ := testAppWithAgentMail(t, am)
	a.reconcileAgentMail()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.boxes) != 0 || f.lists != 0 {
		t.Errorf("an unconfigured section must not touch the provider (boxes=%d lists=%d)", len(f.boxes), f.lists)
	}
}

func TestAgentMailAdminEndpoints(t *testing.T) {
	f := newFakeProviderMailcow()
	srv := f.serve(t)
	defer srv.Close()
	am := config.AgentMail{
		Enabled: true, Provider: "mailcow", BaseURL: srv.URL, APIKey: "k1",
		Domain: "agentmail.test", LocalPartTemplate: "{handle}",
		ImapPort: 993, SmtpPort: 465, PollIntervalSeconds: 120, MailboxQuotaMiB: 1024,
	}
	a, srvStore := testAppWithAgentMail(t, am)
	if _, err := srvStore.CreateUser("carol", "Carol", "user"); err != nil {
		t.Fatal(err)
	}
	a.reconcileAgentMail()

	// Status: the identity is listed, no password leaks.
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequest(http.MethodGet, "/admin/api/agent-mail", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status: code = %d body=%s", w.Code, w.Body.String())
	}
	var st map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	if st["configured"] != true {
		t.Errorf("configured = %v", st["configured"])
	}
	ids, _ := st["identities"].([]any)
	if len(ids) != 1 { // carol only — the admin is not a user, gets no mailbox
		t.Fatalf("identities = %v", st["identities"])
	}
	// No secret may appear in the response (has_password is fine — it is a
	// flag; the VALUE must not leak).
	if storedCarol, err := srvStore.GetAgentMailIdentity("carol"); err == nil && storedCarol != nil &&
		storedCarol.SmtpPass != "" && strings.Contains(w.Body.String(), storedCarol.SmtpPass) {
		t.Error("the status response leaked a mailbox password")
	}

	// Reveal: the admin gets the one-time credential.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequest(http.MethodPost, "/admin/api/agent-mail/reveal", map[string]string{"handle": "carol"}))
	if w.Code != http.StatusOK {
		t.Fatalf("reveal: code = %d body=%s", w.Code, w.Body.String())
	}
	var rv map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &rv)
	if rv["address"] != "carol@agentmail.test" || rv["password"] == "" {
		t.Errorf("reveal = %v", rv)
	}
	stored, _ := srvStore.GetAgentMailIdentity("carol")
	if stored != nil && rv["password"] != stored.SmtpPass {
		t.Error("reveal did not match the stored password")
	}

	// Reveal an unknown handle → 404.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequest(http.MethodPost, "/admin/api/agent-mail/reveal", map[string]string{"handle": "nobody"}))
	if w.Code != http.StatusNotFound {
		t.Errorf("reveal unknown: code = %d", w.Code)
	}

	// Test connection: a good draft passes, a bad key fails.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequest(http.MethodPost, "/admin/api/agent-mail/test", am))
	if w.Code != http.StatusOK {
		t.Errorf("test (good): code = %d body=%s", w.Code, w.Body.String())
	}
	bad := am
	bad.APIKey = "wrong"
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequest(http.MethodPost, "/admin/api/agent-mail/test", bad))
	if w.Code != http.StatusBadGateway {
		t.Errorf("test (bad key): code = %d body=%s", w.Code, w.Body.String())
	}
}
