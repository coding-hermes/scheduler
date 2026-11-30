package scheduler

// SCHED-GAP-17036 — failure-cause discrimination for the SCHED-GAP-214
// post-failure pacing.
//
// THE DEFECT. SCHED-GAP-214 stands the SCHED-GAP-124 tasks waiver down after
// ANY failed tick: the lane paces on its FULL effective cooldown (a 21600s
// pin spaces two attempts by 6h). But the failure's CAUSE was never read —
// a gateway 503 or a gateway/tool timeout (HOST-caused: the project code
// never misbehaved, the harness did) parks a healthy tasks lane on the same
// 6h cooldown a real project-side failure earns. On the live fleet that is
// a board full of work and a lane silent for six hours because the gateway
// blipped once.
//
// THE FIX. The failed tick's stored signature (ticks.failure_reason /
// ticks.error, classified by the SCHED-GAP-173 single authority
// HarnessFailure) names the cause:
//
//   - HOST-caused → the lane paces on the SHORT pacing floor (the
//     SCHED-GAP-136 post-tick pacing floor when armed, else the built-in
//     60s floor), and the admission reason names host-caused
//     (failed_cooldown_host).
//   - WORK-caused (a test failure — no transport-class stamp, error text
//     matching no harness marker) → pre-17036 behavior is preserved: the
//     FULL effective cooldown.
//
// A lookup failure fails CLOSED to work-caused (full cooldown), so a broken
// signature read can never shorten a lane's pacing.

import (
	"database/sql"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
	"github.com/coding-hermes/scheduler/internal/database"
)

const gap17036CooldownS = 21600 // the live fleet's 6h pin shape

// gap17036StampFailure writes the failure signature onto the lane's last
// tick row — the stored shape lifecycle.Complete leaves behind
// (failure_reason stamped by failureReasonClass, error the raw text).
// An empty failureReason models a pre-v33 row or a work failure
// (unclassified): the classifier then reads the raw error text alone.
func gap17036StampFailure(t *testing.T, db *sql.DB, project, failureReason, errText string) {
	t.Helper()
}

// gap17036SeedLane seeds a tasks-mode lane with open board work whose last
// tick FAILED at 9s before `now` (the measured storm cadence) and carries
// the given failure signature on its tick row.
func gap17036SeedLane(t *testing.T, db *sql.DB, project, nsID, workdir string, now time.Time, failureReason, errText string) {
	t.Helper()
	gap214InsertLane(t, db, project, nsID, workdir, gap17036CooldownS, database.LastStatusFailed, now.Add(-9*time.Second))
	if _, err := db.Exec(
		`UPDATE ticks SET failure_reason = ?, error = ? WHERE project_name = ?`,
		failureReason, errText, project); err != nil {
		t.Fatalf("stamp failure signature on %s: %v", project, err)
	}
}

// gap17036PinJitter pins the GAP-136 jitter seam to zero so the short-floor
// boundary (60s) is deterministic; restored by the caller via t.Cleanup.
func gap17036PinJitter(t *testing.T) {
	t.Helper()
	prev := tasksJitterFrac
	tasksJitterFrac = func() float64 { return 0 }
	t.Cleanup(func() { tasksJitterFrac = prev })
}

// TestSchedGap17036_HostFailureParksOnShortFloor — a tasks lane whose last
// tick failed with a HOST signature (gateway 503 drain refusal) is deferred
// at the 9s storm cadence but ADMITTED once the short pacing floor elapses —
// even though its 21600s effective cooldown has barely started. Pre-17036
// the lane stayed parked for the full 6h (the defect).
func TestSchedGap17036_HostFailureParksOnShortFloor(t *testing.T) {
	const (
		project = "gap17036-host-503"
		nsID    = "gap17036-ns-host"
	)
	gap17036PinJitter(t)
	SetTasksPacing(60 * time.Second) // the fleet default; restored below
	t.Cleanup(func() { SetTasksPacing(0) })

	now := fixedEvalNow()
	db := newTestDB(t)
	l := gap214NewTasksLoop(t, db, nsID, now)
	wd := gap214BoardWithWork(t)
	gap17036SeedLane(t, db, project, nsID, wd, now, FailureReasonGatewayDrain,
		"gateway POST: HTTP 503: Gateway is draining")
	// SCHED-GAP-17089 amends this pacing (owner lever-4 ruling): below the
	// 3-retry cap an infra-class failure consumes NO cadence at all — the
	// lane requeues at the next eval (pinned by the SCHED-GAP-17089 suite).
	// The SHORT floor therefore governs once the cap is exhausted, which is
	// the shape this test pins, so the lane is seeded cap-exceeded.
	if _, err := db.Exec(`UPDATE projects SET infra_streak = ? WHERE name = ?`, InfraRetryCap, project); err != nil {
		t.Fatalf("seed cap-exceeded infra_streak on %s: %v", project, err)
	}

	// Pass 1 at T+9s: still inside the short floor — deferred (not hot-looped).
	l.evaluate()
	if got := gap214CountTicks(t, db, project); got != 0 {
		t.Fatalf("host-caused pass at T+9s selected %d tick(s), want 0 — the short floor must still space the retry", got)
	}

	// The eligibility mirror must agree with the packer (GAP-050).
	if got := l.countEligibleProjects(now, map[string]bool{}); got != 0 {
		t.Errorf("countEligibleProjects at T+9s = %d, want 0 — the mirror must agree with the short-floor deferral", got)
	}

	// Pass 2 at T+61s: the short floor elapsed, the 21600s cooldown has NOT —
	// the host-caused failure must not park the lane on the full cooldown.
	l2 := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4, true)
	l2.SetSimulation(1.0)
	l2.SetClock(clock.NewFixed(now.Add(61 * time.Second)))
	l2.evaluate()
	if got := gap214CountTicks(t, db, project); got != 1 {
		t.Fatalf("host-caused pass at T+61s selected %d tick(s), want 1 — a gateway blip must not park a tasks lane on the full 21600s cooldown", got)
	}
}

// TestSchedGap17036_HostTimeoutSignatureAlsoShortFloor — the second host
// shape from the acceptance: a gateway/tool TIMEOUT whose row carries only
// the raw error text (no transport-class stamp — the pre-v33 shape) is
// still classified host-caused through the SCHED-GAP-173 single authority.
func TestSchedGap17036_HostTimeoutSignatureAlsoShortFloor(t *testing.T) {
	const (
		project = "gap17036-host-timeout"
		nsID    = "gap17036-ns-timeout"
	)
	gap17036PinJitter(t)
	SetTasksPacing(60 * time.Second)
	t.Cleanup(func() { SetTasksPacing(0) })

	now := fixedEvalNow()
	db := newTestDB(t)
	l := gap214NewTasksLoop(t, db, nsID, now)
	wd := gap214BoardWithWork(t)
	gap17036SeedLane(t, db, project, nsID, wd, now, "",
		"tick-timeout wall 3h0m0s: gateway POST: tick deadline exceeded: context deadline exceeded")
	// SCHED-GAP-17089: the short floor this test pins governs once the
	// infra-retry cap is exhausted (below it the lane requeues at the next
	// eval — see the SCHED-GAP-17089 suite). Seed cap-exceeded.
	if _, err := db.Exec(`UPDATE projects SET infra_streak = ? WHERE name = ?`, InfraRetryCap, project); err != nil {
		t.Fatalf("seed cap-exceeded infra_streak on %s: %v", project, err)
	}

	l.evaluate()
	if got := gap214CountTicks(t, db, project); got != 0 {
		t.Fatalf("timeout-signature pass at T+9s selected %d tick(s), want 0", got)
	}
	l2 := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4, true)
	l2.SetSimulation(1.0)
	l2.SetClock(clock.NewFixed(now.Add(61 * time.Second)))
	l2.evaluate()
	if got := gap214CountTicks(t, db, project); got != 1 {
		t.Fatalf("timeout-signature pass at T+61s selected %d tick(s), want 1 — a harness-side tool timeout is host-caused, not a lane failure", got)
	}
}

// TestSchedGap17036_ADMITReasonNamesHostCaused — the diagnostics contract:
// a host-caused deferral reports reason=failed_cooldown_host (the reason
// NAMES the cause) with the SHORT floor's countdown, and the admission
// counter carries it so /api/v1/status shows the discrimination.
func TestSchedGap17036_ADMITReasonNamesHostCaused(t *testing.T) {
	const (
		project = "gap17036-admit-host"
		nsID    = "gap17036-ns-admit"
	)
	gap17036PinJitter(t)
	SetTasksPacing(60 * time.Second)
	t.Cleanup(func() { SetTasksPacing(0) })

	now := fixedEvalNow()
	db := newTestDB(t)
	l := gap214NewTasksLoop(t, db, nsID, now)
	wd := gap214BoardWithWork(t)
	gap17036SeedLane(t, db, project, nsID, wd, now, FailureReasonGatewayTransport,
		"gateway unreachable and exec fallback disabled: dial tcp: connection refused")
	// SCHED-GAP-17089: below the 3-retry cap an infra-class failure
	// consumes NO cadence (the lane requeues at the next eval, reason=ok —
	// the SCHED-GAP-17089 suite pins that shape). The failed_cooldown_host
	// ADMIT diagnosis this test pins is the cap-exceeded pacing, so seed
	// the lane cap-exceeded.
	if _, err := db.Exec(`UPDATE projects SET infra_streak = ? WHERE name = ?`, InfraRetryCap, project); err != nil {
		t.Fatalf("seed cap-exceeded infra_streak on %s: %v", project, err)
	}
	cap := admitCaptureLog(t)

	l.evaluate()

	lines := cap.projectLines(project)
	if len(lines) != 1 {
		t.Fatalf("ADMIT lines for %s = %d, want exactly 1: %v", project, len(lines), lines)
	}
	line := lines[0]
	admitAssertLineShape(t, line)
	if got := admitField(line, "reason"); got != AdmissionReasonFailedCooldownHost {
		t.Errorf("reason = %q, want %q (a host-caused deferral must NAME the cause): %s",
			got, AdmissionReasonFailedCooldownHost, line)
	}
	if rem, ok := admitFloat(t, line, "cooldown_remaining_s"); !ok {
		t.Errorf("failed_cooldown_host line missing cooldown_remaining_s: %s", line)
	} else if rem > float64(hostFailurePacingFloor().Seconds()) {
		t.Errorf("cooldown_remaining_s = %v, want <= the SHORT floor (%v) — the countdown must name the short pacing, not the 6h pin", rem, hostFailurePacingFloor())
	}

	counters := l.AdmissionCounters()
	if counters[AdmissionReasonFailedCooldownHost] != 1 {
		t.Errorf("admission_counters[%s] = %d, want 1 — the counter feeds /api/v1/status",
			AdmissionReasonFailedCooldownHost, counters[AdmissionReasonFailedCooldownHost])
	}
	if counters[AdmissionReasonFailedCooldown] != 0 {
		t.Errorf("admission_counters[%s] = %d, want 0 — a host-caused deferral must not read as the full-cooldown reason",
			AdmissionReasonFailedCooldown, counters[AdmissionReasonFailedCooldown])
	}
}

// TestSchedGap17036_WorkFailureKeepsFullCooldown — the FAILIF guard: a
// WORK-signature failure (a test failure — no transport-class stamp, error
// text matching no harness marker) keeps the pre-17036 behavior: the lane
// is deferred at T+9s AND at T+61s (past the short floor), and only
// re-admits once the FULL effective cooldown elapsed. This is the
// discrimination the task exists to preserve.
func TestSchedGap17036_WorkFailureKeepsFullCooldown(t *testing.T) {
	const (
		project = "gap17036-work-fail"
		nsID    = "gap17036-ns-work"
	)
	gap17036PinJitter(t)
	SetTasksPacing(60 * time.Second)
	t.Cleanup(func() { SetTasksPacing(0) })

	now := fixedEvalNow()
	db := newTestDB(t)
	l := gap214NewTasksLoop(t, db, nsID, now)
	wd := gap214BoardWithWork(t)
	gap17036SeedLane(t, db, project, nsID, wd, now, "",
		"exit status 1: --- FAIL: TestSomething (0.42s)")

	l.evaluate()
	if got := gap214CountTicks(t, db, project); got != 0 {
		t.Fatalf("work-caused pass at T+9s selected %d tick(s), want 0 — the failed tick consumes its cooldown (SCHED-GAP-214)", got)
	}
	// T+61s: the short floor has elapsed but a WORK failure must NOT be
	// treated as host-caused — the full cooldown still gates.
	l2 := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4, true)
	l2.SetSimulation(1.0)
	l2.SetClock(clock.NewFixed(now.Add(61 * time.Second)))
	l2.evaluate()
	if got := gap214CountTicks(t, db, project); got != 0 {
		t.Fatalf("work-caused pass at T+61s selected %d tick(s), want 0 — a work-signature failure must keep the FULL effective cooldown", got)
	}
	// T+full+1s: the cooldown delays, never abandons.
	l3 := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4, true)
	l3.SetSimulation(1.0)
	l3.SetClock(clock.NewFixed(now.Add(time.Duration(gap17036CooldownS)*time.Second + time.Second)))
	l3.evaluate()
	if got := gap214CountTicks(t, db, project); got != 1 {
		t.Fatalf("work-caused pass at T+cooldown+1s selected %d tick(s), want 1 — the full cooldown must delay, never abandon the lane", got)
	}
}

// TestSchedGap17036_FailureCauseClassification — the classifier table over
// the stored signatures: transport-class stamps and harness marker text are
// HOST-caused; unclassified text (a real test failure) and an unreadable
// signature are WORK-caused (fail-closed to the full cooldown).
func TestSchedGap17036_FailureCauseClassification(t *testing.T) {
	for _, tc := range []struct {
		name          string
		failureReason string
		errText       string
		want          string
	}{
		{"drain-stamp", FailureReasonGatewayDrain, "", FailureCauseHost},
		{"transport-stamp", FailureReasonGatewayTransport, "", FailureCauseHost},
		{"http-503-text", "", "gateway POST: HTTP 503: upstream unavailable", FailureCauseHost},
		{"tool-timeout-text", "", "tick deadline exceeded after wall 3h0m0s", FailureCauseHost},
		{"work-test-failure", "", "exit status 1: --- FAIL: TestX (0.4s)", FailureCauseWork},
		{"empty-signature", "", "", FailureCauseWork},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := failureCause(tc.failureReason, tc.errText); got != tc.want {
				t.Errorf("failureCause(%q, %q) = %q, want %q", tc.failureReason, tc.errText, got, tc.want)
			}
		})
	}
}
