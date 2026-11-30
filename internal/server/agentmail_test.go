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
	"time"

	"github.com/utopiafallen/bevin/internal/agentmail"
	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/store"
)

// fakeProviderMailcow is a minimal mailcow REST fake for the SERVER-level
// reconciler tests (the provider-level behavior — create/reset/race — is
// covered in internal/agentmail against a fuller fake).
type fakeProviderMailcow struct {
	mu      sync.Mutex
	key     string
	domain  string
	boxes   map[string]string // address -> password
	domains map[string]string // address -> domain (the mailbox can sit in ANY domain the key manages — a domain reconfiguration means new mailboxes in a new domain while the old ones persist)
	names   map[string]string // address -> registered display name
	adds    int
	lists   int
}

func newFakeProviderMailcow() *fakeProviderMailcow {
	return &fakeProviderMailcow{key: "k1", domain: "agentmail.test", boxes: map[string]string{}, domains: map[string]string{}, names: map[string]string{}}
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
				list = append(list, map[string]any{"username": addr, "domain": f.domains[addr], "name": f.names[addr]})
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
			dom := fmt.Sprintf("%v", body["domain"])
			addr := fmt.Sprintf("%v@%s", body["local_part"], dom)
			if _, exists := f.boxes[addr]; exists {
				f.mu.Unlock()
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"type":"danger","msg":"object_exists"}`)
				return
			}
			f.boxes[addr] = fmt.Sprintf("%v", body["password"])
			f.domains[addr] = dom
			f.names[addr] = fmt.Sprintf("%v", body["name"])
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
					if n, hasName := body.Attr["name"]; hasName && fmt.Sprintf("%v", n) != "" {
						f.names[addr] = fmt.Sprintf("%v", n)
					}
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
// port, so the plain-dial path runs). The session start/end times let
// the send-gate tests assert on overlap and spacing.
type fakeSendSMTP struct {
	mu         sync.Mutex
	host       string
	port       int
	data       string
	sessions   int
	starts     []time.Time // per completed session, parallel to the count
	ends       []time.Time // per completed session
	refusals   int         // RCPT refusals issued (a relay failure mid-session)
	refuseRcpt bool        // RCPT TO: gets 550 (a relay failure mid-session)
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
	start := time.Now()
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
			s.mu.Lock()
			refuse := s.refuseRcpt
			if refuse {
				s.refusals++
			}
			s.mu.Unlock()
			if refuse {
				fmt.Fprintln(c, "550 5.7.1 relay disabled for this recipient")
				continue
			}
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
			s.starts = append(s.starts, start)
			s.ends = append(s.ends, time.Now())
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

// ---- the send gate (one email at a time, repeat throttling) ----
//
// The shared resource is the domain's sending reputation, not any single
// mailbox — these tests pin the gate's guarantees against a real SMTP
// socket (the fake records each session's start/end times).

func gateTestConfig(t *testing.T, apiURL string, smtp *fakeSendSMTP, interval, cooldown, cap, window int) config.AgentMail {
	t.Helper()
	am := sendTestConfig(t, apiURL, smtp)
	am.SendIntervalSeconds = interval
	am.RecipientCooldownSeconds = cooldown
	am.SendCapPerWindow = cap
	am.SendWindowSeconds = window
	return am
}

// seedSendIdentity pre-provisions the user's agent mailbox in the store
// so the gate tests exercise the send path only (on-demand provisioning
// is covered by TestAgentMailSend). The SMTP host/port/user come from
// the config (SmtpHostFor/SmtpPortFor); the fake accepts any AUTH PLAIN
// credentials.
func seedSendIdentity(t *testing.T, srv *store.ServerStore) {
	t.Helper()
	if err := srv.PutAgentMailIdentity(&store.AgentMailIdentity{
		Handle: "dave", Address: "dave@agentmail.test", DisplayName: "Dave",
		SmtpPass: "pw", ImapPass: "pw",
	}); err != nil {
		t.Fatalf("seed identity: %v", err)
	}
}

// TestSendGateOneAtATime — two parallel sends (the shape of parallel
// conversations and of a 10-tool-call assistant message): exactly ONE
// SMTP session is in flight at a time — the sessions never overlap.
func TestSendGateOneAtATime(t *testing.T) {
	f := newFakeProviderMailcow()
	api := f.serve(t)
	defer api.Close()
	smtp := startFakeSendSMTP(t)
	a, srvStore := testAppWithAgentMail(t, gateTestConfig(t, api.URL, smtp, 0, 0, 0, 600))
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	seedSendIdentity(t, srvStore)
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = a.sendAgentMail(context.Background(), "dave", fmt.Sprintf("conv%02d", i), fmt.Sprintf("r%d@example.com", i), "s", "b")
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("send %d: %v", i, err)
		}
	}
	smtp.mu.Lock()
	defer smtp.mu.Unlock()
	if smtp.sessions != 2 || len(smtp.starts) != 2 {
		t.Fatalf("the fake SMTP saw %d sessions (want 2)", smtp.sessions)
	}
	i, j := 0, 1
	if smtp.starts[1].Before(smtp.starts[0]) {
		i, j = 1, 0
	}
	if smtp.starts[j].Before(smtp.ends[i]) {
		t.Errorf("the SMTP sessions overlap (%v .. %v) over (%v .. %v) — more than one email was in flight", smtp.starts[i], smtp.ends[i], smtp.starts[j], smtp.ends[j])
	}
}

// TestSendGateSpacing — the domain-wide minimum space: with a 2s
// interval, the second send's session starts no earlier than 2s after
// the first completed.
func TestSendGateSpacing(t *testing.T) {
	f := newFakeProviderMailcow()
	api := f.serve(t)
	defer api.Close()
	smtp := startFakeSendSMTP(t)
	a, srvStore := testAppWithAgentMail(t, gateTestConfig(t, api.URL, smtp, 2, 0, 0, 600))
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	seedSendIdentity(t, srvStore)
	t0 := time.Now()
	if _, err := a.sendAgentMail(context.Background(), "dave", "convA", "r1@example.com", "s", "b"); err != nil {
		t.Fatalf("first send: %v", err)
	}
	if _, err := a.sendAgentMail(context.Background(), "dave", "convB", "r2@example.com", "s", "b"); err != nil {
		t.Fatalf("second send: %v", err)
	}
	if d := time.Since(t0); d < 2*time.Second {
		t.Errorf("two sends completed in %v — the 2s domain spacing was not enforced", d)
	}
	smtp.mu.Lock()
	defer smtp.mu.Unlock()
	if smtp.sessions != 2 {
		t.Fatalf("the fake SMTP saw %d sessions (want 2)", smtp.sessions)
	}
	if d := smtp.starts[1].Sub(smtp.ends[0]); d < 2*time.Second {
		t.Errorf("the second session started only %v after the first completed (want >= 2s)", d)
	}
}

// TestSendGateRecipientCooldown — a repeat send to the same recipient
// within the cooldown is throttled (a structured result, no SMTP); the
// cooldown is per-recipient (case-insensitive) and does not block other
// recipients.
func TestSendGateRecipientCooldown(t *testing.T) {
	f := newFakeProviderMailcow()
	api := f.serve(t)
	defer api.Close()
	smtp := startFakeSendSMTP(t)
	a, srvStore := testAppWithAgentMail(t, gateTestConfig(t, api.URL, smtp, 0, 60, 0, 600))
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	seedSendIdentity(t, srvStore)
	if _, err := a.sendAgentMail(context.Background(), "dave", "convA", "bob@example.com", "s", "b"); err != nil {
		t.Fatalf("first send to bob: %v", err)
	}
	if _, err := a.sendAgentMail(context.Background(), "dave", "convB", "bob@example.com", "again", "b"); err == nil || !strings.Contains(err.Error(), "already received") {
		t.Errorf("the repeat send to bob must be throttled with the cooldown message, got: %v", err)
	}
	// The recipient key is case-insensitive (the address part always is).
	if _, err := a.sendAgentMail(context.Background(), "dave", "convC", "Bob@Example.com", "once more", "b"); err == nil || !strings.Contains(err.Error(), "already received") {
		t.Errorf("the mixed-case repeat must hit the same cooldown, got: %v", err)
	}
	// A different recipient is unaffected.
	if _, err := a.sendAgentMail(context.Background(), "dave", "convD", "carol@example.com", "s", "b"); err != nil {
		t.Errorf("the send to carol must not be affected by bob's cooldown: %v", err)
	}
	smtp.mu.Lock()
	sessions := smtp.sessions
	smtp.mu.Unlock()
	if sessions != 2 {
		t.Errorf("the fake SMTP saw %d sessions, want 2 (bob x1, carol x1)", sessions)
	}
}

// TestSendGateConversationBudget — the per-conversation sliding-window
// cap: a conversation gets a budget and a structured "stop and report"
// result when it exhausts it; other conversations are unaffected.
func TestSendGateConversationBudget(t *testing.T) {
	f := newFakeProviderMailcow()
	api := f.serve(t)
	defer api.Close()
	smtp := startFakeSendSMTP(t)
	a, srvStore := testAppWithAgentMail(t, gateTestConfig(t, api.URL, smtp, 0, 0, 2, 600))
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	seedSendIdentity(t, srvStore)
	for i, conv := range []string{"convA", "convA"} {
		if _, err := a.sendAgentMail(context.Background(), "dave", conv, fmt.Sprintf("r%d@example.com", i), "s", "b"); err != nil {
			t.Fatalf("send %d to convA: %v", i, err)
		}
	}
	if _, err := a.sendAgentMail(context.Background(), "dave", "convA", "r9@example.com", "over budget", "b"); err == nil || !strings.Contains(err.Error(), "send budget") {
		t.Errorf("the third send from convA must hit the budget, got: %v", err)
	}
	if _, err := a.sendAgentMail(context.Background(), "dave", "convB", "r10@example.com", "s", "b"); err != nil {
		t.Errorf("a different conversation must have its own budget: %v", err)
	}
	smtp.mu.Lock()
	sessions := smtp.sessions
	smtp.mu.Unlock()
	if sessions != 3 {
		t.Errorf("the fake SMTP saw %d sessions, want 3 (convA x2, convB x1)", sessions)
	}
}

// TestSendGateFailuresConsumeNothing — a FAILED send (the relay refuses)
// advances no gate state: the same conversation and recipient can retry
// once the relay is healthy, and the one successful send consumes the
// (cap-of-1) budget.
func TestSendGateFailuresConsumeNothing(t *testing.T) {
	f := newFakeProviderMailcow()
	api := f.serve(t)
	defer api.Close()
	smtp := startFakeSendSMTP(t)
	a, srvStore := testAppWithAgentMail(t, gateTestConfig(t, api.URL, smtp, 0, 0, 1, 600))
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	seedSendIdentity(t, srvStore)
	smtp.mu.Lock()
	smtp.refuseRcpt = true
	smtp.mu.Unlock()
	if _, err := a.sendAgentMail(context.Background(), "dave", "convA", "bob@example.com", "s", "b"); err == nil {
		t.Fatal("the refused send must fail")
	}
	smtp.mu.Lock()
	smtp.refuseRcpt = false
	smtp.mu.Unlock()
	// The retry succeeds: the failure consumed neither the budget nor the
	// cooldown.
	if _, err := a.sendAgentMail(context.Background(), "dave", "convA", "bob@example.com", "retry", "b"); err != nil {
		t.Fatalf("the retry after a relay failure must succeed (failures consume nothing): %v", err)
	}
	// And the one success now IS the budget.
	if _, err := a.sendAgentMail(context.Background(), "dave", "convA", "carol@example.com", "over", "b"); err == nil || !strings.Contains(err.Error(), "send budget") {
		t.Errorf("the third send must hit the (cap-1) budget, got: %v", err)
	}
	smtp.mu.Lock()
	sessions, refusals := smtp.sessions, smtp.refusals
	smtp.mu.Unlock()
	// The refused attempt reached the relay (one RCPT refusal) but never
	// delivered (no DATA); only the retry completed a session.
	if refusals != 1 || sessions != 1 {
		t.Errorf("the fake SMTP saw %d refusals and %d completed sessions, want 1 refusal + 1 session", refusals, sessions)
	}
}

// ---- same-name users: the address and the tracking carry the identity ----
//
// User decision 2026-11-29: the sender's display name does NOT get
// disambiguated (two same-named agents both sign "John Smith's bevin") —
// the concern was the uniqueness of the MAILBOX ADDRESS and of the
// server's user→email tracking. Both are structural: the handle is the
// local part, so the address is unique by construction, and the identity
// rows are keyed by handle. This test pins that contract.

func TestAgentMailSameNameDistinctMailboxes(t *testing.T) {
	f := newFakeProviderMailcow()
	api := f.serve(t)
	defer api.Close()
	smtp := startFakeSendSMTP(t)
	a, srvStore := testAppWithAgentMail(t, sendTestConfig(t, api.URL, smtp))
	if _, err := srvStore.CreateUser("john1", "John Smith", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := srvStore.CreateUser("john2", "John Smith", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := srvStore.CreateUser("jane", "Jane Doe", "user"); err != nil {
		t.Fatal(err)
	}
	a.reconcileAgentMail()
	f.mu.Lock()
	boxes := map[string]bool{}
	for addr := range f.boxes {
		boxes[addr] = true
	}
	regName1, regName2 := f.names["john1@agentmail.test"], f.names["john2@agentmail.test"]
	f.mu.Unlock()
	// Distinct ADDRESSES for the same-named users (the handle is the
	// local part) — and the registered mailbox names stay plain.
	if !boxes["john1@agentmail.test"] || !boxes["john2@agentmail.test"] || !boxes["jane@agentmail.test"] {
		t.Errorf("each user must get their own distinct address: %v", boxes)
	}
	if regName1 != "John Smith" || regName2 != "John Smith" {
		t.Errorf("the registered mailbox names must stay plain (no disambiguation): %q / %q", regName1, regName2)
	}
	// The server tracks each user's email by handle: distinct rows,
	// distinct addresses.
	id1, err := srvStore.GetAgentMailIdentity("john1")
	if err != nil || id1 == nil {
		t.Fatalf("john1's tracked identity: %+v, %v", id1, err)
	}
	id2, err := srvStore.GetAgentMailIdentity("john2")
	if err != nil || id2 == nil {
		t.Fatalf("john2's tracked identity: %+v, %v", id2, err)
	}
	if id1.Address != "john1@agentmail.test" || id2.Address != "john2@agentmail.test" || id1.Address == id2.Address {
		t.Errorf("the tracked rows must map each handle to its own address: %q vs %q", id1.Address, id2.Address)
	}
	// The sender's display name stays plain (no disambiguation) — the
	// two John Smiths are told apart by the address, which is what the
	// recipient's client and bevin's tracking key on.
	if _, err := a.sendAgentMail(context.Background(), "john1", "convA", "r1@example.com", "s", "b"); err != nil {
		t.Fatalf("john1 send: %v", err)
	}
	smtp.mu.Lock()
	data := smtp.data
	smtp.mu.Unlock()
	if !strings.Contains(data, `From: "John Smith's bevin" <john1@agentmail.test>`) {
		t.Errorf("john1's From must be the plain display name:\n%s", data)
	}
	if _, err := a.sendAgentMail(context.Background(), "john2", "convB", "r2@example.com", "s", "b"); err != nil {
		t.Fatalf("john2 send: %v", err)
	}
	smtp.mu.Lock()
	data = smtp.data
	smtp.mu.Unlock()
	if !strings.Contains(data, `From: "John Smith's bevin" <john2@agentmail.test>`) {
		t.Errorf("john2's From must be the plain display name (distinguished by address):\n%s", data)
	}
}

// TestAgentMailDomainReconfiguration — the admin reconfigures the
// [agent_mail] domain: the next reconciler pass re-provisions EVERY
// user into the new domain (the stored hint is keyed to the old
// address, so no user is no-churn): a new mailbox with fresh
// generated credentials per user, the identity row upserted with
// created_at and last_mail_at PRESERVED. The old-domain mailboxes are
// ORPHANED — left in place, never deleted (Revoke is the user-deletion
// path). Flipping the domain back re-ADOPTS the orphans via the reset
// path (the mailbox exists on the provider, bevin's hint doesn't match
// — the password is regenerated in the SAME mailbox, no new add).
func TestAgentMailDomainReconfiguration(t *testing.T) {
	f := newFakeProviderMailcow()
	api := f.serve(t)
	defer api.Close()
	smtp := startFakeSendSMTP(t)
	a, srvStore := testAppWithAgentMail(t, sendTestConfig(t, api.URL, smtp))
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	a.reconcileAgentMail()
	id1, err := srvStore.GetAgentMailIdentity("dave")
	if err != nil || id1 == nil || id1.Address != "dave@agentmail.test" {
		t.Fatalf("initial provisioning: %+v, %v", id1, err)
	}
	// Simulate a send having gone out (last_mail_at must survive the
	// migration).
	id1.LastMailAt = "2026-11-29T00:00:00Z"
	if err := srvStore.PutAgentMailIdentity(id1); err != nil {
		t.Fatal(err)
	}

	// The admin reconfigures the domain (a save updates the live cfg).
	a.cfg.AgentMail.Domain = "agentmail2.test"
	a.reconcileAgentMail()

	f.mu.Lock()
	boxes, adds := len(f.boxes), f.adds
	oldPass, newPass := f.boxes["dave@agentmail.test"], f.boxes["dave@agentmail2.test"]
	f.mu.Unlock()
	id2, err := srvStore.GetAgentMailIdentity("dave")
	if err != nil || id2 == nil {
		t.Fatalf("identity after the domain change: %+v, %v", id2, err)
	}
	if id2.Address != "dave@agentmail2.test" {
		t.Errorf("the tracked address must follow the new domain: %q", id2.Address)
	}
	if id2.CreatedAt != id1.CreatedAt {
		t.Errorf("created_at must survive the migration: %q -> %q", id1.CreatedAt, id2.CreatedAt)
	}
	if id2.LastMailAt != id1.LastMailAt {
		t.Errorf("last_mail_at must survive the migration: %q -> %q", id1.LastMailAt, id2.LastMailAt)
	}
	if id2.SmtpPass != newPass || id2.SmtpPass == "" {
		t.Errorf("the stored credential must match the NEW provider-side mailbox")
	}
	if newPass == oldPass {
		t.Error("the migrated mailbox must have FRESH generated credentials (the old ones are for the old domain)")
	}
	if boxes != 2 || adds != 2 {
		t.Errorf("the pass must create the new mailbox and LEAVE the old one orphaned (boxes=%d adds=%d, want 2/2 — no delete)", boxes, adds)
	}

	// Flipping the domain back re-adopts the orphan (reset, not create).
	a.cfg.AgentMail.Domain = "agentmail.test"
	a.reconcileAgentMail()
	f.mu.Lock()
	adds2, rePass := f.adds, f.boxes["dave@agentmail.test"]
	f.mu.Unlock()
	id3, err := srvStore.GetAgentMailIdentity("dave")
	if err != nil || id3 == nil {
		t.Fatalf("identity after the rollback: %+v, %v", id3, err)
	}
	if adds2 != adds {
		t.Errorf("the rollback must re-adopt the existing mailbox via reset (adds=%d -> %d, want no new add)", adds, adds2)
	}
	if id3.Address != "dave@agentmail.test" || id3.SmtpPass != rePass {
		t.Errorf("the rollback must track the re-adopted mailbox + its regenerated credential (address=%q)", id3.Address)
	}
	if id3.SmtpPass == oldPass {
		t.Error("the re-adoption must regenerate the credential (bevin's copy of the orphan's password was for the intermediate state)")
	}
}
