# SCHED-GAP-1763 — admission-law census re-measured (ops fire)

- tick: `doc-writer-ops-2026-12-02-15-50-18`
- lane: doc-writer-ops (ops family, workdir coding-hermes-scheduler)
- base (published): `07d8df6cb00491637c46d6250e1d8617e61831a4` (origin/main at fetch)
- measured_at: 2026-12-02T11:18:38-05:00 (16:18:38Z)
- host: karaHermes-mde-7840hs

## What the row asks (proof command)

`sqlite3 -readonly ~/.hermes/coding-hermes/scheduler.db "select count(*) from projects where enabled=1 and name like '%-ops' and coalesce(admission_mode,'')=''"` → expect 0, or a per-lane exception list.

## Measurement 1 — the row's literal proof command

The DB path was taken from the running daemon's own descriptors
(`ls -l /proc/$(pgrep -x schedulerd)/fd | grep '\.db'` → `/home/kara/.hermes/coding-hermes/scheduler.db`), not a guessed path.

```
$ sqlite3 -readonly /home/kara/.hermes/coding-hermes/scheduler.db \
    "select count(*) from projects where enabled=1 and name like '%-ops' and coalesce(admission_mode,'')=''"
13
```

Verdict: NOT 0 → the row's acceptance arm is unmet; row stays pending.

## Measurement 2 — independent API census (second transport)

`curl -s http://127.0.0.1:9090/api/v1/lanes` (738 lanes) cross-checked:

```
all_ops=60  all_ops_empty=27  enabled=25  enabled_empty=13
```

The two transports agree exactly on 13. This is a drop from the 113 the row
recorded on 2026-11-16 (100 lanes have since been cleared or disabled).

The 13 enabled `-ops` lanes that still carry an empty `admission_mode`
(all in namespace `ops`, all with a board of their own):

```
boardctl-ops                ns=ops  last=deferred  board=~/.hermes/stand-in/pm/boardctl/.coding-hermes/board/tasks.jsonl
bunker-ops                  ns=ops  last=deferred  board=~/.hermes/stand-in/pm-lane/bunker/.coding-hermes/board/tasks.jsonl
code-factory-ops            ns=ops  last=deferred  board=~/code-factory/.coding-hermes/board/tasks.jsonl
coding-hermes-scheduler-ops ns=ops  last=failed    board=~/.hermes/stand-in/pm/coding-hermes-scheduler/.coding-hermes/board/tasks.jsonl
crier-ops                   ns=ops  last=deferred  board=~/.hermes/stand-in/pm-lane/crier/.coding-hermes/board/tasks.jsonl
dagger-v2-ops               ns=ops  last=failed    board=~/dagger-v2/.coding-hermes/board/tasks.jsonl
doc-writer-ops              ns=ops  last=failed    board=~/coding-hermes-scheduler/coding-herms-scheduler/.coding-hermes/board/tasks.jsonl
gitreins-ops                ns=ops  last=deferred  board=~/.hermes/stand-in/pm-lane/gitreins/.coding-hermes/board/tasks.jsonl
hermes-dagger-ops           ns=ops  last=failed    board=~/.hermes/stand-in/pm-lane/hermes-dagger/.coding-hermes/board/tasks.jsonl
muster-ops                  ns=ops  last=deferred  board=~/.hermes/stand-in/pm-lane/muster/.coding-hermes/board/tasks.jsonl
pulse-ops                   ns=ops  last=completed board=~/.hermes/stand-in/pm/pulse/.coding-hermes/board/tasks.jsonl
task-router-ops             ns=ops  last=deferred  board=~/.hermes/stand-in/pm/task-router/.coding-hermes/board/tasks.jsonl
warpfs-ops                  ns=ops  last=deferred  board=~/.hermes/stand-in/pm-lane/warpfs/.coding-hermes/board/tasks.jsonl
```

## Measurement 3 — live `/status` count and its composition

```
$ curl -s http://127.0.0.1:9090/api/v1/status | jq .admission_law_violations
20
```

(companion live facts in the same body: `active_ticks=11`, `build_sha=536fcaeb`,
`uptime 46h38m`, `stall_rate_24h=0` in every family)

Replicating `AdmissionLawViolations` (internal/scheduler/lane_class.go:209-248)
over the same API census reproduces **exactly 20**, split:

- `not_tasks` (13): the `-ops` lanes listed above — foreman-class by the name
  test (no `-ops` entry in `laneRoleSuffixes`), lane mode empty.
- `fore_wrong_ns` (7): `auger-ops` (ns `docs`), `chd-foreman` (no namespace),
  `consensus-ops`, `duckbrain-ops`, `mischief-ops`, `trouble-ops` (ns `ops`),
  `voice-mode-ops` (ns `qa`) — all carry `tasks` at lane level inside a
  non-tasks namespace.

## The structural finding — lane-level mode alone cannot reach 0

Namespace admission map on this host (all 21 namespaces):

```
cooldown: 19 namespaces   tasks: 2 namespaces (code-factory, coding-hermes)
ops=cooldown  docs=cooldown  qa=cooldown  releases=cooldown
```

Every one of the 20 violating lanes sits either in a cooldown namespace or in
none. Because the law checks BOTH prongs for a foreman-class lane:

- carrying `cooldown`/empty → `not_tasks` fires
- carrying `tasks`           → `fore_wrong_ns` fires (namespace is cooldown)

…so for these lanes the count is stuck at N regardless of what is written into
`admission_mode`. Converting the 13 `-ops` lanes to `tasks` (option A in the
row text) would move 13 entries from `not_tasks` to `fore_wrong_ns` and leave
`/api/v1/status` reading **20**, not 0. That is the concrete reason the row's
first option is a dead end as long as `ops` stays a cooldown namespace.

The two exits that do reach 0:

1. **Teach the validator that `-ops` is a satellite role** (add the suffix to
   `laneRoleSuffixes`, internal/scheduler/lane_class.go:38-41). All 13 lanes
   then class satellite, cooldown mode inside the cooldown `ops` namespace is
   legal, and the live behaviour already matches: 13/13 own a board, every one
   is on cooldown cadence (`admitted:ops=43` in the same `/status` body), and
   none is admitted as a foreman today.
2. **Move foreman-class lanes into a tasks-mode namespace** (`code-factory`,
   `coding-hermes`). Semantically wrong for per-project ops lanes and it drags
   60 `-ops` rows if applied broadly.

Recommendation for the owner/assignee: option 1, scoped to the `-ops` suffix
only, with the 7 `fore_wrong_ns` lanes re-examined under the new classing
(auger-ops, consensus-ops, duckbrain-ops, mischief-ops, trouble-ops,
voice-mode-ops would all become legal satellites; `chd-foreman` would remain a
genuine fore_wrong_ns because it has no namespace at all).

## Mutations performed by this fire

None. No PUT, no scheduler.db write, no lane disabled or parked, no restart of
any unit or daemon. The durable-mode decision is the row's own scope and a
classing change re-classes 60 `-ops` rows across the fleet — not bounded to an
ops tick. Row left pending with this evidence attached.

## Deliberately left alone

- `SCHED-GAP-1761` (the `/status` count leg): the count is 20 here rather than
  the 2 recorded at filing, but that row's remaining legs are release-engineer
  specific; the count composition now belongs to 1763 and is recorded above.
- `SCHED-GAP-16929` (host disk): incidentally re-measured `df -h /` = 79% used,
  367 GB free — the row's 96%/85 GB premise is stale and was not touched.
- The 5 sibling tailnet mirrors left as residual debt by the 14:14 ops fire are
  other projects' units; not filed here.
