package database

import (
	"context"
	"testing"
)

// SCHED-GAP-17089 acceptance at the STORAGE layer: the v96 column must exist
// with the documented default so the infra-retry streak is SQL-auditable the
// same way the v38 last_tick_status precedent is —
// SELECT name, infra_streak FROM projects WHERE infra_streak >= 3.
//
// The streak is NEW persistent per-lane state; reusing
// projects.consecutive_failures is a contract FAIL (SCHED-GAP-143 —
// FailureBackoff and auto-disable read that counter).
//
// Harness mirrors the v64 telemetry shape: a migrated database (fresh
// InitDB) must carry the column; the default must keep a legacy-shaped row
// honest (streak 0 — never-ticked lanes are not mid-retry).

// TestMigrate_InfraStreakColumn pins migration v96: projects.infra_streak
// exists with the documented column default.
func TestMigrate_InfraStreakColumn(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	var n int
	if err := db.QueryRow(
		`SELECT count(*) FROM pragma_table_info('projects') WHERE name = 'infra_streak'`,
	).Scan(&n); err != nil {
		t.Fatalf("pragma_table_info(projects): %v", err)
	}
	if n != 1 {
		t.Fatalf("projects.infra_streak column = %d matches, want 1 — migration v96 not applied", n)
	}

	// Default on a legacy-shaped insert: a lane that never ticked is not
	// mid-retry — the streak reads 0, never NULL.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO projects (name, repo_url, workdir, created_at, updated_at)
		 VALUES ('gap17089-default', 'https://example.com/x', '/tmp/gap17089-default', '2026-11-30T00:00:00Z', '2026-11-30T00:00:00Z')`); err != nil {
		t.Fatalf("insert legacy-shaped row: %v", err)
	}
	var streak int
	if err := db.QueryRow(
		`SELECT infra_streak FROM projects WHERE name = 'gap17089-default'`,
	).Scan(&streak); err != nil {
		t.Fatalf("read infra_streak default: %v", err)
	}
	if streak != 0 {
		t.Errorf("infra_streak default = %d, want 0", streak)
	}

	// The audit query the operator runs: lanes at/above the retry cap are
	// nameable in SQL directly.
	if _, err := db.ExecContext(ctx,
		`UPDATE projects SET infra_streak = 3 WHERE name = 'gap17089-default'`); err != nil {
		t.Fatalf("write infra_streak: %v", err)
	}
	if err := db.QueryRow(
		`SELECT count(*) FROM projects WHERE infra_streak >= 3`,
	).Scan(&n); err != nil {
		t.Fatalf("audit query: %v", err)
	}
	if n != 1 {
		t.Errorf("audit query found %d lane(s) at/above the cap, want 1", n)
	}
}
