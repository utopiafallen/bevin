package agentmail

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeIMAP is a minimal IMAP4rev1 server: greeting, [STARTTLS], LOGIN,
// EXAMINE, UID SEARCH UNSEEN, UID FETCH <n> (BODY.PEEK[]), LOGOUT. It is
// DOVECOT-FAITHFUL where it matters: SELECT (READONLY) is refused with
// Dovecot 2.3's exact error (its option parser accepts only
// CONDSTORE/QRESYNC — mailcow's IMAP backend rejects the RFC 3501 SELECT
// mailbox flags), and the watermark SEARCH requires the UID criterion
// ("UID n:*", not the bare sequence-set form). It never implements
// STORE/EXPUNGE — the client must not need them (asserted by the
// command log).
type fakeIMAP struct {
	mu        sync.Mutex
	ln        net.Listener
	cert      *tls.Certificate
	certPool  *x509.CertPool // the fake's trust anchor (the client's tlsConfigOverride)
	offerTLS  bool           // advertise + accept STARTTLS
	users     map[string]string
	msgs      map[uint32]string // UID -> raw RFC822 (all UNSEEN)
	cmds      []string
	logins    int
	fetches   int
	connsSeen int
}

func startFakeIMAP(t *testing.T, users map[string]string, msgs map[uint32]string, offerTLS bool) *fakeIMAP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIMAP{ln: ln, offerTLS: offerTLS, users: users, msgs: msgs}
	if offerTLS {
		cert, pool := selfSignedLoopbackCert(t)
		f.cert = &cert
		f.certPool = pool
	}
	go f.acceptLoop()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeIMAP) acceptLoop() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.connsSeen++
		f.mu.Unlock()
		go f.serveConn(c)
	}
}

func (f *fakeIMAP) addr() (string, int) {
	h, p, _ := net.SplitHostPort(f.ln.Addr().String())
	n, _ := strconv.Atoi(p)
	return h, n
}

func (f *fakeIMAP) serveConn(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	fmt.Fprint(c, "* OK fake IMAP ready\r\n")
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
			if f.offerTLS {
				fmt.Fprint(c, tag+" OK go ahead\r\n")
				tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{*f.cert}})
				if err := tc.Handshake(); err != nil {
					return
				}
				c, r = tc, bufio.NewReader(tc)
			} else {
				fmt.Fprint(c, tag+" NO not offered\r\n")
			}
		case strings.HasPrefix(strings.ToUpper(rest), "LOGIN"):
			f.mu.Lock()
			f.logins++
			user, pass := parseIMAPQuoted(rest)
			good := f.users[user] == pass
			f.mu.Unlock()
			if good {
				fmt.Fprint(c, tag+" OK logged in\r\n")
			} else {
				fmt.Fprint(c, tag+" NO [AUTHENTICATIONFAILED] invalid credentials\r\n")
			}
		case strings.HasPrefix(strings.ToUpper(rest), "EXAMINE"):
			f.mu.Lock()
			n := len(f.msgs)
			f.mu.Unlock()
			fmt.Fprintf(c, "* %d EXISTS\r\n", n)
			fmt.Fprint(c, tag+" OK [READ-ONLY] examined\r\n")
		case strings.HasPrefix(strings.ToUpper(rest), "SELECT"):
			// Dovecot 2.3 faithfulness: the RFC 3501 SELECT mailbox
			// flags are NOT implemented — its option parser accepts
			// only CONDSTORE/QRESYNC and rejects anything else (with
			// the copy-paste "Unknown FETCH modifier" message).
			// Plain SELECT (read-write) is accepted.
			if strings.Contains(strings.ToUpper(rest), "(") {
				fmt.Fprint(c, tag+" BAD Error in IMAP command SELECT: Unknown FETCH modifier\r\n")
				continue
			}
			f.mu.Lock()
			n := len(f.msgs)
			f.mu.Unlock()
			fmt.Fprintf(c, "* %d EXISTS\r\n", n)
			fmt.Fprint(c, tag+" OK [READ-WRITE] selected\r\n")
		case strings.HasPrefix(strings.ToUpper(rest), "UID SEARCH UNSEEN"):
			// "UID SEARCH UNSEEN [UID lo:*]" — the range must ride the
			// UID criterion (Dovecot faithfulness + the interop pin:
			// a bare "lo:*" is a sequence-set criterion, and the
			// fake refuses it so the wrong form cannot ship).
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
			// "UID FETCH <n> (BODY.PEEK[...])" — the UID prefix
			// applies to the COMMAND (RFC 3501 §7); the sequence set
			// is an argument of FETCH. The other order ("UID 1 FETCH")
			// is an unknown command to a conforming parser — the
			// fake refuses it with Dovecot's exact error so the wrong
			// form cannot ship.
			fields := strings.Fields(rest)
			var uid uint32
			n, perr := fmt.Sscanf(fields[2], "%d", &uid)
			if len(fields) < 3 || perr != nil || n != 1 {
				fmt.Fprint(c, tag+" BAD Error in IMAP command UID FETCH: Unknown command\r\n")
				continue
			}
			f.mu.Lock()
			raw := f.msgs[uint32(uid)]
			f.fetches++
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

// parseIMAPQuoted pulls two quoted arguments out of a LOGIN line.
func parseIMAPQuoted(line string) (string, string) {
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

// testIdentity points at the fake (port != 993 → the plain + STARTTLS
// path — the implicit-TLS branch is a pure function, tested separately).
func testIMAPIdentity(t *testing.T, f *fakeIMAP) Identity {
	t.Helper()
	host, port := f.addr()
	return Identity{
		Address:  "dave@example.test",
		ImapHost: host,
		ImapPort: port,
		ImapUser: "dave@example.test",
		ImapPass: "secret-pw",
	}
}

const testConvID = "0123456789abcdef01234567" // 24 hex

func stampedMultipartMessage() string {
	mid := "<bevin-" + testConvID + "-1732700000000000000-abc123@example.test>"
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
		"<p>Hello from Bob.</p><!-- bevin-conv:" + testConvID + " -->\r\n" +
		"--bnd--\r\n"
}

func TestFetchInboxHappyPath(t *testing.T) {
	f := startFakeIMAP(t, map[string]string{"dave@example.test": "secret-pw"},
		map[uint32]string{1: stampedMultipartMessage(), 2: plainUnstampedMessage()}, false)
	res, err := FetchInbox(context.Background(), testIMAPIdentity(t, f), 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs := res.Messages
	if len(msgs) != 2 || msgs[0].UID != 1 || msgs[1].UID != 2 {
		t.Fatalf("want UIDs [1 2] ascending, got %+v", msgs)
	}
	m1 := msgs[0]
	if m1.From != "Bob <bob@example.com>" || m1.Subject != "Re: shipping" {
		t.Errorf("headers: from=%q subject=%q", m1.From, m1.Subject)
	}
	if m1.MessageID != "<bevin-"+testConvID+"-1732700000000000000-abc123@example.test>" {
		t.Errorf("Message-ID: %q", m1.MessageID)
	}
	if m1.PlainText != "Hello from Bob." {
		t.Errorf("text/plain part: %q", m1.PlainText)
	}
	if !strings.Contains(m1.HTML, "<!-- bevin-conv:"+testConvID+" -->") {
		t.Errorf("text/html part must carry the stamp: %q", m1.HTML)
	}
	m2 := msgs[1]
	if m2.PlainText != "Just a note." || m2.MessageID != "" {
		t.Errorf("plain message: %+v", m2)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.logins != 1 || f.fetches != 2 {
		t.Errorf("logins=%d fetches=%d (want 1/2)", f.logins, f.fetches)
	}
	for _, c := range f.cmds {
		if strings.HasPrefix(strings.ToUpper(c), "STORE") || strings.HasPrefix(strings.ToUpper(c), "EXPUNGE") {
			t.Errorf("the client must never mutate mailbox state: %q", c)
		}
	}
	if f.connsSeen != 1 {
		t.Errorf("one session per pass (conns=%d)", f.connsSeen)
	}
}

func plainUnstampedMessage() string {
	return "From: Spam <spam@example.com>\r\n" +
		"Subject: Hi\r\n" +
		"Date: Fri, 27 Nov 2026 11:00:00 +0000\r\n" +
		"\r\n" +
		"Just a note.\r\n"
}

func TestFetchInboxSTARTTLSUpgrade(t *testing.T) {
	f := startFakeIMAP(t, map[string]string{"dave@example.test": "secret-pw"},
		map[uint32]string{1: plainUnstampedMessage()}, true)
	tlsConfigOverride = &tls.Config{RootCAs: f.certPool}
	defer func() { tlsConfigOverride = nil }()
	res, err := FetchInbox(context.Background(), testIMAPIdentity(t, f), 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs := res.Messages
	if len(msgs) != 1 || msgs[0].UID != 1 {
		t.Fatalf("the STARTTLS-upgraded session must fetch the mail: %+v", msgs)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fetches != 1 {
		t.Errorf("fetches over the upgraded TLS connection = %d (want 1)", f.fetches)
	}
}

func TestFetchInboxPlainRelayTolerated(t *testing.T) {
	// No STARTTLS offered, non-993 port: the session proceeds plain
	// (logged by the client) and still fetches.
	f := startFakeIMAP(t, map[string]string{"dave@example.test": "secret-pw"},
		map[uint32]string{1: plainUnstampedMessage()}, false)
	res, err := FetchInbox(context.Background(), testIMAPIdentity(t, f), 0)
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || len(res.Messages) != 1 {
		t.Fatalf("plain relay: %+v", res)
	}
}

func TestFetchInboxLoginRejected(t *testing.T) {
	f := startFakeIMAP(t, map[string]string{"dave@example.test": "something-else"},
		map[uint32]string{}, false)
	_, err := FetchInbox(context.Background(), testIMAPIdentity(t, f), 0)
	if err == nil || !strings.Contains(err.Error(), "rejected the credentials") {
		t.Fatalf("want a credential refusal, got %v", err)
	}
}

func TestFetchInboxSinceUID(t *testing.T) {
	// The watermark: a fetch with sinceUID=1 must SEARCH "2:*" and return
	// only the newer message — the already-processed UID 1 is skipped at
	// the SEARCH, not fetched and discarded.
	f := startFakeIMAP(t, map[string]string{"dave@example.test": "secret-pw"},
		map[uint32]string{1: stampedMultipartMessage(), 2: plainUnstampedMessage()}, false)
	res, err := FetchInbox(context.Background(), testIMAPIdentity(t, f), 1)
	if err != nil {
		t.Fatal(err)
	}
	msgs := res.Messages
	if len(msgs) != 1 || msgs[0].UID != 2 {
		t.Fatalf("watermark fetch: want only UID 2, got %+v", msgs)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fetches != 1 {
		t.Errorf("the watermark fetch must FETCH exactly the new UID (fetches=%d)", f.fetches)
	}
	gotRange := false
	gotExamine := false
	for _, c := range f.cmds {
		if strings.Contains(strings.ToUpper(c), "UID SEARCH UNSEEN UID 2:*") {
			gotRange = true
		}
		if strings.Contains(strings.ToUpper(c), "EXAMINE INBOX") {
			gotExamine = true
		}
	}
	if !gotRange {
		t.Errorf("the SEARCH must carry the watermark range in the UID criterion (cmds=%v)", f.cmds)
	}
	if !gotExamine {
		t.Errorf("the pass must EXAMINE the inbox (the read-only SELECT — SELECT (READONLY) is refused by Dovecot) (cmds=%v)", f.cmds)
	}
}

func TestFetchInboxEmptyInbox(t *testing.T) {
	f := startFakeIMAP(t, map[string]string{"dave@example.test": "secret-pw"}, nil, false)
	res, err := FetchInbox(context.Background(), testIMAPIdentity(t, f), 0)
	if err != nil || res != nil {
		t.Fatalf("an empty inbox is (nil, nil), got (%+v, %v)", res, err)
	}
}

func TestFetchInboxMalformedSkipped(t *testing.T) {
	// A message with no header/body separator is logged + reported as
	// Unparseable (it BLOCKS the caller's processed mark — the chase
	// window re-examines it on the next pass; the chase cap is the
	// poison-pill bound), the healthy one parses.
	garbage := "no header separator here at all"
	f := startFakeIMAP(t, map[string]string{"dave@example.test": "secret-pw"},
		map[uint32]string{1: garbage, 2: plainUnstampedMessage()}, false)
	res, err := FetchInbox(context.Background(), testIMAPIdentity(t, f), 0)
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || len(res.Messages) != 1 || res.Messages[0].UID != 2 {
		t.Fatalf("the malformed message must be skipped: %+v", res)
	}
	// The malformed UID is reported Unparseable (NOT Empty — a
	// non-empty payload that failed to parse stays in the chase
	// window; only a genuinely empty payload is definitive).
	if len(res.Unparseable) != 1 || res.Unparseable[0] != 1 {
		t.Fatalf("the malformed UID must be reported Unparseable: %+v", res.Unparseable)
	}
	if len(res.Empty) != 0 {
		t.Fatalf("nothing was empty: %+v", res.Empty)
	}
}

func TestFetchInboxDialRefused(t *testing.T) {
	id := Identity{Address: "d@e.test", ImapHost: "127.0.0.1", ImapPort: 1, ImapUser: "d@e.test", ImapPass: "x"}
	_, err := FetchInbox(context.Background(), id, 0)
	if err == nil {
		t.Fatal("a refused dial must fail the pass")
	}
}

func TestFetchInboxDeadline(t *testing.T) {
	// A server that accepts but never answers must hit the deadline, not
	// hang the poll.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			// Hold the connection without responding.
			time.Sleep(2 * time.Second)
			c.Close()
		}
	}()
	host, port := fakeAddr(ln)
	id := Identity{Address: "d@e.test", ImapHost: host, ImapPort: port, ImapUser: "d@e.test", ImapPass: "x"}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := FetchInbox(ctx, id, 0)
	if err == nil {
		t.Fatal("a hung relay must fail the pass at the deadline")
	}
}

func fakeAddr(ln net.Listener) (string, int) {
	h, p, _ := net.SplitHostPort(ln.Addr().String())
	n, _ := strconv.Atoi(p)
	return h, n
}

// base64Std encodes for the RFC 2047 test cases.
func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestImplicitTLSBranch(t *testing.T) {
	if !implicitTLSIMAP(993) {
		t.Error("993 = implicit TLS (the IMAP convention)")
	}
	if implicitTLSIMAP(143) || implicitTLSIMAP(22) {
		t.Error("other ports are not implicit TLS")
	}
}

func TestDecodeRFC2047(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"plain subject", "plain subject"},
		// Real encoded-word shape (leading '=' — the old fixtures omitted
		// it, matching the broken regex, which is how the dead decoder
		// shipped).
		{"=?utf-8?B?" + b64("Réponse") + "?=", "Réponse"},
		// RFC 2047 §4: the base64 padding MAY be omitted (many
		// clients send it unpadded — StdEncoding alone rejects it).
		{"=?utf-8?B?V29ybGQ?=", "World"},
		{"=?iso-8859-1?Q?F=F6rster?=", "F\xf6rster"},
		// The live Gmail subject that exposed the bug (Q encoding with
		// _ = space and =XX escapes).
		{"=?UTF-8?Q?Re=3A_Bevin_QA_test_=E2=80=94_agent_mail_round=2Dtrip?=", "Re: Bevin QA test — agent mail round-trip"},
		// Two adjacent words: the whitespace between them is a split
		// marker, not content. (Each word is built from its parts —
		// a hand-typed literal here dropped the second word's
		// leading '=' and the decoder rightly left it raw.)
		{"=?utf-8?B?" + b64("Hello") + "?=" + " " + "=?utf-8?B?" + b64("World") + "?=", "HelloWorld"},
		// A non-adjacent gap keeps its text.
		{"from =?utf-8?B?" + b64("Bob") + "?= <bob@x.test>", "from Bob <bob@x.test>"},
		// Malformed payload: the raw word is kept, never dropped.
		{"=?utf-8?B?!!!?=", "=?utf-8?B?!!!?="},
		// A bare "?=" that is not a word (no leading '=') is untouched.
		{"weird ?= thing", "weird ?= thing"},
	}
	for _, tc := range cases {
		if got := decodeRFC2047(tc.in); got != tc.want {
			t.Errorf("decodeRFC2047(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// gmailNestedReply is the live incident's message shape, rebuilt: a
// Gmail reply to a bevin mail with an image attachment —
// multipart/mixed > [ multipart/alternative > [text/plain, text/html],
// image/png ] — with the reply's OWN Message-ID Gmail-generated
// (unstamped), the quoted original's bevin-conv comment STRIPPED (0
// occurrences in the body), and the stamp present only in the In-Reply-To
// / References headers (the source this fix routes on).
func gmailNestedReply() string {
	stamped := "<bevin-" + testConvID + "-1732700000000000000-abc123@utopiafallen.com>"
	return "From: Xin Liu <utopiafallen@gmail.com>\r\n" +
		"Subject: =?UTF-8?Q?Re=3A_Bevin_QA_test_=E2=80=94_agent_mail_round=2Dtrip?=\r\n" +
		"Message-ID: <CAMmL44abc123def456@mail.gmail.com>\r\n" +
		"In-Reply-To: " + stamped + "\r\n" +
		"References: <CAMmL44parent000@mail.gmail.com> " + stamped + "\r\n" +
		"Date: Sat, 28 Nov 2026 21:50:00 -0800\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"001mixed\"\r\n" +
		"\r\n" +
		"--001mixed\r\n" +
		"Content-Type: multipart/alternative; boundary=\"002alt\"\r\n" +
		"\r\n" +
		"--002alt\r\n" +
		"Content-Type: text/plain; charset=UTF-8\r\n" +
		"Content-Transfer-Encoding: 7bit\r\n" +
		"\r\n" +
		"Here is the screenshot you asked about.\r\n" +
		"--002alt\r\n" +
		"Content-Type: text/html; charset=UTF-8\r\n" +
		"Content-Transfer-Encoding: 7bit\r\n" +
		"\r\n" +
		"<p>Here is the screenshot you asked about.</p>\r\n" +
		"--002alt--\r\n" +
		"--001mixed\r\n" +
		"Content-Type: image/png; name=\"Screenshot.png\"\r\n" +
		"Content-Disposition: attachment; filename=\"Screenshot.png\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"\r\n" +
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk" +
		"YPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==\r\n" +
		"--001mixed--\r\n"
}

func TestParseGmailNestedReply(t *testing.T) {
	msg, err := parseIMAPMessage(1, []byte(gmailNestedReply()))
	if err != nil {
		t.Fatal(err)
	}
	// The RFC 2047 subject is DECODED (the dead-decoder bug's fixture:
	// the live subject, verbatim).
	if msg.Subject != "Re: Bevin QA test — agent mail round-trip" {
		t.Errorf("subject: %q", msg.Subject)
	}
	// The text parts are found ONE LEVEL DOWN (the flat walk returned
	// both empty for this shape — the empty wake body of the incident).
	if msg.PlainText != "Here is the screenshot you asked about." {
		t.Errorf("nested text/plain: %q", msg.PlainText)
	}
	if !strings.Contains(msg.HTML, "<p>Here is the screenshot") {
		t.Errorf("nested text/html: %q", msg.HTML)
	}
	// The thread headers (the routing's new workhorse) are parsed.
	if msg.InReplyTo != "<bevin-"+testConvID+"-1732700000000000000-abc123@utopiafallen.com>" {
		t.Errorf("In-Reply-To: %q", msg.InReplyTo)
	}
	if len(msg.References) != 2 ||
		msg.References[0] != "CAMmL44parent000@mail.gmail.com" ||
		msg.References[1] != "bevin-"+testConvID+"-1732700000000000000-abc123@utopiafallen.com" {
		t.Errorf("References: %q", msg.References)
	}
	// The attachment is recorded (the wake text's input).
	if len(msg.Attachments) != 1 ||
		msg.Attachments[0].Name != "Screenshot.png" ||
		msg.Attachments[0].MediaType != "image/png" ||
		msg.Attachments[0].Size <= 0 {
		t.Errorf("attachments: %+v", msg.Attachments)
	}
	// And the routing chain resolves the conversation from the headers —
	// the incident's exact failure (own id unstamped, no comment in the
	// HTML) now routes.
	convID, source, ok := ConvIDFromReplyChain(msg.MessageID, msg.InReplyTo, msg.References)
	if !ok || convID != testConvID || source != "in-reply-to" {
		t.Errorf("routing: %q via %q, ok=%v", convID, source, ok)
	}
}

func TestFetchInboxGmailNestedReply(t *testing.T) {
	// End-to-end through the IMAP session: the nested shape fetches,
	// parses, and routes (the incident's message, verbatim structure).
	f := startFakeIMAP(t, map[string]string{"dave@example.test": "secret-pw"},
		map[uint32]string{1: gmailNestedReply()}, false)
	res, err := FetchInbox(context.Background(), testIMAPIdentity(t, f), 0)
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || len(res.Messages) != 1 {
		t.Fatalf("want the one nested message, got %+v", res)
	}
	m := res.Messages[0]
	if m.PlainText == "" || m.HTML == "" {
		t.Fatalf("the nested text parts must be extracted: %+v", m)
	}
	if len(m.Attachments) != 1 || m.Attachments[0].Name != "Screenshot.png" {
		t.Fatalf("the attachment must be recorded: %+v", m.Attachments)
	}
	if _, _, ok := ConvIDFromReplyChain(m.MessageID, m.InReplyTo, m.References); !ok {
		t.Fatal("the reply must route via the thread headers")
	}
}

// TestParseRetainsAttachmentPayloads — the parser retains the payloads
// the wake layer feeds the model: an image/* part keeps its DECODED
// bytes (ImageData), a text/* part that carries a filename keeps its
// decoded text (TextData) and is NOT the body (the filename-less
// text/plain part is), and every other part stays metadata-only (named,
// contents unread).
func TestParseRetainsAttachmentPayloads(t *testing.T) {
	png := "PNG-BYTES"
	msg := "From: Bob <bob@example.com>\r\n" +
		"Subject: attachments\r\n" +
		"Message-ID: <bevin-" + testConvID + "-1732700000000000000-abc123@utopiafallen.com>\r\n" +
		"Content-Type: multipart/mixed; boundary=BOUND\r\n" +
		"\r\n" +
		"--BOUND\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"Here is the file you asked for.\r\n" +
		"--BOUND\r\n" +
		"Content-Type: image/png\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"Content-Disposition: attachment; filename=\"photo.png\"\r\n" +
		"\r\n" +
		b64(png) + "\r\n" +
		"--BOUND\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Disposition: attachment; filename=\"notes.txt\"\r\n" +
		"\r\n" +
		"the notes content\r\n" +
		"--BOUND\r\n" +
		"Content-Type: application/pdf\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"Content-Disposition: attachment; filename=\"report.pdf\"\r\n" +
		"\r\n" +
		b64("%PDF-1.4 fake") + "\r\n" +
		"--BOUND--\r\n"
	m, err := parseIMAPMessage(1, []byte(msg))
	if err != nil {
		t.Fatal(err)
	}
	if m.PlainText != "Here is the file you asked for." {
		t.Errorf("the body must be the filename-less text/plain part: %q", m.PlainText)
	}
	if len(m.Attachments) != 3 {
		t.Fatalf("want 3 attachments, got %d: %+v", len(m.Attachments), m.Attachments)
	}
	photo, notes, pdf := m.Attachments[0], m.Attachments[1], m.Attachments[2]
	if photo.Name != "photo.png" || photo.MediaType != "image/png" ||
		string(photo.ImageData) != png || photo.Size != len(png) || photo.TextData != "" {
		t.Errorf("image part must keep its decoded bytes: %+v", photo)
	}
	if notes.Name != "notes.txt" || notes.MediaType != "text/plain" ||
		notes.TextData != "the notes content" || notes.ImageData != nil {
		t.Errorf("text part must keep its decoded text: %+v", notes)
	}
	if pdf.Name != "report.pdf" || pdf.MediaType != "application/pdf" ||
		pdf.ImageData != nil || pdf.TextData != "" || pdf.Size <= 0 {
		t.Errorf("binary part must stay metadata-only: %+v", pdf)
	}
}

// TestParseTextAttachmentBeforeBody — a filename text/plain part that
// arrives BEFORE the body (the text/plain branch's attachment check):
// it must be recorded, not consume the body slot — the next
// filename-less text/plain part becomes the body.
func TestParseTextAttachmentBeforeBody(t *testing.T) {
	msg := "From: Bob <bob@example.com>\r\n" +
		"Subject: early attachment\r\n" +
		"Message-ID: <bevin-" + testConvID + "-1732700000000000000-abc123@utopiafallen.com>\r\n" +
		"Content-Type: multipart/mixed; boundary=BOUND\r\n" +
		"\r\n" +
		"--BOUND\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Disposition: attachment; filename=\"early.txt\"\r\n" +
		"\r\n" +
		"early content\r\n" +
		"--BOUND\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"the real body\r\n" +
		"--BOUND--\r\n"
	m, err := parseIMAPMessage(1, []byte(msg))
	if err != nil {
		t.Fatal(err)
	}
	if m.PlainText != "the real body" {
		t.Errorf("the body must be the filename-less part (the attachment must not consume the slot): %q", m.PlainText)
	}
	if len(m.Attachments) != 1 || m.Attachments[0].Name != "early.txt" ||
		m.Attachments[0].MediaType != "text/plain" || m.Attachments[0].TextData != "early content" {
		t.Errorf("the early text attachment must be recorded: %+v", m.Attachments)
	}
}
