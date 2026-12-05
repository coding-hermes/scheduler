package scheduler

import (
	"log"
	"sort"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

// Pack runs the full multi-pool algorithm and returns selected projects.
// Falls back to flat single-pool packing when no namespaces exist (the caller
// is expected to short-circuit on NamespaceMode=false, but we also handle it
// here defensively). Projects with a nil NamespaceID or a namespace ID that
// does not exist (or is disabled) are NEVER silently dropped: they are
// flat-packed into the result with the remaining budget (Bane 2026-07-31 —
// "things are not running... allowing things to be assigned where they can't
// be without putting errors or having a fallback").
func (m *MultiPoolPacker) Pack(
	projects []database.Project,
	namespaces []database.Namespace,
	urgencyCalc *UrgencyCalculator,
	lastCompleted map[string]time.Time,
	running []string,
	now time.Time,
) PackResult {
	// Classify from the complete input roster BEFORE filtering admission or
	// namespace eligibility, including disabled satellite ownership evidence.
	classes := laneClasses(projects)

	// --- Fallback: no namespaces → flat single-pool mode ---
	runningSet := make(map[string]bool, len(running))
	for _, name := range running {
		runningSet[name] = true
	}
	if len(namespaces) == 0 {
		packed := m.packFlat(projects, urgencyCalc, lastCompleted, runningSet, m.allocator.budget, 0, now)
		return PackResult{Projects: packed, NamespaceTicks: nil}
	}

	// Phase 1 — allocation (already implemented by NamespaceAllocator).
	allocations := m.allocator.Allocate(namespaces)

	globalRunning := len(runningSet)
	globalSelected := 0

	// Per-namespace concurrency caps (Bane 2026-08-27): nsCapMap[nsID] =
	// max_concurrent (0 = unlimited), nsRunningMap[nsID] = already-running
	// ticks of that namespace (name-keyed running set resolved via
	// NamespaceID). Used by Phase-2 (local copy) and Phase-3 re-pack.
	nsCapMap := make(map[string]int, len(namespaces))
	nsRunningMap := make(map[string]int, len(namespaces))
	// SCHED-GAP-113 (S12 §6.2 admission layer): waveShed[nsID] = the
	// namespace is wave_enabled with wave_workers_cap > 0 (SCHED-GAP-17095:
	// the flag gates the shed — a wave-off namespace is never shed) AND has
	// a live wave (running tick with worker_count > 0) in flight. Selected
	// projects there run SERIAL (WaveSerial → WAVE_BUDGET: 0 at spawn); the
	// packer may still select them — this is a coarse tick-boundary shed,
	// not a block.
	waveShed := m.waveShedSet(namespaces)
	// SCHED-GAP-124: per-namespace admission mode map (namespace default;
	// per-project overrides resolve in admissionModeFor).
	nsModes := make(map[string]string, len(namespaces))
	for _, ns := range namespaces {
		nsModes[ns.ID] = ns.AdmissionMode
	}
	for _, ns := range namespaces {
		cap := ns.MaxConcurrent
		if cap < 0 {
			cap = 0
		}
		nsCapMap[ns.ID] = cap
		nsRunningMap[ns.ID] = 0
	}
	for name := range runningSet {
		for i := range projects {
			p := &projects[i]
			if p.Name == name && p.NamespaceID != nil {
				nsRunningMap[*p.NamespaceID]++
				break
			}
		}
	}

	type nsPackState struct {
		ns         database.Namespace
		alloc      int
		selected   []*ProjectUrgency
		queued     []*ProjectUrgency
		usedBudget int
		// demand (SCHED-GAP-1582): the sum of ENABLED project weights the
		// namespace carried into this pack — the raw demand the allocation
		// is measured against for the oversubscription verdict.
		demand int
		// SCHED-GAP-1614: roster is the held-eligible member names this
		// pass (the dedupe-signature basis); rotatedNames is what BeginPass
		// promoted to the front (rotation provenance, canonical order).
		// Both are read back when the holds are built after borrowing.
		roster       []string
		rotatedNames []string
	}
	states := make(map[string]*nsPackState)

	// SCHED-GAP-1582: budget holds — one entry per namespace whose enabled
	// demand exceeded its FINAL (post-borrowing) allocation. Collected just
	// before the result is built; recorded by the CALLER through the
	// SCHED-GAP-157 deferrals path — the packer never writes DB rows itself.
	var budgetHolds []nsHold

	// Namespaces that exist (enabled or not) — used to detect dangling refs.
	nsSet := make(map[string]bool, len(namespaces))
	for _, ns := range namespaces {
		nsSet[ns.ID] = true
	}

	// SCHED-GAP-1686 trigger clause: resolve each lane's project-family root
	// (following Parent links) and count enabled lanes per root, so the
	// cadence ceiling can exempt a lane that is its project's ONLY runnable
	// lane — deferring it would starve the project entirely. Computed over
	// the FULL project list (all namespaces, enabled and disabled) because a
	// project's family spans namespaces; a lane whose parent is absent from
	// the snapshot is its own root (mirrors database.BuildLaneTree).
	parentOf := make(map[string]string, len(projects))
	for _, p := range projects {
		parentOf[p.Name] = p.Parent
	}
	rootOf := make(map[string]string, len(projects))
	for name := range parentOf {
		rootOf[name] = projectRootName(name, parentOf)
	}
	enabledByRoot := make(map[string]int)
	for _, p := range projects {
		if p.Enabled {
			enabledByRoot[rootOf[p.Name]]++
		}
	}

	// --- Phase 2 — intra-namespace packing (per namespace) ---
	for _, ns := range namespaces {
		if !ns.Enabled {
			continue
		}
		alloc, ok := allocations[ns.ID]
		if !ok || alloc == 0 {
			continue
		}

		// SCHED-GAP-1614 fairness rotation: ask this namespace's hold state
		// which previously-held lanes lead this pass's candidate order. nil
		// result = no prior hold (or none eligible today) — order untouched.
		// The ring advances in EndPass below, once per held pass.
		var rotate []string
		rotatedPos := map[string]int{}

		// Filter projects belonging to this namespace.
		var nsProjects []database.Project
		for i := range projects {
			p := &projects[i]
			if !p.Enabled {
				continue
			}
			if p.NamespaceID != nil && *p.NamespaceID == ns.ID {
				// SCHED-GAP-066: budget-exhausted projects are never
				// packed. Checked AFTER the membership test so a blocked
				// project logs once per eval, not once per namespace.
				if m.budgetBlocked(p) != "" {
					continue
				}
				nsProjects = append(nsProjects, *p)
			}
		}
		if len(nsProjects) == 0 {
			states[ns.ID] = &nsPackState{ns: ns, alloc: alloc}
			continue
		}

		// Sum of all project weights in this namespace.
		totalWeightInNS := 0
		for _, p := range nsProjects {
			totalWeightInNS += p.Weight
		}
		if totalWeightInNS == 0 {
			totalWeightInNS = 1 // avoid div-by-zero
		}

		// Per-namespace concurrency cap (Bane 2026-08-27): a namespace with
		// max_concurrent > 0 may have at most that many ticks in flight.
		// Running counts were resolved once into nsRunningMap above (name-keyed
		// running set → NamespaceID); the per-cycle pack adds to the count as
		// it selects (len(st.selected)).
		nsRunning := nsRunningMap[ns.ID]
		nsCap := nsCapMap[ns.ID]

		// Compute urgency + effective weight for each project.
		scored := make([]ProjectUrgency, 0, len(nsProjects))
		// SCHED-GAP-1614: this namespace's held-eligible roster — every
		// enabled, budget-gate-passed member that entered the scoring loop.
		// It is the basis of the hold-event dedupe signature (rotation
		// varies the held subset every pass; the roster is what actually
		// changed when the situation changed) and of the escalator's
		// "held by budget" membership verdict.
		var members []string
		for _, p := range nsProjects {
			var lastTick *time.Time
			if lt, ok := lastCompleted[p.Name]; ok {
				lastTick = &lt
			}
			createdAt, _ := time.Parse(time.RFC3339, p.CreatedAt)
			urgency := urgencyCalc.ComputeUrgency(
				float64(p.Priority), p.DecayRate, now, lastTick, createdAt,
			)
			// SCHED-GAP-1686: track which boost (if any) set this lane's
			// urgency so the cadence ceiling can name the over-serving
			// mechanism when it defers the lane. Highest applicable tier wins
			// (each block is gated on urgency < tier, and the tiers are
			// strictly ordered starvation > pending > bump > organic).
			boostCause := BoostCauseOrganic
			// S-GAP-001 fairness: an eligible project whose last attempt is
			// older than its starvation window jumps the urgency queue so the
			// prio-10 cohort cannot starve it indefinitely. The boost is
			// monotonic in starvation age so the MOST-starved project sorts
			// first regardless of priority (reopen 2026-08-05).
			// SCHED-GAP-17023: a never-completed lane's boost is rate-limited
			// to once per starvationBoostRateWindow — the boost must not
			// re-assert on every pass against a reference clock nothing
			// advances (390-tick fixture-lane burn).
			if isStarving(p.CooldownS, p.ConsecutiveFailures, lastTick, createdAt, now) && urgency < starvationBoostUrgency &&
				m.boostLedger.allowStarvationBoost(p.Name, lastTick == nil, now) {
				age := starvationAge(lastTick, createdAt, now)
				urgency = starvationBoostUrgencyFor(age)
				boostCause = BoostCauseStarvation
				log.Printf("FAIRNESS: %s boosted (cooldown=%ds failures=%d window=%v starved=%v) — starvation guarantee",
					p.Name, p.CooldownS, p.ConsecutiveFailures, StarvationWindow(p.CooldownS), age)
			}
			// SCHED-GAP-019: a project with pending board tasks gets a
			// urgency boost below the starvation tier but far above organic
			// urgency, so freshly-pending work jumps the eligible queue.
			// Cooldown is NOT bypassed — the boost lives in the scoring loop
			// only; the cooldown checks below remain the sole gate.
			if m.pendingCounter != nil {
				if pending := m.pendingCounter.CountPending(p.Workdir); pending > 0 && urgency < pendingBoostUrgency {
					urgency = pendingBoostUrgencyFor(pending)
					boostCause = BoostCausePending
				}
			}
			// SCHED-GAP-107: active bump — the bump cooldown overrides the
			// stored value in the cooldown gates below, and the project gets
			// the bump urgency tier (same class as the pending-work boost).
			bumpCD := 0
			if p.BumpActive && p.BumpCooldownS > 0 {
				bumpCD = p.BumpCooldownS
				if urgency < bumpBoostUrgency {
					urgency = bumpBoostUrgency
					boostCause = BoostCauseBump
				}
			}

			urgency = cadenceAdjustedUrgency(urgency, p, m.cadenceRates[p.Name])

			effW := CalcEffectiveWeight(p.Weight, totalWeightInNS, alloc)
			scored = append(scored, ProjectUrgency{
				Project:         p,
				Urgency:         urgency,
				EffectiveWeight: effW,
				BumpCooldownS:   bumpCD,
				BoostCause:      boostCause,
			})
			members = append(members, p.Name)
		}

		// SCHED-GAP-1614: promote the previously-held lanes now that the
		// roster is known (the BeginPass answer is scoped to the members
		// that entered the scoring loop).
		rotate = m.holdStateFor(ns.ID).BeginPass(members)
		for i, name := range rotate {
			rotatedPos[name] = i
		}

		// Sort by urgency descending, then priority, then last-tick ASC.
		// SCHED-GAP-1614: when rotation is active, the promotion is the
		// PRIMARY key of this ONE sort — promoted lanes (in ring order)
		// lead, and the urgency cascade applies within each group. The
		// promotion cannot be a separate pre-sort: a following full
		// urgency sort would move every promoted lane straight back to
		// its urgency position (measured: pass 2 re-held the identical
		// set), which is exactly the defect this row closes.
		sort.SliceStable(scored, func(i, j int) bool {
			pi, iok := rotatedPos[scored[i].Project.Name]
			pj, jok := rotatedPos[scored[j].Project.Name]
			if iok && jok && pi != pj {
				return pi < pj // promoted: ring order
			}
			if iok != jok {
				return iok // promoted before non-promoted
			}
			if scored[i].Urgency != scored[j].Urgency {
				return scored[i].Urgency > scored[j].Urgency
			}
			if scored[i].Project.Priority != scored[j].Project.Priority {
				return scored[i].Project.Priority > scored[j].Project.Priority
			}
			// Older last-tick = higher priority.
			li, iOk := lastCompleted[scored[i].Project.Name]
			lj, jOk := lastCompleted[scored[j].Project.Name]
			if !iOk && jOk {
				return true
			}
			if iOk && !jOk {
				return false
			}
			if iOk && jOk {
				return li.Before(lj)
			}
			return scored[i].Project.Name < scored[j].Project.Name
		})

		// Greedy pack into namespace allocation.
		st := &nsPackState{ns: ns, alloc: alloc}
		// SCHED-GAP-1614: carry the roster and the rotation promotion into the
		// state so the hold build (after borrowing) can stamp them on the hold.
		st.roster = members
		st.rotatedNames = rotate
		// SCHED-GAP-1686: the namespace's cadence ceiling, computed once per
		// namespace from the enabled-lane roster (nsProjects) and the
		// trailing-window completed-tick count injected by the loop.
		impliedDemand := cadenceImpliedDemand(nsProjects, CadenceCeilingWindow)
		ceiling := cadenceCeilingFor(impliedDemand)
		tickCount := m.namespaceTickCounts[ns.ID]
		// ceilingArmed: the ceiling is enforced only when the loop injected
		// the trailing-window counts (nil map = fail-open, no ceiling — the
		// pre-SCHED-GAP-1686 behavior). An empty non-nil map is armed with
		// zero counts, so the ceiling still applies (the namespace has no
		// completed ticks in the window and may pack up to the ceiling).
		ceilingArmed := m.namespaceTickCounts != nil
		budgetRemaining := alloc
		for i := range scored {
			pu := &scored[i]

			// Never re-pack a project whose tick is already in flight
			// (mirror of packFlat — prevents duplicate concurrent ticks).
			if runningSet[pu.Project.Name] {
				continue
			}

			// Cooldown check (ADV-R03/G5: shared effectiveCooldown —
			// the bump value feeds cooldownS, so the bump, the
			// S-GAP-001 failure backoff, and the blackout multiplier
			// all apply in the one shared place; SCHED-GAP-1661: a
			// set+positive cooldown_pin_s outranks the (bumped)
			// cooldown base inside that shared predicate).
			//
			// SCHED-GAP-1666: the decision is taken through the ONE
			// shared admission predicate every slot-pool entry point
			// consults. The packer claims no bypass, so `gate.Defer`
			// is exactly the historical `now.Sub(lt) < cooldownDur`.
			if lt, ok := lastCompleted[pu.Project.Name]; ok {
				cd := pu.Project.CooldownS
				// SCHED-GAP-107: an active bump owns the effective cooldown.
				if pu.BumpCooldownS > 0 {
					cd = pu.BumpCooldownS
				}
				gate := effectiveCooldownGate(CooldownGateRequest{
					Project:             pu.Project.Name,
					CooldownS:           cd,
					CooldownPinS:        pu.Project.CooldownPinS,
					Priority:            float64(pu.Project.Priority),
					ConsecutiveFailures: pu.Project.ConsecutiveFailures,
					LastTickStatus:      pu.Project.LastTickStatus,
					LastCompleted:       &lt,
					Workdir:             pu.Project.Workdir,
					BoardOwnership:      pu.Project.BoardOwnership,
					BlackoutWindows:     m.blackoutWindows,
					Calculator:          urgencyCalc,
					// SCHED-GAP-17089: the host set + persistent streak the
					// tasks branch below and the predicate both read — the
					// selection gate's answer and the packers' are the one
					// shared admission decision.
					InfraFailed: m.hostFailureLanes[pu.Project.Name],
					InfraStreak: pu.Project.InfraStreak,
					// SCHED-GAP-17096: the lane's retry-soon state rides the
					// same shared predicate the loop mirror and every other
					// entry point consult.
					GatewayRetry: gatewayRetryEntry(m.gatewayRetries, pu.Project.Name),
				}, now)
				cooldownDur := gate.Cooldown
				if gate.SkipMode {
					continue // skip mode
				}
				// SCHED-GAP-17096: inside the gateway_rate_limited retry
				// window the lane is deferred on EVERY path (the gate's
				// pending verdict above defers cooldown-mode lanes at the
				// pin check below, but a tasks-waiver lane bypasses the
				// gate's wall-clock verdict here — the explicit guard keeps
				// the two modes identical).
				if gr, inRetry := m.gatewayRetries[pu.Project.Name]; inRetry && gatewayRetryPending(gr, now) {
					continue
				}
				// SCHED-GAP-124: tasks-mode admission — non-perpetual
				// pending board work waives the last-tick spacing,
				// but FailureBackoff still gates (SCHED-GAP-133).
				mode := admissionModeFor(pu.Project.AdmissionMode, nsIDOf(pu.Project), nsModes)
				if mode == database.AdmissionModeTasks && tasksAdmissionDue(pu.Project.Workdir, pu.Project.BoardOwnership) {
					// SCHED-GAP-214: after a FAILED tick the waiver stands
					// down — the lane paces on its full effective cooldown
					// (the shared predicate above), so a gateway outage
					// samples the lane once per cooldown instead of once
					// per eval. Every other status keeps the original
					// waiver semantics (SCHED-GAP-124 unchanged).
					// SCHED-GAP-17036: the failure's CAUSE discriminates
					// the pacing — a HOST-caused failure (gateway 503 /
					// tool-timeout signature) paces on the SHORT floor
					// instead; a work-signature failure keeps the full
					// cooldown. Absent from the set (lookup failed) fails
					// closed to the full cooldown.
					if lastTickStatusFailed(pu.Project.LastTickStatus) {
						if m.hostFailureLanes[pu.Project.Name] {
							// SCHED-GAP-17089: below the infra-retry cap the
							// cadence slot is NOT consumed at all — the lane
							// requeues at the next eval (no short floor, no
							// effective cooldown, no GAP-136 jitter). At/after
							// the cap it falls back to normal cadence: the
							// SCHED-GAP-17036 short floor.
							if !infraRequeueActive(m.hostFailureLanes[pu.Project.Name], pu.Project.InfraStreak) {
								if hostFailurePacingDeferred(lt, now) {
									noteFailureCausePacing(pu.Project.Name, hostFailurePacingFloor())
									continue // cap exceeded: short floor not elapsed
								}
							} else {
								noteInfraRequeue(pu.Project.Name, pu.Project.InfraStreak)
							}
						} else if now.Sub(lt) < cooldownDur {
							continue // post-failure cooldown not elapsed
						}
					}
					// NOOP-PACING: a lane that keeps completing with no
					// artifact of its own work is not "work-driven" — it is
					// spinning. N consecutive no-op ticks space the next
					// admission by cooldown_floor_s (doubling per tick, 8x cap),
					// so the 2-minute dry churn measured on task-router-foreman
					// (76 spawns/day, 63 dry_run) cannot continue. Any artifact
					// resets the streak to 0 and restores the plain waiver.
					if tasksNoopStreakDeferred(pu.Project.NoProgressTicks, pu.Project.CooldownFloorS, &lt, now) {
						noteNoopPacing(pu.Project.Name, pu.Project.NoProgressTicks,
							tasksNoopCooldown(pu.Project.NoProgressTicks, pu.Project.CooldownFloorS))
						continue // no-op cooldown not elapsed
					}
					// SCHED-GAP-133: only gate on FailureBackoff when the project
					// has actually failed repeatedly.
					if pu.Project.ConsecutiveFailures > 1 {
						if now.Sub(lt) < cooldownDur {
							continue // FailureBackoff not elapsed
						}
					}
					// SCHED-GAP-136: post-tick pacing floor — even a healthy
					// tasks-mode project waits pacing+jitter after ANY terminal
					// tick before re-admission (anti-herd spacing, Bane's
					// "don't spawn at 0ms" ruling).
					// SCHED-GAP-17089: an infra-requeued lane below the cap
					// skips the jitter floor too — the requeue admits at the
					// next eval, the cadence slot is not consumed.
					// SCHED-GAP-17096: a lane whose gateway_rate_limited window
					// is DUE skips the jitter floor too — the retry is due
					// now; a window-PENDING lane already continued above.
					if !infraRequeueActive(m.hostFailureLanes[pu.Project.Name], pu.Project.InfraStreak) &&
						!gatewayRetryDueIn(m.gatewayRetries, pu.Project.Name, now) &&
						tasksPacingDeferredJittered(&lt, now) {
						continue
					}
					// SCHED-GAP-1657: the stale-premise gate on the tasks-mode
					// waiver path — the board HAS open rows (the waiver fired)
					// but they are all stale pending rows whose commit_hash is
					// already present. Defer rather than dispatch a session to
					// re-discover it. `mode` is tasks here (the branch guard).
					if blocked, _ := stalePremiseBlocks(pu.Project.Name, pu.Project.Workdir,
						mode, pu.Project.BoardOwnership, ns.ReporterClass); blocked {
						continue
					}
					// SCHED-GAP-1658: the blocked-head gate on the same
					// waiver path — the open rows exist but NONE is a
					// takeable head: every pending row is
					// dependency-blocked or sibling-held. Stale keeps
					// priority; one reason per pass, no double-defer.
					if blocked, _ := premiseBlocks(pu.Project.Name, pu.Project.Workdir,
						mode, pu.Project.BoardOwnership, ns.ReporterClass); blocked {
						continue
					}
				} else {
					// SCHED-GAP-1655: a COOLDOWN-mode BUILDER lane whose
					// board holds no dispatchable row is deferred BEFORE
					// its pin is even consulted — the measured 261
					// zero-tool sessions/week this gate closes. The lane
					// keeps its selection (defer, not drop: no cooldown
					// consumed, no row, no session) and the next
					// evaluation re-checks the board. Reporter-class
					// lanes and tasks lanes are untouched (the deliverable
					// 3 exemption; the tasks branch above).
					//
					// Gate ordering note: the cooldown check below still
					// runs for gate-transparent lanes. For a gated lane
					// the board decision is the FIRST answer — "no work"
					// is true even when the pin has elapsed, so the lane
					// must not fall through to the pack. Logging is at
					// the same site as the decision (one board walk).
					if mode == database.AdmissionModeCooldown &&
						builderAdmissionBlocked(pu.Project.Name, pu.Project.Workdir, database.AdmissionModeCooldown, "") {
						noteBuilderNoWorkDeferral(pu.Project.Name, pu.Project.Workdir)
						continue
					}
					// SCHED-GAP-1656: the TASKS-mode half on this path — a
					// tasks builder lane whose own board was read and holds
					// no dispatchable row is deferred HERE, before its pin
					// is consulted, instead of dispatching a whole session
					// to discover the board is empty. Same board authority
					// as the 1655 gate above (one parser, one log line); a
					// namespace reporter_class="reporter" pin is honored
					// through ns.ReporterClass, so a declaratively-exempt
					// namespace keeps its timer cadence.
					if mode == database.AdmissionModeTasks &&
						tasksBuilderAdmissionBlocked(pu.Project.Name, pu.Project.Workdir, database.AdmissionModeTasks, pu.Project.BoardOwnership, ns.ReporterClass, m.waveShedDB, nil) {
						noteBuilderNoWorkDeferral(pu.Project.Name, pu.Project.Workdir)
						continue
					}
					// SCHED-GAP-1678: board-stasis gate (namespace-mode
					// mirror of packer.go's flat path) — a cooldown-mode
					// BUILDER lane whose board file has not changed since
					// its previous completed tick is excluded, before its
					// pin is even consulted for the pack. Same conjunction
					// as the 1655 gate above; one os.Stat, no git battery.
					if blocked, _ := boardStasisBlocks(m.boardStasisGate, pu.Project.Name, pu.Project.Workdir,
						database.AdmissionModeCooldown, pu.Project.LastTickStatus, ""); blocked {
						continue
					}
					// SCHED-GAP-1657: the stale-premise gate's cooldown-mode
					// half (and tasks-mode-without-waiver, a no-op here — a
					// board with no open rows has no stale pending rows either).
					// After the no-work and board-stasis gates; strictly
					// downstream of the pin. A board read, no git ops.
					if blocked, _ := stalePremiseBlocks(pu.Project.Name, pu.Project.Workdir,
						mode, pu.Project.BoardOwnership, ns.ReporterClass); blocked {
						continue
					}
					// SCHED-GAP-1658: the blocked-head gate's cooldown-mode
					// half (same tasks-without-waiver no-op) — every pending
					// row dependency-blocked or sibling-held. After stale
					// (stale keeps priority); one board read, no git ops,
					// one reason per pass.
					if blocked, _ := premiseBlocks(pu.Project.Name, pu.Project.Workdir,
						mode, pu.Project.BoardOwnership, ns.ReporterClass); blocked {
						continue
					}
					// SCHED-GAP-1666: the shared gate's wall-clock verdict
					// (identical arithmetic to the historical comparison).
					if gate.Defer {
						continue
					}
				}
			}

			// Concurrency cap check (global across all namespaces).
			if globalRunning+globalSelected >= m.maxConcurrent {
				break
			}
			// Per-namespace concurrency cap (Bane 2026-08-27): 0 = unlimited.
			if nsCap > 0 && nsRunning+len(st.selected) >= nsCap {
				break
			}

			// SCHED-GAP-1686: per-namespace cadence ceiling — an ADDITIONAL
			// deferral reason placed AFTER the cooldown/board gates (so it only
			// defers a lane that would otherwise pack) and BEFORE the budget/
			// concurrency checks. It never consumes cooldown: a deferred lane
			// is simply not packed this cycle. The check is a hard cap —
			// tickCount (the trailing 24h) plus the lanes already selected this
			// cycle must stay under the ceiling, so the namespace can never
			// push its rolling-window consumption past it. The trigger clause
			// exempts a lane that is its project's ONLY runnable lane:
			// deferring it would starve the project entirely.
			if ceilingArmed && enabledByRoot[rootOf[pu.Project.Name]] > 1 &&
				cadenceCeilingDefers(tickCount, len(st.selected), ceiling) {
				log.Printf("CEILING: ns=%s lane=%s deferred — cadence ceiling (ticks=%d + selected=%d >= %v), boost=%s",
					ns.ID, pu.Project.Name, tickCount, len(st.selected), ceiling, pu.BoostCause)
				continue
			}

			// Budget check.
			if pu.EffectiveWeight > budgetRemaining {
				st.queued = append(st.queued, pu)
				continue
			}

			st.selected = append(st.selected, pu)
			budgetRemaining -= pu.EffectiveWeight
			globalSelected++
		}
		// Any remaining items (after budget/concurrency break) go to queued.
		for i := range scored {
			pu := &scored[i]
			// Running projects must not be queued either (no re-pack by borrowing).
			if runningSet[pu.Project.Name] {
				continue
			}
			if !puInList(pu, st.selected) && !puInList(pu, st.queued) {
				// SCHED-GAP-1686: a lane deferred by the cadence ceiling at
				// selection must not be re-admitted by BORROWED budget
				// (mirror of the cooldown/board no-queue checks below). QUIET:
				// the CEILING log is the selection site's job — a lane refused
				// there reaches this mirror too and must not be counted twice.
				if ceilingArmed && enabledByRoot[rootOf[pu.Project.Name]] > 1 &&
					cadenceCeilingDefers(tickCount, len(st.selected), ceiling) {
					continue // ceiling skip — not queued
				}
				// Check if it was skipped by cooldown — those are NOT queued.
				if lt, ok := lastCompleted[pu.Project.Name]; ok {
					cd := pu.Project.CooldownS
					// SCHED-GAP-107: an active bump owns the effective cooldown.
					if pu.BumpCooldownS > 0 {
						cd = pu.BumpCooldownS
					}
					// ADV-R03/G5: same shared predicate as the selection
					// gate above — a project the packer would skip must
					// not be queued either. SCHED-GAP-1661: the pin rides
					// in (pu.Project.CooldownPinS) so the queued check
					// stays identical to the selection gate.
					// SCHED-GAP-1666: taken through the ONE shared
					// admission predicate; the packer claims no bypass.
					gate := effectiveCooldownGate(CooldownGateRequest{
						Project:             pu.Project.Name,
						CooldownS:           cd,
						CooldownPinS:        pu.Project.CooldownPinS,
						Priority:            float64(pu.Project.Priority),
						ConsecutiveFailures: pu.Project.ConsecutiveFailures,
						LastTickStatus:      pu.Project.LastTickStatus,
						LastCompleted:       &lt,
						Workdir:             pu.Project.Workdir,
						BoardOwnership:      pu.Project.BoardOwnership,
						BlackoutWindows:     m.blackoutWindows,
						Calculator:          urgencyCalc,
						// SCHED-GAP-17089: the queue mirror follows the
						// same shared predicate as the selection gate —
						// an infra-requeued lane below the cap is not
						// queued-blocked by its cooldown either.
						InfraFailed: m.hostFailureLanes[pu.Project.Name],
						InfraStreak: pu.Project.InfraStreak,
						// SCHED-GAP-17096: the queued mirror rides the same
						// retry-soon state — a window-pending lane is not
						// queued for borrowing either (the gate defers it).
						GatewayRetry: gatewayRetryEntry(m.gatewayRetries, pu.Project.Name),
					}, now)
					if gate.SkipMode {
						continue // skip mode — not queued
					}
					// SCHED-GAP-1655: a cooldown-mode BUILDER lane the
					// selection gate deferred on its empty board is not
					// queued for borrowing either — borrowed budget must
					// not re-admit a lane the board said has no work.
					// Same conjunction as the selection gate: the tasks
					// branch above never queues here untouched, and a
					// reporter-class lane is exempt by the gate itself.
					if effectiveAdmissionModeFor(pu.Project, nsModes) == database.AdmissionModeCooldown &&
						builderAdmissionBlocked(pu.Project.Name, pu.Project.Workdir, database.AdmissionModeCooldown, "") {
						continue // no-work skip — not queued
					}
					// SCHED-GAP-1656: the tasks-mode mirror of the 1655
					// queued check — a tasks builder lane the selection gate
					// deferred on its drained board must not be re-admitted
					// by BORROWED budget either. Same conjunction as the
					// selection gate above.
					if effectiveAdmissionModeFor(pu.Project, nsModes) == database.AdmissionModeTasks &&
						tasksBuilderAdmissionBlocked(pu.Project.Name, pu.Project.Workdir, database.AdmissionModeTasks, pu.Project.BoardOwnership, st.ns.ReporterClass, m.waveShedDB, nil) {
						continue // no-work skip — not queued
					}
					// SCHED-GAP-1678: the same board-stasis conjunction as
					// the selection gate — a lane the gate excluded on a
					// stale board must not be re-admitted by BORROWED
					// budget (mirror of the 1655 no-work queued check).
					// QUIET: the skip counter/log are the selection site's
					// job — a lane refused at selection reaches this mirror
					// too, and the noting wrapper would count it twice.
					if blocked, _ := boardStasisBlockedQuiet(m.boardStasisGate, pu.Project.Name, pu.Project.Workdir,
						database.AdmissionModeCooldown, pu.Project.LastTickStatus, ""); blocked {
						continue // board-unchanged skip — not queued
					}
					// SCHED-GAP-1657: the stale-premise quiet mirror — a lane the
					// selection gate deferred on its all-stale pending rows must
					// not be re-admitted by BORROWED budget either.
					if blocked, _ := stalePremiseBlockedQuiet(pu.Project.Name, pu.Project.Workdir,
						effectiveAdmissionModeFor(pu.Project, nsModes), pu.Project.BoardOwnership, st.ns.ReporterClass); blocked {
						continue // stale-premise skip — not queued
					}
					// SCHED-GAP-1658: the blocked-head quiet mirror — a lane
					// deferred on its all-blocked/all-held pending rows must
					// not be re-admitted by BORROWED budget either. QUIET:
					// the skip log is the selection site's job.
					if blocked, _, _ := premiseBlockedQuiet(pu.Project.Name, pu.Project.Workdir,
						effectiveAdmissionModeFor(pu.Project, nsModes), pu.Project.BoardOwnership, st.ns.ReporterClass); blocked {
						continue // blocked-head skip — not queued
					}
					// SCHED-GAP-1666: the shared gate's wall-clock verdict.
					if gate.Defer {
						continue // cooldown-skip, not queued
					}
				}
				st.queued = append(st.queued, pu)
			}
		}

		st.usedBudget = alloc - budgetRemaining
		st.demand = 0
		for _, p := range nsProjects {
			st.demand += p.Weight
		}
		states[ns.ID] = st
	}

	// --- Phase 3 — borrowing ---
	selectedBudget := make(map[string]int, len(states))
	queuedJobs := make(map[string][]*ProjectUrgency, len(states))
	for id, st := range states {
		selectedBudget[id] = st.usedBudget
		queuedJobs[id] = st.queued
	}

	borrower := NewBorrowingEngine()
	newAllocations := borrower.Borrow(allocations, namespaces, queuedJobs, selectedBudget)

	// Re-pack borrowers that received extra budget.
	lentMap := make(map[string]int)   // how much each ns lent
	borrowMap := make(map[string]int) // how much each ns borrowed
	for id, oldAlloc := range allocations {
		newAlloc := newAllocations[id]
		if newAlloc > oldAlloc {
			borrowMap[id] = newAlloc - oldAlloc
		} else if newAlloc < oldAlloc {
			lentMap[id] = oldAlloc - newAlloc
		}
	}

	for id, st := range states {
		extra := borrowMap[id]
		if extra <= 0 {
			continue
		}
		newAlloc := newAllocations[id]
		budgetRemaining := newAlloc - st.usedBudget
		if budgetRemaining < 0 {
			budgetRemaining = 0
		}

		// Re-pack queued jobs with the new allocation.
		var stillQueued []*ProjectUrgency
		totalWeightInNS := 0
		for _, pu := range st.queued {
			totalWeightInNS += pu.Project.Weight
		}
		if totalWeightInNS == 0 && len(st.queued) > 0 {
			totalWeightInNS = 1
		}

		for _, pu := range st.queued {
			// Running projects must not be re-packed with borrowed budget.
			if runningSet[pu.Project.Name] {
				continue
			}
			// Recalculate effective weight with the new (larger) allocation.
			effW := CalcEffectiveWeight(pu.Project.Weight, totalWeightInNS+sumSelectedWeights(st.selected), newAlloc)
			pu.EffectiveWeight = effW

			if globalRunning+globalSelected >= m.maxConcurrent {
				stillQueued = append(stillQueued, pu)
				continue
			}
			// Per-namespace cap in the borrow re-pack (Bane 2026-08-27):
			// borrowed budget must not exceed the namespace's concurrency cap.
			if cap := nsCapMap[id]; cap > 0 && nsRunningMap[id]+len(st.selected) >= cap {
				stillQueued = append(stillQueued, pu)
				continue
			}
			if pu.EffectiveWeight > budgetRemaining {
				stillQueued = append(stillQueued, pu)
				continue
			}
			st.selected = append(st.selected, pu)
			budgetRemaining -= pu.EffectiveWeight
			globalSelected++
		}
		st.queued = stillQueued
		st.alloc = newAlloc
		st.usedBudget = newAlloc - budgetRemaining
	}

	// Update allocations that were lent (for NamespaceTicks reporting).
	for id, st := range states {
		if lent, ok := lentMap[id]; ok && lent > 0 {
			// Lender's effective allocation is reduced for reporting.
			st.alloc = newAllocations[id]
		}
	}

	// --- Build PackResult ---
	result := PackResult{
		Projects:       make([]PackedProject, 0),
		NamespaceTicks: make([]NamespaceTickData, 0, len(states)),
	}

	// SCHED-GAP-1582: the oversubscription verdict is taken HERE — after
	// Phase-3 borrowing — because a namespace that borrowed enough budget
	// to place its queued work is NOT over-committed; only the surplus
	// still queued against the FINAL allocation is held.
	//
	// SCHED-GAP-1614: each hold feeds its namespace's hold state — the
	// rotation ring advances by the held set (EndPass, one step per held
	// pass) and the dedupe memory records the hold (NoteHold), whose
	// verdict rides the hold as Emit so the caller emits the HIGH event on
	// STATE CHANGE only. Rotation provenance (which promoted lanes are in
	// this hold) is stamped for the log/deferral/event surfaces. A
	// namespace seen NOT held is noted so a later re-hold is a fresh
	// enter (re-emit).
	for id, st := range states {
		h := newNsHold(id, st.demand, newAllocations[id], st.queued, st.roster...)
		if h.over() <= 0 {
			m.holdStateFor(id).NoteNoHold()
			continue
		}
		var rotatedHeld []string
		if len(st.rotatedNames) > 0 {
			heldSet := make(map[string]bool, len(h.held))
			for _, pu := range h.held {
				heldSet[pu.Project.Name] = true
			}
			for _, n := range st.rotatedNames {
				if heldSet[n] {
					rotatedHeld = append(rotatedHeld, n)
				}
			}
		}
		h.rotated = len(rotatedHeld) > 0
		h.rotatedNames = rotatedHeld
		hs := m.holdStateFor(id)
		hs.EndPass(h.heldNames())
		h.emit = hs.NoteHold(h)
		budgetHolds = append(budgetHolds, h)
	}

	for _, ns := range namespaces {
		st, ok := states[ns.ID]
		if !ok {
			continue
		}
		for _, pu := range st.selected {
			result.Projects = append(result.Projects, PackedProject{
				LaneClass:        classes[pu.Project.Name],
				Name:             pu.Project.Name,
				Priority:         float64(pu.Project.Priority),
				Weight:           pu.EffectiveWeight,
				Urgency:          pu.Urgency,
				Workdir:          pu.Project.Workdir,
				RepoURL:          pu.Project.RepoURL,
				Command:          pu.Project.Command,
				Model:            pu.Project.Model,
				Provider:         pu.Project.Provider,
				FallbackModel:    pu.Project.FallbackModel,
				FallbackProvider: pu.Project.FallbackProvider,
				NoGlobalFallback: pu.Project.NoGlobalFallback,
				ModelChain:       pu.Project.ModelChain,
				IdleModel:        pu.Project.IdleModel,
				IdleProvider:     pu.Project.IdleProvider,
				WorkerModel:      pu.Project.WorkerModel,
				WorkerProvider:   pu.Project.WorkerProvider,
				GatewayKey:       pu.Project.GatewayKey,
				Deliver:          pu.Project.Deliver,
				DeliverMode:      pu.Project.DeliverMode,
				Prompt:           pu.Project.Prompt,
				PromptMode:       pu.Project.PromptMode,
				NamespacePrompt:  ns.DefaultPrompt,
				NamespaceChain:   ns.ModelChain,
				// SCHED-GAP-111: thread the namespace id for
				// effectiveTickTimeout in the spawn path.
				NamespaceID: ns.ID,
				// SCHED-GAP-113: a namespace in wave-shed still gets its
				// projects packed — serially (WAVE_BUDGET: 0 at spawn).
				WaveSerial: waveShed[ns.ID],
			})
		}
		result.NamespaceTicks = append(result.NamespaceTicks, NamespaceTickData{
			NamespaceID: ns.ID,
			Allocated:   newAllocations[ns.ID],
			Used:        st.usedBudget,
			Borrowed:    borrowMap[ns.ID],
			Lent:        lentMap[ns.ID],
			JobCount:    len(st.selected),
			// SCHED-GAP-1582: demand vs final allocation — the two
			// columns that make an oversubscribed namespace explicit
			// on the utilization history.
			Demand:        st.demand,
			Overcommitted: oversubscription(st.demand, newAllocations[ns.ID]),
		})
	}
	result.BudgetHolds = budgetHolds

	// --- Phase 4 — unassigned projects must NEVER be silently dropped ---
	// Projects with nil NamespaceID or a namespace ID that doesn't exist (or
	// is disabled) fall through the per-namespace filter above. Pack them flat
	// with whatever budget remains, and log loudly when it happens.
	selectedNames := make(map[string]bool, len(result.Projects))
	for _, p := range result.Projects {
		selectedNames[p.Name] = true
	}
	var unassigned []database.Project
	for i := range projects {
		p := &projects[i]
		if !p.Enabled {
			continue
		}
		// SCHED-GAP-066: budget-exhausted projects are never packed.
		if m.budgetBlocked(p) != "" {
			continue
		}
		if selectedNames[p.Name] {
			continue
		}
		if p.NamespaceID == nil || !nsSet[*p.NamespaceID] {
			unassigned = append(unassigned, *p)
		}
	}
	if len(unassigned) > 0 {
		// Budget remaining = global budget minus what namespaces consumed.
		usedGlobal := 0
		for _, st := range states {
			usedGlobal += st.usedBudget
		}
		remainingBudget := m.allocator.budget - usedGlobal
		if remainingBudget < 0 {
			remainingBudget = 0
		}
		flat := m.packFlat(unassigned, urgencyCalc, lastCompleted, runningSet,
			remainingBudget, globalSelected, now)
		// The unassigned subset may omit an owner's disabled/namespaced
		// satellites. Retain the class from the complete production roster.
		for i := range flat {
			flat[i].LaneClass = classes[flat[i].Name]
		}
		result.Projects = append(result.Projects, flat...)
		if len(flat) < len(unassigned) {
			var dropped []string
			picked := make(map[string]bool, len(flat))
			for _, p := range flat {
				picked[p.Name] = true
			}
			for _, p := range unassigned {
				if !picked[p.Name] {
					dropped = append(dropped, p.Name)
				}
			}
			log.Printf("NS-UNASSIGNED: %d project(s) with nil/unknown namespace, "+
				"packed %d, DROPPED %v (budget/concurrency exhausted) — "+
				"assign them to a namespace or raise budget", len(unassigned), len(flat), dropped)
		} else {
			log.Printf("NS-UNASSIGNED: %d project(s) with nil/unknown namespace "+
				"flat-packed into result: %v", len(unassigned), flatNames(flat))
		}
	}

	return result
}

func flatNames(ps []PackedProject) []string {
	names := make([]string, 0, len(ps))
	for _, p := range ps {
		names = append(names, p.Name)
	}
	return names
}
