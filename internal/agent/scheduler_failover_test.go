package agent

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// failoverSched builds a scheduler over two pools (m1, m2) that are
// DIFFERENT models (no satisfying siblings — the same-model migration is
// out of the picture) with a failover policy that lets each pool's jobs
// fail over to the other, at the given threshold. Other pool ids (slots 1,
// no siblings, no failover targets) are left to the defaults.
func failoverSched(t *testing.T, m1Slots, m2Slots int, after time.Duration) *Scheduler {
	t.Helper()
	s := NewScheduler(func(id string) int {
		switch id {
		case "m1":
			return m1Slots
		case "m2":
			return m2Slots
		}
		return 1
	})
	s.SetMigration(func(id string) []string { return []string{id} }, after) // no same-model siblings
	s.SetFailover(func(id string) []string {
		switch id {
		case "m1":
			return []string{"m2"}
		case "m2":
			return []string{"m1"}
		}
		return nil
	})
	return s
}

// waitLoad polls a predicate on the scheduler's load until it holds or the
// deadline passes.
func waitLoad(t *testing.T, s *Scheduler, what string, ok func(map[string]PoolLoad) bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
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

// TestSchedulerQueueFailoverAfterThreshold — the rule itself: a job that
// waits more than the threshold in a full pool, with no same-model sibling
// to migrate to, runs in the other healthy model's free slot — and its
// grant stamp names the target model + the wait (the run closure's
// failover contract).
func TestSchedulerQueueFailoverAfterThreshold(t *testing.T) {
	s := failoverSched(t, 1, 1, 250*time.Millisecond)

	holderStarted := make(chan struct{})
	releaseHolder := make(chan struct{})
	doneHolder := make(chan error, 1)
	go func() {
		doneHolder <- s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "m1"}, func(context.Context) error {
			close(holderStarted)
			<-releaseHolder
			return nil
		})
	}()
	<-holderStarted // m1's only slot is held

	jobStarted := make(chan struct{})
	releaseJob := make(chan struct{})
	done := make(chan error, 1)
	var grantMu sync.Mutex
	var gotModel string
	var gotWaited time.Duration
	go func() {
		done <- s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "m1"}, func(ctx context.Context) error {
			close(jobStarted)
			if g, ok := queueGrantFromContext(ctx); ok {
				grantMu.Lock()
				gotModel, gotWaited = g.model, g.waited
				grantMu.Unlock()
			}
			<-releaseJob
			return nil
		})
	}()
	waitLoad(t, s, "the job to settle in m1's queue", func(l map[string]PoolLoad) bool {
		return l["m1"].Busy == 1 && len(l["m1"].Waiting) == 1
	})
	// Still within the threshold: it must not have failed over.
	if l := s.Load()["m2"]; l.Busy != 0 {
		t.Fatalf("the job ran in m2 before the wait threshold (load: %+v)", l)
	}
	// After the threshold it fails over to m2's free slot (m1 is still full).
	waitLoad(t, s, "the job to fail over to m2's free slot", func(l map[string]PoolLoad) bool {
		return l["m2"].Busy == 1
	})
	select {
	case <-jobStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the failed-over job did not start")
	}
	grantMu.Lock()
	if gotModel != "m2" {
		t.Fatalf("grant model = %q, want m2 (the failover target)", gotModel)
	}
	if gotWaited < 240*time.Millisecond {
		t.Fatalf("grant waited = %v, want >= the 250ms threshold", gotWaited)
	}
	grantMu.Unlock()
	if got := s.Load()["m1"]; got.Busy != 1 || len(got.Waiting) != 0 {
		t.Fatalf("m1 after failover = %+v, want the holder busy, queue empty", got)
	}
	// It completes and the pools drain without a slot leak.
	close(releaseJob)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("failed-over submit returned: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the failed-over job did not complete")
	}
	close(releaseHolder)
	<-doneHolder
	waitLoad(t, s, "the pools to drain", func(l map[string]PoolLoad) bool {
		return l["m1"].Busy == 0 && l["m2"].Busy == 0 && len(l["m1"].Waiting) == 0 && len(l["m2"].Waiting) == 0
	})
}

// TestSchedulerQueueFailoverNotBeforeThreshold — under the threshold the
// job waits in its own pool even when the other model has a free slot (no
// premature failover).
func TestSchedulerQueueFailoverNotBeforeThreshold(t *testing.T) {
	s := failoverSched(t, 1, 1, 500*time.Millisecond)

	holderStarted := make(chan struct{})
	releaseHolder := make(chan struct{})
	doneHolder := make(chan error, 1)
	go func() {
		doneHolder <- s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "m1"}, func(context.Context) error {
			close(holderStarted)
			<-releaseHolder
			return nil
		})
	}()
	<-holderStarted

	jobStarted := make(chan struct{})
	releaseJob := make(chan struct{})
	doneJob := make(chan error, 1)
	go func() {
		doneJob <- s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "m1"}, func(context.Context) error {
			close(jobStarted)
			<-releaseJob
			return nil
		})
	}()
	waitLoad(t, s, "the job to settle in m1's queue", func(l map[string]PoolLoad) bool {
		return l["m1"].Busy == 1 && len(l["m1"].Waiting) == 1
	})
	// Let it sit in the queue WELL under the threshold (m2 is empty the
	// whole time — only a premature failover would put work there).
	time.Sleep(100 * time.Millisecond)
	if l1, l2 := s.Load()["m1"], s.Load()["m2"]; l1.Busy != 1 || len(l1.Waiting) != 1 || l2.Busy != 0 {
		t.Fatalf("the sub-threshold job failed over early (m1: %+v, m2: %+v)", l1, l2)
	}
	// Its own pool frees first: it runs there (the failover is the WAITED
	// job's escape, not a slot-stealer).
	close(releaseHolder)
	select {
	case <-jobStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the job did not start after its own pool freed")
	}
	if l1, l2 := s.Load()["m1"], s.Load()["m2"]; l1.Busy != 1 || l2.Busy != 0 {
		t.Fatalf("the job took m2's slot instead of m1's freed one (m1: %+v, m2: %+v)", l1, l2)
	}
	close(releaseJob)
	<-doneJob
	<-doneHolder
}

// TestSchedulerQueueFailoverSkipsYieldedJob — in-flight work never fails
// over: a yielded (parked) job whose re-wait passes the threshold keeps
// waiting for its OWN model's slot (its run is already executing on it),
// even when the other model sits idle.
func TestSchedulerQueueFailoverSkipsYieldedJob(t *testing.T) {
	s := failoverSched(t, 1, 1, 100*time.Millisecond)

	startR := make(chan struct{})
	signalYield := make(chan struct{})
	releaseR := make(chan struct{})
	doneR := make(chan error, 1)
	go func() {
		doneR <- s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "cr", ModelID: "m1"}, func(ctx context.Context) error {
			close(startR)
			<-signalYield
			if y := YieldFromContext(ctx); y != nil {
				if err := y(); err != nil {
					return err
				}
			}
			<-releaseR
			return nil
		})
	}()
	<-startR // R holds m1's only slot

	holdJ := make(chan struct{})
	doneJ := make(chan error, 1)
	go func() {
		doneJ <- s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "cj", ModelID: "m1"}, func(context.Context) error {
			<-holdJ // J takes m1's slot when R yields
			return nil
		})
	}()
	waitLoad(t, s, "J to settle in m1's queue", func(l map[string]PoolLoad) bool {
		return l["m1"].Busy == 1 && len(l["m1"].Waiting) == 1
	})
	// R yields: J takes m1's freed slot, and R re-queues at the tail with a
	// fresh wait (yielded=true).
	close(signalYield)
	waitLoad(t, s, "J to take m1's freed slot (R parked)", func(l map[string]PoolLoad) bool {
		return l["m1"].Busy == 1 && len(l["m1"].Waiting) == 1
	})
	// R's re-wait passes the threshold: m2 is EMPTY the whole time (a
	// yielded job never fails over).
	time.Sleep(300 * time.Millisecond)
	if l1, l2 := s.Load()["m1"], s.Load()["m2"]; len(l1.Waiting) != 1 || l2.Busy != 0 {
		t.Fatalf("a yielded job failed over (m1: %+v, m2: %+v)", l1, l2)
	}
	// ...and it re-acquires m1's own freed slot (same-model only).
	close(holdJ)
	<-doneJ
	waitLoad(t, s, "R to resume in m1", func(l map[string]PoolLoad) bool {
		return l["m1"].Busy == 1 && len(l["m1"].Waiting) == 0
	})
	if l2 := s.Load()["m2"]; l2.Busy != 0 {
		t.Fatalf("m2 should have stayed empty (the yielded job re-ran on m1): %+v", l2)
	}
	close(releaseR)
	<-doneR
}

// TestSchedulerQueueFailoverReArmOnMiss — liveness: the first offer fires
// while EVERY pool is full (a miss), and nothing else would ever offer the
// job (the one-shot timer is consumed; the free-side migration has no
// satisfying siblings). The RE-ARMED timer picks the job up when a
// failover-candidate pool frees.
func TestSchedulerQueueFailoverReArmOnMiss(t *testing.T) {
	s := failoverSched(t, 1, 1, 100*time.Millisecond)

	holder1 := make(chan struct{})
	release1 := make(chan struct{})
	holder2 := make(chan struct{})
	release2 := make(chan struct{})
	done1 := make(chan error, 1)
	done2 := make(chan error, 1)
	go func() {
		done1 <- s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "m1"}, func(context.Context) error {
			close(holder1)
			<-release1
			return nil
		})
	}()
	go func() {
		done2 <- s.Submit(context.Background(), JobInfo{Handle: "u2", ConvID: "c2", ModelID: "m2"}, func(context.Context) error {
			close(holder2)
			<-release2
			return nil
		})
	}()
	<-holder1
	<-holder2 // both pools full

	jobStarted := make(chan struct{})
	releaseJob := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "m1"}, func(context.Context) error {
			close(jobStarted) // holds m2's slot for the observation window
			<-releaseJob
			return nil
		})
	}()
	waitLoad(t, s, "the job to settle in m1's queue", func(l map[string]PoolLoad) bool {
		return l["m1"].Busy == 1 && len(l["m1"].Waiting) == 1
	})
	// PAST the threshold with m2 still full: the first offer missed (the
	// job must still be waiting — the re-arm is what keeps it alive).
	time.Sleep(300 * time.Millisecond)
	if l1, l2 := s.Load()["m1"], s.Load()["m2"]; len(l1.Waiting) != 1 || l2.Busy != 1 {
		t.Fatalf("the job left m1's queue while m2 was full (m1: %+v, m2: %+v)", l1, l2)
	}
	// m2 frees: the re-armed offer picks the job up (m1 stays full).
	close(release2)
	<-done2
	waitLoad(t, s, "the job to fail over when m2 freed", func(l map[string]PoolLoad) bool {
		return l["m2"].Busy == 1 && len(l["m1"].Waiting) == 0
	})
	select {
	case <-jobStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the failed-over job did not start")
	}
	// Drain.
	close(releaseJob)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("failed-over submit returned: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the failed-over job did not complete")
	}
	close(release1)
	<-done1
}

// TestSchedulerQueueFailoverRespectsFrozen — the frozen deferral holds
// across the failover: a frozen user's long-waiting job never fails over
// (it would start NEW work for a frozen user). After the unfreeze, the
// re-armed offer fails it over to the free slot (its own pool is still
// full — nothing else would move it).
func TestSchedulerQueueFailoverRespectsFrozen(t *testing.T) {
	s := failoverSched(t, 1, 1, 100*time.Millisecond)
	var frozen atomic.Bool
	frozen.Store(true)
	s.SetFrozen(func(h string) bool { return h == "alice" && frozen.Load() })

	holderStarted := make(chan struct{})
	releaseHolder := make(chan struct{})
	doneHolder := make(chan error, 1)
	go func() {
		doneHolder <- s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "m1"}, func(context.Context) error {
			close(holderStarted)
			<-releaseHolder
			return nil
		})
	}()
	<-holderStarted // a non-frozen holder keeps m1 full

	jobStarted := make(chan struct{})
	releaseJob := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.Submit(context.Background(), JobInfo{Handle: "alice", ConvID: "ca", ModelID: "m1"}, func(context.Context) error {
			close(jobStarted) // holds m2's slot for the observation window
			<-releaseJob
			return nil
		})
	}()
	waitLoad(t, s, "alice's job to settle in m1's queue", func(l map[string]PoolLoad) bool {
		return l["m1"].Busy == 1 && len(l["m1"].Waiting) == 1
	})
	// PAST the threshold: the frozen job must still be waiting (m2 is
	// empty, so only a broken deferral would have failed it over).
	time.Sleep(250 * time.Millisecond)
	if l1, l2 := s.Load()["m1"], s.Load()["m2"]; len(l1.Waiting) != 1 || l2.Busy != 0 {
		t.Fatalf("a frozen user's job failed over (m1: %+v, m2: %+v)", l1, l2)
	}
	// Unfreeze: the re-armed offer fails the job over — in m2's free slot
	// (its own pool is still full).
	frozen.Store(false)
	waitLoad(t, s, "the unfrozen job to fail over to m2", func(l map[string]PoolLoad) bool {
		return l["m2"].Busy == 1
	})
	select {
	case <-jobStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the unfrozen job did not start")
	}
	close(releaseJob)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unfrozen submit returned: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the unfrozen job did not complete")
	}
	close(releaseHolder)
	<-doneHolder
}

// TestSchedulerOneQueueFailoverPerJob — the effective model is fixed for
// the job's life: a job that failed over to m2 later yields into m2's
// queue; when its HOME pool (m1) frees, it must NOT fail back over (its
// run is executing on m2) — it re-acquires m2's own freed slot.
func TestSchedulerOneQueueFailoverPerJob(t *testing.T) {
	s := failoverSched(t, 1, 1, 100*time.Millisecond)

	holderStarted := make(chan struct{})
	releaseHolder := make(chan struct{})
	doneHolder := make(chan error, 1)
	go func() {
		doneHolder <- s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "c0", ModelID: "m1"}, func(context.Context) error {
			close(holderStarted)
			<-releaseHolder
			return nil
		})
	}()
	<-holderStarted // m1 full: the job will fail over

	startR := make(chan struct{})
	signalYield := make(chan struct{})
	releaseR := make(chan struct{})
	doneR := make(chan error, 1)
	go func() {
		doneR <- s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "cr", ModelID: "m1"}, func(ctx context.Context) error {
			// R fails over to m2 (m2's free slot).
			<-time.After(250 * time.Millisecond) // past the threshold (m1 is full)
			close(startR)
			<-signalYield
			if y := YieldFromContext(ctx); y != nil {
				if err := y(); err != nil {
					return err
				}
			}
			<-releaseR
			return nil
		})
	}()
	waitLoad(t, s, "R to fail over into m2", func(l map[string]PoolLoad) bool {
		return l["m2"].Busy == 1
	})
	<-startR

	holdJ := make(chan struct{})
	doneJ := make(chan error, 1)
	go func() {
		doneJ <- s.Submit(context.Background(), JobInfo{Handle: "u2", ConvID: "cj", ModelID: "m2"}, func(context.Context) error {
			<-holdJ // J takes m2's slot when R yields
			return nil
		})
	}()
	waitLoad(t, s, "J to settle in m2's queue", func(l map[string]PoolLoad) bool {
		return l["m2"].Busy == 1 && len(l["m2"].Waiting) == 1
	})
	// R yields: J takes m2's freed slot, R parks in m2's queue (yielded +
	// failedOver).
	close(signalYield)
	waitLoad(t, s, "J to take m2's freed slot (R parked)", func(l map[string]PoolLoad) bool {
		return l["m2"].Busy == 1 && len(l["m2"].Waiting) == 1
	})
	// m1 (R's HOME pool) frees: R must stay in m2's queue (no second model
	// switch — its run is executing on m2).
	close(releaseHolder)
	<-doneHolder
	time.Sleep(300 * time.Millisecond) // past the re-wait threshold
	if l1, l2 := s.Load()["m1"], s.Load()["m2"]; l1.Busy != 0 || len(l1.Waiting) != 0 || len(l2.Waiting) != 1 {
		t.Fatalf("the failed-over job left m2's queue for its home pool (m1: %+v, m2: %+v)", l1, l2)
	}
	// ...and it re-acquires m2's own freed slot.
	close(holdJ)
	<-doneJ
	waitLoad(t, s, "R to resume in m2", func(l map[string]PoolLoad) bool {
		return l["m2"].Busy == 1 && len(l["m2"].Waiting) == 0
	})
	if l1 := s.Load()["m1"]; l1.Busy != 0 {
		t.Fatalf("m1 should have stayed empty (R resumed in m2): %+v", l1)
	}
	close(releaseR)
	<-doneR
}
