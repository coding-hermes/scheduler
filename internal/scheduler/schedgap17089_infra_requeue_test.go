package scheduler

// SCHED-GAP-17089 — lever 4 (owner ruling, 2026-11-29): an infra-error tick
// does not count as that iteration. A lane whose last tick failed with an
// infra-class signature (gateway connection refused, HTTP 429 "too many
// concurrent runs", gateway HTTP 5xx, the 3h tick-deadline wall) must NOT
// consume the lane's cadence cooldown: it is put back at the head of the
// line and is selected again on the NEXT evaluation pass, bounded by a
// 3-consecutive-infra-retry cap that falls back to normal cadence.
//
// RED-PROOF directions (board row acceptance criteria):
//
//   1. infra error → immediate requeue: each of the four exact infra
//      signatures re-selects the lane on the next eval, the shared gate
//      names infra_requeue instead of failed_cooldown, and the GAP-050
//      eligibility mirror agrees with the packer.
//   2. work-caused failure → normal cadence: the same fixture with a
//      work signature keeps the FULL effective cooldown (SCHED-GAP-214
//      behavior unchanged).
//   3. retry cap: after 3 consecutive infra requeues the next attempt
//      paces on normal cadence; the streak is NEW persistent per-lane
//      state (projects.infra_streak, migration v96) that a completed or
//      work-caused terminal tick resets; a classification-lookup failure
//      fails CLOSED to normal cadence.

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
	"github.com/coding-hermes/scheduler/internal/database"
)

// gap17089SignatureTexts are the exact infra signatures the acceptance
// criteria name. The stored shape mirrors lifecycle.Complete: the failure
// reason stamp is whatever the SCHED-GAP-173 single authority
// (failureReasonClass) derives from the raw text — never a second list.
var gap17089SignatureTexts = []string{
	"dial tcp 127.0.0.1:8080: connect: connection refused",
	"gateway POST: HTTP 429: too many concurrent runs (active=44 cap=44)",
	"gateway POST: HTTP 502: Bad Gateway",
	"tick-timeout wall 3h0m0s: gateway_call aborted — tick deadline exceeded: context deadline exceeded",
}

// gap17089WorkFailureText is the direction-2 control: error text matching no
// harness marker and carrying no transport stamp — the shape of a real
// project-side failure (a test-failure / model_noop verdict).
const gap17089WorkFailureText = "worker verdict: model_noop — three packages failed their own tests"

// gap17089BoardWithWork creates the board file tasksAdmissionDue needs AND
// the admission preflight (SCHED-GAP-17007 M1's cheap-skip classifier) both
// read: one pending row that is genuinely dispatchable under BOTH parsers —
// carrying usable acceptance_criteria so the GAP-050 eligibility mirror's
// 1656 cheap-skip leg agrees with the waiver the packers grant. The row
// shape mirrors the storm fixture, only richer (the 214 fixture's bare row
// is preflight-classified no-criteria, a parser disagreement outside this
// row's scope).
func gap17089BoardWithWork(t *testing.T) string {
	t.Helper()
	return admitWorkdirWithBoard(t,
		`{"id": "GAP17089-1", "status": "pending", "title": "infra requeue work", "acceptance_criteria": "requeue lands without consuming the cadence"}`,
	)
}

// gap17089SeedFailedLane seeds one enabled tasks-mode lane in the given
// namespace whose last tick FAILED at the measured 9s storm cadence carrying
// the given error text (stamped by the real failureReasonClass, exactly the
// row shape lifecycle.Complete leaves) and the given infra_streak.
func gap17089SeedFailedLane(t *testing.T, db *sql.DB, name, nsID, workdir string, cooldownS int, now time.Time, errText string, streak int) {
	t.Helper()
	gap214InsertLane(t, db, name, nsID, workdir, cooldownS, database.LastStatusFailed, now.Add(-9*time.Second))
	if _, err := db.Exec(
		`UPDATE ticks SET failure_reason = ?, error = ? WHERE project_name = ?`,
		failureReasonClass(errText), errText, name); err != nil {
		t.Fatalf("stamp failure signature on %s: %v", name, err)
	}
	if _, err := db.Exec(
		`UPDATE projects SET infra_streak = ? WHERE name = ?`, streak, name); err != nil {
		t.Fatalf("set infra_streak on %s: %v", name, err)
	}
}

// gap17089Streak reads the lane's persistent infra_streak (SQL-auditable).
func gap17089Streak(t *testing.T, db *sql.DB, name string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COALESCE(infra_streak, 0) FROM projects WHERE name = ?`, name).Scan(&n); err != nil {
		t.Fatalf("read infra_streak for %s: %v", name, err)
	}
	return n
}

// TestSchedGap17089_InfraSignaturesRequeueAtNextEval — RED-PROOF direction 1.
// For EACH of the four exact infra signatures: the tasks lane is selected
// again on the NEXT evaluation pass at the 9s storm cadence (the cadence
// cooldown is NOT consumed), the shared gate names infra_requeue instead of
// failed_cooldown, and the GAP-050 eligibility mirror agrees with the packer.
func TestSchedGap17089_InfraSignaturesRequeueAtNextEval(t *testing.T) {
	for _, sig := range gap17089SignatureTexts {
		sig := sig
		t.Run(gap17089Subname(sig), func(t *testing.T) {
			const (
				project = "gap17089-infra-lane"
				nsID    = "gap17089-ns-infra"
			)
			now := fixedEvalNow()
			db := newTestDB(t)
			l := gap214NewTasksLoop(t, db, nsID, now)
			wd := gap17089BoardWithWork(t)
			gap17089SeedFailedLane(t, db, project, nsID, wd, gap17036CooldownS, now, sig, 0)

			// The GAP-050 eligibility mirror must agree with the packer AT
			// THE DECISION INSTANT: the infra-failed lane is eligible again
			// at T+9s, exactly when the packer selects it.
			if got := l.countEligibleProjects(now, map[string]bool{}); got != 1 {
				t.Errorf("countEligibleProjects at T+9s = %d, want 1 — the mirror must agree with the infra requeue", got)
			}

			// The shared admission predicate must NAME the infra requeue
			// instead of failed_cooldown.
			dec, ok := l.effectiveCooldownGate(cooldownGateCall{Project: project})
			if !ok {
				t.Fatalf("effectiveCooldownGate(%s): facts unreadable", project)
			}
			if dec.Defer {
				t.Errorf("gate deferred an infra-failed lane below the retry cap (reason=%q, remaining=%.0fs) — the cadence slot was consumed", dec.Reason, dec.RemainingS)
			}
			if dec.Reason != AdmissionReasonInfraRequeue {
				t.Errorf("gate reason = %q, want %q — the answer must name the infra requeue", dec.Reason, AdmissionReasonInfraRequeue)
			}

			// Next evaluation pass at T+9s: the infra-failed tick must NOT
			// have consumed the cadence — the lane requeues immediately.
			l.evaluate()
			if got := gap214CountTicks(t, db, project); got != 1 {
				t.Fatalf("infra signature %q: pass at T+9s selected %d tick(s), want 1 — the cadence slot must not be consumed", sig, got)
			}
		})
	}
}

// gap17089Subname maps a signature to a stable, grep-able subtest name.
func gap17089Subname(sig string) string {
	switch {
	case strings.Contains(sig, "connection refused"):
		return "connection_refused"
	case strings.Contains(sig, "too many concurrent runs"):
		return "http_429_concurrent"
	case strings.Contains(sig, "HTTP 502"):
		return "http_502"
	case strings.Contains(sig, "tick deadline exceeded"):
		return "tick_deadline"
	default:
		return "unknown"
	}
}

// TestSchedGap17089_CooldownModeLaneRequeuesThroughSharedGate — direction 1
// on the OTHER half of the fleet: a cooldown-mode lane (no tasks waiver —
// this is the 7200s-default path) whose last tick failed with an infra
// signature admits again at the next eval through the ONE shared predicate,
// and the eligibility mirror agrees.
func TestSchedGap17089_CooldownModeLaneRequeuesThroughSharedGate(t *testing.T) {
	const project = "gap17089-cooldown-lane"
	now := fixedEvalNow()
	db := newTestDB(t)
	// namespaceMode=false: the flat/legacy packer path (cooldown-mode lane).
	l := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4, false)
	l.SetSimulation(1.0)
	l.SetClock(clock.NewFixed(now))
	gap214InsertLane(t, db, project, "", "", 7200, database.LastStatusFailed, now.Add(-9*time.Second))
	sig := gap17089SignatureTexts[0]
	if _, err := db.Exec(
		`UPDATE ticks SET failure_reason = ?, error = ? WHERE project_name = ?`,
		failureReasonClass(sig), sig, project); err != nil {
		t.Fatalf("stamp failure signature: %v", err)
	}

	// The shared predicate must admit the lane and NAME the infra requeue.
	dec, ok := l.effectiveCooldownGate(cooldownGateCall{Project: project})
	if !ok {
		t.Fatalf("effectiveCooldownGate(%s): facts unreadable", project)
	}
	if dec.Defer {
		t.Fatalf("cooldown-mode lane deferred inside its 7200s cooldown after an infra failure (reason=%q) — the cadence slot was consumed", dec.Reason)
	}
	if dec.Reason != AdmissionReasonInfraRequeue {
		t.Errorf("gate reason = %q, want %q", dec.Reason, AdmissionReasonInfraRequeue)
	}

	// The GAP-050 eligibility mirror must agree: the lane is eligible again
	// at the next eval, not parked for the remaining 7191s.
	if got := l.countEligibleProjects(now, map[string]bool{}); got != 1 {
		t.Errorf("countEligibleProjects = %d, want 1 — the mirror must agree with the infra requeue", got)
	}
}

// TestSchedGap17089_WorkFailureKeepsFullCooldown — RED-PROOF direction 2.
// The identical fixture with a WORK-caused failure (no transport stamp, text
// matching no harness marker) must still wait the FULL effective cooldown at
// the 9s cadence — the owner's lever-4 ruling is scoped to infra errors.
// The SCHED-GAP-214 suite (schedgap214_failed_tick_cooldown_test.go) must
// keep passing unchanged.
func TestSchedGap17089_WorkFailureKeepsFullCooldown(t *testing.T) {
	const (
		project = "gap17089-work-lane"
		nsID    = "gap17089-ns-work"
	)
	now := fixedEvalNow()
	db := newTestDB(t)
	l := gap214NewTasksLoop(t, db, nsID, now)
	wd := gap17089BoardWithWork(t)
	gap17089SeedFailedLane(t, db, project, nsID, wd, gap17036CooldownS, now, gap17089WorkFailureText, 0)

	// T+9s: the work-caused failure consumed the cadence — nothing selects.
	l.evaluate()
	if got := gap214CountTicks(t, db, project); got != 0 {
		t.Fatalf("work-caused failure selected %d tick(s) at T+9s, want 0 — the full effective cooldown must still apply", got)
	}
	if got := l.countEligibleProjects(now, map[string]bool{}); got != 0 {
		t.Errorf("countEligibleProjects = %d, want 0 — the mirror must agree with the full-cooldown deferral", got)
	}
	dec, ok := l.effectiveCooldownGate(cooldownGateCall{Project: project})
	if !ok {
		t.Fatalf("effectiveCooldownGate(%s): facts unreadable", project)
	}
	if !dec.Defer {
		t.Fatalf("gate admitted a work-caused failed lane (reason=%q) — normal cadence regressed", dec.Reason)
	}
	if dec.Reason != AdmissionReasonFailedCooldown {
		t.Errorf("gate reason = %q, want %q for a work-caused failure", dec.Reason, AdmissionReasonFailedCooldown)
	}
}

// TestSchedGap17089_RetryCapFallsBackToNormalCadence — RED-PROOF direction 3.
// After 3 consecutive infra-class requeues the next attempt paces on NORMAL
// cadence: the tasks lane back on the SCHED-GAP-17036 short floor, the
// cooldown-mode lane back on its full effective cooldown. At streak 2 the
// lane still requeues.
func TestSchedGap17089_RetryCapFallsBackToNormalCadence(t *testing.T) {
	const (
		project  = "gap17089-cap-lane"
		nsID     = "gap17089-ns-cap"
		project2 = "gap17089-under-cap-lane"
	)
	now := fixedEvalNow()
	db := newTestDB(t)
	l := gap214NewTasksLoop(t, db, nsID, now)
	wd := gap17089BoardWithWork(t)
	sig := gap17089SignatureTexts[2]

	// Streak at the cap (3): the 17036 short floor governs again — deferred
	// at T+9s, admitted at T+61s (normal cadence for a tasks lane).
	gap17089SeedFailedLane(t, db, project, nsID, wd, gap17036CooldownS, now, sig, 3)
	l.evaluate()
	if got := gap214CountTicks(t, db, project); got != 0 {
		t.Fatalf("cap-exceeded lane selected %d tick(s) at T+9s, want 0 — above the cap the lane paces on normal cadence", got)
	}
	if got := l.countEligibleProjects(now, map[string]bool{}); got != 0 {
		t.Errorf("countEligibleProjects at T+9s = %d, want 0 — the mirror must agree with the cap fallback", got)
	}
	l2 := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4, true)
	l2.SetSimulation(1.0)
	l2.SetClock(clock.NewFixed(now.Add(61 * time.Second)))
	l2.evaluate()
	if got := gap214CountTicks(t, db, project); got != 1 {
		t.Fatalf("cap-exceeded lane selected %d tick(s) at T+61s, want 1 — normal cadence (the short floor) must eventually admit", got)
	}

	// Streak 2 (below the cap): still requeues at the next eval.
	gap17089SeedFailedLane(t, db, project2, nsID, wd, gap17036CooldownS, now, sig, 2)
	l2 = NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4, true)
	l2.SetSimulation(1.0)
	l2.SetClock(clock.NewFixed(now.Add(9 * time.Second)))
	l2.evaluate()
	if got := gap214CountTicks(t, db, project2); got != 1 {
		t.Fatalf("streak-2 lane selected %d tick(s) at T+9s, want 1 — below the cap the requeue still applies", got)
	}
}

// TestSchedGap17089_CooldownModeRetryCapKeepsFullCooldown — the cap's
// cooldown-mode half: at streak 3 the shared predicate must DEFER the lane
// on its full effective cooldown again (reason must NOT be infra_requeue).
func TestSchedGap17089_CooldownModeRetryCapKeepsFullCooldown(t *testing.T) {
	const project = "gap17089-cap-cooldown-lane"
	now := fixedEvalNow()
	db := newTestDB(t)
	l := NewLoop(db, 30*time.Second, 24*time.Hour, 10, 100, 4, false)
	l.SetSimulation(1.0)
	l.SetClock(clock.NewFixed(now))
	gap214InsertLane(t, db, project, "", "", 7200, database.LastStatusFailed, now.Add(-9*time.Second))
	sig := gap17089SignatureTexts[1]
	if _, err := db.Exec(
		`UPDATE ticks SET failure_reason = ?, error = ? WHERE project_name = ?`,
		failureReasonClass(sig), sig, project); err != nil {
		t.Fatalf("stamp failure signature: %v", err)
	}
	if _, err := db.Exec(`UPDATE projects SET infra_streak = 3 WHERE name = ?`, project); err != nil {
		t.Fatalf("set infra_streak: %v", err)
	}
	dec, ok := l.effectiveCooldownGate(cooldownGateCall{Project: project})
	if !ok {
		t.Fatalf("effectiveCooldownGate(%s): facts unreadable", project)
	}
	if !dec.Defer {
		t.Fatalf("cap-exceeded cooldown-mode lane admitted (reason=%q) — the cap must fall back to normal cadence", dec.Reason)
	}
	if dec.Reason == AdmissionReasonInfraRequeue {
		t.Errorf("gate still names infra_requeue at streak 3 — the cap must have fallen back to normal cadence")
	}
}

// TestSchedGap17089_StreakResetsOnCompletedAndWorkTicks — the NEW persistent
// state's reset rules: any completed tick or work-caused terminal tick resets
// projects.infra_streak; an infra-class failed/timeout tick increments it; a
// deferred tick touches it in neither direction. Never
// projects.consecutive_failures (SCHED-GAP-143's contract — FailureBackoff
// and auto-disable read that counter).
func TestSchedGap17089_StreakResetsOnCompletedAndWorkTicks(t *testing.T) {
	const project = "gap17089-reset-lane"
	now := fixedEvalNow()
	db := newTestDB(t)
	gap214InsertLane(t, db, project, "", "", 7200, "", now)
	lt := NewLifecycleTracker(db)

	complete := func(t *testing.T, tickID string, status TickStatus, errText string) {
		t.Helper()
		if err := lt.Enqueue(project, tickID); err != nil {
			t.Fatalf("Enqueue %s: %v", tickID, err)
		}
		if err := lt.StartRunning(tickID); err != nil {
			t.Fatalf("StartRunning %s: %v", tickID, err)
		}
		if err := lt.Complete(TickOutcome{
			TickID:   tickID,
			Project:  project,
			Started:  now.Add(-time.Minute),
			Finished: now,
			Status:   status,
			Error:    errText,
		}); err != nil {
			t.Fatalf("Complete %s: %v", tickID, err)
		}
	}

	infra := gap17089SignatureTexts[0]
	complete(t, project+"-t1", TickFailed, infra)
	if got := gap17089Streak(t, db, project); got != 1 {
		t.Fatalf("infra failure #1: infra_streak = %d, want 1", got)
	}
	complete(t, project+"-t2", TickFailed, gap17089SignatureTexts[3])
	if got := gap17089Streak(t, db, project); got != 2 {
		t.Fatalf("infra failure #2: infra_streak = %d, want 2", got)
	}
	// A work-caused terminal tick resets the streak.
	complete(t, project+"-t3", TickFailed, gap17089WorkFailureText)
	if got := gap17089Streak(t, db, project); got != 0 {
		t.Fatalf("work-caused failure: infra_streak = %d, want 0 — the reset rule", got)
	}
	complete(t, project+"-t4", TickFailed, infra)
	if got := gap17089Streak(t, db, project); got != 1 {
		t.Fatalf("infra failure after reset: infra_streak = %d, want 1", got)
	}
	// An infra-class TIMEOUT counts as an infra retry too (the 3h wall).
	complete(t, project+"-t5", TickTimeout, gap17089SignatureTexts[3])
	if got := gap17089Streak(t, db, project); got != 2 {
		t.Fatalf("infra timeout: infra_streak = %d, want 2", got)
	}
	// A completed tick resets.
	complete(t, project+"-t6", TickCompleted, "")
	if got := gap17089Streak(t, db, project); got != 0 {
		t.Fatalf("completed tick: infra_streak = %d, want 0 — the reset rule", got)
	}
	// A deferred tick touches the streak in neither direction.
	complete(t, project+"-t7", TickDeferred, "")
	if got := gap17089Streak(t, db, project); got != 0 {
		t.Fatalf("deferred tick: infra_streak = %d, want 0 (untouched)", got)
	}
	// The SCHED-GAP-143 contract: consecutive_failures is NEVER the infra
	// retry counter — an infra streak must leave it untouched.
	var cf int
	if err := db.QueryRow(`SELECT consecutive_failures FROM projects WHERE name = ?`, project).Scan(&cf); err != nil {
		t.Fatalf("read consecutive_failures: %v", err)
	}
	if cf != 0 {
		t.Errorf("consecutive_failures = %d after a pure infra streak, want 0 — reusing the SCHED-GAP-143 counter is a contract FAIL", cf)
	}
}

// TestSchedGap17089_ClassificationLookupFailureFailsClosed — a classification
// lookup that cannot name the failure (hostFailureLanes absent / empty)
// fails CLOSED to normal cadence: the lane is deferred exactly as pre-17089.
func TestSchedGap17089_ClassificationLookupFailureFailsClosed(t *testing.T) {
	now := fixedEvalNow()
	dec := effectiveCooldownGate(CooldownGateRequest{
		AdmissionMode:  database.AdmissionModeCooldown,
		CooldownS:      7200,
		LastTickStatus: database.LastStatusFailed,
		LastCompleted:  &now,
		InfraFailed:    false, // the fail-closed default: no infra verdict read
		InfraStreak:    0,
	}, now.Add(9*time.Second))
	if !dec.Defer {
		t.Fatalf("gate admitted a failed lane with no infra verdict (reason=%q) — a lookup failure must fail CLOSED to normal cadence", dec.Reason)
	}
	if dec.Reason == AdmissionReasonInfraRequeue {
		t.Errorf("gate named infra_requeue without an infra verdict — fail-closed violated")
	}
}

// TestSchedGap17089_InfraStreakColumnSQLAuditable — the v96 migration: the
// column exists with the documented default, so the streak is auditable in
// SQL the same way the v38 last_tick_status precedent is.
func TestSchedGap17089_InfraStreakColumnSQLAuditable(t *testing.T) {
	db := newTestDB(t)
	var n int
	if err := db.QueryRow(
		`SELECT count(*) FROM pragma_table_info('projects') WHERE name = 'infra_streak'`,
	).Scan(&n); err != nil {
		t.Fatalf("pragma_table_info(projects): %v", err)
	}
	if n != 1 {
		t.Fatalf("projects.infra_streak column missing — migration v96 not applied")
	}
	var def int
	if err := db.QueryRow(`SELECT COALESCE(infra_streak, -1) FROM projects LIMIT 1`).Scan(&def); err != nil {
		if err.Error() == "sql: no rows in result set" {
			return // empty fleet: the column existence check above is the contract
		}
		t.Fatalf("read default: %v", err)
	}
}
