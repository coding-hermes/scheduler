# Fire 28 pin-check receipt — coding-hermes-scheduler-dogfood-2026-11-30-21-26-24

Records-only duplicate-delivery receipt. Fire ordinal: 28 of the same tick.
Census at this fire's read: 28 distinct `agent.turn_context` stamps across the
present `agent.log*` members (`agent.log`, `.1` … `.5`, plus `.2.gz`/`.3.gz`) —
one line each, all `history=0`, all in session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`. The `inbound message` family reads **0**
for this tick (the scheduler-family lane carries no inbound line). Both readings
are reported separately; the larger family (28) is the delivery count.
This fire's own stamp is `2026-11-30 21:01:47,423`, model recorded by the
gateway as `cline-pass/kimi-k3` provider `custom`; the runtime answering this
delivery reports `morph-dsv41flash-1017` (gateway dispatch-snapshot vs serving
model — already the subject of the model-stamp rows, not re-filed here).
Delivery-to-entry mapping is now 1:1: 27 prior stamps ↔ 27 committed fires
(run 1, dup 2–12, fire 13, dup 14–15, fire 16, fires 17–27), and this fire is
the 28th. No undocumented delivery.

## Provenance at delivery time

- HEAD `6bd6595f088cbf21d30506ed91ce7b3f2daf33d1` == `origin/main`
  (`git rev-list --left-right --count HEAD...origin/main` = `0 0`);
  `git status --porcelain` empty.
- Last five commits are records-only by `git diff-tree --name-only -r <sha>`:
  each touches exactly `.coding-hermes/dogfood-log.md` plus its own
  `.coding-hermes/evidence/dogfood-fire2N-records-only/receipt.md`.
- Product delta since the fire-1 tested subject `347f8485` is EMPTY under the
  explicit record allowlist
  `git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'`
  (no output). Product surface unchanged ⇒ install leg and perf carry forward.
- Board/events blob equality with `origin/main` BEFORE this fire's append:
  - `tasks.jsonl`  = `fb2553ef055a087dd33bbf2ae907bc8bf896d1ff` (match)
  - `events.jsonl` = `f19c3dd53234c723c34dfa32bef1c0d26599f6c6` (match)
- Fire 27's entry readable at the remote tip (marker `fire 27 —` count 1 in
  `git show origin/main:.coding-hermes/dogfood-log.md`); its cited artifacts
  resolve in the committed tree
  (`.coding-hermes/evidence/dogfood-fire27-records-only/receipt.md` PRESENT,
  `.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` PRESENT).

## Rows this tick filed, re-derived at the tip

Eight rows filed by this tick's fires: DOGFOOD-039, -040, -041, -042 (run 1),
DOGFOOD-043, -044 (fire 13), DOGFOOD-045, -046 (fire 16). Read from the
`origin/main` board blob: all eight `pending`, `worktree`/`branch` null
(unclaimed), each with exactly **one** `task_created` event in
`events.jsonl` (2161 rows; per-row pairing verified by `task_id` + `event_type`,
null-safe).

## AC-pin decay check at this tip

Every anchor was re-grepped against `origin/main`, not inherited:

- DOGFOOD-039/040 (destination policy) — HOLD:
  `destination_policy` present in `internal/api/block_handlers.go`,
  `destination_overwrite.go` (+3 test files); `already_applied` 3 hits,
  `plan_digest` 9 hits under `internal/`. The served-spec omission itself is
  unchanged (no `api/`-tree schema file carries the field).
- DOGFOOD-041 (`--verify-board` leniency) — HOLD:
  `cmd/schedulerd/main.go:185` still documents and implements only the
  closure-evidence check; `ops/ci-fixture-board.jsonl` present.
- DOGFOOD-042 (act CI portability) — HOLD: all three named functions present
  (`TestJSONL_ReadOnlyParentDir`, `TestTimeoutKillsProcessGroup`,
  `TestSpawnTimeoutKillsProcessGroup`) in their named files.
- DOGFOOD-043/044 (scheduler-dispatch page) — HOLD:
  `docs/reference/cli-tools.md:869` still reads
  "7. **No `--wall-s` and no `--reply-to` flag.**", doc mentions `--reply-to`
  once (that denial) and `CRIER_REPLY_TO` zero times, while
  `cmd/scheduler-dispatch/main.go:137` defines
  `fs.String("reply-to", "", …)`; `main.go:232` still synthesises
  `[Scheduler dispatch] Carry out lane …` and the page carries that phrase 0
  times; `docs/reference/cli-tools.md` still says "no directive member" once.
- DOGFOOD-045 (MCP Origin) — HOLD: zero `Allow-Origin`/`Access-Control-Allow`
  matches under `internal/`, zero `Origin` mentions under `internal/mcp`.
- DOGFOOD-046 (MCP base-protocol MUSTs) — HOLD: `internal/mcp/server.go:881`
  `handleMCP` and `:883` `writeMCPError(w, nil, -32600, "Method Not Allowed")`;
  no `notifications/initialized`, `"ping"`, `StatusAccepted` or
  `StatusMethodNotAllowed` handling in that file.
- Already-satisfied detector: `grep -rn -E 'DOGFOOD-04[0-6]' cmd internal docs
  api specs` returns **no matches** — no row is satisfied in-tree; none was
  rewritten and no sibling was minted. Tested population: all anchors were
  re-read at HEAD, not at the rows' filing commits.

## Park check at delivery time

Projects API paged in full: page 1 echoed `limit` 500 with 500 rows, page 2
(`offset=500`) returned 232 rows, `total` 732 — census complete. Family rows
`coding-hermes-scheduler*`: 11 (docs, dogfood, foreman, ops, perf, pm, qa,
readme, releng, review, sync), all `enabled`, `disabled_at`/`disabled_by`
empty. No park; the family's arms stay open.

## Re-fire engine (unchanged)

`GET /api/v1/ticks?limit=500`, filtered on the tick id, returns exactly one row:
`status=running`, `spawned_at=2026-11-30T16:26:24-05:00`, `completed_at` empty.
Open ~4h35m across 28 deliveries at this fire's read. The dispatcher keeps
re-delivering a tick that never closes — scheduler-lane ownership, not a
target-product finding.

## Board baseline (pre-existing debt, untouched by this fire)

- 1005 physical rows (842 complete / 152 pending / 11 blocked), 1004 distinct
  ids, one duplicate: `SCHED-GAP-17096` ×2 (foreman-owned; unchanged from the
  fire-16 baseline).
- `events.jsonl` 2161 rows, unchanged since fire 16's read; per-file census only
  (no cross-file id union). `fixtures.jsonl` not modified this fire.
- This fire files nothing, so the board's error/warning baseline is untouched.

## Legs not repeated and why

- Install: covered — product surface byte-identical to `347f8485`, the tree fire
  1's battery graded (`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md`);
  no SKIPPED-install row owed.
- Perf: not re-measured; fire 1's window and fire 16's MCP timings stand
  (nothing a user would feel at this surface).
- Use arms: none repeated — fire 1 (HTTP API, `/health`, dashboard, install
  battery, perf window), fire 13 (`scheduler-dispatch` CLI matrix) and fire 16
  (POST /mcp with the official SDK, 81 tools) leave no open clause; no fresh
  surface was invented to avoid a records-only close.

## Memory leg

Namespace `dogfood` (explicit on write). Key
`/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire28`,
domain `event`, author `totalwindupflightsystems@gmail.com`, record id
`cebc3445-0513-4043-b44a-5b015195e33f` (timestamp `2026-12-01T02:04:17.765Z`),
returned namespace `dogfood` (matches), partition `event/2026-11/`.
Readback: on-disk grep count 1 for the key fragment `fire28` **and** 1 for the
record id in `namespaces/dogfood/event/2026-11/current.jsonl`. The MCP recall
leg did not complete — one `recall` call lost the duckbrain stdio subprocess
mid-call and a re-issued recall timed out at the 300s client budget — so the
readback is proven on the store of record (partition `current.jsonl`) only. That
transport failure is a DuckBrain/MCP observation for its own lane, not a
scheduler finding.

## Residue

Scratch only: `~/.hermes/cache/scratch/fire28-*`, `projects-3104.json`,
`projects-p2-3104.json`, `ticks*`. No daemon started, no port bound, no build
launched, no bunker agent spawned; the only live contact was read-only HTTP GETs
and `git fetch`.
