# Dogfood — destination-policy workflow (`SCHED-GAP-17084`)

- Tick: `coding-hermes-scheduler-dogfood-2026-11-30-21-26-24`
- Subject: product code on `origin/main` at `347f8485` (`destination_policy`, `destination_preview`, `destination_apply`, `destination_rollback`, `cmd/destaudit`)
- Execution: isolated `git archive` of that commit on loopback port 9914, confined HOME, scratch database and groups file. No live project row, group, policy, board, or fleet setting was read for mutation or changed.
- Build: `make build` in-tree, wall clock 10.28 s; daemon cold boot to first `/health` 619 ms.
- Host context: load average 25–31 (1m/5m/15m) during the measured window. Every timing below is load-inflated and is a ceiling, not a quiet-host benchmark.

## What worked (real use, not unit tests)

The documented operator path worked end to end on the isolated instance:

1. Created two projects with `POST /api/v1/projects`; both arrive `enabled:false`, as documented.
2. Created group `df-dest-group` (`201`), duplicate create refused `409`.
3. With no approved policy, `destination_preview` returned `ready` for one lane and `approval_required` for the other.
4. Approved policy set through `PUT /api/v1/groups/df-dest-group`; preview then returned both lanes `ready`.
5. `destination_apply` moved one lane: `200`, `applied:1`, one `next_ref`; project row target changed and `groups.jsonl` hash changed.
6. `destaudit` observed inheritance and drift:
   - clean: exit 0, `inherited 2`, both lanes `OK yes`;
   - explicit target drift: exit 1, `status=drift`, `T1/6c2db0ed`;
   - two approved groups owning one lane: exit 1, `status=conflict`;
   - unapproved exception: exit 1, `status=unapproved`;
   - invalid destination: exit 1, `status=invalid`;
   - restored: exit 0, `inherited 2`.
7. `destination_rollback` with the apply digest: `200`, `rolled_back:1`, prior target restored. A second rollback was refused `409 nothing_captured`; a wrong digest was refused `409 digest_mismatch`; a stale approval was refused `409 not_ready` with `stale_approval`.
8. Cross-checks:
   - A description-only PUT without a `destination_policy` key preserved the approved policy: audit before and after showed the same one approved policy and the same fingerprint `sha256:49cee2d2bdf2d593`, documented pointer semantics held.
   - Seven audit runs rendered destinations only as `T<n>/<sha256:8>`; the full synthetic destination string occurred zero times in audit output.
   - The ledger and rollback response carry `project`, `prior_ref`, `next_ref`; the operator can prove what moved after the fact.

## Contract findings filed as rows

### 1. The served OpenAPI cannot construct the new surface, and apply disagrees with the documented move shape

Served `GET /api/v1/openapi.json` at `dev-347f8485` has only three group paths and these schemas:

- `Group.properties` = `name`, `projects`, `description` — no `destination_policy`.
- `GroupUpdate.properties` = `projects`, `description` — no `destination_policy`.
- `DeployRequest.required` = `["template"]`; properties only `template`, `dry_run` — no `destination_preview`, `destination_apply`, `destination_rollback`.

The served paths are only:

```
/api/v1/groups
/api/v1/groups/{name}
/api/v1/groups/{name}/deploy
```

`docs/api.md` documents all four destination verbs on `/groups/{name}/deploy`, but a client or SDK generated from the served spec cannot discover them, cannot set an approved policy, and will mark the documented preview body invalid because `template` is globally required.

Separately, `docs/api.md` shows the apply response `moves` entries as `{project, prior_ref, next_ref}`; the actual apply response contains only `{project, next_ref}`, while rollback contains both refs:

```
apply_response_has_prior_ref: false
apply_response_has_next_ref: true
```

Evidence: `openapi.json`, `contract-observations.txt`, `apply-a.body`, `rollback-a2.body`.

### 2. An idempotent apply retry returns a digest that cannot roll back the migration

The first apply returned:

```
200 {"applied":1,"already_applied":0,"plan_digest":"sha256:254a5736212d8b0f",...}
```

An identical retry correctly avoided a write (`groups.jsonl` byte-identical before and after) but returned a different digest:

```
200 {"applied":0,"already_applied":1,"moves":[],"plan_digest":"sha256:f74bf3db7d3eee12"}
```

Using that retry digest for rollback was refused:

```
409 {"code":"digest_mismatch","error":"plan digest mismatch: the captured migration is sha256:254a5736212d8b0f"}
```

Using the first digest rolled back successfully (`200`). Consequence: if the first response is lost (timeout, dropped connection) and the operator retries, the successful retry response hands them a digest the API will reject, and no group read exposes the captured digest; rollback from the API response alone becomes impossible.

Evidence: `idem-apply-first.body`, `idem-apply-retry.body`, `idem-rollback-retry-digest.body`, `idem-rollback-first-digest.body`, `idempotency-digest-summary.txt`.

## Performance

Headline surfaces: `GET /api/v1/status`, `GET /api/v1/health`, and the operator dashboard `GET /`.

| instance | surface | cold | warm range | payload |
| --- | --- | --- | --- | --- |
| isolated 347f8485 | `/api/v1/status` | 3.212 ms | 1.53–3.89 ms | 3,475 B |
| isolated 347f8485 | `/api/v1/health` | — | 0.42–1.00 ms | 382–383 B |
| isolated 347f8485 | `/` | 6.012 ms | 0.97–2.34 ms | ~41 KB |
| live fleet daemon (primary) | `/api/v1/status` | 0.699 s | 0.460–0.696 s (20 samples, median ~0.52 s) | 63,115 B |
| live fleet daemon (primary) | `/api/v1/health` | — | 0.46–1.00 ms | 2,110 B |
| live fleet daemon (dashboard) | `/` | 2.511 s | ten samples: 2.511, 2.510, 2.509, 2.506 s; then 0.158 s and 0.012–0.017 s | 104,171 B for the slow ten; 160,718 B for the fast tail |

The isolated instance is fast (single-digit ms). The live fleet numbers are load-inflated and the live daemon was an older build (`v1.16.0-525-g536fcaeb`, not `347f8485`), so they are context, not a regression attribution. No flamegraph was taken this tick; the profile budget was not justified against a pre-existing, load-dominated live-daemon signal and the fast isolated result. Existing performance rows cover the live dashboard class.

## Install leg

`bunker-qa.sh launch` was executed against the canonical checkout (target binding `repo-identity=scheduler`, evidence project `scheduler`, detached ephemeral QA agent `67fe7a34`; evidence handle `/tmp/bunker-qa-evidence-20261130T213440Z-1103656.jsonl`). The battery completed after about 31 minutes and collected 26 evidence rows. Full outcomes and reproductions are in `install-battery.md` beside this file. Fresh install, lint, native suite, upgrade, chaos-disconnect and chaos-resource passed; `ci-pass` failed on three root/container-sensitive tests even though the native suite passed, and `chaos-corruption` failed on a board fixture. The corruption failure was reproduced directly through the intended `schedulerd --verify-board` command: a valid fixture, a truncated fixture and a fixture with a malformed appended line all returned exit 0 and `VERIFY-BOARD OK`. That product/CI-gate finding is filed as a board row. The two INFO app-start probes were not re-filed because existing rows already cover them.
