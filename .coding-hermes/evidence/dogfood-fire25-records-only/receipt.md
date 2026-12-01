# Fire 25 pin-check receipt — coding-hermes-scheduler-dogfood-2026-11-30-21-26-24

Records-only duplicate-delivery receipt. Fire ordinal: 25 of the same tick
(census 25 `agent.turn_context` dispatch lines across `agent.log*`, all `history=0`,
session `1a3ca564-4460-4464-a8cd-09a10e4383c6`; this fire's stamp
`2026-11-30 20:29:32,855`, model `glm-5.3-flash`, provider `opencode-go`).
`re-fire-census.py` prints `delivery count (larger family) = 25`; fire 24 counted 24,
so this is a new delivery with its own receipt.

## Provenance at delivery time

- HEAD `de52ad6a0cb4e1a96d52c50678e6b7a077dc3332` == `origin/main`
  (`git rev-list --left-right --count HEAD...origin/main` = `0 0`);
  `git status --porcelain` empty.
- Product delta since the fire-1 tested subject `347f8485` is EMPTY under the
  explicit record allowlist
  `git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'`
  (no output).
- Board/log/events blob equality with `origin/main` BEFORE this fire's append:
  - `tasks.jsonl`  = `fb2553ef055a087dd33bbf2ae907bc8bf896d1ff` (match)
  - `events.jsonl` = `f19c3dd53234c723c34dfa32bef1c0d26599f6c6` (match)
  - `dogfood-log.md` = `5a94f7811523c74bed0ff8b49f7097d648535a98` (match)

## Re-fire engine (unchanged from fire 24)

`GET /api/v1/ticks?limit=50`: tick `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24`
`status=running`, `spawned_at=2026-11-30T16:26:24-05:00`, `completed_at` empty,
`commits=0`. The dispatcher keeps re-delivering a tick that never closes —
scheduler-lane ownership, not a target-product finding.

## AC-pin decay check over the six pending DOGFOOD rows at this tip

All pins re-derived at `de52ad6a` (product-identical to `fc5e509f`, where fire 24
proved them, and to `347f8485` by the allowlist diff):

- DOGFOOD-041 — HOLD: `internal/scheduler/board_closure.go:56`
  `continue // malformed line — skip, never crash`.
- DOGFOOD-042 — HOLD: all three named test files present
  (`internal/blocks/jsonl_corruption_test.go`, `internal/lanehook/runner_test.go`,
  `internal/scheduler/spawn_test.go`).
- DOGFOOD-043/044 — HOLD: `docs/reference/cli-tools.md:644/:869` still say
  "No `--reply-to` flag", while `cmd/scheduler-dispatch/main.go:137` defines
  `fs.String("reply-to", ...)`.
- DOGFOOD-045 — HOLD: zero `Allow-Origin` matches under `internal/`.
- DOGFOOD-046 — HOLD: `internal/mcp/server.go:881/883` non-POST → `-32600`
  (read live at this tip).

## Legs not repeated and why

- Install: covered — product surface byte-identical to `347f8485`, the tree fire 1's
  battery graded; no SKIPPED-install row is owed.
- Perf: not re-measured; fire 16's MCP numbers stand (nothing user-feelable).
- Use arms: none repeated — prior fire 16 walk and fire 1 battery anchors stand.

## Memory leg

Namespace `dogfood` (explicit). Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire25`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`f52c2e3e-5686-4816-9053-2568171dae55` (timestamp `2026-12-01T01:35:48.268Z`),
returned namespace `dogfood` (matches), partition `event/2026-11/`.
Readback: exact-key recall count 1 AND on-disk grep count 1 for both the key
fragment `fire25` and the record id.

## Residue

Scratch only: `~/.hermes/cache/scratch/dogfood-sched/` (projects.json, ticks.json).
No daemon started, no port bound, no build launched, no bunker agent spawned;
the only live contact was read-only HTTP GETs and git fetch.
