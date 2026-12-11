# Coding Hermes Scheduler

[![CI](https://github.com/coding-hermes/scheduler/actions/workflows/ci.yml/badge.svg)](https://github.com/coding-hermes/scheduler/actions/workflows/ci.yml)
[![CI Pipeline](https://github.com/coding-hermes/scheduler/actions/workflows/ci.yaml/badge.svg)](https://github.com/coding-hermes/scheduler/actions/workflows/ci.yaml)

Both workflows gate every push to `main` (each runs checks the other does
not — see [docs/ci-workflows.md](docs/ci-workflows.md)), so neither badge
alone reflects the full gate.

![Coding Hermes Scheduler](assets/hermes-scheduler-banner.png)

A single Go binary that replaces dozens of static cron jobs with a dynamic, priority-weighted fleet scheduler for LLM-powered coding agents.

---

## What It Does

Instead of 33 cron jobs like `*/120 * * * * hermes chat -q "foreman tick for project X"`, you run ONE binary that:

- **Knows all your projects** — weight, priority, cooldown, model, provider
- **Evaluates on demand** — event-driven (startup, slot-freed debounce, or manual `POST /api/v1/evaluate`) with a 30s min-interval and a 5-min eval-stall watchdog
- **Packs greedily** — fills a weight budget with the most urgent projects
- **Spawns foremen via HTTP** — sends prompts to the Hermes gateway API (`POST /v1/responses`) instead of per-process `hermes chat`. Zero subprocess overhead, zero MCP duplication per tick
- **Avoids fallback stampedes** — `--no-exec-fallback=true` is a deliberate permanent default: an upstream outage on an already load-70 host must not trigger a stampede of local CLI spawns. Gateway drops are classified harness-side and excluded from the lane's failure rate. On a drop, check the configured gateway and `schedulerd` logs for the gateway POST error, then retry after recovery. An operator can explicitly opt in to exec fallback with `--no-exec-fallback=false`.
- **Tracks outcomes** — every tick is recorded (queued → running → completed/failed)
- **Exposes control** — REST API, MCP, dashboard, DuckBrain sync
- **Auto-approves** — scheduler agents send `require_approval: false` via the gateway API, so foremen run autonomously without pausing for user confirmation. User-facing chats (Telegram, Discord) keep approvals enabled.

---

## Getting Started (5 minutes)

> **Note:** releases are published on the
> [releases page](https://github.com/coding-hermes/scheduler/releases). The
> newest tag is v1.16.0 (2026-11-09); `main` has moved past it — see the
> CHANGELOG's [Unreleased] section for what landed since. A fresh
> checkout of `main` passes `make test` (31 packages by `go list ./...`;
> 29 of them carry tests — the root package's `integration_test.go` is
> `//go:build integration`-tagged, so it is absent from `make test` and
> runs green only via `go test -tags integration -short -count=1 .`) and `make build`,
> which produces `bin/schedulerd` + `bin/migrate` as used in the steps below —
> verify on a fresh checkout with `make test` and `make build` before
> reporting issues. Past flaky-CI episodes (e.g. INT-CI-181, closed
> 2026-10-06) are tracked on the project board and do not affect this guide.
>
> The fleet's internal checkout can move ahead of this public repo between
> pushes. If a step misbehaves, open a
> [release-check task](.github/ISSUE_TEMPLATE/release-check.md) and a human
> gates the fix — agents never auto-push.

This guide takes you from zero to a running scheduler with your existing cron jobs imported.

### 1. Prerequisites

- **Go 1.26+** — `go version`
- **Hermes gateway** running with API server enabled — `curl http://127.0.0.1:8642/health`
- **SQLite3** — `sqlite3 --version`
- **Existing cron jobs** in Hermes (the scheduler imports from `~/.hermes/cron/jobs.json`)

### 2. Clone and Build

```bash
git clone https://github.com/coding-hermes/scheduler.git
cd scheduler
make build
```

You now have:
- `./bin/schedulerd` — the daemon
- `./bin/migrate` — cron-to-scheduler migration tool

(`bin/` is local build output, not an inventory: the repo ships additional
tool sources under `cmd/` that operators build ad hoc — see
[Maintenance tools](#maintenance-tools) under Development.)

### 3. Verify API Access

The scheduler spawns foreman ticks through the Hermes gateway API. Verify your gateway is reachable:

```bash
curl http://127.0.0.1:8642/health
# → {"status":"ok","version":"0.18.2"}

# Check that the API server key is set
grep API_SERVER_KEY ~/.hermes/.env
```

### 4. Migrate Cron Jobs

**Eligibility.** The migration tool only imports jobs that pass BOTH filters:

1. **Coding-hermes job** — the job name (case-insensitive) or any of its skills must contain `coding-hermes` or `foreman`.
2. **Workdir in prompt** — the job prompt must contain a workdir path, e.g. `Workdir: /home/...` or `workdir /home/...`.

Ineligible jobs are skipped with a per-job `SKIP <name>: ...` reason in the output, so you can see exactly why each job was not imported.

```bash
# Preview what will be imported — note: a dry run still OPENS the database, so
# migrate-dry also creates ~/.hermes/coding-hermes/scheduler.db (it is a preview
# of project rows, not a stateless mode; see docs/reference/cli-tools.md)
make migrate-dry

# Import to SQLite (creates ~/.hermes/coding-hermes/scheduler.db)
make migrate
```

Every flag, default, eligibility rule, SKIP reason and exit code of the
migration tool is documented in
[docs/reference/cli-tools.md](docs/reference/cli-tools.md#cmdmigrate) — the
source-derived reference, including the accepted colon and space workdir forms.

### 5. Run the Scheduler

Every environment variable the daemon reads (precedence chain, env-only credentials, knobs with no flag) is tabulated in [docs/reference/env-vars.md](docs/reference/env-vars.md).

```bash
# Start the daemon on port 9090
./bin/schedulerd
```

You should see:
```
Database: /home/.../.hermes/coding-hermes/scheduler.db (WAL mode)
Loaded 27 projects, 0 namespaces
GATEWAY: connected to http://127.0.0.1:8642 — using HTTP API instead of exec.Command
HTTP: listening on 127.0.0.1:9090
schedulerd ready
```

### 6. Verify It's Working

```bash
# Health check
curl http://127.0.0.1:9090/api/v1/health
# Example response (values and stall-census families vary by deployment):
# {
#   "active_ticks": 11,
#   "build_sha": "6ae31fb8",
#   "build_time": "2026-12-07T15:40:44Z",
#   "clock": {"mode": "real", "scale": 1},
#   "db": "connected",
#   "db_integrity": "unknown",
#   "db_integrity_detail": "page_count=4668179 exceeds quick_check page budget=262144 (1048576 KiB at the 4 KiB default page size) — integrity NOT verified at boot",
#   "evaluation_age_seconds": 172.556857859,
#   "gateway_errors": 20,
#   "last_evaluation": "2026-12-11T04:59:21Z",
#   "scheduler_id": "karaHermes-mde-7840hs",
#   "spawns_exec": 3,
#   "spawns_http": 4474,
#   "stall_census": {
#     "code-factory": {"family": "code-factory", "stalls_24h": 0, "terminal_ticks_24h": 16, "stall_rate_24h": 0, "turn_deadline": "", "exempt_from_turn_deadline": false},
#     "coding-hermes": {"family": "coding-hermes", "stalls_24h": 0, "terminal_ticks_24h": 201, "stall_rate_24h": 0, "turn_deadline": "", "exempt_from_turn_deadline": false},
#     "docs": {"family": "docs", "stalls_24h": 0, "terminal_ticks_24h": 18, "stall_rate_24h": 0, "turn_deadline": "", "exempt_from_turn_deadline": false},
#     "dogfood": {"family": "dogfood", "stalls_24h": 0, "terminal_ticks_24h": 18, "stall_rate_24h": 0, "turn_deadline": "", "exempt_from_turn_deadline": false},
#     "duckbrain-sync": {"family": "duckbrain-sync", "stalls_24h": 0, "terminal_ticks_24h": 100, "stall_rate_24h": 0, "turn_deadline": "0s", "exempt_from_turn_deadline": true},
#     "ops": {"family": "ops", "stalls_24h": 0, "terminal_ticks_24h": 47, "stall_rate_24h": 0, "turn_deadline": "", "exempt_from_turn_deadline": false},
#     "perf": {"family": "perf", "stalls_24h": 0, "terminal_ticks_24h": 2, "stall_rate_24h": 0, "turn_deadline": "", "exempt_from_turn_deadline": false},
#     "pm": {"family": "pm", "stalls_24h": 0, "terminal_ticks_24h": 42, "stall_rate_24h": 0, "turn_deadline": "", "exempt_from_turn_deadline": false},
#     "qa": {"family": "qa", "stalls_24h": 0, "terminal_ticks_24h": 73, "stall_rate_24h": 0, "turn_deadline": "2h", "exempt_from_turn_deadline": false},
#     "releases": {"family": "releases", "stalls_24h": 0, "terminal_ticks_24h": 479, "stall_rate_24h": 0, "turn_deadline": "", "exempt_from_turn_deadline": false},
#     "review": {"family": "review", "stalls_24h": 0, "terminal_ticks_24h": 14, "stall_rate_24h": 0, "turn_deadline": "", "exempt_from_turn_deadline": false}
#   },
#   "status": "ok",
#   "uptime": "85h21m25.225173002s",
#   "version": "v1.16.0-799-g6ae31fb8"
# }

# Fleet status
curl http://127.0.0.1:9090/api/v1/status | jq '.active_projects'

# Open the dashboard
open http://127.0.0.1:9090/
```

### 7. Create Your First Project

A new project is added via `POST /api/v1/projects` and **all three** of `name`,
`repo_url`, and `workdir` are required — a missing field returns 400 with the
exact names. The example below shows each one with its source:

**Operator credential required (SCHED-GAP-1619):** `SCHEDULER_OPERATOR_TOKEN`
must be set on the daemon, and every mutating request must present it as
`-H "Authorization: Bearer $SCHEDULER_OPERATOR_TOKEN"`. With no credential
configured the daemon fails closed — every mutation is refused with **503**;
with one configured, a missing or wrong credential gets **401**.

```bash
curl -s -X POST http://127.0.0.1:9090/api/v1/projects \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $SCHEDULER_OPERATOR_TOKEN" \
  -d '{
    "name":     "my-project",                                   # fleet-unique name
    "repo_url": "github.com/your-org/my-project",               # what the foreman reads
    "workdir":  "/home/your-name/my-project"                    # where the foreman runs
  }'
# 201 (with a valid operator credential) — defaults applied, created DISABLED:
# {"name":"my-project","weight":10,"priority":5,"cooldown_s":900,
#  "decay_rate":1,"enabled":false,"created_at":"...", ...}
```

**Cooldown default split (SCHED-GAP-195):** this API create path defaults
`cooldown_s` to **900** (15 min — an interactive create is meant to be
observed soon). A project seeded from `fleet.toml`/config instead gets the
**7200** (2 h) baseline resolved by `internal/config/loader.go`. The two
defaults are intentional and producer-specific — know which producer you
used before assuming a cooldown.

**New projects arrive `enabled: false`** — creating never auto-enables. The
queue will stay empty until you enable the project explicitly:

```bash
# Option A — set enabled=true via the canonical project update route
curl -s -X PUT http://127.0.0.1:9090/api/v1/projects/my-project \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $SCHEDULER_OPERATOR_TOKEN" \
  -d '{"enabled":true}'

# Option B — use the convenience sub-route (same effect, single call)
curl -s -X POST http://127.0.0.1:9090/api/v1/projects/my-project/resume \
  -H "Authorization: Bearer $SCHEDULER_OPERATOR_TOKEN"
```

After either call, a `GET /api/v1/projects/my-project` will show
`"enabled":true` and the scheduler will pick the project up on the next
evaluation cycle. The full project body is documented under
[POST /api/v1/projects](docs/api.md#post-apiv1projects); the migration tool
(`make migrate`) is the faster path if you are importing existing cron jobs.

## Deployment

### Systemd

```bash
make deploy-install
sudo systemctl enable --now coding-hermes-scheduler
sudo systemctl status coding-hermes-scheduler
```

`make deploy-install` installs the system unit and a drop-in at
`/etc/systemd/system/coding-hermes-scheduler.service.d/rebuild.conf` that points
`ExecStartPre` at the canonical in-repo `scripts/schedulerd-build.sh` in this
checkout. Keep the checkout in place; the helper builds it with `GOWORK=off`
and logs to `${TMPDIR:-/tmp}/schedulerd_build.log`. The supplied unit contains
fleet-specific paths and settings besides `ExecStartPre`: adapt those to your host
before starting it. This target installs a system unit, not the fleet's user unit.

The gateway API key is loaded from a 0600 env file (`/etc/coding-hermes/gateway.env` →
`API_SERVER_KEY=...`, template: `deploy/gateway.env.example`) via `EnvironmentFile`;
`cmd/schedulerd/main.go` defaults `--gateway-key` to `$API_SERVER_KEY`. **Never pass
`--gateway-key` on the command line** — argv is world-readable via `ps aux` (GAP-038).

### Local layout note (double nesting)

This repo's canonical checkout on the fleet host lives at
`/home/kara/coding-hermes-scheduler/coding-herms-scheduler/` (typo'd double
nesting — the outer `/home/kara/coding-hermes-scheduler/` directory is NOT the
repo; it holds only the outer `.coding-hermes/tasks.md` pointer and previously
a stale `schedulerd` binary, removed 2026-08-13). Build and run from the inner
checkout: `bin/schedulerd` (the systemd unit builds it via `ExecStartPre`).
`repo_url` for the repo is `github.com/coding-hermes/scheduler` (GAP-039/040).
2026-09-26 (CLN-1): the outer directory is now exactly that pointer — stale
siblings there (an older README copy, a stale `.gitignore`, a 0-byte
`scheduler.db`, and a duplicate `internal/database` tree written by a
mis-rooted command) were archived out. Do not add files to the outer
directory; anything that is not the repo belongs in the inner checkout.

### Dedicated Gateway (recommended for production)

For production fleets, run the scheduler on a dedicated Hermes gateway instance (separate cgroup, isolated MCPs, independent restart cycle). See [deploy/gateway-setup.md](deploy/gateway-setup.md) for full setup instructions.

```
 Main Gateway (:8642)          Scheduler Gateway (:8643)
   ├─ main chat                   ├─ foreman tick A
   ├─ Telegram bridge             ├─ foreman tick B
   └─ ...                         └─ ...
         ↑                             ↑
    systemd cgroup              separate cgroup (MemoryMax=16G)
```

### What's Happening

The scheduler evaluates on demand — at startup, when a slot frees up, or via
manual `POST /api/v1/evaluate` (event-driven; 30s minimum interval). On each
evaluation it:
1. Computes urgency for each project (based on priority + time since last run)
2. Packs the most urgent projects into a weight budget (default 100)
3. Spawns foreman ticks via the Hermes gateway API
4. Records outcomes (queued → running → completed/failed)

A 5-minute eval-stall watchdog forces re-evaluation when the fleet sits idle,
so cooldown-expired projects don't go unscheduled (GAP-042).

You can monitor, pause, or adjust any project through the dashboard, REST API, or MCP tools.

### BOARD-STALE pick-time evidence

In the daemon's standard log, `BOARD-STALE` reports that a selected
board-driven (tasks-mode) lane's working-copy board differs byte-for-byte
from the locally cached `origin/main` board. The comparison runs after packing,
before admission; it is evidence only, not a veto or an automatic repair. It
includes uncommitted board edits, so equal commit hashes do not imply equal
board bytes. `origin/main` is the local remote-tracking ref, not a fresh fetch.

Example from the scheduler's drift test (timestamps and hashes vary):

```text
BOARD-STALE (SCHED-GAP-16981): code-factory workdir_sha=471aa753fb511e4daac4808d4a0cf992f89b7177 origin_main_sha=3d4ebaf9d1385ab198c21b58e9b9365a02c83c9d disagreeing=CF-079:complete->pending board=.coding-hermes/board/tasks.jsonl
```

`workdir_sha` is the checkout HEAD, `origin_main_sha` is the remote-tracking
commit, and each `disagreeing` entry is `id:workdir-status->origin-status`;
`absent` means a row is missing on that side. At most eight entries are shown,
followed by `+N more` when needed. `none-status-identical` means bytes differ
but named row statuses agree. Matching bytes produce no line. A
`BOARD-STALE-SKIP` line gives a reason when a comparison cannot be made;
missing boards are silent, so silence alone does not prove freshness.

### Hop-alert consumer timer

The optional user-systemd `hop-alert-consume.timer` runs the one-shot
`hop-alert-consume.service`: its Python consumer reads the hop-liveness
watcher's `~/.hermes/logs/hop-liveness-alerts.jsonl` and files `down` alerts
as pending rows in the checkout's `.coding-hermes/board/tasks.jsonl`;
`recovered` records close the corresponding open rows. The consumer tracks
its offset and processed identities in
`~/.hermes/logs/hop-alert-consumer-state.json`, and service output goes to
`~/.hermes/logs/hop-alert-consumer.log`.

The shipped timer sets `OnBootSec=90s`, `OnUnitActiveSec=1min`, and
`AccuracySec=10s` (systemd scheduling accuracy, not an exact deadline). It is
separate from the daemon and must be installed and enabled; review the
service's checkout path for your host first. To inspect an installed timer:

```sh
systemctl --user list-timers hop-alert-consume.timer
```

Install and enable it (plus the one-minute `hop-liveness-watch.timer`
watcher, whose `hop-liveness-watch.service`/`hop-liveness-watch.timer`
units feed it):

```sh
install -m 0644 deploy/hop-alert-consume.service deploy/hop-alert-consume.timer ~/.config/systemd/user/
install -m 0644 deploy/hop-liveness-watch.service deploy/hop-liveness-watch.timer ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now hop-alert-consume.timer hop-liveness-watch.timer
```

See [the hop-liveness watchdog runbook](docs/hop-liveness-watchdog.md) for
installation, recovery behavior, and consumer options.

### Cooldown residue sweep timer

The daily user-systemd `cooldown-residue.timer` runs the read-only
`cooldown-residue.service` (SCHED-GAP-1670): the detector opens the scheduler
DB read-only and reads the fleet.toml seed to report waking residue — exit 0
means clean, 1 means residue found (a journal failure is the alert) — and it
never writes. Install:

```sh
install -m 0644 deploy/cooldown-residue.service deploy/cooldown-residue.timer ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now cooldown-residue.timer
systemctl --user list-timers cooldown-residue.timer
```

---

## Architecture

```
┌──────────────────────────────────────────────┐
│              HERMES PLUGIN                     │
│  /fleet status, /fleet weight, /fleet pause  │
└──────────────────┬───────────────────────────┘
                   │ HTTP POST /mcp
┌──────────────────▼───────────────────────────┐
│              SCHEDULER (Go binary)            │
│                                               │
│  /         → Dashboard (dark theme HTML)      │
│  /api/v1/  → REST API (docs/api.md)           │
│  /mcp      → MCP server (81 tools)            │
│                                               │
│  Eval Loop (event-driven):                    │
│    Urgency → Pack → Spawn → Track             │
│                                               │
│  SQLite: projects, ticks, events              │
└──────────────────────────────────────────────┘
```

---

## API Endpoints

| Method | Path | Description |
|--------|------|-------------|
| GET | `/` | Fleet dashboard (full HTML page) |
| GET | `/dashboard/partial` | htmx partial: project table refresh |
| GET | `/projects/{name}` | Per-project detail page |
| GET | `/queue` | Global queue view |
| GET | `/ticks?page=N` | Paginated tick history |
| GET | `/namespaces/{id}` | Namespace drill-down |
| GET | `/health` | Dashboard health panel |
| — | `/api/v1/*` | Full REST API — health/status/config, projects CRUD + pause/resume/spawn/bump/unbump, namespaces + sub-routes, ticks, events, queue, fleet metrics, pause/resume/evaluate, deploy groups/templates (full route index in [docs/api.md](docs/api.md); groups/templates request bodies in `GET /api/v1/openapi.json`) |
| GET | `/api/v1/events` | Event log (severity/limit/since filters; SSE push stream at `/api/v1/events/stream`) |
| GET | `/api/v1/groups` | List deploy groups (JSONL-backed) |
| POST | `/api/v1/groups` | Create a deploy group |
| GET | `/api/v1/groups/{name}` | Get one deploy group |
| PUT | `/api/v1/groups/{name}` | Partial-update a deploy group (name immutable) |
| DELETE | `/api/v1/groups/{name}` | Delete a deploy group (JSONL row removed) |
| POST | `/api/v1/groups/{name}/deploy` | Deploy a template to a group — appends the template's task rows to each member project's board; `dry_run=true` plans without writing |
| GET | `/api/v1/templates` | List deploy templates (JSONL-backed) |
| POST | `/api/v1/templates` | Create a deploy template |
| GET | `/api/v1/templates/{name}` | Get one deploy template |
| PUT | `/api/v1/templates/{name}` | Partial-update a deploy template (name immutable) |
| DELETE | `/api/v1/templates/{name}` | Delete a deploy template (JSONL row removed) |
| POST | `/mcp` | MCP JSON-RPC endpoint |

---

## MCP Tools

All 81 tools served by `POST /mcp` (`tools/list` is the live source — the
[docs parity test](internal/mcp/readme_tools_parity_test.go) fails when this
table drifts from the registry). Verify the running daemon's surface (older
deployed builds report fewer tools):

```sh
curl -s http://127.0.0.1:9090/mcp -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' | jq '.result.tools | length'
```

| Tool | Description |
|------|-------------|
| `fleet_status` | Fleet-wide status and budget |
| `fleet_projects` | List all projects with config |
| `fleet_lane_tree` | Lane hierarchy (SCHED-GAP-1587): primaries with satellites nested (parent → children, per-node depth); disabled lanes keep their position, dangling parents surface as roots |
| `fleet_project_detail` | Get single project details |
| `fleet_set_weight` | Change project weight (1-100) |
| `fleet_set_priority` | Change project priority (1-10) |
| `fleet_set_cooldown` | Set cooldown duration |
| `fleet_set_decay` | Tune decay rate |
| `fleet_set_model` | Set a project's model/provider pair (one coherent unit — both required) |
| `fleet_set_budget` | Set daily/weekly/final USD spend caps (only supplied windows are written) |
| `fleet_set_prompt` | Set the project prompt + mode (empty prompt clears to the namespace default) |
| `fleet_set_enabled` | Enable/disable a project (disable stamps GAP-044 provenance) |
| `fleet_pause` | Pause a project |
| `fleet_resume` | Resume a project |
| `fleet_add` | Add a new project |
| `fleet_ticks` | List ticks for a project |
| `fleet_evaluate` | Force evaluation cycle |
| `fleet_pause_scheduler` | Pause the scheduler |
| `fleet_resume_scheduler` | Resume the scheduler |
| `groups_list` | List deploy groups (JSONL-backed) |
| `groups_get` | Get one deploy group by name |
| `groups_create` | Create a deploy group (named project list) |
| `groups_update` | Partially update a group (projects and/or description) |
| `groups_delete` | Delete a deploy group |
| `templates_list` | List deploy templates (JSONL-backed) |
| `templates_get` | Get one deploy template by name |
| `templates_create` | Create a deploy template (named task definitions) |
| `templates_update` | Partially update a template (description and/or tasks) |
| `templates_delete` | Delete a deploy template |
| `groups_deploy` | Deploy a template's task rows to every member project of a group (`dry_run` plans without writing) |
| `events_list` | Read the event log (`since` returns only events with id > since) |
| `observatory_snapshot` | Compute one Observatory snapshot over the tick history: tick-rate buckets, per-namespace allocation (volume share vs configured weight) and failure heatmap; `window` (seconds or 1h/6h/24h/7d, default 6h) + optional `namespace` filter (SCHED-GAP-1592) |
| `gateway_errors` | Count ticks NOT run because the gateway refused them over the last 24h: `total`, `by_class` (`unavailable_503`/`rate_limited_429`/`connection_refused`, every class present even at 0) and `by_project` rows ordered by total desc (SCHED-GAP-1654) |
| `namespaces_list` | List all namespaces (allocation pools) |
| `namespaces_get` | Get one namespace by id (weight, caps, admission_mode, load_gate) |
| `namespaces_create` | Create a namespace (id + positive weight required) |
| `namespaces_update` | Partially update a namespace (only passed fields are written) |
| `namespaces_delete` | Delete a namespace (`confirm=true` soft / `confirm=true&purge=true` hard) |
| `namespaces_projects` | List projects assigned to a namespace |
| `namespaces_move` | Assign a project to a namespace |
| `project_delete` | Delete a project (`confirm`/`purge` semantics as the REST route; refused while enabled) |
| `project_spawn` | Spawn a tick for a project immediately (bypasses cooldown) |
| `project_bump` | Temporarily accelerate a project (reason required, 1-8 ticks) |
| `project_unbump` | Abort an active bump, restoring pre-bump cooldown |
| `tick_get` | Get one tick by id (includes worker waves when present) |
| `config_get` | Resolved runtime config (honest subset: db_path, weight_budget, paused, version) |
| `queue_get` | Scheduling queue: enabled projects by urgency, descending |
| `metrics_get` | Fleet metrics in one read-only call (each block states `available=true\|false`) |
| `features_get` | Per-feature live usage counters (SCHED-GAP-131) — every tracked mechanism's `use_count` + first/last-used, plus the `admission_mode_rows` gauge |
| `features_prune_candidates` | Dead-feature reaper report (SCHED-GAP-131) — mechanisms never used or last used more than `weeks` ago (default 8); flag only |
| `cooldown_residue` | Cooldown-pin residue detector (SCHED-GAP-1670) — ENABLED lanes whose live `cooldown_s` sits strictly BELOW their own pin; read-only, never mutates |
| `peers_list` | Federation peers with freshness — `stale` computed against the peer freshness window (REMOTE-003) |
| `peers_register` | Register or refresh a federation peer (identity only — liveness is heartbeat-only) |
| `peers_heartbeat` | Stamp a registered peer's `last_contact` to now (no auto-register) |
| `peers_events` | REMOTE-006 durable per-peer event slice — last-seen event, replay high-water mark (`last_event_id`), counted `dedupe_drops`; `id` optional (omit or `*` = every scheduler; `scheduler_id` accepted as alias) |
| `cadence` | Configured-vs-achieved run rates per lane (SOL-CADENCE) — `target_runs_per_day`, `achieved_runs_per_day`, `target_deficit_per_day` over a 7-day window |
| `fed_query` | Federation query envelope (REMOTE-010): op + args + required `corr_id`; returns the §2.2 response envelope verbatim |
| `fed_peer_status` | Federation read op `peer.status` — identity, version, clock, load, uptime |
| `fed_fleet_status` | Federation read op `fleet.status` — peers, projects, active ticks, budget |
| `fed_projects_list` | Federation read op `projects.list` — project rows (name, enabled, weight, priority, cooldown) |
| `fed_queue_get` | Federation read op `queue.get` — the ordered scheduling queue |
| `fed_ticks_list` | Federation read op `ticks.list` — tick rows, newest first |
| `fed_events_list` | Federation read op `events.list` — event rows, newest first |
| `lane_links_list` | Lane relationship map (SCHED-GAP-1700): every recorded parent→child lane link — many-to-many, within or across namespaces — with each endpoint's namespace and a derived `cross_namespace`. Filters: `lane` (either endpoint), `parent`, `child`. Reference only — never changes scheduling |
| `lane_link_add` | Record one parent→child lane link (operator credential required; named refusals for self-link, cycle, duplicate edge). Reference only — never changes scheduling |
| `lane_link_remove` | Remove one parent→child lane link (operator credential required; a missing edge is a not-found error, never a silent success) |
| `lane_relations` | Who is X related to: `direction=parents\|children\|ancestors\|descendants` — the direct relations or the transitive closure nearest hop first (depth + via edge per node), in one call |
| `lane_is_ancestor` | Is Y an ancestor of X — the reachability answer plus its witness path and hop count, in one call |
| `agents_list` | Agent registry (SCHED-GAP-1665): the execution targets work can be handed to — name, capabilities, endpoint, registered_at, updated_at. Advisory inventory (the relay decides whether an agent exists). Optional `capability` filter |
| `agents_register` | Register or refresh an agent (operator credential required): `name` (the bus identity), `capabilities` (free-form comma list, normalized on write), `endpoint` (optional absolute http(s) relay base URL; empty inherits the scheduler's `[crier]` url) |
| `agents_unregister` | Unregister an agent (operator credential required); an unknown name is a not-found error, never a silent success. Routing is unaffected — the dispatch-targets file, not the registry, decides which agent runs a lane |
| `hooks_list` | S13 lane hooks: the armed pre/post definitions — hooks file path, ordering mode, and every step (id, phase, level, target, priority, command, args, timeout_s, on_failure, enabled). `error` present when the last reload was rejected (the previous set stays armed) |
| `hooks_plan` | Resolve the pre/post plan one lane would actually run (`lane` required; `namespace`/`workdir`/`repo` substitute the placeholders) — the same `lanehook.Resolve` the tick path uses |
| `hooks_reload` | Re-read the hooks file now (operator credential required). A rejected edit reports the error and leaves the PREVIOUS set armed |
| `hooks_upsert` | Create or replace one hook step by id (operator credential required); writes through to the file and reloads. Validation refuses an unknown `{placeholder}` or a relative command before anything is written |
| `hooks_delete` | Delete one hook step by id (operator credential required); an unknown id is a not-found error, never a silent success |
| `wakes_list` | Wake tables (SCHED-GAP-17002): list persisted wake-ups — promises to run a lane at a future time or on an external event — newest-first; optional `state` filter (pending/firing/fired/cancelled/skipped). Rows are never deleted; the table is the audit |
| `wakes_get` | One wake row: project, kind, when, payload, state, created_by/at, `fired_at` and the tick id it produced |
| `wakes_create` | Schedule a wake — EXACTLY ONE clause: `at` (RFC3339 one-shot), `in_minutes`, `daily` (local HH:MM, re-arms daily) or `external` (fires via `wakes_fire`). Spawn rides the operator path with `wake_table` provenance; a blackout window defers it; a busy lane skips it (recorded) |
| `wakes_cancel` | Cancel a PENDING wake (a state change — the record stays); 409-equivalent when already fired/cancelled |
| `wakes_fire` | Fire an EXTERNAL wake now — the external-system entry ("deploy finished, run QA"); only pending external wakes fire |

Every `fed_*` read answers about **this** scheduler: the response envelope's `peer` member names it. `fed_peer_status` (op `peer.status`) **requires** `args.peer` — the identity the read is about — and the other reads default to this scheduler while accepting `args.peer` only as an assertion of that same id. A peer naming a *different* scheduler is refused (SCHED-GAP-1741) instead of silently being answered from the local read; to read a remote peer use the CLI (`scheduler-query <peer> <op>`), the crier bus topic `fed.query.<peer>`, or `POST /api/v1/federation/query` on that peer.

Every federation transport carries its OWN caller identity. The scheduler-query CLI reaches a peer over the Crier bus (`bus:transport`); the HTTP `POST /api/v1/federation/query` endpoint derives caller identity from the authenticated operator request (normally `operator:token` via `X-Operator-Token`); MCP tools (`fed_peer_status`, `fed_query`, …) use the MCP auth-mode identity (`mcp:auth-token`). The bus topic's peer id selects the destination, not the caller. Federation allow-lists are per caller identity, so an operation allowed for one transport may still be refused on another.

[^1]: `fed_*` and `peers_*` tools are deny-all by default — see [Federation tools — deny-all by default](#federation-tools--deny-all-by-default) for configuration.

---

## Scheduling Model

### Weight (1-100)
How much concurrency budget a project consumes per tick. Budget default: 100.

### Priority (1-10)
How frequently a project runs. Mapped to interval via geometric curve:

```
interval = max_interval / (max_interval / min_interval) ^ ((priority-1) / (levels-1))
```

| Priority | Interval (min=30s, max=24h) |
|----------|----------------------------|
| 10 | 30 seconds |
| 8 | ~3 minutes |
| 5 | ~42 minutes |
| 3 | ~4.1 hours |
| 1 | 24 hours |

### Urgency

```
urgency = priority × (1 + time_since_last_run / interval) ^ decay_rate
```

Higher urgency projects get picked first.

### Cooldown

Default 900s between successive ticks for the same project.

### Dry ticks — why a tick that ran produced nothing (`ticks.failure_reason`)

A tick that COMPLETES with no artifact (no commit, no file delta, no DuckBrain
key) records `outcome='dry_run'` (or `no_work` for a zero-tool session). The
outcome names the *result*; `ticks.failure_reason` names the *cause*. Since
SCHED-430 a dry tick writes exactly one token from a closed vocabulary, in the
same finalization UPDATE as the outcome:

| token | meaning |
|---|---|
| `EMPTY_BOARD` | nothing dispatchable was observed — the board was read and held zero open rows, or the lane has no readable board |
| `OWNERSHIP_BARRIER` | the board has open rows but every one is claimed / in progress / in rework — owned by another in-flight tick or worker |
| `GATE_WITHHELD` | work existed and the tick still dispatched nothing: the scheduler stood the lane down without a dispatch, or the board's pending rows were withheld by the lane's own gates |
| `DUPLICATE_PREVENTION` | the row was closed because a duplicate spawn was refused for the lane (declared by the caller that owns the row — the pre-spawn dedup arms run before any row exists) |
| `DEFERRED` | the only remaining rows on the board are `deferred:true` — visible, deliberately not actionable |
| `WAVE_PERSISTED` | the tick's product is its worker wave (a manifest with ≥ 1 worker exists); the work lives in `tick_workers`, not in a commit of the tick's own |

Failed and timeout rows keep the transport-class markers they always had
(`gateway_drain`, `gateway_transport`, `session_silent`, `sleep_poll`,
`instant_turn`, …), and `deferred`-status rows keep an empty column — that
status already names its class.

Forensics window: `failure_reason <> ''` selects the rows whose cause is
recorded. Rows written before SCHED-430 keep `''` — there is no backfill, by
design (the data needed to classify them was never written).

```sh
sqlite3 -header -column -readonly "$HOME/.hermes/coding-hermes/scheduler.db" "
SELECT COALESCE(NULLIF(failure_reason,''),'(empty — pre-SCHED-430)') AS failure_reason,
       COUNT(*) AS n
FROM ticks
WHERE outcome IN ('dry_run','no_work') AND created_at >= datetime('now','-7 days')
GROUP BY 1 ORDER BY n DESC;"
```

### Fleet Config Mirror (fleet-sync.py)

`~/.hermes/fleet.toml` — the durable pin layer re-applied by the loader at every
daemon startup — is written by the ops script `~/.hermes/scripts/fleet-sync.py`
(not part of this repo — it lives in the Hermes ops home; run
`python3 ~/.hermes/scripts/fleet-sync.py` to print the file it would write,
`--write` to write it atomically). It **is the only writer of `fleet.toml`**
(the scheduler API is the only writer of cooldowns/pins), and it is a pure
one-way mirror:

- **DB → file, one direction, no correction rules.** It reads live API state
  (`GET /api/v1/projects`, paging until `total` is covered) plus
  `GET /api/v1/namespaces`, then regenerates `~/.hermes/fleet.toml` so every
  enabled `[[projects]]` entry's `cooldown_s` (and model/provider,
  `namespace_id`, `deliver`, `enabled`) and every namespace block
  (weight/caps/`admission_mode`/`load_gate`/wave settings/prompts) match the
  daemon's current state. It never decides values and never PUTs corrections
  back (Bane 2026-09-19: the DB is the source of truth; the API is the only
  writer).
- `fleet.toml` pins are durable across daemon restarts (the loader re-pins
  existing projects at every startup), while an API
  `PUT /api/v1/projects/{name}` cooldown change is ephemeral across restarts
  until it is re-mirrored into `fleet.toml`.
- A hand-held `OVERRIDES` block (empty by default) lets a pin survive even a
  drifted DB: the script **reads it and never rewrites it**.
- No argument parser: write mode is a literal `'--write' in sys.argv` test, so
  an unknown flag (e.g. `--writte`) silently performs a dry run. Confirm the
  `fleet.toml: mirrored …` line before trusting a write.

#### Retired: `fleet-cooldown-policy.py --apply`

`~/.hermes/scripts/fleet-cooldown-policy.py` is **RETIRED as a writer** (owner
ruling 2026-10-02). `--apply` prints
`RETIRED: … no longer writes anything` and exits 3 without touching
`fleet.toml` or the API. What remains is read-only:

- Bare invocation / `--dry-run` — the cooldown report (evaluation only; a
  documented `--dry-run` always wins over `--apply` so it can never mutate live
  state).
- `--verify` — the SCHED-GAP-121 tripwire: it compares the canonical operator
  pin set (`ELEVATED_PINS`, e.g. `h3`/`warpfs`) against `fleet.toml` and the
  live DB rows and reports `MISMATCH` lines on drift (SCHED-GAP-012). It is a
  **check, not a writer** — a mismatch is reported, never corrected.
- Its board parsers are still imported as a library by
  `fleet-cooldown-audit.py`.

**Override procedure:** to pin a project's cooldown permanently, `PUT` the value
via the API, then re-run `python3 ~/.hermes/scripts/fleet-sync.py --write` so the
durable layer re-mirrors it. If the pin must survive even a drifted DB, add it to
`fleet-sync.py`'s hand-held `OVERRIDES` block as well (read, never rewritten).

Deploy-integrity guard (SCHED-PERF-003 / SCHED-PERF-006), unchanged: the
pre-commit hook and the deploy-drain-restart verify block run
`scripts/policy-script-deploy-hash-guard.sh`, which aborts loudly whenever the
live `fleet-cooldown-policy.py` has diverged from its canonical sidecar, so a
consumer deploy/restart can no longer silently overwrite an operator's live fix.
See `docs/integration.md` for the full authority model.

---

## Configuration

Every environment variable the daemon reads — precedence chain (flag > env > TOML > default), the env-only credentials (`SCHEDULER_OPERATOR_TOKEN`, `API_SERVER_KEY`), and the knobs with no flag — is tabulated in [docs/reference/env-vars.md](docs/reference/env-vars.md).

```bash
./bin/schedulerd \
  -listen 127.0.0.1:9090 \
  -db ~/.hermes/coding-hermes/scheduler.db \
  -foreman-home ~/.hermes/foreman \
  -gateway-url http://127.0.0.1:8642 \
  -min-interval 30s \
  -max-interval 24h \
  -num-levels 10 \
  -budget 100 \
  -max-concurrent 10
```

### Flags

| Flag | Default | Description |
|------|---------|-------------|
| `-db` | `~/.hermes/coding-hermes/scheduler.db` | SQLite database path |
| `-hooks-file` | `$HOME/.hermes/hooks.toml` | S13 lane hooks: ordered PRE/POST definitions (global / namespace / lane). Missing file = no hooks (the pre-S13 behaviour); a broken edit keeps the previous set armed. Preview a lane with `schedulerd hooks preview --lane <lane>`. Env: `SCHEDULER_HOOKS_FILE` |
| `-listen` | `127.0.0.1:9090` | HTTP listen address |
| `-public-url` | _(empty)_ | Public base URL of the dashboard (e.g. `https://sched.example.com`) used to build tick-report permalinks for `deliver_mode=link`; empty = link mode falls back to full (SCHED-GAP-1607). Env: `SCHEDULER_PUBLIC_URL` |
| `-tls-cert` | _(empty)_ | PEM certificate chain; with `-tls-key`, serves the dashboard/API/MCP over HTTPS so the origin is a browser **secure context** — required for `Notification` and service workers, which the plain-HTTP tailnet origin denies outright (SCHED-GAP-1600). Empty = plain HTTP, the unchanged default. See [docs/reference/https-origin.md](docs/reference/https-origin.md). Env: `SCHEDULER_TLS_CERT` |
| `-tls-key` | _(empty)_ | PEM private key matching `-tls-cert`. All-or-nothing: a half-configured pair refuses to boot rather than silently serving cleartext. Env: `SCHEDULER_TLS_KEY` |
| `-min-interval` | `30s` | Fastest tick interval |
| `-max-interval` | `24h` | Slowest tick interval |
| `-num-levels` | `10` | Number of priority levels |
| `-budget` | `100` | Weight budget |
| `-max-concurrent` | `10` | Max concurrent foremen |
| `-namespace-mode` | `false` | Enable multi-namespace scheduling |
| `-tick-timeout` | `2h` | Maximum tick duration before timeout (2h) |
| `-api-read-timeout` | `5s` | Per-request deadline for the heavy read API surfaces (`/api/v1/status`, `/projects`, `/namespaces`, `/ticks`); a stalled DB helper returns 504 naming the helper instead of hanging the handler (SCHED-GAP-1575-B; `<= 0` = keep the 5s default) |
| `-test-verify` | `0` | Run N-cycle correctness verification and exit |
| `-duckbrain-ns` | `scheduler` | DuckBrain namespace for sync |
| `-duckbrain-url` | `http://localhost:3000` | DuckBrain HTTP server URL |
| `-simulate` | `false` | Run in dry-run/simulation mode (no real spawning) |
| `-sim-success` | `0.85` | Simulated success rate (0.0-1.0) |
| `-sim-count` | `0` | Generate N simulated ticks and exit (0 = run loop) |
| `-gateway-url` | `http://127.0.0.1:8642` | Hermes gateway API URL (empty = use exec.Command) |
| `-gateway-key` | `$API_SERVER_KEY` | Hermes gateway API key |
| `-no-exec-fallback` | `true` | Permanent deliberate default: avoid a local CLI spawn stampede when an upstream outage hits an already load-70 host. Gateway drops are harness-side and excluded from the lane's failure rate; check the configured gateway and `schedulerd` logs for the POST error, then retry after recovery. Set `false` to opt in to exec fallback. |
| `-foreman-home` | `~/.hermes/foreman` | HERMES_HOME path for foreman sessions |
| `-sim-setup` | `false` | Create test fixture with 13 dry-run projects (12 enabled + 1 disabled) |
| `-sim-ticks` | `10` | Number of evaluation ticks to run in sim-setup mode |
| `-config` | (none) | Path to TOML fleet config file — see [docs/reference/root-toml.md](docs/reference/root-toml.md) for which `[scheduler]` keys the root TOML actually applies vs ignores |
| `-failure-window` | `100` | Number of recent ticks per project for `/api/v1/status` per-project failure-rate breakdown |
| `-auto-disable-failure-rate` | `0` | Per-project failure-rate threshold (0.0–1.0) for auto-disable; `0` = off |
| `-auto-disable-window` | `100` | Ticks per project over which auto-disable failure rate is computed |
| `-auto-disable-min-ticks` | `50` | Minimum ticks in window before auto-disable can fire |
| `-log-file` | `~/.hermes/coding-hermes/scheduler.log` | Path to append structured tick logs (JSON lines); empty disables. Default derived from `-db` (SCHED-GAP-1647): the default/production db keeps this path, any other db logs to `<db>.log`; an explicit `-log-file` always wins |
| `-show-config` | `false` | Print resolved config (CLI + env) as TOML and exit |
| `-schema` | `false` | Output JSON Schema for schedulerd.toml and exit |
| `-duckbrain-interval` | `5m0s` | DuckBrain sync interval (spool replay cadence) |
| `-gateway-response-timeout` | `30m0s` | Per-turn deadline for a gateway /v1/responses POST; a stalled POST fails the tick before `--tick-timeout` (SCHED-GAP-117; 0 disables) |
| `-gateway-transient-retries` | `3` | Bounded transient-gateway retry count (SCHED-GAP-1681): a 5xx/refused-dial/SSE stream-drop is retried up to N times on the same model/provider pair with the SAME session key (`X-Hermes-Session-Key` = tick id, session continuation), so the agent resumes where the stream died. Every POST lands on `gateway_trace.Attempts` and the `ticks.attempts` column. `0` = single attempt (retry off). Env: `SCHEDULER_GATEWAY_TRANSIENT_RETRIES`; TOML `scheduler.gateway_transient_retries` |
| `-peer-freshness-window` | `180` | Peer freshness window in seconds for the federation peer registry (REMOTE-003): a peer whose last `POST /api/v1/peers/{id}/heartbeat` is older renders `stale:true` (with its `last_contact`, never a "down" state) on `GET /api/v1/peers`. Env: `SCHEDULER_PEER_FRESHNESS_WINDOW` |
| `-groups-file` | (none) | JSONL file for deploy groups (default `<db dir>/groups.jsonl` when the blocks store is enabled; empty = default paths) |
| `-load-gate-hard-threshold` | `0` | Upper limit for batch admission. Set above the soft threshold to admit satellite role lanes at local exec nice 19 between thresholds. |
| `-load-gate-threshold` | `0` | Defer new spawns while the 1-minute load average is at or above this value (SCHED-GAP-125); `0` = disabled. Work is deferred, not dropped — it runs once load drops. Namespaces opt out via `load_gate='off'` |
| `-feature-prune-weeks` | `8` | Prune window (weeks) for the dead-feature reaper (SCHED-GAP-131): `/api/v1/features/prune-candidates` flags mechanisms whose last proven use is older than this (or never used). Flag only — nothing is auto-deleted |
| `-model-rates-file` | (none) | JSON price-sticker file applied over the builtin model rates at startup (ADV-R09/G8): `{as_of, models:{name:{in_per_m,out_per_m}}, providers:{...}}` — refresh stickers without a rebuild |
| `-reap-sessions` | `false` | Run one SCHED-GAP-089 reap pass against the agent state store (`~/.hermes/state.db`) and exit — DRY-RUN by default, writes nothing |
| `-reap-sessions-apply` | `false` | With `--reap-sessions`: APPLY the pass — close selected sessions (`ended_at` + `end_reason='reaped'`). Without it the pass is a dry-run (SCHED-GAP-089) |
| `-session-db` | `~/.hermes/state.db` | Agent state database path for `--reap-sessions` (SCHED-GAP-089) |
| `-session-reap-threshold` | `24h0m0s` | Stale api_server session reap threshold (SCHED-GAP-089; default 24h) |
| `-sim-idle` | `0` | Fraction of completed sim ticks with zero commits (0-1) — exercises adaptive-cooldown slow-down in dry-runs |
| `-slot-patience` | `5m0s` | How long a tick waits for a free slot before being dropped; the drop emits an event (ADV-R08/G3) |
| `-spawn-mem-limit-mb` | `0` | Per-spawn RLIMIT_AS memory cap in MiB applied to spawned foreman processes (ADV-R11, GAP-048 cure); `0` = off (default). NOT an admission gate — every selected project still spawns; the cap constrains the spawned process's resources at spawn time (inherited by its workers). Best-effort: a failed cap WARNs and the spawn continues |
| `-board-stasis-gate` | `true` | SCHED-GAP-1678: exclude a cooldown-mode BUILDER lane from selection while its board file has NOT changed since its previous completed tick (a tick on a static board no-ops ~69% of the time vs 25% when it moved, and costs more per tick). mtime+size+content-digest fingerprint, fails open on an unreadable/missing board, tasks-mode and reporter-class lanes exempt, a non-completed previous tick is never gated, no cooldown consumed, and `ForceEvaluate` bypasses it. Skips log `BOARD-UNCHANGED` and count as `board_unchanged_skips` on `/api/v1/status`. Env: `SCHEDULER_BOARD_STASIS_GATE`; `false` = pre-gate scheduling |
| `-session-silence-grace` | `0s` | SCHED-GAP-1707: session-silence watchdog — terminate a gateway tick whose session shows no token delta and no tool activity for this long (`failure_reason=session_silent`, quiet duration on the tick row, `telemetry_partial=1`). Producing sessions are never killed; cooldowns untouched. Env: `SCHEDULER_SESSION_SILENCE_GRACE`; `0s` = disabled |
| `-session-poll-loop-min-ticks` | `0` | SCHED-GAP-1698: poll-loop idle guard — terminate a gateway tick whose session shows a confirmed sleep-poll tool cycle (sleep-led or read-only status probes at a fixed cadence in two consecutive 5-minute strides, zero advancement) for 4 consecutive guard passes (`failure_reason=sleep_poll`, confirmed span on the tick row, `telemetry_partial=1`). This many tool calls per stride; `0` = disabled (default), values 1-5 clamp to the built-in floor of 6. Producing sessions are never killed (any non-poll call, a gap past 10 minutes, or unreadable telemetry spares the tick); cooldowns untouched. Env: `SCHEDULER_SESSION_POLL_LOOP_MIN_TICKS` |
| `-disable-tick-push` | `false` | SCHED-GAP-1594: skip the per-tick git push at tick exit (SCHED-GAP-1694's push-at-exit). Ticks only update the web dashboard (tick rows, `/api/v1/status`, `/health` — the health panel shows the `live` vs `pushed` state) and the fleet-strand-push cron is the only remaining pusher. Default `false` = backward compat (per-tick push stays on). Env: `SCHEDULER_DISABLE_TICK_PUSH` |
| `-tasks-pacing` | `1m0s` | Minimum post-tick spacing before a tasks-mode project re-admits, +up to 20% jitter (SCHED-GAP-136); `0` = disabled. Library default 0; the fleet binary ships 60s. Composes with (never replaces) failure backoff |
| `-templates-file` | (none) | JSONL file for deploy templates (default `<db dir>/templates.jsonl` when the blocks store is enabled; empty = default paths) |
| `-verify-board` | (none) | Check board closure-evidence violations (SCHED-GAP-085): exit 0 when no closed row is missing all of reasoning/commit_hash/worker_summary, exit 1 when any |
| `-version` | `false` | Print version/build info and exit |

Declarative fleet seeding via TOML: `./bin/schedulerd --config fleet.example.toml`

#### DuckBrain sync auth (`DUCKBRAIN_API_KEY`)

When `DUCKBRAIN_API_KEY` is set, every sync request carries it as the `X-API-Key` header — the daemon validates the key once at startup with a side-effect-free probe, and a rejected key (HTTP 401/403) fails fast with a distinct HIGH `DuckBrain API key REJECTED` event instead of spooling every failed write. A 429 from the DuckBrain daemon is treated as backpressure rather than an error: the current burst stops, the remaining writes spool, and they replay on the next `-duckbrain-interval` tick. With the env var unset or empty the daemon stays in pre-auth compatibility mode — no probe is made and no `X-API-Key` header is sent (deliberate, not a bug).

### Per-lane and per-namespace gateway endpoints (SCHED-GAP-1712)

The daemon used to resolve **one** Hermes gateway URL for the whole fleet:
`[gateway].url`. Lanes could be *distinguished* (each project may carry its own
`gateway_key`) but never *addressed* — one endpoint served every project. The
tick path now resolves an endpoint per tick through three tiers, applied
**independently to the URL and the key**:

| tier | URL | key |
| --- | --- | --- |
| lane | `projects.gateway_url` | `projects.gateway_key` |
| namespace | `namespaces.gateway_url` | `namespaces.gateway_key` |
| global | `[gateway].url` / `--gateway-url` | `[gateway].key` / `--gateway-key` |

Resolution is **lane > namespace > global**, and a tier that is empty (or
whitespace) inherits from the tier below, so a fleet that sets nothing
resolves to the global endpoint on every tick — byte-for-byte the pre-1712
behavior (`internal/scheduler/gateway_endpoint.go`,
`ResolveGatewayEndpoint`).

```toml
# global fallback for the whole daemon
[gateway]
url = "http://127.0.0.1:8642"

# a namespace may point its members at their own Hermes
[[namespaces]]
id = "remote-family"
#gateway_url = "http://10.0.0.7:8642"
#gateway_key = "fk-remote-family"

# a single lane may be addressed on its own, without moving the fleet
[[projects]]
name = "remote-lane"
#gateway_url = "http://10.0.0.9:8642"
#gateway_key = "fk-remote-lane"
```

**Auditability (no unexplained blanks):** the RESOLVED endpoint is stamped on
the tick row at dispatch time — `ticks.gateway_url` (the endpoint the POST was
addressed to), `ticks.gateway_source` and `ticks.gateway_key_source` (which
tier supplied each; `lane` / `namespace` / `global`). A blank URL always pairs
with a blank source and means "no HTTP dispatch" (an exec spawn, or a row
written before migration v61). The credential itself is never stored — the
source is the auditable fact, not the secret.

**Durability:** `gateway_url` / `gateway_key` follow the GatewayKey-conditional
pin law — the *presence* of the key in fleet.toml re-pins the row on every
boot, and an entry that omits it never clears an endpoint assigned through the
API. Clear an endpoint back to inheritance with `PUT /api/v1/projects/{name}`
(`{"gateway_url": ""}`) or `PUT /api/v1/namespaces/{id}`.

**Failure isolation:** a lane whose own endpoint is unreachable fails ITS
tick (transient blip → bounded retry → drop, or a terminal auth rejection on
401/403 when it carries its own key); no other lane is affected, because each
non-global endpoint gets its own `GatewayClient` (derived lazily, cached for
the daemon's lifetime, and deliberately never handed the daemon's shared key
implicitly). **Admission follows the same endpoint** (t_cadba34c): the
gateway HEALTH GATE (SCHED-GAP-170) judges the endpoint a lane RESOLVES to —
the daemon's own gateway for a lane that inherits it, the lane's endpoint
otherwise — so one dead daemon gateway no longer idles every remote lane, and
one unreachable lane endpoint defers only the lanes behind it. Each endpoint
keeps its own cached verdict (one probe per 30 s window per endpoint, bounded at
64 endpoints) and its own outage episode; the fleet-wide `gatewayDead` latch and
the reconnect/orphan-nudge remain GLOBAL-only. A deferred spawn is reported as a
`gateway_defer` event carrying `gateway_url`/`gateway_source`/
`gateway_key_source` and `gateway_health_endpoint`, so the endpoint that caused
the deferral is auditable without a new column.

### Model chains, per-namespace caps, and foreman prompts (fleet.toml)

Every spawn resolves its model/provider by walking an ordered fallback chain
left-to-right — the first non-empty model and the first non-empty provider,
resolved independently, win (`internal/scheduler/spawn.go`, `resolveChain`).
The chain has three tiers:

1. **Project tier** — either the project's `model` + `fallback_model` /
   `provider` + `fallback_provider` fields (legacy shape), or, when set, the
   project's `model_chain` (a JSON array of `"model@provider"` hops, which
   REPLACES those fields as the project tier — `spawn.go`, `spawnChain`).
2. **Namespace tier** — the namespace's `model_chain` hops, appended AFTER the
   project chain and BEFORE the global defaults (`spawn.go`, `spawnChain`).
3. **Global tier** — the spawner env defaults (`SCHEDULER_FOREMAN_MODEL` /
   `_PROVIDER` and their `_FALLBACK_*` counterparts). Skipped entirely when
   the project sets `no_global_fallback = true`.

```toml
[[projects]]
model = "deepseek-v4-flash"          # tier 1 (legacy shape) — primary
fallback_model = "deepseek-v4-pro"   # tier 1 fallback
# OR, as a full chain replacing the fields above (SCHED-GAP-075):
#model_chain = ["deepseek-v4-flash@deepseek-foreman", "deepseek-v4-pro@deepseek-foreman"]

[[namespaces]]
# tier 2: hops appended after the project chain, before the global defaults
#model_chain = ["kimi-k3@kimi-for-coding", "deepseek-v4-flash@deepseek-foreman"]
```

**Durability:** the scheduler seeds `model_chain` (project and namespace)
into SQLite when the row is CREATED from fleet.toml; it does NOT re-pin the
chain on an existing row at boot (`internal/config/loader.go` — `ApplyFleetConfig`
pins `model`/`provider`/`cooldown_s`/`enabled` on every restart, but `model_chain`
flows only through the create path). A fleet.toml project with no explicit
`cooldown_s` gets the config-seeded default **7200** (2 h baseline,
`defaultProjectCooldown` in `loader.go`) — NOT the API-create default of
**900** that `POST /api/v1/projects` stamps on interactive creates
(SCHED-GAP-195); the split is intentional: config-seeded projects are fleet
policy and run cold, API-created projects are operator actions observed soon.
Change a chain on a live namespace via
`PUT /api/v1/namespaces/{id}` (`{"model_chain": "[...]"}`), on a live project via
`PUT /api/v1/projects/{name}` (`{"model_chain": "[...]"}` — `""` clears it).
Invalid JSON or an empty array contributes nothing to the chain (`spawn.go`,
`parseModelChain`).

### Foreman prompts: `default_prompt`, `prompt`, `prompt_mode`

The tick prompt is assembled per spawn (`spawn.go`, `buildForemanPrompt`):

- **Base** = the namespace `default_prompt`; empty/absent → the built-in
  foreman prompt.
- **Project `prompt`** is then appended (`prompt_mode = "append"`, the
  default) or replaces the base entirely (`prompt_mode = "replace"`).
- The scheduler always adds dynamic context around it — a
  `[Scheduler tick: <id>]` prefix and a footer with the workdir and worker
  model/provider (`spawn.go`, `buildForemanPrompt`) — no configured prompt
  can lose them.

```toml
[[namespaces]]
#default_prompt = "You are the foreman for this namespace."   # base for every project here

[[projects]]
#prompt = "Extra standing instructions for this project."     # appended by default
#prompt_mode = "append"   # "append" (default) | "replace"
```

`prompt` and `prompt_mode` are data, not pins: `ApplyFleetConfig` re-writes
them on every boot when the key is present in fleet.toml, and a keyless entry
leaves an API-assigned value untouched (`internal/config/loader.go`,
GatewayKey-style conditional pin). The same is true of namespace
`default_prompt`.

### Per-namespace concurrency: `max_concurrent`

A namespace may cap how many of its projects run ticks at once —
`0`/absent = unlimited (the global `--max-concurrent` still applies);
a positive value is the namespace's live cap, enforced by the packer
(`internal/scheduler/packer_select.go`, `nsCapMap`) and authoritatively rechecked
at the `SlotPool.spawn` admission point (`internal/scheduler/slot_pool.go`).
This is independent of named usage-pool accounting; a tick can be subject to
both controls. See [`docs/usage-pools-spec.md`](docs/usage-pools-spec.md).

```toml
[[namespaces]]
#max_concurrent = 1   # serialize the lane: max one running tick in this namespace
```

Durability asymmetry (SCHED-GAP-149): a POSITIVE value re-pins from
fleet.toml on every boot; `0`/absent leaves the live DB cap untouched, so a
cap set via `PUT /api/v1/namespaces/{id}` survives a restart with a keyless
entry. A negative value in fleet.toml normalizes to 0 (never a boot error).

### Test-time simulator (env-only)

All clock reads and waits go through `internal/clock`; the implementation is selected by environment (there is no flag for it):

| Env var | Default | Description |
|---------|---------|-------------|
| `SCHEDULER_TIME_MODE` | `real` | `real` = wall clock; `sim` = test-time simulator (also requires `--simulate`) |
| `SCHEDULER_TIME_SCALE` | `1.0` | simulator speed: a blocked wait of `d` costs `d/scale` of real time while the virtual clock advances the full `d` (10 / 100 / 1000) |
| `SCHEDULER_TIME_START` | now | simulator start instant (RFC3339) |
| `SCHEDULER_TIME_AUTOADVANCE` | `0` | `1` = skip straight to the next armed timer at zero real cost |

`SCHEDULER_TIME_MODE=sim` refuses to boot unless `--simulate` is also set (a stray env var can never move the live fleet onto a fake clock), and every boot logs `TIME: clock <mode>`. See AGENTS.md → "Test-time simulator" for the test-facing API (`Advance`, `WaitForNextTimer`, `NewManualSimClock`).

**Speeding up real-clock rehearsals (SCHED-GAP-1629).** Without these env vars every simulated wait burns real wall time: a 10-tick `--simulate --sim-setup --sim-ticks 10` rehearsal takes ~32s (sleep-bound, 0.3% CPU), and `--sim-count` ticks fire at most 8 per 500ms ticker beat, so the old 30s bulk-sim window FATALed at ~480 ticks. The same 10-tick rehearsal under the simulator runs in ~0.2s — the sim flags and the clock env vars go together:

```sh
# real clock: ~32s (sleep-bound)
./bin/schedulerd --simulate --sim-setup --sim-ticks 10 --db /tmp/rehearsal.db --listen 127.0.0.1:0

# sim clock, scale 1000: ~0.2s (161x faster)
SCHEDULER_TIME_MODE=sim SCHEDULER_TIME_SCALE=1000 SCHEDULER_TIME_START=2026-09-25T00:00:00Z \
  ./bin/schedulerd --simulate --sim-setup --sim-ticks 10 --db /tmp/rehearsal.db --listen 127.0.0.1:0
```

`--sim-count`'s context window now derives from the tick count: ceil(count/8) × 500ms + 10s headroom (SCHED-GAP-1629), and a deadline-exceeded error names the ceiling and the escape hatch.

---

## Hermes Plugin

Symlink the plugin to register `/fleet` slash commands:

```bash
ln -s $(pwd)/plugin ~/.hermes/plugins/coding-hermes
```

Commands:
- `/fleet status` — Show fleet status
- `/fleet projects` — List all projects with weight, priority, and last tick info
- `/fleet detail <project>` — Show one project's details including tick history
- `/fleet weight <project> <N>` — Change weight
- `/fleet priority <project> <N>` — Change priority
- `/fleet cooldown <project> <seconds>` — Set minimum seconds between successive ticks
- `/fleet decay <project> <rate>` — Set urgency decay rate (higher = urgency builds faster when idle)
- `/fleet pause <project>` — Pause project
- `/fleet resume <project>` — Resume project
- `/fleet add <project> repo=<url> workdir=<path>` — Add a new project to the fleet
- `/fleet ticks <project>` — Show tick history
- `/fleet evaluate` — Force evaluation
- `/fleet pause-scheduler` — Pause the entire scheduler loop
- `/fleet resume-scheduler` — Resume the scheduler loop
- `/fleet range <min> <max>` — Change the geometric tick-interval range, e.g. `/fleet range 20m 48h` (requires scheduler restart to apply)
- `/fleet budget <N>` — Set the weight budget, e.g. `/fleet budget 120` (requires scheduler restart to apply)
- `/fleet rebalance` — Force an evaluation cycle (same as `/fleet evaluate`)

---

## Skills

This scheduler is part of the Coding Hermes ecosystem. See [`coding-hermes/skills`](https://github.com/coding-hermes/skills) for:

- `coding-hermes-config` — First-run setup
- `coding-hermes-foreman` — Per-project tick loop
- `coding-hermes-supervisor` — Fleet-wide oversight
- `coding-hermes-broker` — Scheduling algorithm
- `coding-hermes-worker` — Code implementation
- `coding-hermes-north-star` — Architecture reference

---

## Development

```bash
make build       # Build binaries
make test        # Fast suite: go test -short -count=1 ./... (short mode, quick feedback)
make test-full   # SLOW trust gate: go test -count=1 ./... (no -short; ~8+ min) — run before merge
make lint        # Go vet
make fmt         # Format code
make hooks       # Enable the tracked git hooks (pre-commit + push-time guard gate)
```

Git hooks are opt-in per clone; see [docs/git-hooks.md](docs/git-hooks.md) for
the pre-commit chain, the push-time guard-evidence gate, and its named
override.

### Maintenance tools

`make build` produces only `bin/schedulerd` and `bin/migrate`, but the repo
ships additional tool sources under `cmd/` that are built ad hoc — `cmd/` may
carry more residents than `bin/` shows.

**[retention-deferrals](docs/retention-deferrals.md)** copies the scheduler
database and prunes old deferral audit rows on the copy; see the linked runbook
for the flags, space requirements, and validation procedure.

**`backfill-commit-signals`** (`cmd/backfill-commit-signals/main.go:1-6`)
re-classifies historical scheduler ticks whose commit anatomy
(`ticks.code_commits` / `ticks.board_commits`) was never stamped and writes the
split back onto the tick row. It exists to repair databases affected by the
pre-SCHED-GAP-202 defect: the fix landed in the daemon at 40ae3d3b;
ticks before it recorded 0/0 anatomy regardless of commits landed).

```bash
go build -o bin/backfill-commit-signals ./cmd/backfill-commit-signals/
# 1. Dry-run (default): reports counts, writes nothing
bin/backfill-commit-signals --db ~/.hermes/coding-hermes/scheduler.db \
  --since 2026-09-19T14:03:25-05:00 --until 2026-09-21T23:59:59-05:00
# 2. Apply: stamp the split, mark the unmeasurable, note the causes
bin/backfill-commit-signals --db ~/.hermes/coding-hermes/scheduler.db \
  --since 2026-09-19T14:03:25-05:00 --until 2026-09-21T23:59:59-05:00 --apply
```

Flags (from `run()` in `cmd/backfill-commit-signals/main.go:170-181`):

- `--db` — SQLite scheduler database path (default `~/.hermes/coding-hermes/scheduler.db`)
- `--since` / `--until` — inclusive window, RFC3339 (tool defaults cover the
  2026-09-19..21 repair window; always pass your own window)
- `--dry-run` — default `true`; reports only. An explicit `--dry-run=true`
  always wins over `--apply`, so `--apply --dry-run` can never silently write
  (`main.go:193-196`)
- `--apply` — explicit write opt-in; updates ONLY `ticks.code_commits` /
  `ticks.board_commits`, both in one transaction, and re-checks the 0/0
  predicate in the UPDATE `WHERE` clause so a row the daemon stamped in the
  meantime is skipped, not clobbered (`main.go:542-576`)
- `--board` / `--board-row` / `--no-board` — optional board `tasks.jsonl` write
  appending a `review_notes` entry census of unrecoverable ticks (idempotent
  via a marker string; nothing else on the line is touched)

Safety notes, per source:

- **Irreversibility:** writes are plain UPDATEs — no undo. Run a dry-run first;
  the report states the mode explicitly (`DRY-RUN (nothing written; pass
  --apply to write)`, `main.go:708`).
- Ticks that cannot be measured (workdir gone, not a git repo, git
  unavailable, history under-reports) get the explicit unmeasured marker
  `-1/-1`, never a fake `0/0` (`main.go:559`).
- A 0-byte (truncated) database file is detected and refused before the open
  (`main.go:218, 309`).

**`reason-code-repair`** (`cmd/reason-code-repair/main.go`) reclassifies the
dry ticks of one historical window from the evidence still present on their rows
(SCHED-GAP-16947). Ticks concluded before migration v91 carry no
`ticks.reason_code`, so a three-day lane blackout (2026-10-10..12: 2,701
zero-token dry ticks while sibling lanes committed) reads as ordinary idleness.
The pass writes the closed-vocabulary code plus a `ticks.reason_code_derivation`
annotation naming the evidence and the derivation it used; it never deletes
rows, never touches status/outcome/error/tokens/commits, and never overwrites a
code that is already set (`WHERE id = ? AND reason_code = ''`), so a re-run is a
no-op.

```bash
go build -o bin/reason-code-repair ./cmd/reason-code-repair/
# 1. Dry run (default): same report, zero writes
bin/reason-code-repair --db ~/.hermes/coding-hermes/scheduler.db \
  --from 2026-10-10 --to 2026-10-13
# 2. Apply: stamp the codes + the derivation annotation
bin/reason-code-repair --db ~/.hermes/coding-hermes/scheduler.db \
  --from 2026-10-10 --to 2026-10-13 --apply
```

Flags: `--db` (default `~/.hermes/coding-hermes/scheduler.db`), `--from` /
`--to` (inclusive start, exclusive end; `YYYY-MM-DD` or RFC3339, UTC; defaults
are the measured blackout block), `--apply` (write; omit for a dry run),
`--json` (machine report), `--verbosity-limit` (per-row lines in text mode).
The derivation classes are `three_day_lane_blackout` (lane dark all window while
the fleet committed), `session_produced_no_output`, `spent_tokens_landed_nothing`,
and `fleet_wide_silence_unattributable` (kept as `unknown:<raw>`, because a
fleet-wide silence cannot be blamed on one lane). Rows whose artifact delta is
the `-1` unmeasured sentinel are reported and left alone.

**`queueprobe`** (`cmd/queueprobe/main.go`) is a one-shot render probe for
SCHED-GAP-1589: it renders the `/queue` dashboard page against a DB path given
as `os.Args[1]` and prints the HTML to stdout, proving acceptance against real
DB state without running the daemon. It builds under the default configuration
like every other `cmd/` tool (it used to sit behind a custom build tag; a
tag-only package has no file the default build or lint can see, so that
exclusion was removed):

```bash
go build -o /tmp/queueprobe ./cmd/queueprobe/
/tmp/queueprobe /path/to/a/COPY/of/scheduler.db
```

(Build command verbatim from `cmd/queueprobe/main.go:3`. Point it at a COPY of
the live database — the probe is not written for concurrent access with the
running daemon.)

**`destaudit`** (`cmd/destaudit/main.go`) is the read-only destination-policy
audit (SCHED-GAP-17084). It classifies every scheduler lane against the approved
`destination_policy` of the deploy group that owns it — the same decision
`schedulerd` applies to a tick report — and prints the result. Nothing is
written: the scheduler database is opened with `mode=ro` and the groups JSONL is
only read. Destination values are never printed; each distinct one becomes a
`T<n>/<sha256:8>` reference so two runs can be compared without publishing a chat
id.

```bash
go run ./cmd/destaudit --db ~/.hermes/coding-hermes/scheduler.db
go run ./cmd/destaudit --db <db> --groups <groups.jsonl> --all --json
```

Flags: `--db` (required), `--groups` (default: `groups.jsonl` beside `--db`),
`--all` (include disabled lanes), `--json`. Exit codes: `0` every lane
classified and none refused, `1` at least one lane would be refused (drift,
conflict, unapproved exception, invalid approval), `2` usage/IO error.

**`scheduler-query`** and **`scheduler-dispatch`** are the two operator surfaces
that ship as sources only. Their complete contracts — every positional, flag,
environment variable, exit code, wire body, and the places the help text and the
code disagree — live in
[docs/reference/cli-tools.md](docs/reference/cli-tools.md#cmdscheduler-query):

```bash
go run ./cmd/scheduler-query --help       # prints to stderr, exits 0
go run ./cmd/scheduler-dispatch --help    # prints to stderr, exits 1 (usage error; live-verified 2026-12-11)

go build -o /tmp/scheduler-query ./cmd/scheduler-query/
/tmp/scheduler-query peer-a peer.status                 # ask ONE peer over the relay bus
/tmp/scheduler-query --all fleet.status                 # the daemon's authoritative aggregate

go build -o /tmp/scheduler-dispatch ./cmd/scheduler-dispatch/
/tmp/scheduler-dispatch auger --lane docs --board /srv/fleet/tasks.jsonl \
  --text-file /tmp/directive.txt --dry-run              # render the exact body, send nothing
```

### Project Structure

Full tracked layout — every top-level entry, verified against `git ls-files`
(2026-09-26, CLN-1):

```
cmd/            # schedulerd (daemon), migrate, backfill-commit-signals, queueprobe,
                # scheduler-query (federation read), scheduler-dispatch (work dispatch),
                # reason-code-repair (tick reason-code repair pass),
                # destaudit (read-only destination-policy audit)
internal/       # api, dashboard, database, blocks, clock, config, mcp, scheduler,
                # sync, version, agentlog
ops/            # fleet invariant checker (check-fleet-invariants.py) + testdata,
                # pm-standin pipeline, ci-fixture-board.jsonl
scripts/        # gate + release + policy-hash scripts (check-invariants.sh,
                # lint-guard.sh, release-prep.sh, install-hooks.sh)
tests/          # pytest battery for ops/check-fleet-invariants.py and the shell guards
deploy/         # systemd units, gateway env template, scheduler-verify.sh
docs/           # api, fleet, design decisions, runbooks, adr/, reference/,
                # verification/, dogfood/
specs/          # S01–S12 implementation specs
skills/         # in-repo skills (scheduler-usage/) + fleet-priority-editor.html
plugin/         # Hermes plugin (Python)
assets/         # README images (dashboard.png, hermes-scheduler-banner.png)
.github/        # workflows (ci.yml, ci.yaml, release.yaml) + ISSUE_TEMPLATE/
.coding-hermes/ # board/ (canonical JSONL board), tasks.md, dogfood-log.md,
                # research/, tests/
.gitreins/      # guard config (config.yaml, tasks.yaml); history/ logs/ usage.jsonl
                # are host-local
```

Tracked root files: `README.md`, `AGENTS.md`, `CHANGELOG.md`, `CONTRIBUTING.md`,
`CODE_OF_CONDUCT.md`, `CODEOWNERS`, `DRIVER-sched-tag.md`, `GOVERNANCE.md`,
`SECURITY.md`, `SUPPORT.md`, `LICENSE`, `Makefile`, `go.mod`, `go.sum`,
`integration_test.go`, `config.example.toml`, `fleet.example.toml`,
`doc-writer-ops-2026-11-28-20-49-09.fire2.md`,
`doc-writer-ops-2026-12-02-15-50-18.fire2.md`,
`doc-writer-ops-2026-12-02-15-50-18.fire3.md`,
`doc-writer-ops-2026-12-02-15-50-18.fire4.md`,
`doc-writer-ops-2026-12-05-22-11-14.fire2.md`,
`doc-writer-ops-2026-12-05-22-11-14.fire4.md`,
`ops-evidence-20261114-052253.md`, `.gitattributes`, `.gitignore`,
`.gitleaks.toml`, `.golangci.yml`. Nothing else belongs at the root.

(`fleet.toml` is NOT listed on purpose: it is live host config, not repo truth —
the scheduler host keeps the real file at `~/.hermes/fleet.toml`, so the repo
ships `fleet.example.toml` and ignores `fleet.toml`. `integration_test.go`
carries build tag `integration`; it is driven by the `integration` job in
`.github/workflows/ci.yaml`.)

### Repository hygiene — intentional exceptions (CLN-1)

Verified 2026-09-26. Two generated files had been committed by accident and were
removed in the same pass; everything else below is deliberate and must not be
"cleaned up" again:

- **`coverage.html` — REMOVED.** 160 KB generated HTML report, committed by
  accident in `b736d12b` and referenced by nothing (README/CI/Makefile/tests/
  scripts/docs all checked). Regenerate with
  `go test -coverprofile=coverage.out ./... && go tool cover -html=coverage.out`.
  Now ignored by a root-anchored `/coverage.html` rule.
- **root `scheduler.db` — REMOVED.** 0 bytes, committed by accident in
  `9cb721e9`. The live database is `~/.hermes/coding-hermes/scheduler.db` (the
  `--db` default); no script or test reads a repo-root `scheduler.db`. Now
  ignored by a root-anchored `/scheduler.db` rule.
- **`.coding-hermes/_worker_FEAT-API_prompt.txt` and
  `_worker_FEAT-DASHBOARD_prompt.txt` — REMOVED.** One-shot worker dispatch
  briefs for the long-finished FEAT-API / FEAT-DASHBOARD rows, swept into a
  tick commit by a broad `git add` (`bf482a5a`); both carried stale
  `file.go:line` references and nothing referenced them (board, docs, scripts,
  tests all checked). Recover with `git show bf482a5a:<path>` if ever needed.
- **`fleet.toml` (tracked)** is a curated *static mirror* of operator cooldown
  pins, NOT the live fleet config — the live file is `~/.hermes/fleet.toml`,
  written by `~/.hermes/scripts/fleet-sync.py` (the DB→file mirror;
  `fleet-cooldown-policy.py --apply` is retired as a writer). The two are
  different on purpose; never copy the live file into the repo (see the file's
  own header).
- **The outer directory `/home/kara/coding-hermes-scheduler/` is not the repo**
  (see "Local layout note"): it holds only the `.coding-hermes/tasks.md` pointer
  file. Stale siblings found there on 2026-09-26 (an old README copy, a stale
  `.gitignore`, a 0-byte `scheduler.db` and a duplicate `internal/database` tree
  from a mis-rooted command) were archived, not silently deleted.
- **`bin/`** — local build output (`make build`), gitignored; the live unit runs
  `<checkout>/bin/schedulerd`. Deploy swaps also leave `schedulerd.new` /
  `schedulerd.bak-<stamp>` here; they are reclaimable once a swap completes.
- **`/schedulerd` (root-anchored ignore rule)** — legacy root-level build-output
  path. `make build` writes `bin/schedulerd`, so a `schedulerd` file at the repo
  root is always stray binary, never an artifact.
- **`.vfs/`** — Hilo/VFS parse cache. **`dagger.db*`** — the DAGger runtime
  writes its SQLite store into whatever working directory an agent session runs
  in; gitignored, never a repo artifact. **`.pytest_cache/`, `__pycache__/`** —
  test caches (gitignored).
- **`.coding-hermes/board/`** — `tasks.jsonl` + `events.jsonl` (+ `fixtures.jsonl`,
  `schema.sql`) are TRACKED and are the source of truth; `board.db`, `*.parquet`,
  `*.duckdb` are legacy/generated and gitignored; a `tasks.jsonl.bak` can appear
  when an operator or lane takes a board backup during recovery — it is
  gitignored, local-only, and must not be committed.
- **`.coding-hermes/waves/`** — per-wave worker manifests (one JSON per
  concurrent wave). Local-only by design: 26 files / 124 KB on the fleet host and
  none tracked (the `.coding-hermes/*` ignore rule covers them). The durable
  record of a wave is its board rows plus the audit event, not the manifest —
  do not "tidy" these away while a wave is in flight.
- **`.gitreins/`** — `config.yaml` and `tasks.yaml` are tracked; `history/`,
  `logs/`, `usage.jsonl` and `*.lock` are host-local by design (verdict artifacts
  and locks are machine state).
- **`.github/workflows/` has TWO CI entry points** — `ci.yml` (build, cycle
  guard, board gate, lint, race, org multi-arch) and `ci.yaml` (lint, test
  matrix, simulation smoke, integration tests, build artifacts, all-clear). Both
  are live; the integration-tagged root test and the simulation smoke exist ONLY
  in `ci.yaml`. Merging them is filed as a finding, not done blind.

**Layout drift, reconciled (README-7, 2026-10-08):** `deploy/coding-hermes-scheduler.service`
previously pointed `ExecStart` at `%h/coding-hermes-scheduler/bin/schedulerd`, a path that does
not exist (the repo is the doubly-nested checkout) while the live daemon is the *user* unit
`~/.config/systemd/user/coding-hermes-scheduler.service`. The tracked unit is now byte-identical
to that live user unit (ExecStart
`/home/kara/coding-hermes-scheduler/coding-herms-scheduler/bin/schedulerd -db /home/kara/.hermes/coding-hermes/scheduler.db -config /home/kara/.hermes/fleet.toml`, plus `ExecStartPre` rebuild, drop-in-armed env, and the operator note that drop-ins/EnvironmentFile paths are host-specific). NOTE: the live unit carries `%h`-anchored host paths; a fresh-clone deploy on a different box must still review the ExecStart path before enabling — `make deploy-install` installs it verbatim.

## Fleet & Skills

See [docs/fleet.md](docs/fleet.md) for a fleet status snapshot regenerated from the live API (`python3 docs/regenerate_fleet.py`). Its timestamp is at docs/fleet.md:3; `scripts/check-invariants.sh` gates it to 14 days by default (set `FLEET_DOC_MAX_AGE_DAYS=off` to skip). The live dashboard is the source for current state.

Skills are maintained in `~/.hermes/skills/coding-hermes-*/` and loaded by the scheduler per-project.

When the fleet behaves oddly — drain 503s counted as lane failures, nothing spawning under a
healthy status, a stale `queued` row, a board that never drains, a restart that loaded an old
binary — see [docs/troubleshooting-scheduling-errors.md](docs/troubleshooting-scheduling-errors.md):
one entry per symptom, each with the exact command that confirms it and the real output it must
produce. For the drain-restart procedure itself, see [docs/runbook-drain-restart.md](docs/runbook-drain-restart.md).
For copy-only deferral audit cleanup, see [docs/retention-deferrals.md](docs/retention-deferrals.md).

For **what controls how often a lane runs** — the three concurrency dials and where each physically
lives, the two admission modes and the board-ownership precondition, the 6h cooldown floor and the
anti-snap rule, which store owns what, and the two gates that verify the result — see
[docs/fleet-config-model.md](docs/fleet-config-model.md): every claim on that page is paired with
the command that proves it.

Board rows and close-out events carry `ch:trace` markers (`row=`, `spec=`, `test=`, `evidence=`,
`witness=`, …) that bind every claim to the evidence that proves it; the marker grammar, evidence
tiers (T0–T3), witness rules, and close-out block format are defined in
[docs/traceability-doctrine.md](docs/traceability-doctrine.md).

---

## REST API

Full REST API at `http://127.0.0.1:9090/api/v1/`.

**API wire format:** responses are snake_case per [specs/S06-rest-api.md](specs/S06-rest-api.md)
(e.g. `active_projects`, `repo_url`, `cooldown_s`, `created_at`). Request
bodies accept snake_case AND the legacy PascalCase Go field names
(`Name`, `RepoURL`, `CooldownS`, `Enabled`, …) so pre-conformance fleet
automation keeps working. On create, omitted `weight`/`priority`/
`cooldown_s`/`decay_rate` default to `10`/`5`/`900`/`1.0`
(`fleet.toml`-seeded projects instead default `cooldown_s` to `7200` —
SCHED-GAP-195); new projects are
created disabled — resume them explicitly.

**Per-project budgets (SCHED-GAP-066):** `fleet.toml` entries may set
`daily_budget_usd` (UTC-day cap), `weekly_budget_usd` (UTC-week cap, resets
Monday 00:00 UTC), and `final_budget_usd` (one-time lifetime cap, never
resets). All three are opt-in — omitted or `0` means unlimited. Spend is
summed from `ticks.cost_usd`. When any configured cap is reached the project
is excluded from selection (zero new spawns, `blocked_reason="budget"` in
`GET /api/v1/projects`) — running ticks are NEVER killed mid-run. Keys pin on
restart when present in fleet.toml (explicit `0` clears); keyless entries
leave API-assigned caps untouched.

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/api/v1/health` | GET | Daemon health, uptime, active ticks |
| `/api/v1/live` | GET | DB-free liveness probe (SCHED-GAP-204-A) — process-memory only, no SQLite, the ops watchdog's cheap pre-probe |
| `/api/v1/status` | GET | Full fleet status (projects, budget, namespaces) |
| `/api/v1/config` | GET | Resolved daemon configuration snapshot (gateway key masked) |
| `/api/v1/projects` | GET/POST | List all or register a new project (GET response carries SCHED-GAP-066 budget telemetry: `spent_daily_usd`/`spent_weekly_usd`/`spent_total_usd`, `remaining_*`, `budget_blocked`, `blocked_reason`) |
| `/api/v1/projects/{name}` | GET/PUT/DELETE | Read, update, soft-delete (`?confirm=true`) or purge (`?confirm=true&purge=true`) a project |
| `/api/v1/projects/{name}/pause` | POST | Disable one project (stops it being scheduled) |
| `/api/v1/projects/{name}/resume` | POST | Re-enable a paused project |
| `/api/v1/projects/{name}/spawn` | POST | Manually trigger a tick for one project |
| `/api/v1/ticks` | GET | Tick history with filtering |
| `/api/v1/ticks/{id}` | GET | Single tick detail |
| `/api/v1/events` | GET/STREAM | Event log (SSE streaming supported) |
| `/api/v1/evaluate` | POST | Trigger immediate evaluation cycle |
| `/api/v1/pause` | POST | Pause scheduling |
| `/api/v1/resume` | POST | Resume scheduling |
| `/api/v1/namespaces` | GET/POST | List or create namespaces |
| `/api/v1/namespaces/{id}` | GET/PUT | Read or update a namespace |
| `/api/v1/namespaces/{id}/projects` | GET | List projects assigned to a namespace |
| `/api/v1/namespaces/{id}/move` | POST | Assign a project to a namespace |
| `/api/v1/queue` | GET | All enabled projects by urgency (filter `cooldown_s == 0` for the dispatchable subset) |

**DELETE `/api/v1/projects/{name}` semantics (DOGFOOD-009):** `DELETE` is a
soft delete — it requires `?confirm=true` (else `400`) and refuses enabled
projects with `409` (pause first). On success it returns `200
{"status":"deleted","project":name}`: the row is RETAINED (still listed by
`GET /api/v1/projects` and `GET /projects/{name}`), stamped `enabled=false`,
`disabled_by='api-delete'`, `disabled_reason='soft-deleted via DELETE
?confirm=true'`, `disabled_at=<now>`. Soft-deleted rows keep their historical
ticks referentially valid and remain visible in listings. To permanently
remove the row instead, add `?purge=true` (i.e.
`DELETE /api/v1/projects/{name}?confirm=true&purge=true`) — purge has its own
confirm requirement (`?purge=true` alone is refused with `400`), still refuses
enabled projects with `409`, and on success returns `200
{"status":"purged","project":name}` with the row permanently removed from the
projects table. Historical ticks are retained (they reference projects by
name string) but no longer contribute to `/api/v1/status`
`projects_failure_rates`, which only includes existing projects.

## MCP Server

MCP JSON-RPC at `http://127.0.0.1:9090/mcp`. AI agents can control the scheduler via the 81 tools listed in [MCP Tools](#mcp-tools) — the 19 `fleet_*` tools (the read/control set plus the write tools for weight, priority, cooldown, decay, model/provider, budgets, prompt and enable/disable, plus `fleet_lane_tree` SCHED-GAP-1587) plus the groups/templates/deploy surface, `events_list`, the `gateway_errors` availability counts (SCHED-GAP-1654), the `namespaces_*` pool controls, the project lifecycle tools (`project_delete/spawn/bump/unbump`), the `tick_get`/`config_get`/`queue_get`/`metrics_get`/`features_get`/`features_prune_candidates`/`cooldown_residue` introspection reads, the `agents_*` execution-target registry (SCHED-GAP-1665), the `lane_*` lane-relationship map tools (SCHED-GAP-1700), and the S13 lane-hook tools (`hooks_list`/`hooks_plan` reads, `hooks_reload`/`hooks_upsert`/`hooks_delete` writes), the wake-table tools (`wakes_list`/`wakes_get`/`wakes_create`/`wakes_cancel`/`wakes_fire` — SCHED-GAP-17002), and the REMOTE-010 federation query tools (`fed_query` + one `fed_<op>` tool per read-catalogue op — `docs/federation-query-spec.md` §3):

```json
// Example: List all projects via MCP
{"jsonrpc":"2.0","method":"tools/call","params":{"name":"fleet_projects","arguments":{}}}
```

### Authentication

All mutating MCP tools (the `fleet_*` write tools, `project_*`, `groups_*`, `deploy_*`) require the operator credential — the same one used for REST mutations (see [docs/api.md §0 Authentication](docs/api.md#0-authentication-sched-gap-1602)). The read-only tools (`fleet_projects`, `namespaces_list`, `tick_get`, `config_get`, `queue_get`, `metrics_get`, `features_*`, `cooldown_residue`, `events_list`, `gateway_errors`, `fed_peer_status`, `fed_fleet_status`, `fed_projects_list`, `fed_queue_get`, `fed_ticks_list`, `fed_events_list`) are accessible without authentication.

Configure the operator credential via one of:

- Environment variable: `SCHEDULER_OPERATOR_TOKEN=<token>`
- Config file `[api]` section: `operator_token = "<token>"` in the scheduler config (e.g. `fleet.toml`)

### Federation tools — deny-all by default

The 7 `fed_<op>` tools (`fed_peer_status`, `fed_fleet_status`, `fed_projects_list`, `fed_queue_get`, `fed_ticks_list`, `fed_events_list`, `fed_query`) are gated by a **deny-all** read policy — they answer `op_not_allowed` until you explicitly allow the operations you need. (The `peers_*` tools are not read-policy ops: `peers_list` / `peers_events` are the local peer registry and event slice — operator-gated on REST, open on MCP like the other introspection reads — and `peers_register` / `peers_heartbeat` are mutations that require the operator credential.)

Configure allowed operations in the `[federation]` section of your scheduler config (`fleet.toml` or the file passed via `--config`). The schema is a **per-caller table**, not a scalar list: the key is the caller identity that appears in the federation audit rows (`"*"` is the fleet-wide default every caller inherits), and `ops` lists the `docs/federation-query-spec.md` §2.3 **op ids** — not tool names:

```toml
[federation]
# Fleet-wide default: every caller that has no table of its own inherits these ops.
# `fleet.aggregate` is the EXTRA op `scheduler-query --all <op>` posts (the daemon
# fans out and merges, so no single peer serves it) — it is deliberately absent from
# the §2.3 catalogue and must be granted explicitly or `--all` answers op_not_allowed.
[federation.allow."*"]
ops = ["peer.status", "fleet.status", "projects.list", "queue.get", "ticks.list", "events.list", "fleet.aggregate"]

# A caller's own table OVERRIDES "*" in both directions — it grants only what it
# lists, so name the identities your transports actually present (see below).
[federation.allow."operator:token"]
ops = ["fleet.status", "queue.get", "fleet.aggregate"]
```

Granting the six catalogue ops alone enables single-peer reads (`scheduler-query <peer> <op>`)
but NOT the authoritative aggregate: `scheduler-query --all <op>` posts `op="fleet.aggregate"`
to `POST /api/v1/federation/query`, and an allow list without that op id is refused with
`op_not_allowed`. Add `fleet.aggregate` to the caller's `ops` to enable `--all`.

There is **no scalar list form** (`allow = […]` with no caller key is not a wire-schema field — `"*"` is a caller key, never an op wildcard, and a bare list is therefore ignored), and `fed_fleet_status` is a *tool* name, not a table key — keying a table to it produces a grant for a caller named `fed_fleet_status` that no transport ever presents (a silent deny-all in practice). The identities a live caller presents are:

| Caller identity | Presented by |
|---|---|
| `operator:token` | HTTP `POST /api/v1/federation/query`, authenticated with the operator token (`X-Operator-Token` / `Authorization: Bearer`) |
| `operator:basic` | the same route, authenticated with `Authorization: Basic` (`[api] operator_user` / `operator_password`) |
| `bus:transport` | crier bus queries on the `fed.query.<peer>` topic (`CRIER_AUTH_TOKEN` is the transport credential) |
| `mcp:auth-token`, `mcp:auth-basic`, `mcp:auth-off` | MCP `fed_query` / `fed_<op>` tools, suffixed with the daemon's resolved operator-auth mode |

Check the arming result on the boot line: `FEDERATION: read policy armed (N caller grant(s))` — one per `[federation.allow.<key>]` table you declared (`0` means the recipe granted nobody).

The environment variables that feed the federation subsystem are:

- `SCHEDULER_OPERATOR_TOKEN` — operator credential for auth (see above)
- `CRIER_AUTH_TOKEN` — bus/relay authentication token for the federation bus (set in the daemon unit's `EnvironmentFile`, e.g. `~/.hermes/secrets/scheduler-crier.env`)

Without any `[federation.allow.<caller>]` table, all federation tools are denied and will return an `op_not_allowed` error.

## Dashboard

Live HTML dashboard at `http://127.0.0.1:9090/` — htmx-powered live updates driven by a single user-configurable auto-refresh (default 10s; selectable 5s/10s/30s/60s/5m/off in the refresh bar, remembered in `localStorage` under `ch.autorefresh_ms`). One cadence serves every page, including the queue and tick history views.

![Dashboard](assets/dashboard.png)

Shows: project fleet overview (enabled/disabled, weight, priority, last tick), recent tick history, namespace allocation with utilization bars, active tick counts, budget gauge.
