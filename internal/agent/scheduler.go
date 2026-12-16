// Per-model execution-slot pools (the execution model, tier 1 + the tier 2
// cooperative yield).
//
// Every main model has its own pool of execution slots (its Slots config,
// minimum 1). A conversation turn is a unit of work: it is queued into the
// pool of its (the conversation's active) model and holds one slot for
// exactly the duration of the turn, then releases it — it never holds a slot
// while waiting for the user's next message. Aux perception requests are the
// same unit of work in a pool of their own: an aux model's perception requests
// submit to its pool id (config.AssignAuxPoolIDs) — its OWN pool (the aux's
// Slots, minimum 1) unless the aux EXACTLY matches an existing main model
// (same provider + base URL + model id), in which case they reuse THAT MAIN
// MODEL'S pool, so perception requests and that model's conversations share
// one execution bound. If there are more concurrent jobs on a pool than
// slots in it, the extras wait FIFO. There is NO server-wide cap on total
// concurrency; the per-model sum is the only bound.
//
// Tier 2 (cooperative yield): a RUNNING job may yield its slot
// between steps — the conversation turn does this after each completed tool
// batch (its transcript is durable through the batch) when other work is
// waiting in the pool. Yield releases the slot, re-queues the SAME job at
// the TAIL of the pool's queue (full FIFO), and parks the job's goroutine
// until a slot is granted again; the turn resumes where it left off (the
// loop state is the goroutine's locals, which parking preserves). The
// scheduler still sees plain jobs: a yielded job is a waiting job in the
// admin dashboard. A yielded job is EXEMPT from the frozen-user deferral:
// freezing gates NEW work (a frozen user's queued turns wait), never work
// already in flight — a turn that crosses the disk cap mid-run finishes
// (it re-acquires its slot at the next yield) exactly as it did before the
// yield existed.
//
// Cross-pool migration (the 10-second rule): a job that has waited in its
// pool's queue for more than QueueMigrateAfter becomes ELIGIBLE for a free
// slot in any OTHER pool whose model satisfies its own — the same upstream
// model (same provider + base URL + model ID) behind a different catalog
// entry, the same identity rule as the aux exact match. The pool's OWN queue
// always has first call on its freed slots (FIFO); only a slot left free
// after that is offered to a migrator. Conversely, a long-waiting job takes
// a free slot in a satisfying pool even when that pool has nothing of its
// own waiting. A frozen user's NEW work never migrates (the deferral holds);
// a yielded (in-flight) job may — freezing gates new work, never work in
// flight. The policy is installed by the host (SetMigration); without it a
// job only ever runs in the pool it was submitted to.
//
// Queue failover (the 10-second rule, the model-switching half): a NEW job
// that has waited in its pool's queue for more than QueueMigrateAfter — and
// no same-model migration target had a free slot — is offered a free slot
// in another healthy model's pool (the host's failover policy, SetFailover;
// the candidates come in preference order). The job's EFFECTIVE MODEL
// becomes the target's: its run closure executes the unit of work on that
// model (a conversation turn runs on the target for the turn's duration —
// per-turn, like the provider-down failover — the conversation's active
// model is untouched and takes over from the next turn). A job fails over
// AT MOST ONCE: its effective model is fixed for its life (if it later
// yields it re-queues in the target's pool and may migrate between the
// target's satisfying pools, but never to a third model). YIELDED
// (in-flight) jobs never fail over — their run is already executing on its
// model (the mid-turn model switch is the provider-down failover's
// territory, not the scheduler's), and a frozen user's NEW work never
// fails over either (the deferral holds). When every offer misses (no free
// slot anywhere), the job's timer RE-ARMS after another QueueMigrateAfter,
// so a job queued into a fully-loaded system gets an offer on every
// threshold crossing until it runs. Without the policy a job can only
// migrate between satisfying pools.
package agent

import (
	"context"
	"sort"
	"sync"
	"time"
)

// JobInfo identifies a queued job, for the admin dashboard.
type JobInfo struct {
	Handle  string // the user's handle
	ConvID  string // the conversation id
	ModelID string // the pool (the conversation's active model)
}

// QueuedJob is one waiting job in a pool (admin dashboard).
type QueuedJob struct {
	Handle   string `json:"handle"`
	ConvID   string `json:"conversation_id"`
	ModelID  string `json:"model_id"`
	WaitSecs int    `json:"wait_secs"`
}

// RunningJob is one job currently holding a slot in a pool (admin
// dashboard).
type RunningJob struct {
	Handle  string `json:"handle"`
	ConvID  string `json:"conversation_id"`
	ModelID string `json:"model_id"`
}

// PoolLoad is the live load of one model's pool (admin dashboard).
type PoolLoad struct {
	Busy    int          `json:"busy"`
	Running []RunningJob `json:"running"`
	Waiting []QueuedJob  `json:"waiting"`
}

// Scheduler queues units of work into per-model slot pools and runs each one
// when a slot in its pool is free. Jobs within a pool run FIFO; a job holds
// its slot for the full duration of its run function.
type Scheduler struct {
	mu    sync.Mutex
	pools map[string]*pool
	// slotsFor returns a model's current slot count from live config (the
	// admin can change it while running), never below 1.
	slotsFor func(modelID string) int
	// frozen reports whether a user is over their disk cap (their queued work
	// is deferred until they're back under it). Nil-safe (a nil callback
	// defers no one) — installed by the host's disk monitor.
	frozen func(handle string) bool
	// satisfying returns the pool IDs whose model satisfies a model's (a
	// pool's) model — the same upstream model (the agent resolves it from
	// the live config: same provider + base URL + model ID), so a job's
	// work can run in any of their slots. Includes the pool itself. Nil =
	// no cross-pool migration (the default: a job only ever runs in the
	// pool it was submitted to).
	satisfying func(modelID string) []string
	// failover returns the pool IDs (in preference order) a NEW job waiting
	// on modelID can fail over to after migrateAfter of waiting — another
	// model that can serve the work (the agent resolves it from the live
	// config + health state: healthy, available, and big enough; see
	// modelFailoverPools). The job's effective model becomes the granted
	// pool's. Nil = no queue failover. Shares the migration's threshold.
	failover func(modelID string) []string
	// migrateAfter is the queue wait after which a job becomes eligible
	// for the cross-pool migration AND the queue failover (the 10-second
	// rule — the timer is the queue-offer timer, package doc).
	migrateAfter time.Duration
}

// QueueMigrateAfter is the queue wait after which a job becomes eligible
// for the cross-pool migration (a free slot in any other pool whose model
// satisfies its own) AND for the queue failover (a free slot in another
// healthy model's pool) — the 10-second rule, package doc. The host
// installs it with SetMigration (the failover policy, SetFailover, rides
// the same threshold).
const QueueMigrateAfter = 10 * time.Second

type pool struct {
	busy    int
	queue   []*job
	running []*job // the jobs currently holding a slot (the admin dashboard's per-pool running list)
}

type job struct {
	info     JobInfo
	run      func(context.Context) error
	ctx      context.Context
	cancel   context.CancelFunc
	started  bool          // granted a slot, or canceled while queued — exactly one handling per queue epoch
	waitCh   chan struct{} // closed when a slot is granted; fresh per queue epoch (a yielded job gets a new one)
	held     bool          // currently holding a slot (granted and not yet released)
	yielded  bool          // has yielded at least once (exempt from the frozen deferral — in-flight work, see the package doc)
	pool     string        // the pool this job is CURRENTLY queued in or holding a slot in (a migrated job's pool changes mid-life — yield, release, and cancel all follow j.pool)
	queuedAt time.Time
	timer    *time.Timer // the queue-epoch offer timer (migration + failover), if armed
	// failedOver + effectiveModel (the queue failover): the job failed over
	// to another model's pool (effectiveModel = the target; "" = it runs on
	// its submitted model — a same-model migration leaves it ""). A job
	// fails over at most once; its effective model is fixed for its life
	// (its run closure reads it when the job first runs — a yielded
	// failed-over job resumes on the same model wherever it re-queues).
	failedOver     bool
	effectiveModel string
}

// NewScheduler builds a scheduler. slotsFor must be non-nil.
func NewScheduler(slotsFor func(modelID string) int) *Scheduler {
	return &Scheduler{pools: map[string]*pool{}, slotsFor: slotsFor}
}

func (s *Scheduler) poolFor(modelID string) *pool {
	q, ok := s.pools[modelID]
	if !ok {
		q = &pool{}
		s.pools[modelID] = q
	}
	return q
}

// Submit queues a job into the pool of info.ModelID and blocks until the job
// completes (or ctx is canceled), returning the job's error. If a slot is free
// the job runs immediately. While waiting in the queue, canceling ctx removes
// the job from the queue; if a slot is granted at the same moment, the slot is
// returned without running. The job's context carries its cooperative-yield
// function (YieldFromContext) — see jobYielder.
func (s *Scheduler) Submit(ctx context.Context, info JobInfo, run func(context.Context) error) error {
	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	j := &job{info: info, run: run, ctx: jobCtx, cancel: cancel, waitCh: make(chan struct{}), queuedAt: time.Now(), pool: info.ModelID}
	runCtx := context.WithValue(jobCtx, yieldKey{}, &jobYielder{s: s, j: j})
	s.mu.Lock()
	q := s.poolFor(info.ModelID)
	if q.busy < s.slotsFor(info.ModelID) && !s.isFrozen(info.Handle) {
		// A slot is free AND the user is not frozen: take it now.
		q.busy++
		j.held = true
		q.running = append(q.running, j)
		s.mu.Unlock()
		return s.runJob(j, runCtx)
	}
	// The pool is full OR the user is frozen (over their disk cap — their
	// work stays queued until they're back under it): wait in the FIFO queue.
	s.queueLocked(q, j)
	s.mu.Unlock()
	select {
	case <-j.waitCh:
		// A slot was granted; run holding it.
		return s.runJob(j, runCtx)
	case <-jobCtx.Done():
		return s.dropJob(j)
	}
}

// runJob runs the job's function holding its slot, then releases the slot —
// unless the job yielded it and never got it back (canceled while parked:
// the yield already accounted for the slot; releasing again would
// double-decrement the pool's busy count). The pool released is the one the
// job actually holds (a migrated job's pool, not necessarily the one it was
// submitted to).
func (s *Scheduler) runJob(j *job, runCtx context.Context) error {
	// Stamp the grant on the job context (the queue-failover contract): the
	// model the run should execute on (the job's effective model — the
	// failover target when the scheduler failed it over, else its
	// submitted model — a same-model migration changes nothing) and the
	// wait behind it (the run closure persists the failover notice with it
	// when the model differs from the conversation's active model).
	s.mu.Lock()
	model := j.info.ModelID
	waited := time.Since(j.queuedAt)
	if j.effectiveModel != "" {
		model = j.effectiveModel
	}
	s.mu.Unlock()
	runCtx = context.WithValue(runCtx, queueGrantKey{}, queueGrant{model: model, waited: waited})
	err := j.run(runCtx)
	s.mu.Lock()
	if j.held {
		j.held = false
		removeRunningLocked(s.pools[j.pool], j)
		s.pools[j.pool].busy--
		s.dispatchLocked(j.pool)
	}
	s.mu.Unlock()
	return err
}

// dropJob is the canceled path: the job was queued (or parked in the queue
// after a yield) and never ran, or it was canceled while holding a slot. If
// a slot was granted at the same moment as the cancel, the slot is returned
// without running so the next queued job can take it. Returns the job's
// context error.
func (s *Scheduler) dropJob(j *job) error {
	s.mu.Lock()
	if j.held {
		j.held = false
		removeRunningLocked(s.pools[j.pool], j)
		s.pools[j.pool].busy--
		s.dispatchLocked(j.pool)
	} else {
		j.started = true
		if j.timer != nil {
			j.timer.Stop()
			j.timer = nil
		}
		q := s.pools[j.pool]
		for i, w := range q.queue {
			if w == j {
				q.queue = append(q.queue[:i], q.queue[i+1:]...)
				break
			}
		}
	}
	s.mu.Unlock()
	return j.ctx.Err()
}

// startNextLocked starts queued jobs while slots are free. Callers hold s.mu.
// A frozen user's job is DEFERRED (re-queued to the end) rather than granted a
// slot — so their (rare) queued turn doesn't starve the pool's other users —
// EXCEPT a yielded job: that is in-flight work (it already ran on the slot),
// and freezing gates new work, never work in flight (the package doc). One
// full pass of deferrals caps the loop so an all-frozen queue can't spin.
func (s *Scheduler) startNextLocked(modelID string) {
	q := s.pools[modelID]
	initial := len(q.queue)
	deferred := 0
	for q.busy < s.slotsFor(modelID) && len(q.queue) > 0 {
		j := q.queue[0]
		q.queue = q.queue[1:]
		if j.started {
			continue // canceled while waiting
		}
		if s.isFrozen(j.info.Handle) && !j.yielded {
			// Defer the frozen job to the end (keep it queued until the user
			// is back under the cap). Cap deferrals to one full pass.
			if deferred >= initial {
				q.queue = append(q.queue, j) // all-frozen: put it back, stop
				break
			}
			q.queue = append(q.queue, j)
			deferred++
			continue
		}
		j.started = true
		j.held = true
		q.busy++
		q.running = append(q.running, j)
		close(j.waitCh)
	}
}

// dispatchLocked starts pool P's queued jobs while its slots are free
// (startNextLocked, the pool's own FIFO), then — if a slot is still free —
// hands it to the longest-waited eligible job from a satisfying pool (the
// cross-pool migration, package doc). Every slot-freeing event in P (a
// completion, a cancel, a yield, a config poke) funnels through here. P may
// name a pool that has never seen work (no entry: empty by definition, all
// its capacity free — a valid migration target). Callers hold s.mu.
func (s *Scheduler) dispatchLocked(P string) {
	if _, ok := s.pools[P]; ok {
		s.startNextLocked(P)
	}
	if s.satisfying != nil {
		s.migrateIntoLocked(P)
	}
}

// queueLocked appends j to the tail of q's queue and, when a queue-offer
// policy is installed (the migration and/or the failover), arms the job's
// offer timer for this queue epoch (the job becomes eligible after
// s.migrateAfter of waiting). A fresh epoch (a yield) re-arms it. Callers
// hold s.mu.
func (s *Scheduler) queueLocked(q *pool, j *job) {
	if j.timer != nil {
		j.timer.Stop()
		j.timer = nil
	}
	if s.satisfying != nil || s.failover != nil {
		j.timer = time.AfterFunc(s.migrateAfter, func() { s.migrationTick(j) })
	}
	q.queue = append(q.queue, j)
}

// migrationTick is a queued job's offer timer (armed per queue epoch): the
// job has waited long enough, so its pool's first eligible waiting job is
// offered (1) a free slot in a satisfying pool (the same-model migration)
// and, when that does not grant, (2) a free slot in a failover-candidate
// pool (the queue failover — the job's effective model becomes the
// target's). When neither grants, the timer RE-ARMS after another
// s.migrateAfter: a job queued into a fully-loaded system gets an offer on
// every threshold crossing until it runs. A no-op when the job is no longer
// waiting (granted, migrated, or canceled).
func (s *Scheduler) migrationTick(j *job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j.started || !s.queuedLocked(j) {
		return
	}
	s.migrateFromLocked(j.pool)
	if !s.queuedLocked(j) {
		return // the migration granted this job (or took its slot — either way it no longer waits)
	}
	if s.failover != nil {
		s.failoverFromLocked(j.pool)
	}
	if s.queuedLocked(j) && time.Since(j.queuedAt) > s.migrateAfter {
		// Both offers missed (no free slot anywhere): re-arm — the offer
		// cadence is every s.migrateAfter while the job is overdue.
		j.timer = time.AfterFunc(s.migrateAfter, func() { s.migrationTick(j) })
	}
}

// migrateFromLocked takes pool P's first eligible waiting job and grants it
// a slot in the first satisfying pool (other than P) with free capacity —
// the migration from the WAITING side (this pool has waited long enough,
// that one has room). A no-op when no job is eligible or no satisfying pool
// has capacity. Callers hold s.mu.
func (s *Scheduler) migrateFromLocked(P string) {
	var e *job
	for _, w := range s.pools[P].queue {
		if s.eligibleLocked(w) {
			e = w
			break
		}
	}
	if e == nil {
		return
	}
	// The job's current model: its effective model (a failed-over job's
	// work runs on the target — it migrates between the TARGET's
	// satisfying pools, never back to the home model's), else its
	// submitted model.
	for _, pid := range s.satisfying(s.jobModelLocked(e)) {
		if pid == P {
			continue
		}
		if t, ok := s.pools[pid]; !ok || t.busy < s.slotsFor(pid) {
			s.grantLocked(e, pid)
			return
		}
	}
}

// jobModelLocked returns the model a job's work runs on: its effective
// model (set by the queue failover) when one is set, else its submitted
// model. Callers hold s.mu.
func (s *Scheduler) jobModelLocked(j *job) string {
	if j.effectiveModel != "" {
		return j.effectiveModel
	}
	return j.info.ModelID
}

// failoverFromLocked takes pool P's first failover-eligible waiting job
// and grants it a slot in the first failover-candidate pool (in the
// policy's preference order) with free capacity — the queue failover from
// the WAITING side (its home model's pool has waited long enough and no
// same-model pool had room, but another healthy model does). The job's
// effective model becomes the target's for its life (its run closure runs
// the unit of work on that model — see the package doc); a job fails over
// at most once. A no-op when no job is eligible or no candidate pool has
// capacity. P may name a pool that has never seen work (no entry: empty by
// definition — its whole capacity is free). Callers hold s.mu.
func (s *Scheduler) failoverFromLocked(P string) {
	var e *job
	for _, w := range s.pools[P].queue {
		if s.failoverEligibleLocked(w) {
			e = w
			break
		}
	}
	if e == nil {
		return
	}
	for _, pid := range s.failover(e.info.ModelID) {
		if pid == P {
			continue
		}
		if t, ok := s.pools[pid]; !ok || t.busy < s.slotsFor(pid) {
			e.effectiveModel = pid
			e.failedOver = true
			s.grantLocked(e, pid)
			return
		}
	}
}

// failoverEligibleLocked reports whether a queued job is eligible for the
// queue failover: it has NOT started its run (a yielded, in-flight job is
// excluded — its run is already executing on its model; the mid-turn model
// switch is the provider-down failover's), it has not failed over yet (at
// most one per job — the effective model is fixed for its life), it is not
// a frozen user's new work (the deferral holds), and it has waited more
// than s.migrateAfter in its current queue epoch. Callers hold s.mu.
func (s *Scheduler) failoverEligibleLocked(j *job) bool {
	if j.started || j.yielded || j.failedOver {
		return false
	}
	if s.isFrozen(j.info.Handle) {
		return false
	}
	return time.Since(j.queuedAt) > s.migrateAfter
}

// migrateIntoLocked grants pool P's free slot to the longest-waited eligible
// waiting job from another satisfying pool — the migration from the FREEING
// side (a slot that just freed in P is exactly what a long-waited job on a
// satisfying pool has been waiting for). A no-op when P has no free slot or
// no job is eligible. P may name a pool that has never seen work (no entry:
// empty by definition — its whole capacity is free). Callers hold s.mu.
func (s *Scheduler) migrateIntoLocked(P string) {
	if p, ok := s.pools[P]; ok && p.busy >= s.slotsFor(P) {
		return
	}
	var best *job
	for _, pid := range s.satisfying(P) {
		if pid == P {
			continue
		}
		q, ok := s.pools[pid]
		if !ok {
			continue // no work ever submitted to it: nothing waiting
		}
		for _, w := range q.queue {
			if s.eligibleLocked(w) {
				// The first eligible in a queue is that pool's oldest
				// eligible wait (waits grow from the head).
				if best == nil || w.queuedAt.Before(best.queuedAt) {
					best = w
				}
				break
			}
		}
	}
	if best != nil {
		s.grantLocked(best, P)
	}
}

// eligibleLocked reports whether a queued job is eligible for the
// cross-pool migration: it has waited more than s.migrateAfter in its
// current queue epoch, and it is not a frozen user's new work (a yielded,
// in-flight job is exempt — the same rule as startNextLocked's deferral).
// Callers hold s.mu.
func (s *Scheduler) eligibleLocked(j *job) bool {
	if j.started {
		return false
	}
	if s.isFrozen(j.info.Handle) && !j.yielded {
		return false
	}
	return time.Since(j.queuedAt) > s.migrateAfter
}

// queuedLocked reports whether j is still waiting in its pool's queue (as
// opposed to holding a slot or already dropped). Callers hold s.mu.
func (s *Scheduler) queuedLocked(j *job) bool {
	for _, w := range s.pools[j.pool].queue {
		if w == j {
			return true
		}
	}
	return false
}

// removeRunningLocked removes j from q's running list (the slot-release side
// of the registry — a no-op when j is not in it; the scan is bounded by the
// pool's slot count). Callers hold s.mu.
func removeRunningLocked(q *pool, j *job) {
	for i, w := range q.running {
		if w == j {
			q.running = append(q.running[:i], q.running[i+1:]...)
			return
		}
	}
}

// grantLocked moves waiting job j out of its queue into a slot of pool to
// (which must have free capacity): j now holds a slot there — its pool
// changes to to for the rest of its life — and its submitter is woken via
// waitCh. Callers hold s.mu.
func (s *Scheduler) grantLocked(j *job, to string) {
	from := s.pools[j.pool]
	for i, w := range from.queue {
		if w == j {
			from.queue = append(from.queue[:i], from.queue[i+1:]...)
			break
		}
	}
	if j.timer != nil {
		j.timer.Stop()
		j.timer = nil
	}
	t := s.poolFor(to)
	j.pool = to
	j.started = true
	j.held = true
	t.busy++
	t.running = append(t.running, j)
	close(j.waitCh)
}

// Poke re-dispatches a model's pool after a config change (the admin raised
// the slot count, so capacity may have freed up; a newly added duplicate
// model's pool is empty — a valid migration target for another pool's
// long-waited jobs): the pool's own queue runs first, and a still-free slot
// goes to a satisfying pool's long-waited job (the cross-pool migration). A
// no-op for an idle pool with nothing satisfying waiting.
func (s *Scheduler) Poke(modelID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dispatchLocked(modelID)
}

// PokeAll re-dispatches every pool (e.g. when a user unfreezes: their
// deferred queued work can now run in its own pool or a satisfying pool's
// free slot). A no-op for pools with nothing queued. It visits every pool
// with state PLUS the satisfying pools of every pool with a queue (a
// satisfying pool may not exist yet — an empty, valid migration target), in
// sorted order so a freed slot that could serve several satisfying pools'
// queues always goes to the same one.
func (s *Scheduler) PokeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := map[string]bool{}
	for id, q := range s.pools {
		ids[id] = true
		if len(q.queue) > 0 && s.satisfying != nil {
			for _, pid := range s.satisfying(id) {
				ids[pid] = true
			}
		}
	}
	list := make([]string, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	sort.Strings(list)
	for _, id := range list {
		s.dispatchLocked(id)
	}
}

// isFrozen reports whether a user is over their disk cap (their queued work is
// deferred until they're back under it). Callers hold s.mu. Nil-safe.
func (s *Scheduler) isFrozen(handle string) bool {
	return s.frozen != nil && s.frozen(handle)
}

// SetMigration installs the cross-pool migration policy (the 10-second rule,
// package doc): a job that has waited more than after in its pool's queue
// becomes eligible for a free slot in any OTHER pool whose model satisfies
// its own — satisfyingPools returns those pool IDs for a model (including
// the model's own pool; a nil callback disables the migration). Installed by
// the host; safe to call any time (read under s.mu on each use).
func (s *Scheduler) SetMigration(satisfyingPools func(modelID string) []string, after time.Duration) {
	s.mu.Lock()
	s.satisfying = satisfyingPools
	s.migrateAfter = after
	s.mu.Unlock()
}

// queueGrant is the scheduler's grant stamp (on the job's context — the
// queue-failover contract): the model the job's run should execute on and
// the queue wait behind it. The run closure compares the model against the
// conversation's active model: equal = the common path (a same-model
// migration changes nothing); a mismatch = the queue failover — the run
// executes the unit of work on the target model and persists the harness
// notice (runTurn).
type queueGrant struct {
	model  string
	waited time.Duration
}

type queueGrantKey struct{}

// queueGrantFromContext returns the job's grant stamp (ok=false outside a
// scheduler job context — direct calls and pre-stamp test contexts).
func queueGrantFromContext(ctx context.Context) (queueGrant, bool) {
	g, ok := ctx.Value(queueGrantKey{}).(queueGrant)
	return g, ok
}

// SetFailover installs the queue-failover policy: failoverPools returns the
// pool IDs (in preference order) a NEW job waiting more than the migration
// threshold on modelID can fail over to — another healthy model's pool (the
// agent resolves it from the live config + health state; a nil callback
// disables the failover). The job's effective model becomes the granted
// pool's. Shares the migration's threshold (SetMigration's after). Installed
// by the host; safe to call any time (read under s.mu on each use).
func (s *Scheduler) SetFailover(failoverPools func(modelID string) []string) {
	s.mu.Lock()
	s.failover = failoverPools
	s.mu.Unlock()
}

// SetFrozen installs the disk-cap callback (a user over their cap has their
// queued work deferred). A nil callback defers no one. Installed by the host's
// disk monitor; safe to call any time (read under s.mu on each dispatch).
func (s *Scheduler) SetFrozen(f func(handle string) bool) {
	s.mu.Lock()
	s.frozen = f
	s.mu.Unlock()
}

// Frozen reports whether the user is over their disk cap (the installed
// check; false when none is installed).
func (s *Scheduler) Frozen(handle string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen == nil {
		return false
	}
	return s.frozen(handle)
}

// QueueLen reports how many jobs are waiting in a model's pool (non-blocking).
// A turn's yield point reads it: non-empty = yield the slot so the waiting
// work runs; empty = continue (yielding into an empty queue would just
// bounce the slot back).
func (s *Scheduler) QueueLen(modelID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q, ok := s.pools[modelID]; ok {
		return len(q.queue)
	}
	return 0
}

type yieldKey struct{}

// jobYielder is a running job's cooperative slot yield (tier 2). The
// Scheduler attaches one to every job's context; runs that never yield never
// see it (YieldFromContext returns nil outside a job context). The yield
// operates on the job's CURRENT pool (j.pool — a migrated job's pool).
type jobYielder struct {
	s *Scheduler
	j *job
}

// Yield releases the job's slot, re-queues the job at the TAIL of its pool's
// queue (full FIFO — behind everything currently waiting; the pool is the
// one the job currently holds — a migrated job yields back into ITS pool),
// and blocks until a slot is granted again. It returns the job's context
// error if the job is canceled while parked (the job is dropped from the
// queue, and any slot granted at the cancel moment is returned without the
// job resuming). The job's goroutine — and with it the turn's loop state —
// survives the park.
func (y *jobYielder) Yield() error {
	j := y.j
	y.s.mu.Lock()
	q := y.s.pools[j.pool]
	if !j.held {
		// Not holding a slot (a yield point reached after a cancel already
		// dropped the job): nothing to yield.
		y.s.mu.Unlock()
		return j.ctx.Err()
	}
	// Release the slot and re-queue this job at the tail.
	j.held = false
	j.yielded = true
	j.queuedAt = time.Now() // this wait starts now (dashboard wait time)
	j.waitCh = make(chan struct{})
	j.started = false // fresh queue epoch: startNextLocked skips started jobs
	removeRunningLocked(q, j)
	q.busy--
	y.s.queueLocked(q, j)
	y.s.startNextLocked(j.pool)
	y.s.mu.Unlock()
	select {
	case <-j.waitCh:
		return nil
	case <-j.ctx.Done():
		y.s.mu.Lock()
		if j.held {
			// Granted at the cancel moment: return the slot without
			// resuming and let the next queued job take it.
			j.held = false
			removeRunningLocked(y.s.pools[j.pool], j)
			y.s.pools[j.pool].busy--
			y.s.dispatchLocked(j.pool)
		} else {
			j.started = true
			if j.timer != nil {
				j.timer.Stop()
				j.timer = nil
			}
			q := y.s.pools[j.pool]
			for i, w := range q.queue {
				if w == j {
					q.queue = append(q.queue[:i], q.queue[i+1:]...)
					break
				}
			}
		}
		y.s.mu.Unlock()
		return j.ctx.Err()
	}
}

// YieldFromContext returns the running job's yield function (the tier 2
// cooperative yield) — nil when the context is not a scheduler job context
// (direct calls, tests).
func YieldFromContext(ctx context.Context) func() error {
	y, _ := ctx.Value(yieldKey{}).(*jobYielder)
	if y == nil {
		return nil
	}
	return y.Yield
}

// Load returns the live load of every pool that has seen work (busy slots +
// the jobs running in them + the waiting jobs). It never blocks. A yielded
// (parked) job shows up as a waiting job — its wait time restarted at the
// yield.
func (s *Scheduler) Load() map[string]PoolLoad {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]PoolLoad, len(s.pools))
	now := time.Now()
	for id, q := range s.pools {
		run := []RunningJob{}
		for _, j := range q.running {
			run = append(run, RunningJob{j.info.Handle, j.info.ConvID, j.info.ModelID})
		}
		wait := []QueuedJob{}
		for _, j := range q.queue {
			if j.started {
				continue
			}
			wait = append(wait, QueuedJob{j.info.Handle, j.info.ConvID, j.info.ModelID, int(now.Sub(j.queuedAt).Seconds())})
		}
		out[id] = PoolLoad{Busy: q.busy, Running: run, Waiting: wait}
	}
	return out
}
