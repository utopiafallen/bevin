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
	"mime"
	"net"
	"net/smtp"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"golang.org/x/net/html"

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

// OutboundAttachment is one file attached to an outbound message (the
// send-side twin of the inbound Attachment in receive.go): the filename
// the recipient sees + the raw content. Presentation — MIME type,
// transfer encoding, filename header form — is the data plane's; the
// seam (the server's send path) hands raw bytes + name.
type OutboundAttachment struct {
	Name string
	Data []byte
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
	// Attachments, in order: image/* ones ride as CID-embeddable inline
	// parts (a multipart/related wrapper around the alternative — the
	// model's markdown can reference them with ![alt](cid:<value>),
	// value = cidFor the name), the rest as classic Content-Disposition:
	// attachment parts under the multipart/mixed envelope; none = the
	// classic multipart/alternative-only message.
	Attachments []OutboundAttachment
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
	for i, att := range m.Attachments {
		if att.Name == "" {
			return fmt.Errorf("agent mail: attachment %d has no filename", i+1)
		}
		if !email.NoControl(att.Name) {
			return fmt.Errorf("agent mail: attachment %d's filename contains control characters (a CRLF there would inject headers)", i+1)
		}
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
// The message is NOT dot-stuffed here: the net/smtp client stuffs the
// DATA stream it writes (RFC 5321), so stuffing here would double-stuff
// (TestSendAsDotStuffedWire pins the wire-level guarantee — a dot-leading
// body line arrives at the server doubled, never bare).
// With no attachments the output is the classic multipart/alternative
// message (byte-identical to the pre-attachment shape — attachmentless
// sends are unperturbed); with attachments the envelope becomes
// multipart/mixed: the alternative first (the body is what a client —
// and bevin's own inbound parser — reads as the message), then one
// base64 part per attachment. With at least one image/* attachment the
// alternative is wrapped in a multipart/related (RFC 2387) alongside
// the image parts, which carry deterministic Content-IDs (cidFor) the
// markdown body can reference with cid: URIs (goldmark renders
// ![alt](cid:x) to <img src="cid:x">) and the inline disposition. The
// inbound parser round-trips the new shape untouched: it descends ANY
// multipart/* subtype and records every non-text part regardless of
// Content-Disposition (TestSendAsWithAttachments pins the round-trip).
func buildMultipart(id Identity, m Message, mid string) []byte {
	fromName := strings.ReplaceAll(m.FromName, `"`, "'")
	from := fmt.Sprintf("%q <%s>", fromName, id.Address)
	headers := "From: " + from + "\r\n" +
		"To: " + m.To + "\r\n" +
		"Reply-To: <" + id.Address + ">\r\n" +
		"Subject: " + encodeHeader(m.Subject) + "\r\n" +
		"Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n" +
		"Message-ID: " + mid + "\r\n" +
		"MIME-Version: 1.0\r\n"
	altBoundary := "bevin-" + randHex(8)
	alternative := "--" + altBoundary + "\r\n" +
		"Content-Type: text/plain; charset=UTF-8\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n" +
		"\r\n" + toCRLF(m.Plain) + "\r\n" +
		"--" + altBoundary + "\r\n" +
		"Content-Type: text/html; charset=UTF-8\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n" +
		"\r\n" + toCRLF(m.HTML) + "\r\n" +
		"--" + altBoundary + "--\r\n"
	if len(m.Attachments) == 0 {
		return []byte(headers +
			"Content-Type: multipart/alternative; boundary=\"" + altBoundary + "\"\r\n" +
			"\r\n" + alternative)
	}
	// Split the attachments: image/* parts are promoted to CID-embeddable
	// inline images (the RFC 2387 multipart/related wrapper), the rest
	// ride as classic attachments.
	var inlines []inlineImage
	var files []OutboundAttachment
	used := map[string]bool{}
	for _, att := range m.Attachments {
		if strings.HasPrefix(attachmentMIMEType(att.Name), "image/") {
			inlines = append(inlines, inlineImage{att: att, cid: cidFor(att.Name, used)})
		} else {
			files = append(files, att)
		}
	}
	if len(inlines) == 0 {
		// No images: the classic flat multipart/mixed (byte-identical to
		// the pre-CID shape — attachment-only sends are unperturbed).
		outer := "bevin-" + randHex(8)
		var b strings.Builder
		b.WriteString(headers)
		b.WriteString("Content-Type: multipart/mixed; boundary=\"" + outer + "\"\r\n")
		b.WriteString("\r\n")
		b.WriteString("--" + outer + "\r\n")
		b.WriteString("Content-Type: multipart/alternative; boundary=\"" + altBoundary + "\"\r\n")
		b.WriteString("\r\n")
		b.WriteString(alternative)
		for _, att := range files {
			b.WriteString("--" + outer + "\r\n")
			b.WriteString("Content-Type: " + attachmentMIMEType(att.Name) + "\r\n")
			b.WriteString("Content-Disposition: attachment; " + filenameParam(att.Name) + "\r\n")
			b.WriteString("Content-Transfer-Encoding: base64\r\n")
			b.WriteString("\r\n")
			b.WriteString(base64Wrapped(att.Data))
		}
		b.WriteString("--" + outer + "--\r\n")
		return []byte(b.String())
	}
	// At least one image: the related wrapper — the alternative FIRST
	// (RFC 2387: the part that references the others), then one part per
	// image with its deterministic Content-ID and the inline disposition
	// (the client renders it in the body; the filename stays, so it is
	// still a savable file; an UNreferenced image shows at the end of the
	// body in most clients — the recipient still sees the photo even if
	// the HTML table does not render).
	relatedBoundary := "bevin-" + randHex(8)
	var r strings.Builder
	r.WriteString("--" + relatedBoundary + "\r\n")
	r.WriteString("Content-Type: multipart/alternative; boundary=\"" + altBoundary + "\"\r\n")
	r.WriteString("\r\n")
	r.WriteString(alternative)
	for _, in := range inlines {
		r.WriteString("--" + relatedBoundary + "\r\n")
		r.WriteString("Content-Type: " + attachmentMIMEType(in.att.Name) + "\r\n")
		r.WriteString("Content-ID: <" + in.cid + ">\r\n")
		r.WriteString("Content-Disposition: inline; " + filenameParam(in.att.Name) + "\r\n")
		r.WriteString("Content-Transfer-Encoding: base64\r\n")
		r.WriteString("\r\n")
		r.WriteString(base64Wrapped(in.att.Data))
	}
	r.WriteString("--" + relatedBoundary + "--\r\n")
	if len(files) == 0 {
		// Images only: the related wrapper IS the envelope (there is no
		// non-image attachment to mix with).
		return []byte(headers +
			"Content-Type: multipart/related; boundary=\"" + relatedBoundary + "\"\r\n" +
			"\r\n" + r.String())
	}
	// Images + files: the mixed envelope, the related wrapper first.
	outer := "bevin-" + randHex(8)
	var b strings.Builder
	b.WriteString(headers)
	b.WriteString("Content-Type: multipart/mixed; boundary=\"" + outer + "\"\r\n")
	b.WriteString("\r\n")
	b.WriteString("--" + outer + "\r\n")
	b.WriteString("Content-Type: multipart/related; boundary=\"" + relatedBoundary + "\"\r\n")
	b.WriteString("\r\n")
	b.WriteString(r.String())
	for _, att := range files {
		b.WriteString("--" + outer + "\r\n")
		b.WriteString("Content-Type: " + attachmentMIMEType(att.Name) + "\r\n")
		b.WriteString("Content-Disposition: attachment; " + filenameParam(att.Name) + "\r\n")
		b.WriteString("Content-Transfer-Encoding: base64\r\n")
		b.WriteString("\r\n")
		b.WriteString(base64Wrapped(att.Data))
	}
	b.WriteString("--" + outer + "--\r\n")
	return []byte(b.String())
}

// inlineImage is one image attachment promoted to a CID-embeddable part
// (RFC 2387): the attachment + its deterministic Content-ID.
type inlineImage struct {
	att OutboundAttachment
	cid string // the Content-ID value WITHOUT the <> angle brackets
}

// cidFor derives the Content-ID value for one inline image attachment:
// the filename minus its extension, lower-cased, runs of non-[a-z0-9._]
// collapsed to single hyphens, + the fixed "@bevin.local" domain (a
// msg-id-shaped value — RFC 5322 wants the local@domain form for
// Content-IDs, and clients match the raw value of a cid: URI against
// exactly this string). The mapping is DETERMINISTIC from the filename,
// so the model computes it from the attachment path it passed (the
// send_agent_mail tool description documents the rule); duplicate names
// in one message (two photo.png) get a positional suffix in attachment
// order (photo, photo-2) — deterministic as well.
func cidFor(name string, used map[string]bool) string {
	base := strings.ToLower(filepath.Base(name))
	base = strings.TrimSuffix(base, filepath.Ext(base))
	var b strings.Builder
	lastHyphen := false
	for _, r := range base {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_':
			b.WriteRune(r)
			lastHyphen = false
		default:
			if !lastHyphen {
				b.WriteRune('-')
			}
			lastHyphen = true
		}
	}
	slug := strings.Trim(b.String(), "-.")
	if slug == "" {
		slug = "image"
	}
	cid := slug + "@bevin.local"
	for i := 2; used[cid]; i++ {
		cid = fmt.Sprintf("%s-%d@bevin.local", slug, i)
	}
	used[cid] = true
	return cid
}

// attachmentMIMEType resolves an attachment's Content-Type from its
// filename. The curated floor map wins for the types the pipeline
// depends on (the inbound parser retains image/* payloads by TYPE — a
// misfiled .webp would lose its payload on the reply round-trip); the
// stdlib extension table covers the rest (params stripped — charset and
// friends are presentation this message does not need); unknown
// extensions present as application/octet-stream (every client offers
// to open/save it, and the payload still round-trips by size).
var attachmentMIMEFloor = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".txt":  "text/plain",
	".md":   "text/plain",
}

func attachmentMIMEType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if t, ok := attachmentMIMEFloor[ext]; ok {
		return t
	}
	if t := mime.TypeByExtension(ext); t != "" {
		if i := strings.IndexByte(t, ';'); i >= 0 {
			t = strings.TrimSpace(t[:i])
		}
		return t
	}
	return "application/octet-stream"
}

// filenameParam renders an attachment's filename for the part header.
// Printable ASCII without quotes or backslashes rides a plain quoted
// string; anything else (non-ASCII, quote, backslash) is an RFC 2231
// extended parameter — the header line stays ASCII (raw non-ASCII in a
// header parameter is where fragile relays break), and mime.ParseMedia-
// Type decodes it back (bevin's inbound parser included). Control
// characters never reach here (SendAs rejects them).
func filenameParam(name string) string {
	for _, r := range name {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' {
			return "filename*=utf-8''" + rfc2231Escape(name)
		}
	}
	return `filename="` + name + `"`
}

// rfc2231Escape percent-encodes a string as UTF-8 for an RFC 2231
// extended parameter value (the unreserved set stays raw, %XX uppercase).
func rfc2231Escape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			strings.IndexByte("!#$&+^-_`.", byte(r)) >= 0 {
			b.WriteRune(r)
			continue
		}
		for _, c := range []byte(string(r)) {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// base64Wrapped renders a part body as RFC 2045 base64: 76-character
// CRLF-terminated lines. The base64 alphabet has no ".", so a line can
// never start with one — the DATA stream's terminator ("<CRLF>.<CRLF>")
// stays unambiguous no matter what the file contains.
func base64Wrapped(data []byte) string {
	enc := base64.StdEncoding.EncodeToString(data)
	var b strings.Builder
	for len(enc) > 0 {
		n := 76
		if len(enc) < n {
			n = len(enc)
		}
		b.WriteString(enc[:n])
		b.WriteString("\r\n")
		enc = enc[n:]
	}
	return b.String()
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
// "routed... via %s" — the forensic field).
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

// ---- raw HTML → text (the body_html mode's plain part) ----

// textSkip: elements whose content is code or metadata, not message
// text — dropped wholesale. script and style first: their content is
// RAW TEXT to the scanner, so a <script> containing "<p>" never reaches
// the walk as a tag (and the drop cannot be fooled by markup-shaped
// content).
var textSkip = map[string]bool{
	"script": true, "style": true, "head": true, "title": true, "template": true,
}

// textBlockDouble: a closing tag ends the plain text in a blank line
// (paragraph-level: the reader's eye needs the gap).
var textBlockDouble = map[string]bool{
	"p": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"ul": true, "ol": true, "dl": true, "blockquote": true, "pre": true,
	"table": true, "section": true, "article": true, "figure": true,
}

// textBlockSingle: a closing tag ends in one newline (block-level, no
// paragraph gap — table rows and list items break singly; the row's
// cells already separate by tab).
var textBlockSingle = map[string]bool{
	"div": true, "li": true, "dt": true, "dd": true, "tr": true,
	"header": true, "footer": true, "main": true, "nav": true,
	"aside": true, "form": true, "fieldset": true, "figcaption": true,
}

// TextFromHTML derives the text/plain part for a raw-HTML send (the
// send path's body_html mode): a readable plain rendering of the
// model's HTML — enough for a text-only client to read the message,
// never a lossless conversion. The walk is over x/net/html's token
// stream (the stdlib-grade scanner, not a hand-rolled parser): the
// scanner decodes character references as it goes, skip elements are
// dropped wholesale, block ends become line breaks, and table cells
// ride on one line per row, tab-separated (the internal tabs are the
// column boundaries; the row-start tab is dropped as indent). A
// tokenization error with no output returns the source verbatim — the
// render-fallback philosophy: the recipient still gets the text.
func TextFromHTML(source string) string {
	z := html.NewTokenizer(strings.NewReader(source))
	var raw strings.Builder
	skipTag, skipDepth := "", 0
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		tok := z.Token()
		switch tt {
		case html.StartTagToken:
			if skipDepth > 0 {
				if tok.Data == skipTag { // a nested same-named element
					skipDepth++
				}
				continue
			}
			switch {
			case textSkip[tok.Data]:
				skipTag, skipDepth = tok.Data, 1
			case tok.Data == "br":
				raw.WriteString("\n")
			case tok.Data == "hr":
				raw.WriteString("\n\n")
			case tok.Data == "td" || tok.Data == "th":
				raw.WriteString("\t")
			case tok.Data == "table":
				raw.WriteString("\n")
			}
		case html.EndTagToken:
			if skipDepth > 0 {
				if tok.Data == skipTag {
					skipDepth--
					if skipDepth == 0 {
						skipTag = ""
					}
				}
				continue
			}
			switch {
			case textBlockDouble[tok.Data]:
				raw.WriteString("\n\n")
			case textBlockSingle[tok.Data]:
				raw.WriteString("\n")
			}
		case html.TextToken:
			if skipDepth == 0 {
				raw.WriteString(tok.Data)
			}
		}
	}
	out := cleanHTMLText(raw.String())
	if z.Err() != nil && strings.TrimSpace(out) == "" {
		return source
	}
	return out
}

// cleanHTMLText normalizes the walk's raw output: &nbsp; (decoded to
// U+00A0 by the scanner) is a space, row-start indent is dropped (a
// cell's leading tab marks the row start — the INTERNAL tabs are the
// column boundaries), in-cell space runs collapse to one, and at most
// one blank line separates blocks (no leading or trailing blanks).
func cleanHTMLText(s string) string {
	s = strings.ReplaceAll(s, "\u00A0", " ")
	var b strings.Builder
	prevBlank := true // leading blank lines are dropped
	for _, ln := range strings.Split(s, "\n") {
		ln = strings.TrimRight(ln, " \t")
		if strings.TrimSpace(ln) == "" {
			if !prevBlank {
				b.WriteString("\n\n")
				prevBlank = true
			}
			continue
		}
		if !prevBlank {
			b.WriteString("\n")
		}
		ln = strings.TrimLeft(ln, " \t")
		for strings.Contains(ln, "  ") {
			ln = strings.ReplaceAll(ln, "  ", " ")
		}
		b.WriteString(ln)
		prevBlank = false
	}
	return strings.TrimRight(b.String(), "\n")
}
