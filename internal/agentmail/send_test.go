package agentmail

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
)

// ---- the conversation routing stamp (stage 3's parser contract) ----

func TestStampedMessageIDRoundTrip(t *testing.T) {
	conv := "0123456789abcdef01234567"
	mid := StampedMessageID(conv, "agentmail.test")
	got, ok := ConvIDFromMessage(mid)
	if !ok || got != conv {
		t.Fatalf("ConvIDFromMessage(%q) = %q, %v — want %q, true", mid, got, ok, conv)
	}
	// The angle brackets are optional (mail clients strip them).
	got, ok = ConvIDFromMessage(strings.Trim(mid, "<>"))
	if !ok || got != conv {
		t.Fatalf("ConvIDFromMessage without brackets = %q, %v", got, ok)
	}
	// Unstamped never parses (no "bevin-" local-part prefix).
	if _, ok := ConvIDFromMessage(UnstampedMessageID("agentmail.test")); ok {
		t.Fatal("an unstamped Message-ID must not parse as a conversation stamp")
	}
	// Foreign / malformed local parts never parse.
	for _, mid := range []string{
		"<bevin-0123456789abcdef@agentmail.test>",         // 16 hex, not 24
		"<bevin-0123456789ABCDEF01234567@agentmail.test>", // uppercase is not the id charset
		"<bevin-x-0123456789abcdef01234567@agentmail.test>",
		"<someone-else@agentmail.test>",
		"bevin-0123456789abcdef01234567-123-rand@agentmail.test", // still parses (brackets optional)
	} {
		got, ok := ConvIDFromMessage(mid)
		if mid == "bevin-0123456789abcdef01234567-123-rand@agentmail.test" {
			if !ok || got != conv {
				t.Fatalf("bare stamped id should parse: %q -> %q, %v", mid, got, ok)
			}
			continue
		}
		if ok {
			t.Fatalf("foreign id %q must not parse (got %q)", mid, got)
		}
	}
}

func TestConvCommentStamp(t *testing.T) {
	conv := "fedcba9876543210fedcba98"
	html := "<p>hello</p>"
	stamped := WithConversationStamp(html, conv)
	if !strings.Contains(stamped, ConvCommentPrefix+conv) {
		t.Fatalf("stamp missing from %q", stamped)
	}
	// Idempotent.
	if again := WithConversationStamp(stamped, conv); again != stamped {
		t.Fatalf("double-stamped: %q", again)
	}
	got, ok := ConvIDFromHTML(stamped)
	if !ok || got != conv {
		t.Fatalf("ConvIDFromHTML = %q, %v", got, ok)
	}
	if _, ok := ConvIDFromHTML(html); ok {
		t.Fatal("an unstamped HTML part must not parse")
	}
	// A malformed embedded id must not parse (a recipient editing the
	// comment cannot forge a routing target).
	if _, ok := ConvIDFromHTML("<p>x" + ConvCommentPrefix + "zzz -->"); ok {
		t.Fatal("a malformed comment id must not parse")
	}
	// An empty conv id stamps nothing.
	if WithConversationStamp(html, "") != html {
		t.Fatal("an empty conv id must not stamp")
	}
}

func TestConvIDFromReplyChain(t *testing.T) {
	conv := "0123456789abcdef01234567"
	stamped := StampedMessageID(conv, "utopiafallen.com")
	foreignParent := "<CAMmL44abc123@mail.gmail.com>" // a Gmail-generated reply id
	foreignAncestor := "<bevin-foreign-not-a-conv-id@x.test>"

	// (1) The reply's own stamped Message-ID wins (a relay that
	// preserved it — the legacy primary path).
	got, src, ok := ConvIDFromReplyChain(stamped, "", nil)
	if !ok || got != conv || src != "message-id" {
		t.Fatalf("(1) own id: %q %q %v", got, src, ok)
	}

	// (2) The live incident shape: the reply's own id is Gmail's (never
	// stamped) and In-Reply-To names the stamped original.
	got, src, ok = ConvIDFromReplyChain(foreignParent, stamped, nil)
	if !ok || got != conv || src != "in-reply-to" {
		t.Fatalf("(2) in-reply-to: %q %q %v", got, src, ok)
	}

	// (3) No In-Reply-To (some clients omit it): the References chain is
	// walked NEWEST-FIRST — the stamped parent is the chain's last
	// element, and the foreign ancestor above it must not match.
	got, src, ok = ConvIDFromReplyChain(foreignParent, "",
		[]string{foreignAncestor, stamped})
	if !ok || got != conv || src != "references[1]" {
		t.Fatalf("(3) references: %q %q %v", got, src, ok)
	}

	// (4) A chain with no stamped member at all (a reply to a reply of
	// a reply, above bevin's original — or pure foreign mail) misses.
	if _, _, ok := ConvIDFromReplyChain(foreignParent, foreignParent,
		[]string{foreignAncestor, foreignParent}); ok {
		t.Fatal("(4) an all-foreign chain must not route")
	}

	// (5) Nothing anywhere: the unsolicited miss.
	if _, _, ok := ConvIDFromReplyChain("", "", nil); ok {
		t.Fatal("(5) empty headers must not route")
	}
}

// ---- markdown → HTML ----

func TestRenderHTML(t *testing.T) {
	md := "# Title\n\nSome **bold** text.\n\n- one\n- two\n\n| a | b |\n| - | - |\n| 1 | 2 |\n\n~~gone~~\n\n<script>alert(1)</script>\n\n| pack | photo |\n| - | - |\n| GAGAKU | ![gagaku](cid:gagaku@bevin.local) |\n"
	got := RenderHTML(md)
	for _, want := range []string{"<h1>Title</h1>", "<strong>bold</strong>", "<li>one</li>", "<table>", "<th>a</th>", "<td>1</td>", "<del>gone</del>"} {
		if !strings.Contains(got, want) {
			t.Errorf("RenderHTML missing %q in:\n%s", want, got)
		}
	}
	// A cid: image link must survive the renderer UNCHANGED (the inline-
	// image contract — RFC 2387: the HTML part references the CID part;
	// goldmark escapes raw HTML but passes markdown image destinations
	// through, so the model's ![alt](cid:x) is the embedding mechanism):
	// a sanitized/dropped cid: URI would silently turn inline photos
	// into broken images.
	for _, want := range []string{"<img", `src="cid:gagaku@bevin.local"`} {
		if !strings.Contains(got, want) {
			t.Errorf("RenderHTML must pass the cid: image URI through (%q missing) in:\n%s", want, got)
		}
	}
	// Raw HTML in the markdown is escaped, not passed through (untrusted
	// input — the recipient's client must not run agent-supplied markup).
	if strings.Contains(got, "<script>") {
		t.Errorf("raw HTML must be escaped, got:\n%s", got)
	}
}

// ---- SendAs against a fake SMTP server ----

// fakeAgentSMTP speaks just enough SMTP for the SendAs tests: EHLO with a
// configurable AUTH advertisement (a 334 prompt on AUTH PLAIN, so the
// client sends the credentials and the fake can verify them), MAIL/RCPT,
// DATA capture, QUIT. No STARTTLS advertisement — the plain path.
type fakeAgentSMTP struct {
	ln          net.Listener
	addr        string
	host        string
	port        int
	offerAuth   bool
	startTLS    bool // advertise STARTTLS in EHLO + perform the handshake
	cert        *tls.Certificate
	tlsUpgraded bool
	mu          sync.Mutex
	from        string
	rcpts       []string
	data        string
	authUser    string
	authPass    string
	sessions    int
}

func startFakeAgentSMTP(t *testing.T, offerAuth bool) *fakeAgentSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port := 0
	fmt.Sscanf(portStr, "%d", &port)
	s := &fakeAgentSMTP{ln: ln, addr: ln.Addr().String(), host: host, port: port, offerAuth: offerAuth}
	go s.serve()
	t.Cleanup(func() { ln.Close() })
	return s
}

// startFakeAgentSMTPTLS is a fake that advertises STARTTLS and completes a
// real TLS handshake when the client asks (the client must trust the
// certificate — a root pool is returned alongside it).
func startFakeAgentSMTPTLS(t *testing.T, offerAuth bool) (*fakeAgentSMTP, *x509.CertPool) {
	t.Helper()
	cert, pool := selfSignedLoopbackCert(t)
	s := startFakeAgentSMTP(t, offerAuth)
	s.startTLS = true
	s.cert = &cert
	return s, pool
}

func (s *fakeAgentSMTP) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.serveConn(conn)
	}
}

func (s *fakeAgentSMTP) serveConn(c net.Conn) {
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
			caps := "250-fake\r\n"
			if s.startTLS {
				caps += "250-STARTTLS\r\n"
			}
			if s.offerAuth {
				caps += "250-AUTH PLAIN\r\n"
			}
			caps += "250 OK\r\n"
			fmt.Fprint(c, caps)
		case ucmd == "STARTTLS":
			if s.startTLS && s.cert != nil {
				fmt.Fprintln(c, "220 Ready to start TLS")
				tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{*s.cert}})
				if err := tc.Handshake(); err != nil {
					return
				}
				c = tc
				r = bufio.NewReader(c)
				s.mu.Lock()
				s.tlsUpgraded = true
				s.mu.Unlock()
			} else {
				fmt.Fprintln(c, "250 OK")
			}
		case strings.HasPrefix(cmd, "AUTH PLAIN"):
			// net/smtp sends the initial response on the SAME line:
			// "AUTH PLAIN <base64>". The two-step challenge flow (bare
			// "AUTH PLAIN" → 334 → credentials line) is also supported.
			rest := strings.TrimSpace(strings.TrimPrefix(cmd, "AUTH PLAIN"))
			if rest != "" {
				s.captureAuth(rest)
				fmt.Fprintln(c, "235 2.7.0 Authentication successful")
			} else {
				fmt.Fprint(c, "334 \r\n")
				blob, err := r.ReadString('\n')
				if err != nil {
					return
				}
				s.captureAuth(strings.TrimSpace(blob))
				fmt.Fprintln(c, "235 2.7.0 Authentication successful")
			}
		case strings.HasPrefix(ucmd, "MAIL FROM:"):
			s.mu.Lock()
			s.from = cmd
			s.mu.Unlock()
			fmt.Fprintln(c, "250 2.1.0 OK")
		case strings.HasPrefix(ucmd, "RCPT TO:"):
			s.mu.Lock()
			s.rcpts = append(s.rcpts, cmd)
			s.mu.Unlock()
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

func (s *fakeAgentSMTP) captureAuth(blob string) {
	raw, err := base64.StdEncoding.DecodeString(blob)
	if err != nil {
		return
	}
	// PLAIN: \0user\0pass
	parts := strings.SplitN(string(raw), "\x00", 3)
	if len(parts) == 3 {
		s.mu.Lock()
		s.authUser = parts[1]
		s.authPass = parts[2]
		s.mu.Unlock()
	}
}

func testIdentity(s *fakeAgentSMTP) Identity {
	return Identity{
		Handle:   "alice",
		Address:  "alice@agentmail.test",
		SmtpHost: s.host,
		SmtpPort: s.port, // not 465 → plain dial, no implicit TLS
		SmtpUser: "alice@agentmail.test",
		SmtpPass: "mailbox-secret-1",
	}
}

func TestSendAs(t *testing.T) {
	f := startFakeAgentSMTP(t, true)
	conv := "0123456789abcdef01234567"
	markdown := "Hi there,\n\nPlease find the **invoice** attached.\n\n- line one\n- line two\n"
	err := SendAs(context.Background(), testIdentity(f), Message{
		To:        "recipient@example.com",
		Subject:   "Invoice for you",
		Plain:     markdown,
		HTML:      WithConversationStamp(RenderHTML(markdown), conv),
		MessageID: StampedMessageID(conv, "agentmail.test"),
		FromName:  "Alice's bevin",
	})
	if err != nil {
		t.Fatalf("SendAs: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessions != 1 {
		t.Fatalf("fake received %d messages, want 1", f.sessions)
	}
	if f.authUser != "alice@agentmail.test" || f.authPass != "mailbox-secret-1" {
		t.Errorf("AUTH credentials = %q/%q — want the identity's mailbox credentials", f.authUser, f.authPass)
	}
	if !strings.Contains(f.from, "alice@agentmail.test") {
		t.Errorf("MAIL FROM = %q", f.from)
	}
	if len(f.rcpts) != 1 || !strings.Contains(f.rcpts[0], "recipient@example.com") {
		t.Errorf("RCPT TO = %v", f.rcpts)
	}
	d := f.data
	// Headers.
	if !strings.Contains(d, `From: "Alice's bevin" <alice@agentmail.test>`) {
		t.Errorf("From header missing/wrong in:\n%s", d)
	}
	if !strings.Contains(d, "To: recipient@example.com") {
		t.Errorf("To header missing in:\n%s", d)
	}
	if !strings.Contains(d, "Reply-To: <alice@agentmail.test>") {
		t.Errorf("Reply-To header missing (the reply goes back to the agent):%s", d)
	}
	if !strings.Contains(d, "Subject: Invoice for you") {
		t.Errorf("Subject header missing in:\n%s", d)
	}
	// The stamped Message-ID survives the wire and parses back.
	if i := strings.Index(d, "Message-ID: "); i < 0 {
		t.Fatalf("Message-ID header missing in:\n%s", d)
	} else {
		mid := d[i+len("Message-ID: "):]
		if j := strings.IndexAny(mid, "\r\n"); j >= 0 {
			mid = mid[:j]
		}
		got, ok := ConvIDFromMessage(mid)
		if !ok || got != conv {
			t.Errorf("the wire Message-ID %q does not parse back to the conversation (got %q, %v)", mid, got, ok)
		}
	}
	// Multipart shape.
	if !strings.Contains(d, "Content-Type: multipart/alternative; boundary=\"") {
		t.Errorf("multipart/alternative missing in:\n%s", d)
	}
	// Both parts present: the markdown source (plain) + the rendered +
	// stamped HTML.
	if !strings.Contains(d, "Content-Type: text/plain; charset=UTF-8") || !strings.Contains(d, "Content-Type: text/html; charset=UTF-8") {
		t.Errorf("a part type is missing in:\n%s", d)
	}
	if !strings.Contains(d, "Please find the **invoice** attached.") {
		t.Error("the plain part must carry the markdown source")
	}
	if !strings.Contains(d, "<strong>invoice</strong>") {
		t.Error("the html part must carry the rendered markdown")
	}
	if !strings.Contains(d, ConvCommentPrefix+conv) {
		t.Error("the html part must carry the conversation comment")
	}
	// CRLF line endings throughout (SMTP requires CRLF on the wire).
	if strings.Contains(d, "\n") && !strings.Contains(d, "\r\n") {
		t.Error("line endings are not CRLF")
	}
	if i := strings.Index(d, "\n"); i >= 0 && i > 0 && d[i-1] != '\r' {
		t.Error("a bare LF was found on the wire (CRLF required)")
	}
}

func TestSendAsNonASCIISubject(t *testing.T) {
	f := startFakeAgentSMTP(t, true)
	md := "Salut"
	err := SendAs(context.Background(), testIdentity(f), Message{
		To: "r@example.com", Subject: "Facture café #123", Plain: md, HTML: RenderHTML(md),
		MessageID: UnstampedMessageID("agentmail.test"), FromName: "Alice's bevin",
	})
	if err != nil {
		t.Fatalf("SendAs: %v", err)
	}
	f.mu.Lock()
	d := f.data
	f.mu.Unlock()
	if !strings.Contains(d, "=?UTF-8?B?") {
		t.Errorf("a non-ASCII subject must be RFC 2047-encoded in:\n%s", d)
	}
	if strings.Contains(d, "Subject: Facture café #123\r\n") {
		t.Errorf("the raw non-ASCII subject must not appear unencoded")
	}
}

func TestSendAsNoAuthOffered(t *testing.T) {
	f := startFakeAgentSMTP(t, false)
	err := SendAs(context.Background(), testIdentity(f), Message{
		To: "r@example.com", Subject: "x", Plain: "x", HTML: "<p>x</p>",
		MessageID: UnstampedMessageID("agentmail.test"), FromName: "n",
	})
	if err == nil {
		t.Fatal("a server without AUTH must be an error (bevin never sends anonymously)")
	}
	if !strings.Contains(err.Error(), "AUTH") {
		t.Errorf("the error should name the missing AUTH capability: %v", err)
	}
	f.mu.Lock()
	sessions := f.sessions
	f.mu.Unlock()
	if sessions != 0 {
		t.Errorf("no message may be delivered without auth (sessions=%d)", sessions)
	}
}

func TestSendAsRejectsBadRecipientAndSubject(t *testing.T) {
	f := startFakeAgentSMTP(t, true)
	_ = f
	if err := SendAs(context.Background(), testIdentity(f), Message{
		To: "r@example.com\r\nBcc: evil@example.com", Subject: "x", Plain: "x", HTML: "x",
		MessageID: UnstampedMessageID("agentmail.test"), FromName: "n",
	}); err == nil {
		t.Error("a CRLF in the recipient must be rejected (header injection)")
	}
	if err := SendAs(context.Background(), testIdentity(f), Message{
		To: "r@example.com", Subject: "x\r\nBcc: evil@example.com", Plain: "x", HTML: "x",
		MessageID: UnstampedMessageID("agentmail.test"), FromName: "n",
	}); err == nil {
		t.Error("a CRLF in the subject must be rejected (header injection)")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessions != 0 {
		t.Errorf("rejected sends must not dial/deliver (sessions=%d)", f.sessions)
	}
}

// TestImplicitTLSPortConvention — the TLS policy branch is pure port
// convention: 465 (the config default) is implicit TLS, everything else is
// a plain dial + opportunistic STARTTLS.
func TestImplicitTLSPortConvention(t *testing.T) {
	if !implicitTLS(465) {
		t.Error("port 465 must select implicit TLS (the config default)")
	}
	for _, p := range []int{25, 587, 1025, 2525} {
		if implicitTLS(p) {
			t.Errorf("port %d must NOT select implicit TLS", p)
		}
	}
}

// TestSendAsStartTLSUpgrade — a plain dial (non-465 port) against a server
// that offers STARTTLS: the client upgrades, completes the session over
// TLS, and the message arrives. The handshake verifies the server
// certificate (the test trusts the fake's self-signed one via the same
// override the notifier uses).
func TestSendAsStartTLSUpgrade(t *testing.T) {
	f, pool := startFakeAgentSMTPTLS(t, true)
	tlsConfigOverride = &tls.Config{RootCAs: pool}
	defer func() { tlsConfigOverride = nil }()

	err := SendAs(context.Background(), testIdentity(f), Message{
		To: "r@example.com", Subject: "tls", Plain: "x", HTML: "<p>x</p>",
		MessageID: UnstampedMessageID("agentmail.test"), FromName: "n",
	})
	if err != nil {
		t.Fatalf("SendAs over STARTTLS: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.tlsUpgraded {
		t.Fatal("the server completed no TLS handshake — the client did not upgrade")
	}
	if f.sessions != 1 || f.data == "" {
		t.Fatalf("the message did not arrive over TLS (sessions=%d data=%q)", f.sessions, f.data)
	}
}

// selfSignedLoopbackCert builds a self-signed certificate valid for
// 127.0.0.1 (IP SAN) plus a root pool trusting it (the notifier's same
// helper shape).
func selfSignedLoopbackCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

// testConfig is a configured agent-mail section for the host-resolution
// tests.
func testConfig() config.AgentMail {
	return config.AgentMail{
		Enabled: true, Provider: "mailcow", BaseURL: "https://mail.example.com",
		APIKey: "k", Domain: "example.com", SmtpPort: 465, ImapPort: 993,
	}
}

func TestHostResolution(t *testing.T) {
	c := testConfig()
	if got := SmtpHostFor(c); got != "mail.example.com" {
		t.Errorf("SmtpHostFor(blank) = %q, want the base URL's host", got)
	}
	c.SmtpHost = "smtp.example.com"
	if got := SmtpHostFor(c); got != "smtp.example.com" {
		t.Errorf("SmtpHostFor(set) = %q", got)
	}
	if got := ImapHostFor(c); got != "mail.example.com" {
		t.Errorf("ImapHostFor(blank) = %q", got)
	}
	if got := SmtpPortFor(config.AgentMail{BaseURL: "https://x"}); got != 465 {
		t.Errorf("SmtpPortFor(0) = %d, want the 465 default", got)
	}
	if got := SmtpPortFor(config.AgentMail{BaseURL: "https://x", SmtpPort: 587}); got != 587 {
		t.Errorf("SmtpPortFor(587) = %d", got)
	}
	// A base URL with an explicit port must NOT leak the port into the
	// fallback host (mailcow behind a reverse proxy on a non-standard
	// port): the dial target is host:IMAP-port, not "host:proxy-port".
	c.BaseURL = "http://mail.example.com:8080"
	c.SmtpHost = "" // unset again: this case exercises the FALLBACK, not the explicit field
	if got := SmtpHostFor(c); got != "mail.example.com" {
		t.Errorf("SmtpHostFor(ported base URL) = %q, want the host without the port", got)
	}
	if got := ImapHostFor(c); got != "mail.example.com" {
		t.Errorf("ImapHostFor(ported base URL) = %q, want the host without the port", got)
	}
}

// ---- DATA-stream dot stuffing (RFC 5321) ----

// TestSendAsDotStuffedWire — RFC 5321 at the wire: the net/smtp client
// dot-stuffs the DATA stream it writes (measured: a 3-dot leading line
// arrives at the server as 4 dots, a 1-dot line as 2), so
// buildMultipart stays UNSTUFFED — stuffing there would double-stuff
// (a 3-dot line would arrive as 5). The pin: a dot-leading body line
// arrives doubled, a mid-line dot stays, and no line of the message is
// ever exactly one dot (the shape that would end the DATA stream early
// and truncate the message on the server).
func TestSendAsDotStuffedWire(t *testing.T) {
	f := startFakeAgentSMTP(t, true)
	plain := "...continued\nplain line\n. leading dot"
	err := SendAs(context.Background(), testIdentity(f), Message{
		To:        "r@example.com",
		Subject:   "dots",
		Plain:     plain,
		HTML:      "<p>. mid-line dot stays</p>",
		MessageID: UnstampedMessageID("agentmail.test"),
		FromName:  "n",
	})
	if err != nil {
		t.Fatalf("SendAs: %v", err)
	}
	f.mu.Lock()
	d := f.data
	f.mu.Unlock()
	// Both dot-leading lines arrive doubled — exactly one stuffing pass.
	if !strings.Contains(d, "\r\n"+strings.Repeat(".", 4)+"continued\r\nplain line\r\n"+strings.Repeat(".", 2)+" leading dot\r\n") {
		t.Errorf("the dot-leading body lines must arrive dot-stuffed on the wire in:\n%s", d)
	}
	// A mid-line dot is content, not framing.
	if !strings.Contains(d, "<p>. mid-line dot stays</p>") {
		t.Errorf("a mid-line dot must not be stuffed in:\n%s", d)
	}
	// No bare one-dot line anywhere (the early-terminator shape).
	if strings.Contains(d, "\r\n.\r\n") {
		t.Errorf("a bare dot line was found on the wire (DATA would end early):\n%s", d)
	}
}

// ---- attachments (the send-side counterpart of the inbound Attachment) ----

// TestSendAsWithAttachments — a message with attachments rides the wire as
// multipart/mixed (the body's multipart/alternative nested first, then one
// base64 part per file), and the INBOUND parser (parseIMAPMessage — the
// same function that wakes the agent from a reply) reads it all back: the
// body + every attachment's name, type, and payload. The send and receive
// halves are pinned against each other the way the routing stamp is.
func TestSendAsWithAttachments(t *testing.T) {
	f := startFakeAgentSMTP(t, true)
	conv := "0123456789abcdef01234567"
	md := "Find the crop attached."
	// A payload that would be ambiguous or fatal as raw DATA: NUL bytes,
	// a leading-dot line, and a bare LF — proves the part is genuinely
	// base64 (raw, the dot line could end the DATA stream early).
	binary := []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0xff, 0xfe, '\n', '.', '\r', '.'}
	err := SendAs(context.Background(), testIdentity(f), Message{
		To:        "r@example.com",
		Subject:   "Crop",
		Plain:     md,
		HTML:      RenderHTML(md),
		MessageID: StampedMessageID(conv, "agentmail.test"),
		FromName:  "Alice's bevin",
		Attachments: []OutboundAttachment{
			{Name: "crop.png", Data: binary},
			{Name: "notes.txt", Data: []byte("remember the milk\n")},
		},
	})
	if err != nil {
		t.Fatalf("SendAs: %v", err)
	}
	f.mu.Lock()
	d := f.data
	f.mu.Unlock()
	if !strings.Contains(d, "Content-Type: multipart/mixed; boundary=") {
		t.Errorf("the envelope must be multipart/mixed in:\n%s", d)
	}
	if !strings.Contains(d, "Content-Type: multipart/alternative; boundary=") {
		t.Errorf("the body must be the nested multipart/alternative in:\n%s", d)
	}
	// crop.png is an image: it is promoted to a CID-embeddable INLINE part
	// under the multipart/related wrapper (RFC 2387) — the model's
	// markdown can reference it as ![alt](cid:crop@bevin.local); the
	// non-image notes.txt keeps the classic attachment disposition.
	if !strings.Contains(d, "Content-Type: multipart/related; boundary=") {
		t.Errorf("an image attachment must ride a multipart/related wrapper in:\n%s", d)
	}
	for _, want := range []string{
		"Content-Type: image/png",
		"Content-Type: text/plain",
		"Content-ID: <crop@bevin.local>",
		`Content-Disposition: inline; filename="crop.png"`,
		`Content-Disposition: attachment; filename="notes.txt"`,
		"Content-Transfer-Encoding: base64",
	} {
		if !strings.Contains(d, want) {
			t.Errorf("missing %q in:\n%s", want, d)
		}
	}
	if strings.Contains(d, "\x00") {
		t.Error("raw binary must not reach the wire (the attachment is base64)")
	}
	// CRLF discipline across the whole message (the base64 lines included).
	if i := strings.Index(d, "\n"); i >= 0 && d[i-1] != '\r' {
		t.Error("a bare LF was found on the wire (CRLF required)")
	}
	// Round-trip: the inbound parser reads the wire bytes back.
	in, err := parseIMAPMessage(1, []byte(d))
	if err != nil {
		t.Fatalf("the inbound parser must parse bevin's own sent bytes: %v", err)
	}
	if in.Subject != "Crop" {
		t.Errorf("the round-trip subject = %q", in.Subject)
	}
	if !strings.Contains(in.PlainText, "Find the crop attached.") {
		t.Errorf("the round-trip body = %q", in.PlainText)
	}
	if len(in.Attachments) != 2 {
		t.Fatalf("the round-trip must see both attachments (saw %d: %+v)", len(in.Attachments), in.Attachments)
	}
	if in.Attachments[0].Name != "crop.png" || in.Attachments[0].MediaType != "image/png" || string(in.Attachments[0].ImageData) != string(binary) {
		t.Errorf("round-trip attachment 0 = %+v — want crop.png / image/png / the original bytes", in.Attachments[0])
	}
	if in.Attachments[1].Name != "notes.txt" || in.Attachments[1].TextData != "remember the milk\n" {
		t.Errorf("round-trip attachment 1 = %+v — want notes.txt with its decoded text", in.Attachments[1])
	}
}

// TestSendAsNonASCIIAttachmentName — a non-ASCII filename rides an RFC 2231
// extended parameter (the header line stays ASCII), and the inbound parser
// (mime.ParseMediaType) recovers the name.
func TestSendAsNonASCIIAttachmentName(t *testing.T) {
	f := startFakeAgentSMTP(t, true)
	err := SendAs(context.Background(), testIdentity(f), Message{
		To:        "r@example.com",
		Subject:   "s",
		Plain:     "b",
		HTML:      "<p>b</p>",
		MessageID: UnstampedMessageID("agentmail.test"),
		FromName:  "n",
		Attachments: []OutboundAttachment{
			{Name: "résumé-crop.png", Data: []byte("x")},
		},
	})
	if err != nil {
		t.Fatalf("SendAs: %v", err)
	}
	f.mu.Lock()
	d := f.data
	f.mu.Unlock()
	if !strings.Contains(d, "filename*=utf-8''") {
		t.Errorf("a non-ASCII filename must ride an RFC 2231 parameter in:\n%s", d)
	}
	in, err := parseIMAPMessage(1, []byte(d))
	if err != nil {
		t.Fatalf("the inbound parser must parse the message: %v", err)
	}
	if len(in.Attachments) != 1 || in.Attachments[0].Name != "résumé-crop.png" {
		t.Errorf("the round-trip must recover the non-ASCII name (got %+v)", in.Attachments)
	}
}

// TestSendAsRejectsBadAttachmentName — a filename is a header value: blank
// or control-carrying names are rejected BEFORE the dial (a CRLF in a
// filename would inject headers into the part).
func TestSendAsRejectsBadAttachmentName(t *testing.T) {
	f := startFakeAgentSMTP(t, true)
	for _, name := range []string{"", "a\r\nBcc: evil@example.com"} {
		err := SendAs(context.Background(), testIdentity(f), Message{
			To:        "r@example.com",
			Subject:   "s",
			Plain:     "b",
			HTML:      "b",
			MessageID: UnstampedMessageID("agentmail.test"),
			FromName:  "n",
			Attachments: []OutboundAttachment{
				{Name: name, Data: []byte("x")},
			},
		})
		if err == nil {
			t.Errorf("an attachment named %q must be rejected (no name / header injection)", name)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessions != 0 {
		t.Errorf("rejected sends must not dial/deliver (sessions=%d)", f.sessions)
	}
}

func TestAttachmentMIMEType(t *testing.T) {
	cases := map[string]string{
		"a.png":                "image/png",
		"b.JPG":                "image/jpeg",
		"c.jpeg":               "image/jpeg",
		"d.gif":                "image/gif",
		"e.webp":               "image/webp",
		"f.txt":                "text/plain",
		"g.md":                 "text/plain",
		"h.bin":                "application/octet-stream",
		"noext":                "application/octet-stream",
		"deep/nested/name.png": "image/png",
	}
	for name, want := range cases {
		if got := attachmentMIMEType(name); got != want {
			t.Errorf("attachmentMIMEType(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestSendAsImagesOnlyRelatedEnvelope — a message whose attachments are
// ALL images: the envelope is the multipart/related wrapper ITSELF (no
// multipart/mixed — there is no non-image attachment to mix with), every
// image part carries its deterministic Content-ID + the inline
// disposition, and the inbound parser still round-trips all of them
// (disposition-agnostic descent).
func TestSendAsImagesOnlyRelatedEnvelope(t *testing.T) {
	f := startFakeAgentSMTP(t, true)
	photos := []OutboundAttachment{
		{Name: "GAGAKU.png", Data: []byte("png-one")},
		{Name: "photo.png", Data: []byte("png-two")},
		{Name: "photo-2.png", Data: []byte("png-three")},
	}
	err := SendAs(context.Background(), testIdentity(f), Message{
		To:          "r@example.com",
		Subject:     "options",
		Plain:       "see the photos",
		HTML:        RenderHTML("| a | b |\n| - | - |\n| x | ![g](cid:gagaku@bevin.local) |"),
		MessageID:   UnstampedMessageID("agentmail.test"),
		FromName:    "n",
		Attachments: photos,
	})
	if err != nil {
		t.Fatalf("SendAs: %v", err)
	}
	f.mu.Lock()
	d := f.data
	f.mu.Unlock()
	if !strings.Contains(d, "Content-Type: multipart/related; boundary=") {
		t.Errorf("an all-image message must be a multipart/related envelope in:\n%s", d)
	}
	if strings.Contains(d, "multipart/mixed") {
		t.Errorf("an all-image message must carry no multipart/mixed in:\n%s", d)
	}
	// The deterministic CIDs — including that photo-2.png maps to
	// photo-2@bevin.local WITHOUT a collision suffix (only the literal
	// duplicate photo.png would get one).
	for _, want := range []string{
		"Content-ID: <gagaku@bevin.local>",
		"Content-ID: <photo@bevin.local>",
		"Content-ID: <photo-2@bevin.local>",
	} {
		if !strings.Contains(d, want) {
			t.Errorf("missing %q in:\n%s", want, d)
		}
	}
	if strings.Contains(d, "Content-Disposition: attachment;") {
		t.Errorf("an all-image message must carry no attachment disposition in:\n%s", d)
	}
	// Round-trip: the inbound parser sees all three, payloads intact.
	in, err := parseIMAPMessage(1, []byte(d))
	if err != nil {
		t.Fatalf("the inbound parser must parse the related envelope: %v", err)
	}
	if len(in.Attachments) != 3 {
		t.Fatalf("the round-trip must see all three images (saw %d: %+v)", len(in.Attachments), in.Attachments)
	}
	for i, want := range []string{"GAGAKU.png", "photo.png", "photo-2.png"} {
		if in.Attachments[i].Name != want || in.Attachments[i].MediaType != "image/png" || len(in.Attachments[i].ImageData) == 0 {
			t.Errorf("round-trip attachment %d = %+v — want %s / image/png / payload", i, in.Attachments[i], want)
		}
	}
}

// TestCIDFor pins the deterministic Content-ID mapping (the model computes
// the cid: URI for its markdown from this rule — the send_agent_mail tool
// description documents it): extension stripped, lower-cased, non-
// [a-z0-9._] runs collapsed to hyphens, the @bevin.local domain, and a
// positional suffix for duplicate names in one message.
func TestCIDFor(t *testing.T) {
	cases := []struct {
		name, want string
	}{
		{"GAGAKU.png", "gagaku@bevin.local"},
		{"My Photo (1).JPG", "my-photo-1@bevin.local"},
		{"noext", "noext@bevin.local"},
		{"deep/nested/name.png", "name@bevin.local"},
		{"....png", "image@bevin.local"},
		{"with.dots_and-dashes.png", "with.dots_and-dashes@bevin.local"},
	}
	for _, tc := range cases {
		if got := cidFor(tc.name, map[string]bool{}); got != tc.want {
			t.Errorf("cidFor(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
	// Duplicate names in one message: positional suffix in attachment
	// order (photo, photo-2) — deterministic, so still computable.
	used := map[string]bool{}
	if a := cidFor("photo.png", used); a != "photo@bevin.local" {
		t.Errorf("first photo.png = %q, want photo@bevin.local", a)
	}
	if b := cidFor("photo.png", used); b != "photo-2@bevin.local" {
		t.Errorf("second photo.png = %q, want photo-2@bevin.local", b)
	}
}

func TestBase64Wrapped(t *testing.T) {
	out := base64Wrapped(make([]byte, 0))
	if out != "" {
		t.Errorf("an empty payload must render empty, got %q", out)
	}
	payload := make([]byte, 1000)
	for i := range payload {
		payload[i] = byte(i)
	}
	w := base64Wrapped(payload)
	dec, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(w, "\r\n", ""))
	if err != nil {
		t.Fatalf("the wrapped output must be valid base64: %v", err)
	}
	if string(dec) != string(payload) {
		t.Fatal("the wrapped output must decode back to the payload")
	}
	for _, line := range strings.Split(w, "\r\n") {
		if len(line) > 76 {
			t.Fatalf("a base64 line exceeds 76 characters: %d", len(line))
		}
		if strings.HasPrefix(line, ".") {
			t.Fatal("a base64 line must not start with a dot (the DATA terminator)")
		}
	}
}

// TestTextFromHTML — the body_html mode's plain part: a readable plain
// rendering of the raw HTML (derived for text-only clients — a text
// client must never see the HTML source). Contract: entities
// unescape, script/style content never surfaces (markup-shaped content
// inside a script is raw text to the scanner — the drop cannot be
// fooled by it), tables render as tab-separated cells on one line per
// row, and malformed input still yields the text (no panic).
func TestTextFromHTML(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"empty", "", ""},
		{"plain text", "Hello world", "Hello world"},
		{"paragraphs get a blank line", "<p>Hello</p><p>World</p>", "Hello\n\nWorld"},
		{"br breaks the line", "line1<br>line2", "line1\nline2"},
		{"entities unescape", "Fish &amp; Chips &lt;the place&gt; &quot;quoted&quot; &#39;single&#39;",
			"Fish & Chips <the place> \"quoted\" 'single'"},
		{"nbsp is a space", "a&nbsp;b", "a b"},
		{"script content never surfaces", "<p>hi</p><script>var x = \"<p>nope</p>\";</script><p>bye</p>", "hi\n\nbye"},
		{"style content never surfaces", "<style>.x{color:red}</style><p>text</p>", "text"},
		{"skip inside a block", "<div><p>a</p><script>bad</script></div><p>b</p>", "a\n\nb"},
		{"table rows are tab-separated lines",
			"<table><tr><td>name</td><td>price</td></tr><tr><td>gagaku</td><td>$17.99</td></tr></table>",
			"name\tprice\ngagaku\t$17.99"},
		{"th cells too", "<table><tr><th>a</th><th>b</th></tr><tr><td>1</td><td>2</td></tr></table>", "a\tb\n1\t2"},
		{"malformed recovers", "<p>unclosed <b>bold</p><p>fine", "unclosed bold\n\nfine"},
		{"untokenizable returns the source", string([]byte{0xFF}), string([]byte{0xFF})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := TextFromHTML(tc.in); got != tc.want {
				t.Errorf("TextFromHTML(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
