# Fire 21 pin-check receipt — records-only provenance check

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` (delivery 21)
Delivery stamp: `2026-11-30 20:00:41` (agent.log `turn_context`, `history=0`, session
`1a3ca564-4460-4464-a8cd-09a10e4383c6`)
Tip graded: `45a0c690d04476ea1d356dccccd30cd88bc5f8f3` (HEAD == origin/main, `rev-list
--left-right --count` = `0 0`)
Product delta since fire 1's tested subject `347f8485`: **empty** under the record allowlist —
`git diff --name-only 347f8485..HEAD -- . ':(exclude).coding-hermes'` returns no paths.
Rows filed: **0**.

All commands below were run in `/home/kara/coding-hermes-scheduler/coding-herms-scheduler`;
product data was read from `HEAD` blobs or the clean checkout, never mutated.

## Re-fire engine

    GET http://127.0.0.1:9090/api/v1/ticks?limit=25
    coding-hermes-scheduler-dogfood-2026-11-30-21-26-24  status=running
    spawned_at=2026-11-30T16:26:24-05:00  completed_at=""  (8.5+ hours later)

The tick never closes, so the dispatcher keeps re-delivering the same tick. That is scheduler-lane
infrastructure ownership, not a finding against this project.

## Delivery census

    tick=coding-hermes-scheduler-dogfood-2026-11-30-21-26-24
    agent_log_members=8
    turn_context_matches=21

All 21 lines carry `history=0` and session `1a3ca564-4460-4464-a8cd-09a10e4383c6`; this fire's
own line is the 20:00:41 stamp. There is no foreign concurrent worker. The stamps run from
16:26:30 through 20:00:41; the earlier 20-turn census in fire 20 predated this delivery.

Observation for the owning lane, not a product finding: this delivery's `turn_context` names
`~moonshotai/kimi-latest` / provider `openrouter`, while the runtime header of this session reads
`morph-dsv41flash-1017` / provider `morph`. The seat label keeps drifting between deliveries
(`kimi-k3`, `gpt-6.1-sol`, `glm-5.3`, now `~moonshotai/kimi-latest`).

## Prior-delivery verification

- `git fetch origin` no-op; HEAD == origin/main == `45a0c690d04476ea1d356dccccd30cd88bc5f8f3`.
- `git rev-list --left-right --count HEAD...origin/main` = `0 0`.
- `git status --porcelain` empty (tracked tree clean).
- Fire 20 entry is in the committed remote log:
  `origin/main:.coding-hermes/dogfood-log.md:1577:## 2026-11-30 fire 20 — records-only provenance check | coding-hermes-scheduler | zero rows filed`.
- Board blobs are byte-identical to remote:
  `git diff --quiet origin/main -- .coding-hermes/board/tasks.jsonl` exit 0;
  `git diff --quiet origin/main -- .coding-hermes/board/events.jsonl` exit 0.

## AC-pin decay check (all HOLD at 45a0c690)

DOGFOOD-041

    $ git grep -n 'malformed line' HEAD -- internal/scheduler/board_closure.go
    HEAD:internal/scheduler/board_closure.go:56:			continue // malformed line — skip, never crash

DOGFOOD-042

    $ git grep -n 'func TestJSONL_ReadOnlyParentDir' HEAD -- internal/blocks/jsonl_corruption_test.go
    HEAD:internal/blocks/jsonl_corruption_test.go:116:func TestJSONL_ReadOnlyParentDir(t *testing.T) {
    $ git grep -n 'func TestTimeoutKillsProcessGroup' HEAD -- internal/lanehook/runner_test.go
    HEAD:internal/lanehook/runner_test.go:102:func TestTimeoutKillsProcessGroup(t *testing.T) {
    $ git grep -n 'func TestSpawnTimeoutKillsProcessGroup' HEAD -- internal/scheduler/spawn_test.go
    HEAD:internal/scheduler/spawn_test.go:87:func TestSpawnTimeoutKillsProcessGroup(t *testing.T) {

DOGFOOD-043 / DOGFOOD-044 (doc claim still contradicts the shipped CLI)

    $ sed -n '643,646p;869,872p' docs/reference/cli-tools.md
    --text <directive>     what the node's harness is asked to carry. Without it
                           the payload has no directive member at all and the
                           node receives the bare envelope, so an operator
                           dispatch carries its own prompt here.
    ...
    7. **No `--wall-s` and no `--reply-to` flag.** A dispatch from this CLI therefore
       never carries `payload.limits.wall_s` or `payload.reply_to`; the scheduler's
       internal dispatch path sets both, which is why the fields exist on
       `bus.WorkItem` (`dispatch.go:124,141`).

    $ git grep -n 'fs.String("reply-to"' HEAD -- cmd/scheduler-dispatch/main.go
    HEAD:cmd/scheduler-dispatch/main.go:137:	replyTo := fs.String("reply-to", "", "reply inbox identity (env CRIER_REPLY_TO; config [crier].reply_to)")

DOGFOOD-045

    $ git grep -c 'Allow-Origin' HEAD -- internal
    (no output, exit 1 — zero matching files; no Origin validation on the MCP path)

DOGFOOD-046

    $ sed -n '881,902p' internal/mcp/server.go
    func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
    	if r.Method != http.MethodPost {
    		writeMCPError(w, nil, -32600, "Method Not Allowed")
    		return
    	}
    	...
    	switch req.Method {
    	case "initialize": ...
    	case "tools/list": ...
    	case "tools/call": ...
    	default:
    		writeMCPError(w, req.ID, -32601, fmt.Sprintf("Method not found: %s", req.Method))
    	}
    }

No pin drifted and no row is already satisfied in-tree, so no row was rewritten and no sibling was
minted.

## Row-integrity checks

- Rows: `tasks.jsonl` has **1005** physical rows (842 complete / 152 pending / 11 blocked;
  **1004 unique ids**). The only duplicate id is pre-existing `SCHED-GAP-17096` (two live pending
  rows), owned by the foreman lane and untouched by this fire.
- Events: `events.jsonl` has **2161** records. Each of DOGFOOD-041..046 has exactly one
  committed `task_created` event (`count=1` for every id).
- DOGFOOD-041..046 are all still `pending`; no owner completed or parked them between fires.
- Cited evidence pointers resolve from HEAD:
  `.coding-hermes/evidence/dogfood-fire13-cli-dispatch/cli-dispatch-probe.md` and
  `.coding-hermes/evidence/dogfood-fire16-mcp/README.md`.

## Install and perf carry-forward

The install leg was not launched: the product surface is byte-identical to fire 1's tested subject
`347f8485`, whose battery record stands at
`.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md` (7 OK + 1 PASS + 1 UNVERIFIED
+ 1 N/A + 1 SKIPPED + 2 INFO; reds owned by DOGFOOD-041 and DOGFOOD-042). The install leg ran for
real in fire 1, so no SKIPPED-install row is owed.

Perf was not re-measured for the same reason. Fire 16's MCP numbers stand (`tools/call
fleet_status` 9-14 ms, `tools/list` 10.5 ms cold / 1.3 ms warm, cold boot 0.5-1.0 s). Nothing
measured is slow enough for a user to feel, so no PERF row is owed and none was filed.

## Lane census

`GET /api/v1/projects?limit=1000` answered HTTP 200 with 500 total projects and **11**
`coding-hermes-scheduler*` lanes, all `enabled=true` with empty `disabled_at`/`disabled_by`. No
park, so the never-touch rule does not apply.

Residue: scratch only — `~/.hermes/cache/scratch/fire21-census.py`,
`fire21-lane-census.py`, and this fire's entry file under the same scratch root. No daemon was
started, no port bound, no build launched, no bunker agent spawned; the only live contact was
read-only.
