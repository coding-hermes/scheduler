package scheduler

// noop_retry_test.go — SCHED-GAP-17092 RED-proof, every direction.
//
// The contract under test: a COMPLETED DRY tick whose persisted recovery
// verdict is no_changes, on a lane whose board reports >= 2 ready rows
// through the ONE shared scanner (boardWorkableRows), re-dispatches exactly
// ONE next ready row within the SAME tick budget via lifecycle.Enqueue +
// SpawnEnqueued (the SCHED-GAP-091 machinery, 17090 precedent) — and the
// attempt lands exactly one v98 ledger row naming the tick id, the project,
// the dispatched row and the evidence. Every other shape produces ZERO:
// a productive tick, a failed tick, a deferred tick, fewer than two ready
// rows, an unreadable board, a busy lane, a dead gateway, a second dry event
// in the same tick budget, a retry tick's own finalization (never chained),
// and — the class boundary — recovery_available, which belongs to
// SCHED-GAP-17090's commit-discipline resume and must take NOTHING from this
// lever. The fixtures use REAL git trees (the probe is a git-reading
// function — the 16936 lesson), so the verdicts are measured, not asserted.

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// nrFixture builds a pool + project over a REAL git worktree holding one
// seed commit (clean tree → the re-probe honestly says no_changes), and a
// live (httptest) gateway client — the retry path gates on GatewayAvailable,
// which is a live ping.
func nrFixture(t *testing.T, name string) (*SlotPool, *sql.DB, PackedProject, string) {
	t.Helper()
	db := newTestDB(t)
	workdir := sched16936GitRepo(t)
	sched16936Project(t, db, name, workdir)
	pool := NewSlotPool(1, NewSpawner(db, 1), NewLifecycleTracker(db))
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	t.Cleanup(gw.Close)
	pool.spawner.SetGatewayClient(NewGatewayClient(gw.URL, "k", 5*time.Second))
	proj := PackedProject{Name: name, Workdir: workdir, PromptMode: "append"}
	return pool, db, proj, workdir
}

// nrWriteBoard lays a JSONL board into the worktree with rows in the given
// statuses, in board order. The scanner's vocabulary decides readiness:
// open/pending are ready, done/blocked are not.
func nrWriteBoard(t *testing.T, workdir string, statuses ...string) {
	t.Helper()
	dir := filepath.Join(workdir, ".coding-hermes", "board")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir board: %v", err)
	}
	var b strings.Builder
	for i, st := range statuses {
		fmt.Fprintf(&b, `{"id":"NR-%d","status":%q,"title":"row %d"}`+"\n", i+1, st, i+1)
	}
	if err := os.WriteFile(filepath.Join(dir, "tasks.jsonl"), []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write board: %v", err)
	}
}

// nrNoChangesOutcome is the shape every noop-retry trigger starts from: a
// completed dry tick whose finalization probe said no_changes.
func nrNoChangesOutcome(project, tickID, sessionID string) TickOutcome {
	return TickOutcome{
		TickID:        tickID,
		Project:       project,
		Status:        TickCompleted,
		Commits:       0,
		FilesChanged:  0,
		MemoryKeys:    0,
		RecoveryState: RecoveryStateNoChanges,
		SessionID:     sessionID,
	}
}

// nrNoopRetryCount reads back how many v98 ledger rows the project spent.
func nrNoopRetryCount(t *testing.T, db *sql.DB, project string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM noop_retries WHERE project_name = ?`, project,
	).Scan(&n); err != nil {
		t.Fatalf("count noop_retries: %v", err)
	}
	return n
}

// nrRetryTickCount counts enqueued retry tick rows for a from-tick.
func nrRetryTickCount(t *testing.T, db *sql.DB, fromTickID string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM ticks WHERE id LIKE ?`, fromTickID+"-nrt%",
	).Scan(&n); err != nil {
		t.Fatalf("count retry ticks: %v", err)
	}
	return n
}

// TestSCHEDGAP17092_NoChangesDryTickRetriesOnce is the headline direction:
// dry no_changes + 3 ready rows → exactly ONE re-dispatch of the next ready
// row, enqueued as a live tick row (SCHED-GAP-091 machinery: never a
// stranded spawn), and exactly one v98 ledger row naming the tick id, the
// project, the dispatched row and the evidence.
func TestSCHEDGAP17092_NoChangesDryTickRetriesOnce(t *testing.T) {
	const (
		lane   = "cf-proj-nrt"
		tickID = "cf-proj-nrt-2026-11-30-10-00-00"
	)
	pool, db, proj, workdir := nrFixture(t, lane)
	nrWriteBoard(t, workdir, "open", "pending", "done") // 2 ready + 1 terminal

	pool.scheduleNoopRetry(proj, nrNoChangesOutcome(lane, tickID, "sess-nrt-1"), true, db)

	if n := nrNoopRetryCount(t, db, lane); n != 1 {
		t.Fatalf("ledger rows = %d, want exactly 1", n)
	}
	var (
		project, fromTick, retryTick string
		readyRows                    int
		dispatchedRow, evidence      string
	)
	if err := db.QueryRow(
		`SELECT project_name, from_tick_id, retry_tick_id, ready_rows, dispatched_row_id, evidence
		 FROM noop_retries WHERE from_tick_id = ?`, tickID,
	).Scan(&project, &fromTick, &retryTick, &readyRows, &dispatchedRow, &evidence); err != nil {
		t.Fatalf("ledger row for %s: %v", tickID, err)
	}
	if project != lane || fromTick != tickID {
		t.Fatalf("ledger names project=%q from_tick=%q, want %q/%q", project, fromTick, lane, tickID)
	}
	if readyRows != 2 {
		t.Fatalf("ledger ready_rows = %d, want 2 (the terminal row must not count)", readyRows)
	}
	// The dispatch targets the NEXT ready row in board order.
	if dispatchedRow != "NR-1" {
		t.Fatalf("dispatched_row_id = %q, want the first ready row NR-1", dispatchedRow)
	}
	if !strings.Contains(evidence, "no_changes") || !strings.Contains(evidence, "NR-1") {
		t.Fatalf("evidence = %q, want the class and the ready-row ids", evidence)
	}
	// The retry tick row exists and is live — visible in /ticks, never a
	// stranded spawn outside the lifecycle. (Status may already have flipped
	// to running by the time we read it: SpawnEnqueued is fire-and-forget.)
	var status string
	if err := db.QueryRow(`SELECT status FROM ticks WHERE id = ?`, retryTick).Scan(&status); err != nil {
		t.Fatalf("retry tick row %s: %v", retryTick, err)
	}
	if status != string(TickQueued) && status != string(TickRunning) {
		t.Fatalf("retry tick status = %q, want queued or running", status)
	}
	if !strings.HasPrefix(retryTick, tickID+"-nrt") {
		t.Fatalf("retry tick id %q not derived from the from-tick %s", retryTick, tickID)
	}
}

// TestSCHEDGAP17092_ProductiveTickNoRetry: a tick that LANDED artifacts is
// never retried, whatever the board says.
func TestSCHEDGAP17092_ProductiveTickNoRetry(t *testing.T) {
	const lane = "prod-proj-nrt"
	pool, db, proj, workdir := nrFixture(t, lane)
	nrWriteBoard(t, workdir, "open", "open", "open")

	outcome := nrNoChangesOutcome(lane, "prod-proj-nrt-t1", "sess-prod")
	outcome.Commits = 2
	pool.scheduleNoopRetry(proj, outcome, true, db)

	if n := nrNoopRetryCount(t, db, lane); n != 0 {
		t.Fatalf("productive tick fired %d retries, want 0", n)
	}
	if n := nrRetryTickCount(t, db, "prod-proj-nrt-t1"); n != 0 {
		t.Fatalf("productive tick enqueued %d retry rows, want 0", n)
	}
}

// TestSCHEDGAP17092_FailedAndDeferredNoRetry: a failed tick belongs to the
// repair ledger (16936 piece 3) and a deferred tick never opened a session —
// neither is a noop this lever may act on.
func TestSCHEDGAP17092_FailedAndDeferredNoRetry(t *testing.T) {
	const lane = "fail-proj-nrt"
	pool, db, proj, workdir := nrFixture(t, lane)
	nrWriteBoard(t, workdir, "open", "open")

	failed := nrNoChangesOutcome(lane, "fail-proj-nrt-t1", "sess-fail")
	failed.Status = TickFailed
	pool.scheduleNoopRetry(proj, failed, true, db)

	deferred := nrNoChangesOutcome(lane, "fail-proj-nrt-t2", "")
	deferred.Status = TickDeferred
	pool.scheduleNoopRetry(proj, deferred, true, db)

	if n := nrNoopRetryCount(t, db, lane); n != 0 {
		t.Fatalf("failed/deferred ticks fired %d retries, want 0", n)
	}
}

// TestSCHEDGAP17092_SecondDrySameTickNoRetry: the bound is ONE retry per
// finalize — a second dry event inside the same tick budget must produce
// ZERO further dispatches. This is the production shape: two dry events for
// the same from-tick, whatever gate catches the second (the ledger cap, the
// dedup reservation, or the busy-lane refusal — the boundaries are layered
// by design). The ledger CAP alone is pinned by
// TestSCHEDGAP17092_CapGateRefusesSecondSpend below.
func TestSCHEDGAP17092_SecondDrySameTickNoRetry(t *testing.T) {
	const (
		lane   = "twice-proj-nrt"
		tickID = "twice-proj-nrt-t1"
	)
	pool, db, proj, workdir := nrFixture(t, lane)
	nrWriteBoard(t, workdir, "open", "open", "open")

	outcome := nrNoChangesOutcome(lane, tickID, "sess-twice")
	pool.scheduleNoopRetry(proj, outcome, true, db)
	if n := nrNoopRetryCount(t, db, lane); n != 1 {
		t.Fatalf("first dry: ledger rows = %d, want exactly 1", n)
	}
	pool.scheduleNoopRetry(proj, outcome, true, db) // the second dry in the SAME budget

	if n := nrNoopRetryCount(t, db, lane); n != 1 {
		t.Fatalf("ledger rows = %d, want exactly 1 (cap 1 retry per finalize)", n)
	}
	if n := nrRetryTickCount(t, db, tickID); n != 1 {
		t.Fatalf("retry tick rows = %d, want exactly 1 (no second dispatch)", n)
	}
}

// TestSCHEDGAP17092_CapGateRefusesSecondSpend pins the CAP GATE ITSELF,
// isolated from the other boundaries: the ledger already holds this
// from-tick's one spent retry (the retry tick ran and finished, so the lane
// is free and no reservation is held), and a fresh dry event for the same
// tick must be refused by the COUNT on noop_retries alone — no second
// dispatch, no second ledger row.
func TestSCHEDGAP17092_CapGateRefusesSecondSpend(t *testing.T) {
	const (
		lane   = "capgate-proj-nrt"
		tickID = "capgate-proj-nrt-t1"
	)
	pool, db, proj, workdir := nrFixture(t, lane)
	nrWriteBoard(t, workdir, "open", "open", "open")
	now := time.Now().UTC()
	if _, err := db.Exec(
		`INSERT INTO noop_retries (project_name, from_tick_id, retry_tick_id, ready_rows, dispatched_row_id, evidence, created_at)
		 VALUES (?, ?, ?||'-nrt1', 3, 'NR-1', 'first dry spend', ?)`,
		lane, tickID, tickID, now.Format(time.RFC3339),
	); err != nil {
		t.Fatalf("seed spent ledger row: %v", err)
	}

	pool.scheduleNoopRetry(proj, nrNoChangesOutcome(lane, tickID, "sess-cap"), true, db)

	if n := nrNoopRetryCount(t, db, lane); n != 1 {
		t.Fatalf("ledger rows = %d, want only the seeded row (cap 1 retry per finalize)", n)
	}
	if n := nrRetryTickCount(t, db, tickID); n != 0 {
		t.Fatalf("cap-exhausted tick enqueued %d further retry rows, want 0", n)
	}
}

// TestSCHEDGAP17092_NeverChained: a tick that is ITSELF a noop-retry (it is
// some ledger row's retry_tick_id) never re-arms the lever — its own dry
// finalization gets the ordinary dry handling only.
func TestSCHEDGAP17092_NeverChained(t *testing.T) {
	const (
		lane     = "chain-proj-nrt"
		rootTick = "chain-proj-nrt-t1"
		retry    = rootTick + "-nrt1"
	)
	pool, db, proj, workdir := nrFixture(t, lane)
	nrWriteBoard(t, workdir, "open", "open", "open")
	now := time.Now().UTC()
	if _, err := db.Exec(
		`INSERT INTO noop_retries (project_name, from_tick_id, retry_tick_id, ready_rows, dispatched_row_id, evidence, created_at)
		 VALUES (?, ?, ?, 3, 'NR-1', 'seeded', ?)`,
		lane, rootTick, retry, now.Format(time.RFC3339),
	); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}

	// The RETRY tick finalizes dry with 2+ ready rows: no nrt2, ever.
	pool.scheduleNoopRetry(proj, nrNoChangesOutcome(lane, retry, "sess-chain"), true, db)

	if n := nrNoopRetryCount(t, db, lane); n != 1 {
		t.Fatalf("ledger rows = %d, want only the seeded row (never chained)", n)
	}
	if n := nrRetryTickCount(t, db, retry); n != 0 {
		t.Fatalf("a retry tick re-armed the lever: %d further dispatches, want 0", n)
	}
}

// TestSCHEDGAP17092_RecoveryAvailableTakes17090NotThisLever is the class
// boundary: a dry tick whose verdict is recovery_available takes the
// SCHED-GAP-17090 commit-discipline nudge and NOTHING from this lever. The
// boundary is guarded by TWO independent gates in this lever (the persisted
// RecoveryState check and the probe re-run); the isolated fixture proves the
// boundary itself — either single gate is enough to hold it, and both being
// removed fails this test.
func TestSCHEDGAP17092_RecoveryAvailableTakes17090NotThisLever(t *testing.T) {
	const (
		lane   = "split-proj-nrt"
		tickID = "split-proj-nrt-t1"
	)
	pool, db, proj, workdir := nrFixture(t, lane)
	nrWriteBoard(t, workdir, "open", "open", "open")
	// Real uncommitted CONTENT (outside .coding-hermes/), so the 17090
	// re-probe fires and its nudge is genuinely spent.
	if err := os.WriteFile(filepath.Join(workdir, "seed.txt"), []byte("changed"), 0o644); err != nil {
		t.Fatalf("modify seed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "fresh.txt"), []byte("new content"), 0o644); err != nil {
		t.Fatalf("write fresh: %v", err)
	}

	outcome := nrNoChangesOutcome(lane, tickID, "sess-split")
	outcome.RecoveryState = RecoveryStateAvailable
	outcome.RecoveryDetail = "m=1"
	// The production composition order: 17090 first, then this lever —
	// against the SAME outcome.
	pool.scheduleCommitDisciplineResume(proj, outcome, true, db)
	pool.scheduleNoopRetry(proj, outcome, true, db)

	var cd int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM commit_discipline_nudges WHERE project_name = ?`, lane,
	).Scan(&cd); err != nil {
		t.Fatalf("count cd nudges: %v", err)
	}
	if cd != 1 {
		t.Fatalf("commit-discipline nudges = %d, want exactly 1 (the 17090 class owns this tick)", cd)
	}
	if n := nrNoopRetryCount(t, db, lane); n != 0 {
		t.Fatalf("recovery_available fired %d noop-retries, want 0 (that is 17090's class)", n)
	}
	if n := nrRetryTickCount(t, db, tickID); n != 0 {
		t.Fatalf("recovery_available enqueued %d noop-retry rows, want 0", n)
	}

	// Isolated boundary: a recovery_available dry tick on a FRESH lane with
	// no dispatch in flight — only this lever's class gates stand between it
	// and a re-dispatch, and they must refuse it.
	const lane2 = "split2-proj-nrt"
	pool2, db2, proj2, workdir2 := nrFixture(t, lane2)
	nrWriteBoard(t, workdir2, "open", "open", "open")
	if err := os.WriteFile(filepath.Join(workdir2, "seed.txt"), []byte("changed"), 0o644); err != nil {
		t.Fatalf("modify seed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workdir2, "fresh.txt"), []byte("new content"), 0o644); err != nil {
		t.Fatalf("write fresh: %v", err)
	}
	pool2.scheduleNoopRetry(proj2, nrNoChangesOutcome(lane2, "split2-proj-nrt-t1", "sess-split2"), true, db2)

	if n := nrNoopRetryCount(t, db2, lane2); n != 0 {
		t.Fatalf("isolated recovery_available tick fired %d noop-retries, want 0 (class boundary)", n)
	}
	if n := nrRetryTickCount(t, db2, "split2-proj-nrt-t1"); n != 0 {
		t.Fatalf("isolated recovery_available tick enqueued %d noop-retry rows, want 0", n)
	}
}

// TestSCHEDGAP17092_FewerThanTwoReadyRowsNoRetry: the census is the trigger —
// one ready row is the next ordinary tick slot's work, not this lever's.
func TestSCHEDGAP17092_FewerThanTwoReadyRowsNoRetry(t *testing.T) {
	const lane = "one-proj-nrt"
	pool, db, proj, workdir := nrFixture(t, lane)
	nrWriteBoard(t, workdir, "open", "done", "done")

	pool.scheduleNoopRetry(proj, nrNoChangesOutcome(lane, "one-proj-nrt-t1", "sess-one"), true, db)

	if n := nrNoopRetryCount(t, db, lane); n != 0 {
		t.Fatalf("one-ready-row lane fired %d retries, want 0", n)
	}
}

// TestSCHEDGAP17092_BoardUnreadableNoRetry: no board file at all — the
// census is not complete, so it must never be acted on (fail-closed, the
// boardWakeRefusesEmptyBoard ok-contract).
func TestSCHEDGAP17092_BoardUnreadableNoRetry(t *testing.T) {
	const lane = "noboard-proj-nrt"
	pool, db, proj, _ := nrFixture(t, lane)

	pool.scheduleNoopRetry(proj, nrNoChangesOutcome(lane, "noboard-proj-nrt-t1", "sess-nb"), true, db)

	if n := nrNoopRetryCount(t, db, lane); n != 0 {
		t.Fatalf("unreadable board fired %d retries, want 0 (fail-closed)", n)
	}
}

// TestSCHEDGAP17092_ProbeReRunContentRefuses: the row CLAIMS no_changes but
// the tree gained content since finalization — the probe re-run before
// spending must refuse (content belongs to the 17090 class; a "you did
// nothing" retry at a tree holding content would be a false claim).
func TestSCHEDGAP17092_ProbeReRunContentRefuses(t *testing.T) {
	const lane = "regained-proj-nrt"
	pool, db, proj, workdir := nrFixture(t, lane)
	nrWriteBoard(t, workdir, "open", "open", "open")
	if err := os.WriteFile(filepath.Join(workdir, "seed.txt"), []byte("changed"), 0o644); err != nil {
		t.Fatalf("modify seed: %v", err)
	}

	pool.scheduleNoopRetry(proj, nrNoChangesOutcome(lane, "regained-proj-nrt-t1", "sess-re"), true, db)

	if n := nrNoopRetryCount(t, db, lane); n != 0 {
		t.Fatalf("content-bearing tree fired %d retries, want 0 (probe re-run must refuse)", n)
	}
}

// TestSCHEDGAP17092_LaneBusyNoRetry: a lane already holding a queued/running
// tick must not get a second row this pass (the stranded-row lesson).
func TestSCHEDGAP17092_LaneBusyNoRetry(t *testing.T) {
	const lane = "busy-proj-nrt"
	pool, db, proj, workdir := nrFixture(t, lane)
	nrWriteBoard(t, workdir, "open", "open", "open")
	if _, err := db.Exec(
		`INSERT INTO ticks (id, project_name, status, spawned_at, created_at)
		 VALUES ('busy-proj-nrt-live', ?, 'running', datetime('now'), datetime('now'))`, lane,
	); err != nil {
		t.Fatalf("seed live tick: %v", err)
	}

	pool.scheduleNoopRetry(proj, nrNoChangesOutcome(lane, "busy-proj-nrt-t1", "sess-busy"), true, db)

	if n := nrNoopRetryCount(t, db, lane); n != 0 {
		t.Fatalf("busy lane fired %d retries, want 0", n)
	}
}

// TestSCHEDGAP17092_NoGatewayNoRetry: without a gateway client the retry is
// refused — a dispatch nobody can deliver is not spent (fail-closed).
func TestSCHEDGAP17092_NoGatewayNoRetry(t *testing.T) {
	const lane = "nogw-proj-nrt"
	db := newTestDB(t)
	workdir := sched16936GitRepo(t)
	sched16936Project(t, db, lane, workdir)
	pool := NewSlotPool(1, NewSpawner(db, 1), NewLifecycleTracker(db)) // NO gateway client
	proj := PackedProject{Name: lane, Workdir: workdir, PromptMode: "append"}
	nrWriteBoard(t, workdir, "open", "open", "open")

	pool.scheduleNoopRetry(proj, nrNoChangesOutcome(lane, "nogw-proj-nrt-t1", "sess-nogw"), true, db)

	if n := nrNoopRetryCount(t, db, lane); n != 0 {
		t.Fatalf("gateway-less pool fired %d retries, want 0", n)
	}
	if n := nrRetryTickCount(t, db, "nogw-proj-nrt-t1"); n != 0 {
		t.Fatalf("gateway-less pool enqueued %d retry rows, want 0", n)
	}
}

// TestSCHEDGAP17092_BuildPrompt pins the prompt contract: the from-tick, the
// ready-row ids in board order (capped), the board-work discipline, and no
// fabricated ids when none are readable.
func TestSCHEDGAP17092_BuildPrompt(t *testing.T) {
	ids := make([]string, 0, noopRetryPromptMaxRows+2)
	for i := 0; i < noopRetryPromptMaxRows+2; i++ {
		ids = append(ids, fmt.Sprintf("NR-%d", i+1))
	}
	prompt := buildNoopRetryPrompt("t-42", ids)
	for _, want := range []string{
		"t-42", "no_changes", "NR-1", "NR-8", "Pick up the next ready row",
		"commit it with proper authorship", "do NOT re-explore",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "NR-9") || strings.Contains(prompt, "NR-10") {
		t.Fatalf("prompt must cap the id list at %d rows:\n%s", noopRetryPromptMaxRows, prompt)
	}
	// No readable ids: the prompt must not fabricate any.
	bare := buildNoopRetryPrompt("t-1", nil)
	if strings.Contains(bare, "Pick up the next ready row") {
		t.Fatalf("empty id list must not render a dispatch instruction:\n%s", bare)
	}
	if !strings.Contains(bare, "re-check the board") {
		t.Fatalf("empty id list must tell the foreman to re-check the board:\n%s", bare)
	}
}

// TestSCHEDGAP17092_CapCountIsPerTick pins the SQL-audit arithmetic the cap
// rides on: the count is keyed by from_tick_id, so two lanes never share a
// budget and one tick never hides another's spend.
func TestSCHEDGAP17092_CapCountIsPerTick(t *testing.T) {
	db := newTestDB(t)
	now := time.Now().UTC()
	for _, tick := range []string{"tick-a", "tick-a", "tick-b"} {
		if _, err := db.Exec(
			`INSERT INTO noop_retries (project_name, from_tick_id, retry_tick_id, ready_rows, dispatched_row_id, evidence, created_at)
			 VALUES ('proj', ?, ?||'-nrt1', 2, 'NR-1', 'seed', ?)`,
			tick, tick, now.Format(time.RFC3339),
		); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	n, err := noopRetriesForTick(context.Background(), db, "tick-a")
	if err != nil {
		t.Fatalf("cap count: %v", err)
	}
	if n != 2 {
		t.Fatalf("tick-a count = %d, want 2 (spent — over the cap of %d)", n, MaxNoopRetriesPerTick)
	}
	n, err = noopRetriesForTick(context.Background(), db, "tick-b")
	if err != nil {
		t.Fatalf("cap count: %v", err)
	}
	if n != 1 {
		t.Fatalf("tick-b count = %d, want 1 (independent budget)", n)
	}
	n, err = noopRetriesForTick(context.Background(), db, "tick-never-ran")
	if err != nil {
		t.Fatalf("cap count: %v", err)
	}
	if n != 0 {
		t.Fatalf("untouched tick count = %d, want 0", n)
	}
}
