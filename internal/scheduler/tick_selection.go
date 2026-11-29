package scheduler

import (
	"database/sql"
	"log"
	"strings"

	"github.com/coding-hermes/scheduler/internal/database"
)

// SCHED-GAP-17022 — the per-tick BOARD-ROW selection receipt.
//
// The defect this closes: the operator-shutdown abort path stamped
// ticks.selected_row_ids from tick_dispatch.lane — the dispatch receipt's
// LANE/agent names — and fell back to the project name when no dispatch
// receipt existed. The "persisted selection" was therefore always a lane
// name, and the resumed_after_abort prompt told the fresh attempt to
// re-select a lane instead of board rows.
//
// The receipt store is the tick's OWN row (migration 90 declared
// ticks.selected_row_ids for exactly this; "tick_dispatch or equivalent"
// keyed per tick — a ticks column keyed by the tick id is the strongest
// per-tick keying there is). What changed is the SOURCE and the LIFECYCLE:
//
//   - WRITE at admission (persistTickSelectionReceipt, called from the slot
//     pool's spawn body once the tick row exists): a fresh admission of a
//     board-driven (tasks-mode) lane records the workable row ids the lane
//     was selected against — in board order, capped at
//     selectionReceiptMaxRows. A resume carry-forward
//     (PackedProject.ResumeSelectedRowIDs) is persisted verbatim instead —
//     no re-discovery — so the fresh attempt's receipt IS the aborted
//     tick's selection.
//   - READ at abort (Loop.persistedSelectionForTick): the tick's own ids.
//     No dispatch receipt, no project-name fallback — a lane name is never
//     a row id, so a tick with no receipt reads the honest empty string.
//
// Everything here is OBSERVABILITY + continuity input, never a gate: the
// receipt write is best-effort and logged on failure, exactly like the
// admission stamp it sits beside.
//
// Lifecycle note: lifecycle.Complete writes outcome.SelectedRowIDs
// verbatim, so a NORMAL completion rewrites the column with "" (the empty
// value it always carried for non-abort completions). That is correct —
// the receipt's only consumer window is spawn → abort → resume, and the
// abort path re-persists the same ids through its own Complete call before
// the row is stamped orphaned.

// persistTickSelectionReceipt records the tick's board-row selection on its
// own row. Called from the slot pool spawn body AFTER the tick row exists
// (the pre-1597 ordering lesson: an UPDATE before the row matches nothing).
// Best-effort: a failure costs one log line, never the spawn.
func persistTickSelectionReceipt(db *sql.DB, proj PackedProject, tickID string) {
	if db == nil || tickID == "" {
		return
	}
	ids := proj.ResumeSelectedRowIDs
	if ids == "" {
		// Fresh admission: the workable rows the lane was selected
		// against. Board-driven lanes only (SCHED-GAP-124 vocabulary)
		// with a locally readable board — a cooldown-paced lane was not
		// selected FOR board rows, and a remote workdir has no board to
		// scan here.
		if admissionModeForProject(db, proj.Name) != database.AdmissionModeTasks || proj.Workdir == "" {
			return
		}
		if rowIDs, ok := boardWorkableRowIDs(proj.Workdir); ok && len(rowIDs) > 0 {
			ids = strings.Join(rowIDs, ",")
		}
	}
	if ids == "" {
		// No selection to persist — absence is the honest "nothing was
		// selectable / nothing was carried forward", never a fabricated set.
		return
	}
	if _, err := db.Exec(`UPDATE ticks SET selected_row_ids = ? WHERE id = ?`, ids, tickID); err != nil {
		log.Printf("ADMIT: selection receipt tick %s (%s): %v", tickID, proj.Name, err)
	}
}
