package scheduler

// SCHED-GAP-17022 — the aborted tick's persisted BOARD-ROW selection, and the
// fresh attempt that re-selects exactly those ids.
//
// The defect (SCHED-SHUTDOWN-001 follow-up): the abort path stamped
// ticks.selected_row_ids from persistedSelectionForTick, which read
// tick_dispatch.lane — the dispatch receipt's LANE/agent names — and fell
// back to the project name when no dispatch receipt existed. Either way the
// persisted "selection" was a lane name, never a board-row id, so the
// operator-restart resume prompt told the fresh attempt to re-select a lane
// instead of rows.
//
// The acceptance (board row SCHED-GAP-17022):
//
//  1. the aborted tick's selected board-row ids are persisted keyed per tick
//     (the tick's own row is the per-tick receipt — "tick_dispatch or
//     equivalent") as ROW IDS, never lane names;
//  2. resume-after-abort re-selects exactly those persisted ids BEFORE fresh
//     discovery, and the fresh attempt records resumed_after_abort;
//  3. tests prove both halves.
//
// The red-proof discipline (COS correction): the existing Resume test list
// was already nonempty, so the red proof is THIS test — the new re-selection
// test — added first and run against the unfixed code. Pre-fix it fails at
// assertion (1): the abort overwrites the tick's ids with the dispatch
// receipt's lane name ("cf-node-a") instead of persisting the row ids.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coding-hermes/scheduler/internal/clock"
	"github.com/coding-hermes/scheduler/internal/database"
)

func TestSCHEDGAP17022_ResumeReSelectsPersistedRowIDs(t *testing.T) {
	// Pin the operator-restart class deterministically: the worker shell may
	// carry the env either way (SCHED-GAP-091 drain-test precedent).
	t.Setenv(EnvOperatorRestartApproved, "1")

	db := newTestDB(t)
	mustCreateProjectINFRA012(t, db, "17022-resume")
	insertRunningTick(t, db, "17022-tick", "17022-resume", 0)

	// A bus-dispatch receipt whose LANE name must never read as the tick's
	// board selection (the pre-17022 defect's source), and the tick's own
	// per-tick board-row selection: two workable rows.
	if _, err := db.Exec(
		`INSERT INTO tick_dispatch (tick_id, lane, agent, corr_id, state, updated_at)
		 VALUES ('17022-tick', 'cf-node-a', 'cf-node-a', 'corr-17022', 'dispatched', 'now')`); err != nil {
		t.Fatalf("seed tick_dispatch: %v", err)
	}
	if _, err := db.Exec(
		`UPDATE ticks SET selected_row_ids = 'CF-101,CF-102' WHERE id = '17022-tick'`); err != nil {
		t.Fatalf("seed selection: %v", err)
	}

	l := NewLoop(db, time.Minute, time.Hour, 10, 100, 5)
	l.noDeliver = true
	gw := newResumeGateway(t)
	gw.wire(l)

	// (1) Abort: the tick's persisted selection must remain the BOARD-ROW
	// ids — never the dispatch receipt's lane name, never the project name.
	l.abortInFlightTicks(false)
	if got := tickStatusOf(t, db, "17022-tick"); got != "aborted" {
		t.Fatalf("status = %q, want aborted", got)
	}
	var sel string
	if err := db.QueryRow(
		`SELECT selected_row_ids FROM ticks WHERE id = '17022-tick'`).Scan(&sel); err != nil {
		t.Fatalf("read aborted selection: %v", err)
	}
	if sel != "CF-101,CF-102" {
		t.Fatalf("aborted tick selected_row_ids = %q, want %q — the persisted selection must be board-row ids keyed per tick, never a lane name (SCHED-GAP-17022)",
			sel, "CF-101,CF-102")
	}

	// (2) Resume: the fresh attempt re-selects EXACTLY the persisted ids,
	// before any fresh board discovery.
	l.resumeOrphans("test")
	waitForTerminal(t, db, "17022-tick-nudge1", 10*time.Second)
	if gw.body.Load() == nil {
		t.Fatal("no nudge spawn captured")
	}
	var req struct {
		Input string `json:"input"`
	}
	if err := json.Unmarshal([]byte(*gw.body.Load()), &req); err != nil {
		t.Fatalf("decode nudge body: %v", err)
	}
	if !strings.Contains(req.Input, "resumed_after_abort") {
		t.Fatalf("nudge prompt missing the resumed_after_abort marker: %q", req.Input)
	}
	if !strings.Contains(req.Input, "CF-101,CF-102") {
		t.Fatalf("nudge prompt must re-select the persisted row ids CF-101,CF-102, got: %q", req.Input)
	}
	if !strings.Contains(req.Input, "before any fresh board discovery") {
		t.Fatalf("nudge prompt must order re-selection BEFORE fresh discovery: %q", req.Input)
	}
	if strings.Contains(req.Input, "cf-node-a") {
		t.Fatalf("nudge prompt leaked the dispatch lane name as a selection: %q", req.Input)
	}

	// (3) The fresh attempt RECORDS the resume: resumed_after_abort=1 and
	// the tick it resumed from, queryable on the fresh row.
	var marker int
	var fromTick string
	if err := db.QueryRow(
		`SELECT resumed_after_abort, resumed_from_tick FROM ticks WHERE id = '17022-tick-nudge1'`).
		Scan(&marker, &fromTick); err != nil {
		t.Fatalf("read resumed_after_abort marker: %v", err)
	}
	if marker != 1 {
		t.Fatalf("resumed_after_abort = %d, want 1 — the fresh attempt must record the resume", marker)
	}
	if fromTick != "17022-tick" {
		t.Fatalf("resumed_from_tick = %q, want 17022-tick", fromTick)
	}
}

// TestSCHEDGAP17022_AbortReaderHonestEmpty pins the reader contract with no
// ids in play: a tick with no selection receipt reads the honest empty —
// even with a dispatch receipt present — because a lane name is never a row
// id (the pre-17022 fallback fabricates one from tick_dispatch.lane).
func TestSCHEDGAP17022_AbortReaderHonestEmpty(t *testing.T) {
	db := newTestDB(t)
	mustCreateProjectINFRA012(t, db, "17022-empty")
	insertRunningTick(t, db, "17022-empty-tick", "17022-empty", 0)
	if _, err := db.Exec(
		`INSERT INTO tick_dispatch (tick_id, lane, agent, corr_id, state, updated_at)
		 VALUES ('17022-empty-tick', 'cf-node-b', 'cf-node-b', 'corr-17022-b', 'dispatched', 'now')`); err != nil {
		t.Fatalf("seed tick_dispatch: %v", err)
	}

	l := NewLoop(db, time.Minute, time.Hour, 10, 100, 5)
	if got := l.persistedSelectionForTick("17022-empty-tick"); got != "" {
		t.Fatalf("no-receipt tick selection = %q, want the honest empty — the dispatch receipt's lane name must never read as a board-row selection (SCHED-GAP-17022)", got)
	}
	if got := l.persistedSelectionForTick("no-such-tick"); got != "" {
		t.Fatalf("missing tick selection = %q, want the honest empty", got)
	}
}

// TestSCHEDGAP17022_ResumeReceiptCarriesSameRowIDs proves the chain across a
// SECOND abort: the fresh attempt's own selection receipt is the carried
// ids verbatim (no re-discovery), so if the fresh attempt is itself aborted
// its resume re-selects the same set.
func TestSCHEDGAP17022_ResumeReceiptCarriesSameRowIDs(t *testing.T) {
	t.Setenv(EnvOperatorRestartApproved, "1")

	db := newTestDB(t)
	mustCreateProjectINFRA012(t, db, "17022-chain")
	insertRunningTick(t, db, "17022-chain-tick", "17022-chain", 0)
	if _, err := db.Exec(
		`UPDATE ticks SET selected_row_ids = 'CF-201,CF-202' WHERE id = '17022-chain-tick'`); err != nil {
		t.Fatalf("seed selection: %v", err)
	}

	l := NewLoop(db, time.Minute, time.Hour, 10, 100, 5)
	l.noDeliver = true
	// The held gateway parks the fresh attempt mid-spawn, so its selection
	// receipt is observed before any completion rewrite (Complete writes
	// outcome.SelectedRowIDs verbatim — "" on a normal completion).
	gw := newHeldResumeGateway(t)
	gw.wire(l)

	l.abortInFlightTicks(false)
	l.resumeOrphans("test")
	waitForHeldSpawn(t, gw, 10*time.Second)

	var sel string
	if err := db.QueryRow(
		`SELECT selected_row_ids FROM ticks WHERE id = '17022-chain-tick-nudge1'`).Scan(&sel); err != nil {
		t.Fatalf("read fresh-attempt receipt: %v", err)
	}
	if sel != "CF-201,CF-202" {
		t.Fatalf("fresh attempt selected_row_ids = %q, want %q — the resume must carry the persisted ids forward verbatim (no re-discovery), so a second abort re-selects the same set (SCHED-GAP-17022)",
			sel, "CF-201,CF-202")
	}
	var marker int
	var fromTick string
	if err := db.QueryRow(
		`SELECT resumed_after_abort, resumed_from_tick FROM ticks WHERE id = '17022-chain-tick-nudge1'`).
		Scan(&marker, &fromTick); err != nil {
		t.Fatalf("read fresh-attempt marker: %v", err)
	}
	if marker != 1 || fromTick != "17022-chain-tick" {
		t.Fatalf("marker = %d/%q, want 1/17022-chain-tick", marker, fromTick)
	}

	gw.releaseAll()
	waitForSettled(t, db, 10*time.Second)
}

// TestSCHEDGAP17022_SpawnPersistsWorkableRowIDsReceipt proves the WRITE
// side for a fresh admission: a tasks-mode lane with a locally readable
// board records the workable row ids (open, unblocked, deps met) in board
// order — complete rows and unmet-dependency rows are excluded — while a
// cooldown-paced lane records nothing (the honest empty, never a fabricated
// selection).
func TestSCHEDGAP17022_SpawnPersistsWorkableRowIDsReceipt(t *testing.T) {
	db := newTestDB(t)
	sim := clock.NewManualSimClock(time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC))
	t.Cleanup(sim.Close)

	// Board fixture: CF-301 workable; CF-302 complete (excluded); CF-303
	// pending on an absent row (unmet — excluded).
	dir := nodrainWriteBoard(t,
		`{"id":"CF-301","status":"pending"}`,
		`{"id":"CF-302","status":"complete"}`,
		`{"id":"CF-303","status":"pending","depends_on":["CF-GHOST-9"]}`,
	)
	const projTasks = "17022-tasks"
	mustCreateProjectINFRA012(t, db, projTasks)
	if _, err := db.Exec(`UPDATE projects SET admission_mode = 'tasks', workdir = ? WHERE name = ?`, dir, projTasks); err != nil {
		t.Fatalf("set tasks mode + workdir: %v", err)
	}

	l := NewLoop(db, time.Minute, time.Hour, 10, 100, 5)
	l.noDeliver = true
	gw := newHeldResumeGateway(t)
	gw.wire(l)

	tickID := database.NextTickID(clock.WithClock(context.Background(), sim), projTasks)
	if err := l.lifecycle.Enqueue(projTasks, tickID); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	l.slotPool.SpawnEnqueued(PackedProject{Name: projTasks, Workdir: dir}, tickID, sim.Now(), true, db)
	waitForHeldSpawn(t, gw, 10*time.Second)

	var sel string
	if err := db.QueryRow(`SELECT selected_row_ids FROM ticks WHERE id = ?`, tickID).Scan(&sel); err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	if sel != "CF-301" {
		t.Fatalf("tasks-mode admission receipt = %q, want %q — the per-tick selection must persist the workable board-row ids only (complete and unmet-dependency rows excluded) (SCHED-GAP-17022)",
			sel, "CF-301")
	}
	gw.releaseAll()
	waitForSettled(t, db, 10*time.Second)

	// The cooldown-paced control: same board available, but the lane is not
	// driven by it — no selection receipt may appear.
	const projCooldown = "17022-cooldown"
	mustCreateProjectINFRA012(t, db, projCooldown)
	if _, err := db.Exec(`UPDATE projects SET workdir = ? WHERE name = ?`, dir, projCooldown); err != nil {
		t.Fatalf("set workdir: %v", err)
	}
	tickID2 := database.NextTickID(clock.WithClock(context.Background(), sim), projCooldown)
	if err := l.lifecycle.Enqueue(projCooldown, tickID2); err != nil {
		t.Fatalf("enqueue 2: %v", err)
	}
	l.slotPool.SpawnEnqueued(PackedProject{Name: projCooldown, Workdir: dir}, tickID2, sim.Now(), true, db)
	waitForHeldSpawn(t, gw, 10*time.Second)

	var sel2 string
	if err := db.QueryRow(`SELECT selected_row_ids FROM ticks WHERE id = ?`, tickID2).Scan(&sel2); err != nil {
		t.Fatalf("read cooldown receipt: %v", err)
	}
	if sel2 != "" {
		t.Fatalf("cooldown-mode receipt = %q, want the honest empty — a lane not selected FOR board rows must not carry a fabricated selection (SCHED-GAP-17022)", sel2)
	}
	gw.releaseAll()
	waitForSettled(t, db, 10*time.Second)
}
