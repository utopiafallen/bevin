package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// rerouteHarness is a scheduler wired with the re-route policy: pools a/b/c
// serve the SAME upstream model (a + b on endpoint u1, c on u2 — the user's
// machines), d is a different model (it never satisfies), and routeInfo's
// down-set is mutable (the health-flip seam).
type rerouteHarness struct {
	s    *Scheduler
	mu   sync.Mutex
	down map[string]string // pool → dead base URL ("" = entry-level)
}

func newRerouteHarness(t *testing.T) *rerouteHarness {
	t.Helper()
	h := &rerouteHarness{down: map[string]string{}}
	urls := map[string]string{"a": "u1", "b": "u1", "c": "u2"}
	h.s = NewScheduler(func(string) int { return 1 })
	h.s.SetMigration(func(id, excl string) []string {
		if _, ok := urls[id]; !ok {
			return []string{id} // a different (or removed) model satisfies only itself
		}
		var out []string
		for _, p := range []string{"a", "b", "c"} {
			if p == id {
				out = append(out, p) // the home pool is always included
				continue
			}
			if excl != "" && urls[p] == excl {
				continue // a different key hits the same dead server
			}
			out = append(out, p)
		}
		return out
	}, 10*time.Millisecond)
	h.s.SetRouteInfo(func(id string) (bool, string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		url, ok := h.down[id]
		if !ok {
			return true, ""
		}
		return false, url
	})
	return h
}

func (h *rerouteHarness) setDown(pool, url string) {
	h.mu.Lock()
	h.down[pool] = url
	h.mu.Unlock()
}

func (h *rerouteHarness) setUp(pool string) {
	h.mu.Lock()
	delete(h.down, pool)
	h.mu.Unlock()
}

// waitRerouteLoad polls the scheduler's load until the predicate holds.
func waitRerouteLoad(t *testing.T, s *Scheduler, what string, ok func(map[string]PoolLoad) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if ok(s.Load()) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s (load: %+v)", what, s.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestReRouteGrantsFreeSatisfyingPool pins the re-route: a running job whose
// model call failed gives up its slot (the pool-exit hook fires — the
// release-save) and is granted a free slot in a satisfying pool, where the
// "retry" runs — the job is accounted in the pool it actually runs in.
func TestReRouteGrantsFreeSatisfyingPool(t *testing.T) {
	h := newRerouteHarness(t)
	s := h.s
	var mu sync.Mutex
	releases := 0
	s.SetOnRelease(func(JobInfo) {
		mu.Lock()
		releases++
		mu.Unlock()
	})
	started := make(chan struct{})
	done := make(chan error, 1)
	regrouted := make(chan string, 1)
	go func() {
		done <- s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "a"}, func(jobCtx context.Context) error {
			close(started)
			reroute := ReRouteFromContext(jobCtx)
			if reroute == nil {
				t.Error("no re-route function on the job context")
				return nil
			}
			pool, err := reroute("")
			regrouted <- pool
			return err
		})
	}()
	<-started
	select {
	case p := <-regrouted:
		if p != "b" {
			t.Fatalf("re-route = %q, want b (catalog order: b before c)", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the re-route did not grant a slot")
	}
	<-done
	// b was free; c never was (no holder): the grant went to b in catalog
	// order. The release fired for the slot the job left (a) and the one
	// it finished in (b) — every pool exit saves.
	if l := s.Load()["a"]; l.Busy != 0 || len(l.Running) != 0 {
		t.Fatalf("a load = %+v, want empty (the job left a)", l)
	}
	mu.Lock()
	n := releases
	mu.Unlock()
	if n != 2 {
		t.Fatalf("pool-exit hook fired %d times, want 2 (a's exit + b's exit)", n)
	}
}

// TestReRouteKeepsSlotWithoutSatisfyingPool pins the no-candidate case: a
// job on a model with no other pool keeps its slot (the turn's tier-2 last
// resort stands) — the scheduler never parks a job with nowhere to go.
func TestReRouteKeepsSlotWithoutSatisfyingPool(t *testing.T) {
	h := newRerouteHarness(t)
	s := h.s
	started := make(chan struct{})
	keptSlot := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	var pool string
	var rerr error
	go func() {
		done <- s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "d"}, func(jobCtx context.Context) error {
			close(started)
			reroute := ReRouteFromContext(jobCtx)
			if reroute == nil {
				t.Error("no re-route function on the job context")
				return nil
			}
			pool, rerr = reroute("")
			if errors.Is(rerr, errNoReroute) {
				close(keptSlot)
				<-release
				return nil // the caller's last resort runs on this slot
			}
			return rerr
		})
	}()
	<-started
	<-keptSlot
	if l := s.Load()["d"]; l.Busy != 1 || len(l.Running) != 1 {
		t.Fatalf("d load = %+v, want the job still holding its slot (errNoReroute keeps it)", l)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("job: %v", err)
	}
	if !errors.Is(rerr, errNoReroute) {
		t.Fatalf("re-route = (%q, %v), want errNoReroute", pool, rerr)
	}
}

// TestReRouteParksUntilSatisfyingPoolFrees pins the parking case: every
// satisfying pool is busy, so the re-routed job parks in its OWN pool's
// queue (the dashboard shows it where the pin says) and the next freeing
// event in a satisfying pool pulls it at once (no 10-second wait — a
// routed job is eligible immediately).
func TestReRouteParksUntilSatisfyingPoolFrees(t *testing.T) {
	h := newRerouteHarness(t)
	s := h.s
	releaseB := make(chan struct{})
	doneB := make(chan error, 1)
	go func() {
		doneB <- s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "b"}, func(context.Context) error { <-releaseB; return nil })
	}()
	releaseC := make(chan struct{})
	doneC := make(chan error, 1)
	go func() {
		doneC <- s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "c"}, func(context.Context) error { <-releaseC; return nil })
	}()
	waitRerouteLoad(t, s, "the holders", func(l map[string]PoolLoad) bool { return l["b"].Busy == 1 && l["c"].Busy == 1 })
	started := make(chan struct{})
	done := make(chan error, 1)
	regrouted := make(chan string, 1)
	go func() {
		done <- s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "a"}, func(jobCtx context.Context) error {
			close(started)
			pool, err := ReRouteFromContext(jobCtx)("")
			regrouted <- pool
			return err
		})
	}()
	<-started
	waitRerouteLoad(t, s, "the parked job (waiting in its own pool's queue)", func(l map[string]PoolLoad) bool {
		return len(l["a"].Waiting) == 1 && l["a"].Waiting[0].ConvID == "c1"
	})
	select {
	case p := <-regrouted:
		t.Fatalf("re-route returned %q while every satisfying pool is busy (it must park)", p)
	case <-time.After(200 * time.Millisecond):
	}
	close(releaseB) // the freeing event pulls the parked job to b
	select {
	case p := <-regrouted:
		if p != "b" {
			t.Fatalf("re-route = %q, want b (the freed satisfying pool pulls the routed job at once)", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the parked job was not pulled to the freed pool")
	}
	if err := <-done; err != nil {
		t.Fatalf("job: %v", err)
	}
	close(releaseC)
	<-doneB
	<-doneC
}

// TestRoutedJobReallowedWhenHomeRecovers pins the initial-schedule routing's
// recovery path: a job submitted to a known-down pool parks in its queue
// (the only candidate is busy), and the pool's next dispatch after recovery
// re-allows it — it runs in its own pool.
func TestRoutedJobReallowedWhenHomeRecovers(t *testing.T) {
	h := newRerouteHarness(t)
	s := h.s
	// c holds its only slot (the job's only candidate — b is on the dead
	// URL — is busy).
	releaseC := make(chan struct{})
	doneC := make(chan error, 1)
	go func() {
		doneC <- s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "c"}, func(context.Context) error { <-releaseC; return nil })
	}()
	waitRerouteLoad(t, s, "the holder", func(l map[string]PoolLoad) bool { return l["c"].Busy == 1 })
	h.setDown("a", "u1") // a is known-down (endpoint-level — b on u1 is excluded too)
	started := make(chan struct{})
	done := make(chan error, 1)
	var grantModel string
	var grantRouted bool
	go func() {
		done <- s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "a"}, func(jobCtx context.Context) error {
			if g, ok := queueGrantFromContext(jobCtx); ok {
				grantModel, grantRouted = g.model, g.routed
			}
			close(started)
			return nil
		})
	}()
	waitRerouteLoad(t, s, "the parked job", func(l map[string]PoolLoad) bool { return len(l["a"].Waiting) == 1 })
	h.setUp("a") // the endpoint recovers (the probe's flip pokes in production)
	s.Poke("a")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the job did not run after its pool recovered (the re-allow missed)")
	}
	if err := <-done; err != nil {
		t.Fatalf("job: %v", err)
	}
	if grantModel != "a" || !grantRouted {
		t.Fatalf("grant = (%q, routed=%v), want (a, true) — the recovered home re-allows its queued job", grantModel, grantRouted)
	}
	close(releaseC)
	<-doneC
}

// TestSubmitRoutedImmediate pins the initial-schedule routing: a job
// submitted to a known-down pool runs in a satisfying pool at t=0 — never
// in its own pool, and never on the dead endpoint's other entries (a
// different key hits the same dead server).
func TestSubmitRoutedImmediate(t *testing.T) {
	h := newRerouteHarness(t)
	s := h.s
	h.setDown("a", "u1")
	var grantModel string
	var grantRouted bool
	if err := s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "a"}, func(jobCtx context.Context) error {
		if g, ok := queueGrantFromContext(jobCtx); ok {
			grantModel, grantRouted = g.model, g.routed
		}
		return nil
	}); err != nil {
		t.Fatalf("job: %v", err)
	}
	// b is excluded (the dead URL u1) → the grant is c.
	if grantModel != "c" || !grantRouted {
		t.Fatalf("grant = (%q, routed=%v), want (c, true)", grantModel, grantRouted)
	}
	if l := s.Load()["a"]; l.Busy != 0 || len(l.Waiting) != 0 {
		t.Fatalf("a load = %+v, want empty (the job never touched its own pool)", l)
	}
}

// TestSubmitRunsInHomeWithoutCandidate pins the no-candidate rule: a job
// submitted to a known-down pool whose model has NO other pool runs in its
// own pool as usual — its call will fail, and the turn's failover owns it
// (routing it away would park it with nowhere to go: a hung turn).
func TestSubmitRunsInHomeWithoutCandidate(t *testing.T) {
	h := newRerouteHarness(t)
	s := h.s
	h.setDown("d", "u9")
	ran := false
	if err := s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "d"}, func(context.Context) error {
		ran = true
		return nil
	}); err != nil {
		t.Fatalf("job: %v", err)
	}
	if !ran {
		t.Fatal("the job never ran — with no satisfying pool it must run in its own pool (the call fails, the failover owns it)")
	}
}

// TestRoutedJobSkipsOwnQueueFIFO pins the lazy marking: a job that queued in
// its pool while it was routable is marked routed when the pool goes down
// (the flip's dispatch) — it does not take the pool's freed slot (it would
// just fail on the dead endpoint), it does not block the pool's own FIFO,
// and a freeing event in a healthy satisfying pool pulls it at once.
func TestRoutedJobSkipsOwnQueueFIFO(t *testing.T) {
	h := newRerouteHarness(t)
	s := h.s
	// The holder keeps a's only slot; J2 queues behind it (a is routable
	// at submit time — a plain waiting job).
	releaseX := make(chan struct{})
	doneX := make(chan error, 1)
	go func() {
		doneX <- s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "a"}, func(context.Context) error { <-releaseX; return nil })
	}()
	waitRerouteLoad(t, s, "the holder", func(l map[string]PoolLoad) bool { return l["a"].Busy == 1 })
	doneJ2 := make(chan string, 1)
	go func() {
		err := s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c2", ModelID: "a"}, func(jobCtx context.Context) error {
			g, _ := queueGrantFromContext(jobCtx)
			doneJ2 <- g.model
			return nil
		})
		if err != nil {
			t.Errorf("J2: %v", err)
		}
	}()
	waitRerouteLoad(t, s, "J2 queued behind the holder", func(l map[string]PoolLoad) bool { return len(l["a"].Waiting) == 1 })
	// a goes down while J2 waits (the flip pokes in production).
	h.setDown("a", "u1")
	s.Poke("a")
	close(releaseX) // a's only slot frees — J2 must NOT take it
	<-doneX
	waitRerouteLoad(t, s, "J2 still waiting with a free (dead) slot", func(l map[string]PoolLoad) bool {
		return len(l["a"].Waiting) == 1 && l["a"].Busy == 0
	})
	// A freeing event in the healthy satisfying pool pulls J2 at once.
	releaseC := make(chan struct{})
	doneC := make(chan error, 1)
	go func() {
		doneC <- s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "c"}, func(context.Context) error { <-releaseC; return nil })
	}()
	waitRerouteLoad(t, s, "the c holder", func(l map[string]PoolLoad) bool { return l["c"].Busy == 1 })
	close(releaseC)
	select {
	case p := <-doneJ2:
		if p != "c" {
			t.Fatalf("J2 ran in %q, want c (pulled by the freeing satisfying pool)", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("J2 was not pulled to c")
	}
	<-doneC
}

// TestLoadQueuedJobDecisionReasons pins the admin dashboard's "why
// waiting" context: Load's QueuedJob records name the decision that
// keeps each job queued — under the migration threshold, frozen, a
// migration-ready job with nowhere free, or a routed job parked on a
// dead home pool.
func TestLoadQueuedJobDecisionReasons(t *testing.T) {
	// Under the threshold (long one, so the job stays ineligible): a free
	// sibling does not help until the wait matures.
	s := migrateSched(t, 1, 1, 30*time.Second)
	holderStarted := make(chan struct{})
	releaseHolder := make(chan struct{})
	go func() {
		_ = s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "m1"}, func(context.Context) error {
			close(holderStarted)
			<-releaseHolder
			return nil
		})
	}()
	<-holderStarted
	go func() {
		_ = s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "m1"}, func(context.Context) error { return nil })
	}()
	waitLoad(t, s, "the job to queue in m1", func(l map[string]PoolLoad) bool {
		return len(l["m1"].Waiting) == 1
	})
	w := s.Load()["m1"].Waiting[0]
	if w.Eligible || w.Routed || w.Frozen || w.FreeSatisfying != 1 {
		t.Fatalf("threshold job decision = %+v, want ineligible, not routed/frozen, 1 free satisfying pool", w)
	}
	if !strings.Contains(w.Reason, "migration threshold") {
		t.Fatalf("threshold reason = %q, want the migration-threshold wait", w.Reason)
	}

	// Frozen: a disk-capped user's new work is deferred and ineligible
	// even past the threshold.
	s.SetFrozen(func(h string) bool { return h == "alice" })
	go func() {
		_ = s.Submit(context.Background(), JobInfo{Handle: "alice", ConvID: "ca", ModelID: "m1"}, func(context.Context) error { return nil })
	}()
	waitLoad(t, s, "alice's job to queue in m1", func(l map[string]PoolLoad) bool {
		return len(l["m1"].Waiting) == 2
	})
	w = s.Load()["m1"].Waiting[1]
	if !w.Frozen || w.Eligible {
		t.Fatalf("frozen job decision = %+v, want frozen and ineligible", w)
	}
	if !strings.Contains(w.Reason, "frozen") {
		t.Fatalf("frozen reason = %q, want the disk-cap freeze", w.Reason)
	}
	close(releaseHolder)

	// Migration-ready with nowhere free: both pools full, threshold past.
	s2 := migrateSched(t, 1, 1, 10*time.Millisecond)
	for _, mid := range []string{"m1", "m2"} {
		started := make(chan struct{})
		release := make(chan struct{})
		mid := mid
		go func() {
			_ = s2.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "h-" + mid, ModelID: mid}, func(context.Context) error {
				close(started)
				<-release
				return nil
			})
		}()
		<-started
		defer close(release)
	}
	go func() {
		_ = s2.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "m1"}, func(context.Context) error { return nil })
	}()
	waitLoad(t, s2, "the job to be migration-ready in m1", func(l map[string]PoolLoad) bool {
		return len(l["m1"].Waiting) == 1 && l["m1"].Waiting[0].Eligible
	})
	w = s2.Load()["m1"].Waiting[0]
	if !w.Eligible || w.FreeSatisfying != 0 {
		t.Fatalf("migration-ready decision = %+v, want eligible with 0 free satisfying pools", w)
	}
	if !strings.Contains(w.Reason, "no satisfying pool with a free slot") {
		t.Fatalf("migration-ready reason = %q", w.Reason)
	}

	// Routed and parked: home down (endpoint u1 dead — b excluded with
	// it), the only live sibling c held.
	h := newRerouteHarness(t)
	holderC := make(chan struct{})
	releaseC := make(chan struct{})
	go func() {
		_ = h.s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "ch", ModelID: "c"}, func(context.Context) error {
			close(holderC)
			<-releaseC
			return nil
		})
	}()
	<-holderC
	h.setDown("a", "u1")
	go func() {
		_ = h.s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "ca", ModelID: "a"}, func(context.Context) error { return nil })
	}()
	waitRerouteLoad(t, h.s, "the job to park in a", func(l map[string]PoolLoad) bool {
		return len(l["a"].Waiting) == 1
	})
	w = h.s.Load()["a"].Waiting[0]
	if !w.Routed || w.FreeSatisfying != 0 {
		t.Fatalf("parked decision = %+v, want routed with 0 free satisfying pools", w)
	}
	if !strings.Contains(w.Reason, "parked until a satisfying pool frees") {
		t.Fatalf("parked reason = %q", w.Reason)
	}
	close(releaseC)
}

// TestParkedJobReturnsToRecoveredExcludedPool pins the stale-exclusion
// rule: a job re-routed away from a failed pool (excludePool /
// excludeBaseURL set) may return there once the pool is routable again —
// the exclusion only holds while the endpoint is down. A job parked in
// home's queue after failing on sibling c is pulled back to c when c
// recovers and frees, via the freeing event (inverse pass) and via the
// migration timer (migrateFromLocked) alike.
func TestParkedJobReturnsToRecoveredExcludedPool(t *testing.T) {
	for _, tc := range []struct {
		name string
		poke bool
	}{
		{"freeing-event", true},
		{"migration-timer", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRerouteHarness(t)
			s := h.s
			// Holders keep a and b busy so the re-route has nowhere to go
			// and the job parks in a's queue.
			releases := map[string]chan struct{}{}
			for _, mid := range []string{"a", "b"} {
				started := make(chan struct{})
				release := make(chan struct{})
				releases[mid] = release
				go func(mid string) {
					_ = s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "h-" + mid, ModelID: mid}, func(context.Context) error {
						close(started)
						<-release
						return nil
					})
				}(mid)
				<-started
			}
			// The job's home is a; the migration timer grants it c (the
			// only free satisfying pool), where it fails endpoint-down.
			started := make(chan struct{})
			failNow := make(chan struct{})
			regrouted := make(chan string, 1)
			done := make(chan error, 1)
			go func() {
				done <- s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "a"}, func(jobCtx context.Context) error {
					close(started)
					<-failNow
					reroute := ReRouteFromContext(jobCtx)
					if reroute == nil {
						t.Error("no re-route function on the job context")
						return nil
					}
					pool, err := reroute("u2")
					regrouted <- pool
					return err
				})
			}()
			<-started // the job runs on c
			h.setDown("c", "u2")
			close(failNow)
			// Parked in a's queue (a and b busy, c excluded).
			waitRerouteLoad(t, s, "the job to park in a", func(l map[string]PoolLoad) bool {
				return len(l["a"].Waiting) == 1 && l["a"].Waiting[0].Routed
			})
			// c recovers and is free.
			h.setUp("c")
			if tc.poke {
				s.Poke("c")
			}
			select {
			case p := <-regrouted:
				if p != "c" {
					t.Fatalf("re-route = %q, want c (the recovered pool it excluded)", p)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the parked job never returned to the recovered pool")
			}
			if err := <-done; err != nil {
				t.Fatalf("job: %v", err)
			}
			for _, r := range releases {
				close(r)
			}
		})
	}
}
