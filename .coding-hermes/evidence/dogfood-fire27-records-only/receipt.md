# Fire 27 pin-check receipt — coding-hermes-scheduler-dogfood-2026-11-30-21-26-24

Records-only duplicate-delivery receipt. Fire ordinal: 27 of the same tick
(census 27 `agent.turn_context` dispatch lines across `agent.log*`, all `history=0`,
session `1a3ca564-4460-4464-a8cd-09a10e4383c6`; this fire's stamp
`2026-11-30 20:49:59,478`, model `glm-5.3`, provider `opencode-go`).
`re-fire-census.py --track DOGFOOD-041..046` prints `delivery count (larger family;
mirrored families do not sum) = 27`; fire 26 counted 26, so this is a new delivery
with its own receipt. Fire 26's quoted stamp `20:39:25,774` matches the committed
log line byte-for-byte — no new records defect; fire 25's milliseconds misquote
stays disclosed by fire 26, prior entry left unedited.

## Provenance at delivery time

- HEAD `d814b923a2c5b3f31adddc6836a540ef4db12314` == `origin/main`
  (`git rev-list --left-right --count HEAD...origin/main` = `0 0`);
  `git status --porcelain` empty.
- Product delta since the fire-1 tested subject `347f8485` is EMPTY under the
  explicit record allowlist
  `git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'`
  (no output).
- Board/events blob equality with `origin/main` BEFORE this fire's append:
  - `tasks.jsonl`  = `fb2553ef055a087dd33bbf2ae907bc8bf896d1ff` (match)
  - `events.jsonl` = `f19c3dd53234c723c34dfa32bef1c0d26599f6c6` (match)
- Fire 26's log entry readable at the remote tip (marker count 1 in
  `git show origin/main:.coding-hermes/dogfood-log.md`).
- Six DOGFOOD-041..046 rows pending at the tip, each with exactly one paired
  `task_created` event (census `--track` arm, statuses pending, worktree/branch
  null — unclaimed).
- Completed arms re-derived from this tick's own log entries (not inherited):
  fire 1 walked the HTTP API, `/health`, dashboard, install battery and a perf
  window; fire 13 drove the `scheduler-dispatch` CLI matrix; fire 16 walked
  POST /mcp with the official SDK (81 tools). No open clause — provenance check.

## Park check at delivery time

Projects API paged in full: echoed `limit` 500, `total` 732; pages 500 + 232, no
further family rows on page 2. Family census: 11 `coding-hermes-scheduler*` rows,
all `enabled`, `disabled_at`/`disabled_by` empty. No park; arms stay open.

## Re-fire engine (unchanged from fire 26)

`GET /api/v1/ticks?limit=50`: tick `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24`
`status=running`, `spawned_at=2026-11-30T16:26:24-05:00`, `completed_at` empty,
`commits=0`, `nudge_count=0`, and the row's `session_id` field still carries the
tick label rather than a gateway session id. The dispatcher keeps re-delivering a
tick that never closes — scheduler-lane ownership, not a target-product finding.
Open about 4h26m across 27 deliveries at this fire's read.

## AC-pin decay check over the six pending DOGFOOD rows at this tip

All pins re-derived at `d814b923` (product-identical to fire 26's `30892687`
subject and to `347f8485` by the allowlist diff):

- DOGFOOD-041 — HOLD: `internal/scheduler/board_closure.go:56`
  `continue // malformed line — skip, never crash` (read live at this tip).
- DOGFOOD-042 — HOLD: all three named tests present
  (`internal/blocks/jsonl_corruption_test.go:116`,
  `internal/lanehook/runner_test.go:102`,
  `internal/scheduler/spawn_test.go:87`).
- DOGFOOD-043/044 — HOLD: `docs/reference/cli-tools.md:869` still says
  "No `--wall-s` and no `--reply-to` flag", while `cmd/scheduler-dispatch/main.go:137`
  defines `fs.String("reply-to", ...)`.
- DOGFOOD-045 — HOLD: zero `Allow-Origin` matches under `internal/`.
- DOGFOOD-046 — HOLD: `internal/mcp/server.go` `handleMCP` non-POST → `-32600`
  (read live at this tip).
- Already-satisfied detector: `grep -rn 'DOGFOOD-04[1-6]' internal/ cmd/ docs/`
  returns no matches — no row is satisfied in-tree; none rewritten, no sibling
  minted.

## Board baseline (pre-existing debt, untouched by this fire)

- 1005 physical rows (842 complete / 152 pending / 11 blocked); single duplicate
  task id `SCHED-GAP-17096` (lines 994 and 1001, foreman-owned).
- `boardctl validate -C .coding-hermes/board` → `RESULT: FAIL (1 error(s),
  963 warning(s))` — the same single error and warning count as the fire-16
  baseline; no error names this fire (this fire files nothing).
- `events.jsonl` 2161 rows, unchanged since fire 16's read: 630 legacy rows carry
  no `id` field at all (a census that collapses them into one bucket overstates
  duplicates), and the 1531 id-bearing rows hold 4 pre-existing duplicate pairs
  (ids 1792719276616342030, 1794021941135076173, 1795553617728757031,
  1795553617728757053, each twice). `fixtures.jsonl` 3 rows / 3 distinct / 0
  duplicates. `parked.jsonl` does not exist on this board.

## Legs not repeated and why

- Install: covered — product surface byte-identical to `347f8485`, the tree fire
  1's battery graded (`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md`);
  no SKIPPED-install row owed.
- Perf: not re-measured; fire 1's window and fire 16's MCP timings stand
  (nothing user-feelable).
- Use arms: none repeated — fire 1 / fire 13 / fire 16 anchors stand; no fresh
  surface invented (the completed arms leave no open clause).

## Memory leg

Namespace `dogfood` (explicit on write and recall). Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire27`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`aa16b40b-23b5-4f11-974d-0c7d185fb05b` (timestamp `2026-12-01T01:58:07.414Z`),
returned namespace `dogfood` (matches), partition `event/2026-11/`.
Readback: exact-key recall count 1 AND on-disk grep count 1 for both the key
fragment `fire27` and the record id in `namespaces/dogfood/event/2026-11/current.jsonl`.

## Residue

Scratch only: `~/.hermes/cache/scratch/fire27-*` (turn_context census file, entry,
preflight script, projects/ticks JSON, validate log). No daemon started, no port
bound, no build launched, no bunker agent spawned; the only live contact was
read-only HTTP GETs and `git fetch`.
