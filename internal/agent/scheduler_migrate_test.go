package agent

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/utopiafallen/bevin/internal/config"
)

// migrateSched builds a scheduler over two pools (m1, m2) that satisfy each
// other's models (the same upstream model behind two catalog entries) with
// the given per-pool slot counts and migration threshold. Other pool ids
// (slots 1, no siblings) are left to the defaults.
func migrateSched(t *testing.T, m1Slots, m2Slots int, after time.Duration) *Scheduler {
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
	s.SetMigration(func(id, _ string) []string {
		switch id {
		case "m1", "m2":
			return []string{"m1", "m2"}
		default:
			return []string{id}
		}
	}, after)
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

// TestSchedulerMigratesAfterThreshold — the rule itself: a job that waits
// more than the threshold in a full pool runs in a satisfying pool's free
// slot (the timer side — the satisfying pool is idle, so nothing frees
// there to pull the job).
func TestSchedulerMigratesAfterThreshold(t *testing.T) {
	s := migrateSched(t, 1, 1, 250*time.Millisecond)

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
	go func() {
		done <- s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "c1", ModelID: "m1"}, func(context.Context) error {
			close(jobStarted) // holds m2's slot for the observation window
			<-releaseJob
			return nil
		})
	}()
	// Wait until the job settles in m1's queue (the pool is full).
	deadline := time.Now().Add(2 * time.Second)
	for {
		if l := s.Load()["m1"]; l.Busy == 1 && len(l.Waiting) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not settle in m1's queue (load: %+v)", s.Load()["m1"])
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Still within the threshold: it must not have migrated.
	if l := s.Load()["m2"]; l.Busy != 0 {
		t.Fatalf("the job ran in m2 before the wait threshold (load: %+v)", l)
	}
	// After the threshold it migrates to m2's free slot (m1 is still full).
	deadline = time.Now().Add(2 * time.Second)
	for {
		l2 := s.Load()["m2"]
		if l2.Busy == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the long-waiting job did not migrate to m2's free slot (m2: %+v, m1: %+v)", l2, s.Load()["m1"])
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-jobStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the migrated job did not start")
	}
	if got := s.Load()["m1"]; got.Busy != 1 || len(got.Waiting) != 0 {
		t.Fatalf("m1 after migration = %+v, want the holder busy, queue empty", got)
	}
	// It completes and the pools drain without a slot leak.
	close(releaseJob)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("migrated submit returned: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the migrated job did not complete")
	}
	close(releaseHolder)
	<-doneHolder
	deadline = time.Now().Add(2 * time.Second)
	for {
		l1, l2 := s.Load()["m1"], s.Load()["m2"]
		if l1.Busy == 0 && l2.Busy == 0 && len(l1.Waiting) == 0 && len(l2.Waiting) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pools did not drain (m1: %+v, m2: %+v)", l1, l2)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestSchedulerNoMigrationBeforeThreshold — under the threshold the job runs
// in its OWN pool when it frees (no premature migration).
func TestSchedulerNoMigrationBeforeThreshold(t *testing.T) {
	s := migrateSched(t, 1, 1, 500*time.Millisecond)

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
	// Let it sit in the queue WELL under the threshold, then free m1.
	time.Sleep(100 * time.Millisecond)
	if l := s.Load()["m1"]; l.Busy != 1 || len(l.Waiting) != 1 {
		t.Fatalf("pre-release load = %+v, want the holder busy and the job queued", l)
	}
	close(releaseHolder)
	select {
	case <-jobStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the job did not start after its own pool freed")
	}
	// It took m1's freed slot (its own pool), not m2's.
	if l1, l2 := s.Load()["m1"], s.Load()["m2"]; l1.Busy != 1 || l2.Busy != 0 {
		t.Fatalf("the sub-threshold job migrated early (m1: %+v, m2: %+v)", l1, l2)
	}
	close(releaseJob)
	<-doneJob
	<-doneHolder
}

// TestSchedulerMigratesOnRelease — the freeing side: a job past the
// threshold (its timer already fired while the satisfying pool was full)
// migrates the moment a satisfying pool frees a slot.
func TestSchedulerMigratesOnRelease(t *testing.T) {
	s := migrateSched(t, 1, 1, 100*time.Millisecond)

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
	// Wait until the job settles in m1's queue, then PAST the threshold —
	// its timer fires while m2 is full (a no-op).
	deadline := time.Now().Add(2 * time.Second)
	for {
		if l := s.Load()["m1"]; l.Busy == 1 && len(l.Waiting) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not settle in m1's queue (load: %+v)", s.Load()["m1"])
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if l := s.Load()["m1"]; l.Busy != 1 || len(l.Waiting) != 1 {
		t.Fatalf("the job left m1's queue while m2 was full (m1: %+v, m2: %+v)", l, s.Load()["m2"])
	}
	// Free m2's slot: the long-waiting job migrates into it.
	close(release2)
	<-done2
	deadline = time.Now().Add(2 * time.Second)
	for {
		l2 := s.Load()["m2"]
		if l2.Busy == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the job did not migrate when m2 freed (m1: %+v, m2: %+v)", s.Load()["m1"], l2)
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-jobStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the migrated job did not start")
	}
	if l1 := s.Load()["m1"]; len(l1.Waiting) != 0 {
		t.Fatalf("m1 still shows a waiting job after the migration: %+v", l1)
	}
	// Drain.
	close(releaseJob)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("migrated submit returned: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the migrated job did not complete")
	}
	close(release1)
	<-done1
}

// TestSchedulerMigrationPreservesQueueOrder — the queue's FIFO order holds
// across pools: the earlier-submitted job migrates first, and the later one
// follows only when the satisfying pool frees again.
func TestSchedulerMigrationPreservesQueueOrder(t *testing.T) {
	s := migrateSched(t, 1, 1, 100*time.Millisecond)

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

	order := make(chan string, 2)
	releaseA := make(chan struct{})
	doneA := make(chan error, 1)
	doneB := make(chan error, 1)
	go func() {
		doneA <- s.Submit(context.Background(), JobInfo{Handle: "u1", ConvID: "ca", ModelID: "m1"}, func(context.Context) error {
			order <- "A"
			<-releaseA // hold m2's slot so B cannot follow yet
			return nil
		})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if l := s.Load()["m1"]; l.Busy == 1 && len(l.Waiting) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("A did not settle in m1's queue (load: %+v)", s.Load()["m1"])
		}
		time.Sleep(5 * time.Millisecond)
	}
	go func() {
		doneB <- s.Submit(context.Background(), JobInfo{Handle: "u2", ConvID: "cb", ModelID: "m1"}, func(context.Context) error {
			order <- "B"
			return nil
		})
	}()
	deadline = time.Now().Add(2 * time.Second)
	for {
		if l := s.Load()["m1"]; l.Busy == 1 && len(l.Waiting) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("B did not settle behind A (load: %+v)", s.Load()["m1"])
		}
		time.Sleep(5 * time.Millisecond)
	}
	// A (first in the queue) migrates to m2; B stays queued in m1 behind it.
	deadline = time.Now().Add(2 * time.Second)
	for {
		if l := s.Load()["m2"]; l.Busy == 1 && len(s.Load()["m1"].Waiting) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("A did not migrate first (m1: %+v, m2: %+v)", s.Load()["m1"], s.Load()["m2"])
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(releaseA)
	<-doneA
	var got []string
	select {
	case v := <-order:
		got = append(got, v)
	case <-time.After(2 * time.Second):
		t.Fatal("A did not start")
	}
	select {
	case v := <-order:
		got = append(got, v)
	case <-time.After(2 * time.Second):
		t.Fatal("B did not start after A released m2")
	}
	if got[0] != "A" || got[1] != "B" {
		t.Fatalf("migration order = %v, want [A B] (queue FIFO across pools)", got)
	}
	close(releaseHolder)
	<-doneB
	<-doneHolder
}

// TestSchedulerMigrationRespectsFrozen — the frozen deferral holds across
// pools: a frozen user's long-waiting job never migrates (migration would
// start NEW work for a frozen user). After the unfreeze + PokeAll it runs —
// in the satisfying pool's free slot (its own pool is still full).
func TestSchedulerMigrationRespectsFrozen(t *testing.T) {
	s := migrateSched(t, 1, 1, 100*time.Millisecond)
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
	deadline := time.Now().Add(2 * time.Second)
	for {
		if l := s.Load()["m1"]; l.Busy == 1 && len(l.Waiting) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("alice's job did not settle in m1's queue (load: %+v)", s.Load()["m1"])
		}
		time.Sleep(5 * time.Millisecond)
	}
	// PAST the threshold: the frozen job must still be waiting (m2 is empty,
	// so only a broken deferral would have migrated it).
	time.Sleep(250 * time.Millisecond)
	if l1, l2 := s.Load()["m1"], s.Load()["m2"]; len(l1.Waiting) != 1 || l2.Busy != 0 {
		t.Fatalf("a frozen user's job migrated (m1: %+v, m2: %+v)", l1, l2)
	}
	// Unfreeze + poke: the deferred job runs — in m2's free slot (its own
	// pool is still full).
	frozen.Store(false)
	s.PokeAll()
	deadline = time.Now().Add(2 * time.Second)
	for {
		if l2 := s.Load()["m2"]; l2.Busy == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the unfrozen job did not run after PokeAll (m1: %+v, m2: %+v)", s.Load()["m1"], s.Load()["m2"])
		}
		time.Sleep(5 * time.Millisecond)
	}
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

// TestSchedulerMigratesYieldedJob — in-flight work migrates too: a yielded
// (parked) job whose re-wait passes the threshold runs in a satisfying
// pool's free slot and RESUMES there (its later slot release follows its
// new pool).
func TestSchedulerMigratesYieldedJob(t *testing.T) {
	s := migrateSched(t, 1, 1, 100*time.Millisecond)

	startR := make(chan struct{})
	signalYield := make(chan struct{})
	releaseR := make(chan struct{})
	var resumed int32
	var resumedPool string
	doneR := make(chan error, 1)
	go func() {
		doneR <- s.Submit(context.Background(), JobInfo{Handle: "u0", ConvID: "cr", ModelID: "m1"}, func(ctx context.Context) error {
			close(startR)
			<-signalYield
			if y := YieldFromContext(ctx); y != nil {
				pool, err := y()
				if err != nil {
					return err
				}
				resumedPool = pool
				atomic.StoreInt32(&resumed, 1)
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
			<-holdJ // J holds m1's slot for the test's observation window
			return nil
		})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if l := s.Load()["m1"]; l.Busy == 1 && len(l.Waiting) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("J did not settle in m1's queue (load: %+v)", s.Load()["m1"])
		}
		time.Sleep(5 * time.Millisecond)
	}
	// R yields: J (ahead in the queue) takes m1's freed slot, and R re-queues
	// at the tail with a fresh wait.
	close(signalYield)
	deadline = time.Now().Add(2 * time.Second)
	for {
		if l := s.Load()["m1"]; l.Busy == 1 && len(l.Waiting) == 1 {
			break // J granted the freed slot, R parked in the queue
		}
		if time.Now().After(deadline) {
			t.Fatalf("J did not take m1's freed slot (m1: %+v, m2: %+v)", s.Load()["m1"], s.Load()["m2"])
		}
		time.Sleep(5 * time.Millisecond)
	}
	// R's re-wait passes the threshold: it migrates to m2 and resumes there.
	deadline = time.Now().Add(2 * time.Second)
	for {
		l1, l2 := s.Load()["m1"], s.Load()["m2"]
		if l2.Busy == 1 && len(l1.Waiting) == 0 && l1.Busy == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the yielded job did not migrate to m2 (m1: %+v, m2: %+v)", l1, l2)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if atomic.LoadInt32(&resumed) != 1 {
		t.Fatal("the yielded job did not resume after migrating")
	}
	if resumedPool != "m2" {
		t.Fatalf("Yield reported pool %q, want m2 (the pool it resumed in)", resumedPool)
	}
	// Drain: both slots release from the pools the jobs actually hold.
	close(holdJ)
	close(releaseR)
	<-doneJ
	select {
	case err := <-doneR:
		if err != nil {
			t.Fatalf("yielded submit returned: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the yielded job did not complete")
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		l1, l2 := s.Load()["m1"], s.Load()["m2"]
		if l1.Busy == 0 && l2.Busy == 0 && len(l1.Waiting) == 0 && len(l2.Waiting) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pools did not drain (m1: %+v, m2: %+v)", l1, l2)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestAgentMigrationWiring — the host wiring: catalog entries for the SAME
// model by display name (including a DIFFERENT endpoint/machine and
// different wire model IDs — the user's other machines running that model)
// satisfy each other's pools, and a long-waiting job queued on one actually
// runs in another's free slot (the run's grant stamp names the granted
// pool). The threshold is shortened for the test — the production default
// is QueueMigrateAfter, installed by New.
func TestAgentMigrationWiring(t *testing.T) {
	cfg := &config.ServerConfig{
		Version: config.ConfigVersion,
		Auth:    config.Auth{Mode: "internal", SessionSecret: "test-secret"},
		Models: []config.Model{
			// The same display name is the routing identity: different
			// wire model IDs (quantizations) on different machines
			// satisfy each other.
			{ID: "m1", Provider: "llama", BaseURL: "http://llama:8081/v1", ModelID: "vision-27b-q4", DisplayName: "Vision", MaxContext: 1000, Slots: 1, Enabled: true},
			{ID: "m2", Provider: "llama", BaseURL: "http://llama:8081/v1", ModelID: "vision-27b-q8", DisplayName: "Vision", MaxContext: 1000, Slots: 1, Enabled: true},
			{ID: "m3", Provider: "llama", BaseURL: "http://llama:8082/v1", ModelID: "vision-27b", DisplayName: "Vision", MaxContext: 1000, Slots: 1, Enabled: true},
		},
	}
	a, err := New(cfg, t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer a.Close()
	// The satisfying relation: the same upstream model on any endpoint —
	// m1 + m2 share a URL, m3 is the SAME model on another machine.
	if got := a.modelSatisfyingPools("m1", ""); len(got) != 3 || got[0] != "m1" || got[1] != "m2" || got[2] != "m3" {
		t.Fatalf("satisfying(m1) = %v, want [m1 m2 m3]", got)
	}
	if got := a.modelSatisfyingPools("m3", ""); len(got) != 3 || got[0] != "m1" || got[1] != "m2" || got[2] != "m3" {
		t.Fatalf("satisfying(m3) = %v, want [m1 m2 m3] (the same model, symmetric)", got)
	}
	if got := a.modelSatisfyingPools("aux-x", ""); len(got) != 1 || got[0] != "aux-x" {
		t.Fatalf("satisfying(aux-x) = %v, want [aux-x] (an aux-owned pool)", got)
	}
	// End to end: shorten the threshold (the mechanism is pinned in the
	// scheduler tests; this pins the wiring through the agent's scheduler).
	a.sched.SetMigration(a.modelSatisfyingPools, 100*time.Millisecond)

	// Holders keep m1's and m2's only slots: the job's migration target is
	// m3 — the same upstream model on a DIFFERENT endpoint (the user's
	// other machine).
	releaseHolders := map[string]chan struct{}{}
	doneHolders := map[string]chan error{}
	for _, mid := range []string{"m1", "m2"} {
		started := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- a.sched.Submit(context.Background(), JobInfo{Handle: "u", ConvID: "c0", ModelID: mid}, func(context.Context) error {
				close(started)
				<-release
				return nil
			})
		}()
		releaseHolders[mid] = release
		doneHolders[mid] = done
		<-started
	}

	jobStarted := make(chan struct{})
	releaseJob := make(chan struct{})
	done := make(chan error, 1)
	var grantMu sync.Mutex
	var gotModel string
	go func() {
		done <- a.sched.Submit(context.Background(), JobInfo{Handle: "u", ConvID: "c1", ModelID: "m1"}, func(ctx context.Context) error {
			if g, ok := queueGrantFromContext(ctx); ok {
				grantMu.Lock()
				gotModel = g.model
				grantMu.Unlock()
			}
			close(jobStarted) // holds m3's slot for the observation window
			<-releaseJob
			return nil
		})
	}()
	waitLoad(t, a.sched, "the job to settle in m1's queue", func(l map[string]PoolLoad) bool {
		return l["m1"].Busy == 1 && len(l["m1"].Waiting) == 1
	})
	// It migrates to m3 (the same model on the other endpoint) after the
	// threshold — m1 and m2 are full.
	waitLoad(t, a.sched, "the job to migrate to m3", func(l map[string]PoolLoad) bool {
		return l["m3"].Busy == 1
	})
	select {
	case <-jobStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the migrated job did not start")
	}
	grantMu.Lock()
	if gotModel != "m3" {
		t.Fatalf("grant stamp pool = %q, want m3 (the endpoint the job's slot is in)", gotModel)
	}
	grantMu.Unlock()
	close(releaseJob)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("migrated submit returned: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the migrated job did not complete")
	}
	for _, mid := range []string{"m1", "m2"} {
		close(releaseHolders[mid])
		<-doneHolders[mid]
	}
}
