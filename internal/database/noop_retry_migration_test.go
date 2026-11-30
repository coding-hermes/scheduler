package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestSCHEDGAP17092NoopRetriesMigration proves the v98 ledger is real, on
// the ladder, and answers the audit/cap queries the noop-retry lever runs:
// a COUNT per from_tick_id (the cap), a lookup by retry_tick_id (the
// never-chained guard) and the project/created index (the SQL-audit view).
// The pre-v98 premise is derived from the real ladder with v98 excluded, so
// the test fails loudly if the migration ever becomes vacuous.
func TestSCHEDGAP17092NoopRetriesMigration(t *testing.T) {
	if latestMigration < 98 {
		t.Fatalf("latestMigration = %d, want >= 98 (SCHED-GAP-17092 noop_retries)", latestMigration)
	}
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v97.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	applyTestDurabilityOff(t, db)

	pre98 := make([]migration, 0, len(migrations))
	for _, m := range migrations {
		if m.version >= 98 {
			break
		}
		pre98 = append(pre98, m)
	}
	if err := applyMigrations(ctx, db, pre98); err != nil {
		t.Fatalf("build pre-v98 schema: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`SELECT COUNT(*) FROM noop_retries`); err == nil {
		t.Fatal("premise: pre-v98 schema already has noop_retries")
	}

	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("Migrate to v%d: %v", latestMigration, err)
	}
	version, err := MigrationVersion(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if version != latestMigration {
		t.Fatalf("migration version = %d, want %d", version, latestMigration)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	for i, tick := range []string{"t-a", "t-a", "t-b"} {
		if _, err := db.ExecContext(ctx, `
INSERT INTO noop_retries (project_name, from_tick_id, retry_tick_id, ready_rows, dispatched_row_id, evidence, created_at)
VALUES ('lane', ?, ?||'-nrt1', 2, 'NR-1', 'dry no_changes; ready_rows=2', ?)`,
			tick, tick, now); err != nil {
			t.Fatalf("insert ledger row %d: %v", i, err)
		}
	}

	// The cap query: per from_tick_id.
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM noop_retries WHERE from_tick_id = ?`, "t-a").Scan(&n); err != nil {
		t.Fatalf("cap query: %v", err)
	}
	if n != 2 {
		t.Fatalf("t-a ledger rows = %d, want 2", n)
	}
	// The never-chained guard: lookup by retry_tick_id.
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM noop_retries WHERE retry_tick_id = ?`, "t-b-nrt1").Scan(&n); err != nil {
		t.Fatalf("chain query: %v", err)
	}
	if n != 1 {
		t.Fatalf("retry_tick_id lookup = %d, want 1", n)
	}
	// The SQL-audit view: project + created_at.
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM noop_retries WHERE project_name = ? AND created_at >= ?`,
		"lane", now).Scan(&n); err != nil {
		t.Fatalf("audit query: %v", err)
	}
	if n != 3 {
		t.Fatalf("audit rows = %d, want 3", n)
	}
	for _, index := range []string{"idx_nrt_project_created", "idx_nrt_from_tick", "idx_nrt_retry_tick"} {
		var count int
		if err := db.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?`, index).
			Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Errorf("index %s count = %d, want 1", index, count)
		}
	}
}
