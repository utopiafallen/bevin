package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/agentmail"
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
		t.Errorf("test (bad key): code = %d", w.Code)
	}
}

// ---- the send path (stage 2) ----

// fakeSendSMTP is a minimal SMTP fake for the server-level send tests:
// AUTH PLAIN (net/smtp sends the credentials on the same line), MAIL/
// RCPT, DATA capture, QUIT. Plain — no TLS (the tests use a non-465
// port, so the plain-dial path runs).
type fakeSendSMTP struct {
	mu       sync.Mutex
	host     string
	port     int
	data     string
	sessions int
}

func startFakeSendSMTP(t *testing.T) *fakeSendSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port := 0
	fmt.Sscanf(portStr, "%d", &port)
	s := &fakeSendSMTP{host: host, port: port}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serveConn(conn)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return s
}

func (s *fakeSendSMTP) serveConn(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	fmt.Fprintln(c, "220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimSpace(line)
		ucmd := strings.ToUpper(cmd)
		switch {
		case strings.HasPrefix(ucmd, "EHLO"), strings.HasPrefix(ucmd, "HELO"):
			fmt.Fprint(c, "250-fake\r\n250-AUTH PLAIN\r\n250 OK\r\n")
		case strings.HasPrefix(ucmd, "AUTH PLAIN"):
			fmt.Fprintln(c, "235 2.7.0 Authentication successful")
		case strings.HasPrefix(ucmd, "MAIL FROM:"):
			fmt.Fprintln(c, "250 2.1.0 OK")
		case strings.HasPrefix(ucmd, "RCPT TO:"):
			fmt.Fprintln(c, "250 2.1.5 OK")
		case ucmd == "DATA":
			fmt.Fprintln(c, "354 End data with <CR><LF>.<CR><LF>")
			var msg strings.Builder
			for {
				mline, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if mline == ".\r\n" || mline == ".\n" {
					break
				}
				msg.WriteString(mline)
			}
			s.mu.Lock()
			s.data = msg.String()
			s.sessions++
			s.mu.Unlock()
			fmt.Fprintln(c, "250 2.0.0 Accepted")
		case ucmd == "QUIT":
			fmt.Fprintln(c, "221 Bye")
			return
		default:
			fmt.Fprintln(c, "250 OK")
		}
	}
}

func sendTestConfig(t *testing.T, apiURL string, smtp *fakeSendSMTP) config.AgentMail {
	t.Helper()
	return config.AgentMail{
		Enabled: true, Provider: "mailcow", BaseURL: apiURL, APIKey: "k1",
		Domain: "agentmail.test", LocalPartTemplate: "{handle}",
		ImapPort: 993, SmtpPort: smtp.port, SmtpHost: smtp.host,
		PollIntervalSeconds: 120, MailboxQuotaMiB: 1024,
	}
}

// TestAgentMailSend — the send path end to end: a user with NO mailbox
// yet (the reconciler has not run) sends — the 1-element Reconcile
// provisions on demand, the message goes out over SMTP with the stamped
// headers, and the store row is saved with LastMailAt. A second send
// rides the stored identity with ZERO provider calls.
func TestAgentMailSend(t *testing.T) {
	f := newFakeProviderMailcow()
	api := f.serve(t)
	defer api.Close()
	smtp := startFakeSendSMTP(t)
	a, srvStore := testAppWithAgentMail(t, sendTestConfig(t, api.URL, smtp))
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	conv := "0123456789abcdef01234567"
	from, err := a.sendAgentMail(context.Background(), "dave", conv, "ext@example.com", "First note", "Hello **there**")
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if from != "dave@agentmail.test" {
		t.Errorf("from = %q, want dave@agentmail.test", from)
	}
	smtp.mu.Lock()
	data := smtp.data
	sessions := smtp.sessions
	smtp.mu.Unlock()
	if sessions != 1 {
		t.Fatalf("the fake SMTP received %d messages, want 1", sessions)
	}
	// The send identity: "<display>'s bevin" from the agent mailbox,
	// replies to the agent itself.
	if !strings.Contains(data, `From: "Dave's bevin" <dave@agentmail.test>`) {
		t.Errorf("From header missing/wrong in:\n%s", data)
	}
	if !strings.Contains(data, "Reply-To: <dave@agentmail.test>") {
		t.Errorf("Reply-To missing (the reply goes to the agent):%s", data)
	}
	// The Message-ID stamps the conversation (stage 3's routing source).
	i := strings.Index(data, "Message-ID: ")
	if i < 0 {
		t.Fatalf("Message-ID missing in:\n%s", data)
	}
	mid := data[i+len("Message-ID: "):]
	if j := strings.IndexAny(mid, "\r\n"); j >= 0 {
		mid = mid[:j]
	}
	if got, ok := agentmail.ConvIDFromMessage(mid); !ok || got != conv {
		t.Errorf("Message-ID %q does not parse back to the conversation (got %q, %v)", mid, got, ok)
	}
	if !strings.Contains(data, agentmail.ConvCommentPrefix+conv) {
		t.Error("the HTML part must carry the conversation comment fallback")
	}
	if !strings.Contains(data, "<strong>there</strong>") {
		t.Error("the HTML part must carry the rendered markdown")
	}
	// On-demand provisioning: the first send created the mailbox (and
	// cost exactly one provider list call).
	f.mu.Lock()
	boxes, lists := len(f.boxes), f.lists
	f.mu.Unlock()
	if boxes != 1 || lists != 1 {
		t.Errorf("on-demand provisioning made boxes=%d lists=%d, want 1/1", boxes, lists)
	}
	// The store row: credentials + the send recorded.
	id, err := srvStore.GetAgentMailIdentity("dave")
	if err != nil {
		t.Fatal(err)
	}
	if id == nil || id.SmtpPass == "" {
		t.Fatalf("no stored identity after the send: %+v", id)
	}
	if id.LastMailAt == "" {
		t.Error("LastMailAt must be set after a send")
	}

	// Second send: the stored identity is used — ZERO provider calls.
	if _, err := a.sendAgentMail(context.Background(), "dave", conv, "ext@example.com", "Again", "body"); err != nil {
		t.Fatalf("second send: %v", err)
	}
	f.mu.Lock()
	boxes2, lists2 := len(f.boxes), f.lists
	f.mu.Unlock()
	smtp.mu.Lock()
	sessions2 := smtp.sessions
	smtp.mu.Unlock()
	if boxes2 != 1 || lists2 != 1 {
		t.Errorf("the second send churned the provider (boxes=%d lists=%d, want 1/1)", boxes2, lists2)
	}
	if sessions2 != 2 {
		t.Errorf("the fake SMTP received %d messages total, want 2", sessions2)
	}
}

// TestAgentMailSendAdminRejected — the admin is not a user: the send path
// rejects the admin account (no mailbox exists for it, none may be
// created).
func TestAgentMailSendAdminRejected(t *testing.T) {
	f := newFakeProviderMailcow()
	api := f.serve(t)
	defer api.Close()
	smtp := startFakeSendSMTP(t)
	a, srvStore := testAppWithAgentMail(t, sendTestConfig(t, api.URL, smtp))
	conv := "0123456789abcdef01234567"
	_, err := a.sendAgentMail(context.Background(), "admin", conv, "ext@example.com", "s", "b")
	if err == nil || !strings.Contains(err.Error(), "admin") {
		t.Fatalf("the admin send must be rejected naming the admin-account rule, got: %v", err)
	}
	f.mu.Lock()
	boxes, lists := len(f.boxes), f.lists
	f.mu.Unlock()
	smtp.mu.Lock()
	sessions := smtp.sessions
	smtp.mu.Unlock()
	if boxes != 0 || lists != 0 || sessions != 0 {
		t.Errorf("the admin rejection must touch neither provider nor SMTP (boxes=%d lists=%d sessions=%d)", boxes, lists, sessions)
	}
	if id, _ := srvStore.GetAgentMailIdentity("admin"); id != nil {
		t.Errorf("the admin must not get an identity row: %+v", id)
	}
}

// TestAgentMailSendNotConfigured — a disabled section: the send path
// reports it and dials nothing.
func TestAgentMailSendNotConfigured(t *testing.T) {
	f := newFakeProviderMailcow()
	api := f.serve(t)
	defer api.Close()
	smtp := startFakeSendSMTP(t)
	am := sendTestConfig(t, api.URL, smtp)
	am.Enabled = false
	a, _ := testAppWithAgentMail(t, am)
	if _, err := a.sendAgentMail(context.Background(), "admin", "conv", "x@example.com", "s", "b"); err == nil {
		t.Fatal("a send with the section disabled must fail")
	}
	f.mu.Lock()
	boxes, lists := len(f.boxes), f.lists
	f.mu.Unlock()
	smtp.mu.Lock()
	sessions := smtp.sessions
	smtp.mu.Unlock()
	if boxes != 0 || lists != 0 || sessions != 0 {
		t.Errorf("a disabled section must touch neither provider nor SMTP (boxes=%d lists=%d sessions=%d)", boxes, lists, sessions)
	}
}
