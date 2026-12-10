# SCHED-GAP-16929 ops census — coding-hermes-scheduler-ops-2026-12-10-08-08-42

Lane: coding-hermes-scheduler-ops. Published base this fire: `origin/main` = `0cfb89c7`
(`git fetch origin main`, rc=0, run standalone). All measurements below are read-only;
nothing was deleted, no service restarted, no lane parked, `scheduler.db` untouched.
Absolute home paths are rendered as `~` (sanitization disclosed); everything else is quoted
as run.

Purpose: the row is deferred to 2026-12-12 with a "do not re-measure disk before that date"
contract. The digest moved (tip `7982ac5b` -> `0cfb89c7`, pending 79 -> 80) and the free-space
trajectory escalated, which is the row's own escalation-overrides-static-drift condition. This
fire re-measures criterion 3 literally, re-censuses, and — the actual advance — measures two
sinks (`/var/tmp`, `/var/lib/docker`) that appear in NO predecessor census, then names the
live writer.

## Criterion 3 arm, literal (>= 20% free) — FAILS

`for i in 1 2 3 4 5; do df -Pk / | tail -1; sleep 1; done`:

```
/dev/nvme0n1p2  1920641288 1615487396 207516928      89% /
/dev/nvme0n1p2  1920641288 1615489072 207515252      89% /
/dev/nvme0n1p2  1920641288 1615489440 207514884      89% /
/dev/nvme0n1p2  1920641288 1615489464 207514860      89% /
/dev/nvme0n1p2  1920641288 1615521392 207482932      89% /
```

Five consecutive samples, 89% used, 207,482,932 KB available = **10.80% free**. The 20% bar
(criterion 3) still FAILS. The last sample pair also shows a live write burst: +32,996 KB in
about four seconds.

## Trajectory on the same filesystem (`/dev/nvme0n1p2`, all points measured by this lane family)

```
23%    free  2026-11-05   (avail 413G)
10.8%  free  2026-11-14   (avail 207,095,260 KB)
7.7%   free  2026-12-07   (five samples, 92% used)
14.1%  free  2026-12-09 21:36Z  (avail 271,530,172 KB — 86% used)
11.4%  free  2026-12-10 02:08Z  (avail 219,887,092 KB — 88% used)
10.80% free  2026-12-10 03:31Z  (avail 207,482,932 KB — 89% used)
```

The 12-09 21:36Z -> 12-10 03:31Z leg is **-64,047,240 KB = -61.1 GiB of free space in ~10.6 h**
(used: 1,551,474,132 -> 1,615,521,392 KB, both readings quoted from `df -Pk /` on the same
filesystem). That is a ~6 GiB/h slope, materially faster than the 12-07 -> 12-09 recovery leg it
reversed. Free space at this slope reaches zero in roughly 1.5 days, which is why this fire
re-measured despite the 2026-12-12 deferral.

## Census (bounded, one level at a time, `du -x`)

`/home/kara` total **1.1T**. Top level (`du -xhd1`, `sort -h`):

```
278G-281G  ~/.hermes        (two reads in this fire: 278G, then 281G)
85G        ~/worktrees      (12-09 census: 84G)
81G        ~/.local         (share 41G: logsey 14G, pnpm 7.9G, uv 6.1G, pipx 5.5G; state 29G: trouble-test 29G)
76G        ~/warpfs
71G        ~/.lmstudio      (12-09: 71G — flat)
50G        ~/.cache         (go-build 8.0G — 12-09: 1.6G)
45G        ~/dexdat-memory
23G        ~/fleet-image
17G        ~/scratch
15G        ~/duckbrain      (plus ~/duckbrain-backups 14G)
      34G  ~/.hermes/cache/scratch   (12-09: 28G; 02:08Z fire: 29G)
      48G  ~/.hermes/stand-in
      36G  ~/.hermes/coding-hermes
      19G  ~/.hermes/sync-workdirs
      13G  ~/.hermes/qa
```

`/var` total **113G** (`du -xhd1 /var`) — a filesystem region absent from every predecessor
census except `/var/log`, which was added at 02:08Z:

```
72G   /var/tmp
33G   /var/log
6.5G  /var/lib
```

`/var/tmp` breakdown (`du -xhd1 /var/tmp`):

```
44G   /var/tmp/hermes-backup-stage
9.7G  /var/tmp/hermes-go-tmp-real
8.4G  /var/tmp/hermes-target
5.4G  /var/tmp/hermes-go-mod
1.7G  /var/tmp/hermes-pnpm
1.6G  /var/tmp/hermes-cargo-home
776M  /var/tmp/gomodcache-review
```

So ~105 GiB of the root filesystem lives under `/var` (72G tmp + 33G log), and the `du` census the
row's criterion 4 depends on has never included it. `du` printed permission-denied lines on three
subtrees (`~/.hermes/cache/scratch/mon-rev19-10/alloydata/remotecfg`,
`.../perf-dexdat-core-2026-11-16-19-27-03/pgdata`, and the rootless containerd snapshot workdir);
those subtrees are UNDER-counted, and the totals above are therefore lower bounds.

## The live writer, attributed

`pgrep -af 'backup-tiered(-v3)?\.sh|backup-remote\.sh'`:

```
3045647 bash /home/kara/.hermes/scripts/backup-tiered-v3.sh
1417746 bash /home/kara/.hermes/scripts/backup-tiered-v3.sh
```

`ps` shows these are one run, not two: 3045647 (ppid 3042822, started **2026-12-10 00:00:21**,
elapsed 3h31m) is the parent; 1417746 (ppid **3045647**, started 02:55:20) is its child subshell.
The parent holds the run lock (`/proc/3045647/fd/9 -> /var/tmp/hermes-backup-stage/.backup.lock`),
so the flock in `backup-tiered-v3.sh:76-77` is working and there is no concurrent second cycle.
The child is mid-upload:

```
1417747 /home/kara/.local/share/pipx/venvs/awscli/bin/python /home/kara/.local/bin/aws
  --profile hetzner --endpoint-url https://hel1.your-objectstorage.com s3 cp
  /var/tmp/hermes-backup-stage/hermes-main-20261210-000023/state.db.sql.xz
  s3://karahermes-hel/backups/hermes-main/6h/20261210-000023/state.db.sql.xz --only-show-errors
```

`MANIFEST.txt` of that stamp (`/var/tmp/hermes-backup-stage/hermes-main-20261210-000023/`):

```
db: state.db
  source_bytes: 65712734208            (65.7 GB)
  binary: state.db.zst      23163420097 (23.2 GB)
  text:   state.db.sql.xz   23638546012 (23.6 GB)
```

Two compressed copies of a 65.7 GB database — **44 GiB staged on the root filesystem** for each
6-hourly cycle. The staging pool is not a leak: `backup-tiered-v3.sh:93` wipes the stage root at
the start of every run, and `staging-reaper.sh` is fail-closed and correctly refusing to touch it
while the run is live — its log shows SKIP at 02:00, 02:30, 03:00 and 03:30 (`SKIP live backup
producer in progress: 1417746,3045647`). Net effect: 44 GiB is resident on `/` for essentially the
whole 6-hour period, by design.

Consequence worth recording: this cycle has been running 3h31m of a 6-hour period. If it overruns
06:00 the next cycle's flock takes the SKIP branch (`SKIP: previous backup run still active`), so
the observable risk is a missed backup cadence, not corruption.

## Database growth (measured twice in this fire)

`stat -c %s` deltas on the two biggest files:

```
~/.hermes/state.db                  65,926,676,480 -> 65,942,802,432  (+16,125,952 B over ~7 min)
  same file, 90 s window:           +1,212,416 B  (13.5 KB/s)
~/.hermes/coding-hermes/scheduler.db 19,453,251,584 -> 19,453,337,600  (90 s window: +86,016 B)
```

Both windows are positive: state.db appends at 13.5 KB/s to 38 KB/s of wall clock (≈1.2–3.3 GB/day),
scheduler.db at ~83 MB/day. state.db alone is now 65.9 GB — the single largest file on the host,
and the reason every backup cycle must stage 44 GiB. The size lever is owned by the dispatch/storage
row (SCHED-GAP-17122), not by the backup script: the script already publishes to HDD/S3/remotes and
keeps 28 stamps, and it refuses to publish a database with no binary artifact.

## Other sinks checked this fire

```
~/.hermes/cache/scratch/mon-rev19-10...      (permission-denied subtree, see above)
go-build                      8.0G   row bound is < 40 GB  => criterion 1 GOCACHE arm MET
/var/log/syslog               27,581,920,930 B at 03:23 (02:08Z fire: 27,241,648,263 B)
  60 s window:                +345,823 B  (5.8 KB/s ~= 0.5 GB/day)
~/.local/share/logsey/corpus.jsonl  7,465,620,007 B, +102,836 B / 60 s (~148 MB/day)
~/.local/state/trouble-test   29G, newest file written 2026-12-09 18:10 (91 MB) — idle today
```

## What is UNMEASURED (named, not guessed)

- **`/var/lib/docker`** — `docker info --format 'root=...'` answers `root=/var/lib/docker`,
  `images=118 containers=84`, but the directory is `drwx--x--- root:root` and unreadable by this
  user. `timeout 150 docker system df 2>&1 | tail -8` printed **nothing** before the timeout killed
  it; the pipeline's `rc=0` is `tail`'s exit status and must not be read as docker success. The
  12-09 fire measured, at its own risk, `Local Volumes 91.24GB (81.29GB reclaimable)`; that pool is
  therefore still a candidate for the ~48 GiB of this window's delta that no readable directory
  accounts for, and it cannot be re-measured from this account.
- **Deleted-but-open holders.** A `/proc/*/fd/*` scan for ` (deleted)` targets completed over
  readable processes and found no entry larger than 64 B. Root-owned processes' fds are unreadable,
  so the arm is bounded to this user and cannot exclude a root-side holder.
- **Per-directory delta for 12-09 -> 12-10.** No machine-readable census snapshot was stored at
  12-09; only five named paths exist as prose in that fire's artifact. Of those, four account for
  ~13 GiB of growth (scratch +6, go-build +6.4, worktrees +1, lmstudio 0). The remaining ~48 GiB
  sits in regions nobody measured at 12-09 (`/var/tmp` 72G, `/var/log` 33G, `/var/lib/docker`,
  `~/.hermes/{stand-in,cache,sync-workdirs}`). This is the shape of criterion 4's remaining gap: a
  delta can only be *explained* once a per-directory baseline is captured at two instants, so the
  fix direction for the row is to persist this census (df + `du -xhd1` for `/`, `~`, `~/.hermes`,
  `/var`) as a committed artifact each fire, then diff consecutive artifacts.

## Verdict on the row

Status unchanged (pending, deferred 2026-12-12). Criterion 1's GOCACHE arm is MET (8.0G < 40 GB);
criterion 3 FAILS (10.80% free vs 20%); criterion 2's durability jobs exist and were verified in
the 12-09 fire; criterion 4 is advanced but not closed — two of the three largest sinks
(`/var/tmp` 72G, `/var/log` 33G) are now measured and were previously absent from the census,
while `/var/lib/docker` remains unmeasurable from this account. No reclaim was performed: the 44 GiB
staging pool belongs to a run that is live right now, and the only defensible fix (shrinking
state.db, or moving the stage root off `/`) is outside this lane's bounded, reversible scope.
