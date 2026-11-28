package database

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// PERF-010: the metricsEscalations block of GET /api/v1/metrics
// (internal/api/server_metrics.go) predicates on severity IN ('CRITICAL',
// 'HIGH') AND julianday(created_at) >= julianday(?). The julianday() on the
// column defeats the created_at tail of every existing events index:
// idx_events_severity seeks the severity equality but evaluates julianday()
// on EVERY CRITICAL/HIGH row (the planner cannot seek its plain-DESC
// created_at tail), and idx_events_component_created leads on a column this
// statement never predicates on. Migration v93 adds the expression index on
// the EXACT expression the predicates use — same pattern as v83:
// created_at stores MIXED RFC3339 formats (UTC "...Z" and local offset
// "...-05:00"), so the julianday() is load-bearing and a plain
// (severity, created_at) index would silently mis-serve the window. These
// tests pin: the schema (idempotent), the pre-v93 → v93 in-place migration
// with no data loss, the flipped plan at production scale, byte-identical
// grouped output before/after, and the index's build cost, size delta and
// write amplification on the same fixture.

const (
	// perf010IndexName — the v93 expression index under test.
	perf010IndexName = "idx_events_severity_created_jd"

	// perf010EventCount — the production-scale fixture shape (the staging
	// fixture the filing lane measured: 1,531,772 events with the
	// production DDL).
	perf010EventCount = 1531772

	// perf010Cutoff is the 7-day-window bound bound to the escalation
	// statement. The fixture generates events over 90 days ending
	// 2026-11-27T23:59:59, so this cutoff selects the last ~10% of rows —
	// the same window selectivity the live endpoint sees.
	perf010Cutoff = "2026-11-21T00:00:00Z"

	// perf010AmplifyRows — the bounded write-amplification arm's batch size
	// (per insert run, with and without the index).
	perf010AmplifyRows = 2000
)

// perf010EscalationsSQL is metricsEscalations' statement, VERBATIM from
// internal/api/server_metrics.go (the literal cutoff replaced with a ?
// placeholder — the handler binds it the same way). Byte-for-byte copy: any
// drift here vs the handler is exactly what must fail loudly.
const perf010EscalationsSQL = `
SELECT date(created_at) AS day, severity, COALESCE(NULLIF(component, ''), 'unknown') AS class, COUNT(*)
FROM events
WHERE severity IN ('CRITICAL', 'HIGH')
  AND julianday(created_at) >= julianday(?)
GROUP BY day, severity, class`

// perf010LaneChurnSQL is the PERF-004 lane_churn enable-per-day count
// (verbatim shape, cutoff as a ? placeholder) — the OTHER hot events call
// site the new index must not poach (pinned at the plan level below; the
// full timing pin lives in the perf004 test family on its own fixture).
const perf010LaneChurnSQL = `SELECT COUNT(*)
FROM events
WHERE component = 'api' AND message LIKE 'project enabled: % (cascade resume of %)'
  AND julianday(created_at) >= julianday(?)`

// perf010ScanEventsRe matches a full scan of the events table in an EXPLAIN
// QUERY PLAN detail line, aliased or not, including the older
// "SCAN TABLE events" shape — any of which means the escalation window
// predicate failed to seek.
var perf010ScanEventsRe = regexp.MustCompile(`SCAN (TABLE )?(events|e)([^a-zA-Z0-9_]|$)`)

// perf010DetailsPayload — production events average ~1.07 KB/row (the
// perf004 measurement; the row width IS the unindexed scan cost, and the
// escalation query still needs component/created_at from the table rows).
// The fixture stamps the same ~1 KB deterministic payload so the A/B arms
// measure the production scan, not a slim synthetic one.
var perf010DetailsPayload = `{"lane":"perf010","source":"fixture","payload":"` + strings.Repeat("p", 960) + `}`

// perf010FixtureOnce / perf010FixturePath — the production-scale fixture is
// built ONCE per test binary (same shape as the perf005/perf004 fixtures:
// the v1-latest ladder plus a 1.5M-row insert is tens of seconds; three
// tests each re-inserting it would triple that for no new information). The
// template is the PRE-upgrade state: fully migrated, then the v93 index
// dropped, then the fixture rows inserted — exactly what a live database
// looks like the moment before the migration would apply.
var (
	perf010FixtureOnce sync.Once
	perf010FixturePath string
	perf010FixtureErr  error
)

func perf010FixtureTemplate() (string, error) {
	perf010FixtureOnce.Do(func() {
		dir, err := os.MkdirTemp("", "perf010-fixture-*")
		if err != nil {
			perf010FixtureErr = err
			return
		}
		perf010FixturePath = filepath.Join(dir, "fixture.db")
		perf010FixtureErr = buildPerf010Fixture(perf010FixturePath)
	})
	return perf010FixturePath, perf010FixtureErr
}

// perf010SeverityFor assigns the fixture severity for row i: a
// HIGH-heavy mix matching the staging fixture's shape (~1/3 HIGH, ~45%
// MEDIUM, ~20% INFO, ~2% LOW, a sliver of CRITICAL).
func perf010SeverityFor(i int) string {
	switch {
	case i%10000 == 0:
		return "CRITICAL"
	case i%3 == 0:
		return "HIGH"
	case i%3 == 1:
		return "MEDIUM"
	case i%50 == 0:
		return "LOW"
	default:
		return "INFO"
	}
}

// buildPerf010Fixture creates a fully migrated database at dbPath, drops the
// v93 expression index (pre-upgrade state), and inserts perf010EventCount
// events in ONE transaction (batched prepared INSERT — no fixture file is
// checked in). created_at spreads over 90 days and alternates RFC3339 UTC
// ("...Z") and local-offset ("...-05:00") to reproduce the mixed-offset
// storage that makes the julianday() predicate load-bearing.
func buildPerf010Fixture(dbPath string) (err error) {
	db, err := InitDB(dbPath)
	if err != nil {
		return fmt.Errorf("InitDB fixture: %w", err)
	}
	defer func() {
		if cerr := db.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close fixture db: %w", cerr)
		}
	}()

	if _, err = db.Exec("DROP INDEX IF EXISTS " + perf010IndexName); err != nil {
		return fmt.Errorf("drop %s: %w", perf010IndexName, err)
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin fixture tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`
INSERT INTO events (severity, component, message, details, created_at)
VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare event insert: %w", err)
	}
	defer stmt.Close()

	base := time.Date(2026, 8, 30, 0, 0, 0, 0, time.UTC)
	minusFive := time.FixedZone("perf010-05", -5*3600)
	for i := 0; i < perf010EventCount; i++ {
		var component string
		if i%100 == 0 {
			component = "api"
		}
		created := base.
			Add(time.Duration(i%90) * 24 * time.Hour).
			Add(time.Duration(i%86400) * time.Second)
		if i%2 == 1 {
			created = created.In(minusFive)
		}
		message := fmt.Sprintf("perf010 event %06d", i)
		if _, err = stmt.Exec(
			perf010SeverityFor(i), component, message, perf010DetailsPayload,
			created.Format(time.RFC3339),
		); err != nil {
			return fmt.Errorf("insert event %d: %w", i, err)
		}
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit fixture tx: %w", err)
	}
	return nil
}

// perf010OpenFixtureCopy copies the shared pre-upgrade template into this
// test's own directory and opens it (copySQLiteShm + the GAP-060 pragma set,
// matching the package's established test-database posture).
func perf010OpenFixtureCopy(t *testing.T) *sql.DB {
	t.Helper()
	tmpl, err := perf010FixtureTemplate()
	if err != nil {
		t.Fatalf("build perf010 fixture template: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "perf010.db")
	copySQLiteShm(t, tmpl, dst)
	db, err := sql.Open("sqlite", dst)
	if err != nil {
		t.Fatalf("open perf010 fixture copy: %v", err)
	}
	db.SetMaxOpenConns(1)
	applyGap060Pragmas(t, db)
	t.Cleanup(func() { db.Close() })
	return db
}

// perf010Plan returns the concatenated EXPLAIN QUERY PLAN detail lines for a
// statement (NULLs bound for every ? placeholder — planning needs no real
// values, but the Go driver refuses unbound placeholders).
func perf010Plan(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	args := make([]interface{}, perf005PlaceholderCount(query))
	for i := range args {
		args[i] = nil
	}
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain %q: %v", query, err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var sel, order, from int
		var detail string
		if err := rows.Scan(&sel, &order, &from, &detail); err != nil {
			t.Fatalf("scan explain row for %q: %v", query, err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("explain rows %q: %v", query, err)
	}
	return strings.Join(lines, "\n")
}

// perf010BestRunMs executes a bound statement `runs` times and returns the
// best wall time in ms (best-of-N damps scheduler noise on a shared host).
func perf010BestRunMs(t *testing.T, db *sql.DB, query, cutoff string, runs int) float64 {
	t.Helper()
	var best float64
	for r := 0; r < runs; r++ {
		start := time.Now()
		rows, err := db.Query(query, cutoff)
		if err != nil {
			t.Fatalf("time %q: %v", query, err)
		}
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("drain %q: %v", query, err)
		}
		rows.Close()
		ms := float64(time.Since(start).Microseconds()) / 1000.0
		if r == 0 || ms < best {
			best = ms
		}
	}
	return best
}

// perf010CaptureRows renders a statement's full result set as one string per
// row (columns joined with "|", NULL as empty) — the byte-level output the
// grouped-output equivalence comparison needs.
func perf010CaptureRows(t *testing.T, db *sql.DB, query, cutoff string) []string {
	t.Helper()
	rows, err := db.Query(query, cutoff)
	if err != nil {
		t.Fatalf("capture %q: %v", query, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("columns %q: %v", query, err)
	}
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]interface{}, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var out []string
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("scan %q: %v", query, err)
		}
		fields := make([]string, len(cols))
		for i, v := range vals {
			if v.Valid {
				fields[i] = v.String
			}
		}
		out = append(out, strings.Join(fields, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows %q: %v", query, err)
	}
	return out
}

// perf010DBBytes returns the database file size in bytes (page_count ×
// page_size — the same number the file reports once the connection quiesces).
func perf010DBBytes(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var pageCount, pageSize int64
	if err := db.QueryRow(`PRAGMA page_count`).Scan(&pageCount); err != nil {
		t.Fatalf("pragma page_count: %v", err)
	}
	if err := db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		t.Fatalf("pragma page_size: %v", err)
	}
	return pageCount * pageSize
}

// TestPerf010_SeverityJdIndexSchemaAndIdempotent pins the v93 schema: the
// expression index exists after a fresh InitDB (and is the EXPRESSION form —
// a future edit flattening it to a plain column index would pass the name
// count but serve none of the julianday() window predicates), the ledger
// records v93 exactly once, and a SECOND full Migrate run adds no duplicates.
func TestPerf010_SeverityJdIndexSchemaAndIdempotent(t *testing.T) {
	db, err := InitDB(filepath.Join(t.TempDir(), "perf010-schema.db"))
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	if got, err := MigrationVersion(ctx, db); err != nil || got != latestMigration {
		t.Fatalf("MigrationVersion = %d (err %v), want latestMigration = %d", got, err, latestMigration)
	}
	var s sql.NullString
	if err := db.QueryRowContext(ctx,
		`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?`, perf010IndexName).Scan(&s); err != nil {
		t.Fatalf("read sqlite_master.sql for %s: %v", perf010IndexName, err)
	}
	if !s.Valid || !strings.Contains(s.String, "julianday(created_at)") {
		t.Errorf("%s sql = %q, want the expression index form containing julianday(created_at)", perf010IndexName, s.String)
	}
	if !s.Valid || !strings.Contains(s.String, "severity,") {
		t.Errorf("%s sql = %q, want the leading severity column", perf010IndexName, s.String)
	}

	// Second ladder run: idempotent, no duplicate index rows.
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("second Migrate run: %v", err)
	}
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, perf010IndexName).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", perf010IndexName, err)
	}
	if n != 1 {
		t.Errorf("sqlite_master rows for %s = %d, want 1 (IF NOT EXISTS must not duplicate)", perf010IndexName, n)
	}
	var v int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM migrations WHERE version = 93`).Scan(&v); err != nil || v != 1 {
		t.Errorf("migrations ledger rows for v93 = %d (err %v), want 1", v, err)
	}
}

// TestPerf010_SeverityJdIndexInPlaceMigrationNoDataLoss proves a populated
// pre-v93 database (migrations applied exactly to v92) migrates IN PLACE to
// v93 with no data loss: the seeded events survive, the grouped escalation
// output is byte-identical across the migration, and the ledger records v93
// exactly once.
func TestPerf010_SeverityJdIndexInPlaceMigrationNoDataLoss(t *testing.T) {
	if latestMigration < 93 {
		t.Fatalf("latestMigration = %d, want >= 93 (PERF-010 escalation index)", latestMigration)
	}
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v92.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	applyTestDurabilityOff(t, db)
	if err := applyMigrations(ctx, db, migrationsUpTo(92)); err != nil {
		t.Fatalf("build pre-v93 schema: %v", err)
	}

	// Seed events spanning severities, components and the window boundary,
	// in MIXED offset formats (UTC "Z" and "-05:00").
	seed := []struct {
		severity, component, createdAt string
	}{
		{"CRITICAL", "scheduler", "2026-11-24T10:00:00Z"},
		{"HIGH", "", "2026-11-24T10:05:00Z"},
		{"HIGH", "api", "2026-11-24T10:10:00-05:00"},
		{"HIGH", "api", "2026-11-25T11:00:00Z"},
		{"MEDIUM", "scheduler", "2026-11-24T10:15:00Z"},
		{"INFO", "", "2026-11-24T10:20:00Z"},
		{"LOW", "", "2026-11-24T10:25:00Z"},
		{"CRITICAL", "", "2026-11-20T23:00:00Z"}, // outside the window
		{"HIGH", "api", "2026-11-25T12:00:00-05:00"},
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO events (severity, component, message, details, created_at)
VALUES (?, ?, ?, '{}', ?)`)
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range seed {
		if _, err := stmt.Exec(s.severity, s.component,
			fmt.Sprintf("perf010 seed %d", i), s.createdAt); err != nil {
			t.Fatalf("seed event %d: %v", i, err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	preRows := perf010CaptureRows(t, db, perf010EscalationsSQL, perf010Cutoff)
	var preCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events`).Scan(&preCount); err != nil {
		t.Fatal(err)
	}
	if preCount != len(seed) {
		t.Fatalf("pre-migration events = %d, want %d", preCount, len(seed))
	}

	// The upgrade arm: one Migrate call lands v93 and only v93.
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
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, perf010IndexName).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("%s rows after in-place migration = %d, want 1", perf010IndexName, n)
	}
	var v93 int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM migrations WHERE version = 93`).Scan(&v93); err != nil || v93 != 1 {
		t.Fatalf("migrations ledger rows for v93 = %d (err %v), want 1", v93, err)
	}

	postRows := perf010CaptureRows(t, db, perf010EscalationsSQL, perf010Cutoff)
	if strings.Join(postRows, "\n") != strings.Join(preRows, "\n") {
		t.Fatalf("grouped escalation output changed across the in-place migration:\nBEFORE:\n%s\nAFTER:\n%s",
			strings.Join(preRows, "\n"), strings.Join(postRows, "\n"))
	}
	var postCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events`).Scan(&postCount); err != nil {
		t.Fatal(err)
	}
	if postCount != preCount {
		t.Fatalf("events count changed across the in-place migration: %d -> %d", preCount, postCount)
	}
	if len(postRows) == 0 {
		t.Fatal("premise: seeded fixture produced no grouped escalation rows")
	}
}

// TestPerf010_EscalationPlanTimingSizeAtProductionScale builds the
// 1,531,772-row fixture (the staging fixture's scale), captures the
// PRE-index plan, timing and grouped output of metricsEscalations, applies
// the v93 upgrade (timed — the index build wall), and asserts the plan now
// seeks via idx_events_severity_created_jd with NO full scan of events, the
// grouped output is byte-identical, and the PERF-004 lane_churn call site
// keeps its own index. Also logs the DB size delta and a bounded
// write-amplification probe (inserts/sec with vs without the index).
func TestPerf010_EscalationPlanTimingSizeAtProductionScale(t *testing.T) {
	if testing.Short() {
		t.Skip("production-scale fixture (1,531,772 events) skipped in -short; run without -short for the plan/timing evidence")
	}
	db := perf010OpenFixtureCopy(t)

	var rowCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&rowCount); err != nil {
		t.Fatalf("count fixture events: %v", err)
	}
	if rowCount < 1500000 {
		t.Fatalf("fixture events = %d, want >= 1500000", rowCount)
	}

	beforePlan := perf010Plan(t, db, perf010EscalationsSQL)
	beforeMs := perf010BestRunMs(t, db, perf010EscalationsSQL, perf010Cutoff, 3)
	beforeRows := perf010CaptureRows(t, db, perf010EscalationsSQL, perf010Cutoff)
	beforeBytes := perf010DBBytes(t, db)
	laneChurnPlanBefore := perf010Plan(t, db, perf010LaneChurnSQL)

	// The upgrade arm: the exact v93 statement, timed (index build wall).
	start := time.Now()
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS " + perf010IndexName +
		" ON events(severity, julianday(created_at))"); err != nil {
		t.Fatalf("create %s: %v", perf010IndexName, err)
	}
	buildWall := time.Since(start)
	afterBytes := perf010DBBytes(t, db)
	t.Logf("v93 index build on %d-row fixture: %v; DB size %d -> %d bytes (+%d)",
		rowCount, buildWall, beforeBytes, afterBytes, afterBytes-beforeBytes)

	afterPlan := perf010Plan(t, db, perf010EscalationsSQL)
	afterMs := perf010BestRunMs(t, db, perf010EscalationsSQL, perf010Cutoff, 3)
	afterRows := perf010CaptureRows(t, db, perf010EscalationsSQL, perf010Cutoff)

	if !strings.Contains(afterPlan, perf010IndexName) {
		t.Errorf("escalations plan after upgrade does not use %s:\nBEFORE:\n%s\nAFTER:\n%s",
			perf010IndexName, beforePlan, afterPlan)
	}
	if perf010ScanEventsRe.MatchString(afterPlan) {
		t.Errorf("escalations plan after upgrade still full-scans events:\n%s", afterPlan)
	}
	if strings.Join(afterRows, "\n") != strings.Join(beforeRows, "\n") {
		t.Errorf("grouped escalation output not byte-identical across the index upgrade (%d -> %d rows)",
			len(beforeRows), len(afterRows))
	}
	t.Logf("escalations %8.1f ms -> %6.1f ms (grouped rows=%d, byte-identical)\n  before: %s\n  after:  %s",
		beforeMs, afterMs, len(afterRows),
		strings.ReplaceAll(beforePlan, "\n", " | "),
		strings.ReplaceAll(afterPlan, "\n", " | "))

	// No-poach arm: the PERF-004 lane_churn count must keep
	// idx_events_component_created and must not switch onto the new index.
	laneChurnPlanAfter := perf010Plan(t, db, perf010LaneChurnSQL)
	if !strings.Contains(laneChurnPlanAfter, "idx_events_component_created") {
		t.Errorf("lane_churn plan lost idx_events_component_created after v93:\nBEFORE:\n%s\nAFTER:\n%s",
			laneChurnPlanBefore, laneChurnPlanAfter)
	}
	if strings.Contains(laneChurnPlanAfter, perf010IndexName) {
		t.Errorf("lane_churn plan switched onto %s:\n%s", perf010IndexName, laneChurnPlanAfter)
	}

	// Bounded write-amplification probe: time a fixed batch of inserts with
	// the index in place, then the same batch after dropping it. Rates are
	// logged, not hard-asserted (the fixture numbers feed the closeout
	// report; the schema pin above is the hard gate).
	insertRate := func(withIndex bool) float64 {
		t.Helper()
		start := time.Now()
		tx, err := db.Begin()
		if err != nil {
			t.Fatalf("begin amplification tx (withIndex=%v): %v", withIndex, err)
		}
		stmt, err := tx.Prepare(`INSERT INTO events (severity, component, message, details, created_at)
VALUES ('INFO', 'perf010-amp', ?, ?, ?)`)
		if err != nil {
			t.Fatalf("prepare amplification insert: %v", err)
		}
		for i := 0; i < perf010AmplifyRows; i++ {
			msg := fmt.Sprintf("perf010 amplification probe %d", i)
			details := fmt.Sprintf(`{"payload":"%s"}`, strings.Repeat("p", 960))
			created := "2026-11-27T12:00:00Z"
			if _, err := stmt.Exec(msg, details, created); err != nil {
				t.Fatalf("amplification insert %d: %v", i, err)
			}
		}
		if err := stmt.Close(); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit amplification tx: %v", err)
		}
		sec := time.Since(start).Seconds()
		return float64(perf010AmplifyRows) / sec
	}
	withIdxRate := insertRate(true)
	if _, err := db.Exec("DROP INDEX " + perf010IndexName); err != nil {
		t.Fatalf("drop %s for amplification arm: %v", perf010IndexName, err)
	}
	withoutIdxRate := insertRate(false)
	t.Logf("write amplification (INFO rows, %d-row batches): %.0f rows/s with index vs %.0f rows/s without (%.2fx)",
		perf010AmplifyRows, withIdxRate, withoutIdxRate, withoutIdxRate/withIdxRate)
}
