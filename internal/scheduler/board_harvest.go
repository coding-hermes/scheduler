package scheduler

// SCHED-GAP-17041: a lane tick that appends board rows and then FAILS used to
// strand them in the working tree — invisible to every committed-tree reader
// and every worktree worker, until some later steward pass committed them by
// hand (2026-11-24 counter-example: the review lane's failed tick appended
// QA-CODING-HERMES-SCHEDULER-REVIEW-002/-003 and exited; the committed tree
// read 962 rows against 964 on disk for 32 minutes).
//
// The row-appending path lives inside the lane's session (the model appends
// rows and commits, or doesn't). The scheduler cannot make a failed session
// commit, but finalization IS the supervisor sweep point: complete() is the
// single choke point every terminal outcome passes through, well inside a
// sweep interval. So at finalization the scheduler harvests any uncommitted
// changes under .coding-hermes/board/ in the project's resolved git workdir:
// stage them (pathspec-limited — a sibling's staged CODE files can never ride
// along), commit them as one board-only commit, push, and log the result.
//
// Contract:
//   - Best-effort, never fails the tick: every error is logged at the tick
//     line and the fleet-strand-push cron remains the backstop. The terminal
//     UPDATE below must run even when the harvest cannot.
//   - Scoped to .coding-hermes/board/ in BOTH the staging and the commit
//     pathspec (SCHED-GAP-1699's inverse: a board harvest must never touch a
//     code path). The commit is therefore exactly the shape the
//     board-commit-guard classifies as board-truthkeeping.
//   - Runs only for the three lifecycle-terminal statuses (completed, failed,
//     timeout). Deferred/aborted rows are left untouched: a deferral is not a
//     termination the lane saw, and an operator abort may be mid-audit.
//   - Idempotent: a clean board dir is a no-op (no commit, no push), so a
//     reconcile path completing a stale row cannot mint empty commits.

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"
)

// boardHarvestPathspec is the only path this sweep may stage or commit —
// the board directory relative to the repo root (POSIX form, the form git
// reports paths in). Mirrors board_guard.go's boardPathPrefix.
const boardHarvestPathspec = ".coding-hermes/board/"

// boardHarvestTimeout bounds the status+stage+commit leg of the harvest. The
// push leg carries pushTickWork's own 60s bound.
const boardHarvestTimeout = 30 * time.Second

// harvestStrandedBoardRows commits and pushes uncommitted board-dir changes in
// the project's resolved git workdir. Called from lifecycle.complete so the
// sweep fires at tick terminalization for EVERY terminal outcome — a failed
// tick's appended rows no longer wait for a human steward.
func harvestStrandedBoardRows(db *sql.DB, project, tickID string) {
	if db == nil || strings.TrimSpace(project) == "" {
		return
	}
	// Same workdir resolution the measurement/push sites share
	// (SCHED-GAP-17045 seam): the registered workdir when it IS a git
	// checkout, else repo_url's local: checkout — never the registered
	// stand-in dir blind.
	res := resolveTickRepo(db, project, tickID, "")
	if !res.ok() {
		return
	}
	workdir := res.Dir
	ctx, cancel := context.WithTimeout(context.Background(), boardHarvestTimeout)
	defer cancel()

	dirty, err := boardStatusPaths(ctx, workdir)
	if err != nil {
		log.Printf("BOARD-HARVEST: %s tick=%s skipped (status probe failed: %v)", project, tickID, err)
		return
	}
	if len(dirty) == 0 {
		return // clean board dir: nothing stranded, no commit, no push
	}
	if out, err := runGit(ctx, workdir, append([]string{"add", "--"}, dirty...)...); err != nil {
		log.Printf("BOARD-HARVEST: %s tick=%s git add failed: %v", project, tickID, firstClause(err.Error(), out))
		return
	}
	// Scoped quiet guard — same discipline as the DAGGER-0903 empty-expansion
	// trap: stage first, then verify the STAGED board set is non-empty before
	// any commit can run.
	if out, err := runGit(ctx, workdir, "diff", "--cached", "--quiet", "--", boardHarvestPathspec); err == nil {
		log.Printf("BOARD-HARVEST: %s tick=%s nothing staged after add (paths %v) — skipping commit", project, tickID, dirty)
		return
	} else if !strings.Contains(err.Error(), "exit status 1") {
		log.Printf("BOARD-HARVEST: %s tick=%s staged-diff probe failed: %v", project, tickID, firstClause(err.Error(), out))
		return
	}
	msg := fmt.Sprintf("chore(board): harvest stranded board rows from tick %s (SCHED-GAP-17041)", tickID)
	if out, err := runGit(ctx, workdir, "commit", "-m", msg, "--", boardHarvestPathspec); err != nil {
		log.Printf("BOARD-HARVEST: %s tick=%s commit failed: %v", project, tickID, firstClause(err.Error(), out))
		return
	}
	log.Printf("BOARD-HARVEST: %s tick=%s committed stranded board rows: %v", project, tickID, dirty)
	// Push best-effort: the AC's committed-tree read is against origin, and
	// the completed branch's pushTickWork only runs for ticks with code
	// commits — a board-append-only tick (the exact counter-example shape)
	// would otherwise stay local.
	if ok, detail := pushTickWork(workdir); ok {
		log.Printf("BOARD-HARVEST: %s tick=%s push %s", project, tickID, detail)
	} else {
		log.Printf("BOARD-HARVEST: %s tick=%s push STRANDED (%s)", project, tickID, detail)
	}
}

// boardStatusPaths returns the worktree paths `git status --porcelain` reports
// under the board pathspec, normalized to plain pathspecs (rename arrows and
// quoting resolved) so they can be fed back to `git add --`.
func boardStatusPaths(ctx context.Context, workdir string) ([]string, error) {
	out, err := runGit(ctx, workdir, "status", "--porcelain", "--", boardHarvestPathspec)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 4 {
			continue
		}
		rest := line[3:] // skip XY status and the single separator space
		if line[0] == 'R' || line[0] == 'C' {
			// Rename/copy: "old -> new" — the NEW path is what git add needs
			// (staging it records the rename; the old path's deletion rides
			// the same entry).
			if i := strings.Index(rest, " -> "); i >= 0 {
				rest = rest[i+4:]
			}
		}
		rest = strings.Trim(rest, `"`) // git quotes paths with special chars
		if rest != "" {
			paths = append(paths, rest)
		}
	}
	return paths, nil
}
