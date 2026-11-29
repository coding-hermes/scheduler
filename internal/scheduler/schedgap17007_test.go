package scheduler

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func schedgap17007Board(t *testing.T, rows ...string) string {
	t.Helper()
	wd := t.TempDir()
	dir := filepath.Join(wd, ".coding-hermes", "board")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "tasks.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, row := range rows {
		var obj map[string]any
		if err := json.Unmarshal([]byte(row), &obj); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(row + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	return wd
}

// TestSCHEDGAP17007TasksAdmissionPreflight pins the SCHED-GAP-17007 M1
// classification: a lane is cheap-skipped only when EVERY open row is
// positively recognised as non-dispatchable — blocked (unmet depends_on),
// criteria-less, owner-gated, in-flight/claimed, terminal, or a fixture.
// One positively-actionable row anywhere admits exactly as today (M1b), and
// evidence the classifier cannot READ (unknown status/shape, parse errors)
// stays actionable — fail-open.
func TestSCHEDGAP17007TasksAdmissionPreflight(t *testing.T) {
	actionable := `{"id":"W","status":"pending","acceptance_criteria":["run tests"]}`
	cases := []struct {
		name       string
		rows       []string
		actionable bool
	}{
		{"actionable", []string{actionable}, true},
		{"blocked", []string{`{"id":"A","status":"pending","depends_on":["B"],"acceptance_criteria":["run tests"]}`, `{"id":"B","status":"in_progress","acceptance_criteria":["run tests"]}`}, false},
		// SCHED-GAP-17007 M1: criteria-less is a SKIP class — a row with no
		// usable acceptance criteria cannot be verifiably completed, so a
		// board holding only such rows has no dispatchable work. A wake for
		// the lane stands the skip down (TestSCHEDGAP17007WakeStandsSkipDown).
		{"no-criteria", []string{`{"id":"A","status":"pending"}`}, false},
		{"no-criteria-empty-string", []string{`{"id":"A","status":"pending","acceptance_criteria":"   "}`}, false},
		{"owner-gated", []string{`{"id":"A","status":"blocked","blocked_reason":"owner"}`}, false},
		// A perpetual fixture is a standing sentinel, not work: it must not
		// make the lane look busy even though it carries no criteria either.
		{"perpetual-fixture", []string{`{"id":"NEVER-DONE","status":"pending","perpetual":true}`}, false},
		{"perpetual-with-criteria", []string{`{"id":"A","status":"pending","perpetual":true,"acceptance_criteria":["run tests"]}`}, false},
		{"in-flight", []string{`{"id":"A","status":"pending","worker_status":"claimed","acceptance_criteria":["run tests"]}`}, false},
		// M1: the whole skip vocabulary together — blocked + criteria-less +
		// owner-gated + in-flight — is the AC's exact board shape and must
		// never admit.
		{"all-non-actionable-classes", []string{
			`{"id":"BLK","status":"pending","depends_on":["GONE"],"acceptance_criteria":["run tests"]}`,
			`{"id":"NOC","status":"pending"}`,
			`{"id":"GATE","status":"blocked","owner_gate":"awaiting Bane"}`,
			`{"id":"FLY","status":"pending","worker_status":"in_progress","acceptance_criteria":["run tests"]}`,
		}, false},
		// M1b: ONE actionable row admits as today, whatever else the board
		// carries alongside it.
		{"actionable-plus-blocked", []string{actionable, `{"id":"BLK","status":"pending","depends_on":["GONE"],"acceptance_criteria":["x"]}`}, true},
		{"actionable-plus-no-criteria", []string{actionable, `{"id":"NOC","status":"pending"}`}, true},
		{"actionable-plus-owner-gated", []string{actionable, `{"id":"GATE","status":"blocked","owner_gate":"awaiting Bane"}`}, true},
		{"actionable-plus-in-flight", []string{actionable, `{"id":"FLY","status":"pending","worker_status":"claimed","acceptance_criteria":["x"]}`}, true},
		// Fail-open on UNREADABLE evidence (deliberately distinct from the
		// criteria-less class, whose evidence was read and understood).
		{"unknown-status", []string{`{"id":"A","status":"some_future_status","acceptance_criteria":["run tests"]}`}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wd := schedgap17007Board(t, tc.rows...)
			got, ok := tasksAdmissionPreflight(wd)
			if !ok {
				t.Fatal("preflight did not read fixture")
			}
			if (got.Actionable > 0) != tc.actionable {
				t.Fatalf("counts=%+v actionable=%v want %v", got, got.Actionable > 0, tc.actionable)
			}
		})
	}

	// The parse-error arm cannot go through schedgap17007Board (the helper
	// refuses malformed fixtures on purpose), so its board is written raw.
	t.Run("parse-error-line", func(t *testing.T) {
		wd := t.TempDir()
		dir := filepath.Join(wd, ".coding-hermes", "board")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "tasks.jsonl"), []byte("{not json at all\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, ok := tasksAdmissionPreflight(wd)
		if !ok {
			t.Fatal("preflight did not read fixture")
		}
		if got.Actionable == 0 {
			t.Fatalf("a parse error is an evidence gap, not proof of no work: counts=%+v", got)
		}
	})
}

// TestSCHEDGAP17007WakeStandsSkipDown pins the one exemption to the M1 cheap
// skip: a board wake pending for THIS lane (the fired-target record set
// around the watcher's hook call, cleared when the pool consumes the nudge)
// means the board JUST changed, so the lane admits exactly as today even
// though its rows are all skip-class. A wake for a DIFFERENT lane must not
// stand this lane's skip down (the SCHED-GAP-16928 scoping lesson applied to
// the new gate).
func TestSCHEDGAP17007WakeStandsSkipDown(t *testing.T) {
	wd := schedgap17007Board(t, `{"id":"A","status":"pending"}`) // criteria-less only

	t.Run("no wake: criteria-less-only board is cheap-skipped", func(t *testing.T) {
		setBoardWakeFiredTarget("")
		if !tasksBuilderAdmissionBlocked("gap17007wake", wd, "tasks", "owner", "", nil, nil) {
			t.Fatal("expected the criteria-less-only board to be cheap-skipped without a wake")
		}
	})

	t.Run("wake for this lane: skip stands down, lane admits as today", func(t *testing.T) {
		setBoardWakeFiredTarget("gap17007wake")
		t.Cleanup(func() { setBoardWakeFiredTarget("") })
		if tasksBuilderAdmissionBlocked("gap17007wake", wd, "tasks", "owner", "", nil, nil) {
			t.Fatal("a pending wake for the lane must stand the cheap skip down")
		}
	})

	t.Run("wake for another lane: skip still fires (no foreign-lane leak)", func(t *testing.T) {
		setBoardWakeFiredTarget("some-other-lane")
		t.Cleanup(func() { setBoardWakeFiredTarget("") })
		if !tasksBuilderAdmissionBlocked("gap17007wake", wd, "tasks", "owner", "", nil, nil) {
			t.Fatal("a wake targeted at another lane must not stand this lane's skip down")
		}
	})
}

// TestSCHEDGAP17007CheapSkipCounterAndLog pins the M1 observability surface:
// the grep-stable ADMISSION-CHEAP-SKIP line naming reason and row-class
// counts, and the process-lifetime counter behind /api/v1/status's
// tasks_no_actionable_skips. The skip fires on an owner-gated-only board
// (a positive classification, no wake pending) and the counter/log are
// signature-deduped per lane.
func TestSCHEDGAP17007CheapSkipCounterAndLog(t *testing.T) {
	wd := admitWorkdirWithBoard(t, `{"id":"A","status":"blocked","blocked_reason":"owner"}`)
	var buf bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(previous) })
	before := CheapAdmissionSkipCount()
	if !tasksBuilderAdmissionBlocked("gap17007", wd, "tasks", "owner", "", nil, nil) {
		t.Fatal("expected no-actionable board to be blocked")
	}
	if CheapAdmissionSkipCount() != before+1 {
		t.Fatalf("cheap skip count = %d, want %d", CheapAdmissionSkipCount(), before+1)
	}
	if !strings.Contains(buf.String(), "ADMISSION-CHEAP-SKIP: project=gap17007 reason=tasks_no_actionable") {
		t.Fatalf("missing stable cheap-skip line: %s", buf.String())
	}
}
