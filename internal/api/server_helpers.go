package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
	"github.com/coding-hermes/scheduler/internal/scheduler"
	"github.com/coding-hermes/scheduler/internal/version"
)

// failureRateQueryCount counts the number of SELECT-style queries issued
// by computeProjectFailureRates. It is the SCHED-PERF-002 test seam: the
// criteria require proof that the rewrite is a single round trip
// independent of the project count, and an atomic counter is the cheapest
// mechanism that does not depend on a custom database/sql driver wrapper
// (modernc.org/sqlite's driver surface is too rich to wrap reliably across
// versions). The counter is bumped exactly once per
// computeProjectFailureRates call, by the production code path below; tests
// reset it with failureRateQueryCount.Store(0) before invoking the
// function under test, then read it back. It is NOT a feature flag —
// every call always increments; the variable exists solely so tests can
// read the post-call value.
var failureRateQueryCount atomic.Int64

// failureRateQueryCountForTest returns the current value of
// failureRateQueryCount. Exported for tests; production callers do not need
// it (the counter is a no-op overhead and a successful handler will
// continue to issue exactly one SELECT on every call).
func failureRateQueryCountForTest() int64 {
	return failureRateQueryCount.Load()
}

// resetFailureRateQueryCountForTest sets the counter to zero. Exported for
// tests only; the production path never calls it.
func resetFailureRateQueryCountForTest() {
	failureRateQueryCount.Store(0)
}

// failureRateScannedRowCount counts the tick rows that reached the Go walk
// inside computeProjectFailureRates: one bump per successful rows.Scan.
// PERF-003 test seam: TestComputeProjectFailureRates_TruncatesInSQL asserts
// the SQL truncation by checking the scanned population equals
// sum(min(completed_ticks, window)) across real projects — not the full
// completed-tick count the pre-PERF-003 query materialised. Like
// failureRateQueryCount it is NOT a feature flag — every scanned row always
// increments it; the atomic add is ~20ns per row against a 20k-row walk.
var failureRateScannedRowCount atomic.Int64

// failureRateScannedRowCountForTest returns the current scanned-row count.
// Exported for tests only; production callers do not need it.
func failureRateScannedRowCountForTest() int64 {
	return failureRateScannedRowCount.Load()
}

// resetFailureRateScannedRowCountForTest sets the scanned-row counter to
// zero. Exported for tests only; the production path never calls it.
func resetFailureRateScannedRowCountForTest() {
	failureRateScannedRowCount.Store(0)
}

// -- helpers --

func writeJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(data)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// ── SCHED-GAP-1575-B: per-request deadlines for the heavy read surfaces ──
//
// The daemon opens ONE serialized SQLite connection (SetMaxOpenConns(1)) and
// the heavy read handlers issued ~12 sequential queries each on
// context.Background() with no deadline. One stalled helper — the events-table
// scan in spendByCostSource (PERF-001: ~43ms on 254k rows), the per-project
// failure-rate CTE (SCHED-PERF-002: 18-30s on 368 projects) or
// configDriftBlock (re-reads the live ~/.hermes/fleet.toml on every hit) —
// therefore hung the whole handler for as long as the query ran, and the
// caller got no bytes at all (no status code, no body).
//
// Live re-probe 2026-09-24 ~07:00 local, pre-fix:
//
//	GET /api/v1/live     -> 200 in 0.6ms
//	GET /api/v1/config   -> 200 in 0.3ms
//	GET /api/v1/projects -> 200 in 0.17s
//	GET /api/v1/status   -> curl exit 000 after an 8s bound, 0 bytes received
//
// The fix is at the CALL SITE, not in the helpers: every step of an
// instrumented handler runs under a deadline derived from the REQUEST context
// (so a client disconnect also stops the work) and the handler answers 504
// naming the step that blew the budget instead of hanging.

const (
	// readTimeoutDefault is the default deadline for the heavy DB-backed read
	// surfaces (status, projects, namespaces, ticks, groups, templates).
	// Overridable via --api-read-timeout / SCHEDULER_API_READ_TIMEOUT /
	// [api] read_timeout. 5s is ~100x the measured healthy /api/v1/status
	// cost on a fleet-sized DB, so it never trips on a healthy box and always
	// trips on the 18-30s failure-rate CTE that motivated the row.
	readTimeoutDefault = 5 * time.Second

	// livenessTimeout is the deadline for the DB-backed liveness surface
	// (/api/v1/health): a health probe that cannot answer within a second is
	// not healthy, and the DB-free /api/v1/live (SCHED-GAP-204-A) is the
	// watchdog's first probe anyway. /api/v1/health must fail FAST when its
	// DB call stalls instead of queueing behind tick work.
	livenessTimeout = 1 * time.Second

	// slowRequestWarnFraction is the share of the request budget at which
	// requestDeadline.finish emits exactly ONE structured WARN line naming
	// the handler and the slowest step (0.8 = 80% of the deadline). It exists
	// so an operator can see WHICH call is stalling before the deadline
	// trips.
	slowRequestWarnFraction = 0.8
)

// softSectionBudget bounds ONE optional section of a read handler
// (SCHED-GAP-16976).
//
// The status surface has two kinds of work. The REQUIRED fields answer the
// operator's core question — is the fleet running, is it paused, which build is
// live — and they are cheap. The rest (per-project failure rates, usage pools,
// spend reconciliation, running-wave aggregation, config drift) can take
// seconds under load, and when they did, the whole response became a 504 and the
// operator lost the cheap answers too: measured 2026-11-03 20:59:10,
// "SLOW-REQ: GET /api/v1/status 5.068s status=504 bytes=99" while the capacity
// guard was reading it. A monitoring surface that goes blind under exactly the
// load it exists to report is worse than useless.
//
// An optional section therefore runs under this budget. When it cannot finish,
// the section is named in the response's "partial" list and the handler still
// answers 200 with everything it did manage to compute.
const softSectionBudget = 1500 * time.Millisecond

// readTimeout returns the armed deadline for the heavy read surfaces: the
// value installed by SetReadTimeout, or readTimeoutDefault when unset (a
// Server built without it — unit tests, embedded use).
func (s *Server) readTimeout() time.Duration {
	if s.readDeadline > 0 {
		return s.readDeadline
	}
	return readTimeoutDefault
}

// writeTimeoutError writes the structured deadline response (SCHED-GAP-1575-B):
// HTTP 504 with the helper call that exceeded the request budget, so an
// operator can tell WHICH of a handler's DB steps stalled. The body shape is
// stable for machine consumption:
//
//	{"error":"deadline exceeded","helper":"spendByCostSource","detail":"context deadline exceeded"}
//
// Only the helper NAME is reported — never the SQL string, never the request
// body (logs and responses here are publicly replayable).
func writeTimeoutError(w http.ResponseWriter, helperName string, err error) {
	detail := "context deadline exceeded"
	if err != nil {
		detail = err.Error()
	}
	// A struct, not a map: encoding/json sorts map keys, which would put the
	// documented shape on the wire as detail/error/helper. The order here is
	// the documented one (error, helper, detail) and stays stable.
	writeJSON(w, http.StatusGatewayTimeout, struct {
		Error  string `json:"error"`
		Helper string `json:"helper"`
		Detail string `json:"detail"`
	}{
		Error:  "deadline exceeded",
		Helper: helperName,
		Detail: detail,
	})
}

// requestDeadline is the per-request deadline observer for the heavy read
// handlers (SCHED-GAP-1575-B). One per request, created by newRequestDeadline
// and closed by finish (always via defer). It carries:
//
//   - the deadline context to thread through every DB call of the handler,
//   - the name of the step currently executing, so check can name it in the
//     504 body, and
//   - a per-step elapsed span map, so finish can emit ONE WARN line naming
//     the slowest step when the request ran past slowRequestWarnFraction of
//     its budget.
//
// All time reads go through the server's clock seam (SCHED-GAP-169), never
// the stdlib — the deadline itself is enforced by context.WithTimeout.
type requestDeadline struct {
	handler string
	budget  time.Duration
	started time.Time
	step    string
	stepAt  time.Time
	spans   map[string]time.Duration
	// hook, when non-nil, is invoked with the step name as it starts. It is
	// the test seam that lets a test stall a NAMED step deterministically and
	// prove the deadline trips naming that step; production leaves it nil.
	hook   func(step string)
	now    func() time.Time
	since  func(time.Time) time.Duration
	cancel context.CancelFunc
}

// newRequestDeadline derives the request-scoped deadline context for handler
// from parent (the *http.Request context, so client cancellation propagates)
// and returns the observer that marks each step. A nil parent falls back to
// context.Background(); a non-positive budget falls back to
// readTimeoutDefault.
func (s *Server) newRequestDeadline(parent context.Context, handler string, budget time.Duration) (context.Context, *requestDeadline) {
	if budget <= 0 {
		budget = readTimeoutDefault
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	clk := s.clock()
	now := clk.Now()
	return ctx, &requestDeadline{
		handler: handler,
		budget:  budget,
		started: now,
		step:    "start",
		stepAt:  now,
		spans:   make(map[string]time.Duration),
		hook:    s.readStepHook,
		now:     clk.Now,
		since:   clk.Since,
		cancel:  cancel,
	}
}

// enter marks step as the currently executing step (closing the previous
// one's span) and runs the observer's test hook when one is installed.
func (d *requestDeadline) enter(step string) {
	if d == nil {
		return
	}
	d.closeStep()
	d.step = step
	if d.hook != nil {
		d.hook(step)
	}
}

// closeStep folds the elapsed time of the current step into the span map and
// restarts the step clock.
func (d *requestDeadline) closeStep() {
	if d == nil || d.step == "" || d.since == nil {
		return
	}
	d.spans[d.step] += d.since(d.stepAt)
	if d.now != nil {
		d.stepAt = d.now()
	}
}

// check closes the current step and reports whether the request may continue.
// When the deadline (or the client's own context) is done it writes the 504
// naming the step that blew the budget and returns false — the caller MUST
// return immediately, so the deadline is never silently swallowed.
func (d *requestDeadline) check(w http.ResponseWriter, ctx context.Context) bool {
	if d == nil {
		return true
	}
	d.closeStep()
	if err := ctx.Err(); err != nil {
		writeTimeoutError(w, d.step, err)
		return false
	}
	return true
}

// finish closes the request: it cancels the derived context (releasing the
// timer) and emits exactly ONE structured WARN line when the request ran past
// slowRequestWarnFraction of its budget, naming the handler and the slowest
// step. Safe on a nil observer. Always defer it.
func (d *requestDeadline) finish() {
	if d == nil {
		return
	}
	d.closeStep()
	if d.cancel != nil {
		d.cancel()
	}
	total := d.since(d.started)
	if total < time.Duration(float64(d.budget)*slowRequestWarnFraction) {
		return
	}
	step, stepElapsed := d.slowest()
	log.Printf("WARN: slow request handler=%s step=%s elapsed=%s slowest_step=%s slowest_step_elapsed=%s budget=%s",
		d.handler, d.step, total.Round(time.Millisecond), step, stepElapsed.Round(time.Millisecond), d.budget)
}

// slowest returns the step with the largest recorded span (empty + 0 when no
// step was ever marked).
func (d *requestDeadline) slowest() (string, time.Duration) {
	var name string
	for step, elapsed := range d.spans {
		if name == "" || elapsed > d.spans[name] {
			name = step
		}
	}
	if name == "" {
		return "", 0
	}
	return name, d.spans[name]
}

func splitPath(path string) []string {
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

// countActiveTicks counts the ticks currently in status='running' — the
// surface /api/v1/health, /api/v1/status (active_ticks) and the /api/v1/metrics
// ticks block all serve (SCHED-GAP-1622).
//
// SCHED-GAP-1622 (bounded health count): the COUNT must never exceed the
// health endpoint's livenessTimeout (server_helpers.go) — /api/v1/health has
// 504'd on this query under the fleet's pool contention, and a health probe
// that needs an unbounded scan is not a liveness signal. The query is bounded
// by the partial index idx_ticks_status_running (migration v46: one row PER
// RUNNING TICK, not one row per tick), so the count touches only live work
// and stays far inside both the health budget and the 5s read budget even at
// the fleet's tick-history size. Running ticks are a handful at once (the
// admission caps bound them), so the index-scan equivalence test
// (schedgap1622_health_count_test.go) proves the bound structurally — a
// timing assertion would flake under suite contention.
func countActiveTicks(ctx context.Context, db *sql.DB) int {
	var n int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ticks INDEXED BY idx_ticks_status_running WHERE status = 'running'`).Scan(&n)
	return n
}

// StallCensusEntry (SCHED-GAP-1755 AC 2) is one FAMILY's row in the
// /api/v1/health stall census: how many terminal ticks failed with the
// "stalled: no progress" contract text in the last 24h, how many terminal
// ticks the family ran in that window (the denominator), the per-turn
// deadline value armed for the family ('0s' = exempt), and whether the
// census text's value disagrees with the armed one (a stale row from before
// a knob change is still counted — the census reports history verbatim).
//
// Family = namespace: the census is keyed by namespace id so the row's
// acceptance criteria can be verified directly (duckbrain-sync <10%, qa
// <20% stall rate over the 24h window).
type StallCensusEntry struct {
	Family          string  `json:"family"`
	Stalls24h       int     `json:"stalls_24h"`
	Terminal24h     int     `json:"terminal_ticks_24h"`
	StallRate24h    float64 `json:"stall_rate_24h"`
	TurnDeadline    string  `json:"turn_deadline"` // armed value; "" = inherits global
	ExemptFromStall bool    `json:"exempt_from_turn_deadline"`
}

// stallCensus answers SCHED-GAP-1755 AC 2: a per-family stall census on
// /api/v1/health — one row per namespace that owns a terminal tick in the
// 24h window, ordered by stall count desc. The query joins the terminal
// ticks (completed_at NOT NULL) to their project's namespace; the stall
// predicate matches the exact contract text spawn.go builds
// ("stalled: no progress"). The turn_deadline column is read per namespace
// (the armed knob, "" = global inherit, "0s" = exempt) so the census names
// the deadline VALUE that governs the family.
//
// Bounded by the same 24h window the outcome counters use; the
// idx_ticks_status_completed partial index covers the terminal-tick count
// and the group join scales with the window, not tick history. Best-effort:
// a query error returns a nil map (the health payload just omits the census)
// and never a 504 — the handler's deadline protects it anyway.
func stallCensus(ctx context.Context, db *sql.DB) map[string]*StallCensusEntry {
	out := map[string]*StallCensusEntry{}
	rows, err := db.QueryContext(ctx, `
SELECT p.namespace_id,
       COUNT(*) AS terminal,
       SUM(CASE WHEN t.error LIKE 'stalled: no progress%' THEN 1 ELSE 0 END) AS stalls
FROM ticks t JOIN projects p ON t.project_name = p.name
WHERE t.completed_at IS NOT NULL
  AND t.completed_at <> ''
  AND julianday(t.completed_at) >= julianday('now', '-1 day')
GROUP BY p.namespace_id`)
	if err != nil {
		return out
	}
	defer rows.Close()
	// One pass: terminal/stall totals per namespace...
	total := map[string]int{}
	stalls := map[string]int{}
	for rows.Next() {
		var nsID string
		var term, st sql.NullInt64
		if err := rows.Scan(&nsID, &term, &st); err != nil {
			continue
		}
		total[nsID] = int(term.Int64)
		stalls[nsID] = int(st.Int64)
	}
	if rows.Err() != nil {
		return out
	}
	// ...then the armed knobs, in ONE indexed read.
	nsDeadline := map[string]string{}
	if dlRows, derr := db.QueryContext(ctx, `SELECT id, COALESCE(turn_deadline, '') FROM namespaces`); derr == nil {
		defer dlRows.Close()
		for dlRows.Next() {
			var id, raw string
			if dlRows.Scan(&id, &raw) == nil {
				nsDeadline[id] = raw
			}
		}
	}
	for nsID, term := range total {
		st := stalls[nsID]
		entry := &StallCensusEntry{
			Family:          nsID,
			Stalls24h:       st,
			Terminal24h:     term,
			TurnDeadline:    nsDeadline[nsID],
			ExemptFromStall: nsDeadline[nsID] == "0s",
		}
		if term > 0 {
			entry.StallRate24h = float64(st) / float64(term)
		}
		out[nsID] = entry
	}
	return out
}

func countRecentOutcomes(ctx context.Context, db *sql.DB) map[string]int {
	out := map[string]int{"completed": 0, "failed": 0, "timeout": 0}
	rows, err := db.QueryContext(ctx, `SELECT status, COUNT(*) FROM ticks WHERE completed_at IS NOT NULL GROUP BY status ORDER BY status`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err == nil {
			out[status] = count
		}
	}
	return out
}

// countZeroOutputCommitted24h (SCHED-GAP-205) counts completed ticks from
// the last 24h that billed non-zero output tokens but carry no commits and
// no output text — the historical signature of the zero-assistant
// completion the 205 completion gate now fails at spawn time
// ("zero assistant output with non-zero token usage"). The ticks table
// stores no assistant-message flag and no response text (schema v1:
// tokens/commits/error only), so the count is DERIVED from the same
// observable columns the gate keys on — status='completed', tokens_out>0,
// empty error text (a 205-failed row carries the sentinel in the error
// column; a legacy false-green completed row has none), and zero commits.
// Informational: after the fix lands the count drains to 0 within a day,
// giving operators a live before/after signal.
func countZeroOutputCommitted24h(ctx context.Context, db *sql.DB) int {
	var n int
	_ = db.QueryRowContext(ctx, `
SELECT COUNT(*)
FROM ticks
WHERE status = 'completed'
  AND completed_at IS NOT NULL AND completed_at <> ''
  AND julianday(completed_at) >= julianday('now', '-1 day')
  AND COALESCE(tokens_out, 0) > 0
  AND COALESCE(commits, 0) = 0
  AND COALESCE(code_commits, 0) = 0
  AND COALESCE(board_commits, 0) = 0
  AND (error IS NULL OR error = '')`).Scan(&n)
	return n
}

// laneFamilyRow is one family's rollup accumulator (SCHED-GAP-177).
type laneFamilyRow struct {
	lanes, output int
	maxStreak     int
	atThreshold   int
}

// laneFamilyOutputTotals (SCHED-GAP-177) rolls the four non-code families'
// output counters into one /api/v1/status block — the fleet-level answer to
// "are the qa/pm/sync/dogfood lanes producing anything?" without paging
// /api/v1/projects. One scan over projects: per family, the enabled-lane
// count, the family's summed lifetime output ticks, the highest zero-output
// streak currently on any lane in the family, and the lanes sitting AT or
// past the HIGH-event threshold (8) right now. The streak views read live
// counters — not the events table — so a lane that crossed before a restart
// stays visible. Fail-soft: any query error returns the zero block (the
// per-lane columns remain the source of truth).
func laneFamilyOutputTotals(ctx context.Context, db *sql.DB) map[string]any {
	fams := map[string]*laneFamilyRow{
		"qa": {}, "pm": {}, "sync": {}, "dogfood": {},
	}
	rows, err := db.QueryContext(ctx, `SELECT namespace_id, enabled,
		qa_output_count, qa_zero_output_streak,
		pm_output_count, pm_zero_output_streak,
		sync_output_count, sync_zero_output_streak,
		dogfood_output_count, dogfood_zero_output_streak
FROM projects`)
	if err != nil {
		return laneFamilyOutputBlock(fams)
	}
	defer rows.Close()
	for rows.Next() {
		var nsID string
		var enabled bool
		var qaOut, qaSt, pmOut, pmSt, syOut, sySt, doOut, doSt int
		if err := rows.Scan(&nsID, &enabled, &qaOut, &qaSt, &pmOut, &pmSt, &syOut, &sySt, &doOut, &doSt); err != nil {
			continue
		}
		out, streak, fam := laneFamilySelection(nsID, qaOut, qaSt, pmOut, pmSt, syOut, sySt, doOut, doSt)
		if fam == "" {
			continue
		}
		f := fams[fam]
		if enabled {
			f.lanes++
			f.output += out
			if streak > f.maxStreak {
				f.maxStreak = streak
			}
			if streak >= laneOutputAlertThreshold {
				f.atThreshold++
			}
		}
	}
	return laneFamilyOutputBlock(fams)
}

// laneOutputAlertThreshold is the /api/v1/status rollup's copy of the
// scheduler's laneOutputHighThreshold (8, from the SCHED-GAP-177 board row).
// The API package cannot import internal/scheduler (import cycle), so the
// value is duplicated here and pinned equal by test
// (TestLaneFamilyOutputTotals threshold arm) — a drift changes the
// at-threshold count, never the event itself.
const laneOutputAlertThreshold = 8

// laneFamilySelection resolves a project row's family, output count, and
// streak from its namespace and the eight counter columns — the same
// namespace mapping the runtime accounting and the v47 backfill use (sync
// resolves from either slug). fam is "" for non-family namespaces.
func laneFamilySelection(nsID string, qaOut, qaSt, pmOut, pmSt, syOut, sySt, doOut, doSt int) (out, streak int, fam string) {
	switch nsID {
	case "qa":
		return qaOut, qaSt, "qa"
	case "pm":
		return pmOut, pmSt, "pm"
	case "dogfood":
		return doOut, doSt, "dogfood"
	case "sync", "duckbrain-sync":
		return syOut, sySt, "sync"
	}
	return 0, 0, ""
}

// laneFamilyOutputBlock renders the family rollup block; split out so the
// query-error path returns the same shape as the populated one.
func laneFamilyOutputBlock(fams map[string]*laneFamilyRow) map[string]any {
	block := make(map[string]any, 4)
	for fam, f := range fams {
		block[fam] = map[string]any{
			"lanes":                    f.lanes,
			"output_ticks":             f.output,
			"max_zero_output_streak":   f.maxStreak,
			"lanes_at_alert_threshold": f.atThreshold,
		}
	}
	return block
}

// ProjectFailureRate is the per-project failure-rate breakdown for a single
// project over a window of recent ticks. It appears in /api/v1/status under
// the "projects_failure_rates" key (SCHED-GAP-018).
//
// SCHED-GAP-173: the counters describe PROJECT-ATTRIBUTABLE ticks only. A
// failed tick whose error the shared classifier (scheduler.HarnessFailure)
// marks as harness/infrastructure class — gateway unreachable, drain
// refusals, gateway auth failures, connection refused, exec fallback
// disabled, graceful-shutdown aborts — never reached the project, so it is
// excluded from BOTH counters, exactly as CheckFailureRateAutoDisable
// excludes it. failure_rate is therefore the very ratio the enforcer compares
// against its threshold: a lane whose whole window is gateway-drain noise
// reads failure_rate 0 and auto_disable_armed=false instead of 0.91/true.
type ProjectFailureRate struct {
	Failed      int     `json:"failed"`
	Total       int     `json:"total"`
	FailureRate float64 `json:"failure_rate"`

	// AutoDisableArmed reports whether this project currently meets the
	// auto-disable condition (GAP-047): the feature is enabled
	// (threshold > 0), the sample size reaches minTicks, and the failure
	// rate is at or above the threshold. It mirrors the exact condition in
	// internal/scheduler/alert_escalation.go CheckFailureRateAutoDisable —
	// including the harness-failure exclusion of the shared classifier
	// (SCHED-GAP-173), so armed is what the enforcer would actually do.
	AutoDisableArmed bool `json:"auto_disable_armed"`
}

// computeProjectFailureRates returns a per-project failure-rate breakdown
// computed over the last `window` completed ticks per project. Only projects
// with at least one tick in the window are included. "failed" counts both
// 'failed' and 'timeout' statuses (both are waste — non-completed outcomes),
// excluding failed ticks the shared harness classifier owns. "total" is the
// number of ticks in the window with a non-null completed_at (running/queued
// ticks are excluded) that are NOT harness-class failures. failure_rate =
// failed/total, rounded to 4 decimal places; it is 0 when the window holds no
// project-attributable tick at all (total 0 — 0/0 is NaN in Go and would
// break the JSON encoder).
//
// `threshold` and `minTicks` drive the AutoDisableArmed flag (GAP-047) and
// mirror the auto-disable policy in alert_escalation.go: armed when
// threshold > 0 && total >= minTicks && rate >= threshold, where rate is the
// unrounded project-attributable failed/total ratio (matching
// CheckFailureRateAutoDisable exactly).
func computeProjectFailureRates(ctx context.Context, db *sql.DB, window int, threshold float64, minTicks int) map[string]ProjectFailureRate {
	if window <= 0 {
		window = 100
	}
	// Mirror CheckFailureRateAutoDisable's effective sample-size default.
	if minTicks <= 0 {
		minTicks = 50
	}
	out := map[string]ProjectFailureRate{}

	// SCHED-PERF-002 — single-query failure-rate path.
	//
	// The previous shape was an N+1: a DISTINCT project-name list query
	// (368 rows) plus a per-project `SELECT status, error ORDER BY
	// spawned_at DESC LIMIT window` (~1 round trip per project). At
	// ~5 ms per project on a 368-project fleet, the inner loop alone
	// was ~2 s, and behind the daemon's SetMaxOpenConns(1) the
	// serialized contention with tick work pushed the whole handler
	// to 18-30 s on a busy day — past the 10 s urllib timeout in
	// fleet-cooldown-policy.py, which then silently stopped
	// regenerating fleet.toml.
	//
	// The instrumentation counter (failureRateQueryCount) is a test
	// seam: the SCHED-PERF-002 gitreins criteria require a proof
	// test that the rewrite is a single round trip independent of
	// the project count, and the counter is the cheapest mechanism
	// that does not depend on a custom driver wrapper (modernc's
	// driver surface is too rich to wrap reliably across versions).
	// It is bumped exactly once per computeProjectFailureRates call
	// — the production path below issues exactly one SELECT — and
	// it is the load-bearing assertion in
	// TestComputeProjectFailureRates_OneRoundTrip.
	//
	// The SCHED-PERF-002 single-query replacement pulled EVERY completed
	// tick of every existing project and let the Go walk below keep only
	// the newest `window` rows per project. Measured on the live DB
	// 2026-11-05: 84,776 rows materialised, 20,220 rows actually used
	// (4.2x over-fetch — whale projects with months of history dominate
	// the gap).
	//
	// PERF-003 truncates the row set in SQL instead. The bounds CTE
	// computes, per project, the spawned_at of the window-th-newest
	// completed tick (LIMIT 1 OFFSET window-1 over
	// idx_ticks_project_spawned(project_name, spawned_at)) and the join
	// keeps only that project's completed ticks at or after the cutoff,
	// newest-first. The handler now materialises exactly the rows the
	// walk consumes (live: 20,220). The Go walk still windows
	// defensively (TestComputeProjectFailureRates_WindowTruncation) so a
	// timestamp tie at the cutoff cannot leak an extra row into a
	// project's window.
	//
	// The COALESCE(..., '') around the cutoff is load-bearing: a project
	// with fewer than `window` completed ticks gets a NULL from the
	// OFFSET subquery, and a plain NULL cutoff silently returned only
	// the >= window projects (caught by the arms-disagree gate).
	// '' compares >= every spawned_at value, so short-history projects
	// keep their whole window.
	//
	// DOGFOOD-009 still holds: bounds is built FROM the `projects`
	// table, so only existing projects can join. A hard-deleted project
	// (purged row, e.g. eduos-e2e) leaves historical ticks behind;
	// without the filter those ticks resurfaced as ghost failure-rate
	// entries (failure_rate=1.0, auto_disable_armed=true) that could
	// never be cleared.
	//
	// SCHED-GAP-173 / SCHED-GAP-1608: harness-class rows and operator
	// drain reaps stay classified in Go (below), never re-declared in
	// SQL — the marker lists keep a single source of truth shared with
	// the enforcer.
	// Join-order pin — the join is written CROSS JOIN on purpose.
	// SQLite's optimizer (documented behaviour) never reorders a CROSS
	// JOIN, so `bounds b CROSS JOIN ticks t` pins projects as the outer
	// loop. The plain-JOIN spelling of this exact query lets the
	// optimizer flip the plan on databases without sqlite_stat1 rows:
	// EXPLAIN QUERY PLAN on an unanalyzed in-memory DB showed
	// "SCAN t USING INDEX idx_ticks_project_spawned" — every tick row
	// became an outer-loop iteration that re-ran the correlated cutoff
	// subquery — a measured 3.7s vs 47ms on an 83k-row fixture (21x
	// worse than even the pre-PERF-003 query). With the pinned order
	// each project costs one index seek for the cutoff plus one bounded
	// range scan (project_name=? AND spawned_at>cutoff).
	failureRateQueryCount.Add(1)
	rows, err := db.QueryContext(ctx,
		`WITH bounds AS (
		   SELECT p.name AS name,
		          COALESCE((SELECT c.spawned_at FROM ticks c
		                    WHERE c.project_name = p.name AND c.completed_at IS NOT NULL
		                    ORDER BY c.spawned_at DESC LIMIT 1 OFFSET ?), '') AS cutoff
		   FROM projects p)
		 SELECT t.project_name, t.status, COALESCE(t.error, ''),
		        COALESCE(t.orphan_reason, '')
		 FROM bounds b
		 CROSS JOIN ticks t ON t.project_name = b.name
		             AND t.completed_at IS NOT NULL
		             AND t.spawned_at >= b.cutoff
		 ORDER BY t.project_name DESC, t.spawned_at DESC`,
		window-1)
	if err != nil {
		return out
	}
	defer rows.Close()

	// Walk rows grouped per project, each project newest-first (the
	// project-group order — DESC since PERF-003 — is irrelevant: the
	// result is a map). A single
	// pass counts each project's most recent `window` ticks; the
	// harness classifier (SCHED-GAP-173 single source of truth,
	// failureclass.go) is applied in Go — never re-declared in SQL
	// so a marker-list change can never silently diverge between
	// this read surface and the enforcer.
	var (
		curName    string
		curSeen    int // ticks observed for curName (capped at window)
		curFailed  int
		curTotal   int
		hasCurrent bool
	)
	flush := func() {
		if !hasCurrent {
			return
		}
		// SCHED-GAP-173: total can legitimately be 0 (window's only
		// ticks were harness-class — gateway 503s). Emit the entry
		// anyway so a harness-blocked lane is visible (dropping it is
		// indistinguishable from "no ticks at all").
		rate := 0.0
		if curTotal > 0 {
			rate = float64(curFailed) / float64(curTotal)
		}
		// GAP-047: armed uses the UNROUNDED rate, exactly like
		// CheckFailureRateAutoDisable.
		armed := threshold > 0 && curTotal >= minTicks && rate >= threshold
		// Round to 4 decimals for clean JSON output.
		rate = float64(int(rate*10000)) / 10000
		out[curName] = ProjectFailureRate{
			Failed:           curFailed,
			Total:            curTotal,
			FailureRate:      rate,
			AutoDisableArmed: armed,
		}
	}

	for rows.Next() {
		var name, status, errText, orphanReason string
		if err := rows.Scan(&name, &status, &errText, &orphanReason); err != nil {
			continue
		}
		failureRateScannedRowCount.Add(1)
		// Project boundary (rows arrive grouped by project_name;
		// group order DESC since PERF-003).
		if hasCurrent && name != curName {
			flush()
			curName = name
			curSeen, curFailed, curTotal = 0, 0, 0
		} else if !hasCurrent {
			curName = name
			hasCurrent = true
		}
		// Per-project window: drop everything past the latest `window`
		// ticks. With ORDER BY spawned_at DESC inside each project
		// these are the most recent.
		if curSeen >= window {
			continue
		}
		curSeen++
		// SCHED-GAP-173 — single source of truth: the harness
		// classifier in scheduler.HarnessFailure (failureclass.go).
		// SCHED-GAP-1608 — one shared predicate with the enforcer:
		// the tuple classifier (orphan_exclusion.go) also excludes
		// operator-induced drain reaps — a failed/timeout row whose
		// orphan_reason is drain_timeout/operator_restart, or whose
		// only legacy signature is the "aborted by graceful shutdown"
		// error text — because an operator stopping the process says
		// nothing about the lane. Both surfaces now consume the exact
		// same verdict, so a noisy-drain window can no longer read
		// failure_rate=0.91/armed=true here while the enforcer parks
		// nothing (or vice versa).
		if !scheduler.FailureIsLaneAttributableT(status, errText, orphanReason) {
			continue
		}
		curTotal++
		if status == "failed" || status == "timeout" {
			curFailed++
		}
	}
	// Flush the final project (the loop body only flushes on
	// boundary change).
	flush()
	return out
}

func getLatestTick(ctx context.Context, db *sql.DB, project string) (*database.Tick, error) {
	row := db.QueryRowContext(ctx, `
		SELECT id, project_name, COALESCE(session_id,'') as session_id, status,
		       COALESCE(outcome,'') as outcome,
		       COALESCE(spawned_at,'') as spawned_at,
		       COALESCE(completed_at,'') as completed_at,
		       COALESCE(exit_code,0) as exit_code,
		       COALESCE(commits,0) as commits,
		       COALESCE(files_changed,0) as files_changed,
		       COALESCE(tokens_in,0) as tokens_in,
		       COALESCE(tokens_out,0) as tokens_out,
		       COALESCE(cost_usd,0.0) as cost_usd,
		       COALESCE(error,'') as error,
		       created_at,
		       COALESCE(dispatch_outcome,'') as dispatch_outcome,
		       COALESCE(dispatch_reason,'') as dispatch_reason
		FROM ticks WHERE project_name = ? ORDER BY spawned_at DESC LIMIT 1
	`, project)
	var t database.Tick
	err := row.Scan(&t.ID, &t.ProjectName, &t.SessionID, &t.Status, &t.Outcome,
		&t.SpawnedAt, &t.CompletedAt, &t.ExitCode, &t.Commits, &t.FilesChanged,
		&t.TokensIn, &t.TokensOut, &t.CostUSD, &t.Error, &t.CreatedAt,
		&t.DispatchOutcome, &t.DispatchReason)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func getTick(ctx context.Context, db *sql.DB, id string) (*database.Tick, error) {
	row := db.QueryRowContext(ctx, `
		SELECT id, project_name, COALESCE(session_id,'') as session_id, status,
		       COALESCE(outcome,'') as outcome,
		       COALESCE(spawned_at,'') as spawned_at,
		       COALESCE(completed_at,'') as completed_at,
		       COALESCE(exit_code,0) as exit_code,
		       COALESCE(commits,0) as commits,
		       COALESCE(files_changed,0) as files_changed,
		       COALESCE(tokens_in,0) as tokens_in,
		       COALESCE(tokens_out,0) as tokens_out,
		       COALESCE(cost_usd,0.0) as cost_usd,
		       COALESCE(error,'') as error,
		       created_at,
		       COALESCE(worker_count,0) as worker_count,
		       COALESCE(wave_recovery,0) as wave_recovery,
		       COALESCE(dispatch_outcome,'') as dispatch_outcome,
		       COALESCE(dispatch_reason,'') as dispatch_reason
		FROM ticks WHERE id = ?
	`, id)
	var t database.Tick
	err := row.Scan(&t.ID, &t.ProjectName, &t.SessionID, &t.Status, &t.Outcome,
		&t.SpawnedAt, &t.CompletedAt, &t.ExitCode, &t.Commits, &t.FilesChanged,
		&t.TokensIn, &t.TokensOut, &t.CostUSD, &t.Error, &t.CreatedAt,
		&t.WorkerCount, &t.WaveRecovery,
		&t.DispatchOutcome, &t.DispatchReason)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func listTicks(ctx context.Context, db *sql.DB, project, status string, limit int) ([]database.Tick, error) {
	q := "SELECT id, project_name, COALESCE(session_id,'') as session_id, status, COALESCE(outcome,'') as outcome, COALESCE(spawned_at,'') as spawned_at, COALESCE(completed_at,'') as completed_at, COALESCE(exit_code,0) as exit_code, COALESCE(commits,0) as commits, COALESCE(files_changed,0) as files_changed, COALESCE(tokens_in,0) as tokens_in, COALESCE(tokens_out,0) as tokens_out, COALESCE(cost_usd,0.0) as cost_usd, COALESCE(error,'') as error, created_at, COALESCE(dispatch_outcome,'') as dispatch_outcome, COALESCE(dispatch_reason,'') as dispatch_reason FROM ticks WHERE 1=1"
	var args []interface{}
	if project != "" {
		q += " AND project_name = ?"
		args = append(args, project)
	}
	if status != "" {
		q += " AND status = ?"
		args = append(args, status)
	}
	q += " ORDER BY ticks.spawned_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ticks []database.Tick
	for rows.Next() {
		var t database.Tick
		if err := rows.Scan(&t.ID, &t.ProjectName, &t.SessionID, &t.Status, &t.Outcome,
			&t.SpawnedAt, &t.CompletedAt, &t.ExitCode, &t.Commits, &t.FilesChanged,
			&t.TokensIn, &t.TokensOut, &t.CostUSD, &t.Error, &t.CreatedAt,
			&t.DispatchOutcome, &t.DispatchReason); err != nil {
			return nil, err
		}
		ticks = append(ticks, t)
	}
	return ticks, rows.Err()
}

func listEvents(ctx context.Context, db *sql.DB, severity, component string, limit int) ([]database.Event, error) {
	q := "SELECT id, severity, component, message, details, created_at FROM events WHERE 1=1"
	var args []interface{}
	if severity != "" {
		q += " AND severity = ?"
		args = append(args, severity)
	}
	if component != "" {
		q += " AND component = ?"
		args = append(args, component)
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []database.Event
	for rows.Next() {
		var e database.Event
		var sevStr string
		if err := rows.Scan(&e.ID, &sevStr, &e.Component, &e.Message, &e.Details, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Severity = database.EventSeverity(sevStr)
		events = append(events, e)
	}
	return events, rows.Err()
}

// getLastEvalTime returns the timestamp of the last evaluation, or empty string.
func getLastEvalTime(ctx context.Context, db *sql.DB) string {
	var t string
	db.QueryRowContext(ctx, `SELECT COALESCE(MAX(created_at), '') FROM events WHERE message = 'evaluation started'`).Scan(&t)
	return t
}

// gatewayHealthGateStatusBlock renders the SCHED-GAP-170 gateway-health
// admission gate for /api/v1/status. The gate is PACKAGE state (the gateway is
// one fleet-wide dependency, so its verdict is one fleet-wide verdict), which
// is why this needs no Server or loop — the block answers on every daemon,
// including one whose loop has no gateway client.
//
// It is the surface that did not exist while the FIX-STUCK liveness guard was
// silently inert: `armed` is exactly the condition that was false for months
// (see scheduler.GatewayHealthGateStatus), so a fleet spawning UNGATED is
// visible from the API instead of only from a source read.
//
// Style follows its neighbours: probed_at is RFC3339 UTC with the zero time
// rendered as "" (the health handler's convention — never "0001-01-01"), and
// ttl_s is seconds so the block stays JSON-stable if the TTL ever changes.
func gatewayHealthGateStatusBlock(loop *scheduler.Loop) map[string]interface{} {
	armed, healthy, probedAt, lastErr, ttl, deferrals := scheduler.GatewayHealthGateStatus()
	productionGate := "unavailable: loop source of truth not wired"
	if loop != nil {
		// The loop's immutable max_concurrent value is the production admission
		// gate. Keep this phrase in status so self-saturation is observable.
		productionGate = fmt.Sprintf("production gate: %d concurrent", loop.MaxConcur())
	}
	probed := ""
	if !probedAt.IsZero() {
		probed = probedAt.UTC().Format(time.RFC3339)
	}
	return map[string]interface{}{
		"armed":           armed,
		"healthy":         healthy,
		"probed_at":       probed,
		"last_error":      lastErr,
		"ttl_s":           int(ttl.Seconds()),
		"deferrals_total": deferrals,
		"production_gate": productionGate,
	}
}

// queueItem is a single entry in the scheduler queue.
type queueItem struct {
	Project   string  `json:"project"`
	Urgency   float64 `json:"urgency"`
	Weight    int     `json:"weight"`
	Priority  int     `json:"priority"`
	CooldownS int     `json:"cooldown_s"`
	Enabled   bool    `json:"enabled"`
}

// listQueue returns the ordered queue of eligible projects with real
// engine-formula urgency scores (GAP-054). Urgency is computed with the
// scheduler engine's own UrgencyCalculator (same formula as the daemon's
// selection path: priority * (1 + elapsed/interval)^decay_rate, elapsed
// since last_tick_completed or created_at), so the API ordering matches the
// scheduler's ComputeUrgency ordering. When no calculator is configured
// (Server built without SetResolvedConfig, or an unparseable interval
// range), scores fall back to priority-only so the endpoint never panics.
// Rows are sorted by urgency descending after computation.
func (s *Server) listQueue(ctx context.Context) ([]queueItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, COALESCE(weight,0), COALESCE(priority,0), COALESCE(cooldown_s,0), COALESCE(enabled,1), COALESCE(decay_rate,0), COALESCE(created_at,''), COALESCE(last_tick_completed,'') FROM projects WHERE enabled = 1 ORDER BY priority DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	calc := s.urgencyCalculator()
	now := s.clock().Now()
	var items []queueItem
	for rows.Next() {
		var it queueItem
		var decayRate float64
		var createdAtStr, lastStr string
		if err := rows.Scan(&it.Project, &it.Weight, &it.Priority, &it.CooldownS, &it.Enabled, &decayRate, &createdAtStr, &lastStr); err != nil {
			return nil, err
		}
		if calc != nil {
			// Mirror the engine's input handling exactly (see
			// internal/scheduler/packer.go Pick): created_at parses as
			// RFC3339; an empty/unparseable last_tick_completed leaves
			// lastCompleted nil so urgency falls back to created_at.
			createdAt, _ := time.Parse(time.RFC3339, createdAtStr)
			var lastCompleted *time.Time
			if lastStr != "" {
				if t, err := time.Parse(time.RFC3339, lastStr); err == nil {
					lastCompleted = &t
				}
			}
			it.Urgency = calc.ComputeUrgency(float64(it.Priority), decayRate, now, lastCompleted, createdAt)
		} else {
			// No calculator configured: priority-only base (tests).
			it.Urgency = float64(it.Priority)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(items, func(i, j int) bool {
		return items[i].Urgency > items[j].Urgency
	})
	return items, nil
}

// openapiSpec is the OpenAPI 3.0 specification for the scheduler API.
var openapiSpec = []byte(`{
  "openapi": "3.0.3",
  "info": {
    "title": "Coding Hermes Scheduler API",
    "version": "` + version.Current() + `",
    "description": "REST API for the Coding Hermes fleet scheduler — manage projects, namespaces, ticks, and fleet health."
  },
  "servers": [{"url": "http://127.0.0.1:9090", "description": "Local scheduler daemon"}],
  "x-security-note": "SCHED-GAP-1602: every MUTATING operation (POST/PUT/DELETE below, marked per-operation with security) requires the operator credential — components.securitySchemes.operatorToken or operatorBasic. READ operations are deliberately open (tailnet-only bind; cron probes, the ops watchdog and Observatory-style pullers consume them unauthenticated). With NO credential configured the daemon fails CLOSED: mutating operations answer 503 Service Unavailable.",
  "paths": {
    "/api/v1/openapi.json": {
      "get": {
        "operationId": "getApiV1OpenapiJson",
        "summary": "This document — the served OpenAPI 3.x contract for the scheduler API (SCHED-GAP-1580). Written verbatim from the build-time constant internal/api/server_helpers.go::openapiSpec with no DB access, so it stays byte-correct when the DB route wedges; info.version carries the daemon build.",
        "responses": {
          "200": {"description": "The OpenAPI 3.0.3 document (application/json)"},
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/health": {
      "get": {
        "operationId": "getApiV1Health",
        "summary": "Daemon health check",
        "responses": {
          "200": {"description": "OK — returns uptime, DB status, active ticks, spawn counts, gateway error count, clock (mode real|sim + sim scale, SCHED-GAP-1632)"}
        }
      }
    },
    "/api/v1/live": {
      "get": {
        "operationId": "getApiV1Live",
        "summary": "DB-free liveness probe (SCHED-GAP-204-A) — process-memory only, never touches SQLite or the loop. The ops watchdog's first probe; /api/v1/health is the rich DB-backed fallback.",
        "responses": {
          "200": {"description": "OK — returns status, version, build_sha, uptime, started (no DB access)"},
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/status": {
      "get": {
        "operationId": "getApiV1Status",
        "summary": "Fleet overview",
        "responses": {
          "200": {"description": "Returns budget, active projects, tick counts, recent outcomes, gateway_errors (transient gateway spawn failures since restart), gateway_health_gate (the gateway-health admission gate's armed state and cached verdict, SCHED-GAP-170), lane_output_families (SCHED-GAP-177 per-family rollup for qa/pm/sync/dogfood: lanes, output_ticks, max_zero_output_streak, lanes_at_alert_threshold)"}
        }
      }
    },
    "/api/v1/metrics": {
      "get": {
        "operationId": "getApiV1Metrics",
        "summary": "Fleet metrics — one read-only request answers spawns by namespace/outcome, deferrals by reason, orphan nudges by path, active/queued ticks vs caps, cooldown-expired-unscheduled, tick duration p50/p90/p99, gateway drain-503s, zero-output committed ticks, stalled ticks bucketed by duration, escalation events per day by severity/class and lane churn (projects disabled per day with disabled_by provenance)",
        "responses": {
          "200": {"description": "Single JSON object: generated_at, uptime_s, sources, spawns, deferrals, nudges, ticks, tick_duration_ms, gateway, outcomes, stalls, escalations, lane_churn. Every block carries available=true|false; a block whose real source is absent reports {\"available\": false, \"reason\": \"...\"} instead of a fabricated number, and sources names the query/counter behind every block (SCHED-GAP-156; stalls/escalations/lane_churn added by SCHED-GAP-158)."},
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/features": {
      "get": {
        "operationId": "getApiV1Features",
        "summary": "Per-feature live usage counters (SCHED-GAP-131) — every tracked mechanism with use_count + first/last-used timestamps, plus the admission_mode row gauge",
        "responses": {
          "200": {"description": "features: [{feature, description, use_count, first_used_at, last_used_at}] (all five mechanisms always present, 0 = never used), admission_mode_rows: {projects_tasks, namespaces_tasks}, prune_weeks."},
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/features/prune-candidates": {
      "get": {
        "operationId": "getApiV1FeaturesPruneCandidates",
        "summary": "Dead-feature reaper report (SCHED-GAP-131) — mechanisms never used or last used more than N weeks ago (?weeks=N, default 8). Flag only: nothing is auto-deleted.",
        "responses": {
          "200": {"description": "prune_weeks, cutoff (RFC3339), candidates: [{feature, use_count, first_used_at, last_used_at}] — a feature is listed when last_used_at is empty (never used) or predates the cutoff."},
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/cooldown/residue": {
      "get": {
        "operationId": "getApiV1CooldownResidue",
        "summary": "Cooldown-pin residue detector (SCHED-GAP-1670) — ENABLED lanes whose live cooldown_s sits strictly BELOW their own stored operator pin (cooldown_pin_s). Read-only: never mutates; reconciliation happens on the pin write paths (fleet.toml import / API PUT), not here.",
        "responses": {
          "200": {"description": "residue: [{name, cooldown_s, pin_s, pin_by}], count — an empty residue serializes as [] with count 0."},
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/config": {
      "get": {
        "operationId": "getApiV1Config",
        "summary": "Resolved daemon configuration snapshot (three-layer: TOML < env vars < CLI flags)",
        "responses": {
          "200": {"description": "Active config — min_interval, max_concurrent, gateway.url, auto_disable_failure_rate, etc. The gateway key is masked (SCHED-GAP-034)."}
        }
      }
    },
    "/api/v1/projects": {
      "get": {
        "operationId": "getApiV1Projects",
        "summary": "List projects, paginated (SCHED-GAP-1622)",
        "parameters": [
          {"name": "limit", "in": "query", "schema": {"type": "integer", "default": 200, "maximum": 500}, "description": "Page size; <= 0 falls back to the default, > 500 clamps to 500 (never a 4xx)"},
          {"name": "offset", "in": "query", "schema": {"type": "integer", "default": 0}, "description": "Rows to skip; negative clamps to 0"}
        ],
        "responses": {
          "200": {"description": "{\"projects\": [<Project>, ...], \"total\": <all matching projects>, \"limit\": <applied>, \"offset\": <applied>} — total counts the WHOLE match set (enabled AND disabled), not the page; budget telemetry is computed for the returned page only"}
        }
      },
      "post": {
        "operationId": "postApiV1Projects",
        "security": [{"operatorToken": []}],
        "summary": "Create a project",
        "requestBody": {
          "required": true,
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Project"}}}
        },
        "responses": {
          "201": {"description": "Created — the row is ALWAYS stored with enabled=false regardless of the request body (born-disarmed clamp, SCHED-GAP-1729): an explicit \"enabled\": true in the body is clamped to false. Arming requires a later PUT /api/v1/projects/{name} with {\"enabled\": true} (the satellite auto-arm and admission law run at that PUT)"},
          "409": {"description": "Project already exists"}
        }
      }
    },
    "/api/v1/projects/{name}": {
      "get": {
        "operationId": "getApiV1ProjectsName",
        "summary": "Get project detail with latest tick and dispatch split",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "Project + latest_tick + dispatch_split (SCHED-GAP-1653: per-lane ticks by dispatch reason)"}
        }
      },
      "put": {
        "operationId": "putApiV1ProjectsName",
        "security": [{"operatorToken": []}],
        "summary": "Update project fields",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/ProjectUpdates"}}}
        },
        "responses": {
          "200": {"description": "Updated project"}
        }
      },
      "delete": {
        "operationId": "deleteApiV1ProjectsName",
        "security": [{"operatorToken": []}],
        "summary": "Delete a project. confirm=true soft-deletes (enabled=false, row retained); confirm=true&purge=true permanently removes the row (DOGFOOD-009)",
        "parameters": [
          {"name": "name", "in": "path", "required": true, "schema": {"type": "string"}},
          {"name": "confirm", "in": "query", "required": true, "schema": {"type": "string"}},
          {"name": "purge", "in": "query", "required": false, "schema": {"type": "string"}, "description": "true = hard-delete the row permanently; requires confirm=true too; historical ticks are retained"}
        ],
        "responses": {
          "200": {"description": "Project soft-deleted (enabled=false) or purged (row removed)"},
          "400": {"description": "Missing confirm=true query param (or purge=true without confirm)"},
          "404": {"description": "Project not found"},
          "409": {"description": "Project is enabled — pause it first"}
        }
      }
    },
    "/api/v1/projects/{name}/spawn": {
      "post": {
        "operationId": "postApiV1ProjectsNameSpawn",
        "security": [{"operatorToken": []}],
        "summary": "Manually trigger a tick for this project",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/EmptyBody"}}}
        },
        "responses": {
          "202": {"description": "Tick enqueued — returns tick_id"},
          "404": {"description": "Project not found"}
        }
      }
    },
    "/api/v1/projects/{name}/pause": {
      "post": {
        "operationId": "postApiV1ProjectsNamePause",
        "security": [{"operatorToken": []}],
        "summary": "Pause a project",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/EmptyBody"}}}
        },
        "responses": {
          "200": {"description": "Project paused"},
          "500": {"description": "Project not found (surfaces as 500 on this sub-route)"}
        }
      }
    },
    "/api/v1/projects/{name}/resume": {
      "post": {
        "operationId": "postApiV1ProjectsNameResume",
        "security": [{"operatorToken": []}],
        "summary": "Resume a project",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/EmptyBody"}}}
        },
        "responses": {
          "200": {"description": "Project resumed"},
          "500": {"description": "Project not found (surfaces as 500 on this sub-route)"}
        }
      }
    },
    "/api/v1/projects/{name}/bump": {
      "post": {
        "operationId": "postApiV1ProjectsNameBump",
        "security": [{"operatorToken": []}],
        "summary": "Temporarily accelerate the project (SCHED-GAP-107): run at a small cooldown for N ticks, then auto-revert (Phase A restore + Phase B adaptive re-eval)",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "requestBody": {
          "required": true,
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/BumpRequest"}}}
        },
        "responses": {
          "200": {"description": "Bump active — returns the updated project with bump_* fields and cooldown_s set to the bump value"},
          "400": {"description": "Missing reason, ticks outside 1..8, or cooldown below the 7200s floor"},
          "404": {"description": "Project not found"},
          "409": {"description": "Project disabled, or a bump is already active"}
        }
      }
    },
    "/api/v1/projects/{name}/unbump": {
      "post": {
        "operationId": "postApiV1ProjectsNameUnbump",
        "security": [{"operatorToken": []}],
        "summary": "Manually abort an active bump — restores the saved pre-bump cooldown state verbatim (no adaptive re-evaluation)",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/EmptyBody"}}}
        },
        "responses": {
          "200": {"description": "Bump cleared — returns the restored project"},
          "404": {"description": "Project not found"},
          "409": {"description": "No active bump to clear"}
        }
      }
    },
    "/api/v1/cadence": {
      "get": {
        "operationId": "getApiV1Cadence",
        "summary": "Configured vs achieved starts/day per lane over the trailing seven-day window. The target source is explicit override, durable cooldown pin, disabled, or none — a lane with no target reports target_source \"none\" instead of a fabricated interval.",
        "responses": {
          "200": {"description": "window_days plus one row per lane: name, enabled, configured_per_day, achieved_per_day, target_source."},
          "405": {"description": "Non-GET method"},
          "504": {"description": "Per-request read deadline exceeded — {error, helper, detail} naming the stalled step (SCHED-GAP-1575-B)"}
        }
      }
    },
    "/api/v1/lanes": {
      "get": {
        "operationId": "getApiV1Lanes",
        "summary": "List lanes, flat (DEPRECATED — use /api/v1/lanes/tree)",
        "description": "SCHED-GAP-1587: the flat lane listing is kept for backward compatibility but deprecated in favour of the hierarchical /api/v1/lanes/tree. Consumers that walk parents client-side should move to the tree.",
        "deprecated": true,
        "responses": {
          "200": {"description": "{\"lanes\": [<Project>, ...], \"total\": N} — full project rows (parent included), enabled AND disabled, name-ASC; GET only (405 otherwise)"},
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/lanes/tree": {
      "get": {
        "operationId": "getApiV1LanesTree",
        "summary": "Lane hierarchy (SCHED-GAP-1587) — the fleet's parent→children tree",
        "description": "SCHED-GAP-1587: the projects table is a LANES list; a project is one primary lane plus its satellites. Roots carry is_root=true and depth 0; every child carries its parent name and depth = parent + 1, resolved through the shared database.BuildLaneTree resolver. Disabled lanes keep their position; a dangling parent (purged/renamed primary) keeps its name visible on the node and surfaces as a root.",
        "responses": {
          "200": {"description": "{\"roots\": [{\"name\", \"parent\", \"depth\", \"is_root\", \"enabled\", \"children\": [...]}, ...], \"total\": N} — roots and every children slice name-ASC ordered; total counts every lane exactly once"},
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/links": {
      "get": {
        "operationId": "getApiV1Links",
        "summary": "Lane relationship map (SCHED-GAP-1700) — list MANY-TO-MANY parent→child lane links",
        "description": "Reference/lookup only: a link never changes a lane's admission mode, cadence, cooldown, weight, priority or pick order. Both endpoints may live in the same namespace or different namespaces (cross_namespace is derived per row). Optional filters: ?lane=X (either endpoint), ?parent=X, ?child=X (?parent+?child together select one exact edge).",
        "parameters": [
          {"name": "lane", "in": "query", "required": false, "schema": {"type": "string"}},
          {"name": "parent", "in": "query", "required": false, "schema": {"type": "string"}},
          {"name": "child", "in": "query", "required": false, "schema": {"type": "string"}}
        ],
        "responses": {
          "200": {"description": "{\"links\": [{\"parent_lane\", \"child_lane\", \"parent_namespace\", \"child_namespace\", \"cross_namespace\", \"note\", \"created_at\", \"created_by\"}, ...], \"count\": N} — parent then child ASC; namespaces are read LIVE from the lane rows (recorded value only when the lane row is gone, i.e. a dangling link)"},
          "405": {"description": "Non-GET/POST/DELETE method"}
        }
      },
      "post": {
        "operationId": "postApiV1Links",
        "security": [{"operatorToken": []}],
        "summary": "Record one parent→child lane link (SCHED-GAP-1700)",
        "description": "Validates that BOTH endpoints name real lanes (unknown_lane), that they differ (self_link) and that the edge closes no cycle (cycle). Duplicate edges answer link_exists. Namespaces are derived from the lane rows, never caller-supplied.",
        "requestBody": {
          "required": true,
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/LaneLinkCreate"}}}
        },
        "responses": {
          "201": {"description": "{\"link\": {...}} — the recorded edge"},
          "400": {"description": "invalid_json / self_link — malformed body or the same lane named twice"},
          "404": {"description": "unknown_lane — an endpoint does not name an existing lane"},
          "409": {"description": "cycle / link_exists — the edge would make a lane its own ancestor, or it is already recorded"},
          "401": {"description": "Missing or wrong operator credential"},
          "503": {"description": "No operator credential configured (fail-closed)"}
        }
      },
      "delete": {
        "operationId": "deleteApiV1Links",
        "security": [{"operatorToken": []}],
        "summary": "Remove one parent→child lane link (SCHED-GAP-1700)",
        "description": "DELETE /api/v1/links?parent=X&child=Y. A delete that changed nothing answers link_not_found — never a false success.",
        "parameters": [
          {"name": "parent", "in": "query", "required": true, "schema": {"type": "string"}},
          {"name": "child", "in": "query", "required": true, "schema": {"type": "string"}}
        ],
        "responses": {
          "200": {"description": "{\"status\": \"deleted\", \"parent_lane\", \"child_lane\"}"},
          "400": {"description": "invalid_request — parent or child missing"},
          "404": {"description": "link_not_found — no such edge"},
          "401": {"description": "Missing or wrong operator credential"},
          "503": {"description": "No operator credential configured (fail-closed)"}
        }
      }
    },
    "/api/v1/links/parents": {
      "get": {
        "operationId": "getApiV1LinksParents",
        "summary": "Who are X's parents (SCHED-GAP-1700) — the lane's DIRECT parents in one call",
        "parameters": [{"name": "lane", "in": "query", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "{\"lane\", \"parents\": [<lane link>], \"count\"} — an empty list when the lane has none, never null"},
          "400": {"description": "invalid_request — lane missing"},
          "404": {"description": "unknown_lane — the named lane does not exist"},
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/links/children": {
      "get": {
        "operationId": "getApiV1LinksChildren",
        "summary": "Who are X's children (SCHED-GAP-1700) — the lane's DIRECT children in one call",
        "parameters": [{"name": "lane", "in": "query", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "{\"lane\", \"children\": [<lane link>], \"count\"} — an empty list when the lane has none, never null"},
          "400": {"description": "invalid_request — lane missing"},
          "404": {"description": "unknown_lane — the named lane does not exist"},
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/links/ancestors": {
      "get": {
        "operationId": "getApiV1LinksAncestors",
        "summary": "Transitive parents of X (SCHED-GAP-1700) — nearest hop first, deduplicated",
        "parameters": [{"name": "lane", "in": "query", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "{\"lane\", \"ancestors\": [{\"lane\", \"namespace\", \"depth\", \"via_parent\", \"via_child\"}], \"count\"} — depth 1 is a direct parent; each lane appears once at its shortest depth"},
          "400": {"description": "invalid_request — lane missing"},
          "404": {"description": "unknown_lane — the named lane does not exist"},
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/links/descendants": {
      "get": {
        "operationId": "getApiV1LinksDescendants",
        "summary": "Transitive children of X (SCHED-GAP-1700) — nearest hop first, deduplicated",
        "parameters": [{"name": "lane", "in": "query", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "{\"lane\", \"descendants\": [{\"lane\", \"namespace\", \"depth\", \"via_parent\", \"via_child\"}], \"count\"}"},
          "400": {"description": "invalid_request — lane missing"},
          "404": {"description": "unknown_lane — the named lane does not exist"},
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/links/ancestor": {
      "get": {
        "operationId": "getApiV1LinksAncestor",
        "summary": "Is Y an ancestor of X (SCHED-GAP-1700) — one call, witness path included",
        "description": "Answers the reachability question directly (no client-side walk, no name-suffix heuristics). A lane is never its own ancestor.",
        "parameters": [
          {"name": "lane", "in": "query", "required": true, "schema": {"type": "string"}},
          {"name": "ancestor", "in": "query", "required": true, "schema": {"type": "string"}}
        ],
        "responses": {
          "200": {"description": "{\"lane\", \"ancestor\", \"is_ancestor\", \"path\": [ancestor … lane], \"hops\"} — path is [] when is_ancestor is false"},
          "400": {"description": "invalid_request — lane or ancestor missing"},
          "404": {"description": "unknown_lane — the lane does not exist"},
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/namespaces": {
      "get": {
        "operationId": "getApiV1Namespaces",
        "summary": "List namespaces",
        "responses": {
          "200": {"description": "Array of namespace objects"}
        }
      },
      "post": {
        "operationId": "postApiV1Namespaces",
        "security": [{"operatorToken": []}],
        "summary": "Create a namespace",
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Namespace"}}}
        },
        "responses": {
          "201": {"description": "Created"}
        }
      }
    },
    "/api/v1/namespaces/{id}": {
      "get": {
        "operationId": "getApiV1NamespacesId",
        "summary": "Get namespace",
        "parameters": [{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "Namespace object"}
        }
      },
      "put": {
        "operationId": "putApiV1NamespacesId",
        "security": [{"operatorToken": []}],
        "summary": "Update namespace (partial — only supplied fields are applied)",
        "parameters": [{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}],
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/NamespaceUpdates"}}}
        },
        "responses": {
          "200": {"description": "Updated namespace"},
          "400": {"description": "Invalid JSON"},
          "404": {"description": "Namespace not found"}
        }
      },
      "delete": {
        "operationId": "deleteApiV1NamespacesId",
        "security": [{"operatorToken": []}],
        "summary": "Delete a namespace. confirm=true soft-deletes (enabled=false, row retained, member projects unassigned); confirm=true&purge=true permanently removes the row (SCHED-GAP-097)",
        "parameters": [
          {"name": "id", "in": "path", "required": true, "schema": {"type": "string"}},
          {"name": "confirm", "in": "query", "required": true, "schema": {"type": "string"}},
          {"name": "purge", "in": "query", "required": false, "schema": {"type": "string"}, "description": "true = hard-delete the row permanently; requires confirm=true too; historical namespace_ticks are retained"}
        ],
        "responses": {
          "200": {"description": "Namespace soft-deleted (enabled=false) or purged (row removed)"},
          "400": {"description": "Missing confirm=true query param (or purge=true without confirm)"},
          "404": {"description": "Namespace not found"},
          "409": {"description": "Namespace has enabled project(s) assigned — pause or move them first"}
        }
      }
    },
    "/api/v1/namespaces/{id}/projects": {
      "get": {
        "operationId": "getApiV1NamespacesIdProjects",
        "summary": "List projects assigned to a namespace",
        "parameters": [{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "{\"namespace_id\": \"<id>\", \"projects\": [<Project>, ...]}"},
          "404": {"description": "Unknown namespace sub-route"}
        }
      }
    },
    "/api/v1/namespaces/{id}/move": {
      "post": {
        "operationId": "postApiV1NamespacesIdMove",
        "security": [{"operatorToken": []}],
        "summary": "Assign a project to a namespace (sets its namespace_id)",
        "parameters": [{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}],
        "requestBody": {
          "required": true,
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/NamespaceMoveRequest"}}}
        },
        "responses": {
          "200": {"description": "Updated project object (flat, namespace_id set)"},
          "400": {"description": "Missing or invalid body (project required)"},
          "404": {"description": "Project not found"}
        }
      }
    },
    "/api/v1/groups": {
      "get": {
        "operationId": "getApiV1Groups",
        "summary": "List deploy groups (JSONL-backed)",
        "responses": {
          "200": {"description": "{\"groups\": [<Group>, ...]} sorted by name"}
        }
      },
      "post": {
        "operationId": "postApiV1Groups",
        "security": [{"operatorToken": []}],
        "summary": "Create a deploy group",
        "requestBody": {
          "required": true,
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Group"}}}
        },
        "responses": {
          "201": {"description": "Created group"},
          "400": {"description": "Invalid body (name required, no whitespace)"},
          "409": {"description": "Group already exists"}
        }
      }
    },
    "/api/v1/groups/{name}": {
      "get": {
        "operationId": "getApiV1GroupsName",
        "summary": "Get a deploy group",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "Group object"},
          "404": {"description": "Group not found"}
        }
      },
      "put": {
        "operationId": "putApiV1GroupsName",
        "security": [{"operatorToken": []}],
        "summary": "Partial-update a deploy group (name is immutable — comes from the path)",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/GroupUpdate"}}}
        },
        "responses": {
          "200": {"description": "Updated group"},
          "400": {"description": "Invalid body"},
          "404": {"description": "Group not found"}
        }
      },
      "delete": {
        "operationId": "deleteApiV1GroupsName",
        "security": [{"operatorToken": []}],
        "summary": "Delete a deploy group (JSONL row removed)",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "Group deleted"},
          "404": {"description": "Group not found"}
        }
      }
    },
    "/api/v1/groups/{name}/deploy": {
      "post": {
        "operationId": "postApiV1GroupsNameDeploy",
        "security": [{"operatorToken": []}],
        "summary": "Deploy a template to a group — appends the template's task rows to each member project's .coding-hermes/board/tasks.jsonl. Idempotent per (template, date, project): members whose board already carries the deployment are skipped. dry_run=true returns the plan without writing. One event-log entry per deploy.",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "requestBody": {
          "required": true,
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/DeployRequest"}}}
        },
        "responses": {
          "200": {"description": "Per-project deploy results (appended / skipped / error — errors never abort the batch)"},
          "400": {"description": "Invalid body (template required) or empty group/template"},
          "404": {"description": "Group or template not found"}
        }
      }
    },
    "/api/v1/templates": {
      "get": {
        "operationId": "getApiV1Templates",
        "summary": "List deploy templates (JSONL-backed)",
        "responses": {
          "200": {"description": "{\"templates\": [<Template>, ...]} sorted by name"}
        }
      },
      "post": {
        "operationId": "postApiV1Templates",
        "security": [{"operatorToken": []}],
        "summary": "Create a deploy template",
        "requestBody": {
          "required": true,
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Template"}}}
        },
        "responses": {
          "201": {"description": "Created template"},
          "400": {"description": "Invalid body (name required; at least one task with a title)"},
          "409": {"description": "Template already exists"}
        }
      }
    },
    "/api/v1/templates/{name}": {
      "get": {
        "operationId": "getApiV1TemplatesName",
        "summary": "Get a deploy template",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "Template object"},
          "404": {"description": "Template not found"}
        }
      },
      "put": {
        "operationId": "putApiV1TemplatesName",
        "security": [{"operatorToken": []}],
        "summary": "Partial-update a deploy template (name is immutable)",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/TemplateUpdate"}}}
        },
        "responses": {
          "200": {"description": "Updated template"},
          "400": {"description": "Invalid body"},
          "404": {"description": "Template not found"}
        }
      },
      "delete": {
        "operationId": "deleteApiV1TemplatesName",
        "security": [{"operatorToken": []}],
        "summary": "Delete a deploy template (JSONL row removed)",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "Template deleted"},
          "404": {"description": "Template not found"}
        }
      }
    },
    "/api/v1/ticks": {
      "get": {
        "operationId": "getApiV1Ticks",
        "summary": "List ticks with optional filters",
        "parameters": [
          {"name": "project", "in": "query", "schema": {"type": "string"}},
          {"name": "status", "in": "query", "schema": {"type": "string"}, "description": "Filter by status: running, completed, failed, timeout"},
          {"name": "limit", "in": "query", "schema": {"type": "integer", "default": 50}}
        ],
        "responses": {
          "200": {"description": "Array of tick objects"}
        }
      }
    },
    "/api/v1/ticks/{id}": {
      "get": {
        "operationId": "getApiV1TicksId",
        "summary": "Get full tick detail",
        "parameters": [{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "Tick object"}
        }
      }
    },
    "/api/v1/evaluate": {
      "post": {
        "operationId": "postApiV1Evaluate",
        "security": [{"operatorToken": []}],
        "summary": "Force an evaluation cycle",
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/EmptyBody"}}}
        },
        "responses": {
          "200": {"description": "Evaluation triggered"}
        }
      }
    },
    "/api/v1/pause": {
      "post": {
        "operationId": "postApiV1Pause",
        "security": [{"operatorToken": []}],
        "summary": "Pause the scheduler globally",
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/EmptyBody"}}}
        },
        "responses": {
          "200": {"description": "Scheduler paused"}
        }
      }
    },
    "/api/v1/resume": {
      "post": {
        "operationId": "postApiV1Resume",
        "security": [{"operatorToken": []}],
        "summary": "Resume the scheduler globally",
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/EmptyBody"}}}
        },
        "responses": {
          "200": {"description": "Scheduler resumed"}
        }
      }
    },
    "/api/v1/events": {
      "get": {
        "operationId": "getApiV1Events",
        "summary": "List events with optional filters",
        "parameters": [
          {"name": "severity", "in": "query", "schema": {"type": "string"}},
          {"name": "component", "in": "query", "schema": {"type": "string"}},
          {"name": "limit", "in": "query", "schema": {"type": "integer", "default": 100}}
        ],
        "responses": {
          "200": {"description": "Array of event objects"}
        }
      }
    },
    "/api/v1/wakes": {
      "get": {
        "operationId": "getApiV1Wakes",
        "summary": "SCHED-GAP-17002 wake tables: list wakes newest-first",
        "parameters": [
          {"name": "state", "in": "query", "schema": {"type": "string"}, "description": "pending | firing | fired | cancelled | skipped"}
        ],
        "responses": {
          "200": {"description": "wakes[] + count"}
        }
      },
      "post": {
        "operationId": "postApiV1Wakes",
        "security": [{"operatorToken": []}],
        "summary": "Create a wake: run this lane at a future time (at / in_minutes / daily) or mark it external (fired via /fire)",
        "requestBody": {
          "content": {"application/json": {"schema": {"type": "object", "required": ["project"], "properties": {
            "project": {"type": "string"},
            "at": {"type": "string", "description": "RFC3339 one-shot instant"},
            "in_minutes": {"type": "integer"},
            "daily": {"type": "string", "description": "local HH:MM, recurring"},
            "external": {"type": "boolean"},
            "payload": {"type": "string"},
            "note": {"type": "string"},
            "created_by": {"type": "string"}
          }}}}
        },
        "responses": {
          "201": {"description": "status=scheduled with the id and the stored wake"},
          "400": {"description": "not exactly one of at|in_minutes|daily|external; past at; bad HH:MM"},
          "404": {"description": "Unknown project"},
          "409": {"description": "Project disabled"}
        }
      }
    },
    "/api/v1/wakes/{id}": {
      "get": {
        "operationId": "getApiV1WakesId",
        "summary": "One wake row (state, payload, fired_at, fired_tick_id)",
        "parameters": [{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "The wake"},
          "404": {"description": "Unknown wake"}
        }
      },
      "delete": {
        "operationId": "deleteApiV1WakesId",
        "security": [{"operatorToken": []}],
        "summary": "Cancel a PENDING wake (a state change — rows are never deleted)",
        "parameters": [{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "status=cancelled"},
          "409": {"description": "Wake is not pending"}
        }
      }
    },
    "/api/v1/wakes/{id}/fire": {
      "post": {
        "operationId": "postApiV1WakesIdFire",
        "security": [{"operatorToken": []}],
        "summary": "Fire an EXTERNAL wake now (the external-system entry)",
        "parameters": [{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}],
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/EmptyBody"}}}
        },
        "responses": {
          "202": {"description": "status=fired with the wake"},
          "400": {"description": "Wake kind is not external"},
          "409": {"description": "Wake is not pending"},
          "503": {"description": "Wake-table runner not wired"}
        }
      }
    },
    "/api/v1/hooks": {
      "get": {
        "operationId": "getApiV1Hooks",
        "summary": "S13 lane hooks: the armed PRE/POST step definitions (S13 H0)",
        "responses": {
          "200": {"description": "path, order and steps[] (id, phase, level, target, priority, command, args, timeout_s, on_failure); error present when the last reload was rejected"},
          "405": {"description": "Non-GET method"},
          "503": {"description": "No --hooks-file configured (an empty list would read as \"no hooks exist\")"}
        }
      }
    },
    "/api/v1/hooks/plan": {
      "get": {
        "operationId": "getApiV1HooksPlan",
        "summary": "Resolved PRE/POST plan for one lane, from the same resolver the runner uses",
        "parameters": [
          {"name": "lane", "in": "query", "schema": {"type": "string"}, "description": "Lane name (required)"},
          {"name": "namespace", "in": "query", "schema": {"type": "string"}, "description": "Namespace id for namespace-level hooks"},
          {"name": "workdir", "in": "query", "schema": {"type": "string"}, "description": "Worktree path substituted for {workdir}"},
          {"name": "repo", "in": "query", "schema": {"type": "string"}, "description": "Source repository substituted for {repo}"}
        ],
        "responses": {
          "200": {"description": "Ordered PRE and POST steps for the lane, with the lane policy when declared"},
          "400": {"description": "Missing lane, or the definition set failed to resolve"},
          "405": {"description": "Non-GET method"},
          "503": {"description": "No --hooks-file configured"}
        }
      }
    },
    "/api/v1/hooks/reload": {
      "post": {
        "operationId": "postApiV1HooksReload",
        "security": [{"operatorToken": []}],
        "summary": "Re-read the hooks file now (the daemon also reloads on mtime/size change)",
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/EmptyBody"}}}
        },
        "responses": {
          "200": {"description": "changed, steps, path"},
          "400": {"description": "Reload rejected — the PREVIOUS set stays armed"},
          "401": {"description": "Operator token required"},
          "405": {"description": "Non-POST method"},
          "503": {"description": "No --hooks-file configured"}
        }
      }
    },
    "/api/v1/hooks/{id}": {
      "put": {
        "operationId": "putApiV1HooksId",
        "security": [{"operatorToken": []}],
        "summary": "Upsert one hook step (writes through to the hooks file)",
        "requestBody": {
          "required": true,
          "content": {"application/json": {"schema": {
            "type": "object",
            "required": ["id", "phase", "level", "target", "command"],
            "properties": {
              "id": {"type": "string"},
              "phase": {"type": "string", "enum": ["pre", "post"]},
              "level": {"type": "string", "enum": ["global", "namespace", "lane"]},
              "target": {"type": "string"},
              "priority": {"type": "integer"},
              "command": {"type": "string"},
              "args": {"type": "array", "items": {"type": "string"}},
              "timeout_s": {"type": "integer"},
              "on_failure": {"type": "string", "enum": ["open", "closed"]},
              "enabled": {"type": "boolean"}
            }
          }}}
        },
        "parameters": [
          {"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}
        ],
        "responses": {
          "200": {"description": "Step written; the armed set is reloaded"},
          "400": {"description": "Invalid definition (rejected by lanehook.Validate)"},
          "503": {"description": "No --hooks-file configured"}
        }
      },
      "delete": {
        "operationId": "deleteApiV1HooksId",
        "security": [{"operatorToken": []}],
        "summary": "Delete one hook step by id (writes through to the hooks file)",
        "parameters": [
          {"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}
        ],
        "responses": {
          "200": {"description": "Step removed"},
          "404": {"description": "No step with that id"},
          "503": {"description": "No --hooks-file configured"}
        }
      }
    },
    "/api/v1/observatory": {
      "get": {
        "operationId": "getApiV1Observatory",
        "summary": "Observatory snapshot: tick-rate buckets, namespace allocation and failure heatmap (SCHED-GAP-1592)",
        "parameters": [
          {"name": "window", "in": "query", "schema": {"type": "string"}, "description": "Window in seconds or shorthand 1h/6h/24h/7d (default 6h)"},
          {"name": "namespace", "in": "query", "schema": {"type": "string"}, "description": "Namespace id filter (absent = all)"}
        ],
        "responses": {
          "200": {"description": "Observatory snapshot object (rate buckets, allocation slices, heatmap rows, totals)"},
          "405": {"description": "Non-GET method"},
          "500": {"description": "Snapshot computation failed (error body names the step)"},
          "503": {"description": "No observatory collector configured (fail-closed)"}
        }
      }
    },
    "/api/v1/observatory/stream": {
      "get": {
        "operationId": "getApiV1ObservatoryStream",
        "summary": "SSE stream of Observatory snapshots, recomputed every 10s (SCHED-GAP-1592)",
        "parameters": [
          {"name": "window", "in": "query", "schema": {"type": "string"}, "description": "Window in seconds or shorthand 1h/6h/24h/7d (default 6h)"},
          {"name": "namespace", "in": "query", "schema": {"type": "string"}, "description": "Namespace id filter (absent = all)"}
        ],
        "responses": {
          "200": {
            "description": "SSE stream: one JSON snapshot per data frame, a comment heartbeat while quiet, and ': error collect:' comments instead of fabricated snapshots on compute failure",
            "content": {
              "text/event-stream": {
                "schema": {"type": "string", "description": "SSE frames: \"data: <ObservatorySnapshot JSON>\" terminated by a blank line; \": heartbeat\" comments while idle"},
                "example": "data: {\"generated_at\":\"2026-10-06T20:00:00Z\",\"window\":21600,\"window_label\":\"6h\",\"namespace\":\"\",\"rate\":[],\"allocation\":[],\"heatmap\":[],\"totals\":{\"spawned\":38,\"failed_pct\":51.3}}"
              }
            }
          },
          "405": {"description": "Non-GET method"},
          "503": {"description": "No observatory collector configured (fail-closed)"}
        }
      }
    },
    "/api/v1/gateway-errors": {
      "get": {
        "operationId": "getApiV1GatewayErrors",
        "summary": "Ticks not run because of gateway unavailability, by error class and lane (SCHED-GAP-1654)",
        "description": "Counts the per-tick gateway_availability events the spawn path writes when a tick is genuinely not run because the gateway refused it: HTTP 503 (drain/unavailable), HTTP 429 (rate limited) or a refused dial (no HTTP response at all). Fixed 24-hour window; every known class is present even at 0; by_project is ordered by total descending. Failures with their own classification (exec-fallback rescues, auth rejections, tick deadlines, 5xx that is not 503) are excluded by construction.",
        "responses": {
          "200": {"description": "Counts object: generated_at, window_hours (24), cutoff, total, by_class (unavailable_503 / rate_limited_429 / connection_refused) and by_project rows (project, total, by_class)"},
          "405": {"description": "Non-GET method"},
          "500": {"description": "Event-table query failed (error body names the failure; never fabricated zeros)"}
        }
      }
    },
    "/api/v1/events/stream": {
      "get": {
        "operationId": "getApiV1EventsStream",
        "summary": "Server-Sent Events stream of newly committed events (push, not poll)",
        "description": "Holds the connection open and emits each event row as soon as it commits, framed as an id line plus a one-line JSON data payload. A comment heartbeat is sent every 15 seconds while the log is quiet, so idle connections survive proxies. Reconnect with the Last-Event-ID header (set automatically by EventSource) to replay every persisted event with a greater id before live events resume; an absent, empty or non-numeric Last-Event-ID replays the newest 100 events instead. A slow client whose bounded buffer overflows has the missing range repaired from the event log before the next live event is emitted. Optional severity/component query params filter the stream with the same exact-match semantics as GET /api/v1/events, covering the catch-up window and the replay as well as live delivery; every other query param (including limit) is ignored on this endpoint.",
        "parameters": [
          {"name": "severity", "in": "query", "required": false, "schema": {"type": "string"}, "description": "Only events with this exact severity (INFO, LOW, MEDIUM, HIGH, CRITICAL). Absent or empty = every severity."},
          {"name": "component", "in": "query", "required": false, "schema": {"type": "string"}, "description": "Only events with this exact component name. Absent or empty = every component."},
          {"name": "Last-Event-ID", "in": "header", "required": false, "schema": {"type": "string"}, "description": "ID of the last event the client received. Every event with a greater id is replayed before live events resume. Missing, empty or non-numeric values are treated as \"no cursor\"."}
        ],
        "responses": {
          "200": {
            "description": "SSE stream: one frame per event (id line + JSON data line terminated by a blank line), plus a comment heartbeat every 15s while idle",
            "content": {
              "text/event-stream": {
                "schema": {"type": "string", "description": "SSE frames: \"id: <event id>\" then \"data: <Event JSON>\", terminated by a blank line; \": heartbeat\" comments while idle"},
                "example": "id: 42\ndata: {\"id\":42,\"severity\":\"HIGH\",\"component\":\"loop\",\"message\":\"evaluation started\",\"details\":\"{}\",\"created_at\":\"2026-09-18T13:00:00Z\"}"
              }
            }
          },
          "405": {"description": "Non-GET method"}
        }
      }
    },
    "/api/v1/queue": {
      "get": {
        "operationId": "getApiV1Queue",
        "summary": "Ordered queue of eligible projects by urgency",
        "responses": {
          "200": {"description": "Array of queue items sorted by urgency descending"}
        }
      }
    },
    "/api/v1/peers": {
      "get": {
        "operationId": "getApiV1Peers",
        "security": [{"operatorToken": []}],
        "summary": "List registered federation peers with freshness (REMOTE-003)",
        "description": "Every peer renders {id, url, last_contact, stale, version}. Rendering law: a peer past the freshness window is STALE with its last_contact timestamp — never \"down\"; last_contact is always present (empty string = never heartbeated).",
        "responses": {
          "200": {"description": "Peer list with per-peer stale flags"},
          "401": {"description": "Missing or wrong operator credential"},
          "503": {"description": "No operator credential configured (fail-closed)"}
        }
      },
      "post": {
        "operationId": "postApiV1Peers",
        "security": [{"operatorToken": []}],
        "summary": "Register or refresh a federation peer (upsert, REMOTE-003)",
        "requestBody": {
          "required": true,
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/PeerUpsert"}}}
        },
        "responses": {
          "200": {"description": "Peer registered"},
          "400": {"description": "Invalid body or missing id"},
          "401": {"description": "Missing or wrong operator credential"},
          "503": {"description": "No operator credential configured (fail-closed)"}
        }
      }
    },
    "/api/v1/peers/{id}/heartbeat": {
      "post": {
        "operationId": "postApiV1PeersIdHeartbeat",
        "security": [{"operatorToken": []}],
        "summary": "Peer liveness ping — stamps last_contact (REMOTE-003)",
        "parameters": [{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}],
        "requestBody": {
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/EmptyBody"}}}
        },
        "responses": {
          "200": {"description": "Heartbeat stamped"},
          "404": {"description": "Unknown peer (heartbeat does not auto-register)"},
          "401": {"description": "Missing or wrong operator credential"},
          "503": {"description": "No operator credential configured (fail-closed)"}
        }
      }
    },
    "/api/v1/peers/events": {
      "get": {
        "operationId": "getApiV1PeersEvents",
        "security": [{"operatorToken": []}],
        "summary": "Durable federation event slice across EVERY scheduler (REMOTE-006): the last-seen event, the replay high-water mark (last_event_id) and the counted dedupe_drops. Operator-token gated like the rest of the peer registry (anti-enumeration, SCHED-GAP-1602); scheduler_id is \"*\" on this aggregate form.",
        "responses": {
          "200": {"description": "{scheduler_id, last_event, last_event_id, dedupe_drops} — last_event is null when the slice is empty, never omitted."},
          "401": {"description": "Operator credential required"},
          "405": {"description": "Non-GET method"},
          "503": {"description": "No operator credential configured (fail closed)"}
        }
      }
    },
    "/api/v1/peers/{id}/events": {
      "get": {
        "operationId": "getApiV1PeersIdEvents",
        "security": [{"operatorToken": []}],
        "summary": "Durable federation event slice for ONE scheduler (REMOTE-006). Same payload shape as the aggregate form, with scheduler_id set to the named peer.",
        "parameters": [{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "{scheduler_id, last_event, last_event_id, dedupe_drops}"},
          "401": {"description": "Operator credential required"},
          "404": {"description": "Unknown peer id"},
          "405": {"description": "Non-GET method"},
          "503": {"description": "No operator credential configured (fail closed)"}
        }
      }
    },
    "/api/v1/federation/query": {
      "post": {
        "operationId": "postApiV1FederationQuery",
        "security": [{"operatorToken": []}],
        "summary": "Federation query (REMOTE-008) — the query envelope in, the response envelope out (docs/federation-query-spec.md §2)",
        "description": "One contract over six read ops (peer.status, fleet.status, projects.list, queue.get, ticks.list, events.list), each reusing the daemon's own read path. Replay window keyed (caller, corr_id, op): a retried query returns the identical body. peer always names THIS scheduler; data is []/{} never null; status=stale is a first-class answer, never conflated with error.",
        "requestBody": {
          "required": true,
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/FederationQuery"}}}
        },
        "responses": {
          "200": {"description": "Response envelope (status ok|partial|stale)"},
          "400": {"description": "Error envelope: unknown_op | missing_op | missing_corr_id | bad_request"},
          "401": {"description": "Missing or wrong operator credential"},
          "403": {"description": "Error envelope: op_not_allowed (REMOTE-013 read policy — the op is not published for the caller in the [federation] allow config; deny-all by default; the refusal is audited)"},
          "405": {"description": "Non-POST method"},
          "503": {"description": "No operator credential configured (fail-closed)"},
          "504": {"description": "Error envelope: deadline_exceeded (read blew the caller-clamped budget)"}
        }
      }
    },
    "/api/v1/federation/catalogue": {
      "get": {
        "operationId": "getApiV1FederationCatalogue",
        "security": [{"operatorToken": []}],
        "summary": "Federation read catalogue (REMOTE-008) — the supported ops with their arg shapes",
        "responses": {
          "200": {"description": "{peer, contract, ops: [{op, args, description, owner}], count}"},
          "401": {"description": "Missing or wrong operator credential"},
          "405": {"description": "Non-GET method"},
          "503": {"description": "No operator credential configured (fail-closed)"}
        }
      }
    },
    "/api/v1/agents": {
      "get": {
        "operationId": "getApiV1Agents",
        "security": [{"operatorToken": []}],
        "summary": "List registered agents with their capabilities and endpoints (SCHED-GAP-1665)",
        "description": "The scheduler's agent inventory: {name, capabilities, endpoint, registered_at, updated_at} per row. Fleet topology (agent names, capabilities, relay endpoints), so the read is operator-gated like the peer registry (SCHED-GAP-1602). Optional ?capability=<token> keeps only agents declaring that capability (token-wise, case-insensitive). An empty registry answers {\"agents\": [], \"count\": 0} — never null.",
        "parameters": [{"name": "capability", "in": "query", "required": false, "schema": {"type": "string"}, "description": "Keep only agents declaring this capability token (e.g. dispatch)"}],
        "responses": {
          "200": {"description": "{agents: [{name, capabilities, endpoint, registered_at, updated_at}], count}"},
          "401": {"description": "Missing or wrong operator credential"},
          "405": {"description": "Non-GET method"},
          "503": {"description": "No operator credential configured (fail-closed)"}
        }
      },
      "post": {
        "operationId": "postApiV1Agents",
        "security": [{"operatorToken": []}],
        "summary": "Register or refresh an agent (upsert, SCHED-GAP-1665)",
        "description": "name is required and is the registry key (letters, digits, '.', '_', '-'); capabilities is a free-form comma list, normalized on write; endpoint is an optional absolute http(s) relay base URL ('' inherits the scheduler's [crier] url). 201 when the row is new, 200 when an existing registration was refreshed (registered_at is preserved; updated_at moves).",
        "requestBody": {
          "required": true,
          "content": {"application/json": {"schema": {"$ref": "#/components/schemas/AgentRegister"}}}
        },
        "responses": {
          "201": {"description": "Agent registered — {status: \"registered\", agent}"},
          "200": {"description": "Existing registration refreshed — {status: \"updated\", agent}"},
          "400": {"description": "Invalid body, agent name or endpoint"},
          "401": {"description": "Missing or wrong operator credential"},
          "405": {"description": "Non-POST method"},
          "503": {"description": "No operator credential configured (fail-closed)"}
        }
      }
    },
    "/api/v1/agents/{name}": {
      "delete": {
        "operationId": "deleteApiV1AgentsName",
        "security": [{"operatorToken": []}],
        "summary": "Unregister an agent (SCHED-GAP-1665)",
        "description": "Removes the registry row. An unknown name is a 404 — an unregister that removed nothing never reads as a success. Routing is unaffected either way: the dispatch-targets file, not the registry, decides which agent runs a lane.",
        "parameters": [{"name": "name", "in": "path", "required": true, "schema": {"type": "string"}}],
        "responses": {
          "200": {"description": "{status: \"unregistered\", name}"},
          "401": {"description": "Missing or wrong operator credential"},
          "404": {"description": "Unknown agent"},
          "405": {"description": "Non-DELETE method"},
          "503": {"description": "No operator credential configured (fail-closed)"}
        }
      }
    }
  },
  "components": {
    "securitySchemes": {
      "operatorToken": {
        "type": "apiKey",
        "in": "header",
        "name": "X-Operator-Token",
        "description": "Shared operator credential (SCHED-GAP-1602). Also accepted: Authorization: Bearer <token>, or Basic with the token as the password. Configured via SCHEDULER_OPERATOR_TOKEN or [api] operator_token. UNSET = fail-closed: every mutating operation answers 503 until a credential is configured."
      },
      "operatorBasic": {
        "type": "http",
        "scheme": "basic",
        "description": "Browser path (SCHED-GAP-1602): [api] operator_user + operator_password; active only when no operator token is configured."
      }
    },
    "schemas": {
      "Project": {
        "type": "object",
        "required": ["name", "repo_url", "workdir"],
        "properties": {
          "name": {"type": "string"},
          "repo_url": {"type": "string"},
          "workdir": {"type": "string"},
          "weight": {"type": "integer", "minimum": 1, "maximum": 100},
          "priority": {"type": "integer", "minimum": 1, "maximum": 10},
          "cooldown_s": {"type": "integer"},
          "decay_rate": {"type": "number", "exclusiveMinimum": 0},
          "model": {"type": "string"},
          "provider": {"type": "string"},
          "fallback_model": {"type": "string", "description": "Optional: fallback model tier for the spawn chain (SCHED-GAP-064)"},
          "fallback_provider": {"type": "string", "description": "Optional: fallback provider tier for the spawn chain (SCHED-GAP-064)"},
          "no_global_fallback": {"type": "boolean", "description": "true → skip the spawner-level (env) fallback tier entirely (SCHED-GAP-064)"},
          "model_chain": {"type": "string", "description": "Ordered list of \"model@provider\" hops (JSON array); empty = use model/provider + fallback_model/fallback_provider (SCHED-GAP-075)"},
          "idle_model": {"type": "string", "description": "Optional: idle-tick model tier, prepended to the spawn chain when the board has zero pending tasks (SCHED-GAP-065)"},
          "idle_provider": {"type": "string", "description": "Optional: idle-tick provider tier (SCHED-GAP-065)"},
          "daily_budget_usd": {"type": "number", "description": "Per-UTC-day spend cap; <= 0 = unlimited (SCHED-GAP-066)"},
          "weekly_budget_usd": {"type": "number", "description": "Per-UTC-week spend cap (Monday 00:00 UTC reset); <= 0 = unlimited (SCHED-GAP-066)"},
          "final_budget_usd": {"type": "number", "description": "One-time lifetime spend cap, never resets; <= 0 = unlimited (SCHED-GAP-066)"},
          "worker_model": {"type": "string"},
          "worker_provider": {"type": "string"},
          "gateway_key": {"type": "string"},
          "gateway_url": {"type": "string", "description": "SCHED-GAP-1712: per-LANE Hermes gateway endpoint; empty = inherit the namespace's gateway_url, then the daemon's [gateway].url"},
          "command": {"type": "string"},
          "prompt": {"type": "string", "description": "Optional: extra foreman prompt text; appended to the namespace default_prompt unless prompt_mode is \"replace\""},
          "prompt_mode": {"type": "string", "enum": ["append", "replace"], "description": "\"append\" (default): project prompt appends to the namespace default; \"replace\": project prompt replaces it entirely"},
          "namespace_id": {"type": "string", "nullable": true},
          "deliver": {"type": "string"},
          "enabled": {"type": "boolean", "description": "Born-disarmed (SCHED-GAP-1729): create ALWAYS stores enabled=false regardless of the request body — an explicit true on POST /api/v1/projects is clamped to false; arming requires a later PUT /api/v1/projects/{name}"},
          "created_at": {"type": "string"},
          "updated_at": {"type": "string"},
          "last_tick_started": {"type": "string"},
          "last_tick_completed": {"type": "string"},
          "disabled_at": {"type": "string"},
          "disabled_by": {"type": "string", "enum": ["api", "api-pause", "api-delete", "auto-disable"]},
          "disabled_reason": {"type": "string"},
          "consecutive_failures": {"type": "integer", "description": "Consecutive spawn failures; drives exponential selection backoff (internal scheduler state — not user-editable via ProjectUpdates)"},
          "adaptive_cooldown": {"type": "boolean", "description": "Adaptive-cooldown policy: counts consecutive no-progress ticks and progressively multiplies the effective cooldown up to cooldown_ceiling_s; any progress resets it to cooldown_floor_s"},
          "cooldown_floor_s": {"type": "integer", "description": "Adaptive-cooldown floor — effective cooldown on the progress/speed-up path"},
          "cooldown_ceiling_s": {"type": "integer", "description": "Adaptive-cooldown ceiling — maximum slowed-down cooldown"},
          "no_progress_threshold": {"type": "integer", "description": "Consecutive no-progress ticks (0 commits AND no new board rows) before the adaptive slowdown begins"},
          "no_progress_ticks": {"type": "integer", "description": "Runtime state: current consecutive no-progress streak (internal scheduler state — not user-editable via ProjectUpdates)"},
          "board_rows_seen": {"type": "integer", "description": "Runtime state: board row count seen at the last tick (internal scheduler state — not user-editable via ProjectUpdates)"},
          "qa_output_count": {"type": "integer", "description": "SCHED-GAP-177: lifetime output ticks (code OR board commits) recorded for the qa lane family; 0 for lanes outside the four non-code families"},
          "pm_output_count": {"type": "integer", "description": "SCHED-GAP-177: lifetime output ticks recorded for the pm lane family"},
          "sync_output_count": {"type": "integer", "description": "SCHED-GAP-177: lifetime output ticks recorded for the sync (duckbrain-sync namespace) lane family"},
          "dogfood_output_count": {"type": "integer", "description": "SCHED-GAP-177: lifetime output ticks recorded for the dogfood lane family"}
        }
      },
      "ProjectUpdates": {
        "type": "object",
        "description": "Partial project update — only fields present in the body are applied (pointer semantics; omit fields to leave them untouched).",
        "properties": {
          "repo_url": {"type": "string"},
          "workdir": {"type": "string"},
          "weight": {"type": "integer", "minimum": 1, "maximum": 100},
          "priority": {"type": "integer", "minimum": 1, "maximum": 10},
          "cooldown_s": {"type": "integer"},
          "decay_rate": {"type": "number", "exclusiveMinimum": 0, "description": "Must be > 0 — 0 causes permanent urgency starvation"},
          "model": {"type": "string"},
          "provider": {"type": "string"},
          "fallback_model": {"type": "string", "description": "Optional: fallback model tier for the spawn chain (SCHED-GAP-064); \"\" clears back to the spawner-level fallback"},
          "fallback_provider": {"type": "string", "description": "Optional: fallback provider tier for the spawn chain (SCHED-GAP-064)"},
          "no_global_fallback": {"type": "boolean", "description": "true → skip the spawner-level (env) fallback tier entirely (SCHED-GAP-064)"},
          "idle_model": {"type": "string", "description": "SCHED-GAP-065: project idle tier, prepended to the spawn chain on zero-pending boards"},
          "idle_provider": {"type": "string", "description": "SCHED-GAP-065: idle provider tier; \"\" clears back to no project idle lane"},
          "daily_budget_usd": {"type": "number", "description": "SCHED-GAP-066: per-UTC-day spend cap; <= 0 = unlimited"},
          "weekly_budget_usd": {"type": "number", "description": "Per-UTC-week spend cap (Monday 00:00 UTC reset); <= 0 = unlimited"},
          "final_budget_usd": {"type": "number", "description": "One-time lifetime spend cap, never resets; <= 0 = unlimited"},
          "worker_model": {"type": "string"},
          "worker_provider": {"type": "string"},
          "gateway_key": {"type": "string", "description": "Per-foreman gateway key; \"\" clears back to the daemon's shared key"},
          "gateway_url": {"type": "string", "description": "SCHED-GAP-1712: per-LANE gateway endpoint; \"\" clears back to the namespace's endpoint, then the daemon's global URL"},
          "command": {"type": "string"},
          "prompt": {"type": "string", "description": "Extra foreman prompt; \"\" clears back to namespace default only"},
          "prompt_mode": {"type": "string", "enum": ["append", "replace"], "description": "\"append\" (default): project prompt appends to the namespace default; \"replace\": project prompt replaces it entirely"},
          "namespace_id": {"type": "string", "nullable": true, "description": "Set to \"\" to unassign from a namespace"},
          "enabled": {"type": "boolean", "description": "false = disable (stamps disable provenance); true = resume (clears provenance)"},
          "disabled_at": {"type": "string"},
          "disabled_by": {"type": "string", "enum": ["api", "api-pause", "api-delete", "auto-disable"]},
          "disabled_reason": {"type": "string"},
          "adaptive_cooldown": {"type": "boolean", "description": "Enabling (false→true) normalizes the policy row and resets the no-progress streak; false leaves stored policy values untouched"},
          "cooldown_floor_s": {"type": "integer"},
          "cooldown_ceiling_s": {"type": "integer"},
          "no_progress_threshold": {"type": "integer"}
        }
      },
      "Namespace": {
        "type": "object",
        "required": ["id", "weight"],
        "properties": {
          "id": {"type": "string"},
          "weight": {"type": "integer", "minimum": 1, "maximum": 100},
          "reserved": {"type": "number", "minimum": 0},
          "hard_cap": {"type": "integer", "minimum": 0, "description": "0 = no cap (interpret as B)"},
          "enabled": {"type": "boolean"},
          "description": {"type": "string"},
          "created_at": {"type": "string"},
          "updated_at": {"type": "string"}
        }
      },
      "NamespaceUpdates": {
        "type": "object",
        "description": "Partial namespace update — only supplied fields are applied.",
        "properties": {
          "weight": {"type": "integer", "minimum": 1, "maximum": 100},
          "reserved": {"type": "number", "minimum": 0},
          "hard_cap": {"type": "integer", "minimum": 0},
          "enabled": {"type": "boolean"},
          "description": {"type": "string"},
          "gateway_url": {"type": "string", "description": "SCHED-GAP-1712: namespace gateway endpoint, inherited by member lanes with no endpoint of their own; \"\" clears back to the daemon's global URL"},
          "gateway_key": {"type": "string", "description": "SCHED-GAP-1712: namespace gateway key, inherited by member lanes with no gateway_key of their own; \"\" clears back to the daemon's shared key"}
        }
      },
      "NamespaceMoveRequest": {
        "type": "object",
        "required": ["project"],
        "properties": {
          "project": {"type": "string", "description": "Name of the project to assign to this namespace"}
        }
      },
      "Group": {
        "type": "object",
        "required": ["name"],
        "description": "A named list of scheduler projects a template can be deployed to in one operation. JSONL-backed (groups.jsonl).",
        "properties": {
          "name": {"type": "string", "description": "Unique group name (no whitespace)"},
          "projects": {"type": "array", "items": {"type": "string"}, "description": "Scheduler project names (projects table primary keys)"},
          "description": {"type": "string"},
          "destination_policy": {"$ref": "#/components/schemas/DestinationPolicy"}
        }
      },
      "GroupUpdate": {
        "type": "object",
        "description": "Partial group update — only supplied fields are applied (pointer semantics). The name is immutable and comes from the URL path.",
        "properties": {
          "projects": {"type": "array", "items": {"type": "string"}},
          "description": {"type": "string"},
          "destination_policy": {"$ref": "#/components/schemas/DestinationPolicy"}
        }
      },
      "Template": {
        "type": "object",
        "required": ["name", "tasks"],
        "description": "A named list of task definitions deployable to every project in a group. JSONL-backed (templates.jsonl).",
        "properties": {
          "name": {"type": "string", "description": "Unique template name (no whitespace)"},
          "description": {"type": "string"},
          "tasks": {
            "type": "array",
            "items": {"$ref": "#/components/schemas/TemplateTask"},
            "description": "At least one task required"
          }
        }
      },
      "TemplateTask": {
        "type": "object",
        "required": ["title"],
        "description": "One task definition inside a template. id_pattern defaults to \"{TEMPLATE}-{DATE}-{PROJECT}-{TASK}\" — placeholders: {TEMPLATE} name, {DATE} UTC YYYYMMDD, {PROJECT} member project, {TASK} 1-based task ordinal. A pattern without a task ordinal gets -{TASK} appended. Title/Detail also substitute {TEMPLATE}/{DATE}/{PROJECT}. Labels become the board row's capability_tags.",
        "properties": {
          "id_pattern": {"type": "string"},
          "title": {"type": "string"},
          "detail": {"type": "string", "description": "Long-form task spec; written to the board row's reasoning.note (canonical injected-row convention)"},
          "labels": {"type": "array", "items": {"type": "string"}}
        }
      },
      "TemplateUpdate": {
        "type": "object",
        "description": "Partial template update — only supplied fields are applied. The name is immutable and comes from the URL path.",
        "properties": {
          "description": {"type": "string"},
          "tasks": {"type": "array", "items": {"$ref": "#/components/schemas/TemplateTask"}}
        }
      },
      "DeployRequest": {
        "type": "object",
        "description": "Body for POST /api/v1/groups/{name}/deploy. The endpoint multiplexes FOUR verbs selected by exactly one body key: a template deploy (the default), a read-only destination PREVIEW, an approved destination APPLY, and its ROLLBACK. The template key is REQUIRED only on the template-deploy branch (see oneOf) — a destination-only body carries no template. The dry_run flag applies only to the template deploy; destination_preview is always read-only and destination_apply/rollback are always writes.",
        "properties": {
          "template": {"type": "string", "description": "Template-deploy branch ONLY: name of the template to deploy to every group member. Required on this branch (oneOf), absent on every destination branch."},
          "dry_run": {"type": "boolean", "default": false, "description": "Template-deploy branch: true = return the plan without writing to any board. Ignored by destination_preview (always read-only) and by destination_apply/rollback (always writes)."},
          "destination_preview": {"$ref": "#/components/schemas/DestinationPreviewRequest"},
          "destination_apply": {"$ref": "#/components/schemas/DestinationApplyRequest"},
          "destination_rollback": {"$ref": "#/components/schemas/DestinationRollbackRequest"}
        },
        "oneOf": [
          {"type": "object", "description": "Template-deploy branch: template is required here and ONLY here.", "required": ["template"]},
          {"type": "object", "description": "Read-only destination preview branch: no template.", "required": ["destination_preview"]},
          {"type": "object", "description": "Approved destination apply branch: no template.", "required": ["destination_apply"]},
          {"type": "object", "description": "Destination rollback branch: no template.", "required": ["destination_rollback"]}
        ]
      },
      "DestinationPolicy": {
        "type": "object",
        "required": ["destination", "approved"],
        "description": "An explicitly APPROVED candidate delivery destination for one deploy group (SCHED-GAP-17083/17084). Stored with the group in groups.jsonl; group read/create/update RESPONSES omit it (arrival of this property documents the POST/PUT write body only). It does not itself modify delivery — an approved policy is authoritative for delivery, and a lane's target changes only through the destination_apply verb.",
        "properties": {
          "destination": {"type": "string", "description": "The approved destination in telegram:<chat>:<thread> form — an explicit chat and thread; never guessed or normalized."},
          "approved": {"type": "boolean", "description": "true = the policy is authoritative for delivery; false/absent names a candidate only."},
          "exceptions": {
            "type": "object",
            "additionalProperties": {"$ref": "#/components/schemas/DestinationException"},
            "description": "Per-project overrides keyed by project name; an exception must itself be approved."
          }
        }
      },
      "DestinationException": {
        "type": "object",
        "required": ["destination", "approved"],
        "properties": {
          "destination": {"type": "string", "description": "The project-specific approved destination, telegram:<chat>:<thread>."},
          "approved": {"type": "boolean", "description": "true = this exception is authoritative for the project."}
        }
      },
      "DestinationPreviewRequest": {
        "type": "object",
        "required": ["approvals"],
        "description": "Body key destination_preview (read-only). Returns {dry_run:true,destination_plan:[...]} and never modifies a store, regardless of dry_run. Approvals are request-local, not persisted; a ready plan item is only a preview — destination_apply re-validates against the current store.",
        "properties": {
          "approvals": {"type": "array", "items": {"$ref": "#/components/schemas/DestinationApproval"}, "description": "The transitions to evaluate. The plan carries only project/status — never a destination value."}
        }
      },
      "DestinationApproval": {
        "type": "object",
        "required": ["project", "from", "to"],
        "description": "One individually approved lane transition (project, from, to). The from value must equal the lane's CURRENT target at apply time (the empty string = expected unset); the to value must equal the group's approved destination (or its approved exception), else the item is stale_approval / not_ready.",
        "properties": {
          "project": {"type": "string"},
          "from": {"type": "string", "description": "The lane's current target as seen at plan time; the empty string when the lane is unset."},
          "to": {"type": "string", "description": "The approved destination to move the lane to."}
        }
      },
      "DestinationApplyRequest": {
        "type": "object",
        "required": ["approvals"],
        "description": "Body key destination_apply (SCHED-GAP-17084). Applies an approved batch of transitions all-or-nothing against the CURRENT store; a stale approval refuses the whole batch with 409 not_ready and writes nothing. Non-destructive and reversible: each lane's prior target is captured as the rollback record. The 200 body carries applied/already_applied/plan_digest and moves[] — every entry has project, prior_ref (the empty string for an unset lane) and next_ref; all refs are sha256:8, never a raw destination. An idempotent retry (applied=0, already_applied=N, moves=[]) reports the captured apply's plan_digest, so destination_rollback accepts that value.",
        "properties": {
          "approvals": {"type": "array", "items": {"$ref": "#/components/schemas/DestinationApproval"}, "description": "The transitions to apply; every one must still match the current store."}
        }
      },
      "DestinationRollbackRequest": {
        "type": "object",
        "description": "Body key destination_rollback (SCHED-GAP-17084). Reverses the most recent captured apply all-or-nothing. Refused with 409 nothing_captured when nothing is captured, digest_mismatch when plan_digest names a different migration, or state_diverged when a lane moved since.",
        "properties": {
          "plan_digest": {"type": "string", "description": "Optional. When supplied it must name the captured migration; a different digest is refused with 409 digest_mismatch."}
        }
      },
      "BumpRequest": {
        "type": "object",
        "required": ["reason"],
        "description": "Body for POST /api/v1/projects/{name}/bump (SCHED-GAP-107): temporarily run the project at a small cooldown for N ticks, then auto-revert. The bump overrides both the legacy cooldown and the adaptive floor/ceiling while active; normal adaptive tick-end evaluation continues so real work extends speed and idle ticks burn bump ticks.",
        "properties": {
          "ticks": {"type": "integer", "minimum": 1, "maximum": 8, "default": 5, "description": "Completed bump ticks before auto-revert"},
          "cooldown": {"type": "integer", "minimum": 7200, "default": 7200, "description": "Bump cooldown in seconds — the 6h cooldown law floor applies"},
          "reason": {"type": "string", "description": "REQUIRED. Why the bump was issued (auditable)"}
        }
      },
      "FederationQuery": {
        "type": "object",
        "required": ["op", "corr_id"],
        "properties": {
          "op": {"type": "string", "description": "Catalogue op id — peer.status | fleet.status | projects.list | queue.get | ticks.list | events.list. REQUIRED; anything else answers status=error code=unknown_op naming the supported ops."},
          "args": {"type": "object", "description": "Op-specific args, all optional: filter (projects.list), since/limit (ticks.list, events.list), severity (events.list)."},
          "corr_id": {"type": "string", "description": "Caller-assigned idempotency key (unique per caller+minute, spec §2.1). REQUIRED. The replay window keys on (caller, corr_id, op) for 5 minutes."},
          "budget_ms": {"type": "integer", "description": "Per-peer wall budget; the peer clamps to its own cap (30s). Absent = peer default."},
          "want": {"type": "string", "enum": ["answer", "partial"], "description": "answer = all-or-error; partial = best-effort with named gaps. Absent = answer."}
        },
        "description": "The federation Query envelope (federation-query-spec.md §2.1), carried verbatim by every transport."
      },
      "EmptyBody": {
        "type": "object",
        "additionalProperties": false,
        "description": "This endpoint accepts no body fields — send an empty JSON object {} or no body."
      },
      "PeerUpsert": {
        "type": "object",
        "required": ["id"],
        "properties": {
          "id": {"type": "string", "description": "The peer's scheduler identity (REMOTE-003 §1) — the join key for the whole federation."},
          "url": {"type": "string", "description": "Base URL of the peer's HTTP API (its existing operator-token-gated surface)."},
          "version": {"type": "string", "description": "The peer's reported version string."},
          "capabilities": {"type": "string", "description": "Free-form capability string (e.g. \"control,query\")."}
        },
        "description": "POST /api/v1/peers body (REMOTE-003 §2). Upsert keyed by id; a re-registration refreshes identity but never fabricates liveness — only a heartbeat stamps last_contact."
      },
      "AgentRegister": {
        "type": "object",
        "required": ["name"],
        "properties": {
          "name": {"type": "string", "description": "The agent's bus identity — the registry key. Allowed: letters, digits, '.', '_', '-' (max 128 bytes)."},
          "capabilities": {"type": "string", "description": "Free-form comma list, normalized on write (trimmed, de-duplicated, joined with ', '). Matched token-wise by ?capability=."},
          "endpoint": {"type": "string", "description": "Optional absolute http(s) relay base URL this agent is reachable through. Empty = inherit the scheduler's configured [crier] url."}
        },
        "description": "POST /api/v1/agents body (SCHED-GAP-1665). Upsert keyed by name: a re-registration refreshes capabilities and endpoint, preserves registered_at and moves updated_at. The registry is ADVISORY for routing — an unregistered agent remains a valid dispatch target, because the relay's own 404 is the authority."
      },
      "LaneLink": {
        "type": "object",
        "required": ["parent_lane", "child_lane"],
        "properties": {
          "parent_lane": {"type": "string", "description": "Parent endpoint lane name."},
          "child_lane": {"type": "string", "description": "Child endpoint lane name."},
          "parent_namespace": {"type": "string", "description": "Namespace of the parent, read LIVE from the lane row (recorded at link time only when the lane row is gone). Empty = the lane is unscheduled."},
          "child_namespace": {"type": "string", "description": "Namespace of the child, same live-read rule."},
          "cross_namespace": {"type": "boolean", "description": "Derived: the two endpoints sit in different namespaces."},
          "note": {"type": "string", "description": "Free-text annotation stored verbatim."},
          "created_at": {"type": "string", "description": "RFC3339 UTC instant the link was recorded."},
          "created_by": {"type": "string", "description": "Audit identity of the operator credential that recorded the link (\\\"\\\" when unattributed)."}
        },
        "description": "One lane_links row (SCHED-GAP-1700). REFERENCE/LOOKUP ONLY — it never changes a lane's admission mode, cadence, cooldown, weight, priority or pick order."
      },
      "LaneLinkCreate": {
        "type": "object",
        "required": ["parent_lane", "child_lane"],
        "properties": {
          "parent_lane": {"type": "string"},
          "child_lane": {"type": "string"},
          "note": {"type": "string", "description": "Optional free-text annotation."}
        },
        "description": "POST /api/v1/links body (SCHED-GAP-1700). Both endpoints must name real lanes; namespaces are derived by the daemon, never supplied by the caller. The same lane named as both endpoints, a cycle, or a duplicate edge is refused with a named error."
      },
      "PeerView": {
        "type": "object",
        "required": ["id", "url", "last_contact", "stale", "version"],
        "properties": {
          "id": {"type": "string"},
          "url": {"type": "string"},
          "last_contact": {"type": "string", "description": "RFC3339 instant of the peer's most recent heartbeat; empty string = never heartbeated. ALWAYS present — never omitted."},
          "stale": {"type": "boolean", "description": "True when the peer has no heartbeat within the freshness window (--peer-freshness-window, default 180s). THE rendering law: stale + last_contact, never a \"down\" state."},
          "version": {"type": "string"}
        },
        "description": "One GET /api/v1/peers list entry (REMOTE-003 §2). There is no \"down\" field anywhere in this surface."
      }
    }
  }
}`)
