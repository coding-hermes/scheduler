package scheduler

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
	"github.com/coding-hermes/scheduler/internal/database"
)

// TickStatus is the lifecycle state.
type TickStatus string

const (
	TickQueued    TickStatus = "queued"
	TickRunning   TickStatus = "running"
	TickCompleted TickStatus = "completed"
	TickFailed    TickStatus = "failed"
	TickTimeout   TickStatus = "timeout"
	// TickAborted is an operator-induced shutdown/restart terminal status.
	// It is deliberately distinct from TickFailed: the lane did not fail.
	TickAborted TickStatus = "aborted"
	// TickDeferred is the terminal status for a tick the harness DEFERRED
	// instead of failing (SCHED-GAP-203). It exists because the gateway-health
	// gate (SCHED-GAP-170) guards only the PRE-SPAWN admission point: a blip
	// that lands INSIDE a spawn — a refused connect, or an SSE stream that
	// ended without a terminal event mid-run — was booked as the lane's own
	// fault, burning a pick, a slot and a cooldown and polluting the project's
	// failure rate (which feeds --auto-disable-failure-rate). LIVE EVIDENCE
	// (scheduler.db, boot 2026-09-19T10:46 → 2026-09-20): 9 of 458 ticks
	// failed this way, every one of them with the error text
	// "gateway unreachable and exec fallback disabled: gateway transient
	// error: …", while /api/v1/status reported the gate armed, healthy and
	// deferrals_total=0.
	//
	// A DEFERRED tick is NOT a failure and NOT a success: it is work the
	// harness declined to charge the lane for. Consequences that are
	// deliberate, not accidental:
	//
	//   - lifecycle.Complete leaves failure_reason EMPTY (that column's
	//     transport-class stamp is only for failed/timeout rows) — the status
	//     itself now names the class, so a second marker would be redundant.
	//   - consecutive_failures is NOT reset and NOT incremented. Failed and
	//     timeout ticks also leave it alone (GAP-133's backoff gate reads it);
	//     only a completed tick clears it.
	//   - The gate's deferrals counter is incremented by the spawn path
	//     (Spawner.transientGatewayDeferral), so the deferral is visible on
	//     the same deferrals_total an operator already reads.
	//
	// Auth rejections are NEVER deferred: a 401/403 is ErrGatewayKeyRejected,
	// terminal by GAP-035, and keeps failing loudly.
	TickDeferred TickStatus = "deferred"
)

// Outcome converts the tick status to the outcome column value.
func (s TickStatus) Outcome() string {
	switch s {
	case TickCompleted:
		return "committed"
	case TickFailed:
		return "failed"
	case TickTimeout:
		return "timeout"
	case TickAborted:
		return "aborted"
	case TickDeferred:
		// The outcome column must carry the deferral too: an audit reads BOTH
		// columns (status for the lifecycle state, outcome for the terminal
		// verdict), and a deferred row whose outcome fell through to the
		// "dry_run" default would look like a simulated tick.
		return "deferred"
	default:
		return "dry_run"
	}
}

// terminalOutcome derives the outcome column from OBSERVED ARTIFACTS rather than
// from the fact that the process exited cleanly (SCHED-GAP-1652 — Bane's fix
// order, item 1: "a completed tick with no measurable artifact is dry_run, not
// committed").
//
// Measured 2026-09-27 over 3,717 ticks: 2,533 carried outcome='committed' with
// commits=0, and a quarter of those had in fact committed. The old mapping
// returned the literal "committed" for every TickCompleted, so the column
// claimed credit for empty ticks AND could not reveal the mis-measured ones.
//
// The vocabulary is deliberately unchanged by the completed path — the schema
// CHECK constrains outcome to ('committed','dry_run','failed','timeout',
// 'deferred') (plus 'aborted:no_artifact' since v50) and the metrics
// aggregator seeds those keys. "Could not measure" is therefore
// carried by a -1 sentinel in commits/files_changed, which is the convention
// code_commits/board_commits already use and which every consumer already reads
// as "not positive" (migrations.go: COALESCE(code_commits,0) > 0).
//
// A dry_run is NOT a failure and carries no penalty anywhere: consecutive_failures
// only moves on failed/timeout, and satellite lanes whose product is a DuckBrain
// write, a filed row or a battery verdict are tracked by their own per-family
// counters (qa_output_count / pm_output_count / sync_output_count), never by this
// column. Bane, explicitly: "the satellites don't always need to commit."
//
// SCHED-GAP-1674: a GUARD-ABORTED tick carries its own verdict through the
// status-agnostic path — the guard sets GuardAbort on the TickOutcome, and
// this mapping returns 'aborted:no_artifact' regardless of Status. That
// verdict is only legal for a status=failed row (an aborted session did not
// complete), so any other status keeps its own Outcome() mapping — the
// guard's outcome can never ride a completed or deferred row.
//
// SCHED-GAP-1655: a COMPLETED tick whose session ran ZERO tool calls
// (NoTools set by the gateway success path — envelope has no tool-call
// item and the SSE trace saw no tool event) records outcome='no_work'.
// Inside the completed branch, only a dispatcher-observed commit can produce
// 'committed'. File deltas and session-side effects are recorded separately;
// none proves a commit landed. NoTools remains a distinct no_work verdict.
func terminalOutcome(o TickOutcome) string {
	if o.GuardAbort {
		if o.Status == TickFailed {
			return AbortOutcomeValue
		}
		return o.Status.Outcome()
	}
	if o.Status != TickCompleted {
		return o.Status.Outcome()
	}
	// SCHED-GAP-1652/1655/1680 doctrine: artifacts outrank the transcript, so
	// a tick that changed files or wrote memory keys IS productive work. What
	// this row adds is the floor under that: when no artifact of any kind was
	// observed, the completed tick may no longer be a bare 'dry_run' — see
	// LifecycleTracker.Complete, which stamps a named reason for those rows.
	if o.Commits > 0 || o.FilesChanged > 0 || o.MemoryKeys > 0 {
		return "committed"
	}
	if o.NoTools {
		return string(database.OutcomeNoWork)
	}
	return "dry_run"
}

// TickOutcome holds the result of a completed tick.
type TickOutcome struct {
	TickID       string
	Project      string
	SessionID    string
	Started      time.Time
	Finished     time.Time
	Duration     time.Duration
	Status       TickStatus
	ExitCode     int
	Error        string
	TokensIn     int     // simulated or real
	TokensOut    int     // simulated or real
	CostUSD      float64 // simulated or real
	CostSource   string  // ADV-R09/G8: measured | gateway | estimated | simulated
	Commits      int     // simulated or real
	FilesChanged int     // simulated or real
	// SCHED-GAP-1653 dispatch accountability, decided by the SPAWN PATH
	// (the only code that knows whether a foreman was invoked) and
	// persisted by lifecycle.Complete. DispatchDispatched=false with an
	// empty DispatchReason reads as "the caller forgot" — Complete then
	// records an UNREASONED stand-down (reason=blocked, evidence:none in
	// the row comment) so the tick is never completed with a silent
	// no-dispatch. Sim ticks and gateway-completed ticks set the flag;
	// spawn-site refusals name a reason from the same closed vocabulary
	// the DB layer validates (database.DispatchReasons).
	DispatchDispatched bool
	DispatchReason     string
	// GuardAbort (SCHED-GAP-1674): the builder no-artifact guard cancelled
	// this tick's session. terminalOutcome maps the row to
	// outcome='aborted:no_artifact' (legal only with Status=failed); the
	// status/outcome pair therefore records the guard's verdict on every
	// surface without any second marker column.
	GuardAbort bool
	// OperatorRestart marks an in-flight tick aborted during operator shutdown.
	// The persisted tick status is TickAborted, never TickFailed.
	OperatorRestart bool
	// AbortReason and DrainSucceeded make operator_restart events auditable.
	AbortReason    string
	DrainSucceeded bool
	// SelectedRowIDs is the board selection captured for a fresh resume attempt.
	SelectedRowIDs string
	// ResumeNote is persisted in error for the fresh-attempt resume marker.
	ResumeNote string
	// NoTools (SCHED-GAP-1655): the completed gateway session ran ZERO
	// tool calls — the response envelope carried no tool-call output item
	// and the SSE trace never observed a tool event. terminalOutcome maps
	// the row to outcome='no_work' (migration v55), the honest verdict
	// for "the lane had nothing to do": distinct from dry_run (ran tools,
	// landed no artifact) so the measured waste class is queryable. Only
	// consulted on Status=completed — a failed/deferred/aborted row keeps
	// its own verdict regardless.
	NoTools bool
	// MemoryKeys (SCHED-GAP-1680): DuckBrain memory-key WRITES observed in
	// this tick's gateway session transcript — a NON-COMMIT artifact. A
	// lane whose product is not a git commit (the whole -sync family)
	// produces these instead of commits; terminalOutcome counts > 0 as a
	// landed artifact so a sync tick with five verified keys is never
	// derived as dry_run. 0 = none observed on the measured surface (the
	// session transcript; exec/local ticks have no such mapping and read
	// 0). A measurement failure can only leave it 0 — it can never
	// manufacture a no-op.
	MemoryKeys int
	// DryReason (SCHED-430) is the DECLARED dry-ticks cause: a member of the
	// closed vocabulary in dryreason.go (DryReasons), set only by a caller that
	// can prove why a completed, artifact-less tick produced nothing. Empty
	// leaves the derivation to lifecycle.Complete's own arms (wave manifest ->
	// no dispatched session -> board read), which is the normal path; the
	// declared field exists for the classes no row-side evidence can prove
	// (DUPLICATE_PREVENTION: the dedup arms run before any row exists). An
	// invalid value is IGNORED, never written — the column carries the closed
	// vocabulary or nothing.
	DryReason string
	// PriceAsOf (SCHED-GAP-1651): the price map's as-of stamp carried onto
	// the row and into the sync cost footer, so a reader of the reported
	// sticker knows WHICH price list produced it. Read once at completion
	// alongside the cost computation.
	PriceAsOf string
	// SCHED-GAP-1707: partial-telemetry mark for ticks terminated by a
	// non-terminal kill (tick deadline, silence watchdog, stale reap,
	// dispatch deadline). TelemetryPartial=true persists telemetry_partial=1
	// plus TelemetryPartialReason (the closed vocabulary in telemetry.go)
	// and TelemetrySilenceS (the watchdog's measured quiet duration, 0 on
	// every other path). A timeout row WITHOUT this mark reads 0/0/0 as an
	// idle session — WITH it, the same zeros read "dead before any
	// observable usage", and a nonzero figure reads as the undercount it
	// is. The completed path never sets it.
	TelemetryPartial       bool
	TelemetryPartialReason string
	// TelemetrySilenceS is the session-silence watchdog's measured quiet
	// duration in whole seconds (ticks.session_silence_s). Only meaningful
	// with TelemetryPartialReason=session_silent.
	TelemetrySilenceS int64
	// WorkersTerminal (SCHED-GAP-1707 deliverable 3): how many of this
	// wave tick's workers had reached a terminal state (tick_workers.state
	// 'done') when the wave manifest was ingested. -1 = unmeasured (the
	// package's -1 sentinel convention): legacy rows, serial ticks, and
	// ticks the deadline killed before the foreman wrote any manifest.
	// Set by wave-manifest ingest, never by Wait().
	WorkersTerminal int
	// Attempts (SCHED-GAP-1681) is the gateway POST count for this tick,
	// folded from the merged GatewayPOSTTrace by the spawn path (the only
	// code that sees the trace: every POST, primary + GAP-080 retries +
	// chain hops). lifecycle.Complete stamps it on the v67 ticks.attempts
	// column in the same single finalization UPDATE. 0 = no gateway POST
	// (exec spawns, spawn-site refusals, remote dispatch) — the column's
	// honest default, never a fabricated count.
	Attempts int
	// RecoveryState / RecoveryDetail (SCHED-GAP-16936 piece 2) are the dry
	// tick's WORKTREE verdict, on the closed vocabulary in recovery_probe.go
	// ('' = not owed, no_changes, recovery_available, not_probed) plus the
	// bounded evidence string it was derived from. lifecycle.Complete probes
	// when the field is empty and the row owes a verdict (a dry completed
	// tick, or a failed one); a caller that already probed (the slot pool,
	// which needs the same evidence for the repair decision) sets them and
	// Complete respects them, so the row and the decision can never disagree.
	RecoveryState  string
	RecoveryDetail string
	// RepairAttempt (SCHED-GAP-16936 piece 3) is the repair re-dispatch this
	// FAILED tick CAUSED — 1 or 2, 0 when none was booked (not recoverable,
	// cap reached, or the feature unarmed). RepairCause records why, in both
	// directions: the recovery evidence that justified the attempt, or the
	// refusal (nothing_runnable / cap_reached). A refused attempt therefore
	// reads attempt=0 + a cap_reached cause, which is what keeps
	// "re-dispatches caused" a clean counter.
	RepairAttempt int
	RepairCause   string
	// Deadline (SCHED-GAP-16947) is this tick's EFFECTIVE session wall — the
	// same duration the spawn paths resolve (effectiveTickTimeout) and enforce
	// with the kill timer / session ctx. Complete applies the LIVENESS RULE
	// with it: a COMPLETED verdict whose elapsed time is at-or-past the wall is
	// forced to status=timeout with reason code deadline_exceeded — never left
	// completed (the 2026-10-29 measurement found 96/473 instrumented dry ticks
	// past their own deadline, one at 2,380s against an 1,800s wall, every one
	// recorded completed). 0 = no known wall (slot-pool reaps, the drain path,
	// simulated ticks) and the rule stays inert — a forced timeout must never
	// fire on a fabricated duration.
	Deadline time.Duration
	// TokensOutUnavailable (SCHED-GAP-16947) is the raw reason this tick's
	// tokens_out is NOT a measurement ("" = it is — a genuine 0 included). Set
	// by the paths that know better than the cost source: a gateway terminal
	// envelope that carried no usage object, a deferred/aborted tick that never
	// opened a session, the remote dispatch legs whose agent usage never reaches
	// this process. Complete persists it on ticks.tokens_out_unavailable,
	// extending the value with the cost-source-derived cases (simulated ticks,
	// exec estimates) — see resolveTokensOutUnavailable.
	TokensOutUnavailable string
}

// resolveDispatch resolves the dispatch accountability pair for one
// terminal tick (SCHED-GAP-1653, criterion 1: every tick records
// dispatch=yes|no plus a reason from the closed vocabulary). The spawn
// path's decision wins when it set one; a no-dispatch outcome whose
// caller forgot the reason (or contradicted it) degrades to blocked —
// recorded as blocked with the evidence marker in the row comment —
// rather than an empty pair, so a terminal tick can never carry a
// SILENT stand-down: an operator reading dispatch_reason=” on a v48
// row sees an unrecorded legacy tick, never an accountability hole
// this build wrote.
func (o TickOutcome) resolveDispatch() (string, string) {
	if o.DispatchDispatched {
		return database.DispatchYes, database.DispatchReasonDispatched
	}
	if database.DispatchReasonIsValid(o.DispatchReason) && o.DispatchReason != database.DispatchReasonDispatched {
		return database.DispatchNo, o.DispatchReason
	}
	// Unreasoned (or contradictory) stand-down: still recorded, honestly.
	return database.DispatchNo, database.DispatchReasonBlocked
}

// LifecycleTracker manages the tick state machine and outcome persistence.
type LifecycleTracker struct {
	// clk is this component's time seam (SCHED-GAP-169). The zero value
	// reads as the wall clock; NewLoop propagates its own clock here so a
	// test that installs a simulator clock drives the whole component tree,
	// not just evaluate().
	clk clockSeam
	db  *sql.DB
	// schedulerBus (REMOTE-004, §3 visibility flow) publishes the terminal
	// transition to the federation bus. nil = disabled: the Complete path
	// checks Enabled() and behaves byte-identically to pre-REMOTE-004.
	// A bus failure can never fail Complete — PublishTickTerminal is
	// contractually cannot-error (the autonomy law).
	schedulerBus *SchedulerBus

	// RELEASE-048 reconciliation pass cadence watermark. Guarded by its own
	// mutex, never l.mu-class locks: ReconcileLateTickCommits runs on the
	// eval path and must not contend with completion writes.
	reconcileMu     sync.Mutex
	lastReconcileAt time.Time
}

// NewLifecycleTracker creates a lifecycle tracker.
func NewLifecycleTracker(db *sql.DB) *LifecycleTracker {
	return &LifecycleTracker{db: db}
}

// SetSchedulerBus installs the visibility publisher (REMOTE-004). nil or a
// disabled bus leaves the tracker silent. Loop.SetSchedulerBus propagates
// here, matching the SetClock propagation convention.
func (lt *LifecycleTracker) SetSchedulerBus(b *SchedulerBus) {
	if b == nil || !b.Enabled() {
		lt.schedulerBus = nil
		return
	}
	lt.schedulerBus = b
}

// Enqueue creates a queued tick entry for the project.
func (lt *LifecycleTracker) Enqueue(project, tickID string) error {
	_, err := lt.db.Exec(`
		INSERT INTO ticks (id, project_name, status, spawned_at, created_at)
		VALUES (?, ?, ?, ?, ?)
	`, tickID, project, TickQueued, lt.clock().Now().Format(time.RFC3339), lt.clock().Now().Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("enqueue tick %s: %w", tickID, err)
	}
	return nil
}

// recoveryProbeOwed reports whether a concluded tick owes a worktree verdict
// (SCHED-GAP-16936 piece 2): a DRY completed tick (no commit, no file delta, no
// memory key) or a FAILED one. Every other terminal status is deliberately not
// owed — a deferred tick never opened a session, an operator-aborted tick's
// leftovers were the previous tick's, and a timeout is a liveness verdict whose
// repair is the lane's next ordinary run.
//
// Commits/FilesChanged use the package's <=0 test so the -1 unmeasured sentinel
// counts as "no artifact" (an unmeasured dry tick is still dry).
func recoveryProbeOwed(o TickOutcome) bool {
	if o.Status == TickFailed {
		return true
	}
	return o.Status == TickCompleted &&
		o.Commits <= 0 && o.FilesChanged <= 0 && o.MemoryKeys <= 0
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// StartRunning transitions a tick from queued to running.
func (lt *LifecycleTracker) StartRunning(tickID string) error {
	_, err := lt.db.Exec(`
		UPDATE ticks SET status = ? WHERE id = ?
	`, TickRunning, tickID)
	if err != nil {
		return fmt.Errorf("start tick %s: %w", tickID, err)
	}
	return nil
}

// Complete writes the final outcome of a tick to the database.
// SCHED-GAP-029: also persists commits/files_changed (previously only
// tokens_in/tokens_out/cost_usd were written, leaving commits/files zero).
func (lt *LifecycleTracker) Complete(outcome TickOutcome) error {
	_, err := lt.complete(outcome, false)
	return err
}

// CompleteWithRepair is Complete plus the SCHED-GAP-16936 piece-3 verdict: it
// computes the repair re-dispatch decision, BOOKS it on the row
// (ticks.repair_attempt / repair_cause), and RETURNS it so a caller that can
// actually launch a spawn (the slot pool) can act on it.
//
// Only this entry point books an attempt. A legacy Complete caller — a
// reconciliation write, a resume path, a hook veto — leaves the repair ledger
// EMPTY (no attempt, no cause) instead of claiming a re-dispatch nobody
// performed: the column records an action, and an action that was never
// launched is a lie a later reader would act on.
func (lt *LifecycleTracker) CompleteWithRepair(outcome TickOutcome) (RepairRedispatchDecision, error) {
	return lt.complete(outcome, true)
}

// complete is the single finalization body both entry points share.
func (lt *LifecycleTracker) complete(outcome TickOutcome, repairAware bool) (RepairRedispatchDecision, error) {
	// SCHED-GAP-16947 LIVENESS RULE (AC2): a tick that ran at-or-past its own
	// session wall is recorded timeout/deadline_exceeded, NEVER completed. The
	// kill timer and the session ctx fire AT the wall, but a gateway response
	// can arrive after it (a gateway POST is not bounded by the exec path's
	// kill timer) or a completed verdict can slip past the classification race
	// — the measured block found 96/473 instrumented dry ticks past their own
	// deadline, one at 2,380s against an 1,800s wall, every one recorded
	// completed. Complete is the single finalization choke point, so the rule
	// fires here, before any completed-only branch can see the row: the status
	// flips, the error column names the overrun, and the reason-code derivation
	// below stamps deadline_exceeded. The rule needs a KNOWN wall (Deadline>0 —
	// carried by the spawn paths that resolved one) so fabricated durations on
	// hand-built outcomes can never trigger it. Downstream consequences are the
	// SCHED-GAP-1705 timeout doctrine: the overrun text is not transport-class
	// (deliberately NOT the "tick deadline exceeded" marker — that wording
	// classifies a gateway-POST teardown, a harness verdict; a tick that
	// COMPLETED past its wall genuinely overran, the lane's fault), so
	// consecutive_failures moves by one, exactly like any other unclassified
	// timeout.
	// SCHED-GAP-17041 (BOARD HARVEST): the supervisor sweep point. A lane that
	// appended board rows and then failed used to strand them uncommitted —
	// the committed tree lagged the on-disk board until a later steward pass
	// (2026-11-24: 962 vs 964 rows for 32 minutes). Finalization IS a sweep
	// point inside the interval, so harvest the board dir here, BEFORE the
	// terminal UPDATE can book the row (and before the recovery probe below
	// probes a tree the harvest is about to change). Scoped to
	// .coding-hermes/board/, pathspec-limited in both staging and commit, and
	// best-effort: any failure is logged and never blocks the finalization
	// write. Only lifecycle-terminal statuses sweep; deferred/aborted rows are
	// deliberately untouched (see board_harvest.go).
	switch outcome.Status {
	case TickCompleted, TickFailed, TickTimeout:
		harvestStrandedBoardRows(lt.db, outcome.Project, outcome.TickID)
	}
	if outcome.Status == TickCompleted && tickOverranDeadline(outcome) {
		log.Printf("LIVENESS: %s tick=%s completed verdict overran its own wall (%s >= %s) — recorded timeout/deadline_exceeded (SCHED-GAP-16947)",
			outcome.Project, outcome.TickID,
			outcome.Finished.Sub(outcome.Started).Round(time.Second), outcome.Deadline)
		outcome.Status = TickTimeout
		outcome.Error = fmt.Sprintf("overran its session wall: elapsed %s >= deadline %s (SCHED-GAP-16947 liveness)",
			outcome.Finished.Sub(outcome.Started).Round(time.Second), outcome.Deadline)
	}
	var exitCode interface{}
	if outcome.ExitCode >= 0 {
		exitCode = outcome.ExitCode
	}
	// SCHED-GAP-143: stamp the TRANSPORT-CLASS marker for failed/timeout
	// outcomes, so a tick the harness refused (drain 503, gateway down) is
	// distinguishable in SQL from a project-side failure without re-parsing
	// ticks.error. Empty = not transport-class, the safe default for every
	// legacy row and for successful ticks. Same classifier the spawn path
	// uses to decide whether a failure may touch consecutive_failures.
	//
	// SCHED-GAP-203: TickDeferred is deliberately NOT in this set. A deferred
	// row already carries its classification in the STATUS column ("deferred"
	// is itself the statement that the harness declined to charge the lane),
	// so a transport marker here would be a second, weaker copy of the same
	// fact — and the marker vocabulary exists for rows whose status cannot
	// express it.
	failureReason := ""
	if outcome.Status == TickFailed || outcome.Status == TickTimeout {
		failureReason = failureReasonClass(outcome.Error)
	} else {
		// SCHED-430: a COMPLETED tick that landed no artifact is DRY, and a dry
		// tick must say WHY (344 dry ticks/week on the 2026-11-15 drill, 86.9%
		// ownership-barrier, previously recoverable only by transcript
		// archaeology). The token comes from the closed vocabulary in
		// dryreason.go and rides this SAME finalization UPDATE — never a second
		// write that could miss a row. Failed/timeout rows keep the
		// transport-class classifier above; deferred rows keep their empty
		// column (the status already names that class, SCHED-GAP-203).
		failureReason = resolveDryReason(lt.db, outcome)
	}
	// RELEASE-048 (fix 1): measure the git window for failed/timeout outcomes
	// too. The completed path has always measured in Wait() (countGitChanges
	// at spawn.go), but a terminal row booked straight from a spawn error —
	// the SCHED-GAP-16940 drop path above all, whose error text is exactly
	// "gateway unreachable and exec fallback disabled: … context deadline
	// exceeded" — has no SpawnedTick and previously wrote the struct-default
	// commits=0. The gateway-side session that POST covered is a server-side
	// process the scheduler never kills (see tick_reconcile.go's file
	// comment), so its turn may have committed INSIDE this row's own window
	// before the teardown; a zero here zero-accounts real work.
	//
	// Sentinel rule (SCHED-GAP-1652/202): a measured window writes its real
	// figures — 0 included; an unmeasurable one (no git workdir reachable
	// from the project row) writes the explicit -1/-1 unmeasured marker,
	// never a fabricated 0. An outcome that already carries a measurement
	// (the spawn path's pre-counted gwFailCommits/gwFailFiles) is respected
	// and left untouched. Deferred rows are deliberately NOT measured here —
	// a deferral is not a failure and its own path already pre-counts.
	if (outcome.Status == TickFailed || outcome.Status == TickTimeout) &&
		outcome.Commits == 0 && outcome.FilesChanged == 0 && lt.db != nil {
		outcome.Commits, outcome.FilesChanged = measureTerminalWindowForTick(lt.db, outcome.Project, outcome.TickID, outcome.Started, outcome.Finished)
	}
	// SCHED-GAP-1653: resolve this tick's dispatch accountability pair and
	// apply criterion 3's gate — never book 'done' without a landed
	// artifact, a verified worker commit, or a recorded reasoned
	// stand-down. Kept in ONE finalization UPDATE (criterion 2's coverage
	// guarantee: every row this method writes carries the pair — no
	// second UPDATE that can silently miss). Criterion 3 is implemented
	// as the RECORDED REASONED STAND-DOWN branch: a tick completing with
	// zero measurable artifact and no dispatch keeps status=completed
	// (the codebase-wide disruption test) but the row is honestly marked
	// by the pair itself PLUS a tick-scoped event naming the stand-down,
	// so no completion is ever silent. A dispatched-but-empty completion
	// needs no stand-down event: its outcome column already reads
	// dry_run via terminalOutcome() (SCHED-GAP-1652's honest mapping),
	// which is exactly that statement.
	dispatchOutcome, dispatchReason := outcome.resolveDispatch()
	if outcome.Status == TickCompleted {
		// Landed-artifact evidence the OUTCOME carries: the measured git
		// delta (positive = artifact; -1 = unmeasured, never read as
		// zero — the SCHED-GAP-1652 sentinel rule), plus the non-commit
		// side effects a lane whose product is not a commit produces
		// (SCHED-GAP-1680: DuckBrain memory keys written). The wave's
		// per-worker rows are attributed AFTER this write by manifest
		// ingest, and code/board commit anatomy is split later from the
		// same raw count — neither carries evidence this method could
		// read yet.
		landed := outcome.Commits > 0 || outcome.FilesChanged > 0 || outcome.MemoryKeys > 0
		if !landed && !outcome.DispatchDispatched {
			log.Printf("STAND-DOWN: %s tick=%s completed with no landed artifact and no dispatch — recorded reason=%q (SCHED-GAP-1653)",
				outcome.Project, outcome.TickID, dispatchReason)
			// Best-effort observability: a failed event insert costs a
			// log line, never the completion. context.Background() (not
			// the component clock) matches the wave-ingest event path —
			// created_at is a wall-clock stamp on an audit row, the same
			// precedent slot_pool's ingest uses.
			_ = database.LogEvent(context.Background(), lt.db, &database.Event{
				Severity:  database.SeverityLow,
				Component: "lifecycle",
				Message:   fmt.Sprintf("stand-down: tick %s (%s) completed with no landed artifact — dispatch_reason=%s", outcome.TickID, outcome.Project, dispatchReason),
				Details:   fmt.Sprintf(`{"tick_id":%q,"project":%q,"dispatch_reason":%q}`, outcome.TickID, outcome.Project, dispatchReason),
			})
		}
	}
	// SCHED-GAP-16936 piece 2 (RECOVERY PROBE): a tick that concludes dry — or
	// FAILS — gets one question asked of its own worktree: does it hold
	// uncommitted CONTENT a later tick could harvest? The verdict rides the
	// SAME finalization UPDATE below (the coverage convention: no second write
	// that can silently miss a row), so it can never be absent from a row that
	// owed it. Probed once, here, BEFORE the dry-sentinel and the reason-code
	// derivation, because both refine themselves with it:
	//
	//   - the dry sentinel distinguishes "genuinely no_changes" from
	//     "recovery_available" (the two states the row previously spelled the
	//     same way), and
	//   - the reason code refuses to call a dirty worktree no_work (see
	//     reason_code.go).
	//
	// Deliberately narrow: a productive tick, a deferred tick and an
	// operator-aborted tick owe no verdict ('' — the honest empty), and an
	// outcome that already carries one (the spawn path probes BEFORE calling
	// in, so it and the repair decision see the same evidence) is respected.
	if outcome.RecoveryState == "" && recoveryProbeOwed(outcome) {
		probe := probeProjectRecovery(context.Background(), lt.db, outcome.Project, outcome.TickID)
		outcome.RecoveryState, outcome.RecoveryDetail = probe.State, probe.Detail
		log.Printf("RECOVERY: %s tick=%s state=%s %s", outcome.Project, outcome.TickID, probe.State, probe.Detail)
	}
	// SCHED-GAP-16936 piece 3 (CAPPED REPAIR RE-DISPATCH): a FAILED tick whose
	// worktree holds runnable content is repair-eligible, at most twice per
	// failure chain. The decision is taken here — where the probe evidence and
	// the chain length are both in hand — booked on the row by the UPDATE
	// below (repair_attempt = the attempt this row CAUSED, repair_cause = the
	// evidence or the refusal), and returned to the caller so the slot pool can
	// launch it. A failure with nothing runnable books attempt 0 and the cause
	// says so: the row still records the verdict, which is what makes "this
	// failure was not retried" auditable instead of looking like a bug.
	//
	// Scoped to repairAware (CompleteWithRepair): the ledger records a
	// re-dispatch ACTION, so only the caller that can perform one may write it.
	decision := RepairRedispatchDecision{}
	if repairAware && outcome.Status == TickFailed {
		probe := RecoveryProbe{State: outcome.RecoveryState, Detail: outcome.RecoveryDetail}
		prior := priorRepairAttempts(context.Background(), lt.db, outcome.Project, outcome.TickID)
		decision = decideRepairRedispatch(outcome.Status, probe, prior)
		if decision.Dispatch && !repairRedispatchArmed() {
			// The kill switch fired. Nothing is launched AND nothing is
			// booked as caused: repair_attempt is the counter
			// priorRepairAttempts reads back for the cap, so booking an
			// attempt the fleet never ran would spend the chain's two
			// attempts on no-ops and then report cap_reached for a lane
			// that was never actually repaired. The cause keeps the
			// decision visible (the evidence + the not-launched marker).
			decision.Dispatch = false
			decision.Cause += repairCauseNotLaunched
		}
		recordRepairDecision(outcome.Project, outcome.TickID, decision)
		if decision.Cause != "" {
			outcome.RepairCause = decision.Cause
			if decision.Dispatch {
				outcome.RepairAttempt = decision.Attempt
			}
		}
	}
	if outcome.Status == TickCompleted && outcome.Commits <= 0 && outcome.FilesChanged <= 0 && outcome.MemoryKeys <= 0 {
		// No artifact of any kind. Before this row such a tick was recorded as
		// a bare dry_run and nothing else happened (853 dry_run vs 12
		// aborted:no_artifact in 7 days). Now it carries a named reason the
		// board can count. Artifact-bearing ticks are untouched: commits,
		// file deltas and memory keys still outrank (SCHED-GAP-1652/1655/1680).
		if outcome.Commits < 0 || outcome.FilesChanged < 0 {
			outcome.Error = "verification_not_observed"
		} else if outcome.SessionID == "" {
			outcome.Error = "result_missing"
		} else if outcome.RecoveryState == RecoveryStateAvailable {
			// SCHED-GAP-16936 piece 2: the tick landed nothing AND its
			// worktree holds uncommitted content. "no_changes" would be a
			// false claim about the tree — the honest sentinel names the
			// state a harvesting tick can act on.
			outcome.Error = "recovery_available"
		} else {
			outcome.Error = "no_changes"
		}
	}
	// SCHED-GAP-1707: the partial-telemetry mark rides the SAME single
	// finalization UPDATE (criterion 2's coverage guarantee applies here
	// too — no second UPDATE that can silently miss). Only TIMEOUT rows may
	// carry it: the brief's kill class is status/outcome=timeout, a
	// guard-aborted row's telemetry legs were fully measured at the abort
	// site (not partial), and a completed row must never read partial even
	// if a caller set the field by mistake.
	telemetryPartial := 0
	telemetryReason := ""
	telemetrySilence := int64(0)
	if outcome.TelemetryPartial && outcome.Status == TickTimeout {
		if !telemetryPartialReasonIsValid(outcome.TelemetryPartialReason) {
			// Unreachable from the code paths (they all go through
			// timeoutTelemetry), but the write site refuses to invent a
			// named cause silently — name the most common class.
			outcome.TelemetryPartialReason = TelemetryPartialTickDeadline
		}
		telemetryPartial = 1
		telemetryReason = outcome.TelemetryPartialReason
		telemetrySilence = outcome.TelemetrySilenceS
	}
	// workers_terminal: Complete NEVER carries a measured count — the wave
	// manifest ingest writes its own post-Complete UPDATE (the only site
	// that knows the real convergence). Any zero here is the struct's unset
	// value, which maps to the -1 unmeasured sentinel (never a fabricated
	// "0 workers were done"); ingest overwrites it with the real count.
	workersTerminal := outcome.WorkersTerminal
	if workersTerminal == 0 {
		workersTerminal = -1
	}
	if outcome.ResumeNote != "" {
		outcome.Error = outcome.ResumeNote
	}
	// SCHED-GAP-16947: the reason-code derivation, in the SAME single
	// finalization UPDATE (the coverage convention again — no second write that
	// could silently miss a row). terminalOutcome is computed ONCE and the
	// UPDATE below consumes the same verdict the derivation saw, so the two can
	// never disagree; the row's no-op verdict is read best-effort
	// (closeNoopVerdict stamped it before this finalization ran; a read failure
	// can only degrade to 0, never fail the completion), and
	// CoerceTickReasonCode is the write-site guard: a derivation bug degrades to
	// a well-formed unknown instead of tripping the v91 CHECK and stranding the
	// tick in 'running'.
	terminal := terminalOutcome(outcome)
	reasonCode := database.CoerceTickReasonCode(resolveTickReasonCode(
		outcome, terminal, failureReason, lt.tickNoopFlag(outcome.TickID)))
	tokensOutUnavailable := resolveTokensOutUnavailable(outcome)
	_, err := lt.db.Exec(`
		UPDATE ticks SET status = ?, outcome = ?, completed_at = ?, exit_code = ?, error = ?, session_id = ?,
			abort_reason = ?, drain_succeeded = ?, selected_row_ids = ?,
			tokens_in = ?, tokens_out = ?, cost_usd = ?, cost_source = ?,
			commits = ?, files_changed = ?, memory_keys = ?, failure_reason = ?,
			dispatch_outcome = ?, dispatch_reason = ?,
			telemetry_partial = ?, telemetry_partial_reason = ?, session_silence_s = ?, workers_terminal = ?,
			attempts = ?, reason_code = ?, tokens_out_unavailable = ?,
			recovery_state = ?, recovery_detail = ?, repair_attempt = ?, repair_cause = ?
		WHERE id = ?
	`, string(outcome.Status), terminal, outcome.Finished.Format(time.RFC3339), exitCode,
		stringOrNil(outcome.Error), stringOrNil(outcome.SessionID),
		outcome.AbortReason, boolInt(outcome.DrainSucceeded), outcome.SelectedRowIDs,
		outcome.TokensIn, outcome.TokensOut, outcome.CostUSD, outcome.CostSource,
		outcome.Commits, outcome.FilesChanged, outcome.MemoryKeys, failureReason,
		dispatchOutcome, dispatchReason,
		telemetryPartial, telemetryReason, telemetrySilence, workersTerminal,
		outcome.Attempts, reasonCode, tokensOutUnavailable,
		outcome.RecoveryState, outcome.RecoveryDetail, outcome.RepairAttempt, outcome.RepairCause,
		outcome.TickID)
	if err != nil {
		return decision, fmt.Errorf("complete tick %s: %w", outcome.TickID, err)
	}

	// DRYRUN-LEDGER (Bane, 2026-11-09): a dry_run that just spent money gets an
	// EVENT, not only a quiet tick row. The unblock agent's 48h scan keyed on
	// the ticks table alone, so a healthy-but-wasteful lane (verification ticks
	// against an in-flight worker, 2-4M tokens each, dozens per day) never
	// surfaced as a targetable finding — crier burned ~260M tokens in ~30h as
	// 114 "healthy" dry ticks. This event is the hook-lane feed the unblock
	// agent targets exactly: one row per dry close, carrying what the scan
	// would otherwise have to re-derive. BEST-EFFORT by construction, same as
	// the stand-down event above: a failed insert costs a log line, never the
	// completion.
	if terminalOutcome(outcome) == "dry_run" {
		_ = database.LogEvent(context.Background(), lt.db, &database.Event{
			Severity:  database.SeverityLow,
			Component: "lifecycle",
			Message: fmt.Sprintf("dry_run: tick %s (%s) spent tokens_in=%d error=%q",
				outcome.TickID, outcome.Project, outcome.TokensIn, outcome.Error),
			Details: fmt.Sprintf(`{"tick_id":%q,"project":%q,"tokens_in":%d,"tokens_out":%d,"error":%q,"duration_s":%.1f}`,
				outcome.TickID, outcome.Project, outcome.TokensIn, outcome.TokensOut, outcome.Error, outcome.Duration.Seconds()),
		})
	}

	// REMOTE-004 (§3 visibility flow): the tick just reached a TERMINAL
	// state — publish the transition to the federation bus. The event's
	// status is the row's lifecycle verdict (completed / failed / deferred
	// / timeout), deliberately NOT the outcome column's artifact verdict.
	// BEST-EFFORT by construction: PublishTickTerminal cannot error and
	// cannot block beyond the client's own 5s deadline — a down, refused
	// or timed-out relay is logged and dropped inside, so this call can
	// never change Complete's result (the autonomy law, proven by
	// TestRemote004_PublishFailureDoesNotFailTick).
	if lt.schedulerBus != nil && lt.schedulerBus.Enabled() {
		lt.schedulerBus.PublishTickTerminal(context.Background(), outcome.Project, outcome.TickID, string(outcome.Status))
	}

	// Update project's last_tick_completed for ALL outcomes (completed, failed, timeout).
	// Previously only updated on TickCompleted — eduos-e2e demonstrated that projects
	// with only failed ticks need cooldown enforcement too, or they flood the scheduler.
	// SCHED-GAP-214: the SAME write now stamps last_tick_status — the terminal
	// status of this most-recent tick (completed | failed | timeout | deferred).
	// The tasks-mode cooldown waiver (SCHED-GAP-124) consults it: after a FAILED
	// tick the waiver stands down and the lane paces on its full effective
	// cooldown, so a gateway outage samples each tasks lane at the lane cadence
	// instead of re-spawning it every eval (the measured 91-ticks-in-90s crier
	// storm). One UPDATE, one row, atomic in the single completion write.
	lastStatus := ""
	switch outcome.Status {
	case TickCompleted:
		lastStatus = database.LastStatusCompleted
	case TickFailed:
		lastStatus = database.LastStatusFailed
	case TickAborted:
		lastStatus = database.LastStatusAborted
	case TickTimeout:
		lastStatus = database.LastStatusTimeout
	case TickDeferred:
		lastStatus = database.LastStatusDeferred
	}
	// SCHED-GAP-17089: the infra-retry streak rides the SAME single write —
	// the coverage convention again, no second UPDATE that could silently
	// miss a row. Completed resets the streak (a good run), a work-caused
	// terminal tick resets it (the ruling's reset rule), an infra-class
	// failed/timeout tick increments it (the requeue ledger), and an
	// aborted/deferred row touches it in neither direction (not a lane
	// verdict — the same exclusion lastTickStatusFailed applies). The
	// classification is the SCHED-GAP-173 single authority (failureCause
	// over the same computed stamp and final error text this UPDATE stores),
	// so writer and every reader-side classifier agree by construction.
	infraStreakSet := infraStreakSetFor(outcome.Status, failureReason, outcome.Error)
	_, err = lt.db.Exec(fmt.Sprintf(`
		UPDATE projects SET last_tick_completed = ?, last_tick_status = ?%s WHERE name = ?
	`, infraStreakSet), outcome.Finished.Format(time.RFC3339), lastStatus, outcome.Project)
	if err != nil {
		log.Printf("WARN: failed to update last_tick_completed/last_tick_status for %s: %v", outcome.Project, err)
	}

	// SCHED-GAP-137a: a successful tick clears the consecutive-failure backoff
	// counter. Local-spawn ticks never pass through spawn.go's spawn-time reset
	// (that path only fires on gateway spawn / new spawn), so a project that
	// failed N times in a drain storm kept the residue across successful local
	// completions (observed: cf=91 on bunker/chimera-v2/crier despite recent
	// successful last_tick_completed).
	//
	// SCHED-GAP-1705 supersedes this block's old "failed and timeout outcomes
	// intentionally leave the counter alone" sentence. The counter now moves
	// on every terminal status, each in exactly one direction:
	//
	//   - TickCompleted: reset to 0 (unchanged; below). A completed tick is
	//     the project demonstrating a good run.
	//   - TickTimeout: +1 (below). A tick that ran the full wall and produced
	//     nothing IS the lane's fault. Measured 2026-10-02: two
	//     task-router-foreman wave ticks ended status=timeout at exactly
	//     3h0m0s with worker_count=0 and tokens 0/0, while the working tick
	//     the same day produced 8.4M tokens in 94 min — silence is
	//     distinguishable from real work. The transport-class carve-out
	//     (SCHED-GAP-143) is preserved exactly: when
	//     failureReasonClass(outcome.Error) != "" (gateway drain, gateway
	//     unreachable, a tick deadline that tore down a gateway POST, the
	//     session-silence watchdog kill), the counter is untouched — the
	//     harness, not the lane, ended that tick. The relative increment
	//     matches noteSpawnFailure's SQL, so spawn-path failures and
	//     timeout-path failures accumulate in the one counter GAP-133's
	//     FailureBackoff gate already reads (effectiveCooldown, packer.go).
	//     Deliberately NO new auto-disable wiring rides this: SCHED-GAP-018's
	//     breaker reads failure_rate, not this counter (the
	//     consecutive-failures alert does read it and now sees silent
	//     timeouts too).
	//   - TickFailed: left alone — the spawn path already counted it at
	//     noteSpawnFailureClassed; a Complete-side increment would
	//     double-charge the lane. Timeouts were the one terminal status no
	//     counter observed; before SCHED-GAP-1705 that is why a dead wave
	//     retried on its bare cooldown forever.
	//   - TickDeferred (SCHED-GAP-203): untouched in both directions — it
	//     neither clears the counter (the project has not demonstrated a
	//     good tick) nor increments it (the spawn path never calls
	//     noteSpawnFailure for a deferral: a gateway blip is not the
	//     lane's failure).
	if outcome.Status == TickCompleted {
		if _, err := lt.db.Exec(`
			UPDATE projects SET consecutive_failures = 0 WHERE name = ?
		`, outcome.Project); err != nil {
			log.Printf("WARN: failed to reset consecutive_failures for %s: %v", outcome.Project, err)
		}
	}
	// SCHED-GAP-1705: a TIMEOUT counts as a lane failure for backoff —
	// unless the failure is transport-class (SCHED-GAP-143's rule, applied
	// through failureReasonClass — the same single classifier the spawn
	// path uses, so the two paths can never disagree). Mirrors
	// noteSpawnFailure's relative increment; best-effort: a DB error here
	// is a WARN, never a Complete failure.
	if outcome.Status == TickTimeout && failureReasonClass(outcome.Error) == "" {
		if _, err := lt.db.Exec(`
			UPDATE projects SET consecutive_failures = consecutive_failures + 1 WHERE name = ?
		`, outcome.Project); err != nil {
			log.Printf("WARN: failed to increment consecutive_failures for %s: %v", outcome.Project, err)
		}
	}

	return decision, nil
}

// SCHED-GAP-1652 removed ExportSession. It was a stub that returned a zero-valued
// SessionStats and parsed nothing, while specs/S05-spawn-engine-lifecycle.md
// implied it supplied commits/files_changed/outcome from `hermes sessions export`.
// It could not have: the export record carries 59 fields and none of them is a git
// fact (they are input_tokens/output_tokens/cache_read_tokens/estimated_cost_usd/
// message_count/tool_call_count/messages). Commit counts come from the git delta
// in gitmetrics.go; there is deliberately no second, phantom source. It had no
// production callers.

// CleanupStale clears running ticks older than the given duration.
func (lt *LifecycleTracker) CleanupStale(maxAge time.Duration) (int, error) {
	_, n, err := lt.CleanupStaleProjects(maxAge)
	return n, err
}

// CleanupStaleProjects is CleanupStale with SCHED-GAP-186 reporting: it also
// returns the DISTINCT project names whose running rows were flipped terminal,
// so the caller can reconcile the SlotPool claims those rows owned (the UPDATE
// itself never touches the in-process slot pool). The status/completed_at/
// error UPDATE is byte-identical to the original CleanupStale.
func (lt *LifecycleTracker) CleanupStaleProjects(maxAge time.Duration) ([]string, int, error) {
	cutoff := lt.clock().Now().Add(-maxAge)
	rows, err := lt.db.Query(`
		SELECT DISTINCT project_name FROM ticks
		WHERE status = ? AND spawned_at < ?
	`, TickRunning, cutoff.Format(time.RFC3339))
	if err != nil {
		return nil, 0, err
	}
	var projects []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			continue
		}
		projects = append(projects, name)
	}
	rows.Close()
	// SCHED-GAP-1707: the stale reap is a non-terminal kill — flip the
	// status AND stamp the partial mark in the SAME UPDATE, so the row is
	// never indistinguishable from an idle 0/0/0 timeout. No Wait() path
	// ever ran for these rows, so the telemetry legs stay whatever they were
	// (0/0/0 for gateway rows: the mark is the honest statement that the
	// session was killed unobserved, named stale_reap).
	// SCHED-GAP-16947: the reap is also a CONCLUDED tick, so the same UPDATE
	// stamps the reason code. lane_unavailable, not deadline_exceeded: the
	// window the row crossed is the stale backstop, but the CAUSE is the
	// tick's owner (gateway/daemon) vanishing mid-tick — the lane's execution
	// surface died, exactly the class the code names. The owner-gone doctrine
	// is shared with the dead-pid/zombie reap (timeoutReapSQL) and the expired
	// usage-pool lease, so all three reaps answer "why did this tick produce
	// nothing?" identically.
	res, err := lt.db.Exec(`
		UPDATE ticks SET status = ?, completed_at = ?, error = ?,
			telemetry_partial = 1, telemetry_partial_reason = ?,
			reason_code = ?
		WHERE status = ? AND spawned_at < ?
	`, TickTimeout, lt.clock().Now().Format(time.RFC3339), "stale — timeout at "+maxAge.String(),
		TelemetryPartialStaleReap, database.TickReasonCodeLaneUnavailable,
		TickRunning, cutoff.Format(time.RFC3339))
	if err != nil {
		return nil, 0, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		log.Printf("CLEANUP: %d stale running ticks timed out", n)
	}
	return projects, int(n), nil
}

func stringOrNil(s string) interface{} {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return s
}

// RunningCount returns the number of currently running ticks.
func (lt *LifecycleTracker) RunningCount() int {
	var n int
	lt.db.QueryRow(`SELECT COUNT(*) FROM ticks WHERE status = 'running'`).Scan(&n)
	return n
}

// SetClock installs the clock this LifecycleTracker reads and waits on (SCHED-GAP-169).
// nil keeps the wall clock.
func (lt *LifecycleTracker) SetClock(c clock.Clock) { lt.clk.Set(c) }

// clock returns the component's clock, never nil.
func (lt *LifecycleTracker) clock() clock.Clock { return lt.clk.Get() }
