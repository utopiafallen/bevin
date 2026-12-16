package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/sandbox"
)

// configuredAgentMail is a live-configured agent-mail section (the test
// never dials a provider — the send path is the server's; here it is the
// CONFIG state the wire filter + executor read).
func configuredAgentMail() config.AgentMail {
	return config.AgentMail{
		Enabled: true, Provider: "mailcow", BaseURL: "https://mail.example.com",
		APIKey: "k", Domain: "example.com", SmtpPort: 465,
	}
}

// TestAgentMailNotEnabled — with no agent-mail provider configured (the
// default), send_agent_mail is NOT offered on the wire (wireTools filters
// it), it stays REGISTERED (the dispatch invariant), and a stray call that
// still lands gets the structured not-enabled result (not a crash).
func TestAgentMailNotEnabled(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()

	names, _ := wireToolNames(a.wireTools(nil, nil, ""))
	if names["send_agent_mail"] {
		t.Fatal("send_agent_mail must not be offered while the admin has no agent-mail provider configured")
	}
	tl, ok := a.tools.Get("send_agent_mail")
	if !ok {
		t.Fatal("send_agent_mail must stay REGISTERED (only the wire hides it)")
	}
	res, err := tl.Execute(context.Background(), "alice", json.RawMessage(`{"to":"x@example.com","subject":"s","body":"b"}`))
	if err != nil {
		t.Fatalf("a stray call must be a RESULT, not an error: %v", err)
	}
	if !strings.Contains(res, "not enabled") {
		t.Errorf("the stray-call result should say the feature is not enabled: %.200s", res)
	}
}

// TestAgentMailEnabled — with a provider configured: the wire offers
// send_agent_mail, and the executor runs the server-installed send path
// with the turn's arguments + the conversation id from the context.
func TestAgentMailEnabled(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Lock()
	a.cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Unlock()

	names, _ := wireToolNames(a.wireTools(nil, nil, ""))
	if !names["send_agent_mail"] {
		t.Fatal("send_agent_mail must be offered while the admin has a provider configured")
	}

	// The server-installed send path (a fake standing in for the server's
	// data plane — the executor must pass through verbatim).
	var gotHandle, gotConv, gotTo, gotSubject, gotBody string
	var gotAtts []MailAttachment
	a.SendAgentMail = func(ctx context.Context, handle, convID, to, subject, body, bodyHTML string, atts []MailAttachment) (string, error) {
		gotHandle, gotConv, gotTo, gotSubject, gotBody = handle, convID, to, subject, body
		gotAtts = atts
		return "alice@example.com", nil
	}
	tl, _ := a.tools.Get("send_agent_mail")
	conv := "0123456789abcdef01234567"
	res, err := tl.Execute(context.WithValue(context.Background(), ctxConversationKey, conv), "alice",
		json.RawMessage(`{"to":"x@example.com","subject":"Hello","body":"Hi **there**"}`))
	if err != nil {
		t.Fatalf("the send must be a result, not an error: %v", err)
	}
	if gotHandle != "alice" || gotConv != conv || gotTo != "x@example.com" || gotSubject != "Hello" || gotBody != "Hi **there**" {
		t.Errorf("the send path got handle=%q conv=%q to=%q subject=%q body=%q", gotHandle, gotConv, gotTo, gotSubject, gotBody)
	}
	if gotAtts != nil {
		t.Errorf("an attachmentless call must pass nil attachments, got %+v", gotAtts)
	}
	if !strings.Contains(res, "x@example.com") || !strings.Contains(res, "alice@example.com") {
		t.Errorf("the success result should name the recipient + the from address: %.200s", res)
	}
	// The reply-routing fact ("replies land in this conversation") lives in
	// the tool description, not the result (the succinct-results pass).

	// A send failure is a RESULT (the model's self-healing signal), never
	// a turn error.
	a.SendAgentMail = func(ctx context.Context, handle, convID, to, subject, body, bodyHTML string, atts []MailAttachment) (string, error) {
		return "", context.DeadlineExceeded
	}
	res, err = tl.Execute(context.Background(), "alice", json.RawMessage(`{"to":"x@example.com","subject":"s","body":"b"}`))
	if err != nil {
		t.Fatalf("a failed send must be a result, not an error: %v", err)
	}
	if !strings.Contains(res, "send_agent_mail") {
		t.Errorf("the failure result should say the send failed: %.200s", res)
	}
}

// TestAgentMailBadArgs — malformed/missing arguments are structured
// results (a bad argument is a tool result back to the model, never a
// crash — the registry's contract).
func TestAgentMailBadArgs(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.cfgMu.Lock()
	a.cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Unlock()
	tl, _ := a.tools.Get("send_agent_mail")

	for _, args := range []string{
		`{not json`,
		`{}`,
		`{"to":"","subject":"s","body":"b"}`,
		`{"to":"x@example.com","subject":"","body":"b"}`,
		`{"to":"x@example.com","subject":"s","body":"  "}`,
	} {
		res, err := tl.Execute(context.Background(), "alice", json.RawMessage(args))
		if err != nil {
			t.Fatalf("args %s: must be a result, not an error: %v", args, err)
		}
		if res == "" {
			t.Errorf("args %s: empty result", args)
		}
	}
}

// TestAgentMailDisabledAtCallTime — configured when the turn started,
// disabled by the time the call lands (the npCfg race): the executor reads
// live and reports not-enabled.
func TestAgentMailDisabledAtCallTime(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.cfgMu.Lock()
	a.cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Unlock()
	tl, _ := a.tools.Get("send_agent_mail")
	a.cfgMu.Lock()
	a.cfg.AgentMail = config.AgentMail{} // admin disabled it mid-turn
	a.cfgMu.Unlock()
	res, err := tl.Execute(context.Background(), "alice", json.RawMessage(`{"to":"x@example.com","subject":"s","body":"b"}`))
	if err != nil {
		t.Fatalf("must be a result, not an error: %v", err)
	}
	if !strings.Contains(res, "not enabled") {
		t.Errorf("the result should say agent mail is not enabled: %.200s", res)
	}
}

// jsonPath wraps a container path in JSON quotes (Windows backslashes
// escaped — the model sees the path verbatim, this test builds the JSON
// the way a real call would).
func jsonPath(p string) string {
	return `"` + strings.ReplaceAll(p, `\`, `\\`) + `"`
}

// TestAgentMailAttachments — attachments are absolute paths the executor
// reads: the seam gets basenames + content (the presentation-free seam
// contract), and the success result names what actually went out.
func TestAgentMailAttachments(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Lock()
	a.cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Unlock()

	dir := t.TempDir()
	p1 := filepath.Join(dir, "crop.png")
	p2 := filepath.Join(dir, "notes.txt")
	os.WriteFile(p1, []byte{0x89, 'P', 'N', 'G', 0x01, 0x02}, 0o644)
	os.WriteFile(p2, []byte("hi there"), 0o644)

	var gotAtts []MailAttachment
	a.SendAgentMail = func(ctx context.Context, handle, convID, to, subject, body, bodyHTML string, atts []MailAttachment) (string, error) {
		gotAtts = atts
		return "alice@example.com", nil
	}
	tl, _ := a.tools.Get("send_agent_mail")
	args := `{"to":"x@example.com","subject":"s","body":"b","attachments":[` +
		jsonPath(p1) + "," + jsonPath(p2) + `]}`
	res, err := tl.Execute(context.Background(), "alice", json.RawMessage(args))
	if err != nil {
		t.Fatalf("the send must be a result, not an error: %v", err)
	}
	if len(gotAtts) != 2 {
		t.Fatalf("the seam got %d attachments, want 2: %+v", len(gotAtts), gotAtts)
	}
	if gotAtts[0].Name != "crop.png" || string(gotAtts[0].Data) != string([]byte{0x89, 'P', 'N', 'G', 0x01, 0x02}) {
		t.Errorf("the seam got the wrong first attachment: %+v", gotAtts[0])
	}
	if gotAtts[1].Name != "notes.txt" || string(gotAtts[1].Data) != "hi there" {
		t.Errorf("the seam got the wrong second attachment: %+v", gotAtts[1])
	}
	// The result names what went out (the model's confirmation fact).
	if !strings.Contains(res, "crop.png") || !strings.Contains(res, "notes.txt") {
		t.Errorf("the success result should name the attachments: %.200s", res)
	}

	// No attachments arg = the classic call (the seam gets nil, the
	// result keeps its classic shape).
	gotAtts = nil
	a.SendAgentMail = func(ctx context.Context, handle, convID, to, subject, body, bodyHTML string, atts []MailAttachment) (string, error) {
		gotAtts = atts
		return "alice@example.com", nil
	}
	res, err = tl.Execute(context.Background(), "alice", json.RawMessage(`{"to":"x@example.com","subject":"s","body":"b"}`))
	if err != nil {
		t.Fatalf("the send must be a result, not an error: %v", err)
	}
	if gotAtts != nil {
		t.Errorf("an attachmentless call must pass nil, got %+v", gotAtts)
	}
	if strings.Contains(res, "attachment") {
		t.Errorf("the attachmentless result must not mention attachments: %.200s", res)
	}
}

// TestAgentMailAttachmentUserPath — the browser screenshot REPORTS the
// user-environment path (C:\data\... / /data/...), and the model hands
// that exact spelling to send_agent_mail. The executor reads from the
// SERVER filesystem, where the file lives under the user dir — so it
// must map the user path back. This test pins the full loop: the file is
// written where saveBrowserShot writes it (server-side, under the user
// dir), the attachment is passed in user-environment form, and the seam
// receives the bytes.
func TestAgentMailAttachmentUserPath(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Lock()
	a.cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Unlock()
	a.SetContainerBackend(func() sandbox.Backend { return newFakeContainerBackend() })
	cdd := newFakeContainerBackend().ContainerDataDir()

	// The server-side file, exactly where saveBrowserShot writes it.
	userDir := filepath.Join(a.dataDir, "users", "alice")
	shotDir := filepath.Join(userDir, ".browser-shots", "u1")
	os.MkdirAll(shotDir, 0o755)
	serverPath := filepath.Join(shotDir, "1700000000-1.png")
	os.WriteFile(serverPath, []byte{0x89, 'P', 'N', 'G', 0x01, 0x02}, 0o644)

	// The model sees (and sends back) the USER-environment spelling.
	userPath := a.userPathForServerPath("alice", serverPath)
	if userPath == serverPath {
		t.Fatalf("the mapping must produce a distinct user-environment path: %q", userPath)
	}
	if !strings.HasPrefix(strings.ReplaceAll(userPath, `\`, "/"), strings.TrimRight(strings.ReplaceAll(cdd, `\`, "/"), "/")+"/") {
		t.Fatalf("the user path must live under the container data dir %q: %q", cdd, userPath)
	}

	var gotAtts []MailAttachment
	a.SendAgentMail = func(ctx context.Context, handle, convID, to, subject, body, bodyHTML string, atts []MailAttachment) (string, error) {
		gotAtts = atts
		return "alice@example.com", nil
	}
	tl, _ := a.tools.Get("send_agent_mail")
	res, err := tl.Execute(context.Background(), "alice",
		json.RawMessage(`{"to":"x@example.com","subject":"s","body":"b","attachments":[`+jsonPath(userPath)+`]}`))
	if err != nil {
		t.Fatalf("the send must be a result, not an error: %v", err)
	}
	if len(gotAtts) != 1 {
		t.Fatalf("the seam got %d attachments, want 1 (the user path must map back to the server file): %s", len(gotAtts), res)
	}
	if gotAtts[0].Name != "1700000000-1.png" || string(gotAtts[0].Data) != string([]byte{0x89, 'P', 'N', 'G', 0x01, 0x02}) {
		t.Errorf("the seam got the wrong attachment: %+v", gotAtts[0])
	}

	// A user path that maps to a NON-existent server file is a result
	// (not a crash), naming the user path the model actually passed.
	missingUser := filepath.Join(cdd, ".browser-shots", "u1", "nope.png")
	res, err = tl.Execute(context.Background(), "alice",
		json.RawMessage(`{"to":"x@example.com","subject":"s","body":"b","attachments":[`+jsonPath(missingUser)+`]}`))
	if err != nil {
		t.Fatalf("must be a result, not an error: %v", err)
	}
	if !strings.Contains(res, "cannot read attachment") || !strings.Contains(res, missingUser) {
		t.Errorf("the missing-file result must name the user path: %.200s", res)
	}
}

// TestAgentMailAttachmentErrors — every attachment failure is a RESULT
// back to the model (never a turn error) and nothing is sent: relative
// path, missing file, directory, over-cap (per file, total, count), and
// a non-array value (the bad-args shape).
func TestAgentMailAttachmentErrors(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()
	a.cfgMu.Lock()
	a.cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Unlock()
	tl, _ := a.tools.Get("send_agent_mail")

	dir := t.TempDir()
	sent := false
	a.SendAgentMail = func(ctx context.Context, handle, convID, to, subject, body, bodyHTML string, atts []MailAttachment) (string, error) {
		sent = true
		return "alice@example.com", nil
	}

	missing := filepath.Join(dir, "nope.png")
	subdir := filepath.Join(dir, "subdir")
	os.Mkdir(subdir, 0o755)
	big := filepath.Join(dir, "big.png")
	os.WriteFile(big, make([]byte, maxMailAttachmentBytes+1), 0o644) // just over the per-file cap
	one := filepath.Join(dir, "one.txt")
	two := filepath.Join(dir, "two.txt")
	os.WriteFile(one, make([]byte, 8<<20), 0o644) // two of these blow the TOTAL cap (8+8 > 15 MiB)
	os.WriteFile(two, make([]byte, 8<<20), 0o644)
	var six []string
	for i := 0; i < maxMailAttachments+1; i++ { // over the COUNT cap
		p := filepath.Join(dir, "f"+string(rune('a'+i))+".txt")
		os.WriteFile(p, []byte("x"), 0o644)
		six = append(six, jsonPath(p))
	}

	for _, args := range []string{
		`{"to":"x@example.com","subject":"s","body":"b","attachments":["relative/path.png"]}`,
		`{"to":"x@example.com","subject":"s","body":"b","attachments":[` + jsonPath(missing) + `]}`,
		`{"to":"x@example.com","subject":"s","body":"b","attachments":[` + jsonPath(subdir) + `]}`,
		`{"to":"x@example.com","subject":"s","body":"b","attachments":[` + jsonPath(big) + `]}`,
		`{"to":"x@example.com","subject":"s","body":"b","attachments":[` + jsonPath(one) + "," + jsonPath(two) + `]}`,
		`{"to":"x@example.com","subject":"s","body":"b","attachments":[` + strings.Join(six, ",") + `]}`,
		`{"to":"x@example.com","subject":"s","body":"b","attachments":"not-an-array"}`,
	} {
		res, err := tl.Execute(context.Background(), "alice", json.RawMessage(args))
		if err != nil {
			t.Fatalf("args %s: must be a result, not an error: %v", args, err)
		}
		if !strings.Contains(res, "send_agent_mail") {
			t.Errorf("args %s: the refusal should be self-contained: %.200s", args, res)
		}
	}
	if sent {
		t.Fatal("a rejected attachment must not send (the send path ran)")
	}
}

// TestAgentMailBodyHTML — the raw-HTML mode: body_html rides the seam
// VERBATIM (the server sends it as-is — no markdown render on this
// path), the classic markdown call passes an empty body_html
// (unperturbed), and a call with NEITHER body nor body_html is a
// structured result (not a send).
func TestAgentMailBodyHTML(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Lock()
	a.cfg.AgentMail = configuredAgentMail()
	a.cfgMu.Unlock()
	tl, _ := a.tools.Get("send_agent_mail")

	sent := 0
	var gotBody, gotHTML string
	a.SendAgentMail = func(ctx context.Context, handle, convID, to, subject, body, bodyHTML string, atts []MailAttachment) (string, error) {
		sent++
		gotBody, gotHTML = body, bodyHTML
		return "alice@example.com", nil
	}
	// Raw mode: the seam gets the raw HTML, and the better plain body
	// that was passed alongside.
	raw := `<table><tr><td>a</td></tr></table>`
	res, err := tl.Execute(context.Background(), "alice",
		json.RawMessage(`{"to":"x@example.com","subject":"s","body":"plain version","body_html":"<table><tr><td>a</td></tr></table>"}`))
	if err != nil {
		t.Fatalf("the send must be a result, not an error: %v", err)
	}
	if gotBody != "plain version" || gotHTML != raw {
		t.Errorf("the seam got body=%q html=%q", gotBody, gotHTML)
	}
	if !strings.Contains(res, "x@example.com") {
		t.Errorf("the success result should name the recipient: %.200s", res)
	}
	// Markdown mode: the seam gets an empty body_html (the classic call
	// is unperturbed).
	gotBody, gotHTML = "sentinel", "sentinel"
	res, err = tl.Execute(context.Background(), "alice",
		json.RawMessage(`{"to":"x@example.com","subject":"s","body":"Hi **there**"}`))
	if err != nil {
		t.Fatalf("the markdown send must be a result, not an error: %v", err)
	}
	if gotBody != "Hi **there**" || gotHTML != "" {
		t.Errorf("the markdown call must pass an empty body_html (body=%q html=%q)", gotBody, gotHTML)
	}
	// Neither body nor body_html: a structured result naming the body
	// options — and nothing is sent.
	before := sent
	res, err = tl.Execute(context.Background(), "alice",
		json.RawMessage(`{"to":"x@example.com","subject":"s"}`))
	if err != nil {
		t.Fatalf("must be a result, not an error: %v", err)
	}
	if !strings.Contains(res, "body_html") {
		t.Errorf("the refusal should name the body options: %.200s", res)
	}
	if sent != before {
		t.Error("a bodyless call must not reach the send path")
	}
}
