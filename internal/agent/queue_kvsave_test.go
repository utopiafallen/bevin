package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/provider"
)

// TestQueueEntrySavesLlamaCache pins the RELEASE-save rule's queue-entry
// seam: a conversation that ENTERS the queue (the pool is full — it never
// held a slot this epoch) gets its llama slot's live KV saved at entry, so
// a same-slot neighbor's clobber while it waits loses nothing (and a
// failed previous release-save is healed). The other two queue entries
// save at their own seams (saveKVBeforeYield, saveKVOnRelease).
func TestQueueEntrySavesLlamaCache(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	splitEndpoints(cfg)

	// A llama stub: the slot list + the save action (recorded). Everything
	// else (cache-hit, restore, the pin's stream) answers 200/empty.
	var mu sync.Mutex
	var saves []string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/slots" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`[{"id":0}]`))
		case strings.Contains(r.URL.RawQuery, "action=save"):
			mu.Lock()
			saves = append(saves, r.URL.Path+"?"+r.URL.RawQuery)
			mu.Unlock()
		default:
			// 200, empty body — good enough for the best-effort cache ops.
		}
	}))
	defer stub.Close()
	ll := provider.NewLlama(stub.URL, "k")
	a.providers["m1"] = ll

	// Pin the conversation on the stub's only slot (one streamed turn —
	// prepareSlotCache assigns + pins the slot; the stream itself gets an
	// empty 200).
	if _, err := ll.Stream(context.Background(), "m", provider.ChatRequest{
		ConversationID: "c1",
		Messages:       []provider.Message{{Role: provider.RoleUser, Text: "hi"}},
	}, nil); err != nil {
		t.Fatalf("pin stream: %v", err)
	}

	// A holder keeps m1's only slot (the pool is full — the next job
	// ENTERS the queue).
	holderStarted := make(chan struct{})
	releaseHolder := make(chan struct{})
	doneHolder := make(chan error, 1)
	go func() {
		doneHolder <- a.sched.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "m1"}, func(context.Context) error {
			close(holderStarted)
			<-releaseHolder
			return nil
		})
	}()
	<-holderStarted

	queuedDone := make(chan error, 1)
	go func() {
		queuedDone <- a.sched.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "m1"}, func(context.Context) error { return nil })
	}()
	// The hook fires synchronously in Submit right after the enqueue; the
	// save is a quick local POST — poll for it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(saves)
		mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			close(releaseHolder)
			t.Fatal("no slot-cache save on queue entry (the RELEASE-save rule's queue-entry seam)")
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(releaseHolder)
	if err := <-queuedDone; err != nil {
		t.Fatalf("queued job: %v", err)
	}
	if err := <-doneHolder; err != nil {
		t.Fatalf("holder: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(saves) != 1 {
		t.Fatalf("queue-entry saves = %d (%v), want 1", len(saves), saves)
	}
	if !strings.Contains(saves[0], "action=save") {
		t.Fatalf("unexpected save call: %v", saves[0])
	}
}
