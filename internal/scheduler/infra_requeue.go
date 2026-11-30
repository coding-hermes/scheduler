package scheduler

// SCHED-GAP-17089 — infra-error requeue (lever 4, owner ruling 2026-11-29).
//
// An infra-class failed tick — a gateway connection refused, an HTTP 429
// "too many concurrent runs" admission refusal, a gateway HTTP 5xx, or the
// 3h tick-deadline wall — does not count as that iteration: the tick goes
// back to the head of the line and the lane is selected again on the NEXT
// evaluation pass. The cadence cooldown is not consumed. The requeue is
// bounded by a 3-consecutive-infra-retry cap: past the cap the lane falls
// back to its normal cadence (the SCHED-GAP-17036 short floor for a
// tasks-waiver lane, the full effective cooldown for a cooldown-mode lane).
//
// CLASSIFICATION (SCHED-GAP-173 single authority): infra-class is
// failure_cause.go's FailureCauseHost — the composition of the existing
// failureReasonClass stamp and the HarnessFailure marker list over the
// STORED signature (ticks.failure_reason / ticks.error), exactly the
// verdict loadHostFailureLanes already computes per evaluation pass. No
// second marker list exists anywhere in this row's change.
//
// STREAK STATE: a NEW persistent per-lane counter, projects.infra_streak
// (migration v96, SQL-auditable like the v38 last_tick_status precedent).
// It NEVER reuses projects.consecutive_failures: SCHED-GAP-143 deliberately
// leaves that counter untouched for transport-class failures and both
// FailureBackoff (S-GAP-001) and auto-disable (SCHED-GAP-134/018) read it —
// an infra retry must not accelerate a lane's backoff or arm its breaker.
//
// RESET RULES: any completed tick resets the streak; any work-caused
// terminal tick (no transport stamp, error text matching no harness marker)
// resets it; an infra-class failed/timeout tick increments it; aborted and
// deferred ticks touch it in neither direction (an operator restart is not
// a lane verdict — the same exclusion lastTickStatusFailed applies).
//
// FAIL-CLOSED: a classification lookup that cannot name the failure (nil
// DB, query error, absent host set) leaves InfraFailed=false — the lane
// paces on its normal cadence exactly as pre-17089. A broken read can never
// shorten a lane's pacing.

import (
	"log"
	"sync"
)

// InfraRetryCap is the maximum number of consecutive infra-class requeues
// before the lane falls back to its normal cadence (the owner ruling's
// "max 3 consecutive infra retries"). While the streak is below the cap the
// cadence slot is not consumed; the attempt that WOULD be number cap+1
// paces normally.
const InfraRetryCap = 3

// infraRequeueActive reports whether one lane — whose last tick failed with
// an infra-class signature (infraFailed, the loadHostFailureLanes verdict)
// and whose persistent streak sits at infraStreak — currently requeues
// ahead of its cadence. False is the fail-closed default: any lane whose
// infra verdict could not be read paces normally.
func infraRequeueActive(infraFailed bool, infraStreak int) bool {
	return infraFailed && infraStreak < InfraRetryCap
}

// infraRequeueMu / infraRequeueSeen dedupe the operator log line: the
// packers run every few seconds, so the requeue admission is logged once
// per (lane, streak) transition, the same shape noteFailureCausePacing uses.
var (
	infraRequeueMu   sync.Mutex
	infraRequeueSeen = map[string]int{}
)

// noteInfraRequeue logs the infra requeue admission — the operator-facing
// "this lane just skipped its cooldown on an infra retry" line — once per
// (lane, streak) transition.
func noteInfraRequeue(lane string, streak int) {
	infraRequeueMu.Lock()
	prev, seen := infraRequeueSeen[lane]
	infraRequeueSeen[lane] = streak
	infraRequeueMu.Unlock()
	if seen && prev == streak {
		return
	}
	log.Printf("INFRA-REQUEUE: %s re-admitted ahead of its cooldown — tick %d/%d failed on an infra error (gateway signature), cadence not consumed (SCHED-GAP-17089)",
		lane, streak+1, InfraRetryCap)
}

// infraStreakSetFor renders the infra_streak fragment of the ONE
// finalization UPDATE lifecycle.complete writes to projects — the streak
// rides the same single write that stamps last_tick_status (the coverage
// convention: no second UPDATE that can silently miss a row).
//
//	status completed                → reset (a good run is the reset signal)
//	status failed/timeout, HOST    → +1   (an infra retry)
//	status failed/timeout, WORK    → reset (a work-caused terminal tick)
//	status aborted/deferred        → "" (untouched — not a lane verdict)
//
// The classification is the single authority (failureCause over the SAME
// computed stamp and final error text the UPDATE stores), so the writer and
// every SQL/reader-side classifier agree by construction.
func infraStreakSetFor(status TickStatus, failureReason, errText string) string {
	switch status {
	case TickFailed, TickTimeout:
		if failureCause(failureReason, errText) == FailureCauseHost {
			return ", infra_streak = COALESCE(infra_streak, 0) + 1"
		}
		return ", infra_streak = 0"
	case TickCompleted:
		return ", infra_streak = 0"
	default:
		return ""
	}
}
