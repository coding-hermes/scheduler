# Dogfood duplicate-fire 15 receipt — coding-hermes-scheduler

Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24`
Delivery: fire 15 of 15
Tested product tip: `c3ed52c0` (`HEAD == origin/main`)
Mode: records-only provenance check; zero rows filed

## Dispatch census

Source: `agent.turn_context` lines in `~/.hermes/logs/agent.log`, `.1`, and `.2`. Fifteen entries carry this tick label, all `history=0`, all in session `1a3ca564-4460-4464-a8cd-09a10e4383c6`:

16:26:30.855, 17:14:59.867, 17:20:19.880, 17:25:47.404, 17:34:41.621, 17:56:23.258, 18:16:47.930, 18:35:10.235, 18:42:59.717, 18:53:21.261, 18:57:19.099, 19:00:31.782, 19:08:05.261, 19:15:27.003, 19:24:23.255.

The 19:24:23.255 stamp is this delivery. It postdates fire 14's receipt commit `c3ed52c0` (19:21:51 local), so this is a new fire with its own receipt. Detector files such as `gateway-hang-*.log` were excluded.

## Prior-delivery and tree verification

- `git fetch --prune origin` was a no-op.
- `HEAD == origin/main == c3ed52c0`; `git rev-list --left-right --count HEAD...origin/main` returned `0 0`.
- `git status --porcelain` was empty before this receipt.
- Product delta since fire 1's board commit `9143635b` under the allowlist `git diff --name-only 9143635b..HEAD -- . ':(exclude).coding-hermes' ':(exclude).gitreins'` is empty.
- The product surface is therefore byte-identical to the tree fire 1 walked and fire 13 drove. Neither the product walk nor the install battery was relaunched.

## Pending-row AC-pin decay check at the tip

- `DOGFOOD-039`: `git grep -i destination HEAD -- docs/reference/openapi.md` returned 0 matches (exit 1); the served-spec omission premise holds.
- `DOGFOOD-040`: `HEAD:internal/api/destination_migrate.go:109` still carries `"already_applied": result.Already,`; the digest/retry premise holds.
- `DOGFOOD-041`: `HEAD:internal/scheduler/board_closure.go:56` still carries `continue // malformed line — skip, never crash`; the strict-board-verification premise holds.
- `DOGFOOD-042`: `TestJSONL_ReadOnlyParentDir` (`internal/blocks/jsonl_corruption_test.go:116`), `TestTimeoutKillsProcessGroup` (`internal/lanehook/runner_test.go:102`) and `TestSpawnTimeoutKillsProcessGroup` (`internal/scheduler/spawn_test.go:87`) are all still present.
- `DOGFOOD-043` / `DOGFOOD-044`: `HEAD:docs/reference/cli-tools.md:644` still says the payload has no directive member at all, and line 869 still says there is no `--reply-to` flag. Both documented contradictions remain.

All six rows remain `pending` in the committed board; none was claimed, drifted, re-scoped or re-filed.

## Board state and standing record debt

At `c3ed52c0` the committed `tasks.jsonl` has 1003 physical rows, 1002 unique ids, 842 complete / 150 pending / 11 blocked. `events.jsonl` has 2159 records and all lines parse as objects.

The only board validation error is pre-existing: `tasks.jsonl line 1001: duplicate task id "SCHED-GAP-17096" (also line 994)`. `boardctl validate` reports `RESULT: FAIL (1 error(s), 963 warning(s))`. This fire did not touch that row or the duplicate; the later-arriving row must be renamed by its owning lane before boardctl-driven writes are usable on this repo.

## Install leg

The install battery from fire 1 (`dogfood-20261130T212624`, 15 cells: 7 OK + 1 PASS + 1 UNVERIFIED + 1 N/A + 1 SKIPPED + 2 INFO) covers this unchanged product surface, and its reds are owned by DOGFOOD-041 and DOGFOOD-042. The install leg ran for real, so no SKIPPED-install-bunker row is owed and no battery was relaunched.

## Performance

No product arm was re-driven, so no latency was re-measured. Fire 1's readings remain the measured baseline: `/api/v1/status` cold 3.212 ms, `/api/v1/health` warm 0.42–1.00 ms, dashboard `/` cold 6.012 ms at about 41 KB. Fire 13's documented CLI invocations all returned in well under 100 ms, with build times of 6.52 s and 1.86 s at host load 61. No slow path was felt in this fire, so no PERF row is owed.

## Memory leg

Namespace `dogfood` was passed explicitly. Key `/dogfood/ticks/coding-hermes-scheduler/coding-hermes-scheduler-dogfood-2026-11-30-21-26-24/fire15`, domain `event`, author `totalwindupflightsystems@gmail.com`, record id `ab01f735-e862-49b4-a12d-213c6840a833` (timestamp 2026-12-01T00:27:55.170Z). Returned namespace `dogfood`, partition `event/2026-11/`.

Readback: exact-key recall count 1; on-disk grep of `namespaces/dogfood/event/2026-11/current.jsonl` count 1 for the key and 1 for the record id. The memory key was written before the log entry, so the entry cites a landed record id.

## Residue

No daemon was started, no port was bound, no relay was contacted, and no bunker agent was spawned. The only live interaction was a read-only `GET /api/v1/projects?limit=1000` census; all eleven `coding-hermes-scheduler-*` lanes are enabled with empty `disabled_at` and `disabled_by`. The live fleet daemon on :9090 was not modified.
