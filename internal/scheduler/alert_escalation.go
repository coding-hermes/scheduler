package scheduler

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/coding-hermes/scheduler/internal/bus"
	"github.com/coding-hermes/scheduler/internal/clock"
)

// AlertEscalator checks scheduler health, project starvation, and failure
// patterns after each evaluation cycle and emits events at escalating severity.
type AlertEscalator struct {
	// clk is this component's time seam (SCHED-GAP-169). The zero value
	// reads as the wall clock; NewLoop propagates its own clock here so a
	// test that installs a simulator clock drives the whole component tree,
	// not just evaluate().
	clk    clockSeam
	db     *sql.DB
	events *EventLogger
	// autoDisable configures per-project failure-rate auto-disable
	// (SCHED-GAP-018). failureRate <= 0 = feature off.
	autoDisable autoDisablePolicy
	// bus (REMOTE-004, §3) publishes lane-state transitions. The zero
	// value (nil client) is the disabled/no-op bus — every publish is
	// best-effort and cannot error.
	bus *SchedulerBus
	// budgetHolds (SCHED-GAP-1614) is the packer's CURRENT per-namespace
	// in-hold view, installed per health pass by Loop.evaluate via
	// SetBudgetHolds. A lane whose namespace is in this map AND in the
	// namespace's held-eligible roster is held by budget, and its
	// starvation check escalates as "held by budget ns=X" (MEDIUM, same
	// severity/throttle) instead of "starved" — the hold event already
	// explains WHY nothing ran, so the escalation names the hold rather
	// than double-warning. nil/empty = no hold knowledge; behaviour is
	// byte-identical to pre-1614.
	budgetHolds map[string]BudgetHoldView
	// infraThrottle (SCHED-GAP-128) is the in-process memory of the last
	// emission per (project, finding-class) tuple — the fast path of the
	// shared-infra alert throttle. The durable half of that memory is the
	// events table itself (lastInfraAlertEvent), because this escalator is
	// constructed fresh on every evaluation pass. nil is legal: the durable
	// lookup still applies.
	infraThrottle *infraAlertThrottle
	// infraWindow (SCHED-GAP-128) is the resolved throttle window for
	// shared-infra alerts. 0 = DefaultInfraAlertThrottleWindow.
	infraWindow time.Duration
}

// NewAlertEscalator creates an escalator backed by db and events. The
// autoDisable policy enables per-project failure-rate auto-disable when
// autoDisable.failureRate > 0 (SCHED-GAP-018); a zero-value policy leaves
// the feature off. The shared-infra alert throttle (SCHED-GAP-128) starts
// with the env-resolved window (SCHEDULER_INFRA_ALERT_THROTTLE, default
// DefaultInfraAlertThrottleWindow).
func NewAlertEscalator(db *sql.DB, events *EventLogger, autoDisable autoDisablePolicy) *AlertEscalator {
	return &AlertEscalator{
		db:            db,
		events:        events,
		autoDisable:   autoDisable,
		infraThrottle: newInfraAlertThrottle(),
		infraWindow:   infraAlertWindowFromEnv(),
	}
}

// SetSchedulerBus installs the lane-state publisher (REMOTE-004). nil or a
// disabled bus leaves the escalator silent. Loop.SetSchedulerBus
// propagates here (called once at boot, after the escalator exists).
func (ae *AlertEscalator) SetSchedulerBus(b *SchedulerBus) {
	if b == nil || !b.Enabled() {
		ae.bus = nil
		return
	}
	ae.bus = b
}

// NewAlertEscalatorWithPolicy builds an escalator whose auto-disable policy is
// passed as loose values instead of the package-private autoDisablePolicy type
// (SCHED-GAP-173). Behaviour is identical to NewAlertEscalator — the same
// struct and the same policy semantics — and the enforcer logic itself is
// untouched; this only makes the REAL enforcer constructible from outside this
// package. The status-surface parity test (internal/api) uses it to run
// CheckFailureRateAutoDisable over the very window that
// computeProjectFailureRates reports, so "armed" can be compared against what
// the enforcer would actually do rather than against a re-implemented oracle.
func NewAlertEscalatorWithPolicy(db *sql.DB, events *EventLogger, failureRate float64, window, minTicks int) *AlertEscalator {
	return NewAlertEscalator(db, events, autoDisablePolicy{failureRate: failureRate, window: window, minTicks: minTicks})
}

// CheckSchedulerHealth emits CRITICAL if the scheduler has not evaluated in
// more than 10 minutes.
func (ae *AlertEscalator) CheckSchedulerHealth(ctx context.Context, lastEval time.Time) error {
	if lastEval.IsZero() {
		ae.events.Emit(ctx, SeverityCritical, "escalation", "scheduler not evaluating — never ran", map[string]any{
			"age_seconds": -1,
		})
		return nil
	}

	age := ae.clock().Since(lastEval)
	if age > 10*time.Minute {
		ae.events.Emit(ctx, SeverityCritical, "escalation",
			fmt.Sprintf("scheduler not evaluating — last eval %v ago", age.Round(time.Second)),
			map[string]any{
				"last_eval":   lastEval.Format(time.RFC3339),
				"age_seconds": age.Seconds(),
			})
	}
	return nil
}

// starvationThrottleWindow is the minimum spacing between consecutive
// starvation events for the same project (SCHED-GAP-014). The daemon
// evaluates roughly every 60s, so without throttling a starved project
// generates ~1 MEDIUM event/minute forever — 179 events in 33 minutes were
// observed across 20 projects. The escalator is constructed fresh on every
// evaluation cycle (tick_process.go), so the throttle survives by querying
// the events table for the last starvation event timestamp per project.
const starvationThrottleWindow = 30 * time.Minute

// consecutiveFailureThrottleWindow is the minimum spacing between consecutive
// consecutive-failure HIGH events for the same project (SCHED-GAP-137c). The
// escalator is constructed fresh on every health pass (tick_process.go), so a
// permanently-failing project would re-emit HIGH on every pass; the throttle
// survives across escalator instances via the events table, mirroring
// starvationThrottleWindow / CheckStarvation (SCHED-GAP-014).
const consecutiveFailureThrottleWindow = 30 * time.Minute

// lastStarvationEvent returns the created_at timestamp of the most recent
// MEDIUM starvation event for the given project, or ok=false if none exists.
// Uses json_extract for exact project-name matching (parameter-bound, no
// string interpolation) so similarly-named projects don't collide.
func (ae *AlertEscalator) lastStarvationEvent(ctx context.Context, project string) (time.Time, bool) {
	var ts string
	err := ae.db.QueryRowContext(ctx,
		`SELECT created_at FROM events
		 WHERE severity = ? AND component = ? AND json_extract(details, '$.project') = ?
		 ORDER BY created_at DESC LIMIT 1`,
		string(SeverityMedium), "escalation", project).Scan(&ts)
	if err != nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// lastConsecutiveFailureEvent returns the created_at timestamp of the most
// recent HIGH consecutive-failures event for the given project, or ok=false if
// none exists. Mirrors lastStarvationEvent (SCHED-GAP-014) for SCHED-GAP-137c:
// parameter-bound json_extract project matching (no string interpolation), so
// similarly-named projects don't collide. The message LIKE filter keys on the
// stable phrase "consecutive failures" because the project name is embedded in
// the message text; json_extract alone is already exact, but the LIKE keeps
// this query self-describing about which event class it reads.
func (ae *AlertEscalator) lastConsecutiveFailureEvent(ctx context.Context, project string) (time.Time, bool) {
	var ts string
	err := ae.db.QueryRowContext(ctx,
		`SELECT created_at FROM events
		 WHERE severity = ? AND component = ? AND message LIKE ? AND json_extract(details, '$.project') = ?
		 ORDER BY created_at DESC LIMIT 1`,
		string(SeverityHigh), "escalation", "%consecutive failures%", project).Scan(&ts)
	if err != nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// SetBudgetHolds installs the packer's CURRENT per-namespace in-hold view
// (SCHED-GAP-1614). Pass nil to clear (behaviour reverts to pre-1614).
func (ae *AlertEscalator) SetBudgetHolds(holds map[string]BudgetHoldView) {
	ae.budgetHolds = holds
}

// CheckStarvation emits MEDIUM for each enabled project that has not had a
// completed tick in more than 2× its configured maximum interval. Events are
// throttled per-project: a starvation event is emitted at most once per
// starvationThrottleWindow per project (SCHED-GAP-014).
//
// SCHED-GAP-1614: a lane whose namespace is currently in budget-hold and
// whose name is in the namespace's held-eligible roster escalates as
// "lane held by budget ns=<id>" (MEDIUM, same throttle) instead of
// "project starved" — the weight-budget hold explains why nothing ran, so
// the escalation must name the hold, not double-warning as starvation.
// The never-completed guard below applies equally (a held lane that never
// completed a tick is held work by definition, not a new hold worth its own
// event class).
func (ae *AlertEscalator) CheckStarvation(ctx context.Context) error {
	// Query enabled projects with their intervals.
	prows, err := ae.db.QueryContext(ctx,
		`SELECT name, cooldown_s FROM projects WHERE enabled = 1`)
	if err != nil {
		return fmt.Errorf("query projects: %w", err)
	}
	defer prows.Close()

	type projInfo struct {
		name     string
		cooldown int
	}
	var projects []projInfo
	for prows.Next() {
		var p projInfo
		if err := prows.Scan(&p.name, &p.cooldown); err != nil {
			log.Printf("ESCALATION: scan project: %v", err)
			continue
		}
		projects = append(projects, p)
	}
	if err := prows.Err(); err != nil {
		return fmt.Errorf("iter projects: %w", err)
	}

	// Get last completed tick per project.
	crows, err := ae.db.QueryContext(ctx,
		`SELECT project_name, MAX(completed_at) FROM ticks WHERE status = 'completed' GROUP BY project_name`)
	if err != nil {
		return fmt.Errorf("query completions: %w", err)
	}
	defer crows.Close()

	lastCompleted := make(map[string]time.Time)
	for crows.Next() {
		var name string
		var ts string
		if err := crows.Scan(&name, &ts); err != nil {
			log.Printf("ESCALATION: scan completion: %v", err)
			continue
		}
		t, err := time.Parse(time.RFC3339, ts)
		if err != nil {
			log.Printf("ESCALATION: parse time %q: %v", ts, err)
			continue
		}
		lastCompleted[name] = t
	}
	if err := crows.Err(); err != nil {
		return fmt.Errorf("iter completions: %w", err)
	}

	// Check each project for starvation.
	now := ae.clock().Now()
	for _, proj := range projects {
		last, ok := lastCompleted[proj.name]
		if !ok {
			// Never completed a tick — not necessarily starved if it just
			// started.
			continue
		}
		age := now.Sub(last)
		threshold := time.Duration(proj.cooldown) * time.Second * 2
		if age > threshold {
			// SCHED-GAP-1614: reconcile with the budget hold FIRST — a lane
			// its namespace currently holds is held by budget, not starved.
			if v, held := ae.heldByView(proj.name); held {
				if lastEmit, ok := ae.lastStarvationEvent(ctx, proj.name); ok {
					if now.Sub(lastEmit) < starvationThrottleWindow {
						continue
					}
				}
				ae.events.Emit(ctx, SeverityMedium, "escalation",
					fmt.Sprintf("lane held by budget ns=%s: %s — last tick %v ago, cooldown %ds",
						v.NamespaceID, proj.name, age.Round(time.Second), proj.cooldown),
					map[string]any{
						"project":        proj.name,
						"held_by_budget": true,
						"namespace":      v.NamespaceID,
						"hold_demand":    v.Demand,
						"hold_alloc":     v.Alloc,
						"last_tick":      last.Format(time.RFC3339),
						"cooldown":       proj.cooldown,
						"age_seconds":    age.Seconds(),
					})
				continue
			}
			// SCHED-GAP-014: throttle — only emit if no starvation event for
			// this project was recorded within the throttle window. This
			// prevents ~1 event/minute spam while still emitting once every
			// 30 minutes so the signal is not suppressed forever.
			if lastEmit, ok := ae.lastStarvationEvent(ctx, proj.name); ok {
				if now.Sub(lastEmit) < starvationThrottleWindow {
					continue
				}
			}
			ae.events.Emit(ctx, SeverityMedium, "escalation",
				fmt.Sprintf("project starved: %s — last tick %v ago, cooldown %ds",
					proj.name, age.Round(time.Second), proj.cooldown),
				map[string]any{
					"project":     proj.name,
					"last_tick":   last.Format(time.RFC3339),
					"cooldown":    proj.cooldown,
					"age_seconds": age.Seconds(),
				})
		}
	}
	return nil
}

// heldByView (SCHED-GAP-1614) returns the view of the namespace currently
// holding lane (roster membership scan — the fleet's namespace count is
// small, so a linear scan over the per-pass snapshot beats maintaining a
// per-lane index), or ok=false when no installed view holds it.
func (ae *AlertEscalator) heldByView(lane string) (BudgetHoldView, bool) {
	if ae.budgetHolds == nil {
		return BudgetHoldView{}, false
	}
	for _, v := range ae.budgetHolds {
		if v.Held(lane) {
			return v, true
		}
	}
	return BudgetHoldView{}, false
}

// CheckConsecutiveFailures emits HIGH for any project with more than 3
// consecutive failed ticks (no completed tick interspersed). Events are
// throttled per-project via the events table (same pattern as CheckStarvation,
// SCHED-GAP-137c) so a permanently-failing lane emits at most one HIGH event
// per 30 minutes instead of one per health-check pass.
func (ae *AlertEscalator) CheckConsecutiveFailures(ctx context.Context) error {
	// Get all enabled project names.
	prows, err := ae.db.QueryContext(ctx, `SELECT name FROM projects WHERE enabled = 1`)
	if err != nil {
		return fmt.Errorf("query projects: %w", err)
	}
	defer prows.Close()

	var names []string
	for prows.Next() {
		var name string
		if err := prows.Scan(&name); err != nil {
			log.Printf("ESCALATION: scan project name: %v", err)
			continue
		}
		names = append(names, name)
	}
	if err := prows.Err(); err != nil {
		return fmt.Errorf("iter project names: %w", err)
	}

	for _, name := range names {
		rows, err := ae.db.QueryContext(ctx,
			`SELECT id, status FROM ticks WHERE project_name = ? ORDER BY completed_at DESC LIMIT 5`,
			name)
		if err != nil {
			log.Printf("ESCALATION: query ticks for %s: %v", name, err)
			continue
		}

		var failures []string
		consecutive := 0
		for rows.Next() {
			var tickID, status string
			if err := rows.Scan(&tickID, &status); err != nil {
				log.Printf("ESCALATION: scan tick: %v", err)
				continue
			}
			if status == "failed" || status == "timeout" {
				consecutive++
				failures = append(failures, tickID)
			} else {
				break // completed/queued/running breaks the streak
			}
		}
		rows.Close()

		if consecutive > 3 {
			// SCHED-GAP-137c: throttle — only emit if no consecutive-failures
			// HIGH event for this project was recorded within the throttle
			// window (same events-table pattern as CheckStarvation), so a
			// stuck project emits once per crossing, not once per health pass.
			if lastEmit, ok := ae.lastConsecutiveFailureEvent(ctx, name); ok {
				if ae.clock().Since(lastEmit) < consecutiveFailureThrottleWindow {
					continue
				}
			}
			ae.events.Emit(ctx, SeverityHigh, "escalation",
				fmt.Sprintf("more than 3 consecutive failures: %s", name),
				map[string]any{
					"project":              name,
					"consecutive_failures": consecutive,
					"last_failure":         failures[0],
				})
		}
	}
	return nil
}

// CheckDuplicateWorkdirs emits HIGH for any pair of ENABLED projects sharing
// the same workdir. Two active foremen pointing at one directory split ticks
// unpredictably and can both commit to the same board (INFRA-009: ghost
// project `heading` duplicated `HEADING`'s workdir, spawned a tick, and
// committed into HEADING's repo). The create-path guard (database/projects.go)
// prevents new duplicates; this check flags any that already exist so the
// fleet audit surfaces them instead of letting them run silently.
//
// SCHED-GAP-128: the finding rides EmitInfraFinding, so an unchanged
// duplicate group re-emits at most once per infraAlertWindowOrDefault instead
// of HIGH on every health pass. The tuple is keyed on the group's canonical
// first member (the roster is also in the payload).
func (ae *AlertEscalator) CheckDuplicateWorkdirs(ctx context.Context) error {
	prows, err := ae.db.QueryContext(ctx,
		`SELECT name, workdir FROM projects WHERE enabled = 1 AND workdir != '' ORDER BY workdir, name`)
	if err != nil {
		return fmt.Errorf("query enabled projects: %w", err)
	}
	defer prows.Close()

	byWorkdir := make(map[string][]string)
	for prows.Next() {
		var name, workdir string
		if err := prows.Scan(&name, &workdir); err != nil {
			log.Printf("ESCALATION: scan workdir project: %v", err)
			continue
		}
		key := strings.ToLower(workdir)
		byWorkdir[key] = append(byWorkdir[key], name)
	}
	if err := prows.Err(); err != nil {
		return fmt.Errorf("iter workdir projects: %w", err)
	}

	for wd, names := range byWorkdir {
		if len(names) < 2 {
			continue
		}
		keyed := append([]string(nil), names...)
		sort.Strings(keyed)
		ae.EmitInfraFinding(ctx, SeverityHigh, "escalation", keyed[0], InfraAlertDuplicateWorkdir,
			fmt.Sprintf("duplicate workdir: %d enabled projects share %s", len(names), wd),
			map[string]any{
				"workdir":  wd,
				"projects": names,
			})
	}
	return nil
}

// CheckFailureRateAutoDisable disables enabled projects whose recent failure
// rate meets or exceeds the configured threshold (SCHED-GAP-018). A project
// is auto-disabled only when ALL of the following hold:
//   - the feature is on (autoDisable.failureRate > 0);
//   - the project is currently enabled;
//   - the project has at least autoDisable.minTicks completed ticks within
//     the last autoDisable.window ticks;
//   - the failure rate (failed+timeout / total) >= autoDisable.failureRate.
//
// On disable, the projects row is updated (enabled=0) and a HIGH event is
// emitted with the computed details. This check runs only from RunAll (the
// eval cycle), never inside spawn paths.
func (ae *AlertEscalator) CheckFailureRateAutoDisable(ctx context.Context) error {
	if ae.autoDisable.failureRate <= 0 {
		return nil // feature off
	}
	window := ae.autoDisable.window
	if window <= 0 {
		window = 100
	}
	minTicks := ae.autoDisable.minTicks
	if minTicks <= 0 {
		minTicks = 50
	}

	// Get all enabled project names.
	prows, err := ae.db.QueryContext(ctx, `SELECT name FROM projects WHERE enabled = 1`)
	if err != nil {
		return fmt.Errorf("query projects for auto-disable: %w", err)
	}
	defer prows.Close()

	var names []string
	for prows.Next() {
		var name string
		if err := prows.Scan(&name); err != nil {
			log.Printf("AUTO-DISABLE: scan project name: %v", err)
			continue
		}
		names = append(names, name)
	}
	if err := prows.Err(); err != nil {
		return fmt.Errorf("iter project names for auto-disable: %w", err)
	}

	for _, name := range names {
		// SCHED-GAP-1608: the tuple predicate (orphan_exclusion.go) is shared
		// with the API status surface — the SQL gains ticks.orphan_reason and
		// every exclusion rides on one verdict, never a re-declared carve-out.
		rows, err := ae.db.QueryContext(ctx,
			`SELECT status, COALESCE(error, ''), COALESCE(orphan_reason, '') FROM ticks
			 WHERE project_name = ? AND completed_at IS NOT NULL
			 ORDER BY spawned_at DESC LIMIT ?`,
			name, window)
		if err != nil {
			log.Printf("AUTO-DISABLE: query ticks for %s: %v", name, err)
			continue
		}

		var failed, total int
		for rows.Next() {
			var status, errText, orphanReason string
			if err := rows.Scan(&status, &errText, &orphanReason); err != nil {
				continue
			}
			// One shared predicate for failed+timeout rows: operator-induced
			// drain reaps (orphan_reason drain_timeout / operator_restart, or
			// the legacy row that carries only the abort error text) never
			// reached the project, and harness-class spawn refusals say
			// nothing about it either (SCHED-GAP-134 — 2026-09-16: six of
			// the fleet's top foreman lanes were auto-disabled on 90/100
			// gateway-drain 503s during a graceful gateway restart).
			if !FailureIsLaneAttributableT(status, errText, orphanReason) {
				continue
			}
			total++
			if status == "failed" || status == "timeout" {
				failed++
			}
		}
		rows.Close()

		if total < minTicks {
			continue // sample size too small
		}

		rate := float64(failed) / float64(total)
		if rate < ae.autoDisable.failureRate {
			continue // below threshold
		}

		// Disable the project (GAP-044: stamp provenance — who/when/why —
		// so disabled fleet state stays auditable).
		nowStr := ae.clock().Now().UTC().Format(time.RFC3339)
		reason := fmt.Sprintf("failure rate %.1f%% (%d/%d ticks, window %d, threshold %.2f)",
			rate*100, failed, total, window, ae.autoDisable.failureRate)
		_, err = ae.db.ExecContext(ctx,
			`UPDATE projects SET enabled = 0, disabled_at = ?, disabled_by = 'auto-disable', disabled_reason = ?, updated_at = ? WHERE name = ? AND enabled = 1`,
			nowStr, reason, nowStr, name)
		if err != nil {
			log.Printf("AUTO-DISABLE: failed to disable %s: %v", name, err)
			continue
		}

		log.Printf("AUTO-DISABLE: disabled %s — failure_rate=%.4f (%d/%d, window=%d, threshold=%.2f)",
			name, rate, failed, total, window, ae.autoDisable.failureRate)

		// REMOTE-004 (§3): a lane just changed state (enabled → disabled by
		// the auto-disable path). Publish the transition on the federation
		// bus. Best-effort by construction: the nil/bus-less escalator and
		// the disabled bus are no-ops, and the publish cannot error.
		if ae.bus.Enabled() {
			ae.bus.PublishLaneState(ctx, name, bus.LaneStateDisabled)
		}

		ae.events.Emit(ctx, SeverityHigh, "auto-disable",
			fmt.Sprintf("project auto-disabled: %s — %.1f%% failure rate (%d/%d ticks)", name, rate*100, failed, total),
			map[string]any{
				"project":         name,
				"failure_rate":    rate,
				"failed":          failed,
				"total":           total,
				"window":          window,
				"min_ticks":       minTicks,
				"threshold":       ae.autoDisable.failureRate,
				"disabled_at":     nowStr,
				"disabled_by":     "auto-disable",
				"disabled_reason": reason,
			})
	}
	return nil
}

// Canonical TRANSPORT-CLASS failure markers (SCHED-GAP-143), persisted in
// ticks.failure_reason (migration v33). One error class had to be named
// loudly enough to be checkable in SQL: on 2026-09-17 every one of the 45
// failed ticks in the day was a `503 Gateway is draining` refusal from two
// gateway restarts — zero lane-caused failures — and the same class had
// already mass-disabled hermes-dagger + hermes-canopy overnight
// (SCHED-GAP-134) because a refused tick was counted as a lane failure.
//
// FailureReasonGatewayDrain marks the gateway's drain refusal specifically;
// FailureReasonGatewayTransport marks every other harness-side class
// harnessFailure recognizes. An empty value is the safe default: the failure
// is not transport-class (project-side), exactly like every legacy row.
// SCHED-GAP-1641 adds FailureReasonInstantTurn: the SQL-auditable marker for
// a failed tick whose gateway turn was a ONE-SHOT — a near-zero-output
// instant response that pre-1641 accounted outcome=committed with a clean
// deliver (2026-09-25: 241 such ticks fleet-wide in one hour, no state.db
// sessions to contradict the healthy accounting).
const (
	FailureReasonGatewayDrain     = "gateway_drain"
	FailureReasonGatewayTransport = "gateway_transport"
	// FailureReasonInstantTurn (SCHED-GAP-1641) marks a failed tick whose
	// gateway turn was a ONE-SHOT — a near-zero-output instant response
	// (events ≤ instantTurnMaxEvents AND tokens_out ≤
	// instantTurnMaxTokensOut against a huge prompt) that pre-1641
	// accounted outcome=committed with a clean deliver. The 2026-09-25
	// burst served 241 such instant ticks fleet-wide in one hour with no
	// state.db sessions to contradict the healthy accounting.
	FailureReasonInstantTurn = "instant_turn"
	// SCHED-GAP-16940: the gateway ANSWERED with a 5xx that is not the drain
	// refusal, so the request reached it and its own upstream/handler failed.
	// The drop wrapper used to call this "gateway unreachable" and the class
	// column said gateway_transport — measured 2026-10-29: 13 of 24 failed
	// rows in 3h were 502 "timed out" (body carrying the router's own
	// "_router" envelope) or the gateway's 500, every one booked as a
	// transport failure. The distinction is a DIFFERENT OWNER (model/provider
	// hop, not the gateway listener) and a different runbook step, which is
	// why the code, not a guessed cause, names the class.
	FailureReasonGateway5xx = "gateway_5xx"
	// SCHED-GAP-16940: the scheduler's OWN drain reap. abortInFlightTicks
	// stamps this text when a restart could not drain; the row was classed
	// gateway_transport, i.e. the operator's restart was charged to the
	// gateway. Measured 2026-10-29: 17 of 44 failed rows in 24h carried
	// gateway_transport + orphan_reason=drain_timeout. The accounting carve
	// outs (SCHED-GAP-1608) already read orphan_reason and the abort text, so
	// this class changes NO charge — it makes the operator-facing column stop
	// claiming the gateway was at fault, and makes the P0 row's "zero ticks in
	// the gateway class" window measurable at all.
	FailureReasonOperatorRestart = "operator_restart"
	// SCHED-GAP-17088: the lane's PRE hook chain vetoed the spawn
	// (internal/lanehook/runner.go ErrHookFailed, wrapped by slot_pool.go as
	// "hook_failed:<id> — <err>"). The veto fired BEFORE the gateway spawn,
	// so the gateway refused nothing — the class must not claim its hop.
	FailureReasonHookFailed = "hook_failed"
	// SCHED-GAP-16982: the Crier relay/bus refused the dispatch (4xx) before
	// the project was reached. This is NOT gateway_transport: the gateway
	// never saw the tick. Naming the relay hop keeps the operator-facing
	// class honest and makes the refusal SQL-auditable like every other
	// harness-side class.
	FailureReasonDispatchRefused = "dispatch_refused"
)

// failureReasonClass returns the canonical transport-class marker for a
// failed tick's error text, or "" when the failure is NOT transport-class.
// It is the single classifier behind ticks.failure_reason (lifecycle.Complete)
// and the consecutive-failures rule in spawn.go, so a drained gateway and a
// project-side crash can never be classified differently by two code paths.
//
// The closed vocabulary names the HOP that failed (SCHED-GAP-16940), never a
// cause the classifier did not observe: gateway_drain (the 503 refusal),
// gateway_5xx (the gateway answered 5xx — "not the drain"), gateway_transport
// (no HTTP answer at all), operator_restart (our own drain reap),
// session_silent / sleep_poll (scheduler-side kills), hook_failed (the lane's
// PRE hook chain vetoed the spawn, SCHED-GAP-17088), instant_turn (a one-shot
// gateway turn).
func failureReasonClass(errText string) string {
	if !harnessFailure(errText) {
		return ""
	}
	// SCHED-GAP-16940: OUR OWN drain reap comes first. The abort wording is
	// this package's marker for "the scheduler killed this tick on restart"
	// (OrphanAbortMarker), and before this branch it fell through to
	// gateway_transport — the operator's restart booked as a gateway fault.
	// Checked before every other branch: no gateway-side text can be present
	// in a drain reap, and the instant-turn / silence markers are more
	// specific than the transport fallback but never co-occur here.
	if strings.Contains(strings.ToLower(errText), OrphanAbortMarker) {
		return FailureReasonOperatorRestart
	}
	// SCHED-GAP-1641: the instant-turn marker rides the same machine
	// vocabulary — its sentinel text is in the harness marker list, so a
	// failed tick carrying it stamps failure_reason=instant_turn.
	if strings.Contains(errText, GatewayInstantTurnSentinel) {
		return FailureReasonInstantTurn
	}
	// SCHED-GAP-1707: the silence watchdog's verdict is its OWN class, not
	// gateway transport — the scheduler stopped the session, the gateway
	// carried it fine. Named session_silent so an operator reading
	// ticks.failure_reason sees the watchdog, and the row stays out of
	// per-project health accounting via the marker list in failureclass.go.
	if strings.Contains(strings.ToLower(errText), sessionSilentMarker) {
		return "session_silent"
	}
	// SCHED-GAP-1698: the poll-loop guard's verdict is its OWN class for the
	// same reason — the scheduler stopped a zero-advancement sleep-poll
	// session; the gateway carried it fine the whole time (which is exactly
	// why no idle deadline ever fired). Named sleep_poll so an operator reading
	// ticks.failure_reason sees the guard, and the row stays out of
	// per-project health accounting via the marker list in failureclass.go.
	// Checked BEFORE the transport fallback: the marker is more specific
	// than any transport class and the guard rides the same classification
	// site as the silence watchdog.
	if strings.Contains(strings.ToLower(errText), sessionPollLoopMarker) {
		return "sleep_poll"
	}
	// SCHED-GAP-17088: the lane's PRE hook chain vetoed the spawn. Named
	// hook_failed so an operator reading ticks.failure_reason sees the hook
	// hop — without this branch the row fell through to gateway_transport,
	// claiming the gateway refused a spawn that never reached it. The class
	// is a fixed token (the hook id is already in ticks.error via the
	// "hook_failed:<id> — …" wrapper); the marker is HookVetoMarker
	// (failureclass.go), the same single-authority constant the rate
	// surfaces classify with.
	if strings.HasPrefix(strings.ToLower(errText), HookVetoMarker) {
		return FailureReasonHookFailed
	}
	// SCHED-GAP-16982: the relay/bus refused the dispatch before any project
	// code ran. The class must name the RELAY hop — the gateway never saw
	// this tick — so it is neither gateway_transport nor project-side. Both
	// stable markers come from failureclass.go (the single authority).
	lowerDispatch := strings.ToLower(errText)
	if strings.Contains(lowerDispatch, DispatchRefusedMarker) ||
		strings.Contains(lowerDispatch, DispatchGuardMarker) {
		return FailureReasonDispatchRefused
	}
	if strings.Contains(strings.ToLower(errText), "draining") {
		return FailureReasonGatewayDrain
	}
	// SCHED-GAP-16940: the gateway ANSWERED 5xx. Reached only after the drain
	// branch (a drain 503 keeps its own class) and only for the status form
	// this package produces ("gateway POST: HTTP <code>: <detail>"). A 5xx is
	// the gateway telling us its upstream or its handler failed — the listen
	// socket was up, so calling it unreachable (the old wrapper wording) and
	// gateway_transport (the old class) named the wrong hop.
	if isGatewayHTTP5xx(errText) {
		return FailureReasonGateway5xx
	}
	return FailureReasonGatewayTransport
}

// isGatewayHTTP5xx reports whether a stored gateway error text carries a 5xx
// STATUS — i.e. the gateway answered — as opposed to a dial/stream failure
// where no HTTP status exists. The classifier is text-level by construction
// (see failureReasonClass): the stored row, not the live error value, is what
// every surface reads, so the same string must produce the same verdict later.
// Deliberately narrow: it requires the "http 5xx" token followed by a
// separator, so a body that merely mentions a number cannot flip the class.
func isGatewayHTTP5xx(errText string) bool {
	lower := strings.ToLower(errText)
	for i := 0; ; {
		j := strings.Index(lower[i:], "http 5")
		if j < 0 {
			return false
		}
		at := i + j + len("http 5")
		if at < len(lower) && lower[at] >= '0' && lower[at] <= '9' {
			return true
		}
		i = at
	}
}

// harnessFailure and its marker list live in failureclass.go — the shared
// classifier both this package's auto-disable enforcer and the API status
// surface call (SCHED-GAP-173). Never re-declare the markers here.

// RunAll executes all escalation checks. Errors from individual checks
// are logged but not propagated — one check failing does not block the others.
func (ae *AlertEscalator) RunAll(ctx context.Context, lastEval time.Time) error {
	if err := ae.CheckSchedulerHealth(ctx, lastEval); err != nil {
		log.Printf("ESCALATION: health check error: %v", err)
	}
	if err := ae.CheckStarvation(ctx); err != nil {
		log.Printf("ESCALATION: starvation check error: %v", err)
	}
	if err := ae.CheckConsecutiveFailures(ctx); err != nil {
		log.Printf("ESCALATION: consecutive failures check error: %v", err)
	}
	if err := ae.CheckDuplicateWorkdirs(ctx); err != nil {
		log.Printf("ESCALATION: duplicate workdir check error: %v", err)
	}
	if err := ae.CheckFailureRateAutoDisable(ctx); err != nil {
		log.Printf("ESCALATION: auto-disable check error: %v", err)
	}
	return nil
}

// SetClock installs the clock this AlertEscalator reads and waits on (SCHED-GAP-169).
// nil keeps the wall clock.
func (ae *AlertEscalator) SetClock(c clock.Clock) { ae.clk.Set(c) }

// clock returns the component's clock, never nil.
func (ae *AlertEscalator) clock() clock.Clock { return ae.clk.Get() }
