package api

// SCHED-GAP-16982 — the accounting consequence of a relay/bus dispatch
// refusal being harness-class.
//
// The live incident: code-factory-qa was auto-disabled at 91.3% because 82 of
// its ticks failed with the SAME relay refusal and one origin incident. Once
// the refusal is classified as harness-side, the status surface must report
// auto_disable_armed=false with a failure rate below 0.9, the enforcer must
// leave the lane enabled, and the stored tick rows must remain untouched.

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/scheduler"
)

const (
	gap16982DispatchRefusedErr = `bus: dispatch refused (403): GUARD_BLOCKED`
	gap16982Threshold          = 0.5
	gap16982Window             = 100
	gap16982MinTicks           = 5
)

// gap16982SeedIncident recreates the measured window: 82 relay refusals plus
// 8 completions. Pre-fix that reads 82/90 = 0.911 and arms the breaker.
func gap16982SeedIncident(t *testing.T, db *sql.DB) string {
	t.Helper()
	const project = "gap16982-code-factory-qa"
	mustCreateHelperTestProject(t, db, project)

	now := time.Now()
	seq := 0
	for i := 0; i < 82; i++ {
		seq++
		gap173InsertTick(t, db, fmt.Sprintf("%s-refused-%02d", project, seq), project, "failed",
			gap16982DispatchRefusedErr, now.Add(-time.Duration(seq)*time.Second))
	}
	for i := 0; i < 8; i++ {
		seq++
		gap173InsertTick(t, db, fmt.Sprintf("%s-ok-%02d", project, seq), project, "completed",
			"", now.Add(-time.Duration(seq)*time.Second))
	}
	return project
}

// gap16982TickCensus returns the stored row count and the number of rows
// still carrying the exact dispatch-refusal text.
func gap16982TickCensus(t *testing.T, db *sql.DB, project string) (total, refused int) {
	t.Helper()
	if err := db.QueryRow(`SELECT COUNT(*) FROM ticks WHERE project_name = ?`, project).Scan(&total); err != nil {
		t.Fatalf("count ticks: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM ticks WHERE project_name = ? AND error = ?`, project, gap16982DispatchRefusedErr).Scan(&refused); err != nil {
		t.Fatalf("count dispatch-refused ticks: %v", err)
	}
	return total, refused
}

func gap16982Enabled(t *testing.T, db *sql.DB, project string) bool {
	t.Helper()
	var enabled int
	if err := db.QueryRow(`SELECT enabled FROM projects WHERE name = ?`, project).Scan(&enabled); err != nil {
		t.Fatalf("read enabled for %s: %v", project, err)
	}
	return enabled == 1
}

func TestSCHEDGAP16982_DispatchRefusalsDoNotArmAutoDisable(t *testing.T) {
	db := newTestDB(t)
	defer db.Close()

	project := gap16982SeedIncident(t, db)
	beforeTotal, beforeRefused := gap16982TickCensus(t, db, project)

	// The read-only status surface: 82 harness-class rows are excluded, the
	// 8 completions remain, so the window reports 0/8 and cannot be armed.
	rates := computeProjectFailureRates(context.Background(), db, gap16982Window, gap16982Threshold, gap16982MinTicks)
	got, ok := rates[project]
	if !ok {
		t.Fatalf("computeProjectFailureRates did not report %s — a harness-blocked lane must stay visible", project)
	}
	if got.Failed != 0 || got.Total != 8 {
		t.Errorf("failure counts = %d/%d, want 0/8 — the 82 relay refusals must be excluded", got.Failed, got.Total)
	}
	if got.FailureRate >= 0.9 {
		t.Errorf("failure_rate = %.4f, want below 0.9 — 82 relay refusals must not read as lane failure", got.FailureRate)
	}
	if got.FailureRate != 0 {
		t.Errorf("failure_rate = %.4f, want 0 over the 8 completions", got.FailureRate)
	}
	if got.AutoDisableArmed {
		t.Errorf("auto_disable_armed = true, want false — the breaker must not arm on relay refusals")
	}

	// The enforcer sees the same shared classifier: the lane stays enabled.
	esc := scheduler.NewAlertEscalatorWithPolicy(db, scheduler.NewEventLogger(db), gap16982Threshold, gap16982Window, gap16982MinTicks)
	if err := esc.CheckFailureRateAutoDisable(context.Background()); err != nil {
		t.Fatalf("CheckFailureRateAutoDisable: %v", err)
	}
	if !gap16982Enabled(t, db, project) {
		t.Errorf("%s was auto-disabled — relay dispatch refusals were charged to the lane", project)
	}

	// The classifier excludes rows from accounting; it must never rewrite
	// the evidence. The stored tick rows are byte-for-byte the incident.
	afterTotal, afterRefused := gap16982TickCensus(t, db, project)
	if afterTotal != beforeTotal || afterRefused != beforeRefused {
		t.Errorf("stored tick rows changed: total %d→%d, refused %d→%d — classification must be read-only",
			beforeTotal, afterTotal, beforeRefused, afterRefused)
	}
	if afterTotal != 90 || afterRefused != 82 {
		t.Errorf("fixture census = %d rows / %d refusals, want 90 / 82", afterTotal, afterRefused)
	}
}
