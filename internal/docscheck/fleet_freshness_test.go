package docscheck

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fleetDocFixture is the line shape docs/regenerate_fleet.py writes: title,
// blank line, then the Generated stamp on line 3.
func fleetDocFixture(stamp string) string {
	if stamp == "" {
		return "# Coding Hermes Fleet — Live Status\n\n"
	}
	return fmt.Sprintf("# Coding Hermes Fleet — Live Status\n\n**Generated %s UTC from the live schedulerd API** (`GET http://127.0.0.1:9090/api/v1/status` + `/api/v1/projects`). Do not edit by hand — run `python3 docs/regenerate_fleet.py` to refresh.\n", stamp)
}

// fleetDocStaleNow is a fixed wall clock that is unambiguously more than 14
// days after the 2026-10-20 fixture stamp (the pre-fix committed snapshot) and
// unambiguously 14 days after the 2026-11-24 boundary fixture.
var fleetDocStaleNow = time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

// TestFleetSnapshotStaleStampFailsWithRegenerateCommand pins the row letter:
// the 2026-10-20 pre-fix snapshot stamp must fail, and the failure must name
// the regeneration command so an operator never edits the snapshot by hand.
func TestFleetSnapshotStaleStampFailsWithRegenerateCommand(t *testing.T) {
	err := CheckFleetSnapshotStaleness(
		fleetDocFixture("2026-10-20 01:11"), fleetDocStaleNow, FleetDocMaxAgeDays)
	if err == nil {
		t.Fatal("stale 2026-10-20 stamp passed the freshness gate")
	}
	if !strings.Contains(err.Error(), RegenerateCommandLine) {
		t.Fatalf("stale error does not name %q: %v", RegenerateCommandLine, err)
	}
}

// TestFleetSnapshotFreshStampPasses covers the healthy arm: a stamp inside the
// 14-day window passes.
func TestFleetSnapshotFreshStampPasses(t *testing.T) {
	fresh := fleetDocStaleNow.Add(-5 * time.Minute)
	if err := CheckFleetSnapshotStaleness(
		fleetDocFixture(fresh.Format("2006-01-02 15:04")), fleetDocStaleNow, FleetDocMaxAgeDays); err != nil {
		t.Fatalf("fresh stamp rejected: %v", err)
	}
}

// TestFleetSnapshotBoundaryArm pins both sides of the 14-day window at the same
// wall clock: exactly 14 days old passes, one day past it fails.
func TestFleetSnapshotBoundaryArm(t *testing.T) {
	for _, tc := range []struct {
		days  int
		stale bool
	}{
		{14, false},
		{15, true},
	} {
		stamp := fleetDocStaleNow.Add(-time.Duration(tc.days) * 24 * time.Hour)
		err := CheckFleetSnapshotStaleness(
			fleetDocFixture(stamp.Format("2006-01-02 15:04")), fleetDocStaleNow, FleetDocMaxAgeDays)
		if tc.stale && err == nil {
			t.Errorf("%d-day-old stamp passed; want failure", tc.days)
		}
		if !tc.stale && err != nil {
			t.Errorf("%d-day-old stamp rejected: %v", tc.days, err)
		}
	}
}

// TestFleetSnapshotMissingOrTamperedStampFails covers the shape arm: a document
// with no stamp, or a hand-edited header that does not carry the live-API
// wording, fails and names the regeneration command.
func TestFleetSnapshotMissingOrTamperedStampFails(t *testing.T) {
	for name, content := range map[string]string{
		"no stamp":    fleetDocFixture(""),
		"hand-edited": "**Generated 2026-12-07 12:00 UTC (hand-written, no live API)**\n",
		"stamp on wrong line": fmt.Sprintf("# Title\n\n# Title again\n\n**Generated %s UTC from the live schedulerd API**\n",
			fleetDocStaleNow.Add(-5*time.Minute).Format("2006-01-02 15:04")),
	} {
		err := CheckFleetSnapshotStaleness(content, fleetDocStaleNow, FleetDocMaxAgeDays)
		if err == nil {
			t.Errorf("%s stamp passed; want failure", name)
			continue
		}
		if !strings.Contains(err.Error(), RegenerateCommandLine) {
			t.Errorf("%s error does not name %q: %v", name, RegenerateCommandLine, err)
		}
	}
}

// TestFleetSnapshotFutureStampFails covers the clock arm: a timestamp ahead of
// now must not pass a freshness gate.
func TestFleetSnapshotFutureStampFails(t *testing.T) {
	future := fleetDocStaleNow.Add(time.Hour)
	err := CheckFleetSnapshotStaleness(
		fleetDocFixture(future.Format("2006-01-02 15:04")), fleetDocStaleNow, FleetDocMaxAgeDays)
	if err == nil {
		t.Fatal("future stamp passed; want failure")
	}
}

// loadFleetDoc finds docs/fleet.md from the repo root wherever the test binary
// happens to run from (go test sets the working directory to the package dir,
// so walk up until the file exists). Same discovery contract as loadMatrix.
func loadFleetDoc(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for i := 0; i < 8; i++ {
		path := filepath.Join(dir, "docs", "fleet.md")
		if raw, err := os.ReadFile(path); err == nil {
			return string(raw)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatal("docs/fleet.md not found above the package directory")
	return ""
}

// repoMaxAgeDays honors the FLEET_DOC_MAX_AGE_DAYS escape hatch the python
// checker already understands: 'off' skips the live-tree gate (e.g. in CI),
// a number overrides the 14-day default, everything else falls through.
func repoMaxAgeDays(t *testing.T) int {
	t.Helper()
	setting := os.Getenv("FLEET_DOC_MAX_AGE_DAYS")
	if setting == "" {
		return FleetDocMaxAgeDays
	}
	if setting == "off" {
		t.Skip("fleet snapshot freshness gate disabled by FLEET_DOC_MAX_AGE_DAYS=off")
	}
	days, err := strconv.Atoi(setting)
	if err != nil || days < 0 {
		t.Fatalf("invalid FLEET_DOC_MAX_AGE_DAYS %q: maximum age must be a non-negative integer or 'off'", setting)
	}
	return days
}

// TestCommittedFleetSnapshotIsFresh is the machine half of README-17-R2: the
// committed docs/fleet.md only earns its "snapshot" status while its Generated
// stamp is inside the freshness window. Without this test the snapshot rots
// again — this is the fourth filing of the stale-fleet-doc defect class, and
// the checker only helps when failure means running RegenerateCommandLine.
func TestCommittedFleetSnapshotIsFresh(t *testing.T) {
	content := loadFleetDoc(t)
	if err := CheckFleetSnapshotStaleness(content, time.Now().UTC(), repoMaxAgeDays(t)); err != nil {
		t.Fatalf("committed docs/fleet.md failed the freshness gate: %v\nFix: run %s",
			err, RegenerateCommandLine)
	}
}
