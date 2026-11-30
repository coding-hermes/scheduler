# CFG-SITREP-1 verification evidence — 2026-11-30 (tick coding-hermes-scheduler-foreman-2026-11-30-18-11-54)

Row acceptance: "Either scheduler row enabled=0 for project-sitrep-print and no tick in the
following 24h, or the lane's command prints through an allowed path and one receipt is
observed on the RP850." — FIRST ARM VERIFIED.

## Disable (previous tick, 2026-11-29T21:52:12Z)

Scheduler API PUT 200: enabled=0, disabled_by=api, reason=owner ruling (summary-lane ban;
script logs refused every run: "sitrep REFUSED: per-tick receipts off").

## Probes run this tick (~2026-11-30T18:30-05:00), DB ~/.hermes/coding-hermes/scheduler.db

1. `SELECT name, enabled, disabled_by FROM projects WHERE name LIKE '%sitrep%'`
   -> project-sitrep-print | 0 | api

2. `SELECT COUNT(*) FROM ticks WHERE project_name LIKE '%sitrep%' AND created_at >= '2026-11-29T21:52:00' AND created_at <= '2026-11-30T21:52:59'`
   -> 0  (ZERO ticks in the 24h window following the disable)

3. `SELECT id, created_at, status, outcome FROM ticks WHERE project_name LIKE '%sitrep%' ORDER BY created_at DESC LIMIT 3`
   -> project-sitrep-print-2026-11-29-10-12-45 | 2026-11-29T05:12:45-05:00 | completed | dry_run
      (last sitrep tick EVER — before the disable; nothing after 2026-11-29T21:52Z)

All-time sitrep tick count: 218, all pre-disable.

## Verdict

Both clauses of the acceptance's first option hold: enabled=0 (re-read this tick) and
zero ticks in the following 24h window (ended 2026-11-30T21:52Z, ~3.5h before this probe).
Row closeable as complete.
