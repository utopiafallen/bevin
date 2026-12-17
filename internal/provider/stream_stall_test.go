package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// shortenStall narrows the stall window for the duration of the test.
func shortenStall(t *testing.T, d time.Duration) {
	t.Helper()
	old := streamStallAfterNs.Load()
	streamStallAfterNs.Store(int64(d))
	t.Cleanup(func() { streamStallAfterNs.Store(old) })
}

// stallSSEServer serves a stream request, optionally writes one SSE line,
// then goes silent WITHOUT closing: a dead connection (no data, no FIN, no
// RST — the machine behind the endpoint is gone). The handler never ends
// the exchange on its own; it yields when the test's done channel closes
// (cleanup) so srv.Close does not wait on the (simulated) dead client.
func stallSSEServer(t *testing.T, firstLine string) *httptest.Server {
	t.Helper()
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if firstLine != "" {
			_, _ = w.Write([]byte(firstLine))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
		}
		<-done
	}))
	t.Cleanup(srv.Close) // registered first, runs LAST (LIFO)
	t.Cleanup(func() { close(done) })
	return srv
}

func stallRequest() ChatRequest {
	return ChatRequest{Messages: []Message{{Role: RoleUser, Text: "hi"}}}
}

// wantStallStream pins the contract for a dead stream: the call RETURNS
// (before the fix the read blocked forever — the stream client has no
// client-level timeout and nothing else could break it) with
// ErrStreamStalled, in bounded time.
func wantStallStream(t *testing.T, p Provider) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	res, err := p.Stream(ctx, "m", stallRequest(), nil)
	if err == nil {
		t.Fatalf("stalled stream returned no error (res=%+v)", res)
	}
	if !errors.Is(err, ErrStreamStalled) {
		t.Fatalf("stalled stream err = %v, want ErrStreamStalled", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("stall fired after %v (want ~streamStallAfterNs)", d)
	}
}

// TestOpenAIStreamStall — a stream whose connection dies (silence, no RST)
// fails with ErrStreamStalled in bounded time. Both phases: dead before the
// response headers, and dead mid-stream after a chunk.
func TestOpenAIStreamStall(t *testing.T) {
	shortenStall(t, 300*time.Millisecond)
	t.Run("dead before headers", func(t *testing.T) {
		srv := stallSSEServer(t, "")
		p, err := New("openai", srv.URL+"/v1", "k")
		if err != nil {
			t.Fatal(err)
		}
		wantStallStream(t, p)
	})
	t.Run("dead mid-stream", func(t *testing.T) {
		srv := stallSSEServer(t, "data: {\"choices\":[{\"delta\":{\"content\":\"par\"}}]}\n\n")
		p, err := New("openai", srv.URL+"/v1", "k")
		if err != nil {
			t.Fatal(err)
		}
		wantStallStream(t, p)
	})
}

func TestLlamaStreamStall(t *testing.T) {
	shortenStall(t, 300*time.Millisecond)
	srv := stallSSEServer(t, "data: {\"choices\":[{\"delta\":{\"content\":\"par\"}}]}\n\n")
	p, err := New("llama", srv.URL, "k")
	if err != nil {
		t.Fatal(err)
	}
	wantStallStream(t, p)
}

func TestAnthropicStreamStall(t *testing.T) {
	shortenStall(t, 300*time.Millisecond)
	srv := stallSSEServer(t, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3}}}\n\n")
	p, err := New("anthropic", srv.URL, "k")
	if err != nil {
		t.Fatal(err)
	}
	wantStallStream(t, p)
}

// TestOpenAIStreamSlowButAlive — a stream that keeps sending is never
// stalled: each inter-chunk gap is UNDER the window (any byte on the wire
// resets the clock), so a slow-but-alive model completes clean.
func TestOpenAIStreamSlowButAlive(t *testing.T) {
	shortenStall(t, 300*time.Millisecond)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		for _, s := range []string{`data: {"choices":[{"delta":{"content":"a "}}]}` + "\n\n",
			`data: {"choices":[{"delta":{"content":"b "}}]}` + "\n\n",
			`data: {"choices":[{"delta":{"content":"c"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"} {
			_, _ = w.Write([]byte(s))
			fl.Flush()
			time.Sleep(200 * time.Millisecond) // under the 300ms window
		}
	}))
	defer srv.Close()
	p, err := New("openai", srv.URL+"/v1", "k")
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Stream(context.Background(), "m", stallRequest(), nil)
	if err != nil {
		t.Fatalf("slow-but-alive stream failed: %v", err)
	}
	if res.Text != "a b c" {
		t.Fatalf("text = %q, want %q", res.Text, "a b c")
	}
}
