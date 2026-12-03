package scheduler

// SCHED-GAP-17092 — NOOP-RETRY-IN-TICK (lever 3, owner-approved 2026-11-29).
//
// THE WASTE. The auger class: a tick finalizes COMPLETED and DRY — no commit,
// no file delta, no memory key — with recovery_state = no_changes (the model
// ran, did nothing, the tree is clean), while the lane board still holds two
// or more READY, INDEPENDENT rows. The row honestly says "nothing landed",
// and then the tick ends, and the ready rows wait for the next tick slot —
// a whole slot-and-session budget spent discovering idleness while
// dispatchable work sat on the board (the SCHED-GAP-1655/1656 no-op-tick
// waste class, one level deeper: the board WAS dispatchable).
//
// THE FIX. At the S13 POST composition point (the same point the
// SCHED-GAP-17090 commit-discipline resume composes at), a dry no_changes
// finalization whose lane census — the ONE shared workability scanner
// boardWorkableRows (SCHED-GAP-17039 doctrine: no second parser) — reports
// >= 2 ready rows re-dispatches the NEXT ready row within the SAME tick
// budget, through the SCHED-GAP-091 continuation machinery (lifecycle.Enqueue
// + SpawnEnqueued, so completion, delivery, timeout and the dedup guard are
// all inherited). The prompt names the ready rows so the foreman picks up
// real board work instead of re-exploring.
//
// CLASS BOUNDARY. This lever keys ONLY on no_changes. recovery_available is
// SCHED-GAP-17090's class (the commit-discipline resume; content on the
// floor) and never reaches this code; not_probed and the empty verdict
// refuse too — "could not measure" is not "clean". Before spending anything
// the probe is RE-RUN: a tree that GAINED content since finalization belongs
// to 17090's class, not ours, and the lever walks away.
//
// BOUNDED. At most MaxNoopRetriesPerTick (1) re-dispatch per finalizing
// tick, enforced by a COUNT over noop_retries (v98) keyed by from_tick_id —
// the enforcement and the audit trail are the SAME rows, so the cap is
// SQL-auditable. Never chained: a tick that is itself a noop-retry (it
// appears as some row's retry_tick_id) never re-arms the lever — a retry's
// own dry finalization gets the ordinary dry handling only.
//
// FAIL-CLOSED. The hook composes at the slot pool AFTER the post-hook path
// and after the 17090 hook: the tick row and the normal dry handling are
// already durable, so this code can only ADD a dispatch or walk away. Every
// failure — probe error, census ok=false, cap query error, enqueue error,
// ledger write error, a busy lane, a dead gateway, even a panic — is a log
// line plus a return; it can never loop, never chain, never change the
// completed tick's outcome.

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"
)

// MaxNoopRetriesPerTick caps the lever at ONE re-dispatch per finalizing
// tick (SCHED-GAP-17092). A second dry event inside the same tick budget —
// including a second call for the same from-tick — gets the ordinary dry
// handling and nothing else.
const MaxNoopRetriesPerTick = 1

// MinNoopRetryReadyRows is the smallest ready-row census that justifies a
// noop-retry (SCHED-GAP-17092). Below it the dry tick is the honest end of
// the lane's work — re-dispatching into one remaining row is what the next
// ordinary tick slot is for; this lever exists for the "the board was full
// and the session still did nothing" shape.
const MinNoopRetryReadyRows = 2

// noopRetryComponent is the events-table component this path stamps, so
// `SELECT … FROM events WHERE component='noop_retry'` joins the v98 ledger
// table for the full picture (the commit_discipline precedent).
const noopRetryComponent = "noop_retry"

// noopRetryPromptMaxRows bounds the ready-row id list the prompt carries —
// the dispatch targets the FIRST ready row in board order; the rest are
// context. A board can hold dozens of workable rows; the prompt is a prompt,
// not a board dump (the selectionReceiptMaxRows lesson).
const noopRetryPromptMaxRows = 8

// buildNoopRetryPrompt assembles the noop-retry prompt: WHAT happened (the
// tick ended with no artifact while the board holds ready work), WHICH rows
// to pick up (ready, independent, board order — work the first one), and
// the discipline: real board work to completion, no re-exploring, no idle
// survey. Rides as append so the lane's project prompt re-applies (the
// 17090 precedent).
func buildNoopRetryPrompt(fromTickID string, rowIDs []string) string {
	var b strings.Builder
	b.WriteString("[SCHEDULER NOOP-RETRY: your tick " + fromTickID)
	b.WriteString(" finished with no artifact (no_changes) while the lane board still holds ready, independent rows.")
	if len(rowIDs) > 0 {
		shown := rowIDs
		if len(shown) > noopRetryPromptMaxRows {
			shown = shown[:noopRetryPromptMaxRows]
		}
		b.WriteString(" Pick up the next ready row and work it to completion: " + strings.Join(shown, ", ") + ".")
	}
	b.WriteString(" This is board work you did not do, not a new survey: implement it, test it, commit it with proper authorship (conventional message, correct author/trailers), and update the board row; ")
	b.WriteString("do NOT re-explore what the previous tick already ruled out and do NOT end dry again.")
	if len(rowIDs) == 0 {
		b.WriteString(" No ready-row ids were readable — re-check the board yourself before acting.")
	}
	b.WriteString("]\n")
	return b.String()
}

// noopRetriesForTick counts the ledger rows the FROM-TICK already spent.
// This IS the per-tick cap: audit trail and enforcement are the same rows.
func noopRetriesForTick(ctx context.Context, db *sql.DB, fromTickID string) (int, error) {
	var n int
	err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM noop_retries WHERE from_tick_id = ?`, fromTickID).Scan(&n)
	return n, err
}

// noopRetryIsChained reports whether the finalizing tick is ITSELF a
// noop-retry dispatch (it appears as some ledger row's retry_tick_id). A
// retry never re-arms the lever — cap 1 retry per finalize, never chained.
// An unreadable ledger refuses (fail-closed).
func noopRetryIsChained(ctx context.Context, db *sql.DB, tickID string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM noop_retries WHERE retry_tick_id = ?`, tickID).Scan(&n)
	return n > 0, err
}

// maybeScheduleNoopRetry is the composition wrapper the slot pool calls on
// the POST path, after the tick row is durable and after the 17090 hook ran.
// It adds the runtime gate the core decision must not know about (no
// spawner, no dispatch) and contains panics: the normal dry handling already
// ran, so this function can only add work or walk away — never loop, never
// change the outcome.
func (p *SlotPool) maybeScheduleNoopRetry(proj PackedProject, outcome TickOutcome, noDeliver bool, db *sql.DB) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("NOOP-RETRY: %s tick=%s scheduling panicked (%v) — normal dry handling stands",
				proj.Name, outcome.TickID, r)
		}
	}()
	if p.spawner == nil {
		// A standalone pool cannot spawn anything — no retry.
		return
	}
	p.scheduleNoopRetry(proj, outcome, noDeliver, db)
}

// scheduleNoopRetry is the core decision (SCHED-GAP-17092): a COMPLETED DRY
// tick whose persisted recovery verdict is no_changes, on a lane whose board
// reports >= 2 ready independent rows through boardWorkableRows, gets ONE
// bounded, ledger-recorded re-dispatch of the next ready row, reusing the
// SCHED-GAP-091 continuation machinery. Callers that cannot spawn (no
// gateway) must use maybeScheduleNoopRetry; the tests call this directly so
// the decision itself is exercised without a gateway.
func (p *SlotPool) scheduleNoopRetry(proj PackedProject, outcome TickOutcome, noDeliver bool, db *sql.DB) {
	// Completed DRY only: a productive tick landed its artifact, a failure
	// belongs to the repair ledger (SCHED-GAP-16936 piece 3), a timeout is a
	// liveness verdict, and a deferred tick never opened a session — none of
	// them is a noop.
	if outcome.Status != TickCompleted {
		return
	}
	if outcome.Commits > 0 || outcome.FilesChanged > 0 || outcome.MemoryKeys > 0 {
		return
	}
	if db == nil || p.lifecycle == nil {
		return
	}
	// Class boundary (the sibling contract): no_changes ONLY.
	// recovery_available is SCHED-GAP-17090's commit-discipline class; a
	// dirty tree is not idleness. not_probed and "" refuse too — an
	// unmeasured worktree is not evidence of a clean, idle run.
	if outcome.RecoveryState != RecoveryStateNoChanges {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Probe re-run BEFORE spending anything (fail-closed): the row's verdict
	// was taken at finalization. A tree that gained content since then is
	// 17090's class (content on the floor), not idleness — and firing a
	// "you did nothing" retry at a tree that holds content would be a false
	// claim about the run. The hard bookkeeping guarantee rides the same
	// re-probe: a .coding-hermes-only delta probes as no_changes and never
	// blocks the retry.
	probe := probeProjectRecovery(ctx, db, outcome.Project, outcome.TickID)
	if probe.State != RecoveryStateNoChanges {
		log.Printf("NOOP-RETRY: %s tick=%s re-probe says %s (modified=%d untracked=%d bookkeeping=%d) — no retry (content belongs to the commit-discipline class)",
			outcome.Project, outcome.TickID, probe.State, probe.Modified, probe.Untracked, probe.Bookkeeping)
		return
	}

	// The ready-row census — the ONE shared workability scanner
	// (SCHED-GAP-17039 doctrine: no second parser). ok=false (board absent,
	// unreadable, or failed mid-scan) refuses: an observation that is not
	// complete must never be acted on.
	workdir := proj.Workdir
	if workdir == "" {
		workdir = projectWorkdirColumn(db, outcome.Project)
	}
	if res := resolveTickRepo(db, outcome.Project, outcome.TickID, workdir); res.ok() {
		workdir = res.Dir
	}
	ready, ok := boardWorkableRows(workdir)
	if !ok {
		log.Printf("NOOP-RETRY: %s tick=%s board unreadable (%s) — no retry (fail-closed)",
			outcome.Project, outcome.TickID, workdir)
		return
	}
	if ready < MinNoopRetryReadyRows {
		// Fewer than two ready rows: the next ordinary tick slot is the
		// right vehicle for the one remaining row — no retry.
		return
	}
	rowIDs, okIDs := boardWorkableRowIDs(workdir)
	if !okIDs || len(rowIDs) == 0 {
		// The count said ready rows exist but the ids are unreadable —
		// dispatch anyway is wrong (the prompt would name nothing); refuse.
		log.Printf("NOOP-RETRY: %s tick=%s ready-row ids unreadable — no retry (fail-closed)",
			outcome.Project, outcome.TickID)
		return
	}

	// Bounded: the per-tick cap is a COUNT on the ledger for THIS from-tick.
	spent, err := noopRetriesForTick(ctx, db, outcome.TickID)
	if err != nil {
		log.Printf("NOOP-RETRY: %s tick=%s cap query failed: %v — no retry (fail-closed)",
			outcome.Project, outcome.TickID, err)
		return
	}
	if spent >= MaxNoopRetriesPerTick {
		log.Printf("NOOP-RETRY: %s tick=%s already spent its %d retry this finalize — normal dry handling stands",
			outcome.Project, outcome.TickID, spent)
		return
	}

	// Never chained: a tick that is itself a noop-retry never re-arms the
	// lever. Keyed on the ledger's retry_tick_id, not on id spelling.
	chained, err := noopRetryIsChained(ctx, db, outcome.TickID)
	if err != nil {
		log.Printf("NOOP-RETRY: %s tick=%s chain check failed: %v — no retry (fail-closed)",
			outcome.Project, outcome.TickID, err)
		return
	}
	if chained {
		log.Printf("NOOP-RETRY: %s tick=%s is itself a noop-retry — no chaining (cap 1 retry per finalize)",
			outcome.Project, outcome.TickID)
		return
	}

	if laneHasLiveTick(ctx, db, outcome.Project) {
		// A queued/running tick already holds the lane (this finalize's own
		// retry, a repair, a nudge or a manual spawn) — a second row would
		// strand (the SCHED-GAP-091 lesson).
		log.Printf("NOOP-RETRY: %s tick=%s lane holds a queued/running tick — no retry this pass",
			outcome.Project, outcome.TickID)
		return
	}

	// Gateway gate LAST (the dispatch tests' ordering lesson, same as 17090):
	// GatewayAvailable is a live PING — it runs only once every pure gate has
	// already decided a retry is warranted. A dead gateway costs a log line
	// and the normal dry handling stands.
	if !p.spawner.GatewayAvailable() {
		log.Printf("NOOP-RETRY: %s tick=%s gateway unavailable — no noop-retry",
			outcome.Project, outcome.TickID)
		return
	}

	retryTickID := fmt.Sprintf("%s-nrt%d", outcome.TickID, spent+1)
	if err := p.lifecycle.Enqueue(outcome.Project, retryTickID); err != nil {
		// Fail-closed: without the row the retry tick would be invisible in
		// /ticks and never terminal (the SCHED-GAP-091 lesson). No row, no
		// retry, no ledger write.
		log.Printf("NOOP-RETRY: %s tick=%s enqueue retry %s: %v — no retry",
			outcome.Project, outcome.TickID, retryTickID, err)
		return
	}

	// Ledger BEFORE the spawn: the row exists even if the spawn below fails,
	// so the audit trail cannot miss a retry the fleet spent. The evidence
	// names the class (dry no_changes), the census and the ready-row ids.
	dispatchedRow := rowIDs[0]
	evidence := fmt.Sprintf("dry no_changes; ready_rows=%d; ready ids: %s",
		ready, strings.Join(rowIDs, ","))
	now := p.clock().Now()
	if _, err := db.ExecContext(ctx, `
INSERT INTO noop_retries (project_name, from_tick_id, retry_tick_id, ready_rows, dispatched_row_id, evidence, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
		outcome.Project, outcome.TickID, retryTickID, ready, dispatchedRow, evidence,
		now.Format(time.RFC3339)); err != nil {
		// The retry row is already enqueued — stranding it would be worse
		// than an under-counted ledger. Log loudly and proceed.
		log.Printf("NOOP-RETRY: %s retry %s LEDGER WRITE FAILED: %v — retry still spent",
			outcome.Project, retryTickID, err)
	}

	// SCHED-GAP-091 machinery: the retry rides SpawnEnqueued so completion,
	// delivery, timeout and the pool's dedup guard are all inherited. The
	// prompt rides as append so the lane's project prompt re-applies; the
	// ready-row ids inside the prompt are what make it board work.
	retried := proj
	retried.Prompt = buildNoopRetryPrompt(outcome.TickID, rowIDs)
	retried.PromptMode = "append"
	retried.ResumeSelectedRowIDs = ""
	p.SpawnEnqueued(retried, retryTickID, now, noDeliver, db)

	log.Printf("NOOP-RETRY: %s tick=%s re-dispatched ready row %s as %s (ready_rows=%d of %s)",
		outcome.Project, outcome.TickID, dispatchedRow, retryTickID, ready, workdir)
	if p.events != nil {
		details := map[string]any{
			"project":           outcome.Project,
			"tick_id":           outcome.TickID,
			"retry_tick_id":     retryTickID,
			"ready_rows":        ready,
			"dispatched_row_id": dispatchedRow,
			"ready_row_ids":     rowIDs,
		}
		p.events.Emit(context.Background(), SeverityMedium, noopRetryComponent,
			fmt.Sprintf("dry no_changes tick — re-dispatched ready row %s in-tick (%s, %d ready rows)",
				dispatchedRow, retryTickID, ready), details)
	}
}
