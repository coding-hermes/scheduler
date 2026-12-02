package scheduler

// commit_discipline_test.go — SCHED-GAP-17090 RED-proof, both directions.
//
// The contract under test: a COMPLETED DRY tick whose worktree holds
// uncommitted CONTENT (recovery_available) must produce exactly one
// commit-discipline resume nudge — same lane, ledger row, prompt naming the
// SAME session id and the dirty paths — while every other shape must produce
// none: a clean tree (no_changes), a bookkeeping-only tree (the probe's
// .coding-hermes exclusion), a productive tick, and a lane whose daily cap is
// exhausted. The fixtures use REAL git trees (the probe is a git-reading
// function — the 16936 lesson), so the verdicts are measured, not asserted.

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cdFixture builds a pool + project over a REAL git worktree holding one
// seed commit, and returns the pieces the tests vary.
func cdFixture(t *testing.T, name string) (*SlotPool, *sql.DB, PackedProject, string) {
	t.Helper()
	db := newTestDB(t)
	workdir := sched16936GitRepo(t)
	sched16936Project(t, db, name, workdir)
	pool := NewSlotPool(1, NewSpawner(db, 1), NewLifecycleTracker(db))
	// A real (httptest) gateway client: the nudge path gates on
	// GatewayAvailable, which is a live ping — without a client the nudge
	// would always be refused and the tests would prove nothing.
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	t.Cleanup(gw.Close)
	pool.spawner.SetGatewayClient(NewGatewayClient(gw.URL, "k", 5*time.Second))
	proj := PackedProject{Name: name, Workdir: workdir, PromptMode: "append"}
	return pool, db, proj, workdir
}

// cdDryOutcome is the shape every nudge trigger starts from: a completed dry
// tick whose finalization probe said recovery_available.
func cdDryOutcome(project, tickID, sessionID string) TickOutcome {
	return TickOutcome{
		TickID:         tickID,
		Project:        project,
		Status:         TickCompleted,
		Commits:        0,
		FilesChanged:   0,
		MemoryKeys:     0,
		RecoveryState:  RecoveryStateAvailable,
		RecoveryDetail: "m=1",
		SessionID:      sessionID,
	}
}

// cdNudgeRow reads back the ledger row for a from-tick, or fails.
func cdNudgeRow(t *testing.T, db *sql.DB, fromTickID string) (nudgeTickID, sessionID, dirtyPaths string) {
	t.Helper()
	if err := db.QueryRow(
		`SELECT nudge_tick_id, session_id, dirty_paths FROM commit_discipline_nudges WHERE from_tick_id = ?`,
		fromTickID,
	).Scan(&nudgeTickID, &sessionID, &dirtyPaths); err != nil {
		t.Fatalf("ledger row for %s: %v", fromTickID, err)
	}
	return nudgeTickID, sessionID, dirtyPaths
}

// cdDirty makes the worktree hold uncommitted CONTENT: one modified tracked
// path plus one new untracked file (both outside .coding-hermes/).
func cdDirty(t *testing.T, workdir string) []string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(workdir, "seed.txt"), []byte("changed"), 0o644); err != nil {
		t.Fatalf("modify seed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "fresh.txt"), []byte("new content"), 0o644); err != nil {
		t.Fatalf("write fresh: %v", err)
	}
	return []string{"fresh.txt", "seed.txt"}
}

// cdBookkeepingOnly makes the ONLY change a foreman paperwork write under
// .coding-hermes/ — the tree shape that must NEVER fire a nudge.
func cdBookkeepingOnly(t *testing.T, workdir string) {
	t.Helper()
	dir := filepath.Join(workdir, ".coding-hermes", "waves")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir bookkeeping: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wave-1.json"), []byte("{}"), 0o644); err != nil {
		t.Fatalf("write bookkeeping: %v", err)
	}
}

func cdNudgeCount(t *testing.T, db *sql.DB, project string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM commit_discipline_nudges WHERE project_name = ?`, project,
	).Scan(&n); err != nil {
		t.Fatalf("count ledger: %v", err)
	}
	return n
}

// TestSCHEDGAP17090_DirtyDryTickNudgesSameSession is the headline direction:
// dirty tree + completed dry tick → exactly one nudge, reusing the SAME
// session id, naming the dirty paths, recorded in the ledger, and enqueued as
// a queued tick row (the SCHED-GAP-091 machinery: never a stranded spawn).
func TestSCHEDGAP17090_DirtyDryTickNudgesSameSession(t *testing.T) {
	const (
		lane      = "cf-proj-cd"
		tickID    = "cf-proj-cd-2026-11-29-10-00-00"
		sessionID = "sess-cd-abc123"
	)
	pool, db, proj, workdir := cdFixture(t, lane)
	cdDirty(t, workdir)

	pool.scheduleCommitDisciplineResume(proj, cdDryOutcome(lane, tickID, sessionID), true, db)

	if n := cdNudgeCount(t, db, lane); n != 1 {
		t.Fatalf("ledger rows = %d, want exactly 1", n)
	}
	nudgeTickID, gotSession, dirtyPaths := cdNudgeRow(t, db, tickID)
	if gotSession != sessionID {
		t.Fatalf("ledger session_id = %q, want the SAME session %q", gotSession, sessionID)
	}
	if !strings.Contains(dirtyPaths, "seed.txt") {
		t.Fatalf("ledger dirty_paths = %q, want the dirty sample paths", dirtyPaths)
	}
	// The nudge tick row exists inside the lifecycle — visible in /ticks,
	// never a stranded spawn outside it (the SCHED-GAP-091 machinery: the
	// prompt itself rides the PackedProject into SpawnEnqueued, so the
	// prompt-content contract is pinned separately by
	// TestSCHEDGAP17090_BuildPrompt).
	//
	// Do NOT assert one transient status. SpawnEnqueued is fire-and-forget
	// (slot_pool.go `go func()`), so the row legitimately advances
	// queued → running as soon as the spawn goroutine acquires its slot.
	// INT-CI-4201 caught that race in hosted CI — the assertion read
	// "running" while demanding exactly "queued" 0.02s into the test, with
	// ADMIT/SPAWN lines already logged — and the same read was green here
	// only because the goroutine had not been scheduled yet. A live row is
	// the property; the exact snapshot is spawn timing.
	var status string
	if err := db.QueryRow(
		`SELECT status FROM ticks WHERE id = ?`, nudgeTickID,
	).Scan(&status); err != nil {
		t.Fatalf("nudge tick row %s: %v", nudgeTickID, err)
	}
	if status != string(TickQueued) && status != string(TickRunning) {
		t.Fatalf("nudge tick status = %q, want a live lifecycle row (queued or running)", status)
	}
	if !strings.HasPrefix(nudgeTickID, tickID+"-cdn") {
		t.Fatalf("nudge tick id %q not derived from the from-tick %s", nudgeTickID, tickID)
	}
}

// TestSCHEDGAP17090_CleanTreeNoNudge: a completed dry tick over a genuinely
// clean tree (no_changes) must produce no nudge, no ledger row, no tick row.
func TestSCHEDGAP17090_CleanTreeNoNudge(t *testing.T) {
	const lane = "clean-proj-cd"
	pool, db, proj, _ := cdFixture(t, lane)

	outcome := cdDryOutcome(lane, "clean-proj-cd-t1", "sess-clean")
	outcome.RecoveryState = RecoveryStateNoChanges
	pool.scheduleCommitDisciplineResume(proj, outcome, true, db)

	if n := cdNudgeCount(t, db, lane); n != 0 {
		t.Fatalf("clean tree fired %d nudges, want 0", n)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ticks WHERE id LIKE 'clean-proj-cd-t1-cdn%'`).Scan(&n); err != nil {
		t.Fatalf("count nudge ticks: %v", err)
	}
	if n != 0 {
		t.Fatalf("clean tree enqueued %d nudge tick rows, want 0", n)
	}
}

// TestSCHEDGAP17090_BookkeepingOnlyNoNudge: a worktree whose only change is
// foreman paperwork under .coding-hermes/ probes as no_changes (the 16936
// bookkeeping exclusion) and must fire NO nudge even though the caller would
// otherwise claim recovery_available.
func TestSCHEDGAP17090_BookkeepingOnlyNoNudge(t *testing.T) {
	const lane = "books-proj-cd"
	pool, db, proj, workdir := cdFixture(t, lane)
	cdBookkeepingOnly(t, workdir)

	// The row CLAIMS recovery_available (a stale or mis-derived verdict); the
	// re-probe is the bookkeeping guarantee and must refuse it.
	outcome := cdDryOutcome(lane, "books-proj-cd-t1", "sess-books")
	pool.scheduleCommitDisciplineResume(proj, outcome, true, db)

	if n := cdNudgeCount(t, db, lane); n != 0 {
		t.Fatalf("bookkeeping-only tree fired %d nudges, want 0", n)
	}
}

// TestSCHEDGAP17090_CapExhaustedNormalDry: two ledger rows spent today (the
// cap) → the third dry tick gets the normal dry handling: no third nudge.
func TestSCHEDGAP17090_CapExhaustedNormalDry(t *testing.T) {
	const lane = "cap-proj-cd"
	pool, db, proj, _ := cdFixture(t, lane)
	now := time.Now().UTC()
	for i := 0; i < MaxCommitDisciplineNudgesPerLanePerDay; i++ {
		if _, err := db.Exec(
			`INSERT INTO commit_discipline_nudges (project_name, from_tick_id, nudge_tick_id, session_id, dirty_paths, created_at)
			 VALUES (?, ?, ?, '', 'seed.txt', ?)`,
			lane, "cap-proj-cd-spent-"+string(rune('a'+i)), "cap-proj-cd-spent-"+string(rune('a'+i))+"-cdn1",
			now.Format(time.RFC3339),
		); err != nil {
			t.Fatalf("seed ledger: %v", err)
		}
	}

	outcome := cdDryOutcome(lane, "cap-proj-cd-t3", "sess-cap")
	pool.scheduleCommitDisciplineResume(proj, outcome, true, db)

	if n := cdNudgeCount(t, db, lane); n != MaxCommitDisciplineNudgesPerLanePerDay {
		t.Fatalf("ledger rows = %d, want the cap %d (no third nudge)", n, MaxCommitDisciplineNudgesPerLanePerDay)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ticks WHERE id LIKE 'cap-proj-cd-t3-cdn%'`).Scan(&n); err != nil {
		t.Fatalf("count nudge ticks: %v", err)
	}
	if n != 0 {
		t.Fatalf("cap-exhausted lane enqueued %d nudge rows, want 0", n)
	}
}

// TestSCHEDGAP17090_CapResetsNextDay: the bound is PER DAY — yesterday's two
// rows must not spend today's budget.
func TestSCHEDGAP17090_CapResetsNextDay(t *testing.T) {
	const lane = "day-proj-cd"
	pool, db, proj, workdir := cdFixture(t, lane)
	cdDirty(t, workdir)
	yesterday := time.Now().UTC().Add(-24 * time.Hour)
	if _, err := db.Exec(
		`INSERT INTO commit_discipline_nudges (project_name, from_tick_id, nudge_tick_id, session_id, dirty_paths, created_at)
		 VALUES (?, 'day-proj-cd-old', 'day-proj-cd-old-cdn1', '', 'seed.txt', ?)`,
		lane, yesterday.Format(time.RFC3339),
	); err != nil {
		t.Fatalf("seed yesterday ledger: %v", err)
	}

	outcome := cdDryOutcome(lane, "day-proj-cd-t1", "sess-day")
	pool.scheduleCommitDisciplineResume(proj, outcome, true, db)

	nudgeTickID, _, _ := cdNudgeRow(t, db, "day-proj-cd-t1")
	if !strings.HasSuffix(nudgeTickID, "-cdn1") {
		t.Fatalf("today's first nudge must be cdn1, got %s (yesterday must not spend today's budget)", nudgeTickID)
	}
}

// TestSCHEDGAP17090_ProductiveTickNoNudge: a tick that LANDED artifacts is
// never nudged, whatever the tree says.
func TestSCHEDGAP17090_ProductiveTickNoNudge(t *testing.T) {
	const lane = "prod-proj-cd"
	pool, db, proj, workdir := cdFixture(t, lane)
	cdDirty(t, workdir)

	outcome := cdDryOutcome(lane, "prod-proj-cd-t1", "sess-prod")
	outcome.Commits = 2
	pool.scheduleCommitDisciplineResume(proj, outcome, true, db)

	if n := cdNudgeCount(t, db, lane); n != 0 {
		t.Fatalf("productive tick fired %d nudges, want 0", n)
	}
}

// TestSCHEDGAP17090_LaneBusyNoNudge: a lane already holding a queued/running
// tick must not get a second row this pass (the stranded-row lesson).
func TestSCHEDGAP17090_LaneBusyNoNudge(t *testing.T) {
	const lane = "busy-proj-cd"
	pool, db, proj, workdir := cdFixture(t, lane)
	cdDirty(t, workdir)
	if _, err := db.Exec(
		`INSERT INTO ticks (id, project_name, status, spawned_at, created_at)
		 VALUES ('busy-proj-cd-live', ?, 'running', datetime('now'), datetime('now'))`, lane,
	); err != nil {
		t.Fatalf("seed live tick: %v", err)
	}

	outcome := cdDryOutcome(lane, "busy-proj-cd-t1", "sess-busy")
	pool.scheduleCommitDisciplineResume(proj, outcome, true, db)

	if n := cdNudgeCount(t, db, lane); n != 0 {
		t.Fatalf("busy lane fired %d nudges, want 0", n)
	}
}

// TestSCHEDGAP17090_BuildPrompt pins the prompt contract: paths, session id,
// commit-or-hand-off discipline, no-new-work instruction.
func TestSCHEDGAP17090_BuildPrompt(t *testing.T) {
	prompt := buildCommitDisciplinePrompt("sess-x", "t-42", []string{"a.go", "b_test.go"})
	for _, want := range []string{
		"t-42", "a.go", "b_test.go", "sess-x",
		"commit it with proper authorship", "hand it off", "do NOT start new work",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
	// No session id: the prompt must not fabricate one.
	if strings.Contains(buildCommitDisciplinePrompt("", "t-1", nil), "session id") {
		t.Fatalf("empty session id must not render a session-id claim")
	}
}

// TestSCHEDGAP17090_CapCountIsUTCScoped pins the SQL-audit arithmetic the cap
// rides on: rows are counted against the current UTC day boundary.
func TestSCHEDGAP17090_CapCountIsUTCScoped(t *testing.T) {
	db := newTestDB(t)
	now := time.Now().UTC()
	for i := 0; i < 2; i++ {
		if _, err := db.Exec(
			`INSERT INTO commit_discipline_nudges (project_name, from_tick_id, nudge_tick_id, created_at)
			 VALUES ('utc-proj', ?, ?, ?)`,
			"utc-t"+string(rune('a'+i)), "utc-t"+string(rune('a'+i))+"-cdn1", now.Format(time.RFC3339),
		); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	n, err := commitDisciplineNudgesToday(context.Background(), db, "utc-proj", now)
	if err != nil {
		t.Fatalf("cap count: %v", err)
	}
	if n != 2 {
		t.Fatalf("today count = %d, want 2", n)
	}
	// A clock pushed INTO THE FUTURE moves the day boundary past the rows, so
	// they fall out of the window — the cap window is the day containing the
	// clock, not all history.
	n, err = commitDisciplineNudgesToday(context.Background(), db, "utc-proj", now.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("tomorrow-clock count: %v", err)
	}
	if n != 0 {
		t.Fatalf("count with a tomorrow clock = %d, want 0 (today's rows are out of tomorrow's window)", n)
	}
}
