package database

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// latestMigration is the highest migration version known to this build.
// Bump it when adding a new migration to the migrations slice below.
// SCHED-GAP-16922 landed v75 (fractional namespace reserved floors).
// ACP-SCHED-001 lands v76-v78 (parent-run lifecycle, replay contract, outbox settlement).
// SCHED-GAP-16939 lands v79 (ticks.gateway_attempts — per-hop attempt rows).
// PERF-005 lands v83 (expression indexes on ticks(julianday(spawned_at)) /
// julianday(completed_at)) for the /api/v1/metrics windowed blocks.
// PERF-004 lands v84 (idx_events_component_created) for the lane_churn
// enable-per-day count of the same endpoint.
// PERF-006 lands v85 (hook_runs.state='busy') for quiesce-check receipts.
// SCHED-GAP-16947 lands v91 (ticks.reason_code — the closed-vocabulary why on
// every concluded tick — plus ticks.tokens_out_unavailable and
// ticks.reason_code_derivation).
// SCHED-GAP-16936 lands v92 (ticks.recovery_state / recovery_detail — the
// dry-tick worktree probe — plus the capped repair re-dispatch ledger,
// ticks.repair_attempt / repair_cause).
// PERF-010 lands v93 (idx_events_severity_created_jd) for the
// metricsEscalations block of /api/v1/metrics.
// SCHED-GAP-17022 lands v94 (ticks.resumed_after_abort / resumed_from_tick)
// for the fresh attempt's durable resume marker.
// SCHED-GAP-16985 lands v100 (ticks.adopted_at — the durable adoption marker
// that makes a restart-adopted tick's lost terminal state distinguishable on
// the row and alertable).
const latestMigration = 100 // v100 SCHED-GAP-16985 ticks.adopted_at

// migration describes a single forward-only schema change.
type migration struct {
	version int
	desc    string
	stmt    string
	// ownTx marks a migration that must manage its OWN transaction and PRAGMA
	// state, so Migrate runs `stmt` directly instead of wrapping it in a
	// transaction. Only ONE shape needs this today: a table REBUILD that must
	// run with `PRAGMA foreign_keys=OFF` while dropping a PARENT table
	// (v37 widening the ticks status/outcome vocabularies). SQLite makes
	// `PRAGMA foreign_keys` a no-op inside a transaction ("may only be enabled
	// or disabled when there is no pending BEGIN or SAVEPOINT"), and a DROP
	// TABLE with enforcement ON fires the child's ON DELETE CASCADE — which
	// would silently DELETE every tick_workers attribution row. So the
	// statement does its own toggling and carries its own BEGIN/COMMIT, and
	// the runner re-asserts enforcement afterwards whatever happens.
	ownTx bool
}

// migrations is the ordered list of schema migrations. Each entry must be
// idempotent-safe to run exactly once (guarded by the migrations table).
var migrations = []migration{
	{
		version: 1,
		desc:    "create projects, ticks, events tables and indexes",
		stmt: `
CREATE TABLE IF NOT EXISTS projects (
    name       TEXT PRIMARY KEY,
    repo_url   TEXT NOT NULL,
    workdir    TEXT NOT NULL,
    weight     INTEGER NOT NULL DEFAULT 10 CHECK(weight >= 1 AND weight <= 100),
    priority   INTEGER NOT NULL DEFAULT 5 CHECK(priority >= 1 AND priority <= 10),
    cooldown_s INTEGER NOT NULL DEFAULT 900,
    decay_rate REAL NOT NULL DEFAULT 1.0,
    model      TEXT NOT NULL DEFAULT 'deepseek-v4-flash',
    provider   TEXT NOT NULL DEFAULT 'deepseek-foreman',
    worker_model      TEXT NOT NULL DEFAULT '',
    worker_provider   TEXT NOT NULL DEFAULT '',
    fallback_model    TEXT NOT NULL DEFAULT '',
    fallback_provider TEXT NOT NULL DEFAULT '',
    no_global_fallback INTEGER NOT NULL DEFAULT 0,
    idle_model        TEXT NOT NULL DEFAULT '',
    idle_provider     TEXT NOT NULL DEFAULT '',
    daily_budget_usd  REAL NOT NULL DEFAULT 0.0,
    weekly_budget_usd REAL NOT NULL DEFAULT 0.0,
    final_budget_usd  REAL NOT NULL DEFAULT 0.0,
    prompt            TEXT NOT NULL DEFAULT '',
    prompt_mode       TEXT NOT NULL DEFAULT 'append',
    deliver    TEXT NOT NULL DEFAULT '',
    enabled    INTEGER NOT NULL DEFAULT 1,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS ticks (
    id            TEXT PRIMARY KEY,
    project_name  TEXT NOT NULL REFERENCES projects(name),
    session_id    TEXT,
    pid           INTEGER DEFAULT 0,
    status        TEXT NOT NULL DEFAULT 'queued' CHECK(status IN ('queued','running','completed','failed','timeout','aborted','deferred')),
    outcome       TEXT CHECK(outcome IN ('committed','dry_run','failed','timeout','aborted','deferred','aborted:no_artifact')),
    spawned_at    TEXT,
    completed_at  TEXT,
    exit_code     INTEGER,
    commits       INTEGER DEFAULT 0,
    files_changed INTEGER DEFAULT 0,
    tokens_in     INTEGER DEFAULT 0,
    tokens_out    INTEGER DEFAULT 0,
    cost_usd      REAL DEFAULT 0.0,
    urgency       REAL DEFAULT 0.0,
    weight_used   INTEGER DEFAULT 0,
    error         TEXT,
    abort_reason  TEXT NOT NULL DEFAULT '',
    drain_succeeded INTEGER NOT NULL DEFAULT 0,
    selected_row_ids TEXT NOT NULL DEFAULT '',
    created_at    TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_ticks_project_spawned ON ticks(project_name, spawned_at);
CREATE INDEX IF NOT EXISTS idx_ticks_status ON ticks(status);

CREATE TABLE IF NOT EXISTS events (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp    TEXT NOT NULL,
    level        TEXT NOT NULL CHECK(level IN ('info','warn','error','decision')),
    project_name TEXT,
    message      TEXT NOT NULL,
    detail       TEXT,
    created_at   TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_events_project ON events(project_name, timestamp);
CREATE INDEX IF NOT EXISTS idx_events_level ON events(level, timestamp);
`,
	},
	{
		version: 2,
		desc:    "add last_tick_started, last_tick_completed to projects",
		stmt: `
ALTER TABLE projects ADD COLUMN last_tick_started TEXT;
ALTER TABLE projects ADD COLUMN last_tick_completed TEXT;
`,
	},
	{
		version: 3,
		desc:    "add command column to projects for custom spawn commands",
		stmt: `
ALTER TABLE projects ADD COLUMN command TEXT DEFAULT '';
`,
	},
	{
		version: 4,
		desc:    "add namespaces, namespace_ticks tables and namespace_id to projects",
		stmt: `
CREATE TABLE IF NOT EXISTS namespaces (
    id          TEXT PRIMARY KEY NOT NULL,
    weight      INTEGER NOT NULL DEFAULT 10 CHECK(weight >= 1 AND weight <= 100),
    reserved    REAL NOT NULL DEFAULT 1 CHECK(reserved >= 0),
    hard_cap    INTEGER NOT NULL DEFAULT 100 CHECK(hard_cap >= 0),
    max_concurrent INTEGER NOT NULL DEFAULT 0 CHECK(max_concurrent >= 0),
    enabled     INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0, 1)),
    description TEXT,
    default_prompt TEXT NOT NULL DEFAULT '',
    model_chain    TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at  TEXT NOT NULL DEFAULT (datetime('now'))
);

ALTER TABLE projects ADD COLUMN namespace_id TEXT REFERENCES namespaces(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS idx_projects_namespace ON projects(namespace_id);

CREATE TABLE IF NOT EXISTS namespace_ticks (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    tick_group   TEXT NOT NULL,
    namespace_id TEXT NOT NULL REFERENCES namespaces(id),
    allocated    INTEGER NOT NULL,
    used         INTEGER NOT NULL,
    borrowed     INTEGER NOT NULL DEFAULT 0,
    lent         INTEGER NOT NULL DEFAULT 0,
    job_count    INTEGER NOT NULL,
    created_at   TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_namespace_ticks_group ON namespace_ticks(tick_group);
CREATE INDEX IF NOT EXISTS idx_namespace_ticks_ns ON namespace_ticks(namespace_id, created_at DESC);
`,
	},
	{
		version: 5,
		desc:    "recreate events table with correct column names (severity, component, details)",
		stmt: `
DROP TABLE IF EXISTS events;

CREATE TABLE IF NOT EXISTS events (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    severity   TEXT NOT NULL CHECK(severity IN ('CRITICAL','HIGH','MEDIUM','LOW','INFO')),
    component  TEXT NOT NULL DEFAULT '',
    message    TEXT NOT NULL,
    details    TEXT DEFAULT '{}',
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_events_severity ON events(severity, created_at DESC);
`,
	},
	{
		version: 6,
		desc:    "add worker_model and worker_provider columns to projects",
		stmt: `
ALTER TABLE projects ADD COLUMN worker_model TEXT DEFAULT '';
ALTER TABLE projects ADD COLUMN worker_provider TEXT DEFAULT '';
`,
	},
	{
		version: 7,
		desc:    "add per-foreman gateway_key column to projects",
		stmt: `
ALTER TABLE projects ADD COLUMN gateway_key TEXT DEFAULT '';
`,
	},
	{
		version: 8,
		desc:    "add sync_spool table for DuckBrain write fallback",
		stmt: `
CREATE TABLE IF NOT EXISTS sync_spool (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    mem_key    TEXT NOT NULL,
    domain     TEXT NOT NULL,
    content    TEXT NOT NULL,
    attempts   INTEGER NOT NULL DEFAULT 0,
    last_error TEXT DEFAULT '',
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sync_spool_created ON sync_spool(created_at);
`,
	},
	{
		version: 9,
		desc:    "add consecutive_failures counter to projects for spawn-failure backoff (S-GAP-001)",
		stmt: `
ALTER TABLE projects ADD COLUMN consecutive_failures INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 10,
		desc:    "add heartbeat_at column to ticks for gateway-tick liveness (S-GAP-003)",
		stmt: `
ALTER TABLE ticks ADD COLUMN heartbeat_at TEXT;
`,
	},
	{
		version: 11,
		desc:    "partial covering index on ticks(status, completed_at) for /api/v1/status outcome counts (S-GAP-007)",
		stmt: `
CREATE INDEX IF NOT EXISTS idx_ticks_status_completed ON ticks(status, completed_at) WHERE completed_at IS NOT NULL;
`,
	},
	{
		version: 12,
		desc:    "add disable provenance columns to projects (GAP-044)",
		stmt: `
ALTER TABLE projects ADD COLUMN disabled_at TEXT;
ALTER TABLE projects ADD COLUMN disabled_by TEXT;
ALTER TABLE projects ADD COLUMN disabled_reason TEXT;
`,
	},
	{
		version: 13,
		desc:    "backfill disable provenance for pre-GAP-044 disabled rows (DOGFOOD-010)",
		stmt: `
UPDATE projects SET
    disabled_by = 'legacy',
    disabled_reason = 'pre-GAP-044 disable',
    disabled_at = COALESCE(disabled_at, COALESCE(updated_at, strftime('%Y-%m-%dT%H:%M:%SZ','now')))
WHERE enabled = 0 AND COALESCE(disabled_by, '') = '';
`,
	},
	{
		version: 14,
		desc:    "add model/provider fallback chain columns to projects (SCHED-GAP-064)",
		stmt: `
ALTER TABLE projects ADD COLUMN fallback_model TEXT DEFAULT '';
ALTER TABLE projects ADD COLUMN fallback_provider TEXT DEFAULT '';
ALTER TABLE projects ADD COLUMN no_global_fallback INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 15,
		desc:    "add per-project budget cap columns to projects (SCHED-GAP-066)",
		stmt: `
ALTER TABLE projects ADD COLUMN daily_budget_usd REAL NOT NULL DEFAULT 0.0;
ALTER TABLE projects ADD COLUMN weekly_budget_usd REAL NOT NULL DEFAULT 0.0;
ALTER TABLE projects ADD COLUMN final_budget_usd REAL NOT NULL DEFAULT 0.0;
`,
	},
	{
		version: 16,
		desc:    "add idle-tick model routing columns to projects (SCHED-GAP-065)",
		stmt: `
ALTER TABLE projects ADD COLUMN idle_model TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN idle_provider TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 17,
		desc:    "add ordered model chain column to projects (SCHED-GAP-075)",
		stmt: `
ALTER TABLE projects ADD COLUMN model_chain TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 18,
		desc:    "configurable foreman prompts: namespace default_prompt + per-project prompt/prompt_mode (Bane 2026-08-27)",
		stmt: `
ALTER TABLE projects ADD COLUMN prompt TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN prompt_mode TEXT NOT NULL DEFAULT 'append';
ALTER TABLE namespaces ADD COLUMN default_prompt TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 19,
		desc:    "per-namespace max_concurrent: cap ticks running at once per namespace (Bane 2026-08-27, duckbrain-sync serialization)",
		stmt: `
ALTER TABLE namespaces ADD COLUMN max_concurrent INTEGER NOT NULL DEFAULT 0 CHECK(max_concurrent >= 0);
`,
	},
	{
		version: 20,
		desc:    "namespace-level model chain: [[namespaces]].model_chain override tier between project and router (Bane 2026-08-27, 3-tier routing)",
		stmt: `
ALTER TABLE namespaces ADD COLUMN model_chain TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 21,
		desc:    "session resume-after-restart (SCHED-GAP-091): orphan tracking + nudge counter on ticks",
		stmt: `
ALTER TABLE ticks ADD COLUMN orphaned_at TEXT;
ALTER TABLE ticks ADD COLUMN orphan_reason TEXT;
ALTER TABLE ticks ADD COLUMN nudge_count INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 22,
		desc:    "opt-in per-project adaptive cooldown (auto slow-down / speed-up): no-progress streaks escalate cooldown_s to a ceiling; new board rows or commits reset it",
		stmt: `
ALTER TABLE projects ADD COLUMN adaptive_cooldown INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN cooldown_floor_s INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN cooldown_ceiling_s INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN no_progress_threshold INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN no_progress_ticks INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN board_rows_seen INTEGER NOT NULL DEFAULT -1;
`,
	},
	{
		// SCHED-GAP-089 round 2 TOMBSTONE: the original v23 created a fake
		// scheduler-local sessions table (platform/created_at/updated_at
		// TEXT) no real Hermes session ever lived in, and "reaped" only rows
		// it had written itself. Real sessions live in ~/.hermes/state.db
		// (source TEXT, started_at/ended_at REAL, end_reason TEXT — see
		// internal/database/hermesstate.go). The fake table is dropped and
		// the ledger row rewritten so the lie cannot re-arm on restart.
		// Databases that never ran the old v23 just record the tombstone.
		// Any schema the fake created is operator data, not fleet state;
		// v44 additionally heals ledgers that already carry the old v23.
		version: 23,
		desc:    "SCHED-GAP-089 tombstone: the fake scheduler-local sessions table (v23 'zombie session reaper') is retired; real sessions live in ~/.hermes/state.db and are handled by the real-schema reaper (internal/database/hermesstate.go)",
		stmt: `
DROP TABLE IF EXISTS sessions;
`,
	},
	{
		version: 24,
		desc:    "commit-anatomy signals (SCHED-GAP-104): split tick commits into code vs board bookkeeping so adaptive cooldown measures real output",
		stmt: `
ALTER TABLE ticks ADD COLUMN code_commits INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ticks ADD COLUMN board_commits INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 25,
		desc:    "open-row baseline (SCHED-GAP-105): track open board rows so completion (not injection) is the board progress signal",
		stmt: `
ALTER TABLE projects ADD COLUMN board_open_seen INTEGER NOT NULL DEFAULT -1;
`,
	},
	{
		version: 26,
		desc:    "task bump (SCHED-GAP-107): temporary project-wide speed-up — bump state + pre-bump snapshot on projects, bump flag on ticks",
		stmt: `
ALTER TABLE projects ADD COLUMN bump_active INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN bump_remaining_ticks INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN bump_cooldown_s INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN bump_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN bump_saved_cooldown_s INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN bump_saved_floor_s INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN bump_saved_ceiling_s INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN bump_saved_no_progress_ticks INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN bump_started_at TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN bump INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 27,
		desc:    "concurrent wave scheduling (S12): worker attribution on ticks + wave config on namespaces + tick_workers table",
		stmt: `
-- v27: concurrent wave scheduling (S12)
ALTER TABLE ticks ADD COLUMN worker_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ticks ADD COLUMN wave_recovery INTEGER NOT NULL DEFAULT 0;

ALTER TABLE namespaces ADD COLUMN wave_enabled INTEGER NOT NULL DEFAULT 0 CHECK(wave_enabled IN (0, 1));
ALTER TABLE namespaces ADD COLUMN wave_tick_timeout TEXT NOT NULL DEFAULT '';
ALTER TABLE namespaces ADD COLUMN wave_workers_cap INTEGER NOT NULL DEFAULT 0 CHECK(wave_workers_cap >= 0);

CREATE TABLE IF NOT EXISTS tick_workers (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    tick_id      TEXT NOT NULL REFERENCES ticks(id) ON DELETE CASCADE,
    task_id      TEXT NOT NULL,
    branch       TEXT NOT NULL,
    worktree     TEXT NOT NULL DEFAULT '',
    commit_sha   TEXT NOT NULL DEFAULT '',
    judge        TEXT NOT NULL DEFAULT 'unknown'
                 CHECK(judge IN ('pass','fail','withdrawn','unknown')),
    merge        TEXT NOT NULL DEFAULT 'pending'
                 CHECK(merge IN ('merged','conflict','preserved','pending')),
    state        TEXT NOT NULL DEFAULT 'running'
                 CHECK(state IN ('running','done','abandoned')),
    cost_usd     REAL NOT NULL DEFAULT 0,
    tokens_in    INTEGER NOT NULL DEFAULT 0,
    tokens_out   INTEGER NOT NULL DEFAULT 0,
    created_at   TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at   TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_tick_workers_tick ON tick_workers(tick_id);
CREATE INDEX IF NOT EXISTS idx_tick_workers_task ON tick_workers(task_id);
`,
	},
	{
		version: 28,
		desc:    "per-POST gateway trace on ticks (SCHED-GAP-119): start/finish/elapsed, deadline applied + mode, classification, session link, event count",
		stmt: `
ALTER TABLE ticks ADD COLUMN gateway_trace TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 29,
		desc:    "cost provenance on ticks (ADV-R09/G8): measured | gateway | estimated | simulated — lets spend surfaces distinguish measured money from estimated money instead of laundering the estimate through as fact",
		stmt: `
ALTER TABLE ticks ADD COLUMN cost_source TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 30,
		desc:    "admission modes (SCHED-GAP-124): namespace admission_mode (cooldown | tasks) + per-project override; tasks mode admits on non-perpetual pending board work instead of wall-clock cooldown",
		stmt: `
ALTER TABLE namespaces ADD COLUMN admission_mode TEXT NOT NULL DEFAULT 'cooldown' CHECK(admission_mode IN ('cooldown','tasks'));
ALTER TABLE projects ADD COLUMN admission_mode TEXT NOT NULL DEFAULT '' CHECK(admission_mode IN ('','cooldown','tasks'));
`,
	},
	{
		version: 31,
		desc:    "load gate (SCHED-GAP-125): namespace load_gate ('' | off) — namespaces may opt out of the global --load-gate-threshold deferral (e.g. always-on infra)",
		stmt: `
ALTER TABLE namespaces ADD COLUMN load_gate TEXT NOT NULL DEFAULT '' CHECK(load_gate IN ('','off'));
`,
	},
	{
		version: 32,
		desc:    "board ownership (SCHED-GAP-141): per-project board_ownership ('' = auto | owner | shared) — the tasks-mode cooldown waiver fires only for a lane that OWNS the board it reads",
		stmt: `
ALTER TABLE projects ADD COLUMN board_ownership TEXT NOT NULL DEFAULT '' CHECK(board_ownership IN ('','owner','shared'));
`,
	},
	{
		version: 33,
		desc:    "transport-class failure marker on ticks (SCHED-GAP-143): '' = not transport-class (project-side, and every legacy row) | gateway_drain | gateway_transport — a tick the harness refused (e.g. a 503 'Gateway is draining') never reached the project, so it must be classifiable in SQL instead of only by re-parsing ticks.error",
		stmt: `
ALTER TABLE ticks ADD COLUMN failure_reason TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 34,
		desc:    "host load/memory telemetry (ADV-R13): one host_samples row per evaluation cycle — load1/load5/load15 and MemTotal/MemAvailable in bytes, source 'proc' — MEASUREMENT ONLY: no admission-path consumer reads these rows, any future load threshold must be derived from this recorded history instead of fabricated on zero measurements",
		stmt: `
CREATE TABLE IF NOT EXISTS host_samples (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    sampled_at         TEXT NOT NULL,
    load1              REAL NOT NULL,
    load5              REAL NOT NULL,
    load15             REAL NOT NULL,
    mem_total_bytes    INTEGER NOT NULL,
    mem_available_bytes INTEGER NOT NULL,
    source             TEXT NOT NULL DEFAULT ''
);
`,
	},
	{
		version: 35,
		desc:    "tick lifecycle persistence (SCHED-GAP-157): slot_wait_ms + admit_reason + nudge_source on ticks, and a deferrals table recording WHY a candidate was passed over — the two acceptance questions (\"how long did this lane wait for a slot\" / \"why was it skipped\") become single SQL queries instead of log-line order across a rotated file",
		stmt: `
ALTER TABLE ticks ADD COLUMN slot_wait_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ticks ADD COLUMN admit_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN nudge_source TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS deferrals (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    project_name TEXT NOT NULL,
    reason       TEXT NOT NULL,
    pass_id      INTEGER NOT NULL DEFAULT 0,
    detail       TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_deferrals_project_created ON deferrals(project_name, created_at);
CREATE INDEX IF NOT EXISTS idx_deferrals_created ON deferrals(created_at);
`,
	},
	{
		version: 36,
		desc:    "cost_source backfill: stamp 'legacy' on rows that pre-date metering (SCHED-GAP-127)",
		stmt:    `UPDATE ticks SET cost_source = 'legacy' WHERE cost_source = '';`,
	},
	{
		version: 37,
		desc:    "deferred tick status (SCHED-GAP-203): widen the ticks status/outcome vocabularies with 'deferred' — a transient gateway blip (refused connect, SSE stream ended without a terminal event) is a DEFERRAL the harness absorbed, not a lane failure, and the status column is where that verdict must be stored",
		// WHY A REBUILD AND NOT AN ALTER: SQLite cannot modify a CHECK
		// constraint in place. The vocabulary lives in the column's CHECK, so
		// the only way to admit one new value is to re-create the table and
		// copy every row — the documented rebuild procedure.
		//
		// WHY ownTx: the rebuild DROPs the `ticks` PARENT table, and its child
		// (`tick_workers.tick_id REFERENCES ticks(id) ON DELETE CASCADE`) would
		// lose its 95 live attribution rows to the cascade if enforcement were
		// ON. `PRAGMA foreign_keys=OFF` cannot be set inside the runner's
		// transaction, so this statement owns its transaction: pragma off
		// (autocommit), BEGIN … COMMIT around the rebuild, pragma on. The
		// BEGIN/COMMIT half is what makes a crash MID-REBUILD recoverable —
		// rolled back, the migration is simply re-run at the next boot; without
		// it a half-applied rebuild would fail on "table ticks_203b already
		// exists" and wedge the daemon's boot. `DROP TABLE IF EXISTS` covers the
		// one window the pragma toggling cannot (a leftover from an aborted
		// process) and keeps a re-run idempotent.
		//
		// COLUMN LIST: verbatim from the v1 CREATE plus every column added by
		// migrations 22-36, with the same types, NULL/NOT NULL and defaults —
		// the copy is positional-safe only because both sides list every column
		// by name in the same order.
		ownTx: true,
		stmt: `
PRAGMA foreign_keys=OFF;
BEGIN;
DROP TABLE IF EXISTS ticks_203b;
CREATE TABLE ticks_203b (
    id            TEXT PRIMARY KEY,
    project_name  TEXT NOT NULL REFERENCES projects(name),
    session_id    TEXT,
    pid           INTEGER DEFAULT 0,
    status        TEXT NOT NULL DEFAULT 'queued' CHECK(status IN ('queued','running','completed','failed','timeout','aborted','deferred')),
    outcome       TEXT CHECK(outcome IN ('committed','dry_run','failed','timeout','aborted','deferred')),
    spawned_at    TEXT,
    completed_at  TEXT,
    exit_code     INTEGER,
    commits       INTEGER DEFAULT 0,
    files_changed INTEGER DEFAULT 0,
    tokens_in     INTEGER DEFAULT 0,
    tokens_out    INTEGER DEFAULT 0,
    cost_usd      REAL DEFAULT 0.0,
    urgency       REAL DEFAULT 0.0,
    weight_used   INTEGER DEFAULT 0,
    error         TEXT,
    created_at    TEXT NOT NULL,
    heartbeat_at  TEXT,
    orphaned_at   TEXT,
    orphan_reason TEXT,
    nudge_count   INTEGER NOT NULL DEFAULT 0,
    code_commits  INTEGER NOT NULL DEFAULT 0,
    board_commits INTEGER NOT NULL DEFAULT 0,
    bump          INTEGER NOT NULL DEFAULT 0,
    worker_count  INTEGER NOT NULL DEFAULT 0,
    wave_recovery INTEGER NOT NULL DEFAULT 0,
    gateway_trace TEXT NOT NULL DEFAULT '',
    cost_source   TEXT NOT NULL DEFAULT '',
    failure_reason TEXT NOT NULL DEFAULT '',
    slot_wait_ms  INTEGER NOT NULL DEFAULT 0,
    admit_reason  TEXT NOT NULL DEFAULT '',
    nudge_source  TEXT NOT NULL DEFAULT ''
);
INSERT INTO ticks_203b (
    id, project_name, session_id, pid, status, outcome, spawned_at, completed_at,
    exit_code, commits, files_changed, tokens_in, tokens_out, cost_usd, urgency,
    weight_used, error, created_at, heartbeat_at, orphaned_at, orphan_reason,
    nudge_count, code_commits, board_commits, bump, worker_count, wave_recovery,
    gateway_trace, cost_source, failure_reason, slot_wait_ms, admit_reason, nudge_source
)
SELECT
    id, project_name, session_id, pid, status, outcome, spawned_at, completed_at,
    exit_code, commits, files_changed, tokens_in, tokens_out, cost_usd, urgency,
    weight_used, error, created_at, heartbeat_at, orphaned_at, orphan_reason,
    nudge_count, code_commits, board_commits, bump, worker_count, wave_recovery,
    gateway_trace, cost_source, failure_reason, slot_wait_ms, admit_reason, nudge_source
FROM ticks;
DROP TABLE ticks;
ALTER TABLE ticks_203b RENAME TO ticks;
CREATE INDEX IF NOT EXISTS idx_ticks_project_spawned ON ticks(project_name, spawned_at);
CREATE INDEX IF NOT EXISTS idx_ticks_status ON ticks(status);
CREATE INDEX IF NOT EXISTS idx_ticks_status_completed ON ticks(status, completed_at) WHERE completed_at IS NOT NULL;
COMMIT;
PRAGMA foreign_keys=ON;
`,
	},
	{
		version: 38,
		desc:    "cooldown pin provenance (SCHED-GAP-219): cooldown_pin_s + who/when columns on projects — the DB becomes the single cooldown authority and the operator pin becomes a durable row attribute",
		// Columns, not a side table: a pin is 1:1 with the project row and
		// every existing reader (loader, API) already round-trips the row.
		//   cooldown_pin_s   — the pinned value (NULL = no operator pin);
		//                      the pin never auto-lowers: writers must
		//                      honour "never silently LOWER an operator
		//                      pin" (the loader skips re-pinning below it).
		//   cooldown_pin_by  — who set it ("fleet-toml-import" on the v38
		//                      backfill, "api" on a PUT-set pin).
		//   cooldown_pin_at  — RFC3339 when the pin landed.
		//
		// THE BACKFILL imports the ELEVATED_PINS whitelist that is being
		// retired from ~/.hermes/scripts/fleet-cooldown-policy.py — these
		// are Bane's dated operator rulings (SCHED-GAP-012/121 lineage)
		// and must survive the script's retirement verbatim. Values match
		// the script's map at retirement time (2026-09-22 owner review);
		// rows that do not exist are silently skipped, and every UPDATE
		// is guarded so an already-pinned row keeps its provenance.
		stmt: `
ALTER TABLE projects ADD COLUMN cooldown_pin_s INTEGER;
ALTER TABLE projects ADD COLUMN cooldown_pin_by TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN cooldown_pin_at TEXT NOT NULL DEFAULT '';

UPDATE projects SET cooldown_pin_s = 86400, cooldown_pin_by = 'fleet-toml-import', cooldown_pin_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE name = 'gitreins-qa' AND cooldown_pin_s IS NULL;
UPDATE projects SET cooldown_pin_s = 43200, cooldown_pin_by = 'fleet-toml-import', cooldown_pin_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE name = 'h3' AND cooldown_pin_s IS NULL;
UPDATE projects SET cooldown_pin_s = 21600, cooldown_pin_by = 'fleet-toml-import', cooldown_pin_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE name = 'warpfs' AND cooldown_pin_s IS NULL;
UPDATE projects SET cooldown_pin_s = 86400, cooldown_pin_by = 'fleet-toml-import', cooldown_pin_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE name = 'hermes-canopy-releng' AND cooldown_pin_s IS NULL;
UPDATE projects SET cooldown_pin_s = 900,    cooldown_pin_by = 'fleet-toml-import', cooldown_pin_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE name = 'hermes-dagger' AND cooldown_pin_s IS NULL;
UPDATE projects SET cooldown_pin_s = 21600, cooldown_pin_by = 'fleet-toml-import', cooldown_pin_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE name = 'hermes-canopy' AND cooldown_pin_s IS NULL;
`,
	},
	{
		version: 39,
		desc:    "post-failure cooldown stamp (SCHED-GAP-214): last_tick_status on projects ('' = never ticked | completed | failed | timeout | deferred) — the terminal status of the project's most recent tick, stamped by lifecycle.Complete. The tasks-mode cooldown waiver (SCHED-GAP-124) consults it: after a FAILED tick the waiver stands down and the lane paces on its full effective cooldown, closing the 9-second retry-storm the waiver otherwise re-opens every gateway outage",
		stmt: `
ALTER TABLE projects ADD COLUMN last_tick_status TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 40,
		desc:    "satellite namespace throughput (SCHED-GAP-215): raise the five big satellite families' max_concurrent from 1 to the ~1-slot-per-3-enabled-lanes policy (qa/pm/dogfood 9, releases 9, duckbrain-sync 12) and refresh the three descriptions that still claimed \"1 concurrent\". Supersedes the v19-era one-slot ruling for these five families: at 20-34 enabled lanes each, a cap of 1 serialized whole families behind single siblings (cap-gate deferral counter: 1445 by 2026-09-24; lane-lag 3-6x bucket = 45 of 150 ticked lanes). The 12-slot global ceiling still bounds the fleet, so the raise redistributes slots, it does not multiply them.",
		// Guarded backfill (v38's pattern): every UPDATE is conditioned on
		// the OLD value, so the statement is idempotent — re-running it on
		// an already-migrated DB (crash between UPDATE and the migrations
		// INSERT, or a hand-raised row) is a no-op, never a double-raise.
		// Rows are named, not family-matched, so a namespace added later
		// with cap 1 keeps its operator's value.
		stmt: `
UPDATE namespaces SET max_concurrent = 9, updated_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id = 'qa'             AND max_concurrent = 1;
UPDATE namespaces SET max_concurrent = 9, updated_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id = 'pm'             AND max_concurrent = 1;
UPDATE namespaces SET max_concurrent = 9, updated_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id = 'dogfood'        AND max_concurrent = 1;
UPDATE namespaces SET max_concurrent = 9, updated_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id = 'releases'       AND max_concurrent = 1;
UPDATE namespaces SET max_concurrent = 12, updated_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id = 'duckbrain-sync' AND max_concurrent = 1;
UPDATE namespaces SET description = 'QA lanes — clean-machine brittleness battery (skill qa-foreman-ops). Bunker path; the Dagger qa.ts executor is retired until the new dagger is built. Capped at 9 concurrent (SCHED-GAP-215: ~1 slot per 3 enabled lanes).' WHERE id = 'qa' AND description LIKE '%1 concurrent.%';
UPDATE namespaces SET description = 'Per-project PM lane — board hygiene: dedupe by content fingerprint, repair reused/malformed ids, normalise priorities, no refiling. Capped at 9 concurrent (SCHED-GAP-215: ~1 slot per 3 enabled lanes).' WHERE id = 'pm' AND description LIKE '%1 concurrent.%';
UPDATE namespaces SET description = 'DuckBrain namespace sync lanes — skill-driven focused sync (context-sync-duckbrain). Driver retired until the new dagger is built. Capped at 12 concurrent (SCHED-GAP-215: ~1 slot per 3 enabled lanes).' WHERE id = 'duckbrain-sync' AND description LIKE '%1 concurrent.%';
`,
	},
	{
		version: 41,
		desc:    "tick-report delivery mode (SCHED-GAP-1607): deliver_mode on projects ('' = full | full | file | link) — how a completed tick's report reaches the deliver target. full keeps the historical single-message shape (byte-identical); file sends the short header+footer message plus the complete report as a .md document attachment; link sends the short message plus one absolute dashboard URL built from --public-url. '' and unknown values resolve to full at delivery time, so pre-1607 rows are unchanged.",
		stmt: `
ALTER TABLE projects ADD COLUMN deliver_mode TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 42,
		desc:    "lane parent reference (SCHED-GAP-1586): parent on projects — the NAME of the lane this lane is a satellite of ('' = a primary/root lane). The satellite relation was previously INFERRED from name suffixes and the board-symlink walk (SCHED-GAP-1587 retires those heuristics); this column makes it explicit and authoritative. Arbitrary depth is allowed (a satellite may itself have satellites); cycles are impossible — every write path validates (UpdateProject refuses self-parenting and any parent chain that loops back to the lane) and a dangling parent is tolerated (deleted lanes stay referentially valid), so the resolver treats an unknown parent as a root.",
		stmt: `
ALTER TABLE projects ADD COLUMN parent TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_projects_parent ON projects(parent);
`,
	},
	{
		version: 43,
		desc:    "budget oversubscription observability (SCHED-GAP-1582): demand and overcommitted on namespace_ticks — the enabled-weight demand the namespace carried into the pack and by how much it exceeded the cycle's allocation. Before this, an oversubscribed namespace (demand > alloc) was invisible: CalcEffectiveWeight rescaled every member project to fit, the pack output simply shrank, and nothing recorded WHY. '' demand semantics: a hold is a statement about the namespace's configuration vs its budget, not about which project lost the race, so no per-project column is added (the per-lane hold rides the existing deferrals table, reason 'budget').",
		stmt: `
ALTER TABLE namespace_ticks ADD COLUMN demand INTEGER NOT NULL DEFAULT 0;
ALTER TABLE namespace_ticks ADD COLUMN overcommitted INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		// SCHED-GAP-089 round 2 HEAL: databases that already ran the fake
		// v23 recorded a ledger row with the OLD desc, and their live
		// scheduler.db carries the fake sessions table (the tombstone above
		// is skipped as already applied). This migration drops the fake
		// table if it exists and REWRITES the v23 ledger row to the
		// tombstone desc, so the ledger no longer advertises the fake
		// reaper as applied schema. The conditional re-INSERT keeps the
		// migration runnable on every history shape (row present or absent).
		version: 44,
		desc:    "SCHED-GAP-089 heal: drop any fake sessions table the old v23 left on live databases and rewrite the v23 ledger row to the tombstone desc (real sessions live in ~/.hermes/state.db)",
		stmt: `
DROP TABLE IF EXISTS sessions;

UPDATE migrations SET desc = 'SCHED-GAP-089 tombstone: the fake scheduler-local sessions table (v23 ''zombie session reaper'') is retired; real sessions live in ~/.hermes/state.db and are handled by the real-schema reaper (internal/database/hermesstate.go)'
WHERE version = 23 AND desc LIKE 'zombie session reaper%';
`,
	},
	{
		// SCHED-GAP-1636: the per-project budget-spend aggregate
		// (LoadBudgetSpends ⇒ /api/v1/projects) reads project_name,
		// spawned_at and cost_usd from every tick row — Total is all-time,
		// so it cannot be windowed. The live ticks rows are fat (the fleet
		// database is ~634 MB for 75k ticks), so chasing cost_usd through
		// the (project_name, spawned_at) index means reading the rows
		// themselves. Covering cost_usd too lets the whole GROUP BY run
		// index-only. Measured on a copy of the live database: 70-90ms ->
		// 20ms (and 60-70ms -> 10ms with the rewritten window predicates
		// from this same row). Build cost on that database was 0.3s and the
		// index adds ~4 MB. It is kept ALONGSIDE idx_ticks_project_spawned
		// (which shares its prefix) rather than replacing it: dropping an
		// existing index is a destructive change with no upgrade path back,
		// and one extra index write per tick is not worth that trade.
		version: 45,
		desc:    "SCHED-GAP-1636: covering index idx_ticks_project_spawned_cost (project_name, spawned_at, cost_usd) so the per-project spend aggregate over ticks scans the index instead of every tick row",
		stmt: `
CREATE INDEX IF NOT EXISTS idx_ticks_project_spawned_cost ON ticks(project_name, spawned_at, cost_usd);
`,
	},
	{
		// SCHED-GAP-1622: partial running-ticks index — one row PER RUNNING
		// TICK instead of one row per tick in history. countActiveTicks (the
		// /api/v1/health active_ticks step, which has 504'd under the pool
		// contention of a ~500-lane fleet) counts through it bounded, so the
		// health probe stays well inside its 1s liveness budget at ~100k+
		// historical tick rows; /api/v1/status and the /api/v1/metrics ticks
		// block (SCHED-GAP-156) reuse the same helper. Running ticks are a
		// handful at once (admission caps bound them), so the index holds
		// only live work. Partial (not idx_ticks_status retune): it cannot
		// disturb any other query's plan; full-history status counting is
		// nonexistent in this codebase, so no query loses the old index
		// behavior, and the 'completed'-family partial already set precedent.
		version: 46,
		desc:    "SCHED-GAP-1622: partial index idx_ticks_status_running (status='running') so countActiveTicks is bounded by live work, not tick history",
		stmt: `
CREATE INDEX IF NOT EXISTS idx_ticks_status_running
ON ticks(status)
WHERE status = 'running';
`,
	},
	{
		// SCHED-GAP-177: non-code lane family output counters. Eight
		// NOT NULL DEFAULT 0 columns — additive ALTERs, no rebuild: a
		// live 634 MB database migrates in place and every existing
		// row reads the 0 default (honest: no output recorded yet).
		version: 47,
		desc:    "SCHED-GAP-177: per-lane-family output counters (qa/pm/sync/dogfood × output_count/zero_output_streak) on projects so non-code lanes' output is finally recorded and an 8-tick zero-output streak can raise a HIGH lane-output event",
		stmt: `
ALTER TABLE projects ADD COLUMN qa_output_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN qa_zero_output_streak INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN pm_output_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN pm_zero_output_streak INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN sync_output_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN sync_zero_output_streak INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN dogfood_output_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN dogfood_zero_output_streak INTEGER NOT NULL DEFAULT 0;
` + laneOutputBackfillStmt + "\n",
	},
	{
		// SCHED-GAP-1653: tick-time dispatch accountability — two NOT NULL
		// DEFAULT '' columns on ticks, additive ALTERs (no rebuild): a
		// live database migrates in place and every existing row reads ''
		// (honest: the tick predates accountability, never fabricated
		// decisions). Written once at finalization by the tick completion
		// paths; dispatch_outcome ∈ ('' | 'yes' | 'no'), dispatch_reason
		// ∈ ('' | the SCHED-GAP-1653 closed vocabulary — see
		// database.DispatchReasons). The CHECK constraint enforces the
		// vocabulary at the storage layer so a drift bug fails loudly at
		// write time instead of polluting the per-lane aggregate.
		version: 48,
		desc:    "SCHED-GAP-1653: dispatch accountability on ticks — dispatch_outcome (yes|no) + dispatch_reason (closed vocabulary) written at tick finalization so every terminal tick records whether a worker was dispatched and why not",
		stmt: `
ALTER TABLE ticks ADD COLUMN dispatch_outcome TEXT NOT NULL DEFAULT '' CHECK(dispatch_outcome IN ('', 'yes', 'no'));
ALTER TABLE ticks ADD COLUMN dispatch_reason TEXT NOT NULL DEFAULT '' CHECK(dispatch_reason IN ('', 'dispatched', 'no_work', 'blocked', 'verification_only', 'chose_not_to', 'unavailable'));
`,
	},
	{
		// SCHED-GAP-131: the dead-feature reaper's durable store. One row per
		// tracked mechanism with a monotonic use_count and first/last-used
		// RFC3339 UTC stamps ('' = never). Backs GET /api/v1/features and
		// /api/v1/features/prune-candidates. The in-memory counters in
		// feature_usage.go flush into this table; it is a fresh table with no
		// backfill — "never used" starts honest at 0 rather than being
		// invented from tick history.
		version: 49,
		desc:    "SCHED-GAP-131: feature_usage table — per-mechanism live usage counters (use_count + first/last-used RFC3339) backing the /api/v1/features dead-feature surface",
		stmt: `
CREATE TABLE IF NOT EXISTS feature_usage (
    feature       TEXT PRIMARY KEY,
    use_count     INTEGER NOT NULL DEFAULT 0,
    first_used_at TEXT NOT NULL DEFAULT '',
    last_used_at  TEXT NOT NULL DEFAULT ''
);
`,
	},
	{
		// SCHED-GAP-1674: the builder no-artifact guard's honest terminal
		// outcome. A running tick that reads without ever writing (measured
		// 2026-09-28/29: a BUILDER-class worker burned 56.7 minutes / 72
		// messages / 40 recon calls with zero writes; 990 sessions fleet-wide
		// in 7 days match the signature, and 383 of the 520 zero-commit ticks
		// joined to them were still recorded outcome=committed) must be
		// abortable with a verdict that is NEITHER 'dry_run' (which reads as
		// a completed-but-empty tick, an honest statement about a tick that
		// FINISHED) nor 'committed' (false credit). The guard aborts the
		// session the way a timeout kill does and records its own verdict.
		//
		// WHY A REBUILD AND NOT AN ALTER: the outcome vocabulary lives in the
		// column's CHECK constraint and SQLite cannot modify a CHECK in
		// place — the same reasoning as v37, which widened this exact
		// constraint for 'deferred'. The rebuild procedure is v37's, carried
		// forward: ownTx (PRAGMA toggling is a no-op inside a transaction),
		// foreign_keys OFF so the tick_workers cascade cannot eat
		// attribution rows while the parent is dropped, BEGIN/COMMIT so a
		// crash mid-rebuild simply re-runs at next boot, DROP TABLE IF
		// EXISTS for idempotence.
		//
		// COLUMN LIST: verbatim from the v37 rebuild's list plus the two v48
		// dispatch columns (dispatch_outcome, dispatch_reason), same types,
		// NULL/NOT NULL and defaults — the copy is positional-safe only
		// because both sides list every column by name in the same order.
		// NOTE the pre-existing v1 CHECK on status allowed 'bogus' via the
		// v37 rebuild too; both CHECKs here carry the EXACT v37 vocabularies
		// plus the one new outcome token ('aborted:no_artifact') — nothing
		// else widens.
		version: 50,
		desc:    "SCHED-GAP-1674: aborted:no_artifact outcome vocabulary — rebuild the ticks table (v37's procedure) widening the outcome CHECK so the builder no-artifact guard can record its own terminal verdict instead of laundering an aborted read-only session through 'dry_run' or 'committed'",
		ownTx:   true,
		stmt: `
PRAGMA foreign_keys=OFF;
BEGIN;
DROP TABLE IF EXISTS ticks_1674;
CREATE TABLE ticks_1674 (
    id            TEXT PRIMARY KEY,
    project_name  TEXT NOT NULL REFERENCES projects(name),
    session_id    TEXT,
    pid           INTEGER DEFAULT 0,
    status        TEXT NOT NULL DEFAULT 'queued' CHECK(status IN ('queued','running','completed','failed','timeout','aborted','deferred')),
    outcome       TEXT CHECK(outcome IN ('committed','dry_run','failed','timeout','aborted','deferred','aborted:no_artifact')),
    spawned_at    TEXT,
    completed_at  TEXT,
    exit_code     INTEGER,
    commits       INTEGER DEFAULT 0,
    files_changed INTEGER DEFAULT 0,
    tokens_in     INTEGER DEFAULT 0,
    tokens_out    INTEGER DEFAULT 0,
    cost_usd      REAL DEFAULT 0.0,
    urgency       REAL DEFAULT 0.0,
    weight_used   INTEGER DEFAULT 0,
    error         TEXT,
    created_at    TEXT NOT NULL,
    heartbeat_at  TEXT,
    orphaned_at   TEXT,
    orphan_reason TEXT,
    nudge_count   INTEGER NOT NULL DEFAULT 0,
    code_commits  INTEGER NOT NULL DEFAULT 0,
    board_commits INTEGER NOT NULL DEFAULT 0,
    bump          INTEGER NOT NULL DEFAULT 0,
    worker_count  INTEGER NOT NULL DEFAULT 0,
    wave_recovery INTEGER NOT NULL DEFAULT 0,
    gateway_trace TEXT NOT NULL DEFAULT '',
    cost_source   TEXT NOT NULL DEFAULT '',
    failure_reason TEXT NOT NULL DEFAULT '',
    slot_wait_ms  INTEGER NOT NULL DEFAULT 0,
    admit_reason  TEXT NOT NULL DEFAULT '',
    nudge_source  TEXT NOT NULL DEFAULT '',
    dispatch_outcome TEXT NOT NULL DEFAULT '' CHECK(dispatch_outcome IN ('', 'yes', 'no')),
    dispatch_reason TEXT NOT NULL DEFAULT '' CHECK(dispatch_reason IN ('', 'dispatched', 'no_work', 'blocked', 'verification_only', 'chose_not_to', 'unavailable'))
);
INSERT INTO ticks_1674 (
    id, project_name, session_id, pid, status, outcome, spawned_at, completed_at,
    exit_code, commits, files_changed, tokens_in, tokens_out, cost_usd, urgency,
    weight_used, error, created_at, heartbeat_at, orphaned_at, orphan_reason,
    nudge_count, code_commits, board_commits, bump, worker_count, wave_recovery,
    gateway_trace, cost_source, failure_reason, slot_wait_ms, admit_reason, nudge_source,
    dispatch_outcome, dispatch_reason
)
SELECT
    id, project_name, session_id, pid, status, outcome, spawned_at, completed_at,
    exit_code, commits, files_changed, tokens_in, tokens_out, cost_usd, urgency,
    weight_used, error, created_at, heartbeat_at, orphaned_at, orphan_reason,
    nudge_count, code_commits, board_commits, bump, worker_count, wave_recovery,
    gateway_trace, cost_source, failure_reason, slot_wait_ms, admit_reason, nudge_source,
    dispatch_outcome, dispatch_reason
FROM ticks;
DROP TABLE ticks;
ALTER TABLE ticks_1674 RENAME TO ticks;
CREATE INDEX IF NOT EXISTS idx_ticks_project_spawned ON ticks(project_name, spawned_at);
CREATE INDEX IF NOT EXISTS idx_ticks_status ON ticks(status);
CREATE INDEX IF NOT EXISTS idx_ticks_status_completed ON ticks(status, completed_at) WHERE completed_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_ticks_project_spawned_cost ON ticks(project_name, spawned_at, cost_usd);
CREATE INDEX IF NOT EXISTS idx_ticks_status_running ON ticks(status) WHERE status = 'running';
COMMIT;
PRAGMA foreign_keys=ON;
`,
	},
	{
		// SCHED-GAP-1674: the guard's per-namespace configuration — a
		// reporter_class flag and the two knobs (T window, N floor), stored
		// as ADD COLUMN ALTERs (no rebuild: the namespaces table carries no
		// CHECK on these, and every existing row reads the honest default).
		//   reporter_class       — 'reporter' exempts the namespace (its
		//                          declared product is a report/DuckBrain
		//                          key, not a commit; the satellite
		//                          -sync/-qa/-pm/-dogfood/-review families
		//                          set this in fleet.toml). '' = builder.
		//   no_artifact_window   — duration string; '' = 20m default.
		//   no_artifact_recon_floor — TEXT int; '' = 25 default (TEXT so an
		//                          operator value and the int default live
		//                          in one column without a NOT NULL flip).
		// The scheduler-side resolver (builder_guard.go) treats unknown
		// values as the defaults — a hand-edited row can never disable or
		// immortalize the guard.
		version: 51,
		desc:    "SCHED-GAP-1674: builder no-artifact guard config on namespaces — reporter_class ('' builder | 'reporter' exempt), no_artifact_window ('' = 20m) and no_artifact_recon_floor ('' = 25)",
		stmt: `
ALTER TABLE namespaces ADD COLUMN reporter_class TEXT NOT NULL DEFAULT '';
ALTER TABLE namespaces ADD COLUMN no_artifact_window TEXT NOT NULL DEFAULT '';
ALTER TABLE namespaces ADD COLUMN no_artifact_recon_floor TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// SCHED-GAP-1674: the RFC3339 instant the guard's first-window nudge
		// fired on a running tick ('' = never nudged). The abort window is
		// measured from the NUDGE, not the spawn, so the operator-visible
		// contract is exactly "one full window after the nudge". Additive
		// ALTER, same shape as every other ticks stamp column.
		version: 52,
		desc:    "SCHED-GAP-1674: guard_nudged_at on ticks — RFC3339 instant of the builder guard's first-window nudge ('' = never); the guard's abort window measures from this stamp",
		stmt: `
ALTER TABLE ticks ADD COLUMN guard_nudged_at TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// SOL-CADENCE / SCHED-GAP-1668: the optional per-lane cadence target
		// the ordering half reads. NULL (no override) derives the target from
		// the durable cooldown pin at read time; 0 explicitly means "no
		// cadence opinion" and preserves legacy ordering; a positive value
		// overrides. Additive ALTER — a live database migrates in place and
		// every existing row reads NULL (derived), never a fabricated target.
		version: 53,
		desc:    "SOL-CADENCE: optional per-lane target_runs_per_day override (NULL derives from cooldown pin, 0 opts out, positive overrides) for measurable cadence ordering and reporting",
		stmt: `
ALTER TABLE projects ADD COLUMN target_runs_per_day REAL CHECK(target_runs_per_day >= 0);
`,
	},
	{
		// DOGFOOD-024: the dashboard's batchCompletedSamples windows over the
		// last ≤20 completed ticks PER PROJECT (ROW_NUMBER PARTITION BY
		// project_name ORDER BY spawned_at DESC) and batchTickHealth windows
		// over the last ≤10 ticks of any status per project. At 78k+ tick
		// rows the first sorted the FULL completed set (idx_ticks_status
		// search + temp B-tree, measured 125ms) and the second sorted the
		// FULL history through idx_ticks_project_spawned's per-partition
		// temp B-tree (measured 284ms) — both on the single serialized
		// connection every render. This covering partial index lets the
		// completed-window query run index-only over completed rows, and
		// reuses idx_ticks_project_spawned (already prefix-complete) for the
		// any-status window. Idempotent IF NOT EXISTS, additive — no query
		// loses its old plan.
		version: 54,
		desc:    "DOGFOOD-024: covering partial index idx_ticks_completed_project_spawned (project_name, spawned_at, completed_at, cost_usd) WHERE status='completed' so the dashboard's per-project completed-tick window scans the index instead of the full 78k-row ticks table",
		stmt: `
CREATE INDEX IF NOT EXISTS idx_ticks_completed_project_spawned
ON ticks(project_name, spawned_at, completed_at, cost_usd)
WHERE status = 'completed';
`,
	},
	{
		// SCHED-GAP-1655: the no_work outcome vocabulary. A tick whose
		// session ran ZERO tool calls is the fleet's measured dominant waste
		// class (261 zero-tool sessions/week); recording it 'dry_run' — the
		// verdict that already means "ran tools, landed no artifact" — made
		// the two classes indistinguishable and the waste unmeasurable.
		// SQLite cannot alter a CHECK in place, so the ticks table is
		// REBUILT with the widened outcome CHECK: v50's procedure verbatim
		// (own-transaction, PRAGMA foreign_keys=OFF around the DROP so the
		// tick_workers child rows survive, full column copy, rename, index
		// restoration). latestMigration is bumped to 55 with this entry.
		version: 55,
		desc:    "SCHED-GAP-1655: no_work and aborted outcome vocabulary — rebuild the ticks table (v50's procedure) widening the outcome CHECK so a zero-tool-call tick records its own terminal verdict instead of collapsing into 'dry_run'",
		ownTx:   true,
		stmt: `
PRAGMA foreign_keys=OFF;
BEGIN;
DROP TABLE IF EXISTS ticks_1655;
CREATE TABLE ticks_1655 (
    id            TEXT PRIMARY KEY,
    project_name  TEXT NOT NULL REFERENCES projects(name),
    session_id    TEXT,
    pid           INTEGER DEFAULT 0,
    status        TEXT NOT NULL DEFAULT 'queued' CHECK(status IN ('queued','running','completed','failed','timeout','aborted','deferred')),
    outcome       TEXT CHECK(outcome IN ('committed','dry_run','failed','timeout','aborted','deferred','aborted:no_artifact','no_work')),
    spawned_at    TEXT,
    completed_at  TEXT,
    exit_code     INTEGER,
    commits       INTEGER DEFAULT 0,
    files_changed INTEGER DEFAULT 0,
    tokens_in     INTEGER DEFAULT 0,
    tokens_out    INTEGER DEFAULT 0,
    cost_usd      REAL DEFAULT 0.0,
    urgency       REAL DEFAULT 0.0,
    weight_used   INTEGER DEFAULT 0,
    error         TEXT,
    created_at    TEXT NOT NULL,
    heartbeat_at  TEXT,
    orphaned_at   TEXT,
    orphan_reason TEXT,
    nudge_count   INTEGER NOT NULL DEFAULT 0,
    code_commits  INTEGER NOT NULL DEFAULT 0,
    board_commits INTEGER NOT NULL DEFAULT 0,
    bump          INTEGER NOT NULL DEFAULT 0,
    worker_count  INTEGER NOT NULL DEFAULT 0,
    wave_recovery INTEGER NOT NULL DEFAULT 0,
    gateway_trace TEXT NOT NULL DEFAULT '',
    cost_source   TEXT NOT NULL DEFAULT '',
    failure_reason TEXT NOT NULL DEFAULT '',
    slot_wait_ms  INTEGER NOT NULL DEFAULT 0,
    admit_reason  TEXT NOT NULL DEFAULT '',
    nudge_source  TEXT NOT NULL DEFAULT '',
    dispatch_outcome TEXT NOT NULL DEFAULT '' CHECK(dispatch_outcome IN ('', 'yes', 'no')),
    dispatch_reason TEXT NOT NULL DEFAULT '' CHECK(dispatch_reason IN ('', 'dispatched', 'no_work', 'blocked', 'verification_only', 'chose_not_to', 'unavailable')),
    guard_nudged_at TEXT NOT NULL DEFAULT ''
);
INSERT INTO ticks_1655 (
    id, project_name, session_id, pid, status, outcome, spawned_at, completed_at,
    exit_code, commits, files_changed, tokens_in, tokens_out, cost_usd, urgency,
    weight_used, error, created_at, heartbeat_at, orphaned_at, orphan_reason,
    nudge_count, code_commits, board_commits, bump, worker_count, wave_recovery,
    gateway_trace, cost_source, failure_reason, slot_wait_ms, admit_reason, nudge_source,
    dispatch_outcome, dispatch_reason, guard_nudged_at
)
SELECT
    id, project_name, session_id, pid, status, outcome, spawned_at, completed_at,
    exit_code, commits, files_changed, tokens_in, tokens_out, cost_usd, urgency,
    weight_used, error, created_at, heartbeat_at, orphaned_at, orphan_reason,
    nudge_count, code_commits, board_commits, bump, worker_count, wave_recovery,
    gateway_trace, cost_source, failure_reason, slot_wait_ms, admit_reason, nudge_source,
    dispatch_outcome, dispatch_reason, guard_nudged_at
FROM ticks;
DROP TABLE ticks;
ALTER TABLE ticks_1655 RENAME TO ticks;
CREATE INDEX IF NOT EXISTS idx_ticks_project_spawned ON ticks(project_name, spawned_at);
CREATE INDEX IF NOT EXISTS idx_ticks_status ON ticks(status);
CREATE INDEX IF NOT EXISTS idx_ticks_status_completed ON ticks(status, completed_at) WHERE completed_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_ticks_project_spawned_cost ON ticks(project_name, spawned_at, cost_usd);
CREATE INDEX IF NOT EXISTS idx_ticks_status_running ON ticks(status) WHERE status = 'running';
CREATE INDEX IF NOT EXISTS idx_ticks_completed_project_spawned
ON ticks(project_name, spawned_at, completed_at, cost_usd)
WHERE status = 'completed';
COMMIT;
PRAGMA foreign_keys=ON;
`,
	},
	{
		// REMOTE-003 (§1 scheduler identity): every row the daemon writes
		// carries the scheduler_id of the scheduler that wrote it — the join
		// key for the whole federation (docs/remote-spec.md §1). Additive
		// ALTERs, no rebuild: a live database migrates in place and every
		// existing row reads '' (honest: written before identity existed).
		//
		// THE BACKFILL runs at BOOT, not here: this migration has no access
		// to the resolved scheduler identity (it lives in the config/env
		// layer, not the schema), and a migration statement is fixed SQL.
		// main.go calls BackfillSchedulerID right after InitDB, claiming the
		// '' rows for the booting scheduler — spec §1: "backfilled with the
		// local id at first boot".
		version: 56,
		desc:    "REMOTE-003: scheduler_id identity column on projects, ticks and events — the writer-attribution join key for federation (docs/remote-spec.md §1)",
		stmt: `
ALTER TABLE projects ADD COLUMN scheduler_id TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN scheduler_id TEXT NOT NULL DEFAULT '';
ALTER TABLE events ADD COLUMN scheduler_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_events_scheduler ON events(scheduler_id, created_at DESC);
`,
	},
	{
		// REMOTE-003 (§2 peer registry): the per-scheduler LOCAL registry of
		// federation peers — one row per peer keyed by its scheduler id, in
		// THIS scheduler's own database (no shared store; spec §2). Freshness
		// is computed at READ time (IsPeerStale) and rendered as a boolean
		// next to the raw last_contact — never a "down" state. Fresh table,
		// no backfill: there are no peers until one registers.
		version: 57,
		desc:    "REMOTE-003: peers table — the per-scheduler local federation peer registry (id, url, version, capabilities, last_contact) backing /api/v1/peers + heartbeat (docs/remote-spec.md §2)",
		stmt: `
CREATE TABLE IF NOT EXISTS peers (
    id            TEXT PRIMARY KEY,
    url           TEXT NOT NULL DEFAULT '',
    version       TEXT NOT NULL DEFAULT '',
    capabilities  TEXT NOT NULL DEFAULT '',
    last_contact  TEXT NOT NULL DEFAULT '',
    registered_at TEXT NOT NULL,
    updated_at    TEXT NOT NULL
);
`,
	},
	{
		// REMOTE-006 (§5 partition contract): the durable idempotency store for
		// inbound federation events. (scheduler_id, event_id) is the spec's
		// idempotency key; the composite PK makes a duplicate insert physically
		// impossible — the writer's `ON CONFLICT DO NOTHING` turns a replayed
		// or re-delivered envelope into a counted no-op (REMOTE-006's dedupe
		// drop), never an error. Fresh table, no backfill: only events received
		// after this lands are dedupe-protected (REMOTE-004's memory window
		// covered the pre-v58 traffic; its pruned ids can resurface as fresh
		// rows, which is the honest store boundary).
		version: 58,
		desc:    "REMOTE-006: remote_events table — the durable idempotency store for inbound peer events keyed by (scheduler_id, event_id), plus per-scheduler last_event high-water marks for replay ordering (docs/remote-spec.md §5)",
		stmt: `
CREATE TABLE IF NOT EXISTS remote_events (
    scheduler_id  TEXT NOT NULL,
    event_id      TEXT NOT NULL,
    kind          TEXT NOT NULL DEFAULT '',
    project       TEXT NOT NULL DEFAULT '',
    tick_id       TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT '',
    ts            TEXT NOT NULL DEFAULT '',
    topic         TEXT NOT NULL DEFAULT '',
    pattern       TEXT NOT NULL DEFAULT '',
    ingested_at   TEXT NOT NULL,
    source        TEXT NOT NULL DEFAULT 'live' CHECK(source IN ('live','replay','replayed-live')),
    PRIMARY KEY (scheduler_id, event_id)
);

CREATE INDEX IF NOT EXISTS idx_remote_events_ingested
ON remote_events(scheduler_id, ingested_at DESC);

CREATE TABLE IF NOT EXISTS remote_events_stats (
    scheduler_id  TEXT PRIMARY KEY,
    last_event_id TEXT NOT NULL DEFAULT '',
    dedupe_drops  INTEGER NOT NULL DEFAULT 0
);
`,
	},
	{
		// SCHED-GAP-1695 requirement 3 (STAMP): record HOW EARLY an admitted
		// tick ran. cooldown_remaining_s is the lane's cooldown left at the
		// moment of admission — 0 for a packer tick that ran on schedule, > 0
		// for a tick admitted ahead of its cooldown (a board wake, an
		// operator manual spawn). It makes the law's invariant MEASURABLE
		// with one query: no row may carry admit_reason='ok' AND
		// cooldown_remaining_s > 0 — 'ok' means "on schedule", so an early
		// row must name its own reason. Additive ALTER, no rebuild; existing
		// rows read 0 (honest: written before the column existed).
		version: 59,
		desc:    "SCHED-GAP-1695: ticks.cooldown_remaining_s — seconds of cooldown left at admission (0 = ran on schedule); the audit column that makes 'no early tick carries admit_reason=ok' a one-query check",
		stmt: `
ALTER TABLE ticks ADD COLUMN cooldown_remaining_s REAL NOT NULL DEFAULT 0;
`,
	},
	{
		// SCHED-GAP-1688 AC5: the end-of-tick hook's switch, resolvable at the
		// LANE and the NAMESPACE, over a global default (the env knob). Tri-
		// state: -1 = inherit (from the namespace, then the global default),
		// 0 = off, 1 = on. Shipping at -1 everywhere means the hook stays
		// exactly as dark as the env default until a family is opted in, which
		// is the row's "default OFF until proven on one family" with the
		// no-op rate measurable before and after. Additive ALTERs, no rebuild.
		version: 60,
		desc:    "SCHED-GAP-1688: idle_intervention switch on projects + namespaces (-1 inherit | 0 off | 1 on) — the per-lane and per-namespace resolution over the global env default",
		stmt: `
ALTER TABLE projects ADD COLUMN idle_intervention INTEGER NOT NULL DEFAULT -1;
ALTER TABLE namespaces ADD COLUMN idle_intervention INTEGER NOT NULL DEFAULT -1;
`,
	},
	{
		// SCHED-GAP-1712: per-lane and per-namespace gateway endpoints. The
		// daemon resolved ONE gateway URL for every project (GatewayConfig
		// carries a single url), so lanes could be DISTINGUISHED by key but
		// never ADDRESSED by endpoint: one Hermes gateway served ~90
		// projects. These columns add the two missing tiers — the lane's own
		// endpoint and its namespace's — leaving [gateway].url as the global
		// fallback. Resolution is lane > namespace > global, applied per tick
		// at dispatch time; both defaults are '' = inherit, so a fleet that
		// sets nothing behaves exactly as before.
		//
		// ticks.* records the RESOLVED endpoint on the ticket row so a
		// dispatch can be audited after the fact: gateway_url is the
		// endpoint the POST went to ('' = no HTTP dispatch: exec spawn, or a
		// row written before this migration), gateway_source names which
		// tier supplied the URL, gateway_key_source which tier supplied the
		// credential. The credential ITSELF is never persisted — the source
		// is the auditable fact, not the secret. Sources are the closed set
		// "lane" | "namespace" | "global" ("" pairs with an empty URL).
		version: 61,
		desc:    "SCHED-GAP-1712: per-lane/per-namespace gateway endpoints (projects.gateway_url, namespaces.gateway_url|gateway_key) and the resolved endpoint recorded per tick (ticks.gateway_url|gateway_source|gateway_key_source)",
		stmt: `
ALTER TABLE projects ADD COLUMN gateway_url TEXT NOT NULL DEFAULT '';
ALTER TABLE namespaces ADD COLUMN gateway_url TEXT NOT NULL DEFAULT '';
ALTER TABLE namespaces ADD COLUMN gateway_key TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN gateway_url TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN gateway_source TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN gateway_key_source TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// SCHED-GAP-1710 (the dispatch leg's receive half): the durable record
		// of the work a tick HANDED OUT over the Crier bus.
		//
		// The scheduler could publish and query, but a tick never dispatched
		// work, so nothing recorded "this lane's tick was handed to agent X".
		// A dispatched unit is not a process: there is no exit code, no
		// stdout pipe and no session id, so the facts that matter — the agent
		// ACTUALLY addressed, the correlation id the answer must carry, the
		// relay's message id, where the relay put it, and the reply — get
		// their own per-tick row instead of being forced into ticks' process
		// columns (session_id/exit_code would have to lie).
		//
		// This is the SCHED-GAP-1665 AC2 record: the target recorded is the
		// one USED (the receipt's agent), never the configured one, and it is
		// readable after the fact for every tick that dispatched. state is a
		// closed vocabulary: dispatched | replied | failed | expired.
		//
		// The reply leg matches on corr_id / message_id, so both are indexed;
		// a tick with no row here never dispatched anything and reads as such
		// (absence of a row is the honest "local tick" signal — no NULL
		// column with no meaning).
		version: 62,
		desc:    "SCHED-GAP-1710: tick_dispatch — the per-tick receipt of work handed to a named agent over the bus (lane, agent used, corr_id, message id, transport, state, reply)",
		stmt: `
CREATE TABLE IF NOT EXISTS tick_dispatch (
    tick_id    TEXT PRIMARY KEY,
    lane       TEXT NOT NULL,
    agent      TEXT NOT NULL,
    corr_id    TEXT NOT NULL,
    message_id TEXT NOT NULL DEFAULT '',
    transport  TEXT NOT NULL DEFAULT '',
    state      TEXT NOT NULL DEFAULT '',
    issued_at  TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL DEFAULT '',
    reply      TEXT NOT NULL DEFAULT '',
    error      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_tick_dispatch_corr ON tick_dispatch(corr_id);
CREATE INDEX IF NOT EXISTS idx_tick_dispatch_message ON tick_dispatch(message_id);
CREATE INDEX IF NOT EXISTS idx_tick_dispatch_state ON tick_dispatch(state);
`,
	},
	{
		// SCHED-GAP-1680: non-commit side effects are a tick ARTIFACT.
		//
		// memory_keys is the count of DuckBrain memory-key WRITES the tick's
		// gateway session transcript observed — the deliverable of a lane
		// whose product is not a git commit (the whole -sync family). It is
		// recorded separately from code_commits / board_commits (which exist)
		// so a sync tick that wrote five verified keys is never derived as
		// outcome=dry_run. 0 = none observed on the measured surface (the
		// session transcript); >0 = that many write-class memory tool calls.
		// A plain additive column, no table rebuild: the value is a new
		// fact, never a widening of an existing CHECK vocabulary.
		version: 63,
		desc:    "SCHED-GAP-1680: ticks.memory_keys — DuckBrain memory-key writes observed in the tick's session transcript, a non-commit artifact class",
		stmt: `
ALTER TABLE ticks ADD COLUMN memory_keys INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		// SCHED-GAP-1707: partial telemetry + watchdog visibility on ticks.
		// A deadline-killed (or watchdog-killed) tick used to finalize with
		// 0/0/0 telemetry — indistinguishable in SQL from an idle session —
		// and nothing recorded how far a wave got before the wall. Four
		// plain additive columns, no table rebuild (same shape as v63):
		//
		//   telemetry_partial          1 = the row's telemetry was persisted
		//                              at a non-terminal kill (tick deadline,
		//                              silence watchdog, stale reap, dispatch
		//                              deadline) and may undercount; 0 = a
		//                              normal terminal accounting. A timeout
		//                              row with telemetry_partial=0/0/0/0 is
		//                              now provably an idle session, never a
		//                              dead one.
		//   telemetry_partial_reason   WHY the row is partial, from the
		//                              closed vocabulary the scheduler package
		//                              owns: 'tick_deadline' | 'session_silent'
		//                              | 'stale_reap' | 'dispatch_deadline'.
		//   session_silence_s          for watchdog kills: the quiet duration
		//                              (no token delta and no tool activity)
		//                              the session accumulated before the
		//                              termination. 0 elsewhere.
		//   workers_terminal           wave convergence: how many of the
		//                              tick's wave workers had reached a
		//                              terminal state when the manifest was
		//                              ingested ('done' rows at ingest time).
		//                              -1 = unmeasured (the -1 sentinel
		//                              convention: never read as a count) —
		//                              legacy rows, serial ticks whose
		//                              manifest never landed, and ticks the
		//                              deadline killed before the foreman
		//                              wrote a manifest.
		version: 64,
		desc:    "SCHED-GAP-1707: timeout visibility on ticks — telemetry_partial + telemetry_partial_reason (a deadline-killed tick's partial telemetry is marked, never indistinguishable from an idle 0/0/0 row), session_silence_s (the quiet duration a watchdog-killed silent session accumulated) and workers_terminal (wave workers terminal before the wall; -1 unmeasured)",
		stmt: `
ALTER TABLE ticks ADD COLUMN telemetry_partial INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ticks ADD COLUMN telemetry_partial_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN session_silence_s INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ticks ADD COLUMN workers_terminal INTEGER NOT NULL DEFAULT -1;
`,
	},
	{
		version: 65,
		desc:    "SCHED-GAP-1726: durable composable usage pools and leases",
		stmt: `
CREATE TABLE IF NOT EXISTS usage_pools (
    pool_id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK(kind IN ('local','host','project')),
    active_limit INTEGER NOT NULL CHECK(active_limit > 0),
    enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
    updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS usage_pool_memberships (
    lane TEXT NOT NULL,
    pool_id TEXT NOT NULL REFERENCES usage_pools(pool_id),
    PRIMARY KEY(lane,pool_id)
);
CREATE TABLE IF NOT EXISTS usage_pool_leases (
    lease_id TEXT PRIMARY KEY,
    tick_id TEXT NOT NULL,
    lane TEXT NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('active','released')),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_usage_pool_leases_unique_tick ON usage_pool_leases(tick_id);
CREATE TABLE IF NOT EXISTS usage_pool_lease_members (
    lease_id TEXT NOT NULL REFERENCES usage_pool_leases(lease_id),
    pool_id TEXT NOT NULL REFERENCES usage_pools(pool_id),
    PRIMARY KEY(lease_id,pool_id)
);
CREATE INDEX IF NOT EXISTS idx_usage_pool_lease_members_pool ON usage_pool_lease_members(pool_id,lease_id);
`,
	},
	{
		version: 66,
		desc:    "SCHED-GAP-1726: persist usage-pool lease owner and expiry; track deferred attempts",
		stmt: `
ALTER TABLE usage_pool_leases ADD COLUMN owner_id TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_pool_leases ADD COLUMN expires_at TEXT NOT NULL DEFAULT '';
CREATE TABLE IF NOT EXISTS usage_pool_deferrals (
    pool_id TEXT NOT NULL REFERENCES usage_pools(pool_id),
    tick_id TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY(pool_id,tick_id)
);
CREATE INDEX IF NOT EXISTS idx_usage_pool_deferrals_tick ON usage_pool_deferrals(tick_id);
`,
	},
	{
		// SCHED-GAP-1681: the tick row must expose HOW MANY gateway POSTs the
		// tick consumed — the GAP-080 transient retry loop (now configurable
		// via --gateway-transient-retries) re-sends the same session after a
		// transport blip, and the merged GatewayPOSTTrace already counts those
		// attempts (trace.Attempts), but the row itself had no column, so an
		// audit asking "did the retry absorb this blip?" had to parse
		// gateway_trace JSON instead of reading SQL. Plain additive column,
		// same shape as v63/v64: 0 = the honest "no gateway POST" (exec
		// spawns, spawn-site refusals, remote dispatch); >=1 = POSTs made,
		// stamped by lifecycle.Complete from the merged trace on every
		// gateway path (completed, failed, deferred, timeout).
		version: 67,
		desc:    "SCHED-GAP-1681: ticks.attempts — gateway POST count per tick (the GAP-080 retry loop's per-attempt accounting, previously only inside the gateway_trace JSON)",
		stmt: `
ALTER TABLE ticks ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		// SCHED-GAP-1682: no-op-by-lane-class. The TRIGGER is the pair
		// (HEAD commit sha, branch name) captured on the lane's workdir
		// BEFORE the foreman runs and again AFTER the tick finishes —
		// stored on the tick row so the verdict is auditable in SQL, not
		// re-derived from git. Zero values are the honest "no workdir / no
		// readable repo" (never a fabricated measurement). noop_flag=1 is
		// written ONLY on the enforcement branch (a FOREMAN-class lane
		// whose verdict is no-op) — a satellite's allowed no-op records
		// its verdict through the noop_guard events, never through this
		// flag, so `noop_flag=1` always means "the lane was told to
		// explain itself". projects.noop_allowed is deliberately NULLABLE:
		// NULL = derive from the lane class (satellites allowed, foremen
		// not), 0/1 = the operator override that wins in BOTH directions.
		version: 68,
		desc:    "SCHED-GAP-1682: no-op by lane class — projects.noop_allowed override (NULL = derive from lane class), ticks pre/post commit+branch trigger capture, ticks.noop_flag",
		stmt: `
ALTER TABLE projects ADD COLUMN noop_allowed INTEGER;
ALTER TABLE ticks ADD COLUMN pre_commit TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN pre_branch TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN pre_board TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN post_commit TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN post_branch TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN noop_flag INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 69,
		desc:    "SCHED-HARNESS-002B: durable coding execution runs, attempts, events, leases, verification, projections, and outbox",
		stmt: `
CREATE TABLE IF NOT EXISTS execution_runs (
    run_id TEXT PRIMARY KEY,
    submitting_authority TEXT NOT NULL,
    submission_idempotency_key TEXT NOT NULL,
    brief_id TEXT NOT NULL,
    brief_revision TEXT NOT NULL,
    brief_digest TEXT NOT NULL,
    tick_id TEXT NOT NULL DEFAULT '', lane TEXT NOT NULL, task_id TEXT NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('submitted','workspace_ready','dispatched','working','input_required','auth_required','connector_completed','verifying','blocked','completed','failed','canceled','rejected','expired')),
    blocked_reason TEXT NOT NULL DEFAULT '',
    current_attempt_generation INTEGER NOT NULL DEFAULT 0 CHECK(current_attempt_generation >= 0),
    verification_state TEXT NOT NULL DEFAULT 'pending' CHECK(verification_state IN ('pending','running','passed','failed','blocked')),
    verdict_id TEXT NOT NULL DEFAULT '', implementation_commit TEXT NOT NULL DEFAULT '',
    integration_commit TEXT NOT NULL DEFAULT '', board_commit TEXT NOT NULL DEFAULT '',
    routing_outcome_id TEXT NOT NULL DEFAULT '', duckbrain_namespace TEXT NOT NULL DEFAULT '',
    duckbrain_key_or_id TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL, updated_at TEXT NOT NULL, durable_completed_at TEXT,
    UNIQUE(submitting_authority, submission_idempotency_key)
);
CREATE INDEX IF NOT EXISTS execution_runs_recovery_idx ON execution_runs(state, updated_at);

CREATE TABLE IF NOT EXISTS workspace_leases (
    lease_id TEXT PRIMARY KEY,
    repository_uri TEXT NOT NULL, base_revision TEXT NOT NULL, branch TEXT NOT NULL,
    host_id TEXT NOT NULL, workspace_path TEXT NOT NULL,
    owner_run_id TEXT NOT NULL REFERENCES execution_runs(run_id), owner_attempt_id TEXT NOT NULL,
    lease_epoch INTEGER NOT NULL CHECK(lease_epoch > 0),
    state TEXT NOT NULL CHECK(state IN ('active','revoked','released','expired')),
    acquired_at TEXT NOT NULL, renewed_at TEXT NOT NULL, expires_at TEXT NOT NULL,
    revoked_at TEXT, revocation_reason TEXT NOT NULL DEFAULT '',
    UNIQUE(repository_uri, branch, host_id, workspace_path, lease_epoch)
);
CREATE UNIQUE INDEX IF NOT EXISTS workspace_leases_one_writer_idx
    ON workspace_leases(repository_uri, branch, host_id, workspace_path) WHERE state='active';
CREATE INDEX IF NOT EXISTS workspace_leases_recovery_idx ON workspace_leases(state, expires_at);

CREATE TABLE IF NOT EXISTS execution_attempts (
    attempt_id TEXT PRIMARY KEY,
    run_id TEXT NOT NULL REFERENCES execution_runs(run_id),
    generation INTEGER NOT NULL CHECK(generation > 0),
    attempt_idempotency_key TEXT NOT NULL UNIQUE,
    state TEXT NOT NULL CHECK(state IN ('submitted','workspace_ready','dispatched','working','input_required','auth_required','connector_completed','verifying','blocked','completed','failed','canceled','rejected','expired')),
    selected_candidate_rank INTEGER NOT NULL CHECK(selected_candidate_rank >= 0),
    requested_model TEXT NOT NULL DEFAULT '', requested_provider TEXT NOT NULL DEFAULT '',
    selected_model TEXT NOT NULL DEFAULT '', selected_provider TEXT NOT NULL DEFAULT '', selected_base_url TEXT NOT NULL DEFAULT '',
    served_model TEXT NOT NULL DEFAULT '', served_provider TEXT NOT NULL DEFAULT '', served_base_url TEXT NOT NULL DEFAULT '',
    route_digest TEXT NOT NULL, route_receipt_json TEXT NOT NULL,
    connector_id TEXT NOT NULL, connector_version TEXT NOT NULL, bunker_profile_id TEXT NOT NULL DEFAULT '',
    native_session_id TEXT NOT NULL DEFAULT '', crier_message_id TEXT NOT NULL DEFAULT '', crier_context_id TEXT NOT NULL DEFAULT '',
    workspace_lease_id TEXT NOT NULL REFERENCES workspace_leases(lease_id), lease_epoch INTEGER NOT NULL CHECK(lease_epoch > 0),
    pid INTEGER, pgid INTEGER, cgroup_or_container_id TEXT NOT NULL DEFAULT '', process_started_at TEXT,
    submitted_at TEXT NOT NULL, started_at TEXT, settled_at TEXT,
    error_json TEXT NOT NULL DEFAULT '', usage_json TEXT NOT NULL DEFAULT '',
    artifact_manifest_uri TEXT NOT NULL DEFAULT '', artifact_manifest_digest TEXT NOT NULL DEFAULT '',
    UNIQUE(run_id, generation)
);
CREATE INDEX IF NOT EXISTS execution_attempts_recovery_idx ON execution_attempts(state, submitted_at);

CREATE TABLE IF NOT EXISTS execution_events (
    event_id INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id TEXT NOT NULL REFERENCES execution_runs(run_id),
    attempt_id TEXT NOT NULL REFERENCES execution_attempts(attempt_id),
    generation INTEGER NOT NULL CHECK(generation > 0), sequence INTEGER NOT NULL CHECK(sequence > 0),
    kind TEXT NOT NULL, proposed_state TEXT NOT NULL DEFAULT '', payload_digest TEXT NOT NULL,
    accepted INTEGER NOT NULL CHECK(accepted IN (0,1)), rejection_reason TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL,
    UNIQUE(attempt_id, sequence)
);
CREATE INDEX IF NOT EXISTS execution_events_run_idx ON execution_events(run_id, event_id);

CREATE TABLE IF NOT EXISTS verification_receipts (
    receipt_id TEXT PRIMARY KEY,
    run_id TEXT NOT NULL REFERENCES execution_runs(run_id), attempt_id TEXT NOT NULL REFERENCES execution_attempts(attempt_id),
    criterion_id TEXT NOT NULL, commit_sha TEXT NOT NULL, tree_sha TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK(state IN ('passed','failed','error')),
    trusted_environment TEXT NOT NULL, argv_json TEXT NOT NULL, exit_code INTEGER,
    artifact_digest TEXT NOT NULL DEFAULT '', verifier_id TEXT NOT NULL, created_at TEXT NOT NULL,
    UNIQUE(run_id, attempt_id, criterion_id, commit_sha)
);

CREATE TABLE IF NOT EXISTS execution_projections (
    run_id TEXT NOT NULL REFERENCES execution_runs(run_id),
    projection TEXT NOT NULL CHECK(projection IN ('task_router','duckbrain','board','notification')),
    state TEXT NOT NULL CHECK(state IN ('pending','working','succeeded','failed','blocked')),
    idempotency_key TEXT NOT NULL, payload_digest TEXT NOT NULL, remote_id TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0), last_error TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL,
    PRIMARY KEY(run_id, projection), UNIQUE(projection, idempotency_key)
);

CREATE TABLE IF NOT EXISTS execution_outbox (
    outbox_id TEXT PRIMARY KEY,
    run_id TEXT NOT NULL REFERENCES execution_runs(run_id), attempt_id TEXT NOT NULL REFERENCES execution_attempts(attempt_id),
    kind TEXT NOT NULL CHECK(kind IN ('execution.dispatch')),
    idempotency_key TEXT NOT NULL UNIQUE, payload_json TEXT NOT NULL, payload_digest TEXT NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('pending','claimed','acked','dead')),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK(attempt_count >= 0),
    available_at TEXT NOT NULL, claimed_by TEXT NOT NULL DEFAULT '', claimed_at TEXT,
    ack_id TEXT NOT NULL DEFAULT '', last_error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS execution_outbox_pending_idx ON execution_outbox(state, available_at, created_at);
`,
	},
	{
		// SCHED-GAP-1700: the lane relationship map — MANY-TO-MANY parent/child
		// edges between lanes, within one namespace or across namespaces.
		//
		// Reference/lookup ONLY: a row here never changes a lane's admission
		// mode, cadence, cooldown, weight, priority or pick order. The
		// scheduler does not read this table; it exists so an operator (or an
		// agent) can answer "who are X's parents", "who are X's children" and
		// "is Y an ancestor of X" without name-suffix heuristics.
		//
		// Deliberately a DIFFERENT relation from projects.parent (SCHED-GAP-
		// 1586), which is the single-parent hierarchy the tree views resolve:
		// that column is the scheduling/nesting shape (one parent, cycle-
		// checked, surfaced in /api/v1/lanes/tree); this table is the free-form
		// association map (many parents AND many children per lane). Neither is
		// derived from the other.
		//
		// Endpoints are NOT foreign keys, matching projects.parent: lane names
		// are soft-deleted (enabled=0) and purgeable, and a purged endpoint must
		// not cascade-delete history or block a write. Writes validate both
		// endpoints against the projects table; a later purge leaves a dangling
		// link that reads back verbatim (namespace falls back to the value
		// recorded at link time).
		//
		// namespace_parent / namespace_child record the endpoint namespaces
		// observed at LINK TIME. Reads prefer the lane's LIVE namespace and fall
		// back to these columns only when the lane row is gone, so a lane moved
		// between namespaces is reported honestly instead of pinning a stale
		// value — and a dangling link keeps the last known namespace instead of
		// an empty string.
		version: 70,
		desc:    "SCHED-GAP-1700: lane_links — many-to-many parent/child lane references within or across namespaces (reference/lookup only, no scheduling effect)",
		stmt: `
CREATE TABLE IF NOT EXISTS lane_links (
    parent_lane      TEXT NOT NULL,
    child_lane       TEXT NOT NULL,
    namespace_parent TEXT NOT NULL DEFAULT '',
    namespace_child  TEXT NOT NULL DEFAULT '',
    note             TEXT NOT NULL DEFAULT '',
    created_at       TEXT NOT NULL,
    created_by       TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (parent_lane, child_lane),
    CHECK (parent_lane <> child_lane)
);
CREATE INDEX IF NOT EXISTS idx_lane_links_parent ON lane_links(parent_lane);
CREATE INDEX IF NOT EXISTS idx_lane_links_child ON lane_links(child_lane);
CREATE INDEX IF NOT EXISTS idx_lane_links_child_ns ON lane_links(child_lane, namespace_child);
`,
	},
	{
		// SCHED-GAP-1665 (the agent half): the scheduler's AGENT REGISTRY —
		// the durable record of the agents work can be handed to, what each
		// one can do, and where it is reachable.
		//
		// Why a table and not the dispatch-targets.jsonl file: a target file
		// answers "which agent runs lane X" (a LANE property, read on the
		// spawn path). It cannot answer "which agents exist, what can they
		// do, and where are they" — and it cannot be written by an operator
		// at runtime without editing a file on the control box. The registry
		// is the inventory; the file stays the lane's routing property.
		//
		// No foreign keys and no lane column: an agent is not owned by a
		// lane (several lanes may share one agent, and one lane may be
		// retargeted), and an unregistered agent must never be able to make
		// a tick unroutable. The registry is ADVISORY for routing — the
		// relay's own 404 is the authority on whether an agent exists —
		// and AUTHORITATIVE for what an explicit targeted dispatch is
		// recorded against (see internal/api/agents.go and
		// internal/scheduler/dispatch_targets.go).
		//
		// capabilities is a free-form comma list, matched token-wise by the
		// list surface (`?capability=dispatch` matches "control, dispatch").
		// endpoint is the agent's declared bus relay base URL; '' inherits
		// the scheduler's configured [crier] url. Fresh table, no backfill:
		// there are no agents until one registers, and an empty registry
		// changes no routing decision.
		version: 71,
		desc:    "SCHED-GAP-1665: agents — the durable agent registry (name, capabilities, endpoint) backing GET/POST /api/v1/agents + DELETE /api/v1/agents/{name} and targeted tick dispatch",
		stmt: `
CREATE TABLE IF NOT EXISTS agents (
    name          TEXT PRIMARY KEY,
    capabilities  TEXT NOT NULL DEFAULT '',
    endpoint      TEXT NOT NULL DEFAULT '',
    registered_at TEXT NOT NULL,
    updated_at    TEXT NOT NULL
);
`,
	},
	{
		// SCHED-GAP-1755 — the 30m per-turn "stalled" deadline ate 50% of
		// duckbrain-sync ticks (55 failures/24h): sync lanes run long DuckBrain
		// HTTP writes that emit NO gateway progress events, so the SSE idle
		// deadline (SCHED-GAP-119) treats a PRODUCTIVE turn as a hung one and
		// kills it at exactly 30m. Mechanism (approach (a) of the row's
		// acceptance criteria): the per-turn deadline becomes PER-NAMESPACE —
		// namespaces.turn_deadline is a duration string, '' = inherit the
		// global 30m knob, '0s' = the namespace is EXEMPT from the per-turn
		// deadline (its /v1/responses POST runs on the tick deadline alone,
		// pre-117 behavior). The migration sets duckbrain-sync to '0s' (its
		// 3h tick timeout is the backstop; a genuinely hung POST there is
		// the tick-timeout class, not the stalled class). Every other
		// namespace keeps '' = global 30m, byte-identical behavior.
		//
		// No project-level tier: the stall census (AC 2) counts by FAMILY,
		// and a family IS a namespace — a single knob per namespace keeps the
		// resolution one query the spawn path already pays for
		// (resolveTickEndpoint joins namespaces).
		version: 72,
		desc:    "SCHED-GAP-1755: namespaces.turn_deadline — per-namespace /v1/responses per-turn deadline ('' = global 30m knob; '0s' = exempt), plus the running-tick project index the stall census reads",
		stmt: `
ALTER TABLE namespaces ADD COLUMN turn_deadline TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_ticks_status_running_project ON ticks(project_name) WHERE status = 'running';
`,
	},
	{
		// SCHED-GAP-1755 (the data half, deliberately its own migration):
		// the duckbrain-sync exemption. A SEPARATE entry, not a trailing
		// statement of v72, because the migration runner Execs each entry as
		// one batch and tolerates only the "duplicate column name" error —
		// on a re-run the ALTER trips that tolerance and the UPDATE would
		// never execute. Splitting keeps the backfill replayable (the
		// regression test deletes the version row and re-migrates to prove
		// the arm the LIVE upgrade takes).
		//
		// Idempotent by predicate: only a row still at the '' default is
		// written, so an operator who has already set a per-family value
		// (including re-inheriting the global knob) is never overridden.
		version: 73,
		desc:    "SCHED-GAP-1755: exempt the duckbrain-sync namespace from the per-turn /v1/responses deadline (turn_deadline='0s') — its DuckBrain HTTP writes emit no gateway progress events, so the 30m idle deadline killed 50% of the family's ticks",
		stmt: `
UPDATE namespaces SET turn_deadline = '0s', updated_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id = 'duckbrain-sync' AND turn_deadline = '';
`,
	},
	{
		// SCHED-GAP-1755 (the QA half). Measured on the live fleet: qa lanes
		// die to the SAME class — several at exactly 30m, the rest at 43-86m
		// after a 30m silent stretch inside a longer QA-battery run (a
		// terminal tool call emits no SSE event while the battery executes).
		// qa is a BUILDER family, so a full exemption would leave a genuine
		// hang burning the whole 3h slot: 2h tolerates a battery and keeps a
		// fail-closed per-turn backstop well under the tick wall.
		version: 74,
		desc:    "SCHED-GAP-1755: qa namespace turn_deadline='2h' — long QA batteries emit no gateway progress events mid-run; 2h keeps a per-turn backstop while stopping the 30m class from eating the family",
		stmt: `
UPDATE namespaces SET turn_deadline = '2h', updated_at = strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id = 'qa' AND turn_deadline = '';
`,
	},
	{
		// SCHED-GAP-16922: SQLite cannot alter a column's declared type in
		// place. Rebuild namespaces so reserved is REAL while copying every
		// existing column and value forward. This is an ownTx migration because
		// the table participates in project foreign keys.
		version: 75,
		desc:    "SCHED-GAP-16922: change namespaces.reserved from INTEGER to REAL for fractional reserved floors",
		ownTx:   true,
		stmt: `
PRAGMA foreign_keys=OFF;
BEGIN;
DROP TABLE IF EXISTS namespaces_new;
CREATE TABLE namespaces_new (
    id          TEXT PRIMARY KEY NOT NULL,
    weight      INTEGER NOT NULL DEFAULT 10 CHECK(weight >= 1 AND weight <= 100),
    reserved    REAL NOT NULL DEFAULT 1 CHECK(reserved >= 0),
    hard_cap    INTEGER NOT NULL DEFAULT 100 CHECK(hard_cap >= 0),
    max_concurrent INTEGER NOT NULL DEFAULT 0 CHECK(max_concurrent >= 0),
    enabled     INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0, 1)),
    description TEXT,
    default_prompt TEXT NOT NULL DEFAULT '',
    model_chain TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at TEXT NOT NULL DEFAULT (datetime('now')),
    wave_enabled INTEGER NOT NULL DEFAULT 0 CHECK(wave_enabled IN (0, 1)),
    wave_tick_timeout TEXT NOT NULL DEFAULT '',
    wave_workers_cap INTEGER NOT NULL DEFAULT 0 CHECK(wave_workers_cap >= 0),
    admission_mode TEXT NOT NULL DEFAULT 'cooldown' CHECK(admission_mode IN ('cooldown','tasks')),
    load_gate TEXT NOT NULL DEFAULT '' CHECK(load_gate IN ('','off')),
    idle_intervention INTEGER NOT NULL DEFAULT -1,
    gateway_url TEXT NOT NULL DEFAULT '',
    gateway_key TEXT NOT NULL DEFAULT '',
    reporter_class TEXT NOT NULL DEFAULT '',
    no_artifact_window TEXT NOT NULL DEFAULT '',
    no_artifact_recon_floor TEXT NOT NULL DEFAULT '',
    turn_deadline TEXT NOT NULL DEFAULT ''
);
INSERT INTO namespaces_new (
    id, weight, reserved, hard_cap, max_concurrent, enabled, description,
    default_prompt, model_chain, created_at, updated_at, wave_enabled,
    wave_tick_timeout, wave_workers_cap, admission_mode, load_gate,
    idle_intervention, gateway_url, gateway_key, reporter_class,
    no_artifact_window, no_artifact_recon_floor, turn_deadline
)
SELECT id, weight, reserved, hard_cap, max_concurrent, enabled, description,
    default_prompt, model_chain, created_at, updated_at, wave_enabled,
    wave_tick_timeout, wave_workers_cap, admission_mode, load_gate,
    idle_intervention, gateway_url, gateway_key, reporter_class,
    no_artifact_window, no_artifact_recon_floor, turn_deadline
FROM namespaces;
DROP TABLE namespaces;
ALTER TABLE namespaces_new RENAME TO namespaces;
COMMIT;
PRAGMA foreign_keys=ON;
`,
	},
	{
		// ACP-SCHED-001: the parent-run → Hermes foreman seam. Additive only —
		// the landed execution tables stay the single run/attempt/event store.
		// execution_runs gains the closed parent lifecycle (queued →
		// foreman_planning → executing → verifying → settled, plus cancelling /
		// uncertain / reconciling) as its own column so the connector-plane
		// `state` vocabulary is untouched, plus the canonical parent brief body
		// and the settlement evidence references. execution_attempts gains the
		// foreman step identity (step, generation) that the just-in-time
		// idempotency key is derived from, the workspace enforcement receipt
		// reference, the start deadline that makes a start timeout uncertain,
		// and the settlement/reconciliation evidence columns.
		//
		// ACP-SCHED-001-R1: the statement is applied idempotently per required
		// column/index (see applyMigrationStatement), so a partially present
		// schema is completed instead of being skipped while the version is
		// recorded, and the backfill derives parent state from durable v69
		// connector/run truth — legacy terminal rows become terminal parents
		// and are never re-queued or re-invokable.
		version: 76,
		desc:    "ACP-SCHED-001: parent-run lifecycle, foreman step identity and JIT attempt evidence columns",
		stmt:    parentRunSchemaStmt + parentRunBackfillStmt,
	},
	{
		// ACP-SCHED-001-R1: repair migration. An interrupted v76 recorded
		// early by a previous runner (or a hand-partial schema) leaves missing
		// columns behind the ledger. Every statement is idempotent per
		// column/index and the backfill is guarded, so this completes the
		// schema and re-derives legacy parent state on any database that
		// believes v76 is done.
		version: 77,
		desc:    "ACP-SCHED-001-R1: repair partial parent-run schema and re-derive legacy parent state",
		stmt:    parentRunSchemaStmt + parentRunBackfillStmt,
	},
	{
		// ACP-SCHED-001-R2: the attempt policy (start/wall timeout, budget,
		// cancellation) is caller-authoritative admission input and must be
		// durable on the attempt row so the exact replay contract can compare
		// every policy field instead of silently replaying a preparation whose
		// policy changed. Additive only; legacy rows keep the zero defaults
		// and are never adopted into a parent.
		version: 78,
		desc:    "ACP-SCHED-001-R2: persist attempt policy fields for the exact replay contract",
		stmt: `
ALTER TABLE execution_attempts ADD COLUMN start_timeout_s INTEGER NOT NULL DEFAULT 0;
ALTER TABLE execution_attempts ADD COLUMN wall_timeout_s INTEGER NOT NULL DEFAULT 0;
ALTER TABLE execution_attempts ADD COLUMN budget_units INTEGER NOT NULL DEFAULT 0;
ALTER TABLE execution_attempts ADD COLUMN cancellation_policy TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// SCHED-GAP-16939: a tick that stalls its per-turn watchdog now
		// ADVANCES to the next eligible hop instead of dying on the first
		// stalled pair, so the tick row must name every hop it tried —
		// otherwise "succeeded first try" and "stalled on hop 1, succeeded
		// on hop 2" read identically (attempts INTEGER from v67 only counts
		// POSTs and gateway_trace carries the LAST attempt's pair).
		// Plain additive column holding a JSON array of
		// {hop, model, provider, duration_ms, reason}. '' = no POST
		// attempt was recorded (exec spawn, spawn-site refusal) — the
		// honest empty, never a fabricated completed row.
		version: 79,
		desc:    "SCHED-GAP-16939: ticks.gateway_attempts — per-hop attempt rows (hop, pair, duration, terminal reason) so a stall-then-advance tick is distinguishable from a first-try success",
		stmt: `
ALTER TABLE ticks ADD COLUMN gateway_attempts TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// Bane 2026-11-03: the orchestration policy (router vs fixed) is a
		// PER-LANE decision, resolved exactly like the model chains:
		// lane > namespace > global env default. Before this the only
		// switch was the process-wide SCHEDULER_FOREMAN_ROUTING_MODE, so a
		// project with a hard-coded model+provider (code-factory →
		// gpt-6.1-sol@openai-codex) could not be pinned without pinning
		// the whole fleet, and the spawn path merged the router's chain
		// OVER the project pin and re-applied the router head on top of
		// it. '' = inherit (namespace, then env), 'router' and 'fixed'
		// are the only explicit values — a typo must NOT silently unpin
		// a foreman, so resolution treats anything unrecognised on a lane
		// as inherit rather than as a routable value.
		version: 80,
		desc:    "Bane 2026-11-03: per-lane routing policy — projects.routing_mode and namespaces.routing_mode ('' = inherit; 'router' | 'fixed'), so a pinned project stays pinned without flipping the whole daemon",
		stmt: `
ALTER TABLE projects ADD COLUMN routing_mode TEXT NOT NULL DEFAULT '';
ALTER TABLE namespaces ADD COLUMN routing_mode TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// S13: one receipt row per hook attempt. No foreign key to ticks on
		// purpose — a PRE receipt is written before the spawn creates the
		// tick row on the gateway path, so an FK would refuse the honest
		// first receipt of every hooked tick. tick_id is indexed instead.
		version: 81,
		desc:    "S13 lane hooks: hook_runs receipts (tick_id, phase, level, hook_id, priority, seq, state, exit_code, duration, output)",
		stmt: `
CREATE TABLE IF NOT EXISTS hook_runs (
    run_id       INTEGER PRIMARY KEY AUTOINCREMENT,
    tick_id      TEXT NOT NULL,
    lane         TEXT NOT NULL,
    phase        TEXT NOT NULL CHECK(phase IN ('pre','post')),
    level        TEXT NOT NULL CHECK(level IN ('global','namespace','lane')),
    hook_id      TEXT NOT NULL,
    priority     INTEGER NOT NULL,
    seq          INTEGER NOT NULL,
    command      TEXT NOT NULL,
    state        TEXT NOT NULL CHECK(state IN ('running','ok','failed','timeout','skipped','busy')),
    exit_code    INTEGER NOT NULL DEFAULT 0,
    started_at   TEXT NOT NULL,
    finished_at  TEXT,
    duration_ms  INTEGER NOT NULL DEFAULT 0,
    attempts     INTEGER NOT NULL DEFAULT 1,
    output       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS hook_runs_tick_idx ON hook_runs(tick_id, phase, seq);
CREATE INDEX IF NOT EXISTS hook_runs_hook_idx ON hook_runs(hook_id, started_at DESC);
`,
	},
	{
		// The receipt recorded the step's COMMAND but not the argv actually
		// handed to it, so a receipt could not answer the only question that
		// matters after a failed hook: what exactly did we send? With
		// placeholders ({lane},{project},{workdir}...) the command string alone
		// does not: the same definition runs different argv for every lane.
		version: 82,
		desc:    "lane hooks: hook_runs.argv records the resolved argv (command + expanded args) a step actually ran",
		stmt: `
ALTER TABLE hook_runs ADD COLUMN argv TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// PERF-005: the seven windowed `ticks` blocks of GET /api/v1/metrics
		// (spawns total / by_namespace / by_outcome, gateway drain_503,
		// outcomes zero-output, tick_duration_ms, stalls — all in
		// internal/api/server_metrics.go) predicate on
		// julianday(spawned_at) / julianday(completed_at). A function call
		// on the column defeats every existing ticks index, so all seven
		// full-scanned the ~101k-row production ticks table on every
		// dashboard render. The julianday() is load-bearing and must NOT be
		// rewritten away: spawned_at/completed_at store MIXED RFC3339
		// formats (UTC "...Z" and local-offset "...-05:00"; 101,610/101,610
		// non-Z rows on the 2026-11-05 fixture), so a raw string bound
		// measurably drops 48 of 251 window rows (19%). Hence expression
		// indexes on the EXACT expression the predicates use — the planner
		// matches `julianday(col) >= julianday(?)` to the indexed
		// expression and seeks.
		//
		// Measured 2026-11-05, paired A/B on a production-scale fixture
		// (101,610 ticks / 879 projects, production DDL, sqlite 3.53.4):
		// the seven blocks 190.1 ms -> 4.4 ms (43x); plans flip from
		// `SCAN ticks` to `SEARCH ticks USING [COVERING] INDEX
		// idx_ticks_spawned_jd (<expr>>?)` / `... idx_ticks_completed_jd`;
		// the five other hot julianday() call sites keep identical plans
		// (pinned by TestPerf005_NoRegressionOtherJuliandayCallSites).
		// Build cost on the fixture: 1.14 s for both, file +3.4 MB; ticks
		// INSERT rate ~100/day, so write amplification is negligible.
		// IF NOT EXISTS matches every sibling index entry (a re-run is a
		// no-op, never a duplicate).
		version: 83,
		desc:    "PERF-005: expression indexes idx_ticks_spawned_jd / idx_ticks_completed_jd on ticks(julianday(spawned_at)) / ticks(julianday(completed_at)) so the seven windowed /api/v1/metrics blocks seek the 24h window instead of scanning tick history (mixed-offset timestamps make the julianday() predicates load-bearing, so the expression is indexed, not the column)",
		stmt: `
CREATE INDEX IF NOT EXISTS idx_ticks_spawned_jd ON ticks(julianday(spawned_at));
CREATE INDEX IF NOT EXISTS idx_ticks_completed_jd ON ticks(julianday(completed_at));
`,
	},
	{
		// PERF-004: the lane_churn enable-per-day count of
		// GET /api/v1/metrics (internal/api/server_metrics.go) predicates on
		// component = 'api' AND message LIKE 'project enabled: % (cascade
		// resume of %)' AND julianday(created_at) >= julianday(?). The
		// julianday() on the column defeats every created_at range, and the
		// surviving events indexes (idx_events_severity from v5,
		// idx_events_scheduler from v56) lead with columns this statement
		// never predicates on, so it full-scanned the events table on every
		// dashboard render.
		//
		// Measured 2026-11-05, paired A/B on a production-scale fixture
		// (1,007,110 events / 9,896 component='api' / exactly 9 pattern
		// matches, git-tracked schema DDL, journal=delete, NO sqlite_stat1 =
		// the stats-less worst case for the planner): 0.286 s -> 0.003 s
		// (n=8 vs n=8 medians, ~95x); the plan flips from `SCAN events`
		// (+ temp b-tree for GROUP BY) to `SEARCH events USING INDEX
		// idx_events_component_created (component=?)` — the equality alone
		// restricts the scan to the ~1% api rows, so no ANALYZE statistics
		// are required. Build cost on the fixture: 2.9 s (one-time, at
		// migration/boot). Deliberately NOT a lexical-window pre-filter:
		// that was measured too and REGRESSED ~20% without sqlite_stat1
		// (0.500 s vs 0.415 s) — the index is the whole change; the handler
		// statement stays byte-identical.
		// IF NOT EXISTS matches every sibling index entry (a re-run is a
		// no-op, never a duplicate).
		version: 84,
		desc:    "PERF-004: index idx_events_component_created on events(component, created_at) so the lane_churn enable-per-day count of /api/v1/metrics seeks the ~1% component='api' rows instead of scanning event history (the julianday() window predicate stays as written — the component equality does the restricting)",
		stmt: `
CREATE INDEX IF NOT EXISTS idx_events_component_created ON events(component, created_at);
`,
	},
	{
		// PERF-006: exit 11 is quiesce-check's named BUSY verdict. It must
		// remain distinguishable from exit 10's named skip in hook_runs,
		// which means widening the CHECK rather than merely relabelling a
		// failed row in the runner. hook_runs has no foreign keys, so the
		// ordinary migration transaction can rebuild it atomically.
		version: 85,
		desc:    "PERF-006: hook_runs.state='busy' distinguishes quiesce-check exit 11 (a process holds the tree) from exit 10 state='skipped' (nothing to do)",
		stmt: `
DROP TABLE IF EXISTS hook_runs_perf006;
CREATE TABLE hook_runs_perf006 (
    run_id       INTEGER PRIMARY KEY AUTOINCREMENT,
    tick_id      TEXT NOT NULL,
    lane         TEXT NOT NULL,
    phase        TEXT NOT NULL CHECK(phase IN ('pre','post')),
    level        TEXT NOT NULL CHECK(level IN ('global','namespace','lane')),
    hook_id      TEXT NOT NULL,
    priority     INTEGER NOT NULL,
    seq          INTEGER NOT NULL,
    command      TEXT NOT NULL,
    state        TEXT NOT NULL CHECK(state IN ('running','ok','failed','timeout','skipped','busy')),
    exit_code    INTEGER NOT NULL DEFAULT 0,
    started_at   TEXT NOT NULL,
    finished_at  TEXT,
    duration_ms  INTEGER NOT NULL DEFAULT 0,
    attempts     INTEGER NOT NULL DEFAULT 1,
    output       TEXT NOT NULL DEFAULT '',
    argv         TEXT NOT NULL DEFAULT ''
);
INSERT INTO hook_runs_perf006 (
    run_id, tick_id, lane, phase, level, hook_id, priority, seq, command,
    state, exit_code, started_at, finished_at, duration_ms, attempts, output, argv
)
SELECT
    run_id, tick_id, lane, phase, level, hook_id, priority, seq, command,
    state, exit_code, started_at, finished_at, duration_ms, attempts, output, argv
FROM hook_runs;
DROP TABLE hook_runs;
ALTER TABLE hook_runs_perf006 RENAME TO hook_runs;
CREATE INDEX IF NOT EXISTS hook_runs_tick_idx ON hook_runs(tick_id, phase, seq);
CREATE INDEX IF NOT EXISTS hook_runs_hook_idx ON hook_runs(hook_id, started_at DESC);
`,
	},
	{
		// SCHED-GAP-17000: dry-run throttle. projects.no_progress_ticks already
		// counts CONSECUTIVE no-artifact ticks (the streak), but the schema had
		// nowhere to say how long a lane may keep that up before the scheduler
		// stops spending spawns on it. NULL/0 = the documented default
		// (DefaultDryRunThrottle); a stored value is validated to be >=
		// DryRunWarnStreak so a suspension can never land before the warning
		// line it is meant to follow.
		version: 86,
		desc:    "SCHED-GAP-17000: projects.dry_run_throttle — consecutive no-artifact ticks after which a lane is cooldown-pinned and suspended (NULL/0 = default 10)",
		stmt: `
ALTER TABLE projects ADD COLUMN dry_run_throttle INTEGER;
`,
	},
	{
		// RELEASE-048: late-commit reconciliation bookkeeping on ticks.
		//
		// reconciled_at is the reconciliation pass's own watermark: NULL =
		// never reconciled, a timestamp = the LAST time the pass measured
		// this row's window. It is written on EVERY check (annotating or
		// not), so a failed row whose commits are still zero is re-checked
		// only after the recheck interval — not on every eval pass — and a
		// row whose commits were annotated (commits > 0) drops out of the
		// candidate set by the commits=0 filter alone. The status column is
		// NEVER touched: reconciliation is artifact accounting, not a
		// verdict rewrite.
		version: 87,
		desc:    "RELEASE-048: ticks.reconciled_at — watermark of the last failed/timeout late-commit reconciliation check (NULL = never reconciled)",
		stmt: `
ALTER TABLE ticks ADD COLUMN reconciled_at TEXT;
`,
	},
	{
		// SCHED-GAP-17002: wake tables. A persisted promise to run a lane at a
		// future time or on an external event, created via the API. Runtime
		// scheduling state (the ticks class), so it lives in scheduler.db —
		// NOT the git-backed JSONL tier, which is for config and append-only
		// ledgers. Rows are never deleted: cancel/skip are states, and the
		// table is the audit of who asked for what and what came of it.
		version: 88,
		desc:    "SCHED-GAP-17002: wakes table — persisted future wake-ups (at|daily|external) that run a lane",
		stmt: `
CREATE TABLE IF NOT EXISTS wakes (
	id             TEXT PRIMARY KEY,
	project        TEXT NOT NULL,
	kind           TEXT NOT NULL,
	at_time        TEXT,
	daily_hhmm     TEXT,
	payload        TEXT,
	state          TEXT NOT NULL,
	created_by     TEXT,
	created_at     TEXT NOT NULL,
	fired_at       TEXT,
	fired_tick_id  TEXT,
	note           TEXT
);
CREATE INDEX IF NOT EXISTS wakes_state_idx ON wakes(state, at_time);
`,
	},
	{
		// PERF-008 and PERF-009: windowed observatory reads use created_at,
		// while listTicks orders by the base spawned_at column rather than the
		// COALESCE projection alias. Both indexes are one append-only migration.
		version: 89,
		desc:    "PERF-008/PERF-009: indexes for observatory windows and ticks ordering",
		stmt: `
CREATE INDEX IF NOT EXISTS idx_ticks_created ON ticks(created_at);
CREATE INDEX IF NOT EXISTS idx_ticks_spawned ON ticks(spawned_at);
`,
	},
	{
		// SCHED-SHUTDOWN-001: operator abort is a distinct lifecycle outcome.
		version: 90,
		desc:    "SCHED-SHUTDOWN-001: aborted tick audit and persisted resume selection",
		stmt: `
ALTER TABLE ticks ADD COLUMN abort_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN drain_succeeded INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ticks ADD COLUMN selected_row_ids TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// SCHED-GAP-16947: the closed-vocabulary reason code on every
		// concluded tick, the explicit tokens_out-unavailable mark, and the
		// derivation annotation the Oct 10-12 repair pass writes.
		//
		// MEASURED (2026-10-29, 7 days of ticks): failure_reason was empty on
		// 100% of dry ticks and the classification read 'completed' for every
		// instrumented row — the schema could not say WHY a tick produced
		// nothing. Five mechanisms collapsed into one `dry_run` bucket: a
		// model-declared no-op (noop_flag=1 on 93% of foreman dry ticks),
		// real work with no landed artifact (pre==post on 1,154/1,155 dry
		// ticks), a session with no output at all (22.5% of dry traces carry
		// no tokens_out; 96/473 instrumented dry ticks overran their own
		// deadline), ticks that never opened a session by design, and a
		// 2026-10-10..12 lane blackout booked as idle (2,701 zero-token dry
		// ticks). This migration is the SCHEMA half; the codes are stamped by
		// every conclusion path from here on, and the historical block is
		// reclassified by the reason-code repair pass
		// (internal/database/reason_code_repair.go, cmd/reason-code-repair),
		// which annotates its derivation instead of rewriting history.
		//
		// ADDITIVE ALTER, NO REBUILD: SQLite allows ADD COLUMN with a CHECK
		// whose constant expression every existing row satisfies — and it
		// does: the DEFAULT '' passes (empty = productive tick / legacy row,
		// the same honest-empty convention failure_reason uses on successful
		// rows). The CHECK enforces the closed vocabulary plus the
		// `unknown:<raw>` escape hatch; BARE unknown forms are deliberately
		// REJECTED — 'unknown' is not in the IN list and has no colon, and
		// 'unknown:' fails length(reason_code) > 8 (the prefix alone must
		// carry at least one character of raw signal). The vocabulary itself
		// lives in internal/database/reason_code.go; TickReasonCodeIsValid is
		// the Go twin of this constraint, and
		// TestSCHEDGAP16947_ClosedVocabularyRejectedAtSchema proves a bogus
		// value is rejected by the DB, not just by Go.
		//
		// tokens_out_unavailable is the explicit-unavailable mark (AC3):
		// '' = tokens_out is a real measurement (a genuine 0 included);
		// non-empty = the raw reason it is NOT (no session telemetry, a
		// simulated tick, a remote dispatch whose usage never reached this
		// scheduler, a gateway envelope that carried no usage object). The
		// value column stays an INTEGER — readers scan it into int64
		// everywhere — so "unavailable" rides the companion reason, never an
		// absent key or a lying 0.
		//
		// reason_code_derivation annotates a code written by the REPAIR pass
		// (a derivation plus the evidence it read), so a repaired row can
		// never be mistaken for a first-hand finalization stamp. '' = stamped
		// by a live conclusion path (or never stamped: legacy rows).
		version: 91,
		desc:    "SCHED-GAP-16947: ticks.reason_code (closed vocabulary {no_work,model_noop,no_artifact,malformed_tool_call,deadline_exceeded,not_spawned,lane_unavailable} + unknown:<raw>) on every concluded tick, ticks.tokens_out_unavailable (explicit unavailable-with-reason mark), ticks.reason_code_derivation (repair-pass annotation)",
		stmt: `
ALTER TABLE ticks ADD COLUMN reason_code TEXT NOT NULL DEFAULT '' CHECK(reason_code = '' OR reason_code IN ('no_work', 'model_noop', 'no_artifact', 'malformed_tool_call', 'deadline_exceeded', 'not_spawned', 'lane_unavailable') OR (reason_code GLOB 'unknown:*' AND length(reason_code) > 8));
ALTER TABLE ticks ADD COLUMN tokens_out_unavailable TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN reason_code_derivation TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// SCHED-GAP-16936: the recovery probe + the capped repair re-dispatch
		// ledger. Two measurements the platform could not express before:
		//
		//  1. A tick that ended dry and a tick that never got started read
		//     IDENTICALLY: "nothing happened". The probe distinguishes the two
		//     states of the WORKTREE at finalization — genuinely clean
		//     (no_changes) versus holding uncommitted content a later tick
		//     could harvest (recovery_available). recovery_state is a closed
		//     vocabulary and recovery_detail carries the counts + the paths
		//     the verdict was derived from, so the verdict is auditable
		//     without re-running git.
		//  2. A failed tick with runnable leftovers may be re-dispatched for
		//     REPAIR at most twice. repair_attempt records the attempt number
		//     the row CAUSED (0 = none), repair_cause records why — either the
		//     recovery evidence that justified it or the reason it was
		//     refused (cap reached, nothing runnable). The cap is enforced in
		//     Go (decideRepairRedispatch) rather than by a CHECK: a rejected
		//     write would strand a tick mid-finalization, and the row must
		//     always be able to record the refusal itself.
		//
		// ADDITIVE ALTERs, no rebuild. '' is the honest "not owed" for
		// recovery_state (a productive tick, or a legacy row) — the same
		// empty-string convention failure_reason and reason_code use.
		version: 92,
		desc:    "SCHED-GAP-16936: ticks.recovery_state (closed vocabulary {'', no_changes, recovery_available, not_probed}) + recovery_detail on dry ticks, ticks.repair_attempt + repair_cause for the capped (max 2) repair re-dispatch ledger",
		stmt: `
ALTER TABLE ticks ADD COLUMN recovery_state TEXT NOT NULL DEFAULT '' CHECK(recovery_state = '' OR recovery_state IN ('no_changes', 'recovery_available', 'not_probed'));
ALTER TABLE ticks ADD COLUMN recovery_detail TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN repair_attempt INTEGER NOT NULL DEFAULT 0 CHECK(repair_attempt >= 0);
ALTER TABLE ticks ADD COLUMN repair_cause TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// PERF-010: metricsEscalations (internal/api/server_metrics.go, the
		// escalations block of GET /api/v1/metrics) predicates on
		// severity IN ('CRITICAL','HIGH') AND julianday(created_at) >=
		// julianday(?) and groups by date(created_at), severity, component.
		// The julianday() on created_at defeats the created_at tail of every
		// existing events index: idx_events_severity (v5) seeks the severity
		// equality but its tail is a plain DESC column, so the planner runs
		// `SEARCH events USING INDEX idx_events_severity (severity=?)` and
		// then evaluates julianday() on EVERY CRITICAL/HIGH row (~516k of
		// 1.53M on the fixture) before the window filter; and
		// idx_events_component_created (v84) leads on a column this
		// statement never predicates on.
		//
		// The index is on the EXACT expression the predicates use — same
		// pattern as v83: created_at stores MIXED RFC3339 formats (UTC
		// "...Z" and local-offset "...-05:00"), so a plain (severity,
		// created_at) index cannot serve the julianday() bound and the
		// expression is load-bearing; the severity equality restricts the
		// index range so no ANALYZE statistics are required.
		//
		// Measured 2026-11-28, paired A/B (3 cycles, n=3 medians) on a
		// production-scale fixture (1,531,772 events, production DDL, the
		// staging fixture from the filing lane): control median 0.39 s ->
		// candidate median 0.19 s (~2.1x; the filing lane's first run
		// measured 0.73 s -> 0.27 s under higher load). The plan flips from
		// `SEARCH events USING INDEX idx_events_severity (severity=?)` to
		// `SEARCH events USING INDEX idx_events_severity_created_jd
		// (severity=? AND <expr>>?)` — the window rows only. Grouped
		// output is byte-identical before/after (pinned by
		// TestPerf010_...AtProductionScale). Deliberately NOT measured
		// against the live daemon: applying v93 to the live scheduler's
		// ~18 GB production DB happens at the next daemon restart, and
		// this worker does not restart or probe the live scheduler.
		// IF NOT EXISTS matches every sibling index entry (a re-run is a
		// no-op, never a duplicate).
		version: 93,
		desc:    "PERF-010: index idx_events_severity_created_jd on events(severity, julianday(created_at)) so the metricsEscalations block of /api/v1/metrics seeks the CRITICAL/HIGH window rows instead of scanning event history (mixed-offset timestamps make the julianday() predicate load-bearing, so the expression is indexed, not the column)",
		stmt: `
CREATE INDEX IF NOT EXISTS idx_events_severity_created_jd ON events(severity, julianday(created_at));
`,
	},
	{
		// SCHED-GAP-17022: the fresh attempt a resumed_after_abort resume
		// spawns records its own marker. The per-tick BOARD-ROW selection
		// receipt itself needs NO new store: migration 90 already declared
		// ticks.selected_row_ids ("persisted resume selection") — the
		// defect was its SOURCE (the abort path fed it lane names from
		// tick_dispatch; the fix feeds it the tick's real row ids at
		// admission and reads the same ids back at abort). What the schema
		// lacked is the durable record ON THE RESUMED row: which fresh
		// attempt resumed which aborted tick, queryable per tick.
		version: 94,
		desc:    "SCHED-GAP-17022: resumed_after_abort + resumed_from_tick on ticks — the fresh attempt's durable resume marker",
		stmt: `
ALTER TABLE ticks ADD COLUMN resumed_after_abort INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ticks ADD COLUMN resumed_from_tick TEXT NOT NULL DEFAULT '';
`,
	},
	{
		// SCHED-GAP-17007 M2: the event-driven admission watermark. A lane
		// that declares event_source consumes an event stream instead of
		// polling its board; its admission decision keys on whether that
		// stream has produced anything since the lane's last spawn:
		//
		//   event_source         — the stream key the lane consumes. ''
		//                        (the default for every pre-existing row)
		//                        means the lane is NOT event-driven and no
		//                        gate below reads the other two columns.
		//   event_watermark      — the stream's CURRENT head as last observed
		//                        by the ingest path (IngestRemoteEvent bumps
		//                        every lane consuming that source).
		//   event_watermark_seen — the head as it stood when the lane's last
		//                        tick was dispatched, stamped by the spawn
		//                        path. NULL = the lane has never been
		//                        dispatched, so no baseline exists and the
		//                        watermark cannot be "unmoved" — the first
		//                        tick always runs.
		//
		// The scheduler skips such a lane PRE-ROW (before any board read)
		// exactly when event_watermark_seen IS NOT NULL and equals
		// event_watermark: no events since the last spawn means nothing new
		// to work on, and spawning would burn a session to rediscover that.
		// All three columns are ADDITIVE ALTERs; no rebuild.
		version: 95,
		desc:    "SCHED-GAP-17007 M2: projects.event_source / event_watermark / event_watermark_seen — the event-driven admission watermark (skip pre-row while the stream is unmoved since the last spawn)",
		stmt: `
ALTER TABLE projects ADD COLUMN event_source TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN event_watermark TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN event_watermark_seen TEXT;
`,
	},
	{
		// SCHED-GAP-17089 (lever 4, owner ruling 2026-11-29): an
		// infra-class failed tick does not count as that iteration — the
		// tick goes back to the head of the line and the lane requeues at
		// the next evaluation, bounded by a 3-consecutive-infra-retry cap
		// that falls back to normal cadence.
		//
		//   infra_streak — the persistent count of CONSECUTIVE infra-class
		//                  (host-caused per the SCHED-GAP-173 single
		//                  authority) terminal tick failures. Written by
		//                  lifecycle.Complete in the same finalization
		//                  UPDATE that stamps last_tick_status: +1 on an
		//                  infra-class failed/timeout tick, reset to 0 by
		//                  any completed tick or work-caused terminal tick,
		//                  untouched by aborted/deferred rows.
		//
		// SQL-auditable like the v38 last_tick_status precedent:
		//   SELECT name, infra_streak FROM projects WHERE infra_streak >= 3;
		// names every lane pacing on normal cadence because it exhausted
		// its requeues. The column is deliberately NOT
		// projects.consecutive_failures: SCHED-GAP-143 leaves that counter
		// untouched for transport-class failures, and FailureBackoff
		// (S-GAP-001) and auto-disable (SCHED-GAP-018/134) read it — an
		// infra retry must never accelerate a lane's backoff or arm its
		// breaker. ADDITIVE ALTER; no rebuild. Default 0: a lane that
		// never ticked is not mid-retry.
		version: 96,
		desc:    "SCHED-GAP-17089: projects.infra_streak — consecutive infra-class (host-caused) terminal failures; the lane requeues at the head of the line while the streak is below the 3-retry cap and paces on normal cadence at/after it (streak never reuses consecutive_failures, SCHED-GAP-143)",
		stmt: `
ALTER TABLE projects ADD COLUMN infra_streak INTEGER NOT NULL DEFAULT 0;`,
	},
	{
		// SCHED-GAP-17090: the commit-discipline resume ledger. When a tick
		// finalizes COMPLETED and DRY (no commit, no file delta, no memory key)
		// and its recovery probe says recovery_available (uncommitted CONTENT
		// in the worktree — bookkeeping under .coding-hermes/ never counts),
		// the scheduler re-queues ONE nudge tick for the SAME lane that
		// resumes the session: commit what you already produced, or hand it
		// off — never start new work. The nudge is bounded: at most
		// MaxCommitDisciplineNudgesPerLanePerDay (2) per lane per UTC day,
		// enforced by COUNT on this table, so the enforcement and the audit
		// trail are the SAME rows — a SQL query answers "how many nudges did
		// this lane spend and on what evidence". Every fired nudge is a row
		// here BEFORE the spawn: no row, no nudge; a row whose nudge spawn
		// failed is still visible (the caller logs and walks on — fail-closed,
		// the normal dry handling already ran and is never re-done).
		version: 97,
		desc:    "SCHED-GAP-17090: commit_discipline_nudges — the capped, SQL-auditable ledger for dry-tick commit-discipline resume nudges",
		stmt: `
CREATE TABLE IF NOT EXISTS commit_discipline_nudges (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    project_name  TEXT NOT NULL,
    from_tick_id  TEXT NOT NULL,
    nudge_tick_id TEXT NOT NULL,
    session_id    TEXT NOT NULL DEFAULT '',
    dirty_paths   TEXT NOT NULL DEFAULT '',
    created_at    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_cdn_project_created ON commit_discipline_nudges(project_name, created_at);

`,
	},
	{
		// SCHED-GAP-17092: the noop-retry ledger. When a tick finalizes
		// COMPLETED and DRY (no commit, no file delta, no memory key) with
		// recovery_state = no_changes (the auger class — the model ran, did
		// nothing, clean tree) and the lane board still holds >= 2 ready
		// independent rows (the ONE shared scanner boardWorkableRows), the
		// scheduler re-dispatches the NEXT ready row within the same tick
		// budget — at most ONE retry per finalizing tick, never chained (a
		// tick that is itself a noop-retry never re-arms the lever; the
		// refusal below is keyed on retry_tick_id, not id spelling). The cap
		// is a COUNT on this table keyed by from_tick_id, so enforcement and
		// audit trail are the SAME rows — one SQL query answers which ready
		// row a dry tick re-dispatched, with which evidence. Every fired
		// retry is a row here BEFORE the spawn: no row, no retry; a row whose
		// spawn failed is still visible (the caller logs and walks on —
		// fail-closed, the normal dry handling already ran and is never
		// re-done).
		version: 98,
		desc:    "SCHED-GAP-17092: noop_retries — the per-tick-capped, SQL-auditable ledger for dry-tick (no_changes) noop re-dispatch of the next ready row",
		stmt: `
CREATE TABLE IF NOT EXISTS noop_retries (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    project_name      TEXT NOT NULL,
    from_tick_id      TEXT NOT NULL,
    retry_tick_id     TEXT NOT NULL,
    ready_rows        INTEGER NOT NULL DEFAULT 0,
    dispatched_row_id TEXT NOT NULL DEFAULT '',
    evidence          TEXT NOT NULL DEFAULT '',
    created_at        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_nrt_project_created ON noop_retries(project_name, created_at);
CREATE INDEX IF NOT EXISTS idx_nrt_from_tick ON noop_retries(from_tick_id);
CREATE INDEX IF NOT EXISTS idx_nrt_retry_tick ON noop_retries(retry_tick_id);

`,
	},
	{
		version: 99,
		desc:    "SCHED-GAP-16943: bunker execution accounting",
		stmt: `
ALTER TABLE ticks ADD COLUMN executor TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN executor_model TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN executor_provider TEXT NOT NULL DEFAULT '';
ALTER TABLE ticks ADD COLUMN model_http INTEGER;
ALTER TABLE ticks ADD COLUMN build_exit INTEGER;
ALTER TABLE ticks ADD COLUMN run_exit INTEGER;
ALTER TABLE ticks ADD COLUMN command_exit INTEGER;
`,
	},
	{
		version: 100,
		desc:    "SCHED-GAP-16985: ticks.adopted_at — durable marker for restart-adopted gateway ticks so a lost terminal state is distinguishable",
		stmt: `
ALTER TABLE ticks ADD COLUMN adopted_at TEXT NOT NULL DEFAULT '';
`,
	},
}

// parentRunSchemaStmt is the complete ACP-SCHED-001 parent-run schema
// addition. It is shared by v76 and the v77 repair migration and is applied
// idempotently per statement: each ALTER/CREATE either lands or is skipped as
// already present, and the version is recorded only once every required
// column and index exists.
const parentRunSchemaStmt = `
ALTER TABLE execution_runs ADD COLUMN parent_state TEXT NOT NULL DEFAULT 'queued';
ALTER TABLE execution_runs ADD COLUMN parent_state_updated_at TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_runs ADD COLUMN parent_brief_json TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_runs ADD COLUMN foreman_invocation_id TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_runs ADD COLUMN foreman_invoked_at TEXT;
ALTER TABLE execution_runs ADD COLUMN cancel_requested_at TEXT;
ALTER TABLE execution_runs ADD COLUMN cancel_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_runs ADD COLUMN max_active_attempts INTEGER NOT NULL DEFAULT 1;
ALTER TABLE execution_runs ADD COLUMN parent_deadline_at TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_runs ADD COLUMN parent_budget_json TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_runs ADD COLUMN cancellation_policy TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_runs ADD COLUMN terminal_outcome_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_runs ADD COLUMN connector_settlement_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_runs ADD COLUMN independent_verification_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_runs ADD COLUMN quiescence_receipt_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_runs ADD COLUMN parent_settled_at TEXT;

ALTER TABLE execution_attempts ADD COLUMN step_id TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_attempts ADD COLUMN step_generation INTEGER NOT NULL DEFAULT 0;
ALTER TABLE execution_attempts ADD COLUMN enforcement_receipt_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_attempts ADD COLUMN start_deadline_at TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_attempts ADD COLUMN brief_digest TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_attempts ADD COLUMN terminal_outcome_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_attempts ADD COLUMN connector_settlement_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_attempts ADD COLUMN independent_verification_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_attempts ADD COLUMN quiescence_receipt_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE execution_attempts ADD COLUMN reconciled_no_start INTEGER NOT NULL DEFAULT 0;

CREATE UNIQUE INDEX IF NOT EXISTS execution_attempts_step_gen_idx
    ON execution_attempts(run_id, step_id, step_generation) WHERE step_id != '';
CREATE INDEX IF NOT EXISTS execution_runs_parent_state_idx ON execution_runs(parent_state, updated_at);
`

// parentRunBackfillStmt derives parent state from durable v69 connector/run
// truth exactly once per legacy row: terminal rows (completed/failed/canceled/
// rejected/expired) become terminal parents and can never be queued or
// re-invoked as fresh parents, while in-flight rows keep running as
// executing. The guard `parent_brief_json=”` restricts the backfill to
// pre-seam rows; seam-admitted parents carry their canonical brief from the
// first transaction. Re-running it is a no-op on already-derived rows.
const parentRunBackfillStmt = `
UPDATE execution_runs SET parent_state='settled',
    parent_state_updated_at=COALESCE(durable_completed_at, updated_at)
    WHERE parent_brief_json='' AND parent_state='queued'
      AND state IN ('completed','failed','canceled','rejected','expired');
UPDATE execution_runs SET parent_state='executing', parent_state_updated_at=updated_at
    WHERE parent_brief_json='' AND parent_state='queued';
`

// laneOutputBackfillStmt initializes the four family output counts from tick
// history in the SAME migration that adds the columns, so the counters are
// truthful from the first deploy instead of reading 0 over years of recorded
// output. The predicate (LaneOutputTickWhere) is the SQL twin of the Go
// predicate in internal/scheduler/lane_output.go recordLaneFamilyOutput,
// including the unmeasured -1/-1 fall-open to the raw commit claim, so
// history and runtime can never disagree about what counts as output.
// The per-family scoping uses the namespace CASE — the same mapping
// laneFamily applies at runtime (sync lives under the duckbrain-sync slug).
// Streaks are NOT backfilled: a streak is live state about the LAST N ticks
// in order; recomputing it from unordered history would need a window
// function over created_at (ties break the order). A fresh streak starts at
// 0 and reaches the threshold in at most 8 live ticks — conservative: it
// can only delay an alert, never fabricate one.
const laneOutputBackfillStmt = `UPDATE projects SET
	qa_output_count = (SELECT COUNT(*) FROM ticks WHERE project_name = projects.name AND projects.namespace_id = 'qa' ` + LaneOutputTickWhere + `),
	pm_output_count = (SELECT COUNT(*) FROM ticks WHERE project_name = projects.name AND projects.namespace_id = 'pm' ` + LaneOutputTickWhere + `),
	sync_output_count = (SELECT COUNT(*) FROM ticks WHERE project_name = projects.name AND projects.namespace_id IN ('sync','duckbrain-sync') ` + LaneOutputTickWhere + `),
	dogfood_output_count = (SELECT COUNT(*) FROM ticks WHERE project_name = projects.name AND projects.namespace_id = 'dogfood' ` + LaneOutputTickWhere + `)`

// LaneOutputTickWhere is the per-tick output predicate shared by the v47
// backfill and any future repair tool: terminal ticks (completed | timeout —
// deferred never ran a foreman turn) whose commit anatomy records output.
// Exported so tests outside the package can execute the same SQL the
// migration runs, pinning the counts against the runtime accounting.
//
// DELIBERATE v47/runtime DIVERGENCE (SCHED-GAP-1680): this predicate is
// FROZEN at the git-artifact columns the v47 backfill could see. The runtime
// predicate (lane_output.go recordLaneFamilyOutput) additionally counts the
// v63 non-commit leg (memory_keys > 0). The const cannot be widened to match:
// migration v47 runs BEFORE v63 adds the column, so a fresh database would
// fail the ladder with "no such column: memory_keys". The backfill is
// therefore a historical approximation (git artifacts only) and the runtime
// path is authoritative; a repair tool that wants the honest number must
// apply the runtime predicate, not this one.
const LaneOutputTickWhere = `AND status IN ('completed','timeout')
	AND (
		COALESCE(code_commits, 0) > 0
		OR COALESCE(board_commits, 0) > 0
		OR (COALESCE(code_commits, 0) < 0 AND COALESCE(commits, 0) > 0)
	)`

// Migrate applies all pending migrations to db. Already-applied migrations
// are skipped, so this is safe to call on every startup (including against
// a freshly created schema).
func Migrate(ctx context.Context, db *sql.DB) error {
	return applyMigrations(ctx, db, migrations)
}

// applyMigrations runs the given ordered migrations against db. Tests use it
// to build partially migrated databases (for example a populated v69 schema)
// without a second migration runner.
func applyMigrations(ctx context.Context, db *sql.DB, list []migration) error {
	if _, err := db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS migrations (
    version   INTEGER PRIMARY KEY,
    desc      TEXT NOT NULL,
    applied_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
);
`); err != nil {
		return fmt.Errorf("create migrations table: %w", err)
	}

	for _, m := range list {
		applied, err := migrationApplied(ctx, db, m.version)
		if err != nil {
			return err
		}
		if applied {
			continue
		}

		if m.ownTx {
			// A table-rebuild migration owns its transaction: it must toggle
			// `PRAGMA foreign_keys` (a no-op inside a transaction), so the
			// runner cannot wrap it. Enforcement is re-asserted here no matter
			// how the statement ends — a failure path must never leave the
			// daemon's single connection unenforced (migration 37's DROP TABLE
			// would then cascade-delete tick_workers rows on a later retry).
			//
			// The rebuild and the version INSERT are therefore NOT one atomic
			// unit: a crash between them re-runs the migration on the next boot.
			// That is why such a migration must be idempotent by construction
			// (v37's DROP TABLE IF EXISTS + full re-copy).
			merr := func() error {
				defer func() { _, _ = db.ExecContext(ctx, `PRAGMA foreign_keys=ON`) }()
				_, err := db.ExecContext(ctx, m.stmt)
				return err
			}()
			if merr != nil {
				return fmt.Errorf("migration %d (%s): %w", m.version, m.desc, merr)
			}
			if _, err := db.ExecContext(ctx,
				`INSERT INTO migrations (version, desc) VALUES (?, ?)`,
				m.version, m.desc,
			); err != nil {
				return fmt.Errorf("record migration %d: %w", m.version, err)
			}
			continue
		}

		if err := applyMigrationTx(ctx, db, m); err != nil {
			return err
		}
	}

	return nil
}

// applyMigrationTx applies one migration's statements in a single
// transaction, statement by statement so a partially present schema is
// completed instead of aborting the remaining statements at the first
// duplicate column. A statement that already landed ("duplicate column name")
// is skipped; any other failure aborts the whole migration and the version is
// recorded only after every statement has landed.
func applyMigrationTx(ctx context.Context, db *sql.DB, m migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx for migration %d: %w", m.version, err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, stmt := range splitMigrationStatements(m.stmt) {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			// SQLite ALTER TABLE ADD COLUMN is not idempotent — if the column
			// already exists (e.g. a partial earlier application), treat
			// "duplicate column name" as success for THAT statement and keep
			// going; everything else fails the migration.
			if strings.Contains(err.Error(), "duplicate column name") {
				continue
			}
			return fmt.Errorf("migration %d (%s): %w", m.version, m.desc, err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO migrations (version, desc) VALUES (?, ?)`,
		m.version, m.desc,
	); err != nil {
		return fmt.Errorf("record migration %d: %w", m.version, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %d: %w", m.version, err)
	}
	return nil
}

// splitMigrationStatements splits a migration body into individual SQL
// statements on top-level semicolons. Semicolons inside single/double-quoted
// strings and inside -- or /* */ comments do not split.
func splitMigrationStatements(body string) []string {
	var out []string
	var b strings.Builder
	inSingle, inDouble, inLine, inBlock := false, false, false, false
	for i := 0; i < len(body); i++ {
		c := body[i]
		switch {
		case inLine:
			b.WriteByte(c)
			if c == '\n' {
				inLine = false
			}
		case inBlock:
			b.WriteByte(c)
			if c == '*' && i+1 < len(body) && body[i+1] == '/' {
				b.WriteByte(body[i+1])
				i++
				inBlock = false
			}
		case inSingle:
			b.WriteByte(c)
			if c == '\'' {
				if i+1 < len(body) && body[i+1] == '\'' {
					b.WriteByte(body[i+1])
					i++
				} else {
					inSingle = false
				}
			}
		case inDouble:
			b.WriteByte(c)
			if c == '"' {
				inDouble = false
			}
		default:
			switch {
			case c == '\'':
				inSingle = true
				b.WriteByte(c)
			case c == '"':
				inDouble = true
				b.WriteByte(c)
			case c == '-' && i+1 < len(body) && body[i+1] == '-':
				inLine = true
				b.WriteByte(c)
			case c == '/' && i+1 < len(body) && body[i+1] == '*':
				inBlock = true
				b.WriteByte(c)
			case c == ';':
				if s := strings.TrimSpace(b.String()); s != "" {
					out = append(out, s)
				}
				b.Reset()
			default:
				b.WriteByte(c)
			}
		}
	}
	if s := strings.TrimSpace(b.String()); s != "" {
		out = append(out, s)
	}
	return out
}

// migrationApplied reports whether version v has been recorded in the
// migrations table.
func migrationApplied(ctx context.Context, db *sql.DB, version int) (bool, error) {
	var v int
	err := db.QueryRowContext(ctx,
		`SELECT version FROM migrations WHERE version = ?`, version).Scan(&v)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check migration %d: %w", version, err)
	}
	return true, nil
}

// MigrationVersion returns the highest applied migration version, or 0 if
// none have been recorded yet. Useful for diagnostics.
func MigrationVersion(ctx context.Context, db *sql.DB) (int, error) {
	var v int
	err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM migrations`).Scan(&v)
	if err != nil {
		return 0, fmt.Errorf("query migration version: %w", err)
	}
	return v, nil
}
