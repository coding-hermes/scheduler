# Fire 24 pin-check receipt — records-only provenance check

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` (delivery 24)
Delivery stamp: `2026-11-30 20:24:41,212` (agent.log `turn_context`, `history=0`, session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`)
Tip graded: `fc5e509f3cc078f7b47192a21a2ce9ec0ff0fdbd` (HEAD == origin/main,
`git rev-list --left-right --count HEAD...origin/main` = `0 0`; tracked tree clean)
Product delta since fire 1's tested subject `347f8485`: **empty** under the explicit
record allowlist — `git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes'
':(exclude).gitreins'` returns no paths. `re-fire-census.py` reports `total=71
outside .coding-hermes/=0`, so every intervening path is lane records.
Rows filed: **0**.

All commands below were run in `/home/kara/coding-hermes-scheduler/coding-herms-scheduler`;
product data was read from `HEAD` blobs or the clean checkout, never mutated.

## Re-fire engine

    GET http://127.0.0.1:9090/api/v1/ticks?limit=50
    coding-hermes-scheduler-dogfood-2026-11-30-21-26-24  status=running
    spawned_at=2026-11-30T16:26:24-05:00  completed_at=""  error=""

The tick never closes, so the dispatcher keeps re-delivering the same tick. That is
scheduler-lane infrastructure ownership, not a finding against this project.

Carried-age correction: `16:26:24-05:00` is `21:26:24Z`, so at this fire's
`2026-11-30T20:27:13-05:00` (`2026-12-01T01:27:13Z`) the tick was open about **4h01m**.
The never-closing-tick conclusion is unchanged.

## Delivery census

    $ python3 ~/.hermes/skills/coding-hermes-dogfood/scripts/re-fire-census.py \
        --repo /home/kara/coding-hermes-scheduler/coding-herms-scheduler \
        --tick coding-hermes-scheduler-dogfood-2026-11-30-21-26-24 \
        --delta-from 347f8485
    == dispatch census ==
      inbound:
        unique timestamps = 0
      turn_context:
        2026-11-30 16:26:30,855 ...
        2026-11-30 20:14:19,563  files=['agent.log']
        2026-11-30 20:24:41,212  files=['agent.log']
        unique timestamps = 24
      delivery count (larger family; mirrored families do not sum) = 24
    == delta since 347f8485 == total=71 outside .coding-hermes/=0

The 24 stamps run from `2026-11-30 16:26:30,855` through this fire's own
`20:24:41,212`. All `turn_context` lines carry `history=0` and session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`; there is no foreign concurrent worker.
`gateway.log*` carries no inbound lines for this label; agent.log is the delivery
surface on this host.

Observation for the owning lane, not a product finding: this delivery's runtime header
reads `morph-dsv41flash-1017` / provider `morph`, while ids preceding it in
`turn_context` include `cline-pass/kimi-k3` and `~moonshotai/kimi-latest`. The seat label
keeps drifting between deliveries.

## Prior-delivery verification

- HEAD == origin/main == `fc5e509f3cc078f7b47192a21a2ce9ec0ff0fdbd`;
  `git rev-list --left-right --count HEAD...origin/main` = `0 0`.
- `git status --porcelain` empty (tracked tree clean) before this append.
- Fire 23's marker is present in the committed log blob at the tip, and
  `git cat-file -e HEAD:.coding-hermes/evidence/dogfood-fire23-records-only/receipt.md`
  exits 0.
- Board, events and log blobs are byte-identical to remote before this append:
  `tasks.jsonl=fb2553ef055a087dd33bbf2ae907bc8bf896d1ff`,
  `events.jsonl=f19c3dd53234c723c34dfa32bef1c0d26599f6c6`,
  `dogfood-log.md=80d0d62fcc75480461b303a4bcd07b515083d619`.
  Each local `git hash-object` value equals the matching `git rev-parse origin/main:<path>`.

## AC-pin decay check (all HOLD at fc5e509f)

DOGFOOD-041

    $ git grep -n 'malformed line' HEAD -- internal/scheduler/board_closure.go
    HEAD:internal/scheduler/board_closure.go:56:\t\t\tcontinue // malformed line — skip, never crash

DOGFOOD-042

    $ git grep -n -e 'func TestJSONL_ReadOnlyParentDir' -e 'func TestTimeoutKillsProcessGroup' -e 'func TestSpawnTimeoutKillsProcessGroup' HEAD -- internal
    HEAD:internal/blocks/jsonl_corruption_test.go:116:func TestJSONL_ReadOnlyParentDir(t *testing.T) {
    HEAD:internal/lanehook/runner_test.go:102:func TestTimeoutKillsProcessGroup(t *testing.T) {
    HEAD:internal/scheduler/spawn_test.go:87:func TestSpawnTimeoutKillsProcessGroup(t *testing.T) {

DOGFOOD-043 / DOGFOOD-044 (doc claim still contradicts the shipped CLI)

    $ git grep -n -e 'the payload has no directive member at all' \
        -e 'No `--wall-s` and no `--reply-to` flag' -e 'fs.String("reply-to"' HEAD -- \
        docs/reference/cli-tools.md cmd/scheduler-dispatch/main.go
    HEAD:docs/reference/cli-tools.md:644:                         the payload has no directive member at all and the
    HEAD:docs/reference/cli-tools.md:869:7. **No `--wall-s` and no `--reply-to` flag.** A dispatch from this CLI therefore
    HEAD:cmd/scheduler-dispatch/main.go:97:                         the payload has no directive member at all and the
    HEAD:cmd/scheduler-dispatch/main.go:137:\treplyTo := fs.String("reply-to", "", "reply inbox identity (env CRIER_REPLY_TO; config [crier].reply_to)")

DOGFOOD-045

    $ git grep -n 'Allow-Origin' HEAD -- internal
    (no output, exit 1 — zero Origin validation matches on the MCP path)

DOGFOOD-046

    $ git grep -n -e 'func (s *Server) handleMCP' -e 'Method Not Allowed' \
        -e 'case "initialize"' -e 'case "tools/list"' -e 'case "tools/call"' \
        -e 'Method not found' HEAD -- internal/mcp/server.go
    HEAD:internal/mcp/server.go:881:func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
    HEAD:internal/mcp/server.go:883:\t\twriteMCPError(w, nil, -32600, "Method Not Allowed")
    HEAD:internal/mcp/server.go:894:\tcase "initialize":
    HEAD:internal/mcp/server.go:896:\tcase "tools/list":
    HEAD:internal/mcp/server.go:898:\tcase "tools/call":
    HEAD:internal/mcp/server.go:901:\t\twriteMCPError(w, req.ID, -32601, fmt.Sprintf("Method not found: %s", req.Method))

No pin drifted and no row is already satisfied in-tree, so no row was rewritten and no
sibling was minted.

## Row-integrity checks

- Rows: `tasks.jsonl` has **1005** physical rows (842 complete / 152 pending / 11 blocked;
  **1004 unique ids**). The only duplicate id is pre-existing `SCHED-GAP-17096` (two live
  pending rows), owned by the foreman lane and untouched by this fire.
- DOGFOOD-041..046 are all still `pending`; no owner completed or parked them between fires.
- Events: `events.jsonl` has **2161** records. Each of DOGFOOD-041..046 has exactly one
  committed `task_created` event. The last record is
  `1795553617728757147` / `DOGFOOD-046` / `task_created`.
- `boardctl validate -C .` exits 1 with one pre-existing error —
  `[error] tasks.jsonl line 1001: duplicate task id "SCHED-GAP-17096" (also line 994)` —
  and `RESULT: FAIL (1 error(s), 963 warning(s))`. No error names a DOGFOOD row; zero rows
  were filed by this fire, so this is the untouched baseline owned by the foreman lane.

## Install and perf carry-forward

The install leg was not launched: the product surface is byte-identical to fire 1's tested
subject `347f8485`, whose battery record stands at
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS + 1
UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO; reds owned by DOGFOOD-041 and DOGFOOD-042). The
install leg ran for real in fire 1, so no SKIPPED-install row is owed.

Teardown was re-checked live this fire: `bunker info 67fe7a34 --server bunker-las-03`
answers `get agent: not_found: agent "67fe7a34" not found` (exit 1), so the fire-1
ephemeral agent is absent.

Perf was not re-measured for the same reason. Fire 16's MCP numbers stand (`tools/call
fleet_status` 9-14 ms, `tools/list` 10.5 ms cold / 1.3 ms warm, cold boot 0.5-1.0 s). Nothing
measured is slow enough for a user to feel, so no PERF row is owed and none was filed.

## Lane census

`GET /api/v1/projects?limit=1000` answered HTTP 200 with `total=732`, `limit=500` and a
500-row `projects` page — the endpoint caps the page below the requested limit. All **11**
`coding-hermes-scheduler*` lanes on that page are `enabled=true` with empty
`disabled_at`/`disabled_by`: docs, dogfood, foreman, ops, perf, pm, qa, readme, releng,
review, sync. No park, so the never-touch rule does not apply.

Residue: scratch only — `~/.hermes/cache/scratch/fire24-projects.json`,
`fire24-ticks.json`, `fire24-board-validate.txt` and `fire24-entry.md`. No daemon was
started, no port bound, no build launched, no bunker agent spawned; the only live contact
was read-only. The pre-existing `bin/schedulerd` (pid 3408785), the host's 83 listeners and
load average 32.64 are not this fire's residue.
