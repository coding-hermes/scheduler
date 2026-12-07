package database

// QA-CHS-195 — boot DB integrity probe: unit tests for
// ProbeDBIntegrity / InitDBChecked / logIntegrityResult.
//
// The binary-level regression (boot WARN + db_integrity on /api/v1/health
// with the daemon still serving) lives in cmd/schedulerd
// qa195_boot_db_integrity_test.go; this file pins the probe's classification
// and bounding policy in-process.

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// integrityFixture seeds a healthy scratch DB through the real InitDB path
// (migrations included) and closes it, asserting no -wal sidecar remains —
// a leftover WAL would mask a raw byte edit at the layer this test corrupts.
func integrityFixture(t *testing.T) (path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "fixture.db")
	db, _, err := InitDBChecked(path)
	if err != nil {
		t.Fatalf("InitDBChecked: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO projects (id, name, workdir, weight, priority) VALUES (1, 'probe-seed', '/tmp/probe-seed', 1, 1)`); err != nil {
		// projects.id may not be the real column set; an insert failure on an
		// exotic schema is fine — the migration-created image is what matters.
		t.Logf("seed insert skipped: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seeded db: %v", err)
	}
	if _, statErr := os.Stat(path + "-wal"); statErr == nil {
		t.Fatal("leftover -wal sidecar after Close — a raw page edit would be masked")
	}
	return path
}

// corruptTableLeafPage damages a b-tree leaf page the way a torn write would:
// read the target table's root page and its page_size from the file, CLOSE
// that handle, then overwrite the first 100 bytes of the page with 0xFF.
func corruptTableLeafPage(t *testing.T, path, table string) {
	t.Helper()
	ro, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatalf("open %s read-only: %v", path, err)
	}
	var pageSize, rootPage int64
	if err := ro.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		t.Fatalf("page_size: %v", err)
	}
	if err := ro.QueryRow(
		`SELECT rootpage FROM sqlite_master WHERE type='table' AND name=?`, table,
	).Scan(&rootPage); err != nil {
		t.Fatalf("rootpage of %s: %v", table, err)
	}
	if err := ro.Close(); err != nil {
		t.Fatalf("close ro handle before corrupting: %v", err)
	}
	if pageSize <= 0 || rootPage <= 0 {
		t.Fatalf("bad geometry: page_size=%d rootpage=%d", pageSize, rootPage)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open for corruption: %v", err)
	}
	if _, err := f.WriteAt(make([]byte, 100), (rootPage-1)*pageSize); err != nil {
		t.Fatalf("corrupt page %d of %s: %v", rootPage, table, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close corrupted db: %v", err)
	}
	t.Logf("damaged page %d (page_size=%d) of %s in %s", rootPage, pageSize, table, path)
}

func TestQA195_ProbeDBIntegrity_HealthyDBIsOK(t *testing.T) {
	path := integrityFixture(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	res := ProbeDBIntegrity(context.Background(), db, path, 0)
	if res.Status != IntegrityStatusOK {
		t.Fatalf("status = %q, want ok (detail=%q)", res.Status, res.Detail)
	}
	if res.Detail == "" || res.PageCount <= 0 {
		t.Fatalf("healthy detail=%q pageCount=%d — the detail must name the probe and a real page count", res.Detail, res.PageCount)
	}
	if !res.QuickChecked {
		t.Fatal("healthy probe did not run the quick_check walk")
	}
	// The budget gate must NOT touch a file database inside the default budget.
	if res.BudgetPages != IntegrityProbePageBudgetPages {
		t.Fatalf("zero budget arg selected %d, want the package default %d", res.BudgetPages, IntegrityProbePageBudgetPages)
	}
}

func TestQA195_ProbeDBIntegrity_InMemoryDBIsOK(t *testing.T) {
	db, err := InitDB(":memory:")
	if err != nil {
		t.Fatalf("InitDB(:memory:): %v", err)
	}
	defer db.Close()
	res := ProbeDBIntegrity(context.Background(), db, ":memory:", 0)
	if res.Status != IntegrityStatusOK {
		t.Fatalf(":memory: status = %q, want ok (detail=%q)", res.Status, res.Detail)
	}
}

func TestQA195_ProbeDBIntegrity_CorruptLeafPageFailsWithFindings(t *testing.T) {
	seeded := integrityFixture(t)
	// "scratch copy" per the board row: damage a COPY, never the fixture path,
	// so the healthy control stays intact for the sibling assertions.
	path := seeded + ".copy"
	if err := copyFile(seeded, path); err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
	corruptTableLeafPage(t, path, "projects")

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open corrupted copy: %v", err)
	}
	defer db.Close()
	res := ProbeDBIntegrity(context.Background(), db, path, 0)
	if res.Status != IntegrityStatusFailed {
		t.Fatalf("status = %q, want failed (detail=%q)", res.Status, res.Detail)
	}
	if !res.QuickChecked {
		t.Fatal("corrupt-class probe did not run the quick_check walk")
	}
	if res.Detail == "" || !strings.Contains(res.Detail, "Page") {
		t.Fatalf("detail = %q — a failed probe must name the failing page/tree verbatim", res.Detail)
	}
	// A healthy control on the SAME fixture proves the failure came from the
	// page damage, not from a mis-built fixture.
	healthy, err := sql.Open("sqlite", seeded)
	if err != nil {
		t.Fatalf("open control: %v", err)
	}
	defer healthy.Close()
	if ctl := ProbeDBIntegrity(context.Background(), healthy, seeded, 0); ctl.Status != IntegrityStatusOK {
		t.Fatalf("healthy control reported %q — the fixture itself is damaged (detail=%q)", ctl.Status, ctl.Detail)
	}
}

func TestQA195_InitDBChecked_StillBootCorruptDB(t *testing.T) {
	seeded := integrityFixture(t)
	path := seeded + ".boot"
	if err := copyFile(seeded, path); err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
	corruptTableLeafPage(t, path, "projects")

	var buf bytes.Buffer
	old := log.Writer()
	oldFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)

	db, res, err := InitDBChecked(path)
	log.SetOutput(old)
	log.SetFlags(oldFlags)
	if db != nil {
		defer db.Close()
	}
	if err != nil {
		t.Fatalf("InitDBChecked on corrupt db: %v — a failed probe must preserve availability", err)
	}
	if res.Status != IntegrityStatusFailed {
		t.Fatalf("probe status = %q, want failed (detail=%q)", res.Status, res.Detail)
	}
	// AC 1: a loud WARN naming the db path and the failing page/tree, BEFORE
	// the boot continues.
	out := buf.String()
	if !strings.Contains(out, "WARN") || !strings.Contains(out, "DB-INTEGRITY FAIL") {
		t.Fatalf("boot log missing the loud integrity WARN: %q", out)
	}
	if !strings.Contains(out, path) {
		t.Fatalf("integrity WARN does not name db path %q: %s", path, out)
	}
	if !strings.Contains(out, "Page") {
		t.Fatalf("integrity WARN does not name the failing page: %s", out)
	}
}

func TestQA195_InitDBChecked_HealthyBootSaysOK(t *testing.T) {
	path := integrityFixture(t)
	var buf bytes.Buffer
	old := log.Writer()
	oldFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)

	db, res, err := InitDBChecked(path)
	log.SetOutput(old)
	log.SetFlags(oldFlags)
	if err != nil {
		t.Fatalf("InitDBChecked healthy: %v", err)
	}
	defer db.Close()
	if res.Status != IntegrityStatusOK {
		t.Fatalf("healthy boot status = %q (detail=%q)", res.Status, res.Detail)
	}
	if out := buf.String(); !strings.Contains(out, "DB-INTEGRITY: ok") {
		t.Fatalf("healthy boot should log one ok integrity line, got: %q", out)
	}
}

func TestQA195_ProbeDBIntegrity_OverBudgetIsUnknownNotOk(t *testing.T) {
	path := integrityFixture(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	res := ProbeDBIntegrity(context.Background(), db, path, 1) // 1-page budget
	if res.Status != IntegrityStatusUnknown {
		t.Fatalf("over-budget status = %q, want unknown (never a fake ok)", res.Status)
	}
	if res.QuickChecked {
		t.Fatal("the bounded policy must NOT walk a database above the page budget")
	}
	if !strings.Contains(res.Detail, "budget") || !strings.Contains(res.Detail, "page") {
		t.Fatalf("over-budget detail must NAME the budget decision: %q", res.Detail)
	}
}

func TestQA195_LogIntegrityResult_LineShapes(t *testing.T) {
	cases := []struct {
		name    string
		res     IntegrityResult
		want    string
		notWant string
	}{
		{name: "ok", res: IntegrityResult{Status: IntegrityStatusOK, Detail: "quick_check(64) passed (pages=48, budget=262144)"}, want: "DB-INTEGRITY: ok", notWant: "WARN"},
		{name: "failed", res: IntegrityResult{Status: IntegrityStatusFailed, Detail: "Page 3: btree page 3 is damaged"}, want: "WARN: DB-INTEGRITY FAIL", notWant: ""},
		{name: "skipped-over-budget", res: IntegrityResult{Status: IntegrityStatusUnknown, PageCount: 999999, BudgetPages: IntegrityProbePageBudgetPages, Detail: fmt.Sprintf("page_count=999999 exceeds quick_check page budget=%d", IntegrityProbePageBudgetPages)}, want: "DB-INTEGRITY: skipped", notWant: "WARN"},
		{name: "unknown-env", res: IntegrityResult{Status: IntegrityStatusUnknown, Detail: "quick_check probe failed: database is locked"}, want: "WARN: DB-INTEGRITY UNKNOWN", notWant: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			old := log.Writer()
			oldFlags := log.Flags()
			log.SetOutput(&buf)
			log.SetFlags(0)
			logIntegrityResult("/scratch/db/probe.db", tc.res)
			log.SetOutput(old)
			log.SetFlags(oldFlags)
			out := buf.String()
			if !strings.Contains(out, tc.want) {
				t.Fatalf("line = %q, want substring %q", out, tc.want)
			}
			if tc.notWant != "" && strings.Contains(out, tc.notWant) {
				t.Fatalf("line = %q, must NOT contain %q", out, tc.notWant)
			}
			if !strings.Contains(out, "/scratch/db/probe.db") {
				t.Fatalf("line does not name the db path: %q", out)
			}
			// Findings arrive multi-line from SQLite; the WARN must stay one line.
			if strings.Contains(out, "\n\n") || strings.Contains(out, "\r") {
				t.Fatalf("line carries unfused whitespace: %q", out)
			}
		})
	}
}

func copyFile(src, dst string) error {
	in, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, in, 0o600)
}
