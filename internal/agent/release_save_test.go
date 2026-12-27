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

// llamaSaveTestAgent builds a test agent with m1 on a llama stub that
// records action=save calls, and pins conversation "c1" on the stub's only
// slot (a conversation whose slot was never pinned is a no-op in the save
// itself — every job in the tests below is c1's).
func llamaSaveTestAgent(t *testing.T) (*Agent, *httptest.Server, *sync.Mutex, *[]string) {
	t.Helper()
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	splitEndpoints(cfg)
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
	ll := provider.NewLlama(stub.URL, "k")
	a.providers["m1"] = ll
	if _, err := ll.Stream(context.Background(), "m", provider.ChatRequest{
		ConversationID: "c1",
		Messages:       []provider.Message{{Role: provider.RoleUser, Text: "hi"}},
	}, nil); err != nil {
		t.Fatalf("pin stream: %v", err)
	}
	return a, stub, &mu, &saves
}

func assertSaves(t *testing.T, mu *sync.Mutex, saves *[]string, want int) {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	if len(*saves) != want {
		t.Fatalf("saves = %d (%v), want %d", len(*saves), *saves, want)
	}
	for _, s := range *saves {
		if !strings.Contains(s, "action=save") {
			t.Fatalf("unexpected save call: %v", s)
		}
	}
}

// TestPoolExitSavesLlamaCache pins the RELEASE-save invariant: ANY return of
// a held slot — the conversation leaving its pool — saves the
// conversation's llama slot cache, and a known-unhealthy pool skips the
// save (the file already holds the last healthy turn's state).
func TestPoolExitSavesLlamaCache(t *testing.T) {
	a, stub, mu, saves := llamaSaveTestAgent(t)
	defer stub.Close()

	// (1) Turn end: a job that runs and completes → the release saves.
	if err := a.sched.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "m1"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("job: %v", err)
	}
	assertSaves(t, mu, saves, 1)

	// (2) Cancel while holding: the job holds the slot when its context is
	// canceled → the drop's release saves.
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- a.sched.Submit(ctx, JobInfo{Handle: "u2", ConvID: "c1", ModelID: "m1"}, func(jobCtx context.Context) error {
			close(started)
			<-jobCtx.Done()
			return nil
		})
	}()
	<-started
	cancel()
	if err := <-done; err != nil && err != context.Canceled {
		t.Fatalf("canceled job: %v", err)
	}
	assertSaves(t, mu, saves, 2)

	// (3) Yield: the job yields mid-run (an empty queue re-grants it
	// straight away) → the yield's release saves, and the turn-end release
	// saves again.
	if err := a.sched.Submit(context.Background(), JobInfo{Handle: "u3", ConvID: "c1", ModelID: "m1"}, func(jobCtx context.Context) error {
		if y := YieldFromContext(jobCtx); y != nil {
			if _, err := y(); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("yield job: %v", err)
	}
	assertSaves(t, mu, saves, 4)

	// (4) Known-unhealthy pool: the save is skipped (a dead endpoint cannot
	// serve it, and the file already holds the last healthy state).
	a.setHealthState("m1", &modelHealth{checked: true, healthy: false, lastErr: "down"})
	if err := a.sched.Submit(context.Background(), JobInfo{Handle: "u4", ConvID: "c1", ModelID: "m1"}, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("unhealthy-pool job: %v", err)
	}
	assertSaves(t, mu, saves, 4)
}

// TestPoolExitSavesOnHeldPoolBackend pins the save target: a job granted
// into a sibling pool (the queue migration) saves on THAT backend at
// exit, not on its home pool's — the conversation's cache lives where the
// turn executed, and saving on the home backend would persist the wrong
// conversation contents.
func TestPoolExitSavesOnHeldPoolBackend(t *testing.T) {
	a, cfg, _ := newTestAgent(t)
	defer a.Close()
	splitEndpoints(cfg)
	sameUpstreamCfg(t, cfg) // m2 satisfies m1 (the same display name)
	var mu sync.Mutex
	var saves1, saves2 []string
	stub := func(dst *[]string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.RawQuery, "action=save") {
				mu.Lock()
				*dst = append(*dst, r.URL.Path+"?"+r.URL.RawQuery)
				mu.Unlock()
			}
		}))
	}
	s1 := stub(&saves1)
	defer s1.Close()
	s2 := stub(&saves2)
	defer s2.Close()
	ll1 := provider.NewLlama(s1.URL, "k")
	ll2 := provider.NewLlama(s2.URL, "k")
	a.providers["m1"] = ll1
	a.providers["m2"] = ll2
	// Pin c1 on BOTH backends so either save target is observable.
	for _, ll := range []*provider.Llama{ll1, ll2} {
		if _, err := ll.Stream(context.Background(), "m", provider.ChatRequest{
			ConversationID: "c1",
			Messages:       []provider.Message{{Role: provider.RoleUser, Text: "hi"}},
		}, nil); err != nil {
			t.Fatalf("pin stream: %v", err)
		}
	}
	a.sched.SetMigration(a.modelSatisfyingPools, 100*time.Millisecond)

	// A holder keeps m1's (home) slot; c1's job queues and migrates to m2.
	holderStarted := make(chan struct{})
	releaseHolder := make(chan struct{})
	go func() {
		_ = a.sched.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "m1"}, func(context.Context) error {
			close(holderStarted)
			<-releaseHolder
			return nil
		})
	}()
	<-holderStarted
	done := make(chan error, 1)
	go func() {
		done <- a.sched.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "m1"}, func(context.Context) error { return nil })
	}()
	if err := <-done; err != nil {
		t.Fatalf("migrated job: %v", err)
	}
	close(releaseHolder)
	mu.Lock()
	defer mu.Unlock()
	if len(saves2) != 1 || len(saves1) != 0 {
		t.Fatalf("saves: home(m1)=%v sibling(m2)=%v, want exactly one save on the sibling (the pool the job ran in)", saves1, saves2)
	}
}
