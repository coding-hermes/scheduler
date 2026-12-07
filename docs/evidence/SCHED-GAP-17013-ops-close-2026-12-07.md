# SCHED-GAP-17013 ops close — coding-hermes-scheduler-ops-2026-12-07-20-59-35

Fire: coding-hermes-scheduler-ops-2026-12-07-20-59-35, measured 2026-12-07 16:07-16:25 -05.
Scope freeze: this row's acceptance arms only. All probes read-only; no prune was run by hand and
nothing in ~/.hermes/cache/scratch was deleted, planted or modified by this fire.

## Verdict per arm (re-graded live on the installed tree)

AC1 (psutil importable by the prune child's interpreter — literal bundle probe): LITERAL UNMET by
design drift, same two readings as the 2026-11-29 fire. `ls .../python-3.14.9+20261021-linux-x64/
lib/python3.14/site-packages/ | grep -c psutil` -> 0 (exit 1); `-I -m pip show psutil` -> exit 1,
"WARNING: Package(s) not found: psutil". Note the criterion's probe glob `python-3.14.9*` matches
the +20261021 build on this host. The premise the probe assumed (an un-reachable child interpreter)
no longer holds: hermes_constants_scratch_detach.py (installed tree /home/kara/.hermes/hermes-agent,
lines 34-39) spawns `sys.executable -I -c <child> scratch lineage *sys.path` and line 23
(`sys.path[:] = sys.argv[3:]`) injects the launcher's own sys.path, so the child imports psutil
7.2.2 from the hermes-agent install while staying -I-isolated from cwd and PYTHON* env. The arm's
own intent ("psutil is importable by the interpreter the prune child actually uses") is true in the
running system; the two literal probe commands measure the pre-drift assumption. Per the row's
published 11-29 contract this is the substituted-mechanism close.

AC2 (a pass completes instead of aborting): MET. Current scratch-prune.log spans 2026-11-16 13:48
through 2026-12-07 12:23 (33,417 lines); `grep -n 'process check failed'` answers with no matches
(exit 1) over the whole file. Removal-bearing pass clusters continue hourly-to-every-3h, latest
2026-12-07 12:23 with 127 removal lines in that cluster (the log records each removal individually;
the cluster count is the pass's removed-entry count).

AC3 (48h-old probe consumed, fresh probe survives, before/after listings): MET from the standing
pass log, which carries the full lifecycle of the predecessor's 2026-11-28 19:57 -05 planting:

- 20619: `2026-11-28 22:44:23,197 scratch prune: removed '/home/kara/.hermes/cache/scratch/
  sched-gap-17013-probe-old' (4096 bytes)` — the first pass after planting consumed the backdated
  (48h-old mtime) probe.
- 22912: `2026-11-29 20:25:47,913 scratch prune: removed '.../sched-gap-17013-probe-new'
  (4096 bytes)` — the fresh probe survived every pass in between (no removal line for it between
  11-28 22:44 and 11-29 20:25), i.e. it was spared while under the 24h idle threshold and consumed
  ~24.5h after planting exactly when it crossed the threshold.

Both outcomes are recorded with the mechanism's own timestamps; before-listings are the
predecessor's planting note (board foreman_note 2026-11-29) and its evidence doc
docs/evidence/SCHED-GAP-17013-ops-remeasure-2026-11-28.md. Both probe paths verified absent at this
fire (`ls -ld` -> "No such file or directory", exit 2). One intermediate tool read in this fire
(`test -e ...probe-old`) returned exit 0 with empty output inconsistently with two agreeing direct
reads; the two agreeing reads (grep over the full listing, explicit ls -ld) are the ones quoted.
Fresh probes were NOT re-planted — the pair's lifecycle is complete in the log; re-planting would
re-prove an already-witnessed arm.

AC4 (durable declaration, not an ad-hoc pip): MET, unchanged from 11-29.
/home/kara/.hermes/hermes-agent/pyproject.toml line 129:
`"psutil==7.2.2; sys_platform != 'android' and python_version >= '3.14'"` (with the android leg at
line 133 pinned to the upstream fix commit). Installing psutil into the managed
~/.hermes/tools bundle remains forbidden (the row's own fix_direction), and the shipped design no
longer needs it.

AC5 (root-owned blockers stop hiding): MET. .prune_stuck.json fail-closed tracks 9 stuck entries,
each with explicit blocker paths and a since timestamp (latest since epoch 1796654873 = 2026-12-07):
cm-2026-12-03-a, df497, gomodcache-sched-20261127, l125-gocache, l125-gomod, mon-rev19-10,
muster-ops-20261113-2123, perf-dexdat-core-2026-11-16-19-27-03, qa51-red — blockers are
uid-1000-unwritable subdirectories (__pycache__, .git internals, gomod/gocache dirs, a pgdata, a
remotecfg). The two root-owned dirs named at filing (bunkerd-perf 4.8G, md20e-h 21M) are GONE;
neither appears in the scratch listing nor the stuck registry. du of the pool still emits two
permission-denied reads (mon-rev19-10/alloydata/remotecfg, perf-dexdat-core-.../pgdata), both
matching recorded blockers — skip+record, not silent suppression.

AC6 (steady-state reading 2, >=24h after reading 1): READ, 2026-12-07 16:07 -05.
`find ~/.hermes/cache/scratch -maxdepth 1 -mmin +1440 | wc -l` -> 120 kara-owned top-level entries
idle >24h (reading 1 on 2026-11-28: 416). Per-entry du of those 120 totals ~1.2G (largest:
gomodcache-sched-20261127 295M, l125-gomod 183M, logsey-home 170M, l125-gocache 163M; xargs exit
123 from the two recorded permission-denied blockers, disclosed above). `du -sh` of the pool ->
60G (rc=1, same two permission-denied reads; reading 1: 17G). The delta is young working set, not
residue: `find -maxdepth 1 -mmin -1440 | wc -l` -> 1398 entries, ~59G of <24h fleet churn that the
standing passes drain as each entry ages past 24h. The idle>24h pool SHRANK 416 -> 120 entries
(6.6G -> ~1.2G) across the 9-day window, so accumulation of stale entries is bounded and shrinking
— the defect the row was filed on ("86G stays") is refuted with two instrumented readings.

## Conclusion

The row's premise ("the 24h idle scratch prune never runs ... 86G stays") is refuted by sustained
evidence: 9 days of removal-bearing passes with zero abort lines, the synthetic probe pair
consumed/spared correctly in the log, a durable dependency declaration at the launcher, and a
double-sampled idle pool that fell from 416 entries/6.6G to 120/~1.2G. The single unmet literal
probe (AC1's bundle-site-packages grep) cannot be satisfied by any legitimate action — the row
forbids pip-installing into the managed bundle — and the substituted mechanism (launcher sys.path
inheritance + pyproject declaration) already serves the criterion's intent. Closed on the
substituted mechanism per the published 2026-11-29 fire contract
("AC3 after-listing + AC6 second reading are next-fire arms; then close on substituted mechanism").

Residual disclosure (not this row): the prune's last pass ran 2026-12-07 12:23 (~4h before this
fire); the ~59G young pool is one day of fleet scratch churn, which is the working set the 24h
window is designed to drain, monitored by the hourly-to-3h pass. The stuck-registry residue
(~1G) is tracked fail-closed and needs neither a manual rm nor owner escalation.
