package scheduler

import (
	"context"
	"fmt"
	"log"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

// evaluate runs one evaluation cycle.
//
// LOCK DISCIPLINE (PERF-001-R3 — this comment is the contract for anything
// added below):
//
//	evalMu serializes PASSES (one decision phase at a time) and is released
//	       at the Phase-1/Phase-2 boundary.
//	mu     is held ONLY for the O(1) loop-state updates — entry (lastEval +
//	       its mirrors, board-stasis arming, the snapshots the rest of the
//	       pass needs) and the Phase-1 tail (budget-hold view, the GAP-043
//	       zero-select counters). It is NEVER held across the pack.
//
// The write lock used to be held for the whole pass, and the pack runs the
// per-board board-freshness battery (git subprocesses; 41.9% of all daemon
// CPU, PERF-002-R2). That coupling starved every mu reader — measured live as
// /api/v1/status blocking 13.9-21.8s and answering 504 (goroutine dump at the
// stall: the handler parked in sync.RWMutex.RLock inside
// Loop.ZeroSelectStats while a pass held the write lock). The armed 5s read
// budget cannot bound a mutex wait, so the fix is not to tune the budget but
// to stop making an operator read wait at all.
//
// Phase 1a (mu held, O(1)): state update + the pass's input snapshots.
// Phase 1b (NO lock)      : cleanup, budget/cadence queries, the pack.
// Phase 1c (mu held, O(1)): publish the pass's loop-level results.
// Phase 2  (NO lock)      : fire into the slot pool, alert escalation.
func (l *Loop) evaluate() {
	// PERF-001-R2 (row step 1): arm the runtime block profile BEFORE the pass
	// does any work, so GET /debug/pprof/block can attribute whatever a
	// blocked request waits on. The endpoint is already registered
	// (cmd/schedulerd/main.go) — only the rate was missing. Idempotent: one
	// atomic load per pass after the first. Rate from
	// SCHEDULER_BLOCK_PROFILE_RATE (default 1 = every blocking event; 0
	// disables). See blockprofile.go for the cost contract.
	ArmBlockProfile()
	// PERF-001-R2 pass window: `passStart` + evalInFlight + the deferred
	// close bracket the DECISION phase (Phase 1a-1c, evalMu-serialized) — the
	// window an operator read used to queue behind before PERF-001-R3
	// released it, and the arm-split flag a sampler tests
	// (ops/status-lock-ab.sh). Measurement only: nothing here gates, delays
	// or alters a decision, and the instants come from the loop's CLOCK SEAM
	// (real wall clock by default) — never a second stdlib clock read, which
	// internal/clock's stdlib guard forbids outside internal/clock.
	passStart := l.clock().Now()
	l.evalInFlight.Store(true)
	defer l.endEvalPassObs(passStart)
	stage := passStart

	// Whole-pass serialization. Two concurrent DECISION phases would race on
	// the shared packers' per-pass state (budget gate, cadence rates,
	// wave-shed DB, board-stasis gate, hold state). The write lock used to
	// provide that exclusion as a side effect of being held for the entire
	// pass; evalMu provides it without coupling the pass to any reader.
	l.evalMu.Lock()
	serialized := true
	defer func() {
		// Covers the early returns inside Phase 1 (paused loop, packer
		// error, zero select): a pass that bails out still hands the
		// serialization token on. The token is released EXPLICITLY at the
		// Phase-1/Phase-2 boundary (see the end of Phase 1c), which is
		// exactly where the write lock used to be released, so a pass's
		// spawns may overlap the next pass's decisions as they always could.
		if serialized {
			l.evalMu.Unlock()
		}
	}()

	l.mu.Lock()

	// GAP-101 (2026-09-09): single choke-point gate. ForceEvaluate fires
	// evaluate() in a raw goroutine — with the old channel-only protocol
	// a paused loop still spawned (tick count kept growing while paused,
	// caught by the GAP-101 regression test). The atomic flag makes the
	// paused state authoritative regardless of entry path.
	if l.paused.Load() {
		l.mu.Unlock()
		log.Println("EVAL: skipped — loop paused")
		return
	}

	// ADV-R04 (G6): the decision instant comes from the loop's clock seam
	// (internal/clock; the wall clock by default) — the only clock read in the evaluate
	// path. The single `now` value flows to every consumer below (budget
	// gate, packers, zero-select note, sim tick IDs, slot-pool spawns,
	// escalator); no second read of the seam happens inside evaluate().
	now := l.nowLocked()
	l.lastEval = now
	// SCHED-GAP-1621: keep the lock-free mirror in sync (write-through under
	// the write lock we already hold) so LastEvalTime() never needs mu.
	l.lastEvalNs.Store(now.UnixNano())

	// SCHED-GAP-1678: pass-scope the board-stasis gate BEFORE the packers
	// run. A ForceEvaluate-triggered pass consumes the bypass flag
	// (atomic Swap — exactly one pass ever observes a raised flag) and
	// disarms the gate for that pass (escape hatch (b): an operator's
	// explicit evaluate always spawns); every other pass arms it with the
	// loop-level switch. The baseline recording happens later, at the
	// spawn sites (evaluate's spawn loop / SpawnNow).
	// NOTE: the loop fields are read INLINE, never under a second lock — the
	// entry lock is held here and Go's RWMutex is not reentrant, so any
	// Lock()/Unlock() pair in this block self-deadlocks or releases the
	// entry lock early. boardStasisForce is an atomic for that reason.
	// PERF-001-R3: this block is now the LAST thing the entry lock covers —
	// it ends with the snapshots the lock-free remainder of the pass needs,
	// then releases mu before any expensive work.
	gate := l.boardStasisGate
	forced := l.boardStasisForce.Swap(false)
	enabled := l.boardStasisOn && !forced
	if gate != nil {
		gate.SetEnabled(enabled)
		// Wire the gate into BOTH selection paths exactly like the
		// budget gate above — a namespace-mode pass gates in the
		// multi-pool packer, the flat fallback and the legacy Packer
		// mirror it, so all three selection sites share one predicate.
		if l.multiPoolPacker != nil {
			l.multiPoolPacker.SetBoardStasisGate(gate)
		}
		if l.packer != nil {
			l.packer.SetBoardStasisGate(gate)
		}
	}

	// PERF-001-R3 snapshots. Everything Phase 1b needs from loop state is
	// read HERE, under the entry lock, so the rest of the pass can run
	// lock-free:
	//
	//   nsMode      namespaces the pass is scheduling in (SetNamespaceMode).
	//   noDeliver   snapshot handed to the slot pool at spawn time; the old
	//               code read it under the lock in Phase 1c for the same
	//               reason (SetNoDeliver is a startup setter).
	//   tickBase    the spawner's configured tick deadline — the base
	//               backstopMaxAge() derives the reaper cutoff from. Read
	//               here so the cutoff can be computed WITHOUT re-entering
	//               mu (backstopMaxAgeFor), and hasSpawner carries the
	//               nil-spawner case (NewLoop always installs one) so the
	//               old floored fallback is preserved rather than queried.
	nsMode := l.namespaceMode
	noDeliver := l.noDeliver
	hasSpawner := l.spawner != nil
	tickBase := time.Duration(0)
	if hasSpawner {
		tickBase = l.spawner.timeout
	}
	l.observeEvalStage(EvalStagePhase1A, stage)
	stage = l.clock().Now()
	l.mu.Unlock()
	// ---- Phase 1b: expensive work, NO loop lock held ----

	// ADV-R13: persist exactly ONE host load/memory sample per evaluation
	// pass, immediately at entry — after the paused-loop gate (a paused
	// loop runs no evaluation pass, so it records nothing) and BEFORE all
	// selection logic, so every early-return below (packer error,
	// zero-select) still leaves its measurement. Placement is deliberate:
	// this is measurement only — recordHostSample must never gate, delay
	// or alter any admission/spawn/packing decision, and a sampler or
	// persist failure is swallowed into the log there, making evaluation
	// behavior byte-identical with and without a working sampler. It is
	// once per PASS, not per project or per spawned tick — off every hot
	// path.
	l.recordHostSample(now)

	if goroCount := runtime.NumGoroutine(); goroCount > 100 {
		log.Printf("WARN: goroutine count = %d (threshold: 100)", goroCount)
	}

	l.events.Emit(context.Background(), SeverityInfo, "loop", "evaluation started", map[string]any{
		"active_ticks": l.lifecycle.RunningCount(),
		"budget":       l.weightBudget,
	})
	l.observeEvalStage(EvalStageHostSample, stage)
	stage = l.clock().Now()

	// Cleanup stale ticks. SCHED-GAP-186: CleanupStaleProjects reports WHICH
	// projects it flipped terminal so the SlotPool claims can be reconciled —
	// without this, a project whose stale row was reaped here kept its
	// in-process running/reserved claim and the DEDUP view below skipped it
	// forever (hermes-dagger, 2026-09-19). This is also the per-eval
	// self-heal backstop for any wedge a missed reaper leaves behind.
	//
	// SCHED-GAP-217: the cutoff is now derived from the LIVE max effective
	// tick deadline across the in-flight running ticks (env > ns > flag
	// cascade, ceiling 4h), plus a 30m grace, with a 90m hard floor. The
	// prior hardcoded 90m killed legitimate 3h-wave ticks at 1.5h
	// (phantom "stale - timeout at 1h30m0s" rows that fed the failure-rate
	// counters). See wave_timeout.go:backstopMaxAge for the full derivation.
	//
	// PERF-001-R3: the cutoff is computed from the Phase-1a tickBase
	// snapshot via backstopMaxAgeFor, NOT backstopMaxAge() — the latter
	// re-takes mu and runs its own DB queries, i.e. exactly the
	// lock-under-the-pass coupling this restructure removes. hasSpawner
	// preserves the old nil-spawner floored fallback (NewLoop always
	// installs a spawner; the branch exists for the test-only shape).
	backstop := backstopFloor
	if hasSpawner {
		backstop = l.backstopMaxAgeFor(tickBase)
	}
	if staleProjects, cleaned, _ := l.lifecycle.CleanupStaleProjects(backstop); cleaned > 0 {
		log.Printf("EVAL: cleaned up %d stale tick(s)", cleaned)
		if l.slotPool != nil {
			l.slotPool.releaseReaped(staleProjects)
		}
	}
	// RELEASE-048: reconcile failed/timeout ticks whose windows landed
	// commits AFTER the row was booked terminal — a gateway-side session the
	// scheduler never killed keeps committing past its own row's
	// completed_at (the releng 2026-11-07 case: stamped failed 13:25:22,
	// release commits landed 15:38-15:42). The pass is cadence-gated inside
	// (ReconcileCadenceDefault between passes), idempotent by the commits=0
	// candidate filter plus the ticks.reconciled_at watermark, and never
	// rewrites a row's status — it is artifact accounting, not a verdict
	// rewrite. Best-effort: a pass failure is a log line, never an eval
	// failure.
	if rep, ran := l.lifecycle.ReconcileLateTickCommits(ReconcileOpts{
		Now:        l.clock().Now(),
		MinCadence: ReconcileCadenceDefault,
		Apply:      true,
	}); ran {
		if rep.Annotated > 0 || rep.Unmeasurable > 0 || len(rep.Skipped) > 0 {
			log.Printf("EVAL: tick reconcile: examined=%d annotated=%d advanced=%d still_zero=%d unmeasurable=%d skipped=%d",
				rep.Examined, rep.Annotated, rep.Advanced, rep.StillZero, rep.Unmeasurable, len(rep.Skipped))
		}
	}
	l.observeEvalStage(EvalStageCleanup, stage)
	stage = l.clock().Now()

	// Pick projects.
	var packed []PackedProject
	// SCHED-GAP-1582: budget holds from the namespace-mode pack (flat
	// fallback has no per-namespace allocation, so nothing is held there).
	var budgetHolds []nsHold
	// SCHED-GAP-066: install the per-cycle budget gate on BOTH selection
	// paths (multi-pool + flat fallback). Spends are precomputed in one
	// query anchored at this eval's `now`; a nil gate (query failure) is
	// fail-open so a broken spend query never halts scheduling. The gate
	// filters NEW spawns only — running ticks are never touched.
	if gate := NewBudgetGate(context.Background(), l.db, now); gate != nil {
		if l.multiPoolPacker != nil {
			l.multiPoolPacker.SetBudgetGate(gate)
		}
		if l.packer != nil {
			l.packer.SetBudgetGate(gate)
		}
	}
	// SCHED-GAP-113: arm the per-cycle wave-shed scan (S12 §6.2 admission
	// layer). The scan itself is inert unless a namespace is wave_enabled
	// with wave_workers_cap > 0 (resolveWaveShed returns nil before any
	// query — SCHED-GAP-17095 gates it on the flag too).
	if l.multiPoolPacker != nil {
		l.multiPoolPacker.SetWaveShedDB(l.db)
	}
	l.observeEvalStage(EvalStageBudgetGate, stage)
	stage = l.clock().Now()
	if l.multiPoolPacker != nil || l.packer != nil {
		cadenceCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		rates, err := database.LoadCadenceRates(cadenceCtx, l.db, now, CadenceWindow)
		cancel()
		if err != nil {
			log.Printf("cadence target: achieved-rate query failed open: %v", err)
		} else {
			if l.multiPoolPacker != nil {
				l.multiPoolPacker.SetCadenceRates(rates)
			}
			if l.packer != nil {
				l.packer.SetCadenceRates(rates)
			}
		}
	}
	l.observeEvalStage(EvalStageCadence, stage)
	stage = l.clock().Now()
	// PERF-001-R3: nsMode is the Phase-1a snapshot of l.namespaceMode (mu is
	// no longer held here).
	if nsMode && l.multiPoolPacker != nil {
		ctx := context.Background()
		// Pass ALL namespaces (enabled + disabled). Pack() skips disabled
		// namespaces itself; seeing them lets it distinguish "project points
		// at a disabled namespace" (paused — leave alone) from "project points
		// at a namespace that doesn't exist" (dangling — flat-pack fallback).
		nss, _ := database.ListNamespaces(ctx, l.db, false)
		if len(nss) > 0 {
			projs, _ := database.ListProjects(ctx, l.db, false)
			// SCHED-GAP-1686: inject the trailing-window completed-tick
			// counts per namespace so the packer can enforce the cadence
			// ceiling. Fail-open — a broken count query must never halt
			// scheduling, so nil (no ceiling) is armed on error.
			nsCounts, err := database.LoadNamespaceTickCounts(ctx, l.db, now, CadenceCeilingWindow)
			if err != nil {
				log.Printf("cadence ceiling: namespace tick-count query failed open: %v", err)
				l.multiPoolPacker.SetNamespaceTickCounts(nil)
			} else {
				l.multiPoolPacker.SetNamespaceTickCounts(nsCounts)
			}
			running, lastComp := l.evalContext(ctx)
			// SCHED-GAP-17036: arm the per-cycle host-caused failure set —
			// those tasks lanes pace on the SHORT post-failure floor
			// instead of their full effective cooldown (fail closed to the
			// full cooldown when the signature lookup errors).
			l.multiPoolPacker.SetHostFailureLanes(loadHostFailureLanes(l.db))
			// SCHED-GAP-17096: arm the per-cycle retry-soon state —
			// lanes deferred on the gateway's saturation wall retry
			// inside the bounded 12-15min window (fail closed to normal
			// cadence when the lookup errors).
			l.multiPoolPacker.SetGatewayRateLimitedRetries(loadGatewayRateLimitedRetries(l.db))
			result := l.multiPoolPacker.Pack(projs, nss, l.calculator, lastComp, running, now)
			packed = result.Projects
			budgetHolds = result.BudgetHolds
			tickGroup := now.Format("2006-01-02-15-04-05")
			for _, nt := range result.NamespaceTicks {
				_ = database.InsertNamespaceTick(ctx, l.db, &database.NamespaceTick{
					TickGroup: tickGroup, NamespaceID: nt.NamespaceID,
					Allocated: nt.Allocated, Used: nt.Used,
					Borrowed: nt.Borrowed, Lent: nt.Lent, JobCount: nt.JobCount,
					Demand: nt.Demand, Overcommitted: nt.Overcommitted,
				})
			}
		}
	}
	if len(packed) == 0 {
		var err error
		runningSet := l.spawner.RunningSet()
		if l.slotPool != nil {
			runningSet = l.slotPool.RunningSet()
		}
		// SCHED-GAP-030: after a daemon restart, in-flight gateway ticks
		// (pid=0 rows left 'running' by cleanDanglingOnStartup) are NOT in
		// the in-memory slot pool, so a fresh daemon's first EVAL would
		// double-spawn every project with an in-flight tick (INFRA-012
		// regression, observed 2026-08-11 restart). Merge the DB running
		// set — the slot pool stays authoritative for in-process spawns
		// (no SQLite race), the DB set adds survivors from before restart.
		if dbRunning, _ := l.evalContext(context.Background()); len(dbRunning) > 0 {
			for _, name := range dbRunning {
				runningSet[name] = true
			}
		}
		packed, err = l.packer.Pick(now, runningSet)
		if err != nil {
			log.Printf("EVAL: packer error: %v", err)
			// PERF-001-R3: mu is not held here any more; the deferred
			// serialization release covers this early return.
			return
		}
	}
	l.observeEvalStage(EvalStagePick, stage)
	stage = l.clock().Now()

	// SCHED-GAP-16981: pick-time BOARD-STALE evidence. The selection is
	// final (both packer paths above have run) and nothing has been
	// spawned yet — the same moment the ADMIT pass below speaks for, so a
	// BOARD-STALE line always belongs to the exact tick that picked the
	// lane. Each packed BOARD-DRIVEN (tasks-mode) lane whose checkout's
	// board bytes differ from origin/main gets ONE line naming workdir
	// sha, origin sha and the ids whose status disagrees. Logging only:
	// which board is picked from and every admission gate above are
	// untouched — no veto, no canonical-board enforcement.
	logBoardStaleAtPick(l.db, packed)

	// SCHED-GAP-155: emit one grep-stable ADMIT line per candidate project
	// for THIS pass — the selection is now final (both packer paths have
	// run) and nothing has been spawned yet, so these lines are exactly the
	// decision the pass acts on. Additive: EVAL / EVAL-STALL /
	// EVAL-ZERO-SELECT are untouched (operators grep ^EVAL). Must stay
	// before the zero-select early return below, or a pass that picked
	// nothing — the case operators most need explained — would log nothing.
	admitPassID := l.emitAdmissionPass(now, packed)

	// SCHED-GAP-1582: namespace budget holds — the oversubscribed work the
	// packer HELD this cycle (demand > allocation, after borrowing). Each
	// hold is logged grep-stably, persisted per lane through the SAME
	// SCHED-GAP-157 deferrals path the admission pass uses (reason
	// "budget", detail naming the namespace arithmetic — unlike the pass's
	// post-hoc classifier, this row is not a residual guess: a held lane
	// that is also in cooldown would otherwise be misreported as
	// "cooldown"), and emitted as a HIGH event so the state reaches
	// GET /api/v1/events/stream. Deliberately not folded into the ADMIT
	// lines: those are per-lane; the hold is a per-namespace statement
	// about configuration vs budget.
	//
	// SCHED-GAP-1614: the HIGH event is deduped to STATE CHANGE by the
	// packer's per-namespace hold state (h.emit) — an unchanged hold
	// (same roster, same arithmetic, continuously held) no longer emits
	// one event per pass; the per-lane deferrals and the grep-stable
	// BUDGET-HOLD log line stay per-pass. The in-hold view is snapshotted
	// for the escalator so a held lane's starvation check reconciles with
	// the hold ("held by budget ns=X") instead of double-warning.
	for _, h := range budgetHolds {
		logBudgetHold(h)
		recordBudgetHoldDeferrals(l, h, admitPassID)
		if h.emit {
			emitBudgetHoldEvent(l.events, h, admitPassID, now)
		}
	}
	if l.multiPoolPacker != nil {
		// PERF-001-R3: budgetHoldViews is loop state the Phase-2 escalator
		// reads under RLock — published under mu, briefly. The packer read
		// itself (heldByProject) is O(held) and needs no lock.
		holds := l.multiPoolPacker.heldByProject()
		l.mu.Lock()
		l.budgetHoldViews = holds
		l.mu.Unlock()
	}
	l.observeEvalStage(EvalStageAdmitEmit, stage)
	stage = l.clock().Now()

	if len(packed) == 0 {
		// GAP-043: a zero-select eval with eligible projects present is an
		// anomaly (evaluations log nothing on empty picks — operator cannot
		// distinguish "evaluating" from "evaluating nothing"). The DB
		// running set is authoritative here (same source as SCHED-GAP-030).
		running, _ := l.evalContext(context.Background())
		runningSet := make(map[string]bool, len(running))
		for _, name := range running {
			runningSet[name] = true
		}
		// PERF-001-R3: noteZeroSelect mutates loop state the API reads (the
		// GAP-043 trio plus its atomic mirrors) — take mu for the update
		// only. It is one indexed eligibility query plus a log line, and it
		// only runs on a zero-select pass.
		l.mu.Lock()
		l.noteZeroSelect(now, runningSet)
		l.mu.Unlock()
		l.observeEvalStage(EvalStageZeroSelect, stage)
		l.endEvalPassObs(passStart)
		return
	}

	l.mu.Lock()
	l.resetZeroSelect()
	l.mu.Unlock()

	log.Printf("EVAL: %d project(s) selected, %d/%d budget used",
		len(packed), sumWeights(packed), l.weightBudget)
	l.observeEvalStage(EvalStagePhase1C, stage)

	// ---- Phase 1c end / Phase 2 start ----
	// Release the pass serialization at the same boundary the write lock used
	// to be released at: the spawns below (and the escalator) may overlap the
	// NEXT pass's decision phase exactly as they always could, while two
	// decision phases still cannot overlap. noDeliver is the Phase-1a
	// snapshot (the old code read l.noDeliver under the lock here).
	l.endEvalPassObs(passStart)
	serialized = false
	l.evalMu.Unlock()
	// ---- Phase 2: spawn projects (lock-free, concurrent) ----

	// SCHED-GAP-170: gateway health is a PER-PROJECT admission decision now,
	// taken at the spawn loop below (after the dedup skip and the load-gate
	// check) against a cached 30s verdict — never a probe per packed project.
	//
	// The liveness block that used to sit here read `l.gatewayClient`, a field
	// NOTHING in the package assigns (`Loop.SetGatewayClient` forwarded the
	// client to the spawner only), so its guard was permanently false and the
	// fleet packed and spawned straight into a dead gateway: live scheduler.db,
	// 7 days to 2026-09-18, 793 of 859 failures were
	// "gateway unreachable and exec fallback disabled" (763 gateway-drain 503s,
	// 18 connection-refused, 12 probe/POST deadlines) — every one booked as a
	// lane fault. Its two real effects are preserved, moved to where the
	// verdict now lives:
	//   - the DEAD transition (gatewayDead latch + SlotPool.ReleaseAll) rides
	//     the first deferral of an outage episode — noteGatewayDeadOnce;
	//   - the RECONNECT transition (gatewayDead clear + SCHED-GAP-091 orphan
	//     re-nudge) rides the first project the gate admits again —
	//     noteGatewayReconnectedOnce — so it still runs BEFORE this pass's
	//     spawns, exactly as before.
	// gatewayDeferred counts this pass's GLOBAL-endpoint deferrals: a pass that
	// deferred anything on the daemon's own gateway is an outage pass and (as
	// before) does not run the escalator. gatewayEndpointDeferred counts the
	// deferrals charged to a FOREIGN lane endpoint (t_cadba34c): one lane's
	// remote gateway being down is a lane-level event, not a fleet outage, so it
	// must not suppress the fleet's escalation pass.
	gatewayDeferred := 0
	gatewayEndpointDeferred := 0

	// t_cadba34c: resolve the pass's endpoints in ONE batched indexed query
	// (only while the gate is armed) so admission can judge the endpoint each
	// spawn will actually use — lane > namespace > global. A fleet with no
	// per-lane endpoints resolves every project to the global tier, which is the
	// pre-1712 behaviour exactly.
	var endpoints map[string]GatewayEndpoint
	if l.gatewayClientOrNil() != nil && !l.simulate {
		endpoints = l.spawner.resolvePackedEndpoints(context.Background(), packed)
	}

	// Fire each project into the slot pool. The pool's semaphore limits
	// concurrency — projects acquire a slot, spawn via gateway in their
	// own goroutine, and release the slot on completion/timeout.
	// evaluate() returns immediately; the pool runs autonomously.
	//
	// Dedup: skip projects already occupying a slot to prevent
	// the timeout→re-spawn→duplicate processes problem.
	alreadyRunning := l.slotPool.RunningSet()
	// SCHED-GAP-16936 piece 1: one gate per pass — it carries the lanes this
	// pass has already admitted so each candidate is checked against the wave
	// being composed (see the gate call inside the loop).
	scopeGate := newWaveScopeGate()
	for _, proj := range packed {
		if alreadyRunning[proj.Name] {
			log.Printf("DEDUP: skipping %s — already running", proj.Name)
			continue
		}
		if l.simulate {
			// DOGFOOD-007: --simulate daemon mode must simulate, never
			// spawn real foremen. The sim spawner inserts a tick row and
			// completes it in 50-250ms; unique IDs come from simTickID.
			// SCHED-GAP-171: the load gate is NOT applied to the sim path —
			// it is an admission gate for REAL spawns (its whole purpose is
			// not to overload the host), and a simulated tick spawns no
			// process. Simulate behaviour is therefore byte-identical under
			// load, which is what DOGFOOD-007 requires.
			tickID := l.simTickID(proj.Name, now)
			if _, err := l.simSpawner.Spawn(proj, tickID); err != nil {
				log.Printf("SIM: spawn %s failed: %v", proj.Name, err)
				continue
			}
			// SCHED-GAP-1678: baseline the lane's board at SPAWN time (the sim
			// path spawns a real tick row, so it must arm the gate identically
			// to the real path — otherwise a --simulate daemon would gate a
			// lane whose baseline it never recorded).
			l.recordBoardStasisSpawn(proj.Name, proj.Workdir, tickID)
			continue
		}
		// SCHED-GAP-171: consult the load gate BEFORE the spawn — and
		// therefore before ANY row can be created. SlotPool.Spawn used to
		// return early on this predicate AFTER the caller had handed it a
		// tick id, and for every caller that enqueues first (Loop.SpawnNow,
		// resumeOrphans) that left the row stranded in status='queued' with
		// nothing in the daemon to dispatch it (SCHED-GAP-145 class: 5 rows
		// sat queued >1h on 2026-09-18 while the load was 14-20). Here the
		// deferral costs nothing at all: `continue` skips the spawn, the
		// project keeps its selection, and the next evaluation re-picks it
		// once load drops. DEFER, not drop — no cooldown consumed, no
		// failure recorded, no slot taken, no nudge budget spent, no row.
		proj.loadAdmission = projectLoadDecision(l.db, proj.NamespaceID, proj.Name)
		if !proj.loadAdmission.allow {
			// A lane whose work is handed to a remote agent does not load
			// THIS host: the gate measures the wrong machine. Bypass it and
			// say so — a silent bypass would look exactly like a gate that
			// never fired, which is how the 2026-11-04 queue wedges were
			// misread as stuck ticks.
			if tgt, ok, terr := resolveSpawnTarget(proj); terr == nil && ok && tgt.IsEnabled() {
				proj.loadAdmission = loadDecision{true, "normal", 0, "remote dispatch"}
				log.Printf("LOAD-GATE: bypassed for %s — work runs on %s (remote dispatch); local load %.2f is not the constraint",
					proj.Name, tgt.Agent, loadGateThreshold())
			} else {
				l.emitLoadGateDeferred(proj.Name, proj.NamespaceID, "")
				continue
			}
		}
		// SCHED-GAP-170 / t_cadba34c: the gateway-health gate — the same
		// defer-not-drop contract as the load gate above, for the gateway
		// dependency. A spawn into an unreachable gateway is a spawn that WILL
		// fail (793 of the fleet's 859 failures in the 7 days to 2026-09-18), so
		// it is not made: the project keeps its selection, and `continue` costs
		// no row, no reservation, no slot, no cooldown, no failure and no nudge.
		//
		// 1724: the gate judges the endpoint THIS project resolves to, not the
		// daemon's gateway. A lane addressed at its own endpoint is admitted on
		// ITS endpoint's health, so one dead daemon gateway no longer idles every
		// remote lane — and an unreachable lane endpoint defers only its own lane.
		// The verdict is cached per endpoint for gatewayHealthTTL, so a pass costs
		// one clock read per project and at most ONE probe per endpoint.
		//
		// Guarded like the pre-existing liveness block: only a loop that owns a
		// gateway client can probe, and simulation never touches the gateway
		// (DOGFOOD-007). Fail-open on an absent client is the gate's own
		// contract (gateway_health_gate.go).
		if l.gatewayClientOrNil() != nil && !l.simulate {
			ep := endpoints[proj.Name]
			if gw := l.spawner.endpointClient(ep.URL); gw != nil {
				// global drives the FLEET-WIDE transitions: only the daemon's own
				// endpoint may latch gatewayDead / release slots / trigger the
				// reconnect orphan-nudge. A foreign endpoint's outage is that
				// lane's, and must not touch fleet state (t_cadba34c).
				global := l.spawner.isGlobalEndpointURL(ep.URL)
				if deferSpawn, reason, probeErr := GatewayHealthGateShouldDeferEndpoint(gw, ep.Key); deferSpawn {
					if global {
						l.noteGatewayDeadOnce(reason)
						gatewayDeferred++
					} else {
						gatewayEndpointDeferred++
					}
					l.emitGatewayDeferred(proj.Name, proj.NamespaceID, "", reason, probeErr, ep)
					continue
				}
				if global {
					l.noteGatewayReconnectedOnce()
				}
			}
		}
		// SCHED-GAP-16936 piece 1: the PRE-DISPATCH WRITE-SCOPE GATE. Two lanes
		// dispatched in the SAME pass whose declared write scopes (the
		// dispatch-target row's `scope` paths/globs) overlap with no
		// depends_on edge between them would run concurrently against the same
		// files, and the later writer silently destroys the earlier one's
		// work — a lost update nothing in the tick record can attribute
		// afterwards. The gate therefore runs BEFORE the spawn: a refused lane
		// gets no tick row, no reservation, no slot and no cooldown charge
		// (exactly the load-gate contract above), and the refusal names BOTH
		// lanes plus the two overlapping paths in the log and in an event.
		//
		// Inert by default: a lane that declares no scope is never compared
		// (wave_scope.go's additive default), so a fleet that has not opted
		// into scope declarations behaves exactly as before.
		if err := scopeGate.admit(proj.Name); err != nil {
			l.emitWaveScopeRefused(proj.Name, proj.NamespaceID, err)
			continue
		}
		spawnedTickID := l.slotPool.Spawn(proj, now, noDeliver, l.db)
		// SCHED-GAP-1678: baseline the lane's board fingerprint at spawn
		// time, carrying the id the pool actually stored (Spawn returns it).
		// Deliberately AFTER the gates above: a deferred spawn never reached
		// here, so it records nothing and the next pass decides from the
		// pre-deferral state (fail-open).
		l.recordBoardStasisSpawn(proj.Name, proj.Workdir, spawnedTickID)
	}

	// Alert escalation runs while pool processes ticks. SCHED-GAP-170: a pass
	// that deferred every packed project to an unreachable gateway spawned
	// nothing, so it must not run the escalator either — the pre-existing
	// liveness block returned before this code for that reason, and an outage
	// must never feed the failure-rate / auto-disable machinery.
	if len(packed) > 0 && gatewayDeferred == 0 {
		l.mu.RLock()
		policy := l.autoDisablePolicy
		// SCHED-GAP-1614: the per-namespace in-hold snapshot taken right
		// after the pack — a lane in it escalates as "held by budget",
		// not "starved".
		holdViews := l.budgetHoldViews
		// REMOTE-004: the lane-state publisher rides the same snapshot —
		// the escalator this pass constructs publishes auto-disable
		// transitions through the process bus (nil = disabled, a no-op).
		passBus := l.schedulerBus
		l.mu.RUnlock()
		escalator := NewAlertEscalator(l.db, l.events, policy)
		// SCHED-GAP-169: the escalator reads/writes timestamps and throttle
		// windows, so it follows the loop's clock like every other component.
		escalator.SetClock(l.clock())
		escalator.SetBudgetHolds(holdViews)
		escalator.SetSchedulerBus(passBus)
		if err := escalator.RunAll(context.Background(), now); err != nil {
			log.Printf("EVAL: escalation check error: %v", err)
		}
	}
}

// emitWaveScopeRefused records a wave write-scope refusal (SCHED-GAP-16936
// piece 1): the grep-stable WAVE-SCOPE line plus one WARNING event, both naming
// the LANE that was not dispatched and the two lanes whose declared scopes
// collided. Nothing is spawned and no row exists, so the event is the only
// durable record — it has to carry enough for an operator to fix the
// declaration without re-deriving the wave by hand.
//
// `kind=wave_scope_refused` is the machine marker (queryable via
// json_extract(details,'$.kind')), mirroring the load-gate/gateway-defer
// convention this file already uses.
func (l *Loop) emitWaveScopeRefused(project, nsID string, cause error) {
	log.Printf("WAVE-SCOPE: refusing %s — %v (no row enqueued; re-scoped next pass)", project, cause)
	if l.events == nil {
		return
	}
	l.events.Emit(context.Background(), SeverityHigh, "wave_scope",
		"wave write-scope refusal for "+project,
		map[string]any{
			"kind":      "wave_scope_refused",
			"project":   project,
			"namespace": nsID,
			// reason is the full refusal text: it names BOTH lanes and both
			// overlapping paths, so the event alone is actionable.
			"reason":    cause.Error(),
			"deferred":  true,
			"retryable": true,
		})
}

// emitLoadGateDeferred records a load-gate deferral (SCHED-GAP-125 predicate,
// SCHED-GAP-171 placement): the grep-stable LOAD-GATE line operators already
// watch, plus the INFO event the SLOT POOL used to emit for the same decision.
// Keeping both in one place is what lets the deferral move out of
// SlotPool.spawn without losing its observability.
//
// tickID is "" when the deferral happens BEFORE any row exists — the
// evaluation path, where nothing was enqueued, so there is nothing to
// correlate. The API path (Loop.SpawnNow) passes the stored row's id: the row
// stays `queued` there (its id must resolve), so the id in the event is how a
// caller tells "deferred" from "spawned" without polling the tick.
//
// The event is machine-detectable on purpose: `reason=load_gate_deferred`
// (plus `deferred=true`) so an operator or a test can query deferrals on their
// own instead of pattern-matching a log line. The payload otherwise matches
// the pre-171 slot-pool event (project, tick_id when known, load_1m,
// threshold) and adds the namespace the gate was consulted for — without it a
// deferral cannot be attributed to the `load_gate='off'` opt-out decision.
func (l *Loop) emitLoadGateDeferred(project, nsID, tickID string) {
	// SCHED-GAP-131: the load gate deferred a spawn — record the feature use.
	database.RecordFeatureUse(database.FeatureLoadGateDeferrals)
	l1, _ := currentLoad1m()
	threshold := loadGateThreshold()
	if tickID == "" {
		log.Printf("LOAD-GATE: deferring %s — load %.2f >= threshold %.2f (no row enqueued; re-picked when load drops)",
			project, l1, threshold)
	} else {
		log.Printf("LOAD-GATE: deferring %s (tick %s) — load %.2f >= threshold %.2f (row stays queued, not started)",
			project, tickID, l1, threshold)
	}
	if l.events == nil {
		return
	}
	details := map[string]any{
		"project":   project,
		"namespace": nsID,
		"load_1m":   l1,
		"threshold": threshold,
		"reason":    "load_gate_deferred",
		"deferred":  true,
	}
	if tickID != "" {
		details["tick_id"] = tickID
	}
	l.events.Emit(context.Background(), SeverityInfo, "load_gate",
		"load gate deferred "+project, details)
}

// emitGatewayDeferred records a gateway-health deferral (SCHED-GAP-170): the
// grep-stable GATEWAY-DEFER line plus one INFO `loop` event per deferral with a
// stable `event_type=gateway_defer` marker, so a deferred spawn is queryable
// after the fact instead of being inferable only from the absence of a tick row.
//
// The event is what makes the gate auditable in both directions:
//
//   - `event_type=gateway_defer` is the machine marker (queryable;
//     `json_extract(details,'$.event_type')`);
//   - `reason` carries the CACHED PROBE ERROR VERBATIM (the ticket's "do not
//     swallow the real error"): "connection refused", "context deadline
//     exceeded", "gateway health: HTTP 503 …" — the operator sees the actual
//     failure, not a generic "unreachable";
//   - `project` + `namespace` attribute the deferral (a namespace opt-out or a
//     single lane can then be ruled in/out), and `deferred=true` mirrors the
//     load-gate payload so both deferral kinds can be counted by one query.
//
// t_cadba34c adds the ENDPOINT the gate judged, in the tick row's own audit
// vocabulary, so a deferral shows WHY and AGAINST WHICH endpoint — the
// evaluation path defers BEFORE any row can exist, so the event detail is the
// only place it can be recorded (no new `ticks` column):
//
//   - `gateway_url` / `gateway_source` / `gateway_key_source` — the resolved
//     endpoint and the tier each field came from, exactly the columns a
//     dispatched tick would have carried;
//   - `gateway_health_endpoint` — the endpoint whose health verdict deferred it
//     (the daemon's own URL for a global deferral, the lane's URL otherwise).
//
// Both keys are omitted entirely when no endpoint resolved (an exec/sim shape),
// so the payload never invents an endpoint that does not exist.
//
// tickID is "" when the deferral precedes any row (the evaluation path, where
// nothing was enqueued). Loop.SpawnNow passes the stored row's id — the row
// stays `queued` there because the API contract requires the returned id to
// resolve, so the id is how a caller tells "deferred" from "spawned".
func (l *Loop) emitGatewayDeferred(project, nsID, tickID, reason string, probeErr error, ep GatewayEndpoint) {
	if reason == "" && probeErr != nil {
		reason = probeErr.Error()
	}
	if tickID == "" {
		log.Printf("GATEWAY-DEFER: deferring %s — %s (no row enqueued; re-picked when the gateway answers)",
			project, reason)
	} else {
		log.Printf("GATEWAY-DEFER: deferring %s (tick %s) — %s (row stays queued, not started)",
			project, tickID, reason)
	}
	if l.events == nil {
		return
	}
	details := map[string]any{
		"project":    project,
		"namespace":  nsID,
		"event_type": "gateway_defer",
		"reason":     reason,
		"deferred":   true,
	}
	if ep.URL != "" || ep.URLSource != "" {
		details["gateway_url"] = ep.URL
		details["gateway_source"] = ep.URLSource
		details["gateway_key_source"] = ep.KeySource
		details["gateway_health_endpoint"] = ep.URL
	}
	if tickID != "" {
		details["tick_id"] = tickID
	}
	l.events.Emit(context.Background(), SeverityInfo, "loop",
		"gateway deferral for "+project, details)
}

func (l *Loop) evalContext(ctx context.Context) ([]string, map[string]time.Time) {
	running := make([]string, 0)
	rrows, err := l.db.QueryContext(ctx, `SELECT DISTINCT project_name FROM ticks WHERE status = 'running'`)
	if err == nil {
		defer rrows.Close()
		for rrows.Next() {
			var name string
			if err := rrows.Scan(&name); err == nil {
				running = append(running, name)
			}
		}
	}

	lastCompleted := make(map[string]time.Time)
	crows, err := l.db.QueryContext(ctx,
		`SELECT project_name, MAX(completed_at) FROM ticks WHERE status != 'running' GROUP BY project_name`)
	if err == nil {
		defer crows.Close()
		for crows.Next() {
			var name string
			var ts string
			if err := crows.Scan(&name, &ts); err == nil {
				if t, err2 := time.Parse(time.RFC3339, ts); err2 == nil {
					lastCompleted[name] = t
				}
			}
		}
	}
	return running, lastCompleted
}

func sumWeights(packed []PackedProject) int {
	total := 0
	for _, p := range packed {
		total += p.Weight
	}
	return total
}

// gatewayZombieMaxAge is the maximum age of a pid=0 (gateway) tick's
// heartbeat before the row is treated as an orphaned zombie (S-GAP-003).
// The heartbeat goroutine in spawn.go refreshes heartbeat_at every 5 min, so
// 15 min tolerates two missed beats while still reaping ~6x faster than the
// 90-min CleanupStale backstop.
const gatewayZombieMaxAge = 15 * time.Minute

// staleGatewayTicksSQL selects running gateway-spawn ticks (pid=0) whose
// heartbeat has gone stale — or was never written (pre-S-GAP-003 rows) while
// spawned_at is itself older than the threshold. julianday() parses RFC3339
// with varying offsets; a raw string comparison would be wrong. (CleanupStale's
// raw compare is pre-existing and unchanged.)
var staleGatewayTicksSQL = fmt.Sprintf(`
SELECT id, project_name, adopted_at FROM ticks
WHERE status='running' AND pid = 0 AND (
    (heartbeat_at IS NOT NULL AND julianday(heartbeat_at) < julianday('now', '-%d minutes'))
 OR (heartbeat_at IS NULL     AND julianday(spawned_at)  < julianday('now', '-%d minutes'))
)`, int(gatewayZombieMaxAge/time.Minute), int(gatewayZombieMaxAge/time.Minute))

// staleGatewayTick identifies one orphaned running gateway tick. adoptedAt
// (SCHED-GAP-16985) is the durable adoption stamp: non-empty means this row
// was adopted as a live claim by a previous process and its owner then
// vanished without writing a durable terminal state.
type staleGatewayTick struct {
	id        string
	project   string
	adoptedAt string
}

// staleGatewayTicks returns running pid=0 ticks whose liveness signal is
// older than gatewayZombieMaxAge. Rows are consumed and closed inside the
// helper so callers can issue UPDATEs immediately (SQLite single-writer — an
// UPDATE while a SELECT still holds the pool's only connection deadlocks).
func (l *Loop) staleGatewayTicks(ctx context.Context) []staleGatewayTick {
	rows, err := l.db.QueryContext(ctx, staleGatewayTicksSQL)
	if err != nil {
		log.Printf("ZOMBIE: stale-gateway query failed: %v", err)
		return nil
	}
	defer rows.Close()
	var out []staleGatewayTick
	for rows.Next() {
		var t staleGatewayTick
		if err := rows.Scan(&t.id, &t.project, &t.adoptedAt); err != nil {
			continue
		}
		out = append(out, t)
	}
	return out
}

// liveGatewayTicksSQL selects the complementary handoff set for startup:
// running gateway ticks with a fresh heartbeat, or legacy rows with no
// heartbeat whose spawn is still inside the same grace window used by the
// reaper. A timestamp must parse successfully; malformed liveness data is not
// adopted and remains eligible for the existing fail-safe cleanup path.
var liveGatewayTicksSQL = fmt.Sprintf(`
SELECT id, project_name, adopted_at FROM ticks
WHERE status='running' AND pid = 0 AND (
    (heartbeat_at IS NOT NULL AND heartbeat_at <> ''
        AND julianday(heartbeat_at) IS NOT NULL
        AND julianday(heartbeat_at) >= julianday('now', '-%d minutes'))
 OR ((heartbeat_at IS NULL OR heartbeat_at = '')
        AND spawned_at IS NOT NULL
        AND julianday(spawned_at) IS NOT NULL
        AND julianday(spawned_at) >= julianday('now', '-%d minutes'))
)`, int(gatewayZombieMaxAge/time.Minute), int(gatewayZombieMaxAge/time.Minute))

// adoptLiveGatewayTicksAtStartup restores the in-process dedup/slot claim for
// gateway work that is provably still live when a new scheduler process boots.
// This is a bounded handoff, not socket activation: the old process's
// outbound HTTP response cannot be transferred to this process, so adoption
// never issues a second request. If the heartbeat later goes stale,
// cleanDanglingOnStartup reaps the row, releases this claim, and the existing
// orphan resume path starts a continuation. Returning the number of newly
// claimed projects makes repeated reconciliation observable and idempotent.
func (l *Loop) adoptLiveGatewayTicksAtStartup() int {
	rows, err := l.db.Query(liveGatewayTicksSQL)
	if err != nil {
		log.Printf("HANDOFF: live-gateway adoption query failed: %v", err)
		return 0
	}
	var live []staleGatewayTick
	for rows.Next() {
		var tick staleGatewayTick
		if err := rows.Scan(&tick.id, &tick.project, &tick.adoptedAt); err != nil {
			continue
		}
		live = append(live, tick)
	}
	rows.Close()

	adopted := 0
	seen := make(map[string]bool, len(live))
	for _, tick := range live {
		if seen[tick.project] {
			continue
		}
		seen[tick.project] = true
		if l.slotPool.RunningSet()[tick.project] {
			continue
		}
		if !l.slotPool.AdoptRunning(tick.project) {
			// The DB running-row merge in evaluate() still prevents a
			// duplicate spawn when the local pool is full.
			log.Printf("HANDOFF: live gateway tick %s (%s) not claimed — slot pool at capacity; DB dedup remains active", tick.id, tick.project)
			continue
		}
		adopted++
		// SCHED-GAP-16985: stamp the adoption durably so that, if this
		// process also dies before the tick reaches a terminal state, the
		// next reaper can tell "adopted, terminal state lost" apart from an
		// ordinary lane_unavailable reap — and alert on it. Best-effort and
		// fail-closed: a failed stamp is a log line and the claim simply
		// stays in-memory only (pre-16985 behaviour); the guards keep the
		// write off terminal rows and make repeated reconciliations no-ops.
		if _, err := l.db.Exec(
			`UPDATE ticks SET adopted_at = ? WHERE id = ? AND status = 'running' AND adopted_at = ''`,
			l.clock().Now().Format(time.RFC3339), tick.id); err != nil {
			log.Printf("HANDOFF: adopted_at stamp for tick %s (%s) failed — claim remains in-memory only: %v", tick.id, tick.project, err)
		}
		log.Printf("HANDOFF: adopted live gateway tick %s (%s) without replaying its request", tick.id, tick.project)
	}
	return adopted
}

// timeoutReapSQL marks a running tick as timed out. GAP-045: completed_at is
// stamped exactly like the failed/completed paths (lifecycle.Complete,
// CleanupStale) so a timeout row is terminal for duration / failure-window /
// p99-latency math instead of reading as in-flight forever. outcome stays
// unset — the CHECK constraint only allows ('committed','dry_run','failed',
// 'timeout'); 'zombie_reaped' violates it (see cleanDanglingOnStartup).
const timeoutReapSQL = `UPDATE ticks SET status='timeout', completed_at=?, reason_code='lane_unavailable' WHERE id=?`

// adoptedTerminalLostReapSQL is the SCHED-GAP-16985 terminal write for a tick
// that was ADOPTED at startup (ticks.adopted_at set) and then could not reach
// a durable terminal state through its owner: the adopting process exited (or
// its write path died) and only a later reaper closes the row. The reason
// code is the unknown:<raw> escape hatch — 'unknown:adopted_terminal_lost' —
// so the row reads differently from an ordinary lane_unavailable reap WITHOUT
// widening the closed reason-code vocabulary or rebuilding the reason_code
// CHECK (migration v91). The status='running' guard is load-bearing
// fail-closed behaviour: a row that reached a real terminal state between the
// stale SELECT and this UPDATE must never be rewritten.
const adoptedTerminalLostReapSQL = `UPDATE ticks SET status='timeout', completed_at=?, reason_code=? WHERE id=? AND status='running'`

// adoptedTerminalLostReasonCode is the distinguishable why stamped by
// adoptedTerminalLostReapSQL. Built through the constructor so the
// unknown:<raw> shape (whitespace-collapsed, bounded, never bare) is
// guaranteed by the same code the write-site guard uses.
var adoptedTerminalLostReasonCode = database.TickReasonCodeUnknown("adopted_terminal_lost")

// adoptedTickArtifactPathAbsent is the explicit absence marker the
// SCHED-GAP-16985 alert carries in place of an artifact path: this scheduler
// records no artifact path for a tick (the original incident's zero-byte cron
// artifact does not exist on this surface), so the alert says so instead of
// leaving the field silently empty.
const adoptedTickArtifactPathAbsent = "absent:no_artifact_path_tracked"

// adoptedTerminalLostAlerted reports whether the SCHED-GAP-16985 escalation
// for this tick was already emitted. The durable half of the throttle is the
// events table itself (mirroring lastStarvationEvent, SCHED-GAP-014): the
// write-failure path leaves the row 'running', so every later reap pass
// retries — without this lookup each pass would re-alert. A lookup error
// fails OPEN toward emitting (err != nil, including no rows, returns false):
// a duplicate alert is recoverable, a silent lost terminal state is the
// defect being closed.
func (l *Loop) adoptedTerminalLostAlerted(ctx context.Context, tickID string) bool {
	var ts string
	err := l.db.QueryRowContext(ctx,
		`SELECT created_at FROM events
		 WHERE component = ? AND message LIKE ? AND json_extract(details, '$.tick_id') = ?
		 ORDER BY created_at DESC LIMIT 1`,
		"escalation", "%could not reach a durable terminal state%", tickID).Scan(&ts)
	return err == nil
}

// alertAdoptedTerminalLost emits the SCHED-GAP-16985 escalation for an
// adopted tick that could not reach a durable terminal state, on the same
// event/alert channel alert_escalation.go uses (EventLogger → events table,
// component 'escalation'). The payload carries at minimum the tick id, the
// adoption timestamp and the artifact path — here the explicit absence marker
// adoptedTickArtifactPathAbsent, since this surface tracks no artifact path.
// Fail-closed: the emit is non-blocking by contract (EventLogger.Emit logs
// and never errors the hot path), the nil-logger and throttled cases are log
// lines, and nothing here retries, loops, or touches the tick row.
func (l *Loop) alertAdoptedTerminalLost(ctx context.Context, tickID, project, adoptedAt, cause string, reapErr error) {
	if l.events == nil {
		log.Printf("HANDOFF: adopted-tick alert has no event logger: tick %s (%s) cause=%s adopted_at=%s", tickID, project, cause, adoptedAt)
		return
	}
	if l.adoptedTerminalLostAlerted(ctx, tickID) {
		log.Printf("HANDOFF: adopted-tick alert throttled (already emitted): tick %s (%s)", tickID, project)
		return
	}
	details := map[string]any{
		"tick_id":       tickID,
		"project":       project,
		"adopted_at":    adoptedAt,
		"artifact_path": adoptedTickArtifactPathAbsent,
		"cause":         cause,
	}
	if reapErr != nil {
		details["terminal_write_error"] = reapErr.Error()
	}
	l.events.Emit(ctx, SeverityHigh, "escalation",
		fmt.Sprintf("adopted tick %s (%s) could not reach a durable terminal state (%s)", tickID, project, cause),
		details)
}

// reapAdoptedTick performs the SCHED-GAP-16985 terminal write for a tick that
// was adopted at startup and is now being reaped (stale heartbeat / dead
// owner). It returns true only when THIS call moved the row to its terminal
// state. Every failure is a log line plus the escalation alert — the function
// never retries, never rewrites a row that already reached terminal state
// (the SQL guard + the RowsAffected check), and never changes what the
// ordinary reap paths do for non-adopted rows.
func (l *Loop) reapAdoptedTick(ctx context.Context, tickID, project, adoptedAt, logPrefix string) bool {
	res, err := l.db.ExecContext(ctx, adoptedTerminalLostReapSQL,
		l.clock().Now().Format(time.RFC3339), adoptedTerminalLostReasonCode, tickID)
	if err != nil {
		log.Printf("%s: reaping adopted tick %s: %v", logPrefix, tickID, err)
		l.alertAdoptedTerminalLost(ctx, tickID, project, adoptedAt, "terminal_write_failed", err)
		return false
	}
	if n, rerr := res.RowsAffected(); rerr == nil && n == 0 {
		// The row reached a real terminal state between the stale SELECT and
		// this UPDATE — a completed tick's row is never rewritten, and no
		// alert is owed for a tick that DID reach durable terminal state.
		log.Printf("%s: adopted tick %s already terminal — left untouched", logPrefix, tickID)
		return false
	}
	l.alertAdoptedTerminalLost(ctx, tickID, project, adoptedAt, "owner_exited_before_terminal_write", nil)
	return true
}

// cleanDanglingOnStartup reaps ticks whose recorded pid no longer exists
// (exec-fallback children die with the daemon), plus pid=0 gateway rows whose
// heartbeat is stale (S-GAP-003): the heartbeat goroutine dies with the
// daemon, so a heartbeat older than gatewayZombieMaxAge means the session's
// owner is gone. LIVE gateway ticks — fresh heartbeat, or NULL heartbeat with
// a fresh spawned_at (pre-S-GAP-003 rows inside the grace window) — are left
// 'running' for SCHED-GAP-1685 startup claim adoption. The new process does
// not replay the gateway request because its response stream is not
// transferable; an adopted claim only prevents duplicate execution until the
// normal stale-owner reap can hand the tick to the continuation path.
// Regression: INFRA-012 (2026-08-01) — restart marked live gateway ticks
// 'timeout' and the packer spawned duplicate ticks for in-flight projects.
func (l *Loop) cleanDanglingOnStartup() {
	ctx := context.Background()

	// Ticks with a real pid are checked against /proc. pid=0 rows are gateway
	// spawns checked by heartbeat staleness below — never against /proc.
	rows, err := l.db.QueryContext(ctx,
		`SELECT id, project_name, pid FROM ticks WHERE status='running' AND pid > 0`)
	if err != nil {
		log.Printf("DANGLING: startup cleanup query failed: %v", err)
		return
	}

	type deadTick struct {
		id        string
		project   string
		pid       int
		adoptedAt string
	}
	var dead []deadTick
	for rows.Next() {
		var id, project string
		var pid int
		if err := rows.Scan(&id, &project, &pid); err != nil {
			continue
		}
		if _, err := os.Stat(fmt.Sprintf("/proc/%d/stat", pid)); os.IsNotExist(err) {
			dead = append(dead, deadTick{id: id, project: project, pid: pid})
		}
	}
	rows.Close()

	// S-GAP-003: orphaned gateway ticks (stale heartbeat) are reaped exactly
	// like dead-pid rows. Rows younger than 15 min are NOT selected, so a
	// restart never marks live gateway ticks timeout and spawns duplicates
	// (INFRA-012 regression guard).
	for _, gt := range l.staleGatewayTicks(ctx) {
		dead = append(dead, deadTick{id: gt.id, project: gt.project, pid: 0, adoptedAt: gt.adoptedAt})
	}

	// SCHED-GAP-091: remember which reaped rows were orphaned by the
	// daemon's own absence (crash / restart mid-tick) so the
	// gateway-health-return scan can re-nudge them.
	reapedOrphans := make(map[string]string, len(dead))

	if len(dead) == 0 {
		log.Printf("DANGLING: startup cleanup — no dead-pid or stale-gateway ticks found (live gateway ticks left running)")
		return
	}

	// Bump last_tick_completed ONLY for projects whose ticks were actually
	// reaped, so the packer uses actual last-tick time for urgency. Projects
	// with live pid=0 running ticks are untouched.
	projects := make(map[string]struct{}, len(dead))
	for _, dt := range dead {
		projects[dt.project] = struct{}{}
	}
	names := make([]string, 0, len(projects))
	for name := range projects {
		names = append(names, name)
	}
	placeholders := make([]string, len(names))
	args := make([]any, len(names))
	for i, name := range names {
		placeholders[i] = "?"
		args[i] = name
	}
	if _, err := l.db.ExecContext(ctx,
		`UPDATE projects SET last_tick_completed = strftime('%Y-%m-%dT%H:%M:%S', 'now')
		 WHERE name IN (`+strings.Join(placeholders, ",")+`)`, args...); err != nil {
		log.Printf("DANGLING: last_tick_completed update failed: %v", err)
	}

	var cleaned int
	reapedProjects := make([]string, 0, len(dead))
	for _, dt := range dead {
		// SCHED-GAP-16985: an adopted row whose owner vanished without a
		// durable terminal state gets the distinguishable reason code and
		// the escalation alert via reapAdoptedTick; every other row keeps
		// the ordinary timeoutReapSQL path byte-identically.
		if dt.adoptedAt != "" {
			if !l.reapAdoptedTick(ctx, dt.id, dt.project, dt.adoptedAt, "DANGLING") {
				continue
			}
		} else {
			// outcome stays unset — the CHECK constraint only allows
			// ('committed','dry_run','failed','timeout'); 'zombie_reaped'
			// violates it. BOTH cleanup paths (cleanDanglingOnStartup and
			// reapZombies) must be outcome-free for the same reason — an
			// UPDATE that sets outcome='zombie_reaped' is rejected by SQLite
			// and the tick silently stays 'running' forever. completed_at IS
			// stamped (GAP-045) so reaped rows are terminal for duration math.
			if _, err := l.db.ExecContext(ctx,
				timeoutReapSQL, l.clock().Now().Format(time.RFC3339), dt.id); err != nil {
				log.Printf("DANGLING: reaping tick %s (pid=%d): %v", dt.id, dt.pid, err)
				continue
			}
		}
		cleaned++
		reapedProjects = append(reapedProjects, dt.project)
		// SCHED-GAP-091: reap succeeded — the pid/heartbeat died while the
		// daemon was absent (crash / restart), so this is a drop. Stamp it
		// so the resume scan re-nudges the tick.
		reapedOrphans[dt.id] = OrphanReasonStartupReap
		// SCHED-GAP-114 (S12 §8.2 item 3): a reaped wave tick's worker rows
		// flip to 'abandoned' (§10.3). Shared step, unchanged tick semantics.
		l.reapWaveAbandoned(ctx, dt.id)
	}
	if cleaned > 0 {
		log.Printf("DANGLING: cleaned %d dead running tick(s) from previous process (dead pid or stale gateway heartbeat)", cleaned)
		// SCHED-GAP-186: on a clean boot the fresh SlotPool starts empty, so
		// this reconcile is normally a no-op — but a same-process restart
		// path reusing this Loop (and any future caller that re-enters with
		// a warm pool) must not keep claims for rows just flipped terminal.
		l.slotPool.releaseReaped(reapedProjects)
	}
	// SCHED-GAP-091: stamp the reaped rows as orphans so the resume scan
	// (startup, when the gateway is back) re-nudges them.
	for id, reason := range reapedOrphans {
		l.stampOrphaned(id, reason)
	}
}

// queuedReapAgeMultiplier is how many tick-timeouts a 'queued' row may age
// before startup treats it as a leftover of a dead process (SCHED-GAP-145).
// A queued row is created by the evaluation/nudge path and dispatched by the
// SAME process that created it (SlotPool.spawn transitions queued→running as
// its first step), so nothing legitimate survives a full tick budget; 2x is
// deliberately generous — a live-but-slow process keeps its own rows.
const queuedReapAgeMultiplier = 2

// staleQueuedRowsSQL selects 'queued' ticks older than the cutoff bound as its
// only argument (an RFC3339 timestamp). julianday() parses RFC3339 with
// varying offsets, so a raw string comparison would be wrong (same reasoning
// as staleGatewayTicksSQL). COALESCE covers the nullable spawned_at: both
// columns are stamped by every enqueue path and created_at is NOT NULL by
// schema, so the comparison always has a usable clock and can never fail open
// on a legacy row shape.
const staleQueuedRowsSQL = `
SELECT id, project_name FROM ticks
WHERE status = 'queued'
  AND julianday(COALESCE(spawned_at, created_at)) < julianday(?)`

// reapStaleQueuedRows marks 'queued' ticks left over from a previous process
// as terminal (SCHED-GAP-145). It is the queued-row twin of
// cleanDanglingOnStartup: that one reaps 'running' rows whose owner is gone,
// this one reaps rows that were enqueued and then never dispatched.
//
// Measured defect (2026-09-17): the fleet DB held 7 rows with status='queued',
// session_id NULL and spawned_at from 2026-09-16T20:17 / 2026-09-17T01:10
// (gitreins-poc, warpfs, off-by-one, 9router, coding-hermes-scheduler,
// duckbrain, heading) — enqueued by a process that then exited without ever
// starting them (restart, load-gate deferral, or a slot/namespace-patience
// drop: every one of those paths returns from SlotPool.spawn leaving the row
// queued with nobody owning it). Nothing reclaims them: the in-flight dedup
// the evaluation loop and the manual spawn endpoint share
// (`status IN ('queued','running')`, loop.go) refuses to re-spawn the
// project, the orphan re-nudge scan excludes it (session_resume.go), the
// namespace in-flight admission count includes it (session_resume.go), and
// /api/v1/metrics reports it as `queued` — so the projects were unschedulable
// indefinitely and the queue read as live work.
//
// Threshold: queuedReapAgeMultiplier x tick_timeout (the Loop field wired by
// NewLoop/SetTickTimeout, falling back to the spawner's configured timeout).
// Older than that and the originating process is provably gone, or the spawn
// loop never ran — no config knob, by design.
//
// Like cleanDanglingOnStartup the reap is outcome-free (timeoutReapSQL): the
// outcome CHECK constraint only allows ('committed','dry_run','failed',
// 'timeout'), so stamping a 'queued_reaped'-style value would be rejected and
// silently leave the row queued. completed_at IS stamped (GAP-045) so the row
// is terminal for duration / failure-window math. projects.last_tick_completed
// is deliberately NOT bumped (unlike the dead-pid reap): this row never ran a
// tick, so faking a completion would delay the project's next spawn by a whole
// cooldown. Returns the number of rows reaped.
func (l *Loop) reapStaleQueuedRows() int {
	ctx := context.Background()
	tt := l.reapTickTimeout()
	if tt <= 0 {
		log.Printf("QUEUED: startup reap skipped — no usable tick timeout; queued rows left untouched")
		return 0
	}
	cutoff := l.clock().Now().Add(-queuedReapAgeMultiplier * tt)

	// Rows are consumed and CLOSED before any UPDATE: SQLite allows a single
	// writer, so an UPDATE issued while this SELECT still holds the pool's
	// only connection blocks forever (same contract as staleGatewayTicks).
	rows, err := l.db.QueryContext(ctx, staleQueuedRowsSQL, cutoff.Format(time.RFC3339))
	if err != nil {
		log.Printf("QUEUED: startup reap query failed: %v", err)
		return 0
	}
	type queuedTick struct{ id, project string }
	var stale []queuedTick
	for rows.Next() {
		var q queuedTick
		if err := rows.Scan(&q.id, &q.project); err != nil {
			continue
		}
		stale = append(stale, q)
	}
	rows.Close()

	if len(stale) == 0 {
		log.Printf("QUEUED: startup reap — no stale queued rows (threshold %v = %dx tick timeout %v)",
			queuedReapAgeMultiplier*tt, queuedReapAgeMultiplier, tt)
		return 0
	}

	var reaped int
	for _, q := range stale {
		if _, err := l.db.ExecContext(ctx,
			timeoutReapSQL, l.clock().Now().Format(time.RFC3339), q.id); err != nil {
			log.Printf("QUEUED: reaping tick %s (project %s): %v", q.id, q.project, err)
			continue
		}
		reaped++
		// SCHED-GAP-114 (S12 §8.2 item 3): the shared wave step, exactly as
		// cleanDanglingOnStartup runs it right after timeoutReapSQL. A
		// never-dispatched row has no worker rows, so this is normally a
		// no-op — it stays here so both reap paths share one contract.
		l.reapWaveAbandoned(ctx, q.id)
	}
	if reaped > 0 {
		log.Printf("QUEUED: reaped %d stale queued tick(s) never dispatched by the previous process (older than %v = %dx tick timeout %v)",
			reaped, queuedReapAgeMultiplier*tt, queuedReapAgeMultiplier, tt)
	}
	return reaped
}

// reapTickTimeout resolves the tick-timeout the queued-row reaper derives its
// age window from: the Loop field wired by NewLoop and SetTickTimeout, falling
// back to the spawner's own configured timeout (NewSpawner's default when the
// daemon never called SetTickTimeout). Zero means no usable window — the
// caller skips the reap rather than reaping everything.
func (l *Loop) reapTickTimeout() time.Duration {
	l.mu.RLock()
	defer l.mu.RUnlock()
	tt := l.tickTimeout
	if tt <= 0 && l.spawner != nil {
		tt = l.spawner.timeout
	}
	return tt
}

func (l *Loop) reapZombies() {
	ctx := context.Background()
	// SCHED-GAP-186: project_name rides along so a successful reap can
	// reconcile the SlotPool claim for that project (the DB row going
	// terminal here does not, by itself, free the in-process slot).
	rows, err := l.db.QueryContext(ctx,
		`SELECT id, pid, project_name FROM ticks WHERE status='running' AND pid > 0`)
	if err != nil {
		log.Printf("ZOMBIE: reaper query failed: %v", err)
		return
	}

	// Collect dead tick IDs first and close rows BEFORE issuing UPDATEs —
	// SQLite allows a single writer, and an UPDATE issued while this SELECT
	// still holds the pool's only connection blocks forever (pool deadlock).
	type zombieTick struct {
		id      string
		project string
	}
	var dead []zombieTick
	for rows.Next() {
		var id, project string
		var pid int
		if err := rows.Scan(&id, &pid, &project); err != nil {
			continue
		}
		if _, err := os.Stat(fmt.Sprintf("/proc/%d/stat", pid)); os.IsNotExist(err) {
			dead = append(dead, zombieTick{id: id, project: project})
		}
	}
	rows.Close()

	// SCHED-GAP-091: rows successfully reaped below get the zombie-reap
	// orphan stamp so a gateway drop that outlived a live daemon is also
	// resumable.
	reapedOrphans := make(map[string]string)

	var reaped int
	reapedProjects := make([]string, 0)
	for _, zt := range dead {
		id := zt.id
		// outcome stays unset — see the CHECK-constraint comment in
		// cleanDanglingOnStartup above; setting outcome here makes
		// SQLite reject the UPDATE and the zombie is never reaped.
		// completed_at IS stamped (GAP-045) — see timeoutReapSQL.
		if _, err := l.db.ExecContext(ctx,
			timeoutReapSQL, l.clock().Now().Format(time.RFC3339), id); err != nil {
			log.Printf("ZOMBIE: reaping tick %s: %v", id, err)
			continue
		}
		reaped++
		reapedProjects = append(reapedProjects, zt.project)
		reapedOrphans[id] = OrphanReasonZombieReap
		// SCHED-GAP-114 (S12 §8.2 item 3): same shared wave step as the
		// startup path — reaped wave tick → its worker rows go 'abandoned'.
		l.reapWaveAbandoned(ctx, id)
	}
	if reaped > 0 {
		log.Printf("ZOMBIE: reaped %d ticks (process died)", reaped)
	}

	// S-GAP-003: gateway ticks (pid=0) have no /proc entry — their liveness
	// signal is the spawn-loop heartbeat. A heartbeat older than
	// gatewayZombieMaxAge (or never written, with an equally old spawned_at)
	// means the daemon that owned the session is gone; reap exactly like
	// dead-pid ticks (status='timeout', outcome unset — CHECK constraint).
	var gwReaped int
	for _, gt := range l.staleGatewayTicks(ctx) {
		// SCHED-GAP-16985: same adopted-row branch as the startup reaper —
		// distinguishable reason code + escalation alert, fail-closed.
		if gt.adoptedAt != "" {
			if !l.reapAdoptedTick(ctx, gt.id, gt.project, gt.adoptedAt, "ZOMBIE") {
				continue
			}
		} else {
			if _, err := l.db.ExecContext(ctx,
				timeoutReapSQL, l.clock().Now().Format(time.RFC3339), gt.id); err != nil {
				log.Printf("ZOMBIE: reaping gateway tick %s: %v", gt.id, err)
				continue
			}
		}
		gwReaped++
		reapedProjects = append(reapedProjects, gt.project)
		reapedOrphans[gt.id] = OrphanReasonZombieReap
		// SCHED-GAP-114: gateway-drop wave ticks abandon their workers too.
		l.reapWaveAbandoned(ctx, gt.id)
	}
	if gwReaped > 0 {
		log.Printf("ZOMBIE: reaped %d gateway tick(s) (stale heartbeat)", gwReaped)
	}
	// SCHED-GAP-091: stamp all zombie-reaped rows (dead-pid + stale
	// heartbeat) as orphans — the resume scan re-nudges them on the next
	// gateway-health-return.
	for id, reason := range reapedOrphans {
		l.stampOrphaned(id, reason)
	}
	// SCHED-GAP-186: the DB rows are terminal, so any SlotPool claim the
	// spawn goroutine still holds for these projects (its session hung in
	// Wait() while the pid/heartbeat died — the 2026-09-19 hermes-dagger
	// wedge) must be dropped, or RunningSet() keeps reporting the project
	// as "already running" and the evaluation DEDUP skips it until a
	// daemon restart. releaseReaped is a no-op for claims already freed by
	// the goroutine's own deferred Release.
	l.slotPool.releaseReaped(reapedProjects)
}

// orphanedDispatchRowsSQL selects hand-outs still marked 'dispatched' whose
// tick is no longer running — the owner of the await is gone (a restart, a
// crash, or a tick that closed on timeout while the reply never arrived).
const orphanedDispatchRowsSQL = `
SELECT d.tick_id, d.lane, COALESCE(t.status, 'missing')
FROM tick_dispatch d
LEFT JOIN ticks t ON t.id = d.tick_id
WHERE d.state = 'dispatched'
  AND (t.id IS NULL OR t.status NOT IN ('running','queued'))`

// reapOrphanedDispatchRows closes hand-outs nobody is waiting for any more.
// A 'dispatched' row is a promise that someone holds the correlation id and
// will write the outcome; when the process that made that promise restarts,
// the promise is void and the row lies forever (measured 2026-11-04: the
// 05:53:34 dispatch stayed 'dispatched' across two restarts while its tick had
// already closed). The tick is the authority on whether work is in flight.
func (l *Loop) reapOrphanedDispatchRows() int {
	ctx := context.Background()
	rows, err := l.db.QueryContext(ctx, orphanedDispatchRowsSQL)
	if err != nil {
		log.Printf("DISPATCH: orphan sweep query failed: %v", err)
		return 0
	}
	type orphan struct{ tickID, lane, tickStatus string }
	var orphans []orphan
	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.tickID, &o.lane, &o.tickStatus); err != nil {
			continue
		}
		orphans = append(orphans, o)
	}
	rows.Close() // before any UPDATE: SQLite has a single writer

	var reaped int
	now := l.clock().Now().UTC().Format(time.RFC3339Nano)
	for _, o := range orphans {
		why := "dispatch abandoned: the awaiting process is gone (tick status " + o.tickStatus + ")"
		if _, err := l.db.ExecContext(ctx,
			`UPDATE tick_dispatch SET state = ?, error = ?, updated_at = ? WHERE tick_id = ? AND state = 'dispatched'`,
			"expired", why, now, o.tickID); err != nil {
			log.Printf("DISPATCH: reaping orphaned hand-out %s (lane %s): %v", o.tickID, o.lane, err)
			continue
		}
		reaped++
		log.Printf("DISPATCH: hand-out %s (lane %s) closed as expired — %s", o.tickID, o.lane, why)
	}
	if reaped == 0 {
		log.Printf("DISPATCH: orphan sweep — no abandoned hand-outs")
	}
	return reaped
}
