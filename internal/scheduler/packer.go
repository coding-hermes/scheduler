package scheduler

import (
	"database/sql"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/coding-hermes/scheduler/internal/config"
	"github.com/coding-hermes/scheduler/internal/database"
)

// PackedProject is a project selected to run in this tick.
type PackedProject struct {
	loadAdmission    loadDecision
	Name             string
	LaneClass        string // canonical lane class; empty/unknown keeps legacy router behavior
	Priority         float64
	Weight           int
	Urgency          float64
	Workdir          string
	RepoURL          string
	Command          string // optional: custom spawn command (overrides default hermes chat)
	Model            string // LLM model for this project (empty = use spawner default)
	Provider         string // LLM provider for this project (empty = use spawner default)
	FallbackModel    string // optional: fallback model tier for the spawn chain (SCHED-GAP-064)
	FallbackProvider string // optional: fallback provider tier for the spawn chain (SCHED-GAP-064)
	NoGlobalFallback bool   // true → skip the spawner-level (env) fallback tier (SCHED-GAP-064)
	ModelChain       string // ordered list of "model@provider" hops (JSON array); empty = use model/provider + fallback fields (SCHED-GAP-075)
	IdleModel        string // optional: idle-tick model tier, prepended to the spawn chain on zero-pending boards (SCHED-GAP-065)
	IdleProvider     string // optional: idle-tick provider tier (SCHED-GAP-065)
	WorkerModel      string // optional: suggested worker model (foreman can override)
	WorkerProvider   string // optional: suggested worker provider (foreman can override)
	GatewayKey       string // per-foreman Hermes gateway key (empty = shared --gateway-key)
	Deliver          string // delivery target (telegram:chat_id:thread_id)
	// DeliverMode (SCHED-GAP-1607): how the tick report is delivered —
	// "" / "full" | "file" | "link" (resolved to full on anything else).
	DeliverMode     string
	Prompt          string // Bane 2026-08-27: per-project extra foreman prompt (append or replace per PromptMode)
	PromptMode      string // "append" (default) | "replace"
	NamespacePrompt string // namespace default_prompt (empty = built-in prompt)
	NamespaceChain  string // namespace model_chain (JSON array); tier between project chain and router (Bane 2026-08-27)
	// RoutingMode (Bane 2026-11-03) is the per-lane orchestration policy:
	// "fixed" pins the spawn to this lane's own model/provider and never
	// consults the router; "router" hands the decision to the router;
	// "" inherits the namespace, then the process-wide env default. It
	// exists so a project with a hard-coded model can be pinned without
	// flipping the daemon for every lane.
	RoutingMode string
	// NamespaceRoutingMode is the namespace tier of the same policy —
	// resolved exactly like NamespaceChain.
	NamespaceRoutingMode string
	// NamespaceID (SCHED-GAP-111): the project's namespace, threaded from
	// the packer's namespace join. Spawn() uses it to resolve the effective
	// tick deadline for wave-enabled namespaces (S12 §4.3). Empty = no
	// namespace → base --tick-timeout, no lookup (byte-identical serial path).
	NamespaceID string
	// SCHED-GAP-1688 AC5: the end-of-tick hook's switch, at the lane and at
	// the namespace. Tri-state (-1 inherit | 0 off | 1 on); Spawn() resolves
	// lane > namespace > the global (env) default.
	IdleIntervention          int
	NamespaceIdleIntervention int
	// DispatchAgent (SCHED-GAP-1665) is a PER-TICK execution-target
	// override: when set, this tick's work is handed to that NAMED agent
	// even if the lane has no dispatch target row (or names a different
	// one). It is the operator's explicit choice — set only by
	// Loop.SpawnNowTargeted (POST /api/v1/projects/{name}/spawn {"agent":…})
	// — and it is empty on every other spawn path, so the packer's routing
	// is byte-identical for the fleet's own ticks.
	//
	// An override does NOT bypass the dispatch laws: the hand-out still
	// carries lane + reference + correlation id, an unreachable agent still
	// fails the tick loudly, and the tick row records the agent the relay
	// ACCEPTED (dispatch-spec.md §2/§3).
	DispatchAgent string
	// ResumeSelectedRowIDs (SCHED-GAP-17022) is the aborted tick's persisted
	// board-row selection carried forward onto the FRESH attempt the
	// operator-restart resume spawns. The pool persists it as the fresh
	// tick's own selection receipt verbatim — no re-discovery — so a second
	// abort re-selects the same set, and the resume prompt re-selects
	// exactly these ids before any fresh board discovery. Empty on every
	// other spawn path (honest-empty convention, same as Urgency/Weight:
	// no carry-forward happened).
	ResumeSelectedRowIDs string
	// WaveSerial (SCHED-GAP-113, S12 §6.2 admission layer): set by the
	// packer when the project's namespace is wave_enabled with
	// wave_workers_cap > 0 (SCHED-GAP-17095: the flag gates the shed too —
	// a wave-off namespace is never shed) AND a live wave (running tick
	// with worker_count > 0) was in flight at pack time — the namespace is
	// in wave-shed, so this tick must run SERIAL.
	// Spawn()'s WAVE_BUDGET resolution treats it as authoritative: budget 0,
	// no re-read of live depth. It carries NO slot semantics (W1/W3): the
	// tick still occupies exactly one slot / RunningSet entry.
	WaveSerial bool
}

// Packer selects which projects run given a weight budget and running set.
type Packer struct {
	db              *sql.DB
	calculator      *UrgencyCalculator
	budget          int
	budgetExempt    map[string]bool
	maxConcurrent   int
	blackoutWindows []config.BlackoutWindow
	pendingCounter  *PendingTaskCounter
	// budgetGate, when non-nil, excludes budget-exhausted projects from
	// selection (SCHED-GAP-066). Installed per evaluation cycle by the loop;
	// nil = no budget enforcement (tests, spend-query failure fail-open).
	budgetGate BudgetGate
	// cadenceRates is the trailing-window achieved runs/day snapshot keyed
	// by lane for ONE evaluation (SOL-CADENCE). nil/absent entries read as
	// zero; only lanes with a configured effective target consume it.
	cadenceRates map[string]float64
	// boardStasisGate is the SCHED-GAP-1678 spawn gate, installed per
	// evaluation pass by the loop. nil = gate transparent (tests, and every
	// loop that never armed it).
	boardStasisGate *BoardStasisGate
	// boostLedger rate-limits the zero-completion FAIRNESS boost
	// (SCHED-GAP-17023). Fresh per packer; nil = fail-open (no rate limit).
	boostLedger *starvationBoostLedger
}

// NewPacker creates a packer with the given budget and concurrency cap. The
// pending-task counter defaults to the package-level shared instance so
// existing call sites keep working unchanged. A 0/negative budget normalizes
// to the documented default of 100 (SCHED-GAP-1582: budget 0 / unset must
// behave as the default, not as "hold everything").
func NewPacker(db *sql.DB, calc *UrgencyCalculator, budget, maxConcurrent int, blackoutWindows []config.BlackoutWindow) *Packer {
	if budget < 1 {
		budget = 100
	}
	return &Packer{
		db:              db,
		calculator:      calc,
		budget:          budget,
		maxConcurrent:   maxConcurrent,
		blackoutWindows: blackoutWindows,
		pendingCounter:  defaultPendingCounter,
		boostLedger:     newStarvationBoostLedger(),
	}
}

// SetPendingCounter overrides the pending-task counter (for tests).
func (p *Packer) SetPendingCounter(c *PendingTaskCounter) {
	p.pendingCounter = c
}

// SetBudgetExempt configures scheduler.budget_exempt: exact namespace IDs and
// lane/project names exempt from the flat packer's per-tick weight budget.
func (p *Packer) SetBudgetExempt(names []string) {
	p.budgetExempt = make(map[string]bool, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			p.budgetExempt[name] = true
		}
	}
}

func (p *Packer) isBudgetExempt(s scored) bool {
	return p.budgetExempt[s.name] || p.budgetExempt[s.namespaceID]
}

// SetBudgetGate installs the per-cycle budget gate (SCHED-GAP-066). Pass nil
// to disable budget enforcement.
func (p *Packer) SetBudgetGate(g BudgetGate) {
	p.budgetGate = g
}

// SetCadenceRates installs the achieved runs/day snapshot for one evaluation.
func (p *Packer) SetCadenceRates(rates map[string]float64) {
	p.cadenceRates = rates
}

// SetBoardStasisGate installs the SCHED-GAP-1678 board-stasis gate for this
// evaluation pass. Pass nil to make the gate transparent.
func (p *Packer) SetBoardStasisGate(g *BoardStasisGate) {
	p.boardStasisGate = g
}

// scored is a project with its computed urgency.
type scored struct {
	laneClass           string
	name                string
	priority            float64
	weight              int
	urgency             float64
	decayRate           float64
	cooldownS           int
	cooldownPinS        *int // SCHED-GAP-1661: operator pin (nil / <=0 = no pin) — outranks cooldownS as the effective-cooldown base
	consecutiveFailures int
	// SCHED-GAP-214: projects.last_tick_status — the terminal status of the
	// most recent tick ("" = never ticked | completed | failed | timeout |
	// deferred). True-prefixed helper on the struct: after a FAILED tick the
	// tasks-mode waiver stands down (see the Pick gate below).
	lastTickStatusFailed bool
	// SCHED-GAP-17089: the lane's infra-requeue facts — the persistent
	// projects.infra_streak (migration v96) and whether the lane's last
	// failed tick carries an infra-class signature (infraFailed, the
	// failure_cause.go single authority, pre-loaded per Pick pass from
	// loadHostFailureLanes). While the requeue is active the cadence slot
	// is not consumed at the tasks-waiver branch or the cooldown pin.
	infraStreak int
	infraFailed bool
	// SCHED-GAP-17096: the lane's gateway_rate_limited retry-soon fact,
	// pre-loaded per Pick pass from the stored-signature derivation
	// (gateway_rate_limited_requeue.go). Pending = inside the bounded
	// 12-15min retry window (defer on every path below); due = the window
	// elapsed and the trailing streak is below the cap (admit ahead of
	// the cadence). Both false/nil for every other terminal shape —
	// normal cadence, exactly pre-17096.
	gwRetry        *gatewayRateLimitedRetry
	gwRetryPending bool
	gwRetryDue     bool
	// NOOP-PACING: projects.no_progress_ticks (consecutive no-artifact ticks)
	// and projects.cooldown_floor_s — the pacing base the no-op streak is
	// spaced on (see noop_pacing.go). Read here because this legacy Pick path
	// builds its own row scan rather than reusing database.Project.
	noopStreak     int
	cooldownFloorS int
	// SCHED-GAP-1678: the raw last_tick_status. The board-stasis gate only
	// applies when the previous tick COMPLETED — a failed/timeout/deferred
	// tick may have died before reading its board, so stasis proves nothing
	// and the lane must be retried.
	lastTickStatus       string
	budgetBlocked        bool // SCHED-GAP-066 spend gate excluded this project from the greedy pack (GAP-011 overdue force-select may still pick it)
	lastTickAt           *time.Time
	createdAt            time.Time
	workdir              string
	repoURL              string
	command              string
	model                string
	provider             string
	fallbackModel        string
	fallbackProvider     string
	noGlobalFallback     bool
	modelChain           string
	routingMode          string
	namespaceRoutingMode string
	idleModel            string
	idleProvider         string
	dailyBudgetUSD       float64
	weeklyBudgetUSD      float64
	finalBudgetUSD       float64
	workerModel          string
	workerProvider       string
	gatewayKey           string
	deliver              string
	deliverMode          string // SCHED-GAP-1607: "" | full | file | link
	prompt               string // Bane 2026-08-27: per-project extra foreman prompt
	promptMode           string // "append" (default) | "replace"
	bumpActive           bool   // SCHED-GAP-107: bump owns the effective cooldown + gets an urgency boost
	bumpCooldownS        int
	bumpRemaining        int
	namespaceDefaultPmt  string // namespace default_prompt (empty = built-in)
	namespaceID          string // namespace_id (empty = no namespace)
	namespaceMaxConc     int    // namespace max_concurrent; 0 = unlimited (Bane 2026-08-27)
	namespaceChain       string // namespace model_chain (JSON array string) (Bane 2026-08-27)
	admissionNsMode      string // SCHED-GAP-124: namespace admission_mode ('' = cooldown)
	admissionMode        string // SCHED-GAP-124: project admission_mode override ('' = inherit)
	boardOwnership       string // SCHED-GAP-141: project board_ownership override ('' = auto/derived)
	// SCHED-GAP-1688 AC5: the end-of-tick hook's tri-state switch, lane then
	// namespace (-1 inherit | 0 off | 1 on); the global (env) default is the
	// last resort at spawn time.
	idleIntervention   int
	nsIdleIntervention int

	// targetRunsPerDay (SOL-CADENCE) is the per-lane cadence target read from
	// the project row: nil derives the target from the durable cooldown pin, a
	// pointer-to-zero means "no cadence opinion", and a positive value
	// overrides. Consumed for ORDERING only — every admission gate is
	// untouched by it.
	targetRunsPerDay *float64
}

// Pick returns the selected projects for this tick, sorted by urgency desc.
func (p *Packer) Pick(now time.Time, spawnerRunning map[string]bool) ([]PackedProject, error) {
	classes, err := loadLaneClasses(p.db)
	if err != nil {
		return nil, err
	}
	// SCHED-GAP-17036: which failed lanes carry a HOST-caused signature —
	// they pace on the short floor instead of their full cooldown.
	hostFailureLanes := loadHostFailureLanes(p.db)
	// SCHED-GAP-17096: the gateway_rate_limited retry-soon states, loaded
	// BEFORE the rows cursor (ONE connection, PERF-001-R3). A lane inside
	// its bounded window is deferred below; a window-elapsed lane admits
	// ahead of its cadence.
	gatewayRetries := loadGatewayRateLimitedRetries(p.db)
	rows, err := p.db.Query(`
		SELECT p.name, p.weight, p.priority, p.decay_rate, p.enabled, p.cooldown_s,
		       COALESCE(p.cooldown_pin_s, 0),
		       p.last_tick_completed,
		       p.created_at, p.workdir, p.repo_url, COALESCE(p.command, ''),
		       COALESCE(p.model, ''), COALESCE(p.provider, ''), COALESCE(p.fallback_model, ''), COALESCE(p.fallback_provider, ''), COALESCE(p.no_global_fallback, 0), COALESCE(p.model_chain, ''), COALESCE(p.idle_model, ''), COALESCE(p.idle_provider, ''), COALESCE(p.daily_budget_usd, 0.0), COALESCE(p.weekly_budget_usd, 0.0), COALESCE(p.final_budget_usd, 0.0), COALESCE(p.worker_model, ''), COALESCE(p.worker_provider, ''), COALESCE(p.gateway_key, ''), COALESCE(p.deliver, ''), COALESCE(p.deliver_mode, ''),
		       COALESCE(p.prompt, ''), COALESCE(p.prompt_mode, 'append'), COALESCE(ns.default_prompt, ''), COALESCE(ns.id, ''), COALESCE(ns.max_concurrent, 0), COALESCE(ns.model_chain, ''), COALESCE(p.routing_mode, ''), COALESCE(ns.routing_mode, ''),
		       COALESCE(p.bump_active, 0), COALESCE(p.bump_cooldown_s, 0), COALESCE(p.bump_remaining_ticks, 0),
		       p.consecutive_failures, COALESCE(p.last_tick_status, ''),
		       COALESCE(p.infra_streak, 0),
		       COALESCE(p.no_progress_ticks, 0), COALESCE(p.cooldown_floor_s, 0),
		       COALESCE(ns.admission_mode, ''), COALESCE(p.admission_mode, ''), COALESCE(p.board_ownership, ''),
		       COALESCE(p.idle_intervention, -1), COALESCE(ns.idle_intervention, -1),
		       p.target_runs_per_day
		FROM projects p
		LEFT JOIN namespaces ns ON ns.id = p.namespace_id
		WHERE p.enabled = 1
		ORDER BY p.name
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []scored
	// PERF-001-R3-R3: PHASE 1 is SCAN-ONLY. Every SQLite statement in this
	// process is serialized through ONE connection
	// (database/schema.go SetMaxOpenConns(1)), so a SELECT cursor left open
	// across per-project work pins that connection for the whole scan and
	// starves every other reader — /api/v1/health (1s) and
	// /api/v1/status|projects|cadence (5s) all returned 504 at their exact
	// budgets on a live-sized DB. PHASE 2 (below) is where the per-project
	// board-freshness battery runs, and that battery shells out to git per
	// pending marker; the cursor is therefore released first.
	for rows.Next() {
		var s scored
		var lastStr sql.NullString
		var createdAtStr string
		var enabled bool
		var lastStatus string
		var pinS int
		var targetRunsPerDay sql.NullFloat64
		if err := rows.Scan(&s.name, &s.weight, &s.priority, &s.decayRate, &enabled, &s.cooldownS,
			&pinS, &lastStr, &createdAtStr, &s.workdir, &s.repoURL, &s.command,
			&s.model, &s.provider, &s.fallbackModel, &s.fallbackProvider, &s.noGlobalFallback, &s.modelChain, &s.idleModel, &s.idleProvider, &s.dailyBudgetUSD, &s.weeklyBudgetUSD, &s.finalBudgetUSD, &s.workerModel, &s.workerProvider, &s.gatewayKey, &s.deliver, &s.deliverMode,
			&s.prompt, &s.promptMode, &s.namespaceDefaultPmt, &s.namespaceID, &s.namespaceMaxConc, &s.namespaceChain, &s.routingMode, &s.namespaceRoutingMode,
			&s.bumpActive, &s.bumpCooldownS, &s.bumpRemaining,
			&s.consecutiveFailures, &lastStatus,
			&s.infraStreak,
			&s.noopStreak, &s.cooldownFloorS,
			&s.admissionNsMode, &s.admissionMode, &s.boardOwnership,
			&s.idleIntervention, &s.nsIdleIntervention,
			&targetRunsPerDay); err != nil {
			log.Printf("ERROR scanning project row: %v", err)
			continue
		}
		s.laneClass = classes[s.name]

		// SCHED-GAP-1661: the operator pin rides the row into the shared
		// effectiveCooldown (a NULL / <=0 pin scans as 0 = no pin).
		if pinS > 0 {
			v := pinS
			s.cooldownPinS = &v
		}
		// SOL-CADENCE: NULL stays nil (derive from the pin); an explicit 0
		// stays a pointer-to-zero ("no cadence opinion").
		if targetRunsPerDay.Valid {
			v := targetRunsPerDay.Float64
			s.targetRunsPerDay = &v
		}
		// SCHED-GAP-214: after a FAILED tick the tasks-mode waiver stands down.
		s.lastTickStatusFailed = lastTickStatusFailed(lastStatus)
		// SCHED-GAP-17089: mark the lane's infra verdict once per Pick pass —
		// the failure_cause.go single authority the tasks branches below and
		// the shared-predicate wrapper both consume.
		s.infraFailed = hostFailureLanes[s.name]
		// SCHED-GAP-17096: precompute the retry-soon verdict per lane in
		// the same scan pass (same `now`, so every site below sees one
		// consistent answer).
		s.gwRetry = gatewayRetryEntry(gatewayRetries, s.name)
		if s.gwRetry != nil {
			gr := *s.gwRetry
			s.gwRetryPending = gatewayRetryPending(gr, now)
			s.gwRetryDue = gatewayRetryDue(gr, now)
		}
		// SCHED-GAP-1678: keep the raw status for the board-stasis gate's
		// completed-previous-tick leg.
		s.lastTickStatus = lastStatus
		s.createdAt, _ = time.Parse(time.RFC3339, createdAtStr)
		if lastStr.Valid && lastStr.String != "" {
			if t, err := time.Parse(time.RFC3339, lastStr.String); err == nil {
				s.lastTickAt = &t
			}
		}
		list = append(list, s)
	}
	// Release the shared connection before PHASE 2 does any file/git I/O.
	// Close is idempotent (database/sql also closes on an exhausted Next),
	// and the deferred Close still covers the error paths above.
	rows.Close()

	// PHASE 2 — scoring. Pure arithmetic plus the CountPending seam (board
	// file read + git freshness battery). No cursor is open here, so that
	// work can no longer hold the single connection hostage.
	skippedBudgetCap := 0
	for i := range list {
		s := &list[i]
		// SCHED-GAP-066: budget-exhausted projects are excluded from the
		// greedy pack — but kept in the candidate list, flagged, so the
		// GAP-011 overdue force-select below can still pick them (a spend
		// gate must not starve an overdue project). The gate filters NEW
		// spawns only — a running tick is never touched. The gate itself is
		// in-memory (spends are precomputed once per cycle), so it does not
		// re-enter the pool.
		if p.budgetGate != nil {
			if detail, blocked := p.budgetGate(s.name, s.dailyBudgetUSD, s.weeklyBudgetUSD, s.finalBudgetUSD); blocked {
				s.budgetBlocked = true
				skippedBudgetCap++
				log.Printf("BUDGET: %s blocked (%s) — excluded from greedy selection; running ticks untouched", s.name, detail)
			}
		}
		// SCHED-GAP-107: an active bump overrides the stored cooldown for
		// selection AND boosts urgency into the pending-work tier — a
		// bumped project must outrank every ordinary eligible project so
		// its N fast ticks actually run. Cooldown mechanics (backoff,
		// blackout) still apply on top of the bump value.
		if s.bumpActive && s.bumpCooldownS > 0 {
			s.cooldownS = s.bumpCooldownS
		}
		s.urgency = p.calculator.ComputeUrgency(s.priority, s.decayRate, now, s.lastTickAt, s.createdAt)
		// S-GAP-001 fairness: starvation boost in the flat path too, or the
		// two selection paths would diverge. Monotonic in starvation age so
		// the most-starved project sorts first regardless of priority.
		// SCHED-GAP-17023: a never-completed lane's boost is rate-limited
		// to once per starvationBoostRateWindow — the boost must not
		// re-assert on every pass against a reference clock nothing
		// advances (390-tick fixture-lane burn).
		if isStarving(s.cooldownS, s.consecutiveFailures, s.lastTickAt, s.createdAt, now) && s.urgency < starvationBoostUrgency &&
			p.boostLedger.allowStarvationBoost(s.name, s.lastTickAt == nil, now) {
			age := starvationAge(s.lastTickAt, s.createdAt, now)
			s.urgency = starvationBoostUrgencyFor(age)
			log.Printf("FAIRNESS: %s boosted in flat packer (cooldown=%ds failures=%d window=%v starved=%v)",
				s.name, s.cooldownS, s.consecutiveFailures, StarvationWindow(s.cooldownS), age)
		}
		// SCHED-GAP-019: board-aware pending-task boost — same tier as the
		// namespace and flat-fallback paths, so all three selection paths
		// stay in sync. Cooldown is NOT bypassed. This is the expensive
		// seam (per-row git freshness probe); it runs cursor-free by
		// construction, and its fail-open contract is unchanged.
		if p.pendingCounter != nil {
			if pending := p.pendingCounter.CountPending(s.workdir); pending > 0 && s.urgency < pendingBoostUrgency {
				s.urgency = pendingBoostUrgencyFor(pending)
			}
		}
		// SCHED-GAP-107: bump urgency boost — same class as the pending-work
		// boost (above organic, below starvation), applied after it so an
		// active bump always carries the boost even on a quiet board.
		if s.bumpActive && s.urgency < bumpBoostUrgency {
			s.urgency = bumpBoostUrgency
		}
		// SOL-CADENCE: a lane below its effective cadence target outranks a
		// lane meeting it. ORDERING ONLY — the cooldown, namespace, budget,
		// load and concurrency gates below are untouched and still decide
		// whether this lane is admitted at all.
		s.urgency = cadenceAdjustedUrgency(s.urgency, database.Project{
			Name: s.name, TargetRunsPerDay: s.targetRunsPerDay, CooldownPinS: s.cooldownPinS,
		}, p.cadenceRates[s.name])
	}

	// Sort by urgency descending, priority descending, then last tick
	// ascending (oldest first — projects that haven't run in longest get
	// priority over projects with the same urgency/priority).
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].urgency != list[j].urgency {
			return list[i].urgency > list[j].urgency
		}
		if list[i].priority != list[j].priority {
			return list[i].priority > list[j].priority
		}
		// Older last-tick = higher priority.
		// nil lastTickAt means never completed — those come first.
		if list[i].lastTickAt == nil && list[j].lastTickAt != nil {
			return true
		}
		if list[j].lastTickAt == nil && list[i].lastTickAt != nil {
			return false
		}
		if list[i].lastTickAt != nil && list[j].lastTickAt != nil {
			return list[i].lastTickAt.Before(*list[j].lastTickAt)
		}
		return list[i].name < list[j].name
	})

	// DEBUG: log top 15 sorted projects
	for i := 0; i < min(15, len(list)); i++ {
		s := list[i]
		lt := "nil"
		if s.lastTickAt != nil {
			lt = s.lastTickAt.Format("15:04")
		}
		log.Printf("PACKER-SORTED[%d]: %s urgency=%.1f pri=%.0f last=%s",
			i, s.name, s.urgency, s.priority, lt)
	}

	// Greedy pack: pick projects that fit in budget. The policy is declared
	// by config.SchedulerConfig.OversubscriptionPolicy
	// (oversubscription_policy); fleets may oversubscribe under the standing
	// "proportional" behavior. NamespaceAllocator proportionally scales reserved floors when they
	// exceed the global weight budget. This does not remove either the
	// --max-concurrent ceiling or the load gate.
	// Use the in-memory running set as the SOLE source of truth.
	// DB queries race against goroutines writing to SQLite — the
	// memory-backed SlotPool semaphore is always correct.
	currRunning := len(spawnerRunning)
	used := 0
	packed := make([]PackedProject, 0, max(1, len(list)/2))

	// Per-namespace running counts (Bane 2026-08-27): a namespace with
	// max_concurrent > 0 may have at most that many ticks running at
	// once. Count the already-running projects per namespace, then
	// increment as we pack so one cycle never overshoots the cap.
	nsRunning := make(map[string]int)
	for _, s := range list {
		if spawnerRunning[s.name] {
			nsRunning[s.namespaceID]++
		}
	}

	totalChecked := 0
	totalSkippedBudget := 0
	totalSkippedCooldown := 0
	totalSkippedRunning := 0
	totalSkippedNamespace := 0
	// SCHED-GAP-1678: board-unchanged skips, reported in the "nothing packed"
	// summary beside the cooldown/budget counters so an operator can see why
	// a drained fleet packed nothing.
	totalSkippedStasis := 0

	for _, s := range list {
		totalChecked++
		if spawnerRunning[s.name] {
			totalSkippedRunning++
			continue
		}
		// Per-namespace concurrency cap: skip when the namespace already
		// has max_concurrent running ticks (including ones packed earlier
		// in this same cycle). 0 = unlimited — only the global cap applies.
		if s.namespaceMaxConc > 0 && nsRunning[s.namespaceID] >= s.namespaceMaxConc {
			totalSkippedNamespace++
			continue
		}
		// SCHED-GAP-124: this candidate's effective admission mode,
		// resolved ONCE per iteration and reused by the overdue rescue and
		// the greedy pack below (both previously resolved it with the same
		// call — hoisted so the SCHED-GAP-1656 board gate and the tasks
		// waiver can never disagree about the mode).
		mode := admissionModeFor(s.admissionMode, s.namespaceID, map[string]string{"": s.admissionNsMode})
		// GAP-011: hard due-aware selection. Any enabled, not-running
		// project whose time since last completed tick is STRICTLY greater
		// than 2x its effective cooldown MUST be selected — force-select it
		// before greedy budget packing so neither the weight budget nor the
		// SCHED-GAP-066 spend gate can exclude it. Forced selections do NOT
		// consume the weight budget (the gate's jurisdiction is the greedy
		// pack below) but DO occupy concurrency slots.
		if p.isOverdue(s, now) {
			// SCHED-GAP-1655: the overdue rescue force-selects a lane the
			// gates passed over — but a cooldown-mode BUILDER lane with
			// no dispatchable board row is not being starved, it has
			// nothing to do. Force-selecting it would re-create the
			// zero-tool tick this row closes through the one path built
			// to bypass every gate. The same conjunction as the greedy
			// gate decides; reporter lanes keep their cadence.
			if admissionModeFor(s.admissionMode, s.namespaceID, map[string]string{"": s.admissionNsMode}) == database.AdmissionModeCooldown &&
				builderAdmissionBlocked(s.name, s.workdir, database.AdmissionModeCooldown, "") {
				noteBuilderNoWorkDeferral(s.name, s.workdir)
				continue
			}
			// SCHED-GAP-1656: the tasks-mode half of the same rescue rule —
			// an overdue TASKS builder lane whose own board was read and
			// holds no dispatchable row is not starved, it has nothing to
			// do. This path bypasses every gate by design, so the board
			// gate must be mirrored here or the rescue would re-create the
			// wasted session this row closes.
			if mode == database.AdmissionModeTasks &&
				tasksBuilderAdmissionBlocked(s.name, s.workdir, database.AdmissionModeTasks, s.boardOwnership, "", p.db, nil) {
				noteBuilderNoWorkDeferral(s.name, s.workdir)
				continue
			}
			// SCHED-GAP-1657: the stale-premise gate on the overdue rescue —
			// an overdue BUILDER lane whose pending rows are all
			// already-satisfied is not being starved, it has nothing to do.
			// Force-selecting it would re-create the wasted session this row
			// closes through the one path built to bypass every gate.
			if blocked, _ := stalePremiseBlocks(s.name, s.workdir, mode, s.boardOwnership, ""); blocked {
				continue
			}
			// SCHED-GAP-1658: the blocked-head gate on the overdue rescue —
			// the same bypass path, the NEXT two no-candidate shapes: every
			// pending row dependency-blocked (incomplete depends_on) or
			// sibling-held (explicit worker_status claim). Stale keeps
			// priority; a stale board never reaches this gate, so a lane
			// is deferred once per pass with one reason.
			if blocked, _ := premiseBlocks(s.name, s.workdir, mode, s.boardOwnership, ""); blocked {
				continue
			}
			if currRunning >= p.maxConcurrent {
				log.Printf("PACKER: max concurrency reached (%d), stopping", p.maxConcurrent)
				break
			}
			log.Printf("OVERDUE: %s force-selected (age=%v past 2x cooldown) — bypassing budget gate",
				s.name, starvationAge(s.lastTickAt, s.createdAt, now))
			packed = append(packed, s.packed())
			currRunning++
			nsRunning[s.namespaceID]++
			continue
		}
		// SCHED-GAP-066: budget-exhausted projects are never picked by the
		// greedy pack (the GAP-011 overdue pass above is the only path that
		// may select them).
		if s.budgetBlocked {
			totalSkippedBudget++
			continue
		}
		if !p.isBudgetExempt(s) && used+s.weight > p.budget {
			totalSkippedBudget++
			continue
		}
		if currRunning >= p.maxConcurrent {
			log.Printf("PACKER: max concurrency reached (%d), stopping", p.maxConcurrent)
			break
		}
		cooldownDur, skipMode := p.effectiveCooldownDur(s, now)
		if skipMode {
			totalSkippedCooldown++
			continue // skip mode — don't spawn at all
		}
		// SCHED-GAP-17096: inside the gateway_rate_limited retry window
		// the lane is deferred on EVERY path — the waiver leg and the
		// cooldown pin both. Re-spawning seconds after the gateway
		// refused a session recreates the 9-second storm SCHED-GAP-214
		// measured; the window's DUE leg below is what admits ahead of
		// the cadence.
		if s.gwRetryPending {
			totalSkippedCooldown++
			continue
		}
		// SCHED-GAP-124: tasks-mode admission (legacy non-namespace path).
		// Non-perpetual pending board work waives last-tick spacing;
		// backoff/blackout/skip above still applied. `mode` was resolved
		// once above (SCHED-GAP-1656).
		if mode == database.AdmissionModeTasks && tasksAdmissionDue(s.workdir, s.boardOwnership) {
			// SCHED-GAP-214: after a FAILED tick the waiver stands down —
			// the lane paces on its full effective cooldown (the same
			// arithmetic cooldown mode applies), so a gateway outage
			// samples the lane once per cooldown instead of once per
			// eval (the measured 9-second retry storm). Every other
			// status keeps the original waiver semantics.
			// SCHED-GAP-17036: the failure's CAUSE discriminates the
			// pacing — a HOST-caused failure (gateway 503 / tool-timeout
			// signature) paces on the SHORT floor instead; a
			// work-signature failure keeps the full cooldown. A lookup
			// failure fails closed to the full cooldown.
			if s.lastTickStatusFailed && s.lastTickAt != nil {
				if s.infraFailed {
					// SCHED-GAP-17089: below the infra-retry cap the
					// cadence slot is NOT consumed at all — the lane
					// requeues at the next eval (no short floor, no
					// effective cooldown). At/after the cap it falls back
					// to normal cadence: the SCHED-GAP-17036 short floor.
					if !infraRequeueActive(s.infraFailed, s.infraStreak) {
						if hostFailurePacingDeferred(*s.lastTickAt, now) {
							noteFailureCausePacing(s.name, hostFailurePacingFloor())
							totalSkippedCooldown++
							continue // cap exceeded: short floor not elapsed
						}
					} else {
						noteInfraRequeue(s.name, s.infraStreak)
					}
				} else if now.Sub(*s.lastTickAt) < cooldownDur {
					totalSkippedCooldown++
					continue
				}
			}
			// NOOP-PACING: consecutive no-artifact ticks space the next
			// admission by the lane's cooldown floor (doubling per tick, 8x
			// cap). See noop_pacing.go for the measured 2-minute dry churn
			// this closes; any artifact resets the streak and restores the
			// plain waiver.
			if tasksNoopStreakDeferred(s.noopStreak, s.cooldownFloorS, s.lastTickAt, now) {
				noteNoopPacing(s.name, s.noopStreak, tasksNoopCooldown(s.noopStreak, s.cooldownFloorS))
				totalSkippedCooldown++
				continue
			}
			// SCHED-GAP-133: tasks-mode admission still respects FailureBackoff.
			// Without this, a project that has been failing repeatedly (e.g.
			// gateway draining) re-admits instantly on every eval — the
			// ~5/min/lane hot-loop. Normal operation (consecutive_failures ≤ 1)
			// keeps the original tasks-mode semantics: pending work waives
			// the cooldown pin entirely.
			if s.consecutiveFailures > 1 {
				backoffCD, skipMode := effectiveCooldown(s.cooldownS, s.priority, s.consecutiveFailures, p.blackoutWindows, now, p.calculator, s.cooldownPinS)
				if skipMode {
					totalSkippedCooldown++
					continue
				}
				if s.lastTickAt != nil && now.Sub(*s.lastTickAt) < backoffCD {
					totalSkippedCooldown++
					continue
				}
			}
			// SCHED-GAP-136: post-tick pacing floor (see packer_select.go).
			// SCHED-GAP-17089: an infra-requeued lane below the cap
			// skips the jitter floor too — the requeue admits at the
			// next eval, the cadence slot is not consumed.
			// SCHED-GAP-17096: a lane whose gateway_rate_limited window is
			// DUE skips the jitter floor too — the window's retry is due
			// NOW and must not be pushed past it by a spacing floor.
			if !infraRequeueActive(s.infraFailed, s.infraStreak) &&
				!s.gwRetryDue &&
				tasksPacingDeferredJittered(s.lastTickAt, now) {
				totalSkippedCooldown++
				continue
			}
			// SCHED-GAP-1657: the stale-premise gate on the tasks-mode
			// waiver path — the board HAS open rows (the waiver fired) but
			// they are all stale pending rows whose commit_hash is already
			// present. Defer rather than dispatch a session to re-discover
			// it. `mode` is tasks here (the branch guard above).
			if blocked, _ := stalePremiseBlocks(s.name, s.workdir, mode, s.boardOwnership, ""); blocked {
				totalSkippedCooldown++
				continue
			}
			// SCHED-GAP-1658: the blocked-head gate on the same waiver
			// path — the open rows exist but NONE is a takeable head:
			// every pending row is dependency-blocked or sibling-held.
			// Stale keeps priority; one reason per pass, no double-defer.
			if blocked, _ := premiseBlocks(s.name, s.workdir, mode, s.boardOwnership, ""); blocked {
				totalSkippedCooldown++
				continue
			}
		} else {
			// SCHED-GAP-1655: the legacy-path mirror of the namespace and
			// flat-fallback gates — a cooldown-mode BUILDER lane with no
			// dispatchable board row is deferred, not dispatched blind.
			// Reporter lanes keep their timer cadence BY DESIGN. The
			// skip counter names the board (the operator-facing "why did
			// nothing pack" aggregate already counts cooldown skips the
			// same way; a no-work skip is the waste-shaped cousin).
			if mode == database.AdmissionModeCooldown &&
				builderAdmissionBlocked(s.name, s.workdir, database.AdmissionModeCooldown, "") {
				noteBuilderNoWorkDeferral(s.name, s.workdir)
				totalSkippedCooldown++
				continue
			}
			// SCHED-GAP-1656: the TASKS-mode half — a tasks builder lane
			// whose own board was READ and holds no dispatchable row is
			// deferred here rather than falling through to its pin. The
			// board IS the answer; the session the pin would have burned is
			// the waste. Same conjunction and same NO-WORK log line as the
			// cooldown gate above (one vocabulary, one operator signal);
			// reporter lanes and foreign boards stay transparent.
			if mode == database.AdmissionModeTasks &&
				tasksBuilderAdmissionBlocked(s.name, s.workdir, database.AdmissionModeTasks, s.boardOwnership, "", p.db, nil) {
				noteBuilderNoWorkDeferral(s.name, s.workdir)
				totalSkippedCooldown++
				continue
			}
			// SCHED-GAP-1678: the board-stasis gate — a cooldown-mode
			// builder lane whose board file has not changed since its
			// previous completed tick is excluded (one os.Stat per lane;
			// never the git battery). Same placement as the 1655 no-work
			// gate above; this can only REMOVE a spawn (the gate sits
			// strictly downstream of every pin the admission classifier
			// reports), so a board write still reorders/boosts (ADV-R07)
			// and can never re-fire inside a cooldown.
			if blocked, _ := boardStasisBlocks(p.boardStasisGate, s.name, s.workdir,
				database.AdmissionModeCooldown, s.lastTickStatus, ""); blocked {
				totalSkippedStasis++
				continue
			}
			// SCHED-GAP-1657: the stale-premise gate's cooldown-mode half
			// (and tasks-mode-without-waiver, a no-op here — a board with
			// no open rows has no stale pending rows either). After the
			// no-work and board-stasis gates; strictly downstream of the
			// pin. A board read, no git ops.
			if blocked, _ := stalePremiseBlocks(s.name, s.workdir, mode, s.boardOwnership, ""); blocked {
				totalSkippedCooldown++
				continue
			}
			// SCHED-GAP-1658: the blocked-head gate's cooldown-mode half
			// (same tasks-without-waiver no-op) — every pending row
			// dependency-blocked or sibling-held. After stale (stale keeps
			// priority); one board read, no git ops, one reason per pass.
			if blocked, _ := premiseBlocks(s.name, s.workdir, mode, s.boardOwnership, ""); blocked {
				totalSkippedCooldown++
				continue
			}
			if s.lastTickAt != nil && now.Sub(*s.lastTickAt) < cooldownDur &&
				// SCHED-GAP-17089: an infra-requeued lane below the cap does
				// not pace on its cooldown pin either — requeue at the next
				// eval; at/after the cap the pin governs (normal cadence).
				// SCHED-GAP-17096: a lane whose gateway_rate_limited window
				// is DUE does not pace on its cooldown pin either — the
				// retry is due now; at/after the cap the pin governs.
				!infraRequeueActive(s.infraFailed, s.infraStreak) &&
				!s.gwRetryDue {
				totalSkippedCooldown++
				continue
			}
		}
		packed = append(packed, s.packed())
		if !p.isBudgetExempt(s) {
			used += s.weight
		}
		currRunning++
		nsRunning[s.namespaceID]++
	}

	if len(packed) == 0 {
		log.Printf("PACKER: nothing packed — checked %d projects, skipped budget=%d cooldown=%d already-running=%d budget-cap=%d namespace-cap=%d board-unchanged=%d, total-running=%d/%d",
			totalChecked, totalSkippedBudget, totalSkippedCooldown, totalSkippedRunning, skippedBudgetCap, totalSkippedNamespace, totalSkippedStasis, currRunning, p.maxConcurrent)
	}
	return packed, nil
}

// effectiveCooldown is the SINGLE SOURCE of TRUTH (ADV-R03 / G5) for the
// composed-cooldown arithmetic every eligibility site must agree on:
//
//	base       = cooldown_pin_s when set AND positive (SCHED-GAP-1661
//	             pin-first — the pin outranks cooldown_s, the priority-
//	             derived dynamic interval AND the bump), else cooldownS
//	             seconds, else the priority-derived dynamic interval via
//	             calc.ComputeInterval when both are 0
//	if consecutiveFailures > 0: base → FailureBackoff(base, ...)
//	if inBlackout: mult <= 0 → skipMode (never eligible); mult > 1.0 →
//	               base *= mult
//
// The pin changes the BASE only; the failure backoff and the blackout
// multiplier still compose on top of it — a pinned lane that keeps failing
// still backs off (a pin must not immunize a failing lane), and a pinned
// lane inside a peak window is still slowed.
//
// skipMode = true means the caller must NEVER count the project as
// eligible. Consumers: packer.go's greedy pack and isOverdue (via the
// *Packer.effectiveCooldownDur wrapper), packer_select.go's two
// namespace-path gates, multipool_packer.go's packFlat, loop.go's
// countEligibleProjects watchdog mirror, and loop.go's cooldownVerdict
// (the SCHED-GAP-144 admission countdown) — the GAP-050 drift site this
// consolidation exists to kill.
//
// priority is float64 because the dynamic-interval path feeds it straight
// into calc.ComputeInterval(priority float64); the integer-priority call
// sites convert losslessly with float64(...).
//
// ⚠️ INTENTIONAL SEMANTIC ALIGNMENT (cooldown_s == 0, unpinned): the
// dynamic-interval branch is part of this authority BY DESIGN — the G5
// filing names it among the terms to single-source. Before this
// consolidation only packer.go's method carried it; packer_select.go's two
// gates, multipool_packer.go's packFlat and loop.go's watchdog went straight
// from cooldownS*second to the failure backoff, so a cooldown_s==0 project
// was "always eligible" there while the greedy pack treated it as a full
// priority interval (the same packer-vs-watchdog disagreement GAP-050
// produced). All consumers now apply the identical branch, which is a
// deliberate behavior change at those four sites rather than a no-op
// refactor: cooldown_s==0 + a recent completion is no longer instantly
// eligible anywhere. No live project uses cooldown_s==0 (0/256 at the time
// of the change), and the semantics are pinned by
// TestEligibilityEquivalence_BumpBackoffBlackout's projE row — do NOT
// "restore" the old per-site behavior without re-opening G5.
//
// SCHED-GAP-1661 pin-first: cooldownPinS > 0 wins over EVERY other base —
// cooldown_s, the dynamic interval, and the bump (Pick folds
// bump_cooldown_s into cooldownS, so the pin outranking cooldownS outranks
// the bump by construction; the SQL-side substitution sites pass the same
// bumped value). When the pin is absent (nil) or non-positive the
// resolution falls through to cooldownS exactly as before this change.
func effectiveCooldown(cooldownS int, priority float64, consecutiveFailures int, blackoutWindows []config.BlackoutWindow, now time.Time, calc *UrgencyCalculator, cooldownPinS *int) (cooldownDur time.Duration, skipMode bool) {
	// Pin-first (SCHED-GAP-1661): the operator pin outranks cooldown_s
	// (and any bump folded into it) and the dynamic interval. A nil or
	// non-positive pin falls through to the legacy resolution.
	if cooldownPinS != nil && *cooldownPinS > 0 {
		cooldownDur = time.Duration(*cooldownPinS) * time.Second
	} else {
		cooldownDur = time.Duration(cooldownS) * time.Second
		if cooldownS == 0 {
			// Dynamic: derive from priority via the urgency calculator.
			if calc != nil {
				cooldownDur = calc.ComputeInterval(priority)
			}
		}
	}
	// S-GAP-001: consecutive spawn failures back off exponentially.
	if consecutiveFailures > 0 {
		cooldownDur = FailureBackoff(cooldownDur, consecutiveFailures)
	}
	// Apply blackout slowdown if inside a peak-pricing window.
	if mult, inBlackout := config.ActiveMultiplier(blackoutWindows, now); inBlackout {
		if mult <= 0 {
			return cooldownDur, true // skip mode — don't spawn at all
		}
		if mult > 1.0 {
			cooldownDur = time.Duration(float64(cooldownDur) * mult)
		}
	}
	return cooldownDur, false
}

// effectiveCooldownGate is the packer's use of the shared admission
// predicate (SCHED-GAP-1666): the SAME effectiveCooldown arithmetic the
// legacy wrapper below always applied, reached through the one predicate
// every entry point into the slot pool now consults. The packer claims no
// bypass — a packer tick is on-schedule by definition (the tasks-admission
// waiver is its own branch in the selection gates, unchanged).
func (p *Packer) effectiveCooldownGate(s scored, now time.Time) CooldownGateDecision {
	return effectiveCooldownGate(CooldownGateRequest{
		Project:             s.name,
		AdmissionMode:       s.admissionMode,
		CooldownS:           s.cooldownS,
		CooldownPinS:        s.cooldownPinS,
		Priority:            s.priority,
		ConsecutiveFailures: s.consecutiveFailures,
		LastTickStatus:      s.lastTickStatus,
		LastCompleted:       s.lastTickAt,
		Workdir:             s.workdir,
		BoardOwnership:      s.boardOwnership,
		BlackoutWindows:     p.blackoutWindows,
		Calculator:          p.calculator,
		// SCHED-GAP-17089: the infra-requeue facts pre-loaded on the scored
		// row during Pick (the failure_cause.go single authority), so the
		// legacy path's gate decision and every other entry point's are the
		// identical predicate.
		InfraFailed: s.infraFailed,
		InfraStreak: s.infraStreak,
		// SCHED-GAP-17096: the lane's retry-soon state rides the shared
		// gate like the packers' and the mirror's — the identical
		// predicate everywhere.
		GatewayRetry: s.gwRetry,
	}, now)
}

// effectiveCooldownDur resolves the receiver's calculator and blackout
// windows and delegates to the shared effectiveCooldown (ADV-R03 / G5).
// Kept as a method so packer.go's internal callers (the greedy pack and
// isOverdue) are unchanged. s.cooldownS is the POST-BUMP cooldown: Pick
// folds bump_cooldown_s into s.cooldownS while scoring rows (see the
// SCHED-GAP-107 block above), so the bump is already reflected here —
// which is why loop.go's watchdog feeds its own SQL-side bump value into
// the same package-level function instead.
//
// SCHED-GAP-1666: this is now a thin projection of the shared gate, so the
// packer's effective-cooldown decision and every other entry point's are the
// identical predicate.
func (p *Packer) effectiveCooldownDur(s scored, now time.Time) (cooldownDur time.Duration, skipMode bool) {
	dec := p.effectiveCooldownGate(s, now)
	return dec.Cooldown, dec.SkipMode
}

// isOverdue reports whether an enabled, not-running project is due under the
// GAP-011 hard rule: its time since last completed tick is STRICTLY greater
// than 2x its effective cooldown. The reference clock is last_tick_completed,
// falling back to created_at for projects that have never completed — a
// never-completed project counts as never cooldown-satisfied, so once past
// 2x it is due. Projects with no usable timestamp are never overdue; a
// skip-mode blackout (multiplier <= 0) suspends due selection entirely.
func (p *Packer) isOverdue(s scored, now time.Time) bool {
	cd, skipMode := p.effectiveCooldownDur(s, now)
	if skipMode {
		return false
	}
	ref := s.createdAt
	if s.lastTickAt != nil {
		ref = *s.lastTickAt
	}
	if ref.IsZero() {
		return false
	}
	age := now.Sub(ref)
	if age < 0 {
		return false
	}
	return age > 2*cd
}

// packed renders the scored project as a PackedProject for selection output.
func (s scored) packed() PackedProject {
	return PackedProject{
		LaneClass:            s.laneClass,
		Name:                 s.name,
		Priority:             s.priority,
		Weight:               s.weight,
		Urgency:              s.urgency,
		Workdir:              s.workdir,
		RepoURL:              s.repoURL,
		Command:              s.command,
		Model:                s.model,
		Provider:             s.provider,
		FallbackModel:        s.fallbackModel,
		FallbackProvider:     s.fallbackProvider,
		NoGlobalFallback:     s.noGlobalFallback,
		ModelChain:           s.modelChain,
		IdleModel:            s.idleModel,
		IdleProvider:         s.idleProvider,
		WorkerModel:          s.workerModel,
		WorkerProvider:       s.workerProvider,
		GatewayKey:           s.gatewayKey,
		Deliver:              s.deliver,
		DeliverMode:          s.deliverMode,
		Prompt:               s.prompt,
		PromptMode:           s.promptMode,
		NamespacePrompt:      s.namespaceDefaultPmt,
		NamespaceChain:       s.namespaceChain,
		RoutingMode:          s.routingMode,
		NamespaceRoutingMode: s.namespaceRoutingMode,
		NamespaceID:          s.namespaceID,
		// SCHED-GAP-1688 AC5: the hook's lane + namespace switches ride the
		// row to Spawn(), which resolves lane > namespace > global env.
		IdleIntervention:          s.idleIntervention,
		NamespaceIdleIntervention: s.nsIdleIntervention,
	}
}

// Budget returns the current weight budget.
func (p *Packer) Budget() int { return p.budget }

// ListEnabled returns all enabled projects as PackedProject for simulation.
func (p *Packer) ListEnabled(ctx interface{}) ([]PackedProject, error) {
	classes, err := loadLaneClasses(p.db)
	if err != nil {
		return nil, err
	}
	rows, err := p.db.Query(`
		SELECT name, weight, priority, workdir, repo_url
		FROM projects WHERE enabled = 1
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PackedProject
	for rows.Next() {
		var pp PackedProject
		if err := rows.Scan(&pp.Name, &pp.Weight, &pp.Priority, &pp.Workdir, &pp.RepoURL); err != nil {
			return nil, err
		}
		pp.LaneClass = classes[pp.Name]
		out = append(out, pp)
	}
	return out, rows.Err()
}
