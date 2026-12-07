package agentmail

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/textproto"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Receive path (stage 3): bevin polls each agent mailbox's INBOX and
// routes new mail back into the conversation that sent it.
//
// The transport is a minimal IMAP4rev1 client, driven manually (the same
// discipline as send.go's manual SMTP session — net/smtp's dial ignores
// context; there is no stdlib IMAP client at all). The protocol surface is
// exactly the commands one read-only pass needs: greeting, [STARTTLS],
// LOGIN, EXAMINE (the read-only SELECT — bevin never sets flags; the
// server-side UNSEEN
// set is the untouched set, and the caller's UID watermark is what keeps a
// restart from reprocessing), UID SEARCH UNSEEN, UID FETCH (BODY.PEEK[] —
// PEEK so the fetch itself sets no flags), LOGOUT. Everything above this
// layer (routing by the conversation stamp, waking the conversation) is
// the server's job.
//
// TLS follows the send path's port convention: 993 = implicit TLS from
// the first byte; any other port = plain dial + opportunistic STARTTLS
// (a relay that offers neither is the admin's to judge — the session
// proceeds plain and the choice is logged, like the SMTP side).

// Inbound is one fetched inbound message, parsed to the minimum the
// routing + wake layers need.
type Inbound struct {
	UID       uint32 // the server's UID (the watermark's currency)
	From      string // the From header (display name + address, decoded)
	Subject   string // RFC 2047-decoded
	MessageID string // the routing stamp's primary source
	Date      string // RFC3339 UTC ("" when the header is absent)
	// PlainText / HTML: the text/plain and text/html parts ("" when the
	// message has none). The wake text prefers PlainText; HTML is the
	// stamp's fallback source (the comment survives where a relay
	// rewrote the Message-ID).
	PlainText string
	HTML      string
}

// implicitTLSIMAP applies the port convention to IMAP: 993 = implicit
// TLS. (The SMTP variant in send.go uses 465 — same convention, different
// service.)
func implicitTLSIMAP(port int) bool {
	return port == 993
}

// FetchInbox runs one read-only IMAP session against the identity's
// mailbox and returns its UNSEEN messages in ascending UID order. The
// context bounds the session; a mailbox that holds a comman...[truncated]
// deadline fails the pass (the caller records it per user and retries on
// the next poll). An empty inbox returns (nil, nil) — not an error.
//
// sinceUID is the caller's UID watermark: only UNSEEN messages with a UID
// ABOVE it are fetched (the server never marks messages read, so the
// UNSEEN set only grows; the watermark is what bounds the fetch — a
// mailbox full of unread foreign mail costs one SEARCH, not N FETCHes).
// sinceUID 0 = fetch the whole UNSEEN set (the first pass for a mailbox).
func FetchInbox(ctx context.Context, id Identity, sinceUID uint32) ([]Inbound, error) {
	if id.ImapHost == "" || id.ImapPass == "" {
		return nil, fmt.Errorf("agent mail: the identity has no IMAP host or credentials")
	}
	user := id.ImapUser
	if user == "" {
		user = id.Address
	}
	port := id.ImapPort
	if port == 0 {
		port = 993
	}
	addr := net.JoinHostPort(id.ImapHost, strconv.Itoa(port))
	d := net.Dialer{Timeout: 15 * time.Second}

	var conn net.Conn
	var err error
	if implicitTLSIMAP(port) { // 993 = the IMAP convention, like 465 for SMTP
		tlsCfg := &tls.Config{ServerName: id.ImapHost}
		if tlsConfigOverride != nil { // test-only: trust the fake's self-signed cert
			tlsCfg.RootCAs = tlsConfigOverride.RootCAs
			tlsCfg.InsecureSkipVerify = tlsConfigOverride.InsecureSkipVerify
		}
		conn, err = tls.DialWithDialer(&d, "tcp", addr, tlsCfg)
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("agent mail: dial %s: %w", addr, err)
	}
	c := &imapClient{conn: conn, r: bufio.NewReader(conn), ctx: ctx}
	defer c.conn.Close()

	// The greeting: an untagged "* OK ..." line (a "* BYE" is a refusal).
	if line, _, _, err := c.readLine(); err != nil {
		return nil, fmt.Errorf("agent mail: greeting from %s: %w", addr, err)
	} else if !strings.HasPrefix(line, "* OK") && !strings.HasPrefix(line, "* PREAUTH") {
		return nil, fmt.Errorf("agent mail: the IMAP server %s did not greet OK (got %q)", addr, firstWords(line, 3))
	}

	// Opportunistic STARTTLS on a non-implicit port (the send path's
	// policy: upgrade when offered, tolerate a plain relay, log the
	// plain case — the credentials ride the wire in LOGIN either way).
	if !implicitTLSIMAP(port) {
		tag := c.tag()
		if err := c.send(tag, "STARTTLS"); err != nil {
			return nil, err
		}
		_, _, ok, serr := c.await(tag)
		if ok {
			tlsCfg := &tls.Config{ServerName: id.ImapHost}
			if tlsConfigOverride != nil { // test-only
				tlsCfg.RootCAs = tlsConfigOverride.RootCAs
				tlsCfg.InsecureSkipVerify = tlsConfigOverride.InsecureSkipVerify
			}
			tlsConn := tls.Client(conn, tlsCfg)
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				return nil, fmt.Errorf("agent mail: STARTTLS handshake with %s: %w", addr, err)
			}
			c.conn = tlsConn
			c.r = bufio.NewReader(tlsConn)
		} else if serr != nil && strings.Contains(serr.Error(), "reading the IMAP response") {
			return nil, serr // a transport failure, not a refusal
		} else {
			log.Printf("agent mail: the IMAP server %s did not accept STARTTLS — the session continues unencrypted", addr)
		}
	}

	// LOGIN (quoted arguments — the generated credential is alphanumeric
	// by construction, but quoting is correct for any character set).
	tag := c.tag()
	if err := c.send(tag, "LOGIN "+quoteIMAP(user)+" "+quoteIMAP(id.ImapPass)); err != nil {
		return nil, err
	}
	if _, _, ok, aerr := c.await(tag); aerr != nil && strings.Contains(aerr.Error(), "reading the IMAP response") {
		return nil, aerr
	} else if !ok {
		return nil, fmt.Errorf("agent mail: the IMAP server %s rejected the credentials for %s (%v)", addr, user, aerr)
	}

	// EXAMINE the inbox — the read-only SELECT (bevin never mutates
	// mailbox state: no SEEN flags, no expunges — the watermark in
	// bevin's own store is the processing record). EXAMINE, not
	// "SELECT (READONLY)": Dovecot (mailcow's IMAP backend, and the
	// dominant IMAP server in the wild) never implemented RFC 3501's
	// SELECT mailbox flags — its option parser accepts only
	// CONDSTORE/QRESYNC and rejects READONLY with the copy-paste error
	// "Error in IMAP command SELECT: Unknown FETCH modifier" — while
	// EXAMINE is the read-only SELECT every IMAP server implements.
	tag = c.tag()
	if err := c.send(tag, "EXAMINE INBOX"); err != nil {
		return nil, err
	}
	if _, _, ok, err := c.await(tag); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("agent mail: the IMAP server %s could not open INBOX for %s", addr, user)
	}

	// The UNSEEN set (bevin sets no flags, so: everything never read) —
	// restricted to UIDs above the caller's watermark when one is given
	// (the watermark's purpose: already-processed UNSEEN mail is skipped
	// at the SEARCH, not fetched and discarded).
	tag = c.tag()
	search := "UID SEARCH UNSEEN"
	if sinceUID > 0 {
		// The UID CRITERION: a bare "n:*" is legal SEARCH syntax but
		// parses as a sequence-SET criterion (message sequence
		// numbers), which tracks UIDs only until the mailbox is
		// modified — a deletion renumbers sequences, not UIDs — and
		// would silently drop or re-serve mail relative to the
		// watermark.
		search = fmt.Sprintf("UID SEARCH UNSEEN UID %d:*", sinceUID+1)
	}
	if err := c.send(tag, search); err != nil {
		return nil, err
	}
	lines, _, ok, err := c.await(tag)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("agent mail: the IMAP server %s refused the UID SEARCH", addr)
	}
	var uids []uint32
	for _, l := range lines {
		if !strings.HasPrefix(l, "* SEARCH") {
			continue
		}
		for _, f := range strings.Fields(strings.TrimPrefix(l, "* SEARCH")) {
			if n, perr := strconv.ParseUint(f, 10, 32); perr == nil {
				uids = append(uids, uint32(n))
			}
		}
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })

	var out []Inbound
	for _, uid := range uids {
		tag = c.tag()
		// The UID PREFIX applies to the command (RFC 3501 §7: "UID
		// <command> <args>") — the sequence set is an argument of
		// FETCH, not a token between the prefix and the command
		// ("UID 1 FETCH" is an unknown command to a conforming
		// parser).
		if err := c.send(tag, fmt.Sprintf("UID FETCH %d (BODY.PEEK[])", uid)); err != nil {
			return nil, err
		}
		lines, literal, ok, err := c.await(tag)
		_ = lines
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("agent mail: the IMAP server %s could not fetch UID %d", addr, uid)
		}
		if len(literal) == 0 {
			continue // an empty message body — nothing to route
		}
		msg, perr := parseIMAPMessage(uid, literal)
		if perr != nil {
			// A malformed message must not fail the pass (one broken
			// message among a healthy inbox): it is recorded and skipped
			// (its UID still advances the caller's watermark, so it is
			// not re-fetched forever).
			log.Printf("agent mail: %s: unparsable inbound message UID %d: %v (skipped)", user, uid, perr)
			continue
		}
		out = append(out, msg)
	}

	// LOGOUT (best-effort — the connection closes regardless).
	tag = c.tag()
	if err := c.send(tag, "LOGOUT"); err == nil {
		if _, _, _, err := c.await(tag); err != nil {
			log.Printf("agent mail: %s: LOGOUT: %v", user, err)
		}
	}
	return out, nil
}

// ---- the minimal IMAP4rev1 session ----

// imapClient is one IMAP session. One goroutine at a time (FetchInbox is
// the only caller, sequentially).
type imapClient struct {
	conn net.Conn
	r    *bufio.Reader
	ctx  context.Context
	n    int
}

// literalRe matches a trailing "{N}" literal marker on a protocol line.
var literalRe = regexp.MustCompile(`\{(\d+)\}\s*$`)

// tag returns the next command tag.
func (c *imapClient) tag() string { c.n++; return fmt.Sprintf("B%03d", c.n) }

// send writes one command line, bounding the write by the context.
func (c *imapClient) send(tag, cmd string) error {
	if err := c.deadline(); err != nil {
		return fmt.Errorf("agent mail: %w", err)
	}
	_, err := fmt.Fprintf(c.conn, "%s %s\r\n", tag, cmd)
	return err
}

// deadline bounds the next read by the context (a 10-second fallback when
// the context has no deadline — a hung relay must not block a poll forever).
func (c *imapClient) deadline() error {
	if d, ok := c.ctx.Deadline(); ok {
		return c.conn.SetDeadline(d)
	}
	return c.conn.SetDeadline(time.Now().Add(10 * time.Second))
}

// readLine reads one protocol line, unwrapping an embedded literal: the
// line is returned split into (prefix before the literal marker, the
// literal bytes, suffix after the literal — usually ")"). A line without
// a literal comes back whole in prefix.
func (c *imapClient) readLine() (string, []byte, string, error) {
	if err := c.deadline(); err != nil {
		return "", nil, "", err
	}
	line, err := c.r.ReadBytes('\n')
	if err != nil {
		return "", nil, "", err
	}
	trim := strings.TrimRight(string(line), "\r\n")
	if m := literalRe.FindStringSubmatchIndex(trim); m != nil {
		n, perr := strconv.Atoi(trim[m[2]:m[3]])
		if perr != nil || n < 0 {
			return "", nil, "", fmt.Errorf("agent mail: malformed literal marker in %q", firstWords(trim, 4))
		}
		lit := make([]byte, n)
		if _, rerr := io.ReadFull(c.r, lit); rerr != nil {
			return "", nil, "", rerr
		}
		tail, terr := c.r.ReadBytes('\n')
		if terr != nil {
			return "", nil, "", terr
		}
		return trim[:m[0]], lit, strings.TrimRight(string(tail), "\r\n"), nil
	}
	return trim, nil, "", nil
}

// await reads protocol lines until the tagged response for tag. It returns
// the untagged data lines, the literal of the LAST literal-bearing line
// (the FETCH payload — one FETCH per await), and whether the tagged
// response was OK. A NO/BAD is not an error (it carries the server's
// refusal in the ok=false + text) — a transport failure is.
func (c *imapClient) await(tag string) (lines []string, literal []byte, ok bool, err error) {
	for {
		prefix, lit, _, rerr := c.readLine()
		if rerr != nil {
			return nil, nil, false, fmt.Errorf("agent mail: reading the IMAP response: %w", rerr)
		}
		if lit != nil {
			literal = lit
			lines = append(lines, prefix)
			continue
		}
		if strings.HasPrefix(prefix, tag+" ") || prefix == tag {
			fields := strings.SplitN(prefix, " ", 3)
			status := "OK"
			if len(fields) >= 2 {
				status = fields[1]
			}
			text := ""
			if len(fields) == 3 {
				text = fields[2]
			}
			ok = strings.EqualFold(status, "OK")
			if !ok && text != "" {
				err = errors.New(text)
			}
			return lines, literal, ok, err
		}
		lines = append(lines, prefix)
	}
}

// quoteIMAP quotes a string argument (escaping backslash, quote and
// control characters — the IMAP4rev1 quoted-string form).
func quoteIMAP(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			if r < 0x20 || r == 0x7f {
				b.WriteString(fmt.Sprintf("\\%03o", r))
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// firstWords abbreviates a protocol line for error messages (no secrets —
// the lines here are greetings/capabilities, never credentials).
func firstWords(s string, n int) string {
	f := strings.Fields(s)
	if len(f) > n {
		f = f[:n]
	}
	return strings.Join(f, " ")
}

// ---- message parsing ----

// parseIMAPMessage turns one fetched raw RFC822 message into the routing
// shape: the headers via net/mail (RFC 2047 subject/from decoded) and the
// body parts via mime/multipart (Content-Transfer-Encodings applied).
func parseIMAPMessage(uid uint32, raw []byte) (Inbound, error) {
	var m Inbound
	m.UID = uid
	// The header block ends at the first blank line (headers are CRLF
	// folded; textproto unwinds the folds).
	idx := bytes.Index(raw, []byte("\r\n\r\n"))
	if idx < 0 {
		idx = bytes.Index(raw, []byte("\n\n"))
		if idx < 0 {
			return m, fmt.Errorf("no header/body separator")
		}
	}
	sep := 4
	if bytes.HasPrefix(raw[idx:], []byte("\n\n")) {
		sep = 2
	}
	// The header block passed to ReadMIMEHeader must include its
	// terminating blank line (the reader stops at the empty line; an
	// unterminated block reads to EOF).
	hdrMap, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(raw[:idx+sep]))).ReadMIMEHeader()
	if err != nil {
		return m, fmt.Errorf("headers: %w", err)
	}
	hdr := mail.Header(hdrMap)
	rest := raw[idx+sep:]
	m.From = strings.TrimSpace(decodeRFC2047(hdr.Get("From")))
	m.Subject = strings.TrimSpace(decodeRFC2047(hdr.Get("Subject")))
	m.MessageID = strings.TrimSpace(hdr.Get("Message-ID"))
	if dt, derr := hdr.Date(); derr == nil && !dt.IsZero() {
		m.Date = dt.UTC().Format(time.RFC3339)
	}
	m.PlainText, m.HTML = extractParts(hdr, rest)
	return m, nil
}

// ---- RFC 2047 encoded words (=?charset?B|Q?text?=) ----
//
// The stdlib's Header.Get does not decode encoded words (the old
// convenience-field decoding is gone), so a non-ASCII subject or sender
// name ("=?utf-8?B?...?=") would ride raw into the wake text. This decodes
// B (base64) and Q (quoted-printable with _ = space) words; the declared
// charset is honored for ascii/utf-8 and other charsets ride their decoded
// bytes (transcoding is a future widening). A malformed word falls back to
// its raw text (never dropped silently).

var encodedWordRe = regexp.MustCompile(`\?=[A-Za-z0-9._-]+?\?([BbQq])\?([^\?]*)\?=`)

// decodeRFC2047 decodes every encoded word in a header value. Whitespace
// between two ADJACENT words is a word split, not content (RFC 2047 §2) —
// it is dropped; any other gap text is kept verbatim.
func decodeRFC2047(s string) string {
	if !strings.Contains(s, "?=") {
		return s
	}
	var b strings.Builder
	pos, prevWordEnd := 0, -1
	for {
		locs := encodedWordRe.FindStringSubmatchIndex(s[pos:])
		if locs == nil {
			break
		}
		start, end := locs[0]+pos, locs[1]+pos
		gap := s[pos:start]
		if prevWordEnd >= 0 && strings.TrimSpace(gap) == "" {
			_ = gap // adjacent words: the gap is a split marker, not content
		} else {
			b.WriteString(gap)
		}
		word := s[start:end]
		// locs: [0,1] = full word, [2,3] = group 1 (enc), [4,5] = group 2 (text).
		enc, text := string(s[locs[2]+pos]), s[locs[4]+pos:locs[5]+pos]
		decoded, ok := decodeEncodedWord(enc, text)
		if !ok {
			b.WriteString(word) // malformed: keep the raw word
		} else {
			b.WriteString(decoded)
		}
		// A literal space inside the word's text region (between the
		// opening and closing "?=") is an inter-word split marker: the
		// closing "?=" doubles as the next word's opening.
		if strings.ContainsAny(s[start+2:end-2], " 	") {
			pos = end - 2
		} else {
			pos = end
		}
		prevWordEnd = end
	}
	b.WriteString(s[pos:])
	return b.String()
}

// decodeEncodedWord decodes one word's payload (charset handling per the
// section comment). The ok=false fallback signals a bad payload.
func decodeEncodedWord(enc, text string) (string, bool) {
	clean := strings.Map(func(r rune) rune {
		if r == ' ' || r == '	' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, text)
	switch strings.ToUpper(enc) {
	case "B":
		raw, err := base64.StdEncoding.DecodeString(clean)
		if err != nil {
			return "", false
		}
		return string(raw), true
	case "Q":
		// RFC 2047's Q encoding is quoted-printable with _ standing for
		// a space (a literal space is valid QP for 0x20, so the
		// substitution + the QP decoder is the exact inverse).
		qp := strings.ReplaceAll(clean, "_", " ")
		raw, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(qp)))
		if err != nil {
			return "", false
		}
		return string(raw), true
	default:
		return "", false
	}
}

// extractParts walks the message body and returns the first text/plain and
// text/html part (content-transfer-decoded). A non-multipart text/* body is
// its own part.
func extractParts(hdr mail.Header, body []byte) (plain, html string) {
	// No Content-Type header at all is legal plain text (text/plain is
	// the RFC default for a missing type); an unparseable one rides its
	// raw value.
	ct := hdr.Get("Content-Type")
	if ct == "" {
		ct = "text/plain"
	}
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil {
		mediaType = ct
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		boundary, ok := params["boundary"]
		if !ok {
			return "", ""
		}
		mr := multipart.NewReader(bytes.NewReader(body), boundary)
		for {
			p, perr := mr.NextPart()
			if perr != nil {
				break
			}
			ctype := p.Header.Get("Content-Type")
			if strings.HasPrefix(ctype, "text/plain") && plain == "" {
				plain, _ = decodePart(p)
			} else if strings.HasPrefix(ctype, "text/html") && html == "" {
				html, _ = decodePart(p)
			}
			if plain != "" && html != "" {
				break
			}
		}
		return plain, html
	}
	// A single-part text body (the trailing CRLF before the end of the
	// message is framing, not content — multipart parts arrive already
	// stripped).
	decoded, derr := decodeTextBody(hdr.Get("Content-Transfer-Encoding"), body)
	if derr != nil {
		return "", ""
	}
	decoded = strings.TrimSuffix(strings.TrimSuffix(decoded, "\r\n"), "\n")
	if strings.HasPrefix(mediaType, "text/html") {
		return "", decoded
	}
	if strings.HasPrefix(mediaType, "text/plain") {
		return decoded, ""
	}
	return "", ""
}

// decodePart reads one multipart part fully and decodes its transfer
// encoding (base64 / quoted-printable; 7bit/8bit/binary pass through).
func decodePart(p *multipart.Part) (string, error) {
	data, err := io.ReadAll(p)
	if err != nil {
		return "", err
	}
	return decodeTextBody(p.Header.Get("Content-Transfer-Encoding"), data)
}

// decodeTextBody applies a Content-Transfer-Encoding. The character SET is
// not transcoded (utf-8/ascii pass through; other declared charsets ride
// their raw bytes — the model reads what arrives, and adding a charset
// table is a future widening).
func decodeTextBody(cte string, data []byte) (string, error) {
	switch strings.ToLower(strings.TrimSpace(cte)) {
	case "base64":
		dec, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(data), "\r\n", ""))
		if err != nil {
			dec, err = base64.RawStdEncoding.DecodeString(strings.ReplaceAll(string(data), "\r\n", ""))
			if err != nil {
				return "", err
			}
		}
		return string(dec), nil
	case "quoted-printable":
		dec, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(data)))
		if err != nil {
			return "", err
		}
		return string(dec), nil
	default:
		return string(data), nil
	}
}
