package scheduler

// SCHED-GAP-17093 — infra-class TIMEOUT lanes requeue through the infra gate.
//
// SCHED-GAP-17089 (lever 4) made an infra-class failure requeue instead of
// consuming the lane's cadence, and its finalization stamp
// (infraStreakSetFor) already counts TickTimeout as a terminal shape. But the
// READER that feeds the gate — loadHostFailureLanes — selected only lanes
// whose projects.last_tick_status was 'failed', so a lane whose last terminal
// tick was a TIMEOUT (the 3h tick-deadline wall, the same tick/tool deadline
// signature failureCause classifies as HOST) never entered the set and paced
// on its full cooldown: the writer recorded the infra retry, the reader could
// not see it.
//
// Directions pinned here:
//
//	1. an infra-class TIMEOUT last tick puts the lane in the host-failure set
//	   and the shared gate names infra_requeue (cadence not consumed);
//	2. a WORK-caused timeout is NOT requeued — full effective cooldown;
//	3. a 'failed' last tick behaves exactly as SCHED-GAP-17089 left it.

import (
	"database/sql"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

// gap17093TimeoutSignature is the tick-deadline wall the board row names: a
// TIMEOUT whose stored error text is the harness deadline signature, i.e. the
// infra class failureCause already classifies as HOST.
const gap17093TimeoutSignature = "tick-timeout wall 3h0m0s: gateway_call aborted — tick deadline exceeded: context deadline exceeded"

// gap17093SeedLane seeds one enabled tasks-mode lane whose LAST terminal tick
// carries the given status + error text, stamped the way lifecycle.Complete
// leaves it (failure_reason via failureReasonClass, infra_streak via the
// caller). Mirrors gap17089SeedFailedLane for the timeout status.
func gap17093SeedLane(t *testing.T, db *sql.DB, name, nsID, workdir string, cooldownS int, now time.Time, lastStatus, errText string, streak int) {
	t.Helper()
	gap214InsertLane(t, db, name, nsID, workdir, cooldownS, lastStatus, now.Add(-9*time.Second))
	if _, err := db.Exec(
		`UPDATE ticks SET failure_reason = ?, error = ? WHERE project_name = ?`,
		failureReasonClass(errText), errText, name); err != nil {
		t.Fatalf("stamp failure signature on %s: %v", name, err)
	}
	if _, err := db.Exec(
		`UPDATE projects SET infra_streak = ? WHERE name = ?`, streak, name); err != nil {
		t.Fatalf("stamp infra_streak on %s: %v", name, err)
	}
}

// TestSchedGap17093_HostFailureSetIncludesTimeout is the narrow unit pin: the
// set the gate consumes contains an infra-class TIMEOUT lane, still excludes a
// work-caused timeout, and is unchanged for a 'failed' lane.
func TestSchedGap17093_HostFailureSetIncludesTimeout(t *testing.T) {
	const (
		infraTimeout = "gap17093-infra-timeout"
		workTimeout  = "gap17093-work-timeout"
		failedLane   = "gap17093-failed"
	)
	now := fixedEvalNow()
	db := newTestDB(t)

	gap17093SeedLane(t, db, infraTimeout, "", "", gap17036CooldownS, now, database.LastStatusTimeout, gap17093TimeoutSignature, 0)
	gap17093SeedLane(t, db, workTimeout, "", "", gap17036CooldownS, now, database.LastStatusTimeout, gap17089WorkFailureText, 0)
	gap17093SeedLane(t, db, failedLane, "", "", gap17036CooldownS, now, database.LastStatusFailed, gap17089SignatureTexts[0], 0)

	host := loadHostFailureLanes(db)
	if !host[infraTimeout] {
		t.Errorf("loadHostFailureLanes: infra-class TIMEOUT lane %q absent — the reader still filters on last_tick_status='failed' (SCHED-GAP-17093)", infraTimeout)
	}
	if host[workTimeout] {
		t.Errorf("loadHostFailureLanes: work-caused TIMEOUT lane %q present — the cause filter must still exclude it", workTimeout)
	}
	if !host[failedLane] {
		t.Errorf("loadHostFailureLanes: 'failed' infra lane %q absent — SCHED-GAP-17089 behaviour regressed", failedLane)
	}
}

// TestSchedGap17093_TimeoutRequeuesAtNextEval drives the same end-to-end path
// the 17089 suite drives, with the last tick stamped TIMEOUT instead of
// FAILED: at T+9s the shared admission predicate must name infra_requeue, the
// eligibility mirror must agree, and the evaluation pass must re-select the
// lane (the cadence slot is not consumed).
func TestSchedGap17093_TimeoutRequeuesAtNextEval(t *testing.T) {
	const (
		project = "gap17093-timeout-lane"
		nsID    = "gap17093-ns"
	)
	now := fixedEvalNow()
	db := newTestDB(t)
	l := gap214NewTasksLoop(t, db, nsID, now)
	wd := gap17089BoardWithWork(t)
	gap17093SeedLane(t, db, project, nsID, wd, gap17036CooldownS, now, database.LastStatusTimeout, gap17093TimeoutSignature, 0)

	if got := l.countEligibleProjects(now, map[string]bool{}); got != 1 {
		t.Errorf("countEligibleProjects at T+9s = %d, want 1 — a timeout-last-tick infra lane is not requeued", got)
	}
	dec, ok := l.effectiveCooldownGate(cooldownGateCall{Project: project})
	if !ok {
		t.Fatalf("effectiveCooldownGate(%s): facts unreadable", project)
	}
	if dec.Defer {
		t.Errorf("gate deferred a timeout-last-tick infra lane (reason=%q, remaining=%.0fs) — the cadence slot was consumed", dec.Reason, dec.RemainingS)
	}
	if dec.Reason != AdmissionReasonInfraRequeue {
		t.Errorf("gate reason = %q, want %q", dec.Reason, AdmissionReasonInfraRequeue)
	}
	l.evaluate()
	if got := gap214CountTicks(t, db, project); got != 1 {
		t.Fatalf("pass at T+9s selected %d tick(s), want 1 — the cadence slot must not be consumed", got)
	}
}

// TestSchedGap17093_WorkTimeoutNotRequeuedAsInfra is the control: a timeout
// whose signature the cause authority reads as WORK must NOT be admitted as an
// infra retry by this lever (full-cooldown behaviour for 'failed' lanes is
// SCHED-GAP-214's and is asserted by the 17089 suite).
//
// Note recorded while writing this: lastTickStatusFailed() only stands the
// SCHED-GAP-124 tasks waiver down for 'failed', so a WORK-caused timeout still
// admits on the waiver — a pre-existing shape this row deliberately does not
// widen (it would change 214 semantics for every timeout lane).
func TestSchedGap17093_WorkTimeoutNotRequeuedAsInfra(t *testing.T) {
	const (
		project = "gap17093-work-timeout-lane"
		nsID    = "gap17093-ns-work"
	)
	now := fixedEvalNow()
	db := newTestDB(t)
	l := gap214NewTasksLoop(t, db, nsID, now)
	wd := gap17089BoardWithWork(t)
	gap17093SeedLane(t, db, project, nsID, wd, gap17036CooldownS, now, database.LastStatusTimeout, gap17089WorkFailureText, 0)

	if host := loadHostFailureLanes(db); host[project] {
		t.Fatalf("work-caused timeout %q entered the host-failure set — the cause filter must exclude it", project)
	}
	dec, ok := l.effectiveCooldownGate(cooldownGateCall{Project: project})
	if !ok {
		t.Fatalf("effectiveCooldownGate(%s): facts unreadable", project)
	}
	if dec.Reason == AdmissionReasonInfraRequeue {
		t.Errorf("work-caused timeout admitted as %q — the infra retry must key on the cause, not the status", AdmissionReasonInfraRequeue)
	}
}
