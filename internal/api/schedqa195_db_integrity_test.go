package api_test

// QA-CHS-195 — /api/v1/health db_integrity field:
//   - a Server WITHOUT the boot probe stamp reports db_integrity "unknown"
//     (honest: unprobed — `db: connected` is never the only db signal);
//   - the main.go wiring (SetDBIntegrity from database.InitDBChecked) makes a
//     healthy DB report "ok" (proved end-to-end in cmd/schedulerd
//     qa195_boot_db_integrity_test.go);
//   - a FAILED probe degrades the overall status and carries the verbatim
//     probe detail (failing page/tree + the page-budget policy).

import (
	"net/http"
	"strings"
	"testing"
)

func TestQA195_Health_DefaultsToUnknownWithoutBootProbe(t *testing.T) {
	a := newAPITestServer(t)
	// No SetDBIntegrity: the honest verdict is "unknown", never a fake "ok".
	status, body := a.do(t, "GET", "/api/v1/health", nil)
	if status != http.StatusOK {
		t.Fatalf("health = %d, want 200: %v", status, body)
	}
	if got := body["db_integrity"]; got != "unknown" {
		t.Fatalf("db_integrity = %v, want %q (unprobed must not read as ok)", got, "unknown")
	}
	if got := body["db"]; got != "connected" {
		t.Fatalf("db = %v, want connected", got)
	}
	if got := body["status"]; got != "ok" {
		t.Fatalf("status = %v — unknown integrity must NOT degrade the handler (only a FAILED probe does)", got)
	}
}

func TestQA195_Health_FailedProbeDegradesAndCarriesDetail(t *testing.T) {
	a := newAPITestServer(t)
	a.server.SetDBIntegrity(
		"failed",
		"Page 3: btree page 3 is damaged; Page 3: table 'projects' leaf page corrupt (quick_check(64), page budget 262144)",
	)
	status, body := a.do(t, "GET", "/api/v1/health", nil)
	if status != http.StatusOK {
		t.Fatalf("health = %d, want 200 (availability preserved): %v", status, body)
	}
	if got := body["db_integrity"]; got != "failed" {
		t.Fatalf("db_integrity = %v, want failed", got)
	}
	if got := body["status"]; got != "degraded" {
		t.Fatalf("overall status = %v, want degraded when the probe failed", got)
	}
	detail, _ := body["db_integrity_detail"].(string)
	if !strings.Contains(detail, "Page 3") || !strings.Contains(detail, "quick_check(64)") {
		t.Fatalf("db_integrity_detail = %q — must carry the failing page/tree and the probe policy verbatim", detail)
	}
	// AC 2: `db: connected` must never be the only db signal — with the probe
	// failed it sits next to a failed db_integrity.
	if got := body["db"]; got != "connected" {
		t.Fatalf("db = %v, want connected (the ping may still pass while the image is damaged)", got)
	}
}

func TestQA195_Health_OKProbeDoesNotDegrade(t *testing.T) {
	a := newAPITestServer(t)
	a.server.SetDBIntegrity("ok", "quick_check(64) passed (pages=48, budget=262144)")
	status, body := a.do(t, "GET", "/api/v1/health", nil)
	if status != http.StatusOK {
		t.Fatalf("health = %d, want 200: %v", status, body)
	}
	if got := body["db_integrity"]; got != "ok" {
		t.Fatalf("db_integrity = %v, want ok", got)
	}
	if got := body["status"]; got != "ok" {
		t.Fatalf("status = %v, want ok on a healthy probe", got)
	}
}

func TestQA195_Health_SetDBIntegrityCoercesAlienStatus(t *testing.T) {
	a := newAPITestServer(t)
	a.server.SetDBIntegrity("banana", "not a status")
	status, body := a.do(t, "GET", "/api/v1/health", nil)
	if status != http.StatusOK {
		t.Fatalf("health = %d, want 200: %v", status, body)
	}
	if got := body["db_integrity"]; got != "unknown" {
		t.Fatalf("db_integrity = %v, want unknown for an alien status (never fabricated)", got)
	}
}
