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
	UID       uint32 // the server's UID (the watermarks' currency)
	From      string // the From header (display name + address, decoded)
	Subject   string // RFC 2047-decoded
	MessageID string // the routing stamp's primary source
	// InReplyTo / References: the RFC 5322 thread headers (the reply's
	// parent's Message-ID, and the chain of ancestors). These carry the
	// stamp on a reply to a bevin mail — the sender's client generates
	// the reply's OWN Message-ID (never stamped) and relays like Gmail
	// strip the bevin-conv comment from the quoted original, so the
	// thread headers are the only routing source that survives both.
	// References is the chain oldest→newest (the parent is the LAST
	// element; In-Reply-To restates it).
	InReplyTo  string
	References []string
	Date       string // RFC3339 UTC ("" when the header is absent)
	// PlainText / HTML: the first text/plain and text/html part in
	// document order ("" when the message has none), found at any
	// multipart depth. The wake text prefers PlainText; HTML is the
	// stamp's fallback source (the comment survives where a relay
	// rewrote the Message-ID and did not strip it).
	PlainText string
	HTML      string
	// Attachments: every part that is not the body (the first
	// filename-less text/plain and text/html are the body, at any
	// multipart depth). Image/* parts carry their decoded payload
	// (ImageData — the wake layer attaches them to the conversation);
	// text/* parts that carry a filename carry their decoded payload
	// (TextData — the wake layer inlines them); everything else is
	// named only.
	Attachments []Attachment
}

// Attachment is one inbound part that is not the body. The payload is
// retained only for the kinds the wake layer can feed the model:
// image/* parts carry their decoded bytes (ImageData), and text/* parts
// that carry a filename (a text file the sender attached, not the
// message body) carry their decoded text (TextData). Every other part
// stays metadata-only (named in the wake summary, contents unread).
type Attachment struct {
	Name      string // the filename ("" when the part declares none)
	MediaType string // the part's media type (e.g. "image/png")
	Size      int    // the decoded byte count
	// ImageData: the decoded payload of an image/* part (nil for every
	// other part). Size is the decoded count either way, so an image the
	// wake layer cannot attach (over the chat's per-image cap) still
	// reports its true size in the named-only summary line.
	ImageData []byte
	// TextData: the decoded payload of a text/* part that carries a
	// filename ("" for every other part — including text parts without
	// a filename, which are the body, not attachments).
	TextData string
}

// implicitTLSIMAP applies the port convention to IMAP: 993 = implicit
// TLS. (The SMTP variant in send.go uses 465 — same convention, different
// service.)
func implicitTLSIMAP(port int) bool {
	return port == 993
}

// FetchResult is one pass of FetchInbox. The two skip classes carry
// different watermark semantics (see the server's receiveMailbox): an
// Empty payload is DEFINITIVE (there is no message there — the
// processed watermark passes it), while an Unparseable one is
// TRANSIENT (the message stays in the chase window and is re-fetched
// on the next pass; the chase cap is what eventually abandons a
// permanently broken payload — the poison-pill bound).
type FetchResult struct {
	// Messages: the parsed inbound messages, ascending UID.
	Messages []Inbound
	// Unparseable: UIDs the pass fetched but could not parse —
	// ascending. They block the processed watermark (re-examined on
	// the next pass; a fix that makes them parseable — or the
	// relay's own repair — is picked up retroactively).
	Unparseable []uint32
	// Empty: UIDs the pass fetched with an empty payload (nothing to
	// parse — and nothing ever will be). They are acted on: the
	// processed watermark passes them.
	Empty []uint32
}

// FetchInbox runs one read-only IMAP session against the identity's
// mailbox and returns its UNSEEN messages in ascending UID order. The
// context bounds the session; a mailbox that holds a comman...[truncated]
// deadline fails the pass (the caller records it per user and retries on
// the next poll). No new mail (nothing to fetch) returns (nil, nil) — not
// an error; the caller advances no watermark for it.
//
// sinceUID is the caller's LOW watermark (the PROCESSED mark — the
// highest UID bevin has acted on; see the store's v8 migration): only
// UNSEEN messages with a UID ABOVE it are fetched. That is also what
// re-fetches the chase window — mail READ but never processed (a routing
// miss, a pass that died before recording) comes back on the next pass
// instead of being advanced past and lost. The server never marks
// messages read, so the UNSEEN set only grows; the watermark is what
// bounds the fetch (a mailbox full of unread foreign mail costs one
// SEARCH, not N FETCHes — and the caller's chase cap keeps even the
// re-examination bounded). sinceUID 0 = fetch the whole UNSEEN set (the
// first pass for a mailbox).
//
// The result separates PARSED messages (the routing layer's input)
// from the two skip classes: Empty (definitive — the caller advances
// both watermarks past it) and Unparseable (transient — it blocks the
// caller's processed mark and is re-fetched on the next pass). A
// routing miss is the CALLER's judgment call (the server's
// receiveMailbox): a fetched, parsed message with no conversation
// stamp advances the READ mark but blocks the PROCESSED mark — it
// stays in the chase window until it routes or the chase cap abandons
// it.
func FetchInbox(ctx context.Context, id Identity, sinceUID uint32) (*FetchResult, error) {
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

	// The greeting: an untagged "* OK..." line (a "* BYE" is a refusal).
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
	var unparseable []uint32
	var empty []uint32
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
		if len(bytes.TrimSpace(literal)) == 0 {
			// An empty payload is DEFINITIVE (there is no message
			// there, and nothing ever will be): the caller advances
			// both watermarks past it.
			empty = append(empty, uid)
			continue
		}
		msg, perr := parseIMAPMessage(uid, literal)
		if perr != nil {
			// A parse failure is TRANSIENT: the message stays in the
			// caller's chase window (re-fetched on the next pass)
			// instead of being dropped — a fix that makes it
			// parseable is picked up retroactively. (The old code
			// advanced the watermark past it: a silently lost
			// message.)
			log.Printf("agent mail: %s: unparsable inbound message UID %d: %v (re-examined on the next pass)", user, uid, perr)
			unparseable = append(unparseable, uid)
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
	// Nothing was fetched (empty inbox, or the SEARCH found nothing
	// above the watermark): (nil, nil) — the caller advances no
	// watermark. Anything fetched comes back as a result: parsed
	// messages for the routing layer, and the two skip classes for
	// the watermarks (Unparseable blocks the processed mark — the
	// chase window re-fetches it — Empty is passed).
	if len(out) == 0 && len(unparseable) == 0 && len(empty) == 0 {
		return nil, nil
	}
	return &FetchResult{Messages: out, Unparseable: unparseable, Empty: empty}, nil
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
	// The RFC 5322 thread headers (the routing's stamp source on a
	// reply — the headers, not the body, are what a relay cannot
	// rewrite): In-Reply-To names the parent; References the chain.
	m.InReplyTo = strings.TrimSpace(hdr.Get("In-Reply-To"))
	m.References = parseMessageIDList(hdr.Get("References"))
	if dt, derr := hdr.Date(); derr == nil && !dt.IsZero() {
		m.Date = dt.UTC().Format(time.RFC3339)
	}
	m.PlainText, m.HTML, m.Attachments = extractParts(hdr, rest)
	return m, nil
}

// parseMessageIDList parses a References / In-Reply-To header value: a
// whitespace-separated list of message-ids, usually angle-wrapped
// ("<a@x> <b@y>"). Folded values arrive already unfolded (textproto).
func parseMessageIDList(v string) []string {
	fields := strings.Fields(v)
	if len(fields) == 0 {
		return nil
	}
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if strings.HasPrefix(f, "<") && strings.HasSuffix(f, ">") && len(f) > 2 {
			f = f[1 : len(f)-1]
		}
		if f != "" {
			out = append(out, f)
		}
	}
	return out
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

// The word shape is =?charset?enc?text?= — note the LEADING '=' (the
// regex below matched '?=' and could never see the opening of a real
// word, so the decoder was dead code: every encoded subject rode raw
// into chat, and the old test fixtures — written against the broken
// shape, no leading '=' — are why it passed).
var encodedWordRe = regexp.MustCompile(`=\?[A-Za-z0-9._-]+?\?([BbQq])\?([^\?]*)\?=`)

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
		// RFC 2047 §4: the base64 padding ("=") MAY be omitted —
		// try the padded form first, then the raw (unpadded) one,
		// like decodeTextBody's base64 transfer-encoding handling.
		raw, err := base64.StdEncoding.DecodeString(clean)
		if err != nil {
			raw, err = base64.RawStdEncoding.DecodeString(clean)
		}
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

// extractParts walks the message body in document order and returns the
// FIRST text/plain and FIRST text/html part (content-transfer-decoded),
// descending into nested multiparts, plus the non-text parts as
// Attachment metadata. The descent is what a single-level walk missed:
// Gmail-style attached replies are multipart/mixed > multipart/alternative
// > text/* — the text sits one level DOWN, and the old flat walk saw the
// multipart/alternative child (not a text part) and the image, and
// extracted nothing (empty wake body + no HTML for the stamp fallback).
// Depth is bounded — a fifty-deep multipart is a DoS, not a message.
func extractParts(hdr mail.Header, body []byte) (plain, html string, attachments []Attachment) {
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
			return "", "", nil
		}
		return walkParts(bytes.NewReader(body), boundary, 0, plain, html, attachments)
	}
	// A single-part text body (the trailing CRLF before the end of the
	// message is framing, not content — multipart parts arrive already
	// stripped).
	decoded, derr := decodeTextBody(hdr.Get("Content-Transfer-Encoding"), body)
	if derr != nil {
		return "", "", nil
	}
	decoded = strings.TrimSuffix(strings.TrimSuffix(decoded, "\r\n"), "\n")
	if strings.HasPrefix(mediaType, "text/html") {
		return "", decoded, nil
	}
	if strings.HasPrefix(mediaType, "text/plain") {
		return decoded, "", nil
	}
	// A non-multipart, non-text single part (a raw attachment with no
	// Content-Disposition): report it, and retain image payloads
	// (decoded — the body bytes are the transfer-encoding form, not the
	// image).
	att := Attachment{Name: "", MediaType: mediaType, Size: len(body)}
	if strings.HasPrefix(mediaType, "image/") {
		if decoded, derr := decodeTextBody(hdr.Get("Content-Transfer-Encoding"), body); derr == nil {
			att.ImageData = []byte(decoded)
			att.Size = len(decoded)
		}
	}
	return "", "", []Attachment{att}
}

// walkParts is extractParts' recursive descent over one multipart:
// parts are visited in document order (a nested multipart is descended
// into BEFORE its following siblings — the order the sender wrote the
// message in). The first text/plain and first text/html win; every
// non-text part is recorded.
func walkParts(r io.Reader, boundary string, depth int, plain, html string, attachments []Attachment) (string, string, []Attachment) {
	if depth > 5 {
		return plain, html, attachments
	}
	mr := multipart.NewReader(r, boundary)
	for p, err := mr.NextPart(); err == nil; p, err = mr.NextPart() {
		ctype := p.Header.Get("Content-Type")
		switch {
		case strings.HasPrefix(ctype, "multipart/"):
			// A nested multipart: read its raw payload and descend
			// (the part's reader yields the encoded bytes including
			// its own framing).
			raw, rerr := io.ReadAll(p)
			if rerr != nil {
				continue
			}
			if _, params, perr := mime.ParseMediaType(ctype); perr != nil {
				continue
			} else if bnd, ok := params["boundary"]; ok && bnd != "" {
				plain, html, attachments = walkParts(bytes.NewReader(raw), bnd, depth+1, plain, html, attachments)
			} // else: a nested multipart with no usable boundary — skipped
		case strings.HasPrefix(ctype, "text/plain") && plain == "":
			// A text part with a filename is a text ATTACHMENT (a .txt
			// file), not the body — record it, and let the next
			// filename-less text/plain part become the body.
			if att, ok := textAttachmentPart(p, ctype); ok {
				attachments = append(attachments, att)
				continue
			}
			plain, _ = decodePart(p)
		case strings.HasPrefix(ctype, "text/html") && html == "":
			if att, ok := textAttachmentPart(p, ctype); ok {
				attachments = append(attachments, att)
				continue
			}
			html, _ = decodePart(p)
		default:
			// A non-body part: record its metadata (the payload is
			// read for its size — these are personal-mailbox volumes,
			// not bulk; the wake summary is what makes the attachment
			// visible to the model at all) and retain the payloads the
			// wake layer can feed the model (image/* bytes; text/* text
			// with a filename).
			raw, rerr := io.ReadAll(p)
			if rerr != nil {
				continue
			}
			att := Attachment{
				Name:      attachmentName(p),
				MediaType: baseMediaType(ctype),
				Size:      len(raw),
			}
			switch {
			case strings.HasPrefix(att.MediaType, "image/"):
				// Part.Read does not apply the transfer encoding
				// (decodePart exists for it) — a base64 part's raw
				// bytes are the encoding, not the image.
				if decoded, derr := decodeTextBody(p.Header.Get("Content-Transfer-Encoding"), raw); derr == nil {
					att.ImageData = []byte(decoded)
					att.Size = len(decoded)
				}
			case strings.HasPrefix(att.MediaType, "text/") && att.Name != "":
				if text, terr := decodeTextBody(p.Header.Get("Content-Transfer-Encoding"), raw); terr == nil {
					att.TextData = text
				}
			}
			attachments = append(attachments, att)
		}
	}
	return plain, html, attachments
}

// textAttachmentPart is the text/plain/text/html branch's attachment
// check: a text part that carries a filename is an attached text file
// (not the body), recorded with its decoded payload under TextData.
// ok=false when the part declares no filename (the caller's body logic
// handles it) or the payload cannot be read (like any other read
// failure — nothing is recorded).
func textAttachmentPart(p *multipart.Part, ctype string) (Attachment, bool) {
	name := attachmentName(p)
	if name == "" {
		return Attachment{}, false
	}
	raw, rerr := io.ReadAll(p)
	if rerr != nil {
		return Attachment{}, false
	}
	att := Attachment{Name: name, MediaType: baseMediaType(ctype), Size: len(raw)}
	if text, terr := decodeTextBody(p.Header.Get("Content-Transfer-Encoding"), raw); terr == nil {
		att.TextData = text
		att.Size = len(text)
	}
	return att, true
}

// attachmentName pulls the file name out of a part's Content-Disposition
// (preferred) or Content-Type filename parameter ("" when undeclared).
func attachmentName(p *multipart.Part) string {
	for _, hdr := range []string{"Content-Disposition", "Content-Type"} {
		v := p.Header.Get(hdr)
		if v == "" {
			continue
		}
		if _, params, err := mime.ParseMediaType(v); err == nil {
			if name := params["filename"]; name != "" {
				return name
			}
		}
	}
	return ""
}

// baseMediaType is the media type without its parameters.
func baseMediaType(ctype string) string {
	if i := strings.IndexByte(ctype, ';'); i >= 0 {
		return strings.TrimSpace(ctype[:i])
	}
	return strings.TrimSpace(ctype)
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
