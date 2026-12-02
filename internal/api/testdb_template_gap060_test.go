package api

// GAP-060 (load hygiene): session-scoped schema template for the internal
// (package api) test helpers. Mirrors internal/database's newTestDB and the
// external package's gap060_schema_test.go helper.
//
// INT-CI-4201: the api package's -race run exceeded its 300s CI timeout on a
// loaded box. The goroutine dump showed the test binary inside
// database.applyMigrationTx for a single fresh database — every one of the
// package's fresh-DB fixtures replayed the whole 98-step migration ladder,
// each step its own fsyncing transaction, on the single serialized
// connection. That is ~2s per fixture unloaded and far more under load, so
// with dozens of fixtures the package could not finish inside the timeout.
//
// The template is built ONCE per test binary and each test receives a
// byte-level COPY in its own t.TempDir(), so tests stay fully isolated while
// the package pays one migration chain per binary instead of one per test.
// Tests that specifically exercise InitDB or the migration ladder itself
// (internal/database, gap060_schema_test.go's template builder) call InitDB
// directly and keep their full coverage.

import (
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/coding-hermes/scheduler/internal/database"
)

var (
	apiSchemaOnce sync.Once
	apiSchemaDir  string
	apiSchemaErr  error
)

// apiSchemaTemplate builds the one-per-process migrated schema template that
// newTestDB copies. Failure is sticky: every test fails with the same error
// rather than silently sharing a live database.
func apiSchemaTemplate() (string, error) {
	apiSchemaOnce.Do(func() {
		apiSchemaDir, apiSchemaErr = os.MkdirTemp("", "api-schema-*")
		if apiSchemaErr != nil {
			return
		}
		db, err := database.InitDB(filepath.Join(apiSchemaDir, "schema.db"))
		if err != nil {
			apiSchemaErr = err
			return
		}
		apiSchemaErr = db.Close()
	})
	return filepath.Join(apiSchemaDir, "schema.db"), apiSchemaErr
}

// copySQLiteFile byte-copies a closed WAL-mode SQLite database (db plus any
// -wal/-shm sidecars) so the copy opens as the same fully migrated schema.
func copySQLiteFile(t *testing.T, src, dst string) {
	t.Helper()
	for _, sfx := range []string{"", "-wal", "-shm"} {
		in, err := os.Open(src + sfx)
		if err != nil {
			if os.IsNotExist(err) && sfx != "" {
				continue
			}
			t.Fatalf("copy schema %s%s: %v", src, sfx, err)
		}
		out, err := os.Create(dst + sfx)
		if err != nil {
			in.Close()
			t.Fatalf("create copy %s%s: %v", dst, sfx, err)
		}
		_, err = out.ReadFrom(in)
		in.Close()
		out.Close()
		if err != nil {
			t.Fatalf("copy %s%s -> %s%s: %v", src, sfx, dst, sfx, err)
		}
	}
}

// newTestDB returns a ready SQLite database and fails the test if setup
// errors: a byte-copy of the migrated schema template in the test's own
// t.TempDir(). It mirrors database.InitDB's single-connection model and
// per-CONNECTION pragma set; a byte-copy alone would silently drop the
// connection-scoped pragmas (foreign_keys, busy_timeout).
func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	return newTestDBAt(t, filepath.Join(t.TempDir(), "test.db"))
}

// newTestDBAt is newTestDB with an explicit destination path, for fixtures
// that re-open the same file through a second handle (the read-pool tests).
func newTestDBAt(t *testing.T, dst string) *sql.DB {
	t.Helper()
	tmpl, err := apiSchemaTemplate()
	if err != nil {
		t.Fatalf("build schema template: %v", err)
	}
	copySQLiteFile(t, tmpl, dst)
	db, err := sql.Open("sqlite", dst)
	if err != nil {
		t.Fatalf("open copied test db: %v", err)
	}
	// Match database.InitDB's single-connection concurrency model.
	db.SetMaxOpenConns(1)
	// QA-CHS-182: synchronous=OFF is the test-only fsync bypass. NORMAL
	// still fsyncs on every WAL autocheckpoint (wal_autocheckpoint=200),
	// and under host load each checkpoint sync measured ~150ms — that alone
	// pushed the package past its CI budget. OFF is correctness-neutral for
	// a running process (atomicity and writer serialization are unchanged;
	// only power-loss durability is given up, which no unit test can
	// observe). Production connections keep InitDB's synchronous=NORMAL —
	// schema.go is untouched.
	for _, p := range []string{
		"PRAGMA foreign_keys=ON",
		"PRAGMA busy_timeout=5000",
		"PRAGMA synchronous=OFF",
		"PRAGMA wal_autocheckpoint=200",
	} {
		if _, err := db.Exec(p); err != nil {
			db.Close()
			t.Fatalf("pragma %q on copied test db: %v", p, err)
		}
	}
	// Template-drift guard: a copy that is not actually migrated would fail
	// every test with a confusing "no such table" instead of here.
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM migrations`).Scan(&n); err != nil {
		db.Close()
		t.Fatalf("copied test db has no migrations table: %v", err)
	}
	if n == 0 {
		db.Close()
		t.Fatal("copied test db holds zero applied migrations")
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
