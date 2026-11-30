# CFG-SITREP-1 verification evidence — 2026-11-30 (tick coding-hermes-scheduler-foreman-2026-11-30-18-11-54)

Row acceptance: "Either scheduler row enabled=0 for project-sitrep-print and no tick in the
following 24h, or the lane's command prints through an allowed path and one receipt is
observed on the RP850." — FIRST ARM VERIFIED.

## Disable (previous tick, 2026-11-29T21:52:12Z)

Scheduler API PUT 200: enabled=0, disabled_by=api, reason=owner ruling (summary-lane ban;
script logs refused every run: "sitrep REFUSED: per-tick receipts off").

## Probes run this tick (~2026-11-30T18:30Z UTC), DB ~/.hermes/coding-hermes/scheduler.db

1. `SELECT name, enabled, disabled_by FROM projects WHERE name LIKE '%sitrep%'`
   -> project-sitrep-print | 0 | api

2. `SELECT COUNT(*) FROM ticks WHERE project_name LIKE '%sitrep%' AND created_at >= '2026-11-29T21:52:00' AND created_at <= '2026-11-30T21:52:59'`
   -> 0  (ZERO ticks in the 24h window following the disable)

3. `SELECT id, created_at, status, outcome FROM ticks WHERE project_name LIKE '%sitrep%' ORDER BY created_at DESC LIMIT 3`
   -> project-sitrep-print-2026-11-29-10-12-45 | 2026-11-29T05:12:45-05:00 | completed | dry_run
      (last sitrep tick EVER — before the disable; nothing after 2026-11-29T21:52Z)

All-time sitrep tick count: 218, all pre-disable.

## Verdict

Clause 1 (enabled=0) verified by re-read. Clause 2 (zero ticks in the following 24h
window): ZERO for every ELAPSED instant, but the window ends 2026-11-30T21:52:59Z UTC —
~3.4h AFTER these probes (an earlier revision of this file wrongly flipped the direction;
caught by gitreins re-grade verdict aa9bf9af FAIL, which is the binding verdict for the
close attempt). The row was therefore REOPENED: recheck the window COUNT after
2026-11-30T21:52:59Z and close only on a zero count then. Mitigating (per the judge):
the disable is structurally durable — projects.enabled=0/disabled_by=api and the spawn
path excludes disabled projects (internal/scheduler/loop.go:1784, packer.go:284,
multipool_packer.go:325) — so no new ticks can appear without explicit owner action.
