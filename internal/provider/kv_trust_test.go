package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestKVCheckFailureTrustsOwnSlot pins the timeout fallback: when the
// cache-hit check fails (here: 500) and the slot was last served by
// THIS conversation, bevin trusts the in-memory cache and does not
// restore from disk — the first call (no prior state) still restores.
// A different conversation's slot state still restores.
func TestKVCheckFailureTrustsOwnSlot(t *testing.T) {
	var mu sync.Mutex
	restores := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/slots":
			_, _ = w.Write([]byte(`[{"id":0}]`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/slots/"):
			if r.URL.Query().Get("action") == "cache-hit" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			mu.Lock()
			if r.URL.Query().Get("action") == "restore" {
				restores++
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`))
		}
	}))
	defer srv.Close()

	p := NewLlama(srv.URL, "")
	chat := func(convID string) {
		t.Helper()
		if _, err := p.Chat(context.Background(), "m", ChatRequest{
			Messages:       []Message{{Role: RoleUser, Text: "hi"}},
			ConversationID: convID,
		}); err != nil {
			t.Fatalf("Chat(%s): %v", convID, err)
		}
	}
	chat("convA") // no prior state: restore from disk
	if restores != 1 {
		t.Fatalf("after first call restores = %d, want 1", restores)
	}
	chat("convA") // failed check, own slot state: trust in-memory, no restore
	if restores != 1 {
		t.Fatalf("after second call restores = %d, want 1 (own-slot trust)", restores)
	}
	chat("convB") // different conversation: restore its own cache
	if restores != 2 {
		t.Fatalf("after convB restores = %d, want 2", restores)
	}
}
