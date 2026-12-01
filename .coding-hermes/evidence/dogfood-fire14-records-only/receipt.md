# Dogfood fire 14 — records-only receipt

- Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24`
- Fire: 14 (same-tick duplicate delivery)
- Recorded at: 2026-11-30T19:17:59-0500 (2026-12-01T00:17:59Z)
- Target: `coding-hermes-scheduler`, canonical workdir `/home/kara/coding-hermes-scheduler/coding-herms-scheduler`
- Verdict: records-only; product tree unchanged; zero rows filed

## Why this fire is records-only

Fire 13 completed a real product arm: it built `cmd/scheduler-dispatch` and
`cmd/scheduler-query` from `git archive HEAD` and drove the documented
`docs/reference/cli-tools.md` operator path, filing DOGFOOD-043 and DOGFOOD-044
in commit `aac8c55a83d49aefcff8d78fe4fbf9b1821616d4`.

This delivery is a 14th same-tick dispatch, 50 seconds after fire 13's commit.
No product path changed since fire 1's board commit `9143635b`, so the fire-1
product walk and install battery remain reusable and neither was relaunched.

## Delivery census

Source: `agent.turn_context` entries in `~/.hermes/logs/agent.log*`, one per
delivery, all `history=0`, all session `1a3ca564-4460-4464-a8cd-09a10e4383c6`.

The 16:26:29 line is the `digest-foreman` lane sharing this tick label and is
excluded. The 14 `coding-hermes-scheduler-dogfood` dispatches are:

1. 16:26:30,855
2. 17:14:59,867
3. 17:20:19,880
4. 17:25:47,404
5. 17:34:41,621
6. 17:56:23,258
7. 18:16:47,930
8. 18:35:10,235
9. 18:42:59,717
10. 18:53:21,261
11. 18:57:19,099
12. 19:00:31,782
13. 19:08:05,261
14. 19:15:27,003  <- this delivery

Fire 13 counted 13 deliveries through 19:08:05 and committed at 19:14:37.
The 19:15:27 stamp postdates that commit, so this is a new delivery with its own
receipt, not a correction of fire 13's entry. The gateway log had no matching
`inbound message` line; the agent log is the authoritative source here.
`gateway-hang-*.log` detector files were excluded.

## Stand-down proofs

At the start of this fire:

```
$ git rev-parse HEAD origin/main
aac8c55a83d49aefcff8d78fe4fbf9b1821616d4
aac8c55a83d49aefcff8d78fe4fbf9b1821616d4

$ git rev-list --left-right --count HEAD...origin/main
0	0

$ git status --porcelain=v1
(no output)

$ git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'
(no output, exit 0)
```

The allowlist excludes only the dogfood/board records (`.coding-hermes`) and
harness metadata (`.gitreins`). It is empty, so the product surface is
byte-identical to the tree fire 1 walked.

## AC-pin decay check at HEAD aac8c55a

Every pending row filed by this tick was re-located and its anchors re-derived
at the current tip; none was rewritten.

### DOGFOOD-039 — destination policy absent from served OpenAPI

```
$ git grep -n -i -e destination HEAD -- docs/reference/openapi.md
(no output, exit 1)
```

Zero destination references in the committed served-spec document. The
destination request fields exist only in implementation
(`internal/api/block_handlers.go:394-396`), matching the row's contract-drift
premise. Pin holds.

### DOGFOOD-040 — idempotent retry returns a different digest

```
$ git grep -n -e already_applied -e plan_digest HEAD -- internal/api/destination_migrate.go
HEAD:internal/api/destination_migrate.go:12: ... destination_rollback ... plan_digest ...
HEAD:internal/api/destination_migrate.go:47: PlanDigest string `json:"plan_digest,omitempty"`
HEAD:internal/api/destination_migrate.go:109: "already_applied": result.Already,
HEAD:internal/api/destination_migrate.go:110: "plan_digest":     result.PlanDigest,
HEAD:internal/api/destination_migrate.go:154: "plan_digest": result.PlanDigest,
```

The engine still computes the returned digest from the current move set:

`internal/blocks/destination_migrate.go:368`
`result := DestinationApplyResult{Already: already, PlanDigest: destinationPlanDigest(group.Name, moves)}`

On a retry all moves are empty, so the returned digest is the digest of an empty
plan, not the captured first migration. The HTTP layer returns that value at
`internal/api/destination_migrate.go:110`. Pin holds.

### DOGFOOD-041 — --verify-board tolerates malformed JSONL

```
$ git grep -n -e 'malformed line' HEAD -- internal/scheduler/board_closure.go
HEAD:internal/scheduler/board_closure.go:56: continue // malformed line — skip, never crash
```

The verifier still skips unparseable lines instead of failing. Pin holds.

### DOGFOOD-042 — root/zombie-sensitive tests in local act CI

```
$ git grep -n -e TestJSONL_ReadOnlyParentDir -e TestTimeoutKillsProcessGroup -e TestSpawnTimeoutKillsProcessGroup HEAD -- internal/blocks internal/lanehook internal/scheduler
HEAD:internal/blocks/jsonl_corruption_test.go:116:func TestJSONL_ReadOnlyParentDir(t *testing.T) {
HEAD:internal/lanehook/runner_test.go:102:func TestTimeoutKillsProcessGroup(t *testing.T) {
HEAD:internal/scheduler/sgap003_spawn_test.go:259:// ... same harness as TestSpawnTimeoutKillsProcessGroup ...
HEAD:internal/scheduler/spawn_test.go:87:func TestSpawnTimeoutKillsProcessGroup(t *testing.T) {
```

The mechanisms named by the row are unchanged: the blocks test chmods the
parent to `0o500` and still expects a write failure (root writes succeed), and
both process-group tests treat a surviving zombie `/proc` entry or a successful
`kill(pid, 0)` as survival. Pin holds.

### DOGFOOD-043 / DOGFOOD-044 — scheduler-dispatch reference drift

```
docs/reference/cli-tools.md:618-619
/tmp/scheduler-dispatch auger --lane docs --board /srv/fleet/tasks.jsonl \
  --text-file /tmp/directive.txt --dry-run

docs/reference/cli-tools.md:754
| payload.reply_to | never from this CLI | no flag sets WorkItem.ReplyTo |

docs/reference/cli-tools.md:869-872
7. No --wall-s and no --reply-to flag. A dispatch from this CLI therefore
   never carries payload.limits.wall_s or payload.reply_to ...

docs/reference/cli-tools.md:643-646
--text <directive> ... Without it the payload has no directive member at all
and the node receives the bare envelope ...
```

The page still omits the mandatory reply target from its quickstart, still says
no `--reply-to` flag exists, and still claims an absent directive leaves no
member. Fire 13 measured the built binary doing the opposite. Both pins hold.

## Board state

```
$ jq -s 'length, ([.[].id] | unique | length), (map(select(.status=="pending")) | length), (map(select(.status=="blocked")) | length), (map(select(.status=="complete")) | length)' .coding-hermes/board/tasks.jsonl
1003
1002
150
11
842

$ jq -s 'map(select(.id=="SCHED-GAP-17096")) | map({id,status,title})' .coding-hermes/board/tasks.jsonl
```

Two pending rows still share `SCHED-GAP-17096`. `boardctl validate` reports:

```
[error] tasks.jsonl line 1001: duplicate task id "SCHED-GAP-17096" (also line 994)
RESULT: FAIL (1 error(s), 963 warning(s))
```

This fire created no row or event. The duplicate-id debt remains with its owner.

## Arms not re-run

- Product walk: unchanged product surface; fire 1's walk stands.
- Install battery: fire 1 ran it for real at
  `.coding-hermes/evidence/dogfood-20261130T212624/install-battery.md`
  (7 OK + 1 PASS + 1 UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO). The leg is not
  silent-passed and no SKIPPED-install-bunker row is owed.
- Performance: no new slow path was felt. Fire 13 measured every documented CLI
  invocation below 100 ms and its builds at 6.5 s / 1.9 s under load 61; fire 1
  measured `/api/v1/status` cold 3.212 ms, `/api/v1/health` warm 0.42-1.00 ms,
  dashboard `/` cold 6.012 ms. Re-driving a byte-identical tree would measure
  the host, not the product, so no PERF row is owed.

## Residue

No daemon started, no port bound, no build launched, no bunker agent spawned.
The only live query was a read-only `GET /api/v1/projects?limit=1000`, which
returned all eleven `coding-hermes-scheduler-*` lanes `enabled=true` with empty
`disabled_at`/`disabled_by` (no park). Working tree was clean before this fire's
records-only writes.
