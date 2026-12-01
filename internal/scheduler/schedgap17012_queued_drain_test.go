package scheduler

import (
	"database/sql"
	"strings"
	"testing"
	"time"
)

// Regression tests for SCHED-GAP-17012 (defect filed 2026-11-21).
//
// A tick row enqueued with status='queued' that was NEVER dispatched has no
// session and no process. The shutdown drain (abortInFlightTicks) only
// selected status='running', so such rows survived the restart and kept the
// in-flight dedup (`status IN ('queued','running')`) non-zero — the project
// answered "tick in flight" and stayed unadmitted until the age-based reaper
// (SCHED-GAP-145 startup / SCHED-GAP-1754 60s pass, 2x tick timeout) finally
// cleared the row. The fix stamps queued rows terminal in the SAME drain.

// schedgap17012SeedRunningTick inserts a 'running' tick row (the pass the
// drain already handled before this row) so the mixed fixture can prove the
// running arm still gets its own wording.
func schedgap17012SeedRunningTick(t *testing.T, db *sql.DB, tickID, project string, started time.Time) {
	t.Helper()
	ts := started.UTC().Format(time.RFC3339)
	_, err := db.Exec(
		`INSERT INTO ticks (id, project_name, status, spawned_at, created_at, pid)
		 VALUES (?, ?, 'running', ?, ?, 4242)`,
		tickID, project, ts, ts)
	if err != nil {
		t.Fatalf("insert running tick %s: %v", tickID, err)
	}
}

// TestSCHED17012_ShutdownDrainStampsQueuedTickTerminal is the AC1/AC3 arm: a
// queued-never-dispatched row is terminal after the drain, and the in-flight
// admission counter it inflated is back to zero — i.e. the project is
// re-admissible after the restart without a manual DB stamp.
func TestSCHED17012_ShutdownDrainStampsQueuedTickTerminal(t *testing.T) {
	// Deterministic drain reason: approval is read from the environment at
	// decision time, and this test asserts the legacy drain_timeout stamp.
	t.Setenv(EnvOperatorRestartApproved, "")

	db := newTestDB(t)
	now := time.Now()
	mustCreateProjectINFRA012(t, db, "queued-drain-proj")
	seedQueuedTickState(t, db, "queued-never-dispatched", "queued-drain-proj", now.Add(-time.Minute))

	if got := schedgap145InFlightCount(t, db); got != 1 {
		t.Fatalf("pre-drain in-flight ticks = %d, want 1 (fixture premise: the queued row blocks admission)", got)
	}

	loop := schedgap145NewLoop(t, db)
	loop.abortInFlightTicks(false)

	assertSchedgap17012Terminal(t, db, "queued-never-dispatched", "never dispatched")

	if got := schedgap145InFlightCount(t, db); got != 0 {
		t.Errorf("post-drain in-flight ticks = %d, want 0 — a stranded queued row still blocks admission (AC3)", got)
	}
	if got := schedgap145APIQueuedCount(t, db); got != 0 {
		t.Errorf("post-drain API queued metric = %d, want 0", got)
	}
}

// TestSCHED17012_DrainHandlesRunningAndQueuedTogether pins the two arms side by
// side: the running row keeps the timeout wording it always had, the queued row
// carries the never-dispatched wording, and both end terminal.
func TestSCHED17012_DrainHandlesRunningAndQueuedTogether(t *testing.T) {
	t.Setenv(EnvOperatorRestartApproved, "")

	db := newTestDB(t)
	now := time.Now()
	mustCreateProjectINFRA012(t, db, "mixed-drain-proj")
	schedgap17012SeedRunningTick(t, db, "mixed-running", "mixed-drain-proj", now.Add(-5*time.Minute))
	seedQueuedTickState(t, db, "mixed-queued", "mixed-drain-proj", now.Add(-time.Minute))

	loop := schedgap145NewLoop(t, db)
	loop.abortInFlightTicks(false)

	assertSchedgap17012Terminal(t, db, "mixed-running", "in flight")
	assertSchedgap17012Terminal(t, db, "mixed-queued", "never dispatched")

	if got := schedgap145InFlightCount(t, db); got != 0 {
		t.Errorf("post-drain in-flight ticks = %d, want 0", got)
	}
}

// assertSchedgap17012Terminal pins the terminal shape of a row the drain
// aborted: status aborted, completed_at stamped, orphan_reason set (the
// accounting-exclusion stamp), exit_code NULL (nothing ran), and an error text
// carrying the shared orphan marker plus the arm's own wording.
func assertSchedgap17012Terminal(t *testing.T, db *sql.DB, tickID, wantWording string) {
	t.Helper()
	if got := tickStatusOf(t, db, tickID); got != "aborted" {
		t.Fatalf("drained tick %s status = %q, want aborted (terminal)", tickID, got)
	}
	if got := tickCompletedAtOf(t, db, tickID); !got.Valid || got.String == "" {
		t.Errorf("drained tick %s completed_at = %v, want stamped", tickID, got)
	}

	var orphanReason, errText string
	var exitCode sql.NullInt64
	if err := db.QueryRow(
		`SELECT COALESCE(orphan_reason,''), COALESCE(error,''), exit_code FROM ticks WHERE id = ?`,
		tickID).Scan(&orphanReason, &errText, &exitCode); err != nil {
		t.Fatalf("read drained tick %s: %v", tickID, err)
	}
	if orphanReason != OrphanReasonDrainTimeout {
		t.Errorf("drained tick %s orphan_reason = %q, want %q (accounting exclusion stamp)", tickID, orphanReason, OrphanReasonDrainTimeout)
	}
	if !strings.Contains(errText, OrphanAbortMarker) {
		t.Errorf("drained tick %s error = %q, want it to carry the marker %q", tickID, errText, OrphanAbortMarker)
	}
	if !strings.Contains(errText, wantWording) {
		t.Errorf("drained tick %s error = %q, want arm wording %q (running vs never-dispatched must stay distinguishable)", tickID, errText, wantWording)
	}
	if exitCode.Valid {
		t.Errorf("drained tick %s exit_code = %d, want NULL — nothing ran, so 0 would fabricate a clean exit", tickID, exitCode.Int64)
	}
}
