package agentmail

// Stage 2 — the DATA PLANE send path. The control plane (Provider) makes
// the mailbox exist; this file sends through it with plain SMTP against
// the hosts the Identity names, so it is provider-agnostic: nothing here
// knows mailcow (or any other provider) exists.
//
// The session is driven manually (not net/smtp's SendMail, which has the
// same two shortcomings as in internal/email: it never upgrades to STARTTLS
// and its dial ignores the context). The TLS policy follows the port
// convention: port 465 (the config default) speaks IMPLICIT TLS from the
// first byte; any other port dials plain and upgrades opportunistically
// when the server offers STARTTLS (a plain relay's traffic is still
// encrypted in transit; a server without STARTTLS is tolerated). AUTH is
// ALWAYS required — the agent mailbox must authenticate as itself; bevin
// never sends anonymously (a relay that refuses the agent's credentials is
// a misconfiguration to surface, not a fallback to plaintext-anonymous).
//
// The conversation routing stamp (so stage 3 can route a reply back to
// the conversation that sent the mail): the Message-ID carries the
// conversation id (primary), and the HTML part carries an HTML comment
// (fallback — some relays rewrite Message-IDs). Neither survives every
// relay: Gmail rewrites the REPLY's own Message-ID and strips the comment
// from the QUOTED ORIGINAL, which is why stage 3's routing also reads the
// RFC 5322 thread headers (In-Reply-To / References — see
// ConvIDFromReplyChain); the headers name the stamped original and are
// metadata a relay does not rewrite. The stamp format is the stage-3
// parser's contract; both directions are unit-tested against each other
// here.

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/smtp"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/email"
)

// tlsConfigOverride carries test-only TLS settings for the implicit-TLS /
// STARTTLS upgrade (a config trusting the test server's self-signed
// certificate); production Send leaves it nil. Same pattern as the
// notifier's tlsOverride (internal/email).
var tlsConfigOverride *tls.Config

// implicitTLS reports whether the port convention calls for implicit TLS
// (TLS from the first byte) rather than a plain dial + STARTTLS upgrade:
// 465 is the implicit-TLS submission port (the config default); every other
// port dials plain and upgrades when offered.
func implicitTLS(port int) bool { return port == 465 }

// SmtpHostFor resolves the config's SMTP host (blank = the base URL's
// host — one address, two ports, by the config layer's design).
func SmtpHostFor(c config.AgentMail) string {
	if c.SmtpHost != "" {
		return c.SmtpHost
	}
	return baseURLHost(c.BaseURL)
}

// ImapHostFor resolves the config's IMAP host (blank = the base URL's host).
func ImapHostFor(c config.AgentMail) string {
	if c.ImapHost != "" {
		return c.ImapHost
	}
	return baseURLHost(c.BaseURL)
}

// SmtpPortFor resolves the config's SMTP port (0 = the 465 implicit-TLS
// default — the config layer normally fills it in Normalize).
func SmtpPortFor(c config.AgentMail) int {
	if c.SmtpPort != 0 {
		return c.SmtpPort
	}
	return 465
}

func baseURLHost(baseURL string) string {
	if u, err := url.Parse(baseURL); err == nil && u.Hostname() != "" {
		// Hostname(), not Host: the fallback must yield the host ALONE —
		// Host carries the base URL's port (a mailcow behind a reverse
		// proxy on a non-standard port would leak "host:8080" into the
		// IMAP/SMTP dial).
		return u.Hostname()
	}
	return baseURL
}

// Message is one outbound agent-mail message (single recipient — the tool
// takes one `to` per call; multi-recipient is a future widening).
type Message struct {
	To      string // recipient (validated by SendAs)
	Subject string
	Plain   string // text/plain part (the markdown source)
	HTML    string // text/html part (RenderHTML's output, stamped)
	// MessageID is the message's Message-ID (StampedMessageID when the
	// send belongs to a conversation). Blank = SendAs generates an
	// unstamped one.
	MessageID string
	// FromName is the From header's display name (the server composes
	// "<user>'s bevin").
	FromName string
}

// SendAs sends one message as the identity's mailbox: multipart/
// alternative (text/plain + text/html), From "<FromName>" <address>,
// Reply-To the agent's own address (the send is autonomous — the user is
// not in the loop, and a reply comes back to the agent, not to the user's
// personal address). The context bounds the dial; the rest of the session
// runs to completion (an SMTP server that stops answering mid-session is
// not recoverable anyway — the notifier's same contract).
func SendAs(ctx context.Context, id Identity, m Message) error {
	if id.Address == "" || id.SmtpPass == "" {
		return fmt.Errorf("agent mail: the identity has no address or credentials")
	}
	if !email.ValidAddress(m.To) {
		return fmt.Errorf("agent mail: invalid recipient address %q (a CRLF in the recipient would inject headers into the sent message)", m.To)
	}
	if !email.NoControl(m.Subject) {
		return fmt.Errorf("agent mail: the subject contains control characters (a CRLF there would inject headers)")
	}
	if !email.NoControl(m.FromName) {
		return fmt.Errorf("agent mail: the sender display name contains control characters")
	}
	host := id.SmtpHost
	if host == "" {
		return fmt.Errorf("agent mail: the identity has no SMTP host")
	}
	port := id.SmtpPort
	if port == 0 {
		port = 465
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	d := net.Dialer{Timeout: 15 * time.Second}

	var conn net.Conn
	var err error
	if implicitTLS(port) {
		// Implicit TLS: the TLS handshake is the first thing on the wire.
		tlsCfg := &tls.Config{ServerName: host}
		if tlsConfigOverride != nil { // test-only: trust the fake's self-signed cert
			tlsCfg.RootCAs = tlsConfigOverride.RootCAs
			tlsCfg.InsecureSkipVerify = tlsConfigOverride.InsecureSkipVerify
		}
		conn, err = tls.DialWithDialer(&d, "tcp", addr, tlsCfg)
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("agent mail: dial %s: %w", addr, err)
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("agent mail: smtp handshake with %s: %w", addr, err)
	}
	defer client.Close()
	if !implicitTLS(port) {
		if ok, _ := client.Extension("STARTTLS"); ok {
			tlsCfg := &tls.Config{ServerName: host}
			if tlsConfigOverride != nil { // test-only
				tlsCfg.RootCAs = tlsConfigOverride.RootCAs
				tlsCfg.InsecureSkipVerify = tlsConfigOverride.InsecureSkipVerify
			}
			if err := client.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("agent mail: STARTTLS with %s: %w", host, err)
			}
		}
	}
	// AUTH is always required (the agent mailbox authenticates as itself —
	// bevin never sends anonymously).
	if ok, _ := client.Extension("AUTH"); !ok {
		return fmt.Errorf("agent mail: the SMTP server %s does not offer AUTH (the agent mailbox must authenticate)", host)
	}
	user := id.SmtpUser
	if user == "" {
		user = id.Address
	}
	if err := client.Auth(smtp.PlainAuth("", user, id.SmtpPass, host)); err != nil {
		return fmt.Errorf("agent mail: auth with %s: %w", host, err)
	}
	if err := client.Mail(id.Address); err != nil {
		return fmt.Errorf("agent mail: MAIL FROM: %w", err)
	}
	if err := client.Rcpt(m.To); err != nil {
		return fmt.Errorf("agent mail: RCPT TO: %w", err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("agent mail: DATA: %w", err)
	}
	mid := m.MessageID
	if mid == "" {
		mid = UnstampedMessageID(domainOf(id.Address))
	}
	if _, err := w.Write(buildMultipart(id, m, mid)); err != nil {
		return fmt.Errorf("agent mail: writing message: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("agent mail: end of DATA: %w", err)
	}
	if err := client.Quit(); err != nil {
		return fmt.Errorf("agent mail: QUIT: %w", err)
	}
	return nil
}

// buildMultipart assembles the RFC 5322 message (UTF-8, CRLF line endings
// throughout — SMTP requires CRLF on the wire, so the body parts are
// normalized too). The subject is RFC 2047-encoded when it is not plain
// ASCII; the From display name is quoted with embedded quotes flattened.
func buildMultipart(id Identity, m Message, mid string) []byte {
	boundary := "bevin-" + randHex(8)
	fromName := strings.ReplaceAll(m.FromName, `"`, "'")
	from := fmt.Sprintf("%q <%s>", fromName, id.Address)
	return []byte(
		"From: " + from + "\r\n" +
			"To: " + m.To + "\r\n" +
			"Reply-To: <" + id.Address + ">\r\n" +
			"Subject: " + encodeHeader(m.Subject) + "\r\n" +
			"Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n" +
			"Message-ID: " + mid + "\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: multipart/alternative; boundary=\"" + boundary + "\"\r\n" +
			"\r\n" +
			"--" + boundary + "\r\n" +
			"Content-Type: text/plain; charset=UTF-8\r\n" +
			"Content-Transfer-Encoding: 8bit\r\n" +
			"\r\n" + toCRLF(m.Plain) + "\r\n" +
			"--" + boundary + "\r\n" +
			"Content-Type: text/html; charset=UTF-8\r\n" +
			"Content-Transfer-Encoding: 8bit\r\n" +
			"\r\n" + toCRLF(m.HTML) + "\r\n" +
			"--" + boundary + "--\r\n",
	)
}

func toCRLF(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\n", "\r\n")
}

// encodeHeader RFC 2047-encodes a header value when it contains non-ASCII
// bytes (plain ASCII passes through unchanged) — the same helper shape as
// the notifier's (kept here so the data plane has no internal/email
// dependency for message building; address validation re-uses email's).
func encodeHeader(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?="
		}
	}
	return s
}

func randHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func domainOf(address string) string {
	if i := strings.LastIndexByte(address, '@'); i >= 0 {
		return address[i+1:]
	}
	return "bevin"
}

// ---- the conversation routing stamp (stage 3's parser contract) ----

// convIDRe is the shape of a bevin conversation id (store.newID: 24 hex).
var convIDRe = regexp.MustCompile(`^[0-9a-f]{24}$`)

// StampedMessageID builds the Message-ID for a send that belongs to a
// conversation: <bevin-<convID>-<unixnano>-<rand>@domain>. The conv id is
// the first field after the "bevin-" prefix (hex — it cannot contain the
// field separator), so the stamp parses back without ambiguity against the
// unstamped form.
func StampedMessageID(convID, domain string) string {
	return fmt.Sprintf("<bevin-%s-%d-%s@%s>", convID, time.Now().UnixNano(), randHex(4), domain)
}

// UnstampedMessageID builds a Message-ID for a send with no conversation
// (defensive: turns always carry one — see runTurn's ctx injection). It
// does NOT carry the "bevin-" prefix, so ConvIDFromMessage never
// mis-parses it.
func UnstampedMessageID(domain string) string {
	return fmt.Sprintf("<bevin-%s@%s>", randHex(16), domain)
}

// ConvIDFromMessage recovers the conversation id from a stamped
// Message-ID (the angle brackets are optional — mail clients sometimes
// strip them). It returns (_, false) for unstamped or foreign IDs.
func ConvIDFromMessage(mid string) (string, bool) {
	mid = strings.TrimSpace(strings.TrimPrefix(strings.TrimSuffix(mid, ">"), "<"))
	local := mid
	if i := strings.LastIndexByte(mid, '@'); i >= 0 {
		local = mid[:i]
	}
	rest, ok := strings.CutPrefix(local, "bevin-")
	if !ok {
		return "", false
	}
	field := rest
	if i := strings.IndexByte(rest, '-'); i >= 0 {
		field = rest[:i]
	}
	if !convIDRe.MatchString(field) {
		return "", false
	}
	return field, true
}

// ConvCommentPrefix is the HTML-comment fallback stamp (appended to the
// HTML part). Some relays rewrite Message-IDs; others strip HTML comments
// from QUOTED ORIGINALS (Gmail) — which is why the thread headers are the
// routing's real workhorse and this comment is a tertiary fallback.
const ConvCommentPrefix = "<!-- bevin-conv:"

// WithConversationStamp appends the fallback comment to the HTML part when
// the send belongs to a conversation (idempotent — an already-stamped part
// is returned unchanged).
func WithConversationStamp(html, convID string) string {
	if convID == "" || !convIDRe.MatchString(convID) {
		return html
	}
	marker := ConvCommentPrefix + convID + " -->"
	if strings.Contains(html, marker) {
		return html
	}
	return html + "\n" + marker
}

// ConvIDFromHTML recovers the conversation id from the fallback comment
// (stage 3's secondary path, when the Message-ID was rewritten).
func ConvIDFromHTML(html string) (string, bool) {
	i := strings.LastIndex(html, ConvCommentPrefix)
	if i < 0 {
		return "", false
	}
	rest := html[i+len(ConvCommentPrefix):]
	if j := strings.IndexAny(rest, " ->"); j >= 0 {
		rest = rest[:j]
	}
	rest = strings.TrimSpace(rest)
	if !convIDRe.MatchString(rest) {
		return "", false
	}
	return rest, true
}

// ConvIDFromReplyChain routes a reply to its conversation through the
// RFC 5322 thread headers — the source the two legacy paths miss on a
// real reply: the sender's client generates the reply's OWN Message-ID
// (never stamped, so ConvIDFromMessage on the reply fails), and relays
// like Gmail strip the bevin-conv comment from the QUOTED ORIGINAL (so
// ConvIDFromHTML on the reply's HTML fails — the live incident that
// dropped a reply with an image attachment). The thread headers
// (In-Reply-To, References) are metadata the relay cannot rewrite: they
// name the message the user is answering, which carries bevin's stamp.
//
// Precedence: the reply's own Message-ID first (bevin's stamps ride
// there when a relay preserved them), then In-Reply-To (the direct
// parent), then the References chain NEWEST-FIRST (the chain is
// oldest→newest; the parent is its last element, and In-Reply-To is a
// redundant restatement of it — hence tried before the walk). Foreign
// IDs in the chain (every ancestor above bevin's original) simply do
// not match the "bevin-" prefix and the walk continues. Returns the
// conv id and the source that found it (the receive log's
// "routed ... via %s" — the forensic field).
func ConvIDFromReplyChain(messageID, inReplyTo string, references []string) (convID, source string, ok bool) {
	if id, ok := ConvIDFromMessage(messageID); ok {
		return id, "message-id", true
	}
	if id, ok := ConvIDFromMessage(inReplyTo); ok {
		return id, "in-reply-to", true
	}
	for i := len(references) - 1; i >= 0; i-- {
		if id, ok := ConvIDFromMessage(references[i]); ok {
			return id, fmt.Sprintf("references[%d]", i), true
		}
	}
	return "", "", false
}

// ---- markdown → HTML (goldmark, the approved renderer) ----

// htmlRenderer is the shared goldmark instance (goldmark's Engine is safe
// for concurrent use). GFM extensions: tables, strikethrough, task lists.
// Raw HTML in the markdown is ESCAPED, not passed through (the model's
// markdown is untrusted input; the recipient's client must never render
// agent-supplied markup beyond what markdown produces).
var htmlRenderer = goldmark.New(
	goldmark.WithExtensions(extension.Table, extension.Strikethrough, extension.TaskList),
)

// RenderHTML renders markdown to the HTML fragment the email's HTML part
// carries. On a render error (effectively impossible for valid markdown)
// it falls back to the escaped source — the recipient still gets the text.
func RenderHTML(markdown string) string {
	var buf strings.Builder
	if err := htmlRenderer.Convert([]byte(markdown), &buf); err != nil {
		return htmlEscape(markdown)
	}
	return buf.String()
}

// htmlEscape is the render-fallback escaper (& < > only — the three
// characters that would change how the recipient's client parses the part).
func htmlEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
