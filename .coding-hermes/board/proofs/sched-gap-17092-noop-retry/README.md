# SCHED-GAP-17092 evidence — tick-finalize + ready-row anchors for noop-retry-in-tick

Measured 2026-11-30 by the lever-board-filing lane (read-only on the live
scheduler; everything below is read from origin/main tip 41070314).

## Hook points (read this code before implementing)

1. Tick finalization composes at `internal/scheduler/slot_pool.go`:
   the goroutine calls `p.completeTick(proj, outcome, noDeliver)` (~908,
   SCHED-GAP-16936 pieces 2+3) and then the S13 POST-hook block, where
   SCHED-GAP-17090's `p.maybeScheduleCommitDisciplineResume(proj, outcome,
   noDeliver, db)` composes at line ~923 — after the tick row and the
   recovery verdict are durable ("a POST failure raises events ... never
   changes the outcome that was just written").
2. Dry-with-no_changes is decided in `internal/scheduler/lifecycle.go`:
   `recoveryProbeOwed` + `probeProjectRecovery` write `outcome.RecoveryState`
   into the SAME single finalization UPDATE (~576-580); the dry sentinel sets
   `outcome.Error = "no_changes"` (~625-640) only when Status=TickCompleted,
   Commits<=0, FilesChanged<=0, MemoryKeys<=0 and RecoveryState !=
   "recovery_available".
3. Re-dispatch machinery precedent: `commit_discipline.go` schedules one
   nudge through `lifecycle.Enqueue` (~199) + `p.SpawnEnqueued(...)` (~233)
   — the SCHED-GAP-091 continuation machinery (completion, delivery, timeout
   and dedup guards inherited).
4. Ready-row census: `boardWorkableRows(workdir)` —
   `internal/scheduler/board_workable.go:84` — the ONE shared workability
   scanner (open by fleet vocabulary, not blocked, depends_on resolved,
   fixture/perpetual/deferred excluded; SCHED-GAP-17039 doctrine: no second
   parser). Already wired for the wake path's zero-ready refusal
   (board_wake.go:446-479).
5. Ledger precedent: `commit_discipline_nudges` (migration v97,
   commit_discipline.go:50-59). `internal/database/migrations.go:30` pins
   `latestMigration = 97` — the new ledger table is migration v98.

## Sibling contract

- SCHED-GAP-17090 (complete, run 6dfcd26c) owns the `recovery_available`
  class (commit-discipline resume nudge, cap 2/lane/day).
- SCHED-GAP-17089 (pending) owns the infra-requeue lever-4 work — its AC
  shape (RED-PROOF directions + class boundaries + scope-and-dry-run) is the
  template this row follows.
- This row owns the `no_changes` class ONLY (the auger class: model ran,
  did nothing, clean tree) — lever 3, owner-approved 2026-11-29.
