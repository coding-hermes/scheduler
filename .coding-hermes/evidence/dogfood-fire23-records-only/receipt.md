# Fire 23 pin-check receipt — records-only provenance check

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` (delivery 23)
Delivery stamp: `2026-11-30 20:14:19` (agent.log `turn_context`, `history=0`, session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`)
Tip graded: `050c7dbcbebb9c657afeb278fba5180d42c601fa` (HEAD == origin/main,
`git rev-list --left-right --count HEAD...origin/main` = `0 0`; tracked tree clean)
Product delta since fire 1's tested subject `347f8485`: **empty** under the record allowlist —
`git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes'` returns no paths
(`re-fire-census.py` reports `total=70 outside .coding-hermes/=0`).
Rows filed: **0**.

All commands below were run in `/home/kara/coding-hermes-scheduler/coding-herms-scheduler`;
product data was read from `HEAD` blobs or the clean checkout, never mutated.

## Re-fire engine

    GET http://127.0.0.1:9090/api/v1/ticks?limit=50
    coding-hermes-scheduler-dogfood-2026-11-30-21-26-24  status=running
    spawned_at=2026-11-30T16:26:24-05:00  completed_at=""  session_id=<tick label>

The tick never closes, so the dispatcher keeps re-delivering the same tick. That is
scheduler-lane infrastructure ownership, not a finding against this project.

Carried-age correction: `16:26:24-05:00` is `21:26:24Z`, so at this fire's
`2026-11-30T20:22:04-05:00` (`2026-12-01T01:22:04Z`) the tick was open ~**3h55m**.
Earlier fire receipts' "8.5 hours later" / "9h38m later" figures are a carried arithmetic
error, not a different spawn time. The never-closing-tick conclusion is unchanged.

## Delivery census

    tick=coding-hermes-scheduler-dogfood-2026-11-30-21-26-24
    turn_context_matches=23
    unique_timestamps=23
    inbound_family=0
    delivery_count (larger family; do not sum)=23

The 23 stamps run `2026-11-30 16:26:30,855` through `20:14:19,563`; this fire's own line is
the `20:14:19,563` stamp in the live `agent.log`. All lines carry `history=0` and session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`; there is no foreign concurrent worker.
`gateway.log*` carries no inbound lines for this label; agent.log is the delivery surface on
this host.

Observation for the owning lane, not a product finding: this delivery's runtime header reads
`morph-dsv41flash-1017` / provider `morph`, while ids preceding it in `turn_context` include
`cline-pass/kimi-k3` and `~moonshotai/kimi-latest`. The seat label keeps drifting between
deliveries.

## Prior-delivery verification

- HEAD == origin/main == `050c7dbcbebb9c657afeb278fba5180d42c601fa`;
  `git rev-list --left-right --count HEAD...origin/main` = `0 0`.
- `git status --porcelain` empty (tracked tree clean).
- Fire 22's marker is present in the committed log blob at the tip, and
  `git cat-file -e HEAD:.coding-hermes/evidence/dogfood-fire22-records-only/receipt.md`
  exits 0.
- Board, events and log blobs are byte-identical to remote before this append:
  `tasks.jsonl=fb2553ef055a087dd33bbf2ae907bc8bf896d1ff`,
  `events.jsonl=f19c3dd53234c723c34dfa32bef1c0d26599f6c6`,
  `dogfood-log.md=0a9550e4ba8e04ccbfa87c10f9e986d05afe5218`.
  Each local `git hash-object` value equals the matching `git rev-parse origin/main:<path>`.

## AC-pin decay check (all HOLD at 050c7dbc)

DOGFOOD-041

    $ git grep -n 'malformed line' HEAD -- internal/scheduler/board_closure.go
    HEAD:internal/scheduler/board_closure.go:56:\t\t\tcontinue // malformed line — skip, never crash

DOGFOOD-042

    $ git grep -n 'func TestJSONL_ReadOnlyParentDir\|func TestTimeoutKillsProcessGroup\|func TestSpawnTimeoutKillsProcessGroup' HEAD -- internal
    HEAD:internal/blocks/jsonl_corruption_test.go:116:func TestJSONL_ReadOnlyParentDir(t *testing.T) {
    HEAD:internal/lanehook/runner_test.go:102:func TestTimeoutKillsProcessGroup(t *testing.T) {
    HEAD:internal/scheduler/spawn_test.go:87:func TestSpawnTimeoutKillsProcessGroup(t *testing.T) {

DOGFOOD-043 / DOGFOOD-044 (doc claim still contradicts the shipped CLI)

    $ git grep -n 'the payload has no directive member at all\|No `--wall-s` and no `--reply-to` flag' HEAD -- docs/reference/cli-tools.md
    HEAD:docs/reference/cli-tools.md:644:                         the payload has no directive member at all and the
    HEAD:docs/reference/cli-tools.md:869:7. **No `--wall-s` and no `--reply-to` flag.** A dispatch from this CLI therefore

    $ git grep -n 'fs.String("reply-to"' HEAD -- cmd/scheduler-dispatch/main.go
    HEAD:cmd/scheduler-dispatch/main.go:137:\treplyTo := fs.String("reply-to", "", "reply inbox identity (env CRIER_REPLY_TO; config [crier].reply_to)")

DOGFOOD-045

    $ git grep -c 'Allow-Origin' HEAD -- internal
    (no output, exit 1 — zero matching files; no Origin validation on the MCP path)

DOGFOOD-046

    $ git grep -n 'Method Not Allowed\|func (s \*Server) handleMCP' HEAD -- internal/mcp/server.go
    HEAD:internal/mcp/server.go:881:func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
    HEAD:internal/mcp/server.go:883:\t\twriteMCPError(w, nil, -32600, "Method Not Allowed")

    $ git grep -n 'case "initialize"\|case "tools/list"\|case "tools/call"\|Method not found' HEAD -- internal/mcp/server.go
    HEAD:internal/mcp/server.go:894:\tcase "initialize":
    HEAD:internal/mcp/server.go:896:\tcase "tools/list":
    HEAD:internal/mcp/server.go:898:\tcase "tools/call":
    HEAD:internal/mcp/server.go:901:\t\twriteMCPError(w, req.ID, -32601, fmt.Sprintf("Method not found: %s", req.Method))

No pin drifted and no row is already satisfied in-tree, so no row was rewritten and no sibling
was minted. Evidence pointers carried by those rows resolve from HEAD:

    $ git cat-file -e HEAD:.coding-hermes/evidence/dogfood-fire13-cli-dispatch/cli-dispatch-probe.md
    $ git cat-file -e HEAD:.coding-hermes/evidence/dogfood-fire16-mcp/README.md
    $ git cat-file -e HEAD:.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md
    (all exit 0)

## Row-integrity checks

- Rows: `tasks.jsonl` has **1005** physical rows (842 complete / 152 pending / 11 blocked;
  **1004 unique ids**). The only duplicate id is pre-existing `SCHED-GAP-17096` (two live
  pending rows), owned by the foreman lane and untouched by this fire.
- Tail: last committed row is `DOGFOOD-046` (`pending`, updated `2026-12-01T00:39:54Z`).
- Events: `events.jsonl` has **2161** records; its last record is
  `1795553617728757147` / `DOGFOOD-046` / `task_created` at `2026-12-01 00:39:54`.
  Each of DOGFOOD-041..046 has exactly one committed `task_created` event.
- `boardctl validate -C .` exits 1 with one pre-existing error —
  `[error] tasks.jsonl line 1001: duplicate task id "SCHED-GAP-17096" (also line 994)` —
  and `RESULT: FAIL (1 error(s), 963 warning(s))`. No error names a DOGFOOD row; zero rows
  were filed by this fire, so this is the untouched baseline owned by the foreman lane.
- DOGFOOD-041..046 are all still `pending`; no owner completed or parked them between fires.

## Install and perf carry-forward

The install leg was not launched: the product surface is byte-identical to fire 1's tested
subject `347f8485`, whose battery record stands at
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS + 1
UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO; reds owned by DOGFOOD-041 and DOGFOOD-042). The
install leg ran for real in fire 1, so no SKIPPED-install row is owed.

Teardown was re-checked live this fire: `bunker info 67fe7a34` on `bunker-las-03` answers
`get agent: not_found: agent "67fe7a34" not found` (exit 1), so the fire-1 ephemeral agent is
absent. The install-battery evidence file is present at HEAD.

Perf was not re-measured for the same reason. Fire 16's MCP numbers stand (`tools/call
fleet_status` 9-14 ms, `tools/list` 10.5 ms cold / 1.3 ms warm, cold boot 0.5-1.0 s). Nothing
measured is slow enough for a user to feel, so no PERF row is owed and none was filed.

## Lane census

`GET /api/v1/projects?limit=1000` answered HTTP 200 with `total=732`, `limit=500` and a
500-row `projects` page — the endpoint caps the page below the requested limit. All **11**
`coding-hermes-scheduler*` lanes on that page are `enabled=true` with empty
`disabled_at`/`disabled_by`: docs, dogfood, foreman, ops, perf, pm, qa, readme, releng,
review, sync. No park, so the never-touch rule does not apply.

Residue: scratch only — `~/.hermes/cache/scratch/fire23-ticks.json`,
`fire23-projects.json`, `fire23-log-before.md` and `fire23-entry.md`. No daemon was started,
no port bound, no build launched, no bunker agent spawned; the only live contact was
read-only. The pre-existing `bin/schedulerd` (pid 3408785) and the host's 83 listeners are
not this fire's residue.
