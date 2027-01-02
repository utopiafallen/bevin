package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func mustDecodeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var b map[string]any
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	return b
}

// TestFactoryRejectsSchemelessBase — a base URL without an http(s) scheme
// must be rejected at construction (it used to slip through url.Parse and
// only fail at request time with "unsupported protocol scheme").
func TestFactoryRejectsSchemelessBase(t *testing.T) {
	for _, base := range []string{"localhost.lan:1235", "127.0.0.1:8080", "not a url"} {
		if _, err := New("openai", base, "k"); err == nil {
			t.Errorf("New(openai, %q) accepted, want error", base)
		}
	}
	if _, err := New("openai", "http://h:1/v1", "k"); err != nil {
		t.Fatalf("valid base rejected: %v", err)
	}
	if _, err := New("nope", "http://h:1/v1", "k"); err == nil {
		t.Fatal("unknown kind accepted")
	}
}

func TestOpenAIChatRequestFormat(t *testing.T) {
	var body map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		body = mustDecodeBody(t, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
	}))
	defer srv.Close()

	p := NewOpenAI(srv.URL, "sk-test")
	res, err := p.Chat(context.Background(), "gpt-4o", ChatRequest{
		System:   []ContentPart{{Text: "You are terse."}},
		Messages: []Message{{Role: RoleUser, Text: "hello"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "hi" || res.StopReason != "stop" {
		t.Fatalf("res = %+v", res)
	}
	if res.Usage == nil || res.Usage.TotalTokens != 4 {
		t.Fatalf("usage = %+v", res.Usage)
	}
	if auth != "Bearer sk-test" {
		t.Fatalf("auth = %q", auth)
	}
	if body["model"] != "gpt-4o" {
		t.Fatalf("model = %v", body["model"])
	}
	msgs := body["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %v", msgs)
	}
	m0 := msgs[0].(map[string]any)
	m1 := msgs[1].(map[string]any)
	if m0["role"] != "system" || m0["content"] != "You are terse." {
		t.Fatalf("system msg = %v", m0)
	}
	if m1["role"] != "user" || m1["content"] != "hello" {
		t.Fatalf("user msg = %v", m1)
	}
}

// TestOpenAIReasoningContentWire verifies the reasoning replay on the OAI
// wire: an assistant message carrying a Reasoning trace serializes with the
// trace in the API's native field (reasoning_content, alongside content),
// and a message WITHOUT a trace (the model didn't think / thinking disabled)
// omits the field entirely.
func TestOpenAIReasoningContentWire(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body = mustDecodeBody(t, r)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	p := NewOpenAI(srv.URL, "k")
	_, err := p.Chat(context.Background(), "m", ChatRequest{
		Messages: []Message{
			{Role: RoleAssistant, Text: "the answer is 42", Reasoning: "step one\nstep two"},
			{Role: RoleUser, Text: "and now what"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	msgs := body["messages"].([]any)
	m0 := msgs[0].(map[string]any)
	if m0["role"] != "assistant" || m0["content"] != "the answer is 42" {
		t.Fatalf("assistant msg = %v (content must stay the plain reply)", m0)
	}
	if m0["reasoning_content"] != "step one\nstep two" {
		t.Fatalf("reasoning_content = %v, want the stored trace in the API's native field", m0["reasoning_content"])
	}
	// A traceless message omits the field (not an empty string).
	m1 := msgs[1].(map[string]any)
	if _, present := m1["reasoning_content"]; present {
		t.Fatalf("traceless message must omit reasoning_content, got %v", m1)
	}
}

// TestReasoningEffortWire verifies the reasoning-effort wire handling: a
// request carrying a ReasoningEffort serializes the API's native
// reasoning_effort field (OpenAI + llama.cpp share the OAI wire), an EMPTY
// effort omits it (the "silently drop" path for APIs without the control),
// and the Anthropic provider never maps it (its API has no such field —
// extended thinking takes a token budget, a different control).
func TestReasoningEffortWire(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodies = append(bodies, mustDecodeBody(t, r))
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	p := NewOpenAI(srv.URL, "k")
	// With an effort: the field is present with the exact value.
	_, err := p.Chat(context.Background(), "m", ChatRequest{
		Messages:        []Message{{Role: RoleUser, Text: "hi"}},
		ReasoningEffort: "xhigh",
	})
	if err != nil {
		t.Fatal(err)
	}
	if bodies[0]["reasoning_effort"] != "xhigh" {
		t.Fatalf("reasoning_effort = %v, want %q", bodies[0]["reasoning_effort"], "xhigh")
	}
	// Without one: the field is omitted entirely (a backend without the
	// control never sees it).
	_, err = p.Chat(context.Background(), "m", ChatRequest{
		Messages: []Message{{Role: RoleUser, Text: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, present := bodies[1]["reasoning_effort"]; present {
		t.Fatalf("empty effort must omit reasoning_effort, got %v", bodies[1])
	}

	// llama.cpp shares the OAI wire: it carries the field the same way.
	var llamaBody map[string]any
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llamaBody = mustDecodeBody(t, r)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv2.Close()
	_, err = NewLlama(srv2.URL, "").Chat(context.Background(), "m", ChatRequest{
		Messages:        []Message{{Role: RoleUser, Text: "hi"}},
		ReasoningEffort: "low",
	})
	if err != nil {
		t.Fatal(err)
	}
	if llamaBody["reasoning_effort"] != "low" {
		t.Fatalf("llama reasoning_effort = %v, want %q", llamaBody["reasoning_effort"], "low")
	}

	// Anthropic: silently dropped — its request never carries the field.
	var antBody map[string]any
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		antBody = mustDecodeBody(t, r)
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"yo"}],"stop_reason":"end_turn"}`))
	}))
	defer srv3.Close()
	_, err = NewAnthropic(srv3.URL, "k").Chat(context.Background(), "m", ChatRequest{
		Messages:        []Message{{Role: RoleUser, Text: "hi"}},
		ReasoningEffort: "medium",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, present := antBody["reasoning_effort"]; present {
		t.Fatalf("the Anthropic provider must drop the effort (no such API field), got %v", antBody)
	}
}

// TestConversationIDWire verifies the conversation_id wire handling: a
// request carrying a ConversationID serializes the OAI wire's
// conversation_id field (OpenAI + llama.cpp share the OAI wire — the
// llama.cpp proxy reads it to save/load the slot's KV cache per
// conversation), an EMPTY id omits it (internal meta-calls like the
// summarization call), and the Anthropic provider never maps it (its
// API has no such field).
func TestConversationIDWire(t *testing.T) {
	const convID = "abc123def456abc123def456"

	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodies = append(bodies, mustDecodeBody(t, r))
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	p := NewOpenAI(srv.URL, "k")
	// With a conversation id: the field is present with the exact value.
	_, err := p.Chat(context.Background(), "m", ChatRequest{
		Messages:       []Message{{Role: RoleUser, Text: "hi"}},
		ConversationID: convID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if bodies[0]["conversation_id"] != convID {
		t.Fatalf("conversation_id = %v, want %q", bodies[0]["conversation_id"], convID)
	}
	// Without one (meta-calls): the field is omitted entirely.
	_, err = p.Chat(context.Background(), "m", ChatRequest{
		Messages: []Message{{Role: RoleUser, Text: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, present := bodies[1]["conversation_id"]; present {
		t.Fatalf("empty id must omit conversation_id, got %v", bodies[1])
	}

	// llama.cpp shares the OAI wire: the STREAMING path (the one the UI
	// uses) carries the field the same way. The mock routes the native slot
	// API (GET /slots + POST /slots/{id}?action=save|restore, used for the
	// per-conversation KV cache) separately from the chat completions call.
	var llamaBody map[string]any
	var slotCalls []string
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/slots":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":0},{"id":1}]`))
			return
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/slots/"):
			slotCalls = append(slotCalls, r.URL.Query().Get("action"))
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		default:
			llamaBody = mustDecodeBody(t, r)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}

data: [DONE]

`)
		}
	}))
	defer srv2.Close()
	_, err = NewLlama(srv2.URL, "").Stream(context.Background(), "m", ChatRequest{
		Messages:       []Message{{Role: RoleUser, Text: "hi"}},
		ConversationID: convID,
	}, func(Chunk) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if llamaBody["conversation_id"] != convID {
		t.Fatalf("llama streaming conversation_id = %v, want %q", llamaBody["conversation_id"], convID)
	}
	if llamaBody["stream"] != true {
		t.Fatalf("llama stream flag = %v, want true", llamaBody["stream"])
	}
	// Slot pinning: the request carries id_slot (the conversation is pinned
	// to a slot so its KV cache lives there).
	if _, present := llamaBody["id_slot"]; !present {
		t.Fatalf("llama streaming request must pin a slot (id_slot), got %v", llamaBody)
	}
	// Cache management: the first turn for a conversation restores its cache
	// (no save — there is no prior conversation on the slot to save).
	foundRestore := false
	for _, c := range slotCalls {
		if c == "restore" {
			foundRestore = true
		}
	}
	if !foundRestore {
		t.Fatalf("expected a cache restore on the conversation's first turn, slot calls = %v", slotCalls)
	}

	// Anthropic: silently dropped — its request never carries the field.
	var antBody map[string]any
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		antBody = mustDecodeBody(t, r)
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"yo"}],"stop_reason":"end_turn"}`))
	}))
	defer srv3.Close()
	_, err = NewAnthropic(srv3.URL, "k").Chat(context.Background(), "m", ChatRequest{
		Messages:       []Message{{Role: RoleUser, Text: "hi"}},
		ConversationID: convID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, present := antBody["conversation_id"]; present {
		t.Fatalf("the Anthropic provider must drop conversation_id (no such API field), got %v", antBody)
	}
}

// TestLlamaSlotCache verifies the per-conversation KV cache management on the
// llama provider: the slot pinning (id_slot), the load decision driven by the
// cache-hit check (load the conversation's cache only when the outgoing request
// matches the slot's current cache <= 50%), the RELEASE-save rule's provider
// half (the provider alone never saves — the agent saves the pinned slot at
// every slot release, via SaveConversationCache), and the best-effort
// guarantees (a failed cache-hit check falls back to a load; a failed
// save/restore never breaks the request). A mock llama server serves a
// configurable cache-hit ratio + records the cache-management slot calls
// (save/restore; the read-only cache-hit check is served but not recorded).
func TestLlamaSlotCache(t *testing.T) {
	type call struct {
		action   string // "save" | "restore"
		filename string
	}
	var mu sync.Mutex
	var calls []call
	failSlots := false    // when true, save/restore return 500 (best-effort)
	cacheHitRatio := 0.0  // the ratio the cache-hit check reports
	failCacheHit := false // when true, the cache-hit check returns 500

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/slots":
			// A single-slot server: every conversation pins slot 0.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":0}]`))
			return
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/slots/"):
			action := r.URL.Query().Get("action")
			// The read-only cache-hit check reports how much of the request is
			// already cached; it is not a cache-management action, so it is
			// served (with the configured ratio) but not recorded in `calls`.
			if action == "cache-hit" {
				if failCacheHit {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"error":"cache-hit failed"}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				mu.Lock()
				ratio := cacheHitRatio
				mu.Unlock()
				_, _ = fmt.Fprintf(w, `{"id_slot":0,"n_match":1,"n_total":1,"ratio":%v}`, ratio)
				return
			}
			// save/restore carry {filename}.
			var filename string
			if action == "save" || action == "restore" {
				var b map[string]any
				_ = json.NewDecoder(r.Body).Decode(&b)
				filename = fmt.Sprintf("%v", b["filename"])
			}
			mu.Lock()
			calls = append(calls, call{action: action, filename: filename})
			mu.Unlock()
			if failSlots {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"slot action failed"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		default:
			// chat completions: a plain final answer (the provider no longer
			// keys any cache action off the completion).
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":10,"total_tokens":15}}`))
		}
	}))
	defer srv.Close()

	p := NewLlama(srv.URL, "")
	chat := func(convID string) error {
		_, err := p.Chat(context.Background(), "m", ChatRequest{
			Messages:       []Message{{Role: RoleUser, Text: "hi"}},
			ConversationID: convID,
		})
		return err
	}
	setRatio := func(r float64) {
		mu.Lock()
		cacheHitRatio = r
		mu.Unlock()
	}
	snapshot := func() []call {
		mu.Lock()
		defer mu.Unlock()
		out := make([]call, len(calls))
		copy(out, calls)
		return out
	}
	// newCallsSince returns the cache actions recorded after the given snapshot
	// length — the actions one turn just issued.
	newCallsSince := func(before int) []call {
		cs := snapshot()
		return cs[before:]
	}
	hasCall := func(cs []call, action, filename string) bool {
		for _, c := range cs {
			if c.action == action && c.filename == filename {
				return true
			}
		}
		return false
	}
	countCall := func(cs []call, action, filename string) int {
		n := 0
		for _, c := range cs {
			if c.action == action && c.filename == filename {
				n++
			}
		}
		return n
	}

	// Turn A1: convA's FIRST turn — the slot is empty (the check reports a 0
	// match) so it restores A's cache (a no-op load of a not-yet-existing
	// file). NO completion save: the provider alone never saves — the
	// release-save rule runs in the agent, at the slot release.
	setRatio(0.0)
	before := len(snapshot())
	if err := chat("convA"); err != nil {
		t.Fatalf("A1: %v", err)
	}
	newCalls := newCallsSince(before)
	if !hasCall(newCalls, "restore", cacheFile("convA")) {
		t.Fatalf("A1 must restore cache_conv_convA.bin (cache miss), new calls = %v", newCalls)
	}
	if len(newCalls) != 1 {
		t.Fatalf("A1 must make exactly one cache action (the restore — the provider alone never saves), new calls = %v", newCalls)
	}

	// RELEASE-save rule, provider half: SaveConversationCache saves the
	// conversation's PINNED slot's file (the agent calls it at every slot
	// release — the turn's end or a yield). A never-pinned conversation has
	// no slot to save — a no-op.
	p.SaveConversationCache(context.Background(), "convA")
	if n := countCall(newCallsSince(before+1), "save", cacheFile("convA")); n != 1 {
		t.Fatalf("SaveConversationCache must save convA's pinned slot exactly once, new calls = %v", newCallsSince(before+1))
	}
	p.SaveConversationCache(context.Background(), "convNeverPinned")
	if n := countCall(newCallsSince(before+1), "save", cacheFile("convNeverPinned")); n != 0 {
		t.Fatalf("a never-pinned conversation must not save, new calls = %v", newCallsSince(before+1))
	}

	// Turn A2: the SAME conversation again, and the slot now matches it well
	// (ratio > 0.8) — the slot's cache is reused: no restore, and no save
	// (a mid-turn model call never saves — only the slot release does).
	setRatio(0.9)
	before = len(snapshot())
	if err := chat("convA"); err != nil {
		t.Fatalf("A2: %v", err)
	}
	newCalls = newCallsSince(before)
	if len(newCalls) != 0 {
		t.Fatalf("A2 (match > 80%%, mid-turn) must make no cache actions, new calls = %v", newCalls)
	}

	// Turn A2b: the slot still matches, but below the stricter threshold
	// (ratio <= 0.8) — a shared-prefix match is not trusted: bevin
	// restores the conversation's own file (a deeper match beats a
	// foreign cache's shared prefix).
	setRatio(0.6)
	before = len(snapshot())
	if err := chat("convA"); err != nil {
		t.Fatalf("A2b: %v", err)
	}
	newCalls = newCallsSince(before)
	if !hasCall(newCalls, "restore", cacheFile("convA")) {
		t.Fatalf("A2b (match <= 80%%) must restore convA's own cache, new calls = %v", newCalls)
	}
	if len(newCalls) != 1 {
		t.Fatalf("A2b must make exactly one cache action (the restore), new calls = %v", newCalls)
	}

	// Turn B1: switch to conversation B — the slot no longer matches (ratio
	// <= 0.8), so it restores B's cache. No save of A: A's file is current
	// through A's last release (the release-save rule subsumed the old
	// save-on-eviction and the per-message save).
	setRatio(0.1)
	before = len(snapshot())
	if err := chat("convB"); err != nil {
		t.Fatalf("B1: %v", err)
	}
	newCalls = newCallsSince(before)
	if !hasCall(newCalls, "restore", cacheFile("convB")) {
		t.Fatalf("B1 must restore cache_conv_convB.bin, new calls = %v", newCalls)
	}
	if hasCall(newCalls, "save", cacheFile("convA")) {
		t.Fatalf("B1 must NOT save convA (its file is current through its last release), new calls = %v", newCalls)
	}
	if len(newCalls) != 1 {
		t.Fatalf("B1 must make exactly one cache action (the restore), new calls = %v", newCalls)
	}

	// Turn A3: back to conversation A — the slot now holds B (low match), so
	// it restores A's cache (current through A's last release). No save of
	// B either.
	before = len(snapshot())
	if err := chat("convA"); err != nil {
		t.Fatalf("A3: %v", err)
	}
	newCalls = newCallsSince(before)
	if !hasCall(newCalls, "restore", cacheFile("convA")) {
		t.Fatalf("A3 must re-restore cache_conv_convA.bin, new calls = %v", newCalls)
	}
	if hasCall(newCalls, "save", cacheFile("convB")) {
		t.Fatalf("A3 must NOT save convB (its file is current through its last release), new calls = %v", newCalls)
	}
	if len(newCalls) != 1 {
		t.Fatalf("A3 must make exactly one cache action (the restore), new calls = %v", newCalls)
	}

	// Best-effort: a failing cache-hit check (500) falls back to the safe
	// load (a fresh conversation on the slot → restore this). No save of the
	// prior conversation (its file is current through its last release).
	mu.Lock()
	failCacheHit = true
	mu.Unlock()
	before = len(snapshot())
	if err := chat("convC"); err != nil {
		t.Fatalf("a failing cache-hit check must not break the request, got: %v", err)
	}
	newCalls = newCallsSince(before)
	if !hasCall(newCalls, "restore", cacheFile("convC")) {
		t.Fatalf("a failing cache-hit check must fall back to restoring convC, new calls = %v", newCalls)
	}
	if hasCall(newCalls, "save", cacheFile("convA")) {
		t.Fatalf("the fallback must NOT save the prior conversation, new calls = %v", newCalls)
	}
	if len(newCalls) != 1 {
		t.Fatalf("the fallback must make exactly one cache action (the restore), new calls = %v", newCalls)
	}

	// Best-effort: a failing save/restore (500) never breaks the request —
	// including the release save itself.
	mu.Lock()
	failCacheHit = false
	failSlots = true
	cacheHitRatio = 0.1
	mu.Unlock()
	if err := chat("convD"); err != nil {
		t.Fatalf("a failing slot API must not break the request, got: %v", err)
	}
	// A failing release save is logged and swallowed — the release proceeds.
	p.SaveConversationCache(context.Background(), "convD")
}

// // TestLlamaConversationCacheDelete verifies the conversation-delete KV-cache
// cleanup on the llama provider: deleting a conversation issues the delete
// action for its cache file AND clears bevin's slot tracking (so the
// conversation is never restored again, and the slot's "last conversation"
// resets so the next conversation restores its own cache — not the deleted
// one's). The fork's delete action is slot-agnostic (it removes the named
// file and never touches any slot's in-memory KV state), so the delete is
// issued UNCONDITIONALLY — even for a conversation that was never pinned to
// this server (a missing file is a server-side no-op).
func TestLlamaConversationCacheDelete(t *testing.T) {
	type slotCall struct {
		action   string
		filename string
	}
	var mu sync.Mutex
	var calls []slotCall // the slot API calls issued, in order
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/slots":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":0}]`))
			return
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/slots/"):
			var body struct {
				Filename string `json:"filename"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			calls = append(calls, slotCall{action: r.URL.Query().Get("action"), filename: body.Filename})
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":10,"total_tokens":15}}`))
		}
	}))
	defer srv.Close()

	p := NewLlama(srv.URL, "")
	chat := func(convID string) error {
		_, err := p.Chat(context.Background(), "m", ChatRequest{
			Messages:       []Message{{Role: RoleUser, Text: "hi"}},
			ConversationID: convID,
		})
		return err
	}
	snapshot := func() []slotCall {
		mu.Lock()
		defer mu.Unlock()
		out := make([]slotCall, len(calls))
		copy(out, calls)
		return out
	}
	count := func(cs []slotCall, a string) int {
		n := 0
		for _, x := range cs {
			if x.action == a {
				n++
			}
		}
		return n
	}

	// Pin convA to the slot: its first turn restores its cache — no save
	// (the provider alone never saves; the agent's release save creates the
	// on-disk entry at the turn's slot release).
	if err := chat("convA"); err != nil {
		t.Fatalf("turn A: %v", err)
	}
	if got := snapshot(); count(got, "restore") != 1 {
		t.Fatalf("A's first turn must restore once, calls = %+v", got)
	}
	if got := snapshot(); count(got, "save") != 0 {
		t.Fatalf("A's first turn must not save (the provider alone never saves), calls = %+v", got)
	}

	// Delete convA: issues the delete action on its pinned slot (clearing the
	// in-memory cache + removing the on-disk file) and clears the tracking.
	DeleteLlamaConversationCache(context.Background(), srv.URL, "convA", "")
	got := snapshot()
	if count(got, "delete") != 1 {
		t.Fatalf("deleting convA must issue exactly one delete (its pinned slot), calls = %+v", got)
	}
	if got[len(got)-1].filename != "cache_conv_convA.bin" {
		t.Fatalf("the delete must target the conversation's cache file, got %q", got[len(got)-1].filename)
	}

	// convA again: it is a FRESH pin (tracking cleared) — it restores its
	// own cache (the slot's last-conversation was reset by the delete, so
	// nothing else is saved first), with NO re-delete (the delete already
	// ran). No save either — the provider alone never saves; the agent's
	// release save recreates the on-disk entry at the turn's slot release.
	if err := chat("convA"); err != nil {
		t.Fatalf("turn A (post-delete): %v", err)
	}
	got = snapshot()
	if count(got, "restore") != 2 {
		t.Fatalf("post-delete convA must restore its own cache (a fresh pin), calls = %+v", got)
	}
	if count(got, "delete") != 1 {
		t.Fatalf("post-delete convA must NOT re-delete (no new delete), calls = %+v", got)
	}
	if got[len(got)-1].action != "restore" || got[len(got)-1].filename != "cache_conv_convA.bin" {
		t.Fatalf("post-delete convA's turn must end at its own restore (no save — the agent's release save recreates the entry), calls = %+v", got)
	}

	// Deleting a conversation that was never pinned to this server: the
	// delete is still issued (the fork's delete action is slot-agnostic —
	// a missing file is a server-side no-op, and after a bevin restart
	// nothing is remembered, so unconditional is the only gap-free rule).
	before := len(snapshot())
	DeleteLlamaConversationCache(context.Background(), srv.URL, "neverPinned", "")
	after := snapshot()
	if len(after) != before+1 {
		t.Fatalf("deleting an unpinned conversation must issue exactly one delete (slot-agnostic), calls = %+v", after)
	}
	if got := after[len(after)-1]; got.action != "delete" || got.filename != "cache_conv_neverPinned.bin" {
		t.Fatalf("the unpinned delete must target the conversation's cache file, got %+v", got)
	}
}

func TestOpenAIVideoUnsupported(t *testing.T) {
	p := NewOpenAI("http://127.0.0.1:0", "k")
	_, err := p.Chat(context.Background(), "m", ChatRequest{
		Messages: []Message{{Role: RoleUser, Parts: []ContentPart{{Media: &Media{Kind: MediaVideo, URL: "http://x/y.mp4"}}}}},
	})
	if err == nil {
		t.Fatal("expected error for video input on OpenAI")
	}
}

func TestOpenAIStreamAggregation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hel\"}}]}\n\n"))
		f.Flush()
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":2,\"total_tokens\":4}}\n\n"))
		f.Flush()
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		f.Flush()
	}))
	defer srv.Close()

	p := NewOpenAI(srv.URL, "k")
	var deltas []string
	res, err := p.Stream(context.Background(), "m", ChatRequest{Messages: []Message{{Role: RoleUser, Text: "hi"}}}, func(c Chunk) error {
		if c.TextDelta != "" {
			deltas = append(deltas, c.TextDelta)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "Hello" {
		t.Fatalf("text = %q", res.Text)
	}
	if res.StopReason != "stop" {
		t.Fatalf("stop = %q", res.StopReason)
	}
	if len(deltas) != 2 || deltas[0] != "Hel" || deltas[1] != "lo" {
		t.Fatalf("deltas = %v", deltas)
	}
}

// TestOAIStreamToolCalls pins the streaming tool-call decode: the OAI wire
// delivers a model tool call as delta.tool_calls FRAGMENTS — the id + name
// on the first, the JSON arguments split across the following chunks
// (OpenAI's style). The aggregator must reassemble complete calls (id,
// name, concatenated arguments) in call-index order. Before this existed
// the streaming path silently DROPPED every tool call: the model's call
// arrived as an empty reply (finish_reason "tool_calls") and the harness's
// tool loop never fired (the sephora.com failure).
func TestOAIStreamToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		write := func(s string) { _, _ = w.Write([]byte(s)); f.Flush() }
		write("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"let me open it\"}}]}\n\n")
		// Call 0: id + name + first argument piece.
		write("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"web_browser\",\"arguments\":\"{\\\"command\\\":\\\"ope\"}}]}}]}\n\n")
		// Call 0: remaining argument pieces (a middle one may be empty).
		write("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"nTab\\\"}\"}}]}}]}\n\n")
		write("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\"}}]}}]}\n\n")
		// Call 1: a second call, whole in one fragment (index 1).
		write("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"call_2\",\"type\":\"function\",\"function\":{\"name\":\"report_progress\",\"arguments\":\"{\\\"percent\\\":40,\\\"next_step\\\":\\\"read the page\\\"}\"}}]}}]}\n\n")
		// Finish + usage (the include_usage final chunk).
		write("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
		write("data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := NewOpenAI(srv.URL, "k")
	var fragmentCount int
	res, err := p.Stream(context.Background(), "m", ChatRequest{Messages: []Message{{Role: RoleUser, Text: "open sephora.com"}}}, func(c Chunk) error {
		fragmentCount += len(c.ToolCallDeltas)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "" {
		t.Fatalf("text = %q, want empty (a tool-call reply carries no content)", res.Text)
	}
	if res.Reasoning != "let me open it" {
		t.Fatalf("reasoning = %q", res.Reasoning)
	}
	if res.StopReason != "tool_calls" {
		t.Fatalf("stop = %q, want tool_calls", res.StopReason)
	}
	if res.Usage == nil || res.Usage.TotalTokens != 15 {
		t.Fatalf("usage = %+v", res.Usage)
	}
	if fragmentCount != 4 {
		t.Fatalf("emitted tool-call fragments = %d, want 4 (3 for call 0, 1 for call 1)", fragmentCount)
	}
	if len(res.ToolCalls) != 2 {
		t.Fatalf("ToolCalls = %+v, want 2 complete calls", res.ToolCalls)
	}
	tc0, tc1 := res.ToolCalls[0], res.ToolCalls[1]
	if tc0.ID != "call_1" || tc0.Name != "web_browser" || tc0.Arguments != `{"command":"openTab"}` {
		t.Fatalf("call 0 = %+v, want the reassembled id/name/concatenated arguments", tc0)
	}
	if tc1.ID != "call_2" || tc1.Name != "report_progress" || tc1.Arguments != `{"percent":40,"next_step":"read the page"}` {
		t.Fatalf("call 1 = %+v, want the single-fragment call intact", tc1)
	}
}

// TestLlamaStreamToolCalls: the llama.cpp variant of the same wire — a
// whole tool call (id + name + full arguments) in ONE delta, alongside
// text content (the model narrates, then calls). The same accumulator must
// yield the complete call.
func TestLlamaStreamToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		write := func(s string) { _, _ = w.Write([]byte(s)); f.Flush() }
		write("data: {\"choices\":[{\"delta\":{\"content\":\"Sure, checking that.\\n\"}}]}\n\n")
		write("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_9\",\"type\":\"function\",\"function\":{\"name\":\"web_browser\",\"arguments\":\"{\\\"command\\\":\\\"read\\\"}\"}}]}}]}\n\n")
		write("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}\n\n")
		write("data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := NewLlama(srv.URL, "")
	res, err := p.Stream(context.Background(), "m", ChatRequest{Messages: []Message{{Role: RoleUser, Text: "read the page"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "Sure, checking that.\n" {
		t.Fatalf("text = %q", res.Text)
	}
	if res.StopReason != "tool_calls" {
		t.Fatalf("stop = %q", res.StopReason)
	}
	if len(res.ToolCalls) != 1 {
		t.Fatalf("ToolCalls = %+v, want 1", res.ToolCalls)
	}
	tc := res.ToolCalls[0]
	if tc.ID != "call_9" || tc.Name != "web_browser" || tc.Arguments != `{"command":"read"}` {
		t.Fatalf("call = %+v", tc)
	}
}

// TestOAIStreamNoToolsUnchanged: a stream WITHOUT tool calls must produce
// exactly the pre-tools shape (nil ToolCalls — not an empty slice, not a
// phantom call).
// TestToolMessageCarriesName pins the tool result's name on the OAI
// wire: chat templates (e.g. Glimmer's) resolve a tool result's label
// from the message's name, and without it they rescan the whole
// history per tool message.
func TestToolMessageCarriesName(t *testing.T) {
	om, err := encodeOAIMessage(Message{Role: RoleTool, Text: "the page says hello", ToolCallID: "tc1", ToolName: "web_search"}, true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(om)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got["tool_call_id"] != "tc1" || got["name"] != "web_search" {
		t.Fatalf("wire tool message = %s, want tool_call_id tc1 + name web_search", b)
	}
}

func TestOAIStreamNoToolsUnchanged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n"))
		f.Flush()
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		f.Flush()
	}))
	defer srv.Close()

	p := NewOpenAI(srv.URL, "k")
	res, err := p.Stream(context.Background(), "m", ChatRequest{Messages: []Message{{Role: RoleUser, Text: "hi"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.ToolCalls != nil {
		t.Fatalf("ToolCalls = %+v, want nil (no tool activity)", res.ToolCalls)
	}
	if res.Text != "ok" {
		t.Fatalf("text = %q", res.Text)
	}
}

func TestLlamaMultimodalRequestFormat(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body = mustDecodeBody(t, r)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	p := NewLlama(srv.URL, "")
	_, err := p.Chat(context.Background(), "model", ChatRequest{
		Messages: []Message{{Role: RoleUser, Parts: []ContentPart{
			{Text: "describe"},
			{Media: &Media{Kind: MediaVideo, URL: "http://host/v.mp4"}},
			{Media: &Media{Kind: MediaImage, Data: []byte("abc"), MimeType: "image/png"}},
			{Media: &Media{Kind: MediaAudio, Data: []byte("xyz"), MimeType: "audio/mpeg"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	msgs := body["messages"].([]any)
	content := msgs[0].(map[string]any)["content"].([]any)
	if len(content) != 4 {
		t.Fatalf("content = %v", content)
	}
	if content[0].(map[string]any)["type"] != "text" {
		t.Fatalf("c0 = %v", content[0])
	}
	c1 := content[1].(map[string]any)
	if c1["type"] != "video_url" || c1["video_url"].(map[string]any)["url"] != "http://host/v.mp4" {
		t.Fatalf("video part = %v", c1)
	}
	c2 := content[2].(map[string]any)
	if c2["type"] != "image_url" {
		t.Fatalf("image part = %v", c2)
	}
	iu := c2["image_url"].(map[string]any)["url"].(string)
	if !strings.HasPrefix(iu, "data:image/png;base64,") {
		t.Fatalf("image data url = %q", iu)
	}
	c3 := content[3].(map[string]any)
	if c3["type"] != "input_audio" {
		t.Fatalf("audio part = %v", c3)
	}
	ia := c3["input_audio"].(map[string]any)
	if ia["format"] != "mp3" || ia["data"] == "" {
		t.Fatalf("audio = %v", ia)
	}
}

func TestLlamaModelsModalities(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"llava","architecture":{"input_modalities":["text","image","video"],"output_modalities":["text"]}}]}`))
	}))
	defer srv.Close()
	p := NewLlama(srv.URL, "")
	ms, err := p.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 1 || ms[0].ID != "llava" {
		t.Fatalf("models = %+v", ms)
	}
	if !contains(ms[0].InputModalities, "video") {
		t.Fatalf("modalities = %v", ms[0].InputModalities)
	}
}

func TestLlamaEmbed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := mustDecodeBody(t, r)
		if b["model"] != "emb" {
			t.Errorf("model = %v", b["model"])
		}
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2],"index":0},{"embedding":[0.3,0.4],"index":1}]}`))
	}))
	defer srv.Close()
	p := NewLlama(srv.URL, "")
	emb, err := p.Embed(context.Background(), "emb", []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(emb) != 2 || len(emb[0]) != 2 || emb[0][0] != 0.1 {
		t.Fatalf("emb = %v", emb)
	}
}

func TestAnthropicChatRequestFormat(t *testing.T) {
	var body map[string]any
	var apikey, ver string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apikey = r.Header.Get("x-api-key")
		ver = r.Header.Get("anthropic-version")
		body = mustDecodeBody(t, r)
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"yo"},{"type":"tool_use","id":"tu1","name":"get_time","input":{"tz":"UTC"}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`))
	}))
	defer srv.Close()

	p := NewAnthropic(srv.URL, "sk-ant")
	res, err := p.Chat(context.Background(), "claude-3-5", ChatRequest{
		System:   []ContentPart{{Text: "You are terse."}},
		Messages: []Message{{Role: RoleUser, Text: "time?"}},
		Tools:    []Tool{{Name: "get_time", Description: "Get time", Parameters: map[string]any{"type": "object"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if apikey != "sk-ant" || ver == "" {
		t.Fatalf("headers: x-api-key=%q version=%q", apikey, ver)
	}
	if body["system"] != "You are terse." {
		t.Fatalf("system = %v", body["system"])
	}
	if body["max_tokens"] == nil {
		t.Fatal("max_tokens must be present (Anthropic requires it)")
	}
	tools := body["tools"].([]any)
	if tools[0].(map[string]any)["name"] != "get_time" {
		t.Fatalf("tool = %v", tools[0])
	}
	if res.Text != "yo" || res.StopReason != "tool_use" {
		t.Fatalf("res = %+v", res)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "get_time" {
		t.Fatalf("toolcalls = %+v", res.ToolCalls)
	}
	if res.Usage == nil || res.Usage.TotalTokens != 15 {
		t.Fatalf("usage = %+v", res.Usage)
	}
}

func TestAnthropicToolRoundTrip(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body = mustDecodeBody(t, r)
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"done"}],"stop_reason":"end_turn"}`))
	}))
	defer srv.Close()

	p := NewAnthropic(srv.URL, "k")
	_, err := p.Chat(context.Background(), "m", ChatRequest{
		Messages: []Message{
			{Role: RoleUser, Text: "time?"},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "tu1", Name: "get_time", Arguments: `{"tz":"UTC"}`}}},
			{Role: RoleTool, ToolCallID: "tu1", Text: "12:00 UTC"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	msgs := body["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages = %v", msgs)
	}
	// assistant message carries a tool_use block
	ab := msgs[1].(map[string]any)["content"].([]any)
	if ab[0].(map[string]any)["type"] != "tool_use" {
		t.Fatalf("assistant block = %v", ab[0])
	}
	// tool result is a USER-role message with a tool_result block
	m2 := msgs[2].(map[string]any)
	if m2["role"] != "user" {
		t.Fatalf("tool result role = %v", m2["role"])
	}
	rb := m2["content"].([]any)
	if rb[0].(map[string]any)["type"] != "tool_result" || rb[0].(map[string]any)["tool_use_id"] != "tu1" {
		t.Fatalf("result block = %v", rb[0])
	}
}

func TestAnthropicImageBlock(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body = mustDecodeBody(t, r)
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"a cat"}],"stop_reason":"end_turn"}`))
	}))
	defer srv.Close()
	p := NewAnthropic(srv.URL, "k")
	_, err := p.Chat(context.Background(), "m", ChatRequest{
		Messages: []Message{{Role: RoleUser, Parts: []ContentPart{
			{Text: "what is this?"},
			{Media: &Media{Kind: MediaImage, Data: []byte("img"), MimeType: "image/jpeg"}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	msgs := body["messages"].([]any)
	blocks := msgs[0].(map[string]any)["content"].([]any)
	var img map[string]any
	for _, b := range blocks {
		if b.(map[string]any)["type"] == "image" {
			img = b.(map[string]any)
		}
	}
	if img == nil {
		t.Fatalf("no image block: %v", blocks)
	}
	src := img["source"].(map[string]any)
	if src["type"] != "base64" || src["media_type"] != "image/jpeg" {
		t.Fatalf("source = %v", src)
	}
}

// TestAnthropicThinkingCapture verifies the Anthropic decoder accumulates
// extended-thinking blocks into Result.Reasoning (persisted + shown in the
// UI like any reasoning) — and that the encoder side deliberately does NOT
// send a thinking block back (replay needs the per-turn signature we don't
// persist yet — see decodeAntResponse).
func TestAnthropicThinkingCapture(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body = mustDecodeBody(t, r)
		_, _ = w.Write([]byte(`{"content":[{"type":"thinking","thinking":"hmm, let me work it out","signature":"sig-abc"},{"type":"text","text":"the answer is 42"}],"stop_reason":"end_turn"}`))
	}))
	defer srv.Close()

	p := NewAnthropic(srv.URL, "k")
	res, err := p.Chat(context.Background(), "m", ChatRequest{
		Messages: []Message{{Role: RoleUser, Text: "solve it"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "the answer is 42" {
		t.Fatalf("text = %q", res.Text)
	}
	if res.Reasoning != "hmm, let me work it out" {
		t.Fatalf("reasoning = %q, want the thinking block text", res.Reasoning)
	}
	if res.ReasoningSignature != "sig-abc" {
		t.Fatalf("reasoning signature = %q, want the thinking block signature", res.ReasoningSignature)
	}

	// Replay WITH the signature: the encoder must send a thinking block
	// (thinking + signature) before the text block.
	_, err = p.Chat(context.Background(), "m", ChatRequest{
		Messages: []Message{
			{Role: RoleAssistant, Text: "the answer is 42", Reasoning: "hmm, let me work it out", ReasoningSignature: "sig-abc"},
			{Role: RoleUser, Text: "why?"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	msgs := body["messages"].([]any)
	ab := msgs[0].(map[string]any)["content"].([]any)
	if len(ab) != 2 || ab[0].(map[string]any)["type"] != "thinking" {
		t.Fatalf("replay content = %v, want thinking block first", ab)
	}
	tb := ab[0].(map[string]any)
	if tb["thinking"] != "hmm, let me work it out" || tb["signature"] != "sig-abc" {
		t.Fatalf("thinking block = %v, want the captured trace + signature", tb)
	}

	// Replay WITHOUT a signature: no thinking block may be sent (the API
	// requires the signature on replayed thinking blocks).
	_, err = p.Chat(context.Background(), "m", ChatRequest{
		Messages: []Message{
			{Role: RoleAssistant, Text: "the answer is 42", Reasoning: "hmm, let me work it out"},
			{Role: RoleUser, Text: "why?"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ab = body["messages"].([]any)[0].(map[string]any)["content"].([]any)
	for _, b := range ab {
		if b.(map[string]any)["type"] == "thinking" {
			t.Fatalf("encoder sent a thinking block without a signature: %v", b)
		}
	}
}

// TestAnthropicThinkingStreamSignature — streaming captures the thinking text
// (thinking_delta) AND the per-turn signature, which arrives with the
// finalized content block on content_block_stop.
func TestAnthropicThinkingStreamSignature(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm, "}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"let me work it out"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0,"content_block":{"type":"thinking","thinking":"hmm, let me work it out","signature":"sig-stream"}}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"the answer is 42"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}

event: message_stop
data: {"type":"message_stop"}
`))
	}))
	defer srv.Close()

	p := NewAnthropic(srv.URL, "k")
	var gotReasoning, gotSignature, gotText string
	_, err := p.Stream(context.Background(), "m", ChatRequest{
		Messages: []Message{{Role: RoleUser, Text: "solve it"}},
	}, func(c Chunk) error {
		gotText += c.TextDelta
		gotReasoning += c.ReasoningDelta
		if c.ReasoningSignature != "" {
			gotSignature = c.ReasoningSignature
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotText != "the answer is 42" {
		t.Fatalf("text = %q", gotText)
	}
	if gotReasoning != "hmm, let me work it out" {
		t.Fatalf("reasoning = %q, want the streamed thinking", gotReasoning)
	}
	if gotSignature != "sig-stream" {
		t.Fatalf("signature = %q, want the streamed block signature", gotSignature)
	}
}

func TestAnthropicEmbedUnsupported(t *testing.T) {
	p := NewAnthropic("http://127.0.0.1:0", "k")
	_, err := p.Embed(context.Background(), "m", []string{"x"})
	if err == nil {
		t.Fatal("expected embeddings to be unsupported on Anthropic")
	}
}
