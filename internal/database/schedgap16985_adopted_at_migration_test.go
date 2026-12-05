package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestSCHEDGAP16985AdoptedAtMigration proves the v100 column is real, on the
// ladder, and honest for legacy rows: a tick written before v100 reads
// adopted_at = ” (never adopted) after the migration, and new rows can carry
// the RFC3339 adoption stamp the scheduler's restart handoff writes. The
// pre-v100 premise is derived from the real ladder with v100 excluded, so the
// test fails loudly if the migration ever becomes vacuous.
func TestSCHEDGAP16985AdoptedAtMigration(t *testing.T) {
	if latestMigration < 100 {
		t.Fatalf("latestMigration = %d, want >= 100 (SCHED-GAP-16985 ticks.adopted_at)", latestMigration)
	}
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v99.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	applyTestDurabilityOff(t, db)

	pre100 := make([]migration, 0, len(migrations))
	for _, m := range migrations {
		if m.version >= 100 {
			break
		}
		pre100 = append(pre100, m)
	}
	if err := applyMigrations(ctx, db, pre100); err != nil {
		t.Fatalf("build pre-v100 schema: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`SELECT adopted_at FROM ticks LIMIT 1`); err == nil {
		t.Fatal("premise: pre-v100 schema already has ticks.adopted_at")
	}

	// A legacy running row written before the column exists.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO projects(name, repo_url, workdir, created_at, updated_at)
		 VALUES ('p-legacy', 'url', '/tmp', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert legacy project: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO ticks (id, project_name, status, spawned_at, created_at, pid)
		 VALUES ('t-legacy', 'p-legacy', 'running', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 0)`); err != nil {
		t.Fatalf("insert legacy tick: %v", err)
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

	// The legacy row reads the honest-empty default: never adopted.
	var adoptedAt string
	if err := db.QueryRowContext(ctx,
		`SELECT adopted_at FROM ticks WHERE id = 't-legacy'`).Scan(&adoptedAt); err != nil {
		t.Fatalf("read legacy adopted_at: %v", err)
	}
	if adoptedAt != "" {
		t.Fatalf("legacy row adopted_at = %q, want '' (never adopted)", adoptedAt)
	}

	// The column is NOT NULL with the empty-string default, and accepts the
	// adoption stamp the handoff writes.
	var notnull int
	var dflt string
	if err := db.QueryRowContext(ctx,
		`SELECT "notnull", COALESCE(dflt_value, '') FROM pragma_table_info('ticks') WHERE name = 'adopted_at'`).
		Scan(&notnull, &dflt); err != nil {
		t.Fatalf("read adopted_at column metadata: %v", err)
	}
	if notnull != 1 {
		t.Errorf("adopted_at notnull = %d, want 1", notnull)
	}
	if dflt != "''" {
		t.Errorf("adopted_at default = %q, want ''", dflt)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE ticks SET adopted_at = '2026-12-05T00:00:00Z' WHERE id = 't-legacy'`); err != nil {
		t.Fatalf("stamp adopted_at: %v", err)
	}
}
