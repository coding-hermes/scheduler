package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
	"github.com/coding-hermes/scheduler/internal/database"
	"github.com/coding-hermes/scheduler/internal/lanehook"
)

// SlotPool manages concurrent tick slots using a buffered channel as a
// counting semaphore. Projects acquire a slot before spawning and release it
// when the tick completes or times out. The evaluation loop fires projects
// into the pool and returns immediately — it never blocks waiting for spawns.
//
// SCHED-GAP-021: the channel is a pure COUNTING semaphore (chan struct{});
// the set of project names occupying slots lives in a mutex-protected
// refcount map. A name-keyed channel cannot support "remove THIS project's
// marker" — drain-and-refill races a full semaphore (all receivers blocked
// on re-push = deadlock) and temporarily pulls tokens out of circulation
// (over-admission). The refcount map makes Release(name) exact.
type SlotPool struct {
	// S13 lane hooks: the armed definition set plus its runner. Both nil is
	// the feature-off path (a fleet with no hooks.toml behaves exactly as
	// before S13).
	hooks      *lanehook.Set
	hookRunner lanehook.Runner
	// clk is this component's time seam (SCHED-GAP-169). The zero value
	// reads as the wall clock; NewLoop propagates its own clock here so a
	// test that installs a simulator clock drives the whole component tree,
	// not just evaluate().
	clk       clockSeam
	sem       chan struct{} // buffered channel = counting semaphore
	maxSlots  int
	spawner   *Spawner
	lifecycle *LifecycleTracker
	freedCh   chan struct{} // fires when a slot is released (single goroutine, no leak)

	// patience is how long a spawn waits for a free slot before the
	// project is dropped (ADV-R08/G3). Zero means the default
	// (defaultSlotPatience); see SetPatience. Guarded by mu — written by
	// startup setters, read by spawn goroutines.
	patience time.Duration

	// events optionally receives the slot-drop event (ADV-R08/G3). Nil
	// (the default) disables emission — the pool must work without a
	// logger. Mirrors Spawner.events.
	events *EventLogger

	// running maps project name -> number of slots it holds. Guarded by mu;
	// the mutex never covers a blocking channel wait (Acquire blocks on the
	// channel itself), so it serializes only the tiny map critical sections.
	mu      sync.Mutex
	running map[string]int

	// reserved holds project names claimed by an in-flight Spawn whose
	// goroutine has not yet been tracked by `running`. SCHED-GAP-103: Spawn
	// is fire-and-forget, so between the caller launching the goroutine and
	// that goroutine calling Acquire there is a window in which the project
	// looks idle to RunningSet — a second eval cycle (slot-freed debounce or
	// ForceEvaluate) in that window double-spawned the project. Guarded by
	// mu, same critical-section discipline as running.
	reserved map[string]bool

	// nsPending holds, per namespace, the spawn attempts that have passed the
	// namespace-cap gate but whose tick row is not yet `running` — the
	// SCHED-GAP-103 window in which the project would otherwise look
	// namespace-idle. The claim is dropped the moment the row starts running,
	// so a running tick is never double-counted and the effective cap stays
	// exact. Guarded by mu, same discipline as running/reserved.
	// SCHED-GAP-144.
	nsPending map[string]int

	// spawnInflight counts spawn goroutines launched by this pool whose full
	// cleanup — usage-pool lease release included — has not yet run.
	// QA-CHS-209: Wait() used to key on Running() alone, which reads 0 BOTH
	// before a spawn goroutine's first Acquire and after its Release, so a
	// caller (the daemon's drain, a test's post-Wait assertion) could be told
	// the pool was idle while a spawned tick's goroutine was still mid-flight
	// and its admission lease still active. On the clean-machine CI box the
	// goroutine ran so late that the test's teardown closed the DB under its
	// pending release ("sql: database is closed") and the lease was silently
	// retained. Guarded by mu, same discipline as running.
	spawnInflight int

	// owner is the Loop that owns this pool (SCHED-GAP-157): the spawn
	// goroutine consumes the Loop's pending nudge-source stamp through it.
	// Nil for a standalone pool (tests) — no stamp, no panic. Written once
	// by SetLoop before any spawn; read under mu.
	owner *Loop

	// usagePolicy is installed once during daemon startup. Nil preserves
	// historical behavior for embedded/test pools.
	usagePolicy *UsagePoolPolicy
}

// NewSlotPool creates a slot pool with at most maxConcurrent active ticks.
func NewSlotPool(maxConcurrent int, spawner *Spawner, lifecycle *LifecycleTracker) *SlotPool {
	p := &SlotPool{
		sem:       make(chan struct{}, maxConcurrent),
		maxSlots:  maxConcurrent,
		spawner:   spawner,
		lifecycle: lifecycle,
		freedCh:   make(chan struct{}, maxConcurrent),
		running:   make(map[string]int),
		reserved:  make(map[string]bool),
		nsPending: make(map[string]int),
	}
	return p
}

// defaultSlotPatience is the historical hardcoded slot-wait window: how long
// a spawn goroutine waits for a free slot before the project is dropped
// (ADV-R08/G3). The default keeps production cadence byte-identical — the
// drop itself is unchanged; only its observability and configurability are
// new. Dropping must ALWAYS exist (a full fleet cannot queue spawns
// unboundedly), so the patience can never be disabled, only shortened or
// lengthened by an operator via --slot-patience / SCHEDULER_SLOT_PATIENCE /
// scheduler.slot_patience.
const defaultSlotPatience = 5 * time.Minute

// SetPatience sets how long a spawn waits for a free slot before being
// dropped (ADV-R08/G3). A d <= 0 means "keep the default" (5m) — it does NOT
// mean "never drop": the drop is the pool's backstop against unbounded
// queueing and must always exist. Must be called before Run()/the first
// Spawn (the daemon wires it during startup, same contract as the other
// startup setters).
func (p *SlotPool) SetPatience(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d <= 0 {
		return // keep the default / current value
	}
	p.patience = d
}

// Patience returns the effective slot-wait patience (ADV-R08/G3): the value
// set by SetPatience, or defaultSlotPatience when unset. Used by tests and
// by the resolved-config verification.
func (p *SlotPool) Patience() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.patience <= 0 {
		return defaultSlotPatience
	}
	return p.patience
}

// SetEventLogger wires an optional EventLogger for the slot-drop event
// (ADV-R08/G3), mirroring Spawner.SetEventLogger. Nil (the default)
// disables emission — no event, no panic.
func (p *SlotPool) SetEventLogger(el *EventLogger) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = el
}

// loopOrNil returns the owning Loop's SCHED-GAP-157 nudge-source stamp holder
// (nil when the pool was built standalone — tests — in which case there is no
// stamp to consume).
func (p *SlotPool) loopOrNil() *Loop {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.owner
}

// SetLoop wires the owning Loop (SCHED-GAP-157) so the spawn goroutine can
// consume the caller's pending nudge-source stamp. Called once from NewLoop.
func (p *SlotPool) SetLoop(l *Loop) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.owner = l
}

// SetUsagePoolPolicy installs the opt-in durable pool admission policy.
func (p *SlotPool) SetUsagePoolPolicy(policy UsagePoolPolicy) {
	p.mu.Lock()
	defer p.mu.Unlock()
	copy := policy
	p.usagePolicy = &copy
}

// Available returns the number of free slots.
func (p *SlotPool) Available() int {
	return p.maxSlots - len(p.sem)
}

// Running returns the number of currently occupied slots.
func (p *SlotPool) Running() int {
	return len(p.sem)
}

// AdoptRunning claims one slot for a running tick that was persisted by a
// previous scheduler process. Adoption is deliberately a claim-only handoff:
// it does not start another gateway request. Returning true for an existing
// claim makes repeated startup reconciliation idempotent; false means the
// local pool is at capacity and the durable DB running-row dedup remains the
// safety backstop until a slot is available.
func (p *SlotPool) AdoptRunning(project string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running[project] > 0 || p.reserved[project] {
		return true
	}
	select {
	case p.sem <- struct{}{}:
		p.running[project]++
		return true
	default:
		return false
	}
}

// RunningSet returns the set of project names currently occupying slots —
// plus names RESERVED by an in-flight Spawn that has not acquired its slot
// yet (SCHED-GAP-103). Used by the packer and the evaluation-loop dedup to
// prevent duplicate spawns, so it must be the conservative view: a project
// waiting on a slot is still "already scheduled" and must not be re-fired.
func (p *SlotPool) RunningSet() map[string]bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	set := make(map[string]bool, len(p.running)+len(p.reserved))
	for name := range p.running {
		set[name] = true
	}
	for name := range p.reserved {
		set[name] = true
	}
	return set
}

// tryReserve atomically checks-and-sets a project name as reserved for
// spawning. Returns true if the project was NOT already running or reserved
// (caller should proceed to spawn). Returns false if the project already
// holds a slot or has been reserved by an in-flight Spawn call — the caller
// must skip (SCHED-GAP-103: the TOCTOU window between Spawn() returning
// and the goroutine calling Acquire() allowed a second eval cycle to
// double-spawn the same project).
func (p *SlotPool) tryReserve(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running[name] > 0 || p.reserved[name] {
		return false
	}
	p.reserved[name] = true
	return true
}

// clearReserve removes a reservation. Called by the spawn goroutine on EVERY
// exit path (slot timeout, enqueue failure, spawn failure, normal
// completion) via a deferred call, so a reservation can never outlive the
// attempt that made it. Deferred panics still run defers, so a panic inside
// the goroutine does not leak the reservation either.
func (p *SlotPool) clearReserve(name string) {
	p.mu.Lock()
	delete(p.reserved, name)
	p.mu.Unlock()
}

// spawnInflightAdd adjusts the in-flight spawn goroutine count (QA-CHS-209).
// The count is taken synchronously in spawn() before the goroutine is launched
// and released only after the goroutine's cleanup (usage-pool lease release
// included) has run, so Wait() can join on it.
func (p *SlotPool) spawnInflightAdd(delta int) {
	p.mu.Lock()
	p.spawnInflight += delta
	p.mu.Unlock()
}

// spawnInflightCount reports spawn goroutines launched but not yet fully
// settled (cleanup included). Guarded by mu.
func (p *SlotPool) spawnInflightCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.spawnInflight
}

// Acquire blocks until a slot is free, then marks it occupied with the
// given project name. Returns false if context is cancelled.
func (p *SlotPool) Acquire(ctx context.Context, name string) bool {
	select {
	case p.sem <- struct{}{}:
		p.mu.Lock()
		p.running[name]++
		p.mu.Unlock()
		return true
	case <-ctx.Done():
		return false
	}
}

// Release frees one slot held by the named project and signals SlotFreed.
// SCHED-GAP-021: release is project-scoped — a completing tick removes ONLY
// its own marker. Releasing a name that holds no slot is a no-op: it must
// never free another project's marker (the old FIFO release popped the oldest
// acquisition, evicting still-running projects from RunningSet and letting
// EVAL spawn duplicate concurrent ticks — ring-runner 2026-08-09).
func (p *SlotPool) Release(name string) {
	p.mu.Lock()
	if p.running[name] == 0 {
		p.mu.Unlock()
		return
	}
	p.running[name]--
	if p.running[name] == 0 {
		delete(p.running, name)
	}
	// The refcount said a slot was held, so a token is waiting in the
	// semaphore — except when ReleaseAll already drained it (its drain and
	// a racing Acquire's push+refcount are not atomic). Both cases leave
	// the count consistent, so a non-blocking receive is exact.
	select {
	case <-p.sem:
	default:
	}
	p.mu.Unlock()
	select {
	case p.freedCh <- struct{}{}:
	default:
	}
}

// releaseReaped drains the in-process claims (slot refcount and the
// SCHED-GAP-103 reservation) for projects whose tick rows a reaper has just
// flipped terminal. SCHED-GAP-186 (2026-09-19, hermes-dagger): the zombie
// reapers and CleanupStale UPDATE ticks.status='timeout' directly, without
// passing through the spawn goroutine that owns the claims, so a tick whose
// session died left running[name]/reserved[name] set forever — RunningSet()
// kept reporting the project as "already running" and the evaluation loop's
// DEDUP skipped it until the next daemon restart. Release alone is not
// enough: the reservation is part of the dedup view (RunningSet = running ∪
// reserved), so both are cleared here. Safe against a still-live owner: a
// later Release from the goroutine finds the refcount at zero and no-ops,
// exactly like a Release for a name that holds no slot.
func (p *SlotPool) releaseReaped(names []string) {
	if p.spawner != nil && p.spawner.db != nil {
		if err := database.ReleaseTerminalUsagePoolLeases(context.Background(), p.spawner.db, names); err != nil {
			log.Printf("usage-pool: release reaped leases: %v", err)
		}
	}
	for _, name := range names {
		p.mu.Lock()
		_, hadReservation := p.reserved[name]
		delete(p.reserved, name)
		heldSlot := p.running[name] > 0
		p.mu.Unlock()
		if heldSlot {
			// Release decrements the refcount, drains the matching
			// semaphore token and signals SlotFreed.
			p.Release(name)
		} else if hadReservation {
			// No token to drain, but wake the eval debounce so the
			// freshly un-wedged project is reconsidered promptly.
			select {
			case p.freedCh <- struct{}{}:
			default:
			}
		}
	}
}

// ReleaseAll drains all currently-held slots and signals SlotFreed
// for each one released. Safe to call when no slots are held.
func (p *SlotPool) ReleaseAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		select {
		case <-p.sem:
			select {
			case p.freedCh <- struct{}{}:
			default:
			}
		default:
			p.running = make(map[string]int)
			// SCHED-GAP-103: reservations belong to the in-flight spawn
			// attempts that ReleaseAll is abandoning (gateway dead → every
			// spawn from this cycle is void). Clearing them keeps the next
			// eval cycle from being blocked by phantom reservations.
			p.reserved = make(map[string]bool)
			return
		}
	}
}

// Spawn fires a project tick in a new goroutine. The goroutine acquires a
// slot from the pool, spawns via the gateway, and releases the slot on
// completion or timeout. Delivery and auto-slowdown are integrated.
// Spawn returns immediately — it is fire-and-forget.
//
// DOGFOOD-015: the tick id is generated HERE via database.NextTickID (the
// canonical UTC generator) instead of formatting the caller's local-time
// `now` — the old `now.Format("2006-01-02-15-04-05")` stamped rows with
// LOCAL time while the API spawn handler predicted UTC ids, so a returned
// tick_id could never resolve via GET /ticks/{id} on a non-UTC host.
// The generated id is returned so callers can correlate the row.
func (p *SlotPool) Spawn(proj PackedProject, now time.Time, noDeliver bool, db *sql.DB) string {
	tickID := database.NextTickID(clock.WithClock(context.Background(), p.clock()), proj.Name)
	p.spawn(proj, tickID, now, noDeliver, db, false)
	return tickID
}

// SpawnEnqueued fires a project tick whose row was ALREADY enqueued (by the
// caller, e.g. Loop.SpawnNow for the API spawn endpoint) into the slot pool.
// The goroutine acquires a slot, transitions the row to running, spawns via
// the gateway, and releases the slot on completion or timeout. The tick id
// must match the enqueued row — the caller generated it with
// database.NextTickID. Returns immediately — fire-and-forget.
func (p *SlotPool) SpawnEnqueued(proj PackedProject, tickID string, now time.Time, noDeliver bool, db *sql.DB) {
	p.spawn(proj, tickID, now, noDeliver, db, true)
}

// spawn is the shared goroutine body for Spawn and SpawnEnqueued. When
// enqueued is true the row already exists (status queued) and the goroutine
// only transitions it to running; otherwise it enqueues first.
//
// SCHED-GAP-171: the load-average gate (SCHED-GAP-125) is NOT consulted here
// any more. It used to sit at the top of this function and `return` — which
// for every caller that enqueues first (Loop.SpawnNow, resumeOrphans) left the
// already-created row stranded in status='queued', and nothing in this process
// dispatches an EXISTING row: the packer re-picks a project (and can strand
// another row), SpawnNow answers ErrProjectRunning, and the orphan scan treats
// the stranded row as in-flight — so the work was neither running nor
// eligible. Measured 2026-09-18: 5 rows queued >1h while the load was 14-20.
//
// The gate now lives with the CALLER, BEFORE any row exists:
//   - Loop.evaluate (tick_process.go) — pre-enqueue check per packed project;
//   - Loop.SpawnNow (loop.go) — after the enqueue that makes the returned id
//     resolvable, so the API contract holds: the row stays `queued` and the
//     deferral is reported as a `load_gate_deferred` event carrying the id;
//   - resumeOrphans (session_resume.go) — before the nudge is spent.
//
// All three pre-check, so no entry point into this pool can create work the
// gate would refuse. This stays defer-not-drop: the project keeps its
// selection, no cooldown is consumed, no failure is recorded, and no slot is
// taken. The predicate itself (load_gate.go) and the `load_gate='off'`
// namespace opt-out are unchanged and remain callable from anywhere.
//
// SCHED-GAP-1666 — the SAME shape, applied to the per-lane EFFECTIVE
// COOLDOWN. This function still does not consult it (a deferral here would
// strand an already-enqueued row exactly as SCHED-GAP-171's load gate did),
// so the one shared predicate lives with the callers instead:
//
//	effectiveCooldownGate(CooldownGateRequest{...}, now)  // schedgap1666.go
//
// Callers: the packer's gates (packer.go via effectiveCooldownDur,
// packer_select.go ×2, multipool_packer.go), loop.go's countEligibleProjects
// mirror, Loop.SpawnNow (the manual/operator bypass, (e)),
// Loop.resumeOrphans (the in-flight continuity bypass, (c)) and the
// board-wake entry (boardWakeCooldownGate; the tasks-parked-flip bypass,
// (b)). A caller that had no cooldown re-derivation before — the nudge
// paths, measured at 123 of 402 dogfood/perf/docs/readme ticks in 7 days —
// now reaches the identical decision the packer does, and
// TestSCHEDGAP1666_GateConsultsAllEntryPoints fails the moment a new entry
// point is added without it. See schedgap1666.go for the full contract.
func (p *SlotPool) spawn(proj PackedProject, tickID string, now time.Time, noDeliver bool, db *sql.DB, enqueued bool) {
	// SCHED-GAP-103: atomically check-and-reserve BEFORE launching the
	// goroutine. Spawn is fire-and-forget: the caller launches the goroutine
	// and returns, but the goroutine only becomes visible to RunningSet when
	// its Acquire() call lands. A second evaluation cycle in that window
	// (slot-freed debounce or ForceEvaluate) saw the project as idle and
	// fired a second Spawn for it — two concurrent ticks on one project,
	// bypassing cooldown (asce-qa: 55s gap against a 43200s cooldown;
	// crier-sync: 2s gap). Reserve here so the project is deduped from the
	// instant the caller decides to spawn it.
	if !p.tryReserve(proj.Name) {
		log.Printf("DEDUP: skipping %s (tick %s) — already running or reserved", proj.Name, tickID)
		// SCHED-GAP-131: a duplicate spawn was suppressed — record the dedupe
		// feature use so the dead-feature surface counts real suppressions.
		database.RecordFeatureUse(database.FeatureDedupeSuppress)
		return
	}

	// QA-CHS-209: count this spawn goroutine as in-flight BEFORE it is
	// launched, and clear the count only when its cleanup (deferred first in
	// the goroutine, so it runs last) has released the usage-pool lease and
	// the slot. Wait() joins on this count, so a drain or a test's post-Wait
	// assertion can never observe an idle pool while a spawned tick's
	// goroutine is still between launch and full cleanup.
	p.spawnInflightAdd(1)
	go func() {
		// Runs LAST (deferred first ⇒ returned last): the spawn is only
		// "settled" — and Wait() only free to return — once the repair
		// re-dispatch decision, the dedup reservation, the usage-pool lease
		// release and the slot refcount have all been resolved.
		defer p.spawnInflightAdd(-1)
		// SCHED-GAP-16936 piece 3: a repair re-dispatch decided at the failure
		// completion below must fire only AFTER this goroutine has released
		// BOTH its slot refcount and its dedup reservation — otherwise the
		// pool's own tryReserve sees this tick still holding the lane and
		// drops the repair as a duplicate ("DEDUP: skipping … already running
		// or reserved"). Deferred FIRST ⇒ returned LAST (defers run LIFO), so
		// it runs after p.clearReserve and after the p.Release defer below.
		var repair *repairRequest
		defer func() {
			if repair == nil {
				return
			}
			log.Printf("REPAIR: %s re-dispatching tick after failed tick for repair attempt %d/%d (SCHED-GAP-16936)",
				repair.proj.Name, repair.attempt, MaxRepairRedispatch)
			p.Spawn(repair.proj, p.clock().Now(), repair.noDeliver, db)
		}()
		// Clear the reservation on EVERY exit path. Deferred at goroutine
		// entry so it survives panics too; LIFO ordering means the
		// p.Release below runs FIRST on normal completion (dropping the
		// running refcount, which is what keeps RunningSet honest for a
		// completed tick) and the reservation is dropped last. On an early
		// exit before Acquire succeeds, Release is a no-op (running[name]
		// == 0) and clearReserve alone frees the claim.
		defer p.clearReserve(proj.Name)
		localSlotAcquired := false
		usageLeaseID := ""
		defer func() {
			// QA-CHS-209: release the usage-pool lease BEFORE dropping the
			// slot refcount. p.Release is what lets Wait()/SlotFreed()
			// observers proceed, so a lease release sequenced after it raced
			// them: the CI arm ran this release after the caller's post-Wait
			// assertion and the test teardown had already closed the DB — it
			// failed with "sql: database is closed" and the lease was
			// silently retained in the pool. Releasing first makes "the slot
			// is free" imply "the admission lease is settled".
			releaseUsagePoolLeaseAfterSpawn(db, usageLeaseID, proj.Name)
			if localSlotAcquired {
				p.Release(proj.Name)
			}
		}()

		// SCHED-GAP-157: consume the caller's pending nudge-source stamp
		// (Loop.SetNudgeSource) FIRST — "startup" | "manual" | "board_wake",
		// "" for a packer tick — so the value applies to exactly this spawn
		// and can never leak into a later one. A standalone pool (tests)
		// has no owning loop — nothing to consume.
		var nudgeSource string
		if loop := p.loopOrNil(); loop != nil {
			nudgeSource = loop.clearNudgeSource()
			// SCHED-GAP-16928: the board-wake stamp is process-wide — one
			// fired wake stamps the loop and the NEXT spawn consumes it,
			// whatever lane it belongs to. The fired-target gate
			// (boardWakeAdmissionHook, SCHED-GAP-1666) judges only the lane
			// whose board changed, so a DIFFERENT cooldown-class lane
			// spawning in the same window inherits the stamp and runs ahead
			// of its own cooldown (measured: "resume:board_wake (EARLY)"
			// admissions with cooldown_remaining > 0 on -sync/-qa/-duckbrain
			// satellites). At the consumption point the ONE shared admission
			// predicate must sanction THIS lane: only the SCHED-GAP-1660
			// entries a board write is allowed — the tasks-mode waiver, or
			// the parked-empty flip — may ride the stamp. The spawn is
			// refused BEFORE the enqueue, so a refusal strands no row (the
			// enqueued callers — operator spawn, orphan resume — stamp their
			// own nudge source and gate themselves at their entry points;
			// this arm guards the packer-sourced spawns the stamp leaks
			// onto). Fail-open on unreadable lane facts, per the predicate's
			// own contract.
			if nudgeSource == NudgeSourceBoardWake && !enqueued {
				if dec, ok := boardWakeCooldownGate(loop, proj.Name); ok && dec.Defer {
					log.Printf("BOARD-WAKE: %s tick=%s — inherited board-wake stamp refused: shared cooldown gate (%s, remaining=%.0fs of %.0fs, mode=%s); spawn dropped (SCHED-GAP-16928)",
						proj.Name, tickID, dec.Reason, dec.RemainingS, dec.EffectiveS, dec.Mode)
					return
				}
			}
		}

		// SCHED-GAP-144: namespace-cap admission at the DECLARED admission
		// point (G7). The packer and the orphan re-nudge both gate on the
		// namespace cap; this is the backstop that makes the cap authoritative
		// for every other entry into the pool (API spawn endpoint, wave
		// resume, queue replay/continuation). Measured defect it closes: the
		// 2026-09-17 23:51 restart admitted 3 duckbrain-sync lanes against a
		// cap of 1 together with all 8 foremen, taking every global slot.
		// DEFER, not drop: the row stays queued and is retried — no cooldown
		// is consumed and the lane records no failure for a busy fleet.
		nsID := proj.NamespaceID
		nsClaimed := false
		releaseNsClaim := func() {
			if nsClaimed {
				p.releaseNamespaceSlot(nsID)
				nsClaimed = false
			}
		}
		defer releaseNsClaim()
		if !namespaceCapGateDisabled() {
			if nsCap := namespaceCapDB(db, nsID); nsCap > 0 {
				nsStart := p.clock().Now()
				nsCtx, nsCancel := context.WithTimeout(context.Background(), defaultNamespaceSlotPatience)
				ok := p.waitNamespaceSlot(nsCtx, nsID, db)
				nsCancel()
				if !ok {
					p.logNamespaceDeferral(proj, tickID, nsCap, namespaceRunningDB(db, nsID), p.clock().Since(nsStart))
					return
				}
				nsClaimed = true
			}
		}

		var target DispatchTarget
		remoteLane := false
		p.mu.Lock()
		usagePolicy := p.usagePolicy
		p.mu.Unlock()
		if usagePolicy != nil && usagePolicy.Enabled {
			// Make tick ownership durable before taking a cross-resource lease.
			// A crash after ReserveAll can then be recovered against this queued
			// row instead of leaving a reservation with no tick identity.
			if !usagePolicy.ObserveOnly && !enqueued {
				if err := p.lifecycle.Enqueue(proj.Name, tickID); err != nil {
					log.Printf("SPAWN: enqueue %s before usage-pool admission: %v", proj.Name, err)
					return
				}
				enqueued = true
			}
			var targetErr error
			target, remoteLane, targetErr = resolveSpawnTarget(proj)
			if targetErr != nil {
				if !proj.hasDispatchAgentOverride() {
					p.emitUsagePoolRefusal(proj, tickID, "usage_pool_invalid", targetErr, target)
					if !usagePolicy.ObserveOnly {
						return
					}
					target, remoteLane = DispatchTarget{}, false
				} else {
					// SCHED-GAP-1665: the operator named an agent for THIS
					// tick, so a broken target FILE must not cancel the
					// override — the references fall back to the lane's
					// workdir and the parse error is surfaced loudly.
					log.Printf("DISPATCH: %s tick=%s targeted agent %s — dispatch targets unreadable (%v), references fall back to the lane workdir",
						proj.Name, tickID, target.Agent, targetErr)
				}
			}
			var reserveErr error
			usageLease, reserveErr := p.reserveUsagePools(context.Background(), db, proj.Name, tickID, target, remoteLane)
			if reserveErr != nil {
				reason := "usage_pool_authority_unavailable"
				if isUsagePoolMisconfiguration(reserveErr) {
					reason = "usage_pool_missing"
				}
				p.emitUsagePoolRefusal(proj, tickID, reason, reserveErr, target)
				if !usagePolicy.ObserveOnly {
					return
				}
			}
			if !usagePolicy.ObserveOnly {
				if !usageLease {
					return
				}
				usageLeaseID = tickID
			}
		}

		// Wait for a free slot. The patience is configurable
		// (ADV-R08/G3); the default keeps the historical 5-minute
		// window byte-identical.
		waitStart := p.clock().Now()
		patience := p.Patience()
		ctx, cancel := context.WithTimeout(context.Background(), patience)
		defer cancel()
		localSlotRequired := !remoteLane || usagePolicy == nil || !usagePolicy.Enabled || usagePolicy.ObserveOnly
		if localSlotRequired && !p.Acquire(ctx, proj.Name) {
			waited := p.clock().Since(waitStart)
			log.Printf("SLOT: timeout waiting for free slot — dropping %s", proj.Name)
			// ADV-R08/G3: the drop was previously invisible to the
			// events API — whether it had ever fired was unknowable.
			// MEDIUM, matching the eval-stall demotion precedent
			// (SCHED-GAP-061): a drop means work the evaluator
			// selected never ran — visible, but not an alarm. Nil
			// logger = no event, no panic.
			p.mu.Lock()
			events := p.events
			p.mu.Unlock()
			if events != nil {
				events.Emit(context.Background(), SeverityMedium, "slot_pool",
					"slot wait expired — dropped "+proj.Name,
					map[string]any{
						"project":          proj.Name,
						"tick_id":          tickID,
						"waited_seconds":   waited.Seconds(),
						"patience_seconds": patience.Seconds(),
						"max_slots":        p.maxSlots,
						"running":          p.Running(),
					})
			}
			return
		}
		localSlotAcquired = localSlotRequired

		if localSlotRequired {
			log.Printf("SLOT: acquired for %s (%d/%d running)", proj.Name, p.Running(), p.maxSlots)
		}

		// SCHED-GAP-157: the slot wait and the admission decision are
		// stamped onto the tick row the moment the slot is acquired —
		// the admit → start boundary. slot_wait_ms is the measured wait
		// (0 = never waited); admit_reason is "ok" for every spawn that
		// reached the pool, and "resume:<orphan_reason>" for a
		// continuation re-spawn (the orphan-resume decision that let the
		// tick back in); nudge_source is the caller's non-packer entry
		// point stamp ("" for packer ticks). Best-effort observability —
		// a failed stamp is logged by the writer and never blocks the
		// spawn. A nil db (standalone-pool tests) records nothing.
		//
		// SCHED-GAP-1597: the stamp ALSO persists the packer's selection
		// facts — proj.Urgency (the computed urgency at selection time)
		// and proj.Weight (the effective weight the packer allocated).
		// 0/0 is the honest value for a tick no packer selected (manual,
		// resume) — the same honest-empty convention nudge_source uses.
		// The stamp MUST run only after the tick row exists: it is an
		// UPDATE, and the pre-1597 ordering (stamp before the Enqueue)
		// made it match 0 rows on the packer path — 7 days of
		// production rows carried the column defaults because of it.
		// The enqueue itself runs for EVERY spawn (db or no db): it is
		// lifecycle state, not observability.
		if !enqueued {
			if err := p.lifecycle.Enqueue(proj.Name, tickID); err != nil {
				log.Printf("SPAWN: enqueue %s: %v", proj.Name, err)
				return
			}
		}
		if db != nil {
			// SCHED-GAP-1660: admit_reason is non-empty on EVERY tick row
			// (requirement (d) — 96 of 402 rows in the 7-day sample were
			// blank). Three families:
			//   ok                 — a packer tick.
			//   resume:<source>    — a non-packer entry (startup resume scan,
			//                        operator manual spawn, ordinary
			//                        board-wake nudge).
			//   flip:board_empty   — a board wake flipped a PARKED-EMPTY
			//                        tasks-admission lane back to admission
			//                        (the ruling's one allowed effect).
			//
			// SCHED-GAP-1660 deliverable (a): the flip label is SCOPED by
			// consuming the lane's park mark, not by the nudge source. The
			// board-wake stamp is process-wide — one fired wake stamps it
			// and whichever lane spawns next consumes it — so keying the
			// flip off nudgeSource alone labelled every wake-driven
			// admission on the fleet (including lanes whose board was never
			// empty) as a park-flip, which made the flip unmeasurable. The
			// mark is present only for a lane that was deferred on an empty
			// board since its last admission, so it is exactly the lane the
			// ruling allows a board write to flip.
			//
			// The mark is consumed on EVERY spawn, the packer path
			// included: an admission that ends a park is the only admission
			// entitled to carry the mark, and consuming it here is what
			// stops a stale mark from labelling a later wake as a flip.
			wasParkedEmpty := consumeParkedEmpty(proj.Name)
			admitReason := AdmissionReasonOK
			switch {
			case nudgeSource == NudgeSourceBoardWake && wasParkedEmpty:
				admitReason = AdmissionReasonFlipBoardEmpty
			case nudgeSource != "":
				admitReason = "resume:" + nudgeSource
			}
			// SCHED-GAP-1695 req 3 (STAMP): how early did this tick run? 'ok'
			// means "on schedule", so an admission AHEAD of the lane's
			// cooldown must name its own reason — the invariant (no row with
			// cooldown_remaining_s > 0 AND admit_reason='ok') then holds by
			// construction, not by luck. The wake/manual families above carry
			// their precise names already; this catches the residual.
			tier := proj.loadAdmission.tier
			if tier == "" {
				tier = "normal"
			}
			cdRemainingS := admissionCooldownRemainingS(db, proj.Name, p.clock().Now())
			if cdRemainingS > 0 && admitReason == AdmissionReasonOK {
				admitReason = AdmissionReasonEarly
			}
			stampTickAdmission(db, tickID, p.clock().Since(waitStart), admitReason, nudgeSource, proj.Urgency, proj.Weight, cdRemainingS)
			// SCHED-GAP-1695 req 4: the human ADMIT line names WHY this tick
			// was let in, so an operator reading the log never has to guess
			// whether a tick ran on schedule or ahead of its cooldown.
			if cdRemainingS > 0 {
				log.Printf("ADMIT: %s tick=%s reason=%s nudge=%s spawn_tier=%s cooldown_remaining=%.0fs (EARLY)",
					proj.Name, tickID, admitReason, nudgeSource, tier, cdRemainingS)
			} else {
				log.Printf("ADMIT: %s tick=%s reason=%s nudge=%s spawn_tier=%s",
					proj.Name, tickID, admitReason, nudgeSource, tier)
			}
			if tier == "batch" && p.events != nil {
				p.events.Emit(context.Background(), SeverityInfo, "load_gate", "batch admission for "+proj.Name, map[string]any{
					"tick_id": tickID, "project": proj.Name, "spawn_tier": tier,
				})
			}
			// SCHED-GAP-17022: the per-tick board-row selection receipt —
			// the workable ids a fresh admission was selected against, or
			// the aborted tick's ids carried forward by an operator-restart
			// resume (no re-discovery). Best-effort, row exists (enqueued
			// above). The abort path reads this back as the tick's persisted
			// selection; the resume prompt re-selects exactly those ids.
			persistTickSelectionReceipt(db, proj, tickID)
		}

		// Start.
		if err := p.lifecycle.StartRunning(tickID); err != nil {
			log.Printf("SPAWN: start %s: %v", proj.Name, err)
			return
		}
		// SCHED-GAP-144: the row is `running` now, so the DB carries this
		// tick's namespace occupancy — release the in-process claim to keep
		// the cap exact (a held claim plus a running row would double-count).
		releaseNsClaim()
		// SCHED-GAP-107: flag the tick as a bump tick when the project has
		// an active bump — the flag both marks it for yield analysis and
		// makes its completion consume one bump tick.
		markBumpTick(db, proj.Name, tickID)

		// SCHED-GAP-1653: no-dispatch decisions made at THIS spawn site.
		// The Spawn-error branch (a refused spawn — auth rejection, max
		// concurrency, nil gateway with exec fallback disabled) is the
		// canonical "harness refused" unavailable stand-down; the
		// wave-success branch is the one place a tick KNOWS workers were
		// dispatched. Both ride the TickOutcome the existing
		// lifecycle.Complete path persists.
		// SCHED-GAP-1710: a lane that DECLARES an execution target
		// (dispatch-targets.jsonl) hands its work to that NAMED AGENT over the
		// Crier bus instead of running it on the shared gateway. The branch is
		// additive: no target declared — the fleet default, and every lane
		// today — takes the identical local path below.
		//
		// A broken target FILE is logged loudly and the lane runs locally as
		// before: a config typo in one line must not silently re-point a lane,
		// but it also must not halt every other lane on the box while it is
		// being fixed. The log line names the lane and the problem.
		if usagePolicy == nil || !usagePolicy.Enabled {
			var terr error
			target, remoteLane, terr = resolveSpawnTarget(proj)
			if terr != nil {
				log.Printf("DISPATCH: %s tick=%s dispatch targets unreadable (%v) — running locally as before", proj.Name, tickID, terr)
				// SCHED-GAP-1665: a per-tick agent override is an explicit
				// dispatch decision, so a broken target file must not demote
				// it to a local spawn — it stays remote, with fallback
				// references, exactly as in the usage-pool branch above.
				if !proj.hasDispatchAgentOverride() {
					remoteLane = false
				}
			}
		}
		// S13: PRE hook list. Runs after the slot is claimed and before the
		// model is resolved, so a vetoed tick costs one receipt and nothing
		// else. A nil plan (hooks off / nothing declared) is the old path.
		hookPlan, haveHooks := p.hookPlan(proj)
		if haveHooks {
			if herr := p.runPreHooks(proj, tickID, now, hookPlan); herr != nil {
				hookID := "unknown"
				var hf *lanehook.ErrHookFailed
				if errors.As(herr, &hf) {
					hookID = hf.HookID
				}
				log.Printf("HOOK: %s tick=%s vetoed by %s: %v", proj.Name, tickID, hookID, herr)
				_ = p.lifecycle.Complete(TickOutcome{
					TickID:             tickID,
					Project:            proj.Name,
					Started:            now,
					Finished:           p.clock().Now(),
					Status:             TickFailed,
					ExitCode:           -1,
					Error:              "hook_failed:" + hookID + " — " + herr.Error(),
					DispatchDispatched: false,
					DispatchReason:     database.DispatchReasonUnavailable,
				})
				// POST still runs: a lease taken in PRE must be released.
				p.runPostHooks(proj, tickID, hookPlan)
				return
			}
		}

		var st *SpawnedTick
		var err error
		if remoteLane {
			switch target.Executor {
			case "bunker":
				st, err = p.dispatchBunker(context.Background(), proj, tickID, target, db)
			case "", "crier":
				st, err = p.dispatchRemote(context.Background(), proj, tickID, target, db)
			default:
				err = errors.New("unsupported dispatch executor")
			}
			if err != nil {
				// LOUD, and deliberately WITHOUT a fallback to the gateway:
				// a dispatch is what the scheduler decided to schedule, so a
				// refused hand-out must be visible, not silently re-pointed
				// (dispatch-spec.md §2). The tick fails below via the ordinary
				// completion path; the reason is the named dispatch error.
				if events := p.events; events != nil {
					events.Emit(context.Background(), SeverityHigh, "dispatch",
						"remote dispatch refused — tick failed with NO local fallback", map[string]any{
							"project": proj.Name,
							"tick_id": tickID,
							"agent":   target.Agent,
							"error":   err.Error(),
						})
				}
			}
		} else {
			st, err = p.spawner.Spawn(proj, tickID)
		}
		if err != nil {
			// This branch is the PROJECT-SIDE / terminal-error completion
			// path (auth rejection, max-concurrency, a nil gateway with exec
			// fallback disabled, …). It is deliberately NOT a deferral path:
			// SCHED-GAP-203's transient gateway blips never reach it, because
			// Spawn returns a *SpawnedTick* (not an error) for them and the
			// tick's Wait() yields TickDeferred — see
			// Spawner.transientGatewayDeferral. `deferred` status rows are
			// therefore always written via the outcome path below, the same
			// one a completed tick uses.
			log.Printf("SPAWN: %s failed: %v", proj.Name, err)
			// INT-CI-188: release the usage-pool lease BEFORE the tick row
			// is made terminal. The lease release used to live only in this
			// goroutine's defer, which runs after lifecycle.Complete has
			// written status=failed — so any reader that observes the
			// terminal row could still see the lease 'active' for a
			// microsecond-long window (the flaky
			// TestUsagePoolLeaseReleasedAfterRemoteDispatchRefusal race).
			// Releasing ahead of the terminal write makes the invariant
			// "a terminal tick row never retains its usage-pool lease"
			// hold by construction; the deferred release below becomes a
			// no-op (cleared ID) and stays as the panic/exit-path backstop.
			releaseUsagePoolLeaseAfterSpawn(db, usageLeaseID, proj.Name)
			usageLeaseID = ""
			// Finished MUST be set: lifecycle.Complete persists it as
			// completed_at, and the packer's cooldown/backoff/starvation logic
			// keys off that timestamp. Leaving it zero ("0001-01-01") froze the
			// last-attempt clock and let spawn failures storm (S-GAP-001).
			repair = p.completeTick(proj, TickOutcome{
				TickID:   tickID,
				Project:  proj.Name,
				Started:  now,
				Finished: p.clock().Now(),
				Status:   TickFailed,
				// SCHED-GAP-1597: -1 → exit_code NULL. The spawn never
				// produced a process, so there is no exit status; writing
				// the struct-default 0 here would be a fabricated
				// "exited cleanly".
				ExitCode: -1,
				Error:    err.Error(),
				// SCHED-GAP-1653: the executor refused before any foreman
				// ran — the unavailable branch of the closed vocabulary
				// (auth/concurrency/nil-gateway are all executor-side
				// refusals, not the lane declining work and not a
				// harness-side transport blip, which defers instead).
				DispatchDispatched: false,
				DispatchReason:     database.DispatchReasonUnavailable,
			}, noDeliver)
			return
		}

		// Wait for completion or timeout.
		outcome := st.Wait()
		// SCHED-GAP-1653: Spawn() succeeded, so the foreman session RAN —
		// a serial tick dispatched its one session (worker_count stays 0:
		// sessions = 1 + worker_count), a wave tick dispatched workers on
		// top (the manifest ingest below attributes the per-worker rows).
		// This flag is the tick-level "yes" that makes dispatch fields
		// readable on every tick that actually ran a foreman.
		outcome.DispatchDispatched = true
		// INT-CI-188: same ordering as the refusal path above — drop the
		// usage-pool lease BEFORE lifecycle.Complete writes the terminal
		// status, so completion-observation readers never catch the lease
		// 'active' behind a terminal row. The deferred release below stays
		// as the backstop for exits that never reach this point.
		releaseUsagePoolLeaseAfterSpawn(db, usageLeaseID, proj.Name)
		usageLeaseID = ""
		// SCHED-GAP-16936 pieces 2+3: the repair-aware finalization probes the
		// worktree (dry or failed) and books a capped repair re-dispatch when
		// the failure left runnable content. The launch itself is deferred to
		// the top of this goroutine so it fires after this tick releases the
		// lane.
		repair = p.completeTick(proj, outcome, noDeliver)

		// S13: POST hook list, after the tick row is durable. A POST failure
		// raises events and can stop the remaining chain, but never changes
		// the outcome that was just written.
		if haveHooks {
			p.runPostHooks(proj, tickID, hookPlan)
		}

		// SCHED-GAP-17090: the commit-discipline resume composes HERE — after
		// the finalization (row + recovery verdict durable) and the POST hook
		// path, the same composition point S13 uses. A COMPLETED DRY tick
		// whose worktree holds uncommitted CONTENT gets one bounded,
		// ledger-recorded nudge for the same lane that resumes the session
		// with a commit-or-hand-off prompt. Fail-closed by construction: the
		// normal dry handling already ran above, so this call can only add a
		// nudge or walk away — it can never loop or change the outcome.
		p.maybeScheduleCommitDisciplineResume(proj, outcome, noDeliver, db)

		// SCHED-GAP-17092: the noop-retry composes HERE — the same S13 POST
		// composition point, after the finalization and after the 17090 hook
		// (row + recovery verdict durable). A COMPLETED DRY tick whose
		// persisted verdict is no_changes (the auger class: the model ran,
		// did nothing, clean tree) whose lane board still holds >= 2 ready
		// independent rows (the ONE shared scanner boardWorkableRows) gets
		// ONE bounded, ledger-recorded (v98) re-dispatch of the next ready
		// row within the same tick budget. Fail-closed by construction: the
		// normal dry handling already ran above, so this call can only add a
		// dispatch or walk away — never loop, never chain (cap 1 per
		// finalize, a retry tick never re-arms), never change the outcome.
		p.maybeScheduleNoopRetry(proj, outcome, noDeliver, db)

		// SCHED-GAP-110: ingest the foreman's wave manifest (S12 §9.3) now
		// that the tick row is terminal — ticks.worker_count + tick_workers
		// rows in one transaction. Runs for completed AND timed-out ticks
		// (the same gate resolveRealTickCost uses inside Wait): a timed-out
		// wave still spent its workers, and attribution rows are what the
		// reaper later marks abandoned. Best-effort by contract: a manifest
		// problem costs at most one WARN event and can never change the
		// tick's status, outcome, cost, or anything after this point — the
		// outcome was already persisted above.
		//
		// SCHED-GAP-203: TickDeferred is NOT added here. A deferred tick never
		// spawned a foreman session, so there is no manifest to ingest —
		// widening this set would send the ingester hunting a file the tick
		// never wrote. (The slot itself is released by the deferred
		// p.Release at the top of this goroutine, exactly like a completed or
		// failed tick: the release is not status-gated.)
		if db != nil && proj.Workdir != "" &&
			(outcome.Status == TickCompleted || outcome.Status == TickTimeout) {
			n, err := ingestWaveManifest(context.Background(), db, proj.Workdir, outcome.Project, outcome.TickID)
			if err != nil {
				// Infrastructure fault only (tx begin/commit); parse
				// problems were already surfaced as WARN events inside.
				log.Printf("WARN [wave]: manifest ingest %s: %v", outcome.TickID, err)
			} else if n > 0 {
				log.Printf("WAVE: %s tick=%s ingested %d worker rows", outcome.Project, outcome.TickID, n)
			}
			// SCHED-GAP-115 (S12 §11): per-worker cost attribution on the
			// same completion hook as ingest. Runs only when ingest left
			// worker rows (a serial tick is a no-op — its cost path stays
			// byte-identical to pre-115). W4: tick_workers.cost_usd is
			// attribution only; ticks.cost_usd gains JUST the worktree-side
			// GitReins judge cost — new money invisible to
			// resolveRealTickCost, never the manifest's model-cost figures.
			// Same fail-safe contract as ingest: a fault here is logged and
			// can never fail the completion path.
			if _, err := attributeTickWorkers(context.Background(), db, outcome.TickID, outcome.Started, outcome.Finished); err != nil {
				log.Printf("WARN [wave]: cost attribution %s: %v", outcome.TickID, err)
			}
		}

		// Deliver output (suppressed in test-verify mode).
		// SCHED-GAP-1651: sync-family deliveries append the per-tick
		// cost/keys footer so cost-per-key is visible on the delivered
		// message. Non-sync deliveries are byte-identical to pre-1651.
		if !noDeliver {
			body := st.Output
			if line := syncTickCostFooter(outcome); line != "" {
				body.WriteString("\n\n" + line)
			}
			deliverOutputWithMode(clock.Real(), outcome.Project, outcome.TickID, st.Deliver, st.Trigger, &body, st.DeliverMode)
		}

		// Auto-slowdown: if tick signals IDLE, gently slow down.
		// Adaptive cooldown (opt-in per project) takes precedence when
		// enabled — it accounts for the tick outcome itself (commits + board
		// row growth) instead of parsing the VERDICT line, and escalates
		// well past autoSlowdown's 1h operator-set guard, so the two must
		// never both run on the same tick.
		// SCHED-GAP-107: bump accounting runs FIRST. When it performs the
		// Phase A revert, the adaptiveCooldown call below doubles as the
		// Phase B re-evaluation against the restored baseline.
		if db != nil {
			bumpTickCompleted(db, outcome.Project, proj.Workdir, outcome, p.clock())
			if !adaptiveCooldown(db, outcome.Project, proj.Workdir, outcome) {
				autoSlowdown(db, outcome.Project, &st.Output)
			}
			// SCHED-GAP-177: non-code family output accounting for this
			// completed tick (qa/pm/sync/dogfood lanes). Reads the commit
			// anatomy adaptiveCooldown just stamped; coding lanes no-op.
			recordLaneFamilyOutput(db, outcome.Project, outcome.TickID)
		}

		// Timeout notification: log and alert, but do NOT back off.
		// The project is still eligible after its normal cooldown.
		if outcome.Status == TickTimeout {
			log.Printf("TIMEOUT: %s tick=%s duration=%v — project stays active, normal cooldown applies",
				outcome.Project, outcome.TickID, outcome.Duration)
			// Deliver timeout alert to chat so it's visible.
			if !noDeliver && st.Deliver != "" {
				deliverAlert(st.Deliver, outcome.Project, outcome.TickID, "timeout after "+outcome.Duration.String())
			}
		}

		// SCHED-GAP-16970: print only after lifecycle finalization and all
		// Telegram delivery attempts, so this local sidecar cannot change
		// the tick result or delay its report/link send.
		if !noDeliver {
			printTickReceipt(outcome.TickID)
		}
	}()
}

func releaseUsagePoolLeaseAfterSpawn(db *sql.DB, leaseID, lane string) {
	if leaseID == "" || db == nil {
		return
	}
	if err := database.ReleaseUsagePoolLease(context.Background(), db, leaseID); err != nil {
		log.Printf("USAGE_POOL: release lease=%s lane=%s failed: %v", leaseID, lane, err)
	}
}

// SlotFreed returns a channel that receives when any slot is released.
// The channel is backed by a single goroutine (created in NewSlotPool) —
// no leaks. Use with debounce in the eval loop to avoid feedback floods.
func (p *SlotPool) SlotFreed() <-chan struct{} {
	return p.freedCh
}

// Wait blocks until all running ticks finish or the context is cancelled.
// QA-CHS-209: joining Running() alone is not enough — it reads 0 before a
// spawn goroutine's first Acquire and after its Release, neither of which
// says the goroutine's cleanup (usage-pool lease release included) has run.
// The in-flight spawn count closes both windows, so a nil return from Wait
// means every spawned tick has fully settled.
func (p *SlotPool) Wait(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			if p.Running() == 0 && p.spawnInflightCount() == 0 {
				return nil
			}
			p.clock().Sleep(100 * time.Millisecond)
		}
	}
}

// SetClock installs the clock this SlotPool reads and waits on (SCHED-GAP-169).
// nil keeps the wall clock.
func (p *SlotPool) SetClock(c clock.Clock) { p.clk.Set(c) }

// clock returns the component's clock, never nil.
func (p *SlotPool) clock() clock.Clock { return p.clk.Get() }
