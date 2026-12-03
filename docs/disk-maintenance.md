# Host disk maintenance (SCHED-GAP-16929)

This is an operator-staged tool, **not an installed job**. Do not run `--apply`
until wave dispatchers and all other worktree writers are paused or have been
modified to hold the same advisory flock for their entire lifetime. The lock
file must already exist. An unrelated lock does not prove there is no active
wave. The lock must protect cache users as well, or the cache can regrow during
measurement. No scheduler integration establishing that coordination is shipped.

The script only examines worktrees registered to the specified repository and
under the given root. It requires a fully qualified local base ref. It does not
fetch: the operator must confirm that the base ref matches the intended remote
and ensure no concurrent git operations. A tree is eligible only when it is
unlocked, has zero commits ahead of that base, its committed tree exactly equals
the base tree, its status is clean, and `git clean -ndx` finds no untracked or
ignored files. It does not force removal. Each decision and before/after count
and directory size is printed. Counts refer to this repository's registered
worktrees under the root, while the size refers to the entire root directory.
Nonempty nested repositories, submodules, races, or errors may prevent removal;
errors terminate the job. Review the preview before proceeding.

For a **single repository** after the coordination prerequisite is met, set
`REPO`, `ROOT`, `BASE`, and `WAVE_LOCK` to verified absolute paths/ref. First
run without `--apply`; then execute exactly:

```sh
python3 "$REPO/scripts/disk-maintenance.py" --repo "$REPO" --root "$ROOT" --base "$BASE" --wave-lock "$WAVE_LOCK" --apply
```

The exact cache trim invoked is `go clean -cache`; it uses `go env GOCACHE` and
prints `du -sh` before and after. Repeating is safe. The tool checks the cache
is below 40 GiB and fails on stderr with nonzero status if not. It also prints
`df -h /` and fails if available space is below 15% of the filesystem available
to the invoking user. Any earlier failure also returns nonzero. Capture both
stdout and stderr in a monitored job log; alert on *any* nonzero exit.

## Proposed scheduled job (not yet installed)

Name: `host-disk-maintenance`; schedule: `17 3 * * *` (local time). Install
only after the lock prerequisite is actually enforced and tested. Use an
operator-owned wrapper with explicit absolute paths and a fixed PATH; send
output to a persistent log and configure an independent monitor to alert on
nonzero exit or a missed execution. Schedule one invocation per repository;
this script cannot discover other repositories' worktrees. A cron entry alone
does not establish either coordination or monitoring. Run twice under that
arrangement to verify idempotence.

## Evidence still required before closing the task

Record the actual before/after cache and root sizes and per-repository counts,
plus all eligibility logs. Capture five consecutive `df -h /` readings at
at least 20% free while ticks are running after reclaim. Compare archived
per-directory measurements from both 2026-10-24 and 2026-10-25 to explain the
~101 GB delta; the brief's one-day cache write and one-time directory snapshot
are not a per-directory before/after and cannot establish the cause. If those
historical measurements do not exist, mark this arm unprovable rather than
inventing an attribution.
