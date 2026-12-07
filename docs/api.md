# Coding Hermes Scheduler — REST API Reference

Live-verified 2026-08-18 against `schedulerd` on `127.0.0.1:9090` (GAP-056). Field
names below were confirmed against real daemon responses via `curl`; the machine-
readable OpenAPI 3.0 spec is served by the daemon itself at
`GET /api/v1/openapi.json`. Design rationale lives in `specs/S06-rest-api.md`;
operational examples in `docs/integration.md`.

## 0. Authentication (SCHED-GAP-1602)

Every MUTATING operation in this API — all POST/PUT/DELETE routes below, plus
mutating MCP `tools/call` methods on `POST /mcp` (same gate, same decision
ladder) — requires the operator credential. READ operations (GET) are
deliberately unauthenticated (see "Read-open vs write-gated" below). The
machine-readable form of this section is the `security` marking per operation
and the `components.securitySchemes` entries `operatorToken` (bearer) /
`operatorBasic` (http basic) in `GET /api/v1/openapi.json`.

**Credential sources** (precedence top-down; never a CLI flag — GAP-038,
credentials in argv leak via `ps`):

| Source | Key | Notes |
|--------|-----|-------|
| Environment | `SCHEDULER_OPERATOR_TOKEN` | Highest precedence; whitespace-trimmed at boot |
| TOML (`schedulerd.toml`) | `[api] operator_token` | Used only when the env var is unset |
| TOML (`schedulerd.toml`) | `[api] operator_user` + `[api] operator_password` | Basic mode (the browser path); used only when no token is configured; both must be set together — exactly one of the pair is a load error. A blank/whitespace `operator_token` is rejected at load (set a real token or remove the key) |

**Header forms accepted on mutating requests.** In token mode (identity
`operator:token`), any of:

```sh
-H 'Authorization: Bearer <token>'                # preferred
-H 'Authorization: Basic <base64(ignored:token)>' # user part ignored; token is the password
-H 'X-Operator-Token: <token>'                    # raw header alternative
```

In basic mode (identity `operator:basic`) use the basic form with the
configured pair: `-u '<operator_user>:<operator_password>'`. Credential
comparisons are constant-time. Successful calls are recorded with the caller
identity (`operator:token` / `operator:basic`).

**Read-open vs write-gated.** GET routes (health, live, status, config,
projects, namespaces, ticks, events, queue, metrics, openapi.json) are
deliberately open — cron probes, the ops watchdog and Observatory-style
pullers consume them unauthenticated. The daemon binds loopback by default
(`--listen 127.0.0.1:9090`); fleet deployments reach it over the tailnet, so
read-open is a deliberate deployment-boundary decision, not an oversight.
Every mutating decision — allowed or refused — writes an `api.auth` audit row
visible via `GET /api/v1/events`.

**Fail-closed: 503 when no credential is configured.** With no credential
configured anywhere (env var and TOML key both absent), the daemon boots in
`authOff` mode and answers **503 Service Unavailable** on EVERY mutating
route — before any handler code runs, even when the caller presents a
credential:

```json
{"error":"mutations disabled: no operator credential configured (set SCHEDULER_OPERATOR_TOKEN / [api] operator_token)"}
```

This is structural, not a bug: a daemon that has no way to authenticate
operators must not execute unauthenticated mutations. Boot announces it:
`Auth: FAIL-CLOSED — no operator credential configured`. Configure one of the
sources above to move to token/basic mode.

All gate outcomes:

| Case | Status | Body |
|------|--------|------|
| No credential configured (`authOff`, fail-closed) | 503 | `{"error":"mutations disabled: no operator credential configured (set SCHEDULER_OPERATOR_TOKEN / [api] operator_token)"}` + `X-Operator-Auth: required` |
| Credential configured, none presented | 401 | `{"error":"operator credential required for mutations"}` + `X-Operator-Auth: required` (+ `WWW-Authenticate: Basic realm="scheduler operator"` in basic mode only — token mode stays quiet, see below) |
| Credential configured, wrong value presented | 401 | `{"error":"invalid operator credential"}` + `X-Operator-Auth: required` |

Every refusal — 401 or 503 — carries `X-Operator-Auth: required`. The
`WWW-Authenticate: Basic realm="scheduler operator"` challenge header is sent
ONLY in basic auth mode (it drives the browser's native prompt); in token mode
refusals carry no `WWW-Authenticate` at all, because a browser prompt for a
header token is a dead end (`internal/api/auth.go` `writeAuthRefused` +
`authChallenge`).

### MCP credential presentation (SCHED-GAP-1619)

Mutating MCP `tools/call` methods on `POST /mcp` sit behind the SAME operator
credential and decision ladder as REST mutations above: `main.go` arms the MCP
server with the resolved `api.ResolveAuthConfig` value, so one credential
serves both surfaces and one rotation covers both. On the wire the accepted
forms are identical to REST — `Authorization: Bearer <token>`,
`Authorization: Basic <base64(...)>)`, or `X-Operator-Token: <token>` in token
mode, `-u '<operator_user>:<operator_password>'` in basic mode (identity
`operator:basic`).

Refusals come back as JSON-RPC errors with HTTP status 200 — the envelope is
`{code, message}` only (no `data` field), so match the message, not the status:

| Gate arm (same ladder as REST) | Code | Message |
|--------------------------------|------|---------|
| No credential configured (fail-closed, authOff) | -32001 | `mutations disabled: no operator credential configured (set SCHEDULER_OPERATOR_TOKEN / [api] operator_token)` |
| Credential configured, none presented | -32001 | `operator credential required for mutations` |
| Wrong value presented | -32001 | `invalid operator credential` |

A `tools/call` naming a tool absent from the registry is classified before
the gate (SCHED-GAP-1749) and answers a plain application error — it is not a
gate arm and needs no credential:

| Case | Code | Message |
|------|------|---------|
| Unknown tool name (`ErrUnknownTool`, checked before the gate) | -32000 | `unknown tool: <name>` |

Allowed calls write an `mcp.auth` audit row (identity `operator:token` /
`operator:basic`, method/path `MCP tools/call` / `/mcp`) — same sentence shape
as `api.auth`, so one grep pattern covers both surfaces via
`GET /api/v1/events`.

## 1. Overview

The scheduler daemon exposes a JSON REST API under `/api/v1` for managing the
fleet: projects, namespaces, ticks, the event log, the scheduling queue, and
fleet-wide control (pause/resume/evaluate). It listens on loopback only by
default (`--listen 127.0.0.1:9090`).

| Thing | Value |
|-------|-------|
| Base URL | `http://127.0.0.1:9090` |
| API root | `/api/v1` |
| OpenAPI spec | `GET /api/v1/openapi.json` |
| Content type | `application/json` (request and response) |
| HTML dashboard | `/`, `/dashboard/partial`, `/projects/{name}`, `/queue`, `/ticks?page=N`, `/namespaces/{id}`, `/health` (not part of the JSON API) |
| MCP (JSON-RPC) | `POST /mcp` (not part of the REST API) |

Route index (every `/api/v1/*` path the daemon serves — **60 paths, exactly one
row each**. The 60 are the 36 exact-file path registrations in
`internal/api/server.go` plus the 24 deeper paths served under its 9
trailing-slash subtree registrations; the set is byte-identical to the 60
paths of `GET /api/v1/openapi.json`, and the same 60 rows are indexed in
[docs/reference/endpoints.md](reference/endpoints.md). The JSONL deploy
templates/groups family is documented in
[§1a Deploy templates](#1a-deploy-templates-jsonl-deploy-routes); the
SCHED-GAP-17002 wake-table family in
[docs/wake-tables.md](wake-tables.md)):

| Method | Path | Section |
|--------|------|---------|
| GET | `/api/v1/health` | [§4](#4-health-status-config) |
| GET | `/api/v1/live` | [§4](#4-health-status-config) |
| GET | `/api/v1/status` | [§4](#4-health-status-config) |
| GET | `/api/v1/config` | [§4](#4-health-status-config) |
| GET, POST | `/api/v1/projects` | [§5](#5-projects) |
| GET | `/api/v1/lanes/tree` | [§5](#5-projects) |
| GET | `/api/v1/lanes` (deprecated) | [§5](#5-projects) |
| GET, PUT, DELETE | `/api/v1/projects/{name}` | [§5](#5-projects) |
| POST | `/api/v1/projects/{name}/pause` | [§5](#5-projects) |
| POST | `/api/v1/projects/{name}/resume` | [§5](#5-projects) |
| POST | `/api/v1/projects/{name}/spawn` | [§5](#5-projects) |
| POST | `/api/v1/projects/{name}/bump` | [§5](#5-projects) |
| POST | `/api/v1/projects/{name}/unbump` | [§5](#5-projects) |
| GET, POST | `/api/v1/namespaces` | [§6](#6-namespaces) |
| GET, PUT, DELETE | `/api/v1/namespaces/{id}` | [§6](#6-namespaces) |
| GET | `/api/v1/namespaces/{id}/projects` | [§6](#6-namespaces) |
| POST | `/api/v1/namespaces/{id}/move` | [§6](#6-namespaces) |
| GET | `/api/v1/ticks` | [§7](#7-ticks) |
| GET | `/api/v1/ticks/{id}` | [§7](#7-ticks) |
| GET | `/api/v1/events` | [§8](#8-events) |
| GET | `/api/v1/events/stream` | [§8](#8-events) |
| GET | `/api/v1/queue` | [§9](#9-queue) |
| GET | `/api/v1/metrics` | [§10](#10-fleet-metrics) |
| GET | `/api/v1/cadence` | [§10](#10-fleet-metrics) |
| GET | `/api/v1/features` | [§11](#11-feature-usage-sched-gap-131) |
| GET | `/api/v1/features/prune-candidates` | [§11](#11-feature-usage-sched-gap-131) |
| GET | `/api/v1/cooldown/residue` | [§11](#11-feature-usage-sched-gap-131) |
| POST | `/api/v1/evaluate` | [§12](#12-fleet-wide-control) |
| POST | `/api/v1/pause` | [§12](#12-fleet-wide-control) |
| POST | `/api/v1/resume` | [§12](#12-fleet-wide-control) |
| GET | `/api/v1/openapi.json` | [§13](#13-openapi-spec) |
| GET, POST | `/api/v1/peers` | [§14](#14-federation-peer-registry-remote-003) |
| POST | `/api/v1/peers/{id}/heartbeat` | [§14](#14-federation-peer-registry-remote-003) |
| GET | `/api/v1/peers/events` | [§14](#14-federation-peer-registry-remote-003) |
| GET | `/api/v1/peers/{id}/events` | [§14](#14-federation-peer-registry-remote-003) |
| POST | `/api/v1/federation/query` | [§15](#15-federation-query-remote-008) |
| GET | `/api/v1/federation/catalogue` | [§15](#15-federation-query-remote-008) |
| GET | `/api/v1/observatory` | [§16](#16-observatory-sched-gap-1592) |
| GET | `/api/v1/observatory/stream` | [§16](#16-observatory-sched-gap-1592) |
| GET | `/api/v1/gateway-errors` | [§17](#17-gateway-availability-losses-sched-gap-1654) |
| GET | `/api/v1/hooks` | [§20](#20-lane-hooks-s13) |
| GET | `/api/v1/hooks/plan` | [§20](#20-lane-hooks-s13) |
| POST | `/api/v1/hooks/reload` | [§20](#20-lane-hooks-s13) |
| PUT, DELETE | `/api/v1/hooks/{id}` | [§20](#20-lane-hooks-s13) |
| GET, POST, DELETE | `/api/v1/links` | [§18](#18-lane-relationship-map-sched-gap-1700) |
| GET | `/api/v1/links/parents` | [§18](#18-lane-relationship-map-sched-gap-1700) |
| GET | `/api/v1/links/children` | [§18](#18-lane-relationship-map-sched-gap-1700) |
| GET | `/api/v1/links/ancestors` | [§18](#18-lane-relationship-map-sched-gap-1700) |
| GET | `/api/v1/links/descendants` | [§18](#18-lane-relationship-map-sched-gap-1700) |
| GET | `/api/v1/links/ancestor` | [§18](#18-lane-relationship-map-sched-gap-1700) |
| GET, POST | `/api/v1/agents` | [§19](#19-agent-registry--targeted-tick-dispatch-sched-gap-1665) |
| DELETE | `/api/v1/agents/{name}` | [§19](#19-agent-registry--targeted-tick-dispatch-sched-gap-1665) |
| GET, POST | `/api/v1/wakes` | [Wake tables (SCHED-GAP-17002)](wake-tables.md) |
| GET, DELETE | `/api/v1/wakes/{id}` | [Wake tables (SCHED-GAP-17002)](wake-tables.md) |
| POST | `/api/v1/wakes/{id}/fire` | [Wake tables (SCHED-GAP-17002)](wake-tables.md) |
| GET, POST | `/api/v1/templates` | [§1a](#1a-deploy-templates-jsonl-deploy-routes) |
| GET, PUT, DELETE | `/api/v1/templates/{name}` | [§1a](#1a-deploy-templates-jsonl-deploy-routes) |
| GET, POST | `/api/v1/groups` | [§1a](#1a-deploy-templates-jsonl-deploy-routes) |
| GET, PUT, DELETE | `/api/v1/groups/{name}` | [§1a](#1a-deploy-templates-jsonl-deploy-routes) |
| POST | `/api/v1/groups/{name}/deploy` | [§1a](#1a-deploy-templates-jsonl-deploy-routes) |

## 1a. Deploy templates (JSONL deploy routes)

These JSONL-backed routes (templates.jsonl / groups.jsonl) deploy a named list
of tasks to every project in a group — one pending board row per task per
member project, idempotent per template+date+project. Names must be non-empty
and whitespace-free. PUT does not rename: the name in the URL is the template
name; the `name` field in the body is ignored there.

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/v1/templates` | List templates |
| POST | `/api/v1/templates` | Create a template |
| GET | `/api/v1/templates/{name}` | Read one template |
| PUT | `/api/v1/templates/{name}` | Replace description/tasks (name immutable) |
| DELETE | `/api/v1/templates/{name}` | Delete a template |

Group routes (same JSONL store, same validation: a name is required and must
carry no whitespace):

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/v1/groups` | List groups (`{"groups": [...]}`, sorted by name) |
| POST | `/api/v1/groups` | Create a group (201; 409 when it already exists) |
| GET | `/api/v1/groups/{name}` | Read one group |
| PUT | `/api/v1/groups/{name}` | Partial-update `projects`/`description` (name immutable — comes from the path) |
| DELETE | `/api/v1/groups/{name}` | Delete a group (JSONL row removed) |
| POST | `/api/v1/groups/{name}/deploy` | Deploy a template to every member project |

**Group shape.** `{"name": "<required, no whitespace>", "projects":
["<scheduler project name>", ...], "description": "<optional>"}`. `projects`
defaults to `[]` when omitted. PUT applies only the keys supplied (pointer
semantics), so an absent key is left untouched rather than cleared.

**Destination preview (read-only).** An operator may set `destination_policy`
via group POST or PUT, for example `{"destination_policy":{"approved":true,
"destination":"telegram:-123:10","exceptions":{}}}`. Exceptions are keyed by
project name and have their own `approved` and `destination` fields. The policy
is stored in the groups JSONL file, which uses the store's usual 0644 mode;
restrict access to that file if destinations are sensitive. Group responses omit
the policy values.

POST to the existing group deploy endpoint with `{"destination_preview":
{"approvals":[{"project":"example","from":"","to":"telegram:-123:10"}]}}`
returns `{dry_run:true,destination_plan:[...]}` instead of deploying a template,
regardless of the `dry_run` field. The plan contains no destination values;
all groups are considered when checking conflicting memberships. Approvals are
request-local, not persisted, and `ready` is only a preview — see the apply verb
below. Write protection on the policy itself does not exist. Delivery DOES honour
an approved policy — see the enforcement section below.

**Approved destination migration: apply and rollback (SCHED-GAP-17084).** Two
further verbs on the same endpoint act on an ALREADY-APPROVED policy. Both
require the operator credential (the endpoint is a mutation), both are
all-or-nothing, and neither is ever a second writer: the project delivery target
goes through the same writer `PUT /api/v1/projects/{name}` uses
(`database.UpdateProject`), and the change ledger is written into the same
groups JSONL file by the deploy-block store.

```
POST /api/v1/groups/{name}/deploy  {"destination_apply":{"approvals":[
  {"project":"example","from":"<current target>","to":"<approved target>"}]}}
→ 200 {"dry_run":false,"applied":1,"already_applied":0,
       "plan_digest":"sha256:…","moves":[{"project":"example",
       "prior_ref":"<sha256:8>","next_ref":"<sha256:8>"}],"change":{…}}

POST /api/v1/groups/{name}/deploy  {"destination_rollback":{"plan_digest":"sha256:…"}}
→ 200 {"dry_run":false,"rolled_back":1,"plan_digest":"sha256:…","moves":[…],"change":{…}}
```

Every `moves[]` entry always carries both `prior_ref` and `next_ref`; `prior_ref`
is the empty string (`""`) when the lane had no current target (an unset lane),
never omitted. Both are `<sha256:8>` fingerprints — never a raw destination.

Rules, all enforced at apply time against the CURRENT store (a plan the operator
saw earlier cannot be applied to a store that moved since):

| situation | result |
| --- | --- |
| every approval's `from`/`to` still matches the plan | applied; every lane written |
| an approval no longer matches (`stale_approval`), names a non-member, or duplicates another | **409**, `code: "not_ready"`, `refused:[{project,status}]`; nothing written |
| the group has no APPROVED policy | **409**, `code: "not_ready"`; nothing written |
| applying the same approvals again (lanes already on the target) | **200**, `applied:0`, `already_applied:N`, **no write at all** (groups JSONL stays byte-identical); `plan_digest` is the captured migration's digest, so `destination_rollback` accepts it |
| a project write fails mid-batch | the already-written lanes are restored, then 500; no ledger record |
| rollback with no apply captured (never applied, or the newest change is already a rollback) | **409**, `code: "nothing_captured"`; nothing written |
| rollback whose `plan_digest` names a different migration | **409**, `code: "digest_mismatch"`; nothing written |
| a lane's target changed after the apply | **409**, `code: "state_diverged"` with the affected lanes; nothing written — rollback never clobbers a newer decision |

Each apply and each rollback appends a ledger record inside the group row
(`destination_history`, newest 20 kept) holding who (`actor`, the authenticated
identity), when (RFC3339 UTC), the plan digest, and the moved `project` +
`prior`/`next` pair. That pair IS the rollback capture; every response, log line
(`DEST-APPLY` / `DEST-ROLLBACK`) and event-log entry renders only
`<sha256:8>` references. Group read/create/update responses omit both the policy
and the ledger, and a create body cannot inject a ledger record.

Rollback reverses the migration, not the approval: the policy still names the
migrated target, so a rolled-back lane reads as `drift` (refused) until the
operator re-approves or applies a fresh plan.

`groups.jsonl` has **no sync path** — the file is the source of truth for the
node that owns it. Two nodes started with different `--groups-file` values (or
different copies) enforce different mappings, so both `schedulerd` (a
`DEST-STORE` boot line) and `cmd/destaudit` print a sanitized
`policy_fingerprint` (`sha256:<16>` over the approved mapping set): equal
fingerprints mean equal enforcement, and a mismatch is visible instead of
silent.

**Destination enforcement (SCHED-GAP-17084).** An APPROVED `destination_policy`
is authoritative for delivery. `schedulerd` reads the same groups JSONL file at
startup and, on every tick report and timeout alert, resolves the project's
owning group:

| state | delivery |
| --- | --- |
| project target equals the approved destination (or its approved exception) | delivered |
| project target is empty | delivered to the group's approved destination (lane inheritance) |
| project target differs from the approved destination | REFUSED — one `DEST-DRIFT` log line per project per UTC day |
| project belongs to more than one group and an approved policy exists | REFUSED — `DEST-CONFLICT` (ownership is ambiguous) |
| the project's exception exists but is not approved | REFUSED — `DEST-UNAPPROVED` |
| the approved destination is not `telegram:<chat>:<thread>` | REFUSED — `DEST-INVALID` |
| no approved policy owns the project (or none is set at all) | delivered to the configured target, unchanged |
| the groups file cannot be read | delivered unchanged, with a `DEST-UNAVAILABLE` log line |

Refusals never quote a destination. A PUT that replaces, withdraws or redefines
an existing approval is still applied, and logs `DEST-OVERWRITE` naming which
part of the approval moved, because rewriting an approval re-routes every lane
the group owns.

`go run ./cmd/destaudit --db <scheduler.db> [--groups <groups.jsonl>]` prints the
same classification for the whole fleet, read-only (`mode=ro`), with every
destination reduced to a `T<n>/<sha256:8>` reference; it exits 1 when any lane
would be refused. It never prints a destination value, and it prints the store's
`policy_fingerprint` so two nodes' groups files can be compared directly.

**Deploy body.** `{"template": "<required template name>", "dry_run": false}`.
`dry_run: true` returns the plan without writing to any board. 400 for a body
without `template`, or for an empty group; 404 when the group or template is
unknown. The 200 body is `{group, template, dry_run, deployed_at, projects:
[{project, workdir, status, task_ids, reason}], summary: {projects, appended,
skipped, errors, task_rows}}`, where `status` is `appended` / `skipped` /
`error` (`would_append` / `would_skip` on a dry run) — a per-project error is
reported in the batch, never a batch abort. The full machine-readable schema
for both families stays at `GET /api/v1/openapi.json`.

**Task shape.** Each element of `tasks` is a TemplateTask — `{"title":
"required", "detail": "optional long-form spec written to the board row
reasoning.note", "labels": ["optional capability_tags"], "id_pattern":
"optional; defaults to {TEMPLATE}-{DATE}-{PROJECT}-{TASK}"}`. Placeholders
substituted at deploy time: `{TEMPLATE}` template name, `{DATE}` UTC
deploy date YYYYMMDD, `{PROJECT}` target project name, `{TASK}` 1-based task
ordinal (zero-padded 01..). A pattern without a `{TASK}` (or `{N}`) ordinal
gets `-{TASK}` appended automatically so multi-task templates cannot produce
colliding ids. `title` and `detail` also substitute `{TEMPLATE}`/`{DATE}`/
`{PROJECT}`. Unknown fields 400: a task cast as `{"id": "..."}` is rejected
with `400 invalid JSON: unknown field id` — tasks have no first-class id
field, the id comes from `id_pattern` (carter review finding, 2026-09-28).

```sh
curl -s -X POST http://127.0.0.1:9090/api/v1/templates \
  -H 'Authorization: Bearer ***' \
  -H 'Content-Type: application/json' \
  -d '{"name":"example-template","tasks":[{"title":"Example task","detail":"Optional spec","labels":["example"],"id_pattern":"EX-{DATE}-{TASK}"}]}'
```

## 2. Wire format

- **Responses are snake_case.** Every field is emitted with snake_case keys
  (`cooldown_s`, `repo_url`, `decay_rate`, `created_at`, …). This is enforced
  by the JSON struct tags in `internal/database/models.go` (SCHED-GAP-011).
- **Requests accept two dialects.** Project request bodies (POST
  `/api/v1/projects`, PUT `/api/v1/projects/{name}`) accept canonical
  snake_case keys AND the legacy PascalCase Go field names (`Name`, `RepoURL`,
  `CooldownS`, `Enabled`, …) for pre-conformance automation — both decode,
  snake_case wins when a field is supplied twice. Namespace bodies are
  snake_case only.
- **Timestamps are RFC3339 strings** (`2026-08-18T06:52:15Z`); durations in
  `/api/v1/config` are Go duration strings (`"30s"`, `"2h0m0s"`).
- **Errors** are always `{"error": "<message>"}` with a non-2xx status code.

## 3. Common error codes

| Code | Meaning | Typical triggers |
|------|---------|------------------|
| 400 | Validation failure | Malformed JSON, missing required field, out-of-range value (weight 1..100, priority 1..10, `decay_rate <= 0`), DELETE without `confirm=true` |
| 404 | Resource not found | Unknown project/tick/namespace name, unknown sub-route (`{"error":"project not found"}`, `{"error":"tick not found"}`, `{"error":"namespace not found"}`) |
| 405 | Wrong HTTP method | e.g. `DELETE /api/v1/ticks/foo` → `{"error":"GET only"}`; each route advertises its methods in the sections below |
| 409 | Conflict | Duplicate project/namespace name, workdir already registered by an enabled project, deleting an **enabled** project |
| 500 | Server/database error | SQLite failures; also pause/resume on a missing project (see §5) |
| 201 / 202 | Success with resource creation / accepted | POST create → 201; POST spawn → 202 |

Routes are case-sensitive: `GET /api/v1/projects/heading` 404s if the project
is stored as `HEADING`.

## 4. Health, status, config

### GET /api/v1/health

**Purpose:** Daemon liveness + DB connectivity + eval-loop freshness. The
canonical "is the scheduler alive" probe.

**Query params:** none. **Request body:** none.

**Response 200:**

```json
{"active_ticks":1,"clock":{"mode":"real","scale":1},"db":"connected","db_integrity":"ok","evaluation_age_seconds":185.1,
 "last_evaluation":"2026-08-18T06:52:15Z","spawns_exec":0,"spawns_http":3,
 "status":"ok","uptime":"18m35.148135137s"}
```

| Field | Type | Meaning |
|-------|------|---------|
| `status` | string | `"ok"` when the daemon is up; `"degraded"` when the boot integrity probe FAILED (the daemon still serves) |
| `clock` | object | The daemon's clock (SCHED-GAP-1632): `mode` is `"real"` (wall clock) or `"sim"` (virtual simulator, `--simulate`), `scale` the sim speed multiplier (1 on the real clock). Same `clock.Describe()` source the boot line prints (`TIME: clock sim (scale=…)`), so the API can never disagree with the boot log |
| `uptime` | string | Go duration since daemon start (`"18m35s"`) |
| `db` | string | `"connected"`, or `"error: <detail>"` when the SQLite ping fails |
| `db_integrity` | string | QA-CHS-195: boot-time `PRAGMA quick_check(64)` probe verdict — `ok` (walk passed), `failed` (damaged page/tree; `status` then reads `degraded`), or `unknown` (not probed at boot, or the database exceeds the probe's page budget). Served from the boot stamp in process memory — never re-queried on the hot path |
| `db_integrity_detail` | string | Verbatim probe detail: the failing page/tree, or the skip reason with the named page budget; empty on `ok` |
| `active_ticks` | int | Ticks currently in `running` status |
| `last_evaluation` | string | RFC3339 of the last evaluation cycle; `""` if never evaluated |
| `evaluation_age_seconds` | float | Seconds since last evaluation (0 when never evaluated — compare against this, not the empty `last_evaluation`) |
| `spawns_http` / `spawns_exec` | int | Cumulative tick spawns via gateway HTTP vs `exec.Command` fallback. Fleet norm is HTTP rising, exec 0 |
| `stall_census` | object | SCHED-GAP-1755: per-FAMILY stall census over the last 24h, keyed by namespace id — `{stalls_24h, terminal_ticks_24h, stall_rate_24h, turn_deadline, exempt_from_turn_deadline}`. `stalls_24h` counts terminal ticks whose `error` carries the `stalled: no progress` contract text; `terminal_ticks_24h` is the family's denominator (every tick with a `completed_at`); `turn_deadline` is the per-turn deadline VALUE armed for the family (`""` = inherits the global `--gateway-response-timeout` 30m, `0s` = EXEMPT, a duration = that family's own value). Shipped values: `duckbrain-sync` `0s` (v73 — long DuckBrain writes emit no gateway events), `qa` `2h` (v74 — long battery runs, with a backstop kept under the 3h tick wall). The row's post-deploy criterion is read directly off this block (duckbrain-sync <10%, qa <20%). Empty object on a fleet with no terminal ticks in the window |

**Errors:** 405 `{"error":"GET only"}` on non-GET.

```bash
curl -s http://127.0.0.1:9090/api/v1/health
```

### GET /api/v1/live

**Purpose:** DB-free liveness probe (SCHED-GAP-204-A). Process-memory only —
`status`, `version`, `build_sha`, `uptime`, `started` — and must never touch
the SQLite connection, the loop, or any DB-backed helper. The ops watchdog
probes it FIRST so a saturated fleet (single serialized SQLite connection,
busy_timeout=5000) does not false-fire a `Scheduler DOWN` CRITICAL just
because `/api/v1/health` is stuck in DB-connection contention. `/api/v1/health`
remains the rich DB-backed fallback for dashboards and post-mortem detail.

**Query params:** none. **Request body:** none.

**Response 200:**

```json
{"status":"ok","version":"v1.4.0-29-g5a5a47c2","build_sha":"5a5a47c2",
 "uptime":"3h42m11.5s","started":"2026-09-22T18:13:09Z"}
```

| Field | Type | Meaning |
|-------|------|---------|
| `status` | string | `"ok"` when the handler returns |
| `version` | string | Resolved daemon version (same identity as `/api/v1/health.version` / openapi.info.version / MCP `serverInfo.version`; ldflags tag → vcs buildinfo → `dev`) |
| `build_sha` | string | Short commit SHA the binary was built from (best-effort; empty on `dev` builds) |
| `uptime` | string | Go duration since daemon start |
| `started` | string | RFC3339 UTC of daemon start |

**Errors:** 405 `{"error":"GET only"}` on non-GET.

```bash
curl -s http://127.0.0.1:9090/api/v1/live
```

### GET /api/v1/status

**Purpose:** Fleet overview — budget, active projects/ticks, recent outcome
counts, per-project failure rates, usage-pool active/limit/available counters,
and gateway-health admission state.

**Query params:** none. **Request body:** none.

**Response 200** (key fields; `duckbrain` and `zero_select_*` are conditional):

```json
{"active_projects":44,"active_ticks":1,
 "auto_disable":{"enabled":true,"min_ticks":50,"threshold":0.9,"window":100},
 "budget_total":100,
 "duckbrain":{"base_url":"http://localhost:3000","consecutive_failures":0,
   "interval":"5m0s","last_error":"","last_ok_at":"...","reachable":true,
   "spooled_pending":0},
 "failure_window":100,
 "gateway_health_gate":{"armed":true,"deferrals_total":0,"healthy":true,
   "last_error":"","probed_at":"2026-09-19T07:58:12Z","ttl_s":30},
 "last_evaluation":"2026-08-18T06:52:15Z",
 "usage_pools":[{"pool_id":"host:build-01","pool_kind":"host","active":3,"limit":8,"available":5,"deferred":1}],
 "projects_failure_rates":{"9router":{"failed":1,"total":100,
   "failure_rate":0.01,"auto_disable_armed":false}, ...},
 "recent_outcomes":{"completed":401,"failed":6,"timeout":1},
 "zero_select_consecutive":0,"zero_select_eligible":0,"zero_select_last_at":""}
```

| Field | Type | Meaning |
|-------|------|---------|
| `budget_total` | int | Weight budget (default 100) |
| `active_projects` | int | Number of enabled projects |
| `active_ticks` | int | Running ticks right now |
| `recent_outcomes` | object | Counts of completed/failed/timeout ticks with a `completed_at` |
| `projects_failure_rates` | object | Map `project_name → {failed, total, failure_rate, auto_disable_armed}` over the last `failure_window` ticks per project; `failed` counts `failed`+`timeout`; only existing projects appear (purged projects never resurface) |
| `failure_window` | int | Window size used for the breakdown (default 100, `--failure-window`) |
| `last_evaluation` | string | RFC3339 of last evaluation |
| `auto_disable` | object | `{enabled, threshold, window, min_ticks}` — the auto-disable policy snapshot; `enabled` is false when `--auto-disable-failure-rate` is 0 |
| `zero_select_consecutive` / `zero_select_eligible` / `zero_select_last_at` | int / int / string | Zero-select diagnostics (present when the loop is attached): consecutive evals that selected nothing despite eligible projects, eligible count at the last one, and its timestamp |
| `gateway_health_gate` | object | Gateway-health admission gate (SCHED-GAP-170), always present (package state, not loop state): `{armed, healthy, probed_at, last_error, ttl_s, deferrals_total}`. `armed` is true exactly when a gateway client is INSTALLED on the gate; **armed=false means the gate fails open** — no probe, no deferrals, every spawn goes straight to the gateway. `healthy` is the raw cached verdict of the DAEMON's own endpoint: false when the last probe failed (`last_error` names it, `probed_at` is when) and also when there is no verdict yet (`probed_at` `""` on a cold cache or an unarmed gate) — read `armed`/`probed_at` with it, never `healthy` alone. `ttl_s` is the verdict cache window (30). `deferrals_total` counts deferral decisions since daemon start across EVERY endpoint (monotonic; a deferred project creates no tick row, takes no slot, and charges no cooldown). t_cadba34c: admission judges the endpoint each lane RESOLVES to (lane > namespace > global), so a foreign endpoint keeps its OWN cached verdict + outage episodes and never overwrites this global answer — those are observable as `gateway_health_defer`/`gateway_health_recovered` events carrying an `endpoint` field, and every deferral (`gateway_defer`, component `loop`) carries the resolved `gateway_url`/`gateway_source`/`gateway_key_source` + `gateway_health_endpoint` |
| `duckbrain` | object | DuckBrain sync health `{base_url, consecutive_failures, interval, last_error, last_ok_at, reachable, spooled_pending}` (present when sync health reporting is configured) |
| `lane_output_families` | object | SCHED-GAP-177 per-family rollup for the four non-code lane families — `{qa, pm, sync, dogfood}`, each `{lanes, output_ticks, max_zero_output_streak, lanes_at_alert_threshold}`. `lanes` counts ENABLED lanes only; `output_ticks` sums the family's lifetime output ticks (code OR board commits); `max_zero_output_streak` is the worst streak currently on any lane; `lanes_at_alert_threshold` counts lanes at/past the HIGH-event threshold (8). The `duckbrain-sync` namespace resolves as `sync` |
| `usage_pools` | array | SCHED-GAP-1726 enabled pools, each `{pool_id, pool_kind, active, limit, available, deferred}`; `deferred` counts queued ticks denied by the pool; empty when none are configured |
| `lock_attribution` | object | PERF-001-R2 pass attribution, present when the loop is attached. `eval_pass` `{samples, max_ns, last_ns, mean_ns, total_ns}` is the evaluate() DECISION window (the evalMu-serialized Phase 1a–1c — the window an operator read queued behind before PERF-001-R3); `eval_in_flight` is true only while that window is open; `stages` decomposes the window by phase, longest total first (`{stage, samples, max_ns, last_ns, mean_ns, total_ns}` over `phase1a`, `host_sample`, `cleanup_stale`, `budget_gate`, `cadence`, `pick`, `admit_emit`, `zero_select`, `phase1c`); `read_path_lock_site` states this handler's lock discipline as a FACT rather than a measurement — after PERF-001-R3 the read path has no `Loop.mu` site at all, so a consumer can tell "nothing waits on a lock" from "not measured". Zero `samples` means no pass has completed in this process, never a derived zero |
| `block_profile` | object | PERF-001-R2 `{armed, rate, env}` — the runtime block profile armed at the head of `evaluate()` (`env` is the knob, `SCHEDULER_BLOCK_PROFILE_RATE`; `rate` 0 = disabled). Armed ⇒ `GET /debug/pprof/block` names what a blocked request waited on instead of answering `0 nodes accounting for 0, 0% of 0 total` |

**Errors:** 405 on non-GET. **504** when a DB step exceeds the request deadline
(SCHED-GAP-1575-B): the handler runs its ~12 sequential calls on ONE serialized
SQLite connection under a per-request deadline derived from the request context
(default 5s — `--api-read-timeout` / `SCHEDULER_API_READ_TIMEOUT` /
`[api] read_timeout`), and answers

```json
{"error":"deadline exceeded","helper":"spendByCostSource","detail":"context deadline exceeded"}
```

naming WHICH helper blew the budget instead of hanging with no bytes. A request
that runs past 80% of the budget emits exactly one
`WARN: slow request handler=status step=… slowest_step=… budget=…` line. The
same deadline covers `/api/v1/projects`, `/api/v1/namespaces` and
`/api/v1/ticks`; `/api/v1/health` uses a 1s liveness deadline.

```bash
curl -s http://127.0.0.1:9090/api/v1/status | jq '.active_projects, .projects_failure_rates["asce"]'
```

### GET /api/v1/config

**Purpose:** Read-only snapshot of the daemon's ACTIVE resolved configuration
(three layers: TOML file < env vars < CLI flags), captured at startup
(SCHED-GAP-034). The gateway key is masked — the plaintext never reaches the wire.

**Query params:** none. **Request body:** none.

**Response 200:**

```json
{"db_path":"/home/kara/.hermes/coding-hermes/scheduler.db","listen":"127.0.0.1:9090",
 "min_interval":"30s","max_interval":"24h0m0s","num_levels":10,
 "weight_budget":100,"max_concurrent":4,"tick_timeout":"2h0m0s",
 "api_read_timeout":"5s","gateway_response_timeout":"30m0s","gateway_transient_retries":3,
 "namespace_mode":true,"auto_disable_failure_rate":0.9,
 "auto_disable_window":100,"auto_disable_min_ticks":50,"failure_window":100,
 "gateway":{"url":"http://127.0.0.1:8642","key":"WZJh****",
   "foreman_home":"/home/kara/.hermes/foreman","no_exec_fallback":true},
 "duckbrain":{"namespace":"scheduler","url":"http://localhost:3000"}}
```

| Field | Type | Meaning |
|-------|------|---------|
| `db_path`, `listen`, `min_interval`, `max_interval`, `tick_timeout` | string | Paths/address/durations (`min_interval` "30s", `tick_timeout` "2h0m0s") |
| `api_read_timeout` | string | The ARMED per-request deadline for the heavy read surfaces (default "5s"; `--api-read-timeout` / `SCHEDULER_API_READ_TIMEOUT` / `[api] read_timeout`) — the same duration the handlers enforce (SCHED-GAP-1575-B) |
| `gateway_transient_retries` | int | The ARMED bounded transient-gateway retry count (default 3; `--gateway-transient-retries` / `SCHEDULER_GATEWAY_TRANSIENT_RETRIES` / `[scheduler] gateway_transient_retries`) — 0 = single attempt (SCHED-GAP-1681) |
| `num_levels`, `weight_budget`, `max_concurrent` | int | Priority levels, budget, max parallel foremen |
| `namespace_mode` | bool | Multi-namespace weight allocation enabled |
| `auto_disable_failure_rate` | float | Auto-disable threshold (0 = feature off) |
| `auto_disable_window`, `auto_disable_min_ticks`, `failure_window` | int | Auto-disable and failure-rate windows |
| `gateway` | object | `{url, key, foreman_home, no_exec_fallback}` — `key` is masked (first 4 chars + `"****"`, empty when unset) |
| `duckbrain` | object | `{namespace, url}` sync target |

**Errors:** 405 on non-GET.

```bash
curl -s http://127.0.0.1:9090/api/v1/config | jq '{min_interval, max_concurrent, gateway: .gateway.url}'
```

## 5. Projects

A project is one managed codebase the scheduler may spawn ticks against.
Full Project model (response shape, snake_case):

| Field | Type | Meaning |
|-------|------|---------|
| `name` | string | Primary key; also the DuckBrain project key |
| `repo_url` | string | Git clone URL (often `local:/home/kara/<proj>`) |
| `workdir` | string | Absolute path to the working copy |
| `weight` | int | Budget units consumed per tick (1..100, default 10) |
| `priority` | int | Base urgency multiplier (1..10, default 5) |
| `cooldown_s` | int | Seconds between successive ticks (default 900). `0` = no cooldown (lane eligible immediately after a tick); a negative value is rejected with 400 naming the field |
| `decay_rate` | float | Urgency decay rate (default 1.0; must be > 0) |
| `model`, `provider` | string | LLM model/provider passed to the spawned agent |
| `worker_model`, `worker_provider` | string | Optional suggested worker model/provider |
| `gateway_key` | string | Per-foreman Hermes gateway key; empty = daemon's shared key |
| `gateway_url` | string | SCHED-GAP-1712: per-LANE gateway endpoint; empty = inherit the namespace's `gateway_url`, then `[gateway].url`. The resolved endpoint is stamped per tick as `gateway_url`/`gateway_source` |
| `command` | string | Optional custom spawn command |
| `namespace_id` | string \| null | FK → namespaces.id; null = unscheduled in namespace mode |
| `deliver` | string | Delivery target `platform:chat_id:thread_id` |
| `enabled` | bool | Disabled projects are never scheduled |
| `created_at`, `updated_at` | string | RFC3339 |
| `last_tick_started`, `last_tick_completed` | string | RFC3339; `""` when never |
| `disabled_at`, `disabled_by`, `disabled_reason` | string | Disable provenance (GAP-044); empty while enabled/never disabled; `disabled_by` ∈ `api` \| `api-pause` \| `api-delete` \| `auto-disable` |
| `consecutive_failures` | int | Internal spawn-failure counter (drives selection backoff; not user-editable) |
| `qa_output_count`, `pm_output_count`, `sync_output_count`, `dogfood_output_count` | int | SCHED-GAP-177: lifetime output ticks (code OR board commits) recorded for the lane's non-code family (qa / pm / sync (the `duckbrain-sync` namespace) / dogfood); 0 for lanes outside the four families |

### GET /api/v1/projects

**Purpose:** List projects (enabled AND disabled), ordered by name —
**paginated** (SCHED-GAP-1622: the unbounded full-table read pushed this
endpoint past its 5s handler budget at a ~500-lane fleet; the response shape
below is the core of SCHED-GAP-1624's silent-`?limit=` fix).

**Query params:**

| Param | Default | Meaning |
|-------|---------|---------|
| `limit` | 200 | Page size; values ≤ 0 fall back to the default, values > 500 are capped at **500** (clamped, never a 4xx) |
| `offset` | 0 | Rows to skip; negative values clamp to 0 |

**Request body:** none.

**Response 200** (object, not a bare array):

```json
{"projects": [<Project>, ...], "total": 489, "limit": 200, "offset": 0}
```

| Field | Type | Meaning |
|-------|------|---------|
| `projects` | array | The page's project objects (with `spent_*`/`remaining_*`/`budget_blocked` enrichment — computed for the returned page only) |
| `total` | int | Count of ALL matching projects (enabled AND disabled) — **not** the page length; page further with `[offset, offset+limit)` while `offset < total` |
| `limit` | int | The APPLIED page size after clamping (echoed so clients see the effective bound) |
| `offset` | int | The APPLIED row offset (echoed) |

**Shutdown note for consumers (breaking vs a bare array before SCHED-GAP-1622):**
in-repo consumers (dashboard, MCP, integration tests) already unwrap
`.projects`; out-of-repo pickers that did `resp.json()` dereferenced the
array directly and must now read `resp.json()["projects"]`.

Page everything with `?limit=500` (the max) plus offsets; a short final page
means you have reached `total`.

```bash
curl -s http://127.0.0.1:9090/api/v1/projects | jq '.projects[0].cooldown_s'
# 3600
curl -s 'http://127.0.0.1:9090/api/v1/projects?limit=2&offset=2' | jq '{n: (.projects|length), total, limit, offset}'
# {"n":2,"total":489,"limit":2,"offset":2}
```

**Errors:** 405 on non-GET. The pagination never 4xxes a bad
limit/offset — values are clamped (fail-soft) so a dashboard poll cannot
break.

### POST /api/v1/projects

**Purpose:** Create a project. **New projects are born-disarmed: create
ALWAYS stores `enabled=false` regardless of the request body — resume them
explicitly before expecting ticks, because arming requires a later `PUT
{"enabled": true}` on `/api/v1/projects/{name}`.** An explicit `enabled:
true` in the body is clamped to `enabled=false` (born-disarmed,
SCHED-GAP-1729): the row is provisioned exactly as the body configured it
(pacing, namespace, admission mode all ride along) but born parked, so the
create -> configure -> enable order can never leave an armed, empty-prompt
row one evaluation away from admission. That later PUT is the arming step,
where the satellite auto-arm (SCHED-GAP-138) and the admission law
(SCHED-GAP-1696) both run.

**Request body** (canonical snake_case; PascalCase legacy accepted):

```json
{"name":"my-project","repo_url":"local:/home/kara/my-project",
 "workdir":"/home/kara/my-project"}
```

| Field | Required | Default |
|-------|----------|---------|
| `name`, `repo_url`, `workdir` | **yes** | — |
| `weight` | no | 10 |
| `priority` | no | 5 |
| `cooldown_s` | no | 900 (`0` = no cooldown on update; on create `0`/omitted takes this default; negative is rejected with 400 naming the field) |
| `decay_rate` | no | 1.0 |
| `enabled` | no | **false** (creating never auto-enables) |
| `model`, `provider`, `worker_model`, `worker_provider`, `gateway_key`, `gateway_url`, `command`, `namespace_id`, `deliver` | no | zero value / null |
| `family` | no | `false` — a create-only request flag, never stored (see **Family onboarding** below) |

**Response 201:** the created project object (flat, with `created_at`/`updated_at`
stamped). A body that sets `family: true` answers with the wrapper documented
under **Family onboarding** instead.

**Errors:**

| Case | Status | Body |
|------|--------|------|
| Malformed JSON | 400 | `{"error":"invalid JSON: <detail>"}` |
| Missing `name`/`repo_url`/`workdir` | 400 | `{"error":"name, repo_url, workdir are required"}` |
| `command` driving a retired driver script | 400 | `{"error":"command contains retired driver '<name>'; remove the custom command or use a supported executor"}` |
| Satellite lane (`-qa`/`-pm`/`-sync`/`-dogfood`) with an off-convention `workdir` | 400 | `{"error":"lane \"x-sync\" workdir \"/tmp/x-sync\" is off-convention: -sync lanes live in \"/home/<user>/.hermes/sync-workdirs/x-sync\""}` |
| `enabled: true` on a satellite lane that carries no pacing policy | 400 | `{"error":"enabled satellite lane \"x-sync\" is unarmed: set cooldown_floor_s=21600 (the -sync family pin) so the lane is paced instead of drifting"}` |
| CHECK violation (weight 1..100, priority 1..10, decay_rate > 0) | 400 | `{"error":"invalid project fields: weight must be 1..100; priority 1..10; decay_rate > 0"}` |
| Duplicate name (case-insensitive) | 409 | `{"error":"project already exists"}` |
| Workdir (or name) already registered by an **enabled** project | 409 | `{"error":"create project ... already registered by enabled project ... (case-insensitive duplicate)"}` |
| Wrong method | 405 | `{"error":"GET or POST only"}` |

**Onboarding shape gate (SCHED-GAP-138):** a lane whose name carries a satellite
suffix is held to the fleet's lane shape at the write. Its `workdir` must sit in
the family's directory — `~/.hermes/sync-workdirs/<lane>` for `-sync`, and the
primary's directory under `~/.hermes/stand-in/{pm,qa}/`, `{pm,pm-lane}/` or
`dogfood/` for the other families — and an ENABLED satellite must carry a pacing
policy (`adaptive_cooldown`, or an explicit `cooldown_floor_s`/`cooldown_ceiling_s`;
the family pin is 43200 for `-qa`/`-sync`, 86400 for `-pm`, 259200 for
`-dogfood`). A disabled lane may be registered unarmed. Primary/root lanes are
unconstrained. The live backstop for the same invariants is
`ops/check-fleet-invariants.py` (checks 5/5b/5e).

**Family onboarding (SCHED-GAP-1765):** `{"family": true}` on the create turns
the request into a FAMILY onboarding: the foreman row (the body itself) plus the
DEFAULT satellites — `-qa`, `-sync`, `-docs` — are minted in one call, all born
disabled, each one validated by the SCHED-GAP-138 shape gate above. The other
role suffixes (`-pm`, `-dogfood`, `-perf`, `-releng`, `-review`, `-readme`) are
**on demand**: mint one with an ordinary single-lane `POST` naming that lane, then
enable it. Onboarding never mints them, which is what keeps a new project four
lanes instead of eleven.

The default set is `scheduler.DefaultFamilyRoles()` (`internal/scheduler/lane_class.go`)
and its complement is `scheduler.OnDemandFamilyRoles()`; the two partition the
canonical suffix table, so no role can become unmintable. Cadence, workdir,
namespace and parent link for each minted lane are the live family shape
(`-qa` 43200, `-sync` 21600, `-docs` 604800; `stand-in/pm`, `sync-workdirs`,
`stand-in/docs`). The mint is additive and idempotent: a satellite that already
exists is reported under `existing` and left byte-identical, so re-running an
onboarding request over a provisioned family changes nothing.

```bash
curl -s -X POST http://127.0.0.1:9090/api/v1/projects \
  -H 'Authorization: Bearer <SCHED...KEN>' -H 'Content-Type: application/json' \
  -d '{"name":"my-project","repo_url":"local:/home/kara/my-project",
       "workdir":"/home/kara/my-project","family":true}'
# 201 {"project":{...foreman row...},
#      "family":{"default_roles":["-qa","-sync","-docs"],
#                "on_demand_roles":["-pm","-dogfood","-perf","-releng","-review","-readme"],
#                "created":["my-project-qa","my-project-sync","my-project-docs"],
#                "existing":[],"notes":[],"errors":[]}}
```

`notes` names a lane minted with a null `namespace_id` because this scheduler
does not define that family namespace (the lane exists; assign a namespace
before enabling it). Any other per-lane failure leaves the foreman row in place
and answers **500** with `"error":"family onboarding incomplete: <lane>: <reason>"`
plus the partial `family` report — a one-lane family must never look like a
four-lane one.

```bash
curl -s -X POST http://127.0.0.1:9090/api/v1/projects \
  -H 'Authorization: Bearer <SCHEDULER_OPERATOR_TOKEN>' \
  -H 'Content-Type: application/json' \
  -d '{"name":"my-project","repo_url":"local:/home/kara/my-project","workdir":"/home/kara/my-project"}'
# 401 {"error":"operator credential required for mutations"} without the Authorization header
# 503 {"error":"mutations disabled: no operator credential configured ..."} when no credential is configured daemon-side
# 201 {"name":"my-project","weight":10,"priority":5,"cooldown_s":900,
#      "decay_rate":1,"enabled":false,"created_at":"2026-08-18T...Z", ...} on success
```

### GET /api/v1/lanes/tree

**Purpose:** The fleet's lane hierarchy (SCHED-GAP-1587) — the projects table
is a LANES list, and a PROJECT is one primary foreman lane plus its satellites
(the standing vocabulary ruling). This endpoint answers "what is nested under
what" directly: every lane resolved through the shared `BuildLaneTree`
resolver (SCHED-GAP-1586's `projects.parent` column is authoritative), roots
at depth 0, each child at parent + 1. The dashboard's `/lanes/tree` page
renders the same structure.

**Query params:** none.

**Request body:** none.

**Response 200:**

```json
{
  "roots": [
    {"name": "h3", "parent": "", "depth": 0, "is_root": true, "enabled": true,
     "children": [
       {"name": "h3-qa", "parent": "h3", "depth": 1, "is_root": false, "enabled": true,
        "children": [
          {"name": "h3-qa-sync", "parent": "h3-qa", "depth": 2, "is_root": false, "enabled": false, "children": []}
        ]}
     ]}
  ],
  "total": 3
}
```

| Field | Type | Meaning |
|-------|------|---------|
| `roots` | array | Every lane with no parent, name-ASC — plus any orphan whose parent does not resolve in this snapshot (dangling references surface AT ROOT level, parent name kept visible, never dropped) |
| `roots[].children` | array | Nested satellites, name-ASC, arbitrary depth (a satellite may itself have satellites) |
| `depth` | int | Position in the resolved tree: 0 = primary/root, each child = parent + 1 |
| `is_root` | bool | True for roots only (roots AND children carry `depth`) |
| `enabled` | bool | Disabled lanes KEEP their position in the tree |
| `parent` | string | The declared parent name; `""` = primary. A dangling name stays on the node so a broken reference is legible |
| `total` | int | Count of ALL lanes (enabled AND disabled) — every lane appears exactly once in the tree |

**Errors:** 405 on non-GET.

```bash
curl -s http://127.0.0.1:9090/api/v1/lanes/tree | jq '.roots[] | {name, kids: [.children[].name]}'
```

### GET /api/v1/lanes

**Purpose:** List lanes, flat — **DEPRECATED (SCHED-GAP-1587)** in favour of
[`/api/v1/lanes/tree`](#get-apiv1lanestree). Kept for backward compatibility:
consumers that walk parents client-side (or read the full project row shape)
keep working unchanged, but new consumers should use the tree, which resolves
the hierarchy server-side.

**Request body:** none.

**Response 200:**

```json
{"lanes": [<Project>, ...], "total": 489}
```

| Field | Type | Meaning |
|-------|------|---------|
| `lanes` | array | Full project rows (the SCHED-GAP-1586 `parent` column included), enabled AND disabled, name-ASC, unpaginated |
| `total` | int | Count of ALL lanes |

**Errors:** 405 on non-GET.

```bash
curl -s http://127.0.0.1:9090/api/v1/lanes | jq '.lanes[] | select(.parent != "") | {name, parent}'
```

### GET /api/v1/projects/{name}

**Purpose:** Single project detail wrapped under a `project` key alongside its
latest tick and the lane's dispatch-accountability split.

**Path params:** `name` — exact project name (case-sensitive).

**Response 200:**

```json
{"project": {<Project>}, "latest_tick": {<Tick>}, "dispatch_split": {<DispatchCount>}, "outcome_split": {<OutcomeSplit>}}
```

`latest_tick` is `null` when the project has never been ticked. Note: the
wrapped shape differs from POST/PUT, which return the project flat — do not
copy one parsing shape into the other.

`dispatch_split` (SCHED-GAP-1653) aggregates the lane's TERMINAL ticks by
dispatch reason so the operator reads declined-vs-absent per lane:

| Field | Type | Meaning |
|-------|------|---------|
| `total` | int | Terminal ticks with a dispatch decision recorded |
| `dispatched` | int | Dispatched a foreman worker (`dispatch_reason=dispatched`) |
| `no_dispatch` | int | No dispatch (sum of the five no-reasons below) |
| `reasons` | object | Every vocabulary bucket, zero-filled: `dispatched`, `no_work`, `blocked`, `verification_only`, `chose_not_to`, `unavailable` |
| `coverage` | int | Terminal ticks still carrying `""` — legacy rows, i.e. absence of MEASUREMENT, never absence of work |

`outcome_split` (SCHED-GAP-1655) aggregates the lane's TERMINAL ticks by
outcome so the zero-tool-call waste is measurable per lane:

| Field | Type | Meaning |
|-------|------|---------|
| `total` | int | Terminal ticks with an outcome recorded |
| `no_work` | int | Ticks whose session ran ZERO tool calls (`outcome='no_work'`) — the waste count |
| `unset` | int | Terminal ticks with a NULL outcome — unmeasured rows, never a zero |
| `buckets` | object | Every outcome vocabulary value, zero-filled: `committed`, `dry_run`, `failed`, `timeout`, `deferred`, `aborted:no_artifact`, `no_work` |

**Errors:** 404 `{"error":"project not found"}`; 405 on non-GET.

```bash
curl -s http://127.0.0.1:9090/api/v1/projects/9router | jq '{name: .project.name, last: .latest_tick.status}'
```

### PUT /api/v1/projects/{name}

**Purpose:** Partial update. Only fields present in the body are applied
(pointer semantics — omit fields to leave them untouched).

**Path params:** `name` — exact project name.

**Request body** — all fields optional (snake_case; PascalCase legacy accepted):

```json
{"cooldown_s":14400,"enabled":true}
```

| Field | Notes |
|-------|-------|
| `repo_url`, `workdir`, `model`, `provider`, `worker_model`, `worker_provider`, `gateway_key`, `gateway_url`, `command` | String fields; `gateway_key` `""` clears back to the shared key, `gateway_url` `""` clears back to the namespace endpoint, then the global gateway (SCHED-GAP-1712) |
| `weight` | 1..100 |
| `priority` | 1..10 |
| `cooldown_s` | Seconds; `0` = no cooldown (stored verbatim, lane eligible immediately); negative values are rejected with 400 naming the field |
| `decay_rate` | **must be > 0** — see guard below |
| `namespace_id` | Set to `""` to unassign from a namespace |
| `enabled` | `false` = disable (stamps `disabled_at`/`disabled_by`/`disabled_reason`, defaults `now`/`"api"`/`"disabled via API update"`, and writes an events entry); `true` = resume (clears provenance) |
| `disabled_at`, `disabled_by`, `disabled_reason` | Optional provenance overrides for the disable transition |

**Response 200:** the updated project object (flat).

**Errors:**

| Case | Status | Body |
|------|--------|------|
| Malformed JSON | 400 | `{"error":"invalid JSON: <detail>"}` |
| `decay_rate <= 0` | 400 | `{"error":"decay_rate must be > 0 (0 causes permanent starvation — urgency never grows)"}` |
| `workdir` off the lane convention for a satellite lane | 400 | `{"error":"lane \"x-sync\" workdir \"/tmp/x-sync\" is off-convention: -sync lanes live in \"/home/<user>/.hermes/sync-workdirs/x-sync\""}` |
| A write that would leave an ENABLED satellite lane with no pacing policy (clearing the last `cooldown_floor_s`/`cooldown_ceiling_s`, or switching `adaptive_cooldown` off with no bound set) | 400 | `{"error":"enabled satellite lane \"x-sync\" is unarmed: set cooldown_floor_s=21600 (the -sync family pin) so the lane is paced instead of drifting"}` |
| CHECK violation (weight/priority ranges) | 400 | `{"error":"invalid project fields: weight must be 1..100; priority 1..10; decay_rate > 0"}` |
| `admission_mode` contradicting the lane's class (satellite+`tasks`, or foreman+`cooldown` once a namespace is set — SCHED-GAP-1696; a foreman's `cooldown` before any `namespace_id` is accepted, SCHED-GAP-1729) | 400 | `{"error":"admission law (SCHED-GAP-1696): a foreman lane must carry admission_mode=\"tasks\" (every foreman is tasks, every other lane is cooldown); \"cooldown\" is refused"}` |
| Unknown project | 404 | `{"error":"project not found"}` |
| Wrong method | 405 | `{"error":"GET, PUT, POST, or DELETE only"}` |

**Onboarding shape gate (SCHED-GAP-138):** the same gate as POST — see §5. One
path REPAIRS instead of refusing: re-enabling a satellite lane that carries no
pacing policy applies the family pin in the same write (`cooldown_floor_s` = the
family pin, `cooldown_ceiling_s` = 8 × that when the row has none) and records a
`lane auto-armed on enable` events entry. That path is driven by machinery
(`satellite-coverage-reconcile.py` enables lanes with a bare
`{"enabled": true}`), so a refusal there would be a silent coverage loss. A
pre-existing enabled-and-unarmed row can still take an unrelated write: the gate
refuses the write that installs the shape, not every write to a legacy row.

```bash
curl -s -X PUT http://127.0.0.1:9090/api/v1/projects/my-project \
  -H 'Content-Type: application/json' -d '{"cooldown_s":14400,"enabled":true}'
# 200 — updated project object
```

### DELETE /api/v1/projects/{name}

**Purpose:** Remove a project. `?confirm=true` soft-deletes (`enabled=false`,
row retained so historical ticks stay valid); `?confirm=true&purge=true`
permanently removes the row (DOGFOOD-009 — historical ticks keep the
`project_name` string and never resurface in failure rates).

**Query params:**

| Param | Required | Meaning |
|-------|----------|---------|
| `confirm` | **yes** | Must be `true` — guards against stray DELETEs (purge has its own confirm; `purge=true` alone is refused) |
| `purge` | no | `true` = hard-delete the row |

**Response 200:** `{"status":"deleted","project":"<name>"}` or
`{"status":"purged","project":"<name>"}`.

**Errors:**

| Case | Status | Body |
|------|--------|------|
| Missing `confirm=true` | 400 | `{"error":"confirm=true query param required — this soft-deletes the project (enabled=false); add purge=true to permanently remove the row"}` |
| Unknown project | 404 | `{"error":"project not found"}` |
| Project is **enabled** | 409 | `{"error":"project is enabled — pause it first (PUT Enabled=false or POST /projects/{name}/pause) before deleting"}` |
| Wrong method | 405 | `{"error":"GET, PUT, POST, or DELETE only"}` |

```bash
# Pause first, then soft-delete
curl -s -X POST http://127.0.0.1:9090/api/v1/projects/my-project/pause
curl -s -X DELETE "http://127.0.0.1:9090/api/v1/projects/my-project?confirm=true"
# {"project":"my-project","status":"deleted"}
```

### POST /api/v1/projects/{name}/pause

**Purpose:** Disable one project (it stops being scheduled). Stamps
provenance `disabled_by="api-pause"` and writes an events entry.

**Response 200:** `{"status":"paused","project":"<name>"}`.

**Errors:** 405 on non-POST. A missing project surfaces as **500** with
`{"error":"update project \"<name>\": project not found: <name>"}` — this
sub-route does not map to 404 (see also resume).

### POST /api/v1/projects/{name}/resume

**Purpose:** Re-enable a paused project; clears disable provenance.

**Response 200:** `{"status":"resumed","project":"<name>"}`.

**Errors:** 405 on non-POST; missing project → 500 (as with pause).

### POST /api/v1/projects/{name}/spawn

**Purpose:** Manually trigger a tick for one project. The tick is enqueued
synchronously and the returned `tick_id` is the REAL stored row id
(DOGFOOD-015) — `GET /api/v1/ticks/{tick_id}` resolves it immediately
(status `queued` until the spawn session picks it up). The id is the
canonical UTC `<name>-<YYYY>-<MM>-<DD>-<HH>-<MM>-<SS>` (same generator the
scheduler's own spawn path uses), so it never drifts from the stored row on
non-UTC hosts. Actual spawn still respects scheduler state (cooldown,
budget, namespace); a DISABLED project is refused with 409
`{"error":"project is disabled — resume it before spawning"}` (SCHED-GAP-1620
— mirror of bump's paused-lane guard), and a project that already has a
queued/running tick is refused with 409 (duplicate-spawn protection,
SCHED-GAP-030).

**Body (optional, SCHED-GAP-1665):** `{"agent": "<name>"}` routes THIS tick to
that specific agent instead of the lane's own execution target. With no body
(or an empty `agent`) the historical project-based routing applies unchanged.
The name must be a bus identity (letters, digits, `.`, `_`, `-`), else 400.

Targeted dispatch is additive and advisory:

- the lane still supplies the board/workdir references (or its configured
  workdir when it has no dispatch-target row);
- an agent the registry has no row for is still dispatched — the relay's own
  404 is the authority on whether an agent exists — but the response says
  `agent_registered: false`;
- a REGISTERED agent with a non-empty `endpoint` is handed the work through
  THAT relay (see §19);
- an unreachable or refusing agent fails this tick loudly with the attempt
  recorded (`tick_dispatch`), never falling back to the shared gateway.

**Response 202:**

```json
{"status":"spawned","project":"my-project",
 "tick_id":"my-project-2026-08-18-06-55-00"}
```

A targeted spawn adds `"agent":"helix-agent","agent_registered":true`.

**Errors:** 404 `{"error":"project not found"}`; 409 `{"error":"project is disabled — resume it before spawning"}`; 409 `{"error":"project already has a tick in flight"}`; 400 `{"error":"invalid JSON body: …"}` or a refused agent name; 405 on non-POST.

```bash
curl -s -X POST http://127.0.0.1:9090/api/v1/projects/my-project/spawn
# 202 {"status":"spawned","project":"my-project","tick_id":"my-project-..."}
curl -s http://127.0.0.1:9090/api/v1/ticks/my-project-2026-08-18-06-55-00
# 200 — the returned tick_id always resolves

# Targeted: hand this ONE tick to a named agent
curl -s -X POST http://127.0.0.1:9090/api/v1/projects/my-project/spawn \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"agent":"helix-agent"}'
# 202 {"status":"spawned","project":"my-project","tick_id":"…","agent":"helix-agent","agent_registered":true}
```

### POST /api/v1/projects/{name}/bump

**Purpose:** Temporarily accelerate a project (SCHED-GAP-107): run it at a
small cooldown for N completed ticks, then auto-revert. Replaces manual
cooldown hand-PUTs with a first-class, self-expiring mechanism. The bump
overrides both the legacy `cooldown_s` and the adaptive floor/ceiling while
active and carries a large urgency boost (same class as the pending-work
boost), so the bumped project actually gets its fast ticks. Normal adaptive
tick-end evaluation CONTINUES during the bump — real work extends speed,
idle ticks burn bump ticks without extending anything. At expiry the
two-phase revert runs: Phase A restores the saved pre-bump state
(`cooldown_s`, floor, ceiling, `no_progress_ticks`), Phase B immediately
re-runs the adaptive evaluation over the last tick outcome — real work
lands the project at the floor, idle bumps resume the decay law exactly
where it was. A 12h hard cap force-reverts a stuck bump regardless of
remaining ticks.

**Body:**

```json
{"ticks": 5, "cooldown": 7200, "reason": "clear the injected backlog"}
```

| Field | Type | Meaning |
|-------|------|---------|
| `ticks` | int | Completed bump ticks before auto-revert. 1..8, default 5 |
| `cooldown` | int | Bump cooldown seconds. >= 7200 (the 6h cooldown law floor applies to bumps), default 7200 |
| `reason` | string | REQUIRED — every bump is auditable; empty/whitespace is a 400 |

**Response 200:** the updated project — `bump_active=true`,
`bump_remaining_ticks=N`, `cooldown_s` already at the bump value
(immediate effect), and the `bump_saved_*` snapshot of the pre-bump policy.

**Errors:** 400 (missing `reason`, `ticks` outside 1..8, `cooldown` < 7200);
404 unknown project; 409 project disabled (a paused project cannot consume
bump ticks) or a bump is already active (let it expire or `unbump`).

Bump state is pure DB — it survives daemon restarts with the remaining
count intact, and `GET /api/v1/status` surfaces active bumps in a `bumps`
array (`[{project, remaining_ticks, cooldown_s, reason, started_at}]`).

### POST /api/v1/projects/{name}/unbump

**Purpose:** Manually abort an active bump. Phase A only — restores the
saved pre-bump cooldown policy verbatim; no adaptive re-evaluation runs,
because an explicit cancel wants the pre-bump state back, not a fresh
verdict. Errors: 404 unknown project; 409 no active bump.

## 6. Namespaces

A namespace is a weight pool for related projects, with a reserved floor and
hard cap (S07). Namespace model:

| Field | Type | Meaning |
|-------|------|---------|
| `id` | string | Primary key — unique slug (e.g. `"coding-hermes"`) |
| `weight` | int | 1..100, relative weight for proportional allocation |
| `reserved` | int | >= 0, guaranteed floor budget units |
| `hard_cap` | int | >= 0, maximum budget; 0 = no cap (interpret as B) |
| `max_concurrent` | int | >= 0, **ticks this namespace may have in flight at once**; 0 = unlimited |
| `admission_mode` | string | `cooldown` (default) or `tasks` — see "Admission and concurrency" below |
| `load_gate` | string | `off` opts the namespace out of the daemon-wide load gate (SCHED-GAP-125) |
| `default_prompt` | string | Base prompt every project in the namespace inherits (project `prompt` appends to it, or replaces it per `prompt_mode`) |
| `model_chain` | string | Optional per-namespace chain override (JSON) |
| `gateway_url` | string | SCHED-GAP-1712: namespace gateway endpoint, inherited by member lanes with no `gateway_url` of their own, over `[gateway].url`; `""` = inherit |
| `gateway_key` | string | SCHED-GAP-1712: namespace gateway key, inherited by member lanes with no `gateway_key` of their own, over the shared `--gateway-key`; `""` = inherit |
| `enabled` | bool | Disabled namespaces get zero allocation |
| `description` | string | Human-readable label |
| `created_at`, `updated_at` | string | RFC3339 |

### Admission and concurrency (the current fleet shape)

Three dials, set by the operator — not defaults:

| Dial | Value | Where |
|------|-------|-------|
| Global slot pool | 10 | daemon flag `--max-concurrent` (systemd user unit) |
| `coding-hermes` (foremen) | 16 | namespace `max_concurrent` — R3.2, ruled 2026-10-02 |
| Each satellite namespace (`qa`, `pm`, `dogfood`, `duckbrain-sync`, `releases`, `doc-writer`) | 1 | namespace `max_concurrent` — R3.3, ruled 2026-10-02 |

**The namespace cap policy has ONE authoritative statement:
[`docs/fleet-config-model.md`](fleet-config-model.md) §2.2–§2.3**, derived from
[`docs/scheduler-rules.md`](scheduler-rules.md) §3 (R3.2 foremen 16, R3.3 flat-1
satellites, both ruled 2026-10-02). The two numbers in this table are that POLICY, not an
observation of the running fleet. **This page's earlier revision stated the foremen cap as
8 — superseded by R3.2/R3.3 (2026-10-02)**, and
[`docs/design-decisions.md`](design-decisions.md)'s SCHED-GAP-215 entry (9/12) is
superseded by the same ruling. The policy constants live in
`ops/check-fleet-invariants.py` (`FOREMAN_CAP_EXPECTED`, `SATELLITE_CAP_POLICY`), and
`cmd/schedulerd/docs_cap_policy_parity_test.go` fails the build if any docs page states a
cap value that disagrees with them.

**Live drift (measured 2026-10-24).** The running fleet has NOT been re-pinned to that
policy. Read the DB the packer reads:

```bash
sqlite3 -readonly ~/.hermes/coding-hermes/scheduler.db \
  "SELECT id, max_concurrent, admission_mode FROM namespaces ORDER BY id;"
```

returns `coding-hermes 8|tasks`, `qa 9`, `pm 9`, `dogfood 9`, `duckbrain-sync 12`,
`releases 9`, `doc-writer 1` — i.e. the drifted numbers this page used to publish as the
default. The checker names them as violations and exits 1:

```
VIOLATION caps coding-hermes: max_concurrent=8 expected 16 (the foremen's guaranteed room)
VIOLATION caps qa: max_concurrent=9 expected 1 (R3.3 satellite cap policy)
VIOLATION caps pm: max_concurrent=9 expected 1 (R3.3 satellite cap policy)
VIOLATION caps dogfood: max_concurrent=9 expected 1 (R3.3 satellite cap policy)
VIOLATION caps duckbrain-sync: max_concurrent=12 expected 1 (R3.3 satellite cap policy)
VIOLATION caps releases: max_concurrent=9 expected 1 (R3.3 satellite cap policy)
```

Run `python3 ops/check-fleet-invariants.py` to reproduce. Trust the checker on policy and
the DB on state; to converge a drifted namespace use
`PUT /api/v1/namespaces/{id}` `{"max_concurrent": <policy>}` (durability steps in
[`docs/fleet-config-model.md`](fleet-config-model.md) §2.3).

The shape is deliberate: a satellite can hold at most one global slot, so the
foremen always have room. (Foremen 16 plus at most one per satellite is bounded in
practice by the global pool's `--max-concurrent` — 10 today — the packer admits by
namespace weight and the pool's global cap is the hard ceiling.)

`admission_mode` decides when a namespace's projects may be admitted:

- `cooldown` — wall-clock only: a project is admitted once `cooldown_s` has
  elapsed since its last completed tick. This is the default and the right mode
  for satellite lanes (their work is cadence-driven).
- `tasks` — admit immediately while the project's **own** board still has real
  (non-perpetual) rows to work, then fall back to the cooldown timer when the
  board is drained or holds only perpetual rows. SCHED-GAP-1656 narrows the
  fallback for one class: a **builder** lane whose board is read and drained is
  DEFERRED (reason `tasks_no_work`) instead of being dispatched on that pin —
  the drained board is the answer, and the row that lands later re-admits the
  lane immediately through the tasks waiver. Reporter lanes (`-sync`/`-pm`/…
  suffixes, or a namespace `reporter_class="reporter"` pin) are exempt and keep
  the documented timer. A lane only qualifies when it
  OWNS the board it reads (SCHED-GAP-141, migration v32 `projects.board_ownership`:
  `''` = derived by full symlink resolution, `owner`, `shared`) — a satellite
  reading its primary's board through a symlinked `board/` directory does not.

An API `PUT` is live immediately and the `fleet.toml` regen mirrors it, so a
restart re-pins the operator's choice. Change a namespace cap with
`PUT /api/v1/namespaces/{id}` `{"max_concurrent": N}`; change one lane's
admission with `PUT /api/v1/projects/{name}` `{"admission_mode": "cooldown"}`.

Provision a new lane in the documented order — create (born disabled,
SCHED-GAP-1729), configure (`namespace_id`, then `admission_mode`), enable —
and the admission law never refuses the admission PUT: the lane's class is
derived from its name/parent/satellites, not from the namespace, and a
foreman-classed lane that does not carry a namespace yet is deferred until it
does, because only then is there a tasks-mode namespace to match or violate.

For the full conceptual model behind these two dials — where each knob physically
lives, which store wins on restart, the board-ownership precondition on `tasks`,
the 6h cooldown floor and the anti-snap rule — see
[docs/fleet-config-model.md](fleet-config-model.md); every claim there is paired
with the command that proves it.

### GET /api/v1/namespaces

**Purpose:** List all namespaces, ordered by id. **Response 200:**
`{"namespaces": [<Namespace>, ...]}`. **Errors:** 405 on non-GET.

### POST /api/v1/namespaces

**Purpose:** Create a namespace.

**Request body:**

```json
{"id":"data-cleanup","weight":10,"reserved":0,"hard_cap":15,"enabled":true,
 "description":"Data retention, compaction"}
```

| Field | Required | Notes |
|-------|----------|-------|
| `id` | **yes** | Unique slug |
| `weight` | **yes** | Must be > 0 |
| `reserved`, `hard_cap`, `enabled`, `description` | no | Zero-value defaults (`0` / `false` / `""`) |

**Response 201:** the created namespace (flat). **Errors:** 400
`{"error":"id is required"}`; 400 `{"error":"weight must be greater than 0"}`;
400 invalid JSON; 409 `{"error":"namespace already exists"}`; 405
`{"error":"GET or POST only"}`.

```bash
curl -s -X POST http://127.0.0.1:9090/api/v1/namespaces \
  -H 'Content-Type: application/json' \
  -d '{"id":"data-cleanup","weight":10,"description":"Data retention"}'
# 201 {"id":"data-cleanup","weight":10,"reserved":0,"hard_cap":0,"enabled":false,...}
```

### GET /api/v1/namespaces/{id}

**Purpose:** Single namespace detail (flat object). **Errors:** 404
`{"error":"namespace not found"}`; 405 on non-GET.

### PUT /api/v1/namespaces/{id}

**Purpose:** Partial namespace update — only supplied fields are applied.

**Request body** (all optional): `weight` (int), `reserved` (int),
`hard_cap` (int), `enabled` (bool), `description` (string),
`turn_deadline` (SCHED-GAP-1755: duration string — `""` = inherit the global
30m per-turn deadline, `"0s"` = EXEMPT this namespace's lanes from the
per-turn deadline, a positive duration = override it for this namespace;
garbage and negative values are 400-class errors).

**Response 200:** the updated namespace (flat). **Errors:** 400 invalid JSON;
404 `{"error":"namespace not found"}`; 405 `{"error":"GET or PUT only"}`.

```bash
curl -s -X PUT http://127.0.0.1:9090/api/v1/namespaces/data-cleanup \
  -H 'Content-Type: application/json' -d '{"hard_cap":20,"enabled":true}'
```

### DELETE /api/v1/namespaces/{id}

**Purpose:** Remove a namespace. `?confirm=true` soft-deletes
(`enabled=false`, member projects unassigned — `namespace_id` → NULL — row
retained so historical namespace_ticks stay referentially valid);
`?confirm=true&purge=true` hard-deletes the row permanently
(SCHED-GAP-097 — member projects are unassigned and historical
namespace_ticks keep their namespace_id).

**Query params:**

| Param | Required | Meaning |
|-------|----------|---------|
| `confirm` | **yes** | Must be `true` — guards against stray DELETEs (purge has its own confirm; `purge=true` alone is refused) |
| `purge` | no | `true` = hard-delete the row |

**Response 200:** `{"status":"deleted","namespace":"<id>"}` or
`{"status":"purged","namespace":"<id>"}`.

**Errors:**

| Case | Status | Body |
|------|--------|------|
| Missing `confirm=true` (bare DELETE or `?purge=true` alone) | 400 | `{"error":"confirm=true query param required — this soft-deletes the namespace (enabled=false); add purge=true to permanently remove the row"}` |
| Unknown namespace | 404 | `{"error":"namespace not found"}` |
| Namespace has **enabled** member project(s) | 409 | `{"error":"namespace has enabled project(s) assigned — pause or move them first: <comma-separated names>"}` |
| Wrong method | 405 | `{"error":"GET, PUT, or DELETE only"}` |

```bash
# Soft-delete: enabled=false, member projects unassigned, row retained
curl -s -X DELETE "http://127.0.0.1:9090/api/v1/namespaces/data-cleanup?confirm=true"
# {"namespace":"data-cleanup","status":"deleted"}

# Hard-delete: permanent row removal (pause or move enabled members first)
curl -s -X DELETE "http://127.0.0.1:9090/api/v1/namespaces/data-cleanup?confirm=true&purge=true"
# {"namespace":"data-cleanup","status":"purged"}
```

### GET /api/v1/namespaces/{id}/projects

**Purpose:** List projects assigned to a namespace.

**Response 200:** `{"namespace_id":"<id>","projects":[<Project>, ...]}`.
**Errors:** 405 on non-GET; unknown sub-route → 404.

### POST /api/v1/namespaces/{id}/move

**Purpose:** Assign a project to a namespace (sets its `namespace_id`).

**Request body:** `{"project":"<name>"}` — `project` required.

**Response 200:** the updated project object (flat, `namespace_id` set).
**Errors:** 400 `{"error":"project is required"}`; 400 invalid JSON; 404
`{"error":"project not found"}`; 405 on non-POST.

```bash
curl -s -X POST http://127.0.0.1:9090/api/v1/namespaces/data-cleanup/move \
  -H 'Content-Type: application/json' -d '{"project":"my-project"}'
```

## 7. Ticks

A tick is one spawned agent invocation against one project. Tick model:

| Field | Type | Meaning |
|-------|------|---------|
| `id` | string | `<project>-<YYYY>-<MM>-<DD>-<HH>-<MM>-<SS>` |
| `project_name` | string | Project the tick ran against |
| `session_id` | string | Spawned process/gateway session id |
| `status` | string | `queued` \| `running` \| `completed` \| `failed` \| `timeout` \| `deferred` (`deferred` = terminal gateway-side deferral: a transient gateway blip, SCHED-GAP-203 — not a lane failure) |
| `outcome` | string | Terminal outcome: `committed` \| `dry_run` \| `failed` \| `timeout` \| `deferred`; `""` while running/queued |
| `spawned_at`, `completed_at` | string | RFC3339; `completed_at` `""` while not terminal |
| `exit_code` | int | Process exit code (`0` on a completed gateway tick is the stated convention — gateway sessions expose no process exit; the DB column is `NULL` when no process exit exists and `0` only for the gateway-completed convention) |
| `commits`, `files_changed` | int | Work metrics |
| `tokens_in`, `tokens_out` | int | Token usage |
| `cost_usd` | float | Dollar cost |
| `error` | string | Error text on failure |
| `dispatch_outcome` | string | `yes` \| `no` \| `""` — did this tick dispatch a foreman worker? `""` = legacy row (pre-migration-v48) or the tick is not yet terminal (SCHED-GAP-1653) |
| `dispatch_reason` | string | `dispatched` (pairs with `yes`) \| `no_work` \| `blocked` \| `verification_only` \| `chose_not_to` \| `unavailable` (pair with `no`) \| `""` legacy — the closed-vocabulary why (SCHED-GAP-1653) |
| `gateway_url` | string | SCHED-GAP-1712: the RESOLVED gateway endpoint this tick's dispatch was addressed to; `""` = no HTTP dispatch (exec spawn, or a row written before migration v61) |
| `gateway_source` | string | `lane` \| `namespace` \| `global` \| `""` — which tier supplied `gateway_url` (`""` pairs with an empty URL) |
| `gateway_key_source` | string | `lane` \| `namespace` \| `global` \| `""` — which tier supplied the credential. The key ITSELF is never stored |
| `created_at` | string | RFC3339 |

### GET /api/v1/ticks

**Purpose:** List ticks, newest first, with optional filters.

**Query params:**

| Param | Type | Default | Meaning |
|-------|------|---------|---------|
| `project` | string | — | Filter by exact project name |
| `status` | string | — | Filter by status: `queued`, `running`, `completed`, `failed`, `timeout` |
| `limit` | int | 50 | Max rows returned (must be > 0; invalid values fall back to 50) |

**Response 200:** `{"ticks":[<Tick>, ...], "count":<n>}` — `count` is the
number of ticks in THIS page (not a total).

**Errors:** 405 on non-GET.

```bash
curl -s "http://127.0.0.1:9090/api/v1/ticks?project=9router&status=completed&limit=5" \
  | jq '.ticks[] | {id, outcome, commits}'
```

### GET /api/v1/ticks/{id}

**Purpose:** Full tick detail by id.

**Response 200:** the tick object (flat). **Errors:** 400
`{"error":"tick id required"}` (empty id); 404 `{"error":"tick not found"}`;
405 on non-GET.

```bash
curl -s http://127.0.0.1:9090/api/v1/ticks/9router-2026-08-18-00-16-54
```

## 8. Events

The operational event log: decisions, errors, and routine notes
(severity INFO/LOW/MEDIUM/HIGH/CRITICAL). Event model:

| Field | Type | Meaning |
|-------|------|---------|
| `id` | int | Auto-increment primary key |
| `severity` | string | `INFO` \| `LOW` \| `MEDIUM` \| `HIGH` \| `CRITICAL` |
| `component` | string | Emitting component (e.g. `loop`, `api`, `sync`) |
| `message` | string | Human-readable summary |
| `details` | string | Free-form context, often JSON |
| `created_at` | string | RFC3339 |

### GET /api/v1/events

**Purpose:** List the event log, newest first (by id DESC), with optional
filters.

**Query params:**

| Param | Type | Default | Meaning |
|-------|------|---------|---------|
| `severity` | string | — | Filter by exact severity (`INFO`, `LOW`, `MEDIUM`, `HIGH`, `CRITICAL`) |
| `component` | string | — | Filter by component name |
| `limit` | int | 100 | Max rows returned (must be > 0; invalid values fall back to 100) |

**Response 200:** `{"events":[<Event>, ...], "count":<n>}`.

**Errors:** 405 on non-GET.

```bash
curl -s "http://127.0.0.1:9090/api/v1/events?severity=HIGH&limit=20" | jq '.events[].message'
```

### GET /api/v1/events/stream

**Purpose:** The live counterpart of the endpoint above — one long-lived
Server-Sent Events connection that receives every event as it is committed,
instead of a client poll loop. `internal/database.LogEvent` publishes to the
stream after a successful INSERT, so an event written by any component (the
scheduler loop, the API, the MCP server, the DuckBrain sync) appears on the
stream as it lands.

**Query params:** the stream accepts the same `severity` and `component`
filters as `GET /api/v1/events` (SCHED-GAP-1737).

| Param | Type | Default | Meaning |
|-------|------|---------|---------|
| `severity` | string | — | Only events with this exact severity (`INFO`, `LOW`, `MEDIUM`, `HIGH`, `CRITICAL`) |
| `component` | string | — | Only events with this exact component name |

Both are optional, and omitting them streams every event — the behaviour
before the filters existed. The comparison is exact and case-sensitive, the
same one `GET /api/v1/events` uses, so a value that matches nothing (a
misspelling, or the wrong case) yields a stream with no data frames rather
than an error. Every other query param is ignored on this endpoint: in
particular `limit` belongs to the poll endpoint and has no meaning on a push
stream. The filter covers the catch-up window as well as live delivery: a
client with no `Last-Event-ID` is seeded with the newest 100 events MATCHING
the filter (the stream's parallel to
`GET /api/v1/events?severity=…&limit=100`), and the replay after a
`Last-Event-ID` sends every matching event with a greater id.

**Response 200:** `Content-Type: text/event-stream`, `Cache-Control: no-cache`.
One frame per event:

```
id: 12345
data: {"id":12345,"severity":"HIGH","component":"loop","message":"...","details":"{}","created_at":"2026-09-18T13:00:00Z"}

```

While the log is quiet a comment heartbeat (`: heartbeat`) is written every
15 seconds so idle connections survive proxies and intermediate timeouts.

**Reconnect:** the client echoes the last `id:` it saw in the `Last-Event-ID`
request header. Every persisted event with a greater id is replayed before live
events resume. A missing, empty or malformed `Last-Event-ID` (anything that is
not a plain decimal integer) is treated as "no cursor" and replays the newest
100 events matching the filter — never an error, never an unbounded read. The
resume cursor is id-based: an event the filter excludes still advances it, so a
filtered reconnect neither re-delivers an event the client already saw nor
skips a matching one. Each replay query is capped at 500 rows and a whole
replay at 100 pages; if that bound is reached the stream emits a
`: replay truncated` comment.

**Slow clients:** each subscriber has a bounded (64-event) buffer. A client that
falls that far behind drops its overflow rather than blocking event writers; the
stream notices the id gap on its next live event and re-reads the missing range
from the log before continuing, so a client that keeps reading still converges
on a gap-free sequence. Subscriptions are released as soon as the request
context is canceled.

**Errors:** 405 on non-GET.

```bash
# Live tail; reconnect automatically resumes from where the client stopped.
curl -N http://127.0.0.1:9090/api/v1/events/stream
# Resume after event 12345.
curl -N -H 'Last-Event-ID: 12345' http://127.0.0.1:9090/api/v1/events/stream
# Only CRITICAL events from the spawner, resuming after event 12345.
curl -N -H 'Last-Event-ID: 12345' \
  'http://127.0.0.1:9090/api/v1/events/stream?severity=CRITICAL&component=spawner'
```

## 9. Queue

### GET /api/v1/queue

**Purpose:** The full set of enabled projects with engine-formula urgency
scores (GAP-054), sorted by urgency descending — NOT only currently
dispatchable projects. Every enabled project appears in the queue, including
projects still in cooldown. Urgency = `priority * (1 + elapsed/interval)^decay_rate`
(elapsed since `last_tick_completed`, falling back to `created_at`), matching
the daemon's selection ordering. When no urgency calculator is configured the
score falls back to priority-only.

**Eligibility semantics (live-verified 2026-08-21):** queue membership is NOT
eligibility. `cooldown_s` carries the seconds remaining until the project
becomes dispatchable (`0` = dispatchable now); an integrator must filter on
`cooldown_s == 0` to obtain the dispatchable subset. Filtering without that
check silently yields projects the daemon will not pick until their cooldown
expires.

**Query params:** none. **Request body:** none.

**Response 200:**

```json
{"count":44,
 "queue":[{"project":"warpfs","urgency":8792.4,"weight":15,"priority":10,
   "cooldown_s":43200,"enabled":true}, ...]}
```

| Field | Type | Meaning |
|-------|------|---------|
| `count` | int | Number of queue items |
| `queue[].project` | string | Project name |
| `queue[].urgency` | float | Engine urgency score (descending sort key) |
| `queue[].weight` / `priority` | int | Project scheduling parameters |
| `queue[].cooldown_s` | int | Seconds remaining until the project is dispatchable; `0` = eligible now. Present on every queue item regardless of value — do not use queue membership as an eligibility signal |
| `queue[].enabled` | bool | Always true (only enabled projects are queued) |

**Errors:** 405 on non-GET.

```bash
curl -s http://127.0.0.1:9090/api/v1/queue | jq '.queue[:3] | map(.project)'
```

## 10. Fleet metrics

### GET /api/v1/metrics

**Purpose:** every fleet question that used to be answered with hand-written
SQL against the daemon's SQLite DB, in ONE read-only JSON response
(SCHED-GAP-156):

| # | Question | Field paths |
|---|----------|-------------|
| 1 | spawns by namespace + outcome | `spawns.total`, `spawns.by_namespace`, `spawns.by_outcome` |
| 2 | deferrals by admission reason | `deferrals.by_reason` (+ `deferrals.admitted_by_namespace`, `deferrals.passes`) |
| 3 | orphan nudges by drop path | `nudges.by_path` |
| 4 | active/queued ticks vs global + per-namespace caps | `ticks.active`, `ticks.queued`, `ticks.global_cap`, `ticks.by_namespace.<ns>.active/.queued/.cap` |
| 5 | cooldown expired but unscheduled | `ticks.cooldown_expired_unscheduled` |
| 6 | tick duration p50/p90/p99 | `tick_duration_ms.count`, `.window`, `.p50`, `.p90`, `.p99` |
| 7 | gateway drain-503 count | `gateway.drain_503` |
| 8 | zero-output `committed` ticks | `outcomes.zero_output_committed` |

**Honesty rule (load-bearing):** every block carries `available` — `true` when
the number came from a real query or counter, `false` when its real source is
absent or a query failed. An unsourced block is reported as
`{"available": false, "reason": "<what is missing>"}` and NEVER as a
fabricated number, and the top-level `sources` map names the query/counter (or
the gap) behind every block. A `0` is only ever emitted because a real query
returned it; `tick_duration_ms` reports `p50`/`p90`/`p99` as JSON `null` (not
`0`) when the window holds no completed tick. **Do not treat `0` as "unknown" —
read `available` and `sources` first.**

**Window:** the windowed blocks (`spawns`, `tick_duration_ms`, `gateway`,
`outcomes`) look back **24h** (`tick_duration_ms.window` / `spawns.window` echo
the label). `nudges` is all-time (persisted on `ticks.nudge_count`), and
`deferrals` counts **since daemon boot** (in-memory counters, reset by a
restart — that reset is why `by_reason` only exists while a scheduler Loop is
attached). Every windowed predicate compares with SQLite `julianday()` because
`ticks.spawned_at`/`completed_at` are RFC3339 text that the fleet writes in
BOTH UTC (`...Z`) and local-offset (`...-05:00`) form — a raw string
comparison would silently drop rows.

**Percentile definition:** nearest-rank on the ascending sample of
`completed_at - spawned_at` durations in milliseconds —
`idx = ceil(pct/100 * n) - 1`, clamped to `[0, n-1]`, evaluated with integer
arithmetic (`(pct*n + 99) / 100`).

**Query params:** none. **Request body:** none. Read-only: no state is
mutated, no migration runs, and the endpoint echoes no config secrets.

**Response 200** (real capture, 2026-09-18, from a simulated fixture on a temp
DB — a quiesced fleet, so `ticks.active` is 0; `sources` abbreviated here, the
daemon returns the full text):

```json
{
  "generated_at": "2026-09-18T10:07:46Z",
  "uptime_s": 6,
  "sources": {"spawns": "ticks table, rows with spawned_at inside the window ...",
              "deferrals": "Loop.AdmissionCounters() — per-process SCHED-GAP-155 admission counters ...",
              "nudges": "ticks table, SUM(nudge_count) grouped by orphan_reason ...",
              "ticks": "ticks table: active = COUNT(status='running') ...",
              "tick_duration_ms": "ticks table: ROUND((julianday(completed_at) - julianday(spawned_at)) * 86400000) ...",
              "gateway": "ticks table: rows spawned inside the window whose error text matches the harness drain class ...",
              "outcomes": "ticks table: rows spawned inside the window with outcome='committed' AND commits=0 ..."},
  "spawns": {"available": true, "window": "24h", "total": 113,
             "by_namespace": {"-": 113},
             "by_outcome": {"committed": 0, "dry_run": 0, "failed": 0, "timeout": 0}},
  "deferrals": {"available": true,
                "by_reason": {"ok": 10, "cap": 2, "load_gate": 0, "cooldown": 0,
                              "tasks_no_work": 0, "board_unowned": 0, "budget": 0,
                              "tasks_deferred": 0},
                "admitted_by_namespace": {"-": 10}, "passes": 1},
  "nudges": {"available": true, "by_path": {}},
  "ticks": {"available": true, "active": 0, "queued": 0, "global_cap": 10,
            "by_namespace": {}, "cooldown_expired_unscheduled": 12},
  "tick_duration_ms": {"count": 113, "window": "24h", "p50": 0, "p90": 1000, "p99": 1000},
  "gateway": {"available": true, "drain_503": 0, "window": "24h"},
  "outcomes": {"available": true, "zero_output_committed": 0, "window": "24h"}
}
```

| Field | Type | Meaning |
|-------|------|---------|
| `generated_at` | string | RFC3339 UTC timestamp of this response |
| `uptime_s` | int | Seconds since the daemon's API server was constructed |
| `sources` | object | One entry per block naming the exact query/counter behind it (or the gap) |
| `spawns.available` | bool | `false` + `reason` when the ticks query failed |
| `spawns.total` | int | Tick rows spawned inside the window (any status, including not-yet-terminal ones) |
| `spawns.by_namespace` | object | Rows per `projects.namespace_id`; key `"-"` = project row missing or namespace unset |
| `spawns.by_outcome` | object | Always carries all four CHECK-constraint values; a `NULL` outcome (never terminal) is counted in `total` only |
| `deferrals.by_reason` | object | Admission-decision counters per reason (`ok`, `cap`, `load_gate`, `cooldown`, `tasks_no_work`, `board_unowned`, `budget`, `tasks_deferred`); every reason is present, `0` = never seen this process |
| `deferrals.admitted_by_namespace` | object | Admitted-tick totals per namespace (key `"-"` = namespace unset) |
| `deferrals.passes` | int | Evaluation passes the admission emitter ran in |
| `nudges.by_path` | object | Orphan re-nudges per drop path (`drain_timeout`, `startup_reap`, `zombie_reap`, `unknown`) — all-time |
| `ticks.active` | int | Ticks with `status='running'` — the same number `/api/v1/status` serves as `active_ticks` |
| `ticks.queued` | int | Ticks with `status='queued'` (enqueued, not yet spawned) |
| `ticks.global_cap` | int | `max_concurrent` from the resolved-config snapshot — the same field `/api/v1/config` serves; `0` = no value in this process |
| `ticks.by_namespace.<ns>.active` / `.queued` | int | Live running/queued ticks of that namespace |
| `ticks.by_namespace.<ns>.cap` | int | `namespaces.max_concurrent`; **`0` = unlimited** (the global cap still applies) |
| `ticks.cooldown_expired_unscheduled` | int | Enabled projects with no running AND no queued tick whose wall-clock cooldown has elapsed (bump-aware). Mirror of the packer's wall-clock gate; blackout windows, tasks-mode pacing and `cooldown_s=0` dynamic intervals are not modelled, so it can overcount slightly |
| `tick_duration_ms.count` | int | Sample size (ticks completed inside the window with both timestamps) |
| `tick_duration_ms.window` | string | Always `"24h"` |
| `tick_duration_ms.p50` / `.p90` / `.p99` | int \| null | Nearest-rank duration percentiles in ms; `null` when `count == 0` |
| `gateway.drain_503` | int | Ticks whose `error` text matches the drain class (`%503%` or `%draining%`) in the window. The in-memory `gateway_errors` counter on `/api/v1/status` counts ALL transient gateway failures and cannot classify drains, so it is deliberately not the source |
| `outcomes.zero_output_committed` | int | Ticks with `outcome='committed'` AND `commits=0` in the window. NOT "a committed outcome with nothing committed": while `outcome` restates the tick status (SCHED-GAP-1652), this is the NORMAL row shape — 2,533 of 3,717 ticks in the 2026-09-20→27 window — and 27% of those had in fact committed. Read it as "commit count not a positive number", never as evidence of an empty tick |

**Errors:** 405 `{"error":"GET only"}` on non-GET. A block whose query fails is
reported in-band as `available:false` — the endpoint itself still answers 200,
because a dead source is a metric to report, not a request error.

```bash
curl -s http://127.0.0.1:9090/api/v1/metrics | jq '{active: .ticks.active, queued: .ticks.queued, caps: .ticks.by_namespace}'
curl -s http://127.0.0.1:9090/api/v1/metrics | jq '.deferrals.by_reason | to_entries | map(select(.value > 0))'
curl -s http://127.0.0.1:9090/api/v1/metrics | jq '.sources'   # what backs each number
```

### GET /api/v1/cadence

**Purpose:** configured vs achieved starts/day per lane over the trailing
seven-day window (SOL-CADENCE / SCHED-GAP-1668). A lane's *configured* rate is
resolved from its explicit `target_runs_per_day` override, else derived from its
durable cooldown pin (`86400 / cooldown_pin_s`); *achieved* is the count of
ticks that actually spawned inside the window, divided by the window length.
Deliberately a separate read from `/api/v1/projects`: this costs one project
list plus one aggregate, and nothing about a lane's cadence belongs on the
latency-sensitive pick path.

**Target resolution order** (first match wins — `database.EffectiveCadenceTarget`):

| Stored `target_runs_per_day` | Stored `cooldown_pin_s` | `target_source` | Served `target_runs_per_day` |
|---|---|---|---|
| explicit `> 0` | any | `override` | that value |
| explicit `0` | any | `disabled` | `null` |
| `NULL` | `> 0` | `cooldown_pin` | `86400 / cooldown_pin_s` |
| `NULL` | absent / `0` | `none` | `null` |

**`target_source` vocabulary** (the wire tokens, with the prose name that reads them):

| Token | Name | Meaning |
|-------|------|---------|
| `override` | explicit override | The operator set `target_runs_per_day` on the lane; that number IS the target |
| `cooldown_pin` | durable cooldown pin | No override; the target is derived from the lane's own stored `cooldown_pin_s` (`86400 / pin`) |
| `disabled` | disabled | A declared opt-out: `target_runs_per_day` is explicitly `0`. This is a cadence OPINION, not `projects.enabled = 0` — a disabled lane still appears in this list |
| `none` | none | No override and no pin: the lane has no cadence opinion at all |

`target_runs_per_day` is JSON `null` exactly when `target_source` is `disabled`
or `none`. The NULL carries its reason in the sibling token, and no interval is
fabricated for a lane that never declared one.

**Response 200** — `{"cadence": [ ... ]}`, one row per project row (enabled and
disabled alike, ordered by `name`):

```json
{
  "cadence": [
    {
      "name": "9router-foreman",
      "target_runs_per_day": 4,
      "target_source": "cooldown_pin",
      "achieved_runs_per_day": 3.142857142857143,
      "window_days": 7,
      "target_deficit_per_day": 0.8571428571428572
    }
  ]
}
```

| Field | Type | Meaning |
|-------|------|---------|
| `cadence` | array | One row per stored project row — enabled AND disabled lanes. Empty `[]` (never `null`) only when the fleet has no projects |
| `cadence[].name` | string | Lane name — the join key against `/api/v1/projects` |
| `cadence[].target_runs_per_day` | number \| null | Configured starts/day; `null` when `target_source` is `disabled` or `none` |
| `cadence[].target_source` | string | `override`, `cooldown_pin`, `tasks_board`, `disabled` or `none` — see the vocabulary table above |
| `cadence[].admission_governor` | string | `cooldown_pin` when wall-clock cooldown paces admission; `tasks_board` when board-driven admission governs the lane |
| `cadence[].achieved_runs_per_day` | number | Ticks whose `spawned_at` is set and falls inside the trailing window, divided by `window_days`. A spawned tick counts whether it later completed, failed or timed out |
| `cadence[].window_days` | int | Always `7` — the window length, repeated on every row so a row is self-describing |
| `cadence[].target_deficit_per_day` | number | `max(0, target − achieved)` for `cooldown_pin` rows; `0` with `target_runs_per_day: null` and `target_source: tasks_board` because board-driven admission has no cooldown-derived delivery target |

A `tasks_board` row is governed by `admission_mode=tasks` and an owned board (`tasksAdmissionDue`), not by its stored cooldown pin while dispatchable board work exists. Do not interpret its zero deficit as measured delivery or use it in a cooldown-based "lanes behind" ranking. Shared-board task lanes remain `cooldown_pin` because their board-ownership waiver does not apply.

**Errors:** 405 `{"error":"method not allowed"}` with `Allow: GET` on any
non-GET; 504 `{"error":"deadline exceeded","helper":"cadence","detail":…}` when
the per-request read budget trips (`--api-read-timeout`, SCHED-GAP-1575-B);
500 with the store's error text if the project list or the spawn aggregate
fails.

```bash
curl -s http://127.0.0.1:9090/api/v1/cadence | jq '.cadence | map(select(.target_deficit_per_day > 0))'
curl -s http://127.0.0.1:9090/api/v1/cadence | jq '[.cadence[].target_source] | group_by(.) | map({source: .[0], lanes: length})'
```

## 11. Feature usage (SCHED-GAP-131)

Two read-only endpoints make "which mechanisms actually fire" queryable instead
of archaeology — the data behind the dead-feature reaper. Counters are kept
in-memory and flushed to the `feature_usage` table on every read and on the
30s health tick, so a feature used this process can never be reported "never
used" and the stamps survive restarts.

### GET /api/v1/features

**Purpose:** Every tracked mechanism with its live use count and first/last
used timestamps, plus the current admission-mode row gauge.

**Response 200:**

```json
{
  "features": [
    {"feature": "bump_arming", "description": "SCHED-GAP-107 task bump armed (BumpProject set bump_active=1)", "use_count": 0, "first_used_at": "", "last_used_at": ""},
    {"feature": "wave_ticks", "description": "a tick dispatched into a wave-enabled namespace (S12 wave scheduling)", "use_count": 0, "first_used_at": "", "last_used_at": ""},
    {"feature": "admission_mode", "description": "a tasks-mode lane admitted via the SCHED-GAP-124 board-work waiver", "use_count": 0, "first_used_at": "", "last_used_at": ""},
    {"feature": "load_gate_deferrals", "description": "the SCHED-GAP-125 load-average gate deferred a spawn", "use_count": 0, "first_used_at": "", "last_used_at": ""},
    {"feature": "dedupe_suppressions", "description": "a duplicate spawn suppressed (SCHED-GAP-030/103)", "use_count": 0, "first_used_at": "", "last_used_at": ""}
  ],
  "admission_mode_rows": {"projects_tasks": 0, "namespaces_tasks": 0},
  "prune_weeks": 8
}
```

| Field | Type | Meaning |
|-------|------|---------|
| `features[]` | array | All five mechanisms, always present, in canonical order. `use_count` is the persisted total; `first_used_at`/`last_used_at` are RFC3339 UTC (`""` = never used) |
| `features[].description` | string | What "use" means for that mechanism |
| `admission_mode_rows.projects_tasks` | int | Projects currently configured with `admission_mode='tasks'` |
| `admission_mode_rows.namespaces_tasks` | int | Namespaces currently configured with `admission_mode='tasks'` |
| `prune_weeks` | int | The configured prune window (the default for `prune-candidates`) |

### GET /api/v1/features/prune-candidates

**Purpose:** The reaper's report — every mechanism whose last proven use is
older than the window (or that never fired). **Flag only: nothing is
auto-deleted.**

**Query:** `?weeks=N` overrides the window (default `--feature-prune-weeks`,
8; non-positive/unparseable values fall back to the default).

**Response 200:**

```json
{
  "prune_weeks": 8,
  "cutoff": "2026-08-03T00:00:00Z",
  "candidates": [
    {"feature": "bump_arming", "use_count": 0, "first_used_at": "", "last_used_at": ""}
  ]
}
```

| Field | Type | Meaning |
|-------|------|---------|
| `cutoff` | string | RFC3339 UTC — a feature is listed when `last_used_at == ""` or `last_used_at < cutoff` |
| `candidates[]` | array | The flagged features (empty `[]`, never `null`) |

**Errors:** 405 `{"error":"GET only"}` on non-GET.

```bash
curl -s http://127.0.0.1:9090/api/v1/features | jq '.features | map({feature, use_count, last_used_at})'
curl -s http://127.0.0.1:9090/api/v1/features/prune-candidates?weeks=8 | jq '.candidates'
```

### GET /api/v1/cooldown/residue

**Purpose:** The cooldown-pin residue detector (SCHED-GAP-1670) — every
ENABLED lane whose live `cooldown_s` sits strictly BELOW its own stored
operator pin (`cooldown_pin_s`): the "wake residue, NOT intent" class.
**Read-only by contract: this endpoint never mutates.** Reconciliation
happens on the pin write paths (a fleet.toml import with an equal-or-higher
value, or the API PUT `cooldown_pin_s`, both of which snap the live value up
to the pin); the mutating `fleet-cooldown-policy.py --apply` stays outside
the scheduler on purpose. The loop's daily residue report (event component
`cooldown-residue`) reads the same data.

**Response 200:**

```json
{
  "residue": [
    {"name": "python-audit-lint", "cooldown_s": 900, "pin_s": 86400, "pin_by": "fleet-toml-import"}
  ],
  "count": 1
}
```

| Field | Type | Meaning |
|-------|------|---------|
| `residue[]` | array | Lanes with `cooldown_pin_s > cooldown_s`, ordered by name (empty `[]`, never `null`) |
| `residue[].pin_by` | string | Pin provenance — `fleet-toml-import` or `api` |
| `count` | int | Number of residue lanes |

**Errors:** 405 `{"error":"GET only"}` on non-GET.

```bash
curl -s http://127.0.0.1:9090/api/v1/cooldown/residue | jq '.residue'
```

## 12. Fleet-wide control

All three take no body. They mutate the live loop — use with care (pausing
stops the entire fleet; running ticks finish, new spawns stop).

### POST /api/v1/evaluate

**Purpose:** Force an evaluation cycle now (also triggered on startup,
slot-freed debounce, and the 5-min eval-stall watchdog, GAP-042).

**Response 200:** `{"status":"evaluation triggered"}`. **Errors:** 405
`{"error":"POST only"}` on non-POST.

### POST /api/v1/pause

**Purpose:** Pause the scheduler loop — stops NEW spawns fleet-wide.

**Auth:** operator credential (mutating route, SCHED-GAP-1602). The daemon accepts only the token it
loaded from its own `EnvironmentFile` (`SCHEDULER_OPERATOR_TOKEN`).

**Response 200:** `{"status":"paused"}`. **Errors:** 401 `operator credential required for mutations`
(no header) · 401 `invalid operator credential` (wrong value — `API_SERVER_KEY` from `~/.hermes/.env`
is the GATEWAY key and is refused here, SCHED-GAP-1756) · 503 no operator credential configured
daemon-side · 405 on non-POST.

### POST /api/v1/resume

**Purpose:** Resume the scheduler loop.

**Auth:** operator credential, same gate as pause.

**Response 200:** `{"status":"resumed"}`. **Errors:** same as pause — and a 401 here means the fleet is
STILL PAUSED, so the status code must be checked rather than the call's exit status.

```bash
curl -s -X POST http://127.0.0.1:9090/api/v1/evaluate
# {"status":"evaluation triggered"}
curl -s -X POST http://127.0.0.1:9090/api/v1/pause \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN"
# {"status":"paused"}
curl -s -X POST http://127.0.0.1:9090/api/v1/resume \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN"
# {"status":"resumed"}
```

Verify the loop is back after resume: `curl -s http://127.0.0.1:9090/api/v1/health`.

## 13. OpenAPI spec

### GET /api/v1/openapi.json

**Purpose:** The machine-readable OpenAPI 3.0.3 document describing this API
(generated from the `openapiSpec` constant in `internal/api/server_helpers.go`).

**Response 200:** `application/json` OpenAPI document. **Errors:** 405 on non-GET.

The document's contract, generation rule and parity guards: [docs/reference/openapi.md](reference/openapi.md). Generating a typed CLI / MCP server from it: [docs/reference/muster-consumer.md](reference/muster-consumer.md) (muster).

```bash
curl -s http://127.0.0.1:9090/api/v1/openapi.json | jq '.info, (.paths | keys)'
```

## 14. Federation peer registry (REMOTE-003)

The per-scheduler LOCAL registry of federation peers (docs/remote-spec.md §2):
one row per peer in this scheduler's own database — no shared store, no
broker. **Every route in this section is operator-token gated** (the same
SCHED-GAP-1602 gate as every mutating route; the GET is gated too — the peer
list is fleet topology, not public read material). With no credential
configured the surface fails CLOSED: 503.

The section also carries the REMOTE-006 **durable event slices** —
`GET /api/v1/peers/events` (fleet-wide) and `GET /api/v1/peers/{id}/events`
(one scheduler) — the last-seen event, replay high-water mark and counted
dedupe drops this instance actually received. They are read-only federation
state behind the same operator credential (see "Event slices" below).

**Rendering law:** a peer with no heartbeat within the freshness window
(`--peer-freshness-window`, default 180s; env
`SCHEDULER_PEER_FRESHNESS_WINDOW`) is **STALE with its `last_contact`
timestamp — never "down"**. `stale` is a boolean; `last_contact` is always
present (`""` = never heartbeated). There is no "down" state anywhere in this
surface.

### POST /api/v1/peers

**Purpose:** register or refresh a peer (upsert keyed by `id`). A
re-registration refreshes identity only — it never fabricates liveness;
only a heartbeat stamps `last_contact`.

**Request body:** `{"id": "...", "url": "...", "version": "...", "capabilities": "..."}`
(`id` required; the rest may be empty).

**Response 200:** `{"status": "registered", "id": ..., "url": ..., "version": ...}`.
**Errors:** 400 invalid body / missing id · 401 bad credential · 503 no credential.

```bash
curl -s -X POST http://127.0.0.1:9090/api/v1/peers \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"id":"kara","url":"http://kara:9090","version":"v1.3.0","capabilities":"control,query"}'
```

### GET /api/v1/peers

**Purpose:** list every registered peer with freshness computed at read time.

**Response 200:** `{"peers": [{"id","url","last_contact","stale","version"}, ...], "count": N}`.
**Errors:** 401 bad credential · 503 no credential.

```bash
curl -s http://127.0.0.1:9090/api/v1/peers -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN" | jq
```

### POST /api/v1/peers/{id}/heartbeat

**Purpose:** liveness ping — stamps the peer's `last_contact` to now.

**Response 200:** `{"status": "heartbeat", "id": ...}`.
**Errors:** 404 unknown peer (heartbeat does NOT auto-register) · 401 bad
credential · 503 no credential.

```bash
curl -s -X POST http://127.0.0.1:9090/api/v1/peers/kara/heartbeat \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN"
```

### Event slices — durable per-scheduler state (REMOTE-006)

The registry above answers *who* is in the federation; these two routes answer
*what this scheduler has actually received from them* — the last-seen event, the
replay high-water mark and the counted duplicate frames. The state is durable
(the `remote_events` / `remote_events_stats` tables), so the answer survives a
daemon restart and is the same slice a replay would resume from
(docs/federation-query-spec.md §2 envelope, §8 idempotent ingest).

**Both routes are operator-token gated**, including the GETs: this is remote
fleet payload, not public read material, so it follows the anti-enumeration
posture of `GET /api/v1/peers` rather than the read-open rule in §0. With no
credential configured the surface fails CLOSED (503); a missing or wrong
credential is 401 (`operator credential required for mutations` /
`invalid operator credential`). Non-GET methods on the subtree are 405
`GET only`.

Two routes, one payload shape:

| Route | Scope | `scheduler_id` in the body |
|-------|-------|----------------------------|
| `GET /api/v1/peers/events` | every scheduler this instance has ingested from | literal `"*"` |
| `GET /api/v1/peers/{id}/events` | one registered scheduler | the `{id}` from the path |

**Payload shape (both routes, always these four keys):**

| Field | Type | Meaning |
|-------|------|---------|
| `scheduler_id` | string | whose slice this is — the peer id, or `"*"` for the fleet-wide route |
| `last_event` | object \| null | the most recently **ingested** event from that scheduler (`ORDER BY ingested_at DESC, event_id DESC LIMIT 1`), projecting the full envelope: `{scheduler_id, event_id, kind, project, tick_id, status, ts, topic, pattern, ingested_at, source}` with `source` ∈ `live` / `replay` / `replayed-live` |
| `last_event_id` | string | the peer's replay high-water mark. Monotone: it only moves **forward**, so a late or out-of-order frame can never pull it backward and a reconnect cannot re-deliver a covered interval |
| `dedupe_drops` | integer | durable count of duplicate frames the store refused (idempotency key = `scheduler_id` + `event_id`), cumulative per scheduler |

**Empty-state rule — `last_event: null` when empty, NEVER omitted.** A
scheduler that has never delivered an event renders `"last_event": null`: the
key is always present with an explicit `null`, never dropped from the object,
never an empty `{}` and never a placeholder event with blank fields. Consumers
may therefore branch on `last_event === null` without a key-presence check. The
companion empties are typed, not null: `last_event_id` is the empty **string**
`""` when no replayable event has been seen, and `dedupe_drops` is `0`, never
`null`.

The slice never fabricates liveness and never mutates a peer: reading it does
not touch `last_contact`, the registry row, or freshness (`stale` stays the
registry's verdict — see the rendering law above).

### GET /api/v1/peers/events

**Purpose:** the fleet-wide slice — union state across every scheduler whose
events this instance stores.

**Response 200:** `{"scheduler_id": "*", "last_event": {...} | null,
"last_event_id": "...", "dedupe_drops": N}` — `scheduler_id` is always the
literal `"*"` on this route.

**Errors:** 401 missing/invalid credential · 503 no credential configured ·
405 non-GET.

```bash
curl -s http://127.0.0.1:9090/api/v1/peers/events \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN" | jq
```

**Fixed 2026-10-22 (SCHED-GAP-1750): the aggregate route answers the slice.**
Two defects stacked here before: the subtree dispatcher derived the peer id
`"events"` from the aggregate path (TrimSuffix has nothing to strip when
`rest == "events"`) and answered 404 `unknown peer: events`, and a masked
500 lay behind that from `RemoteLastEventID("")`. Both are fixed: the
aggregate path dispatches explicitly to the all-schedulers read
(`scheduler_id: "*"`, global `last_event`, MAX over the marks, summed
`dedupe_drops`) and `RemoteLastEventID` / `RemoteLastEvent` treat `""` as
the aggregate — exactly the payload shape tabulated above. The per-scheduler
route below is unaffected.

### GET /api/v1/peers/{id}/events

**Purpose:** the durable event slice for ONE registered scheduler.

**Response 200** (populated — real daemon response, peer `kara` having sent
`evt-0007` and dropped 3 duplicates):

```json
{
  "scheduler_id": "kara",
  "last_event": {
    "scheduler_id": "kara",
    "event_id": "evt-0007",
    "kind": "tick.completed",
    "project": "helios",
    "tick_id": "1841",
    "status": "ok",
    "ts": "2026-10-19T19:40:00Z",
    "topic": "board.events",
    "pattern": "board.>",
    "ingested_at": "2026-10-19T19:40:03Z",
    "source": "live"
  },
  "last_event_id": "evt-0007",
  "dedupe_drops": 3
}
```

**Response 200** (empty — registered peer that has never sent an event; note the
`null` is present, not omitted):

```json
{
  "scheduler_id": "kara",
  "last_event": null,
  "last_event_id": "",
  "dedupe_drops": 0
}
```

**Errors:** **404** unknown id — `{"error":"unknown peer: <id>"}`; the slice does
NOT auto-register, exactly like the heartbeat route (register the peer with
`POST /api/v1/peers` first) · 401 missing/invalid credential · 503 no credential
configured · 405 non-GET.

```bash
curl -s http://127.0.0.1:9090/api/v1/peers/kara/events \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN" | jq
```

## 15. Federation query (REMOTE-008)

The READ half of federation (docs/federation-query-spec.md §2 + §3 HTTP row):
another scheduler asks this one a question and gets an answer identical in
shape no matter how the question travelled. **Every route in this section is
operator-token gated** (the same SCHED-GAP-1602 gate as the peers registry;
spec §4 auth posture). With no credential configured the surface fails
CLOSED: 503. Every answered query — allowed AND refused — writes one local
audit row (`component=api.federation`): reads are observable, not silently
free.

The operator credential comes from `SCHEDULER_OPERATOR_TOKEN` (env) or
`[api].operator_token` (config). The federation bus also needs
`CRIER_AUTH_TOKEN` set in the daemon unit's `EnvironmentFile` for relay auth.
The deny-all allow list lives in the `[federation]` config layer
(`[federation.allow."*"] ops = [...]`, plus one row per specific caller
with its own tool-to-ops mapping).

The six ops (§2.3) reuse the daemon's OWN read paths — a federation query
never invents an aggregation the peer could not answer about itself:

| op | args | reuses |
|---|---|---|
| `peer.status` | — | `/api/v1/health` payload fields |
| `fleet.status` | — | `/api/v1/status` summary + peer registry count |
| `projects.list` | `filter` | `GET /api/v1/projects` (database.ListProjects) |
| `queue.get` | — | `GET /api/v1/queue` (GAP-054 urgency ordering) |
| `ticks.list` | `since`, `limit` | `GET /api/v1/ticks` (listTicks) |
| `events.list` | `since`, `limit`, `severity` | `GET /api/v1/events` (listEvents) |

**Two-plane caller identity (SCHED-GAP-1740).** Each federation transport
carries its OWN caller identity, so the same peer id resolves differently per
plane:

| Plane | Transport | Caller identity |
|---|---|---|
| CLI | crier bus topic `fed.query.<peer>` (`scheduler-query <peer> <op>`) | `bus:transport` (the bus adapter identity; distinct from target peer id) |
| HTTP | `POST /api/v1/federation/query` on the peer | authenticated operator identity, normally `operator:token` (`X-Operator-Token`) |
| MCP | `fed_peer_status` / `fed_query` … tools | `mcp:auth-token` (MCP auth-mode identity) |

The transport selects a destination; the authenticated caller identity is evaluated separately. A peer allowed for `bus:transport` can still be refused (`op_not_allowed`) for `operator:token` or `mcp:auth-token` until that identity is allowed in the `[federation]` per-caller policy. The allow-list judges one authenticated/transport-derived identity per request, never all identities at once.

### POST /api/v1/federation/query

**Request body (§2.1):** `{"op": "...", "args": {...}, "corr_id": "...",
"budget_ms": 10000, "want": "answer"}` — `op` and `corr_id` REQUIRED
(named refusals `missing_op`/`missing_corr_id` otherwise); `budget_ms`
absent = peer default (clamped to a 30s cap); `want` absent = `"answer"`.

**Response 200 (§2.2):** `{"corr_id": echoed, "op": echoed, "peer": "<this
scheduler_id>", "status": "ok|partial|stale", "as_of": "<RFC3339 UTC>",
"age_ms": 0, "data": {...}, "gaps": [], "error": null, "contract":
"1.0.0"}`. Invariants: `peer` always names THIS scheduler; empty `data` is
`[]`/`{}` — never null; `status="stale"` is a first-class answer (the
peer's own last self-observation older than its freshness window), never
conflated with `error`.

**Idempotent replay (§2.5):** `(caller, corr_id, op)` → the reply for 5
minutes — a retried query returns the IDENTICAL body (as_of included).
**Errors (HTTP 400, envelope `status="error"`):** `unknown_op` (message
names the supported ops) · `missing_op` · `missing_corr_id` ·
`bad_request`. **504:** `deadline_exceeded` inside the same envelope when
the read blows the caller-clamped budget. **403 (REMOTE-013 read policy,
spec §4):** `op_not_allowed` inside the same envelope when the op is not
published for the caller — reads are scoped, not open: the per-caller
allow-list lives in the `[federation]` config layer
(`[federation.allow."*"] ops = [...]`, plus one row per specific caller
id; a caller's own row wins over `*`; empty/absent = deny-all, every read
refused until the operator publishes ops), and the refusal — like every
answered query — writes an `api.federation` audit row.

```bash
curl -s -X POST http://127.0.0.1:9090/api/v1/federation/query \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"op":"queue.get","corr_id":"q-42","want":"answer"}'
```

**The aggregate (`op: "fleet.aggregate"`, REMOTE-012, spec §5):** the
primary's fan-out of the SAME envelope over every peer in the local
registry, merged by the §5 rules — ok blocks merge per peer; any
`partial`/`error`/timeout becomes a named gap and the aggregate's status
drops to `partial`; every known peer appears as a row with its OWN status
(a silent peer is `status:"error" code:"timeout"` with `stale` +
`last_contact`, never an omitted row, never "down"; the primary's own
answer is the `self:true` row). Address it through this same route with
`args.op` naming the read op to fan out — the remaining `args` members
pass through to every leg verbatim. Bounded fan-out (8 legs in flight,
per-peer deadlines under `budget_ms`); one hanging peer can never hold the
answer past its budget. An all-peers-silent fleet STILL answers (every row
degraded, gaps named) — an empty aggregate is a bug. Replayed like any op
(`(caller, corr_id, op)`); refusal arms (`bad_request` for a missing
`args.op`, `unknown_op` for one outside the catalogue) map to the same
HTTP ladder. The catalogue stays the six §2.3 ops: a PEER is never asked
to aggregate (spec §7) — `scheduler-query --all` delegates here.

```bash
curl -s -X POST http://127.0.0.1:9090/api/v1/federation/query \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"op":"fleet.aggregate","corr_id":"agg-7","args":{"op":"queue.get"}}'
```

### GET /api/v1/federation/catalogue

**Response 200:** `{"peer": "<this scheduler_id>", "contract": "1.0.0",
"ops": [{"op", "args", "description", "owner"}, ...], "count": 6}`.
**Errors:** 401 bad credential · 503 no credential.

```bash
curl -s http://127.0.0.1:9090/api/v1/federation/catalogue \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN" | jq
```

## 16. Observatory (SCHED-GAP-1592)

Live graphs over the tick history: tick rate, namespace allocation, failure
heatmap. The dashboard page is `/observatory`; both API routes are read-only
and serve the SAME snapshot the page renders.

### GET /api/v1/observatory

One Observatory snapshot as JSON. Query params:

- `window` — seconds, or shorthand `1h` / `6h` (default) / `24h` / `7d`
- `namespace` — namespace id filter; absent = all namespaces

**Response 200:** one snapshot object:
`{generated_at, window, window_label, namespace, window_start,
rate:[{bucket_start, spawned, completed, failed, timeout}],
allocation:[{namespace, label, weight, enabled, lanes, ticks, share_pct,
cost_usd, avg_seconds}],
heatmap:[{namespace, label, failed, timeout, completed, total, fail_pct}],
totals:{spawned, completed, failed, timeout, running, failed_pct, cost_usd,
tokens_in, tokens_out, ticks_per_hour}}`.

Semantics: the failure rate counts `failed + timeout` over terminal ticks
(completed + failed + timeout + deferred); a namespace with zero terminal
ticks carries `total: 0` — the page renders "no data", never 0% healthy.
Unassigned projects render under `namespace: "unassigned"`. Shares sum to
100 over the rendered (filtered) pie.

**Errors:** 405 non-GET · 500 collect failure (error body names the step) ·
503 no collector configured (fail-closed).

```bash
curl -s "http://127.0.0.1:9090/api/v1/observatory?window=24h" | jq
```

### GET /api/v1/observatory/stream

SSE stream of snapshots recomputed every 10 seconds for the query's filter.
Framing: `data: <snapshot JSON>` per frame; a `: heartbeat` comment while the
connection is quiet; `: error collect: <reason>` comments when the collector
fails — NEVER a fabricated snapshot in place of a failure. The first frame
is emitted immediately on connect.

```bash
curl -sN "http://127.0.0.1:9090/api/v1/observatory/stream?window=1h"
```

## 17. Gateway availability losses (SCHED-GAP-1654)

### GET /api/v1/gateway-errors

Ticks that were **not run** because the gateway refused them, over a fixed
24-hour window, split by error class and by lane. Built for the 2026-09-27
03:00 incident (SCHED-GAP-1644), where the gateway logged nothing for two
hours and the scheduler could not say how many ticks the gateway had cost.

| Class | Meaning |
|-------|---------|
| `unavailable_503` | The endpoint answered HTTP 503 — on this fleet overwhelmingly the drain response ("Gateway is draining"), i.e. a gateway restart or a saturated handler |
| `rate_limited_429` | The endpoint answered HTTP 429 — the request was refused for pacing and never reached a model |
| `connection_refused` | No HTTP response at all: the dial was refused (dead listener / restarted box) |

Classification is one function in the spawn path
(`scheduler.ClassifyGatewayError`); a 401/403 stays the terminal auth
rejection (GAP-035), and any other failure — 5xx that is not 503, a per-turn
stall, our own tick deadline — keeps its own classification and is **never**
counted here. One event per tick is written at the terminal spawn site
(component `gateway_availability`, details carry `event_type:
"gateway_error"`, `error_class`, `project`, `tick_id` and an RFC3339
`timestamp`), including the refused-dial shape that lands as a SCHED-GAP-203
deferral rather than a drop — so the surface counts lost *work*, not failed
*requests*.

**Response (200):**

```json
{
  "generated_at": "2026-10-10T21:40:00Z",
  "window_hours": 24,
  "cutoff": "2026-10-09T21:40:00Z",
  "total": 12,
  "by_class": {"unavailable_503": 7, "rate_limited_429": 3, "connection_refused": 2},
  "by_project": [
    {"project": "lore-foreman", "total": 5, "by_class": {"unavailable_503": 5, "rate_limited_429": 0, "connection_refused": 0}}
  ]
}
```

Every class is present in `by_class` (and in each `by_project.by_class`)
even at `0`, so a consumer never has to distinguish "no losses" from a
missing field. `by_project` is ordered by `total` descending, then project
name ascending. An empty window is an honest zero with `"by_project": []`,
never `null`.

**Errors:** 405 non-GET · 500 DB failure (the error text is returned; the
surface never answers 200 with fabricated zeros).

```bash
curl -s "http://127.0.0.1:9090/api/v1/gateway-errors" | jq '.by_class'
```

To see the underlying rows (the same rows `/api/v1/events/stream` pushes
live):

```bash
curl -s "http://127.0.0.1:9090/api/v1/events?component=gateway_availability&limit=50" | jq '.events[].details'
```

AI agents read the same report through the MCP tool `gateway_errors` (`POST
/mcp`) — both surfaces are built by one aggregation
(`scheduler.BuildGatewayErrorsReport`), so the REST wire and the tool output
cannot disagree.

## 18. Lane relationship map (SCHED-GAP-1700)

A lane may be related to other lanes in ways the single `projects.parent`
column cannot express: it can carry **several parents and several children at
once**, and either endpoint may live in the **same namespace or a different
one**. This section documents that map.

**Reference/lookup only.** A link never changes a lane's admission mode,
cadence, cooldown, weight, priority, enabled flag or pick order. `lane_links`
(migration v70) is not read by the scheduling loop at all — writing an edge
cannot move work. The tests measure this directly: a lane's full row is
byte-identical before and after a link write, and no tick row appears.

This is also a DIFFERENT relation from `projects.parent` / `/api/v1/lanes/tree`:
that column is the one-parent nesting shape the tree resolves, this table is
the free-form association map. Neither is derived from the other.

### Link object

```json
{
  "parent_lane": "lore",
  "child_lane": "pulse",
  "parent_namespace": "lore",
  "child_namespace": "pulse",
  "cross_namespace": true,
  "note": "shared release train",
  "created_at": "2026-10-17T21:04:11Z",
  "created_by": "operator:token"
}
```

`parent_namespace` / `child_namespace` are read **live** from the lane rows, so
a lane moved between namespaces is reported honestly. The values recorded at
link time are used only when the lane row is gone (a purged lane leaves a
dangling link that still reads back). `cross_namespace` is derived, never
stored.

### GET /api/v1/links

List every edge, `parent_lane` then `child_lane` ascending. Optional filters,
ANDed:

| Parameter | Meaning |
|-----------|---------|
| `lane=X` | edges where `X` is EITHER endpoint |
| `parent=X` | edges whose parent is `X` (i.e. X's children) |
| `child=X` | edges whose child is `X` (i.e. X's parents) |
| `parent=X&child=Y` | the one exact edge |

```json
{"links": [<link>, ...], "count": 2, "lane": "lore"}
```

`links` is `[]`, never `null`.

```bash
curl -s "http://127.0.0.1:9090/api/v1/links?lane=lore" | jq '.count'
```

### POST /api/v1/links

Operator credential required (SCHED-GAP-1602; 401 unauthenticated, 503 when no
credential is configured).

```json
{"parent_lane": "lore", "child_lane": "pulse", "note": "shared release train"}
```

Namespaces are DERIVED from the lane rows — the daemon never accepts a
caller-supplied namespace, so a stored edge cannot claim a namespace the lane
never had.

- `201` → `{"link": {...}}`
- `400` `invalid_json` / `self_link` — malformed body, or the same lane named
  as both endpoints
- `404` `unknown_lane` — an endpoint does not name an existing lane (the
  message names it)
- `409` `cycle` — the edge would make a lane its own ancestor (the message
  names the lane that is already an ancestor)
- `409` `link_exists` — that exact edge is already recorded

```bash
curl -s -X POST http://127.0.0.1:9090/api/v1/links \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"parent_lane":"lore","child_lane":"pulse","note":"shared release train"}'
```

### DELETE /api/v1/links

`DELETE /api/v1/links?parent=X&child=Y`, operator credential required.

- `200` → `{"status": "deleted", "parent_lane": "X", "child_lane": "Y"}`
- `400` `invalid_request` — `parent` or `child` missing
- `404` `link_not_found` — no such edge (a delete that changed nothing never
  reports success)

```bash
curl -s -X DELETE "http://127.0.0.1:9090/api/v1/links?parent=lore&child=pulse" \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN"
```

### The three lookup questions, one call each

| Question | Request |
|----------|---------|
| Who are X's parents? | `GET /api/v1/links/parents?lane=X` |
| Who are X's children? | `GET /api/v1/links/children?lane=X` |
| Is Y an ancestor of X? | `GET /api/v1/links/ancestor?lane=X&ancestor=Y` |

None of them uses a name-suffix heuristic (`-qa`, `-pm`, `-sync`, `-dogfood`
inference plays no part here): the answer comes from recorded edges only.

**`GET /api/v1/links/parents?lane=X`**

```json
{"lane": "pulse", "parents": [<link>, ...], "count": 2}
```

**`GET /api/v1/links/children?lane=X`**

```json
{"lane": "lore", "children": [<link>, ...], "count": 2}
```

Both answer `400 invalid_request` without `lane`, and `404 unknown_lane` when
the lane row does not exist — a typo never silently returns "nothing found".

**`GET /api/v1/links/ancestors?lane=X`** and **`GET /api/v1/links/descendants?lane=X`**

The transitive closure, nearest hop first, each lane appearing once at its
shortest depth (name-ASC within a depth):

```json
{
  "lane": "pulse",
  "ancestors": [
    {"lane": "lore", "namespace": "lore", "depth": 1, "via_parent": "lore", "via_child": "pulse"},
    {"lane": "h3",   "namespace": "h3",   "depth": 2, "via_parent": "h3",   "via_child": "lore"}
  ],
  "count": 2
}
```

`descendants` has the identical node shape under its own key. The walk is
cycle-safe even on out-of-band data (a direct SQL cycle terminates with each
lane reported once), and bounded at 4096 hops.

**`GET /api/v1/links/ancestor?lane=X&ancestor=Y`**

```json
{"lane": "pulse", "ancestor": "h3", "is_ancestor": true, "path": ["h3", "lore", "pulse"], "hops": 2}
```

`path` is the witness chain (`[]` when `is_ancestor` is `false`, so a "no"
answer is as legible as a "yes"). A lane is never its own ancestor. `ancestor`
is required (`400 invalid_request`); the subject `lane` must exist
(`404 unknown_lane`).

The MCP read mirrors refuse an unknown subject lane instead of returning an
empty traversal or `is_ancestor: false`: `tools/call` answers JSON-RPC `-32000`
with a message prefixed `unknown_lane: unknown lane: <lane>`. The MCP message
carries the same named refusal class as REST; an unknown `ancestor` argument on
an existing subject remains a legitimate false reachability answer.

```bash
curl -s "http://127.0.0.1:9090/api/v1/links/ancestor?lane=pulse&ancestor=h3" | jq '.is_ancestor'
```

### Dashboard

`GET /projects/{name}` renders a **Lane Relationships** section listing the
lane's direct parents and direct children, each endpoint linked to its own
lane page, the namespace of every endpoint shown, a `cross-ns` marker on
cross-namespace edges and the link's note. The section states that the links
never alter scheduling, and an unlinked lane renders an explicit
"No parent or child references recorded for this lane." line.

### MCP tools

Five tools mirror this surface through the SAME `internal/database/links.go`
functions, so the two answers cannot disagree:

| Tool | Mirrors |
|------|---------|
| `lane_links_list` | `GET /api/v1/links` |
| `lane_link_add` | `POST /api/v1/links` (operator credential required) |
| `lane_link_remove` | `DELETE /api/v1/links` (operator credential required) |
| `lane_relations` | the four traversal reads (`direction=parents\|children\|ancestors\|descendants`) |
| `lane_is_ancestor` | `GET /api/v1/links/ancestor` |

The two writes are classified mutating in `internal/mcp/auth.go`, so the MCP
gate refuses them exactly as the REST gate does; the three reads are open like
every other introspection tool. An edge recorded over MCP is attributed to
`mcp` in `created_by` (the tool context carries no operator identity).

Every write — REST or MCP — goes through the operator gate, and an edge is
additive: the map never mutates a lane row.

## 19. Agent registry + targeted tick dispatch (SCHED-GAP-1665)

The scheduler already knows how to hand a lane's tick to a NAMED agent over the
Crier bus (`docs/dispatch-spec.md`): the lane declares its execution target in
`dispatch-targets.jsonl`, and the dispatch leg fails a tick loudly when that
agent is unreachable. What was missing is the INVENTORY — which agents exist,
what each one can do, and where it is reachable — and a way to target ONE tick
at a chosen agent without editing the lane's routing.

Both are additive. An empty registry changes no routing decision, and a spawn
with no `agent` body behaves exactly as it did before this section existed.

### GET /api/v1/agents

Operator credential required (the list exposes fleet topology: agent names,
capabilities and relay endpoints — the same class the peer registry gates).

| Query | Meaning |
|-------|---------|
| `capability` (optional) | Keep only agents declaring this capability token (case-insensitive, token-wise — `dispatch` never matches `dispatcher`) |

**Response 200:**

```json
{"agents":[
  {"name":"helix-agent",
   "capabilities":"control, dispatch",
   "endpoint":"https://relay.example.net:8767",
   "registered_at":"2026-10-18T21:04:11Z",
   "updated_at":"2026-10-18T21:04:11Z"}
 ],
 "count":1}
```

An empty registry answers `{"agents":[],"count":0}` — never `null`.

```bash
curl -s http://127.0.0.1:9090/api/v1/agents \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN"
curl -s 'http://127.0.0.1:9090/api/v1/agents?capability=dispatch' \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN"
```

### POST /api/v1/agents

Register or refresh an agent. Operator credential required.

| Field | Required | Notes |
|-------|----------|-------|
| `name` | yes | The bus identity and the registry key. Letters, digits, `.`, `_`, `-` (max 128 bytes). Interpolated into `/agents/{id}/inbox`, hence the narrow charset. |
| `capabilities` | no | Free-form comma list. Normalized on write: trimmed, de-duplicated (case-insensitively, first spelling wins), joined with `", "`. |
| `endpoint` | no | Absolute `http(s)` relay base URL for this agent. Empty = inherit the scheduler's configured `[crier]` url. A bare `host:port` or a relative path is refused (400) — an endpoint that cannot be addressed must not look like routing information. |

**Responses:** `201 {"status":"registered","agent":{…}}` when the row is new;
`200 {"status":"updated","agent":{…}}` when an existing registration was
refreshed. A refresh updates `capabilities`/`endpoint`/`updated_at` and
PRESERVES `registered_at`: re-registering an agent does not rewrite its history.

```bash
curl -s -X POST http://127.0.0.1:9090/api/v1/agents \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"helix-agent","capabilities":"control, dispatch","endpoint":"https://relay.example.net:8767"}'
# 201 {"status":"registered","agent":{"name":"helix-agent", …}}
```

**Errors:** 400 for invalid JSON, a missing/invalid name, or an invalid
endpoint; 401 without a credential; 503 when no operator credential is
configured (fail-closed).

### DELETE /api/v1/agents/{name}

Unregister an agent. Operator credential required. `200
{"status":"unregistered","name":"…"}`; an unknown name is `404` — an unregister
that removed nothing never reads as a success.

Routing is unaffected: the dispatch-targets file, not the registry, decides
which agent runs a lane. Removing a registry row un-inventories an agent, it does
not retarget one.

```bash
curl -s -X DELETE http://127.0.0.1:9090/api/v1/agents/helix-agent \
  -H "X-Operator-Token: $SCHEDULER_OPERATOR_TOKEN"
```

### Targeted tick dispatch

`POST /api/v1/projects/{name}/spawn {"agent":"<name>"}` routes ONE tick to that
agent (see §5). Three laws keep it honest:

1. **The registry is advisory, never a gate.** An agent with no registry row is
   still dispatched: the relay's `404` is the authority on whether an agent
   exists, and a scheduler-side gate would refuse work the relay would accept.
   The spawn response reports `agent_registered: false` so the operator sees the
   divergence BEFORE the tick fails.
2. **The endpoint is load-bearing only for targeted dispatch.** A registered
   agent with a non-empty `endpoint` is handed the work through THAT relay
   (`bus.Client.DispatchTo`). Every other dispatch — every lane whose target file
   names its agent — keeps riding the scheduler's configured relay,
   byte-identically to the pre-registry behaviour.
3. **No fallback, ever.** An unreachable, unknown or refusing agent fails the
   tick with the named dispatch error and the attempt recorded in `tick_dispatch`
   (the agent ADDRESSED, the correlation id, the relay message id, the state).
   Nothing is re-pointed at the shared gateway.

The reply leg is unchanged: answers arrive in the scheduler's own inbox
(`payload.reply_to`) and must correlate to a hand-out this scheduler made. An
agent reached through a FOREIGN relay therefore needs its answer federated back;
a missing reply surfaces as the tick's `dispatch_deadline`, never as a silent
pass.

**Usage-pool interaction (fail-closed, by design).** When usage-pool enforcement
is ON, a remote tick must carry a stable `host_id` for cross-namespace capacity
accounting. A per-tick override inherits the lane's `host_id` when the lane has a
dispatch-target row; a lane with NO row (or a parked one) has none, so the
admission refuses it with the named `usage_pool_missing` deferral rather than
dispatch unaccounted work. That is deliberate: the registry adds an address, not
a capacity promise. Give the lane a dispatch-target row (or run with pools in
observe-only mode) when you need targeted dispatch under enforcement.

### MCP tools

| Tool | Mirrors | Gate |
|------|---------|------|
| `agents_list` | `GET /api/v1/agents` | open (like every introspection read on the MCP surface) |
| `agents_register` | `POST /api/v1/agents` | operator credential required |
| `agents_unregister` | `DELETE /api/v1/agents/{name}` | operator credential required |

All three call the SAME `internal/database/agents.go` functions as REST, so the
two surfaces cannot disagree about normalization, not-found semantics or the
`created` vs `updated` distinction.

## 20. Lane hooks (S13)

Ordered PRE/POST scripts at global, namespace and lane scope, defined in
`~/.hermes/hooks.toml` (`--hooks-file`) and executed around every tick: a PRE
step can veto the spawn, a POST step lands and prunes the lane's worktree. The
file is the single source of truth; these routes read it and write through to it.

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/v1/hooks` | open | `path`, `order`, `steps[]`, plus `error` when the last reload was rejected. 503 — not an empty list — when no `--hooks-file` is configured |
| GET | `/api/v1/hooks/plan?lane=&namespace=&workdir=&repo=` | open | The resolved PRE/POST plan for one lane, from the same `lanehook.Resolve` the runner uses |
| POST | `/api/v1/hooks/reload` | operator | Re-read the file now (the daemon also reloads on mtime/size change). A rejected edit answers 400 and the previous set stays armed |
| PUT, DELETE | `/api/v1/hooks/{id}` | operator | Upsert or remove one step; writes through to the file |

```bash
# what would this lane run, resolved and in order?
curl -s "http://127.0.0.1:9090/api/v1/hooks/plan?lane=code-factory-qa&repo=/home/kara/code-factory&workdir=/home/kara/proj-wt-code-factory-qa" | jq

# see exactly what will be sent, without a daemon at all
schedulerd hooks preview --lane code-factory-qa --repo /home/kara/code-factory --workdir /home/kara/proj-wt-code-factory-qa
```

A hook that fails closed during PRE does not spawn the tick: the tick row is
`failed` with `failure_reason = hook_failed:<id>`, and the POST list still runs so
a lease taken in PRE is released. Every step writes a `hook_runs` receipt
including the resolved `argv`.
