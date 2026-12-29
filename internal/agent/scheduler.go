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
// model behind a different catalog entry: same provider + model ID, served
// by a DIFFERENT endpoint/machine (the host's other machines running that
// model; the API key is an auth detail, not identity). The job's model
// never changes — a conversation stays on ITS model (the only model switch
// is the provider-down failover, mid-turn); the migration changes which
// endpoint serves it, and the run closure switches the turn's endpoint for
// the turn's duration. The pool's OWN queue always has first call on its
// freed slots (FIFO); only a slot left free after that is offered to a
// migrator. Conversely, a long-waiting job takes a free slot in a
// satisfying pool even when that pool has nothing of its own waiting. A
// frozen user's NEW work never migrates (the deferral holds); a yielded
// (in-flight) job may — freezing gates new work, never work in flight. When
// an offer misses (no satisfying pool had room at the crossing), the job's
// timer RE-ARMS after another QueueMigrateAfter (a safety net — a freeing
// slot normally pulls the job the moment it frees, the freeing-side
// migration). The policy is installed by the host (SetMigration); without
// it a job only ever runs in the pool it was submitted to.
//
// Re-route (initial-schedule routing + the turn-side provider-down
// failover): a job whose pool is NOT routable (the host's route check —
// SetRouteInfo: the pool is known-down and cannot serve) never takes a
// slot in it. At submit it is marked routed: it skips its pool's own
// immediate grant, queues in ITS pool's queue (the dashboard shows it
// where the conversation's pin says — honest), and is offered a free slot
// in a satisfying pool at once (the 10-second wait never applies: a
// routed job is eligible immediately), then at every freeing event. A
// turn whose model call dies on a provider-level failure re-enters the
// queue the same way (jobYielder.ReRoute): the job gives up its slot (the
// pool-exit hook fires — the conversation's KV save) and the scheduler
// re-routes it to a satisfying pool with free capacity — the work then
// runs on THAT pool's model, and the job is accounted in the pool it
// actually runs in (the dashboard cannot desync from the conversation).
// If a routed job's pool recovers while it waits, the pool's next
// dispatch re-allows it (a routed job at the queue head is granted its
// own pool the moment the pool is routable again).
package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"
)

// JobInfo identifies a queued job, for the admin dashboard.
type JobInfo struct {
	Handle  string // the user's handle
	ConvID  string // the conversation id
	ModelID string // the pool (the conversation's active model — the pin)
	// PreferredModelID, when set and different from ModelID, is the
	// pool to queue in instead of the pin: the KV-cache holder's pool
	// (the backend that holds the conversation's cache file, so the
	// next prefill loads it instead of recomputing). The job still
	// satisfies its pin's model — migration and re-route key on the
	// queue pool, whose satisfying set is the same model's. A holder
	// pool that cannot serve falls back to the pin at Submit.
	PreferredModelID string
}

// QueuedJob is one waiting job in a pool (admin dashboard).
type QueuedJob struct {
	Handle   string `json:"handle"`
	ConvID   string `json:"conversation_id"`
	ModelID  string `json:"model_id"`
	WaitSecs int    `json:"wait_secs"`
	// Routing decision context (the admin dashboard's "why waiting"):
	// Routed = marked for re-route (its pool is known-down, or it failed
	// over mid-turn); Frozen = its user is over the disk cap (new work
	// deferred); Eligible = past the migration threshold and not frozen
	// (eligibleLocked); FreeSatisfying = satisfying pools with a free
	// slot right now, excluding its own pool; Reason is the one-line
	// decision summary for the queue table.
	Routed         bool   `json:"routed"`
	Frozen         bool   `json:"frozen"`
	Eligible       bool   `json:"eligible"`
	FreeSatisfying int    `json:"free_satisfying"`
	Reason         string `json:"reason"`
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
	// the live config: same provider + model ID, a different
	// endpoint/machine is a valid target), so a job's work can run in any
	// of their slots. Includes the pool itself. excludeBaseURL ("" = no
	// narrowing) keeps candidates off a dead endpoint — a different key
	// hits the same dead server. Nil = no cross-pool migration (the
	// default: a job only ever runs in the pool it was submitted to).
	satisfying func(modelID, excludeBaseURL string) []string
	// routeInfo reports whether a pool can serve work right now (the
	// initial-schedule routing): routable, and — when it cannot — the
	// base URL the re-route candidates must not sit on (the pool's
	// failure is the endpoint itself). Nil = every pool routable (the
	// pre-routing behavior). Installed by the host alongside
	// SetMigration; consulted at submit (a job whose pool is not
	// routable is marked routed) and at dispatch (a routed job's head
	// check — the pool re-allows it when it is routable again).
	routeInfo func(modelID string) (routable bool, excludeBaseURL string)
	// migrateAfter is the queue wait after which a job becomes eligible
	// for the cross-pool migration (the 10-second rule — the timer is the
	// queue-offer timer, package doc).
	migrateAfter time.Duration
	// onRelease fires when a job RETURNS a slot it held — the pool-exit
	// seam (the RELEASE-save rule): the conversation is leaving its pool,
	// and its llama slot's live KV must be persisted while it is still
	// resident, before eviction or a same-server neighbor can clobber it.
	// Fires outside the scheduler lock, synchronously in the releasing
	// path, with the job's info — and BEFORE the freed slot's pool
	// dispatches its next job, so the persistence completes before a
	// neighbor can take the slot (the release-save ordering). Every
	// held-slot return fires it: the turn-end release, the
	// cancel-while-holding drop, the yield park, and the slot returned at
	// a cancel-moment grant. Nil = no hook.
	onRelease func(JobInfo)
}

// QueueMigrateAfter is the queue wait after which a job becomes eligible
// for the cross-pool migration (a free slot in any other pool whose model
// satisfies its own) — the 10-second rule, package doc. The host installs
// it with SetMigration.
const QueueMigrateAfter = 10 * time.Second

type pool struct {
	busy    int
	queue   []*job
	running []*job // the jobs currently holding a slot (the admin dashboard's per-pool running list)
}

type job struct {
	info            JobInfo
	run             func(context.Context) error
	ctx             context.Context
	cancel          context.CancelFunc
	started         bool          // granted a slot, or canceled while queued — exactly one handling per queue epoch
	waitCh          chan struct{} // closed when a slot is granted; fresh per queue epoch (a yielded job gets a new one)
	held            bool          // currently holding a slot (granted and not yet released)
	yielded         bool          // has yielded at least once (exempt from the frozen deferral — in-flight work, see the package doc)
	pool            string        // the pool this job is CURRENTLY queued in or holding a slot in (a migrated job's pool changes mid-life — yield, release, and cancel all follow j.pool)
	routed          bool          // the job is routed: it never takes a slot in its own pool while that pool cannot serve it — a satisfying pool's free slot takes it (immediately eligible, package doc)
	parkedWhileDown bool          // the job parked while its pool was NOT routable: when the pool recovers, its dispatch re-allows the job (grants it its own pool). A re-routed job (the pool's entry failed but the pool is still routable) NEVER returns to that pool
	excludePool     string        // the pool the re-route must not grant (the pool that failed, or the pool the job was parked from)
	excludeBaseURL  string        // the base URL re-route candidates must not sit on (the dead endpoint — a different key hits the same dead server)
	queuedAt        time.Time
	timer           *time.Timer // the queue-epoch offer timer (the migration), if armed
}

// NewScheduler builds a scheduler. slotsFor must be non-nil.
func NewScheduler(slotsFor func(modelID string) int) *Scheduler {
	return &Scheduler{pools: map[string]*pool{}, slotsFor: slotsFor}
}

// SetOnRelease installs the pool-exit hook (nil = none): called with the
// job's info when a job RETURNS a slot it held (the RELEASE-save rule's
// seam — the agent persists the conversation's llama slot cache there).
// It runs outside the scheduler lock, synchronously in the releasing path,
// and before the freed slot's pool dispatches its next job. The info's
// ModelID names the pool the slot was HELD IN — a migrated or re-routed
// job's home model is not the save target: the conversation's cache lives
// on the backend that executed it.
func (s *Scheduler) SetOnRelease(f func(JobInfo)) {
	s.mu.Lock()
	s.onRelease = f
	s.mu.Unlock()
}

func (s *Scheduler) poolFor(modelID string) *pool {
	q, ok := s.pools[modelID]
	if !ok {
		q = &pool{}
		s.pools[modelID] = q
	}
	return q
}

// Submit queues a job into the pool of info.ModelID — or
// info.PreferredModelID (the KV-cache holder's pool) when set and
// routable — and blocks until the job completes (or ctx is canceled),
// returning the job's error. If a slot is free the job runs immediately —
// unless the pool is not routable (the host's route check: it is
// known-down): the job is marked routed (package doc), queues in its
// pool's queue (the dashboard shows it where it waits), and is offered a
// free slot in a satisfying pool at once. While waiting in the queue,
// canceling ctx removes the job from the queue; if a slot is granted at
// the same moment, the slot is returned without running. The job's
// context carries its cooperative-yield function (YieldFromContext) and
// its re-route function (ReRouteFromContext) — see jobYielder.
func (s *Scheduler) Submit(ctx context.Context, info JobInfo, run func(context.Context) error) error {
	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	j := &job{info: info, run: run, ctx: jobCtx, cancel: cancel, waitCh: make(chan struct{}), queuedAt: time.Now(), pool: info.ModelID}
	runCtx := context.WithValue(jobCtx, yieldKey{}, &jobYielder{s: s, j: j})
	s.mu.Lock()
	// The queue pool: the holder's pool when the submitter named one
	// and it can serve, else the pin. A holder pool that cannot serve
	// falls back to the pin (its own routability logic below owns
	// that case). routableLocked is nil-safe (no route check = all
	// pools routable).
	queuePool := info.ModelID
	if info.PreferredModelID != "" && info.PreferredModelID != info.ModelID && s.routableLocked(info.PreferredModelID) {
		queuePool = info.PreferredModelID
	}
	j.pool = queuePool
	q := s.poolFor(queuePool)
	if s.routeInfo != nil {
		if routable, exclURL := s.routeInfo(queuePool); !routable {
			// The pool cannot serve (known-down): the job is routed — it
			// skips the pool's own grant and is offered a satisfying
			// pool at once (the 10-second wait never applies to it).
			// Only when a candidate can take it (rerouteCandidateLocked):
			// with none, it runs in its pool as usual — the call will
			// fail, and the turn's failover owns it.
			if s.rerouteCandidateLocked(queuePool, exclURL) {
				j.routed = true
				j.parkedWhileDown = true
				j.excludePool = queuePool
				j.excludeBaseURL = exclURL
			}
		}
	}
	if !j.routed && q.busy < s.slotsFor(queuePool) && !s.isFrozen(info.Handle) {
		// A slot is free AND the user is not frozen: take it now.
		q.busy++
		j.held = true
		q.running = append(q.running, j)
		s.mu.Unlock()
		return s.runJob(j, runCtx)
	}
	// The pool is full OR the user is frozen (over their disk cap — their
	// work stays queued until they're back under it) OR the pool is not
	// routable (routed — a satisfying pool's free slot takes it): wait in
	// the FIFO queue.
	s.queueLocked(q, j)
	if j.routed {
		s.rerouteLocked(j) // a free satisfying slot takes it at once
	}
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
	// Stamp the grant on the job context (the queue-migration contract):
	// the pool the job's slot is in (the run executes the unit of work on
	// THAT pool's model — for a migrated job, another endpoint of the same
	// upstream model) and the queue wait behind it (the run closure
	// persists the harness notice with it when the pool differs from the
	// conversation's active model — the turn ran on a different endpoint).
	s.mu.Lock()
	model := j.pool
	waited := time.Since(j.queuedAt)
	routed := j.routed
	s.mu.Unlock()
	runCtx = context.WithValue(runCtx, queueGrantKey{}, queueGrant{model: model, waited: waited, routed: routed})
	err := j.run(runCtx)
	s.releaseHeld(j)
	return err
}

// releaseHeld returns j's held slot and fires the pool-exit hook for it —
// between the release and the pool's next dispatch, outside the scheduler
// lock (the release-save ordering: the hook's persistence completes before
// a neighbor can take the freed slot; a slow hook delays the pool's next
// job, never the scheduler). The slot returned is the one j holds (a
// migrated job's pool, not necessarily the one it was submitted to). A job
// that does not hold a slot (never granted, or yielded and parked) releases
// nothing and fires nothing.
func (s *Scheduler) releaseHeld(j *job) {
	s.mu.Lock()
	info, poolID, rel := j.info, j.pool, j.held
	if rel {
		j.held = false
		removeRunningLocked(s.pools[j.pool], j)
		s.pools[j.pool].busy--
		info.ModelID = poolID // the hook's save target is the held pool's backend
	}
	onR := s.onRelease
	s.mu.Unlock()
	if rel {
		if onR != nil {
			onR(info)
		}
		s.mu.Lock()
		s.dispatchLocked(poolID)
		s.mu.Unlock()
	}
}

// dropJob is the canceled path: the job was queued (or parked in the queue
// after a yield) and never ran, or it was canceled while holding a slot. If
// a slot was granted at the same moment as the cancel, the slot is returned
// without running so the next queued job can take it. Returns the job's
// context error.
func (s *Scheduler) dropJob(j *job) error {
	s.mu.Lock()
	if j.held {
		// A slot was granted at the same moment as the cancel: return it
		// (firing the pool-exit hook — the conversation is leaving its
		// pool) without running.
		s.mu.Unlock()
		s.releaseHeld(j)
		return j.ctx.Err()
	}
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
	s.mu.Unlock()
	return j.ctx.Err()
}

// startNextLocked starts queued jobs while slots are free. Callers hold s.mu.
// A job whose pool is not routable is marked routed (if it isn't already) and
// DEFERRED (re-queued to the end) — it never takes a slot in a pool that
// cannot serve; the pool re-allows it the moment it is routable again (a
// routed job at the queue head is granted here). A frozen user's job is
// DEFERRED the same way — so their (rare) queued turn doesn't starve the
// pool's other users — EXCEPT a yielded job: that is in-flight work (it
// already ran on the slot), and freezing gates new work, never work in
// flight (the package doc). One full pass of deferrals caps the loop so an
// all-deferred queue can't spin.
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
		if s.routeInfo != nil && !s.routableLocked(j.pool) && !j.routed {
			// The pool cannot serve this job right now. Mark it routed —
			// a satisfying pool's free slot takes it, and the pool
			// re-allows it when it is routable again — ONLY when a
			// candidate can take it: with none, it runs here as usual
			// (its call will fail, and the turn's failover owns it — a
			// park would hang the turn with nowhere to go).
			_, exclURL := s.routeInfo(j.pool)
			if s.rerouteCandidateLocked(j.pool, exclURL) {
				j.routed = true
				j.parkedWhileDown = true
				j.excludePool = j.pool
				j.excludeBaseURL = exclURL
			}
		}
		if j.routed && !s.mayRunInOwnPoolLocked(j) {
			// A routed job that may not run in this pool: defer it to the
			// end so it doesn't block the pool's own FIFO (its slot would
			// just be a dead one — or the pool that just failed). A job
			// whose pool re-allows it falls through: it is granted its
			// own pool (the recovery re-allow).
			if deferred >= initial {
				q.queue = append(q.queue, j) // all-deferred: put it back, stop
				break
			}
			q.queue = append(q.queue, j)
			deferred++
			continue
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

// queueLocked appends j to the tail of q's queue and, when the migration
// policy is installed, arms the job's offer timer for this queue epoch (the
// job becomes eligible after s.migrateAfter of waiting). A fresh epoch (a
// yield) re-arms it. Callers hold s.mu.
func (s *Scheduler) queueLocked(q *pool, j *job) {
	if j.timer != nil {
		j.timer.Stop()
		j.timer = nil
	}
	if s.satisfying != nil {
		j.timer = time.AfterFunc(s.migrateAfter, func() { s.migrationTick(j) })
	}
	q.queue = append(q.queue, j)
}

// migrationTick is a queued job's offer timer (armed per queue epoch): the
// job has waited long enough, so its pool's first eligible waiting job is
// offered a free slot in a satisfying pool (the cross-pool migration). When
// the offer misses (no satisfying pool had room), the timer RE-ARMS after
// another s.migrateAfter — a safety net; a freeing slot normally pulls the
// job the moment it frees (the freeing-side migration). A no-op when the
// job is no longer waiting (granted, migrated, or canceled).
func (s *Scheduler) migrationTick(j *job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j.started || !s.queuedLocked(j) {
		return
	}
	s.migrateFromLocked(j.pool)
	if s.queuedLocked(j) && time.Since(j.queuedAt) > s.migrateAfter {
		// The offer missed (no satisfying pool had room): re-arm — while
		// the job is overdue it gets an offer on every threshold crossing.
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
	// The job's work runs on its CURRENT pool's model (a migrated job's
	// pool changed mid-life — it migrates within that pool's satisfying
	// set, which for the same upstream model is the same set as the
	// home's). A ROUTED job carries its dead endpoint's base URL
	// (excludeBaseURL — the offer must not sit on the same dead server)
	// and its failed pool (excludePool — never its destination); a plain
	// migrator narrows nothing. The narrowing lifts once the excluded
	// pool is routable again (health cleared it): the job may return to
	// the pool it failed on.
	for _, pid := range s.satisfying(P, s.exclusionURLLocked(e)) {
		if pid == P || s.excludedLocked(e, pid) {
			continue
		}
		if t, ok := s.pools[pid]; !ok || t.busy < s.slotsFor(pid) {
			s.grantLocked(e, pid)
			return
		}
	}
}

// migrateIntoLocked grants pool P's free slot to the longest-waited eligible
// waiting job from another satisfying pool — the migration from the FREEING
// side (a slot that just freed in P is exactly what a long-waited job on a
// satisfying pool has been waiting for). A no-op when P has no free slot or
// no job is eligible. P may name a pool that has never seen work (no entry:
// empty by definition — its whole capacity is free) — but a pool that is not
// ROUTABLE absorbs nothing: the job would just fail on the dead endpoint (and
// re-route) — pure waste. Callers hold s.mu.
func (s *Scheduler) migrateIntoLocked(P string) {
	if s.routeInfo != nil && !s.routableLocked(P) {
		return
	}
	if p, ok := s.pools[P]; ok && p.busy >= s.slotsFor(P) {
		return
	}
	var best *job
	for _, pid := range s.satisfying(P, "") {
		if pid == P {
			continue
		}
		q, ok := s.pools[pid]
		if !ok {
			continue // no work ever submitted to it: nothing waiting
		}
		for _, w := range q.queue {
			if !s.eligibleLocked(w) {
				continue
			}
			if s.excludedLocked(w, P) {
				continue // a re-routed job excludes the pool that just
				// failed: it is not a candidate for it while it is
				// still down (the next grantable wait in the queue stands)
			}
			// The first grantable in a queue is that pool's oldest
			// grantable wait (waits grow from the head).
			if best == nil || w.queuedAt.Before(best.queuedAt) {
				best = w
			}
			break
		}
	}
	if s.routeInfo != nil {
		// The inverse pass: a ROUTED job parked in a pool the direct scan
		// cannot see (its pool is known-down — the health filter removed
		// it from P's satisfying set, so the relation is asymmetric) is
		// exactly what this free slot in P is for: P serves it when P is
		// in the job's OWN candidate set.
		ids := make([]string, 0, len(s.pools))
		for qid := range s.pools {
			if qid != P {
				ids = append(ids, qid)
			}
		}
		sort.Strings(ids)
		for _, qid := range ids {
			q := s.pools[qid]
			for _, w := range q.queue {
				if !w.routed || !s.eligibleLocked(w) || s.excludedLocked(w, P) {
					continue
				}
				if !s.servesCandidateLocked(w, P) {
					continue
				}
				// The first grantable in a queue is that pool's oldest
				// grantable wait (waits grow from the head).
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

// servesCandidateLocked reports whether P is in the routed job's candidate
// set (a satisfying pool other than its own, narrowed by its dead
// endpoint's base URL). Callers hold s.mu.
func (s *Scheduler) servesCandidateLocked(j *job, P string) bool {
	if s.satisfying == nil || P == j.pool {
		return false
	}
	excl := j.excludeBaseURL
	if s.routableLocked(P) {
		// The failed endpoint is routable again: the base-URL exclusion
		// lifts for it — the job may return to the pool it failed on.
		excl = ""
	}
	for _, pid := range s.satisfying(j.pool, excl) {
		if pid == P {
			return true
		}
	}
	return false
}

// excludedLocked reports whether pid is the job's excluded pool while
// that pool is still not routable. The exclusion only holds while the
// endpoint is down: once health clears it, the job may return there (a
// rate-limited or transiently failed pool must not park the job forever
// behind a sibling that is also busy). Callers hold s.mu.
func (s *Scheduler) excludedLocked(j *job, pid string) bool {
	return pid == j.excludePool && !s.routableLocked(pid)
}

// exclusionURLLocked returns the job's base-URL exclusion for a
// satisfying() scan, lifted once the excluded pool is routable again —
// the same rule as excludedLocked, in the form a scan needs (one
// exclusion for the whole candidate list). Callers hold s.mu.
func (s *Scheduler) exclusionURLLocked(j *job) string {
	if j.excludePool == "" || s.routableLocked(j.excludePool) {
		return ""
	}
	return j.excludeBaseURL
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
	if j.routed {
		// A re-routed job is in flight: no wait threshold (its pool
		// cannot serve it — it cannot wait its way into a slot there).
		return true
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

// routableLocked consults the installed route check (every pool routable when
// none is installed — the pre-routing behavior). Callers hold s.mu.
func (s *Scheduler) routableLocked(modelID string) bool {
	if s.routeInfo == nil {
		return true
	}
	routable, _ := s.routeInfo(modelID)
	return routable
}

// mayRunInOwnPoolLocked reports whether a routed job at the head of its
// pool's queue may be granted its own pool: the pool must be routable, and
// the job must have parked while the pool was NOT routable (the recovery
// re-allow — its pool came back, so the pin's endpoint serves it again). A
// re-routed job (parked while its pool was still routable — the pool's
// entry failed, the endpoint is up) never returns to that pool. Callers
// hold s.mu.
func (s *Scheduler) mayRunInOwnPoolLocked(j *job) bool {
	if s.routeInfo == nil || !j.parkedWhileDown {
		return false
	}
	return s.routableLocked(j.pool)
}

// rerouteCandidateLocked reports whether a pool has a satisfying pool OTHER
// than itself to route into (the migration closure's health-filtered list,
// narrowed by excludeBaseURL) — no policy installed = no candidates (a job
// only ever runs in the pool it was submitted to). The re-route decision
// needs it: a job is routed away from a not-routable pool ONLY when
// somewhere can take it — with no candidate, routing it away would leave it
// parked with nowhere to go (a hung turn); running it instead, its call
// fails and the turn's failover owns it. Callers hold s.mu.
func (s *Scheduler) rerouteCandidateLocked(modelID, excludeBaseURL string) bool {
	if s.satisfying == nil {
		return false
	}
	for _, pid := range s.satisfying(modelID, excludeBaseURL) {
		if pid != modelID {
			return true
		}
	}
	return false
}

// rerouteLocked tries to grant j an immediate slot where it can actually run:
// first its OWN pool when that pool is routable again with a free slot (the
// recovery re-allow — a job parked at a recovered home, or a job that failed
// on a migrated pool, returns home when home is up), then a satisfying pool
// with free capacity (the migration closure's catalog order — the failover's
// free-slot preference), other than the job's own pool and the pool it
// excludes (the one that failed / is down). Nothing grants when no satisfying
// pool has capacity: the job stays queued, and because it is routed the next
// freeing event in a satisfying pool pulls it at once (migrateInto), and its
// pool re-allows it if the pool recovers (startNextLocked). Callers hold s.mu.
func (s *Scheduler) rerouteLocked(j *job) bool {
	// The own-pool grant only when the job's pool is NOT the excluded one
	// (a re-routed job's excludePool is the pool that just failed —
	// re-granting it would just put the job back on the dead endpoint).
	if j.pool != j.excludePool {
		if q, ok := s.pools[j.pool]; ok && q.busy < s.slotsFor(j.pool) && s.routableLocked(j.pool) {
			s.grantLocked(j, j.pool)
			return true
		}
	}
	if s.satisfying != nil {
		for _, pid := range s.satisfying(j.pool, s.exclusionURLLocked(j)) {
			if pid == j.pool || s.excludedLocked(j, pid) {
				continue
			}
			if t, ok := s.pools[pid]; !ok || t.busy < s.slotsFor(pid) {
				s.grantLocked(j, pid)
				return true
			}
		}
	}
	return false
}

// Poke re-dispatches a model's pool after a config change (the admin raised
// the slot count, so capacity may have freed up; a newly added duplicate
// model's pool is empty — a valid migration target for another pool's
// long-waited jobs): the pool's own queue runs first, and a still-free slot
// goes to a satisfying pool's long-waited job (the cross-pool migration). A
// no-op for an idle pool with nothing satisfying waiting. Health flips poke
// too (recovery re-allows a pool's queued re-routed jobs; a down pool's
// queued jobs get marked routed at the dispatch instead of being granted a
// dead slot).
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
			for _, pid := range s.satisfying(id, "") {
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

// SetRouteInfo installs the pool route check (the initial-schedule routing,
// package doc): routable reports whether a pool can serve work right now
// (the host's health state — a known-down pool cannot), and excludeBaseURL
// names the endpoint to keep off the re-route candidates when the pool's
// failure is the endpoint itself. A job submitted to a not-routable pool is
// marked routed (it skips the pool's own grant and is offered a satisfying
// pool at once); a not-routable pool absorbs no neighbor's job. Nil = every
// pool routable (the pre-routing behavior). Installed by the host alongside
// SetMigration; safe to call any time (read under s.mu on each use).
func (s *Scheduler) SetRouteInfo(f func(modelID string) (routable bool, excludeBaseURL string)) {
	s.mu.Lock()
	s.routeInfo = f
	s.mu.Unlock()
}

// SetMigration installs the cross-pool migration policy (the 10-second rule,
// package doc): a job that has waited more than after in its pool's queue
// becomes eligible for a free slot in any OTHER pool whose model satisfies
// its own — the same upstream model (same provider + model ID, a different
// endpoint/machine). satisfyingPools returns those pool IDs for a model
// (including the model's own pool; a nil callback disables the migration);
// its excludeBaseURL argument keeps candidates off a dead endpoint ("" = no
// narrowing — the re-route passes the failed endpoint's base URL).
// Installed by the host; safe to call any time (read under s.mu on each use).
func (s *Scheduler) SetMigration(satisfyingPools func(modelID, excludeBaseURL string) []string, after time.Duration) {
	s.mu.Lock()
	s.satisfying = satisfyingPools
	s.migrateAfter = after
	s.mu.Unlock()
}

// errNoReroute: no pool satisfies the job's model other than the one it
// failed on — the scheduler cannot re-route the job, so it keeps its slot
// and the caller's last resort (a different model) stands.
var errNoReroute = errors.New("no satisfying pool to re-route into")

// queueGrant is the scheduler's grant stamp (on the job's context — the
// queue-migration contract): the pool the job's run executes in and the
// queue wait behind it. The run closure compares the pool against the
// conversation's active model: equal = the common path; a mismatch = the
// scheduler granted the slot in another endpoint's pool of the same
// upstream model — the run executes the unit of work on that endpoint and
// persists the harness notice (runTurn). routed marks a RE-ROUTE grant
// (the job's own pool was not routable — the notice says the endpoint was
// unavailable, not that the queue was full).
type queueGrant struct {
	model  string
	waited time.Duration
	routed bool
}

type queueGrantKey struct{}

// queueGrantFromContext returns the job's grant stamp (ok=false outside a
// scheduler job context — direct calls and pre-stamp test contexts).
func queueGrantFromContext(ctx context.Context) (queueGrant, bool) {
	g, ok := ctx.Value(queueGrantKey{}).(queueGrant)
	return g, ok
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
// and blocks until a slot is granted again. It returns the pool the job was
// re-granted into — which may be a satisfying pool other than the one it
// yielded from (the re-wait migrates like any queue wait) — so the caller
// can rebind to that pool's provider; the job's goroutine — and with it
// the turn's loop state — survives the park. It returns the job's context
// error (and an empty pool) if the job is canceled while parked (the job
// is dropped from the queue, and any slot granted at the cancel moment is
// returned without the job resuming).
func (y *jobYielder) Yield() (string, error) {
	j := y.j
	y.s.mu.Lock()
	q := y.s.pools[j.pool]
	if !j.held {
		// Not holding a slot (a yield point reached after a cancel already
		// dropped the job): nothing to yield.
		y.s.mu.Unlock()
		return "", j.ctx.Err()
	}
	// Release the slot and re-queue this job at the tail — the release
	// fires the pool-exit hook (the yield-save) before the pool dispatches
	// its next job, so the conversation's KV persists before the neighbor
	// that takes the freed slot can clobber it.
	j.held = false
	j.yielded = true
	j.queuedAt = time.Now() // this wait starts now (dashboard wait time)
	j.waitCh = make(chan struct{})
	j.started = false // fresh queue epoch: startNextLocked skips started jobs
	removeRunningLocked(q, j)
	q.busy--
	y.s.queueLocked(q, j)
	poolID := j.pool
	onR := y.s.onRelease
	info := j.info
	info.ModelID = poolID
	y.s.mu.Unlock()
	if onR != nil {
		onR(info)
	}
	y.s.mu.Lock()
	y.s.startNextLocked(poolID)
	y.s.mu.Unlock()
	select {
	case <-j.waitCh:
		y.s.mu.Lock()
		pool := j.pool
		y.s.mu.Unlock()
		return pool, nil
	case <-j.ctx.Done():
		y.s.mu.Lock()
		if j.held {
			// Granted at the cancel moment: return the slot (the pool-exit
			// hook fires for it) without resuming.
			y.s.mu.Unlock()
			y.s.releaseHeld(j)
			return "", j.ctx.Err()
		}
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
		y.s.mu.Unlock()
		return "", j.ctx.Err()
	}
}

// YieldFromContext returns the running job's yield function (the tier 2
// cooperative yield) — nil when the context is not a scheduler job context
// (direct calls, tests). The yield function returns the pool the job was
// re-granted into.
func YieldFromContext(ctx context.Context) func() (string, error) {
	y, _ := ctx.Value(yieldKey{}).(*jobYielder)
	if y == nil {
		return nil
	}
	return y.Yield
}

// ReRoute releases the job's slot and re-enters the scheduler's queue — the
// turn-side provider-down failover (package doc): the job's model call died
// on a provider-level failure, so the job gives up its slot (the pool-exit
// hook fires — the conversation's KV save) and re-queues in ITS
// CONVERSATION'S pool (the pool it was submitted to — a job that failed on a
// migrated pool parks at home, not at the failed pool), marked routed: a
// satisfying pool with free capacity takes it at once (other than the pool
// that failed and, when the endpoint is down, other than pools sitting on the
// same base URL — excludeBaseURL), and when none has capacity it parks —
// immediately eligible, so the next freeing event in a satisfying pool pulls
// it at once. The work then runs on the granted pool's model, and the job is
// accounted in the pool it actually runs in (the dashboard cannot desync).
//
// Returns the pool the job is granted to; errNoReroute when no pool
// satisfies the job's model at all (the job keeps its slot — the caller
// falls back to its own last resort, a different model); the job's context
// error when the job is canceled (a slot granted at the cancel moment is
// returned without the job resuming).
func (y *jobYielder) ReRoute(excludeBaseURL string) (string, error) {
	s, j := y.s, y.j
	s.mu.Lock()
	if !j.held {
		// Already dropped (a cancel at the same moment): nothing to
		// re-route.
		s.mu.Unlock()
		return "", j.ctx.Err()
	}
	if !s.rerouteCandidateLocked(j.pool, excludeBaseURL) {
		// No same-model pool can take it: the scheduler cannot re-route —
		// the job keeps its slot (the caller's last resort stands).
		s.mu.Unlock()
		return "", errNoReroute
	}
	// Release the slot and re-queue in the conversation's pool, marked
	// routed (immediately eligible; the failed pool is never its
	// destination again). The freed slot is dispatched after the pool-exit
	// hook, the release-save ordering (the hook's persistence completes
	// before a neighbor can take the freed slot).
	oldPool := j.pool
	home := j.info.ModelID
	q := s.pools[oldPool]
	removeRunningLocked(q, j)
	q.busy--
	j.held = false
	j.routed = true
	// Parked while the pool was not routable (the endpoint is down): the
	// pool's recovery re-allows the job. Parked while routable (an
	// entry-level failure — the endpoint is up): the job never returns to
	// the failed pool.
	j.parkedWhileDown = !s.routableLocked(oldPool)
	j.excludePool = oldPool
	j.excludeBaseURL = excludeBaseURL
	if home != oldPool {
		j.pool = home
	}
	j.queuedAt = time.Now() // this wait starts now (dashboard wait time)
	j.waitCh = make(chan struct{})
	j.started = false // fresh queue epoch: startNextLocked skips started jobs
	s.queueLocked(s.poolFor(home), j)
	s.rerouteLocked(j)
	onR := s.onRelease
	relInfo := j.info
	relInfo.ModelID = oldPool // the slot being released is oldPool's
	s.mu.Unlock()
	if onR != nil {
		onR(relInfo)
	}
	s.mu.Lock()
	if home != oldPool {
		s.dispatchLocked(oldPool)
	}
	s.dispatchLocked(home)
	s.mu.Unlock()
	select {
	case <-j.waitCh:
		s.mu.Lock()
		pool := j.pool
		s.mu.Unlock()
		return pool, nil
	case <-j.ctx.Done():
		s.mu.Lock()
		if j.held {
			// Granted at the cancel moment: return the slot (the
			// pool-exit hook fires for it) without resuming.
			s.mu.Unlock()
			s.releaseHeld(j)
			return "", j.ctx.Err()
		}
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
		s.mu.Unlock()
		return "", j.ctx.Err()
	}
}

// ReRouteFromContext returns the running job's re-route function (the
// turn-side provider-down failover — the job releases its slot and the
// scheduler re-routes it) — nil when the context is not a scheduler job
// context (direct calls, tests).
func ReRouteFromContext(ctx context.Context) func(excludeBaseURL string) (string, error) {
	y, _ := ctx.Value(yieldKey{}).(*jobYielder)
	if y == nil {
		return nil
	}
	return y.ReRoute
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
			// The pool the job actually holds (a migrated or holder-born
			// job's pool differs from its pin).
			run = append(run, RunningJob{j.info.Handle, j.info.ConvID, j.pool})
		}
		wait := []QueuedJob{}
		for _, j := range q.queue {
			if j.started {
				continue
			}
			wait = append(wait, s.queuedJobDecision(j, now))
		}
		out[id] = PoolLoad{Busy: q.busy, Running: run, Waiting: wait}
	}
	return out
}

// queuedJobDecision builds a queued job's admin-dashboard record with its
// routing decision context: why it has not been granted a slot yet. Callers
// hold s.mu.
func (s *Scheduler) queuedJobDecision(j *job, now time.Time) QueuedJob {
	out := QueuedJob{
		Handle: j.info.Handle,
		ConvID: j.info.ConvID,
		// The pool the job waits in (a holder-born job's pool differs
		// from its pin).
		ModelID:  j.pool,
		WaitSecs: int(now.Sub(j.queuedAt).Seconds()),
		Routed:   j.routed,
		Frozen:   s.isFrozen(j.info.Handle) && !j.yielded,
		Eligible: s.eligibleLocked(j),
	}
	if s.satisfying != nil {
		for _, pid := range s.satisfying(j.pool, s.exclusionURLLocked(j)) {
			if pid == j.pool {
				continue
			}
			if t, ok := s.pools[pid]; !ok || t.busy < s.slotsFor(pid) {
				out.FreeSatisfying++
			}
		}
	}
	switch {
	case j.routed && s.mayRunInOwnPoolLocked(j):
		out.Reason = "routed — home pool recovered, waiting for a slot there"
	case j.routed:
		if out.FreeSatisfying > 0 {
			out.Reason = "routed — a satisfying pool has a free slot (dispatch pending)"
		} else {
			out.Reason = "routed — parked until a satisfying pool frees"
		}
	case out.Frozen:
		out.Reason = "frozen — user over disk cap, new work deferred"
	case !out.Eligible:
		left := int(math.Ceil(s.migrateAfter.Seconds() - now.Sub(j.queuedAt).Seconds()))
		if left < 0 {
			left = 0
		}
		out.Reason = fmt.Sprintf("waiting for migration threshold — %ds left", left)
	case s.satisfying == nil:
		out.Reason = "migration disabled — no satisfying-pool policy installed"
	case out.FreeSatisfying > 0:
		out.Reason = "migration-ready — a satisfying pool has a free slot (dispatch pending)"
	default:
		out.Reason = "migration-ready — no satisfying pool with a free slot"
	}
	return out
}
