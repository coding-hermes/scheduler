# SCHED-GAP-16929 ops remeasure — doc-writer-ops-2026-12-08-00-42-21 (2026-12-07 19:4x-05)

Lane: doc-writer-ops. Published base this fire: `origin/main` = `036f9ea4`
(`measured_head`). All commands run read-only; no service touched, no lane
enabled/parked, no destructive cleanup, nothing deleted.

## Criterion 3 — five consecutive df samples (arm re-run literally)

`for i in 1 2 3 4 5; do df -Pk / | tail -1; sleep 1; done`:

```
/dev/nvme0n1p2  1920641288 1675212748 147791576      92% /
/dev/nvme0n1p2  1920641288 1675206248 147798076      92% /
/dev/nvme0n1p2  1920641288 1675208336 147795988      92% /
/dev/nvme0n1p2  1920641288 1675213500 147790824      92% /
/dev/nvme0n1p2  1920641288 1675229536 147774788      92% /
```

Five samples, 1s apart, all 92% used, avail 147,774,788..147,798,076 KB
(~140.9 GiB, 7.7% free). **Criterion 3 FAILS** (needs >= 20% free).

Escalation trajectory (same filesystem /, each measured by an ops fire):
23% free (2026-11-05 13:22 tick) -> 10.8% free, five samples (2026-11-14
09:15) -> **7.7% free now**. Escalating, not static drift. The 24h GOCACHE
write burst named by the row title is bounded; the sink moved.

## Criterion 1 — GOCACHE bound + worktree pass

- `du -sh /home/kara/.cache/go-build` -> **13G** (under the 40G bound; was
  7,171 MB on 11-14; 0 after the Oct trim; active cache, normal).
- `du -sh /home/kara/worktrees` -> **99G**; `ls /home/kara/worktrees | wc -l`
  -> **621 trees**. Readings: 2026-10-26 786 trees / 72G; 2026-11-14 390 trees
  / 27,223 MB; **now 621 / 99G** (+72G since 11-14). This is the regrowth.

## Criterion 2 — durability jobs (scheduled-path witnesses)

`jobs.json` + `executions.db` (read-only sqlite3; note: executions.db retains
only ~26h — window 2026-12-06 17:15..12-07 19:52, 1002 rows — so weekly runs
are witnessed by `jobs.json` `last_run_at`, not by execution rows):

- `ed496c069c41` GOCACHE headroom bound (named for this row), every 4h:
  LOUD-FAILING as designed while under the 15% floor. Last 6 runs all
  `failed / DISK ALERT: root free 10..14% (floor 15%) after gocache trim
  6-11GB->6-11GB; gocache bounded`; latest 2026-12-07 16:00:38 "root free 13%".
  The loud-fail clause is firing every run; trim arm healthy (cache active, no
  stale mass to trim).
- `6e3f894d46bf` worktree-compact (daily 09:30): completed 2026-12-07
  09:30:20..09:30:36.
- `f28047c0f2ff` worktree-verify-agent (daily 09:00): completed 2026-12-07
  09:00:22..09:03:23.
- `9a718ab9e0d4` worktree-hygiene-weekly (Sun 04:00): `last_run_at`
  2026-12-06T04:09:27-05:00, `last_status ok`, `repeat.completed=5`,
  `next_run_at` 2026-12-13T04:00. Artifacts confirm the weekly cadence
  (census/apply/compact/report for 11-15, 11-22, 11-29, 12-06; earlier
  11-10). Previous "never yet run" reading was from creation week.

2026-12-06 weekly pass (`~/worktree-hygiene/report-20261206.md`):
`total=839 trees` censused; `reapable=277 trees 47.1 GiB`; applied
**115 OK reaps / 273 SKIP_AGE**; archive-20261206 holds 112 trees. Class
census: F_CONFLICTED_STRANDED 272, C2_REAL_UNCOMMITTED(rescue) 136,
E_LANDABLE_NOW 67, D_LANDED_VIA_REBASE_REAP 22, KEEP_EXCLUDED(canonical) 1,
UNMEASURED 86. The two big classes are deliberately preserved by the reap
law (real uncommitted work / conflicted strands need owner decisions).
Idempotence is evidenced by the stable weekly class census across four
consecutive Sundays rather than a hand-run this fire.

## Criterion 4 — delta attribution (current window; see honesty note)

Named-pool census now (each `du -xh -d1` bounded to its own pool):

- `/home/kara/worktrees` = 99G across 621:
  - vocie-gen-agent family: `du -shc` **35G across 36 trees** (~1.1G each,
    node_modules-heavy wave trees), nearly all minted 2026-12-05..12-07 —
    AFTER the 12-06 04:09 weekly pass (compact-20261206.json SKIP_MTIME for
    PERF-4/VOICE-045/VOICE-046 confirms youth). Wave churn, no owner reap.
  - warpfs family: **13G**, of which the two rescue-class giants
    (`warpfs-PERF-015` 7,951MB, `warpfs-DF-WARPFS-160` 4,611MB, both
    C2_REAL_UNCOMMITTED(rescue) in the 12-06 report).
  - remainder ~51G is the long tail of ~585 trees, dominated by the
    F_CONFLICTED_STRANDED (272) and C2 rescue (136) classes the weekly
    preserves, plus 273 SKIP_AGE-young trees at the pass.
- `~/.hermes/cache/scratch` = 62G (`rc=1`: the two long-standing root-owned
  permission-denied blockers `mon-rev19-10/alloydata/remotecfg` and
  `perf-dexdat-core-2026-11-16-19-27-03/pgdata` remain; churn is drained by
  the working hourly prune — 60G on 12-07, 62G now).
- `~/.hermes/state.db` = 58G + 591M WAL (mtime 12-07 19:51; vacuum remains
  owner-gated, see SCHED-GAP-17122/17120 context).
- `~/.cache/go-build` = 13G (bounded).

Net: the pools the durable jobs bound are held (gocache 13G<40G, old-pointer
worktrees + residue reaped weekly). The unbounded sink is tree-creation
churn: +72G in 23 days (~ +3.1G/day) of which one foreman family (vocie
wave, 35G in ~44h) is the largest single contributor; creation outpaces the
weekly 7-day-age reap.

Honest windows: the Oct 24-25 21:00 window the criterion text names is
irrecoverable — every pool it named (gocache 121G, worktrees 786 trees) has
since been reaped/rewritten and no per-directory readings from that window
survive; predecessor fires recorded the same impossibility. This fire
answers the criterion for the window it can actually measure (11-14 ->
12-07): the delta is the worktree pool, and the composition above predicts
the trend (churn adds ~3G/day; weekly reap removes a few GB; net up ~15-20G
per week at current rates).

## Verdict

- Criterion 1: GOCACHE arm MET (13G < 40G). Worktree pass arm: met via the
  scheduled weekly pass (its report is the count+size before/after record).
- Criterion 2: MET on the scheduled path (all four jobs live; loud-fail
  firing; weekly artifacts x4).
- Criterion 3: **FAIL** (7.7% < 20%) — row stays pending.
- Criterion 4: answered for the 11-14..12-07 window (worktree churn;
  composition above); Oct window recorded as irrecoverable, not guessed.

Escalation for the owner (no ops mutation possible within the reap law):
1. The 67 E_LANDABLE_NOW trees belong to their foremen (land branches); the
   272 F_CONFLICTED_STRANDED + 136 C2 rescue trees need judge/owner routes —
   together they are the majority of the 99G.
2. vocie-gen-agent's foreman should harvest its own closed 12-05..12-07 wave
   trees (35G) — the weekly reaper cannot touch them until 12-13 and SKIP_AGE
   will again hit most if churn continues.
3. state.db 58G vacuum remains owner-gated (separate row family).
4. The two root-owned scratch blockers keep 62G partially unprunable
   (recorded since 11-28; `sudo` scope is owner-gated here).

Nothing was restarted, parked, or deleted this fire.
