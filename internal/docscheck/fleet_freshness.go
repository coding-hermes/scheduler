package docscheck

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// FleetDocMaxAgeDays is how old the regenerated fleet snapshot stamped in
// docs/fleet.md may be before the fleet document is considered stale. It
// mirrors FLEET_DOC_MAX_AGE_DAYS in scripts/check_fleet_doc_freshness.py so
// both halves of the gate agree on the contract.
const FleetDocMaxAgeDays = 14

// RegenerateCommandLine is the fix the guard tells an operator to run: the
// snapshot is never edited by hand, it is re-derived from the live schedulerd
// API. Both the Go guard and the python checker name it in their failures.
const RegenerateCommandLine = "python3 docs/regenerate_fleet.py"

// fleetDocStaleFleetMsg is the guidance appended to stale-stamp errors.
const fleetDocStaleFleetMsg = "snapshot is older than the freshness gate; run " + RegenerateCommandLine

// fleetDocStampRe matches the '**Generated YYYY-MM-DD HH:MM UTC from the live
// schedulerd API**' stamp written by docs/regenerate_fleet.py on line 3 of
// docs/fleet.md. The stamp prefix must start the line so a mention in prose
// cannot satisfy the check.
const fleetDocStampRe = `^\*\*Generated (\d{4}-\d{2}-\d{2} \d{2}:\d{2}) UTC from the live schedulerd API\*\*`

// fleetDocStampLayout is the Go layout for the captured 'YYYY-MM-DD HH:MM'
// fragment. The stamp always denotes UTC; Parse treats an absent zone as UTC.
const fleetDocStampLayout = "2006-01-02 15:04"

// parsedStampRe is the compiled form of fleetDocStampRe.
var parsedStampRe = regexp.MustCompile(fleetDocStampRe)

// parseFleetStampLine extracts the Generated timestamp from the stamp line of a
// regenerated fleet snapshot. It mirrors the python checker's stamp contract:
// the line must begin with '**Generated' and carry the live-API wording, so a
// hand-written or tampered header fails rather than being accepted.
func parseFleetStampLine(line string) (time.Time, error) {
	call := func() error {
		return fmt.Errorf("missing or malformed Generated stamp on line 3; run %s", RegenerateCommandLine)
	}
	if parsedStampRe == nil {
		return time.Time{}, call()
	}
	m := parsedStampRe.FindStringSubmatch(line)
	if m == nil {
		return time.Time{}, call()
	}
	generated, err := time.Parse(fleetDocStampLayout, m[1])
	if err != nil {
		return time.Time{}, fmt.Errorf("missing or malformed Generated stamp on line 3: %v; run %s", err, RegenerateCommandLine)
	}
	return generated.UTC(), nil
}

// CheckFleetSnapshotStaleness validates the Generated stamp carried by a
// regenerated fleet snapshot against the wall clock now, failing when the
// snapshot is older than maxAgeDays. It reads only the stamp line (line 3, the
// position docs/regenerate_fleet.py writes) so a stale prose mention of an
// older date elsewhere in the document cannot trip or satisfy the check.
//
// The error message always names RegenerateCommandLine: a stale snapshot is not
// something to edit, it is something to re-derive from the live API.
func CheckFleetSnapshotStaleness(content string, now time.Time, maxAgeDays int) error {
	if maxAgeDays < 0 {
		return fmt.Errorf("invalid maximum age %d: maximum age must be non-negative", maxAgeDays)
	}
	lines := strings.Split(content, "\n")
	if len(lines) < 3 {
		return fmt.Errorf("missing Generated stamp on line 3; run %s", RegenerateCommandLine)
	}
	generated, err := parseFleetStampLine(lines[2])
	if err != nil {
		return err
	}
	age := now.Sub(generated)
	if age < 0 {
		return fmt.Errorf("generated stamp %s is in the future", generated.Format("2006-01-02 15:04 UTC"))
	}
	if age > time.Duration(maxAgeDays)*24*time.Hour {
		return fmt.Errorf("generated stamp %s is older than %d days: %s",
			generated.Format("2006-01-02 15:04 UTC"), maxAgeDays, fleetDocStaleFleetMsg)
	}
	return nil
}
