package database

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
)

// Boot-time database integrity probe (QA-CHS-195).
//
// The daemon still starts when the probe fails — availability is preserved
// (QA-CHS-192's chaos probe showed a corrupt-but-openable database would boot
// and serve silently damaged data). The probe's only job is to make the
// damage VISIBLE: one loud WARN in the boot log and a db_integrity field on
// /api/v1/health that can never be masked by a successful `db: connected`.
//
// ── The bounding policy (documented, quoted in code, not folklore) ──
//
// 1. `PRAGMA quick_check(N)` — N caps the number of FINDINGS SQLite returns
//    (IntegrityQuickCheckMaxErrors = 64), so one corrupt span can never flood
//    the boot log. quick_check is the fast subset of integrity_check (header,
//    btree/leaf consistency, freelist) that skips the per-index cross-check.
// 2. quick_check's WORK is O(page_count) — it walks every b-tree page. A full
//    walk is therefore bounded to databases NOT larger than
//    IntegrityProbePageBudgetPages (1 GiB at the default 4 KiB page size —
//    the measured boot delta at ≥500 MB is quoted in QA-CHS-195). Databases
//    above the page budget get NO walk: the probe reports status "unknown"
//    with the reason named, never a fake "ok".
// 3. The probe runs AFTER the startup wal_checkpoint(TRUNCATE) (schema.go)
//    and BEFORE Migrate — i.e. before the first write of the boot — so it
//    sees the folded WAL image and its failure cannot be masked by boot
//    writes. It runs on the single serialized write handle, at boot only.
//
// A zero-length or empty database is VALID to SQLite (`page_count` = 0,
// quick_check answers "ok"); this layer cannot distinguish that shape from a
// healthy one and reports ok, same as the hermes-dagger QA-HERMES-DAGGER-14
// precedent that documents the limit.

// Integrity statuses surfaced by /api/v1/health (`db_integrity`).
const (
	IntegrityStatusOK      = "ok"
	IntegrityStatusFailed  = "failed"
	IntegrityStatusUnknown = "unknown"
)

// IntegrityQuickCheckMaxErrors is the N passed to `PRAGMA quick_check(N)`:
// the maximum number of finding rows SQLite returns before truncating its
// report. 64 keeps one corrupt span from flooding the boot log (QA-CHS-195).
const IntegrityQuickCheckMaxErrors = 64

// IntegrityProbePageBudgetPages bounds the full quick_check walk: databases
// with MORE pages than this are skipped (status "unknown", reason named in
// the detail). 262144 pages = 1 GiB at the default 4 KiB page size; the
// measured ≥500 MB boot delta lands in the QA-CHS-195 report. The budget is
// named in every log line and health detail so an operator can retune it by
// rebuilding with a new constant (no env layer — a startup-only knob).
const IntegrityProbePageBudgetPages = 262144

// IntegrityResult is the outcome of the boot probe. Status is one of the
// IntegrityStatus* constants; Detail carries the quick_check findings (or the
// skip/expiry reason) and is served verbatim on /api/v1/health.
type IntegrityResult struct {
	Status       string
	Detail       string
	PageCount    int64
	BudgetPages  int64
	QuickChecked bool // full quick_check walk actually ran
}

// ProbeDBIntegrity runs the bounded quick_check probe on an OPENED *sql.DB
// against the file at dbPath (dbPath is for logging only — the handle's own
// connection is probed). pageBudgetPages <= 0 selects
// IntegrityProbePageBudgetPages. The caller owns the DB handle; this function
// never writes and never closes anything.
func ProbeDBIntegrity(ctx context.Context, db *sql.DB, dbPath string, pageBudgetPages int64) IntegrityResult {
	if pageBudgetPages <= 0 {
		pageBudgetPages = IntegrityProbePageBudgetPages
	}
	res := IntegrityResult{Status: IntegrityStatusUnknown, BudgetPages: pageBudgetPages}

	var pageCount int64
	if err := db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount); err != nil {
		res.Detail = fmt.Sprintf("page_count probe failed: %v", err)
		return res
	}
	res.PageCount = pageCount
	if pageCount > pageBudgetPages {
		// QA-CHS-195 policy step 2: never walk a database we cannot budget.
		res.Detail = fmt.Sprintf(
			"page_count=%d exceeds quick_check page budget=%d (%d KiB at the 4 KiB default page size) — integrity NOT verified at boot",
			pageCount, pageBudgetPages, pageBudgetPages*4)
		return res
	}

	// The N argument is a compile-time constant embedded in the PRAGMA text
	// (SQLite pragmas do not take ? placeholders).
	rows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA quick_check(%d)", IntegrityQuickCheckMaxErrors))
	if err != nil {
		if isCorruptClass(err) {
			// The query itself errored with corruption — e.g. a truncated or
			// not-a-database image. Classify as failed, not as an environment
			// problem, so the operator is not sent chasing a lock or a path.
			res.Status = IntegrityStatusFailed
			res.QuickChecked = true
			res.Detail = foldFindings([]string{err.Error()}) + " (quick_check query failed)"
			return res
		}
		res.Detail = fmt.Sprintf("quick_check probe failed: %v", err)
		return res
	}
	defer rows.Close()

	var findings []string
	for rows.Next() {
		var finding string
		if err := rows.Scan(&finding); err != nil {
			res.Detail = fmt.Sprintf("quick_check row scan failed: %v", err)
			return res
		}
		findings = append(findings, finding)
	}
	// Precedent (QA-HERMES-DAGGER-14): a damaged readable image returns
	// finding ROWS and THEN a tail `database disk image is malformed (11)`
	// from rows.Err() — the driver reads ahead. Prefer the findings (they
	// name the damaged page/tree); append the tail error only when they are
	// gone, so one classification never downgrades the other.
	if tail := rows.Err(); tail != nil {
		if len(findings) == 0 {
			if isCorruptClass(tail) {
				res.Status = IntegrityStatusFailed
				res.QuickChecked = true
				res.Detail = foldFindings([]string{tail.Error()}) + " (quick_check read failed)"
				return res
			}
			res.Detail = fmt.Sprintf("quick_check probe read failed: %v", tail)
			return res
		}
		findings = append(findings, tail.Error()+" (quick_check read tail)")
	}
	res.QuickChecked = true

	// quick_check returns a single row containing "ok" when the image is
	// healthy — that row is a verdict, not a finding.
	if len(findings) == 1 && findings[0] == "ok" {
		findings = nil
	}

	if len(findings) == 0 {
		res.Status = IntegrityStatusOK
		res.Detail = fmt.Sprintf("quick_check(%d) passed (pages=%d, budget=%d)", IntegrityQuickCheckMaxErrors, pageCount, pageBudgetPages)
		return res
	}
	res.Status = IntegrityStatusFailed
	res.Detail = foldFindings(findings)
	return res
}

// isCorruptClass reports whether the SQLite error is a corruption-class
// failure (damaged image), as opposed to an environmental one (locked, busy,
// unreadable path). Only corrupt-class errors may classify a probe as
// "failed" — a locked database is unknown integrity, not damage.
func isCorruptClass(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{"malformed", "corrupt", "not a database", "disk i/o error"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// foldFindings collapses multi-line SQLite findings into one single-line,
// log-safe string (newlines and runs of whitespace folded; findings are
// truncated past 16 entries — more than the quick_check cap of 64 could
// never usefully fit one WARN line).
func foldFindings(findings []string) string {
	folded := make([]string, 0, len(findings))
	for _, f := range findings {
		if f == "" {
			continue
		}
		folded = append(folded, strings.Join(strings.Fields(f), " "))
	}
	if len(folded) > 16 {
		folded = append(folded[:16], fmt.Sprintf("… (%d more findings truncated)", len(findings)-16))
	}
	return strings.Join(folded, "; ")
}

// logIntegrityResult prints the probe outcome at boot. It names the db path,
// the page budget and — on a failure — the failing page/tree verbatim, and it
// never fails the boot (QA-CHS-195 AC 1: availability is preserved).
func logIntegrityResult(dbPath string, res IntegrityResult) {
	switch {
	case res.Status == IntegrityStatusOK:
		log.Printf("DB-INTEGRITY: ok db=%s detail=%q", dbPath, res.Detail)
	case res.Status == IntegrityStatusFailed:
		log.Printf("WARN: DB-INTEGRITY FAIL db=%s detail=%q — daemon continues; restore from a backup if damage is confirmed (probe policy: quick_check(%d), page budget %d)",
			dbPath, res.Detail, IntegrityQuickCheckMaxErrors, res.BudgetPages)
	case !res.QuickChecked && res.PageCount > res.BudgetPages:
		log.Printf("DB-INTEGRITY: skipped db=%s detail=%q", dbPath, res.Detail)
	default:
		log.Printf("WARN: DB-INTEGRITY UNKNOWN db=%s detail=%q — integrity not verified at boot (probe policy: quick_check(%d), page budget %d)",
			dbPath, res.Detail, IntegrityQuickCheckMaxErrors, res.BudgetPages)
	}
}
