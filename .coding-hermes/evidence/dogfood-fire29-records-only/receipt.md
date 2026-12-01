# Fire 29 pin-check receipt — coding-hermes-scheduler-dogfood-2026-11-30-21-26-24

Records-only duplicate-delivery receipt. Fire ordinal: 29 of the same tick.

## Delivery identity and census

- `re-fire-census.py --repo . --tick coding-hermes-scheduler-dogfood-2026-11-30-21-26-24`
  reports **29** distinct `agent.turn_context` stamps in the `turn_context`
  family and **0** in the `inbound message` family; the larger family is the
  delivery count (29). The 29 lines are one per stamp, all `history=0`, all in
  session `1a3ca564-4460-4464-a8cd-09a10e4383c6`.
- This fire's stamp is `2026-11-30 21:10:51,940` (29th and latest at census
  time). The gateway line records `model=kimi-k3 provider=openrouter`; the
  runtime answering this delivery reports `morph-dsv41flash-1017`, the known
  dispatch-snapshot vs serving-model distinction already owned by model-stamp
  rows and not re-filed.
- Prior fire 28's stamp `2026-11-30 21:01:47,423` matches its committed entry
  and receipt byte-for-byte. This fire is delivery 29, so the mapping remains
  1:1 with no undocumented delivery.

## Provenance at delivery time

- HEAD `5065fcd1cb80ee7993e3040bd4e255c50b5eccba` equals `origin/main`
  (`git rev-list --left-right --count HEAD...origin/main` = `0 0`);
  `git status --short --branch` shows `## main...origin/main` with no changes.
- Product delta since fire 1's tested subject `347f8485` is **EMPTY** under the
  explicit record allowlist:
  `git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'`
  prints nothing.
- Board/events blob equality with `origin/main` before this fire's append:
  - `tasks.jsonl` = `fb2553ef055a087dd33bbf2ae907bc8bf896d1ff` (match)
  - `events.jsonl` = `f19c3dd53234c723c34dfa32bef1c0d26599f6c6` (match)
- Fire 27's entry is readable at the tip (`grep` marker count 1), and these
  cited artifacts resolve in `origin/main`:
  `.coding-hermes/evidence/dogfood-fire27-records-only/receipt.md`,
  `.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md`,
  `.coding-hermes/evidence/dogfood-fire16-mcp/README.md`.

## Rows this tick filed, re-derived at the tip

Eight rows filed by this tick's earlier fires: `DOGFOOD-039`, `DOGFOOD-040`,
`DOGFOOD-041`, `DOGFOOD-042` (run 1), `DOGFOOD-043`, `DOGFOOD-044` (fire 13),
`DOGFOOD-045`, `DOGFOOD-046` (fire 16). Read from the board at HEAD:

- all eight `pending`, `worktree` and `branch` null (unclaimed);
- exactly one `task_created` event each in `events.jsonl` (null-safe
  `task_id` + `event_type` query).

## AC-pin decay check at this tip

Every anchor was re-grepped against the live tree, not inherited:

- DOGFOOD-039/040 destination policy — HOLD: `destination_policy` 17 matches
  across 8 files under `internal/`; `already_applied` 3 matches;
  `plan_digest` 9 matches.
- DOGFOOD-041 malformed-line continue — HOLD:
  `internal/scheduler/board_closure.go:56` reads
  `continue // malformed line — skip, never crash`.
- DOGFOOD-042 CI portability — HOLD: the three named test functions are
  present (`TestJSONL_ReadOnlyParentDir`, `TestTimeoutKillsProcessGroup`,
  `TestSpawnTimeoutKillsProcessGroup`).
- DOGFOOD-043/044 CLI page contradiction — HOLD:
  `docs/reference/cli-tools.md:869` still says
  “**No `--wall-s` and no `--reply-to` flag.**” while
  `cmd/scheduler-dispatch/main.go:137` defines
  `fs.String("reply-to", "", …)`.
- DOGFOOD-045 MCP Origin — HOLD: zero `Allow-Origin` /
  `Access-Control-Allow` matches under `internal/`.
- DOGFOOD-046 MCP base-protocol MUSTs — HOLD:
  `internal/mcp/server.go:881` is `handleMCP`, and `:883` answers non-POST
  with `writeMCPError(w, nil, -32600, "Method Not Allowed")`; no
  `notifications/initialized`, `StatusAccepted` or `StatusMethodNotAllowed`
  handling appears in that file.
- Already-satisfied detector: zero `DOGFOOD-04[0-6]` matches in product Go
  files. No row was rewritten and no sibling was minted.

## Park check at delivery time

Projects API paged in full: page 1 echoed `limit=500` with 500 rows; page 2
(`offset=500`) returned 232 rows; `total=732`, so the census is complete. The
11 `coding-hermes-scheduler*` family rows are all `enabled=true` with empty
`disabled_at`/`disabled_by`; no park, arms stay open.

## Re-fire engine (unchanged)

`GET /api/v1/ticks?limit=500`, filtered on the tick id, returns exactly one row:
`status=running`, `spawned_at=2026-11-30T16:26:24-05:00`, `completed_at` empty,
`commits=0`, `nudge_count=0`. At `2026-12-01T02:13:21Z` the tick had been open
about 4h47m across 29 deliveries of the same label. This is scheduler-lane
ownership, not a target-product finding.

## Board baseline (pre-existing debt, untouched by this fire)

- 1005 physical task rows: 842 complete, 152 pending, 11 blocked; 1004 distinct
  ids; the single duplicate is `SCHED-GAP-17096` ×2 (lines 994/1001,
  foreman-owned).
- `events.jsonl` 2161 rows, censused per file (no cross-file id union).
- `boardctl validate -C .coding-hermes/board`:
  `RESULT: FAIL (1 error(s), 963 warning(s))`; the one error is the
  pre-existing duplicate above and no error names a DOGFOOD row.

## Legs not repeated and why

- Install: covered — product surface byte-identical to `347f8485`, the tree the
  fire-1 battery graded
  (`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md`); no
  SKIPPED-install row is owed.
- Perf: not re-measured; fire 1's window and fire 16's MCP timings stand, and
  nothing measured is slow enough for a user to feel, so no PERF row is owed.
- Use arms: none repeated; fire 1 (HTTP API, `/health`, dashboard, install
  battery, perf window), fire 13 (`scheduler-dispatch` CLI matrix) and fire 16
  (POST /mcp with the official SDK) leave no open clause. No fresh surface was
  invented to avoid a records-only close.

## Memory leg

Namespace `dogfood` explicit on write and recall. Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire29`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`1820416a-43be-4efc-adf1-1b9924822e90` (timestamp `2026-12-01T02:14:40.906Z`),
returned namespace `dogfood` (matches), partition `event/2026-11/`.
Readback: exact-key recall count 1 and on-disk grep count 1 for both the key
fragment `fire29` and the record id in
`namespaces/dogfood/event/2026-11/current.jsonl`. The key was written before
this receipt, so this receipt cites a landed record id.

## Residue

Scratch only: `~/.hermes/cache/scratch/sched-projects*.json`,
`sched-ticks.json`, and the terminal-output census artifacts. No daemon was
started, no port bound, no build launched, no bunker agent spawned; the only
live contact was read-only HTTP GETs and `git fetch`.
