package scheduler

// SCHED-GAP-17090 — THE COMMIT-DISCIPLINE RESUME (Bane, 2026-11-29).
//
// THE WASTE. The recovery probe (SCHED-GAP-16936 piece 2) proved the fleet's
// failure shape: dry ticks whose worktrees hold real uncommitted CONTENT —
// 5 of 6 recent dry ticks were recovery_available (code-factory's modified
// scripts/board_read.py + tests, hermes-dagger's basetest receipts, …). The
// row honestly says "work is sitting on the floor", and then nothing picks it
// up: the next tick re-derives from scratch, or the content rots. The work
// was ALREADY DONE — the session just never committed it.
//
// THE FIX. When a tick finalizes COMPLETED and DRY (no commit, no file delta,
// no memory key) with recovery_state = recovery_available, the scheduler
// schedules ONE nudge tick that RESUMES the same session id through the
// SCHED-GAP-091 continuation machinery (lifecycle.Enqueue + SpawnEnqueued, so
// completion, delivery, timeout and the dedup guard are all inherited), with
// a COMMIT-DISCIPLINE prompt: your tick left uncommitted content (the probe's
// sample paths); commit it with proper authorship or explicitly hand off;
// do NOT start new work. No work is redone — the resume names the session id
// so the foreman inspects its previous session state instead of re-exploring.
//
// BOUNDED. At most MaxCommitDisciplineNudgesPerLanePerDay (2) nudges per lane
// per UTC day, enforced by a COUNT over commit_discipline_nudges (v96): the
// enforcement and the audit trail are the SAME rows, so the cap is
// SQL-auditable — one query answers how many nudges a lane spent, on which
// ticks, with which evidence.
//
// FAIL-CLOSED. The hook composes at the slot pool AFTER the post-hook path
// (the S13 POST composition point): the tick row and the normal dry handling
// are already durable, so this code can only ADD a nudge or walk away. Every
// failure — probe error, cap query error, enqueue error, ledger write error,
// even a panic — is a log line plus a return; it can never loop, never retry,
// never change the completed tick's outcome.
//
// BOOKKEEPING IS NOT CONTENT. The trigger is the persisted recovery verdict,
// which never counts .coding-hermes/ paths; the scheduling path additionally
// RE-PROBES before spending a nudge, so a tree that held only bookkeeping
// when the row was written can never fire one.

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"
)

// MaxCommitDisciplineNudgesPerLanePerDay caps commit-discipline resume nudges
// per lane per UTC day (SCHED-GAP-17090). Beyond the cap the lane's dry tick
// gets the ordinary handling and nothing else — the ledger, not a log line,
// is what makes that refusal auditable.
const MaxCommitDisciplineNudgesPerLanePerDay = 2

// commitDisciplineComponent is the events-table component this path stamps, so
// `SELECT … FROM events WHERE component='commit_discipline'` joins the ledger
// table for the full picture.
const commitDisciplineComponent = "commit_discipline"

// buildCommitDisciplinePrompt assembles the commit-discipline nudge prompt:
// WHAT happened (the tick ended dry with content on the floor), WHICH paths
// hold it (the probe's bounded sample), WHICH session to resume (the same
// session id — inspect it, do not re-explore), and the discipline itself:
// commit or hand off, never new work. The lane's project prompt re-applies
// through the normal spawn path via the PackedProject Prompt field (append).
func buildCommitDisciplinePrompt(sessionID, fromTickID string, paths []string) string {
	var b strings.Builder
	b.WriteString("[SCHEDULER COMMIT-DISCIPLINE: your tick " + fromTickID)
	b.WriteString(" left uncommitted content in the worktree")
	if len(paths) > 0 {
		b.WriteString(" (uncommitted paths: " + strings.Join(paths, ", ") + ")")
	}
	b.WriteString(". This is a RESUME of work you already did, not a new task: ")
	b.WriteString("commit it with proper authorship (conventional message, correct author/trailers) or explicitly hand it off (board note naming the handoff); ")
	b.WriteString("do NOT start new work.")
	if sessionID != "" {
		b.WriteString(" Previous session id: " + sessionID + " — inspect its state instead of re-exploring.")
	}
	b.WriteString("]\n")
	return b.String()
}

// commitDisciplineNudgesToday counts the ledger rows the lane already spent
// since the start of the current UTC day. This IS the cap: audit trail and
// enforcement are the same rows.
func commitDisciplineNudgesToday(ctx context.Context, db *sql.DB, project string, now time.Time) (int, error) {
	var n int
	err := db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM commit_discipline_nudges
WHERE project_name = ? AND created_at >= ?`,
		project, now.UTC().Truncate(24*time.Hour).Format(time.RFC3339)).Scan(&n)
	return n, err
}

// laneHasLiveTick reports whether the project currently holds a queued or
// running tick. A dry tick that just completed is terminal, so this is only
// true when a nudge, repair or manual spawn is already in flight — spending
// another nudge then would strand a second row for the same lane.
func laneHasLiveTick(ctx context.Context, db *sql.DB, project string) bool {
	var n int
	err := db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM ticks WHERE project_name = ? AND status IN ('queued','running')`,
		project).Scan(&n)
	if err != nil {
		// Fail-closed: an unreadable lane state is not a reason to nudge into
		// a possible collision.
		log.Printf("CD: %s lane liveness check failed: %v — skipping nudge", project, err)
		return true
	}
	return n > 0
}

// maybeScheduleCommitDisciplineResume is the composition wrapper the slot
// pool calls on the POST path, after the tick row is durable. It adds the
// runtime gates the core scheduling decision must not know about (a live
// gateway; no spawner, no nudge) and then delegates. Panics are contained:
// the normal dry handling already ran, so this function can only add work or
// walk away — never loop, never change the outcome.
func (p *SlotPool) maybeScheduleCommitDisciplineResume(proj PackedProject, outcome TickOutcome, noDeliver bool, db *sql.DB) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("CD: %s tick=%s resume scheduling panicked (%v) — normal dry handling stands", proj.Name, outcome.TickID, r)
		}
	}()
	if p.spawner == nil {
		// A standalone pool cannot spawn anything — no nudge.
		return
	}
	p.scheduleCommitDisciplineResume(proj, outcome, noDeliver, db)
}

// scheduleCommitDisciplineResume is the core decision (SCHED-GAP-17090): a
// COMPLETED DRY tick whose persisted recovery verdict is recovery_available
// gets ONE bounded, ledger-recorded commit-discipline nudge for the same lane,
// reusing the SCHED-GAP-091 continuation machinery. Callers that cannot spawn
// (no gateway) must use maybeScheduleCommitDisciplineResume; the tests call
// this directly so the decision itself is exercised without a gateway.
func (p *SlotPool) scheduleCommitDisciplineResume(proj PackedProject, outcome TickOutcome, noDeliver bool, db *sql.DB) {
	// Completed DRY only: a productive tick, a failure (the repair ledger owns
	// that path) and a timeout never reach the nudge.
	if outcome.Status != TickCompleted {
		return
	}
	if outcome.Commits > 0 || outcome.FilesChanged > 0 || outcome.MemoryKeys > 0 {
		return
	}
	if db == nil || p.lifecycle == nil {
		return
	}
	if outcome.RecoveryState != RecoveryStateAvailable {
		// no_changes (genuinely clean — includes bookkeeping-only trees, which
		// the probe never counts as content) and not_probed (unmeasured) are
		// both refusals. "Could not measure" is not "dirty".
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Re-probe before spending anything: the row's verdict was taken at
	// finalization; the tree may have been harvested since. This also is the
	// hard bookkeeping guarantee — a .coding-hermes-only tree probes as
	// no_changes and the nudge dies here.
	probe := probeProjectRecovery(ctx, db, outcome.Project, outcome.TickID)
	if probe.State != RecoveryStateAvailable || probe.Modified+probe.Untracked <= 0 {
		log.Printf("CD: %s tick=%s re-probe says %s (modified=%d untracked=%d bookkeeping=%d) — no nudge",
			outcome.Project, outcome.TickID, probe.State, probe.Modified, probe.Untracked, probe.Bookkeeping)
		return
	}

	// Bounded: the per-lane-per-day cap is a COUNT on the ledger.
	now := p.clock().Now()
	spent, err := commitDisciplineNudgesToday(ctx, db, outcome.Project, now)
	if err != nil {
		log.Printf("CD: %s tick=%s cap query failed: %v — no nudge (fail-closed)", outcome.Project, outcome.TickID, err)
		return
	}
	if spent >= MaxCommitDisciplineNudgesPerLanePerDay {
		log.Printf("CD: %s tick=%s cap exhausted (%d/%d today) — normal dry handling stands",
			outcome.Project, outcome.TickID, spent, MaxCommitDisciplineNudgesPerLanePerDay)
		return
	}
	if laneHasLiveTick(ctx, db, outcome.Project) {
		log.Printf("CD: %s tick=%s lane holds a queued/running tick — no nudge this pass", outcome.Project, outcome.TickID)
		return
	}
	// Gateway gate LAST, not first (the dispatch tests taught this the hard
	// way): GatewayAvailable is a live PING, and pinging on every completed
	// dry tick would put scheduler traffic on a gateway a remote-lane tick
	// must never touch. The gate runs only once every pure gate has already
	// decided a nudge is warranted — a dead gateway then costs a log line and
	// the normal dry handling stands (fail-closed).
	if !p.spawner.GatewayAvailable() {
		log.Printf("CD: %s tick=%s gateway unavailable — no commit-discipline nudge", outcome.Project, outcome.TickID)
		return
	}

	nudgeTickID := fmt.Sprintf("%s-cdn%d", outcome.TickID, spent+1)
	if err := p.lifecycle.Enqueue(outcome.Project, nudgeTickID); err != nil {
		// Fail-closed: without the row the nudge tick would be invisible in
		// /ticks and never terminal (the SCHED-GAP-091 lesson). No row, no
		// nudge, no ledger write.
		log.Printf("CD: %s tick=%s enqueue nudge %s: %v — no nudge", outcome.Project, outcome.TickID, nudgeTickID, err)
		return
	}

	// Ledger BEFORE the spawn: the row exists even if the spawn below fails,
	// so the audit trail cannot miss a nudge the fleet spent.
	paths := probe.Samples
	dirtyPaths := strings.Join(paths, ",")
	if probe.Modified+probe.Untracked > len(paths) {
		dirtyPaths = fmt.Sprintf("%s (+%d more, counts m=%d u=%d)",
			dirtyPaths, probe.Modified+probe.Untracked-len(paths), probe.Modified, probe.Untracked)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO commit_discipline_nudges (project_name, from_tick_id, nudge_tick_id, session_id, dirty_paths, created_at)
VALUES (?, ?, ?, ?, ?, ?)`,
		outcome.Project, outcome.TickID, nudgeTickID, outcome.SessionID, dirtyPaths,
		now.Format(time.RFC3339)); err != nil {
		// The nudge row is already enqueued — stranding it would be worse than
		// an under-counted ledger. Log loudly and proceed.
		log.Printf("CD: %s nudge %s LEDGER WRITE FAILED: %v — nudge still spent", outcome.Project, nudgeTickID, err)
	}

	// SCHED-GAP-091 machinery: the nudge rides SpawnEnqueued so completion,
	// delivery, timeout and the pool's dedup guard are all inherited. The
	// prompt rides as append so the lane's project prompt re-applies; the
	// session id inside the prompt is what makes it a RESUME.
	nudged := proj
	nudged.Prompt = buildCommitDisciplinePrompt(outcome.SessionID, outcome.TickID, paths)
	nudged.PromptMode = "append"
	nudged.ResumeSelectedRowIDs = ""
	p.SpawnEnqueued(nudged, nudgeTickID, now, noDeliver, db)

	log.Printf("CD: %s tick=%s nudged commit-discipline resume as %s (session %s, paths: %s, %d/%d today)",
		outcome.Project, outcome.TickID, nudgeTickID, outcome.SessionID, dirtyPaths, spent+1, MaxCommitDisciplineNudgesPerLanePerDay)
	if p.events != nil {
		details := map[string]any{
			"project":       outcome.Project,
			"tick_id":       outcome.TickID,
			"nudge_tick_id": nudgeTickID,
			"session_id":    outcome.SessionID,
			"dirty_paths":   paths,
			"spent_today":   spent + 1,
			"cap":           MaxCommitDisciplineNudgesPerLanePerDay,
		}
		p.events.Emit(context.Background(), SeverityMedium, commitDisciplineComponent,
			fmt.Sprintf("dry tick with uncommitted content — commit-discipline resume nudged (%s, %d/%d today)",
				nudgeTickID, spent+1, MaxCommitDisciplineNudgesPerLanePerDay), details)
	}
}
