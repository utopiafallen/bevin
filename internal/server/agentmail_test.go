package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/agent"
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
	boxes   map[string]string   // address -> password
	domains map[string]string   // address -> domain (the mailbox can sit in ANY domain the key manages — a domain reconfiguration means new mailboxes in a new domain while the old ones persist)
	names   map[string]string   // address -> registered display name
	tags    map[string][]string // address -> tags_mailbox rows (the ownership mark)
	adds    int
	lists   int
}

func newFakeProviderMailcow() *fakeProviderMailcow {
	return &fakeProviderMailcow{key: "k1", domain: "agentmail.test", boxes: map[string]string{}, domains: map[string]string{}, names: map[string]string{}, tags: map[string][]string{}}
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
				entry := map[string]any{"username": addr, "domain": f.domains[addr], "name": f.names[addr]}
				if tg := f.tags[addr]; len(tg) > 0 {
					tags := make([]any, len(tg))
					for i, s := range tg {
						tags[i] = s
					}
					entry["tags"] = tags
				}
				list = append(list, entry)
			}
			f.mu.Unlock()
			if len(list) == 0 {
				fmt.Fprint(w, `{}`)
				return
			}
			json.NewEncoder(w).Encode(list)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/get/mailbox/"):
			// The single-mailbox endpoint (the create-race tags read):
			// the FULL address is the route argument.
			addr := strings.TrimPrefix(r.URL.Path, "/api/v1/get/mailbox/")
			f.mu.Lock()
			if _, exists := f.boxes[addr]; !exists {
				f.mu.Unlock()
				fmt.Fprint(w, `{}`)
				return
			}
			entry := map[string]any{"username": addr, "domain": f.domains[addr], "name": f.names[addr]}
			if tg := f.tags[addr]; len(tg) > 0 {
				tags := make([]any, len(tg))
				for i, s := range tg {
					tags[i] = s
				}
				entry["tags"] = tags
			}
			f.mu.Unlock()
			json.NewEncoder(w).Encode(entry)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/get/domain/"):
			if strings.TrimPrefix(r.URL.Path, "/api/v1/get/domain/") == f.domain {
				// The real domain object: the name lives in
				// "domain_name" (NOT "address").
				fmt.Fprintf(w, `{"domain_name":%q,"active":1}`, f.domain)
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
				// The real API answers 200 even on logical failure:
				// one verdict per addressed object, in an array.
				fmt.Fprint(w, `[{"type":"danger","msg":"object_exists"}]`)
				return
			}
			f.boxes[addr] = fmt.Sprintf("%v", body["password"])
			f.domains[addr] = dom
			f.names[addr] = fmt.Sprintf("%v", body["name"])
			// bevin's create carries the ownership mark (tags array) —
			// the fake records it (the list + single GET hand it back).
			if tg, ok := body["tags"].([]any); ok {
				tags := make([]string, 0, len(tg))
				for _, e := range tg {
					if s, ok := e.(string); ok {
						tags = append(tags, s)
					}
				}
				f.tags[addr] = tags
			}
			f.adds++
			f.mu.Unlock()
			fmt.Fprintf(w, `[{"type":"success","msg":["mailbox_added",%q]}]`, addr)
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
				// The real handler trips the object-access check on a
				// non-existent address: danger access_denied.
				fmt.Fprint(w, `[{"type":"danger","msg":"access_denied"}]`)
				return
			}
			fmt.Fprintf(w, `[{"type":"success","msg":["mailbox_modified",%q]}]`, body.Items[0])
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
	from, err := a.sendAgentMail(context.Background(), "dave", conv, "ext@example.com", "First note", "Hello **there**", "", nil)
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
	if _, err := a.sendAgentMail(context.Background(), "dave", conv, "ext@example.com", "Again", "body", "", nil); err != nil {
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

// TestAgentMailSendAttachments — an attachment crossing the seam reaches
// the wire: the server maps the seam's MailAttachment onto the data
// plane's OutboundAttachment (presentation is that layer's — the
// send/receive round-trip is pinned there), and the body stays the
// message's first, nested part. The fixture is an image, so it rides the
// CID-embeddable inline part (multipart/related envelope — the data
// plane's promotion; a non-image fixture would ride the classic mixed
// envelope, which TestSendAsWithAttachments pins).
func TestAgentMailSendAttachments(t *testing.T) {
	f := newFakeProviderMailcow()
	api := f.serve(t)
	defer api.Close()
	smtp := startFakeSendSMTP(t)
	a, srvStore := testAppWithAgentMail(t, sendTestConfig(t, api.URL, smtp))
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	conv := "0123456789abcdef01234567"
	_, err := a.sendAgentMail(context.Background(), "dave", conv, "ext@example.com", "With file", "Body **text**", "",
		[]agent.MailAttachment{{Name: "crop.png", Data: []byte{0x89, 'P', 'N', 'G', 0x00, 0x01}}})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	smtp.mu.Lock()
	data := smtp.data
	smtp.mu.Unlock()
	if !strings.Contains(data, "Content-Type: multipart/related; boundary=") {
		t.Errorf("an image-attached send must ride a multipart/related envelope in:\n%s", data)
	}
	for _, want := range []string{
		"Content-Type: image/png",
		"Content-ID: <crop@bevin.local>",
		`Content-Disposition: inline; filename="crop.png"`,
		"Content-Transfer-Encoding: base64",
	} {
		if !strings.Contains(data, want) {
			t.Errorf("missing %q in:\n%s", want, data)
		}
	}
	if !strings.Contains(data, "<strong>text</strong>") {
		t.Error("the HTML part must carry the rendered markdown")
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
	_, err := a.sendAgentMail(context.Background(), "admin", conv, "ext@example.com", "s", "b", "", nil)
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
	if _, err := a.sendAgentMail(context.Background(), "admin", "conv", "x@example.com", "s", "b", "", nil); err == nil {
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
			_, errs[i] = a.sendAgentMail(context.Background(), "dave", fmt.Sprintf("conv%02d", i), fmt.Sprintf("r%d@example.com", i), "s", "b", "", nil)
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
	if _, err := a.sendAgentMail(context.Background(), "dave", "convA", "r1@example.com", "s", "b", "", nil); err != nil {
		t.Fatalf("first send: %v", err)
	}
	if _, err := a.sendAgentMail(context.Background(), "dave", "convB", "r2@example.com", "s", "b", "", nil); err != nil {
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
	if _, err := a.sendAgentMail(context.Background(), "dave", "convA", "bob@example.com", "s", "b", "", nil); err != nil {
		t.Fatalf("first send to bob: %v", err)
	}
	if _, err := a.sendAgentMail(context.Background(), "dave", "convB", "bob@example.com", "again", "b", "", nil); err == nil || !strings.Contains(err.Error(), "already received") {
		t.Errorf("the repeat send to bob must be throttled with the cooldown message, got: %v", err)
	}
	// The recipient key is case-insensitive (the address part always is).
	if _, err := a.sendAgentMail(context.Background(), "dave", "convC", "Bob@Example.com", "once more", "b", "", nil); err == nil || !strings.Contains(err.Error(), "already received") {
		t.Errorf("the mixed-case repeat must hit the same cooldown, got: %v", err)
	}
	// A different recipient is unaffected.
	if _, err := a.sendAgentMail(context.Background(), "dave", "convD", "carol@example.com", "s", "b", "", nil); err != nil {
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
		if _, err := a.sendAgentMail(context.Background(), "dave", conv, fmt.Sprintf("r%d@example.com", i), "s", "b", "", nil); err != nil {
			t.Fatalf("send %d to convA: %v", i, err)
		}
	}
	if _, err := a.sendAgentMail(context.Background(), "dave", "convA", "r9@example.com", "over budget", "b", "", nil); err == nil || !strings.Contains(err.Error(), "send budget") {
		t.Errorf("the third send from convA must hit the budget, got: %v", err)
	}
	if _, err := a.sendAgentMail(context.Background(), "dave", "convB", "r10@example.com", "s", "b", "", nil); err != nil {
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
	if _, err := a.sendAgentMail(context.Background(), "dave", "convA", "bob@example.com", "s", "b", "", nil); err == nil {
		t.Fatal("the refused send must fail")
	}
	smtp.mu.Lock()
	smtp.refuseRcpt = false
	smtp.mu.Unlock()
	// The retry succeeds: the failure consumed neither the budget nor the
	// cooldown.
	if _, err := a.sendAgentMail(context.Background(), "dave", "convA", "bob@example.com", "retry", "b", "", nil); err != nil {
		t.Fatalf("the retry after a relay failure must succeed (failures consume nothing): %v", err)
	}
	// And the one success now IS the budget.
	if _, err := a.sendAgentMail(context.Background(), "dave", "convA", "carol@example.com", "over", "b", "", nil); err == nil || !strings.Contains(err.Error(), "send budget") {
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
// The sender's display name does NOT get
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
	if _, err := a.sendAgentMail(context.Background(), "john1", "convA", "r1@example.com", "s", "b", "", nil); err != nil {
		t.Fatalf("john1 send: %v", err)
	}
	smtp.mu.Lock()
	data := smtp.data
	smtp.mu.Unlock()
	if !strings.Contains(data, `From: "John Smith's bevin" <john1@agentmail.test>`) {
		t.Errorf("john1's From must be the plain display name:\n%s", data)
	}
	if _, err := a.sendAgentMail(context.Background(), "john2", "convB", "r2@example.com", "s", "b", "", nil); err != nil {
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

// ---- the receive path (stage 3: IMAP poll → stamp correlation → wake) ----
//
// The server-level fake is a MINIMAL plain IMAP (the TLS behavior —
// implicit 993 + the STARTTLS upgrade — is covered in internal/agentmail
// against the TLS-capable fake). It refuses STARTTLS (the server-level
// pass thus also exercises the client's plain-relay tolerance) and
// honors the watermark SEARCH range.

type fakeReceiveIMAP struct {
	mu      sync.Mutex
	host    string
	port    int
	users   map[string]string
	msgs    map[uint32]string // UID -> raw RFC822 (all UNSEEN)
	logins  int
	fetches []uint32 // one entry per FETCH, in session order
	cmds    []string
}

func startFakeReceiveIMAP(t *testing.T, users map[string]string, msgs map[uint32]string) *fakeReceiveIMAP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h, p, _ := net.SplitHostPort(ln.Addr().String())
	port := 0
	fmt.Sscanf(p, "%d", &port)
	f := &fakeReceiveIMAP{host: h, port: port, users: users, msgs: msgs}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serveConn(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeReceiveIMAP) serveConn(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	fmt.Fprint(c, "* OK fake receive IMAP ready\r\n")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		f.mu.Lock()
		f.cmds = append(f.cmds, line)
		f.mu.Unlock()
		fields := strings.Fields(line)
		tag, rest := fields[0], strings.Join(fields[1:], " ")
		switch {
		case strings.EqualFold(rest, "STARTTLS"):
			fmt.Fprint(c, tag+" NO not offered\r\n")
		case strings.HasPrefix(strings.ToUpper(rest), "LOGIN"):
			user, pass := parseIMAPQuotedArgs(rest)
			f.mu.Lock()
			f.logins++
			good := f.users[user] == pass
			f.mu.Unlock()
			if good {
				fmt.Fprint(c, tag+" OK logged in\r\n")
			} else {
				fmt.Fprint(c, tag+" NO [AUTHENTICATIONFAILED] invalid credentials\r\n")
			}
		case strings.HasPrefix(strings.ToUpper(rest), "EXAMINE"):
			fmt.Fprint(c, tag+" OK [READ-ONLY] examined\r\n")
		case strings.HasPrefix(strings.ToUpper(rest), "SELECT"):
			// Dovecot 2.3 faithfulness: SELECT mailbox flags (the RFC
			// 3501 "(READONLY)") are refused with its exact error;
			// plain SELECT is accepted.
			if strings.Contains(strings.ToUpper(rest), "(") {
				fmt.Fprint(c, tag+" BAD Error in IMAP command SELECT: Unknown FETCH modifier\r\n")
				continue
			}
			fmt.Fprint(c, tag+" OK [READ-WRITE] selected\r\n")
		case strings.HasPrefix(strings.ToUpper(rest), "UID SEARCH UNSEEN"):
			// Honor the watermark range ("UNSEEN UID lo:*" — the range
			// must ride the UID criterion; the bare sequence-set form
			// is refused, like the agentmail package's fake).
			lo := uint32(0)
			if len(fields) >= 5 {
				if strings.EqualFold(fields[4], "UID") && len(fields) >= 6 {
					fmt.Sscanf(strings.TrimSuffix(fields[5], ":*"), "%d", &lo)
				} else {
					fmt.Fprint(c, tag+" BAD the watermark range must ride the UID criterion\r\n")
					continue
				}
			}
			var uids []string
			f.mu.Lock()
			for uid := range f.msgs {
				if uid >= lo {
					uids = append(uids, strconv.FormatUint(uint64(uid), 10))
				}
			}
			f.mu.Unlock()
			sort.Strings(uids)
			fmt.Fprintf(c, "* SEARCH %s\r\n", strings.Join(uids, " "))
			fmt.Fprint(c, tag+" OK\r\n")
		case strings.HasPrefix(strings.ToUpper(rest), "UID FETCH"):
			// "UID FETCH <n> (...)" — the UID prefix applies to the
			// COMMAND (RFC 3501 §7); the other order ("UID 1 FETCH")
			// is an unknown command to a conforming parser — the
			// fake refuses it with Dovecot's exact error, like the
			// agentmail package's fake.
			fields := strings.Fields(rest)
			var uid uint32
			n, perr := fmt.Sscanf(fields[2], "%d", &uid)
			if len(fields) < 3 || perr != nil || n != 1 {
				fmt.Fprint(c, tag+" BAD Error in IMAP command UID FETCH: Unknown command\r\n")
				continue
			}
			f.mu.Lock()
			raw := f.msgs[uid]
			f.fetches = append(f.fetches, uid)
			f.mu.Unlock()
			fmt.Fprintf(c, "* 1 FETCH (BODY[] {%d}\r\n%s)\r\n", len(raw), raw)
			fmt.Fprint(c, tag+" OK\r\n")
		case strings.EqualFold(rest, "LOGOUT"):
			fmt.Fprint(c, "* BYE\r\n"+tag+" OK bye\r\n")
			return
		default:
			fmt.Fprint(c, tag+" BAD unknown command\r\n")
		}
	}
}

// parseIMAPQuotedArgs pulls two quoted arguments out of an IMAP command
// line (the LOGIN form).
func parseIMAPQuotedArgs(line string) (string, string) {
	var out []string
	for i := 0; i < len(line); i++ {
		if line[i] == '"' {
			j := i + 1
			var b strings.Builder
			for j < len(line) && line[j] != '"' {
				if line[j] == '\\' && j+1 < len(line) {
					j++
				}
				b.WriteByte(line[j])
				j++
			}
			out = append(out, b.String())
			i = j
		}
	}
	if len(out) >= 2 {
		return out[0], out[1]
	}
	return "", ""
}

const recvConvID = "fedcba9876543210fedcba98" // 24 hex

// recvStamped is a full bevin-outbound reply: the Message-ID carries the
// primary stamp, the HTML part the comment fallback. midSuffix keeps two
// fixtures' Message-IDs distinct (real mail always has one per message —
// and the receive path's dedupe table keys on it).
func recvStamped(midSuffix string) string {
	mid := "<bevin-" + recvConvID + "-1732700000000000000-" + midSuffix + "@agentmail.test>"
	return "From: Bob <bob@example.com>\r\n" +
		"Subject: Re: shipping\r\n" +
		"Message-ID: " + mid + "\r\n" +
		"Date: Fri, 27 Nov 2026 10:00:00 +0000\r\n" +
		"Content-Type: multipart/alternative; boundary=\"bnd\"\r\n" +
		"\r\n" +
		"--bnd\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"Hello from Bob.\r\n" +
		"--bnd\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"\r\n" +
		"<p>Hello from Bob.</p><!-- bevin-conv:" + recvConvID + " -->\r\n" +
		"--bnd--\r\n"
}

func recvPlainUnstamped() string {
	return "From: Stranger <stranger@example.com>\r\n" +
		"Subject: Hi there\r\n" +
		"Date: Fri, 27 Nov 2026 09:00:00 +0000\r\n" +
		"\r\n" +
		"An unsolicited note.\r\n"
}

// recvHTMLOnlyStamp is a reply whose Message-ID a relay REWROTE (no
// bevin- prefix) — the HTML comment is the only surviving stamp, and the
// message has no text/plain part (the HTML body rides into the wake).
func recvHTMLOnlyStamp() string {
	return "From: Carol <carol@example.com>\r\n" +
		"Subject: reply\r\n" +
		"Message-ID: <rewritten-1234@relay.example.com>\r\n" +
		"Date: Fri, 27 Nov 2026 12:00:00 +0000\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"\r\n" +
		"<p>Carol's reply.</p><!-- bevin-conv:" + recvConvID + " -->\r\n"
}

// receiveTestConfig points the section's IMAP host/port at the fake
// (the provider base URL is never dialed by the receive path).
func receiveTestConfig(t *testing.T, imap *fakeReceiveIMAP) config.AgentMail {
	t.Helper()
	return config.AgentMail{
		Enabled: true, Provider: "mailcow", BaseURL: "http://127.0.0.1:9", APIKey: "recei" + "ve-test",
		Domain: "agentmail.test", LocalPartTemplate: "{handle}",
		ImapHost: imap.host, ImapPort: imap.port,
		PollIntervalSeconds: 120, ImapPollIntervalSeconds: 30, MailboxQuotaMiB: 1024,
	}
}

// seedReceiveIdentity pre-provisions dave's agent mailbox in the store (on-
// demand provisioning is the send path's concern; the receive pass needs
// the stored credentials + address only).
func seedReceiveIdentity(t *testing.T, srv *store.ServerStore, imapPass string) {
	t.Helper()
	if err := srv.PutAgentMailIdentity(&store.AgentMailIdentity{
		Handle: "dave", Address: "dave@agentmail.test", DisplayName: "Dave",
		SmtpPass: "pw", ImapPass: imapPass,
	}); err != nil {
		t.Fatalf("seed identity: %v", err)
	}
}

// TestAgentMailReceive — the pass end to end: one unstamped + one
// stamped message in the INBOX. The stamped one wakes its conversation
// (via the hook seam — testApp builds no agent), and the watermarks
// SPLIT: the READ mark covers both UIDs (both were fetched), but the
// PROCESSED mark stops below the unstamped one (a routing miss blocks
// the contiguous prefix) — the next pass re-examines it.
func TestAgentMailReceive(t *testing.T) {
	f := startFakeReceiveIMAP(t, map[string]string{"dave@agentmail.test": "pw"},
		map[uint32]string{1: recvPlainUnstamped(), 2: recvStamped("d1")})
	a, srvStore := testAppWithAgentMail(t, receiveTestConfig(t, f))
	var mu sync.Mutex
	var wakes []struct{ handle, convID, text string }
	a.agentMailWake = func(handle, convID, text string, images []agent.TurnImage) {
		mu.Lock()
		wakes = append(wakes, struct{ handle, convID, text string }{handle, convID, text})
		mu.Unlock()
	}
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	seedReceiveIdentity(t, srvStore, "pw")

	a.receiveAgentMail()

	mu.Lock()
	defer mu.Unlock()
	if len(wakes) != 1 {
		t.Fatalf("the pass must wake exactly the stamped message (wakes=%d)", len(wakes))
	}
	w := wakes[0]
	if w.handle != "dave" || w.convID != recvConvID {
		t.Errorf("wake routed to %s/%s, want dave/%s", w.handle, w.convID, recvConvID)
	}
	if !strings.Contains(w.text, "[agent mail]") || !strings.Contains(w.text, "From: Bob <bob@example.com>") ||
		!strings.Contains(w.text, "Subject: Re: shipping") || !strings.Contains(w.text, "Hello from Bob.") {
		t.Errorf("the wake text must carry the routing header + sender headers + the body:\n%s", w.text)
	}
	id, err := srvStore.GetAgentMailIdentity("dave")
	if err != nil || id == nil {
		t.Fatal(err)
	}
	if id.ImapLastUID != 2 {
		t.Errorf("the READ mark must cover BOTH UIDs (both were fetched): got %d, want 2", id.ImapLastUID)
	}
	// The PROCESSED mark stops below the unstamped UID 1 (a routing
	// miss blocks the contiguous prefix — the chase window keeps it):
	// the divergence (read 2, processed 0) is exactly the state the
	// admin UI now surfaces, and the next pass re-fetches from 1.
	if id.ImapLastProcessedUID != 0 {
		t.Errorf("the PROCESSED mark must stay below the unroutable UID: got %d, want 0", id.ImapLastProcessedUID)
	}
	if id.LastInboundAt == "" {
		t.Error("last_inbound_at must be stamped when a message routed")
	}
	if id.LastReceiveError != "" {
		t.Errorf("a healthy pass must leave last_receive_error empty: %q", id.LastReceiveError)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.logins != 1 {
		t.Errorf("one IMAP session per pass (logins=%d)", f.logins)
	}
	for _, cmd := range f.cmds {
		if strings.HasPrefix(strings.ToUpper(cmd), "STORE") || strings.HasPrefix(strings.ToUpper(cmd), "EXPUNGE") {
			t.Errorf("the receive pass must never mutate mailbox state: %q", cmd)
		}
	}
}

// recvStampedAttachments is a stamped reply carrying an image
// attachment, a text-file attachment, and a binary attachment: the wake
// must ATTACH the image (a turn TurnImage — the chat's limits apply),
// INLINE the text file, and NAME the binary (contents unread).
func recvStampedAttachments() string {
	mid := "<bevin-" + recvConvID + "-1732700000000000000-att1@agentmail.test>"
	return "From: Bob <bob@example.com>\r\n" +
		"Subject: Re: shipping\r\n" +
		"Message-ID: " + mid + "\r\n" +
		"Date: Fri, 27 Nov 2026 10:00:00 +0000\r\n" +
		"Content-Type: multipart/mixed; boundary=\"bnd\"\r\n" +
		"\r\n" +
		"--bnd\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"Hello from Bob, with the files.\r\n" +
		"--bnd\r\n" +
		"Content-Type: image/png\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"Content-Disposition: attachment; filename=\"photo.png\"\r\n" +
		"\r\n" +
		base64.StdEncoding.EncodeToString([]byte("PNGDATA")) + "\r\n" +
		"--bnd\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Disposition: attachment; filename=\"notes.txt\"\r\n" +
		"\r\n" +
		"the memo content\r\n" +
		"--bnd\r\n" +
		"Content-Type: application/pdf\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"Content-Disposition: attachment; filename=\"report.pdf\"\r\n" +
		"\r\n" +
		base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 fake")) + "\r\n" +
		"--bnd--\r\n"
}

// TestAgentMailReceiveAttachments — the mail-attachment feature end to
// end: a stamped reply carrying an image, a text file, and a binary.
// The wake must ATTACH the image (a turn TurnImage under the chat's
// image contract), INLINE the text file, and NAME the binary (contents
// unread).
func TestAgentMailReceiveAttachments(t *testing.T) {
	f := startFakeReceiveIMAP(t, map[string]string{"dave@agentmail.test": "pw"},
		map[uint32]string{1: recvStampedAttachments()})
	a, srvStore := testAppWithAgentMail(t, receiveTestConfig(t, f))
	var mu sync.Mutex
	type wakeRec struct {
		handle, convID, text string
		images               []agent.TurnImage
	}
	var wakes []wakeRec
	a.agentMailWake = func(handle, convID, text string, images []agent.TurnImage) {
		mu.Lock()
		wakes = append(wakes, wakeRec{handle, convID, text, images})
		mu.Unlock()
	}
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	seedReceiveIdentity(t, srvStore, "pw")

	a.receiveAgentMail()

	mu.Lock()
	defer mu.Unlock()
	if len(wakes) != 1 {
		t.Fatalf("the stamped message must wake exactly once (wakes=%d)", len(wakes))
	}
	w := wakes[0]
	if w.handle != "dave" || w.convID != recvConvID {
		t.Errorf("wake routed to %s/%s, want dave/%s", w.handle, w.convID, recvConvID)
	}
	// The image ATTACHES (the chat's contract: image/*, under the caps).
	if len(w.images) != 1 {
		t.Fatalf("want the one image attached, got %d: %+v", len(w.images), w.images)
	}
	im := w.images[0]
	if im.Name != "photo.png" || im.MimeType != "image/png" || string(im.Data) != "PNGDATA" || im.Source != "mail" {
		t.Errorf("image TurnImage: %+v", im)
	}
	// The text file inlines; the binary names (contents unread).
	for _, want := range []string{
		"Hello from Bob, with the files.",
		"photo.png (image/png",
		"image_analyze",
		"notes.txt (text/plain",
		"content inlined below",
		"--- notes.txt (text attachment) ---",
		"the memo content",
		"report.pdf (application/pdf",
		"named only: bevin cannot read its contents",
	} {
		if !strings.Contains(w.text, want) {
			t.Errorf("wake text missing %q:\n%s", want, w.text)
		}
	}
}

// recvStampedPNG is a stamped reply carrying one REAL png-magic image
// (the wake-time landing sniffs content — the legacy fixture's "PNGDATA"
// bytes would fail it). convID is the routing stamp's target; the png is
// returned so the landing test can compare the landed bytes.
func recvStampedPNG(convID string) (string, []byte) {
	png := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 1, 2, 3, 4}
	mid := "<bevin-" + convID + "-1732700000000000000-attpng@agentmail.test>"
	return "From: Bob <bob@example.com>\r\n" +
		"Subject: Re: shipping\r\n" +
		"Message-ID: " + mid + "\r\n" +
		"Date: Fri, 27 Nov 2026 10:00:00 +0000\r\n" +
		"Content-Type: multipart/mixed; boundary=\"bnd\"\r\n" +
		"\r\n" +
		"--bnd\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"Hello from Bob, with the picture.\r\n" +
		"--bnd\r\n" +
		"Content-Type: image/png\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"Content-Disposition: attachment; filename=\"photo.png\"\r\n" +
		"\r\n" +
		base64.StdEncoding.EncodeToString(png) + "\r\n" +
		"--bnd--\r\n", png
}

// TestAgentMailReceiveImageLandsInWorkspace pins the WAKE-TIME LANDING
// (the image-path standard's mail half): with an agent wired, the
// message's image lands in the conversation's ACTIVE workspace's
// attachments/ at wake time (the saveChatImage landing — a user-provided
// file: searchable, user-owned, surviving conversation delete), the
// wake's TurnImage is the POINTER form (the user-environment path, no
// bytes), and the wake line carries the path (the stored row's marker
// composes from the same fact).
func TestAgentMailReceiveImageLandsInWorkspace(t *testing.T) {
	f := startFakeReceiveIMAP(t, map[string]string{"dave@agentmail.test": "pw"},
		map[uint32]string{})
	a, srvStore := testAppWithAgentMail(t, receiveTestConfig(t, f))
	// A real agent (the landing's store path + the active-workspace
	// resolution); no model call runs (the wake is the seam). A model is
	// configured so agent.New is a production-shaped build.
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(model.Close)
	a.cfg.Models = []config.Model{{
		ID: "m1", Provider: "openai", BaseURL: model.URL + "/v1",
		APIKey: "k", ModelID: "gpt-4o", MaxContext: 1000, Slots: 1, Enabled: true,
	}}
	ag, err := newAgentForTest(a.cfg, a.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ag.Close)
	a.ag = ag
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	seedReceiveIdentity(t, srvStore, "pw")

	// The wake's target: dave's conversation, with an explicit active
	// workspace (the landing's destination).
	us, err := ag.UserStoreFor("dave")
	if err != nil {
		t.Fatal(err)
	}
	ws, err := us.CreateWorkspace("Mail", "", filepath.Join(a.dataDir, "users", "dave", "workspaces", "ws-mail"))
	if err != nil {
		t.Fatal(err)
	}
	// The store row alone is not enough: the landing stats the
	// workspace root, so the folder must exist on disk.
	if err := os.MkdirAll(ws.FolderPath, 0o755); err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("inbound", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetConversationWorkspace(conv.ID, ws.ID); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	type wakeRec struct {
		handle, convID, text string
		images               []agent.TurnImage
	}
	var wakes []wakeRec
	a.agentMailWake = func(handle, convID, text string, images []agent.TurnImage) {
		mu.Lock()
		wakes = append(wakes, wakeRec{handle, convID, text, images})
		mu.Unlock()
	}

	// The stamped reply arrives (the stamp names this conversation).
	mail, png := recvStampedPNG(conv.ID)
	f.mu.Lock()
	f.msgs[1] = mail
	f.mu.Unlock()
	a.receiveAgentMail()

	mu.Lock()
	defer mu.Unlock()
	if len(wakes) != 1 {
		t.Fatalf("the stamped message must wake exactly once (wakes=%d)", len(wakes))
	}
	w := wakes[0]
	if w.handle != "dave" || w.convID != conv.ID {
		t.Errorf("wake routed to %s/%s, want dave/%s", w.handle, w.convID, conv.ID)
	}
	if len(w.images) != 1 {
		t.Fatalf("want the one image, got %d: %+v", len(w.images), w.images)
	}
	im := w.images[0]
	if im.Path == "" || len(im.Data) != 0 || im.Source != "mail" || !strings.HasSuffix(im.Path, "photo.png") {
		t.Fatalf("image TurnImage = %+v, want the POINTER form (the workspace attachments path, no bytes)", im)
	}
	// The wake line carries the path (the stored row's marker composes
	// from the same fact).
	if !strings.Contains(w.text, "saved to "+im.Path) {
		t.Errorf("wake text missing the saved path:\n%s", w.text)
	}
	// The file is the workspace's and carries the mail's bytes.
	wsFile := filepath.Join(ws.FolderPath, "attachments", "photo.png")
	b, err := os.ReadFile(wsFile)
	if err != nil {
		t.Fatalf("the landed image must be in the workspace's attachments dir: %v", err)
	}
	if !bytes.Equal(b, png) {
		t.Fatalf("landed bytes = %q, want the mail's", b)
	}
}

// TestAgentMailReceiveSecondPass — the watermark's purpose: a second
// pass with a new message SEARCHes above the watermark and FETCHes only
// the new UID (the first pass's mail is never re-fetched).
func TestAgentMailReceiveSecondPass(t *testing.T) {
	f := startFakeReceiveIMAP(t, map[string]string{"dave@agentmail.test": "pw"},
		map[uint32]string{1: recvStamped("a1")})
	a, srvStore := testAppWithAgentMail(t, receiveTestConfig(t, f))
	var mu sync.Mutex
	var nWakes int
	a.agentMailWake = func(string, string, string, []agent.TurnImage) {
		mu.Lock()
		nWakes++
		mu.Unlock()
	}
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	seedReceiveIdentity(t, srvStore, "pw")

	a.receiveAgentMail()
	id, err := srvStore.GetAgentMailIdentity("dave")
	if err != nil || id == nil || id.ImapLastUID != 1 {
		t.Fatalf("first pass: watermark = %v, %v (want 1)", id, err)
	}
	// A second message arrives in the mailbox.
	f.mu.Lock()
	f.msgs[2] = recvStamped("b2")
	f.mu.Unlock()

	a.receiveAgentMail()

	id, err = srvStore.GetAgentMailIdentity("dave")
	if err != nil || id == nil || id.ImapLastUID != 2 {
		t.Fatalf("second pass: watermark = %v, %v (want 2)", id, err)
	}
	f.mu.Lock()
	fetches := append([]uint32(nil), f.fetches...)
	f.mu.Unlock()
	if len(fetches) != 2 || fetches[0] != 1 || fetches[1] != 2 {
		t.Errorf("the two passes must fetch [1 2] (the second pass only the new UID): %v", fetches)
	}
	mu.Lock()
	defer mu.Unlock()
	if nWakes != 2 {
		t.Errorf("each stamped message wakes once (wakes=%d, want 2)", nWakes)
	}
}

// TestAgentMailReceiveErrorRecorded — a failed pass (the relay rejects
// the credentials) records the error on the row WITHOUT advancing the
// watermark; the next healthy pass clears the note.
func TestAgentMailReceiveErrorRecorded(t *testing.T) {
	f := startFakeReceiveIMAP(t, map[string]string{"dave@agentmail.test": "right"},
		map[uint32]string{1: recvStamped("e1")})
	a, srvStore := testAppWithAgentMail(t, receiveTestConfig(t, f))
	a.agentMailWake = func(string, string, string, []agent.TurnImage) {}
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	seedReceiveIdentity(t, srvStore, "wrong")

	a.receiveAgentMail()
	id, err := srvStore.GetAgentMailIdentity("dave")
	if err != nil || id == nil {
		t.Fatal(err)
	}
	if id.LastReceiveError == "" {
		t.Error("a failed pass must record the error on the row")
	}
	if id.ImapLastUID != 0 {
		t.Errorf("a failed pass must not advance the watermark (got %d)", id.ImapLastUID)
	}
	if id.LastInboundAt != "" {
		t.Errorf("a failed pass must not stamp last_inbound_at (got %q)", id.LastInboundAt)
	}

	// The credentials get fixed; the next pass heals the note.
	id.ImapPass = "right"
	if err := srvStore.PutAgentMailIdentity(id); err != nil {
		t.Fatal(err)
	}
	a.receiveAgentMail()
	id, err = srvStore.GetAgentMailIdentity("dave")
	if err != nil || id == nil {
		t.Fatal(err)
	}
	if id.LastReceiveError != "" {
		t.Errorf("a healthy pass must clear the note: %q", id.LastReceiveError)
	}
	if id.ImapLastUID != 1 {
		t.Errorf("the healed pass must process the queued mail (watermark = %d, want 1)", id.ImapLastUID)
	}
}

// TestAgentMailReceiveHTMLFallbackStamp — a relay rewrote the Message-ID:
// the HTML comment is the only surviving stamp, and it routes. An
// HTML-only message also rides its HTML body into the wake (no plain part).
func TestAgentMailReceiveHTMLFallbackStamp(t *testing.T) {
	f := startFakeReceiveIMAP(t, map[string]string{"dave@agentmail.test": "pw"},
		map[uint32]string{1: recvHTMLOnlyStamp()})
	a, srvStore := testAppWithAgentMail(t, receiveTestConfig(t, f))
	var mu sync.Mutex
	var wakes []struct{ handle, convID, text string }
	a.agentMailWake = func(handle, convID, text string, images []agent.TurnImage) {
		mu.Lock()
		wakes = append(wakes, struct{ handle, convID, text string }{handle, convID, text})
		mu.Unlock()
	}
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	seedReceiveIdentity(t, srvStore, "pw")

	a.receiveAgentMail()

	mu.Lock()
	defer mu.Unlock()
	if len(wakes) != 1 || wakes[0].convID != recvConvID {
		t.Fatalf("the HTML-comment stamp must route (wakes=%v)", wakes)
	}
	if !strings.Contains(wakes[0].text, "Carol's reply.") {
		t.Errorf("the HTML-only body must ride into the wake:\n%s", wakes[0].text)
	}
}

// TestAgentMailReceiveNotConfigured — a disabled section: the pass
// reports nothing and dials nothing.
func TestAgentMailReceiveNotConfigured(t *testing.T) {
	f := startFakeReceiveIMAP(t, map[string]string{"dave@agentmail.test": "pw"},
		map[uint32]string{1: recvStamped("n1")})
	a, srvStore := testAppWithAgentMail(t, receiveTestConfig(t, f))
	a.cfg.AgentMail.Enabled = false
	a.agentMailWake = func(string, string, string, []agent.TurnImage) { t.Error("a disabled section must not wake anything") }
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	seedReceiveIdentity(t, srvStore, "pw")

	a.receiveAgentMail()

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.logins != 0 {
		t.Errorf("a disabled section must not touch the relay (logins=%d)", f.logins)
	}
}

// TestAgentMailReceiveAdminSkipped — the admin is not a user: a
// (defensive) identity row under the admin handle is never polled and
// never woken.
func TestAgentMailReceiveAdminSkipped(t *testing.T) {
	f := startFakeReceiveIMAP(t, map[string]string{"admin@agentmail.test": "pw"},
		map[uint32]string{1: recvStamped("x1")})
	a, srvStore := testAppWithAgentMail(t, receiveTestConfig(t, f))
	var mu sync.Mutex
	var nWakes int
	a.agentMailWake = func(string, string, string, []agent.TurnImage) {
		mu.Lock()
		nWakes++
		mu.Unlock()
	}
	if err := srvStore.PutAgentMailIdentity(&store.AgentMailIdentity{
		Handle: "admin", Address: "admin@agentmail.test", DisplayName: "Admin",
		SmtpPass: "pw", ImapPass: "pw",
	}); err != nil {
		t.Fatal(err)
	}

	a.receiveAgentMail()

	f.mu.Lock()
	logins := f.logins
	f.mu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	if logins != 0 {
		t.Errorf("the admin's row must not be polled (logins=%d)", logins)
	}
	if nWakes != 0 {
		t.Errorf("the admin must not be woken (wakes=%d)", nWakes)
	}
}

// TestAgentMailReceiveChaseWindow — the incident's exact requirement,
// end to end: a reply that arrives with NO routable stamp (the pre-fix
// Gmail state: unstamped own Message-ID, comment stripped) lands in the
// mailbox alongside a routable one. The first pass must (1) wake the
// routable one, (2) leave the unroutable one in the chase window (the
// READ mark passes it, the PROCESSED mark does not), and (3) on the
// NEXT pass re-fetch it and re-examine it — without waking the
// already-delivered mail a second time (the Message-ID dedupe). When
// the unroutable mail becomes routable (the relay adds the thread
// headers — or bevin's routing is fixed), the re-fetch picks it up
// retroactively and the window closes.
func TestAgentMailReceiveChaseWindow(t *testing.T) {
	// UID 1: the incident shape — the stamp exists ONLY in
	// In-Reply-To... but on the pre-fix routing that header was not
	// consulted, so for pass 1 the message is a routing miss. The
	// fixture carries no stamp at all (the worst case).
	unroutable := "From: Xin Liu <utopiafallen@gmail.com>\r\n" +
		"Subject: Re: Bevin QA test\r\n" +
		"Message-ID: <CAMmL44incident000@mail.gmail.com>\r\n" +
		"Date: Sat, 28 Nov 2026 21:50:00 -0800\r\n" +
		"\r\n" +
		"Here is the screenshot you asked about.\r\n"
	f := startFakeReceiveIMAP(t, map[string]string{"dave@agentmail.test": "pw"},
		map[uint32]string{1: unroutable, 2: recvStamped("c1")})
	a, srvStore := testAppWithAgentMail(t, receiveTestConfig(t, f))
	var mu sync.Mutex
	var wakes []string // one entry per wake, the convID
	a.agentMailWake = func(handle, convID, text string, images []agent.TurnImage) {
		_ = handle
		_ = text // the hook's text is not needed: the convID is the assertion
		mu.Lock()
		wakes = append(wakes, convID)
		mu.Unlock()
	}
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	seedReceiveIdentity(t, srvStore, "pw")

	// Pass 1: one wake (the stamped UID 2), and the marks SPLIT.
	a.receiveAgentMail()
	mu.Lock()
	if len(wakes) != 1 || wakes[0] != recvConvID {
		t.Fatalf("pass 1 must wake exactly the stamped message: %v", wakes)
	}
	mu.Unlock()
	id, err := srvStore.GetAgentMailIdentity("dave")
	if err != nil || id == nil {
		t.Fatal(err)
	}
	if id.ImapLastUID != 2 || id.ImapLastProcessedUID != 0 {
		t.Fatalf("pass 1 marks = %d/%d, want 2/0 (the unroutable UID 1 blocks the processed mark)", id.ImapLastUID, id.ImapLastProcessedUID)
	}

	// Pass 2 (nothing changed): the window [1..2] is RE-FETCHED (the
	// SEARCH runs from the processed mark), UID 1 still misses, and
	// UID 2 must NOT wake a second time (the dedupe).
	a.receiveAgentMail()
	mu.Lock()
	if len(wakes) != 1 {
		t.Fatalf("the re-fetched stamped mail must not wake again: %d wakes (want 1)", len(wakes))
	}
	mu.Unlock()
	id, err = srvStore.GetAgentMailIdentity("dave")
	if err != nil || id == nil {
		t.Fatal(err)
	}
	if id.ImapLastUID != 2 || id.ImapLastProcessedUID != 0 {
		t.Fatalf("pass 2 marks = %d/%d, want 2/0 (the window is still open)", id.ImapLastUID, id.ImapLastProcessedUID)
	}
	f.mu.Lock()
	fetches := append([]uint32(nil), f.fetches...)
	f.mu.Unlock()
	if len(fetches) != 4 || fetches[0] != 1 || fetches[1] != 2 || fetches[2] != 1 || fetches[3] != 2 {
		t.Fatalf("the second pass must re-fetch the whole window (fetches=%v, want [1 2 1 2])", fetches)
	}

	// UID 1 becomes routable: the relay now sets the thread headers
	// (the stamped parent rides In-Reply-To — the incident's recovery
	// path). Same sender, same subject, a NEW Message-ID (a resend is
	// a new delivery; the dedupe keys on the id, so it is NOT the
	// suppressed one).
	stampedFix := "From: Xin Liu <utopiafallen@gmail.com>\r\n" +
		"Subject: Re: Bevin QA test\r\n" +
		"Message-ID: <CAMmL44incident001-fixed@mail.gmail.com>\r\n" +
		"In-Reply-To: <bevin-" + recvConvID + "-1732700000000000000-orig@agentmail.test>\r\n" +
		"Date: Sat, 28 Nov 2026 22:50:00 -0800\r\n" +
		"\r\n" +
		"Here is the screenshot you asked about.\r\n"
	f.mu.Lock()
	f.msgs[1] = stampedFix
	f.mu.Unlock()

	// Pass 3: the retroactive pickup — UID 1 wakes (total 2 wakes,
	// still none for UID 2's id), and the window CLOSES (the prefix
	// advances past both acted-on UIDs).
	a.receiveAgentMail()
	mu.Lock()
	if len(wakes) != 2 {
		t.Fatalf("the fixed mail must wake retroactively (wakes=%d, want 2)", len(wakes))
	}
	mu.Unlock()
	id, err = srvStore.GetAgentMailIdentity("dave")
	if err != nil || id == nil {
		t.Fatal(err)
	}
	if id.ImapLastUID != 2 || id.ImapLastProcessedUID != 2 {
		t.Fatalf("pass 3 marks = %d/%d, want 2/2 (the window closes)", id.ImapLastUID, id.ImapLastProcessedUID)
	}

	// Pass 4 (steady state): the window is closed — the SEARCH finds
	// nothing, no fetch, no wake.
	a.receiveAgentMail()
	mu.Lock()
	if len(wakes) != 2 {
		t.Fatalf("a closed window wakes nothing (wakes=%d, want 2)", len(wakes))
	}
	mu.Unlock()
	f.mu.Lock()
	fetches = append([]uint32(nil), f.fetches...)
	f.mu.Unlock()
	if len(fetches) != 6 {
		t.Fatalf("the steady-state pass must fetch nothing new (fetches=%v, want 6 total: the window is closed)", fetches)
	}
}

// TestAgentMailSendRawHTML — the body_html mode end to end: the raw
// HTML goes out VERBATIM as the HTML part (no markdown render between
// the model and the wire — the model's layout markup is what the
// recipient gets, styled attributes and all), the plain part is DERIVED
// from it (a text-only client reads the message and never sees HTML
// source), and the conversation stamp lands on the raw part (stage 3's
// routing fallback does not care which mode sent the mail).
func TestAgentMailSendRawHTML(t *testing.T) {
	f := newFakeProviderMailcow()
	api := f.serve(t)
	defer api.Close()
	smtp := startFakeSendSMTP(t)
	a, srvStore := testAppWithAgentMail(t, sendTestConfig(t, api.URL, smtp))
	if _, err := srvStore.CreateUser("dave", "Dave", "user"); err != nil {
		t.Fatal(err)
	}
	conv := "0123456789abcdef01234567"
	raw := `<html><body><table border="1"><tr><th>Backpack</th><th>Price</th></tr><tr><td>GAGAKU Strawberry</td><td>$17.99</td></tr></table></body></html>`
	if _, err := a.sendAgentMail(context.Background(), "dave", conv, "ext@example.com", "Backpacks", "", raw, nil); err != nil {
		t.Fatalf("send: %v", err)
	}
	smtp.mu.Lock()
	data := smtp.data
	smtp.mu.Unlock()
	// The HTML part carries the raw markup VERBATIM (a styled attribute
	// survives — that is the whole point of the mode; a markdown render
	// would have stripped it).
	if !strings.Contains(data, `<table border="1">`) || !strings.Contains(data, "GAGAKU Strawberry") {
		t.Errorf("the HTML part must carry the raw body verbatim in:\n%s", data)
	}
	// The PLAIN PART (the first alternative part) is EXACTLY the
	// derived text — the cell rows tab-separated, no tags, no HTML
	// source (a text-only client reads the message).
	i := strings.Index(data, "Content-Type: text/plain; charset=UTF-8")
	if i < 0 {
		t.Fatalf("text/plain part missing in:\n%s", data)
	}
	plain := data[i:]
	if j := strings.Index(plain, "\r\n\r\n"); j >= 0 {
		plain = plain[j+len("\r\n\r\n"):]
	}
	if k := strings.Index(plain, "\r\n--"); k >= 0 {
		plain = plain[:k]
	}
	plain = strings.TrimSuffix(strings.ReplaceAll(plain, "\r\n", "\n"), "\n")
	if plain != "Backpack\tPrice\nGAGAKU Strawberry\t$17.99" {
		t.Errorf("the plain part must be exactly the derived text, got:\n%q", plain)
	}
	// The stamp lands on the raw part.
	if !strings.Contains(data, agentmail.ConvCommentPrefix+conv) {
		t.Error("the raw HTML part must carry the conversation comment fallback")
	}
}
