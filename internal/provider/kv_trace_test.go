package provider

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestKVDecisionPerfLines pins the restore decision's audit trail: a
// low cache-hit ratio logs kv.check with the ratio and the restore
// that follows; a high ratio logs the check and no restore. Without
// these lines a restore on every call is undiagnosable from the log.
func TestKVDecisionPerfLines(t *testing.T) {
	var mu sync.Mutex
	restores := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/slots":
			_, _ = w.Write([]byte(`[{"id":0}]`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/slots/"):
			if r.URL.Query().Get("action") == "cache-hit" {
				_, _ = w.Write([]byte(`{"ratio":0.4}`))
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

	var buf bytes.Buffer
	old, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() { log.SetOutput(old); log.SetFlags(flags) }()

	p := NewLlama(srv.URL, "")
	_, err := p.Chat(context.Background(), "m", ChatRequest{
		Messages:       []Message{{Role: RoleUser, Text: "hi"}},
		ConversationID: "conv-trace",
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	got := buf.String()
	if !strings.Contains(got, `perf event=kv.check conv=conv-trace slot=0 ratio=0.4 ok=true`) {
		t.Fatalf("missing kv.check line:\n%s", got)
	}
	if !strings.Contains(got, `perf event=kv.restore conv=conv-trace slot=0 kind=conversation reason=ratio_below_threshold`) {
		t.Fatalf("missing kv.restore line:\n%s", got)
	}
	if restores != 1 {
		t.Fatalf("restores = %d, want 1", restores)
	}
}  
