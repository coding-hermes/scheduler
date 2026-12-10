# SCHED-GAP-16929 — the /var/log sink the 12-09 census missed

Tick: `coding-hermes-scheduler-ops-2026-12-10-02-08-56`. Published base: `origin/main` = `7982ac5b`
(fetched rc=0). Read-only measurement; no deletion, no restart, no scheduler.db write, no lane change.

## Why this addendum

The 12-09 remeasure under `docs/evidence/` (SCHED-GAP-16929, dated 2026-12-09) attributed the
allocation as go-build 1.6G, scratch 28G, worktrees 84G, lmstudio 71G, journald 1G. `/var/log` was not in
that census. It is 34 GiB on the same root filesystem, and one file in it is 27 GiB.

## Measured

```
$ sudo du -sb /var/log
36556262244	/var/log                       # 34.0 GiB, same filename, root fs
$ sudo stat -c '%n %s' /var/log/syslog /var/log/snoopy.log /var/log/auth.log
/var/log/syslog 27241648263                  # 27.2 GB live, still being written
/var/log/snoopy.log 4939082726                # 4.9 GB, one day of shell audit
/var/log/auth.log 350767192
$ df -Pk / | tail -1
/dev/nvme0n1p2  1920641288 1603117232 219887092      88% /
```

Growth of the live syslog, two probes:

```
$ sudo stat -c %s /var/log/syslog   # 21:18:5x
27239731429
$ sudo stat -c %s /var/log/syslog   # +25 s
27239953246                          # 221,817 B / 25 s ~= 8.9 kB/s ~= 0.77 GB/day
```

Average since the last rotation is much higher: `logrotate -d` reports
`considering log /var/log/syslog ... Last rotated at 2026-12-06 00:34`, i.e. 27.24 GB in 3.86 days
= **7.06 GB/day average**. Current rate 0.77 GB/day, so the 12-06..12-09 window carried a burst ~9x the
present rate. The file, not the current rate, is what the next reclaim has to deal with.

## Who writes it (bytes, not line counts)

`sudo tail -n 50000 /var/log/syslog | awk '{p=$3; sub(/\[.*/,"",p); b[p]+=length($0)+1; c[p]++} END {for (k in b) printf "%12d bytes %8d lines %s\n", b[k], c[k], k}' | sort -rn`:

```
     5874666 bytes    35476 lines xvfb-run
     1200530 bytes     4568 lines schedulerd
      741512 bytes     4596 lines hermes
      218732 bytes     1284 lines systemd
      194318 bytes     1452 lines node
      109014 bytes      892 lines aria2c
```

`xvfb-run` is 69.3 % of sampled bytes. It is not xvfb: the tag belongs to PID 675488, whose
`/proc/675488/exe` is `/opt/LM-Studio/lm-studio` (`cmdline`: `/opt/LM-Studio/lm-studio --run-as-service`,
started under `/bin/sh /usr/bin/xvfb-run -a ...`). The repeated message is a connector error loop:

```
2026-12-09T21:17:30.140071-05:00 karaHermes-mde-7840hs xvfb-run[675488]: [LmlinkConnector] [lmlink-connector] 2026/12/10 02:17:30 connector.go:252: failed to forward data payload: connection 5 not found
```

Six identical lines land inside 21:17:30 alone. So ~0.53 GB/day of the current syslog rate is one
repeating error, and ~69 % of the 27.2 GB file is that class of line.

## logrotate: one real failure, not a chronic one

```
$ systemctl status logrotate.service
× logrotate.service - Rotate log files
     Active: failed (Result: exit-code) since Wed 2026-12-09 00:05:05 -05; 21h ago
     Mem peak: 4.5G   CPU: 18.125s
$ sudo journalctl -u logrotate.service -n 60 --no-pager
Dec 09 00:04:08 logrotate[931295]: error: error renaming /var/log/auth.log.4.gz to /var/log/auth.log.5.gz: Permission denied
```

Journal since 2026-11-01 holds exactly ONE `error renaming` line, so the failure is a single event, not a
daily breakage. The state it collides with is durable though: `/var/log/auth.log.{1,2,3,4,6}.gz` and
`syslog.{1,2,3,5}.gz` are symlinks into `/mnt/bulk/varlog-archive/<host>/<YYYY-MM>/`, produced daily at
05:10 by `varlog-archive.timer` -> `/usr/local/sbin/varlog-to-bulk.sh`, which `mv`s a rotated file to
`/mnt/bulk` and `ln -s`s it back. logrotate's next pass then has to rename a symlink.

I could not reproduce the EACCES: `sudo -u syslog mv /var/log/zz-rename-probe.4.gz /var/log/zz-rename-probe.5.gz`
returned rc=0 on a root-owned symlink with the same shape (probe removed afterwards). So the 12-09 error is a
transient or ordering effect, and this addendum does not claim the archiver causes it.

## What this means for the row

- The disk bar (criterion 3) is unchanged: 219.9 GB free, 88 % used, still on the wrong side of its 20 % bar.
- Criterion 4 ("the delta is explained, and the sink moved again") gains a named 34 GiB sink and a named
  writer: the LM Studio lmlink error loop, ~69 % of syslog bytes.
- Retention, not rotation, is the exposure: `/var/log/syslog` is rotated *weekly*, `rotate 4`, with no size
  bound, so one file can reach tens of GB and up to 4 compressed generations are kept on a host measured at
  7.06 GB/day peak.

## Fix direction (host-side, outside any project worktree — not executed here)

1. Bound syslog by size, not week: add a `size`/hourly rule for `/var/log/syslog` (or `maxsize`) so a
   7 GB/day burst cannot leave a 27 GB file for a week.
2. Stop the lmlink loop at the source (`connection 5 not found` on every forward) instead of filtering it
   in rsyslog — silencing it in rsyslog would hide a live connector fault.
3. Decide the archiver/logrotate interaction explicitly: either make `varlog-to-bulk.sh` skip files
   logrotate still renames (or use `copytruncate` for the archived set), or accept the symlink state and
   record that a rename failure is expected.
4. Cap snoopy (4.9 GB/day of command audit) or give it its own size bound; it currently rotates at 100 MB
   but the daily volume is the third distinct log cost on this host.

Boundary: no host configuration was changed, no file deleted, no service restarted, `scheduler.db` untouched.
`logrotate.timer` next fires 2026-12-10 00:31 -05.
