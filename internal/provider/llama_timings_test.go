package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestLlamaTimingsParsed pins the llama.cpp `timings` object: the
// prefill/decode split rides the final stream chunk and the
// non-streaming response into Usage, where the perf log reads it.
func TestLlamaTimingsParsed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"hi"},"finish_reason":""}],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}}`+"\n\n")
		fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110},"timings":{"prompt_ms":4389.903,"predicted_ms":912.4,"prompt_n":100,"predicted_n":10}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	l := NewLlama(srv.URL, "")
	res, err := l.Stream(context.Background(), "m", ChatRequest{}, func(Chunk) error { return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if res.Usage == nil || res.Usage.PromptMS != 4389 || res.Usage.PredictedMS != 912 || res.Usage.PromptN != 100 || res.Usage.PredictedN != 10 {
		t.Fatalf("stream usage = %+v, want prompt_ms 4389 (truncated from 4389.903) predicted_ms 912 prompt_n 100 predicted_n 10", res.Usage)
	}

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":50,"completion_tokens":5,"total_tokens":55},"timings":{"prompt_ms":300.7,"predicted_ms":120.9,"prompt_n":50,"predicted_n":5}}`)
	}))
	defer srv2.Close()
	l2 := NewLlama(srv2.URL, "")
	res2, err := l2.Chat(context.Background(), "m", ChatRequest{})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res2.Usage == nil || res2.Usage.PromptMS != 300 || res2.Usage.PredictedMS != 120 || res2.Usage.PredictedN != 5 {
		t.Fatalf("chat usage = %+v, want prompt_ms 300 predicted_ms 120 predicted_n 5", res2.Usage)
	}
}
