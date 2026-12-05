package scheduler

import (
	"context"
	"database/sql"
	"log"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/coding-hermes/scheduler/internal/config"
	"github.com/coding-hermes/scheduler/internal/database"
)

// ProjectUrgency holds a project along with its computed urgency and effective
// weight within a namespace. It is the unit of work passed between the
// intra-namespace packer and the borrowing engine.
type ProjectUrgency struct {
	Project         database.Project
	Urgency         float64
	EffectiveWeight int
	// BumpCooldownS, when > 0 (SCHED-GAP-107), is the active bump cooldown
	// that overrides Project.CooldownS in the cooldown gates.
	BumpCooldownS int
	// BoostCause (SCHED-GAP-1686) records which urgency boost set the lane's
	// urgency in the scoring loop — one of BoostCauseStarvation /
	// BoostCausePending / BoostCauseBump / BoostCauseOrganic. The cadence
	// ceiling names it when it defers the lane, so the over-serving mechanism
	// is visible rather than inferred from a tick census.
	BoostCause string
}

// NamespaceTickData holds per-namespace utilization for a single evaluation
// cycle. It mirrors database.NamespaceTick but is a plain value type the
// packer produces without touching the DB.
type NamespaceTickData struct {
	NamespaceID string
	Allocated   int
	Used        int // sum of effective weights of selected projects
	Borrowed    int
	Lent        int
	JobCount    int
	// Demand (SCHED-GAP-1582): the sum of ENABLED project weights the
	// namespace carried into this pack. 0 = the namespace was not packed
	// this cycle (no candidates / allocation 0), so no demand was measured.
	// Oversubscription is demand > Allocated; Overcommitted is the surplus
	// that was HELD (queued, recorded via the deferrals path) rather than
	// placed by the fair-share rescale.
	Demand        int
	Overcommitted int
}

// PackResult holds the packing outcome.
type PackResult struct {
	Projects       []PackedProject     // selected projects across all namespaces
	NamespaceTicks []NamespaceTickData // per-namespace stats for recording
	// BudgetHolds (SCHED-GAP-1582): one entry per namespace whose demand
	// exceeded its allocation this cycle, with the candidates the greedy
	// pack queued because they did not fit. Empty = nothing was held.
	// The caller (Loop.evaluate) records these through the existing
	// deferrals path and emits the event; the packer itself owns neither.
	BudgetHolds []nsHold
}

// ---------------------------------------------------------------------------
// MultiPoolPacker
// ---------------------------------------------------------------------------

// MultiPoolPacker implements the multi-namespace scheduling algorithm
// (S07 §4.1 Phases 2–3). It takes a set of projects + namespaces, runs
// per-namespace greedy packing, delegates idle-capacity redistribution to
// BorrowingEngine, and returns the selected projects + per-namespace stats.
//
// When no namespaces exist (or namespace mode is disabled) it falls back to
// the flat single-pool Packer.Pick method.
type MultiPoolPacker struct {
	allocator       *NamespaceAllocator
	maxConcurrent   int
	blackoutWindows []config.BlackoutWindow
	pendingCounter  *PendingTaskCounter
	// budgetGate, when non-nil, excludes budget-exhausted projects from
	// selection (SCHED-GAP-066). Installed per evaluation cycle by the loop;
	// nil = no budget enforcement (tests, spend-query failure fail-open).
	budgetGate BudgetGate
	// cadenceRates is a trailing-window achieved runs/day snapshot keyed by
	// lane. nil/absent entries read as zero; only lanes with a configured
	// effective target consume it.
	cadenceRates map[string]float64
	// waveShedDB, when non-nil, backs the per-cycle wave-shed scan
	// (SCHED-GAP-113, S12 §6.2 admission layer). Installed per evaluation
	// cycle by the loop via SetWaveShedDB; nil (tests, tooling) = shed
	// scanning disabled, packing byte-identical to pre-SCHED-GAP-113.
	waveShedDB *sql.DB
	// boardStasisGate is the SCHED-GAP-1678 spawn gate, installed per
	// evaluation pass by the loop. nil = gate transparent.
	boardStasisGate *BoardStasisGate
	// namespaceTickCounts (SCHED-GAP-1686) is the trailing-window completed
	// tick count per namespace, installed per evaluation by the loop. nil or
	// an absent entry reads as zero, so the cadence ceiling is a no-op until
	// the loop arms it (fail-open: a broken count query never halts packing).
	namespaceTickCounts map[string]int

	// holdState (SCHED-GAP-1614) is each namespace's budget-hold memory:
	// the fairness-rotation cursor and the hold-event dedupe signature.
	// Keyed by namespace ID; entries persist for the packer's life so
	// rotation and dedupe survive across evaluation cycles. Guarded by
	// holdMu (Pack can be called concurrently in tests).
	holdState map[string]*NamespaceHoldState
	holdMu    sync.Mutex

	// hostFailureLanes (SCHED-GAP-17036) is the set of lanes whose last
	// tick failed with a HOST-caused signature (gateway 503 / tool
	// timeout), installed per evaluation cycle by the loop via
	// SetHostFailureLanes. Those lanes pace on the SHORT post-failure
	// floor instead of their full effective cooldown; a lane absent from
	// the map (work-caused, or the signature lookup failed) keeps the
	// pre-17036 full-cooldown stand-down. nil/absent = fail closed.
	hostFailureLanes map[string]bool

	// gatewayRetries (SCHED-GAP-17096) is per-lane gateway_rate_limited
	// retry-soon state, installed per evaluation cycle by the loop via
	// SetGatewayRateLimitedRetries — the same per-cycle injection pattern
	// as hostFailureLanes (the packer is deliberately DB-less). A lane
	// present here whose window is PENDING is deferred on every selection
	// path; whose window is DUE is admitted ahead of its cadence. nil =
	// fail closed: normal cadence everywhere.
	gatewayRetries map[string]gatewayRateLimitedRetry

	// boostLedger (SCHED-GAP-17023) rate-limits the zero-completion
	// FAIRNESS boost to one grant per starvationBoostRateWindow, shared by
	// the namespace path, packFlat and FlatFallback (the throwaway flat
	// packer borrows this ledger). Persists for the packer's life; nil =
	// fail-open (no rate limit).
	boostLedger *starvationBoostLedger
}

// NewMultiPoolPacker creates a packer with the given global budget and
// concurrency cap. The pending-task counter defaults to the package-level
// shared instance so existing call sites keep working unchanged. A 0/negative
// budget normalizes to the documented default of 100 (SCHED-GAP-1582: budget
// 0 / unset must behave as the default, not as "hold everything" — with 0 the
// allocator would hand every namespace 0 and the pack would hold the fleet).
func NewMultiPoolPacker(budget, maxConcurrent int, blackoutWindows []config.BlackoutWindow) *MultiPoolPacker {
	if budget < 1 {
		budget = 100
	}
	return &MultiPoolPacker{
		allocator:       NewNamespaceAllocator(budget),
		maxConcurrent:   maxConcurrent,
		blackoutWindows: blackoutWindows,
		pendingCounter:  defaultPendingCounter,
		holdState:       make(map[string]*NamespaceHoldState),
		boostLedger:     newStarvationBoostLedger(),
	}
}

// holdStateFor returns the per-namespace hold state for nsID, creating it on
// first use (SCHED-GAP-1614). Never nil.
func (m *MultiPoolPacker) holdStateFor(nsID string) *NamespaceHoldState {
	m.holdMu.Lock()
	defer m.holdMu.Unlock()
	if m.holdState == nil {
		m.holdState = make(map[string]*NamespaceHoldState)
	}
	st, ok := m.holdState[nsID]
	if !ok {
		st = NewNamespaceHoldState()
		m.holdState[nsID] = st
	}
	return st
}

// heldByProject (SCHED-GAP-1614) renders the CURRENT in-hold view for the
// escalator (SCHED-GAP-1614 item 3): one entry per namespace that is in
// budget-hold as of the latest Pack — the structured mirror of
// NamespaceHoldState's last NoteHold (demand/alloc/roster, heldByProject
// reads only). A namespace not in the map was last seen NOT held.
func (m *MultiPoolPacker) heldByProject() map[string]BudgetHoldView {
	m.holdMu.Lock()
	defer m.holdMu.Unlock()
	out := make(map[string]BudgetHoldView, len(m.holdState))
	for nsID, st := range m.holdState {
		if !st.inHold {
			continue
		}
		out[nsID] = BudgetHoldView{
			NamespaceID: nsID,
			Demand:      st.lastDemand,
			Alloc:       st.lastAlloc,
			Members:     append([]string(nil), st.lastMembers...),
		}
	}
	return out
}

// BudgetHoldView is the cross-file view of one namespace's CURRENT budget
// hold (SCHED-GAP-1614 item 3): what the alert escalator needs to know to
// reconcile a starved escalation with the hold. demand/alloc are the last
// hold's arithmetic; members is the held-eligible roster in canonical order.
// The struct is mirror-only — the packer's hold state stays the single
// source of truth, mutated by NoteHold/NoteNoHold.
type BudgetHoldView struct {
	NamespaceID string
	Demand      int
	Alloc       int
	Members     []string
}

// Held (SCHED-GAP-1614 item 3) reports whether lane is currently held by
// budget in this view's namespace: the roster is the held-eligible set, so
// membership is the verdict.
func (v BudgetHoldView) Held(lane string) bool {
	for _, m := range v.Members {
		if m == lane {
			return true
		}
	}
	return false
}

// SetPendingCounter overrides the pending-task counter (for tests).
func (m *MultiPoolPacker) SetPendingCounter(c *PendingTaskCounter) {
	m.pendingCounter = c
}

// SetBudgetGate installs the per-cycle budget gate (SCHED-GAP-066). Pass nil
// to disable budget enforcement.
func (m *MultiPoolPacker) SetBudgetGate(g BudgetGate) {
	m.budgetGate = g
}

// SetCadenceRates installs the achieved runs/day snapshot for one evaluation.
func (m *MultiPoolPacker) SetCadenceRates(rates map[string]float64) {
	m.cadenceRates = rates
}

// SetBoardStasisGate installs the SCHED-GAP-1678 board-stasis gate for this
// evaluation pass. Pass nil to make the gate transparent.
func (m *MultiPoolPacker) SetBoardStasisGate(g *BoardStasisGate) {
	m.boardStasisGate = g
}

// SetNamespaceTickCounts installs the trailing-window completed-tick counts
// per namespace for one evaluation (SCHED-GAP-1686). Pass nil (or leave
// unset — tests, tooling) to disable the cadence ceiling entirely: no
// namespace is ever deferred on it, matching pre-SCHED-GAP-1686 behavior.
func (m *MultiPoolPacker) SetNamespaceTickCounts(counts map[string]int) {
	m.namespaceTickCounts = counts
}

// SetHostFailureLanes installs the SCHED-GAP-17036 host-caused failure set
// for ONE evaluation cycle (see the field doc). The packer is deliberately
// DB-less at construction; the set rides the same per-cycle injection
// pattern as SetWaveShedDB. Pass nil (or leave unset — tests, tooling) to
// fail closed: every failed lane keeps its full effective cooldown.
func (m *MultiPoolPacker) SetHostFailureLanes(lanes map[string]bool) {
	m.hostFailureLanes = lanes
}

// SetGatewayRateLimitedRetries installs the SCHED-GAP-17096 retry-soon
// state (per-lane gateway_rate_limited retry windows) for ONE evaluation
// cycle — the same per-cycle injection pattern as SetHostFailureLanes
// (the packer is deliberately DB-less; its inputs arrive per call). Pass
// nil (or leave unset — tests, tooling) to fail closed: every rate-limited
// deferral keeps its pre-17096 normal-cadence pacing.
func (m *MultiPoolPacker) SetGatewayRateLimitedRetries(retries map[string]gatewayRateLimitedRetry) {
	m.gatewayRetries = retries
}

// SetWaveShedDB installs the DB handle used for the SCHED-GAP-113 wave-shed
// scan (S12 §6.2 admission layer) for ONE evaluation cycle. The packer is
// deliberately DB-less at construction (its inputs arrive per call); the
// shed scan rides the same per-cycle injection pattern as SetBudgetGate.
// Pass nil (or leave unset — tests, tooling) to disable shed scanning
// entirely: no namespace is ever marked WaveSerial and packing is
// byte-identical to pre-SCHED-GAP-113 behavior.
func (m *MultiPoolPacker) SetWaveShedDB(db *sql.DB) {
	m.waveShedDB = db
}

// waveShedSet resolves the per-cycle wave-shed set (SCHED-GAP-113). nil DB
// (shed disabled) or no capped namespace → nil map (nothing is shed, zero
// DB work). See resolveWaveShed in wave_budget.go for the query and the
// fail-open error policy.
func (m *MultiPoolPacker) waveShedSet(namespaces []database.Namespace) map[string]bool {
	if m.waveShedDB == nil {
		return nil
	}
	return resolveWaveShed(context.Background(), m.waveShedDB, namespaces)
}

// budgetBlocked reports the block detail for a budget-exhausted project, or
// "" when the project may be scheduled. Beside the !p.Enabled checks in every
// selection path, an exhausted project is skipped and logged — never killed
// mid-run (running ticks are untouched by the packers).
func (m *MultiPoolPacker) budgetBlocked(p *database.Project) string {
	if m.budgetGate == nil {
		return ""
	}
	detail, blocked := m.budgetGate(p.Name, p.DailyBudgetUSD, p.WeeklyBudgetUSD, p.FinalBudgetUSD)
	if blocked {
		log.Printf("BUDGET: %s blocked (%s) — excluded from selection; running ticks untouched", p.Name, detail)
		return detail
	}
	return ""
}

// FlatFallback delegates to the existing Packer.Pick for flat single-pool mode.
// The caller provides a configured *sql.DB; this is used when NamespaceMode=false
// or no namespaces exist.
func (m *MultiPoolPacker) FlatFallback(db *sql.DB, calc *UrgencyCalculator, budget int, now time.Time) ([]PackedProject, error) {
	p := NewPacker(db, calc, budget, m.maxConcurrent, m.blackoutWindows)
	// SCHED-GAP-17023: the throwaway flat packer must share THIS packer's
	// boost ledger, or the zero-completion rate limit would reset on every
	// FlatFallback call and the boost would re-assert per pass again.
	p.boostLedger = m.boostLedger
	return p.Pick(now, nil)
}

// packFlat greedily packs an in-memory project list into PackedProjects using
// flat single-pool rules (urgency sort, cooldown check, budget, concurrency).
// Used for: (a) the no-namespaces fallback, and (b) projects whose NamespaceID
// is nil or points at a namespace that doesn't exist — they must never be
// silently dropped (Bane 2026-07-31).
// globalSelected is the number of projects already picked by namespace packing;
// budgetRemaining is what's left of the global weight budget after namespaces.
// Returns the newly packed projects (does NOT include namespace-picked ones).
func (m *MultiPoolPacker) packFlat(
	projects []database.Project,
	urgencyCalc *UrgencyCalculator,
	lastCompleted map[string]time.Time,
	runningSet map[string]bool,
	budgetRemaining int,
	globalSelected int,
	now time.Time,
) []PackedProject {
	classes := laneClasses(projects)
	if budgetRemaining <= 0 {
		return nil
	}

	type scored struct {
		proj          database.Project
		urgency       float64
		lastTick      *time.Time
		bumpCooldownS int // SCHED-GAP-107: >0 = active bump; overrides proj.CooldownS
	}
	// SCHED-GAP-124: admission-mode lookup for the flat path. Flat handles
	// unassigned/dangling projects, so an empty nsModes map yields cooldown
	// semantics unless the PROJECT itself overrides to tasks.
	nsModes := map[string]string{}
	list := make([]scored, 0, len(projects))
	for i := range projects {
		p := &projects[i]
		if !p.Enabled {
			continue
		}
		// SCHED-GAP-066: budget-exhausted projects are never packed.
		if m.budgetBlocked(p) != "" {
			continue
		}
		if runningSet != nil && runningSet[p.Name] {
			continue
		}
		var lastTick *time.Time
		if lt, ok := lastCompleted[p.Name]; ok {
			lastTick = &lt
		}
		createdAt, _ := time.Parse(time.RFC3339, p.CreatedAt)
		urgency := urgencyCalc.ComputeUrgency(
			float64(p.Priority), p.DecayRate, now, lastTick, createdAt,
		)
		// S-GAP-001 fairness: starvation boost applies in the flat fallback
		// too, or the two selection paths would diverge. Monotonic in
		// starvation age so the most-starved project sorts first regardless
		// of priority (reopen 2026-08-05).
		// SCHED-GAP-17023: zero-completion boost rate limit, same as the
		// namespace and flat-DB paths.
		if isStarving(p.CooldownS, p.ConsecutiveFailures, lastTick, createdAt, now) && urgency < starvationBoostUrgency &&
			m.boostLedger.allowStarvationBoost(p.Name, lastTick == nil, now) {
			age := starvationAge(lastTick, createdAt, now)
			urgency = starvationBoostUrgencyFor(age)
			log.Printf("FAIRNESS: %s boosted in flat fallback (cooldown=%ds failures=%d window=%v starved=%v)",
				p.Name, p.CooldownS, p.ConsecutiveFailures, StarvationWindow(p.CooldownS), age)
		}
		// SCHED-GAP-019: a project with pending board tasks gets a urgency
		// boost below the starvation tier but far above organic urgency,
		// so freshly-pending work jumps the eligible queue. Cooldown is NOT
		// bypassed — the boost lives in the scoring loop only.
		if m.pendingCounter != nil {
			if pending := m.pendingCounter.CountPending(p.Workdir); pending > 0 && urgency < pendingBoostUrgency {
				urgency = pendingBoostUrgencyFor(pending)
			}
		}
		// SCHED-GAP-107: active bump — override the stored cooldown with the
		// bump value and apply the bump urgency tier (same class as the
		// pending boost). Normal cooldown mechanics (backoff, blackout)
		// still apply on top.
		bumpCD := 0
		if p.BumpActive && p.BumpCooldownS > 0 {
			bumpCD = p.BumpCooldownS
			if urgency < bumpBoostUrgency {
				urgency = bumpBoostUrgency
			}
		}
		urgency = cadenceAdjustedUrgency(urgency, *p, m.cadenceRates[p.Name])
		list = append(list, scored{proj: *p, urgency: urgency, lastTick: lastTick, bumpCooldownS: bumpCD})
	}

	// Urgency desc, priority desc, oldest-last-tick first.
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].urgency != list[j].urgency {
			return list[i].urgency > list[j].urgency
		}
		if list[i].proj.Priority != list[j].proj.Priority {
			return list[i].proj.Priority > list[j].proj.Priority
		}
		li, lj := list[i].lastTick, list[j].lastTick
		if li == nil && lj != nil {
			return true
		}
		if li != nil && lj == nil {
			return false
		}
		if li != nil && lj != nil {
			return li.Before(*lj)
		}
		return list[i].proj.Name < list[j].proj.Name
	})

	var packed []PackedProject
	used := 0
	selected := globalSelected
	for _, s := range list {
		if selected >= m.maxConcurrent {
			break
		}
		if s.proj.Weight > budgetRemaining {
			continue
		}
		// Cooldown check (ADV-R03/G5: shared effectiveCooldown — the
		// bump value feeds cooldownS, so the bump, the S-GAP-001
		// failure backoff, and the blackout multiplier all apply in
		// the one shared place; SCHED-GAP-1661: a set+positive
		// cooldown_pin_s outranks the (bumped) cooldown base inside
		// that shared predicate).
		if s.lastTick != nil {
			cd := s.proj.CooldownS
			// SCHED-GAP-107: an active bump owns the effective cooldown —
			// it overrides the stored value in every selection path.
			if s.bumpCooldownS > 0 {
				cd = s.bumpCooldownS
			}
			// SCHED-GAP-1666: taken through the ONE shared admission
			// predicate every slot-pool entry point consults. The
			// packer claims no bypass, so `gate.Defer` is exactly the
			// historical `now.Sub(*s.lastTick) < cooldownDur`.
			mode := admissionModeFor(s.proj.AdmissionMode, nsIDOf(s.proj), nsModes)
			gate := effectiveCooldownGate(CooldownGateRequest{
				Project:             s.proj.Name,
				AdmissionMode:       mode,
				CooldownS:           cd,
				CooldownPinS:        s.proj.CooldownPinS,
				Priority:            float64(s.proj.Priority),
				ConsecutiveFailures: s.proj.ConsecutiveFailures,
				LastTickStatus:      s.proj.LastTickStatus,
				LastCompleted:       s.lastTick,
				Workdir:             s.proj.Workdir,
				BoardOwnership:      s.proj.BoardOwnership,
				BlackoutWindows:     m.blackoutWindows,
				Calculator:          urgencyCalc,
				// SCHED-GAP-17089: the host set + persistent streak the tasks
				// branch below and the predicate both read — the packFlat gate
				// and every other entry point are the one shared admission
				// decision.
				InfraFailed: m.hostFailureLanes[s.proj.Name],
				InfraStreak: s.proj.InfraStreak,
				// SCHED-GAP-17096: the lane's retry-soon state rides the
				// same shared predicate every other entry point consults.
				GatewayRetry: gatewayRetryEntry(m.gatewayRetries, s.proj.Name),
			}, now)
			cooldownDur := gate.Cooldown
			if gate.SkipMode {
				continue
			}
			// SCHED-GAP-17096: inside the gateway_rate_limited retry window
			// the lane is deferred on EVERY path — the waiver leg (below)
			// and the cooldown pin (the gate's pending verdict consumed at
			// the else leg's gate.Defer check).
			if gr, inRetry := m.gatewayRetries[s.proj.Name]; inRetry && gatewayRetryPending(gr, now) {
				continue
			}
			// SCHED-GAP-124: tasks-mode admission (flat fallback path) —
			// non-perpetual pending board work waives last-tick spacing.
			// SCHED-GAP-133: FailureBackoff still gates even in tasks mode.
			if mode == database.AdmissionModeTasks && tasksAdmissionDue(s.proj.Workdir, s.proj.BoardOwnership) {
				// SCHED-GAP-214: after a FAILED tick the waiver stands down
				// — the lane paces on its full effective cooldown, so a
				// gateway outage samples the lane once per cooldown instead
				// of once per eval. Every other status keeps the original
				// waiver semantics (SCHED-GAP-124 unchanged).
				// SCHED-GAP-17036: the failure's CAUSE discriminates the
				// pacing — a HOST-caused failure (gateway 503 / tool-timeout
				// signature) paces on the SHORT floor instead; a
				// work-signature failure keeps the full cooldown. Absent
				// from the set (lookup failed) fails closed to the full
				// cooldown.
				if lastTickStatusFailed(s.proj.LastTickStatus) {
					if m.hostFailureLanes[s.proj.Name] {
						// SCHED-GAP-17089: below the infra-retry cap the
						// cadence slot is NOT consumed at all — the lane
						// requeues at the next eval (no short floor, no
						// effective cooldown, no GAP-136 jitter). At/after
						// the cap it falls back to normal cadence: the
						// SCHED-GAP-17036 short floor.
						if !infraRequeueActive(m.hostFailureLanes[s.proj.Name], s.proj.InfraStreak) {
							if hostFailurePacingDeferred(*s.lastTick, now) {
								noteFailureCausePacing(s.proj.Name, hostFailurePacingFloor())
								continue // cap exceeded: short floor not elapsed
							}
						} else {
							noteInfraRequeue(s.proj.Name, s.proj.InfraStreak)
						}
					} else if now.Sub(*s.lastTick) < cooldownDur {
						continue // post-failure cooldown not elapsed
					}
				}
				// NOOP-PACING: consecutive no-artifact ticks space the next
				// admission by the lane's cooldown floor (doubling, 8x cap).
				// See noop_pacing.go — the 2-minute dry churn this closes.
				if tasksNoopStreakDeferred(s.proj.NoProgressTicks, s.proj.CooldownFloorS, s.lastTick, now) {
					noteNoopPacing(s.proj.Name, s.proj.NoProgressTicks,
						tasksNoopCooldown(s.proj.NoProgressTicks, s.proj.CooldownFloorS))
					continue // no-op cooldown not elapsed
				}
				// SCHED-GAP-133: only gate on FailureBackoff when the project
				// has actually failed repeatedly. Normal operation (consecutive_failures ≤ 1)
				// keeps the original tasks-mode semantics: pending work waives cooldown.
				if s.proj.ConsecutiveFailures > 1 {
					if now.Sub(*s.lastTick) < cooldownDur {
						continue // FailureBackoff not elapsed
					}
				}
				// SCHED-GAP-136: post-tick pacing floor (see packer_select.go).
				// SCHED-GAP-17089: an infra-requeued lane below the cap
				// skips the jitter floor too — the requeue admits at the
				// next eval, the cadence slot is not consumed.
				// SCHED-GAP-17096: a lane whose gateway_rate_limited window
				// is DUE skips the jitter floor too — the retry is due
				// now; a window-PENDING lane already continued above.
				if !infraRequeueActive(m.hostFailureLanes[s.proj.Name], s.proj.InfraStreak) &&
					!gatewayRetryDueIn(m.gatewayRetries, s.proj.Name, now) &&
					tasksPacingDeferredJittered(s.lastTick, now) {
					continue
				}
				// SCHED-GAP-1657: the stale-premise gate on the tasks-mode
				// waiver path — the board HAS open rows (the waiver fired)
				// but they are all stale pending rows whose commit_hash is
				// already present. Defer rather than dispatch a session to
				// re-discover it. `mode` is tasks here (the branch guard).
				if blocked, _ := stalePremiseBlocks(s.proj.Name, s.proj.Workdir,
					mode, s.proj.BoardOwnership, ""); blocked {
					continue
				}
				// SCHED-GAP-1658: the blocked-head gate on the same waiver
				// path — the open rows exist but NONE is a takeable head:
				// every pending row is dependency-blocked or sibling-held.
				// Stale keeps priority; one reason per pass, no double-defer.
				if blocked, _ := premiseBlocks(s.proj.Name, s.proj.Workdir,
					mode, s.proj.BoardOwnership, ""); blocked {
					continue
				}
			} else {
				// SCHED-GAP-1655: the flat-fallback mirror of the
				// namespace gate (packer_select.go) — a cooldown-mode
				// BUILDER lane with no dispatchable board row is
				// deferred, not dispatched blind. Reporter lanes keep
				// their timer cadence.
				if mode == database.AdmissionModeCooldown &&
					builderAdmissionBlocked(s.proj.Name, s.proj.Workdir, database.AdmissionModeCooldown, "") {
					noteBuilderNoWorkDeferral(s.proj.Name, s.proj.Workdir)
					continue
				}
				// SCHED-GAP-1656: the tasks-mode half on the flat fallback
				// path — a tasks builder lane whose own board was read and
				// holds no dispatchable row is deferred rather than
				// dispatching a session to re-discover the empty board.
				// Same board authority and log line as the cooldown gate
				// above; reporter lanes and foreign boards stay transparent
				// (no namespace is in scope here, so the lane class is
				// name-derived — the same resolution the 1655 gate uses on
				// this path).
				if mode == database.AdmissionModeTasks &&
					tasksBuilderAdmissionBlocked(s.proj.Name, s.proj.Workdir, database.AdmissionModeTasks, s.proj.BoardOwnership, "", m.waveShedDB, nil) {
					noteBuilderNoWorkDeferral(s.proj.Name, s.proj.Workdir)
					continue
				}
				// SCHED-GAP-1678: the flat-fallback mirror of the
				// namespace-path board-stasis gate (packer_select.go) —
				// a cooldown-mode BUILDER lane whose board file has not
				// changed since its previous completed tick is excluded.
				// One os.Stat; never the git battery.
				if blocked, _ := boardStasisBlocks(m.boardStasisGate, s.proj.Name, s.proj.Workdir,
					database.AdmissionModeCooldown, s.proj.LastTickStatus, ""); blocked {
					continue
				}
				// SCHED-GAP-1657: the stale-premise gate's cooldown-mode
				// half (and tasks-mode-without-waiver, a no-op here — a
				// board with no open rows has no stale pending rows either).
				// After the no-work and board-stasis gates; strictly
				// downstream of the pin. A board read, no git ops.
				if blocked, _ := stalePremiseBlocks(s.proj.Name, s.proj.Workdir,
					mode, s.proj.BoardOwnership, ""); blocked {
					continue
				}
				// SCHED-GAP-1658: the blocked-head gate's cooldown-mode
				// half (same tasks-without-waiver no-op) — every pending
				// row dependency-blocked or sibling-held. After stale
				// (stale keeps priority); one board read, no git ops, one
				// reason per pass.
				if blocked, _ := premiseBlocks(s.proj.Name, s.proj.Workdir,
					mode, s.proj.BoardOwnership, ""); blocked {
					continue
				}
				// SCHED-GAP-1666: the shared gate's wall-clock verdict.
				if gate.Defer {
					continue
				}
			}
		}
		packed = append(packed, PackedProject{
			LaneClass:        classes[s.proj.Name],
			Name:             s.proj.Name,
			Priority:         float64(s.proj.Priority),
			Weight:           s.proj.Weight,
			Urgency:          s.urgency,
			Workdir:          s.proj.Workdir,
			RepoURL:          s.proj.RepoURL,
			Command:          s.proj.Command,
			Model:            s.proj.Model,
			Provider:         s.proj.Provider,
			FallbackModel:    s.proj.FallbackModel,
			FallbackProvider: s.proj.FallbackProvider,
			NoGlobalFallback: s.proj.NoGlobalFallback,
			ModelChain:       s.proj.ModelChain,
			IdleModel:        s.proj.IdleModel,
			IdleProvider:     s.proj.IdleProvider,
			WorkerModel:      s.proj.WorkerModel,
			WorkerProvider:   s.proj.WorkerProvider,
			GatewayKey:       s.proj.GatewayKey,
			Deliver:          s.proj.Deliver,
			DeliverMode:      s.proj.DeliverMode,
			Prompt:           s.proj.Prompt,
			PromptMode:       s.proj.PromptMode,
			// SCHED-GAP-111: thread the namespace id (may be nil for
			// unassigned projects) for effectiveTickTimeout.
			NamespaceID: nsIDOf(s.proj),
			// SCHED-GAP (2026-11-09): the packer path must carry the lane's
			// routing policy like the manual spawn path does — without it a
			// packer-driven tick silently downgrades a routing_mode=fixed
			// lane to router mode and the project's model pin is ignored.
			RoutingMode: s.proj.RoutingMode,
		})
		used += s.proj.Weight
		budgetRemaining -= s.proj.Weight
		selected++
	}

	if len(packed) > 0 {
		log.Printf("FLAT-FALLBACK: packed %d unassigned/fallback project(s), used=%d budget=%d",
			len(packed), used, m.allocator.budget)
	}
	return packed
}

// ---------------------------------------------------------------------------
// BorrowingEngine
// ---------------------------------------------------------------------------

// BorrowingEngine redistributes idle namespace capacity from namespaces that
// have unused budget and no queued jobs to namespaces that have queued jobs
// (hit their allocation ceiling). One level only — no recursion.
type BorrowingEngine struct{}

// NewBorrowingEngine creates a borrowing engine.
func NewBorrowingEngine() *BorrowingEngine {
	return &BorrowingEngine{}
}

// Borrow redistributes idle namespace capacity.
//
// allocations:      namespace_id → current allocated budget (may be 0 for disabled)
// nsDetails:        full namespace info for hard_cap lookups
// queuedJobs:       namespace_id → list of projects still queued (didn't fit in Phase 2)
// selectedBudget:   namespace_id → already-consumed budget from Phase 2
//
// Returns the updated allocations map (same map, mutated in place).
func (b *BorrowingEngine) Borrow(
	allocations map[string]int,
	nsDetails []database.Namespace,
	queuedJobs map[string][]*ProjectUrgency,
	selectedBudget map[string]int,
) map[string]int {

	// Build a quick lookup for namespace details (hard_cap, weight).
	nsMap := make(map[string]database.Namespace, len(nsDetails))
	for _, ns := range nsDetails {
		nsMap[ns.ID] = ns
	}

	// Step 1: collect lenders (unused > 0 AND no queued jobs).
	lentPool := 0
	lenderContrib := make(map[string]int)
	for nsID, alloc := range allocations {
		used := selectedBudget[nsID]
		unused := alloc - used
		if unused > 0 && len(queuedJobs[nsID]) == 0 {
			lenderContrib[nsID] = unused
			lentPool += unused
		}
	}

	if lentPool == 0 {
		return allocations
	}

	// Step 2: build borrower list (has queued jobs).
	type borrower struct {
		nsID   string
		weight int
	}
	var borrowers []borrower
	for nsID, jobs := range queuedJobs {
		if len(jobs) > 0 {
			w := 1
			if ns, ok := nsMap[nsID]; ok {
				w = ns.Weight
			}
			borrowers = append(borrowers, borrower{nsID: nsID, weight: w})
		}
	}

	if len(borrowers) == 0 {
		return allocations
	}

	// Sort borrowers by namespace weight descending.
	sort.Slice(borrowers, func(i, j int) bool {
		return borrowers[i].weight > borrowers[j].weight
	})

	// Step 3: distribute lent_pool to borrowers.
	remainingPool := lentPool
	for _, br := range borrowers {
		if remainingPool <= 0 {
			break
		}

		ns, ok := nsMap[br.nsID]
		if !ok {
			continue
		}

		currentAlloc := allocations[br.nsID]

		// max_borrow = min(hard_cap - current_allocation, remaining_pool)
		hardCap := ns.HardCap
		if hardCap == 0 {
			hardCap = currentAlloc // no cap → can't borrow beyond what exists
		}
		headroom := hardCap - currentAlloc
		if headroom <= 0 {
			continue
		}

		maxBorrow := headroom
		if remainingPool < maxBorrow {
			maxBorrow = remainingPool
		}

		// Calculate need: sum of effective weights of queued jobs.
		need := 0
		for _, pu := range queuedJobs[br.nsID] {
			need += pu.EffectiveWeight
		}

		borrowAmount := need
		if borrowAmount > maxBorrow {
			borrowAmount = maxBorrow
		}

		if borrowAmount <= 0 {
			continue
		}

		allocations[br.nsID] = currentAlloc + borrowAmount
		remainingPool -= borrowAmount
	}

	// Step 4: reduce lender allocations by what they contributed.
	// Only deduct what was actually consumed from the pool.
	consumed := lentPool - remainingPool
	for nsID, contrib := range lenderContrib {
		if consumed <= 0 {
			break
		}
		deduct := contrib
		if deduct > consumed {
			deduct = consumed
		}
		allocations[nsID] -= deduct
		consumed -= deduct
	}

	return allocations
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// CalcEffectiveWeight computes the scaled weight of a project within its namespace.
// Formula: floor(alloc × (projectWeight / totalWeightInNS)), floored at 1.
// Exported for testing and external reuse.
func CalcEffectiveWeight(projectWeight, totalWeightInNS, alloc int) int {
	if totalWeightInNS <= 0 {
		return 1
	}
	raw := math.Floor(float64(projectWeight) / float64(totalWeightInNS) * float64(alloc))
	ew := int(raw)
	if ew < 1 {
		ew = 1
	}
	return ew
}

// puInList checks whether a *ProjectUrgency pointer is already in a slice.
func puInList(target *ProjectUrgency, list []*ProjectUrgency) bool {
	for _, p := range list {
		if p == target {
			return true
		}
	}
	return false
}

// sumSelectedWeights returns the sum of EffectiveWeight for already-selected
// projects — used when recalculating total weight for re-packing.
func sumSelectedWeights(selected []*ProjectUrgency) int {
	total := 0
	for _, pu := range selected {
		total += pu.Project.Weight
	}
	return total
}
