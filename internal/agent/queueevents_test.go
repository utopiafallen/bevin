package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/utopiafallen/bevin/internal/provider"
	"github.com/utopiafallen/bevin/internal/store"
)

// TestTurnStreamQueueExtensionRowEvents pins the row-identity chunk
// sequence of a QUEUE-EXTENDED turn: a final answer is final only when
// the queue is empty — a queued row extends the turn, and the UI's row
// structure must survive the extension. The answer is tool-less (no
// tool event to mark the boundary), so the sequence must carry:
//
//	user (turn start) -> reply_start (call 1) -> assistant (the answer
//	row, persisted on the extension — the UI tags its live row, so the
//	delivered row that follows lands BELOW it) -> reply_start (call 2)
//	-> reply_seq (the extended final).
//
// Without the "assistant" event the answer's row stays untagged when
// the delivery lands (the row-order guess is wrong); without the second
// "reply_start" the extended reply's content writes into the answer's
// row (the thinking-over-the-finished-reply bug).
func TestTurnStreamQueueExtensionRowEvents(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}
	// The queued row: the turn's final answer extends the turn for it.
	q, err := us.EnqueueUserMessage(convID, "and now the extension", nil, nil, "")
	if err != nil {
		t.Fatalf("EnqueueUserMessage: %v", err)
	}

	// The fake OAI endpoint: call 1 = the (extended) answer, call 2 =
	// the extended final.
	var mu sync.Mutex
	nCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		nCalls++
		n := nCalls
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		write := func(s string) { _, _ = w.Write([]byte(s)); f.Flush() }
		if n == 1 {
			write("data: {\"choices\":[{\"delta\":{\"content\":\"first answer\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}}\n\n")
		} else {
			write("data: {\"choices\":[{\"delta\":{\"content\":\"extended answer\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":3,\"total_tokens\":12}}\n\n")
		}
		write("data: [DONE]\n\n")
	}))
	defer srv.Close()

	a.providers["m1"] = &provider.OpenAI{BaseURL: srv.URL, APIKey: "k", HTTP: &http.Client{}, StreamHTTP: &http.Client{}}

	var chunks []provider.Chunk
	_, reply, err := a.TurnStream(context.Background(), "u1", convID, "start", nil, nil, 0, func(c provider.Chunk) error {
		mu.Lock()
		chunks = append(chunks, c)
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("TurnStream: %v", err)
	}
	if reply != "extended answer" {
		t.Fatalf("reply = %q, want \"extended answer\" (the extended final)", reply)
	}
	mu.Lock()
	defer mu.Unlock()

	// The row-identity sub-sequence, in order.
	type ident struct {
		kind string
		seq  int
	}
	var seq []ident
	for _, c := range chunks {
		switch {
		case c.UserSeq != nil:
			seq = append(seq, ident{"user", *c.UserSeq})
		case c.AssistantSeq != nil:
			seq = append(seq, ident{"assistant", *c.AssistantSeq})
		case c.ReplyStart:
			seq = append(seq, ident{"reply_start", -1})
		case c.ReplySeq != nil:
			seq = append(seq, ident{"reply_seq", *c.ReplySeq})
		}
	}
	// Seqs: user input 0, the mid-turn answer row 1, the steering header
	// (checkin) row 2, the delivered row 3, the extended final 4.
	want := []ident{
		{"user", 0},         // the turn's input (the conversation's first user row)
		{"reply_start", -1}, // call 1
		{"assistant", 1},    // the answer row (persisted on the extension)
		{"reply_start", -1}, // call 2
		{"reply_seq", 4},    // the extended final
	}
	if len(seq) != len(want) {
		t.Fatalf("row-identity chunks = %v, want %v", seq, want)
	}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("row-identity chunk %d = %+v, want %+v (full: %v)", i, seq[i], want[i], seq)
		}
	}

	// The store state: the answer row precedes the steering header row,
	// which precedes the delivered row, which precedes the extended final
	// (the wire order the KV cache holds).
	msgs, err := us.ListMessages(convID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 5 {
		t.Fatalf("messages = %d, want 5 (user, answer, header, delivered, extended final)", len(msgs))
	}
	var delivered *store.Message
	for i := range msgs {
		if msgs[i].Role == "user" && strings.Contains(msgs[i].Content, "and now the extension") {
			delivered = &msgs[i]
		}
	}
	if delivered == nil {
		t.Fatal("mid-turn delivered user row not found")
	}
	wantToken := fmt.Sprintf("queue-%d", q.ID)
	if delivered.ClientToken != wantToken {
		t.Fatalf("mid-turn delivered token = %q, want %q", delivered.ClientToken, wantToken)
	}
	roles := ""
	for _, m := range msgs {
		switch m.Role {
		case "user":
			roles += "u"
		case "checkin":
			roles += "c"
		default:
			roles += "a"
		}
	}
	if roles != "uacua" {
		t.Fatalf("role order = %q, want \"uacua\" (the answer precedes the header, which precedes the delivered row)", roles)
	}
	if msgs[2].Role != "checkin" || msgs[2].Content != midTurnSteerHeader {
		t.Fatalf("header row = %q/%q, want the steering header checkin row", msgs[2].Role, msgs[2].Content)
	}
	if !strings.Contains(msgs[3].Content, "and now the extension") {
		t.Fatalf("delivered row content = %q, want the queued row's content", msgs[3].Content)
	}
}

// TestTurnStreamClientTokenEcho pins the row-identity echo: the client
// token the send POST named (on the queued row) must ride the "user"
// chunk (Chunk.ClientToken) — the key the client binds its optimistic
// row by — and persist on the user row (Message.ClientToken, the key
// the pull/sync adoption binds by). An old client's send without a token
// receives the deterministic queue-id fallback identity.
func TestTurnStreamClientTokenEcho(t *testing.T) {
	a, _, _ := newTestAgent(t)
	defer a.Close()

	convID, err := a.EnsureConversation(context.Background(), "u1", "", "test")
	if err != nil {
		t.Fatalf("EnsureConversation: %v", err)
	}
	us, err := a.userStore("u1")
	if err != nil {
		t.Fatalf("userStore: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		write := func(s string) { _, _ = w.Write([]byte(s)); f.Flush() }
		write("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1,\"total_tokens\":6}}\n\n")
		write("data: [DONE]\n\n")
	}))
	defer srv.Close()
	a.providers["m1"] = &provider.OpenAI{BaseURL: srv.URL, APIKey: "k", HTTP: &http.Client{}, StreamHTTP: &http.Client{}}

	run := func(tok string) (*provider.Chunk, *store.Message) {
		t.Helper()
		q, err := us.EnqueueUserMessage(convID, "one send", nil, nil, tok)
		if err != nil {
			t.Fatalf("EnqueueUserMessage: %v", err)
		}
		var userChunk *provider.Chunk
		_, _, err = a.TurnStream(context.Background(), "u1", convID, "", nil, nil, q.ID, func(c provider.Chunk) error {
			if c.UserSeq != nil && userChunk == nil {
				cc := c
				userChunk = &cc
			}
			return nil
		})
		if err != nil {
			t.Fatalf("TurnStream: %v", err)
		}
		msgs, err := us.ListMessages(convID)
		if err != nil {
			t.Fatalf("ListMessages: %v", err)
		}
		var last *store.Message // this run's user row (the newest one)
		for i := range msgs {
			if msgs[i].Role == "user" {
				last = &msgs[i]
			}
		}
		if last == nil {
			t.Fatal("no user message persisted")
		}
		return userChunk, last
	}

	// A token-bearing send: the echo rides the "user" chunk AND the row.
	chunk, m := run("tok-abc")
	if chunk == nil || chunk.ClientToken == nil || *chunk.ClientToken != "tok-abc" {
		t.Fatalf("the user chunk must echo the client token: %+v", chunk)
	}
	if m.ClientToken != "tok-abc" {
		t.Fatalf("the persisted user row must carry the token: %q", m.ClientToken)
	}

	// A tokenless send (an old client): the server supplies the queue-id
	// fallback identity on both the chunk and the persisted row.
	chunk2, m2 := run("")
	if chunk2 == nil || chunk2.ClientToken == nil || chunk2.QueueRowID == nil {
		t.Fatalf("a tokenless send must echo its queue identity: %+v", chunk2)
	}
	wantFallback := fmt.Sprintf("queue-%d", *chunk2.QueueRowID)
	if *chunk2.ClientToken != wantFallback {
		t.Fatalf("tokenless chunk token = %q, want %q", *chunk2.ClientToken, wantFallback)
	}
	if m2.ClientToken != wantFallback {
		t.Fatalf("tokenless persisted token = %q, want %q", m2.ClientToken, wantFallback)
	}
}
