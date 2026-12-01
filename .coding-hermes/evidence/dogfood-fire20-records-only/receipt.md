# Fire 20 pin-check receipt — records-only provenance check

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24` (delivery 20)
Tip graded: `2f91582ca3916f6a3dde19f664b66e74c9dc4363` (HEAD == origin/main, `rev-list
--left-right --count` = `0 0`)
Product delta since fire 1's tested subject `347f8485`: **empty** — `git diff --name-only
347f8485..HEAD | grep -Ev '^\.coding-hermes/'` returns no paths; the 67 changed files are all under
`.coding-hermes/{board,evidence,dogfood-log,waves}`.
Rows filed: **0**.

All commands below were run in `/home/kara/coding-hermes-scheduler/coding-herms-scheduler`; product
data was read from `HEAD` blobs, never mutated.

## Re-fire engine

    curl -s 'http://127.0.0.1:9090/api/v1/ticks?limit=25'
    coding-hermes-scheduler-dogfood-2026-11-30-21-26-24  running  2026-11-30T16:26:24-05:00  (completed_at empty)

## Delivery census

    grep -h -a 'turn_context' ~/.hermes/logs/agent.log* | grep -a -c 'coding-hermes-scheduler-dogfood-2026-11-30-21-26-24'
    20

All 20 lines carry `history=0` and `session=1a3ca564-4460-4464-a8cd-09a10e4383c6`; this fire's own
line is the 19:58:19,956 stamp.

## AC pins (all HOLD at 2f91582c)

DOGFOOD-041

    $ git grep -n 'malformed line — skip' HEAD -- internal/scheduler/board_closure.go
    HEAD:internal/scheduler/board_closure.go:56:			continue // malformed line — skip, never crash

DOGFOOD-042

    $ git grep -n 'func TestJSONL_ReadOnlyParentDir\|func TestTimeoutKillsProcessGroup\|func TestSpawnTimeoutKillsProcessGroup' HEAD -- internal
    HEAD:internal/blocks/jsonl_corruption_test.go:116:func TestJSONL_ReadOnlyParentDir(t *testing.T) {
    HEAD:internal/lanehook/runner_test.go:102:func TestTimeoutKillsProcessGroup(t *testing.T) {
    HEAD:internal/scheduler/spawn_test.go:87:func TestSpawnTimeoutKillsProcessGroup(t *testing.T) {

DOGFOOD-043 / DOGFOOD-044 (doc claims vs code)

    $ git show HEAD:docs/reference/cli-tools.md | sed -n '640,648p;866,872p'
    ... the payload has no directive member at all and the
        node receives the bare envelope, so an operator
    ...
    7. **No `--wall-s` and no `--reply-to` flag.** A dispatch from this CLI therefore
       never carries `payload.limits.wall_s` or `payload.reply_to`; ...

    $ git grep -n 'reply-to\|reply_to' HEAD -- cmd/scheduler-dispatch | head -3
    HEAD:cmd/scheduler-dispatch/main.go:105:  --reply-to <id>        reply inbox identity (env CRIER_REPLY_TO; config [crier].reply_to)
    HEAD:cmd/scheduler-dispatch/main.go:137:	replyTo := fs.String("reply-to", "", "reply inbox identity (env CRIER_REPLY_TO; config [crier].reply_to)")
    HEAD:cmd/scheduler-dispatch/main.go:177:		_, _ = fmt.Fprintln(stderr, "scheduler-dispatch: reply target is required (--reply-to, CRIER_REPLY_TO, or [crier].reply_to)")

DOGFOOD-045

    $ git grep -c 'Allow-Origin' HEAD -- internal
    (no output — zero matching files)
    $ git grep -n -i 'checkOrigin\|evil.example' HEAD -- internal cmd
    HEAD:internal/scheduler/schedgap1651_sync_cost_test.go:232:  (unrelated shell-command fixture)

DOGFOOD-046

    $ git show HEAD:internal/mcp/server.go | sed -n '878,905p'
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

## Row-integrity checks

- Rows: `git show HEAD:.coding-hermes/board/tasks.jsonl | jq -s 'length'` → `1005`
  (842 complete / 152 pending / 11 blocked); duplicate ids → `SCHED-GAP-17096` only (pre-existing,
  foreman-owned, untouched).
- Events: `task_created` count per id for DOGFOOD-041..046 →
  `DOGFOOD-041=1 DOGFOOD-042=1 DOGFOOD-043=1 DOGFOOD-044=1 DOGFOOD-045=1 DOGFOOD-046=1`.
- Cited evidence pointers resolve from HEAD:
  `.coding-hermes/evidence/dogfood-fire13-cli-dispatch/cli-dispatch-probe.md`,
  `.coding-hermes/evidence/dogfood-fire16-mcp/README.md`.
- Board/events blobs byte-identical to remote:
  `fb2553ef055a087dd33bbf2ae907bc8bf896d1ff` (tasks), `f19c3dd53234c723c34dfa32bef1c0d26599f6c6`
  (events).

## Lane census

`GET /api/v1/projects?limit=1000` → 200; every `coding-hermes-scheduler*` lane `enabled=true`,
`disabled_at`/`disabled_by` empty. No park, no never-touch case.
