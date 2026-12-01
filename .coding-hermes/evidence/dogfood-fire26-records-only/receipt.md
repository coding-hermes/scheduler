# Fire 26 pin-check receipt — coding-hermes-scheduler-dogfood-2026-11-30-21-26-24

Records-only duplicate-delivery receipt. Fire ordinal: 26 of the same tick
(census 26 `agent.turn_context` dispatch lines across `agent.log*`, all `history=0`,
session `1a3ca564-4460-4464-a8cd-09a10e4383c6`; this fire's stamp
`2026-11-30 20:39:25,774`, model `glm-5.3`, provider `opencode-go`).
`re-fire-census.py` prints `delivery count (larger family) = 26`; fire 25 counted
25, so this is a new delivery with its own receipt.

## Provenance at delivery time

- HEAD `308926871b72996ff9062ec926368ebd44702499` == `origin/main`
  (`git rev-list --left-right --count HEAD...origin/main` = `0 0`);
  `git status --porcelain` empty.
- Product delta since the fire-1 tested subject `347f8485` is EMPTY under the
  explicit record allowlist
  `git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'`
  (no output).
- Board/log/events blob equality with `origin/main` BEFORE this fire's append:
  - `tasks.jsonl`  = `fb2553ef055a087dd33bbf2ae907bc8bf896d1ff` (match)
  - `events.jsonl` = `f19c3dd53234c723c34dfa32bef1c0d26599f6c6` (match)
  - `dogfood-log.md` = `973b328f7794231e4962c7307054b201a2b2b3fe` (match)
- Fire 25's log entry readable at the remote tip (marker count 1 in
  `git show origin/main:.coding-hermes/dogfood-log.md`).
- Six DOGFOOD-041..046 rows pending at the remote tip, each with exactly one
  paired `task_created` event (null-safe jq over the committed events blob).

## Park check at delivery time

Projects API paged in full: echoed `limit` clamps to 500, `total` 732; the second
page (offset 500, 232 rows) holds no further family rows. Family census: 11
`coding-hermes-scheduler*` rows, all `enabled`, `disabled_at`/`disabled_by` empty.
No park; arms stay open.

## Records defect observed, prior entry left unedited

Fire 25's receipt quotes its delivery stamp as `20:29:32,855`; the only committed
`agent.turn_context` line for that delivery reads `20:29:32,596` (model
`glm-5.3-flash`, provider `opencode-go`, as quoted; no `,855` line exists in
either log member). Milliseconds-only misquote; the ordinal 25 and the census it
rests on were true. Noted here per the never-edit-prior-entry rule.

## Re-fire engine (unchanged from fire 25)

`GET /api/v1/ticks?limit=50`: tick `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24`
`status=running`, `spawned_at=2026-11-30T16:26:24-05:00`, `completed_at` empty,
`commits=0`, `nudge_count=0`. The dispatcher keeps re-delivering a tick that never
closes — scheduler-lane ownership, not a target-product finding. Open about 4h13m
at this fire's read.

## AC-pin decay check over the six pending DOGFOOD rows at this tip

All pins re-derived at `30892687` (product-identical to fire 25's `de52ad6a`
subject and to `347f8485` by the allowlist diff):

- DOGFOOD-041 — HOLD: `internal/scheduler/board_closure.go:56`
  `continue // malformed line — skip, never crash` (read live at this tip).
- DOGFOOD-042 — HOLD: all three named tests present
  (`internal/blocks/jsonl_corruption_test.go:116`,
  `internal/lanehook/runner_test.go:102`,
  `internal/scheduler/spawn_test.go:87`).
- DOGFOOD-043/044 — HOLD: `docs/reference/cli-tools.md:869` still says
  "No `--reply-to` flag", while `cmd/scheduler-dispatch/main.go:137` defines
  `fs.String("reply-to", ...)`.
- DOGFOOD-045 — HOLD: zero `Allow-Origin` matches under `internal/`.
- DOGFOOD-046 — HOLD: `internal/mcp/server.go` `handleMCP` non-POST → `-32600`
  (read live at this tip).
- Already-satisfied detector: `grep -rn 'DOGFOOD-04[1-6]' internal/ cmd/ docs/`
  returns no matches — no row is satisfied in-tree; none rewritten, no sibling
  minted.

## Legs not repeated and why

- Install: covered — product surface byte-identical to `347f8485`, the tree fire
  1's battery graded; no SKIPPED-install row is owed.
- Perf: not re-measured; fire 16's MCP numbers stand (nothing user-feelable).
- Use arms: none repeated — prior fire 16 walk and fire 1 battery anchors stand.

## Memory leg

Namespace `dogfood` (explicit). Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire26`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`54c176cb-7769-4135-94f3-454763d89962` (timestamp `2026-12-01T01:45:30.223Z`),
returned namespace `dogfood` (matches), partition `event/2026-11/`.
Readback: exact-key recall count 1 AND on-disk grep count 1 for both the key
fragment `fire26` and the record id.

## Residue

Scratch only: `~/.hermes/cache/scratch/sched-projects-1130*.json`,
`sched-ticks-1130.json`, and the fire-26 entry/preflight files. No daemon started,
no port bound, no build launched, no bunker agent spawned; the only live contact
was read-only HTTP GETs and git fetch. Host loadavg 33/38/40 at census
(saturated-host context; no timings re-run).
