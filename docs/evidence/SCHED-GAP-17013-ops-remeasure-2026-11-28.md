# SCHED-GAP-17013 — ops re-measure 2026-11-28 (tick coding-hermes-scheduler-ops-2026-11-29-00-45-46)

Row: "The 24h idle scratch prune never runs: the bundled runtime toolchain has no psutil, so
every prune pass aborts before deleting anything and 86G stays in ~/.hermes/cache/scratch"

## Verdict: premise STALE — the abort class is gone; the prune reclaims hourly. Row stays pending on literal arms (see §5).

## 1. The abort happened exactly once

- `grep -c 'process check failed' ~/.hermes/logs/scratch-prune.log` → `0` (current log, first
  line 2026-11-16 17:31, last write 2026-11-28 15:48)
- `grep -n 'process check failed' ~/.hermes/logs/scratch-prune.log.1 | tail -3` →
  `29420:2026-11-15 00:22:47,968 scratch prune: process check failed (ModuleNotFoundError: "No module named 'psutil'"), nothing deleted this pass`
  — the only occurrence, in the rotated log that ends 2026-11-16 12:22.
- Removal-bearing passes since then, hourly cadence (uniq -c of minute stamps): 11-27
  14:36/16:46/18:17/22:50/23:51, 11-28 01:19/02:23/03:43/04:43/06:11/09:21/10:39/11:57/13:32/15:48.
  Most recent removals: 2026-11-28 15:48:20 (several hundred-byte log files from 11-27 lanes).

## 2. Why it works without psutil in the bundle (mechanism drift, not the AC's fix)

The AC assumed the prune child imports psutil from the bundled toolchain's site-packages. The
runtime changed shape:

- Launcher: `~/.hermes/hermes-agent/.hermes/bin/hermes` execs the bundled
  `tools/python-3.14.9+202****1021-linux-x64/bin/python3 -I -c ...`; the gateway (pid 795128)
  and every worker run the same interpreter.
- `hermes_constants_scratch_detach.py:18-24` (comment + `_CHILD`): the detached child does NOT
  re-bootstrap; it inherits "the launcher's own ``sys.path`` (repo root, PM/venv site-packages)"
  via `sys.path[:] = sys.argv[3:]`, so `hermes_bootstrap`'s boot hook never schedules a nested
  prune.
- `hermes-agent/venv/lib/python3.11/site-packages/`: `psutil` + `psutil-7.2.2.dist-info`
  present; `ls psutil/` shows `_psutil_linux.abi3.so` — the stable ABI, importable from the
  3.14 interpreter.
- AC1 literal arms measured and UNMET, quoted:
  - `ls /home/kara/.hermes/tools/python-3.14.9+202****1021-linux-x64/lib/python3.14/site-packages/ | grep -c psutil` → `0`
  - `/home/kara/.hermes/tools/python-3.14.9+202****1021-linux-x64/bin/python3 -I -m pip show psutil` → exit 1, `WARNING: Package(s) not found: psutil`
  - `find /home/kara/.hermes/tools/python-3.14.9+202****1021-linux-x64 -maxdepth 4 -name 'psutil*'` → no matches
- Durable declaration (AC4 intent): `hermes-agent/pyproject.toml:129`
  `"psutil==7.2.2; sys_platform != 'android' and python_version >= '3.14'"` (and :133 the
  android git pin). The declaration lives in the runtime's dependency manifest, not a
  bundle-level manifest — refreshing the runtime reinstalls it.
- The aborting implementation still exists (`hermes_constants_scratch.py:458-460` catches any
  `reap_processes_rooted_in` failure and deletes nothing that pass), so the fail-closed
  behavior is intact; it simply no longer fires because psutil imports via the inherited path.

## 3. Live pool measurements (2026-11-28 ~19:55-19:58 -05)

- `timeout 120 du -sh ~/.hermes/cache/scratch` → `17G`, rc=1
  (`du: cannot read directory '.../perf-dexdat-core-2026-11-16-19-27-03/pgdata': Permission denied`)
  — graded unreadable-children per doctrine, not a failed measurement.
  History: 119G (2026-11-10, row reasoning) → 86G (2026-11-15, row title) → 17G today.
- Idle arm, first steady-state reading (AC6 pass 1):
  `find ~/.hermes/cache/scratch -maxdepth 1 -mmin +1440 | wc -l` → `416`
  `find ... -mmin +1440 -print0 | du -shc --files0-from=-` → `6.6G total`
- Root-owned/stuck dirs (AC5): the AC-named `bunkerd-perf` (4.8G) and `md20e-h` (21M) are gone.
  The current blocking class is handled by the fail-closed stuck tracker
  (`hermes_constants_scratch_stuck.py`): `.prune_stuck.json` (mtime 11-27 10:30) records 6
  entries with their unreadable blockers (df497, l125-gocache, l125-gomod,
  muster-ops-20261113-2123, perf-dexdat-core-2026-11-16-19-27-03, qa51-red) — kept, reported
  once, not re-scanned hourly. That matches AC5's first clause ("the pass skips them without a
  week-long retry suppression and says so") on the substituted mechanism.

## 4. AC3 probes planted (2026-11-28 19:57 -05) — BEFORE listings

- `sched-gap-17013-probe-old/` mtime `2026-11-26 19:57:17 -05` (48h old) → next due pass
  should remove it and log the removal.
- `sched-gap-17013-probe-new/` mtime `2026-11-28 19:57:14 -05` (fresh) → next due pass should
  spare it.
- `ls -ld --time-style=full-iso` output for both quoted above in the tick record.

## 5. Remaining arms (why the row stays pending)

1. AC1 literal (bundle site-packages count == 1, `pip show psutil` exit 0) — unmet BY DESIGN:
   the criterion's wording predates the child-inherits-sys.path mechanism. Do not pip-install
   into the managed bundle to satisfy it; that would duplicate a dependency the runtime already
   declares and serves. Criterion repair (owner/lane decision) or closure on the substituted
   mechanism is the follow-up, per stale-literal doctrine.
2. AC3 AFTER listing: next fire reads the log/listing for probe-old removed + probe-new spared.
3. AC6 second reading >= 24h after this one (next fire re-runs the idle counts).

Next-fire contract: verify probes via `grep 'sched-gap-17013-probe' ~/.hermes/logs/scratch-prune.log`
and `ls -d ~/.hermes/cache/scratch/sched-gap-17013-probe-*`; re-measure pool + idle counts; then
either close on the substituted mechanism with the drift named, or file the criterion-repair note.
