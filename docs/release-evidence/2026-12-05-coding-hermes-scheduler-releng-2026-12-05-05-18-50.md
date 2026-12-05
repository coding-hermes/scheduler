# Release readiness — coding-hermes/scheduler — 2026-12-05 (pass 7)

Tick: `coding-hermes-scheduler-releng-2026-12-05-05-18-50`
Lane: coding-hermes-scheduler release-engineering satellite
Decision: **NO-CUT** on `v1.17.0`
Product candidate: `21f875f48ea84aa3972ad364b03bd2ce303d8066`
Board/remote tip at measurement: `844dd89604399e5776f4c6c4498f706082389cf6`

## Decision

NO-CUT. The product tree at the candidate is green, but the release gates are not
all green on one SHA:

1. HEAD `844dd896` is red in the `CI` workflow `build` leg because two QA rows carry
   the non-vocabulary status `open` (`QA-CHS-209`, `QA-CHS-210`). The product tree is
   unchanged from the candidate (`21f875f4..844dd896` = 0 product paths), so this is a
   carrier/board-vocab red, not a product regression — but it is still red CI on HEAD.
2. Changelog coverage relapsed after the `RELEASE-063` close: 22 material commits
   (21 `fix`, 1 `feat`) in `63e94423..21f875f4` are not cited in `CHANGELOG.md`
   `[1.17.0]`.
3. No non-degraded GitReins verdict names `21f875f4`; both verdicts that do
   (`1b374bca`, `9efc0a09`) are `pass_class=degraded` with tier-2 `INCOMPLETE`
   after the evaluator returned HTTP 429.
4. No candidate-exact QA/dogfood receipt certifies `21f875f4`. The newest battery
   names tree `eba00a66` (product-identical to the candidate) but its `ci-pass` cell
   failed (`QA-CHS-209`), so it does not certify the candidate.

No tag, Release, version bump, changelog edit, deploy, restart, or code change was
performed by this pass.

## Evidence

```
field                     value
repo                      coding-hermes/scheduler (origin https://github.com/coding-hermes/scheduler.git)
HEAD / origin/main        844dd89604399e5776f4c6c4498f706082389cf6 (parity 0 0)
candidate                 21f875f48ea84aa3972ad364b03bd2ce303d8066
candidate tree            8656a8be04fc927c636ff35d835d3b784c71d610
candidate CI              24/24 check-runs, 0 failures; CI 47094696930 success; CI Pipeline 47094695306 success
HEAD CI                   CI 47484868137 in_progress; build check-run 145564061290 failure at 2026-12-05T05:39:20Z
HEAD CI cause             VIOLATION board-vocab QA-CHS-209: status=open; QA-CHS-210: status=open; FAIL — 2 violation(s)
HEAD product delta        21f875f4..844dd896 product paths = 0; 844dd896 touches only board + .gitreins/tasks.yaml
tags / Releases           no v1.17.0 (local or remote); newest tag/Release v1.16.0 published 2026-11-09T22:57:35Z
census v1.16.0..21f       643 non-merge; feat 13, fix 63, perf 11; breaking 0; bump_rule=minor
delta 63e94423..21f       42 product-path commits / 159 files; 22 material uncited (21 fix + 1 feat)
changelog                 [1.17.0] at CHANGELOG.md:45; no CHANGELOG commit after 63e94423
version hygiene           check-version-authority.sh v1.17.0 PASS; release-prep.sh --check v1.17.0 no-op
GitReins at 21f           1b374bca (INT-CI-4204), 9efc0a09 (INT-CI-VERIFY-4201-4205): passed=true, pass_class=degraded
dogfood / QA              battery names tree eba00a66 (product-identical); ci-pass cell FAILED (QA-CHS-209)
deployed binary (running) PID 3408785, /proc/3408785/exe -> bin/schedulerd (deleted), vcs.revision=536fcaeb1b90, vcs.time=2026-11-30T17:23:34Z, vcs.modified=false
deployed binary (on disk) bin/schedulerd vcs.revision=347f8485192d, vcs.time=2026-11-30T19:16:35Z, vcs.modified=true
deployment gap            running 536fcaeb is 132 Go/build paths behind 21f; on-disk 347f8485 is 131 behind
rows filed                RELEASE-064 (changelog recurrence), RELEASE-065 (board-vocab red)
```

## Census method and substitution

The repository no longer contains `scripts/conventional-commit-census.py` (probe:
`python3 .../scripts/conventional-commit-census.py --help` -> `No such file or
directory`). The packaged strict parser from the skill directory was used instead:

```
python3 /home/kara/.hermes/skills/coding-hermes/coding-hermes-releng/scripts/conventional-commit-census.py \
  /home/kara/coding-hermes-scheduler/coding-herms-scheduler v1.16.0 21f875f48ea84aa3972ad364b03bd2ce303d8066
```

The substitution is disclosed because a future pass must not read the repo's absent
helper as a failed measurement.

## Changelog recurrence (RELEASE-064)

`RELEASE-063` closed `2026-12-02T01:15:29Z` at commit `9839d6b2` with census
material=65, uncited=0. Coverage after that close is a new recurrence, not a reopen
of the terminal row. The 22 uncited material commits in `63e94423..21f875f4` are:

```
21f875f4  fix(scheduler): delete dead measureTerminalWindow after the tick-aware cutover
0148a85f  fix(SCHED-GAP-17037): resolve the session-reported repo for tick probes
79b3ca5f  fix(SCHED-GAP-16982): classify relay dispatch refusals as harness-class
9d7af533  fix(SCHED-GAP-17121): credit verified DuckBrain writes as a sync-lane artifact
70f01163  fix(DOGFOOD-040): report the captured migration digest on an idempotent destination_apply retry
d351d05a  fix(DOGFOOD-045): reject cross-origin MCP transport requests (DNS rebinding)
bc83207e  fix(scheduler): never conclude IDLE from a truncated board read (SCHED-GAP-17001)
16b7d5e9  fix(scheduler): make a missing gateway client a loud, named, windowed outage (SCHED-GAP-17097)
b8958687  fix(unitcheck): a vanished env binary is a finding (SCHED-GAP-17010)
d258ca95  fix(unitcheck): check every ExecStart command, not just the last (SCHED-GAP-17010)
07d8df6c  fix(SCHED-GAP-16978): actionable gateway-drop text + --no-exec-fallback documented permanent
d9bea8d3  fix(SCHED-GAP-17093): infra-class TIMEOUT lanes requeue through the infra gate
5c15bc01  fix(api-tests): migrate one schema template per test binary so the -race package run finishes inside the CI budget. Addresses INT-CI-4201.
8ae7f554  feat(guard): refuse pushes whose commits carry no guard evidence. Addresses SCHED-GAP-17021.
7e5c5898  fix(tests): replace TestCTL002's 4x-control time ratio with a test-held stall and happens-before writer progress. Addresses SCHED-GAP-1702-R3.
3543740d  fix(scheduler): served hop attempts carry an explicit terminal reason; hop documented as chain position; ledger identity is tick_id. Addresses SCHED-GAP-16954.
4112f218  fix(scheduler): resolve the measurement workdir at every spawn-path completion site
fce94a8c  fix(dashboard): render overview GeneratedAt in UTC so positive-UTC-offset hosts do not emit an html/template-escaped "+01:00" (&#43;) that breaks RFC3339 parsing. Addresses QA-CHS-206.
2ab001ce  fix(SCHED-GAP-17095): consult namespaces.wave_enabled in the wave-injection path
0a51cbec  fix(DOGFOOD-039): serve the destination-policy surface and prior_ref in the OpenAPI
c4eb52b5  fix(DOGFOOD-041): --verify-board refuses torn and malformed JSONL
6fc57ca4  fix(INT-CI-4202): floor the status A/B median bound and drain federation audits before db.Close
```

## Board-vocab red (RELEASE-065)

`QA-CHS-209` and `QA-CHS-210` were created by the QA battery
`coding-hermes-scheduler-qa-2026-12-05-00-55-02` with `status=open`. The board
vocabulary accepts `{blocked,complete,failed,pending,in_progress,review}`; `open` is
not canonical. `scripts/check-invariants.sh` rejects both rows in board-only mode:

```
VIOLATION board-vocab QA-CHS-209: status=open
VIOLATION board-vocab QA-CHS-210: status=open
FAIL — 2 violation(s) (board-only mode: fleet checks 1-7 not run — no local DB/TOML)
FAIL: board-only invariant check exited 1
```

The same failure was present at the previous HEAD `81d1dee7` (CI run `47472419083`,
check-run `145523904586`). Repair is a board-status normalization; it must not
change either QA row's evidence. The underlying `QA-CHS-209` test failure remains
owned by QA, and `QA-CHS-210` remains deferred as a duplicate of `QA-CHS-198`.

## Candidate CI

`21f875f4` has 24 check-runs: 22 success and 2 skipped by design (the tag-only
`multiarch / Release` and `multiarch / Container` jobs). Zero failures. The two
push workflows completed success:

- `47094696930` — CI
- `47094695306` — CI Pipeline

This is a candidate receipt only. It is not a receipt for HEAD `844dd896`, whose
`build` leg is red for the board-vocab cause above.

## Deliberately not re-measured

- The full v1.16.0..candidate census was not re-run at `844dd896`; the product path
  diff `21f875f4..844dd896` is empty, so the census remains bound to `21f875f4`.
- The tag/Release inventory was re-checked; no `v1.17.0` tag or Release exists.
- The deployed binary was re-dated from `/proc/3408785/exe` and the on-disk binary;
  no restart or deploy was performed.
- GitReins verdicts were read from `.gitreins/history/2026-12-03/{1b374bca,9efc0a09}`;
  no new judge run was minted by this pass.
- The QA battery at `eba00a66` was not re-run; its tree is product-identical to the
  candidate, but its failing `ci-pass` cell is `QA-CHS-209` and it does not certify
  the candidate.

## Mutation record

No tag was created or moved. No GitHub Release was created. No version file,
CHANGELOG, product code, deploy unit, or running process was changed. The only
writes are this evidence artifact, the two new `RELEASE-*` rows, the refresh of the
rolling `RELEASE-057` row, and the board event records created by those row writes.
