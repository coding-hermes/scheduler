package scheduler

// SCHED-GAP-17088 — the lanehook PRE-hook veto class must be harness-side.
//
// A lane whose PRE hook chain refuses (internal/lanehook/runner.go
// ErrHookFailed, wrapped by slot_pool.go as "hook_failed:<id> — <err>") never
// let the project's code run: the veto fired after the slot was claimed and
// BEFORE any gateway spawn. Counting those rows as project failures made the
// breaker read a healthy-but-hook-gated lane as 100% failing (measured:
// code-factory-qa's newest 100 ticks were all hook vetoes).
//
// The class rides the SAME single-authority classifier every other
// harness-side class uses (failureclass.go HookVetoMarker, consumed by both
// CheckFailureRateAutoDisable and the status surface through
// FailureIsLaneAttributableT). These tests pin:
//
//  1. the veto text is harness-class and the failure_reason column names the
//     hook hop (not gateway_transport);
//  2. the exclusion does NOT swallow genuine lane failures — a session error
//     with no hook marker still counts, and veto noise around real failures
//     still trips the breaker;
//  3. a POST-phase hook failure cannot enter the rate: the outcome was
//     already recorded (lifecycle.Complete) before POST ran, and POST
//     failures live only in hook_runs receipts — the tick row is untouched,
//     so there is nothing for the veto exclusion to exclude.

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/database"
)

// hookVetoStoredErr is the exact stored error text a PRE-hook veto leaves on
// the tick row: slot_pool.go's "hook_failed:<id> — " wrapper around
// lanehook.ErrHookFailed.Error() ("hook <id> failed (exit <code>): <reason>").
const hookVetoStoredErr = `hook_failed:deploy-merge — hook deploy-merge failed (exit 65): refusing: disk floor below reserve`

// hookSessionErr is a genuine lane failure: session error text, no hook
// marker anywhere. The tick ran and the project's work failed.
const hookSessionErr = `session error: model stream ended with malformed tool call: unexpected end of JSON input`

// TestSCHEDGAP17088_PreHookVetoIsHarnessClass pins direction 1 at the
// classifier and at the enforcer: the veto text is harness-class through the
// ONE shared verdict, and a lane whose newest 100 completed ticks are all
// veto rows is NOT auto-disabled.
func TestSCHEDGAP17088_PreHookVetoIsHarnessClass(t *testing.T) {
	// (a) The single-authority classifier claims the veto text...
	if !harnessFailure(hookVetoStoredErr) {
		t.Errorf("harnessFailure(%q) = false, want true — a PRE-hook veto is a harness verdict (the project code never ran)", hookVetoStoredErr)
	}
	// ...through the exported tuple predicate both surfaces consume...
	if FailureIsLaneAttributableT("failed", hookVetoStoredErr, "") {
		t.Error("FailureIsLaneAttributableT(failed, hook veto, '') = true, want false — the veto row must stay out of per-project health accounting")
	}
	// ...and a completed row is attributable no matter what its text says:
	// the veto carve-out is scoped to failed rows, so it can never exclude a
	// recorded outcome.
	if !FailureIsLaneAttributableT("completed", hookVetoStoredErr, "") {
		t.Error("FailureIsLaneAttributableT(completed, veto text, '') = false, want true — the carve-out must never exclude a completed (recorded-outcome) row")
	}
	// (b) The failure_reason column names the HOOK hop, not the gateway.
	if got := failureReasonClass(hookVetoStoredErr); got != FailureReasonHookFailed {
		t.Errorf("failureReasonClass(hook veto) = %q, want %q — the veto fired before any gateway spawn, so the class must not claim the gateway's hop", got, FailureReasonHookFailed)
	}

	// (c) End to end: 100 veto rows in the newest-100 window → the breaker
	// must leave the lane enabled.
	db := setupTestDB(t)
	defer db.Close()
	insertProject(t, db, "hookvetoed", 1800)
	now := time.Now()
	for i := 0; i < 100; i++ {
		insertTickE(t, db, "veto-"+string(rune('A'+i%26))+string(rune('a'+i/26)),
			"hookvetoed", "failed", hookVetoStoredErr, now.Add(-time.Duration(100-i)*time.Second))
	}
	escalator := NewAlertEscalator(db, NewEventLogger(db), autoDisablePolicy{failureRate: 0.9, window: 100, minTicks: 50})
	if err := escalator.CheckFailureRateAutoDisable(context.Background()); err != nil {
		t.Fatalf("CheckFailureRateAutoDisable: %v", err)
	}
	if !projectEnabled(t, db, "hookvetoed") {
		t.Error("expected hookvetoed to stay ENABLED — all 100 failures are pre-hook vetoes (SCHED-GAP-17088)")
	}
	if n := countEventsBySeverity(t, db, "HIGH"); n != 0 {
		t.Errorf("expected no HIGH auto-disable event, got %d", n)
	}
}

// TestSCHEDGAP17088_VetoExclusionSparesRealFailures pins direction 2: the
// exclusion must not swallow genuine lane failures. A window of 90 hook
// vetoes plus 10 session-error failures has an attributable window of exactly
// those 10 — all failed — so the breaker still fires.
func TestSCHEDGAP17088_VetoExclusionSparesRealFailures(t *testing.T) {
	// Classifier level: a session error with no hook marker is lane-attributable.
	if !FailureIsLaneAttributableT("failed", hookSessionErr, "") {
		t.Errorf("FailureIsLaneAttributableT(failed, %q, '') = false, want true — a genuine session error must count against the lane", hookSessionErr)
	}
	if harnessFailure(hookSessionErr) {
		t.Errorf("harnessFailure(%q) = true, want false — the veto marker must not match hook-free session error text", hookSessionErr)
	}

	db := setupTestDB(t)
	defer db.Close()
	insertProject(t, db, "vetoandreal", 1800)
	now := time.Now()
	for i := 0; i < 90; i++ {
		insertTickE(t, db, "vr-veto-"+string(rune('A'+i%26))+string(rune('a'+i/26)),
			"vetoandreal", "failed", hookVetoStoredErr, now.Add(-time.Duration(200-i)*time.Second))
	}
	for i := 0; i < 10; i++ {
		insertTickE(t, db, "vr-real-"+string(rune('A'+i%26))+string(rune('a'+i/26)),
			"vetoandreal", "failed", hookSessionErr, now.Add(-time.Duration(20-i)*time.Second))
	}
	// minTicks 5: the attributable window is exactly the 10 real failures
	// (the 90 veto rows are excluded), so the sample-size guard must not
	// eat the breaker either.
	escalator := NewAlertEscalator(db, NewEventLogger(db), autoDisablePolicy{failureRate: 0.9, window: 100, minTicks: 5})
	if err := escalator.CheckFailureRateAutoDisable(context.Background()); err != nil {
		t.Fatalf("CheckFailureRateAutoDisable: %v", err)
	}
	if projectEnabled(t, db, "vetoandreal") {
		t.Error("expected vetoandreal to be DISABLED — its 10 genuine session-error failures are project-side and must survive the veto exclusion")
	}
}

// TestSCHEDGAP17088_PostHookFailureNeverEntersRate proves the POST-phase
// contract end to end with the real ExecRunner: the tick's outcome was
// already recorded (lifecycle.Complete ran before runPostHooks in
// slot_pool.go), so a failing POST hook leaves ONLY a hook_runs receipt — the
// tick row keeps its recorded status and empty error, and the enforcer's rate
// for the lane sees a healthy completed tick, not a hook failure.
func TestSCHEDGAP17088_PostHookFailureNeverEntersRate(t *testing.T) {
	if testing.Short() {
		t.Skip("runs real hook scripts")
	}
	db := newTestDB(t)
	const lane = "hv-post-qa"
	const tickID = "hv-post-qa-2026-11-28-00-00-00"

	if err := database.CreateProject(context.Background(), db, &database.Project{
		Name: lane, RepoURL: "local:/tmp/repo", Workdir: t.TempDir(), Weight: 1, Priority: 1, CooldownS: 60, DecayRate: 1, Enabled: true,
	}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now()
	for i := 0; i < 10; i++ {
		id := tickID
		if i > 0 {
			id = tickID + string(rune('0'+i))
		}
		ts := now.Add(-time.Duration(20-i) * time.Second).Format(time.RFC3339)
		if _, err := db.Exec(`INSERT INTO ticks (id, project_name, status, completed_at, spawned_at, created_at) VALUES (?, ?, 'completed', ?, ?, ?)`,
			id, lane, ts, ts, ts); err != nil {
			t.Fatalf("insert tick %s: %v", id, err)
		}
	}

	// PRE passes; POST fails (exit 1, on_failure=closed). This mirrors the
	// success path's phase order: the outcome row is already terminal before
	// POST runs.
	pool, proj, reportDir := laneHookFixture(t, db, lane, `exit 0`, `echo "POST_TRIED" >> "$REPORT_DIR/post.marker"; exit 1`)
	t.Setenv("REPORT_DIR", reportDir)
	plan, have := pool.hookPlan(proj)
	if !have {
		t.Fatal("no hook plan for an armed lane")
	}
	if err := pool.runPreHooks(proj, tickID, now, plan); err != nil {
		t.Fatalf("runPreHooks = %v, want nil for a passing PRE", err)
	}
	pool.runPostHooks(proj, tickID, plan)

	rec := hookReceipts(t, db, tickID)
	if len(rec) != 2 {
		t.Fatalf("receipts = %d, want 2 (pre + post): %+v", len(rec), rec)
	}
	if rec[0].Phase != "pre" || rec[0].State != "ok" {
		t.Errorf("first receipt = %+v, want pre/ok", rec[0])
	}
	if rec[1].Phase != "post" || rec[1].State != "failed" {
		t.Fatalf("second receipt = %+v, want post/failed — the POST hook must actually have failed for this test to prove anything", rec[1])
	}
	if _, statErr := os.Stat(filepath.Join(reportDir, "post.marker")); statErr != nil {
		t.Errorf("the POST script did not run: %v", statErr)
	}

	// The recorded outcome is untouched: no hook_failed prefix, no error
	// text, no status rewrite — the veto exclusion has nothing to exclude,
	// by construction.
	var status, errText string
	if err := db.QueryRow(`SELECT status, COALESCE(error,'') FROM ticks WHERE id = ?`, tickID).Scan(&status, &errText); err != nil {
		t.Fatalf("read tick row: %v", err)
	}
	if status != "completed" || errText != "" {
		t.Errorf("tick row after a failed POST hook = status %q error %q, want completed/'' — POST failures are receipts only, never a tick stamp", status, errText)
	}

	// The rate surface agrees: 10 attributable completed ticks, 0 failures —
	// the breaker must leave the lane enabled.
	escalator := NewAlertEscalator(db, NewEventLogger(db), autoDisablePolicy{failureRate: 0.5, window: 100, minTicks: 5})
	if err := escalator.CheckFailureRateAutoDisable(context.Background()); err != nil {
		t.Fatalf("CheckFailureRateAutoDisable: %v", err)
	}
	if !projectEnabled(t, db, lane) {
		t.Error("expected the lane to stay ENABLED — a POST-phase hook failure (outcome already recorded, hooks only logged) cannot enter the rate")
	}
}
