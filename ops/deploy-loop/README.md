# Scheduler idle-drain deploy loop (SCHED-GAP-162)

The running `schedulerd` has repeatedly been left on a binary that was rebuilt on
disk but never restarted (a `(deleted)` `/proc/<pid>/exe`), because the deploy was
a hand-typed operation. This directory is the versioned, scheduled form of that
deploy path: a systemd user timer runs `deploy-scheduler-when-idle.sh` every 30
minutes, the script waits for a natural idle window (0 running ticks on three
consecutive polls and load1 below 4), and then — **only when the operator has
approved the restart** — pauses, restarts (the unit's `ExecStartPre` rebuilds
`HEAD`), and resumes.

## The two layers

| Layer | Where | Owner |
| --- | --- | --- |
| Schedule + idle-window wait + freshness report | this repo (`ops/deploy-loop/`), installed as `sched-deploy-idle.{service,timer}` | agent-safe; lands unattended |
| The actual daemon RESTART | owner approval via `SCHEDULER_OPERATOR_RESTART_APPROVED` in the systemd **user manager** env | owner-gated |

Without the approval variable the script exits **8** ("deploy deferred — nothing
paused, nothing restarted") after printing `ops/check-daemon-freshness.sh`. The
unit lists 8 in `SuccessExitStatus`, so a deferred run is not a unit failure.

## Install (user manager; no root)

```bash
install -m 0755 ops/deploy-loop/deploy-scheduler-when-idle.sh \
  "$HOME/.hermes/scripts/deploy-scheduler-when-idle.sh"
install -m 0644 ops/deploy-loop/sched-deploy-idle.service \
  ops/deploy-loop/sched-deploy-idle.timer "$HOME/.config/systemd/user/"
systemctl --user daemon-reload
systemctl --user enable --now sched-deploy-idle.timer
systemctl --user list-timers --all | grep sched-deploy
```

## Run a real deploy (owner)

```bash
systemctl --user set-environment SCHEDULER_OPERATOR_RESTART_APPROVED=1
systemctl --user start sched-deploy-idle.service
systemctl --user unset-environment SCHEDULER_OPERATOR_RESTART_APPROVED
journalctl --user -u sched-deploy-idle.service -n 60 --no-pager
```

The run is bounded by `MAX_WAIT_S` (600 s from the timer unit, 10800 s by
default) and aborts + resumes if a tick slips in after the pause.

## Uninstall / rollback

```bash
systemctl --user disable --now sched-deploy-idle.timer
rm -f "$HOME/.config/systemd/user/sched-deploy-idle."{service,timer}
systemctl --user daemon-reload
```

## Measurement the loop is meant to keep true

`ops/check-daemon-freshness.sh` answers `FRESH` / `STALE` / `UNKNOWN` by ancestry
(not by mtime): the served `build_sha` from `/api/v1/status` must be a descendant
of the newest commit touching `internal/scheduler`. A `STALE` line in the timer
journal is the signal the daemon is again running older code than `main`.
