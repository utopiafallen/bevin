package server

// The audit forensics endpoint:
// GET /api/conversations/{id}/raw returns EVERY row of the conversation
// in seq order — the display filter bypassed (the checkin/system/tool
// rows included). The chat's messages endpoint keeps its display filter
// (the client's dedupe/seq machinery assumes it) — the test pins BOTH
// sides of the two-filter contract.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/auth"
	"github.com/utopiafallen/bevin/internal/config"
	"github.com/utopiafallen/bevin/internal/store"
)

// forensicsApp builds a test App WITH a live agent (the /raw handler
// reaches the per-user store through it) and bob's + carol's sessions.
// The model backend is never called: the rows are seeded directly into
// the store.
func forensicsApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	srv, err := store.OpenServer(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	if _, err := srv.CreateUser("admin", "Admin", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.CreateUser("bob", "Bob", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.CreateUser("carol", "Carol", "user"); err != nil {
		t.Fatal(err)
	}
	if err := srv.CreateSession("tok-bob", "bob", time.Hour, "test"); err != nil {
		t.Fatal(err)
	}
	if err := srv.CreateSession("tok-carol", "carol", time.Hour, "test"); err != nil {
		t.Fatal(err)
	}
	prov := auth.NewInternalProvider(srv, time.Hour)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(model.Close)
	cfg := &config.ServerConfig{
		DataDir: dir,
		Auth:    config.Auth{SessionTTLSeconds: 3600},
		Models: []config.Model{{
			ID: "m1", Provider: "openai", BaseURL: model.URL + "/v1",
			APIKey: "***", ModelID: "gpt-4o", DisplayName: "GPT-4o",
			MaxContext: 128000, Slots: 1, Enabled: true,
		}},
	}
	ag, err := newAgentForTest(cfg, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ag.Close)
	a := &App{cfg: cfg, prov: prov, ag: ag, srv: srv, ttl: time.Hour, dataDir: dir}
	a.routes()
	return a
}

// TestRawMessagesEndpoint — the forensics contract: /raw returns every
// row in seq order (hidden roles included); the chat's /messages keeps
// its display filter; another user's conversation 404s; no session 401s.
func TestRawMessagesEndpoint(t *testing.T) {
	a := forensicsApp(t)

	us, err := a.ag.UserStoreFor("bob")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("forensics test", "")
	if err != nil {
		t.Fatal(err)
	}
	// The rows in the order the harness would write them: the user turn,
	// a harness check-in mid-turn, system context, the reply, and a tool
	// result. The display filter hides the middle + last from the chat.
	seed := []struct{ role, content string }{
		{"user", "check the logs"},
		{"checkin", "Check-in: report progress or continue the task."},
		{"system", "The user's timezone is America/Los_Angeles."},
		{"assistant", "I'll look at the logs."},
		{"tool", "{\"exit_code\": 0, \"output\": \"all good\"}"},
	}
	for _, s := range seed {
		if _, err := us.AppendMessage(conv.ID, s.role, s.content, "", "", nil); err != nil {
			t.Fatal(err)
		}
	}

	// 1. /raw: EVERY row, in seq order.
	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+conv.ID+"/raw", "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("raw code = %d body=%s", w.Code, w.Body.String())
	}
	rawBody := w.Body.String()
	var rawResp struct {
		ConversationID string   `json:"conversation_id"`
		Messages       []rawMsg `json:"messages"`
	}
	if err := json.Unmarshal([]byte(rawBody), &rawResp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if rawResp.ConversationID != conv.ID {
		t.Fatalf("conversation_id = %q, want %q", rawResp.ConversationID, conv.ID)
	}
	if len(rawResp.Messages) != len(seed) {
		t.Fatalf("raw message count = %d, want %d (every row): %+v", len(rawResp.Messages), len(seed), rawResp.Messages)
	}
	for i, s := range seed {
		got := rawResp.Messages[i]
		if got.Role != s.role {
			t.Fatalf("raw[%d].role = %q, want %q (seq order)", i, got.Role, s.role)
		}
		if got.Content != s.content {
			t.Fatalf("raw[%d].content = %q, want %q", i, got.Content, s.content)
		}
		if got.Seq < 0 {
			t.Fatalf("raw[%d].seq = %d, want >= 0", i, got.Seq)
		}
		if i > 0 && got.Seq <= rawResp.Messages[i-1].Seq {
			t.Fatalf("raw seq not ascending at %d: %d after %d", i, got.Seq, rawResp.Messages[i-1].Seq)
		}
	}
	t.Log(rawBody[:min(len(rawBody), 600)]) // debug
	// The reasoning signature never crosses the wire (the store marks it
	// json:"-": the forensics view shows the reasoning TEXT, not the
	// verification blob).
	if strings.Contains(rawBody, "reasoning_signature") {
		t.Fatalf("the raw payload carries the reasoning_signature: %s", rawBody)
	}

	// 2. The chat's /messages keeps its display filter (the two-filter
	// contract: the raw endpoint is the bypass, not a loosened /messages).
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+conv.ID+"/messages", "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("messages code = %d body=%s", w.Code, w.Body.String())
	}
	var msgsResp struct {
		Messages []rawMsg `json:"messages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &msgsResp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(msgsResp.Messages) != 2 {
		t.Fatalf("display message count = %d, want 2 (the filter untouched): %+v", len(msgsResp.Messages), msgsResp.Messages)
	}
	if msgsResp.Messages[0].Role != "user" || msgsResp.Messages[1].Role != "assistant" {
		t.Fatalf("display roles = [%q %q], want [user assistant]", msgsResp.Messages[0].Role, msgsResp.Messages[1].Role)
	}

	// 3. Another user's session cannot reach bob's rows (the per-user
	// store scoping: carol's store simply has no such conversation).
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+conv.ID+"/raw", "tok-carol", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("another user's raw code = %d, want 404", w.Code)
	}

	// 4. No session: 401.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/conversations/"+conv.ID+"/raw", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated raw code = %d, want 401", w.Code)
	}
}

// rawMsg is the test's projection of the row payload (the store's
// Message shape: the fields the forensics view renders).
type rawMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Seq     int64  `json:"seq"`
}

// TestAuditEgressEndpoint — the audit page's zone 1 data: the trail rows, newest first, with the page's
// filters; another user's trail is invisible (the per-user store
// scoping); no session 401s.
func TestAuditEgressEndpoint(t *testing.T) {
	a := forensicsApp(t)
	us, err := a.ag.UserStoreFor("bob")
	if err != nil {
		t.Fatal(err)
	}
	if err := us.AppendEgressEvent(store.EgressEvent{ConvID: "c1", Lane: "exec", Kind: store.KindDeclared, Host: "git.example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := us.AppendEgressEvent(store.EgressEvent{ConvID: "c1", Lane: "browser", Kind: store.KindObserved, Host: "api.example.com", Detail: "GET https://api.example.com/x"}); err != nil {
		t.Fatal(err)
	}
	if err := us.AppendEgressEvent(store.EgressEvent{ConvID: "c2", Lane: "mail", Kind: store.KindObserved, Host: "example.org"}); err != nil {
		t.Fatal(err)
	}

	get := func(token, target string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		a.ServeHTTP(w, newRequestAs(http.MethodGet, target, token, nil))
		return w
	}

	// 1. No filters: all three rows, newest first.
	w := get("tok-bob", "/api/audit/egress")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Events []struct {
			Lane string `json:"lane"`
			Kind string `json:"kind"`
			Host string `json:"host"`
		} `json:"events"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Events) != 3 {
		t.Fatalf("events = %d, want 3: %+v", len(resp.Events), resp.Events)
	}
	if resp.Events[0].Lane != "mail" || resp.Events[1].Lane != "browser" || resp.Events[2].Lane != "exec" {
		t.Fatalf("wrong order: %+v", resp.Events)
	}

	// 2. The lane filter (the page's Lane dropdown).
	w = get("tok-bob", "/api/audit/egress?lane=exec")
	if w.Code != http.StatusOK {
		t.Fatalf("lane filter code = %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Events) != 1 || resp.Events[0].Lane != "exec" {
		t.Fatalf("lane=exec: %+v", resp.Events)
	}

	// 3. The kind filter (declared vs observed — the visible label).
	w = get("tok-bob", "/api/audit/egress?kind=declared")
	if w.Code != http.StatusOK {
		t.Fatalf("kind filter code = %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Events) != 1 || resp.Events[0].Lane != "exec" || resp.Events[0].Kind != "declared" {
		t.Fatalf("kind=declared: %+v", resp.Events)
	}

	// 4. The conversation filter.
	w = get("tok-bob", "/api/audit/egress?conversation=c1")
	if w.Code != http.StatusOK {
		t.Fatalf("conv filter code = %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Events) != 2 {
		t.Fatalf("conversation=c1: %+v", resp.Events)
	}

	// 5. Another user's session sees her OWN (empty) trail — bob's rows
	// are not in carol's store at all.
	w = get("tok-carol", "/api/audit/egress")
	if w.Code != http.StatusOK {
		t.Fatalf("carol code = %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Events) != 0 {
		t.Fatalf("carol sees %d of bob's rows: %+v", len(resp.Events), resp.Events)
	}

	// 6. No session: 401.
	w = get("", "/api/audit/egress")
	_ = w
	w = httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/audit/egress", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated code = %d, want 401", w.Code)
	}
}

// TestAuditReviewEndpoint is the audit page's zone 2 data: no report yet = an empty body (the page's
// placeholder); a report row = its text + the parsed findings count +
// its conversation (the evidence link); per-user isolation (a report
// is that user's row); no session = 401.
func TestAuditReviewEndpoint(t *testing.T) {
	a := forensicsApp(t)
	bob, err := a.ag.UserStoreFor("bob")
	if err != nil {
		t.Fatal(err)
	}
	// Bob's review conversation + report (a finding and the machine
	// line — the count is parsed, not counted by the endpoint).
	conv, err := bob.CreateConversation("task: security review", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bob.AppendMessage(conv.ID, "security_review", "One concern: a job posts to a new host.\nFINDINGS: 1", "", "", nil); err != nil {
		t.Fatal(err)
	}

	get := func(token, target string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		a.ServeHTTP(w, newRequestAs(http.MethodGet, target, token, nil))
		return w
	}

	// 1. Bob: the report + the findings count + the conversation.
	w := get("tok-bob", "/api/audit/review")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		TS       string `json:"ts"`
		ConvID   string `json:"conv_id"`
		Report   string `json:"report"`
		Findings int    `json:"findings"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ConvID != conv.ID {
		t.Fatalf("conv_id = %q, want %q", resp.ConvID, conv.ID)
	}
	if resp.Findings != 1 {
		t.Fatalf("findings = %d, want 1 (the machine line)", resp.Findings)
	}
	if resp.Report == "" || resp.TS == "" {
		t.Fatalf("incomplete report: %+v", resp)
	}

	// 2. Carol: her own (empty) store — no leak of bob's report.
	w = get("tok-carol", "/api/audit/review")
	if w.Code != http.StatusOK {
		t.Fatalf("carol code = %d", w.Code)
	}
	var empty struct {
		Report string `json:"report"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &empty); err != nil {
		t.Fatal(err)
	}
	if empty.Report != "" {
		t.Fatalf("carol sees bob's report: %q", empty.Report)
	}

	// 3. No session: 401.
	w = httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/audit/review", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated code = %d, want 401", w.Code)
	}
}

// TestRawMessagesToolCalls — the raw payload carries the conversation's
// tool calls (EVERY call + its result, the separate tool_calls table —
// a call is not a message row): joined to the carrier's seq so the
// inspect view renders the call under its message, in carrier-seq then
// call-id order (the order the model requested). The chat's /messages
// is untouched (the tool rows ride the assistant's carrier there).
func TestRawMessagesToolCalls(t *testing.T) {
	a := forensicsApp(t)
	us, err := a.ag.UserStoreFor("bob")
	if err != nil {
		t.Fatal(err)
	}
	conv, err := us.CreateConversation("tool forensics", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := us.AppendMessage(conv.ID, "user", "run the check", "", "", nil); err != nil {
		t.Fatal(err)
	}
	// Two calls on the first reply (one ok, one failing), one on the
	// second — the ordering is by the CARRIER's seq, then call id.
	m1, err := us.AppendMessage(conv.ID, "assistant", "checking now", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := us.RecordToolCall(m1.ID, "exec", "{\"command\": \"go test ./...\"}", "ok: all pass", true); err != nil {
		t.Fatal(err)
	}
	if err := us.RecordToolCall(m1.ID, "web_search", "{\"query\": \"bevin kv cache\"}", "boom: rate limited", false); err != nil {
		t.Fatal(err)
	}
	m2, err := us.AppendMessage(conv.ID, "assistant", "done — here is the summary", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := us.RecordToolCall(m2.ID, "remember", "{\"statement\": \"the suite is green\"}", "", true); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+conv.ID+"/raw", "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("raw code = %d body=%s", w.Code, w.Body.String())
	}
	var rawResp struct {
		ConversationID string `json:"conversation_id"`
		Messages       []rawMsg
		ToolCalls      []struct {
			Tool       string `json:"tool"`
			Args       string `json:"args"`
			Result     string `json:"result"`
			Success    bool   `json:"success"`
			MessageID  int64  `json:"message_id"`
			CarrierSeq int    `json:"carrier_seq"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rawResp); err != nil {
		t.Fatal(err)
	}
	if len(rawResp.Messages) != 3 {
		t.Fatalf("raw message count = %d, want 3 (the calls are NOT rows): %+v", len(rawResp.Messages), rawResp.Messages)
	}
	if len(rawResp.ToolCalls) != 3 {
		t.Fatalf("tool_calls count = %d, want 3 (every call, results included): %s", len(rawResp.ToolCalls), w.Body.String())
	}
	// Carrier-seq order, then call id: the first reply's two calls
	// (in request order) before the second reply's.
	if got := []string{rawResp.ToolCalls[0].Tool, rawResp.ToolCalls[1].Tool, rawResp.ToolCalls[2].Tool}; got[0] != "exec" || got[1] != "web_search" || got[2] != "remember" {
		t.Fatalf("tool order = %v, want [exec web_search remember]", got)
	}
	if rawResp.ToolCalls[0].CarrierSeq != int(rawResp.Messages[1].Seq) || rawResp.ToolCalls[2].CarrierSeq != int(rawResp.Messages[2].Seq) {
		t.Fatalf("carrier seqs = [%d %d], want [%d %d]", rawResp.ToolCalls[0].CarrierSeq, rawResp.ToolCalls[2].CarrierSeq, rawResp.Messages[1].Seq, rawResp.Messages[2].Seq)
	}
	// The RESULT is the record: the failing call carries its failure,
	// the others their output.
	if rawResp.ToolCalls[0].Result != "ok: all pass" || rawResp.ToolCalls[0].Success != true {
		t.Fatalf("exec call = %+v, want the recorded result + success", rawResp.ToolCalls[0])
	}
	if rawResp.ToolCalls[1].Success != false || rawResp.ToolCalls[1].Result != "boom: rate limited" {
		t.Fatalf("web_search call = %+v, want success=false + its failure result", rawResp.ToolCalls[1])
	}
	// The chat's /messages keeps its shape (the calls ride their
	// carriers there — the raw payload is the full-record seam).
	w = httptest.NewRecorder()
	a.ServeHTTP(w, newRequestAs(http.MethodGet, "/api/conversations/"+conv.ID+"/messages", "tok-bob", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("messages code = %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "carrier_seq") {
		t.Fatalf("the display payload leaked the raw-only field: %s", w.Body.String())
	}
}
